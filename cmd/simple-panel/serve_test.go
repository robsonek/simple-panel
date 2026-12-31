package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/rpc/rpctest"
	"github.com/robsonek/simple-panel/internal/store"
)

// syncBuffer is a log that may be read while it is written.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func ownGroup(t *testing.T) string {
	t.Helper()
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	return g.Name
}

// terminate sends SIGTERM to the process of the tests, which has the command in it. That ends the command. At the
// end of a test it has often ended already, because the context of the test is over before the cleanup runs. Then
// nobody listens any more, and the signal would end all tests without a word. So this listens as well, until the
// signal has come.
func terminate(t *testing.T) {
	t.Helper()
	came := make(chan os.Signal, 1)
	signal.Notify(came, syscall.SIGTERM)
	defer signal.Stop(came)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Error(err)
		return
	}
	select {
	case <-came:
	case <-time.After(20 * time.Second):
		t.Error("the signal does not come")
	}
}

func TestTerminateLeavesTheTestsAlive(t *testing.T) { terminate(t) }

type served struct {
	t      *testing.T
	socket string
	db     string
	client *http.Client
	stderr *syncBuffer
	stop   func() int // sends SIGTERM and returns the exit code
}

// startServe runs the command on a Unix socket until the test ends.
func startServe(t *testing.T, db, agentSocket string) *served {
	t.Helper()
	s := &served{t: t, socket: filepath.Join(socketDir(t), "web.sock"), db: db, stderr: &syncBuffer{}}
	s.client = &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", s.socket)
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	exit := make(chan int, 1)
	args := []string{"--listen", "unix:" + s.socket, "--db", db, "--agent-socket", agentSocket, "--socket-group", ownGroup(t)}
	go func() { exit <- serve(t.Context(), args, s.stderr) }()
	var once sync.Once
	code := -1
	s.stop = func() int {
		once.Do(func() {
			s.client.CloseIdleConnections()
			terminate(t)
			select {
			case code = <-exit:
			case <-time.After(20 * time.Second):
				t.Error("serve does not stop")
			}
		})
		return code
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(s.stderr.String(), "listening"); time.Sleep(time.Millisecond) {
		select {
		case code := <-exit:
			t.Fatalf("serve ended with %d: %s", code, s.stderr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve does not start: %s", s.stderr)
		}
	}
	t.Cleanup(func() { s.stop() })
	return s
}

func (s *served) do(method, path string, form url.Values, header ...string) (*http.Response, string) {
	s.t.Helper()
	r, err := http.NewRequest(method, "http://panel.example"+path, strings.NewReader(form.Encode()))
	if err != nil {
		s.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	res, err := s.client.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return res, string(body)
}

// agentWithAddresses is an agent that only says which addresses this server has. Without that, the panel answers nobody.
func agentWithAddresses(t *testing.T) (socket string) {
	return rpctest.Start(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op != api.OpServerAddresses {
			return nil, rpc.Failed("not in this test", nil)
		}
		return api.ServerAddresses{Own: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}, nil
	})
}

func TestServeOnAUnixSocket(t *testing.T) {
	t.Setenv(unfinishedLanguages, "en xx")
	s := startServe(t, filepath.Join(t.TempDir(), "panel.db"), agentWithAddresses(t))
	if st := lstat(t, s.socket); fs.FileMode(st.Mode)&0o777 != 0o660 || st.Gid != uint32(os.Getgid()) {
		t.Errorf("socket mode %o, group %d", st.Mode, st.Gid)
	}
	if res, body := s.do("GET", "/login", nil, "X-Real-IP", "203.0.113.9"); res.StatusCode != 200 || !strings.Contains(body, "Sign in") {
		t.Errorf("login page: %d", res.StatusCode)
	}
	if res, _ := s.do("POST", "/login", url.Values{"login": {"admin"}}, "X-Real-IP", "203.0.113.9"); res.StatusCode != 422 {
		t.Errorf("failed login: %d", res.StatusCode)
	}
	if !strings.Contains("\n"+s.stderr.String(), "\n203.0.113.9 login failed\n") {
		t.Errorf("log %q, want the line for fail2ban", s.stderr)
	}

	if log := s.stderr.String(); strings.Count(log, "the panel does not have this language") != 1 || !strings.Contains(log, "tag=xx") {
		t.Errorf("log %q, want that the language xx is not there, and the panel goes on", log)
	}

	// Another panel must not take the socket away.
	var stderr bytes.Buffer
	other := filepath.Join(t.TempDir(), "panel.db")
	if code := serve(t.Context(), []string{"--listen", "unix:" + s.socket, "--db", other, "--socket-group", ownGroup(t)}, &stderr); code != 1 || !strings.Contains(stderr.String(), "another process") {
		t.Errorf("second instance: %d %q", code, stderr.String())
	}

	// What was only counted has to be written before the panel ends.
	for range 20 {
		s.do("POST", "/login", url.Values{"login": {"admin"}}, "X-Real-IP", "203.0.113.9")
	}

	if code := s.stop(); code != 0 {
		t.Errorf("exit code %d after SIGTERM: %s", code, s.stderr)
	}
	if _, err := os.Lstat(s.socket); err == nil {
		t.Error("the socket is still there")
	}
	db, err := store.Open(s.db)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entries, err := db.ListAudit(t.Context(), 0, 1)
	if err != nil || len(entries) == 0 || !strings.HasSuffix(entries[0].Result, " more times") {
		t.Errorf("the last entries of the audit log: %+v, %v", entries, err)
	}
}

// systemd names the directory that it keeps while it restarts the panel.
func TestServeKnowsTheAddressesOfTheServerAfterItsRestart(t *testing.T) {
	t.Setenv("RUNTIME_DIRECTORY", t.TempDir())
	db := filepath.Join(t.TempDir(), "panel.db")
	for _, agent := range []string{agentWithAddresses(t), filepath.Join(t.TempDir(), "nobody.sock")} {
		s := startServe(t, db, agent)
		if res, _ := s.do("GET", "/login", nil, "X-Real-IP", "203.0.113.9"); res.StatusCode != 200 {
			t.Errorf("login page: %d", res.StatusCode)
		}
		s.stop()
	}
}

func TestServeRunsAndRecoversJobs(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	agent := rpctest.Start(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == "slow" {
			started <- struct{}{}
			<-release
		}
		return nil, nil
	})
	defer close(release)
	path := filepath.Join(t.TempDir(), "panel.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ids []int64
	for _, op := range []string{"quick", "slow", "waiting"} {
		id, err := db.CreateJob(t.Context(), store.NewJob{Op: op, Title: op}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	statuses := func() (got string) {
		for _, id := range ids {
			job, _, err := db.JobWithLog(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			got += string(job.Status) + " "
		}
		return got
	}

	s := startServe(t, path, agent)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the job does not start")
	}
	// Another panel that listens elsewhere would take this job for one that was cut off.
	var stderr syncBuffer
	other := []string{"--listen", "unix:" + filepath.Join(socketDir(t), "web.sock"), "--db", path, "--agent-socket", agent, "--socket-group", ownGroup(t)}
	if code := serve(t.Context(), other, &stderr); code != 1 || !strings.Contains(stderr.String(), store.ErrInUse.Error()) {
		t.Errorf("a second panel: exit code %d: %s", code, stderr.String())
	}
	if got := statuses(); got != "succeeded running queued " {
		t.Errorf("after the start of a second panel: %s", got)
	}
	if code := s.stop(); code != 0 {
		t.Errorf("exit code %d: %s", code, s.stderr)
	}
	if got := statuses(); got != "succeeded running queued " {
		t.Errorf("after the shutdown: %s", got)
	}

	startServe(t, path, agent)
	for deadline := time.Now().Add(10 * time.Second); statuses() != "succeeded interrupted succeeded "; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after the restart: %s", statuses())
		}
	}
}

func TestServeOnTCPIgnoresXRealIP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stderr := &syncBuffer{}
	exit := make(chan int, 1)
	go func() {
		exit <- serve(ctx, []string{"--listen", addr, "--db", filepath.Join(t.TempDir(), "panel.db")}, stderr)
	}()
	r, err := http.NewRequest("POST", "http://"+addr+"/login", strings.NewReader("login=admin"))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Real-IP", "203.0.113.9")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		r.Body, _ = r.GetBody()
		if res, err := http.DefaultClient.Do(r); err == nil {
			res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve does not start: %s", stderr)
		}
	}
	http.DefaultClient.CloseIdleConnections()
	cancel()
	if code := <-exit; code != 0 {
		t.Errorf("exit code %d: %s", code, stderr)
	}
	if log := "\n" + stderr.String(); !strings.Contains(log, "\n127.0.0.1 login failed\n") {
		t.Errorf("log %q", log)
	}
}

func TestServeUsageErrors(t *testing.T) {
	dir := socketDir(t)
	db := filepath.Join(dir, "panel.db")
	for name, tt := range map[string]struct {
		args []string
		code int
		want string
	}{
		"unknown flag":   {[]string{"--port", "1"}, 2, "port"},
		"extra argument": {[]string{"now"}, 2, "usage"},
		"no such group":  {[]string{"--db", db, "--listen", "unix:" + dir + "/s", "--socket-group", "no-such-group"}, 1, "no-such-group"},
		"no address":     {[]string{"--db", db, "--listen", "8080"}, 1, "8080"},
		"no database":    {[]string{"--db", dir + "/none/panel.db", "--listen", "127.0.0.1:0"}, 1, "none/panel.db"},
	} {
		var stderr bytes.Buffer
		if code := serve(t.Context(), tt.args, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%s: exit code %d, stderr %q, want %d and %q", name, code, stderr.String(), tt.code, tt.want)
		}
	}
}
