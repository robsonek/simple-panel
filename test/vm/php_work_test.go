//go:build vm

package vm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Keep two PHP workers busy for a few seconds. Check that the kernel charges
// the work to their site and that a second pool keeps serving its own data.
func TestPHPWorkStaysWithOneSite(t *testing.T) {
	webServer(t)
	busy := phpSpec(t, "busy.test", "8.4")
	other := phpSpec(t, "other.test", "8.4")
	mustApply(t, busy)
	mustApply(t, other)
	put(t, other, "public/index.php", "<?php echo 'other';")
	put(t, busy, "public/index.php", "<?php echo 'busy';")
	put(t, busy, "public/work.php", `<?php
$data = str_repeat('a', 16 * 1024 * 1024);
$end = hrtime(true) + 10000000000;
touch(__DIR__.'/../worker-'.getmypid());
do {
    $data = strtoupper($data);
    $data = strtolower($data);
} while (hrtime(true) < $end && !file_exists(__DIR__.'/../finished'));
if (!file_exists(__DIR__.'/../finished')) { http_response_code(504); }
echo strlen($data);`)
	for _, site := range []string{"busy", "other"} {
		eventually(t, site+" is ready", func() bool {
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
	done := make(chan error, 2)
	// Wait for PHP-FPM to accept each request before submitting the next.
	// An idle on-demand worker may otherwise take both requests in turn.
	for i := range 2 {
		go func() {
			page, err := request("http://busy.test/work.php", nil)
			if err == nil && (page.status != 200 || page.body != "16777216") {
				err = fmt.Errorf("work returned HTTP %d: %.80q", page.status, page.body)
			}
			done <- err
		}()
		eventually(t, "a distinct PHP worker accepts the request", func() bool {
			workers, err := filepath.Glob("/var/www/busy.test/worker-*")
			return err == nil && len(workers) == i+1
		})
	}
	// The master and two workers, both with their own copy of the input.
	var tasks, allocated, used int64
	for len(done) == 0 {
		tasks = read("pids.current", "%d")
		allocated = read("memory.stat", "anon %d") - memory
		used = read("cpu.stat", "usage_usec %d") - cpu
		if tasks >= 3 && allocated >= 24<<20 && used >= 100_000 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("busy slice: %d tasks, %+d bytes of anonymous memory, %d us of CPU", tasks, allocated, used)
	if tasks < 3 || allocated < 24<<20 || used < 100_000 {
		t.Error("did not observe both workers in their site's slice")
	}
	for range 6 {
		if page := get(t, "http://other.test/"); page.status != 200 || page.body != "other" {
			t.Errorf("other site returned HTTP %d: %.80q", page.status, page.body)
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
