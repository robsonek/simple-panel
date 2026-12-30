//go:build vm

package vm

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Keep two PHP workers busy until everything is measured. Check that the kernel charges
// the work to their site and that a second pool keeps serving its own data.
//
// Nothing here depends on how fast the computer is: the test waits for what has to be there, and the
// workers go on until it tells them to end. Their own limit only matters if the test has died.
func TestPHPWorkStaysWithOneSite(t *testing.T) {
	webServer(t)
	busy := phpSpec(t, "busy.test", "8.4")
	other := phpSpec(t, "other.test", "8.4")
	mustApply(t, busy)
	mustApply(t, other)
	put(t, other, "public/index.php", "<?php echo 'other';")
	put(t, busy, "public/index.php", "<?php echo 'busy';")
	put(t, busy, "public/work.php", `<?php
set_time_limit(0);
while (ob_get_level()) ob_end_flush();
$data = str_repeat('a', 16 * 1024 * 1024);
$end = hrtime(true) + 600 * 1000000000;
$said = 0;
touch(__DIR__.'/../worker-'.getmypid());
do {
    $data = strtoupper($data);
    $data = strtolower($data);
    // nginx gives up on a page that says nothing for a minute.
    if (hrtime(true) - $said > 5 * 1000000000) { $said = hrtime(true); echo '.'; flush(); }
} while (hrtime(true) < $end && !file_exists(__DIR__.'/../finished'));
echo file_exists(__DIR__.'/../finished') ? strlen($data) : 'nobody has ended this';`)
	for _, site := range []string{"busy", "other"} {
		within(t, time.Minute, site+" is ready", func() bool {
			page, err := request("http://"+site+".test/", nil)
			return err == nil && page.status == 200 && page.body == site
		})
	}
	dir := property(t, "sp-site-"+busy.User.String()+".slice", "ControlGroup")
	if dir == "" || dir == "/" {
		t.Fatal("no site cgroup")
	}
	read := func(file, format string) int64 {
		t.Helper()
		data, err := os.ReadFile("/sys/fs/cgroup" + dir + "/" + file)
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), format, &n); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		return n
	}
	cpu := read("cpu.stat", "usage_usec %d")
	memory := read("memory.stat", "anon %d")
	unit := fpmUnit(other) + ".service"
	pid := property(t, unit, "MainPID")
	slow := *httpClient
	slow.Timeout = 11 * time.Minute // more than the limit of the page
	work := func() error {
		resp, err := slow.Get("http://busy.test/work.php")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || strings.TrimLeft(string(body), ".") != "16777216" {
			return fmt.Errorf("work returned HTTP %d: %.80q, %v", resp.StatusCode, body, err)
		}
		return nil
	}
	done := make(chan error, 2)
	// Wait for PHP-FPM to accept each request before submitting the next.
	// An idle on-demand worker may otherwise take both requests in turn.
	for i := range 2 {
		go func() {
			done <- work()
		}()
		within(t, 2*time.Minute, "a distinct PHP worker accepts the request", func() bool {
			workers, err := filepath.Glob("/var/www/busy.test/worker-*")
			return err == nil && len(workers) == i+1
		})
	}
	// The master and two workers, both with their own copy of the input.
	var tasks, allocated, used int64
	for deadline := time.Now().Add(2 * time.Minute); len(done) == 0 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		tasks = read("pids.current", "%d")
		allocated = read("memory.stat", "anon %d") - memory
		used = read("cpu.stat", "usage_usec %d") - cpu
		if tasks >= 3 && allocated >= 24<<20 && used >= 100_000 {
			break
		}
	}
	t.Logf("busy slice: %d tasks, %+d bytes of anonymous memory, %d us of CPU", tasks, allocated, used)
	if tasks < 3 || allocated < 24<<20 || used < 100_000 {
		t.Error("did not observe both workers in their site's slice")
	}
	for range 6 {
		if wrong := visits("http://other.test/", "other"); wrong != "" {
			t.Errorf("the other site: %s", wrong)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(done) != 0 {
		t.Error("did not serve the second site while both workers were busy")
	}
	put(t, busy, "finished", "")
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if pid == "0" || property(t, unit, "MainPID") != pid {
		t.Error("the other PHP pool restarted")
	}
	checkHealthy(t, other)
}

// patient waits for an answer that takes its time.
var patient = func() *http.Client { c := *httpClient; c.Timeout = 90 * time.Second; return &c }()

// visits asks for a page and says what is wrong with the answer.
func visits(address, want string) string {
	res, err := patient.Get(address)
	if err != nil {
		return err.Error()
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || !strings.HasPrefix(string(got), want) {
		return fmt.Sprintf("%d %.80q %v", res.StatusCode, got, err)
	}
	return ""
}
