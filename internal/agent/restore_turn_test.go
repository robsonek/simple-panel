package agent

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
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
}

// If the agent stops, what it has started goes on, and the answer says so.
func TestAStoppedAgentTellsWhatGoesOn(t *testing.T) {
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
}

// While undoing waits for its turn, the site is still a mixture. An operation that gets the
// turn first must not start it.
func TestNobodyChangesASiteWhileItsUndoWaits(t *testing.T) {
	s, m, before := interruptedRestore(t)
	release, err := s.acquire(t.Context(), changeLock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() { done <- s.finishRestores(t.Context()) }()
	time.Sleep(300 * time.Millisecond)
	_, err = s.applySite(t.Context(), phpSite(t, "a.test"), quiet)
	wantErr(t, err, rpc.CodeConflict)
	_, err = s.resetDatabasePassword(t.Context(), dbRef(t, "a.test", "shop"), quiet)
	wantErr(t, err, rpc.CodeConflict)
	release()
	if err := <-done; err != nil {
		t.Error(err)
	}
	putBackAgain(t, "after the wait", s, m, before)
}

// A deletion settles its site next to the loop that settles another one.
func TestTwoSitesAreSettledAtOnce(t *testing.T) {
	s, m, before := interruptedRestore(t)
	other := phpSite(t, "b.test")
	s.apply(other)
	before = siteContent(t, s, m)
	before = strings.Replace(before, "/var/www/a.test/public/index.html: one", "/var/www/a.test/public/index.html: two", 1)
	if err := s.beginJournal(&restoreJournal{Site: other.Domain, Phase: phaseReplacing}); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	begun := false
	s.before = func(line string) {
		// The first one has its turn and has stopped the site.
		if !begun && strings.Contains(line, "mariadb") {
			begun = true
			go func() { second <- s.finishUnlessRunning(t.Context(), other.Domain) }()
			time.Sleep(300 * time.Millisecond)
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
	for _, spec := range []api.SiteSpec{phpSite(t, "a.test"), other} {
		if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("%s: %+v", spec.Domain, state)
		}
	}
}

// Undoing needs the database and its user.
func TestNoDatabaseIsDeletedBeforeTheUndo(t *testing.T) {
	s, m, before := interruptedRestore(t)
	_, err := s.dropDatabase(t.Context(), dbRef(t, "a.test", "shop"), quiet)
	wantErr(t, err, rpc.CodeConflict)
	putBackAgain(t, "after the refusal", s, m, before)
	if _, err := s.dropDatabase(t.Context(), dbRef(t, "a.test", "shop"), quiet); err != nil || m.tables["shop"] != nil {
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
	if err := s.beginJournal(&restoreJournal{Site: spec.Domain, Phase: phaseReplacing}); err != nil {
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
	s.removePackages = func(context.Context, sysrun.Runner, rpc.Progress, ...string) error {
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
	if d := time.Since(began); d > 2*restoreTurn {
		t.Errorf("it has waited %s", d)
	}
	if lines := s.lines(); len(lines) > 0 || s.read("/var/www/a.test/public/index.html") != before {
		t.Errorf("something was done: %q", lines)
	}
	release()
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), NoWait: true})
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
