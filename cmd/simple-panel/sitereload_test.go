package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// reloadServer is what systemd does at the socket of a site: each connection gets the next of the
// answers, and the last one stays.
func reloadServer(t *testing.T, answers ...string) (e reloadClient, asked *atomic.Int32) {
	t.Helper()
	// Shorter than t.TempDir(), which can be too long for a socket.
	dir, err := os.MkdirTemp("", "sp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	e = reloadClient{socket: filepath.Join(dir, "s"), limit: 2 * time.Second, pause: 10 * time.Millisecond}
	listener, err := net.Listen("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	asked = new(atomic.Int32)
	done := make(chan struct{})
	t.Cleanup(func() {
		listener.Close()
		<-done
	})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			n := int(asked.Add(1))
			answer := answers[min(n, len(answers))-1]
			if answer == "nothing" {
				defer conn.Close() // it stays open until the test ends
				continue
			}
			_, _ = io.WriteString(conn, answer)
			conn.Close()
		}
	}()
	return e, asked
}

func TestSiteReloadOutcomes(t *testing.T) {
	const tested = "[25-Dec-2026 16:02:42] NOTICE: configuration file /etc/x.conf test is successful\n\n"
	const broken = "[25-Dec-2026 16:02:42] ERROR: [/etc/x.conf:4] unknown entry 'x'\n[25-Dec-2026 16:02:42] ERROR: Unable to include\n[25-Dec-2026 16:02:42] ERROR: FPM initialization failed\n"
	const conflict = "Failed to reload sp-fpm-x.service: Transaction is destructive.\nSee system logs for details.\n"
	for name, tt := range map[string]struct {
		answers []string
		want    string // "" is success
		asked   int32
	}{
		"reloaded":                     {[]string{"active\n" + tested + "ok\n"}, "", 1},
		"while it reads its files":     {[]string{"reloading\nok\n"}, "", 1},
		"closed at once":               {[]string{""}, "too many requests, or the site", 1},
		"refused by PHP":               {[]string{"active\n" + broken}, "goes on with what it has read before: [/etc/x.conf:4] unknown entry 'x'; ", 1},
		"PHP has a lot to say":         {[]string{"active\n" + strings.Repeat("PHP Warning:  PHP Startup: Unable to load dynamic library 'x'\n", 400) + tested + "ok\n"}, "", 1},
		"PHP was killed in its test":   {[]string{"active\nPHP Warning:  x\n", "active\nok\n"}, "", 2},
		"no process left for it":       {[]string{""}, "or the site has used up its processes", 1},
		"stopped":                      {[]string{"inactive\n"}, "PHP of this site is not running", 1},
		"failed":                       {[]string{"failed\n"}, "PHP of this site is not running", 1},
		"the panel changes the site":   {[]string{"active\n", "active\n", "active\nok\n"}, "", 3},
		"PHP starts":                   {[]string{"activating\n", "active\nok\n"}, "", 2},
		"it is being stopped":          {[]string{"active\n" + tested + conflict, "inactive\n"}, "PHP of this site is not running", 2},
		"changed, and then too many":   {[]string{"active\n", ""}, "too many requests, or the site", 2},
		"an ok that belongs to nobody": {[]string{"inactive\nok\n"}, "PHP of this site is not running", 1},
	} {
		t.Run(name, func(t *testing.T) {
			e, asked := reloadServer(t, tt.answers...)
			_, err := e.reload(t.Context())
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("%v, want %q", err, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), "\n") {
				t.Errorf("more than a line: %q", err)
			}
			if asked.Load() != tt.asked {
				t.Errorf("asked %d times, want %d", asked.Load(), tt.asked)
			}
		})
	}
}

func TestSiteReloadGivesUp(t *testing.T) {
	for answer, want := range map[string]string{
		"active\n":     "usually because the panel has not finished a change of this site",
		"activating\n": "PHP of this site does not start",
		"active\n[now] NOTICE: fine\nPHP Warning:  something else\nJob for x.service canceled.\n": "could not be reloaded: Job for x.service canceled.",
		"nothing": "no answer",
	} {
		e, _ := reloadServer(t, answer)
		e.limit = 200 * time.Millisecond
		began := time.Now()
		if _, err := e.reload(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", answer, err, want)
		}
		if took := time.Since(began); took > 2*time.Second {
			t.Errorf("%q: gave up after %s", answer, took)
		}
	}
}

// The limit can end in the middle of an attempt. What is known from the ones before still counts.
func TestSiteReloadKeepsTheReason(t *testing.T) {
	e, _ := reloadServer(t, "active\n", "nothing")
	e.limit = 300 * time.Millisecond
	if _, err := e.reload(t.Context()); err == nil || !strings.Contains(err.Error(), "usually because the panel has not finished a change of this site") || !strings.Contains(err.Error(), "not certain") {
		t.Errorf("the last attempt gets no answer: %v", err)
	}
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.reload(over); err == nil || strings.Contains(err.Error(), "too many") {
		t.Errorf("the time is over before the connection: %v", err)
	}
}

func TestSiteReloadWithoutASocket(t *testing.T) {
	e := reloadClient{socket: filepath.Join(t.TempDir(), "s"), limit: time.Second, pause: time.Millisecond}
	if _, err := e.reload(t.Context()); err == nil || !strings.Contains(err.Error(), "disabled or has no PHP") {
		t.Errorf("no socket: %v", err)
	}
}

// Nobody accepts, and the queue is full or the listener gone.
func TestSiteReloadRefused(t *testing.T) {
	dir, err := os.MkdirTemp("", "sp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	e := reloadClient{socket: filepath.Join(dir, "s"), limit: time.Second, pause: time.Millisecond}
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: e.socket}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.reload(t.Context()); err == nil || !strings.Contains(err.Error(), "too many requests, or the site") {
		t.Errorf("without a listener: %v", err)
	}
	if err := syscall.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		conn, err := net.Dial("unix", e.socket)
		if err != nil {
			break
		}
		defer conn.Close()
	}
	if _, err := e.reload(t.Context()); err == nil || !strings.Contains(err.Error(), "too many requests, or the site") {
		t.Errorf("a full queue: %v", err)
	}
}

func TestSiteReloadCommand(t *testing.T) {
	server, _ := reloadServer(t, "active\nok\n")
	var o, e bytes.Buffer
	if code := server.report(t.Context(), &o, &e); code != 0 || o.String() != "PHP of this site has been reloaded.\n" || e.Len() > 0 {
		t.Errorf("success: %d %q %q", code, o.String(), e.String())
	}
	// With programs, it says what becomes of them. A unit from before this version does not name them.
	for answer, want := range map[string]string{
		"active\nok\n":                         "",
		"active\nprograms horizon queue\nok\n": "Programs that start again with the new files, each once it has finished what it is doing: horizon, queue.\n",
		"active\n[now] test is successful\nprograms chat queue\nok\n": "Programs that start again with the new files, each once it has finished what it is doing: queue.\nPrograms that are paused, and start with the new files after \"simple-panel program start\": chat.\n",
		"active\nprograms chat\nok\n":                                 "Programs that are paused, and start with the new files after \"simple-panel program start\": chat.\n",
		"active\nprograms -n \x1b[2J queue\nok\n":                     "Programs that start again with the new files, each once it has finished what it is doing: queue.\n",
		"active\nprograms horizon\nsomething\nok\n":                   "",
	} {
		server, _ = reloadServer(t, answer)
		server.paused = func(program ident.ProgramName) bool { return program.String() == "chat" }
		o.Reset()
		if code := server.report(t.Context(), &o, &e); code != 0 || o.String() != "PHP of this site has been reloaded.\n"+want || e.Len() > 0 {
			t.Errorf("%q: exit %d, %q, %q", answer, code, o.String(), e.String())
		}
	}
	server, _ = reloadServer(t, "inactive\n")
	o.Reset()
	if code := server.report(t.Context(), &o, &e); code != 1 || o.Len() > 0 || strings.Count(e.String(), "\n") != 1 || !strings.HasPrefix(e.String(), "simple-panel site reload: ") {
		t.Errorf("failure: %d %q %q", code, o.String(), e.String())
	}
}
