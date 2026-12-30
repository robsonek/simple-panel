package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// socketFile listens at path and returns the descriptor to pass on, as systemd
// does. The socket stays when the service ends.
func socketFile(t *testing.T, path string) *os.File {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// activate makes this process look as if systemd had started it with files.
// Without files it has one descriptor that is not open.
func activate(t *testing.T, fds string, files ...*os.File) {
	t.Helper()
	fd := -1
	if len(files) > 0 {
		var err error
		// The command closes what it gets.
		if fd, err = syscall.Dup(int(files[0].Fd())); err != nil {
			t.Fatal(err)
		}
	}
	old := listenFD
	listenFD = fd
	t.Cleanup(func() { listenFD = old })
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("LISTEN_FDS", fds)
}

// runUntilListening runs a command until it logs that it listens. The returned
// function sends SIGTERM and expects success.
func runUntilListening(t *testing.T, args ...string) (log *syncBuffer, stop func()) {
	t.Helper()
	log = &syncBuffer{}
	exit := make(chan int, 1)
	go func() { exit <- run(args, nil, io.Discard, log) }()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(log.String(), "msg=listening"); time.Sleep(time.Millisecond) {
		select {
		case code := <-exit:
			t.Fatalf("%v ended with %d: %s", args, code, log)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v does not start: %s", args, log)
		}
	}
	return log, func() {
		t.Helper()
		terminate(t)
		select {
		case code := <-exit:
			if code != 0 {
				t.Errorf("exit code %d after SIGTERM: %s", code, log)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%v does not stop", args)
		}
	}
}

// otherUser is the user the agent is to answer, which cannot be root.
func otherUser(t *testing.T) string {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if me.Uid == "0" {
		t.Skip("the agent does not serve root")
	}
	return me.Username
}

func TestServeUsesTheSocketOfSystemd(t *testing.T) {
	path := filepath.Join(socketDir(t), "web.sock")
	activate(t, "1", socketFile(t, path))
	// The group and the path of the flags are of no use then: systemd has set up
	// the socket.
	log, stop := runUntilListening(t, "serve", "--db", filepath.Join(t.TempDir(), "panel.db"), "--socket-group", "no-such-group", "--agent-socket", agentWithAddresses(t))
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", path)
		}}}
	r, err := http.NewRequest("POST", "http://panel.example/login", strings.NewReader(url.Values{"login": {"admin"}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Real-IP", "203.0.113.9")
	res, err := client.Do(r)
	if err != nil {
		t.Fatal(err, log)
	}
	res.Body.Close()
	if res.StatusCode != 422 {
		t.Errorf("failed login: %d", res.StatusCode)
	}
	stop()
	if !strings.Contains("\n"+log.String(), "\n203.0.113.9 login failed\n") {
		t.Errorf("X-Real-IP does not count: %s", log)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("the socket of systemd is gone: %v", err)
	}
}

func TestAgentUsesTheSocketOfSystemd(t *testing.T) {
	name := otherUser(t)
	path := filepath.Join(socketDir(t), "agent.sock")
	activate(t, "1", socketFile(t, path))
	log, stop := runUntilListening(t, "agent", "--user", name)
	_, err := rpc.Call[struct{}, struct{}](t.Context(), rpc.NewClient(path), "none", struct{}{}, nil)
	// The peer check works as on a socket of its own; only Linux has it.
	if runtime.GOOS == "linux" && (err == nil || !strings.Contains(err.Error(), rpc.CodeUnknownOp)) {
		t.Errorf("Call = %v\n%s", err, log)
	}
	stop()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("the socket of systemd is gone: %v", err)
	}
}

func TestAgentRefusesASocketInAWritableDirectory(t *testing.T) {
	name := otherUser(t)
	dir := socketDir(t)
	activate(t, "1", socketFile(t, filepath.Join(dir, "s")))
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if code := run([]string{"agent", "--user", name}, nil, io.Discard, &log); code != 1 || !strings.Contains(log.String(), "writable by nobody else") {
		t.Errorf("%d: %s", code, &log)
	}
}

func TestRefusesWhatIsNotOneListeningUnixSocket(t *testing.T) {
	name := otherUser(t)
	dir := socketDir(t)
	file, err := os.Create(filepath.Join(dir, "file"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	tcpFile, err := tcp.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer tcpFile.Close()
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	connected := os.NewFile(uintptr(pair[0]), "connected")
	defer connected.Close()
	defer syscall.Close(pair[1])
	one := socketFile(t, filepath.Join(dir, "one"))

	for what, tt := range map[string]struct {
		fds   string
		files []*os.File
		want  string
	}{
		"a file":       {"1", []*os.File{file}, "not a listening Unix socket"},
		"TCP":          {"1", []*os.File{tcpFile}, "not a listening Unix socket"},
		"a connection": {"1", []*os.File{connected}, "not a listening Unix socket"},
		"not open":     {"1", nil, "not a listening Unix socket"},
		"two sockets":  {"2", []*os.File{one}, "one socket"},
		"no number":    {"many", []*os.File{one}, "one socket"},
		"none":         {"0", nil, "one socket"},
	} {
		for _, args := range [][]string{
			{"serve", "--db", filepath.Join(t.TempDir(), "panel.db")},
			{"agent", "--user", name},
		} {
			activate(t, tt.fds, tt.files...)
			var log bytes.Buffer
			if code := run(args, nil, io.Discard, &log); code != 1 || !strings.Contains(log.String(), tt.want) {
				t.Errorf("%s, %s: %d: %s", args[0], what, code, &log)
			}
		}
	}
}

// The variables of another process, such as a parent that systemd started, are
// not for this one.
func TestIgnoresSocketsOfAnotherProcess(t *testing.T) {
	for _, pid := range []string{"", strconv.Itoa(os.Getppid())} {
		t.Setenv("LISTEN_PID", pid)
		t.Setenv("LISTEN_FDS", "1")
		ln, err := inheritedListener()
		if ln != nil || err != nil {
			t.Errorf("LISTEN_PID %q: %v, %v", pid, ln, err)
		}
	}
	t.Setenv("LISTEN_PID", "x")
	if _, err := inheritedListener(); err == nil {
		t.Error("LISTEN_PID that is no number was accepted")
	}
}
