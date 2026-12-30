//go:build vm

package vm

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	redisData  = "/var/lib/simple-panel/redis"
	redisState = "/var/lib/sp-test-redis" // from before a restart of the server
	neverEnds  = "while true do end"      // a script
)

func redisUnit(spec api.SiteSpec, name string) string {
	return "sp-redis-" + spec.User.String() + "-" + name + ".service"
}

func redisSocket(t *testing.T, spec api.SiteSpec, name string) string {
	t.Helper()
	return api.RedisSocket(spec.User, parse(t, ident.ParseRedisName, name))
}

func redisRequest(t *testing.T, spec api.SiteSpec, instances []string, remove ...string) api.RedisApply {
	t.Helper()
	req := api.RedisApply{Site: spec.Domain, User: spec.User, Remove: []ident.RedisName{}}
	for _, text := range instances {
		words := strings.Fields(text)
		mb, err := strconv.Atoi(words[1])
		if err != nil {
			t.Fatal(err)
		}
		req.Instances = append(req.Instances, api.RedisInstance{Name: parse(t, ident.ParseRedisName, words[0]), MemoryMB: mb, Refuse: len(words) == 3})
	}
	for _, name := range remove {
		req.Remove = append(req.Remove, parse(t, ident.ParseRedisName, name))
	}
	return req
}

// setRedis asks for instances such as "main 64" and "second 64 refuse". Those in remove go.
func setRedis(t *testing.T, spec api.SiteSpec, instances []string, remove ...string) error {
	t.Helper()
	_, err := call[struct{}](t, api.OpRedisApply, redisRequest(t, spec, instances, remove...))
	return err
}

func mustSetRedis(t *testing.T, spec api.SiteSpec, instances []string, remove ...string) {
	t.Helper()
	if err := setRedis(t, spec, instances, remove...); err != nil {
		t.Fatalf("redis.apply %s %q: %v", spec.Domain, instances, err)
	}
}

func redisStatus(t *testing.T, spec api.SiteSpec, name string) api.RedisInstanceStatus {
	t.Helper()
	status, err := call[api.RedisStatus](t, api.OpRedisStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	for _, instance := range status.Instances {
		if instance.Name.String() == name {
			return instance
		}
	}
	t.Fatalf("%s has no Redis %s: %+v", spec.Domain, name, status)
	return api.RedisInstanceStatus{}
}

// redisCommand is what somebody types who asks an instance.
func redisCommand(t *testing.T, spec api.SiteSpec, name string, words ...string) string {
	t.Helper()
	command := "redis-cli -s " + redisSocket(t, spec, name)
	for _, word := range words {
		command += " '" + word + "'"
	}
	return command
}

// inRedis asks an instance as the user of the site.
func inRedis(t *testing.T, spec api.SiteSpec, name string, words ...string) string {
	t.Helper()
	return strings.TrimSpace(asSite(t, spec, redisCommand(t, spec, name, words...)))
}

func wantInRedis(t *testing.T, when string, spec api.SiteSpec, name, want string, words ...string) {
	t.Helper()
	var got string
	if !becomes(20*time.Second, func() bool { got = inRedis(t, spec, name, words...); return got == want }) {
		t.Errorf("%s: %q of Redis %s says %q, want %q", when, words, name, got, want)
	}
}

// killRedis ends an instance as the kernel does it when memory runs out, and waits until it runs again.
func killRedis(t *testing.T, spec api.SiteSpec, name string) {
	t.Helper()
	unit := redisUnit(spec, name)
	before := mainPIDs(t, unit)[unit]
	output(t, "/usr/bin/systemctl", "kill", "--kill-whom=all", "--signal=KILL", unit)
	eventually(t, unit+" runs again", func() bool {
		pid := property(t, unit, "MainPID")
		return pid != before && pid != "0" && property(t, unit, "ActiveState") == "active"
	})
}

// fillRedis writes values of 10 kB with ordinary commands, one after the other, until there are count
// or one is refused, and returns how many were taken and what was said about the last one.
func fillRedis(t *testing.T, spec api.SiteSpec, name, prefix string, count int) (taken int, last string) {
	t.Helper()
	out := asSite(t, spec, `python3 - <<'END'
import socket
s = socket.socket(socket.AF_UNIX); s.connect("`+redisSocket(t, spec, name)+`"); f = s.makefile("rb")
n, value = 0, b"x" * 10000
while True:
    key = b"`+prefix+`%d" % n
    s.sendall(b"*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n" % (len(key), key, len(value), value))
    said = f.readline().decode().strip()
    if said != "+OK": break
    n += 1
    if n == `+strconv.Itoa(count)+`: break
print(n, said)
END`)
	number, last, _ := strings.Cut(strings.TrimSpace(out), " ")
	taken, err := strconv.Atoi(number)
	if err != nil {
		t.Fatalf("filling Redis %s: %q", name, out)
	}
	return taken, last
}

// insideProbes is probeScript for several probes in one process, one in each line of the file.
func insideProbes(t *testing.T, probes []string) (script string) {
	t.Helper()
	functions, _, ok := strings.Cut(probeScript, "\ntry:\n    globals()")
	if !ok {
		t.Fatal("the script with the probes has changed")
	}
	script = functions + "\nimport json\nfor probe in json.loads('''[\"" + strings.Join(probes, "\", \"") + "\"]'''):\n" +
		"    words = probe.split()\n" +
		"    try:\n        globals()[words[0]](*words[1:]); answer = 'done'\n" +
		"    except (OSError, AssertionError) as e:\n        answer = 'refused %s' % e\n" +
		"    print('PROBE %s: %s' % (probe, answer), flush=True)\n"
	path := "/usr/local/lib/sp-test-inside.py"
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRedisBelongsToItsSite(t *testing.T) {
	webServer(t)
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	key, public := newKey(t, "ola")
	a, b := openSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		put(t, spec, "public/shell.php", shell)
		applyKeys(t, spec, public)
	}
	if exists(apt.RedisSource)() || exists(redisData)() {
		t.Error("something of Redis is there before a site wants it")
	}
	mustSetRedis(t, a, []string{"main 64", "second 64 refuse"})
	mustSetRedis(t, b, []string{"main 64"})
	checkHealthy(t, a)
	checkHealthy(t, b)

	// Each way in which code of a site runs, for the site itself and for another one.
	ways := map[string]func(spec api.SiteSpec, command string) string{
		"PHP": func(spec api.SiteSpec, command string) string { return php(t, spec, command) },
		"a cron job": func(spec api.SiteSpec, command string) string {
			applyCron(t, spec, cronJobSpec(t, 1, never, command))
			return string(runNow(t, spec, 1).Output)
		},
		"SSH": func(spec api.SiteSpec, command string) string {
			out, _ := visitorOf{t, clientIP(2), spec, key}.run(command)
			return out
		},
		"outside of a sandbox": func(spec api.SiteSpec, command string) string { return asSite(t, spec, command) },
	}
	data := redisData + "/" + a.User.String() + "-main"
	unit := redisUnit(a, "main")
	inRedis(t, a, "main", "SET", "secret", "of-a")
	inRedis(t, a, "main", "BGSAVE")
	eventually(t, "there is a copy", exists(data+"/dump.rdb"))
	pid := mainPIDs(t, unit)[unit]
	for where, run := range ways {
		if out := run(a, redisCommand(t, a, "main", "GET", "secret")+" 2>&1"); strings.TrimSpace(out) != "of-a" {
			t.Errorf("%s of its own site: %q", where, out)
		}
		script := redisCommand(t, a, "main", "GET", "secret") + "; ls " + filepath.Dir(redisSocket(t, a, "main")) + "; ls " + data + "; cat " + data + "/dump.rdb; cat /etc/simple-panel/redis/" + a.User.String() + "-main.conf; kill -9 " + pid + "; cat /proc/" + pid + "/environ; echo end"
		out := run(b, "exec 2>&1; "+script)
		if strings.Contains(out, "of-a") || strings.Contains(out, "REDIS") || strings.Contains(out, "redis.sock\n") || strings.Contains(out, "maxmemory") || !strings.Contains(out, "end") {
			t.Errorf("%s of another site: %q", where, out)
		}
		if n := strings.Count(out, "ermission denied") + strings.Count(out, "No such ") + strings.Count(out, "not permitted"); n < 7 {
			t.Errorf("%s of another site: only %d of 7 were refused: %q", where, n, out)
		}
	}
	if now := property(t, unit, "MainPID"); now != pid {
		t.Errorf("another site has ended the instance: %s, then %s", pid, now)
	}
	// Without redis-cli, as an application does it.
	put(t, a, "public/ping.php", `<?php $s = stream_socket_client('unix://`+redisSocket(t, a, "main")+`'); fwrite($s, "PING\r\n"); echo fgets($s);`)
	if got := get(t, "http://a.test/ping.php").body; got != "+PONG\r\n" {
		t.Errorf("PHP gets %q", got)
	}

	// What the site can change, and what not.
	for _, words := range [][]string{{"CONFIG", "SET", "dir", "/tmp"}, {"CONFIG", "SET", "dbfilename", "x"}, {"MODULE", "LOAD", "/usr/lib/redis/modules/rejson.so"}, {"DEBUG", "SLEEP", "0"}} {
		if got := inRedis(t, a, "main", words...); !strings.Contains(got, "ERR") {
			t.Errorf("%q: %q", words, got)
		}
	}
	if modules := inRedis(t, a, "main", "MODULE", "LIST"); strings.Contains(modules, "ReJSON") || strings.Contains(modules, "search") {
		t.Errorf("modules: %q", modules)
	}
	if out := output(t, "/usr/bin/ss", "-Hltnp"); strings.Contains(out, "redis") {
		t.Errorf("an instance listens on a port:\n%s", out)
	}
	if group := property(t, unit, "ControlGroup"); !strings.Contains(group, "/sp-site-"+a.User.String()+".slice/") {
		t.Errorf("it is in %s, outside of the limits of the site", group)
	}

	checkInsideOfRedis(t, a, b)
	mustSetRedis(t, a, nil, "main", "second")
	for _, pattern := range []string{"/etc/systemd/system/sp-redis-", "/etc/systemd/system/*.wants/sp-redis-", "/etc/simple-panel/redis/", redisData + "/"} {
		if left, _ := filepath.Glob(pattern + a.User.String() + "*"); len(left) > 0 {
			t.Errorf("left: %q", left)
		}
	}
	if got := inRedis(t, b, "main", "PING"); got != "PONG" {
		t.Errorf("the instance of the other site: %q", got)
	}
}

// checkInsideOfRedis runs a program of a site in the place of an instance, with everything else of the
// unit as it is.
func checkInsideOfRedis(t *testing.T, a, b api.SiteSpec) {
	t.Helper()
	helper := prepareProbes(t, a, b)
	put(t, a, "public/index.html", "of a")
	unit, data := redisUnit(a, "main"), redisData+"/"+a.User.String()
	forbidden := []string{
		"family 2 1", "family 10 1", "family 16 3", "family 38 5", "bind 127.0.0.1 0", "connect 127.0.0.1 3306", "connect " + metadata + " " + metadataPort,
		"namespace 10000000", "uring", "attach " + strconv.Itoa(helper), "look " + strconv.Itoa(helper),
		"read /var/www/b.test/public/index.html", "read /var/www/a.test/public/index.html", "read /dev/shm/of-b", "read /run/lock/of-b", "segment " + segmentKey,
		"read " + redisData + "/" + b.User.String() + "-main/dump.rdb", "reach " + redisSocket(t, b, "main"), "reach /run/dbus/system_bus_socket", "reach /run/ssh-unix-local/socket",
		"write /etc/x", "write /usr/x", "write /run/x", "write /var/lib/x", "write /var/www/a.test/x", "write /var/log/simple-panel/sites/a.test/php.log",
		"write " + data + "-second/x", "write " + redisData + "/x", "write /etc/simple-panel/redis/" + a.User.String() + "-main.conf",
	}
	allowed := []string{"write " + data + "-main/x", "write /tmp/x", "read /etc/simple-panel/redis/" + a.User.String() + "-main.conf"}

	checkProgramsNextToRedis(t, a, unit, data+"-main")
	dir := "/etc/systemd/system/" + unit + ".d"
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/test.conf", "[Service]\nType=oneshot\nRestart=no\nExecStartPre=\nExecStart=\nExecStart=/usr/bin/python3 "+insideProbes(t, append(slices.Clone(forbidden), allowed...))+"\nExecPaths=/usr\nTimeoutStartSec=1min\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	since := time.Now()
	output(t, "/usr/bin/systemctl", "restart", unit)
	output(t, "/usr/bin/journalctl", "--sync")
	out := output(t, "/usr/bin/journalctl", "--quiet", "--no-pager", "--output=cat", fmt.Sprintf("--since=@%d", since.Unix()), "--unit="+unit)
	for _, probe := range forbidden {
		if !strings.Contains(out, "PROBE "+probe+": refused ") {
			t.Errorf("inside of an instance: %s is not refused", probe)
		}
	}
	for _, probe := range allowed {
		if !strings.Contains(out, "PROBE "+probe+": done\n") {
			t.Errorf("inside of an instance: %s is not possible", probe)
		}
	}
	if t.Failed() {
		t.Logf("%s", out)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", unit)
	wantInRedis(t, "after the probes", a, "main", "PONG", "PING")
}

// checkProgramsNextToRedis starts programs where the instance runs, with the unit as it is. The mounts say
// what can be a program there, and that also holds for root.
func checkProgramsNextToRedis(t *testing.T, spec api.SiteSpec, unit, data string) {
	t.Helper()
	next := func(command ...string) (string, error) {
		out, err := exec.Command("/usr/bin/nsenter", append([]string{"--mount", "--target", property(t, unit, "MainPID"), "--"}, command...)...).CombinedOutput()
		return string(out), err
	}
	if out, err := next("/usr/bin/redis-server", "--version"); err != nil || !strings.Contains(out, "v="+apt.RedisLine+".") {
		t.Errorf("Redis itself, so the rest proves nothing: %v, %s", err, out)
	}
	id, err := os.ReadFile("/usr/bin/id")
	if err != nil {
		t.Fatal(err)
	}
	var own []string
	for _, dir := range []string{data, "/tmp", "/var/tmp", "/dev/shm", "/run/lock"} {
		if err := sysruntest.WriteProgram("/proc/"+property(t, unit, "MainPID")+"/root"+dir+"/id", id, 0o755); err != nil {
			t.Fatal(err)
		}
		own = append(own, dir+"/id")
	}
	if out := output(t, data+"/id"); !strings.Contains(out, "uid=") {
		t.Errorf("a program of its own does not run anywhere, so the rest proves nothing: %s", out)
	}
	loaders, _ := filepath.Glob("/usr/lib/*-linux-gnu/ld-linux-*.so.*")
	if len(loaders) != 1 {
		t.Fatalf("loaders: %q", loaders)
	}
	const says = "import os; print('uid=')"
	commands := [][]string{{"/usr/bin/id"}, {"/bin/bash", "--version"}, {"/usr/bin/python3", "-c", says}}
	for _, path := range own {
		commands = append(commands, []string{path})
	}
	for _, command := range slices.Clone(commands) {
		// The loader is one of the libraries, so it can be started. It cannot load a program either.
		commands = append(commands, append([]string{loaders[0]}, command...))
	}
	for _, command := range commands {
		if out, err := next(command...); err == nil || strings.Contains(out, "uid=") || !strings.Contains(out, "ermission denied") && !strings.Contains(out, "not permitted") && !strings.Contains(out, "failed to map") {
			t.Errorf("%q next to Redis: %v, %s", command, err, out)
		}
	}
	// It can write to its data and to what is temporary and its own, and nowhere else.
	cred := siteUser(t, spec)
	out, _ := exec.Command("/usr/bin/nsenter", "--mount", "--target", property(t, unit, "MainPID"), "--setuid", strconv.Itoa(int(cred.Uid)), "--setgid", strconv.Itoa(int(cred.Gid)), "--",
		"/usr/bin/find", data, "/run", "/etc", "/usr", "/var", "/srv", "/dev/shm", "/tmp", "-type", "d", "-writable").Output() // it cannot read everything
	places := strings.Fields(string(out))
	places = slices.DeleteFunc(places, func(place string) bool { return strings.HasPrefix(place, data+"/") })
	if want := []string{data, "/run/lock", "/var/tmp", "/dev/shm", "/tmp"}; !slices.Equal(places, want) {
		t.Errorf("it can write to %q, want %q", places, want)
	}
	for _, path := range own {
		if err := os.Remove("/proc/" + property(t, unit, "MainPID") + "/root" + path); err != nil {
			t.Error(err)
		}
	}
}

// What a site does to its instance must not hold up the others.
func TestNoRedisHoldsUpTheServer(t *testing.T) {
	webServer(t)
	evil, other := phpSpec(t, "evil.test", "8.4"), phpSpec(t, "other.test", "8.4")
	mustApply(t, evil)
	mustApply(t, other)
	mustSetRedis(t, evil, []string{"main 64"})
	unit, marker := redisUnit(evil, "main"), "/var/lib/simple-panel/unfinished/redis:"+evil.User.String()+"-main"

	took := func(do func()) time.Duration {
		began := time.Now()
		do()
		return time.Since(began).Round(10 * time.Millisecond)
	}
	usual := took(func() { mustApply(t, other) })
	// wait applies the other site while something is at work on the first one.
	wait := func(what string, limit time.Duration, work func()) {
		t.Helper()
		done := make(chan time.Duration, 1)
		go func() { done <- took(work) }()
		time.Sleep(300 * time.Millisecond)
		waited := took(func() { mustApply(t, other) })
		if waited > usual+limit {
			t.Errorf("%s: the other site has waited for %s, and usually takes %s", what, waited, usual)
		}
		select {
		case first := <-done:
			t.Logf("%s: that took %s, and the other site %s (usually %s)", what, first, waited, usual)
		case <-time.After(3 * time.Minute):
			t.Fatalf("%s: that does not end", what)
		}
	}
	unfinished := func() { write(t, marker, "apply") } // as if a change had been cut off
	const limit = 17 * time.Second                     // three times the patience of the agent, and some for the machine

	// Two ordinary commands, and it writes its log for hours.
	writes := func() {
		t.Helper()
		fillRedis(t, evil, "main", "x", 1000)
		inRedis(t, evil, "main", "CONFIG", "SET", "rdb-key-save-delay", "10000000")
		inRedis(t, evil, "main", "CONFIG", "SET", "appendonly", "yes")
		eventually(t, "it writes its log", func() bool {
			return strings.Contains(inRedis(t, evil, "main", "INFO", "persistence"), "aof_rewrite_in_progress:1")
		})
	}
	writes()
	unfinished()
	wait("a log that is written for ever, and the site is applied", limit, func() { mustApply(t, evil) })
	// A copy as well.
	inRedis(t, evil, "main", "CONFIG", "SET", "rdb-key-save-delay", "10000000")
	inRedis(t, evil, "main", "CONFIG", "SET", "appendonly", "no")
	killRedis(t, evil, "main")
	writes()
	end := time.AfterFunc(40*time.Second, func() { exec.Command("/usr/bin/systemctl", "kill", "--signal=KILL", unit).Run() })
	defer end.Stop()
	wait("a log that is written for ever, and Redis is to keep one", limit, func() {
		if err := setRedis(t, evil, []string{"main 64 refuse"}); err == nil || !strings.Contains(err.Error(), "Redis main stays as it was") {
			t.Errorf("a change of an instance that was ended: %v", err)
		}
	})
	eventually(t, "it runs again", func() bool { return property(t, unit, "ActiveState") == "active" })

	// One that never has read all of its data.
	dir := "/etc/systemd/system/" + unit + ".d"
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/test.conf", "[Service]\nExecStart=\nExecStart=/usr/bin/sleep infinity\nExecPaths=/usr\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", "--no-block", unit)
	eventually(t, "it is starting", func() bool { return property(t, unit, "ActiveState") == "activating" })
	wait("a start that never ends, and the site is applied", limit, func() { mustApply(t, evil) })
	unfinished()
	wait("a start that never ends, and a change was cut off", limit, func() { mustApply(t, evil) })
	if state := property(t, unit, "ActiveState"); state == "active" { // with the marker it was restarted
		t.Error("it is ready, so this proves nothing")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", unit)
	mustSetRedis(t, evil, []string{"main 96 refuse"})
	checkHealthy(t, evil)
	checkHealthy(t, other)
}

func TestRedisKeepsWhatItPromises(t *testing.T) {
	spec := phpSpec(t, "a.test", "8.4")
	if jobs, err := os.ReadFile(redisState); err == nil {
		// The server has restarted, and nobody has started an agent.
		wantInRedis(t, "after a restart of the server", spec, "second", string(jobs), "LLEN", "jobs")
		wantInRedis(t, "after a restart of the server", spec, "main", "pages", "GET", "cache")
		webServer(t)
		checkHealthy(t, spec)
		return
	}
	webServer(t)
	checkRedisOnAFullDisk(t)
	checkRedisWithoutMemoryForACopy(t)
	mustApply(t, spec)
	mustSetRedis(t, spec, []string{"main 64", "second 64 refuse"})

	push := func(name string) {
		t.Helper()
		if out := asSite(t, spec, "seq 1 1000 | sed 's/^/RPUSH jobs /' | redis-cli -s "+redisSocket(t, spec, name)+" --pipe"); !strings.Contains(out, "errors: 0, replies: 1000") {
			t.Fatal(out)
		}
	}
	push("second")
	time.Sleep(1500 * time.Millisecond) // it promises all but the last second
	killRedis(t, spec, "second")
	wantInRedis(t, "after kill -9", spec, "second", "1000", "LLEN", "jobs")

	// Full.
	taken, last := fillRedis(t, spec, "second", "x", 20000)
	if taken < 4000 || taken > 7000 || !strings.Contains(last, "OOM command not allowed") {
		t.Errorf("a queue of 64 MB has taken %d values of 10 kB, then: %s", taken, last)
	}
	if got := inRedis(t, spec, "second", "DBSIZE"); got != strconv.Itoa(taken+1) || inRedis(t, spec, "second", "LLEN", "jobs") != "1000" {
		t.Errorf("it has lost something: %s keys of %d", got, taken+1)
	}
	if status := redisStatus(t, spec, "second"); !status.Refusing || status.Evicted != 0 || status.LimitBytes != 64<<20 || status.UsedBytes < status.LimitBytes || status.Problem != "" || status.State != api.ServiceRuns {
		t.Errorf("a full queue: %+v", status)
	}
	if got := inRedis(t, spec, "second", "LPOP", "jobs"); got != "1" {
		t.Errorf("a full queue gives %q", got)
	}
	if taken, last := fillRedis(t, spec, "main", "x", 20000); taken != 20000 {
		t.Errorf("a full cache has taken %d values, then: %s", taken, last)
	}
	if status := redisStatus(t, spec, "main"); status.Refusing || status.Evicted < 5000 || status.UsedBytes > 80<<20 || status.Problem != "" {
		t.Errorf("a full cache: %+v", status)
	}

	// Another limit and another way to keep the data, both ways, with all of the data.
	// Room for more.
	asSite(t, spec, "for i in $(seq 0 99); do echo DEL x$i; done | redis-cli -s "+redisSocket(t, spec, "second"))
	if got := inRedis(t, spec, "second", "SET", "last", "none"); got != "OK" {
		t.Errorf("a queue with room says %q", got)
	}
	keys := inRedis(t, spec, "second", "DBSIZE")
	err := setRedis(t, spec, []string{"main 64", "second 32 refuse"})
	if err == nil || !strings.Contains(err.Error(), "MB in use, which is more than the 32 MB") {
		t.Errorf("less than what is in use: %v", err)
	}
	unit := redisUnit(spec, "second")
	pid := mainPIDs(t, unit)[unit]
	data := redisData + "/" + spec.User.String() + "-second/"
	for _, step := range []struct{ to, there, gone string }{
		{"second 128", "dump.rdb", "appendonlydir"}, {"second 160 refuse", "appendonlydir", "dump.rdb"}, {"second 192 refuse", "appendonlydir", "dump.rdb"},
	} {
		inRedis(t, spec, "second", "SET", "last", step.to)
		mustSetRedis(t, spec, []string{"main 64", step.to})
		if now := property(t, unit, "MainPID"); now != pid {
			t.Errorf("%s: it was restarted", step.to)
		}
		if !exists(data+step.there)() || exists(data+step.gone)() {
			t.Errorf("%s: %s is there: %v, %s: %v", step.to, step.there, exists(data+step.there)(), step.gone, exists(data+step.gone)())
		}
		killRedis(t, spec, "second")
		wantInRedis(t, step.to+", after kill -9", spec, "second", step.to, "GET", "last")
		if got := inRedis(t, spec, "second", "DBSIZE"); got != keys {
			t.Errorf("%s: it has %s keys and not %s", step.to, got, keys)
		}
		pid = property(t, unit, "MainPID")
		if status := redisStatus(t, spec, "second"); status.Problem != "" || status.LimitBytes != int64(status.MemoryMB)<<20 {
			t.Errorf("%s: %+v", step.to, status)
		}
		checkHealthy(t, spec)
	}
	if n, err := strconv.Atoi(keys); err != nil || n < 4000 {
		t.Errorf("only %s keys were left for this", keys)
	}

	// A script that never ends keeps it from answering, and then it cannot be changed, but the other one can.
	go asSite(t, spec, redisCommand(t, spec, "main", "EVAL", neverEnds, "0"))
	eventually(t, "the instance is busy", func() bool { return redisStatus(t, spec, "main").Problem != "" })
	began := time.Now()
	if err := setRedis(t, spec, []string{"main 32", "second 192 refuse"}); err == nil || !strings.Contains(err.Error(), "Redis main stays as it was") {
		t.Errorf("a busy instance: %v", err)
	}
	mustSetRedis(t, spec, []string{"main 64", "second 200 refuse"})
	if took := time.Since(began); took > time.Minute {
		t.Errorf("a busy instance has held up two changes for %s", took)
	}
	mustApply(t, spec)
	killRedis(t, spec, "main")

	// Each end writes a cache to the disk.
	for i := range 12 {
		inRedis(t, spec, "main", "SET", "round", strconv.Itoa(i))
		output(t, "/usr/bin/systemctl", "restart", redisUnit(spec, "main"))
		if got := inRedis(t, spec, "main", "GET", "round"); got != strconv.Itoa(i) {
			t.Errorf("after %d restarts, a cache has %q", i+1, got)
		}
	}
	inRedis(t, spec, "main", "SET", "cache", "pages")
	push("second")
	jobs := inRedis(t, spec, "second", "LLEN", "jobs")
	if err := os.WriteFile(redisState, []byte(jobs), 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, rebootFile, "")
}

// checkRedisOnAFullDisk has the data of the instances on a small disk of its own.
func checkRedisOnAFullDisk(t *testing.T) {
	t.Helper()
	spec := phpSpec(t, "small.test", "8.4")
	mustApply(t, spec)
	if err := os.MkdirAll(redisData, 0o711); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/truncate", "--size=80M", "/srv/redis.img")
	output(t, "/usr/sbin/mkfs.ext4", "-q", "-m", "0", "/srv/redis.img")
	output(t, "/usr/bin/mount", "-o", "loop", "/srv/redis.img", redisData)
	mustSetRedis(t, spec, []string{"main 32", "second 32 refuse"})
	inRedis(t, spec, "second", "SET", "job", "one")
	inRedis(t, spec, "main", "SET", "page", "one")
	time.Sleep(1500 * time.Millisecond)

	exec.Command("/usr/bin/dd", "if=/dev/zero", "of="+redisData+"/big", "bs=64k").Run() // it fails once the disk is full
	exec.Command("/usr/bin/dd", "if=/dev/zero", "of="+redisData+"/rest", "bs=1").Run()
	var last string
	if !becomes(20*time.Second, func() bool {
		last = inRedis(t, spec, "second", "SET", "more", strings.Repeat("x", 5000))
		return strings.Contains(last, "MISCONF")
	}) {
		t.Errorf("a queue on a full disk says %q", last)
	}
	within(t, 10*time.Second, "the status says so", func() bool {
		status := redisStatus(t, spec, "second")
		return status.Refusing && strings.Contains(status.Problem, "It cannot write to the disk, and takes no new data")
	})
	if taken, last := fillRedis(t, spec, "main", "x", 1000); taken != 1000 {
		t.Errorf("a cache on a full disk has taken %d values, then: %s", taken, last)
	}
	inRedis(t, spec, "main", "BGSAVE")
	within(t, 10*time.Second, "the copy fails", func() bool {
		return strings.Contains(redisStatus(t, spec, "main").Problem, "Its last copy to the disk has failed")
	})
	if got := inRedis(t, spec, "main", "SET", "page", "two"); got != "OK" {
		t.Errorf("after a copy that failed, a cache says %q", got)
	}
	// Neither can change the way in which it keeps its data now.
	for _, instances := range [][]string{{"main 32 refuse", "second 32 refuse"}, {"main 32", "second 32"}} {
		if err := setRedis(t, spec, instances); err == nil || !strings.Contains(err.Error(), "stays as it was") {
			t.Errorf("%q on a full disk: %v", instances, err)
		}
	}
	if got := inRedis(t, spec, "main", "CONFIG", "GET", "appendonly") + inRedis(t, spec, "main", "CONFIG", "GET", "maxmemory-policy"); got != "appendonly\nnomaxmemory-policy\nallkeys-lru" {
		t.Errorf("the cache is not as before: %q", got)
	}
	if got := inRedis(t, spec, "second", "CONFIG", "GET", "maxmemory-policy") + inRedis(t, spec, "second", "CONFIG", "GET", "save"); got != "maxmemory-policy\nnoevictionsave" {
		t.Errorf("the queue is not as before: %q", got)
	}

	for _, name := range []string{"/big", "/rest"} {
		if err := os.Remove(redisData + name); err != nil {
			t.Fatal(err)
		}
	}
	within(t, 20*time.Second, "the queue takes data again by itself", func() bool { return inRedis(t, spec, "second", "SET", "job", "two") == "OK" })
	time.Sleep(1500 * time.Millisecond)
	killRedis(t, spec, "second")
	wantInRedis(t, "after a full disk", spec, "second", "two", "GET", "job")
	inRedis(t, spec, "main", "BGSAVE")
	within(t, 10*time.Second, "the copy works again", func() bool { return redisStatus(t, spec, "main").Problem == "" })
	mustSetRedis(t, spec, nil, "main", "second")
	output(t, "/usr/bin/umount", redisData)
}

// checkRedisWithoutMemoryForACopy has an instance write all of its data while the site changes it. For that
// it needs up to twice the memory, and the kernel ends something once there is no more.
func checkRedisWithoutMemoryForACopy(t *testing.T) {
	t.Helper()
	spec := phpSpec(t, "tight.test", "8.4")
	mustApply(t, spec)
	mustSetRedis(t, spec, []string{"main 200"})
	unit := redisUnit(spec, "main")
	if taken, last := fillRedis(t, spec, "main", "x", 15000); taken != 15000 {
		t.Fatalf("taken %d, then: %s", taken, last)
	}
	pid := mainPIDs(t, unit)[unit]
	group := "/sys/fs/cgroup" + property(t, unit, "ControlGroup")
	now, err := os.ReadFile(group + "/memory.current")
	if err != nil {
		t.Fatal(err)
	}
	used, err := strconv.Atoi(strings.TrimSpace(string(now)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(group+"/memory.max", []byte(strconv.Itoa(used+30<<20)), 0o644); err != nil {
		t.Fatal(err)
	}
	inRedis(t, spec, "main", "CONFIG", "SET", "rdb-key-save-delay", "1000") // so that it takes long enough
	kills := func() string {
		data, _ := os.ReadFile(group + "/memory.events")
		return regexp.MustCompile(`(?m)^oom_kill \d+$`).FindString(string(data))
	}
	before := kills()
	inRedis(t, spec, "main", "BGSAVE")
	if taken, last := fillRedis(t, spec, "main", "x", 15000); taken != 15000 {
		t.Errorf("while there was no memory for a copy, a cache has taken %d values, then: %s", taken, last)
	}
	within(t, 20*time.Second, "the copy fails", func() bool {
		return strings.Contains(redisStatus(t, spec, "main").Problem, "Its last copy to the disk has failed")
	})
	if kills() == before {
		t.Errorf("the kernel has ended nothing, so this proves nothing: %s", before)
	}

	// The same while it changes to a queue: it stays a cache, with all of its data.
	keys := inRedis(t, spec, "main", "DBSIZE")
	done := make(chan error, 1)
	go func() { done <- setRedis(t, spec, []string{"main 200 refuse"}) }()
	for changed := false; !changed; {
		fillRedis(t, spec, "main", "x", 5000)
		select {
		case err := <-done:
			if changed = true; err == nil || !strings.Contains(err.Error(), "Redis main stays as it was, because it could not write its data") {
				t.Errorf("a change without memory for it: %v", err)
			}
		default:
		}
	}
	if now := property(t, unit, "MainPID"); now != pid || property(t, unit, "NRestarts") != "0" {
		t.Errorf("the instance itself was ended: %s, then %s", pid, now)
	}
	if got := inRedis(t, spec, "main", "DBSIZE"); got != keys || keys != "15000" {
		t.Errorf("it had %s keys and has %s", keys, got)
	}
	if got := inRedis(t, spec, "main", "CONFIG", "GET", "appendonly") + inRedis(t, spec, "main", "CONFIG", "GET", "maxmemory-policy"); got != "appendonly\nnomaxmemory-policy\nallkeys-lru" {
		t.Errorf("the cache is not as before: %q", got)
	}
	mustSetRedis(t, spec, nil, "main")
}

func TestRedisIsInstalledOnlyFromItsRepository(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	aptGet(t, "update")
	const ofDebian = "5:"
	before := candidate(t, "redis-server")
	if !strings.HasPrefix(before, ofDebian) {
		t.Fatalf("Debian has %s, so this proves nothing", before)
	}
	untouched := func(when string) {
		t.Helper()
		for _, path := range []string{apt.RedisSource, apt.RedisPreferences, "/usr/share/keyrings/simple-panel-redis.gpg", "/etc/systemd/system/redis-server.service", "/etc/systemd/system/" + redisUnit(spec, "main"), redisData} {
			if exists(path)() {
				t.Errorf("%s: there is %s", when, path)
			}
		}
	}
	refused := func(when, says string) {
		t.Helper()
		began := time.Now()
		err := setRedis(t, spec, []string{"main 64"})
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v", when, err)
		}
		t.Logf("%s, after %s: %v", when, time.Since(began).Round(time.Second), err)
		untouched(when)
	}

	// Nobody answers there.
	hosts, err := os.ReadFile("/etc/hosts")
	if err != nil {
		t.Fatal(err)
	}
	write(t, "/etc/hosts", string(hosts)+"127.0.0.1 packages.redis.io\n")
	refused("the repository is blocked", ". Nothing was changed. See whether this server reaches it: curl -I https://packages.redis.io/deb/dists/trixie/InRelease")
	if version(t, "redis-server") != "" || candidate(t, "redis-server") != before {
		t.Errorf("installed %q, and apt would install %s", version(t, "redis-server"), candidate(t, "redis-server"))
	}
	write(t, "/etc/hosts", string(hosts))
	time.Sleep(6 * time.Second) // Go remembers that file for five

	// The key is there, but apt cannot read the lists.
	const proxy = "/etc/apt/apt.conf.d/99mine"
	write(t, proxy, "Acquire::https::packages.redis.io::Proxy \"http://127.0.0.1:9\";\n")
	refused("apt cannot reach the repository", ". Nothing was changed. See whether this server reaches it: curl")
	if version(t, "redis-server") != "" || candidate(t, "redis-server") != before {
		t.Errorf("installed %q, and apt would install %s", version(t, "redis-server"), candidate(t, "redis-server"))
	}
	if err := os.Remove(proxy); err != nil {
		t.Fatal(err)
	}

	// Somebody has told apt to prefer that of Debian.
	const mine = "/etc/apt/preferences.d/00-mine"
	write(t, mine, "Package: redis-server\nPin: release o=Debian\nPin-Priority: 1001\n")
	refused("apt prefers Debian", "apt would install redis-server "+ofDebian)
	if version(t, "redis-server") != "" {
		t.Error("Redis of Debian is installed")
	}
	if err := os.Remove(mine); err != nil {
		t.Fatal(err)
	}

	// A third repository has one of the same line, and a higher one.
	dir := t.TempDir()
	if err := errors.Join(os.Chmod(dir, 0o755), os.MkdirAll(dir+"/redis/DEBIAN", 0o755)); err != nil {
		t.Fatal(err)
	}
	control := "Package: redis-server\nVersion: 6:" + apt.RedisLine + ".999\nArchitecture: all\nMaintainer: x <x@example.com>\nDescription: x\n"
	write(t, dir+"/redis/DEBIAN/control", control)
	output(t, "/usr/bin/dpkg-deb", "--root-owner-group", "--build", dir+"/redis", dir+"/redis.deb")
	deb, err := os.ReadFile(dir + "/redis.deb")
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/Packages", fmt.Sprintf("%sFilename: ./redis.deb\nSize: %d\nSHA256: %x\n\n", control, len(deb), sha256.Sum256(deb)))
	const third = "/etc/apt/sources.list.d/third.list"
	write(t, third, "deb [trusted=yes] file:"+dir+" ./\n")
	aptGet(t, "update")
	refused("a third repository has Redis", "apt would install redis-server 6:"+apt.RedisLine+".999")
	if version(t, "redis-server") != "" {
		t.Error("Redis of a third repository is installed")
	}
	if err := os.Remove(third); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "update")

	// The owner has one himself.
	aptGet(t, "install", "redis-server")
	own := version(t, "redis-server")
	pid := mainPIDs(t, "redis-server.service")["redis-server.service"]
	output(t, "/usr/bin/redis-cli", "SET", "mine", "yes")
	refused("the owner has Redis", "The package redis-server is on this server already")
	if got := version(t, "redis-server"); got != own || property(t, "redis-server.service", "MainPID") != pid || property(t, "redis-server.service", "UnitFileState") != "enabled" || strings.TrimSpace(output(t, "/usr/bin/redis-cli", "GET", "mine")) != "yes" {
		t.Errorf("the Redis of the owner is not as before: %s, then %s", own, got)
	}
	aptGet(t, "remove", "redis-server") // as the message says; his tools stay

	tools := version(t, "redis-tools")
	said, err := call[[]string](t, api.OpRedisApply, redisRequest(t, spec, []string{"main 64"}), saysEnv+"=1")
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.HasPrefix(tools, ofDebian) || !strings.Contains(text, "The package redis-tools is there already. It is brought to the version of the server") {
		t.Errorf("with the tools %s of the owner, it says:\n%s", tools, text)
	}
	if got := version(t, "redis-server"); !strings.HasPrefix(got, "6:"+apt.RedisLine+".") || got != version(t, "redis-tools") {
		t.Errorf("installed %s, with the tools %s", got, version(t, "redis-tools"))
	}
	status, err := call[api.RedisStatus](t, api.OpRedisStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil || !strings.HasPrefix(status.Version, apt.RedisLine+".") || inRedis(t, spec, "main", "PING") != "PONG" {
		t.Errorf("%+v, %v", status, err)
	}
	if state := property(t, "redis-server.service", "LoadState") + " " + property(t, "redis-server.service", "ActiveState"); state != "masked inactive" {
		t.Errorf("the service of the package is %s", state)
	}
	// Neither a mask that is gone nor another server that somebody installs later keeps the instances from
	// being changed.
	aptGet(t, "install", "valkey-server")
	output(t, "/usr/bin/systemctl", "disable", "--now", "valkey-server.service")
	unguardRedis(t)
	mustSetRedis(t, spec, []string{"main 80"})
	guardedRedis(t, "after a change of an instance")
	if status := redisStatus(t, spec, "main"); status.LimitBytes != 80<<20 {
		t.Errorf("next to Valkey: %+v", status)
	}
	if !candidateFrom(t, "redis-server", apt.Redis) {
		t.Errorf("updates come from elsewhere: %s", candidate(t, "redis-server"))
	}
	// Nothing else comes from there, and if it is gone, nothing of Debian comes in its place.
	if got := candidate(t, "redis"); strings.HasPrefix(got, "6:") {
		t.Errorf("apt would install redis %s", got)
	}
	if err := os.Rename(apt.RedisSource, "/root/redis.sources"); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "update")
	if got := output(t, "/usr/bin/apt-get", "-s", "dist-upgrade"); strings.Contains(got, "Inst redis") {
		t.Errorf("without the repository:\n%s", got)
	}
}

// unguardRedis starts the service of the package, which every site reaches.
func unguardRedis(t *testing.T) {
	t.Helper()
	output(t, "/usr/bin/systemctl", "unmask", apt.RedisService)
	output(t, "/usr/bin/systemctl", "start", apt.RedisService)
	if out := output(t, "/usr/bin/ss", "-Hltnp"); !strings.Contains(out, "redis") {
		t.Fatalf("it does not listen, so this proves nothing:\n%s", out)
	}
}

func guardedRedis(t *testing.T, when string) {
	t.Helper()
	within(t, 20*time.Second, when+", the service of the package is masked and stopped", func() bool {
		return property(t, apt.RedisService, "LoadState")+" "+property(t, apt.RedisService, "ActiveState") == "masked inactive"
	})
}

func TestRedisUpdate(t *testing.T) {
	panelWithWeb(t)
	before := apt.Redis
	before.Version = "6:8.10.*"
	run := sysruntest.Changer{Runner: sysrun.Exec{}}
	say := func(m string) { t.Log(m) }
	if err := apt.EnsureRepo(t.Context(), run, before, say); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "mask", apt.RedisService)
	if err := apt.Install(t.Context(), run, say, apt.RedisPackages()...); err != nil {
		t.Fatal(err)
	}
	if got := version(t, "redis-server"); !strings.HasPrefix(got, "6:8.10.") {
		t.Fatalf("installed %s, so this proves nothing", got)
	}
	refreshed(t)

	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	mustSetRedis(t, a, []string{"main 64", "second 64 refuse"})
	mustSetRedis(t, b, []string{"main 64 refuse"})
	instances := []string{redisUnit(a, "main"), redisUnit(a, "second"), redisUnit(b, "main")}
	runs := func(spec api.SiteSpec, name string) string {
		m := regexp.MustCompile(`redis_version:(\S+)`).FindStringSubmatch(inRedis(t, spec, name, "INFO", "server"))
		if m == nil {
			return ""
		}
		return m[1]
	}
	if got := runs(a, "second"); !strings.HasPrefix(got, "8.10.") {
		t.Fatalf("the instance is %q", got)
	}
	inRedis(t, a, "main", "SET", "x", "cache of a")
	inRedis(t, a, "second", "SET", "x", "queue of a")
	inRedis(t, b, "main", "SET", "x", "queue of b")
	// As the next version of the panel does it, by itself: the line changes, and the update comes as any
	// other.
	if altered, err := apt.Redis.Altered(); altered != "" || err != nil {
		t.Errorf("the files of the line before are changes of the owner: %s, %v", altered, err)
	}
	if outdated, err := apt.Redis.Outdated(); !outdated || err != nil {
		t.Errorf("the files of the line before are up to date: %v, %v", outdated, err)
	}
	write(t, agent.SetupPath, `{"Finished": true}`) // before that it leaves the repositories to the setup
	output(t, "/usr/bin/systemctl", "restart", "simple-panel-agent.service")
	within(t, 4*time.Minute, "the agent allows the next line", func() bool {
		outdated, err := apt.Redis.Outdated()
		return !outdated && err == nil
	})
	pids := mainPIDs(t, append(slices.Clone(instances), fpmUnit(a)+".service", fpmUnit(b)+".service", "nginx.service")...)
	time.Sleep(time.Second) // the journal is asked by whole seconds
	since := time.Now()
	aptGet(t, "install", "--only-upgrade", "redis-server", "redis-tools")
	if got := version(t, "redis-server"); !strings.HasPrefix(got, "6:"+apt.RedisLine+".") {
		t.Fatalf("updated to %s", got)
	}
	if state := property(t, apt.RedisService, "LoadState") + " " + property(t, apt.RedisService, "ActiveState"); state != "masked inactive" {
		t.Errorf("the service of the package is %s", state)
	}
	refreshed(t)
	restarted(t, pids, instances...)
	for spec, wants := range map[*api.SiteSpec]map[string]string{&a: {"main": "cache of a", "second": "queue of a"}, &b: {"main": "queue of b"}} {
		for name, want := range wants {
			if got := inRedis(t, *spec, name, "GET", "x"); got != want || !strings.HasPrefix(runs(*spec, name), apt.RedisLine+".") {
				t.Errorf("Redis %s of %s is %s and has %q", name, spec.Domain, runs(*spec, name), got)
			}
		}
	}
	defer func() {
		t.Helper()
		unguardRedis(t)
		aptGet(t, "install", "--reinstall", "redis-tools")
		refreshed(t)
		guardedRedis(t, "after a change of the packages")
		unguardRedis(t)
		output(t, "/usr/bin/systemctl", "restart", "simple-panel-agent.service")
		guardedRedis(t, "after the renewal")
	}()
	// One after the other: each stops only once the one before it runs again.
	log := output(t, "/usr/bin/journalctl", "--quiet", "--no-pager", "--output=cat", fmt.Sprintf("--since=@%d", since.Unix()), "_PID=1")
	var order []string
	for _, line := range regexp.MustCompile(`(?m)^(Stopping|Started) (sp-redis-\S+)`).FindAllStringSubmatch(log, -1) {
		order = append(order, line[1])
	}
	if got := strings.Join(order, " "); got != "Stopping Started Stopping Started Stopping Started" {
		t.Errorf("they were restarted in this order: %s\n%s", got, hookLog(t))
	}
	checkHealthy(t, a)
	checkHealthy(t, b)
}

func TestRedisAndRestore(t *testing.T) {
	webServer(t)
	needCron(t)
	needBackups(t)
	spec, password := shop(t, "shop.test", "8.4", "shop")
	newest := func() string { return siteBackups(t, spec).Snapshots[0].ID }
	mustRun(t, "backup", "run")
	without := newest() // from before the site had any Redis
	mustSetRedis(t, spec, []string{"main 64", "second 64 refuse"})
	mustRun(t, "backup", "run")
	with := newest()
	both := func(value string) {
		t.Helper()
		for _, name := range []string{"main", "second"} {
			wantInRedis(t, "before", spec, name, "OK", "SET", "x", value)
		}
	}
	restore := func(snapshot string, files, databases bool) {
		t.Helper()
		began := time.Now()
		if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: api.BackupLocal, Snapshot: snapshot, Files: files, Databases: databases}); err != nil {
			t.Fatalf("restore: %v", err)
		}
		if took := time.Since(began); took > 100*time.Second {
			t.Errorf("the restore has taken %s", took)
		}
		checkNoLeftovers(t)
		checkHealthy(t, spec)
		if left, _ := filepath.Glob(redisData + "/*"); len(left) != 2 {
			t.Errorf("left: %q", left)
		}
	}

	both("since the backup")
	changeShop(t, spec, "shop", password)
	restore(with, true, false)
	checkShop(t, spec, "apple,pear one")
	wantInRedis(t, "after a restore of the files", spec, "main", "since the backup", "GET", "x")
	wantInRedis(t, "after a restore of the files", spec, "second", "since the backup", "GET", "x")

	// Both are busy with a script that never ends, so they have to be ended.
	for _, name := range []string{"main", "second"} {
		go asSite(t, spec, redisCommand(t, spec, name, "EVAL", neverEnds, "0"))
	}
	eventually(t, "both are busy", func() bool {
		return redisStatus(t, spec, "main").Problem != "" && redisStatus(t, spec, "second").Problem != ""
	})
	restore(with, false, true)
	checkShop(t, spec, "apple one")
	wantInRedis(t, "after a restore of the databases", spec, "main", "0", "DBSIZE")
	wantInRedis(t, "after a restore of the databases", spec, "second", "0", "DBSIZE")

	both("once more")
	restore(with, true, true)
	wantInRedis(t, "after a restore of everything", spec, "main", "0", "DBSIZE")
	wantInRedis(t, "after a restore of everything", spec, "second", "0", "DBSIZE")

	// A backup that knows nothing of them leaves them there, empty.
	both("and again")
	restore(without, true, true)
	wantInRedis(t, "after a restore of a backup without Redis", spec, "main", "0", "DBSIZE")
	wantInRedis(t, "after a restore of a backup without Redis", spec, "second", "0", "DBSIZE")

	// A site that is deleted while an instance is busy, and that comes back.
	both("before the deletion")
	uid := siteUser(t, spec).Uid
	go asUser(siteUser(t, spec), redisCommand(t, spec, "second", "EVAL", neverEnds, "0"))
	eventually(t, "it is busy", func() bool { return redisStatus(t, spec, "second").Problem != "" })
	mustDelete(t, spec)
	if left := remains(t, spec, uid); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	if left, _ := filepath.Glob(redisData + "/*"); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	mustRun(t, "backup", "restore", "--site", "shop.test")
	checkHealthy(t, spec)
	checkShop(t, spec, "apple one")
	wantInRedis(t, "after the return of the site", spec, "second", "0", "DBSIZE")
	if status := redisStatus(t, spec, "second"); !status.Refuse || status.MemoryMB != 64 {
		t.Errorf("%+v", status)
	}

	// On a server that cannot get Redis, the site comes back without it.
	mustDelete(t, spec)
	aptGet(t, "purge", "redis-server", "redis-tools")
	for _, path := range []string{apt.RedisSource, apt.RedisPreferences, "/etc/systemd/system/redis-server.service"} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	hosts, err := os.ReadFile("/etc/hosts")
	if err != nil {
		t.Fatal(err)
	}
	write(t, "/etc/hosts", string(hosts)+"127.0.0.1 packages.redis.io\n")
	if out := string(mustRun(t, "backup", "restore", "--site", "shop.test")); !strings.Contains(out, "Warning: the site is restored without its Redis") {
		t.Errorf("the restore says:\n%s", out)
	}
	checkHealthy(t, spec)
	checkShop(t, spec, "apple one")
	// It needs none for a backup from before there was one.
	mustDelete(t, spec)
	if out := string(mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", without, "--from", api.BackupLocal)); strings.Contains(out, "Redis") {
		t.Errorf("the restore of a backup without Redis says:\n%s", out)
	}
	checkHealthy(t, spec)
}
