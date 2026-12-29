//go:build vm

package vm

import (
	_ "embed"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

func tailLog(t *testing.T, q api.LogQuery) api.LogTail {
	t.Helper()
	tail, err := call[api.LogTail](t, api.OpLogsTail, q)
	if err != nil {
		t.Fatalf("logs.tail %+v: %v", q, err)
	}
	return tail
}

func logText(t *testing.T, q api.LogQuery) string {
	t.Helper()
	tail := tailLog(t, q)
	if len(tail.Parts) != 1 {
		t.Fatalf("logs.tail %+v: %+v", q, tail)
	}
	return string(tail.Parts[0].Text)
}

// rotate runs logrotate as its service does, but whether it is time or not.
func rotate(t *testing.T) {
	t.Helper()
	var out []byte
	var err error
	// The hourly run of the server holds the lock of the same state for a moment, and logrotate does not wait.
	becomes(time.Minute, func() bool {
		out, err = exec.Command("/usr/sbin/logrotate", "--force", "/etc/logrotate.d/simple-panel").CombinedOutput()
		return !strings.Contains(string(out), "is already locked")
	})
	if err != nil || len(out) > 0 {
		t.Errorf("logrotate: %v\n%s", err, out)
	}
}

// everything returns the text of all files of a log, also the compressed ones.
func everything(t *testing.T, path string) string {
	t.Helper()
	files, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	return output(t, "/usr/bin/zcat", append([]string{"--force"}, files...)...)
}

// Rotation changes the files that nginx and PHP write to. Check the directory
// that controls access as well as the contents across the compression boundary.
func TestPrivateLogsAfterRotation(t *testing.T) {
	webServer(t)
	sites := []api.SiteSpec{phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")}
	for _, site := range sites {
		mustApply(t, site)
		put(t, site, "public/index.php", "<?php error_log($_GET['marker']); echo 'ready';")
	}
	dir := func(i int) string { return "/var/log/simple-panel/sites/" + sites[i].Domain.String() + "/" }
	marker := func(i, round int) string { return fmt.Sprintf("customer-%d-round-%d", i, round) }
	for round := range 3 {
		if round > 0 {
			rotate(t)
		}
		for i, site := range sites {
			cred := siteUser(t, site)
			checkOwner(t, dir(i), 0, cred.Gid, fs.ModeDir|0o750)
			token := marker(i, round)
			// Old workers may still have the previous file open during a reload.
			eventually(t, "both active logs contain "+token, func() bool {
				page, err := request("http://"+site.Domain.String()+"/?marker="+token, nil)
				return err == nil && page.status == 200 && page.body == "ready" &&
					inFile(dir(i)+"access.log", token)() && inFile(dir(i)+"php.log", token)()
			})
		}
	}

	for i, site := range sites {
		cred := siteUser(t, site)
		for round, suffix := range []string{".2", ".1", ""} {
			access, php := dir(i)+"access.log"+suffix, dir(i)+"php.log"+suffix
			if round == 0 {
				access += ".gz"
			}
			checkOwner(t, access, 0, 0, 0o644)
			checkOwner(t, php, cred.Uid, cred.Gid, 0o640)
			for _, path := range []string{access, php} {
				text := output(t, "/usr/bin/zcat", "--force", path)
				if !strings.Contains(text, marker(i, round)) || strings.Contains(text, fmt.Sprintf("customer-%d-", 1-i)) {
					t.Errorf("unexpected customer records in %s", path)
				}
			}
		}
	}
}

func TestSiteLogs(t *testing.T) {
	webServer(t)
	needCron(t)
	a, b := phpSpec(t, "a.test", "8.3"), phpSpec(t, "b.test", "8.4")
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", "<?php error_log('php-line-' . $_GET['n'] . '-'); echo 'fine';")
		put(t, spec, "public/shell.php", shell)
	}
	eventually(t, "the sites answer", func() bool {
		x, errA := request("http://a.test/?n=0", nil)
		y, errB := request("http://b.test/?n=0", nil)
		return errA == nil && errB == nil && x.body == "fine" && y.body == "fine"
	})
	units := []string{"nginx.service", fpmUnit(a) + ".service", fpmUnit(b) + ".service"}
	main := map[string]string{}
	for _, unit := range units {
		main[unit] = property(t, unit, "MainPID") + " " + property(t, unit, "NRestarts")
	}
	uid := siteUser(t, a).Uid
	dir := "/var/log/simple-panel/sites/a.test/"

	// Requests all the time, over several rotations.
	stop := make(chan struct{})
	var visitors sync.WaitGroup
	var mu sync.Mutex
	var answered []int
	for visitor := range 3 {
		visitors.Go(func() {
			for n := 1; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				id := visitor*1_000_000 + n
				x, err := request(fmt.Sprintf("http://a.test/?n=%d", id), nil)
				if err != nil || x.status != 200 {
					t.Errorf("request %d: %d %v", id, x.status, err)
					return
				}
				mu.Lock()
				answered = append(answered, id)
				mu.Unlock()
			}
		})
	}
	reads := 0
	for range 4 {
		time.Sleep(time.Second)
		done := make(chan struct{})
		go func() { defer close(done); rotate(t) }()
		for reading := true; reading; reads++ {
			select {
			case <-done:
				reading = false
			default:
			}
			// Never an error, and never nothing: the lines before are in the other file.
			if text := logText(t, api.LogQuery{Site: a.Domain, Kind: api.LogAccess, Lines: 5}); strings.Count(text, "GET /?n=") != 5 {
				t.Errorf("during a rotation: %q", text)
			}
		}
	}
	time.Sleep(time.Second)
	close(stop)
	visitors.Wait()
	t.Logf("%d requests, %d reads", len(answered), reads)
	time.Sleep(500 * time.Millisecond) // nginx writes about a request after its answer
	access, php, errorLog := everything(t, dir+"access.log"), everything(t, dir+"php.log"), everything(t, dir+"error.log")
	lost := 0
	for _, id := range answered {
		if n := strings.Count(access, fmt.Sprintf("GET /?n=%d ", id)); n != 1 {
			lost++
			t.Errorf("request %d is %d times in the log of nginx", id, n)
		}
		// In the moment without the file, PHP hands its message to nginx.
		line := fmt.Sprintf("php-line-%d-", id)
		if n := strings.Count(php, line) + strings.Count(errorLog, line); n != 1 {
			lost++
			t.Errorf("message %d is %d times in the logs of PHP", id, n)
		}
		if lost > 10 {
			t.Fatal("and so on")
		}
	}
	for _, unit := range units {
		if now := property(t, unit, "MainPID") + " " + property(t, unit, "NRestarts"); now != main[unit] {
			t.Errorf("%s was restarted: %s, before %s", unit, now, main[unit])
		}
	}
	for path, want := range map[string]struct {
		uid, gid uint32
		mode     fs.FileMode
	}{
		"access.log": {0, 0, 0o644}, "access.log.1": {0, 0, 0o644}, "error.log": {0, 0, 0o644}, "php.log": {uid, uid, 0o640}, "php.log.1": {uid, uid, 0o640},
		"access.log.2.gz": {0, 0, 0o644}, "php.log.2": {uid, uid, 0o640},
	} {
		checkOwner(t, dir+path, want.uid, want.gid, want.mode)
	}
	// PHP-FPM itself goes on in the new file.
	if text := logText(t, api.LogQuery{Site: b.Domain, Kind: api.LogPHP, Contains: "re-opened", Lines: 5}); text == "" {
		t.Error("PHP-FPM did not open its log again")
	}
	for _, spec := range []api.SiteSpec{a, b} {
		checkHealthy(t, spec)
	}

	checkRotationWithDeadPHP(t, b)
	checkHostileLogs(t, a, uid)
	checkLogSizes(t)
}

// checkRotationWithDeadPHP rotates while PHP of one site has crashed and that of
// another was stopped. Neither may keep the others from opening their new logs, or
// make logrotate fail.
func checkRotationWithDeadPHP(t *testing.T, b api.SiteSpec) {
	t.Helper()
	crashed, stopped := phpSpec(t, "crashed.test", "8.4"), phpSpec(t, "stopped.test", "8.4")
	mustApply(t, crashed)
	mustApply(t, stopped)
	unit := fpmUnit(crashed) + ".service"
	dropIn := "/etc/systemd/system/" + unit + ".d/sp-test.conf"
	if err := os.MkdirAll(filepath.Dir(dropIn), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropIn, []byte("[Service]\nRestart=no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "kill", "--signal=KILL", unit)
	eventually(t, "PHP has crashed", func() bool { return property(t, unit, "ActiveState") == "failed" })
	output(t, "/usr/bin/systemctl", "stop", fpmUnit(stopped)+".service")

	reopened := func() int {
		return strings.Count(logText(t, api.LogQuery{Site: b.Domain, Kind: api.LogPHP, Contains: "re-opened", Lines: 100}), "\n")
	}
	rotate(t)
	if reopened() == 0 {
		t.Error("PHP of another site did not open its log again")
	}
	path := "/var/log/simple-panel/sites/" + crashed.Domain.String() + "/php.log"
	output(t, "/usr/bin/systemctl", "start", "logrotate.service") // from now on it knows the logs
	if err := os.Truncate(path, 101<<20); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/systemctl", "start", "logrotate.service").CombinedOutput(); err != nil || property(t, "logrotate.service", "Result") != "success" {
		t.Errorf("logrotate.service: %v %s\n%s", err, out, journalOf(t, "logrotate.service"))
	}
	if info, err := os.Stat(path); err != nil || info.Size() > 1<<20 {
		t.Errorf("the log of the crashed one was not rotated: %v", err)
	}
	if err := os.RemoveAll(filepath.Dir(dropIn)); err != nil {
		t.Fatal(err)
	}
	mustDelete(t, crashed)
	mustDelete(t, stopped)
}

// checkHostileLogs has a site that does to its logs whatever it can.
func checkHostileLogs(t *testing.T, a api.SiteSpec, uid uint32) {
	t.Helper()
	dir := "/var/log/simple-panel/sites/a.test/"
	q := api.LogQuery{Site: a.Domain, Kind: api.LogPHP, Lines: 10}
	php(t, a, `printf 'x\033[2J\0\377\342\200\256 <script>\n' >>`+dir+"php.log")
	if text := logText(t, q); !strings.HasSuffix(text, "x\x1b[2J\x00\xff\u202e <script>\n") {
		t.Errorf("raw bytes: %q", text)
	}
	out := php(t, a, "cd "+dir+"; ln php.log /var/www/a.test/link; chmod 0 php.log; rm php.log; mv php.log x; touch y; ln -s /etc/shadow z; ls -A")
	if strings.Contains(out, "\ny\n") || strings.Contains(out, "\nz") || !strings.Contains(out, "php.log\n") {
		t.Errorf("a site can change the directory of its logs:\n%s", out)
	}
	if text := logText(t, q); !strings.Contains(text, "<script>") {
		t.Errorf("a log that its owner may not read: %q", text)
	}
	rotate(t)
	checkOwner(t, dir+"php.log", uid, uid, 0o640)
	if old := string(readOptional(dir + "php.log.1")); !strings.Contains(old, "<script>") {
		t.Error("a log with a second link was not rotated")
	}
	if x := get(t, "http://a.test/?n=77"); x.body != "fine" || !strings.Contains(logText(t, q), "php-line-77-") {
		t.Errorf("after the rotation: %d %s", x.status, logText(t, q))
	}

	// A single line of 400 MB, and then something to find before it.
	php(t, a, "echo needle >"+dir+"php.log; head -c 400000000 /dev/zero | tr '\\0' z >>"+dir+"php.log")
	q.Contains = "needle"
	began := time.Now()
	tail := tailLog(t, q)
	if took := time.Since(began); took > 2*time.Second || !tail.Partial {
		t.Errorf("400 MB: %v, partial %v", took, tail.Partial)
	}
	php(t, a, ": >"+dir+"php.log")

	// The output of cron jobs is in a directory of the site.
	applyCron(t, a, cronJobSpec(t, 1, never, "echo from the job"), cronJobSpec(t, 2, never, "echo second"))
	runNow(t, a, 1)
	runNow(t, a, 2)
	tail = tailLog(t, api.LogQuery{Site: a.Domain, Kind: api.LogCron, Lines: 5})
	if len(tail.Parts) != 2 || string(tail.Parts[0].Text) != "from the job\n" || tail.Parts[1].Job != 2 || !tail.AllRead {
		t.Errorf("cron: %+v", tail)
	}
	php(t, a, "cd /var/www/a.test/.sp/cron && rm 1.log 2.log && ln -s /etc/shadow 1.log && mkfifo 2.log")
	if tail = tailLog(t, api.LogQuery{Site: a.Domain, Kind: api.LogCron, Lines: 5}); len(tail.Parts) != 0 || tail.AllRead {
		t.Errorf("links and pipes of a site: %+v", tail)
	}
	php(t, a, "cd /var/www/a.test/.sp/cron && rm 1.log 2.log")
	if tail = tailLog(t, api.LogQuery{Site: a.Domain, Kind: api.LogCron, Lines: 5}); len(tail.Parts) != 0 || !tail.AllRead {
		t.Errorf("without any output: %+v", tail)
	}
	for _, q := range []api.LogQuery{{Site: a.Domain, Kind: "../b.test/access", Lines: 1}, {Site: a.Domain, Kind: api.LogPHP, Lines: 2001}} {
		if _, err := call[api.LogTail](t, api.OpLogsTail, q); err == nil {
			t.Errorf("%+v was accepted", q)
		}
	}
}

// checkLogSizes lets the timer of the system find a log that has grown.
func checkLogSizes(t *testing.T) {
	t.Helper()
	path := "/var/log/simple-panel/sites/b.test/php.log"
	output(t, "/usr/bin/systemctl", "start", "logrotate.service") // from now on it knows the logs
	small := readOptional(path + ".1")
	if err := os.Truncate(path, 101<<20); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "start", "logrotate.service")
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil || st.Size > 1<<20 {
		t.Errorf("a log of 101 MB was not rotated: %d bytes, %v", st.Size, err)
	}
	if string(small) == string(readOptional(path+".1")) {
		t.Error("the file before is the same")
	}
	if result := property(t, "logrotate.service", "Result"); result != "success" {
		t.Errorf("logrotate.service: %s", result)
	}
	timers := output(t, "/usr/bin/systemctl", "show", "--property=TimersCalendar", "logrotate.timer")
	if !strings.Contains(timers, "OnCalendar=*-*-* *:00:00") || property(t, "logrotate.timer", "ActiveState") != "active" {
		t.Errorf("the timer: %s", timers)
	}
	next, err := strconv.ParseInt(strings.TrimSuffix(property(t, "logrotate.timer", "NextElapseUSecRealtime"), " "), 10, 64)
	if err == nil && time.Until(time.UnixMicro(next)) > 70*time.Minute {
		t.Errorf("the next rotation is at %v", time.UnixMicro(next))
	}
	// Over the address of the site nobody gets at the logs.
	if x := get(t, "http://b.test/"+url.PathEscape("../../log/simple-panel/sites/b.test/access.log")); x.status == 200 && strings.Contains(x.body, "GET") {
		t.Error("nginx serves the logs")
	}
}

// rotationOf02 is the configuration of version 0.2, see TestNoSiteHoldsUpTheRotation.
//
//go:embed logrotate-0.2.conf
var rotationOf02 string

const rotationConf = "/etc/logrotate.d/simple-panel"

// rotateWith runs logrotate with this configuration, and ends it after limit.
func rotateWith(t *testing.T, conf string, limit time.Duration) (lasted time.Duration, said string, ended bool) {
	t.Helper()
	write(t, "/run/sp-test-rotation.conf", conf)
	began := time.Now()
	out, err := exec.Command("/usr/bin/timeout", "--signal=KILL", fmt.Sprint(limit.Seconds()), "/usr/sbin/logrotate", "--force", "--state=/run/sp-test-rotation.state", "/run/sp-test-rotation.conf").CombinedOutput()
	lasted = time.Since(began)
	if err != nil && lasted < limit {
		t.Errorf("logrotate: %v, %s", err, out)
	}
	return lasted.Round(10 * time.Millisecond), string(out), err == nil
}

// lineIn writes a line into the logs of a site, which has to be in the file before after a rotation.
func lineIn(t *testing.T, spec api.SiteSpec, line string) (moved func() bool) {
	t.Helper()
	dir := "/var/log/simple-panel/sites/" + spec.Domain.String() + "/"
	asSite(t, spec, "echo "+line+" >>"+dir+"php.log")
	// Right after a rotation or a change of a site, a worker from before can still take the request. It writes to
	// the previous file, or closes the connection.
	eventually(t, "nginx has written about the request", func() bool {
		_, err := request("http://"+spec.Domain.String()+"/?"+line, nil)
		return err == nil && becomes(500*time.Millisecond, inFile(dir+"access.log", line))
	})
	return func() bool { return inFile(dir+"php.log.1", line)() && inFile(dir+"access.log.1", line)() }
}

// A site can write into its log of PHP, and through nginx into another one. Whatever it does with that, the
// logs of all others are rotated.
func TestNoSiteHoldsUpTheRotation(t *testing.T) {
	webServer(t)
	// The logs are rotated in the order of their names.
	evil, other := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	for _, spec := range []api.SiteSpec{evil, other} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", "<?php echo 'fine';")
		put(t, spec, "public/shell.php", shell)
	}
	dir := "/var/log/simple-panel/sites/a.test/"
	present := string(readOptional(rotationConf))

	// A file with holes. The first rotation of 0.2 only renames it, and the second one compresses it.
	huge := "cd " + dir + " && for f in php.log*; do truncate -s 10T $f; done; echo mine >>php.log"
	asSite(t, evil, huge)
	rotateWith(t, rotationOf02, 20*time.Second)
	asSite(t, evil, "echo more >>"+dir+"php.log")
	moved := lineIn(t, other, "before")
	if lasted, _, ended := rotateWith(t, rotationOf02, 20*time.Second); ended || moved() {
		t.Errorf("the configuration of 0.2 is through with a file of 10 TB after %s, so this proves nothing", lasted)
	}
	if err := os.Remove(dir + "php.log.1.gz"); err != nil {
		t.Error(err) // half of it
	}
	if out, err := exec.Command("/usr/bin/find", "/var/log/simple-panel/sites/b.test", "-name", "php.log.*", "-delete").CombinedOutput(); err != nil {
		t.Fatalf("%v, %s", err, out)
	}

	// Everything that it can do to them, at once. One program keeps leases on them, with which the kernel makes
	// others wait for 45 seconds before they can open a file, and makes them longer all the time.
	put(t, evil, "hold.py", `import fcntl, glob, os, signal, time
signal.signal(signal.SIGIO, signal.SIG_IGN)
held = {}
while True:
    for path in glob.glob("`+dir+`php.log*"):
        try:
            inode = os.stat(path).st_ino
            if inode not in held:
                held[inode] = open(path, "ab", buffering=0)
                fcntl.fcntl(held[inode], fcntl.F_SETLEASE, fcntl.F_WRLCK)
            held[inode].write(b"x" * 100000)
        except OSError: pass
    time.sleep(0.01)
`)
	cred := siteUser(t, evil)
	cmd := exec.Command("/usr/bin/python3", "/var/www/a.test/hold.py")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	eventually(t, "a lease is held", func() bool { return strings.Contains(string(readOptional("/proc/locks")), "LEASE") })
	tricks := "cd " + dir + "; for f in php.log*; do truncate -s 10T $f; ln $f /var/www/a.test/link-$RANDOM; setfacl -m o::r $f; chmod 0 $f; done; " +
		"rm -f php.log php.log.1; mv php.log.1 x; mkfifo php.log.3; mkdir php.log.4; ln -s /etc/shadow php.log.5; for i in $(seq 2000); do : >php.log.$i; done; " +
		"chmod 777 .; echo x >>access.log; rm -f access.log error.log; : >error.log; truncate -s 10T error.log; ln access.log /var/www/a.test/access; true"
	files := func() string { return output(t, "/usr/bin/find", dir, "-printf", "%f %y %u\n") }
	before := files()
	asSite(t, evil, tricks)
	php(t, evil, tricks)
	if after := files(); after != before {
		t.Errorf("the site can change the directory of its logs:\n%s\nand before\n%s", after, before)
	}
	if info, err := os.Stat(dir + "error.log"); err != nil || info.Size() > 1<<20 {
		t.Errorf("the log of nginx: %v, %v", info, err)
	}
	for i := range 3 {
		moved := lineIn(t, other, fmt.Sprint("round", i))
		if lasted, said, ended := rotateWith(t, present, time.Minute); !ended || lasted > 10*time.Second || !moved() {
			t.Errorf("round %d: the rotation has ended: %v, after %s, and that of another site is done: %v\n%s", i, ended, lasted, moved(), said)
		}
		asSite(t, evil, "cd "+dir+"; for f in php.log*; do chmod 600 $f; truncate -s 10T $f; done")
	}
	cmd.Process.Kill()
	checkErrorLogThatGrows(t, evil, other, present)
	mustApply(t, evil)
	checkHealthy(t, evil)
	checkHealthy(t, other)
	if x := get(t, "http://a.test/"); x.body != "fine" {
		t.Errorf("%d %q", x.status, x.body)
	}
}

// checkErrorLogThatGrows has the site write into the log of nginx while that is compressed, for which the
// request has to go on in a worker from before the last two rotations.
func checkErrorLogThatGrows(t *testing.T, evil, other api.SiteSpec, present string) {
	t.Helper()
	const limit = "timeout 30 cat"
	if !strings.Contains(present, limit) {
		t.Fatalf("the configuration has no %q", limit)
	}
	// In half a minute it would write more than this VM has room for.
	short := strings.Replace(present, limit, "timeout 3 cat", 1)
	put(t, evil, "public/flood.php", `<?php ini_set('error_log', ''); set_time_limit(0); ignore_user_abort(true);
$m = str_repeat('nonsense', 200); for ($end = microtime(true) + 14; microtime(true) < $end;) error_log($m);`)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := httpClient.Get("http://a.test/flood.php"); err == nil {
			res.Body.Close()
		}
	}()
	time.Sleep(time.Second)
	rotateWith(t, short, time.Minute)
	time.Sleep(500 * time.Millisecond)
	moved := lineIn(t, other, "while-it-grows")
	write(t, "/var/log/simple-panel/sites/a.test/error.log", "something\n")
	lasted, said, ended := rotateWith(t, short, time.Minute)
	select {
	case <-done:
		t.Error("the request has ended too early, so this proves nothing")
	default:
	}
	if !ended || lasted > 9*time.Second || !moved() {
		t.Errorf("the rotation has ended: %v, after %s, and that of another site is done: %v\n%s", ended, lasted, moved(), said)
	}
	t.Logf("a rotation while the log of nginx grows: %s", lasted)
	if size := int64(len(readOptional("/var/log/simple-panel/sites/a.test/error.log.2.gz"))); size == 0 {
		t.Error("nothing of it was kept")
	}
	output(t, "/usr/bin/gzip", "--test", "/var/log/simple-panel/sites/a.test/error.log.2.gz")
	<-done
}

// Each day of the log of PHP is there for two weeks, in the order of the days, and so are those that version
// 0.2 has compressed.
func TestOldLogsOfPHP(t *testing.T) {
	webServer(t)
	needSandbox(t)
	outsideNetwork(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", "<?php error_log('day-' . $_GET['day'] . '-'); echo 'fine';")
	eventually(t, "the site answers", func() bool { x, err := request("http://a.test/?day=none", nil); return err == nil && x.body == "fine" })
	unit := fpmUnit(spec) + ".service"
	pid := property(t, unit, "MainPID")
	dir := "/var/log/simple-panel/sites/a.test/"
	conf := string(readOptional(rotationConf))
	day := 0
	next := func(conf string) {
		t.Helper()
		day++
		get(t, fmt.Sprintf("http://a.test/?day=%d", day))
		eventually(t, "PHP has written", inFile(dir+"php.log", fmt.Sprintf("day-%d-", day)))
		if _, said, ended := rotateWith(t, conf, time.Minute); !ended || said != "" {
			t.Errorf("day %d: %v, %s", day, ended, said)
		}
		// Otherwise the next day would come before nginx has begun with its new file.
		eventually(t, "nginx writes to the new file", func() bool {
			_, err := request("http://a.test/nothing.txt", nil)
			return err == nil && becomes(200*time.Millisecond, inFile(dir+"access.log", "nothing.txt"))
		})
	}
	days := func() string {
		var all []string
		for _, m := range regexp.MustCompile(`day-(\d+)-`).FindAllStringSubmatch(everything(t, dir+"php.log"), -1) {
			all = append(all, m[1])
		}
		return strings.Join(all, " ")
	}
	for range 4 {
		next(rotationOf02)
	}
	if !exists(dir + "php.log.4.gz")() {
		t.Fatal("0.2 has not compressed anything")
	}
	next(conf)
	if got := days(); !sameDays(got, 1, 5) {
		t.Errorf("after the change to this configuration there are the days %s", got)
	}
	// Their time is over after two weeks, as before.
	old := time.Now().Add(-16 * 24 * time.Hour)
	for _, name := range []string{"php.log.3.gz", "php.log.4.gz"} {
		if err := os.Chtimes(dir+name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// Also if no PHP writes anything, and so none of its logs is rotated.
	if err := os.Truncate(dir+"php.log", 0); err != nil {
		t.Fatal(err)
	}
	if _, said, ended := rotateWith(t, conf, time.Minute); !ended || said != "" {
		t.Errorf("%v, %s", ended, said)
	}
	if got := days(); !sameDays(got, 3, 5) || exists(dir+"php.log.3.gz")() || exists(dir+"php.log.4.gz")() {
		t.Errorf("without a rotation of the logs of PHP there are the days %s", got)
	}
	next(conf)
	if got := days(); !sameDays(got, 3, 6) || !exists(dir+"php.log.2.gz")() {
		t.Errorf("there are the days %s", got)
	}
	for range 14 {
		next(conf)
	}
	if err := os.Remove(dir + "php.log.2.gz"); err != nil {
		t.Fatal(err)
	}
	if got := days(); !sameDays(got, 7, 20) {
		t.Errorf("after two weeks there are the days %s", got)
	}
	key, public := newKey(t, "ola")
	applyKeys(t, spec, public)
	ola := visitorOf{t, clientIP(2), spec, key}
	for n := 1; n <= 14; n++ {
		if out, code := ola.run(fmt.Sprintf("cat %sphp.log.%d", dir, n)); code != 0 || !strings.Contains(out, fmt.Sprintf("day-%d-", 21-n)) {
			t.Errorf("php.log.%d over SSH: exit %d, %q", n, code, out)
		}
	}
	if out, code := ola.run("zcat " + dir + "access.log.3.gz"); code != 0 || !strings.Contains(out, "GET /") {
		t.Errorf("access.log.3.gz over SSH: exit %d, %q", code, out)
	}
	// A worker from before the rotation can have written a line into the file before.
	for n, access := 10, everything(t, dir+"access.log"); n <= 20; n++ {
		if strings.Count(access, fmt.Sprintf("GET /?day=%d ", n)) != 1 {
			t.Errorf("the request of day %d is not once in the logs of nginx", n)
		}
	}
	if text := logText(t, api.LogQuery{Site: spec.Domain, Kind: api.LogPHP, Lines: 20}); !strings.Contains(text, "day-20-") {
		t.Errorf("the tab Logs shows %q", text)
	}
	left, err := filepath.Glob(dir + "php.log*")
	if err != nil || len(left) != 15 {
		t.Errorf("%q, %v", left, err)
	}

	// The timer of the system finds what has grown.
	output(t, "/usr/bin/systemctl", "start", "logrotate.service") // from now on it knows the logs
	for size, rotated := range map[int64]bool{24 << 20: false, 26 << 20: true} {
		asSite(t, spec, fmt.Sprintf("truncate -s %d %sphp.log", size, dir))
		output(t, "/usr/bin/systemctl", "start", "logrotate.service")
		if info, err := os.Stat(dir + "php.log"); err != nil || (info.Size() < size) != rotated {
			t.Errorf("%d bytes: %v, %v", size, info.Size(), err)
		}
	}
	if now := property(t, unit, "MainPID"); now != pid {
		t.Error("PHP was restarted")
	}
	checkHealthy(t, spec)
}

// sameDays reports whether a list has each day from first to last once.
func sameDays(got string, first, last int) bool {
	seen := map[int]int{}
	for _, word := range strings.Fields(got) {
		n, err := strconv.Atoi(word)
		if err != nil {
			return false
		}
		seen[n]++
	}
	for day := first; day <= last; day++ {
		if seen[day] != 1 {
			return false
		}
	}
	return len(seen) == last-first+1
}
