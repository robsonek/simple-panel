package agent

import (
	"context"
	"errors"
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
	release, busy, err := s.holdDatabases(s.t.Context())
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
			if release, what, err := s.holdDatabases(t.Context()); err != nil || what != "" {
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
	if release, what, err := s.holdDatabases(t.Context()); err != nil || what != "" {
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
	// Like package apt: it looks, downloads, waits for another package manager, and installs.
	works := func(ctx context.Context, r apt.Runner, listed []apt.Update) error {
		var touched []string
		for _, u := range listed {
			touched = append(touched, u.Name)
		}
		for _, args := range [][]string{{"-s", "install"}, {"install", "--download-only"}, {"install", "busy"}, {"install"}} {
			c := sysrun.Cmd{Path: "/usr/bin/apt-get", Args: args}
			var err error
			if apt.Changes(c) {
				_, err = r.Change(ctx, c, touched)
			} else {
				_, err = r.Run(ctx, c)
			}
			if err != nil {
				return err
			}
			if s.free(); args[len(args)-1] == "busy" {
				continue // and waits, without the lock
			}
		}
		return nil
	}
	upgrade, finish := s.packages.upgrade, s.packages.finish
	s.packages.upgrade = func(ctx context.Context, r apt.Runner, p rpc.Progress, updates, listed []apt.Update, remember func([]string) error) error {
		if err := works(ctx, r, listed); err != nil {
			return err
		}
		return upgrade(ctx, r, p, updates, listed, remember)
	}
	s.packages.finish = func(ctx context.Context, r apt.Runner, p rpc.Progress, listed []apt.Update) error {
		return errors.Join(works(ctx, r, listed), finish(ctx, r, p, listed))
	}
	installed := 0
	s.before = func(line string) {
		switch line {
		case "/usr/bin/apt-get install", "/usr/bin/apt-get install busy":
			installed++
			s.notUsable("while its packages are installed")
		case "/usr/bin/apt-get -s install", "/usr/bin/apt-get install --download-only":
			s.free()
		}
	}
	if _, err := s.install(updateA, "mariadb"); err != nil || installed != 2 || !slices.Contains(s.listed, mariadb) {
		t.Errorf("%v, installed %d times, allowed %+v", err, installed, s.listed)
	}
	// A repair of its packages needs the lock as well.
	s.unfinished, installed = []string{"mariadb-server"}, 0
	if _, err := s.install(updateB); err != nil || installed != 2 {
		t.Errorf("%v, installed %d times", err, installed)
	}

	// A backup begins during the download, after the first look.
	s.pending.Updates, installed = slices.Clone(s.first), 0
	s.write(dpkgStatus, "again")
	var release func()
	s.before = func(line string) {
		if line == "/usr/bin/apt-get install --download-only" {
			var err error
			if release, err = s.useMariaDB(t.Context(), time.Second); err != nil {
				t.Fatal(err)
			}
		}
		if line == "/usr/bin/apt-get install" {
			installed++
		}
	}
	_, err := s.install(updateA+"2", "mariadb")
	if wantError(t, err, rpc.CodeFailed, "MariaDB is needed right now"); installed != 0 || release == nil {
		t.Errorf("installed %d times", installed)
	}

	// Others do without the lock, and so must not bring its packages.
	s.before = nil
	s.packages.upgrade = upgrade
	if _, err := s.install(updateB+"2", "nginx"); err != nil || slices.Contains(s.listed, mariadb) || len(s.listed) != len(s.first)-1 {
		t.Errorf("%v, allowed %+v", err, s.listed)
	}
	release()
}

// free fails if something holds the lock of MariaDB alone.
func (s *server) free() {
	s.t.Helper()
	release, err := s.useMariaDB(s.t.Context(), time.Millisecond)
	if err != nil {
		s.t.Errorf("a backup has to wait: %v", err)
		return
	}
	release()
}

// Apt and dpkg finish what is half installed, whatever they are asked for.
func TestPHPDoesNotRestartMariaDBDuringADump(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	s.packages.unfinished = func(context.Context, sysrun.Runner) ([]string, error) { return []string{"mariadb-server"}, nil }
	release, err := s.useMariaDB(t.Context(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.installPHP(t.Context(), phpVersion(t, "8.2"), quiet)
	wantError(t, err, rpc.CodeConflict, "MariaDB is needed right now")
	_, err = s.removePHP(t.Context(), phpVersion(t, "8.2"), quiet)
	if wantError(t, err, rpc.CodeConflict, "MariaDB is needed right now"); slices.ContainsFunc(f.did, func(did string) bool { return strings.HasPrefix(did, "install") || strings.HasPrefix(did, "remove") }) {
		t.Errorf("did %q", f.did)
	}
	release()
	install := s.install
	s.Agent.install = func(ctx context.Context, r apt.Runner, p rpc.Progress, names ...string) error {
		s.before = func(line string) {
			if line == "/usr/bin/apt-get install" {
				s.notUsable("while PHP is installed")
			}
		}
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install"}})
		return errors.Join(err, install(ctx, r, p, names...))
	}
	if _, err := s.installPHP(t.Context(), phpVersion(t, "8.2"), quiet); err != nil {
		t.Error(err)
	}
	s.before = nil
	// Without that, a dump keeps nobody from installing PHP.
	s.packages.unfinished = func(context.Context, sysrun.Runner) ([]string, error) { return []string{"other"}, nil }
	s.Agent.install = install
	if release, err = s.useMariaDB(t.Context(), time.Second); err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := s.installPHP(t.Context(), phpVersion(t, "8.4"), quiet); err != nil {
		t.Error(err)
	}
}

// Nothing of such a site needs MariaDB.
func TestABackupWithoutDatabasesDoesNotWaitForMariaDB(t *testing.T) {
	s, r, _ := backupServer(t)
	s.apply(staticSite(t, "static.test"))
	release, what, err := s.holdDatabases(t.Context())
	if err != nil || what != "" {
		t.Fatal(what, err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.RunBackup(ctx, domain(t, "static.test"), "", quiet); err != nil || len(r.repos[localAddress].snapshots) != 1 {
		t.Errorf("a static site: %v", err)
	}
	short, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if err := s.RunBackup(short, domain(t, "a.test"), "", quiet); err == nil {
		t.Error("a site with a database has not waited")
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

// Whatever apt is asked for, it finishes what is half installed first. To add a repository and to
// renew its key can install gnupg.
func TestEveryChangeOfPackagesSparesMariaDB(t *testing.T) {
	setUp := func(t *testing.T) (s *updateServer, change func(ctx context.Context, r apt.Runner) error, asked *int) {
		s = newUpdates(t)
		asked = new(int)
		s.unfinished = []string{"mariadb-server"}
		s.before = func(line string) {
			if strings.HasPrefix(line, "/usr/bin/dpkg --configure") {
				*asked++
				s.notUsable("while dpkg works")
			}
		}
		return s, func(ctx context.Context, r apt.Runner) error {
			_, err := r.Change(ctx, sysrun.Cmd{Path: "/usr/bin/dpkg", Args: []string{"--configure", "-a"}}, nil)
			return err
		}, asked
	}
	t.Run("the repository of PHP", func(t *testing.T) {
		s, change, asked := setUp(t)
		s.Agent.install = func(context.Context, apt.Runner, rpc.Progress, ...string) error { return nil }
		s.ensureRepo = func(ctx context.Context, r apt.Runner, _ apt.Repo, _ rpc.Progress) error { return change(ctx, r) }
		release, err := s.useMariaDB(t.Context(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.installPHP(t.Context(), phpVersion(t, "8.2"), quiet)
		if wantError(t, err, rpc.CodeConflict, "MariaDB is needed right now"); *asked > 0 {
			t.Error("dpkg has worked during a dump")
		}
		release()
		if _, err := s.installPHP(t.Context(), phpVersion(t, "8.2"), quiet); err != nil || *asked == 0 {
			t.Errorf("%v, asked %d times", err, *asked)
		}
	})
	t.Run("the keys", func(t *testing.T) {
		s, change, asked := setUp(t)
		renewed := 0
		s.packages.renew = func(ctx context.Context, r apt.Runner, _ apt.Repo, _ rpc.Progress) (apt.Key, error) {
			renewed++
			return apt.Key{}, change(ctx, r)
		}
		release, err := s.useMariaDB(t.Context(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.tendUpdates(t.Context()); err != nil || *asked > 0 || renewed == 0 {
			t.Errorf("during a dump: %v, dpkg has worked %d times", err, *asked)
		}
		// Nothing is wrong with the repository, and it is soon tried again.
		record, err := s.loadUpdates()
		if err != nil || len(record.KeyProblems) > 0 || !record.Keys.IsZero() || record.Tried.IsZero() {
			t.Errorf("%+v, %v", record, err)
		}
		release()
		if err := s.tendUpdates(t.Context()); err != nil || *asked == 0 {
			t.Errorf("%v, asked %d times", err, *asked)
		}
	})
	// The plan can also have MariaDB although nothing of it is half installed.
	s, _, _ := setUp(t)
	s.unfinished = nil
	release, err := s.useMariaDB(t.Context(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	install := sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install", "x"}}
	if _, err := s.packageRunner().Change(t.Context(), install, []string{"x", "mariadb-server"}); err == nil {
		t.Error("MariaDB is updated during a dump")
	}
	if _, err := s.packageRunner().Change(t.Context(), install, []string{"x"}); err != nil {
		t.Errorf("other packages: %v", err)
	}
	// Whoever does not say that it changes something is not trusted either.
	s.unfinished = []string{"mariadb-server"}
	if _, err := s.packageRunner().Run(t.Context(), install); err == nil {
		t.Error("a change that is called something else")
	}
}

func TestWhichPackagesAreOfMariaDB(t *testing.T) {
	for name, want := range map[string]bool{
		"mariadb-server": true, "mariadb-plugin-columnstore": true, "mariadb-common": true, "libmariadb3": true, "galera-4": true, "mysql-common": true, "libmysqlclient18": true,
		"nginx": false, "php8.4-mysql": false, "default-mysql-client": false, "python3-pymysql": false,
	} {
		if got := ofMariaDB(name); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
