package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func TestPostgresGolden(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "general.test")
	for _, f := range s.instanceFiles(spec, 20001) {
		switch f.path {
		case postgresConf(spec.User.String()):
			golden(t, "postgresql.conf", f.data)
		case postgresUnitPath(spec.User.String()):
			golden(t, "postgresql.service", f.data)
		}
		if strings.HasPrefix(f.path, postgresDir) && (f.mode != 0o640 || f.uid != 0 || f.gid != postgresID) {
			t.Errorf("%s is %o %d:%d, want one that only root writes and only PostgreSQL reads", f.path, f.mode, f.uid, f.gid)
		}
	}
}

// The first database brings all of it, and the last one takes it away. The other site has nothing of that.
func TestThePostgresOfASite(t *testing.T) {
	s, p := pgSites(t)
	a, b := phpSite(t, "a.test"), staticSite(t, "b.test")
	user, uid := a.User.String(), s.recordedUID(a.User.String())
	before, rules := s.unitsOf(), s.read(networkRules)
	if strings.Contains(rules, "5432") || strings.Contains(strings.ToLower(rules), "postgres") {
		t.Errorf("without one:\n%s", rules)
	}
	s.mustCreatePG("a.test", "shop", "clerk")
	s.wantPG("after the creation", "shop", "clerk")
	if left := s.leftOfPostgres(b.User.String()); len(left) > 0 {
		t.Errorf("the other site has %q", left)
	}
	rules = s.read(networkRules)
	for _, want := range []string{"\t\tip daddr 127.0.0.1 tcp dport 5432 redirect to :meta skuid map @postgresql\n", "\nadd element inet simple_panel postgresql { 20000 : 20000 }\n", "\nadd element inet simple_panel ports { 20000 . 20000 }\n"} {
		if strings.Count(rules, want) != 1 || uid != 20000 {
			t.Errorf("no %q in\n%s", want, rules)
		}
	}
	if strings.Contains(rules, "20001 : ") {
		t.Errorf("the other site is led somewhere:\n%s", rules)
	}

	// Another one in it restarts nothing and changes no rules. Without the last one, all is as before.
	s.reset()
	s.mustCreatePG("a.test", "blog", "blog")
	for _, line := range s.lines() {
		if strings.HasPrefix(line, nftProgram) || strings.Contains(line, "restart") || strings.Contains(line, "daemon-reload") || strings.Contains(line, "initdb") {
			t.Errorf("for another database it runs %q", line)
		}
	}
	for _, name := range []string{"shop", "blog"} {
		if p().starts != 1 || len(s.leftOfPostgres(user)) == 0 {
			t.Errorf("before %s goes: %d starts, %q", name, p().starts, s.leftOfPostgres(user))
		}
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet); err != nil {
			t.Fatal(err)
		}
	}
	if left := s.leftOfPostgres(user); len(left) > 0 {
		t.Errorf("this is left: %q", left)
	}
	s.mustDo(s.ensureNetwork(t.Context()))
	if now := s.unitsOf(); !slices.Equal(now, before) || strings.Contains(s.read(networkRules), "postgres") {
		t.Errorf("the units are %q, and before %q", now, before)
	}
}

// Whoever has changed or deleted a file: it comes back, and PostgreSQL starts again with it. What somebody has made by hand
// in its own place stays.
func TestTheFilesOfPostgresAreKept(t *testing.T) {
	s, p := pgSites(t)
	s.mustCreatePG("a.test", "shop", "clerk")
	a := phpSite(t, "a.test")
	s.write(postgresOwn, "work_mem = 64MB\n")
	for _, f := range s.instanceFiles(a, s.recordedUID(a.User.String())) {
		if f.path == slicePath(a.User.String()) {
			continue
		}
		for _, change := range []func(){func() { s.write(f.path, "of somebody\n") }, func() { s.mustDo(s.remove(f.path)) }} {
			change()
			starts := p().starts
			if drift := strings.Join(s.status(a).Drift, " "); !strings.Contains(drift, f.path) {
				t.Errorf("%s: %s", f.path, drift)
			}
			s.RenewFiles(t.Context())
			s.wantInstance(f.path, a)
			if p().starts != starts+1 {
				t.Errorf("%s: %d starts", f.path, p().starts-starts)
			}
		}
	}
	if s.read(postgresOwn) != "work_mem = 64MB\n" {
		t.Error("the settings of the owner are gone")
	}
	starts := p().starts
	if !s.RenewFiles(t.Context()) || p().starts != starts {
		t.Errorf("a look at what is right: %d starts", p().starts-starts)
	}
	for when, tt := range map[string]struct {
		change func()
		says   string
	}{
		"stopped": {func() { delete(s.running, postgresUnit(a.User.String())) }, " is not running"},
		"failing": {func() { s.states[postgresUnit(a.User.String())] = "activating auto-restart" }, " keeps failing"},
		"cut off": {func() { s.mustDo(s.mark(postgresMarker(a.User.String()), markApply)) }, "the last change of PostgreSQL was interrupted"},
	} {
		tt.change()
		if drift := strings.Join(s.status(a).Drift, " "); !strings.Contains(drift, tt.says) {
			t.Errorf("%s: %q", when, drift)
		}
		s.apply(a)
		s.wantInstance(when, a)
	}
}

// Somebody can read none of the databases by now, or the unit is gone: no site loses its PostgreSQL over one of them.
func TestThePostgresOfASiteWithoutARecord(t *testing.T) {
	a := phpSite(t, "a.test")
	for when, tt := range map[string]func(s *server){
		"a damaged record": func(s *server) { s.write(databasesPath, "{") },
		"a lost record":    func(s *server) { s.mustDo(s.remove(databasesPath)) },
		"a lost unit":      func(s *server) { s.mustDo(s.remove(postgresUnitPath(a.User.String()))) },
	} {
		s, p := pgSites(t)
		s.mustCreatePG("a.test", "shop", "clerk")
		tt(s)
		s.mustDo(s.ensureNetwork(t.Context()))
		s.RenewFiles(t.Context())
		s.apply(a)
		s.wantInstance(when, a)
		if when != "a lost record" {
			continue
		}
		// A new database goes beside what is there, and its deletion leaves that alone.
		if _, err := s.createPG("a.test", "shop", "new"); err == nil || !strings.Contains(err.Error(), "the database shop already exists") {
			t.Errorf("%v", err)
		}
		s.mustCreatePG("a.test", "blog", "blog")
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "blog"), quiet); err != nil || p().databases["shop"] == nil || p().databases["blog"] != nil {
			t.Errorf("%v, %v", err, p().databases)
		}
		s.wantInstance("with a database that nobody knows", a)
	}
}

// The data can be on a disk that is not there, or gone. Nothing makes empty ones in their place, and the site goes on.
func TestDataOfPostgresThatAreMissing(t *testing.T) {
	s, p := pgSites(t)
	a := phpSite(t, "a.test")
	s.mustCreatePG("a.test", "shop", "clerk")
	data, has := postgresData(a.User.String()), p()
	s.mustDo(os.Rename(s.at(data), s.at("/away")))
	delete(s.running, postgresUnit(a.User.String()))
	s.reset()
	s.apply(a)
	s.RenewFiles(t.Context())
	if drift := strings.Join(s.status(a).Drift, " "); !strings.Contains(drift, "the data of PostgreSQL are missing in "+data) {
		t.Errorf("%q", drift)
	}
	_, err := s.createPG("a.test", "blog", "blog")
	wantCode(t, "another database", err, rpc.CodeConflict, "The data of PostgreSQL of a.test are missing in "+data+". If they are on another disk, mount it")
	if there, _ := s.exists(data); there || slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, "initdb") }) {
		t.Errorf("empty ones were made: %q", s.lines())
	}
	wantError(t, s.restartOf(api.ServiceRef{Name: api.ServicePostgreSQL, Site: &a.Domain}), rpc.CodeConflict, "If they are on another disk, mount it")
	// Also if the creation of one more was cut off before that.
	s.record(func(dbs databases) {
		dbs.Databases["half"] = database{Site: a.Domain, User: dbName(t, "half"), Kind: api.PostgreSQL, ID: "id-half"}
	})
	_, err = s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "half"), quiet)
	wantCode(t, "a creation that was cut off", err, rpc.CodeConflict, "The data of PostgreSQL of a.test are missing in "+data)
	s.record(func(dbs databases) { delete(dbs.Databases, "half") })
	// The disk of all of them is not there: a new one on the other disk would be gone once it is.
	_, err = s.createPG("b.test", "theirs", "theirs")
	wantCode(t, "that of another site", err, rpc.CodeConflict, "The data of PostgreSQL are missing in "+postgresDataDir+" for every site that has one: a.test.")
	if dbs, err := s.loadDatabases(); err != nil || len(dbs.of(domain(t, "b.test"))) > 0 {
		t.Errorf("an entry is left: %+v, %v", dbs, err)
	}
	s.mustDo(os.Rename(s.at("/away"), s.at(data)))
	s.postgres.of[a.User.String()] = has
	s.apply(a)
	s.wantPG("they are back", "shop", "clerk")
	s.mustCreatePG("b.test", "theirs", "theirs")

	// The site has damaged them, and there can be something in them that nobody knows of.
	delete(s.running, postgresUnit(a.User.String()))
	s.mustDo(s.remove(data + "/PG_VERSION"))
	_, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	wantCode(t, "damaged data", err, rpc.CodeFailed, "nothing was deleted. Restart it on the page Server")
	if there, _ := s.exists(data); !there {
		t.Error("they are gone")
	}

	// Gone for good: as the message says.
	s.mustDo(os.RemoveAll(s.at(data)))
	delete(s.running, postgresUnit(a.User.String()))
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Error(err)
	}
	if left := s.leftOfPostgres(a.User.String()); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	s.mustCreatePG("a.test", "shop", "clerk")
	s.wantPG("made again", "shop", "clerk")

	// Something else is at its place, such as a directory of root.
	s.mustDo(s.DeleteSite(t.Context(), a.Domain, DeleteOptions{WithoutBackup: true}, quiet))
	s.apply(a)
	s.write(data+"/notes.txt", "of somebody")
	_, err = s.createPG("a.test", "shop", "clerk")
	wantCode(t, "something else", err, rpc.CodeConflict, "Something else than the data of PostgreSQL is in "+data)
	if s.read(data+"/notes.txt") == "" {
		t.Error("it is gone")
	}
}

// On a slow server the data of a new one need longer than anybody waits. They are made nevertheless, and nobody begins anew.
func TestPostgresOnASlowServer(t *testing.T) {
	inAHurry(t)
	s, _ := pgSites(t)
	s.postgres.slow = make(chan struct{})
	began := time.Now()
	for range 2 {
		_, err := s.createPG("a.test", "shop", "clerk")
		wantCode(t, "a creation", err, rpc.CodeConflict, "is not ready yet")
		// The tab says that it is not complete, and not that PostgreSQL does not answer, which is on no page yet.
		list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet)
		if err != nil || len(list.Databases) != 1 || !list.Databases[0].Unfinished || list.Databases[0].Missing || list.PostgresSilent {
			t.Errorf("the list: %+v, %v", list, err)
		}
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the lock was held for %s", took)
	}
	user := phpSite(t, "a.test").User.String()
	wantError(t, s.removePostgres(t.Context(), user), rpc.CodeFailed, "is being made right now")
	// Another attempt has the turn, and nothing of it is on the disk yet.
	b := staticSite(t, "b.test").User.String()
	release, err := s.acquire(t.Context(), makingPostgres(b))
	s.mustDo(err)
	wantError(t, s.removePostgres(t.Context(), b), rpc.CodeFailed, "is being made right now")
	release()
	close(s.postgres.slow)
	password, err := "", error(rpc.Conflict("not yet"))
	for limit := time.Now().Add(5 * time.Second); err != nil && time.Now().Before(limit); {
		var secret api.DBSecret
		secret, err = s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
		password = secret.Password
	}
	if err != nil || password == "" {
		t.Fatal(err)
	}
	s.wantPG("in the end", "shop", "clerk")
	made := 0
	for _, line := range s.lines() {
		if strings.Contains(line, "/initdb ") {
			made++
		}
	}
	if made != 1 {
		t.Errorf("the data were made %d times", made)
	}
	if strings.Contains(strings.Join(s.lines(), "\n"), password) {
		t.Error("the password is in an argument")
	}

	// What went wrong is said, and the next attempt begins with empty data.
	s, _ = pgSites(t)
	s.postgres.initdb = errors.New("initdb: error: could not write: No space left on device")
	_, err = s.createPG("a.test", "shop", "clerk")
	wantCode(t, "a full disk", err, rpc.CodeFailed, "A new password for the database, which is in the list already, tries it again")
	s.postgres.initdb = nil
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
		t.Error(err)
	}
	s.wantPG("with room", "shop", "clerk")
}

// A site can keep its PostgreSQL from starting or have it start for ever. Its settings change nevertheless, and nobody waits.
func TestASiteWorksWithoutItsPostgres(t *testing.T) {
	a := phpSite(t, "a.test")
	unit := postgresUnit(a.User.String())
	for name, breaks := range map[string]func(f *fakePostgres){
		"fails": func(f *fakePostgres) { f.broken = map[string]bool{unit: true} }, "never ready": func(f *fakePostgres) { f.stuck = map[string]bool{unit: true} },
	} {
		s, _ := pgSites(t)
		s.mustCreatePG("a.test", "shop", "clerk")
		breaks(s.postgres)
		s.write(postgresConf(a.User.String()), "of somebody\n")
		var said []string
		began := time.Now()
		_, err := s.applySite(telling(t.Context(), func(line string) { said = append(said, line) }), a, quiet)
		if took := time.Since(began); err != nil || took > 5*time.Second {
			t.Errorf("%s: %v after %s", name, err, took)
		}
		if text := strings.Join(said, "\n"); !strings.Contains(text, "PostgreSQL") {
			t.Errorf("%s: nobody says so: %s", name, text)
		}
		s.RenewFiles(t.Context())
		s.postgres.broken, s.postgres.stuck = nil, nil
		s.states[unit] = "inactive dead"
		s.apply(a)
		s.wantInstance(name+", and then repaired", a)
	}
}

// Only what nobody else has on this server, and what the site does not lose by it.
func TestWhenASiteCanHavePostgres(t *testing.T) {
	s, _ := pgSites(t)
	record := func() string { data, _ := os.ReadFile(s.at(databasesPath)); return string(data) }
	before := record()
	s.mustDo(s.remove(postgresInstalled)) // nobody is asked to install it before he hears of this
	s.listens("4E20", "77")               // 20000
	_, err := s.createPG("a.test", "shop", "clerk")
	wantCode(t, "another program", err, rpc.CodeConflict, "Another program of this server listens at port 20000")
	s.listens("4E21", "77")
	a := phpSite(t, "a.test")
	port, err := ident.ParsePort("5432")
	s.mustDo(err)
	a.Network.Ports = []ident.Port{port}
	s.apply(a)
	_, err = s.createPG("a.test", "shop", "clerk")
	wantCode(t, "an exception", err, rpc.CodeConflict, "a.test may use another PostgreSQL of this server, at port 5432")
	if record() != before || len(s.leftOfPostgres(a.User.String())) > 0 {
		t.Errorf("something was changed: %s, %q", record(), s.leftOfPostgres(a.User.String()))
	}
	s.apply(phpSite(t, "a.test"))
	s.write(postgresInstalled, "")
	s.mustCreatePG("a.test", "shop", "clerk")
	// Nor does an exception that comes later.
	_, err = s.applySite(t.Context(), a, quiet)
	wantCode(t, "an exception afterwards", err, rpc.CodeConflict, "a.test has databases in a PostgreSQL of its own, to which 127.0.0.1:5432 leads it")
	s.wantPG("without the exception", "shop", "clerk")
	a.Network.Ports = nil
	// A disabled site keeps it, as its databases in MariaDB.
	a.Enabled = false
	s.apply(a)
	s.wantPG("disabled", "shop", "clerk")
}

// The number of the port can be one that the kernel gives to anybody.
func TestThePortOfPostgresIsReserved(t *testing.T) {
	s, _ := pgSites(t)
	s.write(portRange, "1024\t60999\n")
	s.write(reservedPorts, "\n")
	s.mustCreatePG("a.test", "shop", "clerk")
	if got := s.read(reservedPorts); !reserves(got, 20000) {
		t.Errorf("reserved: %q", got)
	}
	s.write(reservedPorts, "\n")  // the server has restarted
	_ = s.reserveOwn(t.Context()) // there is no SSH server here
	if got := s.read(reservedPorts); !reserves(got, 20000) || reserves(got, 20001) {
		t.Errorf("reserved: %q", got)
	}
}

// A deletion of the site takes all of it away, wherever it is cut off, and also if it runs no more.
func TestThePostgresOfADeletedSiteIsGone(t *testing.T) {
	gone := errors.New("no power")
	for at := 1; ; at++ {
		s, _ := pgSites(t)
		a := phpSite(t, "a.test")
		s.mustCreatePG("a.test", "shop", "clerk")
		s.postgres.broken = map[string]bool{postgresUnit(a.User.String()): true}
		steps, handle, off := 0, s.Handle, false
		step := func() error {
			if steps++; steps >= at {
				off = true
				return gone
			}
			return nil
		}
		s.unlink = func(path string) error {
			if err := step(); err != nil {
				return err
			}
			return os.Remove(path)
		}
		s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
			if err := step(); err != nil {
				return sysrun.Result{}, err
			}
			return handle(c)
		}
		err := s.removePostgres(t.Context(), a.User.String())
		s.Handle, s.unlink = handle, os.Remove
		if !off {
			if err != nil || at < 10 {
				t.Errorf("without a cut: %v after %d steps", err, at)
			}
			if left := s.leftOfPostgres(a.User.String()); len(left) > 0 {
				t.Errorf("left: %q", left)
			}
			break
		}
		// What is half deleted never starts.
		if whole, _ := s.hasPostgresData(a.User.String()); !whole && s.running[postgresUnit(a.User.String())] {
			t.Errorf("cut off at %d: it runs without its data", at)
		}
		s.mustDo(s.DeleteSite(t.Context(), a.Domain, DeleteOptions{WithoutBackup: true}, quiet))
		if left := s.leftOfPostgres(a.User.String()); len(left) > 0 {
			t.Errorf("cut off at %d, then deleted: %q", at, left)
		}
		if dbs, err := s.loadDatabases(); err != nil || len(dbs.Databases) > 0 {
			t.Errorf("cut off at %d: the record has %v, %v", at, dbs, err)
		}
	}
}

// A restore stops all of the site, with its PostgreSQL, whose processes are those of the site, and starts it again.
func TestPostgresAndRestore(t *testing.T) {
	s, p := pgSites(t)
	a := phpSite(t, "a.test")
	s.mustCreatePG("a.test", "shop", "clerk")
	uid := s.recordedUID(a.User.String())
	s.reset()
	s.mustDo(s.stopSite(t.Context(), a, uid))
	stopped := slices.IndexFunc(s.lines(), func(line string) bool {
		return strings.HasPrefix(line, systemctl+" stop ") && strings.Contains(line, postgresUnit(a.User.String()))
	})
	if stopped < 0 || s.running[postgresUnit(a.User.String())] {
		t.Errorf("it is not stopped: %q", s.lines())
	}
	s.mustDo(s.startSite(t.Context(), a))
	if s.wantPG("after a restore", "shop", "clerk"); p().starts != 2 {
		t.Errorf("%d starts", p().starts)
	}
}

func TestWhatPostgresSays(t *testing.T) {
	s, _ := pgSites(t)
	s.mustCreatePG("a.test", "shop", "clerk")
	of := postgresOf{phpSite(t, "a.test").User.String(), 20000}
	ask := func() error {
		_, err := s.postgresSQL(t.Context(), of, time.Second, "SELECT datname FROM x")
		return err
	}
	s.postgres.error = "55P03"
	if refused, ok := errors.AsType[postgresError](ask()); !ok || refused.state != "55P03" {
		t.Errorf("%v", ask())
	}
	s.postgres.error = ""
	delete(s.running, postgresUnit(of.user))
	if err := ask(); !errors.Is(err, errPostgresSilent) {
		t.Errorf("%v", err)
	}
	for stderr, want := range map[string]string{"ERROR:  42501": "42501", "psql:<stdin>:3: ERROR:  57014\n": "57014", "psql: error: connection to server failed: FATAL:  too many": "", "ERROR:  text of a site": ""} {
		got := ""
		if m := sqlState.FindStringSubmatch(stderr); m != nil {
			got = m[1]
		}
		if got != want {
			t.Errorf("%q: %q, want %q", stderr, got, want)
		}
	}
	// It is the program of a site by now, and never stops to talk.
	handle := s.Handle
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == bubblewrap {
			return sysrun.Result{Stdout: strings.Repeat("x", 2*postgresAnswer)}, nil
		}
		return handle(c)
	}
	if err := ask(); err == nil {
		t.Error("an answer without an end is read")
	}
}

func TestTheRefreshRestartsPostgres(t *testing.T) {
	a := phpSite(t, "a.test")
	unit := postgresUnit(a.User.String())
	for name, tt := range map[string]struct {
		prepare func(s *server) (after func())
		want    bool
	}{
		"after an update of a library": {func(*server) func() { return nil }, true},
		"its packages are not ready": {func(s *server) func() {
			s.dpkg = "half-configured postgresql-19\n"
			s.write(waitingFile, "1")
			return nil
		}, false},
		"it would not start again": {func(s *server) func() { s.write(postgresOwn, "nonsense = 1\n"); return nil }, false},
		"a backup of the site is at work": {func(s *server) func() {
			release, err := s.acquire(t.Context(), siteLock(a.Domain))
			s.mustDo(err)
			return release
		}, false},
	} {
		s, _ := pgSites(t)
		s.mustCreatePG("a.test", "shop", "clerk")
		s.pids[unit] = 77
		s.link(postgresPrograms+"/bin/postgres", "/proc/77/exe")
		s.write("/proc/77/maps", "7f00-7f01 r-xp 00000000 fe:01 99 /usr/lib/x86_64-linux-gnu/libicuuc.so.76 (deleted)\n")
		after := tt.prepare(s)
		s.reset()
		refresh := func() bool {
			s.Refresh(t.Context(), func(bool, string) {})
			return slices.Contains(s.lines(), systemctl+" try-restart --no-block "+unit)
		}
		if got := refresh(); got != tt.want {
			t.Errorf("%s: restarted %v: %q", name, got, s.lines())
		}
		if after != nil { // it was left for later
			if !slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, refreshTimer) }) {
				t.Errorf("%s: nobody comes back: %q", name, s.lines())
			}
			if after(); !refresh() {
				t.Errorf("%s: it is not restarted once that has ended", name)
			}
		}
	}
}

// The power goes before each file, each program and each statement of the first database of a site. Asked for a new password,
// it is as if nothing had happened, and a deletion leaves nothing.
func TestAFirstDatabaseThatIsCutOff(t *testing.T) {
	gone := errors.New("no power")
	a := phpSite(t, "a.test")
	for _, again := range []string{"a new password", "the same request", "a deletion"} {
		for at := 1; ; at++ {
			s, p := pgSites(t)
			off, steps := false, 0
			step := func() error {
				if steps++; steps == at {
					off = true
				}
				if off {
					return gone
				}
				return nil
			}
			handle := s.Handle
			s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
				if err := step(); err != nil {
					return err
				}
				return sysrun.WriteFile(path, data, mode, uid, gid)
			}
			s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
				if err := step(); err != nil {
					if strings.Contains(c.Path, "initdb") {
						s.write(strings.TrimPrefix(c.Args[0], "--pgdata=")+"/PG_VERSION", "half of it")
					}
					return sysrun.Result{}, err
				}
				if strings.Contains(c.Stdin, "ALTER ROLE") { // each statement by itself
					p().before = func(string) error { return step() }
				}
				return handle(c)
			}
			_, err := s.createPG("a.test", "shop", "clerk")
			s.Handle, s.Agent.write, p().before = handle, sysrun.WriteFile, nil
			if !off {
				if err != nil || at < 20 {
					t.Errorf("without a cut: %v after %d steps", err, at)
				}
				break
			}
			if err == nil {
				t.Errorf("cut off at %d, without an error", at)
			}
			dbs, err := s.loadDatabases()
			if err != nil {
				t.Fatal(err)
			}
			db, recorded := dbs.Databases["shop"]
			switch {
			case again == "the same request" && !db.Complete: // otherwise it is refused, as the panel says
				s.mustCreatePG("a.test", "shop", "clerk")
			case again == "a new password" && recorded:
				if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
					t.Errorf("cut off at %d, and again: %v", at, err)
				}
			case again == "a deletion" && recorded:
				_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
				if unit, _ := s.exists(postgresUnitPath(a.User.String())); err != nil && unit && !s.running[postgresUnit(a.User.String())] {
					s.mustDo(os.RemoveAll(s.at(postgresData(a.User.String())))) // as the message says: it was stopped by the cut
					_, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
				}
				if left := s.leftOfPostgres(a.User.String()); err != nil || len(left) > 0 {
					t.Errorf("cut off at %d, then deleted: %v, %q", at, err, left)
				}
				continue
			default:
				continue
			}
			s.wantPG("cut off, then "+again, "shop", "clerk")
		}
	}
}

// What a site has in the network of its own is nothing that its settings say, so a site that is turned off keeps it.
func TestTheRulesOfSitesWithPostgres(t *testing.T) {
	s, _ := pgSites(t)
	s.mustCreatePG("b.test", "shop", "clerk")
	s.write(specDir+"/c.test.json", "{")
	// Somebody has changed the map: the next look finds that, as with a set.
	table := "table inet simple_panel {\n\tmap postgresql {\n\t\ttype uid : inet_service\n\t}\n\tset own {\n\t\ttype uid . mark\n\t}\n\tchain output {\n\t}\n}\n"
	elements := "20001 : 20001"
	handle := s.Handle
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == nftProgram && c.Args[0] == "--terse" {
			return sysrun.Result{Stdout: table}, nil
		}
		if c.Path == nftProgram && slices.Equal(c.Args, []string{"list", "map", "inet", networkTable, "postgresql"}) {
			return sysrun.Result{Stdout: "table inet simple_panel {\n\tmap postgresql {\n\t\ttype uid : inet_service\n\t\telements = { " + elements + " }\n\t}\n}\n"}, nil
		}
		return handle(c)
	}
	before, err := s.listNetwork(context.Background())
	s.mustDo(err)
	elements = "20001 : 20000"
	if after, err := s.listNetwork(context.Background()); err != nil || after == before || !regexp.MustCompile(`postgresql: 20001 : 20000`).MatchString(after) {
		t.Errorf("%q, and before %q, %v", after, before, err)
	}
}

// The page Server has each one with its site, and restarts one without the others.
func TestTheServiceOfPostgres(t *testing.T) {
	s, _ := pgSites(t)
	s.mustCreatePG("a.test", "shop", "clerk")
	s.mustCreatePG("b.test", "blog", "blog")
	a, b := phpSite(t, "a.test"), staticSite(t, "b.test")
	ref := func(spec api.SiteSpec) api.ServiceRef {
		return api.ServiceRef{Name: api.ServicePostgreSQL, Site: &spec.Domain}
	}
	state := func(spec api.SiteSpec) (found string) {
		t.Helper()
		list, err := s.listServices(t.Context(), struct{}{}, quiet)
		s.mustDo(err)
		for _, one := range list.Services {
			if one.Name == api.ServicePostgreSQL && one.Site != nil && *one.Site == spec.Domain {
				found += one.State
			}
		}
		return found
	}
	s.states[postgresUnit(b.User.String())] = "activating auto-restart"
	if state(a) != api.ServiceRuns || state(b) != api.ServiceFailed {
		t.Errorf("they are %q and %q", state(a), state(b))
	}
	delete(s.states, postgresUnit(b.User.String()))
	starts := func(spec api.SiteSpec) int { return s.postgres.server(spec.User.String()).starts }
	before := starts(b)
	s.mustDo(s.restartOf(ref(a)))
	if starts(a) != 2 || starts(b) != before {
		t.Errorf("%d and %d starts", starts(a), starts(b)-before)
	}
	release, err := s.acquire(t.Context(), siteLock(a.Domain))
	s.mustDo(err)
	wantError(t, s.restartOf(ref(a)), rpc.CodeConflict, "PostgreSQL of a.test was not restarted, because a backup, a restore or a change of the site is at work")
	release()
	s.write(postgresOwn, "nonsense = 1\n")
	wantError(t, s.restartOf(ref(a)), rpc.CodeFailed, "would not start again: LOG:  unrecognized configuration parameter")
	if starts(a) != 2 {
		t.Errorf("%d starts", starts(a))
	}
	s.apply(phpSite(t, "c.test"))
	wantError(t, s.restartOf(ref(phpSite(t, "c.test"))), rpc.CodeConflict, "PostgreSQL of c.test is not there")
	if got := state(phpSite(t, "c.test")); got != "" {
		t.Errorf("a site without one has one that is %s", got)
	}
}

// A mistake of the owner in the file that is for all sites. Whatever has the panel write a file, such as another time zone, each
// PostgreSQL that runs goes on, and gets its file once the mistake is gone.
func TestAMistakeInTheSettingsOfTheOwner(t *testing.T) {
	s, p := pgSites(t)
	a := phpSite(t, "a.test")
	s.mustCreatePG("a.test", "shop", "clerk")
	s.write(postgresOwn, "nonsense = 1\n")
	s.write(postgresConf(a.User.String()), "of an earlier version\n")
	if s.RenewFiles(t.Context()) {
		t.Error("all is well")
	}
	if p().starts != 1 || !s.running[postgresUnit(a.User.String())] {
		t.Errorf("%d starts", p().starts)
	}
	var said []string
	_, err := s.applySite(telling(t.Context(), func(line string) { said = append(said, line) }), a, quiet)
	if text := strings.Join(said, " "); err != nil || p().starts != 1 || !strings.Contains(text, `goes on with its files from before, because it would not start again: LOG:  unrecognized configuration parameter "nonsense"`) {
		t.Errorf("%d starts, %v, %s", p().starts, err, text)
	}
	s.mustDo(s.remove(postgresOwn))
	if !s.RenewFiles(t.Context()) || p().starts != 2 {
		t.Errorf("without the mistake: %d starts", p().starts)
	}
	s.wantInstance("without the mistake", a)
}

// A new file of the panel restarts PostgreSQL, but not in the middle of a backup of its site. That is no trouble, and is done after it.
func TestTheRenewalLeavesPostgresToABackup(t *testing.T) {
	s, p := pgSites(t)
	a, b := phpSite(t, "a.test"), staticSite(t, "b.test")
	s.mustCreatePG("a.test", "shop", "clerk")
	s.mustCreatePG("b.test", "blog", "blog")
	for _, spec := range []api.SiteSpec{a, b} {
		s.write(postgresConf(spec.User.String()), "of an earlier version\n")
	}
	release, err := s.acquire(t.Context(), siteLock(a.Domain))
	s.mustDo(err)
	if s.RenewFiles(t.Context()) {
		t.Error("nobody comes back for the one that was left")
	}
	if list, err := s.listFiles(t.Context(), struct{}{}, quiet); err != nil || len(list.Problems) > 0 || p().starts != 1 {
		t.Errorf("during the backup: %d starts, %+v, %v", p().starts, list, err)
	}
	s.wantInstance("the other site", b)
	// Whoever changes the site wants it now, and a restore has the lock itself.
	s.apply(a)
	if p().starts != 2 {
		t.Errorf("a change of the site: %d starts", p().starts)
	}
	s.write(postgresConf(a.User.String()), "of an earlier version\n")
	s.RenewFiles(t.Context())
	release()
	if !s.RenewFiles(t.Context()) || p().starts != 3 {
		t.Errorf("after the backup: %d starts", p().starts)
	}
	s.wantInstance("after the backup", a)
}

// An attempt that fails after everybody has stopped waiting: the next one says why.
func TestWhyPostgresCouldNotBeMade(t *testing.T) {
	inAHurry(t)
	s, _ := pgSites(t)
	s.postgres.slow, s.postgres.initdb = make(chan struct{}), errors.New("initdb: error: No space left on device")
	_, err := s.createPG("a.test", "shop", "clerk")
	wantCode(t, "late", err, rpc.CodeConflict, "is not ready yet")
	s.postgres.slow <- struct{}{} // which ends this attempt
	release, err := s.acquireWithin(t.Context(), makingPostgres(phpSite(t, "a.test").User.String()), 10*time.Second)
	s.mustDo(err)
	release()
	reset := func() error {
		_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
		return err
	}
	wantError(t, reset(), rpc.CodeFailed, "could not be made with the last attempt: initdb: error: No space left on device. Another one is under way")
	s.postgres.slow <- struct{}{}
	release, err = s.acquireWithin(t.Context(), makingPostgres(phpSite(t, "a.test").User.String()), 10*time.Second)
	s.mustDo(err)
	s.postgres.mu.Lock()
	s.postgres.slow, s.postgres.initdb = nil, nil
	s.postgres.mu.Unlock()
	release()
	s.mustDo(reset())
	s.wantPG("in the end", "shop", "clerk")
}

// The owner deletes a first database that was late, in the place of asking for a password. Its data are there by then.
func TestADeletionOfAPostgresThatWasLate(t *testing.T) {
	inAHurry(t)
	s, _ := pgSites(t)
	a := phpSite(t, "a.test")
	s.postgres.slow = make(chan struct{})
	_, err := s.createPG("a.test", "shop", "clerk")
	wantCode(t, "late", err, rpc.CodeConflict, "is not ready yet")
	close(s.postgres.slow)
	release, err := s.acquireWithin(t.Context(), makingPostgres(a.User.String()), 10*time.Second)
	s.mustDo(err)
	release()
	if whole, err := s.hasPostgresData(a.User.String()); err != nil || !whole {
		t.Fatalf("the data: %v, %v", whole, err)
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Error(err)
	}
	if left := s.leftOfPostgres(a.User.String()); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

func TestTheMemoryOfPostgres(t *testing.T) {
	for total, want := range map[int]int{0: 32, 1968: 32, 3900: 32, 4096: 64, 7950: 96, 8192: 128, 64000: 128} {
		if got := postgresBuffers(total); got != want {
			t.Errorf("of %d MB: %d, want %d", total, got, want)
		}
	}
	var dbs databases
	dbs.Databases = map[string]database{"half": {Site: domain(t, "a.test"), Kind: api.PostgreSQL}, "shop": {Site: domain(t, "b.test"), Kind: api.PostgreSQL, Complete: true}}
	if first, more, other := dbs.secretTimeout(api.PostgreSQL, domain(t, "a.test")), dbs.secretTimeout(api.PostgreSQL, domain(t, "b.test")), dbs.secretTimeout(api.MariaDB, domain(t, "a.test")); first != postgresFirst || more != dbSetTimeout || other != dbSetTimeout || first > api.DBSecretTimeout*3/4 {
		t.Errorf("%s, %s and %s", first, more, other)
	}
}
