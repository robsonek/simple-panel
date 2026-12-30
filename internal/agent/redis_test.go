package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

func TestRedisGolden(t *testing.T) {
	spec := phpSite(t, "general.test")
	for name, text := range map[string]string{"redis": "main 256", "redis-refuse": "second 64 refuse"} {
		conf, unit := redisFiles(spec, 20001, redisInstance(t, text))
		golden(t, name+".conf", conf.data)
		golden(t, name+".service", unit.data)
		if conf.mode != 0o640 || conf.uid != 0 || conf.gid != 20001 {
			t.Errorf("the configuration is %o %d:%d, want one that only root writes and the site reads", conf.mode, conf.uid, conf.gid)
		}
		if socket := api.RedisSocket(spec.User, redisInstance(t, text).Name); !strings.Contains(string(conf.data), "\nunixsocket "+socket+"\n") ||
			filepath.Base(socket) != redisSocketFile || !strings.Contains(string(unit.data), "\nStateDirectory="+strings.TrimPrefix(filepath.Dir(socket), "/var/lib/")+"\n") {
			t.Errorf("the panel looks for the socket at %s, which is not where it is", socket)
		}
		if keepsLog(conf.data) != redisInstance(t, text).Refuse || limitIn(conf.data) != fmt.Sprintf("%dmb", redisInstance(t, text).MemoryMB) {
			t.Errorf("%s: what is in the file is read as %v, %s", name, keepsLog(conf.data), limitIn(conf.data))
		}
	}
}

func TestWhatNeedsARestartOfRedis(t *testing.T) {
	spec := phpSite(t, "a.test")
	conf := func(text string) []byte {
		conf, _ := redisFiles(spec, 1, redisInstance(t, text))
		return conf.data
	}
	if !sameButOnTheFly(conf("main 256"), conf("main 64 refuse")) || !sameButOnTheFly(conf("main 256"), append(conf("main 256"), "# mine\n"...)) {
		t.Error("what a running instance can be told needs a restart")
	}
	if sameButOnTheFly(conf("main 256"), append(conf("main 256"), "maxclients 10\n"...)) || sameButOnTheFly(conf("main 256"), conf("second 256")) {
		t.Error("another setting needs no restart")
	}
	if !keepsLog([]byte("appendonly no\n appendonly \"yes\" \n# appendonly no\n")) || keepsLog([]byte("appendonly yes\nappendonly no\n")) || keepsLog(nil) {
		t.Error("the last line counts")
	}
}

// The order counts: the service of the package must never start, and nobody can change a site while apt
// works, which takes minutes.
func TestRedisApplyInstallsFirst(t *testing.T) {
	s := newServer(t)
	f := s.installsRedis()
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.reset()
	install := s.install
	s.install = func(ctx context.Context, r apt.Runner, p rpc.Progress, names ...string) error {
		for _, lock := range []string{changeLock, siteLock(spec.Domain)} {
			if held, err := s.isHeld(lock); err != nil || held {
				t.Errorf("%s is held while apt works: %v", lock, err)
			}
		}
		return install(ctx, r, p, names...)
	}
	s.mustSetRedis(spec, []string{"main 256"})
	want := []string{"repository redis", "candidates redis redis-server redis-tools", "/usr/bin/systemctl mask redis-server.service", "install redis-server redis-tools"}
	if !slices.Equal(f.did, want) {
		t.Errorf("did %q\nwant %q", f.did, want)
	}
	unit := "sp-redis-sp_a_test_52dcf5-main.service"
	if lines := s.lines(); !s.running[unit] || !s.enabled[unit] || slices.Index(lines, "/usr/bin/systemctl daemon-reload") > slices.Index(lines, "/usr/bin/systemctl start --no-block "+unit) {
		t.Errorf("runs %v, starts with the server %v, ran %q", s.running[unit], s.enabled[unit], lines)
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}

	// Once more, and one that changes something: apt is not asked, and the instance goes on.
	f.did = nil
	s.reset()
	s.mustSetRedis(spec, []string{"main 256"})
	for _, line := range s.lines() {
		if strings.HasPrefix(line, "/usr/bin/systemctl ") {
			t.Errorf("to repeat it runs %q", line)
		}
	}
	s.mustSetRedis(spec, []string{"main 128", "second 64 refuse"})
	if len(f.did) > 0 || s.redis.starts[unit] != 1 || s.redis.running[unit].settings["maxmemory"] != "134217728" {
		t.Errorf("did %q, %+v", f.did, s.redis.running[unit])
	}
}

func TestRedisOfSomebodyElseStays(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(s *server)
		says    string
	}{
		"Redis":          {func(s *server) { s.dpkg = "installed redis-server\ninstalled redis-tools\n" }, "redis-server"},
		"Valkey":         {func(s *server) { s.dpkg = "installed valkey-server\n" }, "valkey-server"},
		"half installed": {func(s *server) { s.dpkg = "half-configured redis-server\n" }, "redis-server"},
		"turned off by him": {func(s *server) {
			s.withRedisPackages()
			s.mustDo(errors.Join(os.Remove(s.at(apt.RedisSource)), os.Remove(s.at(redisOurs))))
		}, "redis-server"},
		"next to our repository": {func(s *server) {
			s.withRedisPackages()
			s.mustDo(errors.Join(os.Remove(s.at(filepath.Join(unitDir, apt.RedisService))), os.Remove(s.at(redisOurs))))
		}, "redis-server"},
		"while apt looks": {func(s *server) {
			s.packages.candidates = nil
			ensure := s.ensureRepo
			s.ensureRepo = func(ctx context.Context, r apt.Runner, repo apt.Repo, p rpc.Progress) error {
				s.dpkg = "installed redis-server\n"
				return ensure(ctx, r, repo, p)
			}
		}, "redis-server"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			f := s.installsRedis()
			spec := phpSite(t, "a.test")
			s.apply(spec)
			candidates := s.packages.candidates
			tt.prepare(s)
			if s.packages.candidates == nil {
				s.packages.candidates = candidates
			}
			before := s.snapshot()
			s.reset()
			err := s.setsRedis(spec, []string{"main 256"})
			wantError(t, err, rpc.CodeConflict, "The package "+tt.says+" is on this server already")
			if !strings.Contains(err.Error(), "sudo apt remove "+tt.says) {
				t.Errorf("nobody says how to go on: %v", err)
			}
			if fmt.Sprint(s.snapshot()) != fmt.Sprint(before) || slices.ContainsFunc(f.did, func(d string) bool { return strings.HasPrefix(d, "install") }) || strings.Contains(strings.Join(s.lines(), "\n"), "mask") {
				t.Errorf("something was changed: %q, %q", f.did, s.lines())
			}
		})
	}
	// Tools alone are no server.
	s := newServer(t)
	s.installsRedis()
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.dpkg = "installed redis-tools\nconfig-files redis-server\n"
	var said []string
	if _, err := s.applyRedis(t.Context(), redisApply(t, spec, []string{"main 256"}), func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(said, "\n"), "The package redis-tools is there already. It is brought to the version of the server") {
		t.Errorf("said %q", said)
	}
}

// Without its mask, the service of the package listens on 127.0.0.1 without a password, for every site. And
// nothing that somebody installs or changes later keeps the instances that are there from being changed.
func TestTheServiceOfThePackageStaysOff(t *testing.T) {
	quiet := func(bool, string) {}
	for name, guard := range map[string]func(s *server, spec api.SiteSpec) error{
		"a change of an instance": func(s *server, spec api.SiteSpec) error { return s.setsRedis(spec, []string{"main 128"}) },
		"the renewal": func(s *server, _ api.SiteSpec) error {
			s.RenewFiles(t.Context())
			return nil
		},
		"an update of packages": func(s *server, _ api.SiteSpec) error { s.Refresh(t.Context(), quiet); return nil },
	} {
		for what, breaks := range map[string]func(s *server){
			"the mask is gone": func(s *server) {
				s.mustDo(os.Remove(s.at(filepath.Join(unitDir, apt.RedisService))))
				s.running[apt.RedisService] = true
			},
			"it runs nevertheless": func(s *server) { s.running[apt.RedisService] = true },
		} {
			s, spec := redisSite(t, "main 256")
			s.write(SetupPath, `{"Finished": true}`)
			s.dpkg += "installed valkey-server\n"
			breaks(s)
			if err := guard(s, spec); err != nil {
				t.Errorf("%s, %s: %v", name, what, err)
			}
			if !s.masked(apt.RedisService) || s.running[apt.RedisService] {
				t.Errorf("%s, %s: masked %v, runs %v", name, what, s.masked(apt.RedisService), s.running[apt.RedisService])
			}
		}
	}
	// That of somebody else is not touched, and neither is what he installs once that of the panel is gone.
	s, _ := redisSite(t)
	s.dpkg = ""
	s.mustDo(s.remove(filepath.Join(unitDir, apt.RedisService)))
	if what, err := s.guardRedis(t.Context()); what != "" || err != nil {
		t.Errorf("removed: %q, %v", what, err)
	}
	s.dpkg = "installed redis-server\n"
	s.running[apt.RedisService] = true
	if what, err := s.guardRedis(t.Context()); what != "" || err != nil || !s.running[apt.RedisService] || s.masked(apt.RedisService) {
		t.Errorf("his own: %q, %v", what, err)
	}
}

// If it cannot be installed, the server is as before: with the mask, a Redis that somebody installs
// himself would never start.
func TestRedisIsNotInstalledFromElsewhere(t *testing.T) {
	for name, tt := range map[string]struct {
		fails func(s *server, f *packages)
		says  string
		keeps bool // the repository and the mask
	}{
		"the repository cannot be reached": {func(s *server, _ *packages) {
			s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { return errors.New("no route to host") }
		}, "cannot be used: no route to host. Nothing was changed. See whether this server reaches it: curl -I https://packages.redis.io/deb/dists/trixie/InRelease", false},
		"another key": {func(s *server, _ *packages) {
			s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error {
				return fmt.Errorf("x: %w", apt.ErrForeignKey)
			}
		}, "a key that this version of the panel does not know", false},
		"apt would take that of Debian": {func(s *server, _ *packages) {
			s.packages.candidates = func(ctx context.Context, _ sysrun.Runner, _ apt.Repo, _ ...string) error {
				return &apt.OtherCandidateError{Package: "redis-server", Version: "5:8.0.2-3"}
			}
		}, "apt would install redis-server 5:8.0.2-3, which is another one. The panel only installs Redis 8.12 of packages.redis.io", false},
		"apt has none": {func(s *server, _ *packages) {
			s.packages.candidates = func(ctx context.Context, _ sysrun.Runner, _ apt.Repo, _ ...string) error {
				return &apt.OtherCandidateError{Package: "redis-server"}
			}
		}, "apt has no version of redis-server that may be installed", false},
		"the installation fails": {func(_ *server, f *packages) { f.fail = errors.New("no space") }, "cannot install Redis", false},
		"it fails, and the owner has tools of Debian": {func(s *server, f *packages) {
			s.dpkg, f.fail = "installed redis-tools\n", errors.New("no space")
		}, "cannot install Redis", false},
		"it fails in the middle": {func(s *server, _ *packages) {
			s.install = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
				s.dpkg = "half-installed redis-server\n"
				return errors.New("no space")
			}
		}, "cannot install Redis", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			f := s.installsRedis()
			spec := phpSite(t, "a.test")
			s.apply(spec)
			before := s.snapshot()
			working := [2]any{s.ensureRepo, s.packages.candidates}
			install := s.install
			tt.fails(s, f)
			err := s.setsRedis(spec, []string{"main 256"})
			wantError(t, err, rpc.CodeFailed, tt.says)
			repo, repoErr := s.hasRedisRepo()
			if repoErr != nil || repo != tt.keeps || s.masked(apt.RedisService) != tt.keeps {
				t.Errorf("the repository is there: %v, the mask: %v", repo, s.masked(apt.RedisService))
			}
			if ours, err := s.exists(redisOurs); err != nil || ours != tt.keeps {
				t.Errorf("the panel takes it for its own: %v, %v", ours, err)
			}
			if left := s.leftOfRedis(spec.User.String()); len(left) > 0 || !tt.keeps && fmt.Sprint(s.snapshot()) != fmt.Sprint(before) {
				t.Errorf("%s is left", left)
			}
			// Once the reason is gone, it goes on from there.
			s.ensureRepo = working[0].(func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error)
			s.packages.candidates = working[1].(func(context.Context, sysrun.Runner, apt.Repo, ...string) error)
			s.install, f.fail, f.did = install, nil, nil
			if tt.keeps {
				f.broken = []string{"redis-server"}
				s.packages.finish = func(context.Context, apt.Runner, rpc.Progress, []apt.Update) error {
					s.dpkg, f.broken = "", nil
					return nil
				}
			}
			s.mustSetRedis(spec, []string{"main 256"})
			if !strings.Contains(strings.Join(f.did, "\n"), "install redis-server") {
				t.Errorf("did %q", f.did)
			}
		})
	}
}

// As long as a site comes back from a backup, or the undoing of that is open, nobody else changes it.
func TestNoRedisForASiteThatIsBeingRestored(t *testing.T) {
	s, _, _ := backupServer(t)
	f := s.installsRedis()
	spec := phpSite(t, "a.test")
	j := &restoreJournal{Site: spec.Domain, Phase: phasePreparing}
	s.mustDo(s.beginJournal(t.Context(), j, nil, nil, nil))
	j.Created = true
	s.mustDo(s.saveJournal(j))
	wantError(t, s.setsRedis(spec, []string{"main 256"}), rpc.CodeConflict, "a restore of a.test has not ended")
	if len(f.did) > 0 || len(s.leftOfRedis(spec.User.String())) > 0 {
		t.Errorf("did %q", f.did)
	}
}

func TestRedisRequestsThatAreRefused(t *testing.T) {
	spec := phpSite(t, "a.test")
	good := redisApply(t, spec, []string{"main 256"})
	for name, tt := range map[string]struct {
		change     func(req *api.RedisApply)
		code, says string
	}{
		"the user of another site":     {func(r *api.RedisApply) { r.User = ident.DeriveSiteUser(domain(t, "b.test")) }, rpc.CodeInvalid, "the user of a.test must be"},
		"no list of what goes":         {func(r *api.RedisApply) { r.Remove = nil }, rpc.CodeInvalid, "which instances of Redis are to go"},
		"the same twice":               {func(r *api.RedisApply) { r.Instances = append(r.Instances, r.Instances[0]) }, rpc.CodeInvalid, "twice"},
		"to stay and to go":            {func(r *api.RedisApply) { r.Remove = []ident.RedisName{r.Instances[0].Name} }, rpc.CodeInvalid, "to go and to stay"},
		"too little memory":            {func(r *api.RedisApply) { r.Instances[0].MemoryMB = 15 }, rpc.CodeInvalid, "at least 16 MB"},
		"less than nothing":            {func(r *api.RedisApply) { r.Instances[0].MemoryMB = -1 }, rpc.CodeInvalid, "at least 16 MB"},
		"nonsense":                     {func(r *api.RedisApply) { r.Instances[0].MemoryMB = api.RedisMemoryLimit + 1 }, rpc.CodeInvalid, "at most 1048576 MB"},
		"new, but not wanted":          {func(r *api.RedisApply) { r.New = []ident.RedisName{redisNamed(t, "second")} }, rpc.CodeInvalid, "Redis second is new, but not among the instances"},
		"more than half of the memory": {func(r *api.RedisApply) { r.Instances[0].MemoryMB = 977 }, rpc.CodeInvalid, "at most 976 MB"},
		"a site that is not there":     {func(r *api.RedisApply) { r.Site = domain(t, "b.test"); r.User = ident.DeriveSiteUser(r.Site) }, rpc.CodeConflict, "there is no site b.test"},
	} {
		s := newServer(t)
		s.write("/proc/meminfo", "MemTotal: 2000000 kB\n")
		f := s.installsRedis()
		s.apply(spec)
		req := good
		req.Instances = slices.Clone(good.Instances)
		tt.change(&req)
		_, err := s.applyRedis(t.Context(), req, quiet)
		wantError(t, err, tt.code, tt.says)
		if len(f.did) > 0 || len(s.leftOfRedis(spec.User.String())) > 0 {
			t.Errorf("%s: something was done: %q", name, f.did)
		}
	}
	// Exactly half is possible, and more if it has that already.
	s, spec := redisSite(t, "main 976")
	s.write("/proc/meminfo", "MemTotal: 1000000 kB\n")
	s.mustSetRedis(spec, []string{"main 976", "second 488 refuse"})
	wantError(t, s.setsRedis(spec, []string{"main 977", "second 488 refuse"}), rpc.CodeInvalid, "at most 488 MB")
}

func TestOnlyASiteWithPHPHasRedis(t *testing.T) {
	s, spec := redisSite(t)
	static := staticSite(t, "b.test")
	s.apply(static)
	wantError(t, s.setsRedis(static, []string{"main 256"}), rpc.CodeConflict, "only a site with PHP")
	s.mustSetRedis(spec, []string{"main 256"})
	before := s.snapshot()
	without := staticSite(t, "a.test")
	_, err := s.applyCertified(t.Context(), without, quiet)
	wantError(t, err, rpc.CodeConflict, "a.test has Redis, which only a site with PHP can have. Remove it on the tab Redis first")
	if fmt.Sprint(s.snapshot()) != fmt.Sprint(before) {
		t.Error("something was changed")
	}
	s.mustSetRedis(spec, nil, "main")
	s.apply(without)
}

func TestRemovedRedisIsGone(t *testing.T) {
	s, spec := redisSite(t, "main 256", "second 64 refuse")
	user := spec.User.String()
	s.redisHas(spec, "second", "jobs")
	s.reset()
	s.mustSetRedis(spec, []string{"main 256"}, "second")
	// Whoever waits for its end has killed it before: it has all the time that the unit gives it otherwise.
	var ends []string
	for _, c := range s.Calls() {
		if line := strings.Join(c.Args, " "); c.Path == systemctl && strings.HasSuffix(line, "-second.service") && (strings.HasPrefix(line, "stop ") || strings.HasPrefix(line, "kill ")) {
			ends = append(ends, strings.TrimSuffix(line, " "+redisUnit(user, redisNamed(t, "second"))+".service"))
		}
	}
	wantCalls(t, ends, []string{"stop --no-block", "kill --kill-whom=all --signal=KILL", "stop"})
	for _, left := range s.leftOfRedis(user) {
		if strings.Contains(left, "second") {
			t.Errorf("%s is left", left)
		}
	}
	if s.redisHolds(spec, "main") != "" || !s.enabled[redisUnit(user, redisNamed(t, "main"))+".service"] || s.enabled[redisUnit(user, redisNamed(t, "second"))+".service"] {
		t.Error("the other instance is not as before")
	}
	// A new one with this name knows nothing of it, and to remove what is not there is no mistake.
	s.mustSetRedis(spec, []string{"main 256", "second 64 refuse"})
	if data := s.redisHolds(spec, "second"); data != "" {
		t.Errorf("a new instance has %q", data)
	}
	s.mustSetRedis(spec, nil, "main", "second")
	s.mustSetRedis(spec, nil, "main", "second")
	if left := s.leftOfRedis(user); len(left) > 0 {
		t.Errorf("%q is left", left)
	}
}

// Whatever a deletion has left when it was cut off, the next change of the site finishes it, and nobody
// takes the instance for one that is there.
func TestADeletionOfRedisThatWasCutOffIsFinished(t *testing.T) {
	for _, at := range []string{"systemctl stop", "systemctl disable", "daemon-reload", "/usr/bin/rm"} {
		s, spec := redisSite(t, "second 64 refuse")
		s.redisHas(spec, "second", "jobs")
		s.fail[at] = "no"
		if err := s.setsRedis(spec, nil, "second"); err == nil {
			t.Fatalf("%s: no error", at)
		}
		delete(s.fail, at)
		if state := s.status(spec); !slices.Contains(state.Drift, "the deletion of Redis second was interrupted") {
			t.Errorf("%s: drift %q", at, state.Drift)
		}
		if record, _, err := s.siteSettings(spec.Domain); err != nil || len(record.Redis) > 0 {
			t.Errorf("%s: the panel gets %+v, %v", at, record.Redis, err)
		}
		if at == "daemon-reload" { // somebody wants a new one before that
			s.mustSetRedis(spec, []string{"second 64 refuse"})
			if data := s.redisHolds(spec, "second"); data != "" {
				t.Errorf("%s: a new instance has %q", at, data)
			}
			continue
		}
		s.apply(spec)
		if left := s.leftOfRedis(spec.User.String()); len(left) > 0 {
			t.Errorf("%s: %q is left", at, left)
		}
	}
}

func TestWhatThePanelDoesNotKnowStays(t *testing.T) {
	s, spec := redisSite(t, "main 256", "second 64 refuse")
	s.redisHas(spec, "second", "jobs")
	var said []string
	if _, err := s.applyRedis(t.Context(), redisApply(t, spec, []string{"main 128"}), func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(said, "\n"), "Redis second stays as it is") || s.redisHolds(spec, "second") != "jobs" {
		t.Errorf("said %q, it has %q", said, s.redisHolds(spec, "second"))
	}
}

// An instance reads at its start only what it has written in the way that its configuration names. So
// each change has to bring all of its data there first.
func TestAnotherWayToKeepDataLosesNothing(t *testing.T) {
	for _, tt := range []struct{ from, to, left string }{
		{"main 256", "main 256 refuse", redisCopy},
		{"main 256 refuse", "main 256", redisLog},
		{"main 256", "main 512 refuse", redisCopy},
		{"main 256 refuse", "main 64", redisLog},
	} {
		s, spec := redisSite(t, tt.from)
		unit := redisUnit(spec.User.String(), redisNamed(t, "main")) + ".service"
		s.redisHas(spec, "main", "one")
		s.running[unit] = false
		s.stopRedisUnit(unit)
		s.systemctlCall([]string{"start", unit}) // so the disk has "one" in the present way
		s.redisHas(spec, "main", "two")
		s.mustSetRedis(spec, []string{tt.to})
		f := s.redis.running[unit]
		if f.data != "two" || s.redis.starts[unit] != 2 {
			t.Errorf("%s to %s: it has %q after %d starts", tt.from, tt.to, f.data, s.redis.starts[unit])
		}
		wanted := redisInstance(t, tt.to)
		if policy := map[bool]string{true: "noeviction", false: "allkeys-lru"}[wanted.Refuse]; f.keepsLog() != wanted.Refuse || (f.settings["save"] == "") != wanted.Refuse ||
			f.settings["maxmemory-policy"] != policy || f.settings["maxmemory"] != fmt.Sprint(wanted.MemoryMB<<20) {
			t.Errorf("%s to %s: it runs with %q", tt.from, tt.to, f.settings)
		}
		if ok, err := s.exists(filepath.Join(redisData(spec.User.String(), wanted.Name), tt.left)); ok || err != nil {
			t.Errorf("%s to %s: %s is left, %v", tt.from, tt.to, tt.left, err)
		}
		s.crashRedis(spec, "main")
		if data := s.redisHolds(spec, "main"); data != "two" {
			t.Errorf("%s to %s: after a crash it has %q", tt.from, tt.to, data)
		}
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("%s to %s: drift %q", tt.from, tt.to, state.Drift)
		}
	}
}

// After a failure, Redis waits for up to an hour until it tries to write its log again. Nobody can wait for
// that.
func TestALogThatCouldNotBeWrittenIsBegunAnew(t *testing.T) {
	s, spec := redisSite(t, "main 256")
	f := s.redis.running[redisUnit(spec.User.String(), redisNamed(t, "main"))+".service"]
	s.redisHas(spec, "main", "one")
	f.settings["appendonly"], f.logFailed, f.logs = "yes", true, 3 // the site has tried it when the disk was full
	s.mustSetRedis(spec, []string{"main 256 refuse"})
	s.crashRedis(spec, "main")
	if data := s.redisHolds(spec, "main"); data != "one" {
		t.Errorf("it has %q", data)
	}
}

// One that does not run has its data only on the disk, and in the present way.
func TestAnInstanceThatDoesNotRunIsStartedFirst(t *testing.T) {
	for from, to := range map[string]string{"main 256": "main 256 refuse", "main 256 refuse": "main 256"} {
		s, spec := redisSite(t, from)
		s.redisHas(spec, "main", "one")
		s.systemctlCall([]string{"stop", redisUnit(spec.User.String(), redisNamed(t, "main")) + ".service"})
		s.mustSetRedis(spec, []string{to})
		s.crashRedis(spec, "main")
		if data := s.redisHolds(spec, "main"); data != "one" {
			t.Errorf("%s to %s: it has %q", from, to, data)
		}
	}
	// If it does not start, nothing is changed.
	s, spec := redisSite(t, "main 256")
	unit := redisUnit(spec.User.String(), redisNamed(t, "main")) + ".service"
	s.redisHas(spec, "main", "one")
	s.systemctlCall([]string{"stop", unit})
	before := s.snapshot()
	s.redis.broken[unit], s.journal = true, "Fatal error loading the DB"
	wantError(t, s.setsRedis(spec, []string{"main 256 refuse"}), rpc.CodeFailed, "Redis main does not start: Fatal error loading the DB")
	if fmt.Sprint(s.snapshot()) != fmt.Sprint(before) {
		t.Error("its files were changed")
	}
}

// With a full disk it cannot write its data in the other way. It stays as it is then, in all respects.
func TestAChangeThatTheDiskHasNoRoomForIsRefused(t *testing.T) {
	for from, to := range map[string]string{"main 256": "main 512 refuse", "main 256 refuse": "main 512"} {
		s, spec := redisSite(t, from)
		unit := redisUnit(spec.User.String(), redisNamed(t, "main")) + ".service"
		s.redisHas(spec, "main", "one")
		// These two mean nothing in the other way.
		settings := func() string {
			own := maps.Clone(s.redis.running[unit].settings)
			delete(own, "appendfsync")
			delete(own, "stop-writes-on-bgsave-error")
			return fmt.Sprint(own)
		}
		before, had := s.snapshot(), settings()
		s.redis.full = true
		wantError(t, s.setsRedis(spec, []string{to}), rpc.CodeFailed, "Redis main stays as it was, because it could not write its data. The disk may be full")
		if fmt.Sprint(s.snapshot()) != fmt.Sprint(before) {
			t.Errorf("%s to %s: its files were changed", from, to)
		}
		if has := settings(); has != had {
			t.Errorf("%s to %s: it runs with\n%s\nand not\n%s", from, to, has, had)
		}
		s.redis.full = false
		s.mustSetRedis(spec, []string{to})
	}
}

func TestALimitBelowWhatIsInUse(t *testing.T) {
	const mb = 1 << 20
	for _, tt := range []struct {
		from, to string
		used     int64
		refused  bool
	}{
		{"main 256 refuse", "main 64 refuse", 65 * mb, true},
		{"main 256 refuse", "main 64 refuse", 64 * mb, false},
		{"main 256", "main 64 refuse", 65 * mb, true},
		{"main 256", "main 64", 200 * mb, false}, // that is what a cache is for
		{"main 256 refuse", "main 64", 200 * mb, false},
		{"main 64 refuse", "main 256 refuse", 64 * mb, false}, // full, so it gets more
		{"main 64 refuse", "main 64 refuse", 65 * mb, false},  // nobody has asked for a change
	} {
		s, spec := redisSite(t, tt.from)
		s.redis.running[redisUnit(spec.User.String(), redisNamed(t, "main"))+".service"].used = tt.used
		before := s.snapshot()
		err := s.setsRedis(spec, []string{tt.to})
		if !tt.refused {
			if err != nil {
				t.Errorf("%+v: %v", tt, err)
			}
			continue
		}
		wantError(t, err, rpc.CodeConflict, "Redis main has 65 MB in use, which is more than the 64 MB")
		if fmt.Sprint(s.snapshot()) != fmt.Sprint(before) {
			t.Errorf("%+v: something was changed", tt)
		}
	}
}

// hostile are the ways in which an instance can fail to answer.
var hostile = map[string]func(ctx context.Context, unit string, commands [][]string) (string, error){
	"not at all": nil,
	"nonsense":   func(context.Context, string, [][]string) (string, error) { return "<html>", nil },
	"too few":    func(context.Context, string, [][]string) (string, error) { return `[{"Values":["OK"]}]`, nil },
	"no numbers": func(context.Context, string, [][]string) (string, error) {
		return `[{"Values":["maxmemory","much","appendonly","yes"]},{"Values":["used_memory:-5\r\n"]}]`, nil
	},
	"nothing in it": func(context.Context, string, [][]string) (string, error) { return `[{},{}]`, nil },
	"too much": func(context.Context, string, [][]string) (string, error) {
		// All of it is right, but for its length.
		return `[{"Values":["maxmemory","1","maxmemory-policy","allkeys-lru","appendonly","no","save",""]},` +
			`{"Values":["used_memory:1\r\nevicted_keys:0\r\nrdb_bgsave_in_progress:0\r\naof_rewrite_in_progress:0\r\naof_rewrite_scheduled:0\r\naof_rewrites:0\r\nrdb_saves:0\r\n` +
			`rdb_last_bgsave_status:ok\r\naof_last_bgrewrite_status:ok\r\naof_last_write_status:ok\r\nx:` + strings.Repeat("a", 3<<20) + `"]}]`, nil
	},
	"a script": func(_ context.Context, _ string, commands [][]string) (string, error) {
		busy := `{"Error":"BUSY Redis is busy running a script. You can only call SCRIPT KILL or SHUTDOWN NOSAVE."}`
		return "[" + strings.TrimSuffix(strings.Repeat(busy+",", len(commands)), ",") + "]", nil
	},
	"an error that is long": func(_ context.Context, _ string, commands [][]string) (string, error) {
		long := `{"Error":"` + strings.Repeat("ż\\u001b[31m", 5000) + `"}`
		return "[" + strings.TrimSuffix(strings.Repeat(long+",", len(commands)), ",") + "]", nil
	},
}

// The site can have put anything in the place of an instance.
func TestAnInstanceThatGivesNoGoodAnswer(t *testing.T) {
	patience := redisPatience
	redisPatience = 50 * time.Millisecond
	defer func() { redisPatience = patience }()
	for name, says := range hostile {
		inBubble(t, name, func(t *testing.T) {
			s, spec := redisSite(t, "main 256", "second 64 refuse")
			if says == nil {
				s.hang = func(line string) bool { return strings.HasSuffix(line, "-main/redis.sock") }
			}
			s.redisHas(spec, "main", "one")
			s.redis.says = func(ctx context.Context, unit string, commands [][]string) (string, error) {
				if says != nil && strings.Contains(unit, "-main.") {
					return says(ctx, unit, commands)
				}
				return "", nil
			}
			status, err := s.redisStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
			if err != nil || len(status.Instances) != 2 {
				t.Fatalf("%+v, %v", status, err)
			}
			main, second := status.Instances[0], status.Instances[1]
			if !strings.HasPrefix(main.Problem, "It runs, but gives no answer that makes sense") || len(main.Problem) > 500 || strings.Contains(main.Problem, "\x1b") ||
				main.State != api.ServiceRuns || main.UsedBytes != 0 || main.LimitBytes != 0 || main.Refusing {
				t.Errorf("%+v", main)
			}
			if second.Problem != "" || second.LimitBytes != 64<<20 {
				t.Errorf("the other one: %+v", second)
			}
			// It stays as it is, but does not keep anybody from the other one, or from getting rid of it.
			before := s.snapshot()
			err = s.setsRedis(spec, []string{"main 256 refuse", "second 64 refuse"})
			wantError(t, err, rpc.CodeFailed, "Redis main stays as it was, because it")
			if len(err.Error()) > 500 || fmt.Sprint(s.snapshot()) != fmt.Sprint(before) {
				t.Errorf("something was changed, or the message is long: %v", err)
			}
			s.mustSetRedis(spec, []string{"main 256", "second 128 refuse"})
			s.apply(spec)
			s.mustSetRedis(spec, []string{"second 128 refuse"}, "main")
		})
	}
}

func TestRedisStatus(t *testing.T) {
	s, spec := redisSite(t)
	ask := func() api.RedisStatus {
		t.Helper()
		status, err := s.redisStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	if status := ask(); status.Instances == nil || len(status.Instances) > 0 {
		t.Errorf("without any: %+v", status)
	}
	s.mustSetRedis(spec, []string{"main 64", "second 64 refuse"})
	main := s.redis.running[redisUnit(spec.User.String(), redisNamed(t, "main"))+".service"]
	second := s.redis.running[redisUnit(spec.User.String(), redisNamed(t, "second"))+".service"]
	main.used, second.used = 64<<20, 63<<20
	status := ask()
	want := api.RedisInstanceStatus{RedisInstance: redisInstance(t, "main 64"), State: api.ServiceRuns, Socket: "/var/lib/simple-panel/redis/sp_a_test_52dcf5-main/redis.sock", UsedBytes: 64 << 20, LimitBytes: 64 << 20}
	if got := status.Instances[0]; got != want {
		t.Errorf("a full cache:\n%+v\nwant\n%+v", got, want)
	}
	if got := status.Instances[1]; got.Refusing || got.Problem != "" {
		t.Errorf("nearly full: %+v", got)
	}
	second.used = 64 << 20
	if got := ask().Instances[1]; !got.Refusing || got.Problem != "" {
		t.Errorf("full: %+v", got)
	}
	second.used, s.redis.full, main.copyFailed = 1, true, true
	status = ask()
	if got := status.Instances[1]; !got.Refusing || !strings.Contains(got.Problem, "It cannot write to the disk, and takes no new data") {
		t.Errorf("a full disk: %+v", got)
	}
	if got := status.Instances[0]; got.Refusing || !strings.Contains(got.Problem, "Its last copy to the disk has failed") {
		t.Errorf("a full disk: %+v", got)
	}
	s.redis.full, main.copyFailed = false, false
	main.settings["maxmemory"] = "0"
	if got := ask().Instances[0]; got.LimitBytes != 0 || got.MemoryMB != 64 || !got.Altered || got.Problem != "" {
		t.Errorf("changed by the site: %+v", got)
	}
	s.mustSetRedis(spec, []string{"main 64", "second 64 refuse"})
	if got := ask().Instances[0]; got.LimitBytes != 64<<20 || got.Problem != "" {
		t.Errorf("saved again: %+v", got)
	}
	// The site keeps the data of both in the other way.
	main.settings["appendonly"], second.settings["appendonly"], second.settings["save"] = "yes", "no", "60 1"
	main.writeLog(s)
	if status := ask(); !status.Instances[0].Altered || !status.Instances[1].Altered {
		t.Errorf("another way: %+v", status.Instances)
	}
	s.mustSetRedis(spec, []string{"main 64", "second 64 refuse"})
	if status := ask(); status.Instances[0].Altered || status.Instances[1].Altered || second.settings["save"] != "" || main.settings["save"] == "" {
		t.Errorf("another way, saved again: %+v", status.Instances)
	}
	if ok, err := s.exists(filepath.Join(redisData(spec.User.String(), redisNamed(t, "main")), redisLog)); ok || err != nil {
		t.Errorf("the log of the cache is left, %v", err)
	}
	for state, want := range map[string]string{"failed failed": "It does not run. To see why, run on the server: sudo journalctl -u sp-redis-sp_a_test_52dcf5-main.service", "activating start": "It is reading its data"} {
		s.states["sp-redis-sp_a_test_52dcf5-main.service"] = state
		if got := ask().Instances[0]; !strings.HasPrefix(got.Problem, want) || got.State == api.ServiceRuns {
			t.Errorf("%s: %+v", state, got)
		}
	}
	if status, err := s.redisStatus(t.Context(), api.SiteRef{Domain: domain(t, "b.test")}, quiet); err != nil || len(status.Instances) > 0 {
		t.Errorf("no such site: %+v, %v", status, err)
	}
}

func TestADisabledSiteKeepsItsRedis(t *testing.T) {
	s, spec := redisSite(t, "main 256", "second 64 refuse")
	s.redisHas(spec, "second", "jobs")
	spec.Enabled = false
	s.apply(spec)
	unit := redisUnit(spec.User.String(), redisNamed(t, "second")) + ".service"
	if s.redisHolds(spec, "second") != "jobs" || s.redis.starts[unit] != 1 || s.running[fpmUnit(spec.User.String())+".service"] {
		t.Errorf("it has %q after %d starts", s.redisHolds(spec, "second"), s.redis.starts[unit])
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
	// It can also be changed, and a new one needs the slice that PHP is not in.
	s.mustSetRedis(spec, []string{"main 128", "second 64 refuse"})
}

func TestTheRedisOfADeletedSiteIsGone(t *testing.T) {
	s, _, _ := backupServer(t)
	s.withRedisPackages()
	spec := phpSite(t, "a.test")
	s.mustSetRedis(spec, []string{"main 256", "second 64 refuse"})
	s.redisHas(spec, "second", "jobs")
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if left := s.leftOfRedis(spec.User.String()); len(left) > 0 {
		t.Errorf("%q is left", left)
	}
	s.apply(spec)
	if status, err := s.redisStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet); err != nil || len(status.Instances) > 0 {
		t.Errorf("a new site with this name has %+v, %v", status, err)
	}
}

// What a queue has belongs to the databases: beside those of the backup, jobs would do again what was
// done since then, or fail.
func TestRedisAndRestore(t *testing.T) {
	for name, tt := range map[string]struct {
		o     RestoreOptions
		empty bool
	}{
		"everything":    {RestoreOptions{}, true},
		"the databases": {RestoreOptions{Databases: true}, true},
		"the files":     {RestoreOptions{Files: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := backupServer(t)
			s.withRedisPackages()
			spec := phpSite(t, "a.test")
			s.mustSetRedis(spec, []string{"main 256", "second 64 refuse"})
			s.backUp(t)
			s.redisHas(spec, "main", "pages")
			s.redisHas(spec, "second", "jobs")
			tt.o.Site, tt.o.WithoutBackup = spec.Domain, true
			var said []string
			if err := s.Restore(t.Context(), tt.o, func(line string) { said = append(said, line) }); err != nil {
				t.Fatal(err)
			}
			want := [2]string{"pages", "jobs"}
			if tt.empty {
				want = [2]string{}
			}
			if got := [2]string{s.redisHolds(spec, "main"), s.redisHolds(spec, "second")}; got != want {
				t.Errorf("they have %q and not %q", got, want)
			}
			if strings.Contains(strings.Join(said, "\n"), "Redis starts empty") != tt.empty {
				t.Errorf("said %q", said)
			}
			if entries, err := os.ReadDir(s.at(redisDataDir)); err != nil || len(entries) != 2 {
				t.Errorf("%v, %v", entries, err)
			}
			if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
				t.Errorf("%+v", state)
			}
		})
	}
}

// After a restore that failed or was cut off, the site has its databases from before, and so its jobs.
func TestRedisIsAsBeforeAfterARestoreThatFailed(t *testing.T) {
	prepare := func(t *testing.T) (*server, *fakeRestic, *mariaServer, api.SiteSpec) {
		s, r, m := backupServer(t)
		s.withRedisPackages()
		spec := phpSite(t, "a.test")
		s.mustSetRedis(spec, []string{"main 256", "second 64 refuse"})
		s.backUp(t)
		s.write("/var/www/a.test/public/index.html", "two")
		s.redisHas(spec, "second", "jobs")
		return s, r, m, spec
	}
	o := RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}
	s, _, _, spec := prepare(t)
	s.failOnce, s.fail["restart "+fpmUnit(spec.User.String())] = true, "no"
	if err := s.Restore(t.Context(), o, quiet); err == nil || !strings.Contains(err.Error(), "The site is as it was before") {
		t.Fatalf("%v", err)
	}
	if data := s.redisHolds(spec, "second"); data != "jobs" {
		t.Errorf("after a failure it has %q", data)
	}

	s, r, m, spec := prepare(t)
	var points crashes
	points.watch(t, s, r, m)
	if err := s.Restore(t.Context(), o, quiet); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, point := range points {
		s, _, m := point.start(t)
		if err := s.finishRestores(t.Context()); err != nil {
			t.Errorf("before %q: %v", point.line, err)
		}
		restored, data := strings.Contains(siteContent(t, s, m), "index.html: one"), s.redisHolds(spec, "second")
		seen[data]++
		if restored != (data == "") {
			t.Errorf("before %q: the backup is in place: %v, and Redis has %q", point.line, restored, data)
		}
		if entries, err := os.ReadDir(s.at(redisDataDir)); err != nil || len(entries) != 2 {
			t.Errorf("before %q: %v, %v", point.line, entries, err)
		}
	}
	if seen["jobs"] == 0 || seen[""] == 0 || len(seen) != 2 {
		t.Errorf("%v", seen)
	}
}

func TestARestoredSiteHasItsRedisAgain(t *testing.T) {
	prepare := func(t *testing.T) (*server, api.SiteSpec) {
		s, _, _ := backupServer(t)
		s.write("/proc/meminfo", "MemTotal: 2000000 kB\n")
		s.withRedisPackages()
		spec := phpSite(t, "a.test")
		s.mustSetRedis(spec, []string{"main 900", "second 64 refuse"})
		s.redisHas(spec, "second", "jobs")
		s.backUp(t)
		if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
		return s, spec
	}
	// With the command of root, and as the button of the panel has it done.
	for _, panel := range []bool{false, true} {
		s, spec := prepare(t)
		o := RestoreOptions{Site: spec.Domain}
		if panel {
			o.Place, o.Snapshot, o.OnlyMissing, o.NoWait = api.BackupLocal, s.backups(t, "a.test").Snapshots[0].ID, true, true
		}
		if err := s.Restore(t.Context(), o, quiet); err != nil {
			t.Fatal(err)
		}
		record, ok, err := s.siteSettings(spec.Domain)
		if err != nil || !ok || len(record.Redis) != 2 || record.Redis[1] != redisInstance(t, "second 64 refuse") || s.redisHolds(spec, "main") != "" || s.redisHolds(spec, "second") != "" {
			t.Errorf("by the panel %v: it gets %+v, %v; the queue has %q", panel, record.Redis, err, s.redisHolds(spec, "second"))
		}
		if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("by the panel %v: %+v", panel, state)
		}
	}

	s, spec := prepare(t)
	s.write("/proc/meminfo", "MemTotal: 1000000 kB\n") // another server
	var said []string
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	status, err := s.redisStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
	if err != nil || len(status.Instances) != 2 || status.Instances[0].RedisInstance != redisInstance(t, "main 488") || status.Instances[1].RedisInstance != redisInstance(t, "second 64 refuse") || s.redisHolds(spec, "second") != "" {
		t.Errorf("%+v, %v", status, err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "Redis main gets 488 MB of memory instead of 900 MB") || !strings.Contains(text, "Redis is empty now") {
		t.Errorf("said %q", said)
	}

	// Something fails at the first one. The site is back, and saving Redis again does what is left.
	s, spec = prepare(t)
	s.failOnce, s.fail["Job -- "+redisUnit(spec.User.String(), redisNamed(t, "main"))] = true, "no"
	said = nil
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "Warning: the site is back, but its Redis is not as it was") || !strings.Contains(text, "Save it again on the tab Redis") || strings.Contains(text, "Redis is empty now") {
		t.Errorf("said %q", said)
	}
	s.mustSetRedis(spec, []string{"main 900", "second 64 refuse"})
	if state := s.status(spec); len(state.Drift) > 0 || s.redisHolds(spec, "main") != "" || s.redisHolds(spec, "second") != "" {
		t.Errorf("saved again: %+v", state)
	}

	// Without the packages, the site comes back nevertheless.
	s, spec = prepare(t)
	s.dpkg = ""
	s.mustDo(os.Remove(s.at(apt.RedisSource)))
	s.mustDo(os.Remove(s.at(filepath.Join(unitDir, apt.RedisService))))
	s.installsRedis()
	s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { return errors.New("no route to host") }
	said = nil
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "Warning: the site is restored without its Redis") || !strings.Contains(text, "Add it again on the tab Redis") {
		t.Errorf("said %q", said)
	}
	if left := s.leftOfRedis(spec.User.String()); len(left) > 0 || !s.status(spec).Exists {
		t.Errorf("%q is there, and the site: %v", left, s.status(spec).Exists)
	}
}

func TestWhichRecordsOfRedisAreRight(t *testing.T) {
	s := newServer(t)
	record := &siteRecord{Version: recordVersion, SiteRecord: api.SiteRecord{Spec: phpSite(t, "a.test"), Redis: []api.RedisInstance{redisInstance(t, "main 256")}}}
	if err := s.checkRecord(record, record.Spec.Domain); err != nil {
		t.Error(err)
	}
	for name, change := range map[string]func(r *siteRecord){
		"no memory": func(r *siteRecord) { r.Redis[0].MemoryMB = 0 },
		"no PHP":    func(r *siteRecord) { r.Spec = staticSite(t, "a.test") },
		"twice":     func(r *siteRecord) { r.Redis = append(r.Redis, r.Redis[0]) },
		"no name":   func(r *siteRecord) { r.Redis[0].Name = ident.RedisName{} },
	} {
		bad := *record
		bad.Redis = slices.Clone(record.Redis)
		change(&bad)
		if err := s.checkRecord(&bad, record.Spec.Domain); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// Files of an earlier version are written again. An instance only restarts for what it cannot be told
// while it runs.
func TestRedisFilesOfAnEarlierVersion(t *testing.T) {
	s, spec := redisSite(t, "main 256", "second 64 refuse")
	s.write(SetupPath, `{"Finished": true}`)
	s.running[nginxService] = true
	s.write("/etc/apt/apt.conf.d/README", "")
	user := spec.User.String()
	main, second := redisNamed(t, "main"), redisNamed(t, "second")
	s.redisHas(spec, "second", "jobs")
	starts := func() [2]int {
		return [2]int{s.redis.starts[redisUnit(user, main)+".service"], s.redis.starts[redisUnit(user, second)+".service"]}
	}
	renew := func(what string, want [2]int) {
		t.Helper()
		if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil {
			t.Fatal(err)
		}
		for _, f := range redisFilesOf(spec, 0, []api.RedisInstance{redisInstance(t, "main 256"), redisInstance(t, "second 64 refuse")}) {
			if s.read(f.path) != string(f.data) {
				t.Errorf("%s: %s is not that of this version", what, f.path)
			}
		}
		if got := starts(); got != want || s.redisHolds(spec, "second") != "jobs" {
			t.Errorf("%s: started %v times, want %v; it has %q", what, got, want, s.redisHolds(spec, "second"))
		}
	}
	s.outdate(redisConfPath(user, main), redisConfPath(user, second))
	renew("a comment", [2]int{1, 1})
	s.writeAsPanel(redisConfPath(user, main), s.read(redisConfPath(user, main))+"maxclients 10\n")
	renew("a setting", [2]int{2, 1})
	s.outdate(redisUnitPath(user, second))
	renew("a unit", [2]int{2, 2})

	// If it does not restart, that is tried again, although its files are right by then.
	s.outdate(redisUnitPath(user, second))
	s.fail["restart --no-block "+redisUnit(user, second)] = "no"
	if err := s.renewSite(gently(t.Context()), spec.Domain); err == nil {
		t.Error("an instance does not restart, and nobody says so")
	}
	delete(s.fail, "restart --no-block "+redisUnit(user, second))
	renew("once more", [2]int{2, 3})
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}

	// What somebody has changed by hand stays, until somebody saves the instance again.
	mine := s.read(redisConfPath(user, main)) + "maxclients 11\n"
	s.write(redisConfPath(user, main), mine)
	if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil || s.read(redisConfPath(user, main)) != mine {
		t.Errorf("%v, it is now\n%s", err, s.read(redisConfPath(user, main)))
	}
	if state := s.status(spec); !slices.Contains(state.ByHand, redisConfPath(user, main)) {
		t.Errorf("%+v", state)
	}
	s.mustSetRedis(spec, []string{"main 256"})
	if strings.Contains(s.read(redisConfPath(user, main)), "maxclients") || starts()[0] != 3 {
		t.Errorf("after %v starts:\n%s", starts(), s.read(redisConfPath(user, main)))
	}
}

// Somebody has given an instance the other way to keep its data by hand. As long as his file stays, nothing
// that it needs may be deleted.
func TestAWayChosenByHandLosesNothing(t *testing.T) {
	s, spec := redisSite(t, "main 256")
	user, main := spec.User.String(), redisNamed(t, "main")
	log, _ := redisFiles(spec, 0, redisInstance(t, "main 256 refuse"))
	s.redisHas(spec, "main", "jobs")
	s.redis.running[redisUnit(user, main)+".service"].writeLog(s)
	s.write(redisConfPath(user, main), string(log.data)+"# mine\n")
	s.systemctlCall([]string{"restart", redisUnit(user, main) + ".service"})
	if err := s.mark(redisMarker(user, main), markApply); err != nil { // the worst moment
		t.Fatal(err)
	}
	if err := s.followRedis(gently(t.Context()), spec, 20000); err != nil {
		t.Fatal(err)
	}
	s.crashRedis(spec, "main")
	if data := s.redisHolds(spec, "main"); data != "jobs" {
		t.Errorf("it has %q", data)
	}
	// Saved again, it is as the panel wants it, with its data.
	s.mustSetRedis(spec, []string{"main 256"})
	s.crashRedis(spec, "main")
	if data := s.redisHolds(spec, "main"); data != "jobs" || keepsLog([]byte(s.read(redisConfPath(user, main)))) {
		t.Errorf("it has %q", data)
	}
}

// A change that is cut off before any program that it runs is finished when it is asked for again, and
// loses nothing that the instance has promised to keep.
func TestAChangeOfRedisSurvivesACrash(t *testing.T) {
	for from, to := range map[string]string{"main 256": "main 128 refuse", "main 256 refuse": "main 128", "main 64 refuse": "main 128 refuse"} {
		s, r, m := backupServer(t)
		s.withRedisPackages()
		spec := phpSite(t, "a.test")
		s.mustSetRedis(spec, []string{from})
		s.redisHas(spec, "main", "jobs")
		if !redisInstance(t, from).Refuse { // a cache promises no more
			s.redis.running[redisUnit(spec.User.String(), redisNamed(t, "main"))+".service"].writeCopy(s)
		}
		var points crashes
		points.watch(t, s, r, m)
		s.mustSetRedis(spec, []string{to})
		if len(points) < 5 {
			t.Errorf("%s to %s: only %d programs", from, to, len(points))
		}
		for i, point := range points {
			for _, again := range [][]string{{to}, {from, ""}}[i%2] {
				s, _, _ := point.start(t)
				if data := s.redisHolds(spec, "main"); data != "jobs" {
					t.Errorf("%s to %s, before %q: it has %q", from, to, point.line, data)
				}
				if again == "" {
					s.apply(spec) // somebody applies the site instead
				} else {
					s.mustSetRedis(spec, []string{again})
				}
				s.crashRedis(spec, "main")
				if data := s.redisHolds(spec, "main"); data != "jobs" {
					t.Errorf("%s to %s, before %q and then %q: it has %q", from, to, point.line, again, data)
				}
				if state := s.status(spec); len(state.Drift) > 0 {
					t.Errorf("%s to %s, before %q and then %q: drift %q", from, to, point.line, again, state.Drift)
				}
			}
		}
	}
}

// Between the two locks somebody can change the site so that the request is refused after all.
func TestAChangeOfRedisThatIsRefusedInTheEnd(t *testing.T) {
	for from, to := range map[string]string{"main 256": "main 128 refuse", "main 256 refuse": "main 128"} {
		s, spec := redisSite(t, from)
		f := s.redis.running[redisUnit(spec.User.String(), redisNamed(t, "main"))+".service"]
		s.redisHas(spec, "main", "jobs")
		before, had := s.snapshot(), maps.Clone(f.settings)
		s.redis.says = func(_ context.Context, _ string, commands [][]string) (string, error) {
			if last := strings.Join(commands[len(commands)-1], " "); last == "CONFIG SET appendonly yes" || last == "BGSAVE" {
				s.mustDo(s.mark(spec.Domain.String(), markDelete))
			}
			return "", nil
		}
		wantError(t, s.setsRedis(spec, []string{to}), rpc.CodeConflict, "the deletion of a.test was interrupted")
		s.mustDo(s.remove(markerPath(spec.Domain.String())))
		if fmt.Sprint(s.snapshot()) != fmt.Sprint(before) {
			t.Errorf("%s to %s: its files were changed", from, to)
		}
		for _, name := range []string{"appendonly", "save", "maxmemory", "maxmemory-policy"} {
			if f.settings[name] != had[name] {
				t.Errorf("%s to %s: it runs with %s %q and not %q", from, to, name, f.settings[name], had[name])
			}
		}
		if ok, err := s.exists(filepath.Join(redisData(spec.User.String(), redisNamed(t, "main")), map[bool]string{true: redisLog, false: redisCopy}[!redisInstance(t, from).Refuse])); ok || err != nil {
			t.Errorf("%s to %s: what it wrote for the other way is left, %v", from, to, err)
		}
	}
}

// What a site does to its instance must not keep anybody from changing the site.
func TestASiteCanBeAppliedWhateverItsRedisDoes(t *testing.T) {
	for name, says := range hostile {
		if says == nil {
			continue
		}
		s, spec := redisSite(t, "main 256")
		s.redis.says = says
		conf := redisConfPath(spec.User.String(), redisNamed(t, "main"))
		s.writeAsPanel(conf, strings.Replace(s.read(conf), "maxmemory 256mb", "maxmemory 64mb", 1)) // so it is to be told something
		s.mustDo(s.mark(redisMarker(spec.User.String(), redisNamed(t, "main")), markApply))
		var said []string
		if _, err := s.applyCertified(t.Context(), spec, func(line string) { said = append(said, line) }); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.Contains(strings.Join(said, "\n"), "Warning: Redis main stays as it was") {
			t.Errorf("%s: said %q", name, said)
		}
		if state := s.status(spec); state.Attention != "" || !slices.Contains(state.Drift, "the last change of Redis main was interrupted") {
			t.Errorf("%s: %+v", name, state)
		}
		s.redis.says = nil
		s.apply(spec)
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("%s: drift %q", name, state.Drift)
		}
	}
}

// worstWait returns how long somebody else had to wait at most for changeLock while do was at work.
func (s *server) worstWait(do func()) (worst time.Duration) {
	s.t.Helper()
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			began := time.Now()
			release, err := s.acquire(context.Background(), changeLock)
			if err != nil {
				s.t.Error(err)
				return
			}
			release()
			worst = max(worst, time.Since(began))
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	do()
	close(done)
	<-stopped
	return worst
}

// inBubble runs a test whose waits take no time.
func inBubble(t *testing.T, name string, test func(t *testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

// How long an instance writes its data or reads it, the site decides, with ordinary commands. Everybody else
// on the server waits for changeLock.
func TestNobodyWaitsForAnInstanceWithTheLockOfTheServer(t *testing.T) {
	// With the clock of synctest and all limits as they are. A fifth more is for what is undone, and another
	// one for what is deleted.
	most := redisPatience*7/5 + 100*time.Millisecond
	unit := func(t *testing.T) string { return "sp-redis-sp_a_test_52dcf5-main.service" }
	marks := func(t *testing.T, s *server) {
		s.mustDo(s.mark(redisMarker("sp_a_test_52dcf5", redisNamed(t, "main")), markApply))
	}
	outdates := func(t *testing.T, s *server) { s.outdate(redisConfPath("sp_a_test_52dcf5", redisNamed(t, "main"))) }
	evil := map[string]struct {
		from string
		do   func(t *testing.T, s *server)
	}{
		// CONFIG SET rdb-key-save-delay 10000000 and appendonly yes
		"a cache that writes a log for ever": {"main 256", func(t *testing.T, s *server) {
			f := s.redis.running[unit(t)]
			f.settings["appendonly"], f.writes = "yes", true
		}},
		"a queue that has turned its log off and copies for ever": {"main 256 refuse", func(t *testing.T, s *server) {
			f := s.redis.running[unit(t)]
			f.settings["appendonly"], f.writes = "no", true
		}},
		"one that never has read all of its data": {"main 256", func(t *testing.T, s *server) {
			s.redis.slow[unit(t)] = true
			s.systemctlCall([]string{"restart", unit(t)})
		}},
		"one that never answers": {"main 256", func(t *testing.T, s *server) {
			s.hang = func(line string) bool { return strings.Contains(line, " ask-redis ") }
		}},
		"one that takes its time for each answer": {"main 256", func(t *testing.T, s *server) {
			s.redis.takes = redisPatience * 9 / 10
		}},
	}
	for name, evil := range evil {
		for what, prepare := range map[string]func(t *testing.T, s *server){"with a marker": marks, "with an old file": outdates} {
			inBubble(t, name+", "+what, func(t *testing.T) {
				begin := func() (*server, api.SiteSpec) {
					s, spec := redisSite(t, evil.from)
					s.running[nginxService] = true
					evil.do(t, s)
					prepare(t, s)
					return s, spec
				}
				s, spec := begin()
				if worst := s.worstWait(func() { s.apply(spec) }); worst > most {
					t.Errorf("while the site is applied, others wait for %s", worst)
				}
				s, spec = begin()
				if worst := s.worstWait(func() { _ = s.renewSite(gently(t.Context()), spec.Domain) }); worst > most {
					t.Errorf("while its files are renewed, others wait for %s", worst)
				}
				for _, to := range []string{evil.from, "main 300", "main 300 refuse"} {
					s, spec = begin()
					var err error
					if worst := s.worstWait(func() { err = s.setsRedis(spec, []string{to}) }); worst > most {
						t.Errorf("while %q is asked for, others wait for %s (%v)", to, worst, err)
					}
					if to == "main 256 refuse" && err != nil {
						t.Errorf("nothing depends on when it has written its log: %v", err)
					}
				}
			})
		}
	}
	// It begins to write only after the pass that has the time for it.
	for from, to := range map[string]string{"main 256": "main 256 refuse", "main 256 refuse": "main 256 refuse"} {
		inBubble(t, from+" to "+to, func(t *testing.T) {
			s, spec := redisSite(t, from)
			f, passes := s.redis.running[unit(t)], 0
			s.redis.says = func(_ context.Context, _ string, commands [][]string) (string, error) {
				if commands[0][1] == "GET" && len(commands) == 2 {
					if passes++; f.keepsLog() && passes > 2 {
						f.writes = true
					}
				}
				return "", nil
			}
			before := s.read(redisConfPath(spec.User.String(), redisNamed(t, "main")))
			var err error
			if worst := s.worstWait(func() { err = s.setsRedis(spec, []string{to}) }); worst > most {
				t.Errorf("%s to %s: others wait for %s", from, to, worst)
			}
			if from == to {
				if err != nil {
					t.Errorf("nothing depends on what it writes now: %v", err)
				}
				return
			}
			wantError(t, err, rpc.CodeFailed, "Redis main stays as it was, because it has not written everything to the disk in the way that it needs from now on. Save it again")
			if s.read(redisConfPath(spec.User.String(), redisNamed(t, "main"))) != before || f.keepsLog() {
				t.Errorf("%s to %s: it was changed", from, to)
			}
		})
	}
}

// If redis.apply is cut off between its record and the file, the instance is to keep its data in the other
// way, and nobody has asked for that again. The renewal does what is left, with the time that it needs.
func TestTheRenewalTurnsAnInstance(t *testing.T) {
	for from, to := range map[string]string{"main 256": "main 128 refuse", "main 256 refuse": "main 128"} {
		s, spec := redisSite(t, from)
		s.write(SetupPath, `{"Finished": true}`)
		s.running[nginxService] = true
		s.redisHas(spec, "main", "jobs")
		s.mustDo(s.recordRedis(spec.User.String(), redisRecord{RedisInstance: redisInstance(t, to)}))
		s.apply(spec) // which has not the time
		if data := s.redisHolds(spec, "main"); data != "jobs" || keepsLog([]byte(s.read(redisConfPath(spec.User.String(), redisNamed(t, "main"))))) != redisInstance(t, from).Refuse {
			t.Errorf("%s to %s: applied, it has %q", from, to, data)
		}
		s.RenewFiles(t.Context())
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("%s to %s: drift %q", from, to, state.Drift)
		}
		s.crashRedis(spec, "main")
		if data := s.redisHolds(spec, "main"); data != "jobs" || keepsLog([]byte(s.read(redisConfPath(spec.User.String(), redisNamed(t, "main"))))) != redisInstance(t, to).Refuse {
			t.Errorf("%s to %s: it has %q", from, to, data)
		}
	}
}

// Something else restarts an instance that has just written its data in the other way, before the change has its turn. That instance
// stays as it was, and saving once more does the rest. The other one, which was to be deleted, is gone already: the trouble of one must
// not keep anybody from deleting another.
func TestAChangeOfRedisThatHasToBeSavedAgain(t *testing.T) {
	inBubble(t, "", func(t *testing.T) {
		s, spec := redisSite(t, "main 256", "second 128")
		s.redisHas(spec, "main", "jobs")
		release, err := s.acquire(t.Context(), changeLock)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.applyRedis(t.Context(), redisApply(t, spec, []string{"main 256 refuse"}, "second"), func(line string) {
			if strings.HasPrefix(line, "Waiting until something else") {
				s.systemctlCall([]string{"restart", redisUnit(spec.User.String(), redisNamed(t, "main")) + ".service"})
				release()
			}
		})
		wantError(t, err, rpc.CodeFailed, "Redis main stays as it was, because it has not written everything to the disk in the way that it needs from now on. Save it again")
		instances, gone, err := s.loadRedis(spec.User.String())
		if has := showRedis(redisOf(instances)); has != "main 256 false; " || len(gone) > 0 || err != nil {
			t.Errorf("it has %q, half gone %v, %v", has, gone, err)
		}
		s.mustSetRedis(spec, []string{"main 256 refuse"}, "second")
		if state := s.status(spec); len(state.Drift) > 0 || s.redisHolds(spec, "main") != "jobs" || !s.redis.running[redisUnit(spec.User.String(), redisNamed(t, "main"))+".service"].keepsLog() {
			t.Errorf("saved again: %q, it has %q", state.Drift, s.redisHolds(spec, "main"))
		}
	})
}

// Whoever has begun a change of an instance that failed, the renewal tries it again.
func TestTheRenewalFinishesAChangeOfRedis(t *testing.T) {
	s, spec := redisSite(t, "main 256")
	s.running[nginxService] = true
	s.outdate(redisUnitPath(spec.User.String(), redisNamed(t, "main")))
	const restart = "restart --no-block sp-redis-sp_a_test_52dcf5-main.service"
	s.fail[restart] = "no"
	if err := s.setsRedis(spec, []string{"main 256"}); err == nil {
		t.Fatal("no error")
	}
	// Whoever applies the site has all of the rest, and the page says what has not worked.
	s.apply(spec)
	if state := s.status(spec); !slices.Contains(state.Drift, "the last change of Redis main was interrupted") {
		t.Errorf("applied: drift %q", state.Drift)
	}
	delete(s.fail, restart)
	// But not while the last change of the site itself is unfinished: somebody has to apply that first.
	s.mustDo(s.mark(spec.Domain.String(), markApply))
	if due, err := s.staleSite(gently(t.Context()), spec.Domain); due || err != nil {
		t.Errorf("due %v, %v", due, err)
	}
	s.mustDo(s.remove(markerPath(spec.Domain.String())))
	if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil {
		t.Fatal(err)
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
}

// The deletion of an instance was cut off after its unit was gone, and then a restore of the site fails.
func TestARestoreThatIsUndoneWithHalfAnInstance(t *testing.T) {
	s, _, _ := backupServer(t)
	s.withRedisPackages()
	spec := phpSite(t, "a.test")
	s.mustSetRedis(spec, []string{"main 256", "second 64 refuse"})
	s.redisHas(spec, "second", "jobs")
	s.backUp(t)
	s.fail["/usr/bin/rm"] = "no"
	if err := s.setsRedis(spec, []string{"second 64 refuse"}, "main"); err == nil {
		t.Fatal("no error")
	}
	delete(s.fail, "/usr/bin/rm")
	s.failOnce, s.fail["restart "+fpmUnit(spec.User.String())] = true, "no"
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain, WithoutBackup: true}, quiet); err == nil || !strings.Contains(err.Error(), "The site is as it was before") {
		t.Errorf("%v", err)
	}
	if data := s.redisHolds(spec, "second"); data != "jobs" {
		t.Errorf("it has %q", data)
	}
	if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("%+v", state)
	}
}

// A renewal, and a change of the site, take only the lock of the server. In the middle of a change of the
// mode, they have the instance do again what its present files say. What was prepared is gone then, and
// must not be relied on: there would be neither a copy nor a log.
func TestAPreparedChangeThatSomebodyHasUndone(t *testing.T) {
	for _, to := range []string{"second 64", "second 64 refuse"} {
		from := map[string]string{"second 64": "second 64 refuse", "second 64 refuse": "second 64"}[to]
		for what, meanwhile := range map[string]func(s *server, spec api.SiteSpec) error{
			"a renewal": func(s *server, spec api.SiteSpec) error {
				s.outdate(redisConfPath(spec.User.String(), redisNamed(t, "second")))
				return s.renewSite(t.Context(), spec.Domain)
			},
			"a change of the site": func(s *server, spec api.SiteSpec) error {
				_, err := s.applySite(t.Context(), spec, quiet)
				return err
			},
			"nothing": func(*server, api.SiteSpec) error { return nil },
		} {
			s, spec := redisSite(t, from)
			s.redisHas(spec, "second", "jobs")
			req, work := redisApply(t, spec, []string{to}), redisWork{asked: true, copied: map[ident.RedisName]bool{}, p: quiet}
			undo, err := s.prepareRedis(t.Context(), req, work)
			if err != nil {
				t.Fatal(err)
			}
			if err := meanwhile(s, spec); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			err = s.setRedis(t.Context(), req, work)
			if err != nil {
				undo()
			}
			if (err != nil) != (what == "a renewal") { // a change of the site leaves an instance that is right alone
				t.Errorf("to %q, %s: %v", to, what, err)
			}
			if err == nil || strings.HasSuffix(from, "refuse") { // a cache may lose what is new in a crash
				s.crashRedis(spec, "second")
			}
			if data := s.redisHolds(spec, "second"); data != "jobs" {
				t.Errorf("to %q, %s: after a crash it has %q", to, what, data)
			}
			if err := s.setsRedis(spec, []string{to}); err != nil { // as the message says
				t.Errorf("to %q, after %s, once more: %v", to, what, err)
			}
			s.crashRedis(spec, "second")
			if data := s.redisHolds(spec, "second"); data != "jobs" {
				t.Errorf("to %q, after %s, once more: after a crash it has %q", to, what, data)
			}
		}
	}
}

// What is in the directory belongs to the site. After a break-in, that is something that nobody can delete
// in time, and just then somebody wants a restore.
func TestARestoreDoesNotDependOnWhatAnInstanceHasLeft(t *testing.T) {
	s, spec := redisSite(t, "second 64 refuse")
	data := redisData(spec.User.String(), redisNamed(t, "second"))
	s.write(data+"/"+redisSocketFile+"/in-the-way", "")
	s.fail["/usr/bin/rm"] = "it takes too long"
	if some, err := s.emptyRedis(t.Context(), spec.User.String()); !some || err != nil {
		t.Fatal(some, err)
	}
	for path, want := range map[string]bool{data: false, data + redisAside + "/" + redisLog: true} {
		if ok, err := s.exists(path); ok != want || err != nil {
			t.Errorf("%s is there: %v, %v", path, ok, err)
		}
	}
}

func TestTheSocketIsShortEnough(t *testing.T) {
	long := ident.DeriveSiteUser(domain(t, strings.Repeat("a", 60)+".example"))
	for _, name := range ident.RedisNames() {
		if path := api.RedisSocket(long, name); len(path) > 107 {
			t.Errorf("%s has %d characters", path, len(path))
		}
	}
}

// One that still reads its data, however much that is, has not failed. systemd goes on with it.
func TestAnInstanceThatStartsSlowly(t *testing.T) {
	inBubble(t, "slow", func(t *testing.T) {
		s, spec := redisSite(t)
		unit := "sp-redis-sp_a_test_52dcf5-main.service"
		s.redis.slow[unit] = true
		apply := func() string {
			var said []string
			if _, err := s.applyRedis(t.Context(), redisApply(t, spec, []string{"main 256"}), func(line string) { said = append(said, line) }); err != nil {
				t.Error(err)
			}
			return strings.Join(said, "\n")
		}
		const says = "Redis main is not ready yet. It goes on by itself"
		if said := apply(); !strings.Contains(said, says) {
			t.Errorf("said %q", said)
		}
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("drift %q", state.Drift)
		}
		s.outdate(redisUnitPath(spec.User.String(), redisNamed(t, "main")))
		s.reset()
		if said := apply(); strings.Count(said, says) != 1 {
			t.Errorf("after a restart, said %q", said)
		}
		if did := strings.Join(s.lines(), "\n"); !strings.Contains(did, "restart --no-block "+unit) {
			t.Errorf("it goes on with the files that it had before: did\n%s", did)
		}
		// Whoever changes something else of the site does not wait for that each time.
		began := time.Now()
		if s.apply(spec); time.Since(began) > time.Second {
			t.Errorf("the site has waited for %s", time.Since(began))
		}
		delete(s.redis.slow, unit)
		s.systemctlCall([]string{"restart", unit})
		if said := apply(); strings.Contains(said, says) {
			t.Errorf("once it is ready, said %q", said)
		}
	})
}

// The rest of a site does not wait for its cache.
func TestASiteWorksWithoutItsRedis(t *testing.T) {
	s, spec := redisSite(t, "main 256", "second 64 refuse")
	unit := "sp-redis-sp_a_test_52dcf5-main.service"
	s.systemctlCall([]string{"stop", unit})
	s.redis.broken[unit], s.journal = true, "Can't open the log"
	var said []string
	if _, err := s.applyCertified(t.Context(), spec, func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(said, "\n"), "Warning: Redis main does not start: Can't open the log") {
		t.Errorf("said %q", said)
	}
	if state := s.status(spec); !slices.Contains(state.Drift, unit+" keeps failing") || state.Attention != "" {
		t.Errorf("%+v", state)
	}
	// Whoever has asked for the instance itself gets an error, and the other one works.
	wantError(t, s.setsRedis(spec, []string{"main 256", "second 128 refuse"}), rpc.CodeFailed, "Redis main does not start")
	if s.redis.running["sp-redis-sp_a_test_52dcf5-second.service"].settings["maxmemory"] != fmt.Sprint(128<<20) {
		t.Error("the other instance was not changed")
	}
}

func TestUpdatesOfRedisComeWithIt(t *testing.T) {
	s := newUpdates(t)
	names := func() (names []string) {
		t.Helper()
		list, err := s.listUpdates(t.Context(), struct{}{}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range list.Sources {
			names = append(names, source.Name)
		}
		return names
	}
	if got := names(); slices.Contains(got, api.SourceRedis) {
		t.Errorf("without any site that wants it: %q", got)
	}
	s.installsRedis()
	s.write("/etc/apt/apt.conf.d/README", "")
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustSetRedis(spec, []string{"main 256"})
	if got := names(); !slices.Contains(got, api.SourceRedis) || !strings.Contains(s.read(apt.AutomaticConf), "origin=packages.redis.io,codename=trixie,site=packages.redis.io") {
		t.Errorf("sources %q, and\n%s", got, s.read(apt.AutomaticConf))
	}
	if _, _, err := s.renewKeys(t.Context()); err != nil || !slices.Contains(s.ensured, api.SourceRedis) {
		t.Errorf("the keys of %q were looked at, %v", s.ensured, err)
	}
	if _, err := s.setUpdatesMode(t.Context(), api.UpdatesMode{Source: api.SourceRedis}, quiet); err != nil || strings.Contains(s.read(apt.AutomaticConf), "origin=packages.redis.io") {
		t.Errorf("%v\n%s", err, s.read(apt.AutomaticConf))
	}
}

func TestRefreshRestartsRedis(t *testing.T) {
	// What Linux says about a program that is mounted by itself, see replacedFile.
	const old = "r-xp / (deleted)"
	units := []string{"sp-redis-sp_a-main.service", "sp-redis-sp_a-second.service", "sp-redis-sp_b-main.service"}
	server := func(t *testing.T) *server {
		s := upgraded(t)
		s.write(apt.RedisServer, "")
		s.process("sp-fpm-a.service", 11, replaced)
		for i, unit := range units {
			s.write(filepath.Join(unitDir, unit), "")
			s.process(unit, 21+i, old)
		}
		return s
	}
	s := server(t)
	did, _ := s.refresh()
	// One after the other, and after PHP: a site can hold up the stop of its instance.
	want := []string{"try-restart sp-fpm-a.service"}
	for _, unit := range units {
		want = append(want, "try-restart --no-block "+unit)
	}
	wantCalls(t, restarts(did), want)
	if tests := strings.Join(s.lines(), "\n"); strings.Count(tests, "/usr/bin/redis-server --version") != 1 {
		t.Errorf("ran\n%s", tests)
	}
	for _, c := range s.Calls() {
		if c.Path == apt.RedisServer && (c.As == nil || c.As.UID != nobody) {
			t.Errorf("Redis is tested as %v", c.As)
		}
	}

	// Each only stops once the one before it has read all of its data.
	s = server(t)
	looks := 0
	s.before = func(line string) {
		switch {
		case strings.HasSuffix(line, "try-restart --no-block "+units[0]):
			s.states[units[0]] = "activating start"
		case strings.HasSuffix(line, "try-restart --no-block "+units[1]) && s.states[units[0]] != "":
			t.Error("the second one is restarted while the first one is not ready")
		case strings.HasSuffix(line, " "+units[0]) && s.states[units[0]] != "":
			if looks++; looks == 3 {
				delete(s.states, units[0])
			}
		}
	}
	did, _ = s.refresh()
	wantCalls(t, restarts(did), want)

	s = server(t)
	s.fail["redis-server --version"] = "cannot open shared object file"
	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-a.service"})
	if !strings.Contains(strings.Join(reported, "\n"), "cannot open shared object file") {
		t.Errorf("reported %q", reported)
	}
	if refused, err := s.oldPrograms(); err != nil || len(refused) != 3 {
		t.Errorf("%v, %v", refused, err)
	}

	// One site can keep its own from coming back, and the others get the new program nevertheless. If that
	// happens to several, it is the program.
	for lost := 1; lost <= 4; lost++ {
		s = server(t)
		all := append(units[:1:1], "sp-redis-sp_b-main.service", "sp-redis-sp_c-main.service", "sp-redis-sp_d-main.service", "sp-redis-sp_e-main.service")
		s.mustDo(os.Remove(s.at(filepath.Join(unitDir, units[1]))))
		for i, unit := range all[2:] {
			s.write(filepath.Join(unitDir, unit), "")
			s.process(unit, 31+i, old)
		}
		s.before = func(line string) {
			for _, unit := range all[:lost] {
				if strings.HasSuffix(line, "try-restart --no-block "+unit) {
					s.states[unit] = "activating start"
				}
			}
		}
		did, reported = s.refresh()
		want := []string{"try-restart sp-fpm-a.service"}
		for i, unit := range all {
			if lost < redisLosses || i < redisLosses {
				want = append(want, "try-restart --no-block "+unit)
			}
		}
		wantCalls(t, restarts(did), want)
		if stopped := strings.Contains(strings.Join(reported, "\n"), "not restarting "+all[3]+", "+all[4]+": no instance that was restarted before them is known to run again"); stopped != (lost >= redisLosses) {
			t.Errorf("%d do not come back: reported %q", lost, reported)
		}
	}

	// Nothing of it was replaced, one only uses an old library, and the program of another one is gone.
	s = server(t)
	s.mustDo(os.RemoveAll(s.at("/proc/21")))
	s.process(units[0], 31, "r-xp "+apt.RedisServer)
	s.process(units[1], 32, "r-xp "+apt.RedisServer, oldSSL)
	did, _ = s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-a.service", "try-restart --no-block " + units[1], "try-restart --no-block " + units[2]})
	s = server(t)
	s.mustDo(os.Remove(s.at(apt.RedisServer)))
	did, reported = s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-a.service"})
	if !strings.Contains(strings.Join(reported, "\n"), `not restarting `+units[0]+`, because its program "/usr/bin/redis-server" was removed`) {
		t.Errorf("reported %q", reported)
	}

	// Its packages are half installed after a long wait.
	s = server(t)
	s.dpkg = "half-configured redis-server\n"
	s.write(waitingFile, "1000000000")
	did, reported = s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-a.service"})
	if !strings.Contains(strings.Join(reported, "\n"), "the packages of Redis are not ready") {
		t.Errorf("reported %q", reported)
	}
}

func TestRedisOwner(t *testing.T) {
	for unit, want := range map[string]string{
		"sp-redis-sp_a_test_52dcf5-main.service": "sp_a_test_52dcf5 main", "sp-redis-sp_a-second.service": "sp_a second",
		"sp-redis-sp_a-third.service": "", "sp-fpm-sp_a.service": "", "sp-redis-main.service": "",
	} {
		user, name, ok := redisOwner(unit)
		if got := strings.TrimSpace(user + " " + name.String()); ok != (want != "") || ok && got != want {
			t.Errorf("%s: %q, %v", unit, got, ok)
		}
	}
}

// The panel names those that it did not find on the server. One that is there nevertheless has settings and
// data that nobody has seen.
func TestANewInstanceMustNotBeThere(t *testing.T) {
	s, spec := redisSite(t, "main 64 refuse")
	s.redisHas(spec, "main", "jobs")
	before := s.snapshot()
	req := redisApply(t, spec, []string{"main 256", "second 64"})
	req.New = []ident.RedisName{redisNamed(t, "main")}
	_, err := s.applyRedis(t.Context(), req, quiet)
	wantError(t, err, rpc.CodeConflict, "the server has Redis main of a.test already, which the panel did not know. Nothing was changed")
	if fmt.Sprint(s.snapshot()) != fmt.Sprint(before) || s.redisHolds(spec, "main") != "jobs" {
		t.Error("something was changed")
	}
	req = redisApply(t, spec, []string{"main 64 refuse", "second 64"})
	req.New = []ident.RedisName{redisNamed(t, "second")}
	if _, err := s.applyRedis(t.Context(), req, quiet); err != nil {
		t.Errorf("one that is new: %v", err)
	}
	// Without that, it is a request like those before, and can be repeated.
	s.mustSetRedis(spec, []string{"main 256", "second 64"})
}

func TestRedisStatusKnowsTheVersionWithoutTheSite(t *testing.T) {
	s, spec := redisSite(t)
	ask := func(name string) api.RedisStatus {
		t.Helper()
		status, err := s.redisStatus(t.Context(), api.SiteRef{Domain: domain(t, name)}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	s.dpkg = "installed 6:8.12.2-1rl1~trixie1\n"
	there := ask(spec.Domain.String())
	if status := ask("new.test"); there.Version != "8.12.2" || status.Version != there.Version || status.Unclear {
		t.Errorf("%+v, want the version %q", status, there.Version)
	}
	s.run = brokenRunner{} // an exit code of 1 only says that there is no such package
	if status := ask("new.test"); status.Version != "" || !status.Unclear {
		t.Errorf("without an answer of dpkg: %+v", status)
	}
}

type brokenRunner struct{}

func (brokenRunner) Run(context.Context, sysrun.Cmd) (sysrun.Result, error) {
	return sysrun.Result{}, errors.New("no more processes")
}

// A restart goes on after the job that has asked for it. Until it has ended, the instance is on its way, and
// nobody has to look why it does not run.
func TestAnInstanceThatStopsForARestartIsStarting(t *testing.T) {
	for name, tt := range map[string]struct{ state, more, want, says string }{
		"it stops":                     {"deactivating stop-sigterm", "", api.ServiceStarting, "It is being restarted and takes nothing yet."},
		"it has stopped, and comes":    {"inactive dead", "Job=17\n", api.ServiceStarting, "It is being restarted and takes nothing yet."},
		"it has failed, and comes":     {"failed failed", "Job=17\n", api.ServiceStarting, "It is being restarted and takes nothing yet."},
		"it reads its data":            {"activating start", "Job=17\n", api.ServiceStarting, "It is reading its data and takes nothing yet."},
		"it has stopped":               {"inactive dead", "Job=0\n", api.ServiceStopped, "It does not run."},
		"it fails again and again":     {"activating auto-restart", "", api.ServiceFailed, "It does not run."},
		"it runs, and is to come anew": {"active running", "Job=17\n", api.ServiceRuns, ""},
	} {
		s, spec := redisSite(t, "main 64")
		unit := redisUnit(spec.User.String(), redisNamed(t, "main")) + ".service"
		s.states[unit], s.shown[unit] = tt.state, tt.more
		status, err := s.redisStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if got := status.Instances[0]; got.State != tt.want || !strings.HasPrefix(got.Problem, tt.says) {
			t.Errorf("%s: %s, %q", name, got.State, got.Problem)
		}
	}
}
