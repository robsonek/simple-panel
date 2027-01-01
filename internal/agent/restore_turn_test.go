package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// These tests are about who may do something to a site while it is restored, and about
// restores for which nobody waits any more.

func restoreRequest(t *testing.T) api.BackupRestore {
	return api.BackupRestore{Site: domain(t, "a.test"), Place: api.BackupLocal, Snapshot: strings.Repeat("ab", 32), Files: true, Databases: true}
}

func (s *server) startedCommand() bool {
	return slices.ContainsFunc(s.lines(), func(line string) bool { return strings.HasPrefix(line, systemdRun) })
}

// A restore that waits for its turn does not begin for a client that has given up. It would
// replace what somebody has worked on since then.
func TestARestoreDoesNotBeginWithoutItsClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
		if err != nil {
			t.Fatal(err)
		}
		client, leave := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer leave()
		s.reset()
		_, err = s.restoreBackup(rpc.Attached(t.Context(), client), restoreRequest(t), quiet)
		wantErr(t, err, rpc.CodeNotStarted)
		if s.startedCommand() {
			t.Error("the restore was started")
		}
		release()

		// The command takes the lock itself.
		free := false
		s.before = func(line string) {
			if strings.HasPrefix(line, systemdRun) {
				release, err := s.acquireWithin(t.Context(), siteLock(domain(t, "a.test")), time.Millisecond)
				if free = err == nil; free {
					release()
				}
			}
		}
		if _, err := s.restoreBackup(rpc.Attached(t.Context(), t.Context()), restoreRequest(t), quiet); err != nil || !free {
			t.Errorf("with a client: %v, the command could take the lock: %v", err, free)
		}
	})
}

// If the agent stops, what it has started goes on, and the answer says so.
func TestAStoppedAgentTellsWhatGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for want, do := range map[string]func(*server, context.Context) error{
			"The agent was stopped, but the restore goes on.": func(s *server, ctx context.Context) error {
				_, err := s.restoreBackup(ctx, restoreRequest(t), quiet)
				return err
			},
			"the site was not deleted, because that was stopped. Its last backup goes on.": func(s *server, ctx context.Context) error {
				_, err := s.deleteSite(ctx, api.SiteRef{Domain: domain(t, "a.test")}, quiet)
				return err
			},
		} {
			s, _, _ := backupServer(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			s.hang = func(line string) bool {
				if !strings.HasPrefix(line, systemdRun) {
					return false
				}
				stop()
				return true
			}
			err := do(s, ctx)
			wantErr(t, err, rpc.CodeFailed)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("error %v, want %q", err, want)
			}
			if ok, err := s.exists(specPath(domain(t, "a.test"))); !ok || err != nil {
				t.Errorf("the site is gone: %v", err)
			}
		}
	})
}

// While undoing waits for its turn, the site is still a mixture. An operation that gets the
// turn first must not start it.
func TestNobodyChangesASiteWhileItsUndoWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, m, before := interruptedRestore(t)
		release, err := s.acquire(t.Context(), changeLock)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error)
		go func() { done <- s.finishRestores(t.Context()) }()
		synctest.Wait()
		_, err = s.applySite(t.Context(), phpSite(t, "a.test"), quiet)
		wantErr(t, err, rpc.CodeConflict)
		_, err = s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
		wantErr(t, err, rpc.CodeConflict)
		release()
		if err := <-done; err != nil {
			t.Error(err)
		}
		putBackAgain(t, "after the wait", s, m, before)
	})
}

// A deletion settles its site next to the loop that settles another one.
func TestTwoSitesAreSettledAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, m, before := interruptedRestore(t)
		other := phpSite(t, "b.test")
		s.apply(other)
		if err := s.beginJournal(t.Context(), &restoreJournal{Site: other.Domain, Phase: phaseReplacing}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		second := make(chan error, 1)
		begun := false
		s.before = func(line string) {
			// The first one has its turn and has stopped the site.
			if !begun && strings.Contains(line, "mariadb") {
				begun = true
				go func() { second <- s.finishUnlessRunning(t.Context(), other.Domain) }()
				synctest.Wait()
			}
		}
		if err := s.finishUnlessRunning(t.Context(), domain(t, "a.test")); err != nil {
			t.Error(err)
		}
		if !begun {
			t.Fatal("the second one has not begun")
		}
		if err := <-second; err != nil {
			t.Error(err)
		}
		if after := siteContent(t, s, m); after != before {
			t.Errorf("before\n%s\nafter\n%s", before, after)
		}
		for _, spec := range []api.SiteSpec{phpSite(t, "a.test"), other} {
			if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
				t.Errorf("%s: %+v", spec.Domain, state)
			}
		}
	})
}

// Undoing needs the database and its user.
func TestNoDatabaseIsDeletedBeforeTheUndo(t *testing.T) {
	s, m, before := interruptedRestore(t)
	_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	wantErr(t, err, rpc.CodeConflict)
	putBackAgain(t, "after the refusal", s, m, before)
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil || m.tables["shop"] != nil {
		t.Errorf("after the undo: %v, %v", err, m.tables)
	}
}

// A site that a restore creates may go again, and with it a certificate for it.
func TestNoCertificateForASiteThatIsRestored(t *testing.T) {
	s, _, _ := backupServer(t)
	s.lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no DNS in this test") }
	spec := phpSite(t, "a.test")
	spec.TLS.Mode = api.TLSLetsEncrypt
	s.apply(spec)
	if err := s.beginJournal(t.Context(), &restoreJournal{Site: spec.Domain, Phase: phaseReplacing}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	before := s.snapshot()
	_, err := s.issueTLS(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
	wantError(t, err, rpc.CodeConflict, "a restore of a.test has not ended")
	_, err = s.uploadTLS(t.Context(), api.TLSUpload{Domain: spec.Domain, Certificate: "x", Key: "x"}, quiet)
	wantError(t, err, rpc.CodeConflict, "a restore of a.test has not ended")
	if !maps.Equal(before, s.snapshot()) {
		t.Error("something was changed")
	}
}

// A mixture is no backup. As the newest one, it would be what the next restore takes.
func TestNoBackupOfAMixture(t *testing.T) {
	s, m, before := interruptedRestore(t)
	err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet)
	wantErr(t, err, rpc.CodeConflict)
	putBackAgain(t, "after the refusal", s, m, before)
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Error(err)
	}
}

// Somebody drops all tables right before they are to move, for example over SSH.
func TestUndoingKnowsWhatWasThereAtTheMove(t *testing.T) {
	s, m, _ := changedShop(t)
	dropped := false
	m.during = func(statement string) error {
		if !dropped && strings.HasPrefix(statement, "KILL CONNECTION USER") {
			dropped = true
			clear(m.tables["shop"])
		}
		return nil
	}
	s.fail[restartPHP], s.failOnce = "no", true
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet); err == nil || !dropped {
		t.Fatalf("dropped %v, error %v", dropped, err)
	}
	if got := s.read("/var/www/a.test/public/index.html"); got != "two" || len(m.tables["shop"]) > 0 {
		t.Errorf("the previous file %q runs with the tables of the backup: %v", got, m.tables["shop"])
	}
}

// Between the check and the end of the removal, no restore may create a site that uses the
// version.
func TestNothingElseChangesWhilePHPIsRemoved(t *testing.T) {
	s := newServer(t)
	fakePackages(s)
	alone := false
	s.removePackages = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
		release, err := s.acquireWithin(t.Context(), changeLock, time.Millisecond)
		if alone = err != nil; !alone {
			release()
		}
		return nil
	}
	if _, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), quiet); err != nil {
		t.Error(err)
	}
	if !alone {
		t.Error("something else could change the server")
	}
}

// Right after an upgrade, nginx may have the main configuration of the version before. A
// virtual host of this version does not work with it.
func TestRestoreNeedsTheConfigurationOfThisVersion(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	conf := s.read(nginxConf)
	s.write(nginxConf, strings.Replace(conf, "zone=site_requests:", "zone=another:", 1))
	before := s.snapshot()
	s.reset()
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet)
	wantError(t, err, rpc.CodeConflict, "nginx still has the configuration of an earlier version")
	if slices.ContainsFunc(s.lines(), func(line string) bool {
		return strings.Contains(line, " backup ") || strings.Contains(line, "systemctl stop")
	}) || !maps.Equal(before, s.snapshot()) {
		t.Errorf("something was done: %q", s.lines())
	}
	s.write(nginxConf, conf)
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test")})
}

// A later version may add a restriction for visitors. Without it, the site would be open.
func TestSettingsOfALaterVersionAreNotDropped(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	for _, snap := range r.repos[localAddress].snapshots {
		if record, ok := snap.files[sandboxRecord]; ok {
			snap.files[sandboxRecord] = strings.Replace(record, `"Access": {`, `"Access": {"MembersOnly": true,`, 1)
			if snap.files[sandboxRecord] == record {
				t.Fatal("the record was not changed")
			}
		}
	}
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet)
	wantError(t, err, rpc.CodeConflict, "MembersOnly")
	wantError(t, err, rpc.CodeConflict, "update the panel first")
}

// The command that the agent has started does not wait once more, and changes nothing if
// something else was faster.
func TestARestoreWithoutWaitingIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := changedShop(t)
		release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
		if err != nil {
			t.Fatal(err)
		}
		before := s.read("/var/www/a.test/public/index.html")
		s.reset()
		began := time.Now()
		err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), NoWait: true}, quiet)
		wantError(t, err, rpc.CodeConflict, "is still running")
		if d := time.Since(began); d > 10*time.Second {
			t.Errorf("it has waited %s", d)
		}
		if lines := s.lines(); len(lines) > 0 || s.read("/var/www/a.test/public/index.html") != before {
			t.Errorf("something was done: %q", lines)
		}
		release()
		s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), NoWait: true})
	})
}

// Nobody may wait for the end of a restore, so the panel can ask for the outcome.
func TestTheLastRestoreIsKnown(t *testing.T) {
	s, m, _ := changedShop(t)
	last := func() *api.BackupRestored {
		t.Helper()
		if s.backups(t, "").LastRestore != nil {
			t.Error("the page about all sites has the restore of one")
		}
		return s.backups(t, "a.test").LastRestore
	}
	if got := last(); got != nil {
		t.Errorf("before the first one: %+v", got)
	}
	began := s.now()
	s.before = func(line string) {
		if strings.Contains(line, restartPHP) {
			list := s.backups(t, "a.test")
			if !list.Running || list.LastRestore == nil || !list.LastRestore.Began.Equal(began) || !list.LastRestore.Ended.IsZero() {
				t.Errorf("while it runs: %v %+v", list.Running, list.LastRestore)
			}
		}
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test")})
	s.before = nil
	if got := last(); got == nil || got.Ended.IsZero() || got.Error != "" {
		t.Errorf("after a success: %+v", got)
	}

	m.fail = "CREATE PROCEDURE p"
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet); err == nil {
		t.Fatal("no error")
	}
	m.fail = ""
	if got := last(); got == nil || got.Ended.IsZero() || !strings.Contains(got.Error, "The site is as it was before") {
		t.Errorf("after a failure: %+v", got)
	}

	s.before = func(line string) {
		if strings.Contains(line, restartPHP) {
			panic(cutOff{})
		}
	}
	crash(func() { s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}) })
	s.before = nil
	afterCrash(s)
	if list := s.backups(t, "a.test"); list.Running || list.LastRestore == nil || !list.LastRestore.Ended.IsZero() {
		t.Errorf("cut off: %v %+v", list.Running, list.LastRestore)
	}
	if err := s.finishRestores(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := last(); got == nil || got.Ended.IsZero() || !strings.HasPrefix(got.Error, "it was cut off. The site is as it was before") {
		t.Errorf("after the undo: %+v", got)
	}

	// Another site may get the name.
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	s.apply(phpSite(t, "a.test"))
	if got := last(); got != nil {
		t.Errorf("a new site has the restore of the one before: %+v", got)
	}
}

// aptIsBusy makes apt refuse its first attempt, because another package operation works.
// began gets a value when that has happened.
func aptIsBusy(s *server) (began chan struct{}) {
	began = make(chan struct{}, 1)
	s.dpkg = "installed php8.5-fpm\n"
	attempts := 0
	s.removePackages = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
		if attempts++; attempts > 1 {
			return nil
		}
		began <- struct{}{}
		return fmt.Errorf("remove php8.5-fpm: %w", apt.ErrLocked)
	}
	return began
}

// Waiting for another package operation can take minutes. Backups, restores and deletions go
// on meanwhile. So the check whether a site uses the version has to be made again.
func TestNothingWaitsForAptWithTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		began := aptIsBusy(s)
		var said []string
		done := make(chan error, 1)
		go func() {
			_, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), func(line string) { said = append(said, line) })
			done <- err
		}()
		<-began
		synctest.Wait()
		release, err := s.acquireWithin(t.Context(), changeLock, time.Millisecond)
		if err != nil {
			t.Fatalf("nothing else can change the server: %v, %v", err, <-done)
		}
		spec := phpSite(t, "a.test")
		spec.PHP.Version = phpVersion(t, "8.5").Version
		release() // s.apply takes it itself, long before the next attempt
		s.apply(spec)
		wantError(t, <-done, rpc.CodeConflict, "PHP 8.5 is used by a.test")
		if n := len(said) - len(slices.Compact(slices.Sorted(slices.Values(said)))); n > 0 || !slices.Contains(said, "Waiting for another package operation to finish") {
			t.Errorf("said %q", said)
		}
		if err := s.delete(spec); err != nil {
			t.Fatal(err)
		}
		if _, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), quiet); err != nil {
			t.Error(err)
		}
	})
}

func TestPHPIsNotRemovedWithoutItsClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		began := aptIsBusy(s)
		client, leave := context.WithCancel(t.Context())
		defer leave()
		done := make(chan error, 1)
		go func() {
			_, err := s.removePHP(rpc.Attached(t.Context(), client), phpVersion(t, "8.5"), quiet)
			done <- err
		}()
		<-began
		synctest.Wait()
		leave()
		wantErr(t, <-done, rpc.CodeNotStarted)
	})
}

// The loop may have certbot at work for minutes.
func TestNothingWaitsForCertbotWithTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTLS(t)
		spec := leSite(t, "a.test")
		s.apply(spec)
		s.records["a.test"] = ownAddress
		certbotIsFree, err := s.acquire(t.Context(), certbotLock)
		if err != nil {
			t.Fatal(err)
		}
		client, leave := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer leave()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err = issue(s, rpc.Attached(ctx, client), spec)
		wantErr(t, err, rpc.CodeNotStarted)

		done := make(chan error, 1)
		go func() {
			_, err := issue(s, t.Context(), spec)
			done <- err
		}()
		synctest.Wait()
		release, err := s.acquireWithin(t.Context(), changeLock, 10*time.Second) // each attempt has it for a moment
		if err != nil {
			t.Error("nothing else can change the server")
		} else {
			release()
		}
		certbotIsFree()
		if err := <-done; err != nil {
			t.Error(err)
		}
		s.uses("after the wait", spec, api.TLSLetsEncrypt, true, "a.test")
	})
}

func issue(s *tlsServer, ctx context.Context, spec api.SiteSpec) (struct{}, error) {
	return s.issueTLS(ctx, api.SiteRef{Domain: spec.Domain}, quiet)
}

// A restore fails while MariaDB does not run, and is undone later.
func TestTheOutcomeOfALateUndo(t *testing.T) {
	s, m, before := changedShop(t)
	s.fail[restartPHP], s.failOnce = "no", true
	s.before = func(line string) {
		if strings.Contains(line, restartPHP) {
			m.fail = "KILL CONNECTION USER"
		}
	}
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
	s.before = nil
	if err == nil || !strings.Contains(err.Error(), "could not be put back completely") {
		t.Fatalf("error %v", err)
	}
	if got := s.backups(t, "a.test").LastRestore; got == nil || !strings.Contains(got.Error, "tries that again all the time") {
		t.Errorf("before the undo: %+v", got)
	}
	m.fail = ""
	putBackAgain(t, "later", s, m, before)
	got := s.backups(t, "a.test").LastRestore
	if got == nil || got.Ended.IsZero() || !strings.Contains(got.Error, "PHP-FPM does not start") || !strings.HasSuffix(got.Error, ". The site is as it was before") {
		t.Errorf("after the undo: %+v", got)
	}
}

// Undoing is through, but the process ends while it deletes what is left.
func TestTheOutcomeOfAnUndoThatWasCutOff(t *testing.T) {
	s, m, before := interruptedRestore(t)
	m.during = func(statement string) error {
		if strings.HasPrefix(statement, "DROP DATABASE") {
			panic(cutOff{})
		}
		return nil
	}
	if !crash(func() { s.finishRestores(t.Context()) }) {
		t.Fatal("not cut off")
	}
	m.during = nil
	afterCrash(s)
	if j, err := s.loadJournal(domain(t, "a.test")); err != nil || j == nil || j.Phase != phaseDone {
		t.Fatalf("cut off too early: %+v, %v", j, err)
	}
	putBackAgain(t, "again", s, m, before)
	if got := s.backups(t, "a.test").LastRestore; got == nil || got.Ended.IsZero() || got.Error != "it was cut off. The site is as it was before" {
		t.Errorf("the last restore: %+v", got)
	}
}

// A second restore that never gets its turn says nothing about the one that runs.
func TestTheOutcomeNextToARefusedRestore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, m, before := changedShop(t)
		inner := false
		s.before = func(line string) {
			if !inner && strings.Contains(line, restartPHP) {
				inner = true
				err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), NoWait: true}, quiet)
				wantError(t, err, rpc.CodeConflict, "is still running")
				panic(cutOff{})
			}
		}
		crash(func() { s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}) })
		s.before = nil
		afterCrash(s)
		if got := s.backups(t, "a.test").LastRestore; got == nil || !got.Ended.IsZero() || got.Error != "" {
			t.Errorf("the refusal has replaced it: %+v", got)
		}
		putBackAgain(t, "after the refusal", s, m, before)
		if got := s.backups(t, "a.test").LastRestore; got == nil || got.Error != "it was cut off. The site is as it was before" {
			t.Errorf("the last restore: %+v", got)
		}

		// If something else has the site, the refusal is the news.
		release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), NoWait: true}, quiet)
		wantError(t, err, rpc.CodeConflict, "is still running")
		if got := s.backups(t, "a.test").LastRestore; got == nil || got.Ended.IsZero() || !strings.Contains(got.Error, "is still running") {
			t.Errorf("a refusal: %+v", got)
		}
	})
}

// The panel has said that its page shows the end.
func TestARefusedBackupIsShown(t *testing.T) {
	s, m, before := interruptedRestore(t)
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err == nil {
		t.Fatal("no error")
	}
	if site := s.backups(t, "a.test").Places[0].Site; site == nil || !strings.Contains(site.Error, "a restore of a.test has not ended") {
		t.Errorf("the page shows %+v", site)
	}
	putBackAgain(t, "after the refusal", s, m, before)
	s.backUp(t)
	if site := s.backups(t, "a.test").Places[0].Site; site == nil || site.Error != "" {
		t.Errorf("after a backup: %+v", site)
	}
}

// The beginning of a restore can wait for long, like its other steps, and says so.
func TestTheBeginningOfARestoreSaysThatItWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		release, err := s.acquire(t.Context(), changeLock)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(time.Minute, release)
		said := ""
		j := &restoreJournal{Site: domain(t, "a.test"), Phase: phasePreparing}
		s.write(restoreDir+"/.placeholder", "")
		if err := s.beginJournal(t.Context(), j, nil, nil, func(m string) { said += m }); err != nil || !strings.Contains(said, "Waiting until something else") {
			t.Errorf("%v, said %q", err, said)
		}
	})
}

func siteRestore(t *testing.T, snapshot string) api.SiteRestore {
	return api.SiteRestore{Site: domain(t, "a.test"), Place: api.BackupLocal, Snapshot: snapshot}
}

// The operation for a site that is not on the server is no way to replace one that is.
func TestAMissingSiteIsRestoredFromThePanel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		id := strings.Repeat("ab", 32)
		ask := func() error {
			s.reset()
			_, err := s.restoreMissing(t.Context(), siteRestore(t, id), quiet)
			return err
		}
		wantError(t, ask(), rpc.CodeConflict, "a.test is on this server already, so nothing was restored")
		if s.startedCommand() {
			t.Error("a restore of a site that is there was started")
		}
		if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
		if err := ask(); err != nil {
			t.Fatal(err)
		}
		golden(t, "site-restore.args", []byte(strings.ReplaceAll(s.lines()[len(s.lines())-1], " --", "\n--")+"\n"))
		// The other operation does not create anything, as before.
		s.reset()
		_, err := s.restoreBackup(t.Context(), restoreRequest(t), quiet)
		wantErr(t, err, rpc.CodeConflict)
		if s.startedCommand() {
			t.Error("backup.restore has created a site")
		}

		// Somebody creates the site while the restore waits for its turn.
		release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		s.reset()
		go func() {
			_, err := s.restoreMissing(t.Context(), siteRestore(t, id), quiet)
			done <- err
		}()
		synctest.Wait()
		s.apply(staticSite(t, "a.test"))
		release()
		wantError(t, <-done, rpc.CodeConflict, "a.test is on this server already")
		if s.startedCommand() {
			t.Error("the restore was started for a site that has come back")
		}

		for _, req := range []api.SiteRestore{{Place: "elsewhere", Snapshot: id}, {Place: api.BackupLocal, Snapshot: "latest"}, {Place: api.BackupLocal, Snapshot: "--help" + id[6:]}} {
			req.Site = domain(t, "c.test")
			_, err := s.restoreMissing(t.Context(), req, quiet)
			wantErr(t, err, rpc.CodeInvalid)
		}
	})
}

// What the command of that operation does.
func TestRestoreOnlyIfMissing(t *testing.T) {
	s, r, m := backupServer(t)
	s.backUp(t)
	id := r.repos[localAddress].snapshots[0].ID
	o := RestoreOptions{Site: domain(t, "a.test"), Place: api.BackupLocal, Snapshot: id, OnlyMissing: true, NoWait: true}
	s.write("/var/www/a.test/public/index.html", "newer")
	if err := s.Restore(t.Context(), o, quiet); !errors.Is(err, errPresent) {
		t.Fatalf("a site that is there: %v", err)
	}
	if got := s.read("/var/www/a.test/public/index.html"); got != "newer" {
		t.Errorf("it was changed: %q", got)
	}
	remove := func() {
		t.Helper()
		if err := s.DeleteSite(t.Context(), o.Site, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	remove()

	// Another site has one of the names by now. Nothing is installed or created for the attempt.
	var said []string
	say := func(line string) { said = append(said, line) }
	other := staticSite(t, "b.test")
	other.Aliases = append(other.Aliases, o.Site)
	s.apply(other)
	s.reset()
	wantError(t, s.Restore(t.Context(), o, say), rpc.CodeConflict, "a.test already belongs to the site b.test")
	if slices.ContainsFunc(said, func(line string) bool { return strings.Contains(line, "Undoing") }) {
		t.Errorf("it had begun: %q", said)
	}
	other.Aliases = nil
	s.apply(other)

	said = nil
	if err := s.Restore(t.Context(), o, say); err != nil {
		t.Fatal(err)
	}
	if s.read("/var/www/a.test/public/index.html") != "one" || m.tables["shop"]["orders"] != "one" {
		t.Error("not all of it is back")
	}
	// The newest backup would be the one of the deletion, or of another state than this.
	if !strings.Contains(strings.Join(said, "\n"), "A backup of the site as it is now goes on in the background") {
		t.Errorf("no backup of it: %q", said)
	}
	if strings.Contains(strings.Join(said, "\n"), "offers to use those of the panel") {
		t.Errorf("the panel takes the settings over: %q", said)
	}
}

// Somebody creates a site while its backup is looked for, which can take long. Nothing is wrong with accounts.json then.
func TestARestoreMeetsANewSiteOfTheSameName(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	spec := staticSite(t, "a.test")
	if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	var before map[string]string
	err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, func(line string) {
		if strings.HasPrefix(line, "Using the backup") {
			s.apply(spec)
			s.write("/var/www/a.test/public/index.html", "new")
			before = s.snapshot()
		}
	})
	wantError(t, err, rpc.CodeConflict, "a.test was created in the meantime")
	if before == nil || !maps.Equal(before, s.snapshot()) || s.read("/var/www/a.test/public/index.html") != "new" {
		t.Error("the new site was changed")
	}
}

// Somebody creates a site while MariaDB is restarted, for which a restore waits. The settings of that site are not those
// of the backup.
func TestARestoreThatWaitsForMariaDBFindsANewSite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		s.backUp(t)
		spec := staticSite(t, "a.test")
		if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
		release, err := s.acquire(t.Context(), databaseLock)
		if err != nil {
			t.Fatal(err)
		}
		var created atomic.Bool // the race detector does not know that the restore goes on only after that: the lock is a file
		s.context = func(context.Context, sysrun.Cmd) { created.Load() }
		var said []string
		done := make(chan error, 1)
		go func() {
			done <- s.Restore(t.Context(), RestoreOptions{Site: spec.Domain, Files: true}, func(line string) { said = append(said, line) })
		}()
		synctest.Wait()
		s.apply(spec)
		created.Store(true)
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.Join(said, "\n"), "offers to use those of the panel") {
			t.Errorf("the panel takes settings over that are its own: %q", said)
		}
	})
}

// The panel offers the backup that the command would take.
func TestTheNewestBackupIsSuggested(t *testing.T) {
	s, r, _ := backupServer(t)
	clock := s.now()
	s.now = func() time.Time { return clock }
	r.now = s.now
	if list := s.backups(t, "a.test"); list.Newest != nil {
		t.Errorf("there is none: %+v", list.Newest)
	}
	s.backUp(t)
	good := s.backups(t, "a.test").Snapshots[0]
	clock = clock.Add(time.Hour)
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), api.BackupBeforeRestore, quiet); err != nil {
		t.Fatal(err)
	}
	list := s.backups(t, "a.test")
	if len(list.Snapshots) != 2 || list.Snapshots[0] == good || list.Newest == nil || *list.Newest != good {
		t.Errorf("suggested %+v of %+v", list.Newest, list.Snapshots)
	}
	if list := s.backups(t, ""); list.Newest != nil {
		t.Errorf("of no site: %+v", list.Newest)
	}
}

// A creation that waited while somebody brought the site back must not get to it: the site would
// lose its settings, such as the password in front of it.
func TestACreationDoesNotChangeARestoredSite(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	site := domain(t, "a.test")
	create := api.SiteApply{SiteSpec: staticSite(t, "a.test"), New: true}
	ask := func(req api.SiteApply) error {
		_, err := s.applyRequested(t.Context(), req, quiet)
		return err
	}
	if err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	s.mustRestore(t, RestoreOptions{Site: site})
	before := s.snapshot()
	wantError(t, ask(create), rpc.CodeConflict, "a.test is on this server already, with settings of its own, so it was not created and nothing was changed")
	if !maps.Equal(before, s.snapshot()) {
		t.Error("something was changed nevertheless")
	}
	// Somebody has confirmed that the site is taken over.
	if err := ask(api.SiteApply{SiteSpec: create.SiteSpec}); err != nil {
		t.Errorf("a takeover: %v", err)
	}
	// The same creation again, because the panel does not know how the first one ended.
	if err := ask(create); err != nil {
		t.Errorf("repeated: %v", err)
	}
	// It was cut off, and somebody has corrected the form since then.
	create.Kind, create.PHP = api.KindPHP, phpSite(t, "a.test").PHP
	if err := s.mark(site.String(), markApply); err != nil {
		t.Fatal(err)
	}
	if err := ask(create); err != nil {
		t.Errorf("after a creation that was cut off: %v", err)
	}
	if err := s.delete(create.SiteSpec); err != nil {
		t.Fatal(err)
	}
	if err := ask(create); err != nil {
		t.Errorf("a site that is not there: %v", err)
	}
}

// "Delete it from the panel as well" says that the server does not have the site and that no backup is made.
func TestADeletionDoesNotDeleteWhatHasComeSince(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, o := range map[string]DeleteOptions{"panel": {}, "root": {WithoutBackup: true}} {
			s := newServer(t)
			spec := staticSite(t, "a.test")
			release, err := s.acquire(t.Context(), siteLock(spec.Domain)) // as a restore does
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- s.DeleteSite(t.Context(), spec.Domain, o, quiet) }()
			synctest.Wait()
			s.apply(spec)
			release()
			wantError(t, <-done, rpc.CodeConflict, "a.test has come to this server in the meantime, so nothing was deleted")
			if state := s.status(spec); !state.Exists || state.Deleting || len(state.Drift) > 0 {
				t.Errorf("%s: %+v", name, state)
			}
			if err := s.DeleteSite(t.Context(), domain(t, "b.test"), o, quiet); err != nil {
				t.Errorf("%s: a site that never was there: %v", name, err)
			}
		}
	})
}

// Whoever waits for a site to come back does not wait for backups: that of everything has nothing to do
// with it, and its own one begins once it is back.
func TestWhetherASiteIsBeingRestored(t *testing.T) {
	s, _, _ := backupServer(t)
	look := func(name, site string, running, restoring bool) {
		t.Helper()
		if list := s.backups(t, site); list.Running != running || list.Restoring != restoring {
			t.Errorf("%s: %s: running %v, restoring %v", name, site, list.Running, list.Restoring)
		}
	}
	look("nothing", "a.test", false, false)
	s.shown[backupService] = "ActiveState=active\n"
	look("a backup of everything", "a.test", true, false)
	look("a backup of everything", "gone.test", true, false)
	delete(s.shown, backupService)
	for _, site := range []string{"a.test", "gone.test"} {
		for _, what := range []string{"backup", "last-backup", "restore"} {
			unit := backupUnit(what, domain(t, site))
			s.shown[unit] = "ActiveState=active\n"
			look(what, site, true, what == "restore")
			delete(s.shown, unit)
		}
	}
	// The command of root has no service, and a backup has the same lock.
	for site, want := range map[string]bool{"gone.test": true, "a.test": false} {
		release, err := s.acquire(t.Context(), siteLock(domain(t, site)))
		if err != nil {
			t.Fatal(err)
		}
		look("the lock", site, false, want)
		release()
		look("without the lock", site, false, false)
	}
	// It has created the account already.
	if err := os.MkdirAll(s.at(journalDir(domain(t, "a.test"))), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.saveJournal(&restoreJournal{Site: domain(t, "a.test"), Phase: phasePreparing, Created: true}); err != nil {
		t.Fatal(err)
	}
	look("half of it is there", "a.test", false, true)
}

// A site that never comes back would keep its entry for ever, and a panel that somebody has taken
// over can ask for any number of them.
func TestOldFailuresAreForgotten(t *testing.T) {
	s, _, _ := backupServer(t)
	clock := s.now()
	s.now = func() time.Time { return clock }
	fail := func(name string) {
		t.Helper()
		if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, name), OnlyMissing: true}, quiet); err == nil {
			t.Fatal("no error")
		}
	}
	s.recordRestore(domain(t, "a.test"), siteRestoreState{Began: clock, Ended: clock, Error: "no"}) // a site that is there
	fail("one.test")
	clock = clock.Add(keepFailures)
	fail("two.test")
	clock = clock.Add(time.Second)
	fail("three.test")
	state, err := s.loadBackupState()
	if got := slices.Sorted(maps.Keys(state.Restores)); err != nil || !slices.Equal(got, []string{"a.test", "three.test", "two.test"}) {
		t.Errorf("kept %q, %v", got, err)
	}
}

// If the panel was restarted meanwhile, no job has the reason.
func TestWhyASiteHasNotComeBackIsKnown(t *testing.T) {
	s, _, m := backupServer(t)
	s.backUp(t)
	site := domain(t, "a.test")
	o := RestoreOptions{Site: site, OnlyMissing: true, NoWait: true}
	last := func() *api.BackupRestored { return s.backups(t, "a.test").LastRestore }
	remove := func() {
		t.Helper()
		if err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	remove()
	if got := last(); got != nil {
		t.Errorf("before: %+v", got)
	}
	m.fail = "CREATE PROCEDURE p"
	if err := s.Restore(t.Context(), o, quiet); err == nil {
		t.Fatal("no error")
	}
	m.fail = ""
	if got := last(); got == nil || got.Ended.IsZero() || !strings.Contains(got.Error, "Nothing of the site stays on this server") {
		t.Errorf("after a failure: %+v", got)
	}

	// Another site with this name has nothing to do with it.
	s.apply(staticSite(t, "a.test"))
	if got := last(); got != nil {
		t.Errorf("a new site has it: %+v", got)
	}
	remove()
	if got := last(); got != nil {
		t.Errorf("after its deletion: %+v", got)
	}

	// The command is killed, and the agent undoes what it has done.
	s.killedAt("/usr/bin/sync", func() { s.Restore(t.Context(), o, quiet) })
	if err := s.finishRestores(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := last(); got == nil || got.Error != "it was cut off. Nothing of the site stays on this server" {
		t.Errorf("after the undo: %+v", got)
	}
	s.mustRestore(t, o)
	if got := last(); got == nil || got.Ended.IsZero() || got.Error != "" {
		t.Errorf("after a success: %+v", got)
	}
}
