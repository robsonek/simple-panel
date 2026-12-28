package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// These tests are about ways in which the owner could lose backups, or believe in some that
// are none.

const remoteAddress = "s3:https://s3.example/bucket/server1"

// daily returns a snapshot of a site for each day from first to last days ago.
func daily(s *server, site string, first, last int) (snaps []fakeSnapshot) {
	for days := first; days >= last; days-- {
		snaps = append(snaps, madeAt(site, "", s.now().AddDate(0, 0, -days)))
	}
	return snaps
}

func count(r *fakeRepo, host string) (n int) {
	for _, h := range hosts(r) {
		if h == host {
			n++
		}
	}
	return n
}

// setClock moves the clock of the server and of restic.
func (s *server) setClock(r *fakeRestic, t time.Time) {
	s.now = func() time.Time { return t }
	r.now = s.now
}

// The power fails while the nightly prune works. Its lock stays, and restic refuses to do
// anything in that repository from then on.
func TestAKilledPruneBlocksNothing(t *testing.T) {
	s, r, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	killed := func() {
		for _, repo := range r.repos {
			repo.locks = []fakeLock{{Time: s.now(), Exclusive: true, Hostname: r.hostname}} // a moment ago
		}
	}
	killed()
	s.backUp(t)
	for address, repo := range r.repos {
		if len(repo.locks) > 0 || count(repo, "a.test") != 2 {
			t.Errorf("%s: %d locks, snapshots of %q", address, len(repo.locks), hosts(repo))
		}
	}
	killed()
	if _, err := s.SetUpBackups(t.Context(), quiet); err != nil {
		t.Errorf("the setup: %v", err)
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test")})
	killed()
	if snaps, _, err := s.Snapshots(t.Context(), nil, ""); err != nil || len(snaps) == 0 {
		t.Errorf("the list: %d, %v", len(snaps), err)
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err != nil {
		t.Errorf("backup setup: %v", err)
	}
}

// The locks of others tell whose they are. They may be at work right now.
func TestLocksOfOthersStay(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	s.backUp(t)
	repo := r.repos[remote]
	repo.locks = []fakeLock{{Time: s.now().Add(-5 * time.Hour), Exclusive: true, Hostname: "web-old-0123456789abcdef"}}
	err := s.RunBackups(t.Context(), quiet)
	for _, want := range []string{"web-old-0123456789abcdef", "deleting backups", "5 hours ago", "sudo simple-panel backup unlock"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}
	if len(repo.locks) != 1 || count(repo, "a.test") != 1 || count(r.repos[localAddress], "a.test") != 2 {
		t.Errorf("%d locks, remote %q, local %q", len(repo.locks), hosts(repo), hosts(r.repos[localAddress]))
	}

	// A shared one keeps nobody from saving, but from deleting.
	repo.locks = []fakeLock{{Time: s.now().Add(-time.Minute), Exclusive: false, Hostname: "web-old-0123456789abcdef"}}
	repo.snapshots = append(daily(s, "a.test", 60, 20), repo.snapshots...)
	before := count(repo, "a.test")
	s.backUp(t)
	place := s.backups(t, "").Places[1]
	if count(repo, "a.test") != before+1 || len(repo.locks) != 1 || !strings.Contains(place.ExpiryError, "web-old") || !strings.Contains(place.ExpiryError, "still be at work") {
		t.Errorf("%d snapshots after %d, %d locks, %+v", count(repo, "a.test"), before, len(repo.locks), place)
	}
	if place.Error != "" || place.LastSuccess.IsZero() {
		t.Errorf("everything was saved, but the panel says %+v", place)
	}

	if err := s.Unlock(t.Context(), "", false, quiet); err == nil || !strings.Contains(err.Error(), "--force") || len(repo.locks) != 1 {
		t.Errorf("a lock that may be in use: %v, %d left", err, len(repo.locks))
	}
	if err := s.Unlock(t.Context(), "", true, quiet); err != nil || len(repo.locks) != 0 {
		t.Errorf("with --force: %v, %d left", err, len(repo.locks))
	}
	s.backUp(t)
	if place := s.backups(t, "").Places[1]; place.ExpiryError != "" {
		t.Errorf("still: %q", place.ExpiryError)
	}
}

// Two servers from one image have the same machine ID, and often the same name.
func TestServersFromOneImageAreNotTheSame(t *testing.T) {
	one, _, _ := makeBackupServer(t)
	other, _, _ := makeBackupServer(t)
	if one.read("/etc/machine-id") != other.read("/etc/machine-id") || one.read("/etc/hostname") != other.read("/etc/hostname") {
		t.Fatal("this test needs two that look the same")
	}
	if one.lockName() == other.lockName() || one.lockName() != one.lockName() { //nolint:staticcheck // it has to stay the same
		t.Errorf("both are %s", one.lockName())
	}
}

// The old server was lost during its nightly prune, so its lock is in the storage.
func TestRecoveryFromALockedPlace(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 20, 3), locks: []fakeLock{{Time: s.now().AddDate(0, 0, -3), Exclusive: true, Hostname: "server-0123456789abcdef"}}}
	o := RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}
	_, err := s.SetUpRemote(t.Context(), o, quiet)
	locked, ok := errors.AsType[*LockedError](err)
	if !ok || !strings.Contains(locked.Facts(), "server-0123456789abcdef") || !strings.Contains(locked.Facts(), "3 days ago") {
		t.Fatalf("error %v", err)
	}
	if len(r.repos[remoteAddress].locks) != 1 {
		t.Error("the lock was removed without a question")
	}
	o.Unlock = true
	result, err := s.SetUpRemote(t.Context(), o, quiet)
	if err != nil || len(result.Sites) != 1 || len(r.repos[remoteAddress].locks) != 0 {
		t.Errorf("%+v, %v, %d locks", result, err, len(r.repos[remoteAddress].locks))
	}
}

// The backups start again after a month, and the new one may have nothing but the damage.
func TestAPauseDoesNotPushOutTheBackupsBefore(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	repo.snapshots = daily(s, "a.test", 46, 32)
	clock := s.now()
	for night := range 5 {
		s.setClock(r, clock.AddDate(0, 0, night))
		s.backUp(t)
		if n := count(repo, "a.test"); n < 14 {
			t.Fatalf("%d backups are left in night %d", n, night+1)
		}
	}
	for night := 5; night < 30; night++ {
		s.setClock(r, clock.AddDate(0, 0, night))
		s.backUp(t)
	}
	if n := count(repo, "a.test"); n != 15 {
		t.Errorf("%d backups after a month, want those of 14 days and of today", n)
	}
}

// Somebody restores the sites of a server that was lost a month ago, or creates one by hand
// first. The next night must not take the real backups away.
func TestTheNightAfterARecovery(t *testing.T) {
	for _, how := range []string{"restore --all", "by hand"} {
		old, or, _ := backupServer(t)
		old.backUp(t)
		content := or.repos[localAddress].snapshots[0]
		s, r, _ := backupServer(t)
		if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
		lost := &fakeRepo{password: "old key"}
		for days := 45; days >= 30; days-- {
			snap := content
			snap.ID, snap.Time = fmt.Sprintf("%064x", 1000+days), s.now().AddDate(0, 0, -days)
			lost.snapshots = append(lost.snapshots, snap)
		}
		r.repos[remoteAddress] = lost
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
			t.Fatal(err)
		}
		if how == "by hand" {
			s.apply(phpSite(t, "a.test"))
		} else if _, err := s.RestoreAll(t.Context(), api.BackupRemote, quiet); err != nil {
			t.Fatal(err)
		}
		clock := s.now()
		for night := 1; night <= 3; night++ {
			s.setClock(r, clock.AddDate(0, 0, night))
			s.backUp(t)
			if n := count(lost, "a.test") - night; n < 14-night {
				t.Errorf("%s: %d backups of the lost server are left after night %d", how, n, night)
			}
		}
	}
}

func TestNothingExpiresWithAClockThatIsWrong(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	repo.snapshots = daily(s, "a.test", 60, 1)
	before, clock := count(repo, "a.test"), s.now()
	night := func(at time.Time) (made int, place api.BackupPlace) {
		t.Helper()
		n := count(repo, "a.test")
		s.setClock(r, at)
		s.backUp(t)
		return count(repo, "a.test") - n, s.backups(t, "").Places[0]
	}
	s.synchronized = "no"
	if made, place := night(clock); made != 1 || !strings.Contains(place.ExpiryError, "not synchronized") || place.Error != "" {
		t.Errorf("not synchronized: %d more, %+v", made, place)
	}
	s.synchronized = "yes"
	if made, _ := night(clock.AddDate(1, 0, 0)); made != 1 {
		t.Errorf("a year ahead for one run: %d more", made)
	}
	if made, place := night(clock.Add(24 * time.Hour)); made != 1 || !strings.Contains(place.ExpiryError, "in the future") || !strings.Contains(place.ExpiryError, "backup retention --days N, where") {
		t.Errorf("after that: %d more, %+v", made, place)
	}
	if n := count(repo, "a.test"); n != before+3 {
		t.Fatalf("%d backups, want %d", n, before+3)
	}
	// Root has looked at the clock.
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
		t.Fatal(err)
	}
	if n := count(repo, "a.test"); n > 17 {
		t.Errorf("%d backups are left", n)
	}
	if _, place := night(clock.Add(48 * time.Hour)); place.ExpiryError != "" {
		t.Errorf("root has said that the clock is right, but: %s", place.ExpiryError)
	}
}

// Root asks for fewer backups while nobody knows whether the clock is right. On this server they go, because that is
// needed on a full disk, and it is said before and while it happens. In the remote place nothing goes, and
// nothing says that it does.
func TestFewerDaysWithAClockThatIsNotCertain(t *testing.T) {
	s, r, _ := backupServer(t)
	s.remote(t)
	for _, address := range []string{localAddress, remoteAddress} {
		r.repos[address].snapshots = daily(s, "a.test", 13, 0)
	}
	s.synchronized = "no"
	places, err := s.PlanRetention(t.Context(), forDays(5))
	if err != nil {
		t.Fatal(err)
	}
	if text := places[0].Going(); !strings.Contains(text, "backups on this server") || !strings.Contains(text, "at once") || !strings.HasSuffix(text, "It is not certain that the clock of this server is right, and they are deleted nevertheless") {
		t.Errorf("before, about this server: %s", text)
	}
	if text := places[1].Going(); !strings.Contains(text, "with the next backup of everything that succeeds once the clock of this server is synchronized") || strings.Contains(text, "nevertheless") {
		t.Errorf("before, about the remote place: %s", text)
	}
	var said []string
	if err := s.SetRetention(t.Context(), forDays(5), func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	about := map[string]string{}
	removing := false
	for _, line := range said {
		for _, place := range []string{"local", "remote"} {
			if strings.HasPrefix(line, "Warning, about the "+place+" repository: the clock of this server is not synchronized") {
				about[place] = line
			}
		}
		if strings.HasPrefix(line, "Removing") && strings.Contains(line, "expired backup") {
			removing = about["local"] != "" // the warning comes first
		}
		if strings.Contains(line, "goes after the next backup") {
			t.Errorf("nothing goes there then: %s", line)
		}
	}
	if !removing || !strings.HasSuffix(about["local"], "is deleted now nevertheless, because you have asked for it") || about["remote"] == "" || strings.Contains(about["remote"], "nevertheless") {
		t.Errorf("said %q", said)
	}
	for _, line := range said {
		if strings.Contains(strings.ReplaceAll(line, "no old backup is deleted by itself", ""), "no old backup is deleted") {
			t.Errorf("that is not true: %s", line)
		}
	}
	if n := count(r.repos[localAddress], "a.test"); n != places[0].Count-places[0].Gone {
		t.Errorf("%d are left on this server", n)
	}
	s.setClock(r, s.now().AddDate(0, 0, 1))
	s.backUp(t)
	if n := count(r.repos[remoteAddress], "a.test"); n != 15 {
		t.Errorf("%d are left in the remote place, want all 14 and the new one", n)
	}
}

// stuck makes the backup of a site stand still, or go on for ever, until it is stopped.
func (s *server) stuck(address, site string, goesOn bool) {
	s.context = func(ctx context.Context, c sysrun.Cmd) {
		if !slices.Contains(c.Args, address) || !slices.Contains(c.Args, "backup") || !slices.Contains(c.Args, site) {
			return
		}
		for i := 1; ctx.Err() == nil; i++ {
			done := 1
			if goesOn {
				done = i
			}
			io.WriteString(c.Stdout, fmt.Sprintf(`{"message_type":"status","total_files":9,"files_done":%d,"bytes_done":%d}`+"\n", done, done))
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Second):
			}
		}
	}
	s.hang = func(line string) bool {
		return strings.Contains(line, address) && strings.Contains(line, " backup ") && strings.Contains(line, " "+site+" ")
	}
}

// A site has a pipe in the place of a file, or files with holes of many terabytes.
func TestASiteCannotHoldUpTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, goesOn := range []bool{false, true} {
			s, r, _ := backupServer(t)
			s.apply(staticSite(t, "b.test"))
			remote := s.remote(t)
			s.stuck(localAddress, "a.test", goesOn)
			r.fail["backup "+localAddress] = "" // nothing is saved when it is stopped
			s.before = func(line string) {
				if strings.Contains(line, " backup ") {
					if strings.Contains(line, "--host a.test") {
						r.fail["backup "+localAddress] = ""
					} else {
						delete(r.fail, "backup "+localAddress)
					}
				}
			}
			began := time.Now()
			err := s.RunBackups(t.Context(), quiet)
			took := time.Since(began)
			reason, most := "got no further for 30 minutes", time.Hour+time.Minute
			if goesOn {
				reason, most = "not done after 6 hours", 6*time.Hour+time.Minute
			}
			if err == nil || !strings.Contains(err.Error(), "a.test: the backup") || !strings.Contains(err.Error(), reason) || took > most {
				t.Errorf("after %s: %v", took, err)
			}
			if got := hosts(r.repos[localAddress]); !slices.Equal(got, []string{"b.test", panelHost}) {
				t.Errorf("local backups of %q", got)
			}
			if got := hosts(r.repos[remote]); !slices.Equal(got, []string{"a.test", "b.test", panelHost}) {
				t.Errorf("remote backups of %q", got)
			}
			failing := s.backups(t, "").Places[0].Failing
			if len(failing) != 1 || failing[0].Domain.String() != "a.test" || !strings.Contains(failing[0].Error, reason) {
				t.Errorf("the panel shows %+v", failing)
			}

			// It comes last next time, and does not stay there.
			s.context, s.hang, s.before = nil, nil, nil
			r.fail = map[string]string{}
			for _, want := range [][]string{{"b.test", "a.test", panelHost}, {"a.test", "b.test", panelHost}} {
				r.repos[localAddress].snapshots = nil
				s.backUp(t)
				if got := hosts(r.repos[localAddress]); !slices.Equal(got, want) {
					t.Errorf("the order is %q, want %q", got, want)
				}
			}
		}
	})
}

func TestTheRemotePlaceComesAfterAllOfTheLocalOne(t *testing.T) {
	s, _, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	remote := s.remote(t)
	s.reset()
	s.backUp(t)
	var order []string
	for _, line := range s.lines() {
		if strings.Contains(line, " backup ") && strings.Contains(line, resticProgram) {
			place := "local"
			if strings.Contains(line, remote) {
				place = "remote"
			}
			order = append(order, place)
		}
	}
	if got := strings.Join(order, " "); got != "local local local remote remote remote" {
		t.Errorf("the order is %s", got)
	}
}

func TestRootAllowsMoreTime(t *testing.T) {
	s, _, _ := backupServer(t)
	for _, hours := range []int{-1, 0, 7*24 + 1} {
		if err := s.SetBackupLimit(hours); err == nil {
			t.Errorf("%d hours were accepted", hours)
		}
	}
	if err := s.SetBackupLimit(24); err != nil {
		t.Fatal(err)
	}
	if whole, stall, err := s.backupLimits(); whole != 24*time.Hour || stall != 2*time.Hour || err != nil {
		t.Errorf("%s, %s, %v", whole, stall, err)
	}
}

// What was sent to the remote place before a limit is only of use if no prune takes it away.
func TestAnUnfinishedUploadIsNotPruned(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	s.backUp(t)
	if err := s.changeBackupState(func(state *backupState) error {
		for _, place := range []string{api.BackupLocal, api.BackupRemote} {
			state.place(place).Sites["a.test"] = siteBackupState{Slow: true}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	prunes := func(days int) (n int) {
		t.Helper()
		s.reset()
		repos, err := s.repositories()
		if err != nil {
			t.Fatal(err)
		}
		s.setClock(r, s.now().AddDate(0, 0, days))
		if err := s.expire(t.Context(), repos[1], s.now(), quiet); err != nil {
			t.Fatal(err)
		}
		for _, line := range s.lines() {
			if strings.Contains(line, remote) && strings.Contains(line, " prune ") {
				n++
			}
		}
		return n
	}
	if n := prunes(1); n != 0 {
		t.Error("the data of an unfinished upload is removed every night")
	}
	if n := prunes(7); n != 1 {
		t.Error("the data of an unfinished upload stays for ever")
	}
}

// The disk has 4 % left, which is less than local backups leave free.
func TestANearlyFullDiskStopsOnlyWhatNeedsIt(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	s.backUp(t)
	r.repos[localAddress].snapshots = append(append(daily(s, "a.test", 60, 1), daily(s, "gone.test", 70, 60)...), r.repos[localAddress].snapshots...)
	free := uint64(4 * gigabyte)
	s.space = func(string) (uint64, uint64, error) { return free, 100 * gigabyte, nil }
	s.setClock(r, s.now().Add(time.Hour))
	err := s.RunBackups(t.Context(), quiet)
	if err == nil || !strings.Contains(err.Error(), "the local repository") || strings.Contains(err.Error(), "the remote repository") {
		t.Errorf("error %v", err)
	}
	if count(r.repos[remote], "a.test") != 2 || count(r.repos[localAddress], "a.test") != 61 {
		t.Errorf("remote %q, local %q", hosts(r.repos[remote]), hosts(r.repos[localAddress]))
	}

	// What the docs tell to do.
	var said []string
	if err := s.SetRetention(t.Context(), forDays(7), func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if n := count(r.repos[localAddress], "a.test"); n > 9 || n < 7 {
		t.Errorf("%d local backups are left", n)
	}
	if count(r.repos[localAddress], "gone.test") == 0 || count(r.repos[localAddress], panelHost) == 0 {
		t.Errorf("the last backup of something is gone: %q", hosts(r.repos[localAddress]))
	}
	if lines := strings.Join(s.lines(), "\n"); !strings.Contains(lines, "prune --max-unused unlimited") || strings.Contains(lines[strings.LastIndex(lines, "unlimited"):], "10%") {
		t.Errorf("the data stays, or is written again without room for it")
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "still too little") {
		t.Errorf("said %s", text)
	}

	// No room even for the dumps.
	free = gigabyte / 2
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "the remote repository") {
		t.Errorf("error %v", err)
	}
}

// Shortening the time by hand never takes the last backup of a site, also of a deleted one.
func TestRetentionKeepsTheLastBackupOfEverySite(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[localAddress].snapshots = append(daily(s, "gone.test", 40, 31), madeAt("gone.test", api.BackupBeforeDeletion, s.now().AddDate(0, 0, -30)))
	if err := s.SetRetention(t.Context(), forDays(7), quiet); err != nil {
		t.Fatal(err)
	}
	if got := hosts(r.repos[localAddress]); !slices.Equal(got, []string{"gone.test"}) {
		t.Errorf("left: %q", got)
	}
}

func TestSettingsOfTheRemotePlaceThatCannotBeRead(t *testing.T) {
	s, r, _ := backupServer(t)
	s.remote(t)
	s.write(remotePath, "{")
	err := s.RunBackups(t.Context(), quiet)
	if err == nil || !strings.Contains(err.Error(), "backup setup") {
		t.Errorf("error %v", err)
	}
	if count(r.repos[localAddress], "a.test") != 1 {
		t.Error("there is no local backup either")
	}
	if state, err := s.loadBackupState(); err != nil || state.place(api.BackupRemote).Error == "" || state.place(api.BackupLocal).Error != "" {
		t.Errorf("state %+v, %v", state, err)
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err != nil {
		t.Errorf("it cannot be repaired: %v", err)
	}
	s.backUp(t)
}

// Files that turn into something else all the time must not keep a site from being deleted.
func TestAFileThatChangesItsTypeIsNoReasonToFail(t *testing.T) {
	out := new(resticOutput)
	io.WriteString(out, `{"message_type":"error","error":{"message":"file /files/x changed type, refusing to archive"}}`+"\n"+`{"message_type":"summary","snapshot_id":"1"}`+"\n")
	if saved, err := out.result(&sysrun.ExitError{Code: 3}); err != nil || saved.ID != "1" {
		t.Errorf("%+v, %v", saved, err)
	}
}

// A mistyped place looks like one that is new.
func TestNoRepositoryIsMadeWithoutBeingAsked(t *testing.T) {
	s, r, _ := backupServer(t)
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); !errors.Is(err, ErrNothingThere) || r.repos[remoteAddress] != nil {
		t.Errorf("error %v", err)
	}
	s.remote(t)
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreAll(t.Context(), "", quiet); err == nil || !strings.Contains(err.Error(), remoteAddress) || !strings.Contains(err.Error(), "no backup of any site") {
		t.Errorf("restore --all from an empty place: %v", err)
	}
}

func TestRestoreAllWithNothingToDo(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	if _, err := s.RestoreAll(t.Context(), "", quiet); err != nil {
		t.Errorf("all sites are here: %v", err)
	}
	r.repos[localAddress].snapshots = nil
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), api.BackupBeforeDeletion, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreAll(t.Context(), "", quiet); err == nil || !strings.Contains(err.Error(), "about to be deleted") {
		t.Errorf("only a deleted site: %v", err)
	}
}

// A backup of all sites waits while the last one of a site is made that is about to be deleted.
// If it came between that and the deletion, the site would count as lost and come back.
func TestNoBackupBetweenTheLastOneAndTheDeletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, _ := backupServer(t)
		s.now = time.Now
		r.now = s.now
		site := domain(t, "a.test")
		release, err := s.acquire(t.Context(), siteLock(site))
		if err != nil {
			t.Fatal(err)
		}
		ended := make(chan error)
		go func() { ended <- s.RunBackups(t.Context(), quiet) }()
		time.Sleep(10 * time.Second)
		repos, err := s.repositories()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.backUpNow(t.Context(), site, api.BackupBeforeDeletion, repos, quiet); err != nil {
			t.Fatal(err)
		}
		release()
		if err := <-ended; err != nil {
			t.Error(err)
		}
		if repo := r.repos[localAddress]; count(repo, "a.test") != 1 || repo.snapshots[0].Reason != api.BackupBeforeDeletion {
			t.Errorf("snapshots %+v", repo.snapshots)
		}
	})
}

// The same for a backup of this site alone, such as the one after a restore.
func TestNoSingleBackupBetweenTheLastOneAndTheDeletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, _ := backupServer(t)
		s.now = time.Now
		r.now = s.now
		site := domain(t, "a.test")
		release, err := s.acquire(t.Context(), siteLock(site))
		if err != nil {
			t.Fatal(err)
		}
		ended := make(chan error)
		go func() { ended <- s.RunBackup(t.Context(), site, "", quiet) }()
		time.Sleep(10 * time.Second)
		repos, err := s.repositories()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.backUpNow(t.Context(), site, api.BackupBeforeDeletion, repos, quiet); err != nil {
			t.Fatal(err)
		}
		release()
		if err := <-ended; err != nil {
			t.Error(err)
		}
		// Nor one that comes in this very moment.
		if err := s.RunBackup(t.Context(), site, "", quiet); err != nil {
			t.Error(err)
		}
		if repo := r.repos[localAddress]; count(repo, "a.test") != 1 {
			t.Errorf("snapshots %+v", repo.snapshots)
		}
		// The deletion has failed, so the site needs backups again.
		time.Sleep(2 * time.Minute)
		if err := s.RunBackup(t.Context(), site, "", quiet); err != nil || count(r.repos[localAddress], "a.test") != 2 {
			t.Errorf("later: %v", err)
		}
	})
}

// The backup after a restore has nobody who reads its output.
func TestABackupThatGetsNoTurnSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		site := domain(t, "a.test")
		release, err := s.acquire(t.Context(), siteLock(site))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		var said []string
		s.shown[backupUnit("backup", site)] = "ActiveState=active\n"
		if err := s.RunBackup(t.Context(), site, "", func(line string) { said = append(said, line) }); err == nil {
			t.Error("no error")
		}
		if of := s.backups(t, "a.test").Places[0].Site; of == nil || !strings.Contains(of.Error, "still running") {
			t.Errorf("the page says %+v", of)
		}
		if text := strings.Join(said, "\n"); !strings.Contains(text, "sudo systemctl stop simple-panel-backup-sp_") {
			t.Errorf("said %s", text)
		}
	})
}

// If restic is ended in the middle, the rest must still be known as that of a deleted site.
func TestTheBackupOfADeletionExpiresLast(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[localAddress].snapshots = append(daily(s, "gone.test", 20, 16), madeAt("gone.test", api.BackupBeforeDeletion, s.now().AddDate(0, 0, -15)))
	last := r.repos[localAddress].snapshots[5].ID
	s.backUp(t) // after the pause nothing expires
	s.reset()
	s.setClock(r, s.now().Add(time.Hour))
	s.backUp(t)
	var calls []string
	for _, line := range s.lines() {
		if strings.Contains(line, " forget ") {
			calls = append(calls, line)
		}
	}
	if len(calls) != 2 || strings.Contains(calls[0], last) || !strings.HasSuffix(calls[1], " forget "+last) {
		t.Errorf("calls %q", calls)
	}
}

// The user of a database can take his password away, or have one of an old kind.
func TestAStrangePasswordKeepsNoSiteFromItsBackups(t *testing.T) {
	for _, hash := range []string{"", "5d2e19393cc5ef67"} {
		s, r, m := backupServer(t)
		m.users["shop"] = hash
		s.backUp(t)
		if n := count(r.repos[localAddress], "a.test"); n != 1 {
			t.Fatalf("%q: %d backups", hash, n)
		}
		s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test")})
		if got := m.users["shop"]; !passwordHashSQL.MatchString(got) {
			t.Errorf("%q: afterwards %q", hash, got)
		}
	}
	// That there is no user is something else.
	s, _, m := backupServer(t)
	delete(m.users, "shop")
	if err := s.RunBackups(t.Context(), quiet); err == nil {
		t.Error("no error without the user")
	}
}

// The new server cannot know what the lost one was told.
func TestTheBackupsOfAnotherServerWaitForTheNumberOfDays(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := "s3:https://s3.example/bucket/server1"
	panel := madeAt(panelHost, "", s.now().AddDate(0, 0, -1))
	panel.tags = []string{serverTag + "another"}
	r.repos[remote] = &fakeRepo{password: "old key", snapshots: append(daily(s, "shop.test", 60, 1), panel)}
	result, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet)
	if err != nil || !strings.Contains(result.Elsewhere, "Nothing is deleted until you say so") {
		t.Fatalf("%+v, %v", result, err)
	}
	for range 2 {
		s.backUp(t)
		s.setClock(r, s.now().AddDate(0, 0, 1))
	}
	if n := count(r.repos[remote], "shop.test"); n != 60 {
		t.Errorf("%d of 60 are left", n)
	}
	if of := s.backups(t, "").Places; !strings.Contains(of[1].ExpiryError, "backup retention --days N") || !of[1].AsksRetention || of[0].ExpiryError != "" {
		t.Errorf("places %+v", of)
	}
	// One with a time in the future, or a clock that is wrong, changes nothing about that: the answer
	// to it would set the number as well.
	future := madeAt("shop.test", "f0", s.now().AddDate(0, 0, 9))
	r.repos[remote].snapshots = append(r.repos[remote].snapshots, future)
	s.synchronized = "no"
	s.backUp(t)
	if of := s.backups(t, "").Places[1]; of.ExpiryError != noRetention {
		t.Errorf("with one from the future: %+v", of)
	}
	s.synchronized = "yes"
	if err := s.SetRetention(t.Context(), forDays(30), quiet); err != nil {
		t.Fatal(err)
	}
	if of := s.backups(t, "").Places[1]; of.AsksRetention || of.ExpiryError != "" {
		t.Errorf("with the number, before the next night: %+v", of)
	}
	s.backUp(t)
	if n := count(r.repos[remote], "shop.test"); n < 30 || n > 33 {
		t.Errorf("%d are left of 30 days", n)
	}
}

// The provider has given a server another machine ID, so it takes its own backups for those of another
// one. Nothing notes that but the last run, whose reason must not get lost.
func TestAServerWithAnotherIDSaysThatItWaits(t *testing.T) {
	s, r, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	s.write("/etc/machine-id", "fedcba9876543210fedcba9876543210\n")
	s.setClock(r, s.now().AddDate(0, 0, 1))
	s.backUp(t)
	places := func(asks bool) {
		t.Helper()
		for _, of := range s.backups(t, "").Places {
			if of.AsksRetention != asks || (of.ExpiryError == noRetention) != asks {
				t.Errorf("%s: asks %v, %q", of.Name, of.AsksRetention, of.ExpiryError)
			}
		}
	}
	places(true)
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
		t.Fatal(err)
	}
	places(false)
}

// The server loses power while it is connected to the place of a lost one, or cannot write the settings.
// The number that it has for its own place before that must not count for the other backups.
func TestAPlaceThatWasHalfConnectedWaits(t *testing.T) {
	const remote = "s3:https://s3.example/bucket/server2"
	s, r, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	if err := s.SetRetention(t.Context(), forDays(7), quiet); err != nil {
		t.Fatal(err)
	}
	r.repos[remote] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 60, 1)}
	config := s3Config()
	config.S3.Prefix = "server2"
	settings := s.read(remotePath)
	if err := os.Remove(s.at(remotePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.at(remotePath+"/full"), 0o700); err != nil { // nothing can be written over it
		t.Fatal(err)
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, RecoveryKey: "old key"}, quiet); err == nil {
		t.Fatal("the settings were written")
	}
	if err := os.RemoveAll(s.at(remotePath)); err != nil {
		t.Fatal(err)
	}
	// Now they are there, and what comes after them was never recorded.
	var before RemoteConfig
	if err := json.Unmarshal([]byte(settings), &before); err != nil {
		t.Fatal(err)
	}
	if got, want := s.read(retentionPath), "local 7 days\nremote 7 days for "+before.Repository+"\n"; got != want {
		t.Errorf("the file has %q, want %q", got, want)
	}
	config.Repository = r.repos[remote].identity()
	if err := s.writeJSON(remotePath, config); err != nil {
		t.Fatal(err)
	}
	s.write(remoteKeyPath, "old key\n")
	for range 3 {
		s.setClock(r, s.now().AddDate(0, 0, 1))
		s.backUp(t)
	}
	if n := count(r.repos[remote], "shop.test"); n != 60 {
		t.Errorf("%d of 60 are left", n)
	}
	if of := s.backups(t, "").Places; !of[1].AsksRetention || of[0].AsksRetention {
		t.Errorf("the panel shows %+v", of)
	}
}

// The owner looks into the place of a lost server and goes back to his own one. What he has said about the one
// is never an answer about the other one, in either direction, and his own numbers are there again.
func TestAnAnswerBelongsToItsRepository(t *testing.T) {
	const other = "s3:https://s3.example/bucket/server2"
	start := func(own int) (s *server, connect func(prefix string) string, nights func(when string, own, lost int)) {
		t.Helper()
		s, r, _ := backupServer(t)
		s.remote(t)
		s.backUp(t)
		r.repos[remoteAddress].snapshots = append(daily(s, "a.test", own, 1), r.repos[remoteAddress].snapshots...)
		r.repos[other] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 60, 1)}
		connect = func(prefix string) string {
			t.Helper()
			o := RemoteOptions{Config: s3Config()}
			if o.Config.S3.Prefix = prefix; prefix == "server2" {
				o.RecoveryKey = "old key"
			}
			result, err := s.SetUpRemote(t.Context(), o, quiet)
			if err != nil {
				t.Fatal(err)
			}
			return result.Elsewhere
		}
		nights = func(when string, own, lost int) {
			t.Helper()
			for range 2 {
				s.setClock(r, s.now().AddDate(0, 0, 1))
				s.backUp(t)
			}
			a, b := 0, count(r.repos[other], "shop.test")
			for _, snap := range r.repos[remoteAddress].snapshots {
				if snap.host == "a.test" && snap.Time.Before(s.now().AddDate(0, 0, -7)) {
					a++
				}
			}
			if a < own || b != lost {
				t.Errorf("%s: %d older ones are left in the own place, want at least %d, and %d of the lost server, want %d", when, a, own, b, lost)
			}
		}
		return s, connect, nights
	}
	set := func(s *server, change RetentionChange) {
		t.Helper()
		if err := s.SetRetention(t.Context(), change, quiet); err != nil {
			t.Fatal(err)
		}
	}
	waits := func(when string, s *server, want bool, text string) {
		t.Helper()
		if got := s.backups(t, "").Places[1].AsksRetention; got != want || strings.Contains(text, "Nothing is deleted until you say so") != want {
			t.Errorf("%s: it waits: %v, and the setup says %q", when, got, text)
		}
	}

	// To correct something about the own place, before anything was ever said.
	s, connect, _ := start(13)
	waits("the own one once more", s, false, connect("server1"))

	// An answer for this server alone, and then back.
	s, connect, nights := start(150)
	set(s, RetentionChange{Days: times(200), Months: times(12)})
	waits("the lost one", s, true, connect("server2"))
	set(s, RetentionChange{Days: times(7), Only: api.BackupLocal})
	nights("the lost one", 144, 60)
	waits("back", s, false, connect("server1"))
	nights("back", 144, 60)
	if keep := s.backups(t, "").Places; keep[1].Keep != (keeping{Days: 200, Months: 12}) || keep[0].Keep != (keeping{Days: 7, Months: 12}) {
		t.Errorf("kept %+v and %+v", keep[0].Keep, keep[1].Keep)
	}

	// An answer for the place of the lost one, and then back.
	s, connect, nights = start(150)
	set(s, RetentionChange{Days: times(200), Months: times(12)})
	connect("server2")
	set(s, RetentionChange{Days: times(9), Only: api.BackupRemote})
	waits("back after an answer about the other one", s, true, connect("server1"))
	nights("back after an answer about the other one", 144, 60)
	waits("the same place once more", s, true, connect("server1"))

	// The place is given up, something is said while there is none, and it comes back.
	s, connect, nights = start(150)
	connect("server2")
	if err := s.ForgetRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	set(s, forDays(7))
	waits("connected again", s, true, connect("server2"))
	nights("connected again", 144, 60)

	// The own one is given up and comes back, with nothing in between.
	s, connect, nights = start(150)
	set(s, forDays(200))
	if err := s.ForgetRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits("the own one given up", s, false, connect("server1"))
	nights("the own one given up", 144, 60)
}

// The file with the state is damaged, so it is not known which repository is in the place, and the answer in the
// file is about a certain one. Whoever says the days alone must not lose the months by that.
func TestAnAnswerWhoseRepositoryIsNotKnown(t *testing.T) {
	const months = "local 14 days 12 months for %s\nremote not said\n"
	start := func() (*server, string) {
		t.Helper()
		s, r, _ := backupServer(t)
		s.backUp(t)
		text := fmt.Sprintf(months, r.repos[localAddress].identity())
		s.write(retentionPath, text)
		s.write(backupStatePath, "{damaged")
		return s, text
	}
	s, text := start()
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err == nil || !strings.Contains(err.Error(), "sudo simple-panel setup") || s.read(retentionPath) != text {
		t.Errorf("error %v, the file has %q", err, s.read(retentionPath))
	}
	// The command that the message names is enough.
	made, err := s.SetUpBackups(t.Context(), quiet)
	if err != nil || !strings.Contains(made.Kept, "14 days, and the newest one of each of the last 12 months that have one") || s.read(retentionPath) != text {
		t.Errorf("%+v, %v, %q", made, err, s.read(retentionPath))
	}
	if err := s.SetRetention(t.Context(), forDays(20), quiet); err != nil {
		t.Fatal(err)
	}
	if got := s.read(retentionPath); got != "local 20 days 12 months\nremote 20 days\n" {
		t.Errorf("the file has %q", got)
	}
	// Everything at once would lose nothing in silence, but nobody could say what goes.
	s, text = start()
	everything := RetentionChange{Days: times(14), Weeks: times(0), Months: times(3)}
	_, planned := s.PlanRetention(t.Context(), everything)
	for what, err := range map[string]error{"the question": planned, "the change": s.SetRetention(t.Context(), everything, quiet)} {
		if err == nil || !strings.Contains(err.Error(), "sudo simple-panel setup") || s.read(retentionPath) != text {
			t.Errorf("%s: %v, %q", what, err, s.read(retentionPath))
		}
	}
}

// What the pages say about a place that waits is what is so now, and not what the last run has said.
func TestThePagesKnowWhetherAPlaceWaits(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 60, 1)}
	connect := func(appendOnly bool) {
		t.Helper()
		config := s3Config()
		config.AppendOnly = appendOnly
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, RecoveryKey: "old key"}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	shows := func(when string, asks, keepsAll bool, problem string) {
		t.Helper()
		if of := s.backups(t, "").Places[1]; of.AsksRetention != asks || of.KeepsAll != keepsAll || of.ExpiryError != problem {
			t.Errorf("%s: asks %v, keeps all %v, %q", when, of.AsksRetention, of.KeepsAll, of.ExpiryError)
		}
	}
	// This server deletes nothing there, so there is nothing to ask.
	connect(true)
	shows("append-only", false, true, "")
	connect(false)
	shows("connected", true, false, noRetention)
	s.backUp(t)
	shows("after a run", true, false, noRetention)
	connect(true)
	shows("append-only after a run", false, true, "")
	connect(false)
	// The place is away while root says it, so nothing is recorded about it. The answer counts nevertheless.
	s.backUp(t)
	r.fail["cat "+remoteAddress] = "Fatal: network is unreachable"
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
		t.Fatal(err)
	}
	state, err := s.loadBackupState()
	if err != nil || !waitsForRetention(state.place(api.BackupRemote).ExpiryError) {
		t.Fatalf("%v: the last run has said %q", err, state.place(api.BackupRemote).ExpiryError)
	}
	shows("after the answer", false, false, "")
}

// It counts how the place came to this server, also if nothing in the backups tells of another one.
func TestBackupsThatWereThereBefore(t *testing.T) {
	const remote = "s3:https://s3.example/bucket/server1"
	connect := func(s *server, config RemoteConfig) string {
		t.Helper()
		result, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, RecoveryKey: "old key"}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		return result.Elsewhere
	}
	nights := func(s *server, r *fakeRestic) {
		t.Helper()
		for range 2 {
			s.backUp(t)
			s.setClock(r, s.now().AddDate(0, 0, 1))
		}
	}

	// Its panel was never saved.
	s, r, _ := backupServer(t)
	r.repos[remote] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 60, 1)}
	if text := connect(s, s3Config()); !strings.Contains(text, "Nothing is deleted until you say so") {
		t.Errorf("setup says %q", text)
	}
	if of := s.backups(t, "").Places[1]; !of.AsksRetention || of.ExpiryError == "" {
		t.Errorf("before the first night: %+v", of)
	}
	connect(s, s3Config()) // to correct something
	nights(s, r)
	if n := count(r.repos[remote], "shop.test"); n != 60 {
		t.Errorf("%d of 60 are left", n)
	}
	config := s3Config()
	config.AppendOnly = true
	if text := connect(s, config); text != "" {
		t.Errorf("append-only: %q", text)
	}

	// This server has a number already, for example because of a full disk.
	s, r, _ = backupServer(t)
	if err := s.SetRetention(t.Context(), forDays(7), quiet); err != nil {
		t.Fatal(err)
	}
	r.repos[remote] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 60, 1)}
	// That is about its own backups. It is no answer for these, and neither is one for this server alone.
	waits := func(when, text string) {
		t.Helper()
		if !strings.Contains(text, "Nothing is deleted until you say so") {
			t.Errorf("%s: the setup says %q", when, text)
		}
		nights(s, r)
		if n := count(r.repos[remote], "shop.test"); n != 60 {
			t.Fatalf("%s: %d of 60 are left", when, n)
		}
		if of := s.backups(t, "").Places; !of[1].AsksRetention || of[0].AsksRetention {
			t.Errorf("%s: %+v", when, of)
		}
	}
	waits("with a number", connect(s, s3Config()))
	if err := s.SetRetention(t.Context(), RetentionChange{Days: times(5), Only: api.BackupLocal}, quiet); err != nil {
		t.Fatal(err)
	}
	waits("with a number for this server alone", connect(s, s3Config()))
	// The server has lost power after the settings were changed and before the rest was recorded.
	if err := s.changeBackupState(func(state *backupState) error { delete(state.Places, api.BackupRemote); return nil }); err != nil {
		t.Fatal(err)
	}
	waits("after a power cut", noRetention)
	if err := s.SetRetention(t.Context(), RetentionChange{Weeks: times(8)}, quiet); err == nil {
		t.Error("weeks alone were taken for an answer")
	}
	if err := s.SetRetention(t.Context(), RetentionChange{Days: times(9), Only: api.BackupRemote}, quiet); err != nil {
		t.Fatal(err)
	}
	if text := connect(s, s3Config()); !strings.Contains(text, "keeps backups for 9 days, which counts for them as well") {
		t.Errorf("with an answer: %q", text)
	}
	nights(s, r)
	if n := count(r.repos[remote], "shop.test"); n > 10 {
		t.Errorf("with an answer: %d of 60 are left", n)
	}
	if keep := s.backups(t, "").Places[0].Keep.Days; keep != 5 {
		t.Errorf("this server keeps %d days, want 5", keep)
	}

	// The directory of an old disk, with the same machine ID and the old key.
	s, r, _ = backupServer(t)
	s.backUp(t)
	old := r.repos[localAddress]
	r.repos[localAddress] = &fakeRepo{password: old.password, snapshots: append(daily(s, "shop.test", 60, 1), old.snapshots...)}
	made, err := s.SetUpBackups(t.Context(), quiet)
	if err != nil || !strings.Contains(made.Elsewhere, "Nothing is deleted") || made.Kept != "until you say for how long" {
		t.Fatalf("%+v, %v", made, err)
	}
	nights(s, r)
	if n := count(r.repos[localAddress], "shop.test"); n != 60 {
		t.Errorf("old disk: %d of 60 are left", n)
	}
}

// A new password that nobody knows must not be passed off as the previous one.
func TestAStrangePasswordIsNotPutBack(t *testing.T) {
	s, _, m := changedShopWithBackups(t)
	m.users["shop"] = ""
	s.failOnce = true
	s.fail["restart sp-fpm-"] = "broken"
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
	if err == nil || !strings.Contains(err.Error(), "the database user shop had a password of an unusual kind") || !strings.Contains(err.Error(), "New password") {
		t.Errorf("error %v", err)
	}
	// One that could be put back is.
	s, _, m = changedShopWithBackups(t)
	m.users["shop"] = nativeHash("another")
	s.failOnce = true
	s.fail["restart sp-fpm-"] = "broken"
	err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
	if err == nil || strings.Contains(err.Error(), "unusual") || m.users["shop"] != nativeHash("another") {
		t.Errorf("%v, password %q", err, m.users["shop"])
	}
}

// "The newest one" is what somebody wants back who does not say more.
func TestWhichBackupIsTheNewest(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	repo := r.repos[localAddress]
	ordinary := repo.snapshots[0]
	add := func(id, reason, content string, at time.Time) {
		snap := ordinary
		snap.ID, snap.Time, snap.Reason, snap.tags = strings.Repeat(id, 64), at, reason, nil
		if reason != "" {
			snap.tags = []string{"reason=" + reason}
		}
		snap.files = map[string]string{}
		for name, old := range ordinary.files {
			snap.files[name] = old
		}
		snap.files["/files/public/index.html"] = content
		repo.snapshots = append(repo.snapshots, snap)
	}
	add("b", api.BackupBeforeRestore, "hacked", s.now().Add(time.Hour))
	add("c", "", "from the future", s.now().AddDate(1, 0, 0))
	s.setClock(r, s.now().Add(2*time.Hour))
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	var said []string
	if _, err := s.RestoreAll(t.Context(), "", func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if got := s.read("/var/www/a.test/public/index.html"); got != "one" {
		t.Errorf("restored %q", got)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "cccccccc") || !strings.Contains(text, "in the future") {
		t.Errorf("said %s", text)
	}
	// Its ID still brings it.
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Snapshot: "bbbb", WithoutBackup: true})
	if got := s.read("/var/www/a.test/public/index.html"); got != "hacked" {
		t.Errorf("restored %q", got)
	}
	// A bad one is better than none.
	repo.snapshots = slices.DeleteFunc(repo.snapshots, func(snap fakeSnapshot) bool { return snap.ID[0] != 'b' })
	said = nil
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "made before a restore") {
		t.Errorf("said %s", text)
	}
}

// The way out of a backup that will never succeed is in the message.
func TestAFailedBackupTellsHowToGoOnWithoutIt(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	r.fail["backup "+localAddress] = "Fatal: disk error"
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Files: true}, quiet)
	if err == nil || !strings.Contains(err.Error(), "--files --no-safety-backup") {
		t.Errorf("restore: %v", err)
	}
	s.fail["last-backup"] = "simple-panel backup run: disk error"
	err = s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{}, quiet)
	if err == nil || !strings.Contains(err.Error(), "sudo simple-panel site delete a.test --without-backup") {
		t.Errorf("deletion: %v", err)
	}
}

// Somebody has typed the key of an earlier server into the file.
func TestTheKeyInTheFileMayBeTyped(t *testing.T) {
	s, _, _ := backupServer(t)
	s.write(localKeyPath, " "+strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s.read(localKeyPath)), "-", " "))+"\n")
	s.backUp(t)
}

// The last backup of a site goes to both places at once. Its dumps still fit on the disk, but
// a local backup would then leave too little free.
func TestDumpsThatOnlyFitForTheRemotePlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, _ := backupServer(t)
		remote := s.remote(t)
		var free atomic.Uint64
		free.Store(6 * gigabyte)
		s.space = func(string) (uint64, uint64, error) { return free.Load(), 100 * gigabyte, nil }
		dumps := 0
		s.context = func(ctx context.Context, c sysrun.Cmd) {
			if c.Path == mariadbDump {
				dumps++
				free.Store(3 * gigabyte)
				time.Sleep(5 * time.Second) // so that somebody looks at the space
			}
		}
		s.hang = func(line string) bool { return dumps == 1 && strings.HasPrefix(line, mariadbDump) }
		if err := s.RunBackup(t.Context(), domain(t, "a.test"), api.BackupBeforeDeletion, quiet); err != nil {
			t.Errorf("error %v", err)
		}
		if count(r.repos[remote], "a.test") != 1 || count(r.repos[localAddress], "a.test") != 0 {
			t.Errorf("remote %q, local %q", hosts(r.repos[remote]), hosts(r.repos[localAddress]))
		}
		if of := s.backups(t, "a.test").Places[0].Site; of == nil || !strings.Contains(of.Error, "free") {
			t.Errorf("the panel says about the local place: %+v", of)
		}
	})
}

// prunes returns the options of the prunes in a place since the last reset.
func (s *server) prunes(address string) (all []string) {
	for _, line := range s.lines() {
		if _, options, ok := strings.Cut(line, " prune "); ok && strings.Contains(line, " -r "+address+" ") {
			all = append(all, options)
		}
	}
	return all
}

// A prune copies what is still needed out of files that also have something else, and deletes
// those only at its end. On a small disk that must not take what is left for the sites.
func TestAPruneLeavesTheReserveFree(t *testing.T) {
	s, _, _ := backupServer(t)
	remote := s.remote(t)
	free := uint64(7 * gigabyte) // 5 are the reserve
	s.space = func(string) (uint64, uint64, error) { return free, 100 * gigabyte, nil }
	const limited = "--max-unused 10% --max-repack-size 2147483648"
	s.reset()
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
		t.Fatal(err)
	}
	if got := s.prunes(localAddress); !slices.Equal(got, []string{"--max-unused unlimited", limited}) {
		t.Errorf("retention: %q", got)
	}
	again := func(place string) []string {
		t.Helper()
		if err := s.changeBackupState(func(state *backupState) error {
			state.place(place).Pruned = s.now().AddDate(0, 0, -2)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		s.reset()
		s.backUp(t)
		return s.prunes(map[string]string{api.BackupLocal: localAddress, api.BackupRemote: remote}[place])
	}
	if got := again(api.BackupLocal); !slices.Equal(got, []string{limited}) {
		t.Errorf("at night: %q", got)
	}
	// What is copied in the remote place needs no room here.
	if got := again(api.BackupRemote); !slices.Equal(got, []string{"--max-unused 10%"}) {
		t.Errorf("remote: %q", got)
	}
	// Next to nothing above the reserve.
	free = 5*gigabyte + 10<<20
	if got := again(api.BackupLocal); !slices.Equal(got, []string{"--max-unused unlimited"}) {
		t.Errorf("at night without room: %q", got)
	}
	s.reset()
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
		t.Fatal(err)
	}
	if got := s.prunes(localAddress); !slices.Equal(got, []string{"--max-unused unlimited"}) {
		t.Errorf("retention without room: %q", got)
	}
}

// The first upload to a new place is cut off by the limit. Nothing was ever pruned there.
func TestTheFirstUnfinishedUploadIsNotPrunedEither(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	if err := s.changeBackupState(func(state *backupState) error {
		state.place(api.BackupRemote).Sites["a.test"] = siteBackupState{Slow: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	began := s.now()
	for night, want := range []int{0, 0, 0, 0, 0, 0, 0, 1} {
		s.setClock(r, began.AddDate(0, 0, night))
		s.reset()
		if err := s.expire(t.Context(), repos[1], s.now(), quiet); err != nil {
			t.Fatal(err)
		}
		if got := len(s.prunes(remote)); got != want {
			t.Errorf("night %d: %d prunes, want %d", night, got, want)
		}
	}
}

// restic refuses every backup next to a lock that it cannot read.
func TestADamagedLock(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	damaged := fakeLock{Damaged: true}
	s.backUp(t)
	r.repos[localAddress].locks = []fakeLock{damaged}
	s.backUp(t) // nobody else uses that place
	if left := r.repos[localAddress].locks; len(left) > 0 {
		t.Errorf("local locks %+v", left)
	}

	r.repos[remote].locks = []fakeLock{{Time: s.now(), Hostname: r.hostname}, damaged}
	err := s.RunBackups(t.Context(), quiet)
	if err == nil || !strings.Contains(err.Error(), "cannot be read") || !strings.Contains(err.Error(), "sudo simple-panel backup unlock") || strings.Contains(err.Error(), "days ago") {
		t.Errorf("error %v", err)
	}
	if len(r.repos[remote].locks) != 2 {
		t.Error("it may be that of somebody else, but was removed")
	}
	var said []string
	if err := s.Unlock(t.Context(), api.BackupRemote, false, func(line string) { said = append(said, line) }); err != nil || len(r.repos[remote].locks) != 0 {
		t.Errorf("unlock: %v, %d left, said %q", err, len(r.repos[remote].locks), said)
	}
	s.backUp(t)
}

// Root gives the server another name.
func TestLocksOfARenamedServerAreItsOwn(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	s.backUp(t)
	r.repos[remote].locks = []fakeLock{{Time: s.now(), Exclusive: true, Hostname: r.hostname}}
	s.write("/etc/hostname", "renamed\n")
	s.backUp(t)
	if len(r.repos[remote].locks) > 0 {
		t.Error("the lock is still there")
	}
}

// The commands by hand in the docs give this file to restic, which takes the key as it is.
func TestTheSetupWritesATypedKeyInItsProperForm(t *testing.T) {
	s, _, _ := backupServer(t)
	key := s.read(localKeyPath)
	s.write(localKeyPath, " "+strings.ToLower(strings.ReplaceAll(key, "-", " ")))
	if made, err := s.SetUpBackups(t.Context(), quiet); err != nil || made.Key+"\n" != key {
		t.Errorf("%+v, %v", made, err)
	}
	if got := s.read(localKeyPath); got != key || s.mode(localKeyPath) != 0o600 {
		t.Errorf("the file has %q, mode %v", got, s.mode(localKeyPath))
	}
}

// closesOutput imitates a disk that only reports with the last step that it did not take a file.
type closesOutput struct{ *server }

func (r closesOutput) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	res, err := r.server.Run(ctx, c)
	if f, ok := c.Stdout.(*os.File); ok {
		err = errors.Join(err, f.Close()) // so that the next Close fails
	}
	return res, err
}

func TestNoBackupOfThePanelWithoutItsWholeDatabase(t *testing.T) {
	s, r, _ := backupServer(t)
	s.write(PanelDatabase, "")
	s.write("/etc/passwd", s.read("/etc/passwd")+"simple-panel:x:990:990::/:/usr/sbin/nologin\n")
	s.write("/etc/group", s.read("/etc/group")+"simple-panel:x:990:\n")
	panels := func() int { return strings.Count(strings.Join(hosts(r.repos[localAddress]), " ")+" ", panelHost+" ") }
	before := panels()
	s.Agent.run = closesOutput{s}
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "its database could not be copied") || panels() != before {
		t.Errorf("%v, %d backups of the panel, %d before", err, panels(), before)
	}
	s.Agent.run = s
	if err := s.RunBackups(t.Context(), quiet); err != nil || panels() != before+1 {
		t.Errorf("on a disk that works: %v, %d backups of the panel, %d before", err, panels(), before)
	}
}
