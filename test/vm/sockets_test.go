//go:build vm

package vm

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

const (
	guardPin    = "/sys/fs/bpf/simple_panel_unixsend" // the last one
	modulesFile = "/etc/modprobe.d/simple-panel.conf"
)

// mptcpEnv makes the test binary talk to itself over TCP as a program in Go that wants MPTCP: programs in Go ask for
// it when they listen, without anybody having said so, and when they connect if somebody has.
const (
	mptcpEnv     = "SP_TEST_MPTCP"
	mptcpProgram = "/usr/local/lib/sp-test-mptcp"
)

func mptcpMain() error {
	var listen net.ListenConfig
	listen.SetMultipathTCP(true)
	ln, err := listen.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	failed := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_, err = io.WriteString(conn, "hello")
			conn.Close()
		}
		failed <- err
	}()
	dial := net.Dialer{Timeout: 5 * time.Second}
	dial.SetMultipathTCP(true)
	conn, err := dial.Dial("tcp", ln.Addr().String())
	if err != nil {
		return err
	}
	defer conn.Close()
	said, err := io.ReadAll(conn)
	if err != nil {
		return err
	}
	multipath, err := conn.(*net.TCPConn).MultipathTCP()
	if err != nil {
		return err
	}
	fmt.Printf("%s, multipath %v\n", said, multipath)
	return <-failed
}

// A site gets sockets for TCP, UDP and ping, and what tries something else goes on without it. What every kernel has
// is among the probes of TestProcessesOfASiteStayInTheirSandbox and the tests of programs and SSH.
func TestSitesHaveNoUnusualSockets(t *testing.T) {
	a := webServer(t)
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	key, public := newKey(t, "ola")
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/shell.php", shell)
	applyKeys(t, spec, public)
	ola := visitorOf{t, clientIP(2), spec, key}
	if err := os.WriteFile(probePath, []byte(probeScript), 0o644); err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mptcpProgram, program, 0o755); err != nil {
		t.Fatal(err)
	}
	inProgram := 0
	ways := map[string]func(command string) string{
		"PHP": func(command string) string { return php(t, spec, command) },
		"a cron job": func(command string) string {
			applyCron(t, spec, cronJobSpec(t, 1, never, command))
			return string(runNow(t, spec, 1).Output)
		},
		"a program": func(command string) string {
			inProgram++
			answer := fmt.Sprintf("answer%d.txt", inProgram)
			put(t, spec, "once.sh", command+"\n")
			mustSetPrograms(t, spec, []string{fmt.Sprintf("probe 1 bash once.sh >%s.new 2>&1; mv %s.new %s; exec sleep 900", answer, answer, answer)})
			within(t, time.Minute, "the program has an answer", exists("/var/www/a.test/"+answer))
			mustSetPrograms(t, spec, nil, "probe")
			return string(readOptional("/var/www/a.test/" + answer))
		},
		"SSH":                  func(command string) string { out, _ := ola.run(command); return out },
		"outside of a sandbox": func(command string) string { return asSite(t, spec, command) },
	}

	// Go falls back to TCP. It has MPTCP where nobody forbids it, so this proves something.
	const command = mptcpEnv + "=1 " + mptcpProgram
	if out := asUser(credential(t, "www-data"), command); out != "hello, multipath true\n" {
		t.Fatalf("another user: %q", out)
	}
	for where, run := range ways {
		if out := run(command); out != "hello, multipath false\n" {
			t.Errorf("%s: %q", where, out)
		}
	}

	// The kernel loads a module as soon as somebody asks for its protocol, and SMC is kept away before that.
	ask := func(what string) string { return "python3 " + probePath + " protocol " + what }
	loaded := func(module string) bool { return exists("/sys/module/" + module)() }
	for where, run := range ways {
		out := run(ask("256 1") + "; python3 " + probePath + " family 43 1")
		if strings.Count(out, "refused: E") != 2 || loaded("smc") {
			t.Errorf("%s: SMC: %s, loaded: %v", where, out, loaded("smc"))
		}
	}
	// If it is there nevertheless, as on a server where a site has asked for it before the update.
	output(t, "/usr/sbin/modprobe", "--ignore-install", "smc")
	if out := asUser(credential(t, "www-data"), ask("256 1")); !strings.Contains(out, "done") || !loaded("smc") {
		t.Fatalf("SMC for another user: %s", out)
	}
	for where, run := range ways {
		for _, protocol := range []string{"256 1", "256 1 ::", "132 1", "132 5 ::"} { // and SCTP, whose module comes by itself
			if out := run(ask(protocol)); !strings.Contains(out, "refused: E") {
				t.Errorf("%s: %s: %s", where, protocol, out)
			}
		}
		// AF_SMC, AF_RDS and AF_VSOCK are other families, which only the lists of the sandboxes keep away.
		for _, family := range []string{"43 1", "21 5", "40 1"} {
			out := run("python3 " + probePath + " family " + family)
			if where == "outside of a sandbox" {
				t.Logf("%s: family %s: %s", where, family, out)
			} else if !strings.Contains(out, "refused: EAFNOSUPPORT") {
				t.Errorf("%s: family %s: %s", where, family, out)
			}
		}
	}
	checkHealthy(t, spec)
	checkAbstractNames(t, spec, ways)

	// A kernel that does not take the programs is no reason to stop, and somebody has to know.
	output(t, "/usr/bin/mount", "-t", "tmpfs", "none", "/sys/fs/bpf")
	a.signal(t, syscall.SIGTERM)
	startAgent(t)
	mustApply(t, spec)
	server, err := call[api.ServerStatus](t, api.OpServerStatus, struct{}{})
	if err != nil || len(server.Unguarded) != 4 || !strings.Contains(server.Unguarded[1], "sockets of unusual kinds") || !strings.Contains(server.Unguarded[2], "at an abstract name") || !strings.Contains(server.Unguarded[3], "module smc") {
		t.Errorf("%q, %v", server.Unguarded, err)
	}
	output(t, "/usr/bin/umount", "/sys/fs/bpf")
	mustApply(t, spec)
	if server, err = call[api.ServerStatus](t, api.OpServerStatus, struct{}{}); err != nil || len(server.Unguarded) != 1 || !strings.Contains(server.Unguarded[0], "module smc") {
		t.Errorf("afterwards: %q, %v", server.Unguarded, err)
	}
}

// checkAbstractNames has a program of another site listen at abstract names and at a path.
func checkAbstractNames(t *testing.T, a api.SiteSpec, ways map[string]func(command string) string) {
	t.Helper()
	const script = "/usr/local/lib/sp-test-abstract.py"
	if err := os.WriteFile(script, []byte(`import socket, sys, threading, time
def stream(address):
    s = socket.socket(socket.AF_UNIX); s.bind(address); s.listen()
    while True:
        c, _ = s.accept(); print("came", flush=True); c.sendall(b"SECRET"); c.close()
def datagrams(address):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM); s.bind(address)
    while True: print("came", s.recv(20), flush=True)
def reach(what, do):
    try: print(what, "REACHED", do())
    except OSError as e: print(what, "refused", type(e).__name__)
if sys.argv[1] == "listen":
    for f, a in (stream, "\0sp-test-stream"), (datagrams, "\0sp-test-datagrams"), (stream, "own.sock"): threading.Thread(target=f, args=(a,), daemon=True).start()
    print("listens", flush=True); time.sleep(900)
def connect(address):
    s = socket.socket(socket.AF_UNIX); s.settimeout(3); s.connect(address); return s.recv(9)
def connected():
    s = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM); s.connect("\0sp-test-datagrams"); return s.send(b"x")
reach("a stream", lambda: connect("\0sp-test-stream"))
reach("a datagram", lambda: socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM).sendto(b"x", "\0sp-test-datagrams"))
reach("a connected one", connected)
if len(sys.argv) > 2: reach("a path", lambda: connect(sys.argv[2]))
`), 0o644); err != nil {
		t.Fatal(err)
	}
	b := phpSpec(t, "b.test", "8.4")
	mustApply(t, b)
	put(t, b, "public/shell.php", shell)
	mustSetPrograms(t, b, []string{"listener 1 rm -f own.sock; exec python3 " + script + " listen"})
	came := func() string { return string(programOutput(t, b, "listener").Output) }
	within(t, 20*time.Second, "it listens", func() bool { return strings.Contains(came(), "listens") })

	if out := asUser(credential(t, "www-data"), "python3 "+script+" reach"); strings.Count(out, "REACHED") != 3 {
		t.Fatalf("another user does not reach it, so this proves nothing: %s", out)
	}
	eventually(t, "the program has seen it", func() bool { return strings.Count(came(), "came") == 3 })
	for where, run := range ways {
		if out := run("python3 " + script + " reach"); strings.Contains(out, "REACHED") || strings.Count(out, "refused ConnectionRefusedError") != 3 {
			t.Errorf("%s: %s", where, out)
		}
	}
	// Nobody can tell whose a name is, so the site itself does not reach it either. What has a path works.
	out := php(t, b, "python3 "+script+" reach /var/www/b.test/own.sock")
	if !strings.Contains(out, "a path REACHED b'SECRET'") || strings.Count(out, "refused ConnectionRefusedError") != 3 {
		t.Errorf("the site itself: %s", out)
	}
	if n := strings.Count(came(), "came"); n != 4 {
		t.Errorf("the program has seen %d connections: %s", n, came())
	}
	mustSetPrograms(t, b, nil, "listener")
	checkHealthy(t, a)
}

// An update brings the guard to what runs, and restarts nothing for it.
func TestUpgradeFrom040(t *testing.T) {
	b := setUpBy(t, "0.4.0")
	shop := phpSpec(t, "shop.test", setupPHP)
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	put(t, shop, "public/shell.php", shell)
	if err := os.WriteFile(probePath, []byte(probeScript), 0o644); err != nil {
		t.Fatal(err)
	}
	const ask = "python3 " + probePath + " protocol "
	// It asks whenever there is a file for it, so the same process answers before and after.
	mustSetPrograms(t, shop, []string{"probe 1 while :; do [ ! -e ask ] || { " + ask + "$(cat ask) >new; rm ask; mv new answer; }; sleep 0.2; done"})
	inProgram := func(protocol string) string {
		t.Helper()
		os.Remove("/var/www/shop.test/answer")
		put(t, shop, "ask", protocol)
		within(t, 20*time.Second, "the program answers", exists("/var/www/shop.test/answer"))
		return string(readOptional("/var/www/shop.test/answer"))
	}
	key, public := newKey(t, "ola")
	applyKeys(t, shop, public)
	session, in, out := visitorOf{t, clientIP(2), shop, key}.start("bash")
	shows := func(what string) {
		t.Helper()
		within(t, 20*time.Second, "the session shows "+what, func() bool { return strings.Contains(out.String(), what) })
	}

	for _, protocol := range []string{"262 1", "256 1"} { // MPTCP, and SMC, which loads its module
		if a, b := php(t, shop, ask+protocol), inProgram(protocol); !strings.Contains(a, "done") || !strings.Contains(b, "done") {
			t.Fatalf("the release refuses protocol %s already, so this proves nothing: %s%s", protocol, a, b)
		}
	}
	io.WriteString(in, "echo first; "+ask+"262 1\n")
	shows("first\ndone")

	units := []string{fpmUnit(shop) + ".service", programUnit(shop, "probe"), "nginx.service", "mariadb.service", "cron.service", "fail2ban.service", "ssh.service"}
	pids := mainPIDs(t, units...)
	installDeb(t, newDeb)
	within(t, time.Minute, "the guard and the file are there", func() bool { return exists(guardPin)() && inFile(modulesFile, "install smc /bin/false\n")() })
	within(t, time.Minute, "the agent has looked at all files", func() bool {
		list, err := call[api.FileList](t, api.OpFileList, struct{}{})
		return err == nil && !list.Looking && len(list.Changed)+len(list.Problems)+len(list.Notes) == 0
	})
	time.Sleep(10 * time.Second) // nothing comes later
	for unit, pid := range mainPIDs(t, units...) {
		if pid != pids[unit] {
			t.Errorf("the upgrade has restarted %s", unit)
		}
	}
	for _, protocol := range []string{"262 1", "256 1"} {
		if a, b := php(t, shop, ask+protocol), inProgram(protocol); !strings.Contains(a, "refused: EPERM") || !strings.Contains(b, "refused: EPERM") {
			t.Errorf("protocol %s after the upgrade: %s%s", protocol, a, b)
		}
	}
	io.WriteString(in, "echo second; "+ask+"262 1\nexit\n")
	shows("second\nrefused: EPERM")
	if err := session.Wait(); err != nil {
		t.Errorf("the session from before: %v", err)
	}
	checkHealthy(t, shop)
	// The site has had the module loaded before, which only a restart of the server undoes.
	if out, err := exec.Command("/usr/bin/simple-panel", "status").CombinedOutput(); !strings.Contains(string(out), "not as it should be: the kernel has the module smc") || strings.Contains(string(out), "Files of the panel") {
		t.Errorf("%v: %s", err, out)
	}
}
