//go:build vm

package vm

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Many people type "nginx -t" by habit, and the script of the package does it with each update. It goes by a configuration that the
// panel does not use, whose user then owns the directories that are built into nginx.
func TestAPlainTestOfNginxKeepsUploads(t *testing.T) {
	const (
		conf     = "/etc/simple-panel/nginx/nginx.conf"
		usual    = "/var/cache/nginx/client_temp"
		large    = 400 << 10
		enormous = 20 << 20
	)
	webServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:3080")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			n, _ := io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, n)
			return
		}
		w.Write(bytes.Repeat([]byte("x"), enormous))
	}))
	site, app := phpSpec(t, "upload.test", "8.4"), phpSpec(t, "app.test", "8.4")
	app.Kind, app.PHP = api.KindProxy, nil
	to := parse(t, ident.ParseProxyTarget, "http://127.0.0.1:3080")
	app.Proxy = &to
	mustApply(t, site)
	mustApply(t, app)
	put(t, site, "public/index.php", fmt.Sprintf(`<?php
if ($_SERVER['REQUEST_METHOD'] === 'POST') { echo strlen(file_get_contents('php://input')); exit; }
for ($i = 0; $i < %d; $i++) { echo str_repeat('x', 1024); }`, enormous>>10))

	// upload returns the answer to a large body.
	upload := func(target string) string {
		a, err := request(target, bytes.NewReader(make([]byte, large)))
		return fmt.Sprintf("%d %.40q %v", a.status, a.body, err)
	}
	// download reads slowly, so that nginx has to store the rest, and makes sure that it does so in a file of this directory.
	download := func(target, directory string) (int, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Accept-Encoding", "identity") // compressed, it would fit into the memory
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		time.Sleep(time.Second)
		open, _ := filepath.Glob("/proc/[0-9]*/fd/*")
		if !slices.ContainsFunc(open, func(fd string) bool {
			file, err := os.Readlink(fd)
			return err == nil && strings.HasPrefix(file, "/var/cache/nginx/"+directory+"/")
		}) {
			t.Errorf("nginx has stored nothing of %s in %s, so this shows nothing", target, directory)
		}
		body, err := io.ReadAll(resp.Body)
		return len(body), err
	}
	targets := []string{"http://upload.test/", "http://app.test/"}
	own, builtIn := []string{"simple-panel-fastcgi", "simple-panel-proxy"}, []string{"fastcgi_temp", "proxy_temp"}
	right := fmt.Sprintf("200 %q <nil>", strconv.Itoa(large))
	check := func(when string, directories []string) {
		t.Helper()
		for i, target := range targets {
			if got := upload(target); got != right {
				t.Errorf("%s, an upload to %s: %s", when, target, got)
			}
			if n, err := download(target, directories[i]); n != enormous || err != nil {
				t.Errorf("%s, %d bytes from %s: %v", when, n, target, err)
			}
		}
	}
	plain := func(option string) {
		t.Helper()
		if out, err := exec.Command("/usr/sbin/nginx", option).CombinedOutput(); err != nil {
			t.Fatalf("nginx %s: %v\n%.2000s", option, err, out)
		}
		other, err := user.Lookup("nginx")
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(usual); err != nil || strconv.Itoa(int(info.Sys().(*syscall.Stat_t).Uid)) != other.Uid {
			t.Fatalf("nginx %s has not taken %s, so this shows nothing: %v", option, usual, err)
		}
	}
	eventually(t, "both sites answer", func() bool { return upload(targets[0]) == right && upload(targets[1]) == right })
	check("at first", own)
	for _, option := range []string{"-t", "-T"} {
		plain(option)
		check("after nginx "+option, own)
	}

	// Version 0.8.0 had the directories that are built in.
	data, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	old := regexp.MustCompile(`(?m)^    \w+_temp_path .*\n`).ReplaceAllString(string(data), "")
	if strings.Count(string(data), "\n")-strings.Count(old, "\n") != 5 {
		t.Fatalf("the directories in %s:\n%s", conf, data)
	}
	write(t, conf, old)
	output(t, "/usr/bin/systemctl", "reload", "nginx.service")
	time.Sleep(2 * time.Second) // systemd does not wait until the new processes have taken over
	check("with the configuration of 0.8.0", builtIn)
	plain("-t")
	if got := upload(targets[0]); !strings.HasPrefix(got, "500 ") {
		t.Errorf("with the configuration of 0.8.0, an upload after nginx -t: %s", got)
	}
	output(t, "/usr/bin/systemctl", "reload", "nginx.service")
	eventually(t, "a reload helps", func() bool { return upload(targets[0]) == right })

	// Somebody uploads while the update brings the new ones.
	conn, err := net.Dial("tcp", "127.0.0.1:80")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	half := make([]byte, large/2)
	fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: upload.test\r\nConnection: close\r\nContent-Length: %d\r\n\r\n", large)
	if _, err := conn.Write(half); err != nil {
		t.Fatal(err)
	}
	started := property(t, "nginx.service", "ActiveEnterTimestampMonotonic")
	// Without a setup, the agent does not do that by itself. See checkFilesAreRenewed for that part.
	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err != nil {
		t.Fatal(err)
	}
	if now, err := os.ReadFile(conf); err != nil || string(now) != string(data) {
		t.Errorf("the update has not written %s: %v", conf, err)
	}
	eventually(t, "nginx uses its own directories", func() bool {
		plain("-t")
		return upload(targets[0]) == right
	})
	if _, err := conn.Write(half); err != nil {
		t.Errorf("the upload during the update: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	if answer, err := io.ReadAll(conn); err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 200 ") || !strings.Contains(string(answer), strconv.Itoa(large)) {
		t.Errorf("the upload during the update: %v\n%s", err, answer)
	}
	if property(t, "nginx.service", "ActiveEnterTimestampMonotonic") != started {
		t.Error("nginx was restarted")
	}
	check("after the update", own)
}
