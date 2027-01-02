//go:build vm

package vm

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// dialEnv makes the test binary act as a client of the socket it names. This is
// how the tests connect as other users.
const dialEnv = "SP_TEST_DIAL"

func TestMain(m *testing.M) {
	if path := os.Getenv(dialEnv); path != "" {
		os.Exit(dialMain(path))
	}
	if op := os.Getenv(agentCallEnv); op != "" {
		os.Exit(agentCallMain(op))
	}
	for env, run := range map[string]func() error{
		prepareWebEnv: prepareWeb,
		devEnv:        func() error { return devCommand(os.Getenv(devEnv)) },
		devLinkEnv:    devLinkMain,
		mptcpEnv:      mptcpMain,
	} {
		if os.Getenv(env) == "" {
			continue
		}
		if err := run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const cannotConnect = 3 // exit code of dialMain

// dialMain sends a request and prints all bytes that come back.
func dialMain(path string) int {
	conn, err := net.Dial("unix", path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return cannotConnect
	}
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	io.WriteString(conn, `{"op":"none","req":{}}`+"\n") // fails if already refused
	// Closing with an unread request resets the connection.
	if _, err := io.Copy(os.Stdout, conn); err != nil && !errors.Is(err, syscall.ECONNRESET) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// dialAs connects to the agent as another user and returns the answer.
func dialAs(t *testing.T, cred syscall.Credential) (answer string, code int) {
	t.Helper()
	return dialSocket(t, api.SocketPath, cred)
}

// dialSocket is dialAs for any socket.
func dialSocket(t *testing.T, path string, cred syscall.Credential) (answer string, code int) {
	t.Helper()
	cmd := exec.Command("/proc/self/exe")
	cmd.Env = []string{dialEnv + "=" + path}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if code = cmd.ProcessState.ExitCode(); code != 0 && code != cannotConnect {
		t.Fatalf("client as %d: exit code %d, %s", cred.Uid, code, &stderr)
	}
	return stdout.String(), code
}

func credential(t *testing.T, name string) syscall.Credential {
	t.Helper()
	u, err := user.Lookup(name)
	if err != nil {
		t.Fatal(err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	return syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
}

// agentProcess is a running "simple-panel agent".
type agentProcess struct {
	*exec.Cmd
	exited chan error // gets the result of Wait

	mu  sync.Mutex
	log strings.Builder
}

func (a *agentProcess) logged() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.log.String()
}

// ensurePanelUser creates the user of the web process if there is none, and the record of the sites. The setup does both, which
// most tests do not have.
func ensurePanelUser() error {
	if _, err := user.Lookup(api.PanelUser); err != nil {
		out, err := exec.Command("/usr/sbin/useradd", "--system", "--user-group", "--shell", "/usr/sbin/nologin", api.PanelUser).CombinedOutput()
		if err != nil {
			return fmt.Errorf("useradd: %w\n%s", err, out)
		}
	}
	if err := os.MkdirAll("/var/lib/simple-panel", 0o711); err != nil { // which the package makes
		return err
	}
	return agent.New(sysrun.Exec{}).SetUpAccounts(true)
}

// startAgent creates the panel user if needed and returns when the agent listens.
func startAgent(t *testing.T) *agentProcess {
	t.Helper()
	if err := ensurePanelUser(); err != nil {
		t.Fatal(err)
	}
	a := &agentProcess{Cmd: exec.Command("/usr/bin/simple-panel", "agent"), exited: make(chan error, 1)}
	stderr, err := a.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a.Process.Kill()
		if t.Failed() { // an answer of the agent leaves out what only its log says
			for line := range strings.Lines(a.logged()) {
				if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
					t.Log("the agent: " + strings.TrimSpace(line))
				}
			}
		}
	})
	listening := make(chan struct{})
	go func() {
		ready := sync.OnceFunc(func() { close(listening) })
		for lines := bufio.NewScanner(stderr); lines.Scan(); {
			a.mu.Lock()
			a.log.WriteString(lines.Text() + "\n")
			a.mu.Unlock()
			if strings.Contains(lines.Text(), "msg=listening") {
				ready()
			}
		}
		a.exited <- a.Wait()
	}()
	select {
	case <-listening:
	case err := <-a.exited:
		t.Fatalf("the agent ended: %v\n%s", err, a.logged())
	case <-time.After(30 * time.Second):
		t.Fatalf("the agent does not listen\n%s", a.logged())
	}
	return a
}

// signal sends sig and returns how the agent ended.
func (a *agentProcess) signal(t *testing.T, sig syscall.Signal) error {
	t.Helper()
	if err := a.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-a.exited:
		return err
	case <-time.After(30 * time.Second):
		t.Fatalf("the agent does not end after %v", sig)
		return nil
	}
}

func TestAgentRejectsOtherUsers(t *testing.T) {
	a := startAgent(t)
	panel, nobody := credential(t, api.PanelUser), credential(t, "nobody")
	checkOwner(t, api.SocketPath, 0, panel.Gid, fs.ModeSocket|0o660)
	checkOwner(t, filepath.Dir(api.SocketPath), 0, 0, fs.ModeDir|0o755)

	if answer, code := dialAs(t, nobody); code != cannotConnect {
		t.Errorf("nobody could connect in spite of the permissions, answer %q", answer)
	}
	if n := strings.Count(a.logged(), "refused"); n != 0 {
		t.Errorf("%d refusals before anyone else connected", n)
	}

	if err := os.Chmod(api.SocketPath, 0o666); err != nil {
		t.Fatal(err)
	}
	if answer, code := dialAs(t, nobody); code != 0 || answer != "" {
		t.Errorf("nobody: exit code %d, answer %q, want a connection closed without one", code, answer)
	}
	// The group opens the socket, but only the user counts.
	if answer, code := dialAs(t, syscall.Credential{Uid: nobody.Uid, Gid: panel.Gid}); code != 0 || answer != "" {
		t.Errorf("nobody in the panel's group: exit code %d, answer %q", code, answer)
	}
	if answer, code := dialAs(t, syscall.Credential{}); code != 0 || answer != "" {
		t.Errorf("root: exit code %d, answer %q", code, answer)
	}
	if answer, code := dialAs(t, panel); code != 0 || !strings.Contains(answer, rpc.CodeUnknownOp) {
		t.Errorf("%s: exit code %d, answer %q, want %s", api.PanelUser, code, answer, rpc.CodeUnknownOp)
	}

	if err := a.signal(t, syscall.SIGTERM); err != nil {
		t.Errorf("after SIGTERM: %v", err)
	}
	if n := strings.Count(a.logged(), "refused"); n != 3 {
		t.Errorf("%d refusals logged, want 3:\n%s", n, a.logged())
	}
	if _, err := os.Lstat(api.SocketPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket was left behind: %v", err)
	}
}

func TestAgentStartsAgainAfterACrash(t *testing.T) {
	a := startAgent(t)
	if out, err := exec.Command("/usr/bin/simple-panel", "agent").CombinedOutput(); err == nil || !strings.Contains(string(out), "another process") {
		t.Errorf("second agent: %v\n%s", err, out)
	}
	a.signal(t, syscall.SIGKILL)
	if _, err := os.Lstat(api.SocketPath); err != nil {
		t.Fatalf("a killed agent should leave its socket behind: %v", err)
	}
	b := startAgent(t)
	if answer, code := dialAs(t, credential(t, api.PanelUser)); code != 0 || !strings.Contains(answer, rpc.CodeUnknownOp) {
		t.Errorf("after the restart: exit code %d, answer %q", code, answer)
	}
	if err := b.signal(t, syscall.SIGTERM); err != nil {
		t.Errorf("after SIGTERM: %v", err)
	}
}
