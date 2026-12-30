//go:build vm

package vm

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// neverRuns is never, which means something else below.
const neverRuns = never

const (
	networkUnit  = "simple-panel-network.service"
	networkRules = "/etc/simple-panel/network.nft"
	nftDropIn    = "/etc/systemd/system/nftables.service.d/simple-panel.conf"
	nft          = "/usr/sbin/nft"

	reachPath  = "/usr/local/lib/sp-test-reach.py"
	serverPath = "/usr/local/lib/sp-test-server.py"
	hammerPath = "/usr/local/lib/sp-test-hammer.py"
	appUnit    = "sp-test-app.service"
)

// serverScript is an application behind another site: it answers at port 3000 of every address, over TCP and UDP.
const serverScript = `import socket, threading, time
def tcp(f, a):
    s = socket.socket(f); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    if f == socket.AF_INET6: s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
    s.bind((a, 3000)); s.listen(500)
    while True:
        c, _ = s.accept(); c.sendall(b"hello"); c.close()
def udp(f, a):
    s = socket.socket(f, socket.SOCK_DGRAM)
    if f == socket.AF_INET6: s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
    s.bind((a, 3000))
    while True: _, a2 = s.recvfrom(9); s.sendto(b"hello", a2)
for do in tcp, udp:
    for f, a in (socket.AF_INET, "0.0.0.0"), (socket.AF_INET6, "::"): threading.Thread(target=do, args=(f, a), daemon=True).start()
time.sleep(1e9)
`

// reachScript tries one connection for each argument, such as "tcp 127.0.0.1 3000", and says how it went.
const reachScript = `import errno, socket, sys
for arg in sys.argv[1:]:
    kind, host, port = arg.split()
    s = socket.socket(socket.AF_INET6 if ":" in host else socket.AF_INET, socket.SOCK_DGRAM if kind == "udp" else socket.SOCK_STREAM); s.settimeout(4)
    try:
        s.connect((host, int(port)))
        if kind != "open": s.send(b"x"); s.recv(1)
        r = "reached"
    except OSError as e: r = "refused " + errno.errorcode.get(e.errno, "timeout")
    print(arg + ": " + r)
# A helper of its own at a port of the kernel's choice.
for f, a in (socket.AF_INET, "127.0.0.1"), (socket.AF_INET6, "::1"):
    l = socket.socket(f); l.bind((a, 0)); l.listen()
    c = socket.create_connection(l.getsockname()[:2], 4); l.accept()[0].send(b"y"); print("own " + a + ": " + c.recv(1).decode())
print("name: " + ("found" if socket.getaddrinfo("deb.debian.org", 80) else ""))
`

// hammerScript connects to 127.0.0.1:3000 without a pause, writes how often that has worked, and goes on.
const hammerScript = `import collections, os, socket, sys, time
c = collections.Counter(); said = time.monotonic()
while True:
    s = socket.socket(); s.settimeout(2)
    try: s.connect(("127.0.0.1", 3000)); c["reached"] += 1
    except OSError: c["refused"] += 1
    s.close()
    if time.monotonic() - said > 0.2:
        said = time.monotonic(); open(sys.argv[1] + ".new", "w").write("%d %d" % (c["refused"], c["reached"])); os.rename(sys.argv[1] + ".new", sys.argv[1])
`

func networkScripts(t *testing.T) {
	t.Helper()
	for path, content := range map[string]string{reachPath: reachScript, serverPath: serverScript, hammerPath: hammerScript} {
		write(t, path, content)
	}
	write(t, "/etc/systemd/system/"+appUnit, "[Unit]\nDefaultDependencies=no\nBefore=sysinit.target\n[Service]\nUser=nobody\nExecStart=/usr/bin/python3 "+serverPath+"\n[Install]\nWantedBy=sysinit.target\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "enable", "--now", appUnit)
	eventually(t, "the application answers", func() bool {
		return exec.Command("/usr/bin/python3", "-c", "import socket; socket.create_connection(('127.0.0.1', 3000)).recv(1); socket.create_connection(('::1', 3000)).recv(1)").Run() == nil
	})
}

func tableLoaded() bool {
	return exec.Command(nft, "list", "chain", "inet", "simple_panel", "output").Run() == nil
}

// checkNoNetworkRules makes sure that nothing of the rules is left, and that nftables.service works.
func checkNoNetworkRules(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(nft); err == nil && tableLoaded() {
		t.Error("the table is still there")
	}
	for _, path := range []string{networkRules, "/etc/systemd/system/" + networkUnit, "/etc/systemd/system/multi-user.target.wants/" + networkUnit, filepath.Dir(nftDropIn)} {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s is still there", path)
		}
	}
	if left, err := filepath.Glob("/etc/systemd/system/*.d/simple-panel-network.conf"); err != nil || len(left) > 0 {
		t.Errorf("%v, %v", left, err)
	}
	if state := property(t, networkUnit, "ActiveState"); state != "inactive" {
		t.Errorf("%s is %s", networkUnit, state)
	}
}

// allowing gives a site exceptions for these ports of the server, and no others.
func allowing(t *testing.T, spec api.SiteSpec, ports ...string) api.SiteSpec {
	t.Helper()
	spec.Network = api.NetworkSpec{}
	for _, port := range ports {
		spec.Network.Ports = append(spec.Network.Ports, parse(t, ident.ParsePort, port))
	}
	return spec
}

func networkProblem(t *testing.T) string {
	t.Helper()
	server, err := call[api.ServerStatus](t, api.OpServerStatus, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	return server.NetworkProblem
}

// finishedSetup has the agent think that the setup has come to its end, before which it makes no rules.
func finishedSetup(t *testing.T) {
	t.Helper()
	write(t, "/etc/simple-panel/setup.json", `{"Finished": true}`)
}

// Nobody but sites notices the rules: root, users of the owner, whoever has the number of a site without being one, and whoever
// comes from outside. The rules of others stay as they are.
func TestEverybodyElseGoesOnWithTheRules(t *testing.T) {
	a := webServer(t)
	aptGet(t, "install", "nftables", "ufw", "iputils-ping", "curl")
	needSandbox(t)
	outsideNetwork(t)
	networkScripts(t)
	output(t, "/usr/sbin/ufw", "allow", "22/tcp")
	output(t, "/usr/sbin/ufw", "--force", "enable")
	output(t, "/usr/sbin/useradd", "--uid", "20500", "--no-create-home", "stranger")
	write(t, "/root/mine.nft", "table inet mine {\n chain output {\n  type filter hook output priority 10; policy accept;\n  tcp dport 3999 counter reject\n }\n}\n")
	output(t, nft, "-f", "/root/mine.nft")
	// A computer in the private network.
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-other", "/usr/sbin/ip", "netns", "exec", outside, "/usr/bin/python3", serverPath)
	for _, address := range []string{clientIP(3), "fd00:5::2"} { // the first look below must not be faster
		eventually(t, "the other computer answers at "+address, func() bool {
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(address, "3000"), time.Second)
			if err != nil {
				return false
			}
			return conn.Close() == nil
		})
	}

	ways := "'tcp 127.0.0.1 3000' 'tcp ::1 3000' 'udp 127.0.0.1 3000' 'udp ::1 3000' 'tcp " + serverIP + " 3000' 'tcp " + serverIPv6 + " 3000' 'tcp " + clientIP(3) + " 3000' 'udp " + clientIP(3) + " 3000' 'tcp fd00:5::2 3000' " +
		"'tcp 127.0.0.1 3306' 'open 127.0.0.1 80' 'open ::1 80' 'open 127.0.0.1 22' 'tcp 127.0.0.1 3999' 'tcp 127.0.0.1 3998'"
	command := "python3 " + reachPath + " " + ways + "; ping -c1 -W2 127.0.0.1 | grep -o '1 received'; ping -c1 -W2 " + clientIP(3) + " | grep -o '1 received'; curl -s -m9 -o /dev/null -w '%{http_code}' https://deb.debian.org/; echo"
	everybody := map[string]func() string{
		"root":                      func() string { return asUser(syscall.Credential{}, command) },
		"nobody":                    func() string { return asUser(credential(t, "nobody"), command) },
		"a user with such a number": func() string { return asUser(credential(t, "stranger"), command) },
		"from outside": func() string {
			return output(t, "/usr/sbin/ip", "netns", "exec", outside, "/usr/bin/python3", "-c", `import socket
for a in "`+serverIP+`", "`+serverIPv6+`":
    for p in 22, 80, 3000, 3306:
        s = socket.socket(socket.AF_INET6 if ":" in a else socket.AF_INET); s.settimeout(1)
        try: s.connect((a, p)); print(a, p, "reached")
        except OSError as e: print(a, p, type(e).__name__)`)
		},
	}
	all := func() map[string]string {
		said := map[string]string{}
		for who, ask := range everybody {
			said[who] = ask()
		}
		// What counts packets changes by itself.
		said["the rules of others"] = regexp.MustCompile(`packets \d+ bytes \d+`).ReplaceAllString(output(t, nft, "list", "ruleset"), "")
		return said
	}
	if tableLoaded() {
		t.Fatal("the rules are there already, so this proves nothing")
	}
	before := all()
	finishedSetup(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/shell.php", shell)
	within(t, time.Minute, "nothing is wrong", func() bool { return tableLoaded() && networkProblem(t) == "" })
	after := all()
	ours := regexp.MustCompile(`(?s)table inet simple_panel \{.*?\n\}\n+`)
	if !ours.MatchString(after["the rules of others"]) {
		t.Error("our table is not among all rules")
	}
	after["the rules of others"] = ours.ReplaceAllString(after["the rules of others"], "")
	before["the rules of others"], after["the rules of others"] = strings.TrimSpace(before["the rules of others"]), strings.TrimSpace(after["the rules of others"])
	for who, said := range before {
		if said != after[who] {
			t.Errorf("%s, before:\n%s\nand with the rules:\n%s", who, said, after[who])
		}
	}
	t.Logf("nobody: %s\nfrom outside: %s", after["nobody"], after["from outside"])
	for _, want := range []string{"tcp 127.0.0.1 3000: reached", "udp ::1 3000: reached", "tcp fd00:5::2 3000: reached", "tcp 127.0.0.1 3999: refused ECONNREFUSED", "own ::1: y", "name: found", "\n200\n"} {
		if !strings.Contains(after["nobody"], want) {
			t.Errorf("nobody does not say %q, so this proves little", want)
		}
	}
	// It has noted what the site was refused, and nobody else.
	uid := siteUser(t, spec).Uid
	watching := exec.Command("/usr/bin/timeout", "8", nft, "monitor")
	said, err := watching.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := watching.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	reached := php(t, spec, command)
	if heard, err := io.ReadAll(said); err != nil || strings.Contains(string(heard), "simple_panel") {
		t.Errorf("the kernel says what it notes, and the agent would look each time: %v %s", err, heard)
	}
	_ = watching.Wait() // timeout has ended it
	if !strings.Contains(reached, "tcp 127.0.0.1 3000: refused ECONNREFUSED") || !strings.Contains(reached, "tcp 127.0.0.1 3306: reached") || !strings.Contains(reached, "own ::1: y") || !strings.Contains(reached, "\n200\n") {
		t.Errorf("the site: %s", reached)
	}
	notes := output(t, nft, "list", "set", "inet", "simple_panel", "refused4") + output(t, nft, "list", "set", "inet", "simple_panel", "refused6")
	for _, want := range []string{"127.0.0.1 . tcp . 3000", "127.0.0.1 . udp . 3000", "127.0.0.1 . tcp . 22", "127.0.0.1 . tcp . 3998", "::1 . tcp . 3000", "fd00:5::2 . tcp . 3000"} {
		if !strings.Contains(notes, fmt.Sprintf("%d . %s", uid, want)) {
			t.Errorf("it was not noted that the site was refused %s: %s", want, notes)
		}
	}
	for _, line := range regexp.MustCompile(`(\d+) \. \S+ \. (tcp|udp)`).FindAllStringSubmatch(notes, -1) {
		if line[1] != fmt.Sprint(uid) {
			t.Errorf("somebody else was noted: %s", line[0])
		}
	}
	// Whoever changes a set is heard as well.
	output(t, nft, "flush", "set", "inet", "simple_panel", "own")
	within(t, 2*time.Second, "the site is known again", func() bool {
		return strings.Contains(output(t, nft, "list", "set", "inet", "simple_panel", "own"), fmt.Sprint(uid))
	})

	// A kernel that does not take the rules: what is there goes on with those from before, there is no new site, and it is said.
	a.signal(t, syscall.SIGTERM)
	const real = "/usr/sbin/nft.real"
	if err := os.Rename(nft, real); err != nil {
		t.Fatal(err)
	}
	write(t, nft, "#!/bin/sh\necho 'Error: Could not process rule: Operation not supported' >&2\nexit 1\n")
	if err := os.Chmod(nft, 0o755); err != nil {
		t.Fatal(err)
	}
	startAgent(t)
	eventually(t, "it is said", func() bool { return strings.Contains(networkProblem(t), "Operation not supported") })
	if again := php(t, spec, command); again != reached {
		t.Errorf("without new rules: %s", again)
	}
	mustApply(t, spec)
	checkHealthy(t, spec)
	if _, err := call[struct{}](t, api.OpSiteApply, phpSpec(t, "new.test", "8.4")); err == nil || !strings.Contains(err.Error(), "the site was not created") || exists("/etc/simple-panel/sites/new.test.json")() {
		t.Errorf("a new site without rules for it: %v", err)
	}
	if err := os.Rename(real, nft); err != nil {
		t.Fatal(err)
	}
	mustApply(t, spec) // which has the agent look again
	eventually(t, "the rules are back", func() bool { return tableLoaded() && networkProblem(t) == "" })
}

// hammered returns how often a program was refused and got through.
func hammered(t *testing.T, path string) (refused, reached int) {
	t.Helper()
	if _, err := fmt.Sscan(string(readOptional(path)), &refused, &reached); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return refused, reached
}

// The server restarts with a site that may reach the application of another one and one that may not, and nftables.service with rules of the owner. A program of
// each site tries that from its first moment on, and through all that can happen to the rules.
func TestPackageNetworkOfASite(t *testing.T) {
	allowed := allowing(t, phpSpec(t, "package.test", "8.4"), "3000")
	closed := phpSpec(t, "closed.test", "8.4")
	const tries = "/tries.txt"
	paths := map[string]string{"allowed": "/var/www/package.test" + tries, "closed": "/var/www/closed.test" + tries}
	const mine = "flush ruleset\ntable inet mine {\n chain input {\n  type filter hook input priority 0; policy accept;\n }\n}\n"
	if _, err := os.Stat(rebootFile); err != nil {
		installedSite(t)
		aptGet(t, "install", "nftables", "ufw", "iputils-ping")
		needSandbox(t)
		needCron(t)
		finishedSetup(t)
		mustApply(t, closed)
		mustApply(t, allowed)
		for _, spec := range []api.SiteSpec{allowed, closed} {
			put(t, spec, "public/shell.php", shell)
			put(t, spec, "public/index.php", `<?php echo "site ", PHP_VERSION;`)
		}
		networkScripts(t)
		output(t, "/usr/bin/systemctl", "restart", agentUnit)
		eventually(t, "the closed site depends on the rules", exists("/etc/systemd/system/sp-site-"+closed.User.String()+".slice.d/simple-panel-network.conf"))
		for _, spec := range []api.SiteSpec{allowed, closed} {
			mustSetPrograms(t, spec, []string{"tries 1 exec python3 " + hammerPath + " /var/www/" + spec.Domain.String() + tries})
		}
		write(t, "/etc/nftables.conf", mine)
		output(t, "/usr/bin/systemctl", "enable", "nftables.service")
		output(t, "/usr/sbin/ufw", "allow", "22/tcp")
		write(t, rebootFile, "")
		return
	}
	if err := os.Remove(rebootFile); err != nil {
		t.Fatal(err)
	}
	for which, path := range paths {
		within(t, time.Minute, "the program of the "+which+" site tries", func() bool { return len(readOptional(path)) > 0 })
	}
	known := 0 // how often the closed site was through while nftables.service or somebody had removed all rules
	never := func(when string) {
		t.Helper()
		time.Sleep(2500 * time.Millisecond) // one attempt of the programs can take two seconds
		if refused, reached := hammered(t, paths["closed"]); reached > known || refused == 0 {
			t.Fatalf("%s: the closed site got through %d times, and not %d times", when, reached, refused)
		}
		// ufw drops a packet of others now and then while it is turned on.
		if refused, reached := hammered(t, paths["allowed"]); reached == 0 || refused > 0 && !(when == "ufw" && refused < 5) {
			t.Fatalf("%s: the site with the exception got through %d times, and not %d times", when, reached, refused)
		}
	}
	never("after the start of the server")
	checkNobodyWaitsForTheRules(t)
	if !strings.Contains(output(t, nft, "list", "tables"), "table inet mine") {
		t.Error("the rules of the owner are gone")
	}
	waitActive(t, agentUnit)

	// What a closed site reaches, from everywhere.
	networkReach := "python3 " + reachPath + " 'tcp 127.0.0.1 3000' 'tcp ::1 3000' 'udp 127.0.0.1 3000' 'tcp ::ffff:127.0.0.1 3000' 'open 127.0.0.1 22' 'open 10.1.2.3 80' 'tcp 127.0.0.1 3306' 'open 127.0.0.1 80'"
	want := "tcp 127.0.0.1 3000: refused ECONNREFUSED\ntcp ::1 3000: refused ECONNREFUSED\nudp 127.0.0.1 3000: refused EPERM\ntcp ::ffff:127.0.0.1 3000: refused ECONNREFUSED\nopen 127.0.0.1 22: refused ECONNREFUSED\nopen 10.1.2.3 80: refused ECONNREFUSED\n" +
		"tcp 127.0.0.1 3306: reached\nopen 127.0.0.1 80: reached\nown 127.0.0.1: y\nown ::1: y\nname: found\n"
	// The server has just started, and its resolver has no address for a name in the first seconds.
	within(t, time.Minute, "the server finds a name", func() bool {
		return exec.Command("/usr/bin/getent", "ahosts", "deb.debian.org").Run() == nil
	})
	outsideNetwork(t)
	key, public := newKey(t, "ola")
	applyKeys(t, closed, public)
	applyCron(t, closed, cronJobSpec(t, 1, neverRuns, networkReach))
	for where, out := range map[string]string{
		"PHP": php(t, closed, networkReach), "a cron job": string(runNow(t, closed, 1).Output), "outside of a sandbox": asSite(t, closed, networkReach),
		"SSH": func() string { out, _ := visitorOf{t, clientIP(2), closed, key}.run(networkReach); return out }(),
	} {
		if out != want {
			t.Errorf("%s: %s", where, out)
		}
	}

	// Whatever happens to the rules.
	for range 100 {
		output(t, "/usr/bin/systemctl", "reload", networkUnit)
	}
	never("100 loads")
	for _, args := range [][]string{{"reload", "nftables.service"}, {"restart", "nftables.service"}, {"stop", "nftables.service"}, {"start", "nftables.service"}, {"restart", agentUnit}, {"daemon-reexec"}} {
		output(t, "/usr/bin/systemctl", args...)
		if !tableLoaded() {
			t.Errorf("the table is gone after %v", args)
		}
	}
	// nftables.service begins with "flush ruleset", and our rules come right after that. This is the moment between.
	time.Sleep(2500 * time.Millisecond) // one attempt of the programs can take two seconds
	var refused int
	refused, known = hammered(t, paths["closed"])
	t.Logf("while nftables.service was started or stopped five times: through %d times, refused %d times", known, refused)
	if known > refused/10 { // some hundredths of a second each time
		t.Errorf("that is more than a moment")
	}
	output(t, "/usr/sbin/ufw", "--force", "enable")
	output(t, "/usr/sbin/ufw", "reload")
	never("ufw")
	for _, action := range []string{"restart", "stop"} {
		if out, err := exec.Command("/usr/bin/systemctl", action, networkUnit).CombinedOutput(); err == nil || !strings.Contains(string(out), "refused") {
			t.Errorf("%s by hand: %v %s", action, err, out)
		}
	}
	waitActive(t, agentUnit)
	time.Sleep(time.Second)
	for range 20 {
		since := time.Now()
		output(t, nft, "flush", "ruleset")
		within(t, 2*time.Second, "the agent hears that the table is gone", tableLoaded)
		t.Logf("the table was away for %s", time.Since(since))
		time.Sleep(200 * time.Millisecond)
	}
	// What is added is heard as well, and so are the sets.
	time.Sleep(10 * time.Second) // there is a limit for how often the agent does that
	output(t, nft, "insert", "rule", "inet", "simple_panel", "output", "accept", "comment", "stranger")
	within(t, 2*time.Second, "a strange rule is gone", func() bool {
		return !strings.Contains(output(t, nft, "list", "table", "inet", "simple_panel"), "stranger")
	})
	output(t, nft, "flush", "set", "inet", "simple_panel", "own")
	within(t, 2*time.Second, "the closed site is known again", func() bool {
		return strings.Contains(output(t, nft, "list", "set", "inet", "simple_panel", "own"), "elements")
	})
	// Another command has the server for a long time, such as the removal of a version of PHP. The agent cannot even begin
	// with its own renewal, and the rules come back nevertheless, also with a file that is not a good one any more.
	func() {
		busy, err := os.OpenFile("/run/simple-panel-agent.lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		within(t, time.Minute, "nobody else has the server", func() bool { return syscall.Flock(int(busy.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil })
		output(t, "/usr/bin/systemctl", "restart", agentUnit)
		time.Sleep(5 * time.Second)
		rules := readOptional(networkRules)
		for i := range 4 {
			if i == 3 {
				write(t, networkRules, "table inet simple_panel { chain output { nonsense } }\n")
			}
			output(t, nft, "flush", "ruleset")
			within(t, 2*time.Second, "the rules are back while another command has the server", tableLoaded)
			time.Sleep(500 * time.Millisecond)
		}
		if out := php(t, closed, "python3 "+reachPath+" 'tcp 127.0.0.1 3000'"); !strings.HasPrefix(out, "tcp 127.0.0.1 3000: refused ECONNREFUSED\n") {
			t.Errorf("with the last rules that have worked: %s", out)
		}
		if server, err := call[api.ServerStatus](t, api.OpServerStatus, struct{}{}); err != nil || !server.NetworkUnknown {
			t.Errorf("nobody says that the agent has not looked at the rest yet: %+v, %v", server, err)
		}
		if err := syscall.Flock(int(busy.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		within(t, time.Minute, "the file is the right one again", func() bool { return string(readOptional(networkRules)) == string(rules) })
	}()
	// systemd did not answer while it started itself again, and the agent tries that again.
	within(t, time.Minute, "nothing is wrong", func() bool { return networkProblem(t) == "" })

	checkRulesThatDoNotLoad(t, closed, visitorOf{t, clientIP(2), closed, key})
}

// checkNobodyWaitsForTheRules follows the order in which systemd starts units: a load of the rules that hangs must only hold
// back sites.
func checkNobodyWaitsForTheRules(t *testing.T) {
	t.Helper()
	after := map[string]string{} // a unit, and the one that it waits for
	for next := []string{networkUnit}; len(next) > 0; next = next[1:] {
		for unit := range strings.FieldsSeq(property(t, next[0], "Before")) {
			if _, seen := after[unit]; !seen {
				after[unit] = next[0]
				next = append(next, unit)
			}
		}
	}
	if len(after) == 0 {
		t.Error("nothing comes after the rules")
	}
	for _, unit := range []string{"ssh.service", "nginx.service", "mariadb.service", "cron.service", "ufw.service", agentUnit, "sockets.target", "timers.target", "basic.target", "network-pre.target", "network.target", "network-online.target"} {
		if because := after[unit]; because != "" {
			t.Errorf("%s waits for the rules, because of %s", unit, because)
		}
	}
}

// checkRulesThatDoNotLoad has the closed site start as after a start of the server at which the rules could not be loaded.
func checkRulesThatDoNotLoad(t *testing.T, closed api.SiteSpec, visitor visitorOf) {
	t.Helper()
	rules := readOptional(networkRules)
	output(t, "/usr/bin/systemctl", "stop", agentSock, agentUnit) // the panel would start it again
	write(t, networkRules, "table inet simple_panel { chain output { nonsense } }\n")
	if err := os.MkdirAll("/run/systemd/system/"+networkUnit+".d", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "/run/systemd/system/"+networkUnit+".d/test.conf", "[Unit]\nRefuseManualStop=no\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "stop", networkUnit)
	output(t, nft, "delete", "table", "inet", "simple_panel")
	// A load that never ends does not hold up nftables.service, for which the network of a server waits.
	if err := os.Remove(networkRules); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(networkRules, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"restart", "reload"} {
		since := time.Now()
		output(t, "/usr/bin/systemctl", action, "nftables.service")
		if took := time.Since(since); took < 8*time.Second || took > 25*time.Second { // once or twice ten seconds
			t.Errorf("%s nftables with a load that hangs: %s", action, took)
		}
	}
	if err := os.Remove(networkRules); err != nil {
		t.Fatal(err)
	}
	write(t, networkRules, "table inet simple_panel { chain output { nonsense } }\n")

	since := time.Now()
	program := programUnit(closed, "tries")
	socket := fpmUnit(closed) + ".socket"
	for _, unit := range []string{program, socket, fpmUnit(closed) + ".service"} {
		if state := property(t, unit, "ActiveState"); state != "inactive" && state != "failed" {
			t.Errorf("%s is %s without the rules", unit, state)
		}
		if out, err := exec.Command("/usr/bin/systemctl", "start", unit).CombinedOutput(); err == nil || !strings.Contains(string(out), "dependency") {
			t.Errorf("%s starts without the rules: %v %s", unit, err, out)
		}
	}
	if x, err := request("http://closed.test/index.php", nil); err != nil || x.status != 502 {
		t.Errorf("the closed site answers %d, %v", x.status, err)
	}
	if out, exit := visitor.run("echo in"); exit == 0 || !strings.Contains(out, "no session begins without the rules") {
		t.Errorf("an SSH session of the closed site without the rules: %d %s", exit, out)
	}
	time.Sleep(3 * time.Second)
	if n := strings.Count(output(t, "/usr/bin/journalctl", "--output=cat", fmt.Sprintf("--since=@%d", since.Unix())), "Failed to start "+networkUnit); n > 20 {
		t.Errorf("systemd has tried it %d times", n)
	}
	// The agent repairs all of it. The first start of the site fails, and that is not the end of it.
	fails := "/run/systemd/system/" + fpmUnit(closed) + ".service.d"
	if err := os.MkdirAll(fails, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, fails+"/test.conf", "[Unit]\nRequires=sp-test-missing.service\nAfter=sp-test-missing.service\n")
	write(t, "/run/systemd/system/sp-test-missing.service", "[Service]\nType=oneshot\nExecStart=/bin/false\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "start", agentSock, agentUnit)
	within(t, 2*time.Minute, "it is said that the site does not start", func() bool { return strings.Contains(networkProblem(t), "do not start: closed.test") })
	if state := property(t, networkUnit, "ActiveState"); state != "active" {
		t.Errorf("the rules are %s", state)
	}
	if err := os.RemoveAll(fails); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", agentUnit) // which does not forget it either
	within(t, time.Minute, "the closed site is back", func() bool {
		x, err := request("http://closed.test/index.php", nil)
		return err == nil && x.status == 200 && property(t, program, "ActiveState") == "active"
	})
	if out, _ := exec.Command("/usr/bin/simple-panel", "status").CombinedOutput(); strings.Contains(string(out), "without them no site starts") {
		t.Errorf("the site has started with the server, and was only stopped later: %s", out)
	}
	if string(readOptional(networkRules)) != string(rules) || networkProblem(t) != "" {
		t.Errorf("the rules are other ones, or %s", networkProblem(t))
	}
	if err := os.RemoveAll("/run/systemd/system/" + networkUnit + ".d"); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")

	checkRemovalWithSites(t, closed)
}

// The server starts with rules that do not load, before there is an agent that could repair them.
func TestPackageAStartWithoutTheRules(t *testing.T) {
	other, closed := phpSpec(t, "package.test", "8.4"), phpSpec(t, "closed.test", "8.4")
	if _, err := os.Stat(rebootFile); err != nil {
		installedSite(t)
		aptGet(t, "install", "nftables")
		finishedSetup(t)
		mustApply(t, closed)
		put(t, closed, "public/index.php", `<?php echo "site ", PHP_VERSION;`)
		output(t, "/usr/bin/systemctl", "restart", agentUnit)
		dropIn := "/etc/systemd/system/sp-site-" + closed.User.String() + ".slice.d/simple-panel-network.conf"
		eventually(t, "all is well", func() bool { return exists(dropIn)() && tableLoaded() && networkProblem(t) == "" })
		output(t, "/usr/bin/systemctl", "disable", "--now", agentSock, agentUnit, serveSock, serveUnit)
		write(t, networkRules, "table inet simple_panel { chain output { nonsense } }\n")
		write(t, rebootFile, "")
		return
	}
	if err := os.Remove(rebootFile); err != nil {
		t.Fatal(err)
	}
	answers := func() int {
		x, err := request("http://closed.test/index.php", nil)
		if err != nil {
			return 0
		}
		return x.status
	}
	eventually(t, "nginx answers", func() bool { return answers() != 0 })
	if status, state := answers(), property(t, networkUnit, "ActiveState"); status != 502 || state != "failed" {
		t.Errorf("the closed site answers %d, and the unit is %s", status, state)
	}
	for _, unit := range []string{"ssh.service", "nginx.service", "mariadb.service"} {
		if state := property(t, unit, "ActiveState"); state != "active" {
			t.Errorf("%s is %s", unit, state)
		}
	}
	output(t, "/usr/bin/systemctl", "enable", "--now", agentSock, serveSock, agentUnit, serveUnit)
	within(t, time.Minute, "the closed site is back", func() bool { return answers() == 200 })
	checkSite(t, other)
	says := func() bool {
		out, _ := exec.Command("/usr/bin/simple-panel", "status").CombinedOutput()
		return strings.Contains(string(out), "without them no site starts: closed.test, package.test.")
	}
	within(t, 30*time.Second, "it is said that it has waited", says)
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, 30*time.Second, "a new agent says it as well", says)
	within(t, 30*time.Second, "nothing else is wrong", func() bool { return networkProblem(t) == "" })
}

// checkRemovalWithSites removes the package: that opens nothing, and says how to open it.
func checkRemovalWithSites(t *testing.T, closed api.SiteSpec) {
	t.Helper()
	said := strings.ReplaceAll(aptGet(t, "remove", "simple-panel"), "\r", "")
	_, commands, found := strings.Cut(said, "A new installation closes them again.\n")
	if !found || !strings.Contains(said, "What these sites reach in the network stays as it is, also after a restart of the server: closed.test, package.test.") {
		t.Fatalf("the removal says %s", said)
	}
	output(t, "/usr/bin/systemctl", "restart", "nftables.service")
	reach := func() string { return php(t, closed, "python3 "+reachPath+" 'tcp 127.0.0.1 3000'") }
	if out := reach(); !strings.HasPrefix(out, "tcp 127.0.0.1 3000: refused ECONNREFUSED\nown 127.0.0.1: y\n") {
		t.Errorf("without the package: %s", out)
	}
	for line := range strings.Lines(commands) {
		if !strings.HasPrefix(line, "  ") {
			break
		}
		if out := asUser(syscall.Credential{}, line); strings.Contains(out, "exit status") {
			t.Errorf("%s: %s", line, out)
		}
	}
	if err := os.Remove(filepath.Dir(nftDropIn)); err != nil { // empty, or somebody else has something there
		t.Error(err)
	}
	checkNoNetworkRules(t)
	if out := reach(); !strings.HasPrefix(out, "tcp 127.0.0.1 3000: reached\n") {
		t.Errorf("opened by hand: %s", out)
	}

	// For the panel it is closed still, and nobody has deleted the files one by one.
	installDeb(t, newDeb)
	within(t, time.Minute, "all of it is back", func() bool {
		return property(t, networkUnit, "ActiveState") == "active" && exists(nftDropIn)() && strings.Contains(property(t, "sp-site-"+closed.User.String()+".slice", "Requires"), networkUnit) && networkProblem(t) == ""
	})
	if out := reach(); !strings.HasPrefix(out, "tcp 127.0.0.1 3000: refused ECONNREFUSED\n") {
		t.Errorf("with a new installation: %s", out)
	}
}
