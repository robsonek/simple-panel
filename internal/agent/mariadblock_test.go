package agent

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// neededBy fails if somebody could restart MariaDB in this moment.
func (s *server) neededBy(what string) {
	s.t.Helper()
	release, busy, err := s.holdMariaDB(s.t.Context())
	if release != nil {
		release()
		s.t.Errorf("MariaDB can be restarted during %s", what)
	} else if err != nil || busy == "" {
		s.t.Errorf("%s: %q, %v", what, busy, err)
	}
}

// notUsable fails if a backup or a restore could begin to use MariaDB in this moment.
func (s *server) notUsable(when string) {
	s.t.Helper()
	release, err := s.useMariaDB(s.t.Context(), time.Millisecond)
	if err == nil {
		release()
		s.t.Errorf("a backup can begin to use MariaDB %s", when)
		return
	}
	wantError(s.t, err, rpc.CodeConflict, "MariaDB is being restarted or updated")
}

func TestNobodyRestartsMariaDBDuringADumpOrARestore(t *testing.T) {
	s, _, _ := backupServer(t)
	asked := 0
	dump, sql := s.mariadbDump, s.mariadb
	s.mariadbDump = func(args []string) (string, error) {
		asked++
		s.neededBy("a dump")
		return dump(args)
	}
	s.backUp(t)
	if asked == 0 {
		t.Fatal("nothing was dumped")
	}
	// The files go to the storage without MariaDB.
	restic := s.restic
	s.restic = func(c sysruntest.Call) (sysrun.Result, error) {
		if slices.Contains(c.Args, "backup") {
			if release, what, err := s.holdMariaDB(t.Context()); err != nil || what != "" {
				t.Errorf("MariaDB cannot be restarted while files are saved: %q, %v", what, err)
			} else {
				release()
			}
		}
		return restic(c)
	}
	s.backUp(t)
	s.restic, asked = restic, 0
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "CREATE DATABASE") || strings.Contains(statements, "RENAME TABLE") {
			asked++
			s.neededBy("a restore")
		}
		return sql(statements)
	}
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true, WithoutBackup: true}, quiet); err != nil || asked == 0 {
		t.Errorf("%v, asked %d times", err, asked)
	}
	if release, what, err := s.holdMariaDB(t.Context()); err != nil || what != "" {
		t.Errorf("afterwards: %q, %v", what, err)
	} else {
		release()
	}
}

// Whoever finds nothing at work must not be surprised by what begins right after that.
func TestNothingBeginsWhileMariaDBIsRestarted(t *testing.T) {
	instantChecks(t)
	s, r, _ := backupServer(t)
	s.running[mariadbService] = true
	restarted := false
	s.before = func(line string) {
		if line == systemctl+" restart "+mariadbService {
			restarted = true
			s.notUsable("while it is restarted")
			// A backup waits, and does not dump half a database.
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			if err := s.RunBackup(ctx, domain(t, "a.test"), "", quiet); err == nil {
				t.Error("a backup has not waited")
			}
		}
	}
	if err := s.restartOf(api.ServiceRef{Name: api.ServiceMariaDB}); err != nil || !restarted {
		t.Fatalf("restarted: %v, %v", restarted, err)
	}
	s.before = nil
	if repo := r.repos[localAddress]; repo != nil && len(repo.snapshots) > 0 {
		t.Errorf("%d snapshots", len(repo.snapshots))
	}
	s.backUp(t)
}

// The refresh after an upgrade comes back for it.
func TestTheRefreshLeavesMariaDBToARestore(t *testing.T) {
	s := busyServer(t)
	release, err := s.useMariaDB(t.Context(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	did, reported := s.refresh()
	if slices.Contains(did, "try-restart mariadb.service") || !slices.Contains(did, "try-restart nginx.service") || !slices.Contains(did, armed) || !strings.Contains(strings.Join(reported, "\n"), "now: a backup, a restore") {
		t.Errorf("did %q, reported %q", did, reported)
	}
	release()
	if did, _ = s.refresh(); !slices.Contains(did, "try-restart mariadb.service") {
		t.Errorf("did %q", did)
	}
}

func TestNothingBeginsWhileMariaDBIsUpdated(t *testing.T) {
	s := newUpdates(t)
	mariadb := apt.Update{Name: "mariadb-server", From: "12.3.1", To: "12.3.2", Source: "mariadb"}
	s.pending.Updates = append(s.pending.Updates, mariadb)
	s.first = slices.Clone(s.pending.Updates)
	installed := 0
	s.upgrade = func(context.Context) error { installed++; s.notUsable("while its packages are installed"); return nil }
	if _, err := s.install(updateA, "mariadb"); err != nil || installed != 1 || !slices.Contains(s.listed, mariadb) {
		t.Errorf("%v, installed %d times, allowed %+v", err, installed, s.listed)
	}
	// It begins during the download, after the first look.
	s.pending.Updates = slices.Clone(s.first)
	s.write(dpkgStatus, "again")
	upgrade := s.packages.upgrade
	s.packages.upgrade = func(ctx context.Context, r sysrun.Runner, p rpc.Progress, updates, listed []apt.Update, remember func([]string) error) error {
		release, err := s.useMariaDB(ctx, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		return upgrade(ctx, r, p, updates, listed, remember)
	}
	_, err := s.install(updateB, "mariadb")
	if wantError(t, err, rpc.CodeFailed, "which needs MariaDB"); installed != 1 {
		t.Errorf("installed %d times", installed)
	}
	s.packages.upgrade = upgrade

	// Others do without the lock, and so must not bring its packages.
	s.upgrade = func(context.Context) error {
		if release, err := s.useMariaDB(t.Context(), time.Second); err != nil {
			t.Error(err)
		} else {
			release()
		}
		return nil
	}
	if _, err := s.install(updateA+"2", "nginx"); err != nil || slices.Contains(s.listed, mariadb) || len(s.listed) != len(s.first)-1 {
		t.Errorf("%v, allowed %+v", err, s.listed)
	}
	// A repair of its packages needs the lock as well.
	s.unfinished = []string{"mariadb-server"}
	finish := s.packages.finish
	s.packages.finish = func(ctx context.Context, r sysrun.Runner, p rpc.Progress, listed []apt.Update) error {
		s.notUsable("while its packages are repaired")
		return finish(ctx, r, p, listed)
	}
	if _, err := s.install(updateB + "2"); err != nil {
		t.Error(err)
	}
}

// The lock is that of apt and dpkg, and must survive that a page looks at it.
func TestNoPackageManagerBegins(t *testing.T) {
	s := newServer(t)
	if err := os.MkdirAll(s.at("/var/lib/dpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := New(s.Fake)
	a.root = s.root
	release, err := a.holdPackages()
	if err != nil || release == nil {
		t.Fatalf("%v", err)
	}
	for range 2 {
		if locked, err := a.isLocked(packageLocks[0]); err != nil || !locked {
			t.Errorf("locked: %v, %v", locked, err)
		}
	}
	if again, err := a.holdPackages(); err != nil || again != nil {
		t.Errorf("held twice: %v", err)
	}
	release()
	if locked, err := a.isLocked(packageLocks[0]); err != nil || locked {
		t.Errorf("after the release: %v, %v", locked, err)
	}
}
