//go:build vm

package vm

import (
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	listenPath = "/usr/local/lib/sp-test-listen.py"
	waysPath   = "/usr/local/lib/sp-test-ways.py"
	holdPath   = "/usr/local/lib/sp-test-hold.py"
	reusePath  = "/usr/local/lib/sp-test-reuse.py"
	crossPath  = "/usr/local/lib/sp-test-cross.py"

	hereLog, otherLog = "/tmp/sp-test-here.log", "/tmp/sp-test-other.log"

	lanIP, otherIP = "10.1.2.1", "10.1.2.3" // of this server and of another one, in a private network
	internetIP     = "203.0.113.7"          // which stands for the internet
	azureIP        = "168.63.129.16"        // where Azure tells its servers what to do, and has a name server
)

// listenScript greets whoever connects, over TCP and UDP, and writes each connection and packet to a file. An argument is a
// port, or ADDRESS@PORT for one address only.
const listenScript = `import socket, struct, sys, threading, time
log = open(sys.argv[1], "a", buffering=1)
def tcp(f, a, p):
    s = socket.socket(f); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    if f == socket.AF_INET6: s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
    if p == 40123: s.setsockopt(socket.IPPROTO_TCP, 23, 5) # TCP_FASTOPEN
    s.bind((a, p)); s.listen(500)
    def one(c):
        try:
            c.sendall(b"hello")
            while p == 3005: time.sleep(.2); c.sendall(b".") # speaks without being asked
            c.recv(9)
        except OSError: pass
        c.close()
    while True: c, _ = s.accept(); log.write("tcp %d\n" % p); threading.Thread(target=one, args=(c,), daemon=True).start()
def udp(f, a, p):
    s = socket.socket(f, socket.SOCK_DGRAM); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    if f == socket.AF_INET6:
        s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
        if "group" in sys.argv: s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_JOIN_GROUP, socket.inet_pton(f, "ff02::1:5") + struct.pack("@I", socket.if_nametoindex("sp1")))
    elif "group" in sys.argv: s.setsockopt(socket.IPPROTO_IP, socket.IP_ADD_MEMBERSHIP, socket.inet_aton("239.1.1.1") + socket.inet_aton("10.1.2.3"))
    s.bind((a, p)); known = set()
    def speak():
        while True:
            time.sleep(.2)
            for k in list(known):
                try: s.sendto(b".", k)
                except OSError: pass
    if p == 3005: threading.Thread(target=speak, daemon=True).start()
    while True:
        try: _, k = s.recvfrom(9)
        except OSError: continue
        log.write("udp %d\n" % p)
        if p == 3005: known.add(k)
        else: s.sendto(b"hello", k)
for arg in sys.argv[2:]:
    if arg == "group": continue
    a, _, p = arg.rpartition("@")
    for do in tcp, udp:
        for x in [a] if a else ["0.0.0.0", "::"]:
            threading.Thread(target=do, args=(socket.AF_INET6 if ":" in x else socket.AF_INET, x, int(p)), daemon=True).start()
time.sleep(1e9)
`

// waysScript tries each line of its input, such as "tcp 127.0.0.1 3000", and says "reached" or why not. Then come a helper
// of its own, as Chrome is one, and a name.
const waysScript = `import concurrent.futures, errno, socket, subprocess, sys
def one(kind, host, port):
    if kind == "ping": return "reached" if b" 1 received" in subprocess.run(["ping", "-c1", "-W2", host], capture_output=True).stdout else "refused"
    f, _, _, _, to = socket.getaddrinfo(host, int(port), 0, socket.SOCK_STREAM)[0]
    s = socket.socket(f, socket.SOCK_DGRAM if kind == "udp" else socket.SOCK_STREAM); s.settimeout(3)
    try:
        if kind == "udp":
            if f == socket.AF_INET: s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
            s.sendto(b"x", to); s.recvfrom(9)
        elif kind == "tfo": s.sendto(b"x", 0x20000000, to); s.recv(9)
        else:
            s.connect(to)
            if kind == "tcp": s.recv(1); s.send(b"x")
        return "reached"
    except OSError as e: return "timeout" if e.errno is None else "refused"
lines = [line.strip() for line in sys.stdin if line.strip()]
with concurrent.futures.ThreadPoolExecutor(20) as pool:
    for line, said in zip(lines, pool.map(lambda line: one(*line.split()), lines)): print(line + ": " + said)
for f, a in (socket.AF_INET, "127.0.0.1"), (socket.AF_INET6, "::1"):
    l = socket.socket(f); l.bind((a, 0)); l.listen()
    c = socket.create_connection(l.getsockname()[:2], 4); l.accept()[0].send(b"y"); print("own " + a + ": " + c.recv(1).decode())
print("name: " + ("found" if socket.getaddrinfo("deb.debian.org", 80) else ""))
`

// holdScript stays connected to port 3005 of 127.0.0.1, only listens until the other side has said something, answers each
// time, and says when that ends.
const holdScript = `import socket, sys
kind, path = sys.argv[1:]
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM if kind == "tcp" else socket.SOCK_DGRAM); s.settimeout(5)
def say(what): open(path, "w").write(what)
s.connect(("127.0.0.1", 3005)); n = 0
if kind == "udp": s.send(b"x")
try:
    while True:
        if not s.recv(9): say("ended"); break
        s.send(b"x"); n += 1; say("alive %d" % n)
except OSError as e: say("ended: %s" % e)
`

// reuseScript has a helper of a user at a port, and then a listener of root at the same one, to which the user connects from the
// same port as before. Root binds the sockets, which a site may not, and they belong to the user nevertheless.
const reuseScript = `import os, socket, struct, sys, time
uid, reset = int(sys.argv[1]), sys.argv[2] == "reset"
def sock(u):
    os.seteuid(u); s = socket.socket(); os.seteuid(0)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.settimeout(2); return s
def listen(u): l = sock(u); l.bind(("127.0.0.1", 41000)); l.listen(); return l
def talk(l):
    c = sock(uid); c.bind(("127.0.0.1", 41001))
    try:
        c.connect(("127.0.0.1", 41000)); a = l.accept()[0]; a.send(b"y"); c.recv(1); c.send(b"x"); a.recv(1); said = "reached"
        if reset: c.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
        c.close(); time.sleep(.1); a.close()
    except OSError as e: said = "refused"
    c.close(); l.close(); return said
print("its own: " + talk(listen(uid)))
if not reset: open("/proc/sys/net/ipv4/tcp_tw_reuse", "w").write("1"); time.sleep(1.2)
print("of root: " + talk(listen(0)))
`

// crossScript has a user and root connect to each other at the same moment, the one or the other first. A rule drops what
// would tell the first one that nobody listens, before the kernel takes the connection for closed.
const crossScript = `import os, socket, subprocess, sys, time
uid = int(sys.argv[1])
os.seteuid(uid); s = socket.socket(); os.seteuid(0)
s.bind(("127.0.0.1", 0)); p = s.getsockname()[1]
subprocess.run(["nft", "-f", "-"], input=b"table inet cross { chain o { type filter hook output priority -300; tcp flags & rst == rst tcp sport { 40200, %d } tcp dport { 40200, %d } drop; }; }" % (p, p), check=True)
r = socket.socket(); r.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); r.bind(("127.0.0.1", 40200))
s.setblocking(False); r.setblocking(False)
pairs = [(s, 40200), (r, p)]
for a, b in pairs if sys.argv[2] == "first" else pairs[::-1]:
    try: a.connect(("127.0.0.1", b))
    except BlockingIOError: pass
time.sleep(.3); subprocess.run(["nft", "delete", "table", "inet", "cross"], check=True); time.sleep(3)
try: s.send(b"x"); time.sleep(.3); print("reached" if r.recv(1) == b"x" else "refused")
except OSError as e: print("refused")
`

// privateNetwork puts another server into the private network, with addresses that lead there in every way.
func privateNetwork(t *testing.T) {
	t.Helper()
	outsideNetwork(t)
	for _, command := range []string{
		"addr add " + lanIP + "/24 brd + dev sp0", "-n outside addr add " + otherIP + "/24 brd + dev sp1", "-n outside addr add 10.1.2.4/24 brd + dev sp1",
		"-n outside route add default via " + lanIP, "-n outside -6 route add default via " + serverIPv6,
		"route add 239.1.1.1/32 dev sp0",
	} {
		output(t, "/usr/sbin/ip", strings.Fields(command)...)
	}
	for _, address := range []string{"172.20.0.3", "192.168.50.3", "100.64.0.9", "100.100.100.200", "169.254.169.254", azureIP, internetIP} {
		output(t, "/usr/sbin/ip", "-n", outside, "addr", "add", address+"/32", "dev", "lo")
		output(t, "/usr/sbin/ip", "route", "add", address+"/32", "via", otherIP, "src", lanIP)
	}
	// 10.1.2.3 as NAT64 and 6to4 write it, and the secrets of a cloud.
	for _, address := range []string{"64:ff9b::a01:203", "64:ff9b::a9fe:a9fe", "64:ff9b::a83f:8110", "2002:a83f:8110::1", "64:ff9b:1::5", "2002:a01:203::1", "fd00:ec2::254", "fd20:ce::254", "fec0::5", "2001:db8:7::7"} {
		output(t, "/usr/sbin/ip", "-n", outside, "addr", "add", address+"/128", "dev", "lo", "nodad")
		output(t, "/usr/sbin/ip", "route", "add", address+"/128", "via", "fd00:5::2")
	}
	for path, content := range map[string]string{listenPath: listenScript, waysPath: waysScript, holdPath: holdScript, reusePath: reuseScript, crossPath: crossScript} {
		write(t, path, content)
	}
	write(t, "/proc/sys/net/ipv4/tcp_fastopen", "1543") // for servers as well, and without a cookie
	write(t, "/proc/sys/net/ipv4/ping_group_range", "0 2147483647")
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-here", "/usr/bin/python3", listenPath, hereLog, "25", "3000", "3001", "3005", "5432", "5433", "6379", "40123", serverIP+"@3306", "::1@3306", serverIP+"@53")
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-other", "/usr/sbin/ip", "netns", "exec", outside, "/usr/bin/python3", listenPath, otherLog, "group", "53", "80", "3000", "5432", "5433")
	eventually(t, "both servers listen", func() bool {
		listening := func(args ...string) bool {
			out, err := exec.Command(args[0], args[1:]...).Output()
			return err == nil && strings.Contains(string(out), "0.0.0.0:5433 ") && strings.Contains(string(out), "[::]:5433 ")
		}
		return listening("/usr/bin/ss", "-Hltn") && listening("/usr/sbin/ip", "netns", "exec", outside, "/usr/bin/ss", "-Hltn")
	})
}

// ways are what a closed site is to reach: always, with the exceptions of the test, or never.
func ways(t *testing.T) (all []string, always, excepted map[string]bool) {
	t.Helper()
	always, excepted = map[string]bool{}, map[string]bool{}
	add := func(to map[string]bool, kinds string, targets ...string) {
		for _, target := range targets {
			for kind := range strings.FieldsSeq(kinds) {
				way := kind + " " + target
				if all = append(all, way); to != nil {
					to[way] = true
				}
			}
		}
	}
	link := regexp.MustCompile(`fe80::\S+`).FindString(output(t, "/usr/sbin/ip", "-n", outside, "-6", "addr", "show", "dev", "sp1", "scope", "link"))
	link, _, _ = strings.Cut(link, "/")
	here := []string{"127.0.0.1", "127.0.0.2", "::1", serverIP, serverIPv6, lanIP}
	for _, address := range here {
		add(excepted, "tcp udp", address+" 3000")
		add(nil, "tcp udp", address+" 3001")
		add(nil, "ping", address+" 0")
	}
	add(always, "open", "127.0.0.1 80", "::1 80", serverIP+" 80", lanIP+" 80")
	add(always, "tcp", "127.0.0.1 3306")
	add(nil, "tcp", serverIP+" 3306", "::1 3306")
	add(always, "tcp udp", serverIP+" 53")
	add(nil, "tcp", "127.0.0.1 22", "::1 22", "127.0.0.1 25", "127.0.0.1 6379", lanIP+" 5432", serverIPv6+" 5433")
	add(nil, "tcp tfo", "127.0.0.1 40123", "::1 40123", serverIP+" 40123")
	add(nil, "udp", "127.0.0.1 40123")

	add(always, "tcp udp", otherIP+" 53", internetIP+" 3000", "2001:db8:7::7 3000", clientIP(3)+" 3000")
	add(always, "ping", internetIP+" 0")
	add(always, "tcp udp", azureIP+" 53")
	add(nil, "tcp udp", azureIP+" 80")
	add(nil, "tcp", azureIP+" 3000", "::ffff:"+azureIP+" 80", "64:ff9b::a83f:8110 80", "2002:a83f:8110::1 80")
	add(nil, "ping", azureIP+" 0")
	add(excepted, "tcp udp", otherIP+" 5432", "fd00:5::2 3000", "fd00:5::2 5433", "100.64.0.9 3000", "fec0::5 3000")
	add(excepted, "ping", "fd00:5::2 0")
	add(nil, "tcp udp", otherIP+" 5433", "10.1.2.4 5432", "172.20.0.3 3000", "192.168.50.3 3000", "fec0::5 5432",
		"169.254.169.254 80", "169.254.169.254 53", "fd00:ec2::254 80", "fd00:ec2::254 53", "100.100.100.200 80", "100.100.100.200 53", "fd20:ce::254 80", link+"%sp0 3000",
		"64:ff9b::a01:203 5432", "64:ff9b::a01:203 53", "64:ff9b::a9fe:a9fe 80", "64:ff9b:1::5 80", "2002:a01:203::1 5432", "::ffff:10.1.2.3 5433")
	add(nil, "udp", "10.1.2.255 3000", "10.1.2.255 53", "239.1.1.1 3000", "239.1.1.1 53", "ff02::1:5%sp0 3000", "ff02::1:5%sp0 53")
	add(nil, "ping", otherIP+" 0")
	return all, always, excepted
}

// A closed site reaches what it needs and nothing else, from wherever its code runs, and with an exception just that. Whoever
// is not to be reached does not notice anything.
func TestWhatAClosedSiteReaches(t *testing.T) {
	a := webServer(t)
	aptGet(t, "install", "nftables", "iputils-ping", "curl")
	needSandbox(t)
	needCron(t)
	privateNetwork(t)
	key, public := newKey(t, "ola")
	spec, neighbour := openSpec(t, "closed.test", "8.4"), openSpec(t, "neighbour.test", "8.4")
	for _, s := range []api.SiteSpec{spec, neighbour} {
		mustApply(t, s)
		put(t, s, "public/shell.php", shell)
	}
	applyKeys(t, spec, public)
	ola := visitorOf{t, clientIP(2), spec, key}
	all, always, excepted := ways(t)
	command := "python3 " + waysPath + " <<'WAYS'\n" + strings.Join(all, "\n") + "\nWAYS\n"
	applyCron(t, spec, cronJobSpec(t, 1, never, "bash /var/www/closed.test/ways.sh"))
	put(t, spec, "ways.sh", command)
	mustSetPrograms(t, spec, []string{"loop 1 while :; do if [ -f go ]; then rm go; bash ways.sh >out.new 2>&1; mv out.new out.txt; fi; sleep 0.1; done"})
	from := map[string]func() string{
		"PHP":        func() string { return php(t, spec, command) },
		"a cron job": func() string { return string(runNow(t, spec, 1).Output) },
		"a program": func() string {
			asSite(t, spec, "cd /var/www/closed.test; rm -f out.txt; touch go")
			within(t, time.Minute, "the program has tried it", exists("/var/www/closed.test/out.txt"))
			return string(readOptional("/var/www/closed.test/out.txt"))
		},
		"SSH":               func() string { out, _ := ola.run("bash ways.sh"); return out },
		"without a sandbox": func() string { return asSite(t, spec, command) },
	}
	// The sandboxes keep each site from link-local addresses and from the secrets of a cloud, also an open one.
	denied := regexp.MustCompile(`(?m)^\w+ (169\.254\.169\.254|fd00:ec2::254|fe80::\S+|ff02::\S+) .*\n`)
	check := func(who, said string, may ...map[string]bool) {
		t.Helper()
		var want strings.Builder
		for _, way := range all {
			answer := "refused"
			for _, set := range may {
				if set == nil || set[way] {
					answer = "reached"
				}
			}
			fmt.Fprintf(&want, "%s: %s\n", way, answer)
		}
		want.WriteString("own 127.0.0.1: y\nown ::1: y\nname: found\n")
		wanted := want.String()
		if strings.HasPrefix(who, "an open site from ") {
			said, wanted = denied.ReplaceAllString(said, ""), denied.ReplaceAllString(wanted, "")
		} else if strings.Contains(who, "from ") {
			// The sandboxes also drop the answer that ends a connection there at once.
			said = denied.ReplaceAllStringFunc(said, func(line string) string { return strings.Replace(line, "timeout", "refused", 1) })
		}
		if said == wanted {
			return
		}
		saidLines, wantLines := strings.Split(said, "\n"), strings.Split(wanted, "\n")
		for i, line := range wantLines {
			if i >= len(saidLines) || saidLines[i] != line {
				t.Errorf("%s: want %q", who, line)
				if i < len(saidLines) {
					t.Logf("got %q", saidLines[i])
				}
			}
		}
	}

	// Each way works, or the rest proves nothing.
	check("root", asUser(syscall.Credential{}, command), nil)
	for who, ask := range from {
		check("an open site from "+who, ask(), nil)
	}
	notes := output(t, nft, "list", "tables")
	if strings.Contains(notes, "simple_panel") {
		t.Fatal("there are rules before a site is closed and before the setup has ended")
	}

	// Connections from before. Nothing has followed connections until now.
	held := map[string]string{}
	hold := func(when string) {
		t.Helper()
		for _, kind := range []string{"tcp", "udp"} {
			path := "/var/www/closed.test/" + strings.ReplaceAll(when, " ", "-") + "-" + kind
			held[when+", "+kind] = path
			asSiteAlways(t, spec, strings.ReplaceAll(when, " ", "-")+"-"+kind, holdPath, kind, path)
			eventually(t, "it is connected over "+kind, func() bool { return strings.HasPrefix(string(readOptional(path)), "alive") })
		}
	}
	checkEnded := func() {
		t.Helper()
		for what, path := range held {
			if !becomes(5*time.Second, func() bool { return strings.HasPrefix(string(readOptional(path)), "ended") }) {
				t.Errorf("a connection from %s goes on: %s", what, readOptional(path))
			} else {
				t.Logf("%s: %s", what, readOptional(path))
			}
		}
		clear(held)
	}
	hold("before the closing")

	closed := spec
	closed.Network.Closed = true
	mustApply(t, closed)
	checkEnded()
	// Somebody has emptied what binds the site to the rules. Applying its settings repairs it.
	slice := "sp-site-" + spec.User.String() + ".slice"
	write(t, "/etc/systemd/system/"+slice+".d/simple-panel-network.conf", "")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	if needs := property(t, slice, "Requires"); strings.Contains(needs, networkUnit) {
		t.Errorf("the slice still needs the rules, so this proves nothing: %s", needs)
	}
	mustApply(t, closed)
	if needs := property(t, slice, "Requires"); !strings.Contains(needs, networkUnit) {
		t.Errorf("the slice needs %s", needs)
	}
	before := readOptional(hereLog)
	for who, ask := range from {
		check("the closed site from "+who, ask(), always)
	}
	for line := range strings.Lines(strings.TrimPrefix(string(readOptional(hereLog)), string(before))) {
		if line != "tcp 53\n" && line != "udp 53\n" {
			t.Errorf("a program of root on this server has seen the site: %s", line)
		}
	}
	check("the open neighbour", asSite(t, neighbour, command), nil)
	checkHealthy(t, closed)
	checkTunnels(t, ola)
	checkSSHOpenedByHand(t, ola)
	for _, way := range [][2]string{{otherIP, lanIP}, {"fd00:5::2", serverIPv6}} {
		cmd := sshClient(t, way[0], spec.User.String()+"@"+way[1], proof{key: key}, "echo in")
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != "in\n" {
			t.Errorf("somebody from the private network over SSH: %v %s", err, out)
		}
	}

	// With exceptions, and only for this site.
	port := func(n string) ident.Port { return parse(t, ident.ParsePort, n) }
	database, application := port("5432"), port("3000")
	allowed := closed
	allowed.Network.Ports = []ident.Port{port("3000")}
	allowed.Network.Networks = []api.NetworkAccess{
		{Network: netip.MustParsePrefix(otherIP + "/32"), Port: &database}, {Network: netip.MustParsePrefix("fec0::5/128"), Port: &application},
		// With addresses in them at which clouds hand out secrets.
		{Network: netip.MustParsePrefix("100.64.0.0/10")}, {Network: netip.MustParsePrefix("fd00::/8")},
		{Network: netip.MustParsePrefix("fd00:5::2/128"), Port: &database}, // which the one before has already
	}
	mustApply(t, allowed)
	closedNeighbour := neighbour
	closedNeighbour.Network.Closed = true
	mustApply(t, closedNeighbour)
	for who, ask := range from {
		check("the site with exceptions from "+who, ask(), always, excepted)
	}
	check("the neighbour without", asSite(t, neighbour, command), always)
	mustApply(t, closed)
	check("the site whose exceptions are gone", asSite(t, spec, command), always)

	checkProxySite(t)
	uid := fmt.Sprint(siteUser(t, spec).Uid)
	for _, how := range []string{"reset", "ended"} {
		if out := output(t, "/usr/bin/python3", reusePath, "65534", how); out != "its own: reached\nof root: reached\n" {
			t.Fatalf("the ports that are used again (%s) prove nothing: %s", how, out)
		}
		if out := output(t, "/usr/bin/python3", reusePath, uid, how); out != "its own: reached\nof root: refused\n" {
			t.Errorf("a port that is used again (%s): %s", how, out)
		}
	}
	for _, order := range []string{"first", "second"} {
		if out := output(t, "/usr/bin/python3", crossPath, "65534", order); out != "reached\n" {
			t.Fatalf("connecting at the same moment (%s) proves nothing: %s", order, out)
		}
		if out := output(t, "/usr/bin/python3", crossPath, uid, order); out != "refused\n" {
			t.Errorf("connecting at the same moment (%s): %s", order, out)
		}
	}

	// What has slipped through while there were no rules ends once they are back, whether the kernel follows connections
	// meanwhile or not. The agent would bring them back at once.
	a.signal(t, syscall.SIGTERM)
	for _, follows := range []string{"", "table inet follows { chain o { type filter hook output priority 0; ct state new counter; }; }\n"} {
		write(t, "/root/follows.nft", follows)
		output(t, nft, "-f", "/root/follows.nft")
		output(t, nft, "delete", "table", "inet", "simple_panel")
		hold(fmt.Sprintf("the moment without rules %d", len(follows)))
		output(t, "/usr/bin/systemctl", "reload", networkUnit)
		checkEnded()
	}
	output(t, nft, "delete", "table", "inet", "follows")
	a = startAgent(t)

	// Another range of ports of the kernel. The agent looks every ten seconds once the setup is done.
	finishedSetup(t)
	mustApply(t, closed)
	write(t, "/proc/sys/net/ipv4/ip_local_port_range", "10240 20000")
	within(t, 30*time.Second, "its helpers work in the new range", func() bool {
		return strings.Contains(asSite(t, spec, "python3 "+waysPath+" </dev/null"), "own 127.0.0.1: y\nown ::1: y\n")
	})
	write(t, "/proc/sys/net/ipv4/ip_local_port_range", "32768 60999")

	// Opened again, it reaches everything, and nothing depends on the rules.
	mustApply(t, spec)
	mustApply(t, neighbour)
	check("an open site from PHP, which was closed before", php(t, spec, command), nil)
	checkHealthy(t, spec)
	a.signal(t, syscall.SIGTERM) // it would hear that somebody changes the rules
	checkNotedIsRefused(t, spec, all, always, command)
	startAgent(t)
	mustApply(t, closed)
	mustDelete(t, closed)
	if rules := string(readOptional(networkRules)); becomes(20*time.Second, func() bool { return !strings.Contains(string(readOptional(networkRules)), "closed.test") }) == false {
		t.Errorf("the rules still have the site: %s", rules)
	}
}

// checkNotedIsRefused has an open site go all ways, and compares what was noted with what a closed one was refused.
func checkNotedIsRefused(t *testing.T, spec api.SiteSpec, all []string, always map[string]bool, command string) {
	t.Helper()
	// There are more ways than the lists have room for, so the same rules get more of it.
	rules := string(readOptional(networkRules))
	roomy := strings.NewReplacer("burst 20 packets", "burst 1000 packets", "burst 5 packets", "burst 1000 packets").Replace(rules)
	if roomy == rules || strings.Contains(rules, "reject") {
		t.Fatalf("these are not the rules with all sites open: %s", rules)
	}
	write(t, "/root/roomy.nft", "table inet simple_panel\ndelete table inet simple_panel\n"+roomy)
	output(t, nft, "-f", "/root/roomy.nft")
	defer output(t, "/usr/bin/systemctl", "reload", networkUnit)
	asSite(t, spec, command)
	uid := siteUser(t, spec).Uid
	noted := map[string]bool{}
	for _, set := range []string{"seen4", "seen6"} {
		for _, element := range regexp.MustCompile(fmt.Sprintf(`%d \. (\S+) \. (\S+) \. (\d+) `, uid)).FindAllStringSubmatch(output(t, nft, "list", "set", "inet", "simple_panel", set), -1) {
			noted[strings.Join(element[1:], " ")] = true
		}
	}
	of := func(way string) string {
		words := strings.Fields(way)
		address, kind := netip.MustParseAddr(words[1]).WithZone("").Unmap(), "tcp"
		switch {
		case words[0] == "udp":
			kind = "udp"
		case words[0] == "ping" && address.Is6():
			kind = "ipv6-icmp"
		case words[0] == "ping":
			kind = "icmp"
		}
		return address.String() + " " + kind + " " + words[2]
	}
	for _, way := range all {
		if noted[of(way)] == always[way] {
			t.Errorf("%s: a closed site reaches it: %t, and of an open one it was noted: %t", way, always[way], noted[of(way)])
		}
	}
	for _, way := range all { // what is left are its own helpers
		delete(noted, of(way))
	}
	for what := range noted {
		if !regexp.MustCompile(`^(127\.0\.0\.1|::1) tcp [3-6]\d{4}$`).MatchString(what) {
			t.Errorf("%s was noted, and it is not known whether a closed site reaches it", what)
		}
	}
}

// checkProxySite looks at a site that forwards to an application on this server: its deployment may ask that one.
func checkProxySite(t *testing.T) {
	t.Helper()
	spec := openSpec(t, "app.test", "8.4")
	target := parse(t, ident.ParseProxyTarget, "http://127.0.0.1:3001")
	spec.Kind, spec.PHP, spec.Proxy, spec.PublicDir = api.KindProxy, nil, &target, ident.PublicDir{}
	spec.Network.Closed = true
	mustApply(t, spec)
	said := asSite(t, spec, "printf 'tcp 127.0.0.1 3001\\nudp 127.0.0.1 3001\\ntcp ::1 3001\\ntcp 127.0.0.1 3000\\ntcp "+serverIP+" 3001\\n' | python3 "+waysPath)
	if want := "tcp 127.0.0.1 3001: reached\nudp 127.0.0.1 3001: refused\ntcp ::1 3001: refused\ntcp 127.0.0.1 3000: refused\ntcp " + serverIP + " 3001: refused\n"; !strings.HasPrefix(said, want) {
		t.Errorf("a proxy site: %s", said)
	}
	target = parse(t, ident.ParseProxyTarget, "http://localhost:3001")
	mustApply(t, spec)
	said = asSite(t, spec, "printf 'tcp 127.0.0.1 3001\\ntcp ::1 3001\\nudp ::1 3001\\ntcp ::1 3000\\ntcp "+serverIPv6+" 3001\\n' | python3 "+waysPath)
	if want := "tcp 127.0.0.1 3001: reached\ntcp ::1 3001: reached\nudp ::1 3001: refused\ntcp ::1 3000: refused\ntcp " + serverIPv6 + " 3001: refused\n"; !strings.HasPrefix(said, want) {
		t.Errorf("a proxy site to localhost: %s", said)
	}
	mustDelete(t, spec)
}

// checkSSHOpenedByHand has an administrator who lets everybody forward everything. What sshd connects to belongs to the user
// of the site nevertheless.
func checkSSHOpenedByHand(t *testing.T, ola visitorOf) {
	t.Helper()
	const rules = "/etc/ssh/sshd_config.d/00-test.conf"
	write(t, rules, "Match User sp_*\n    AllowTcpForwarding yes\n    PermitOpen any\n")
	restart := func() {
		output(t, "/usr/bin/systemctl", "restart", "ssh.service")
		eventually(t, "sshd is back", func() bool { return reachesHere(22) })
	}
	restart()
	if out, _ := ola.run("", "-W", internetIP+":3000"); !strings.HasPrefix(out, "hello") {
		t.Errorf("nothing is forwarded, so this proves nothing: %q", out)
	}
	for _, target := range []string{"127.0.0.1:3000", "[::1]:3000", serverIP + ":3001", "127.0.0.1:22", otherIP + ":5432", "[fd00:5::2]:3000", "localhost:40123"} {
		if out, _ := ola.run("", "-W", target); strings.Contains(out, "hello") || strings.Contains(out, "SSH-2.0") {
			t.Errorf("sshd forwards the site to %s: %q", target, out)
		}
	}
	// The same through a listener and a proxy of the client.
	for i, options := range [][]string{{"-L", "3610:127.0.0.1:3000"}, {"-D", "3611"}} {
		tunnel, _, _ := ola.start("", append([]string{"-N"}, options...)...)
		eventually(t, "the client listens", func() bool {
			return strings.Contains(output(t, "/usr/sbin/ip", "netns", "exec", outside, "ss", "-tln"), fmt.Sprintf("127.0.0.1:%d ", 3610+i))
		})
		ask := func(url string) string {
			args := []string{"netns", "exec", outside, "curl", "-sS", "--http0.9", "--max-time", "5", url}
			if i == 1 {
				args = append(args, "--proxy", "socks5h://127.0.0.1:3611")
			}
			out, _ := exec.Command("/usr/sbin/ip", args...).CombinedOutput()
			return string(out)
		}
		if i == 0 {
			if out := ask("http://127.0.0.1:3610/"); strings.Contains(out, "hello") {
				t.Errorf("through -L: %q", out)
			}
		} else {
			if out := ask("http://" + internetIP + ":3000/"); !strings.Contains(out, "hello") {
				t.Errorf("-D forwards nothing, so this proves nothing: %q", out)
			}
			for _, target := range []string{"127.0.0.1:3000", otherIP + ":5432"} {
				if out := ask("http://" + target + "/"); strings.Contains(out, "hello") {
					t.Errorf("through -D to %s: %q", target, out)
				}
			}
		}
		tunnel.Process.Kill()
		tunnel.Wait()
	}
	if err := os.Remove(rules); err != nil {
		t.Fatal(err)
	}
	restart()
}

// With a full disk nothing can be written, and a site can be neither closed nor opened. It then is as before, and that is
// said. Once there is room again, all of it works.
func TestAFullDiskWhileASiteIsClosed(t *testing.T) {
	a := webServer(t)
	aptGet(t, "install", "nftables")
	networkScripts(t)
	finishedSetup(t)
	open := openSpec(t, "a.test", "8.4")
	closed := open
	closed.Network.Closed = true
	mustApply(t, open)
	put(t, open, "public/index.php", "<?php echo 'runs';")
	const fill = "/var/tmp/sp-test-fill"
	full := func(do func()) {
		t.Helper()
		defer func() {
			if err := os.Remove(fill); err != nil {
				t.Fatal(err)
			}
		}()
		// The first one is quick, and the second one takes what is left.
		asUser(syscall.Credential{}, "fallocate -l $(( $(df --output=avail -B1 / | tail -1) - 50000000 )) "+fill+"; cat /dev/zero >>"+fill)
		if free := strings.TrimSpace(asUser(syscall.Credential{}, "df --output=avail / | tail -1")); free != "0" {
			t.Fatalf("%s KB are free", free)
		}
		do()
	}
	reaches := func(want bool) {
		t.Helper()
		if out := asSite(t, open, "python3 "+reachPath+" 'tcp 127.0.0.1 3000'"); strings.HasPrefix(out, "tcp 127.0.0.1 3000: reached\n") != want {
			t.Errorf("want %t: %s", want, out)
		}
		if a := get(t, "http://a.test/"); a.body != "runs" {
			t.Errorf("the site: %d %s", a.status, a.body)
		}
	}
	change := func(to api.SiteSpec) error {
		t.Helper()
		_, err := call[struct{}](t, api.OpSiteApply, api.SiteApply{SiteSpec: to})
		return err
	}
	isClosed := func() bool {
		return strings.Contains(string(readOptional("/etc/simple-panel/sites/a.test.json")), `"Closed": true`)
	}
	reaches(true)
	full(func() {
		if err := change(closed); err == nil || !strings.Contains(err.Error(), "no space left") && !strings.Contains(err.Error(), "disk of the server is full") {
			t.Errorf("it was closed: %v\n%s", err, a.logged())
		} else {
			t.Log(err)
		}
		if reaches(true); isClosed() {
			t.Error("the record says that it is closed")
		}
	})
	mustApply(t, closed)
	reaches(false)
	full(func() {
		if err := change(open); err == nil {
			t.Error("it was opened")
		} else {
			t.Log(err)
		}
		if reaches(false); !isClosed() {
			t.Error("the record says that it is open")
		}
	})
	within(t, time.Minute, "nothing is wrong", func() bool { return networkProblem(t) == "" })
	checkHealthy(t, closed)
	mustApply(t, open)
	reaches(true)
}
