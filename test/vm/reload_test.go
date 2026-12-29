//go:build vm

package vm

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const reloaded = "PHP of this site has been reloaded.\n"

func reloadUnit(spec api.SiteSpec) string   { return "sp-reload-" + spec.User.String() }
func reloadSocket(spec api.SiteSpec) string { return api.ReloadSocket(spec.User.String()) }

const reloadCommand = "/usr/bin/simple-panel site reload"

// formerCommand is what a site had for that before version 0.4.
func formerCommand(spec api.SiteSpec) string {
	return api.SiteBinDir + "/" + spec.User.String() + "/site-reload"
}

// reloadVisitor lets somebody log in to a site.
func reloadVisitor(t *testing.T, spec api.SiteSpec, name string) visitorOf {
	t.Helper()
	key, public := newKey(t, name)
	applyKeys(t, spec, public)
	return visitorOf{t, clientIP(2), spec, key}
}

// slowly is a page that takes ?s= seconds. sleep() would end at once when PHP is asked to end.
const slowly = `<?php $end = microtime(true) + (float) ($_GET['s'] ?? 0);
while (microtime(true) < $end) usleep(20000);
echo 'done ', $_GET['n'] ?? '';`

func TestSiteReloadUnderTraffic(t *testing.T) {
	webServer(t)
	needSandbox(t)
	outsideNetwork(t)
	spec := phpSpec(t, "a.test", "8.4")
	spec.PHP.MaxChildren = 20
	mustApply(t, spec)
	put(t, spec, "public/index.php", slowly)
	ola := reloadVisitor(t, spec, "ola")
	eventually(t, "a answers", func() bool { a, err := request("http://a.test/", nil); return err == nil && a.status == 200 })
	pid := property(t, fpmUnit(spec)+".service", "MainPID")

	var requests sync.WaitGroup
	var wrong atomic.Int64
	var longest atomic.Int64
	stop, stopped := make(chan struct{}), make(chan int)
	go func() {
		every := time.NewTicker(100 * time.Millisecond)
		defer every.Stop()
		for n := 0; ; n++ {
			select {
			case <-stop:
				stopped <- n
				return
			case <-every.C:
			}
			requests.Go(func() {
				seconds := 0
				if n%10 == 0 {
					seconds = 3
				}
				began := time.Now()
				a, err := request(fmt.Sprintf("http://a.test/?s=%d&n=%d", seconds, n), nil)
				if err != nil || a.status != 200 || a.body != fmt.Sprintf("done %d", n) {
					wrong.Add(1)
					fmt.Fprintf(os.Stderr, "request %d of %d s: %d %.80q, %v\n", n, seconds, a.status, a.body, err)
				}
				if took := int64(time.Since(began)); took > longest.Load() {
					longest.Store(took)
				}
			})
		}
	}()
	time.Sleep(time.Second)
	began := time.Now()
	for i := range 20 {
		if out, code := ola.run("simple-panel site reload"); code != 0 || out != reloaded {
			t.Errorf("call %d: exit %d %q", i, code, out)
		}
	}
	took := time.Since(began)
	// The traffic goes on while PHP works off what has waited. It starts one process for all of that,
	// and another one only for each new request, so without any the last ones would wait for all others.
	time.Sleep(5 * time.Second)
	close(stop)
	n := <-stopped
	requests.Wait()
	// PHP itself says for each signal that it has begun to reload, also while it still does.
	log, err := os.ReadFile("/var/log/simple-panel/sites/a.test/php.log")
	if err != nil {
		t.Fatal(err)
	}
	if reloads := strings.Count(string(log), "Reloading in progress"); reloads < 20 {
		t.Errorf("PHP has reloaded %d times for 20 calls", reloads)
	}
	t.Logf("%d requests while 20 reloads took %s, the longest %s", n, took, time.Duration(longest.Load()))
	if wrong.Load() > 0 {
		t.Errorf("%d of %d requests were not answered", wrong.Load(), n)
	}
	if now := property(t, fpmUnit(spec)+".service", "MainPID"); now != pid {
		t.Errorf("PHP was restarted: process %s, then %s", pid, now)
	}
	checkHealthy(t, spec)
}

// cached is a page of a release that says which files the OPcache has.
const cached = `<?php require __DIR__ . '/../lib.php';
$files = array_filter(array_keys(opcache_get_status()['scripts']), fn($f) => str_contains($f, '/releases/'));
sort($files);
echo release(), ' ', implode(',', array_map(fn($f) => substr($f, strlen('/var/www/a.test/releases/')), $files));`

func TestSiteReloadServesTheNewRelease(t *testing.T) {
	webServer(t)
	needSandbox(t)
	outsideNetwork(t)
	needCron(t)
	spec := phpSpec(t, "a.test", "8.4")
	spec.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	mustApply(t, spec)
	for _, n := range []string{"1", "2"} {
		put(t, spec, "releases/"+n+"/public/index.php", cached)
		put(t, spec, "releases/"+n+"/lib.php", "<?php function release() { return 'release "+n+"'; }")
	}
	ola := reloadVisitor(t, spec, "ola")
	page := func() string {
		a, err := request("http://a.test/", nil)
		if err != nil {
			return err.Error()
		}
		return a.body
	}
	release := func(n, reload string) (string, int) {
		return ola.run("ln -s releases/" + n + " next && mv -T next current && curl -s http://127.0.0.1/ >/dev/null; " + reload)
	}
	release("1", "true")
	eventually(t, "the first release", func() bool { return page() == "release 1 1/lib.php,1/public/index.php" })
	release("2", "true")
	if got := page(); !strings.HasPrefix(got, "release 2 ") {
		t.Errorf("without a reload: %s", got)
	}
	// The OPcache takes a file only once it is two seconds old, so one of them can come later than the other.
	eventually(t, "both releases, without a reload", func() bool {
		return page() == "release 2 1/lib.php,1/public/index.php,2/lib.php,2/public/index.php"
	})
	// After the switch, after a rollback, and from everywhere the user of the site is at home.
	const second, first = "release 2 2/lib.php,2/public/index.php", "release 1 1/lib.php,1/public/index.php"
	if out, code := release("2", "simple-panel site reload"); code != 0 || out != reloaded {
		t.Errorf("exit %d %q", code, out)
	}
	eventually(t, "only the second release", func() bool { return page() == second })
	if out, code := release("1", "simple-panel site reload"); code != 0 || out != reloaded {
		t.Errorf("a rollback: exit %d %q", code, out)
	}
	eventually(t, "only the first release", func() bool { return page() == first })
	release("2", "true")
	applyCron(t, spec, cronJobSpec(t, 1, "0 0 1 1 *", "simple-panel site reload"))
	if out := runNow(t, spec, 1); out.Last.ExitCode != 0 || string(out.Output) != reloaded {
		t.Errorf("a cron job: %+v", out)
	}
	eventually(t, "only the second release, after a cron job", func() bool { return page() == second })
	put(t, spec, "releases/2/public/shell.php", shell)
	if out := php(t, spec, reloadCommand); out != reloaded {
		t.Errorf("a page: %q", out)
	}
	eventually(t, "only the second release, after a page", func() bool { return page() == second })
}

// A deployment and a change of the settings at the same time: PHP never ends because of files that
// were not tested, and has none that were refused.
func TestSiteReloadDuringChanges(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	spec.PHP.MaxChildren = 20
	mustApply(t, spec)
	put(t, spec, "public/index.php", slowly)
	put(t, spec, "public/memory.php", "<?php echo ini_get('memory_limit');")
	service := fpmUnit(spec) + ".service"
	memory := func() string {
		a, err := request("http://a.test/memory.php", nil)
		if err != nil {
			return err.Error()
		}
		return a.body
	}
	eventually(t, "a answers", func() bool { return memory() == "128M" })
	pid := property(t, service, "MainPID")

	stop := make(chan struct{})
	var others sync.WaitGroup
	var asked atomic.Int64
	others.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				if dialReload(reloadSocket(spec)) {
					asked.Add(1)
				}
			}
		}
	})
	// They keep PHP from reading its files for a while after each reload.
	others.Go(func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			if a, err := request(fmt.Sprintf("http://a.test/?s=2&n=%d", n), nil); err != nil || a.status != 200 || a.body != fmt.Sprintf("done %d", n) {
				t.Errorf("a request of 2 s: %d %.80q %v", a.status, a.body, err)
			}
		}
	})
	const broken = "/etc/nginx/simple-panel.d/a.test/broken.conf"
	if err := os.MkdirAll(filepath.Dir(broken), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		spec.PHP.MemoryMB = 200 + i
		mustApply(t, spec)
		if want := fmt.Sprintf("%dM", 200+i); !becomes(15*time.Second, func() bool { return memory() == want }) {
			t.Errorf("change %d: %s, want %s", i, memory(), want)
		}
		// nginx refuses this one after PHP has accepted it.
		if err := os.WriteFile(broken, []byte("nonsense;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		refused := spec
		php := *spec.PHP
		php.MemoryMB = 300 + i
		refused.PHP = &php
		if _, err := call[struct{}](t, api.OpSiteApply, refused); err == nil {
			t.Error("nginx accepts nonsense")
		}
		if err := os.Remove(broken); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second) // the last request of before has ended
		if want := fmt.Sprintf("%dM", 200+i); !becomes(15*time.Second, func() bool { return memory() == want }) {
			t.Errorf("refused change %d: %s, want %s", i, memory(), want)
		}
	}
	close(stop)
	others.Wait()
	t.Logf("%d connections meanwhile", asked.Load())
	checkRefusedPoolIsGivenBack(t, spec, memory)
	if now := property(t, service, "MainPID"); now != pid || property(t, service, "NRestarts") != "0" {
		t.Errorf("PHP has ended: process %s, then %s, %s restarts", pid, now, property(t, service, "NRestarts"))
	}
	if !becomes(20*time.Second, func() bool { return asSite(t, spec, reloadCommand) == reloaded }) {
		t.Error("no reload afterwards")
	}
	checkHealthy(t, spec)

	// Somebody makes a mistake in the pool, or the site closes its log.
	pool := "/etc/simple-panel/fpm/" + spec.User.String() + ".conf"
	good, err := os.ReadFile(pool)
	if err != nil {
		t.Fatal(err)
	}
	for what, breakIt := range map[string]func(){
		"unknown entry 'nonsense'": func() { os.WriteFile(pool, append(slices.Clone(good), "nonsense = 1\n"...), 0o640) },
		"php.log":                  func() { asSite(t, spec, "chmod 0 /var/log/simple-panel/sites/a.test/php.log") },
	} {
		time.Sleep(2 * time.Second)
		breakIt()
		if out := asSite(t, spec, reloadCommand); !strings.Contains(out, "PHP cannot read its configuration and goes on") || !strings.Contains(out, what) || !strings.Contains(out, "exit status 1") {
			t.Errorf("%s: %q", what, out)
		}
		time.Sleep(time.Second)
		if got := memory(); got != "207M" || property(t, service, "MainPID") != pid {
			t.Errorf("%s: PHP does not go on: %s", what, got)
		}
		mustApply(t, spec)
		checkHealthy(t, spec)
	}
	if out := asSite(t, spec, reloadCommand); out != reloaded {
		t.Errorf("repaired: %q", out)
	}
}

// checkRefusedPoolIsGivenBack has PHP read a new pool for certain, between the moment when that is
// written and the one when nginx refuses the change.
func checkRefusedPoolIsGivenBack(t *testing.T, spec api.SiteSpec, memory func() string) {
	t.Helper()
	const hold, broken = "/etc/nginx/simple-panel.d/a.test/a-hold.conf", "/etc/nginx/simple-panel.d/a.test/broken.conf"
	before := memory()
	// Callers that still wait there would reload PHP afterwards, and hide it if the agent does not.
	socket := reloadUnit(spec) + ".socket"
	output(t, "/usr/bin/systemctl", "stop", socket)
	defer output(t, "/usr/bin/systemctl", "start", socket)
	eventually(t, "no reload is under way", func() bool {
		return output(t, "/usr/bin/systemctl", "list-units", "--plain", "--no-legend", reloadUnit(spec)+"@*") == ""
	})
	// nginx waits at the first file until somebody writes to it, and refuses the second one.
	if err := syscall.Mkfifo(hold, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("nonsense;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused, php := spec, *spec.PHP
	php.MemoryMB = 333
	refused.PHP = &php
	done := make(chan error, 1)
	go func() {
		_, err := call[struct{}](t, api.OpSiteApply, refused)
		done <- err
	}()
	eventually(t, "the new pool is written", inFile("/etc/simple-panel/fpm/"+spec.User.String()+".conf", "333M"))
	// As by a reload from before the change that has waited for a request until now.
	output(t, "/usr/bin/systemctl", "reload", fpmUnit(spec)+".service")
	eventually(t, "PHP has read the new pool", func() bool { return memory() == "333M" })
	writer, err := os.OpenFile(hold, os.O_WRONLY, 0) // waits for nginx
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	if err := <-done; err == nil {
		t.Error("nginx accepts nonsense")
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if !becomes(15*time.Second, func() bool { return memory() == before }) {
		t.Errorf("PHP goes on with a pool that was refused: %s, want %s", memory(), before)
	}
}

// reloadFlood connects to a socket as often as it can.
const reloadFlood = `python3 - <<'P'
import collections, socket, threading, time
n, end = collections.Counter(), time.time() + %d
def flood(hold):
    held = []
    while time.time() < end:
        s = socket.socket(socket.AF_UNIX)
        s.setblocking(False)
        try:
            s.connect("%s")
            n["connected"] += 1
        except OSError as e:
            n[e.strerror] += 1
            time.sleep(0.001)
        held.append(s)
        if len(held) > hold:
            held.pop(0).close()
threads = [threading.Thread(target=flood, args=(hold,)) for hold in (0, 0, 0, 50, 50, 50)]
for t in threads: t.start()
for t in threads: t.join()
print(dict(n))
P`

func TestSiteReloadBelongsToItsSite(t *testing.T) {
	webServer(t)
	needSandbox(t)
	outsideNetwork(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", "<?php echo 'fine';")
		put(t, spec, "public/shell.php", shell)
		eventually(t, spec.Domain.String()+" answers", func() bool {
			a, err := request("http://"+spec.Domain.String()+"/", nil)
			return err == nil && a.status == 200
		})
	}
	ola, jan := reloadVisitor(t, a, "ola"), reloadVisitor(t, b, "jan")
	checkOwner(t, reloadSocket(a), siteUser(t, a).Uid, siteUser(t, a).Gid, os.ModeSocket|0o600)
	for _, command := range []string{"site reload a.test", "site delete a.test --yes", "program list a.test", "backup run", "setup", "site-reload"} {
		if out, code := jan.run("simple-panel " + command); code != 2 || !strings.Contains(out, "usage: simple-panel site reload\n") || strings.Contains(out, "DOMAIN") {
			t.Errorf("the user of b runs %s: exit %d, %q", command, code, out)
		}
	}

	connect := `python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect("` + reloadSocket(a) + `"); print("connected")' 2>&1`
	for where, run := range map[string]func(string) string{
		"SSH of b":    func(c string) string { out, _ := jan.run(c); return out },
		"PHP of b":    func(c string) string { return php(t, b, c) },
		"b by itself": func(c string) string { return asSite(t, b, c) },
		"nginx":       func(c string) string { return asUser(credential(t, "www-data"), c) },
	} {
		if out := run(connect); !strings.Contains(out, "Permission denied") {
			t.Errorf("%s: %s", where, out)
		}
		// Nor can it do what the service does, or change what that is.
		for _, c := range []string{"systemctl reload " + fpmUnit(a), "systemctl start " + reloadUnit(a) + "@x.service", "rm -f " + reloadSocket(a), "simple-panel site reload a.test"} {
			if out := run(c + " 2>&1 && echo DONE; true"); strings.Contains(out, "DONE") {
				t.Errorf("%s: %s: %s", where, c, out)
			}
		}
	}
	if out, code := ola.run("simple-panel site reload"); code != 0 || out != reloaded {
		t.Fatalf("a: exit %d %q", code, out)
	}
	// systemd would put the address that the client chooses into the environment of the service.
	drop := "/etc/systemd/system/" + reloadUnit(a) + "@.service.d"
	if err := os.MkdirAll(drop, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(drop+"/env.conf", []byte("[Service]\nExecStartPre=/usr/bin/env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	env := asSite(t, a, `python3 -c '
import socket
s = socket.socket(socket.AF_UNIX)
s.bind("\0chosen-by-the-site")
s.connect("`+reloadSocket(a)+`")
print(b"".join(iter(lambda: s.recv(4096), b"")).decode())'`)
	if !strings.Contains(env, "PATH=") || !strings.HasSuffix(strings.TrimSpace(env), "ok") || strings.Contains(env, "chosen-by-the-site") {
		t.Errorf("the environment of the service: %s", env)
	}
	if err := os.RemoveAll(drop); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	time.Sleep(2 * time.Second) // the calls of before count for the limit
	// Harmless calls at the same time all succeed.
	var calls sync.WaitGroup
	for range 12 {
		calls.Go(func() {
			if out := asSite(t, a, reloadCommand); out != reloaded {
				t.Errorf("one of twelve: %q", out)
			}
		})
	}
	calls.Wait()

	count := func() int {
		return strings.Count(string(output(t, "/usr/bin/systemctl", "list-units", "--all", "--plain", "--no-legend", reloadUnit(a)+"*")), "\n")
	}
	pids := []string{property(t, fpmUnit(a)+".service", "MainPID"), property(t, fpmUnit(b)+".service", "MainPID")}
	flooded := make(chan string)
	began := time.Now()
	go func() { out, _ := ola.run(fmt.Sprintf(reloadFlood, 10, reloadSocket(a))); flooded <- out }()
	time.Sleep(3 * time.Second)
	for i := range 4 {
		start := time.Now()
		if out := asSite(t, b, reloadCommand); out != reloaded || time.Since(start) > 2*time.Second {
			t.Errorf("reload %d of b during the flood: %q after %s", i, out, time.Since(start))
		}
		start = time.Now()
		if x, err := request("http://b.test/", nil); err != nil || x.status != 200 || time.Since(start) > 2*time.Second {
			t.Errorf("b during the flood: %d %v after %s", x.status, err, time.Since(start))
		}
		start = time.Now()
		if checkHealthy(t, b); time.Since(start) > 3*time.Second {
			t.Errorf("the panel took %s to show b", time.Since(start))
		}
		start = time.Now()
		if property(t, "nginx.service", "ActiveState"); time.Since(start) > time.Second {
			t.Errorf("systemd took %s to answer", time.Since(start))
		}
		if n := count(); n > 17 {
			t.Errorf("systemd has %d units of the socket", n)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if time.Since(began) > 10*time.Second {
		t.Error("that took longer than the flood")
	}
	if out := asSite(t, a, reloadCommand); out != reloaded && !strings.Contains(out, "too many requests") {
		t.Errorf("a during the flood: %s", out)
	}
	t.Logf("the flood: %s", <-flooded)
	start := time.Now()
	if !becomes(20*time.Second, func() bool { return asSite(t, a, reloadCommand) == reloaded }) {
		t.Error("a cannot reload its PHP after the flood")
	}
	t.Logf("a has its reload again after %s", time.Since(start))
	eventually(t, "only the socket is left", func() bool { return count() == 1 })
	if state := property(t, reloadUnit(a)+".socket", "ActiveState"); state != "active" {
		t.Errorf("the socket is %s", state)
	}
	if now := []string{property(t, fpmUnit(a)+".service", "MainPID"), property(t, fpmUnit(b)+".service", "MainPID")}; !slices.Equal(now, pids) {
		t.Errorf("PHP was restarted: %q, then %q", pids, now)
	}
	checkHealthy(t, a)
	checkHealthy(t, b)
}

func TestSiteReloadLeavesAStoppedPHPAlone(t *testing.T) {
	webServer(t)
	needBackups(t)
	spec, _ := shop(t, "shop.test", "8.4", "shop")
	service := fpmUnit(spec) + ".service"
	fails := func(when, want string) {
		t.Helper()
		before := property(t, service, "ActiveState")
		began := time.Now()
		out := asSite(t, spec, reloadCommand)
		if !strings.Contains(out, want) || !strings.Contains(out, "exit status 1") || strings.Contains(out, "reloaded.") {
			t.Errorf("%s: %q, want %q", when, out, want)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("%s: it took %s", when, took)
		}
		if after := property(t, service, "ActiveState"); after != before || after == "active" {
			t.Errorf("%s: PHP is %s, then %s", when, before, after)
		}
	}

	spec.Enabled = false
	mustApply(t, spec)
	fails("disabled", "this site is disabled or has no PHP")
	if left := string(output(t, "/usr/bin/find", "/etc/systemd/system", "/run", "-name", reloadUnit(spec)+"*")); left != "" {
		t.Errorf("a disabled site has %s", left)
	}
	spec.Enabled = true
	mustApply(t, spec)
	checkShop(t, spec, "apple one")
	if out := asSite(t, spec, reloadCommand); out != reloaded {
		t.Errorf("enabled again: %q", out)
	}

	output(t, "/usr/bin/systemctl", "stop", fpmUnit(spec)+".socket", service)
	fails("stopped by root", "PHP of this site is not running")
	mustApply(t, spec)

	// A change that goes on. It ends after a while, and then the reload comes.
	marker := "/var/lib/simple-panel/unfinished/" + spec.Domain.String()
	if err := os.WriteFile(marker, []byte("apply"), 0o600); err != nil {
		t.Fatal(err)
	}
	invocation := property(t, service, "StateChangeTimestampMonotonic")
	time.AfterFunc(3*time.Second, func() {
		if now := property(t, service, "StateChangeTimestampMonotonic"); now != invocation {
			t.Error("PHP was reloaded in the middle of a change")
		}
		os.Remove(marker)
	})
	began := time.Now()
	if out := asSite(t, spec, reloadCommand); out != reloaded || time.Since(began) < 3*time.Second {
		t.Errorf("after the change: %q after %s", out, time.Since(began))
	}

	// Somebody has PHP reloaded all the time, during restores and while the site is turned off and on.
	// The socket lets only two calls a second through, which would hardly ever meet the moment in which
	// PHP is stopped. So this runs what the service runs, as often as possible.
	unit, err := os.ReadFile("/etc/systemd/system/" + reloadUnit(spec) + "@.service")
	if err != nil {
		t.Fatal(err)
	}
	_, line, _ := strings.Cut(string(unit), "\nExecStart=")
	line, _, _ = strings.Cut(line, "\n")
	reload := strings.Fields(line)
	if len(reload) < 2 || reload[0] != "/usr/bin/systemctl" {
		t.Fatalf("the service runs %q", line)
	}
	mustRun(t, "backup", "run")
	snapshot := siteBackups(t, spec).Snapshots[0]
	stop := make(chan struct{})
	var callers sync.WaitGroup
	var asked atomic.Int64
	for range 8 {
		callers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					if exec.Command(reload[0], reload[1:]...).Run() == nil {
						asked.Add(1)
					}
				}
			}
		})
	}
	// systemd also calls PHP failed if the stop has met the program that sends the signal for a reload.
	// What counts is that the stop has succeeded and nothing is left.
	stoppedNow := func(when string) {
		t.Helper()
		if state := property(t, service, "ActiveState"); state != "inactive" && state != "failed" {
			t.Errorf("%s, and PHP is %s", when, state)
		}
		if left := phpOf(siteUser(t, spec).Uid); len(left) > 0 {
			t.Errorf("%s, and PHP still runs: %q", when, left)
		}
	}
	// The stop of a unit is what they must not cancel.
	for i := range 20 {
		if len(phpOf(siteUser(t, spec).Uid)) == 0 {
			t.Error("PHP does not run before it is stopped")
		}
		if out, err := exec.Command("/usr/bin/systemctl", "stop", fpmUnit(spec)+".socket", service).CombinedOutput(); err != nil {
			t.Errorf("stop %d: %v %s", i, err, out)
		}
		stoppedNow("stopped")
		// Which also forgets how often it was started, for which the socket has a limit.
		output(t, "/usr/bin/systemctl", "reset-failed", fpmUnit(spec)+".socket", service)
		output(t, "/usr/bin/systemctl", "start", service)
	}
	for i := range 3 {
		put(t, spec, "version", "two")
		if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: snapshot.Place, Snapshot: snapshot.ID, Files: true, Databases: true}); err != nil {
			t.Fatalf("restore %d: %v", i, err)
		}
		checkShop(t, spec, "apple one")
		spec.Enabled = false
		mustApply(t, spec)
		stoppedNow("disabled")
		spec.Enabled = true
		mustApply(t, spec)
	}
	close(stop)
	callers.Wait()
	t.Logf("%d reloads meanwhile", asked.Load())
	if asked.Load() < 100 {
		t.Error("that is too few to prove anything")
	}
	checkShop(t, spec, "apple one")

	// A restore that is held while PHP is off.
	restore := "simple-panel-restore-" + spec.User.String() + ".service"
	done := make(chan error, 1)
	go func() {
		_, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: snapshot.Place, Snapshot: snapshot.ID, Files: true, Databases: true})
		done <- err
	}()
	if !becomes(time.Minute, func() bool { return property(t, service, "ActiveState") == "inactive" }) {
		t.Fatal("the restore does not stop PHP")
	}
	output(t, "/usr/bin/systemctl", "freeze", restore)
	fails("during a restore", "PHP of this site is not running")
	output(t, "/usr/bin/systemctl", "thaw", restore)
	if err := <-done; err != nil {
		t.Errorf("the restore: %v", err)
	}
	checkShop(t, spec, "apple one")
	checkHealthy(t, spec)
	if !becomes(20*time.Second, func() bool { return asSite(t, spec, reloadCommand) == reloaded }) {
		t.Error("no reload after the restore")
	}

	uid := siteUser(t, spec).Uid
	mustDelete(t, spec)
	if left := remains(t, spec, uid); len(left) > 0 {
		t.Errorf("a deleted site leaves %q", left)
	}
}

// phpOf returns the processes of PHP-FPM that a user has.
func phpOf(uid uint32) []string {
	out, _ := exec.Command("/usr/bin/pgrep", "--uid", strconv.Itoa(int(uid)), "php-fpm").Output()
	return strings.Fields(string(out))
}

func dialReload(path string) bool {
	conn, err := net.Dial("unix", path)
	if err == nil {
		conn.Close()
	}
	return err == nil
}
