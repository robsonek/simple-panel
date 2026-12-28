//go:build vm

package vm

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

const slowS3Address = "127.0.0.1:7071"

// slowS3 is the way to the S3 server of startS3 over a long line: each request takes longer. It
// returns how many there were.
func slowS3(t *testing.T, delay time.Duration, drop *atomic.Bool) *atomic.Int64 {
	t.Helper()
	requests := new(atomic.Int64)
	to := &url.URL{Scheme: "http", Host: s3Address}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(to)
		r.Out.Host = r.In.Host // which is signed
	}}
	if drop != nil {
		proxy.ModifyResponse = func(resp *http.Response) error {
			// Keep the full Content-Length so the client sees an incomplete response.
			if resp.Request.Method == http.MethodGet && resp.StatusCode/100 == 2 &&
				strings.Contains(resp.Request.URL.Path, "/data/") && resp.ContentLength > 1 && drop.CompareAndSwap(true, false) {
				resp.Body = struct {
					io.Reader
					io.Closer
				}{io.LimitReader(resp.Body, resp.ContentLength/2), resp.Body}
			}
			return nil
		}
	}
	listener, err := net.Listen("tcp", slowS3Address)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(delay)
		proxy.ServeHTTP(w, r)
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return requests
}

// A read breaks in the middle of one pack. Either a retry succeeds, or the
// live shop must stay intact until the administrator retries the restore.
func TestRestoreAfterS3Disconnect(t *testing.T) {
	webServer(t)
	needBackups(t)
	startS3(t)
	var drop atomic.Bool
	slowS3(t, 0, &drop)
	setup := s3Setup()
	for i := range setup {
		setup[i] = strings.ReplaceAll(setup[i], s3Address, slowS3Address)
	}
	mustRun(t, setup...)
	shopA, password := shop(t, "a.test", "8.4", "shopa")
	shopB, other := shop(t, "b.test", "8.4", "shopb")
	saved := writePrivateFiles(t, shopA)
	mustRun(t, "backup", "run")
	var id string
	for _, snapshot := range siteBackups(t, shopA).Snapshots {
		if snapshot.Place == api.BackupRemote {
			id = snapshot.ID
			break
		}
	}
	if id == "" {
		t.Fatal("no remote snapshot")
	}
	changeShop(t, shopA, "shopa", password)
	changeShop(t, shopB, "shopb", other)
	live, kept := writePrivateFiles(t, shopA), writePrivateFiles(t, shopB)
	args := []string{"backup", "restore", "--site", "a.test", "--from", "remote", "--snapshot", id, "--no-safety-backup"}
	drop.Store(true)
	_, err := simplePanel(args...)
	if drop.Load() {
		t.Fatal("no remote pack transfer was interrupted")
	}
	if err != nil {
		t.Log("first restore failed, checking the live data before retrying")
		checkShop(t, shopA, "apple,pear two")
		live.check(t, shopA)
		checkShop(t, shopB, "apple,pear two")
		kept.check(t, shopB)
		checkNoLeftovers(t)
		mustRun(t, args...)
	} else {
		t.Log("restore completed despite the dropped connection")
	}
	checkShop(t, shopA, "apple one")
	privateFiles{env: saved.env}.check(t, shopA)
	checkShop(t, shopB, "apple,pear two")
	kept.check(t, shopB)
	checkNoLeftovers(t)
}

// A remote place needs a moment for every request, and a site has many small files. This must not
// add up.
func TestRestoreFromASlowS3(t *testing.T) {
	webServer(t)
	needBackups(t)
	startS3(t)
	requests := slowS3(t, 20*time.Millisecond, nil)
	setup := s3Setup()
	for i := range setup {
		setup[i] = strings.ReplaceAll(setup[i], s3Address, slowS3Address)
	}
	mustRun(t, setup...)
	spec, password := shop(t, "shop.test", "8.4", "shop")
	asSite(t, spec, `cd /var/www/shop.test && for d in $(seq 60); do mkdir -p many/$d && for f in $(seq 50); do head -c $((2000 + RANDOM / 8)) /dev/urandom >many/$d/$f; done; done`)
	sums := func() string {
		t.Helper()
		var all strings.Builder
		err := filepath.WalkDir("/var/www/shop.test", func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || strings.Contains(path, "/.sp/") {
				return err
			}
			data, err := os.ReadFile(path)
			fmt.Fprintf(&all, "%x %s\n", sha256.Sum256(data), path)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return all.String()
	}
	before := sums()
	if n := strings.Count(before, "\n"); n < 3000 {
		t.Fatalf("only %d files", n)
	}
	mustRun(t, "backup", "run")
	restore := []string{"backup", "restore", "--site", "shop.test", "--from", "remote", "--snapshot", siteBackups(t, spec).Snapshots[0].ID, "--no-safety-backup"}
	if first := siteBackups(t, spec).Snapshots[0]; first.Place != api.BackupRemote {
		t.Fatalf("the newest backup is %+v", first)
	}

	change := func() {
		t.Helper()
		changeShop(t, spec, "shop", password)
		asSite(t, spec, "rm -r /var/www/shop.test/many/1 && echo changed >/var/www/shop.test/many/2/1")
	}
	change()
	requests.Store(0)
	began := time.Now()
	out := mustRun(t, restore...)
	took := time.Since(began)
	t.Logf("the restore took %s and %d requests:\n%s", took, requests.Load(), out)
	// One request for each file would be more than 3000.
	if took > time.Minute || requests.Load() > 300 || strings.Contains(string(out), "takes longer") {
		t.Errorf("the restore took %s and %d requests", took, requests.Load())
	}
	if after := sums(); after != before {
		t.Error("the files are not those of the backup")
	}
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", password)
	checkHealthy(t, spec)
	checkNoLeftovers(t)
	if left, _ := filepath.Glob(s3Locks + "/*"); len(left) > 0 {
		t.Errorf("a lock in the remote place: %q", left)
	}

	// Killed while the copy is on the server.
	change()
	for _, at := range []string{"Fetching the backup from", "Fetching the files"} {
		cmd := exec.Command("/usr/bin/simple-panel", restore...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		pipe, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for lines := bufio.NewScanner(pipe); lines.Scan(); {
			if strings.HasPrefix(lines.Text(), at) {
				break
			}
		}
		if !becomes(20*time.Second, func() bool {
			return exists("/var/lib/simple-panel/backup/restore/" + spec.User.String() + "/copy/repository/config")()
		}) {
			t.Errorf("killed at %q: there is no copy", at)
		}
		cmd.Process.Kill()
		cmd.Wait()
		if !becomes(time.Minute, func() bool {
			left, _ := filepath.Glob("/var/lib/simple-panel/backup/restore/*")
			return len(left) == 0
		}) {
			t.Fatalf("killed at %q: the copy stays", at)
		}
		checkShop(t, spec, "apple,pear two")
		checkNoLeftovers(t)
	}

	// Damage is found before anything of the site changes. What is in the cache is not read again.
	state := withoutTimes(siteStateOf(t, spec))
	packs := strings.Fields(output(t, "/usr/bin/find", s3Root+"/backups/server1/data", "-type", "f"))
	for _, pack := range packs {
		f, err := os.OpenFile(pack, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("damaged damaged damaged damaged!"), 100); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	failed, err := simplePanel(restore...)
	t.Logf("from damaged data:\n%s", failed)
	if err == nil || !strings.Contains(failed, "The site is as it was before") || strings.Contains(failed, "takes longer") {
		t.Error("damaged data does not end the restore")
	}
	if after := withoutTimes(siteStateOf(t, spec)); after != state {
		t.Errorf("before\n%s\nafter\n%s", state, after)
	}
	checkNoLeftovers(t)
}
