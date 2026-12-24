package agent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// These tests interleave two operations by hand: the second one runs at the worst moment of
// the first. Backups and restores take hours, so everything can happen meanwhile.

// meanwhile runs f once, right before a program that has all of these words in its call.
func (s *server) meanwhile(f func(), words ...string) (ran *bool) {
	ran = new(bool)
	s.before = func(line string) {
		if *ran || slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(line, word) }) {
			return
		}
		*ran = true
		f()
	}
	return ran
}

// ask is an operation as the agent runs it for the web process, with its locks.
func ask[Req, Resp any](s *server, h func(context.Context, Req, func(string)) (Resp, error), req Req) error {
	release, err := s.acquireWithin(s.t.Context(), changeLock, time.Second)
	if err != nil {
		return err
	}
	defer release()
	_, err = h(s.t.Context(), req, quiet)
	return err
}

func (s *server) newDB(site, name, user string) error {
	return ask(s, func(ctx context.Context, req api.DBCreate, p func(string)) (api.DBSecret, error) {
		return s.createDatabase(ctx, req, p)
	}, api.DBCreate{Site: domain(s.t, site), Name: dbName(s.t, name), User: dbName(s.t, user)})
}

func (s *server) dropDB(site, name string) error {
	dbs, err := s.loadDatabases()
	if err != nil {
		return err
	}
	return ask(s, func(ctx context.Context, req api.DBDrop, p func(string)) (struct{}, error) {
		return s.dropDatabase(ctx, req, p)
	}, api.DBDrop{Site: domain(s.t, site), Name: dbName(s.t, name), ID: dbs.Databases[name].ID})
}

// lostDatabase is a server whose site a.test had the database shop at its last backup, and
// has deleted it since. b.test is another site.
func lostDatabase(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	s, r, m := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	s.backUp(t)
	if err := s.dropDB("a.test", "shop"); err != nil {
		t.Fatal(err)
	}
	return s, r, m
}

// While a.test is restored, b.test wants the name of a database that a.test had.
func TestARestoreReservesItsDatabases(t *testing.T) {
	s, _, m := lostDatabase(t)
	ran := s.meanwhile(func() {
		for _, name := range [][2]string{{"shop", "other"}, {"other", "shop"}} {
			if err := s.newDB("b.test", name[0], name[1]); err == nil || !strings.Contains(err.Error(), "a.test") || !strings.Contains(err.Error(), "restore") {
				t.Errorf("the database %s with the user %s: %v", name[0], name[1], err)
			}
		}
		if err := s.newDB("b.test", "free", "free"); err != nil {
			t.Errorf("another name: %v", err)
		}
	}, " dump ", "/databases/shop.sql")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if !*ran || s.recorded(t, "shop").Site != domain(t, "a.test") || m.tables["shop"]["orders"] != "one" {
		t.Errorf("ran %v, record %+v, tables %v", *ran, s.recorded(t, "shop"), m.tables)
	}
	// The names are free again after the end, whatever that was.
	s.before = nil
	if err := s.dropDB("a.test", "shop"); err != nil {
		t.Fatal(err)
	}
	m.fail = "CREATE PROCEDURE p"
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet); err == nil {
		t.Fatal("no error")
	}
	m.fail = ""
	if err := s.newDB("b.test", "shop", "shop"); err != nil {
		t.Errorf("after a restore that has failed: %v", err)
	}
}

// takeOver gives a database to another site behind the back of a restore, as somebody could
// who edits the record or uses an earlier version of the panel.
func (s *server) takeOver(m *mariaServer, name, site string) {
	dbs, err := s.loadDatabases()
	if err != nil {
		s.t.Fatal(err)
	}
	dbs.Databases[name] = database{Site: domain(s.t, site), User: dbName(s.t, name), ID: "of-" + site, Complete: true}
	if err := s.saveDatabases(dbs); err != nil {
		s.t.Fatal(err)
	}
	if m.tables[name] == nil {
		m.tables[name] = map[string]string{}
	}
	m.tables[name]["theirs"] = "theirs"
}

// Even if somebody has the name nevertheless, nothing of him changes, and nothing of the site.
func TestARestoreLeavesTheDatabaseOfAnotherSiteAlone(t *testing.T) {
	for _, o := range []RestoreOptions{{}, {Files: true}} {
		s, _, m := backupServer(t)
		s.apply(staticSite(t, "b.test"))
		s.backUp(t)
		s.write("/var/www/a.test/public/index.html", "two")
		if !o.Files {
			if err := s.dropDB("a.test", "shop"); err != nil {
				t.Fatal(err)
			}
		}
		words := []string{" dump ", "--archive"}
		ran := s.meanwhile(func() { s.takeOver(m, "shop", "b.test") }, words...)
		users := func() string { return m.users["shop"] }
		var before string
		s.context = func(_ context.Context, c sysrun.Cmd) {
			if *ran && before == "" {
				before = users()
			}
		}
		o.Site, o.WithoutBackup = domain(t, "a.test"), true
		err := s.Restore(t.Context(), o, quiet)
		if err == nil || !strings.Contains(err.Error(), "b.test") {
			t.Errorf("%+v: error %v", o, err)
		}
		of := s.recorded(t, "shop")
		if !*ran || of.Site != domain(t, "b.test") || of.ID != "of-b.test" || of.Passwords != 0 || m.tables["shop"]["theirs"] != "theirs" || users() != before {
			t.Errorf("%+v: ran %v, record %+v, tables %v", o, *ran, of, m.tables)
		}
		if got := s.read("/var/www/a.test/public/index.html"); got != "two" {
			t.Errorf("%+v: the site has %q", o, got)
		}
	}
}

// Its own site cannot delete a database either that a restore is about to replace.
func TestADatabaseStaysDuringARestore(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	ran := s.meanwhile(func() {
		if err := s.dropDB("a.test", "shop"); err == nil || !strings.Contains(err.Error(), "restore") {
			t.Errorf("deletion: %v", err)
		}
	}, " dump ", "--archive")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if !*ran {
		t.Error("nothing was tried")
	}
}

// Both sites had a database of this name, one after the other, and both are restored at once.
func TestTwoRestoresOfTheSameName(t *testing.T) {
	s, r, m := lostDatabase(t)
	if err := s.newDB("b.test", "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	m.tables["shop"]["orders"] = "of b.test"
	s.setClock(r, s.now().Add(time.Hour))
	s.backUp(t)
	if err := s.dropDB("b.test", "shop"); err != nil {
		t.Fatal(err)
	}
	// The newest backup of a.test does not have it any more.
	first := r.repos[localAddress].snapshots[0].ID
	var other error
	ran := s.meanwhile(func() {
		other = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "b.test"), WithoutBackup: true}, quiet)
	}, " dump ", "/databases/shop.sql")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Snapshot: first, WithoutBackup: true})
	if !*ran || other == nil || !strings.Contains(other.Error(), "a.test") {
		t.Errorf("ran %v, the second restore: %v", *ran, other)
	}
	if s.recorded(t, "shop").Site != domain(t, "a.test") || m.tables["shop"]["orders"] != "one" {
		t.Errorf("record %+v, tables %v", s.recorded(t, "shop"), m.tables)
	}
}

// The server loses power in the middle of a restore, and before that is undone, the name
// belongs to somebody else.
func TestUndoingLeavesTheDatabaseOfAnotherSiteAlone(t *testing.T) {
	s, _, m := lostDatabase(t)
	s.before = func(line string) {
		if strings.Contains(line, "sync --file-system") && m.tables["shop"] != nil {
			panic(cutOff{})
		}
	}
	if !crash(func() {
		s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
	}) {
		t.Fatal("not cut off")
	}
	s.before = nil
	afterCrash(s)
	s.takeOver(m, "shop", "b.test")
	if err := s.finishRestores(t.Context()); err != nil {
		t.Error(err)
	}
	if of := s.recorded(t, "shop"); of.Site != domain(t, "b.test") || m.tables["shop"]["theirs"] != "theirs" {
		t.Errorf("record %+v, tables %v", of, m.tables)
	}
	if err := s.checkRestored(t.Context(), domain(t, "a.test")); err != nil {
		t.Errorf("not undone: %v", err)
	}
}

// "restore --all" takes hours. Somebody creates one of the missing sites by hand meanwhile.
func TestRestoreAllLeavesANewSiteAlone(t *testing.T) {
	s, _, _ := backupServer(t)
	s.apply(staticSite(t, "c.test"))
	s.write("/var/www/c.test/public/index.html", "old")
	s.backUp(t)
	for _, name := range []string{"a.test", "c.test"} {
		if err := s.DeleteSite(t.Context(), domain(t, name), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	ran := s.meanwhile(func() {
		s.apply(staticSite(t, "c.test"))
		s.write("/var/www/c.test/public/index.html", "new")
	}, " dump ", "--archive")
	restored, err := s.RestoreAll(t.Context(), "", quiet)
	if err != nil || !*ran || len(restored) != 1 {
		t.Errorf("restored %v, %v", restored, err)
	}
	if got := s.read("/var/www/c.test/public/index.html"); got != "new" {
		t.Errorf("the site that somebody has just created has %q", got)
	}
}

func otherPlace() RemoteConfig {
	config := s3Config()
	config.S3.Prefix = "another"
	return config
}

// Root sets up another remote place while a site is backed up to the present one.
func TestTheRemotePlaceStaysWhileSomethingUsesIt(t *testing.T) {
	s, r, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	setUp := func(when string) {
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace(), Create: true}, quiet); err == nil || !strings.Contains(err.Error(), "running") {
			t.Errorf("%s: %v", when, err)
		}
	}
	r.during = func() { r.during = nil; setUp("during the backup of a site") }
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Fatal(err)
	}
	ran := s.meanwhile(func() { setUp("during a restore") }, " dump ", "--archive")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if !*ran {
		t.Error("nothing was tried")
	}
	s.before = nil
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace(), Create: true}, quiet); err != nil {
		t.Errorf("after that: %v", err)
	}
	if list := s.backups(t, "a.test"); slices.ContainsFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == api.BackupRemote }) {
		t.Errorf("the new place shows the backups of the old one: %+v", list.Snapshots)
	}
}

// Whatever comes late says nothing about the repository that is there now.
func TestALateResultIsNotRecorded(t *testing.T) {
	s, _, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	old := repos[1]
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace(), Create: true}, quiet); err != nil {
		t.Fatal(err)
	}
	s.recordSiteBackup(old, domain(t, "a.test"), nil, "late")
	s.addSnapshot(old, snapshot{ID: strings.Repeat("e", 64), Host: "a.test", Time: s.now()})
	s.refreshSnapshots(t.Context(), old)
	s.tendRepository(t.Context(), old, true, s.now(), quiet)
	list := s.backups(t, "a.test")
	if remote := list.Places[1]; remote.Site != nil || !remote.Checked.IsZero() {
		t.Errorf("the new place has the state %+v, %+v", remote, remote.Site)
	}
	for _, snap := range list.Snapshots {
		if snap.Place == api.BackupRemote {
			t.Errorf("the new place shows %+v", snap)
		}
	}
}

// The notes about incomplete snapshots are about a repository, wherever that is used.
func TestNotesStayWithTheirRepository(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	s.backUp(t)
	good := r.repos[remote].snapshots[0]
	// A backup in the first repository breaks and is killed, so only the note tells.
	s.setClock(r, s.now().Add(time.Hour))
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.changeSuspects(repos[1], func(all []suspect) []suspect { return append(all, suspect{"a.test", s.now()}) }); err != nil {
		t.Fatal(err)
	}
	bad := madeAt("a.test", "", s.now().Add(time.Second))
	r.repos[remote].snapshots = append(r.repos[remote].snapshots, bad)

	// The other one has a good backup from after that.
	s.setClock(r, s.now().Add(time.Hour))
	other := otherPlace().Address()
	fine := madeAt("a.test", "", s.now())
	r.repos[other] = &fakeRepo{password: r.repos[remote].password, snapshots: []fakeSnapshot{fine}}
	ids := func() (all []string) {
		t.Helper()
		site := domain(t, "a.test")
		snaps, err := s.Snapshots(t.Context(), &site, api.BackupRemote)
		if err != nil {
			t.Fatal(err)
		}
		for _, snap := range snaps {
			all = append(all, snap.ID)
		}
		return all
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace()}, quiet); err != nil {
		t.Fatal(err)
	}
	if got := ids(); !slices.Equal(got, []string{fine.ID}) {
		t.Errorf("in the other repository: %q", got)
	}
	s.backUp(t)
	if got := ids(); !slices.Contains(got, fine.ID) || len(got) != 2 {
		t.Errorf("a note about one repository has taken a backup from another: %q", got)
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err != nil {
		t.Fatal(err)
	}
	if got := ids(); !slices.Equal(got, []string{good.ID}) {
		t.Errorf("back in the first one: %q, want only %s", got, good.ID)
	}
}

// Another repository lies where the known one was, for example from an old disk.
func TestAnotherRepositoryInTheSamePlace(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	key := r.repos[localAddress].password
	r.repos[localAddress] = &fakeRepo{password: key, snapshots: []fakeSnapshot{madeAt("old.test", "", s.now().AddDate(0, 0, -3))}}
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "sudo simple-panel setup") {
		t.Errorf("error %v", err)
	}
	if _, err := s.SetUpBackups(t.Context(), quiet); err != nil {
		t.Fatal(err)
	}
	list := s.backups(t, "")
	if len(list.Deleted) != 1 || list.Deleted[0].Domain != domain(t, "old.test") || !list.Places[0].LastSuccess.IsZero() {
		t.Errorf("after the setup: %+v", list)
	}
	s.backUp(t)
}

// The list for the panel is read from the repository, and written later.
func TestTheListMissesNothingThatHappensMeanwhile(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	local := repos[0]
	listed := func() (ids []string) {
		for _, snap := range s.backups(t, "a.test").Snapshots {
			ids = append(ids, snap.ID)
		}
		slices.Sort(ids)
		return ids
	}
	there := func() (ids []string) {
		for _, snap := range r.repos[localAddress].snapshots {
			if snap.host == "a.test" {
				ids = append(ids, snap.ID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	once := func(f func()) {
		r.listed = func() { r.listed = nil; f() }
	}
	once(func() {
		if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
			t.Error(err)
		}
	})
	if _, err := s.refreshSnapshots(t.Context(), local); err != nil {
		t.Fatal(err)
	}
	if got, want := listed(), there(); !slices.Equal(got, want) || len(got) != 2 {
		t.Errorf("after a backup in between: %q, the repository has %q", got, want)
	}
	// Nobody can delete anything while it is read, but right after that.
	found, err := s.contentsOf(t.Context(), local, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.forget(t.Context(), local, there()[:1]); err != nil {
		t.Fatal(err)
	}
	if stale, err := s.changeList(local, found.changes, func([]snapshot) []snapshot { return found.good }); err != nil || !stale {
		t.Errorf("what was read before a deletion is written after it: %v", err)
	}
	if got, want := listed(), there(); !slices.Equal(got, want) || len(got) != 1 {
		t.Errorf("after a deletion in between: %q, the repository has %q", got, want)
	}
	// It is in the repository before it is in the list, so it must not be there twice.
	r.during = nil
	if err := s.addSnapshot(local, snapshot{ID: there()[0], Host: "a.test", Time: s.now()}); err != nil {
		t.Fatal(err)
	}
	if got := listed(); len(got) != 1 {
		t.Errorf("twice in the list: %q", got)
	}
}

// Somebody looks for the newest backup in the moment in which one breaks. Its snapshot is in
// what he has read, and the mark comes only after that.
func TestABrokenBackupIsNeverTheNewestOne(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	good := r.repos[localAddress].snapshots[0].ID
	s.setClock(r, s.now().Add(time.Hour))
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	local := repos[0]
	if _, err := s.probe(t.Context(), local); err != nil {
		t.Fatal(err)
	}
	inner := s.restic
	s.restic = func(c sysruntest.Call) (sysrun.Result, error) {
		if !slices.Contains(c.Args, "snapshots") {
			return inner(c)
		}
		s.restic = inner
		// Its snapshot is there, but not yet its mark.
		bad := madeAt("a.test", "", s.now())
		r.repos[localAddress].snapshots = append(r.repos[localAddress].snapshots, bad)
		res, err := inner(c)
		if err := s.discard(t.Context(), local, bad.ID); err != nil {
			t.Error(err)
		}
		return res, err
	}
	snaps, err := s.snapshotsIn(t.Context(), local, "a.test")
	if err != nil || len(snaps) != 1 || snaps[0].ID != good {
		t.Errorf("snapshots %+v, %v", snaps, err)
	}
}

// A site is created and backed up while the backup of everything runs.
func TestTheStateOfANewSiteStays(t *testing.T) {
	s, r, _ := backupServer(t)
	r.during = func() {
		r.during = nil
		s.apply(staticSite(t, "new.test"))
		if err := s.RunBackup(t.Context(), domain(t, "new.test"), "", quiet); err != nil {
			t.Error(err)
		}
	}
	s.backUp(t)
	if site := s.backups(t, "new.test").Places[0].Site; site == nil || site.LastSuccess.IsZero() {
		t.Errorf("the panel has forgotten the backup of the new site: %+v", site)
	}
}

// Between the look at the databases of a site and their dump, one is deleted, and another site
// takes its name. Its data must not get into the backup of the first site.
func TestABackupHasNoDatabaseOfAnotherSite(t *testing.T) {
	s, r, m := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	ran := s.meanwhile(func() {
		if err := s.dropDB("a.test", "shop"); err != nil {
			t.Error(err)
		}
		if err := s.newDB("b.test", "shop", "shop"); err != nil {
			t.Error(err)
		}
		m.tables["shop"]["orders"] = "secrets of b.test"
	}, mariadbDump, " shop")
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Fatal(err)
	}
	snap := r.repos[localAddress].snapshots[0]
	for path, content := range snap.files {
		if strings.Contains(content, "secrets of b.test") {
			t.Errorf("%s of a.test has the data of b.test", path)
		}
	}
	if !*ran || strings.Contains(snap.files["/site.json"], `"shop"`) {
		t.Errorf("ran %v, record %s", *ran, snap.files["/site.json"])
	}
}

// Root sees that something is wrong and has the backups kept for longer, while the nightly run
// is about to delete some.
func TestALongerRetentionCountsAtOnce(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	repo.snapshots = daily(s, "a.test", 40, 1)
	r.listed = func() {
		r.listed = nil
		if err := s.writeFile(file{path: retentionPath, data: []byte("60\n"), mode: 0o600}); err != nil {
			t.Error(err)
		}
	}
	s.backUp(t)
	if n := count(repo, "a.test"); n != 41 {
		t.Errorf("%d backups are left, want all 41", n)
	}
	// And the command waits for a deletion that has begun by the previous rule.
	release, err := s.acquire(t.Context(), expiryLock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := s.SetRetention(ctx, 90, quiet); err == nil || strings.TrimSpace(s.read(retentionPath)) != "60" {
		t.Errorf("error %v, %s days", err, s.read(retentionPath))
	}
	release()
}
