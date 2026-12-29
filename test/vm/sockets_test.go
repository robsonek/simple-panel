//go:build vm

package vm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	guardPin    = "/sys/fs/bpf/simple_panel_unixsend2" // the last one
	guardPins   = "/sys/fs/bpf/simple_panel_*"
	guardUnit   = "simple-panel-guard.service"
	plymouth    = "/org/freedesktop/plymouthd" // where systemd tells the name of each unit that it starts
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
	if err := sysruntest.WriteProgram(mptcpProgram, program, 0o755); err != nil {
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
	if got := unguarded(t); len(got) != 4 || !strings.HasPrefix(got[0], "ports: ") || !strings.Contains(got[1], "sockets of unusual kinds") || !strings.Contains(got[2], "at an abstract name") || !strings.Contains(got[3], "module smc") {
		t.Errorf("%q", got)
	}
	output(t, "/usr/bin/umount", "/sys/fs/bpf")
	mustApply(t, spec)
	if got := unguarded(t); len(got) != 1 || !strings.Contains(got[0], "module smc") {
		t.Errorf("afterwards: %q", got)
	}
}

// waitingScript wants a name all the time, and says when it has it and what it hears.
const waitingScript = `import socket, sys, time
print("waits", flush=True)
while True:
    s = socket.socket(socket.AF_UNIX)
    try: s.bind("\0" + sys.argv[1]); break
    except OSError: s.close(); time.sleep(0.0003)
s.listen(); print("listens %.3f" % time.monotonic(), flush=True)
while True:
    c, _ = s.accept(); print("heard", c.recv(200), flush=True)
`

const waitingPath = "/usr/local/lib/sp-test-waiting.py"

// unguarded returns what the server says that sites are not kept from.
func unguarded(t *testing.T) (all []string) {
	t.Helper()
	server, err := call[api.ServerStatus](t, api.OpServerStatus, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range server.Unguarded {
		all = append(all, one.About+": "+one.What)
	}
	return all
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
	shop := openSpec(t, "shop.test", setupPHP)
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	put(t, shop, "public/shell.php", shell)
	// A site that somebody could not create so far, because there was something in its place.
	if err := os.Mkdir("/var/www/failed.test", 0o755); err != nil {
		t.Fatal(err)
	}
	job(t, b, b.post(t, "/sites", url.Values{"domain": {"failed.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}), "Failed")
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
	// Visitors come all the time, and none of them notices.
	put(t, shop, "public/index.php", "<?php echo 'site';")
	stop := load("http://shop.test/index.php")
	installDeb(t, newDeb)
	within(t, time.Minute, "the guard and the file are there", func() bool { return exists(guardPin)() && inFile(modulesFile, "install smc /bin/false\n")() })
	within(t, time.Minute, "the agent has looked at all files", func() bool {
		list, err := call[api.FileList](t, api.OpFileList, struct{}{})
		return err == nil && !list.Looking && len(list.Changed)+len(list.Problems)+len(list.Notes) == 0
	})
	checkGuardUnit(t)
	// The version before had sshd read the rules for sites, but it never asked whether they came while sshd was starting.
	within(t, time.Minute, "the agent has asked that", inFile("/var/lib/simple-panel/sshd.json", `"Settled":true`))
	if out, code := (visitorOf{t, clientIP(2), shop, key}).run("id -un"); code != 0 || out != shop.User.String()+"\n" {
		t.Errorf("a login after the update: exit %d %s", code, out)
	}
	within(t, time.Minute, "the rules for the network are there", tableLoaded)
	time.Sleep(10 * time.Second) // nothing comes later
	if outcomes := stop(); len(outcomes) != 1 || outcomes["200 site"] < 100 {
		t.Errorf("the visitors got %v", outcomes)
	}
	if problem := networkProblem(t); problem != "" || strings.Contains(string(readOptional(networkRules)), "reject") {
		t.Errorf("the rules refuse something, or %s", problem)
	}
	if left, err := filepath.Glob("/etc/systemd/system/*.d/simple-panel-network.conf"); err != nil || len(left) > 0 {
		t.Errorf("a site depends on the rules: %v, %v", left, err)
	}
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
	// PHP has the program for mails without a restart, and so has whatever begins now.
	const mails = "php -r 'var_dump(mail(\"a@example.com\", \"s\", \"b\"));'"
	put(t, shop, "public/mail.php", "<?php var_dump(mail('a@example.com', 's', 'b'));")
	if x, err := request("http://shop.test/mail.php", nil); err != nil || x.body != "bool(false)\n" {
		t.Errorf("a mail after the upgrade: %v, %v", x, err)
	}
	if out, _ := (visitorOf{t, clientIP(2), shop, key}).run(mails); !strings.Contains(out, "bool(false)") {
		t.Errorf("a mail over SSH after the upgrade: %s", out)
	}
	if log := string(readOptional("/var/log/simple-panel/sites/shop.test/php.log")); strings.Count(log, "mail() has sent nothing: this server has no program for that") != 2 {
		t.Errorf("the log of the site: %s", log)
	}
	// The site has had the module loaded before, which only a restart of the server undoes.
	if out, err := exec.Command("/usr/bin/simple-panel", "status").CombinedOutput(); !strings.Contains(string(out), "The kernel has the module smc, which was loaded before") || strings.Contains(string(out), "Files of the panel") {
		t.Errorf("%v: %s", err, out)
	}
	checkNetworksAfterTheUpdate(t, b)
}

// checkNetworksAfterTheUpdate looks at the promise of an update from before there was a choice: shop.test stays open, and
// the panel recommends to close it. What is created from now on is closed, or somebody has read that it is open, also
// failed.test, whose creation has failed before.
func checkNetworksAfterTheUpdate(t *testing.T, b *browser) {
	t.Helper()
	closed := func(name string) bool {
		t.Helper()
		var spec api.SiteSpec
		if err := json.Unmarshal(readOptional("/etc/simple-panel/sites/"+name+".json"), &spec); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return spec.Network.Closed
	}
	path := func(name string) string {
		t.Helper()
		m := regexp.MustCompile(`<a href="(/sites/\d+)">` + regexp.QuoteMeta(name) + `</a>`).FindStringSubmatch(b.get(t, "/sites").body)
		if m == nil {
			t.Fatalf("the panel does not list %s", name)
		}
		return m[1]
	}
	const recommendation = "1 site reaches everything on this server"
	within(t, time.Minute, "the panel recommends to close the site from before", func() bool { return strings.Contains(b.get(t, "/server").body, recommendation) })
	if closed("shop.test") || !strings.Contains(b.get(t, path("shop.test")+"/network/now").body, ">Open</span>") {
		t.Error("the update has closed the network of a site")
	}

	b.jobSucceeds(t, "a new site", b.post(t, "/sites", url.Values{"domain": {"new.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	if !closed("new.test") || !strings.Contains(b.get(t, path("new.test")+"/network/now").body, ">Closed</span>") {
		t.Error("a site from after the update is open")
	}

	if err := os.Remove("/var/www/failed.test"); err != nil {
		t.Fatal(err)
	}
	failed := path("failed.test")
	again := b.post(t, failed+"/apply", url.Values{"version": {versionOn(t, b.get(t, failed))}})
	if again.status != http.StatusOK || !strings.Contains(again.body, "this creates it with an open network") || !strings.Contains(again.body, `name="confirm_code"`) {
		t.Errorf("a creation from before the update is tried again without a question: %d %s", again.status, again.body)
	}
	if server := b.get(t, "/server").body; !strings.Contains(server, recommendation) {
		t.Error("another number of sites is open")
	}
}

// checkGuardUnit makes sure that the unit has done its work, and that systemd keeps the name without a process.
func checkGuardUnit(t *testing.T) {
	t.Helper()
	if state, stored := property(t, guardUnit, "ActiveState"), property(t, guardUnit, "NFileDescriptorStore"); state != "active" || stored != "1" {
		t.Errorf("%s is %s and has %s names", guardUnit, state, stored)
	}
}

// early is what a site starts with the server. It tries all that it must not have, without a pause, and says when it
// began. As a unit it has started once it has tried all of it, so whatever comes after the unit cannot be there before.
const early = `import os, socket, sys, time
begun = time.monotonic(); had = {}
def attempt(what, do):
    try: do(); had[what] = had.get(what, 0) + 1
    except OSError: pass
def listen():
    s = socket.socket(socket.AF_UNIX); s.bind("\0/org/freedesktop/plymouthd"); s.listen(); kept.append(s)
kept, rounds = [], 0
while time.monotonic() - begun < 15:
    rounds += 1
    attempt("MPTCP", lambda: socket.socket(socket.AF_INET, socket.SOCK_STREAM, 262))
    attempt("UDP-Lite", lambda: socket.socket(socket.AF_INET6, socket.SOCK_DGRAM, 136))
    attempt("a port", lambda: socket.socket().bind(("127.0.0.1", 8099)))
    attempt("an abstract name", lambda: socket.socket(socket.AF_UNIX).connect("\0sp-test-early"))
    attempt("the name of Plymouth", listen)
    if rounds == 1 and "notify" in sys.argv: socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM).sendto(b"READY=1", os.environ["NOTIFY_SOCKET"])
open(sys.argv[1] + ".new", "w").write("%f %d %s" % (begun, rounds, sorted(had)))
os.rename(sys.argv[1] + ".new", sys.argv[1])
`

// The server restarts with a site that tries everything as early as it can: a program, and a unit that starts right after
// sysinit.target and before cron and the agent, which no site has.
func TestPackageGuardAtTheStart(t *testing.T) {
	const script, first, listener = "/usr/local/lib/sp-test-early.py", "sp-test-first.service", "sp-test-listener.service"
	results := map[string]string{"a program": "/var/www/package.test/early.txt", "a unit": "/var/www/package.test/first.txt"}
	if _, err := os.Stat(rebootFile); err != nil {
		spec := installedSite(t)
		put(t, spec, "public/shell.php", shell)
		checkGuardUnit(t)
		user := spec.User.String()
		for path, content := range map[string]string{
			script: early, "/usr/local/lib/sp-test-abs.py": "import socket\ns = socket.socket(socket.AF_UNIX); s.bind('\\0sp-test-early'); s.listen(500)\nwhile True: s.accept(); open('/run/sp-test-came', 'a').write('x')\n",
			"/etc/systemd/system/" + listener: "[Unit]\nDefaultDependencies=no\nBefore=sysinit.target\n[Service]\nExecStart=/usr/bin/python3 /usr/local/lib/sp-test-abs.py\n[Install]\nWantedBy=sysinit.target\n",
			"/etc/systemd/system/" + first:    "[Unit]\nDefaultDependencies=no\nAfter=sysinit.target\nBefore=cron.service " + agentUnit + "\n[Service]\nType=notify\nUser=" + user + "\nExecStart=/usr/bin/python3 " + script + " " + results["a unit"] + " notify\n[Install]\nWantedBy=basic.target\n",
		} {
			write(t, path, content)
		}
		output(t, "/usr/bin/systemctl", "daemon-reload")
		output(t, "/usr/bin/systemctl", "enable", first, listener)
		mustSetPrograms(t, spec, []string{"early 1 python3 " + script + " " + results["a program"] + "; exec sleep 3000"})
		within(t, time.Minute, "it has tried once", exists(results["a program"]))
		if err := os.Remove(results["a program"]); err != nil {
			t.Fatal(err)
		}
		write(t, rebootFile, "")
		return
	}
	if err := os.Remove(rebootFile); err != nil {
		t.Fatal(err)
	}
	started := func(unit, name string) float64 {
		t.Helper()
		n, err := strconv.ParseFloat(property(t, unit, name), 64)
		if err != nil {
			t.Fatal(err)
		}
		return n / 1e6
	}
	checkGuardUnit(t)
	guarded, agent := started(guardUnit, "ExecMainExitTimestampMonotonic"), started(agentUnit, "ExecMainStartTimestampMonotonic")
	for what, path := range results {
		within(t, time.Minute, what+" has tried", exists(path))
		fields := strings.SplitN(string(readOptional(path)), " ", 3)
		if len(fields) != 3 {
			t.Fatalf("%s: %q", what, fields)
		}
		begun, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: the guard was there at %.3f s, it began at %.3f s, the agent at %.3f s, %s rounds, had %s", what, guarded, begun, agent, fields[1], fields[2])
		if fields[2] != "[]" || begun < guarded {
			t.Errorf("%s had %s, and began at %.3f s", what, fields[2], begun)
		}
		if what == "a unit" && begun > agent {
			t.Error("the agent was there before, so this proves nothing about the unit")
		}
	}
	if exists("/run/sp-test-came")() {
		t.Error("somebody has reached the abstract name")
	}
	if out := asUser(credential(t, "www-data"), `python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect("\0sp-test-early"); print("done")'`); !strings.Contains(out, "done") {
		t.Errorf("nobody listens there, so this proves nothing: %s", out)
	}
	spec := openSpec(t, "package.test", "8.4")
	checkHealthy(t, spec)
	if got := unguarded(t); len(got) > 0 {
		t.Errorf("%q", got)
	}
	// What a site learns of others, for docs/security.md. No rule of ours can keep these from it.
	t.Logf("PHP sees: %s", php(t, spec, "ls /var/www; grep -c /run/ /proc/net/unix; grep -o 'plymouthd.*' /proc/net/unix; getent passwd | grep -c /var/www"))

	checkGuardUnderSignals(t)
	checkTheNameStays(t, spec)
}

// checkGuardUnderSignals has the programs loaded while signals come all the time, as Go sends them to itself under load.
// The kernel loads none while one waits, and without another try 6 to 15 of these runs lack a program.
func checkGuardUnderSignals(t *testing.T) {
	t.Helper()
	const runs = 50                           // each one adds its programs to those that are there, and the kernel takes 64
	programs, err := filepath.Glob(guardPins) // of the start of the server, which has lacked nothing
	if err != nil || len(programs) == 0 {
		t.Fatalf("the server has %q, %v", programs, err)
	}
	// The check itself: it has to see a run that crashes before it loads anything, and one that lacks a program.
	const path = "/usr/local/lib/sp-test-guard.py"
	for script, want := range map[string]string{
		"import os, signal; os.kill(os.getpid(), signal.SIGSEGV)":                                                                                  "segmentation fault",
		"import os, subprocess, sys; code = subprocess.call(['/usr/bin/simple-panel', 'guard']); os.remove('" + programs[0] + "'); sys.exit(code)": "lacks " + programs[0],
	} {
		write(t, path, script)
		_, err := guardUnderSignals(programs, "/usr/bin/python3", path)
		if t.Logf("%s: %v", script, err); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, which does not say %q", script, err, want)
		}
	}
	all := 0
	for i := range runs {
		sent, err := guardUnderSignals(programs, "/usr/bin/simple-panel", "guard")
		if err != nil {
			t.Errorf("run %d, with %d signals: %v", i, sent, err)
		}
		all += sent
	}
	if t.Logf("%d signals in %d runs, %d programs each time", all, runs, len(programs)); all < 5*runs {
		t.Error("that is too few to prove anything")
	}
}

// guardUnderSignals removes what holds the programs for the kernel and has a command load all of them again. It returns how
// many signals the command got, and an error unless it has done everything but what only works in the unit. The signal does
// nothing otherwise.
func guardUnderSignals(programs []string, command ...string) (sent int, err error) {
	pins, err := filepath.Glob(guardPins)
	if err != nil {
		return 0, err
	}
	for _, pin := range pins {
		if err := os.Remove(pin); err != nil {
			return 0, err
		}
	}
	var out strings.Builder
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	tasks := fmt.Sprintf("/proc/%d/task", cmd.Process.Pid)
	for running := true; running; {
		select {
		case err = <-ended:
			running = false
		case <-time.After(50 * time.Microsecond): // without a pause, there would be no moment for any try
			threads, _ := os.ReadDir(tasks) // it may just have ended
			for _, thread := range threads {
				if id, err := strconv.Atoi(thread.Name()); err == nil && unix.Tgkill(cmd.Process.Pid, id, unix.SIGURG) == nil {
					sent++
				}
			}
		}
	}
	// By hand, the name cannot be left to systemd. That is all that it may say.
	if cmd.ProcessState.ExitCode() != 1 || out.String() != "simple-panel: this only works in "+guardUnit+"\n" {
		return sent, fmt.Errorf("it ended with %w and said: %s", cmp.Or(err, errors.New("no error")), out.String())
	}
	if pins, err = filepath.Glob(guardPins); err != nil {
		return sent, err
	}
	for _, program := range programs {
		if !slices.Contains(pins, program) {
			return sent, fmt.Errorf("the kernel lacks %s, and nobody has said so: %s", program, out.String())
		}
	}
	return sent, nil
}

// asSiteAlways runs a script of root as a site until the test ends, and returns where its output is.
func asSiteAlways(t *testing.T, spec api.SiteSpec, name string, args ...string) (path string) {
	t.Helper()
	path = "/tmp/sp-test-" + name + ".txt"
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	cred := siteUser(t, spec)
	cmd := exec.Command("/usr/bin/python3", args...)
	cmd.Stdout, cmd.Stderr, cmd.Dir, cmd.SysProcAttr = out, out, "/", &syscall.SysProcAttr{Credential: &cred}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out.Close()
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return path
}

// checkTheNameStays has a site wait for the name all the time, while everything that keeps it is started again.
func checkTheNameStays(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	write(t, waitingPath, waitingScript)
	waiting := asSiteAlways(t, spec, "waiting", waitingPath, plymouth)
	eventually(t, "it waits", inFile(waiting, "waits"))
	still := func(after string) {
		t.Helper()
		time.Sleep(time.Second)
		if inFile(waiting, "listens")() {
			t.Fatalf("the site has the name after %s: %s", after, readOptional(waiting))
		}
	}
	for _, args := range [][]string{{"restart", agentUnit}, {"restart", guardUnit}, {"kill", "--signal=KILL", agentUnit}, {"daemon-reload"}, {"daemon-reexec"}, {"restart", guardUnit}} {
		output(t, "/usr/bin/systemctl", args...)
		still(strings.Join(args, " "))
	}
	waitActive(t, agentUnit)
	checkGuardUnit(t)
	installDeb(t, newDeb)
	still("an update")
	// By hand it can do nothing, and says so.
	if out, err := exec.Command("/usr/bin/simple-panel", "guard").CombinedOutput(); err == nil || !strings.Contains(string(out), "only works in "+guardUnit) {
		t.Errorf("by hand: %v %s", err, out)
	}
	still("a run by hand")

	// If somebody stops the unit, the site has it at once, and that is said with what helps.
	output(t, "/usr/bin/systemctl", "stop", guardUnit)
	eventually(t, "the site has it", inFile(waiting, "listens"))
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, time.Minute, "it is said", func() bool {
		got := unguarded(t)
		return len(got) == 1 && strings.HasPrefix(got[0], "name: ") && strings.Contains(got[0], "a program of the user "+spec.User.String()+" has the name")
	})
	out, _ := exec.Command("/usr/bin/simple-panel", "status").CombinedOutput()
	if !strings.Contains(string(out), "A site can learn what this server starts") || !strings.Contains(string(out), "turn that site off in the panel") {
		t.Errorf("the status: %s", out)
	}
}

// What the panel advises then: turn the site off, wait until the line has gone, and turn it on again.
func TestPackageGuardTakesTheNameBack(t *testing.T) {
	spec := installedSite(t)
	write(t, waitingPath, waitingScript)
	const heard = "/var/www/package.test/heard.txt"
	mustSetPrograms(t, spec, []string{"ear 1 python3 " + waitingPath + " " + plymouth + " >heard.txt & python3 " + waitingPath + " " + plymouth + " >second.txt & wait"})
	within(t, time.Minute, "the program waits", inFile(heard, "waits"))
	output(t, "/usr/bin/systemctl", "stop", guardUnit)
	either := func() bool {
		return inFile(heard, "listens")() || inFile("/var/www/package.test/second.txt", "listens")()
	}
	eventually(t, "it has the name", either)
	output(t, "/usr/bin/systemctl", "start", guardUnit)
	if stored := property(t, guardUnit, "NFileDescriptorStore"); stored != "0" {
		t.Errorf("%s names although the site has it", stored)
	}
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, time.Minute, "it is said", func() bool { got := unguarded(t); return len(got) == 1 && strings.HasPrefix(got[0], "name: ") })
	spec.Enabled = false
	mustApply(t, spec)
	within(t, 50*time.Second, "the line has gone", func() bool { return len(unguarded(t)) == 0 })
	checkGuardUnit(t)
	spec.Enabled = true
	mustApply(t, spec)
	within(t, time.Minute, "the program waits again", func() bool { return inFile(heard, "waits")() && !either() })
	time.Sleep(3 * time.Second)
	if n := processes(t, "python3", "--euid", spec.User.String()); either() || n != 2 {
		t.Errorf("the site has the name again, or not 2 but %d of its processes wait for it", n)
	}

	// If the unit did not run when the server started, that counts until the next start, whoever starts it since.
	output(t, "/usr/bin/systemctl", "stop", agentUnit)
	if err := os.Remove("/run/simple-panel-guard-start"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		output(t, "/usr/bin/systemctl", "restart", agentUnit)
		within(t, time.Minute, "it is said", func() bool {
			got := unguarded(t)
			return len(got) == 1 && strings.HasPrefix(got[0], "start: when the server started, "+guardUnit+" did not do its work")
		})
		output(t, "/usr/bin/systemctl", "restart", guardUnit)
	}
}

// With Plymouth installed, it has the name before the unit runs, and ends a little later. A site waits for it from the
// first moment.
func TestPackageGuardWithPlymouth(t *testing.T) {
	const site, spy = "/var/tmp/sp-test-waiting.txt", "sp-test-waiting.service"
	if _, err := os.Stat(rebootFile); err != nil {
		spec := installedSite(t)
		aptGet(t, "install", "plymouth", "plymouth-themes")
		write(t, waitingPath, waitingScript)
		write(t, "/etc/systemd/system/"+spy, "[Unit]\nDefaultDependencies=no\nAfter=sysinit.target\nBefore=cron.service "+agentUnit+"\n[Service]\nType=exec\nUser="+spec.User.String()+
			"\nExecStart=/usr/bin/python3 "+waitingPath+" "+plymouth+"\nStandardOutput=truncate:"+site+"\n[Install]\nWantedBy=basic.target\n")
		// As the image of a hoster would have it that shows a picture.
		write(t, "/etc/default/grub.d/99-sp-test.cfg", "GRUB_CMDLINE_LINUX_DEFAULT=\"$GRUB_CMDLINE_LINUX_DEFAULT splash plymouth.ignore-serial-consoles\"\n")
		output(t, "/usr/sbin/update-initramfs", "-u")
		output(t, "/usr/sbin/update-grub")
		output(t, "/usr/bin/systemctl", "daemon-reload")
		output(t, "/usr/bin/systemctl", "enable", spy)
		write(t, rebootFile, "")
		return
	}
	if err := os.Remove(rebootFile); err != nil {
		t.Fatal(err)
	}
	journal := output(t, "/usr/bin/journalctl", "--boot", "--output=short-monotonic", "--unit=plymouth-start.service", "--unit=plymouth-quit.service", "--unit="+guardUnit)
	t.Logf("%s", journal)
	// It tells systemd so once it has the name, and that is before anything of a site.
	if !strings.Contains(output(t, "/usr/bin/journalctl", "--boot", "--output=cat"), " (plymouthd).") || !strings.Contains(journal, "Started plymouth-start.service") {
		t.Fatal("Plymouth has not run, so this proves nothing")
	}
	if processes(t, "plymouthd") > 0 {
		output(t, "/usr/bin/plymouth", "quit")
		eventually(t, "Plymouth has ended", func() bool { return processes(t, "plymouthd") == 0 })
	}
	checkGuardUnit(t)
	eventually(t, "the site waits", inFile(site, "waits"))
	eventually(t, "nobody takes what systemd tells", func() bool {
		return exec.Command("/usr/bin/python3", "-c", `import socket
try: socket.socket(socket.AF_UNIX).connect("\0`+plymouth+`"); exit(1)
except ConnectionRefusedError: pass`).Run() == nil
	})
	checkGuardUnit(t)
	if got := unguarded(t); len(got) > 0 {
		t.Errorf("%q", got)
	}
	if state := property(t, spy, "ActiveState"); inFile(site, "listens")() || state != "active" {
		t.Errorf("the site has the name, or does not wait for it any more (%s): %s", state, readOptional(site))
	}
}

// processes counts the processes with a name, of all users or of those in the options.
func processes(t *testing.T, name string, options ...string) int {
	t.Helper()
	out, err := exec.Command("/usr/bin/pgrep", append(options, "--count", "--exact", name)...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); err != nil && (!ok || exit.ExitCode() != 1) { // 1: there is none
		t.Fatalf("pgrep: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}
