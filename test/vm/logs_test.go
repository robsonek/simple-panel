//go:build vm

package vm

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
	out, err := exec.Command("/usr/sbin/logrotate", "--force", "/etc/logrotate.d/simple-panel").CombinedOutput()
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
		"access.log.2.gz": {0, 0, 0o644}, "php.log.2.gz": {uid, uid, 0o640},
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
	checkLogSizes(t, b)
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
	if len(tail.Parts) != 2 || string(tail.Parts[0].Text) != "from the job\n" || tail.Parts[1].Job != 2 {
		t.Errorf("cron: %+v", tail)
	}
	php(t, a, "cd /var/www/a.test/.sp/cron && rm 1.log 2.log && ln -s /etc/shadow 1.log && mkfifo 2.log")
	if tail = tailLog(t, api.LogQuery{Site: a.Domain, Kind: api.LogCron, Lines: 5}); len(tail.Parts) != 0 {
		t.Errorf("links and pipes of a site: %+v", tail)
	}
	for _, q := range []api.LogQuery{{Site: a.Domain, Kind: "../b.test/access", Lines: 1}, {Site: a.Domain, Kind: api.LogPHP, Lines: 2001}} {
		if _, err := call[api.LogTail](t, api.OpLogsTail, q); err == nil {
			t.Errorf("%+v was accepted", q)
		}
	}
}

// checkLogSizes lets the timer of the system find a log that has grown.
func checkLogSizes(t *testing.T, b api.SiteSpec) {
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
