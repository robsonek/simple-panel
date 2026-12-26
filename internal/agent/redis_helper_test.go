package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/redis"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// fakeRedis imitates an instance of Redis that runs: what it has in its memory, and what of that gets to
// the disk and back. All of its data is one text. What it does was tried with Redis 8.12.
type fakeRedis struct {
	user, name string
	data       string
	settings   map[string]string // CONFIG
	used       int64
	copies     int64 // rdb_saves
	logs       int64 // aof_rewrites
	copyFailed bool
	logFailed  bool
	writes     bool // it is writing all of its data to its log or a copy, for ever
}

// redisFake is the part of a server that is about Redis.
type redisFake struct {
	running map[string]*fakeRedis // by the unit
	starts  map[string]int
	full    bool            // the disk is, so no instance can write anything
	broken  map[string]bool // units whose program ends at once, so systemd tries it again and again
	slow    map[string]bool // units that never get further than to read their data
	takes   time.Duration   // for each answer
	// says, if it is there, answers in the place of an instance.
	says func(ctx context.Context, unit string, commands [][]string) (stdout string, err error)
	// one at a time: a page asks both instances at once.
	one *sync.Mutex
}

func (f *fakeRedis) path(s *server, file string) string {
	return s.at(filepath.Join(redisDataDir, f.user+"-"+f.name, file))
}

func (f *fakeRedis) keepsLog() bool { return f.settings["appendonly"] == "yes" }

func (s *server) mustDo(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Error(err)
	}
}

func (f *fakeRedis) writeLog(s *server) {
	if s.redis.full {
		return
	}
	s.mustDo(os.MkdirAll(f.path(s, redisLog), 0o700))
	s.mustDo(os.WriteFile(f.path(s, redisLog+"/log"), []byte(f.data), 0o600))
}

func (f *fakeRedis) writeCopy(s *server) {
	if f.copyFailed = s.redis.full; f.copyFailed {
		return
	}
	s.mustDo(os.WriteFile(f.path(s, redisCopy), []byte(f.data), 0o600))
	f.copies++
}

// startRedisUnit does what systemd and Redis do when the unit starts. Redis reads the log if it is to
// keep one, and otherwise the copy, and never cares about the other one.
func (s *server) startRedisUnit(unit string) {
	user, name, ok := redisOwner(unit)
	if !ok {
		return
	}
	if s.redis.slow[unit] {
		s.states[unit] = "activating start"
		delete(s.running, unit)
		return
	}
	conf, err := os.ReadFile(s.at(redisConfPath(user, name)))
	if err != nil || s.redis.broken[unit] {
		s.states[unit] = "activating auto-restart"
		delete(s.running, unit)
		return
	}
	s.redis.starts[unit]++
	f := &fakeRedis{user: user, name: name.String(), settings: map[string]string{}}
	for line := range strings.Lines(string(conf)) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), " "); ok && !strings.HasPrefix(line, "#") {
			f.settings[name] = strings.Trim(value, `"`)
		}
	}
	mb, err := strconv.ParseInt(strings.TrimSuffix(f.settings["maxmemory"], "mb"), 10, 64)
	s.mustDo(err)
	f.settings["maxmemory"] = strconv.FormatInt(mb<<20, 10)
	s.mustDo(os.MkdirAll(f.path(s, "."), 0o700)) // StateDirectory
	if f.keepsLog() {
		data, err := os.ReadFile(f.path(s, redisLog+"/log"))
		if f.data = string(data); err != nil {
			f.writeLog(s)
		}
	} else if data, err := os.ReadFile(f.path(s, redisCopy)); err == nil {
		f.data = string(data)
	}
	s.redis.running[unit] = f
}

// stopRedisUnit does what they do when it stops.
func (s *server) stopRedisUnit(unit string) {
	f := s.redis.running[unit]
	if f == nil {
		return
	}
	if _, err := os.Stat(f.path(s, ".")); err == nil && f.settings["save"] != "" {
		f.writeCopy(s)
	}
	delete(s.redis.running, unit)
}

// redisHas has the site write something to an instance.
func (s *server) redisHas(spec api.SiteSpec, name, data string) {
	s.t.Helper()
	f := s.redis.running[redisUnit(spec.User.String(), redisNamed(s.t, name))+".service"]
	if f == nil {
		s.t.Fatalf("Redis %s of %s does not run", name, spec.Domain)
	}
	if f.data = data; f.keepsLog() {
		f.writeLog(s)
	}
}

// redisData returns what an instance has in its memory.
func (s *server) redisHolds(spec api.SiteSpec, name string) string {
	s.t.Helper()
	f := s.redis.running[redisUnit(spec.User.String(), redisNamed(s.t, name))+".service"]
	if f == nil {
		return "it does not run"
	}
	return f.data
}

// crashRedis ends an instance at once, and systemd starts it again.
func (s *server) crashRedis(spec api.SiteSpec, name string) {
	s.startRedisUnit(redisUnit(spec.User.String(), redisNamed(s.t, name)) + ".service")
}

func redisNamed(t *testing.T, name string) ident.RedisName {
	t.Helper()
	n, err := ident.ParseRedisName(name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// askRedis does what "simple-panel ask-redis" does.
func (s *server) askRedis(ctx context.Context, c sysruntest.Call) (sysrun.Result, error) {
	fails := func(stderr string) (sysrun.Result, error) {
		return sysrun.Result{Stderr: stderr}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: stderr}
	}
	unit := "sp-redis-" + filepath.Base(filepath.Dir(c.Args[1])) + ".service"
	var commands [][]string
	s.mustDo(json.Unmarshal([]byte(c.Stdin), &commands))
	if c.As == nil || c.As.UID < minUID {
		s.t.Errorf("an instance is asked with the rights of %v", c.As)
	}
	s.redis.one.Lock()
	defer s.redis.one.Unlock()
	if s.redis.says != nil {
		out, err := s.redis.says(ctx, unit, commands)
		if err != nil {
			return sysrun.Result{}, err
		}
		if out != "" {
			return sysrun.Result{Stdout: out}, nil
		}
	}
	f := s.redis.running[unit]
	if f == nil {
		return fails("dial unix: connection refused")
	}
	var replies []redis.Reply
	for _, command := range commands {
		replies = append(replies, f.answer(s, command))
	}
	out, err := json.Marshal(replies)
	s.mustDo(err)
	return sysrun.Result{Stdout: string(out)}, nil
}

func (f *fakeRedis) answer(s *server, command []string) redis.Reply {
	said := func(values ...string) redis.Reply { return redis.Reply{Values: values} }
	switch strings.Join(command[:min(2, len(command))], " ") {
	case "CONFIG GET":
		var values []string
		for _, name := range command[2:] {
			values = append(values, name, f.settings[name])
		}
		return said(values...)
	case "CONFIG SET":
		began := command[2] == "appendonly" && command[3] == "yes" && !f.keepsLog()
		if f.settings[command[2]] = command[3]; began {
			f.logFailed = s.redis.full
			f.logs++
			f.writeLog(s)
		}
		return said("OK")
	case "BGSAVE":
		f.writeCopy(s)
		return said("Background saving started")
	case "INFO":
		status := map[bool]string{false: "ok", true: "err"}
		return said(fmt.Sprintf("# Memory\r\nused_memory:%d\r\n# Persistence\r\nrdb_bgsave_in_progress:%d\r\nrdb_saves:%d\r\nrdb_last_bgsave_status:%s\r\n"+
			"aof_rewrite_in_progress:%d\r\naof_rewrite_scheduled:%d\r\naof_rewrites:%d\r\naof_last_bgrewrite_status:%s\r\naof_last_write_status:%s\r\n# Stats\r\nevicted_keys:0\r\n",
			f.used, map[bool]int{true: 1}[f.writes && !f.keepsLog()], f.copies, status[f.copyFailed], map[bool]int{true: 1}[f.writes && f.keepsLog()], map[bool]int{true: 1}[f.logFailed && f.keepsLog()], f.logs, status[f.logFailed], status[f.keepsLog() && s.redis.full]))
	}
	s.t.Errorf("the test does not know the command %q", command)
	return redis.Reply{Error: "ERR unknown command"}
}

// clone is what is left of the instances after a power failure: those that ran have been started again,
// see image.
func (r redisFake) clone() redisFake {
	return redisFake{running: map[string]*fakeRedis{}, starts: map[string]int{}, slow: map[string]bool{}, broken: map[string]bool{}, full: r.full, one: new(sync.Mutex)}
}

const redisInstalled = "installed redis-server\ninstalled redis-tools\n"

// withRedisPackages has a server on which the panel has installed Redis already.
func (s *server) withRedisPackages() {
	s.t.Helper()
	s.dpkg += redisInstalled
	s.mustDo(os.Symlink("/dev/null", s.at(filepath.Join(unitDir, apt.RedisService))))
	s.write(apt.RedisSource, "x\n")
	s.write(redisOurs, "")
}

// installsRedis has the packages come and go as with apt, and records what is asked of it.
func (s *server) installsRedis() *packages {
	f := fakePackages(s)
	repo, install := s.ensureRepo, s.install
	s.ensureRepo = func(ctx context.Context, r apt.Runner, wanted apt.Repo, p rpc.Progress) error {
		err := repo(ctx, r, wanted, p)
		if err == nil && wanted.Name == apt.Redis.Name {
			s.write(apt.RedisSource, "x\n")
		}
		return err
	}
	s.packages.candidates = func(_ context.Context, _ sysrun.Runner, repo apt.Repo, names ...string) error {
		f.did = append(f.did, "candidates "+repo.Name+" "+strings.Join(names, " "))
		return nil
	}
	s.packages.removeRepo = func(repo apt.Repo) error {
		f.did = append(f.did, "remove the repository "+repo.Name)
		return os.Remove(s.at(apt.RedisSource))
	}
	s.install = func(ctx context.Context, r apt.Runner, p rpc.Progress, names ...string) error {
		err := install(ctx, r, p, names...)
		if err == nil && slices.Equal(names, apt.RedisPackages()) {
			s.dpkg += redisInstalled
		}
		return err
	}
	return f
}

// redisInstance is an instance to ask for: "main 256" or "second 64 refuse".
func redisInstance(t *testing.T, text string) api.RedisInstance {
	t.Helper()
	words := strings.Fields(text)
	mb, err := strconv.Atoi(words[1])
	if err != nil {
		t.Fatal(err)
	}
	return api.RedisInstance{Name: redisNamed(t, words[0]), MemoryMB: mb, Refuse: len(words) > 2 && words[2] == "refuse"}
}

func redisApply(t *testing.T, spec api.SiteSpec, instances []string, remove ...string) api.RedisApply {
	t.Helper()
	req := api.RedisApply{Site: spec.Domain, User: spec.User, Remove: []ident.RedisName{}}
	for _, text := range instances {
		req.Instances = append(req.Instances, redisInstance(t, text))
	}
	for _, name := range remove {
		req.Remove = append(req.Remove, redisNamed(t, name))
	}
	return req
}

func (s *server) setsRedis(spec api.SiteSpec, instances []string, remove ...string) error {
	s.t.Helper()
	_, err := s.applyRedis(s.t.Context(), redisApply(s.t, spec, instances, remove...), quiet)
	return err
}

func (s *server) mustSetRedis(spec api.SiteSpec, instances []string, remove ...string) {
	s.t.Helper()
	if err := s.setsRedis(spec, instances, remove...); err != nil {
		s.t.Fatal(err)
	}
}

// redisSite is a server with a site whose instances are these.
func redisSite(t *testing.T, instances ...string) (*server, api.SiteSpec) {
	t.Helper()
	s := newServer(t)
	s.write("/proc/meminfo", "MemTotal: 2000000 kB\n")
	s.withRedisPackages()
	spec := phpSite(t, "a.test")
	s.apply(spec)
	if len(instances) > 0 {
		s.mustSetRedis(spec, instances)
	}
	s.reset()
	return s, spec
}

// leftOfRedis returns every file and unit that has something to do with the Redis of a user.
func (s *server) leftOfRedis(user string) (left []string) {
	for _, dir := range []string{redisDir, redisDataDir, unitDir, unfinishedDir} {
		entries, _ := os.ReadDir(s.at(dir)) // it may not be there
		for _, e := range entries {
			if strings.Contains(e.Name(), user+"-main") || strings.Contains(e.Name(), user+"-second") {
				left = append(left, filepath.Join(dir, e.Name()))
			}
		}
	}
	for _, unit := range slices.Sorted(maps.Keys(s.redis.running)) {
		if strings.Contains(unit, user) {
			left = append(left, unit+" runs")
		}
	}
	return left
}

// redisOwner returns the user of the site and the name of the instance that a unit is for.
func redisOwner(unit string) (user string, name ident.RedisName, ok bool) {
	rest, ok := strings.CutPrefix(strings.TrimSuffix(unit, ".service"), "sp-redis-")
	i := strings.LastIndexByte(rest, '-')
	if !ok || i < 0 {
		return "", name, false
	}
	name, err := ident.ParseRedisName(rest[i+1:])
	return rest[:i], name, err == nil
}
