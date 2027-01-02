package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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

// withoutMariaDB makes a server one that has none yet, on which apt would install it. Its package starts it.
func (s *server) withoutMariaDB() *packages {
	s.t.Helper()
	instantChecks(s.t)
	s.write("/proc/meminfo", "MemTotal: 2015232 kB\n")
	s.write(SetupPath, `{"Finished": true}`)
	s.write("/etc/apt/apt.conf.d/README", "")
	for _, path := range []string{MariaDBConf, mariadbDropIn, mariadbProgram} {
		s.mustDo(s.remove(path))
	}
	s.mustDo(os.RemoveAll(s.at("/etc/mysql")))
	s.mustDo(os.RemoveAll(s.at(mariadbDir)))
	f := fakePackages(s)
	s.ensureRepo = func(_ context.Context, _ apt.Runner, repo apt.Repo, _ rpc.Progress) error {
		f.did = append(f.did, "repository "+repo.Name)
		for _, path := range repo.Files() {
			s.write(path, "x\n")
		}
		return nil
	}
	s.packages.candidates = func(context.Context, sysrun.Runner, apt.Repo, ...string) error { return nil }
	s.packages.removeRepo = func(repo apt.Repo) (err error) {
		for _, path := range repo.Files() {
			err = errors.Join(err, s.remove(path))
		}
		return err
	}
	install := s.installMinimal
	s.installMinimal = func(ctx context.Context, r apt.Runner, p rpc.Progress, names ...string) error {
		if err := install(ctx, r, p, names...); err != nil {
			return err
		}
		if !slices.Contains(names, "mariadb-server") {
			return nil
		}
		s.mariadbStarts()
		s.write(mariadbProgram, "")
		s.write(mariadbDir+"/mysql/db.frm", "")
		s.write("/etc/group", s.read("/etc/group")+"mysql:x:104:\n")
		s.running[mariadbService], s.enabled[mariadbService] = true, true
		s.dpkg += "installed mariadb-server\ninstalled mariadb-client-compat\n"
		return nil
	}
	if s.mariadb == nil {
		s.mariadb = func(string) (string, error) { return "", nil }
	}
	s.reset()
	return f
}

// mariadbStarts looks at what MariaDB reads, and remembers when that was.
func (s *server) mariadbStarts() {
	s.t.Helper()
	if conf := s.read(MariaDBConf); !strings.Contains(conf, "\nbind-address = 127.0.0.1\n") || !strings.Contains(conf, "\nmax_connections = 400\n") || !strings.Contains(s.read(mariadbDropIn), "OOMScoreAdjust") {
		s.t.Errorf("MariaDB starts with\n%s", conf)
	}
	s.mariadbSince(time.Now())
}

func (s *server) mariadbSince(at time.Time) {
	s.shown[mariadbService] = "ExecMainStartTimestamp=" + at.UTC().Format("Mon 2006-01-02 15:04:05.000000 MST") + "\n"
}

func (s *server) wantsMariaDB() error {
	_, err := s.installDatabaseServer(s.t.Context(), api.DBInstall{}, quiet)
	return err
}

func (s *server) hasMariaDB() bool {
	s.t.Helper()
	there, err := s.isInstalled(s.mariadbServer())
	if err != nil {
		s.t.Error(err)
	}
	return there
}

// mariadbLeft is everything of MariaDB that is on a server.
func (s *server) mariadbLeft() string {
	s.t.Helper()
	files := s.snapshot()
	for _, path := range append(apt.MariaDB.Files(), MariaDBConf) {
		if data, err := os.ReadFile(s.at(path)); err == nil {
			files[path] = string(data)
		}
	}
	return fmt.Sprint(files)
}

// mariadbRestarts counts the restarts that the panel has asked for.
func (s *server) mariadbRestarts() (n int) {
	for _, line := range s.lines() {
		if line == systemctl+" restart "+mariadbService {
			n++
		}
	}
	return n
}

func TestInstallMariaDB(t *testing.T) {
	s := newServer(t)
	f := s.withoutMariaDB()
	if s.hasMariaDB() {
		t.Fatal("it is there before")
	}
	install := s.installMinimal
	s.installMinimal = func(ctx context.Context, r apt.Runner, p rpc.Progress, names ...string) error {
		err := install(ctx, r, p, names...)
		if s.hasMariaDB() {
			t.Error("it counts as installed before the installation has ended")
		}
		return err
	}
	if err := s.wantsMariaDB(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"repository mariadb", "install alone mariadb-server mariadb-client-compat"}; !slices.Equal(f.did, want) {
		t.Errorf("did %q", f.did)
	}
	if !s.hasMariaDB() || s.mariadbRestarts() > 0 {
		t.Errorf("there %v, %d restarts", s.hasMariaDB(), s.mariadbRestarts())
	}

	// Once more changes nothing.
	before := s.mariadbLeft()
	f.did = nil
	s.reset()
	if err := s.wantsMariaDB(); err != nil || len(f.did) > 0 || s.mariadbLeft() != before || s.mariadbRestarts() > 0 {
		t.Errorf("again: %v, did %q, %d restarts\n%s\nbefore:\n%s", err, f.did, s.mariadbRestarts(), s.mariadbLeft(), before)
	}

	// It puts right what somebody has done to it.
	delete(s.running, mariadbService)
	delete(s.enabled, mariadbService)
	if err := s.wantsMariaDB(); err != nil || !s.running[mariadbService] || !s.enabled[mariadbService] || s.mariadbRestarts() != 1 {
		t.Errorf("turned off: %v, runs %v, %d restarts", err, s.running[mariadbService], s.mariadbRestarts())
	}
	s.reset()
	s.mariadbSince(time.Now().Add(-time.Hour)) // and its file is from now
	s.write(MariaDBConf, "bind-address = *\n")
	release, err := s.useMariaDB(t.Context(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, s.wantsMariaDB(), rpc.CodeConflict, "MariaDB has to be restarted, but a backup")
	release()
	if s.mariadbRestarts() > 0 {
		t.Error("it was restarted during a backup")
	}
	// What was put off is still to do, although the file is right by now.
	if err := s.wantsMariaDB(); err != nil || s.mariadbRestarts() != 1 || !strings.Contains(s.read(MariaDBConf), "= 127.0.0.1\n") {
		t.Errorf("another file: %v, %d restarts", err, s.mariadbRestarts())
	}
	// Somebody has a mistake in a file of his own. systemd would stop MariaDB first.
	s.reset()
	s.breaks("mariadbd --verbose --help", "unknown variable 'nonsense=1'")
	if err := s.wantsMariaDB(); err == nil || !strings.Contains(err.Error(), "nonsense=1") || s.mariadbRestarts() > 0 {
		t.Errorf("with a mistake: %v, %d restarts", err, s.mariadbRestarts())
	}
}

// The server loses its power before each program that an installation runs, and before each file that it writes.
func TestAnInstallationOfMariaDBThatIsCutOff(t *testing.T) {
	whole := newServer(t)
	whole.withoutMariaDB()
	whole.mustDo(whole.wantsMariaDB())
	want := whole.mariadbLeft()
	for at := 1; ; at++ {
		s := newServer(t)
		s.withoutMariaDB()
		steps, off := 0, false
		gone := errors.New("no power")
		cut := func() bool {
			if steps++; steps >= at {
				off = true
			}
			return off
		}
		s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
			if cut() {
				return gone
			}
			return sysrun.WriteFile(path, data, mode, uid, gid)
		}
		s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
			if !off && strings.Contains(c.Path, "dpkg-query") {
				return s.handle(c)
			}
			if cut() {
				return sysrun.Result{}, gone
			}
			return s.handle(c)
		}
		install, remove := s.installMinimal, s.packages.removeRepo
		s.installMinimal = func(ctx context.Context, r apt.Runner, p rpc.Progress, names ...string) error {
			if cut() {
				return gone
			}
			return install(ctx, r, p, names...)
		}
		s.packages.removeRepo = func(repo apt.Repo) error {
			if off {
				return gone
			}
			return remove(repo)
		}
		s.unlink = func(path string) error {
			if cut() {
				return gone
			}
			return os.Remove(path)
		}
		err := s.wantsMariaDB()
		if !off {
			if err != nil || at < 7 {
				t.Errorf("without a cut: %v after %d steps", err, at)
			}
			return
		}
		if err == nil && !s.hasMariaDB() {
			t.Errorf("cut off at %d: no error", at)
		}
		s.Handle, s.Agent.write, s.unlink = s.handle, sysrun.WriteFile, os.Remove
		s.installMinimal, s.packages.removeRepo = install, remove
		if err := s.wantsMariaDB(); err != nil || !s.hasMariaDB() {
			t.Errorf("cut off at %d, and again: %v", at, err)
		}
		if got := s.mariadbLeft(); got != want {
			t.Errorf("cut off at %d, and again:\n%s\nwant\n%s", at, got, want)
		}
	}
}

func TestMariaDBThatCannotBeInstalled(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare    func(s *server, f *packages)
		code, says string
	}{
		"that of Debian": {func(s *server, _ *packages) { s.dpkg = "installed mariadb-server\n" }, rpc.CodeConflict, "A MariaDB that the panel has not installed"},
		"data without programs": {func(s *server, _ *packages) {
			s.write(mariadbDir+"/mysql/db.frm", "")
		}, rpc.CodeConflict, mariadbDir + "/mysql."},
		"another program": {func(s *server, _ *packages) {
			s.write("/proc/net/tcp", "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n   0: 0100007F:0CEA 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 77 1\n")
		}, rpc.CodeConflict, "Another program listens at port 3306"},
		"no room": {func(s *server, _ *packages) {
			s.space = func(string) (uint64, uint64, error) { return 1 << 30, 20 << 30, nil }
		}, rpc.CodeConflict, "MariaDB was not installed: the disk with /var/lib has only 1.0 GB free"},
		"no network": {func(s *server, _ *packages) {
			s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { return errors.New("no route to host") }
		}, rpc.CodeFailed, "no route to host. Nothing was changed. See whether this server reaches it: curl -I https://dlm.mariadb.com/repo/mariadb-server/12.3/repo/debian/dists/trixie/InRelease"},
		"the packages fail": {func(_ *server, f *packages) { f.fail = errors.New("no space") }, rpc.CodeFailed, "cannot install MariaDB"},
	} {
		s := newServer(t)
		tt.prepare(s, s.withoutMariaDB())
		before := s.mariadbLeft()
		wantError(t, s.wantsMariaDB(), tt.code, tt.says)
		if got := s.mariadbLeft(); got != before || s.hasMariaDB() {
			t.Errorf("%s: this is left: %s\nbefore: %s", name, got, before)
		}
	}
}

// An attempt that came to nothing says nothing about what the owner installs afterwards. But one of an earlier version of the panel goes on.
func TestHisOwnMariaDBAfterAnAttempt(t *testing.T) {
	his := func(s *server) {
		s.write(mariadbProgram, "")
		s.write(mariadbDir+"/mysql/db.frm", "")
		s.running[mariadbService], s.enabled[mariadbService] = true, true
		s.mariadbSince(time.Now().Add(-time.Hour))
		s.dpkg = "installed mariadb-server\ninstalled mariadb-client-compat\n"
	}
	s := newServer(t)
	f := s.withoutMariaDB()
	s.mustDo(s.mark(begunServer(s.mariadbServer()), markApply))
	his(s)
	before := s.mariadbLeft()
	wantError(t, s.wantsMariaDB(), rpc.CodeConflict, "A MariaDB that the panel has not installed")
	if s.mariadbLeft() != before || len(f.did) > 0 || s.hasMariaDB() {
		t.Errorf("something has changed: %q", f.did)
	}

	his(s)
	s.write(MariaDBConf, "# Managed by simple-panel; changes are overwritten.\nmax_connections = 1\n")
	s.write(mariadbDropIn, "# Managed by simple-panel; changes are overwritten.\n")
	if s.RenewFiles(t.Context()); s.hasMariaDB() || !strings.Contains(s.read(MariaDBConf), "= 1\n") {
		t.Error("the look at the files takes it for installed")
	}
	if err := s.wantsMariaDB(); err != nil || !s.hasMariaDB() || !strings.Contains(s.read(MariaDBConf), "max_connections = 400\n") || s.mariadbRestarts() != 1 {
		t.Errorf("an attempt of another version: %v, %d restarts", err, s.mariadbRestarts())
	}
}

// The disk with the databases is not mounted, or somebody has removed them: nothing takes their place.
func TestMariaDBWithoutItsData(t *testing.T) {
	for name, prepare := range map[string]func(s *server){
		"with its packages":    func(*server) {},
		"without its packages": func(s *server) { s.dpkg = "config-files mariadb-server\n" },
		"not ready yet":        func(s *server) { s.mustDo(s.mark(begunServer(s.mariadbServer()), markApply)) },
	} {
		s := newServer(t)
		f := s.withoutMariaDB()
		s.mustDo(s.wantsMariaDB())
		s.write("/etc/mysql/mariadb.conf.d/99-own.cnf", "own\n")
		prepare(s)
		s.mustDo(os.Rename(s.at(mariadbDir), s.at("/elsewhere")))
		before := s.mariadbLeft()
		f.did = nil
		wantError(t, s.wantsMariaDB(), rpc.CodeConflict, "The databases are missing in /var/lib/mysql, so nothing was changed")
		if ok, err := s.exists(mariadbDir); ok || err != nil || len(f.did) > 0 || s.mariadbLeft() != before || s.read("/etc/mysql/mariadb.conf.d/99-own.cnf") != "own\n" {
			t.Errorf("%s: something has changed: did %q, %v", name, f.did, err)
		}
		s.mustDo(os.Rename(s.at("/elsewhere"), s.at(mariadbDir)))
		if err := s.wantsMariaDB(); err != nil || !s.hasMariaDB() {
			t.Errorf("%s, with the disk: %v", name, err)
		}
	}
}

// A server without MariaDB is as usual, and nobody asks or names it. With a database in the record it is not, whatever is missing.
func TestAServerWithoutMariaDB(t *testing.T) {
	says := func(s *server) string {
		t.Helper()
		services, err := s.listServices(t.Context(), struct{}{}, quiet)
		s.mustDo(err)
		files, err := s.serverFiles(t.Context())
		s.mustDo(err)
		repos, err := s.upstream()
		s.mustDo(err)
		used, err := s.diskUsage(t.Context(), api.DiskUsageQuery{}, quiet)
		s.mustDo(err)
		text := fmt.Sprintf("%+v %+v %+v", services, repos, used)
		for _, f := range files {
			text += " " + f.path
		}
		return strings.ToLower(text)
	}
	s := installed(t, phpSite(t, "a.test"))
	s.withoutMariaDB()
	s.mariadb = func(statements string) (string, error) {
		t.Errorf("it is asked %q", statements)
		return "", errors.New("it is not there")
	}
	if got := says(s); strings.Contains(got, "mariadb") {
		t.Errorf("it is named: %s", got)
	}
	if !s.RenewFiles(t.Context()) || s.hasMariaDB() {
		t.Errorf("the look at the files: %+v", s.renewal)
	}
	s.mustDo(s.look())
	s.noteTroubles(t.Context())
	s.ShareConnections(t.Context())
	if s.remoteLooks.isUnknown || len(s.remoteLooks.lasting) > 0 {
		t.Errorf("the access from other addresses: %+v", s.remoteLooks)
	}
	if list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet); err != nil || list.Silent || !slices.Equal(list.NotInstalled, []api.DatabaseKind{api.MariaDB, api.PostgreSQL}) {
		t.Errorf("the list: %+v, %v", list, err)
	}
	_, err := s.createDatabase(t.Context(), api.DBCreate{Site: domain(t, "a.test"), Name: dbName(t, "shop"), User: dbName(t, "shop")}, quiet)
	wantError(t, err, rpc.CodeNoServer, "MariaDB is not installed on this server")
	wantError(t, s.restartOf(api.ServiceRef{Name: api.ServiceMariaDB}), rpc.CodeNoServer, "MariaDB is not installed on this server")

	s.write(databasesPath, `{"Databases": {"shop": {"Site": "a.test", "User": "shop", "ID": "x", "Complete": true}}}`)
	got := says(s)
	for _, want := range []string{"{name:mariadb ", "name:mariadb program:", "name:mariadb time:"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
	// The next setup brings it back, and takes nothing for that of somebody else.
	s.dpkg = "half-configured mariadb-server\n"
	s.write(mariadbDir+"/mysql/db.frm", "")
	s.mariadb = func(string) (string, error) { return "", nil }
	s.mustDo(s.wantsMariaDB())
	if !strings.Contains(s.read(MariaDBConf), "max_connections") {
		t.Error("its file is not back")
	}
}

// It arrives while the agent runs, which has looked at everything without it before.
func TestMariaDBArrivesLater(t *testing.T) {
	s := installed(t, phpSite(t, "a.test"))
	s.withoutMariaDB()
	s.RenewFiles(t.Context())
	s.mustDo(s.wantsMariaDB())
	m := newMariaServer()
	s.mariadb = m.run
	s.createDB(t, "a.test", "shop", "shop")
	s.write(MariaDBConf, "of somebody\n")
	if !s.RenewFiles(t.Context()) || !strings.Contains(s.read(MariaDBConf), "max_connections") {
		t.Errorf("its file is not looked after: %+v", s.renewal)
	}
	release, err := s.useMariaDB(t.Context(), time.Second)
	s.mustDo(err)
	_, err = s.packageRunner().Change(t.Context(), sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install", "x"}}, []string{"mariadb-server"})
	if needed, ok := errors.AsType[databaseNeeded](err); !ok || needed.what == "" {
		t.Errorf("its packages during a dump: %v", err)
	}
	release()
}

// Another server has no MariaDB yet. What the site needs comes first, and if it does not come, nothing has changed.
func TestARestoreInstallsMariaDB(t *testing.T) {
	gone := func(t *testing.T) (*server, *packages, *mariaServer) {
		t.Helper()
		s, _, m := backupServer(t)
		s.backUp(t)
		s.mustDo(s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet))
		f := s.withoutMariaDB()
		m.during = func(statement string) error {
			if !s.running[mariadbService] {
				return errors.New("ERROR 2002 (HY000): Can't connect to local server")
			}
			return nil
		}
		return s, f, m
	}
	s, _, m := gone(t)
	var said []string
	p := func(line string) { said = append(said, line) }
	if _, err := s.RestoreAll(t.Context(), "", p); err != nil || !s.hasMariaDB() || m.tables["shop"]["orders"] != "one" || s.read("/var/www/a.test/public/index.html") != "one" {
		t.Errorf("%v, MariaDB %v, %v\n%s", err, s.hasMariaDB(), m.tables, strings.Join(said, "\n"))
	}
	at := func(part string) int {
		return slices.IndexFunc(said, func(line string) bool { return strings.Contains(line, part) })
	}
	if needs, creates := at("The databases in the backup need MariaDB, which is not on this server yet"), at("Creating the site"); needs < 0 || creates < needs {
		t.Errorf("said %q", said)
	}

	for name, tt := range map[string]struct {
		prepare func(s *server)
		says    string
	}{
		"no network": {func(s *server) {
			s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { return errors.New("no route to host") }
		}, "nothing was restored, because the databases of the site need MariaDB: MariaDB was not installed, because its package repository cannot be used: no route to host"},
		"no room": {func(s *server) {
			s.space = func(string) (uint64, uint64, error) { return 5<<30 + 400<<20, 100 << 30, nil } // 5 GB stay free
		}, "nothing was restored: the disk with /var/lib has only 5.4 GB free and this needs about 600.0 MB"},
	} {
		s, _, _ := gone(t)
		tt.prepare(s)
		before := s.mariadbLeft()
		if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet); err == nil || !strings.Contains(plain(err), tt.says) {
			t.Errorf("%s: %v", name, err)
		}
		if got := s.mariadbLeft(); got != before || s.hasMariaDB() {
			t.Errorf("%s: this is left: %s\nbefore: %s", name, got, before)
		}
		if accts, err := s.loadAccounts(); err != nil || len(accts.Users) > 0 {
			t.Errorf("%s: %v, %v", name, accts, err)
		}
	}

	// A site without databases needs none.
	s, f, _ := gone(t)
	s.apply(staticSite(t, "b.test"))
	s.backUp(t)
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "b.test")}, quiet); err != nil || s.hasMariaDB() || len(f.did) > 0 {
		t.Errorf("a site without databases: %v, did %q", err, f.did)
	}
}

// After a power cut it repairs its data while it starts, which can take minutes. A restart would have it begin again.
func TestMariaDBThatIsStarting(t *testing.T) {
	old := serverAnswers
	serverAnswers = 20 * time.Millisecond
	t.Cleanup(func() { serverAnswers = old })
	s := newServer(t)
	s.withoutMariaDB()
	s.mustDo(s.wantsMariaDB())
	s.reset()
	s.states[mariadbService] = "activating start"
	s.mariadb = func(string) (string, error) { return "", errors.New("ERROR 2002 (HY000)") }
	wantError(t, s.wantsMariaDB(), rpc.CodeConflict, "MariaDB is still starting, which can take minutes")
	s.mariadb = func(string) (string, error) { return "", nil }
	s.mustDo(s.wantsMariaDB())
	if n := s.mariadbRestarts(); n > 0 {
		t.Errorf("%d restarts", n)
	}
	s.states[mariadbService] = "activating auto-restart" // it fails each time
	s.mustDo(s.wantsMariaDB())
	if n := s.mariadbRestarts(); n != 1 {
		t.Errorf("one that fails: %d restarts", n)
	}
}

// MariaDB was started, and its file changes right after that. It has not read it then, also if both are in the same second.
func TestSettingsFromTheSecondOfTheStart(t *testing.T) {
	s := newServer(t)
	s.withoutMariaDB()
	s.mustDo(s.wantsMariaDB())
	began := time.Date(2027, 1, 1, 12, 0, 0, 500_000_000, time.UTC)
	for name, tt := range map[string]struct {
		changed  time.Duration
		state    string
		restarts int
	}{
		"before its start":             {-time.Millisecond, "", 0},
		"after its start":              {time.Millisecond, "", 1},
		"after it, and it is starting": {time.Millisecond, "activating start", 1},
	} {
		s.mariadbSince(began)
		delete(s.states, mariadbService)
		if tt.state != "" {
			s.states[mariadbService] = tt.state
		}
		for _, path := range []string{MariaDBConf, mariadbDropIn} {
			s.mustDo(os.Chtimes(s.at(path), began.Add(tt.changed), began.Add(tt.changed)))
		}
		s.reset()
		if err := s.wantsMariaDB(); err != nil || s.mariadbRestarts() != tt.restarts {
			t.Errorf("%s: %v, %d restarts", name, err, s.mariadbRestarts())
		}
	}
	s.shown[mariadbService] = "ExecMainStartTimestamp=\n"
	if err := s.wantsMariaDB(); err == nil || !strings.Contains(err.Error(), "systemd does not say when it was started") {
		t.Errorf("nobody knows when it was started: %v", err)
	}
}

// A file about databases keeps no update of nginx away, and its damage is said where it matters.
func TestPackagesWithADamagedRecord(t *testing.T) {
	s := newServer(t)
	s.withoutMariaDB()
	s.mustDo(s.wantsMariaDB())
	s.write(databasesPath, `{"Databases": {"shop"`)
	_, err := s.packageRunner().Change(t.Context(), sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install", "nginx"}}, []string{"nginx"})
	s.mustDo(err)
	_, err = s.runnerForPackages(t.Context())
	s.mustDo(err)
	if repos, err := s.upstream(); err != nil || len(repos) != 3 {
		t.Errorf("the sources: %v, %v", repos, err)
	}
	release, err := s.useMariaDB(t.Context(), time.Second)
	s.mustDo(err)
	_, err = s.packageRunner().Change(t.Context(), sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install", "mariadb-server"}}, []string{"mariadb-server"})
	if _, ok := errors.AsType[databaseNeeded](err); !ok {
		t.Errorf("packages of MariaDB during a dump: %v", err)
	}
	release()
	s.mustRemove(MariaDBConf) // now only the record could say that it is installed
	if s.RenewFiles(t.Context()) || !strings.Contains(fmt.Sprintf("%+v", s.renewal), databasesPath) {
		t.Errorf("the look at the files does not say it: %+v", s.renewal)
	}
	if _, err := s.listServices(t.Context(), struct{}{}, quiet); err == nil {
		t.Error("the list of services may lack one, and does not say it")
	}
	if err := s.keepServers(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), databasesPath) {
		t.Errorf("the setup: %v", err)
	}
}

// An installation was cut off once MariaDB ran, and the server has got more memory since. A restore that goes on with it has the lock itself.
func TestARestoreGoesOnWithAnInstallation(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	s.mustDo(s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet))
	s.withoutMariaDB()
	s.mustDo(s.wantsMariaDB())
	s.mustDo(s.mark(begunServer(s.mariadbServer()), markApply))
	s.mariadbSince(time.Now().Add(-time.Hour))
	s.write("/proc/meminfo", "MemTotal: 8015232 kB\n")
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet); err != nil || s.mariadbRestarts() != 1 || !s.hasMariaDB() {
		t.Errorf("%v, %d restarts", err, s.mariadbRestarts())
	}
}

// The setup finishes what was cut off, and only what is from the panel. Without anything it says so.
func TestTheSetupFinishesAnInstallation(t *testing.T) {
	said := ""
	p := func(line string) { said += line + "\n" }
	s := newServer(t)
	f := s.withoutMariaDB()
	s.mustDo(s.keepServers(t.Context(), p))
	if len(f.did) > 0 || !strings.Contains(said, "None is here yet") {
		t.Errorf("without any: did %q, says %s", f.did, said)
	}
	s.mustDo(s.mark(begunServer(s.mariadbServer()), markApply)) // an attempt that did not get as far as the files
	if s.mustDo(s.keepServers(t.Context(), quiet)); len(f.did) > 0 {
		t.Errorf("did %q", f.did)
	}
	s.hasSettings()
	said = ""
	if err := s.keepServers(t.Context(), p); err != nil || !s.hasMariaDB() || strings.Contains(said, "None is here yet") {
		t.Errorf("after a cut: %v, says %s", err, said)
	}
}
