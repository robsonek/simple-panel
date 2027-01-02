package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// The installation of PostgreSQL brings its programs and nothing that runs.

var anyPostgres = []string{"installed postgresql-19", "installed postgresql-client-19", "installed postgresql-common", "installed postgresql-client-common", "installed libpq5"}

// postgresPackages has a server on which apt would install PostgreSQL.
func postgresPackages(t *testing.T) (*server, *packages) {
	t.Helper()
	instantChecks(t)
	s := newServer(t)
	s.write("/proc/meminfo", "MemTotal: 2015232 kB\n")
	s.write(SetupPath, `{"Finished": true}`)
	s.write("/etc/apt/apt.conf.d/README", "")
	s.byPattern = true
	f := fakePackages(s)
	s.ensureRepo = func(_ context.Context, _ apt.Runner, repo apt.Repo, _ rpc.Progress) error {
		f.did = append(f.did, "repository "+repo.Name)
		for _, path := range repo.Files() {
			s.write(path, "x\n")
		}
		return nil
	}
	s.packages.candidates = func(_ context.Context, _ sysrun.Runner, repo apt.Repo, names ...string) error {
		f.did = append(f.did, "candidates "+repo.Name+" "+strings.Join(names, " "))
		return nil
	}
	s.packages.removeRepo = func(repo apt.Repo) error {
		f.did = append(f.did, "remove the repository "+repo.Name)
		var err error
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
		if ok, _ := s.exists(createClusterConf); !ok {
			s.t.Error("the package has made a PostgreSQL of its own")
		}
		s.write("/var/lib/postgresql/README", "") // the directories of the package
		s.write("/etc/postgresql/README", "")
		s.dpkg += strings.Join(anyPostgres, "\n") + "\n"
		return nil
	}
	s.reset()
	return s, f
}

// postgresServerOf is a server with PostgreSQL.
func postgresServerOf(t *testing.T) *server {
	t.Helper()
	s, f := postgresPackages(t)
	if err := s.wantsPostgres(); err != nil {
		t.Fatal(err)
	}
	f.did = nil
	s.reset()
	return s
}

func (s *server) wantsPostgres() error {
	_, err := s.installDatabaseServer(s.t.Context(), api.DBInstall{Kind: api.PostgreSQL}, quiet)
	return err
}

// postgresLeft is everything of PostgreSQL that is on a server.
func (s *server) postgresLeft() map[string]string {
	s.t.Helper()
	files := s.snapshot()
	for _, dir := range []string{"/etc/postgresql", "/etc/postgresql-common", "/var/lib/postgresql", stateDir, "/etc/apt"} {
		err := filepath.WalkDir(s.at(dir), func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			files[strings.TrimPrefix(path, s.root)] = string(data)
			return err
		})
		if err != nil {
			s.t.Fatal(err)
		}
	}
	return files
}

func TestInstallPostgres(t *testing.T) {
	s, f := postgresPackages(t)
	s.apply(staticSite(t, "a.test"))
	units, rules := s.unitsOf(), s.read(networkRules)
	s.reset()
	if err := s.wantsPostgres(); err != nil {
		t.Fatal(err)
	}
	names := strings.Join(apt.PostgreSQLPackages(), " ")
	if want := []string{"repository postgresql", "candidates postgresql " + names, "install alone " + names}; !slices.Equal(f.did, want) {
		t.Errorf("did %q\nwant %q", f.did, want)
	}
	if there, err := s.isInstalled(s.postgresServer()); err != nil || !there || !strings.Contains(s.read(createClusterConf), "create_main_cluster = false") {
		t.Errorf("there %v, %v", there, err)
	}
	if marker, err := s.unfinished(begunServer(s.postgresServer())); err != nil || marker != "" {
		t.Errorf("the installation has not ended: %q, %v", marker, err)
	}
	// No site has one yet, and none can have a database there.
	a := domain(t, "a.test")
	name, err := ident.ParseDBName("books")
	s.mustDo(err)
	_, err = s.createDatabase(t.Context(), api.DBCreate{Site: a, Name: name, User: name, Kind: api.PostgreSQL}, quiet)
	wantError(t, err, rpc.CodeConflict, "not create a database there yet")
	if now := s.unitsOf(); !slices.Equal(now, units) || s.read(networkRules) != rules {
		t.Errorf("the units %q, and before %q", now, units)
	}

	// Once more changes nothing.
	before := s.postgresLeft()
	f.did = nil
	s.reset()
	if err := s.wantsPostgres(); err != nil || len(f.did) > 0 || fmt.Sprint(s.postgresLeft()) != fmt.Sprint(before) {
		t.Errorf("%v, did %q", err, f.did)
	}
	for _, line := range s.lines() {
		if strings.HasPrefix(line, systemctl+" ") {
			t.Errorf("to repeat it runs %q", line)
		}
	}
	// The look writes the file again that keeps the packages from making one.
	s.write(createClusterConf, "of somebody\n")
	if stale, err := s.compareServer(t.Context()); err != nil || !strings.Contains(stale["PostgreSQL"], createClusterConf+" was changed") {
		t.Errorf("%q, %v", stale, err)
	}
	if s.RenewFiles(t.Context()); s.read(createClusterConf) != string(clusterFile().data) {
		t.Error("it stays as somebody has made it")
	}
	s.mustDo(os.RemoveAll(s.at(filepath.Dir(createClusterConf)))) // purged by somebody
	if s.RenewFiles(t.Context()); s.read(createClusterConf) != string(clusterFile().data) {
		t.Error("it does not come back")
	}
}

// unitsOf are all unit files.
func (s *server) unitsOf() (units []string) {
	s.t.Helper()
	s.mustDo(filepath.WalkDir(s.at(unitDir), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			units = append(units, strings.TrimPrefix(path, s.at(unitDir)))
		}
		return err
	}))
	return units
}

// The server loses its power before each program that an installation runs, before each file that it writes and before each
// that it removes.
func TestAnInstallationThatIsCutOff(t *testing.T) {
	want := postgresServerOf(t).postgresLeft()
	again := func(t *testing.T, s *server) {
		t.Helper()
		if err := s.wantsPostgres(); err != nil {
			t.Errorf("again: %v", err)
		}
		if got := s.postgresLeft(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("again: %v\nwant %v", got, want)
		}
	}
	steps := map[string]int{}
	for at, ended := 1, false; !ended; at++ {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			s, _ := postgresPackages(t)
			calls, off, gone := 0, false, errors.New("no power")
			step := func(what string) error {
				if off {
					return gone
				}
				if calls++; calls == at {
					off = true
					steps[what]++
					return gone
				}
				return nil
			}
			handle, repo := s.Handle, s.packages.removeRepo
			s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
				if err := step("write"); err != nil {
					return err
				}
				return sysrun.WriteFile(path, data, mode, uid, gid)
			}
			s.unlink = func(path string) error {
				if err := step("remove"); err != nil {
					return err
				}
				return os.Remove(path)
			}
			s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
				if strings.Contains(c.Path, "dpkg-query") && !off {
					return handle(c)
				}
				if err := step("run"); err != nil {
					return sysrun.Result{}, err
				}
				return handle(c)
			}
			s.packages.removeRepo = func(r apt.Repo) error {
				if off {
					return gone
				}
				return repo(r)
			}
			err := s.wantsPostgres()
			if ended = !off; ended {
				if err != nil {
					t.Errorf("without a cut: %v", err)
				}
				return
			}
			s.Handle, s.packages.removeRepo, s.Agent.write, s.unlink = handle, repo, sysrun.WriteFile, os.Remove
			again(t, s)
		})
	}
	if steps["write"] < 3 || steps["remove"] < 1 {
		t.Errorf("only %v", steps)
	}

}

// The first attempt was cut off before the packages. He then installs PostgreSQL himself, and somebody presses the button later.
func TestHisOwnPostgresAfterAnAttemptThatWasCutOff(t *testing.T) {
	s, f := postgresPackages(t)
	ensure, unlink := s.ensureRepo, s.unlink
	gone := errors.New("no power")
	s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { return gone }
	s.unlink = func(string) error { return gone }
	if err := s.wantsPostgres(); err == nil {
		t.Fatal("no error")
	}
	s.ensureRepo, s.unlink, f.did = ensure, unlink, nil
	if marker, err := s.unfinished(begunServer(s.postgresServer())); err != nil || marker == "" {
		t.Fatalf("the marker is %q, %v", marker, err)
	}
	s.dpkg = strings.Join(anyPostgres, "\n") + "\n"
	for path, content := range map[string]string{
		createClusterConf: "ssl = on\nadd_include_dir = 'conf.d'\n", "/var/lib/postgresql/19/main/PG_VERSION": "19\n", "/var/lib/postgresql/19/main/base/16384/1259": "his data",
		"/etc/postgresql/19/main/postgresql.conf": "his settings\n",
	} {
		s.write(path, content)
	}
	before := s.postgresLeft()
	wantError(t, s.wantsPostgres(), rpc.CodeConflict, "the package postgresql-19.")
	if fmt.Sprint(s.postgresLeft()) != fmt.Sprint(before) || len(f.did) > 0 {
		t.Errorf("something of his was changed: %q", f.did)
	}
}

// The disk was full in the middle of the packages, and somebody has dpkg finish them before he tries again.
func TestPackagesThatAreFinishedLater(t *testing.T) {
	s, _ := postgresPackages(t)
	install := s.installMinimal
	s.installMinimal = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
		s.dpkg = "installed postgresql-client-common\nunpacked postgresql-common\n"
		return errors.New("no space")
	}
	wantError(t, s.wantsPostgres(), rpc.CodeFailed, "cannot install PostgreSQL")
	s.dpkg = strings.Replace(s.dpkg, "unpacked", "installed", 1)
	if ok, err := s.exists(createClusterConf); err != nil || !ok {
		s.write(createClusterConf, "of the package\n") // which brings its own if there is none
	}
	s.installMinimal = install
	if err := s.wantsPostgres(); err != nil {
		t.Error(err)
	}
}

func TestPostgresOfSomebodyElse(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(s *server)
		says    string
	}{
		"a server of Debian":    {func(s *server) { s.dpkg = "installed postgresql-17\n" }, "the package postgresql-17."},
		"the same version":      {func(s *server) { s.dpkg = "half-configured postgresql-19\n" }, "the package postgresql-19."},
		"a cluster":             {func(s *server) { s.write("/etc/postgresql/17/main/postgresql.conf", "") }, "/etc/postgresql/17/main."},
		"settings for clusters": {func(s *server) { s.write(createClusterConf, "start_conf = 'manual'\n") }, createClusterConf + "."},
		"data without programs": {func(s *server) { s.write("/var/lib/postgresql/19/main/PG_VERSION", "19\n") }, "/var/lib/postgresql/19/main."},
	} {
		s, f := postgresPackages(t)
		tt.prepare(s)
		before := s.postgresLeft()
		wantError(t, s.wantsPostgres(), rpc.CodeConflict, tt.says)
		if fmt.Sprint(s.postgresLeft()) != fmt.Sprint(before) || len(f.did) > 0 || len(s.lines()) > 0 {
			t.Errorf("%s: something was changed: %q, %q", name, f.did, s.lines())
		}
	}
	// Its programs alone are no server, and another program at 5432 is in nobody's way: no site uses that port.
	s, _ := postgresPackages(t)
	s.listens("1538", "77")
	s.dpkg = "installed postgresql-client-17\ninstalled libpq5\nconfig-files postgresql-17\n"
	if err := s.wantsPostgres(); err != nil {
		t.Error(err)
	}
}

func TestPostgresIsNotInstalledFromElsewhere(t *testing.T) {
	for name, tt := range map[string]struct {
		fails func(s *server, f *packages)
		says  string
	}{
		"the repository cannot be reached": {func(s *server, _ *packages) {
			s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { return errors.New("no route to host") }
		}, "cannot be used: no route to host. Nothing was changed. See whether this server reaches it: curl -I https://apt.postgresql.org/pub/repos/apt/dists/trixie-pgdg/InRelease"},
		"another key": {func(s *server, _ *packages) {
			s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error {
				return fmt.Errorf("x: %w", apt.ErrForeignKey)
			}
		}, "a key that this version of the panel does not know"},
		"apt would take that of Debian": {func(s *server, _ *packages) {
			s.packages.candidates = func(context.Context, sysrun.Runner, apt.Repo, ...string) error {
				return &apt.OtherCandidateError{Package: "libpq5", Version: "17.6-0+deb13u1"}
			}
		}, "apt would install libpq5 17.6-0+deb13u1, which is another one. The panel only installs PostgreSQL 19 of apt.postgresql.org"},
		"the installation fails": {func(_ *server, f *packages) { f.fail = errors.New("no space") }, "cannot install PostgreSQL"},
	} {
		s, f := postgresPackages(t)
		before := s.postgresLeft()
		tt.fails(s, f)
		wantError(t, s.wantsPostgres(), rpc.CodeFailed, tt.says)
		if got := s.postgresLeft(); fmt.Sprint(got) != fmt.Sprint(before) {
			t.Errorf("%s: this is left: %v\nbefore: %v", name, got, before)
		}
	}
	// If the server itself is half there, the next attempt goes on.
	s, f := postgresPackages(t)
	install := s.installMinimal
	s.installMinimal = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
		s.dpkg = "half-installed postgresql-19\n"
		return errors.New("no space")
	}
	wantError(t, s.wantsPostgres(), rpc.CodeFailed, "cannot install PostgreSQL")
	if ok, err := s.hasRepo(apt.PostgreSQL); err != nil || !ok {
		t.Errorf("the repository is gone: %v", err)
	}
	s.installMinimal, f.did = install, nil
	s.packages.finish = func(context.Context, apt.Runner, rpc.Progress, []apt.Update) error { s.dpkg = ""; return nil }
	if err := s.wantsPostgres(); err != nil {
		t.Error(err)
	}
}

// A server that nobody has wanted is nowhere. Of PostgreSQL there are only packages and a file, also once it is there.
func TestAServerIsNamedOnceItIsInstalled(t *testing.T) {
	says := func(s *server) string {
		t.Helper()
		services, err := s.listServices(t.Context(), struct{}{}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		files, err := s.serverFiles(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		repos, err := s.upstream()
		if err != nil {
			t.Fatal(err)
		}
		text := fmt.Sprintf("%+v %+v", services, repos)
		for _, f := range files {
			text += " " + f.path
		}
		return strings.ToLower(text)
	}
	s, _ := postgresPackages(t)
	if got := says(s); strings.Contains(got, "postgres") || !strings.Contains(got, "mariadb") {
		t.Errorf("without it: %s", got)
	}
	got := says(postgresServerOf(t))
	if !strings.Contains(got, "name:postgresql program:") || !strings.Contains(got, createClusterConf) || strings.Contains(got, "serviceref:{name:postgresql ") {
		t.Errorf("with it: %s", got)
	}
}

// Its packages restart nothing, so no backup keeps them from being updated.
func TestPackagesOfPostgresWaitForNobody(t *testing.T) {
	s := postgresServerOf(t)
	release, err := s.useMariaDB(t.Context(), databaseTurn)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	install := sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install", "x"}}
	if _, err := s.packageRunner().Change(t.Context(), install, anyPostgres); err != nil {
		t.Error(err)
	}
	listed := []apt.Update{{Name: "postgresql-19"}, {Name: "mariadb-server"}, {Name: "dbus"}}
	if allowed, err := s.sparesDatabases(t.Context(), []string{"dbus"}, listed); err != nil || !slices.Equal(allowed, []apt.Update{listed[0], listed[2]}) {
		t.Errorf("%v, %v", allowed, err)
	}
}

// listens has somebody listen at a port, in hexadecimal digits.
func (s *server) listens(port, inode string) {
	s.write("/proc/net/tcp", "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n   0: 0100007F:"+port+" 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 "+inode+" 1\n")
}
