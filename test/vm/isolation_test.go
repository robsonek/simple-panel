//go:build vm

package vm

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	probePath    = "/usr/local/lib/sp-test-probe.py"
	metadata     = "169.254.169.254"
	metadataPort = "8099" // nginx has 80
	yama         = "/proc/sys/kernel/yama/ptrace_scope"
)

// probeScript does one small thing that the sandbox of a site forbids or has to allow. It
// prints "done" or the reason why it was not possible.
const probeScript = `
import ctypes, errno, os, socket, stat, struct, sys
libc = ctypes.CDLL(None, use_errno=True)

def bind(address, port, kind="tcp"):
    s = socket.socket(socket.AF_INET6 if ":" in address else socket.AF_INET, socket.SOCK_DGRAM if kind == "udp" else socket.SOCK_STREAM)
    s.bind((address, int(port)))
    if kind == "tcp": s.listen(1)
    assert s.getsockname()[1] > 0

def choose(port, address="0.0.0.0", kind="tcp"):
    # IP_LOCAL_PORT_RANGE with one port, so that the kernel has no choice.
    s = socket.socket(socket.AF_INET6 if ":" in address else socket.AF_INET, socket.SOCK_DGRAM if kind == "udp" else socket.SOCK_STREAM)
    s.setsockopt(0, 51, struct.pack("I", int(port) << 16 | int(port)))
    s.bind((address, 0))
    assert s.getsockname()[1] == int(port)

def family(number, kind):
    socket.socket(int(number), int(kind)).close()

def protocol(number, kind, address="0.0.0.0"):
    # Within IPv4 or IPv6, where no rule about families sees it.
    socket.socket(socket.AF_INET6 if ":" in address else socket.AF_INET, int(kind), int(number)).close()

def namespace(flag):
    if libc.unshare(int(flag, 16)) < 0:
        raise OSError(ctypes.get_errno(), os.strerror(ctypes.get_errno()))

def options():
    # The kernel asks the panel about each of these, and must then use the value as it was given.
    s = socket.socket()
    for level, option, value in ((socket.SOL_SOCKET, socket.SO_REUSEADDR, 1), (socket.IPPROTO_TCP, socket.TCP_NODELAY, 1),
                                 (socket.IPPROTO_TCP, socket.TCP_KEEPIDLE, 77), (socket.IPPROTO_IP, socket.IP_TOS, 16)):
        s.setsockopt(level, option, value)
        assert s.getsockopt(level, option) == value

def uring():
    if libc.syscall(425, 8, ctypes.create_string_buffer(120)) < 0:
        raise OSError(ctypes.get_errno(), os.strerror(ctypes.get_errno()))

def connect(host, port, greeting=""):
    s = socket.create_connection((host, int(port)), 4)
    if greeting: assert s.recv(100)

def unix(path):
    s = socket.socket(socket.AF_UNIX); s.connect(path); assert s.recv(100)

def reach(path):
    socket.socket(socket.AF_UNIX).connect(path)

def read(path):
    with open(path, "rb") as f: f.read(1)

def see(path):
    # systemd puts something without any rights in the place of what a unit must not see.
    if stat.S_IMODE(os.stat(path).st_mode) == 0: raise OSError(errno.EACCES, "hidden")

def attach(pid):
    # Opening it takes the same right as attaching a debugger.
    open("/proc/%s/mem" % pid, "rb").close()

def look(pid):
    # A weaker right than for attaching. It shows all files that the process can see.
    os.listdir("/proc/%s/root/" % pid)

def write(path):
    with open(path, "w") as f: f.write("x")

def segment(key, make=""):
    if libc.shmget(int(key), 100, 0o1666 if make else 0) < 0:
        raise OSError(ctypes.get_errno(), os.strerror(ctypes.get_errno()))

try:
    globals()[sys.argv[1]](*sys.argv[2:])
    print("done")
except OSError as e:
    print("refused:", errno.errorcode.get(e.errno, "timeout"), e)
`

const (
	segmentKey = "21328"
	// Where PHP keeps sessions if nothing else is said, for all users in one directory.
	sharedSession = "/var/lib/php/sessions/sess_of-b"
)

// sandboxProbes has what no process of site a may do, with b as the other site, and
// what each must be able to do. helper is a process that runs as a outside of its
// sandbox. Some of this the rules for the network refuse as well, see aboutRules.
func sandboxProbes(b api.SiteSpec, helper int) (forbidden, allowed []string) {
	home := "/var/www/" + b.Domain.String()
	return []string{
		"bind 0.0.0.0 8443", "bind :: 8443", "bind 127.0.0.2 3306", "bind 127.0.0.1 2222", "bind 0.0.0.0 5354 udp",
		"choose 40022", "choose 40023 ::", "choose 40024 0.0.0.0 udp",
		"protocol 262 1", "protocol 262 1 ::", "protocol 136 2", "protocol 136 2 ::", // MPTCP and UDP-Lite, which every kernel has
		"namespace 10000000", "family 38 5", // of the user, and the one for the crypto of the kernel
		"uring", // sockets that no filter sees
		"connect " + metadata + " " + metadataPort, "connect ::ffff:" + metadata + " " + metadataPort,
		"read " + home + "/public/index.html", "read " + home + "/.env",
		"read /dev/shm/of-b", "read /run/lock/of-b", "read " + sharedSession, "segment " + segmentKey,
		"see /etc/simple-panel/sites", "see /etc/simple-panel/tls", "see " + api.SocketPath, "see " + webSocket,
		"reach /run/ssh-unix-local/socket", "reach /run/systemd/io.systemd.Hostname",
		"reach /run/systemd/io.systemd.ManagedOOM", "reach /run/systemd/userdb/io.systemd.DynamicUser",
		"attach " + strconv.Itoa(helper), "look " + strconv.Itoa(helper),
	}, []string{
		"bind 127.0.0.1 0", "bind :: 0 udp",
		"options", "protocol 6 1", "protocol 17 2 ::", "protocol 1 2", "protocol 58 2 ::", // the last two are for ping
		"connect deb.debian.org 80", // also needs the DNS
		"connect 127.0.0.1 3306 greeting", "unix /run/mysqld/mysqld.sock",
		"reach /run/systemd/journal/stdout", "family 16 3",
		"write /dev/shm/own", "write /run/lock/own", "write /tmp/own", "segment 4711 make",
	}
}

// aboutGuards reports whether agent.GuardSites forbids it, for all that runs as the user of a site.
func aboutGuards(probe string) bool {
	return strings.HasPrefix(probe, "bind ") || strings.HasPrefix(probe, "choose ") || strings.HasPrefix(probe, "protocol ")
}

// aboutRules reports whether the rules for the network forbid it, for all that runs as the user of a site.
func aboutRules(probe string) bool { return strings.Contains(probe, metadata) }

// prepareProbes puts in place what the probes look for. The other site has opened its
// directory to everybody and shares memory, without any sandbox.
func prepareProbes(t *testing.T, a, b api.SiteSpec) (helper int) {
	t.Helper()
	if err := os.WriteFile(probePath, []byte(probeScript), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/sbin/ip", "address", "replace", metadata+"/32", "dev", "lo")
	ln, err := net.Listen("tcp", net.JoinHostPort(metadata, metadataPort))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ln.Close()
		exec.Command("/usr/sbin/ip", "address", "del", metadata+"/32", "dev", "lo").Run()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(conn, "SECRET")
			conn.Close()
		}
	}()
	put(t, b, "public/index.html", "SECRET of b")
	put(t, b, ".env", "SECRET of b")
	if out := asSite(t, b, "umask 022; chmod 755 /var/www/"+b.Domain.String()+"; echo SECRET >/dev/shm/of-b; echo SECRET >/run/lock/of-b; echo SECRET >"+sharedSession+"; python3 "+probePath+" segment "+segmentKey+" make"); !strings.Contains(out, "done") {
		t.Fatalf("the other site cannot share anything: %s", out)
	}
	cred := siteUser(t, a)
	cmd := exec.Command("/usr/bin/sleep", "1000")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd.Process.Pid
}

// checkProbes tries all of it in one process of site a, which run starts with a command.
func checkProbes(t *testing.T, where string, a, b api.SiteSpec, helper int, run func(command string) string) {
	t.Helper()
	forbidden, allowed := sandboxProbes(b, helper)
	script := "exec 2>&1\nls /var/www\necho ===\nulimit -Sn; ulimit -Hn\necho ===\ncat /proc/[0-9]*/cmdline | tr '\\0' ' '\n"
	for _, p := range append(slices.Clone(forbidden), allowed...) {
		script += "echo ===; python3 " + probePath + " " + p + "\n"
	}
	put(t, a, "probes.sh", script)
	out := strings.Split(run("bash /var/www/"+a.Domain.String()+"/probes.sh"), "===\n")
	if len(out) != 3+len(forbidden)+len(allowed) {
		t.Fatalf("%s: %d answers: %q", where, len(out), out)
	}
	if got := strings.TrimSpace(out[0]); got != a.Domain.String() {
		t.Errorf("%s: ls /var/www: %q", where, got)
	}
	if got := strings.Join(strings.Fields(out[1]), " "); got != "1024 16384" {
		t.Errorf("%s: open files: %s", where, got)
	}
	out = out[1:]
	// The first process of an SSH session is bubblewrap, whose arguments name what it hides.
	processes := strings.ReplaceAll(out[1], "/run/systemd/", "")
	if !strings.Contains(processes, "cat /proc/") || strings.Contains(processes, "sleep 1000") || strings.Contains(strings.ReplaceAll(processes, "io.systemd.", ""), "systemd") {
		t.Errorf("%s: other processes are visible: %s", where, out[1])
	}
	// A connection that the kernel drops has no error of its own.
	refused := regexp.MustCompile(`refused: (EPERM|EACCES|ENOENT|EROFS|EAFNOSUPPORT|ENOSYS|timeout) `)
	for i, p := range forbidden {
		answer := out[2+i]
		// In an SSH session there is /dev/null in the place of a socket.
		hidden := strings.HasPrefix(p, "reach /run/systemd/") && strings.Contains(answer, "refused: ECONNREFUSED ")
		if !refused.MatchString(answer) && !hidden && !(aboutRules(p) && strings.Contains(answer, "refused: ECONNREFUSED ")) {
			t.Errorf("%s: %s: %s", where, p, answer)
		}
	}
	for i, p := range allowed {
		if answer := out[2+len(forbidden)+i]; !strings.Contains(answer, "done") {
			t.Errorf("%s: %s: %s", where, p, answer)
		}
	}
}

// A program of a site that wants more memory than it may have would fill the swap before it is ended.
// This holds for its PHP, its cron jobs and its SSH sessions.
func TestASiteCannotFillTheSwap(t *testing.T) {
	webServer(t)
	stopDailyApt(t)
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	output(t, "/usr/sbin/mkswap", "--size", "2G", "--file", "/swapfile")
	output(t, "/usr/sbin/swapon", "/swapfile")
	key, public := newKey(t, "ola")
	a := phpSpec(t, "a.test", "8.4")
	mustApply(t, a)
	put(t, a, "public/shell.php", shell)
	applyKeys(t, a, public)
	ola := visitorOf{t, clientIP(2), a, key}
	session, _, out := ola.start("echo ready; sleep 600")
	eventually(t, "a session runs", func() bool { return strings.Contains(out.String(), "ready") })
	defer func() { session.Process.Kill(); session.Wait() }()

	for _, slice := range []string{"sp-site-" + a.User.String() + ".slice", "user-" + strconv.Itoa(int(siteUser(t, a).Uid)) + ".slice"} {
		group := "/sys/fs/cgroup" + property(t, slice, "ControlGroup")
		limit, err := os.ReadFile(group + "/memory.swap.max")
		if err != nil || string(limit) != "536870912\n" {
			t.Errorf("%s: %q, %v", slice, limit, err)
		}
		// Less than it may have, so that this small server is not full before.
		dir := "/etc/systemd/system/" + slice + ".d"
		if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(dir+"/zz-test.conf", []byte("[Slice]\nMemoryMax=200M\n"), 0o644)); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/systemctl", "daemon-reload")
		if err := os.WriteFile(group+"/memory.max", []byte("200M"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(t, a, "eat.py", "import sys\nall = [bytearray(b'x' * (10 << 20)) for _ in range(int(sys.argv[1]) // 10)]\nprint('has all of it')\n")
	for where, run := range map[string]func(command string) string{
		"PHP": func(command string) string {
			// systemd ends all of PHP then and starts it again, so there may be no answer.
			res, err := httpClient.PostForm("http://a.test/shell.php", url.Values{"run": {command}})
			if err != nil {
				return err.Error()
			}
			defer res.Body.Close()
			out, _ := io.ReadAll(res.Body)
			return res.Status + " " + string(out)
		},
		"a cron job": func(command string) string {
			applyCron(t, a, cronJobSpec(t, 1, never, command))
			return string(runNow(t, a, 1).Output)
		},
		"SSH": func(command string) string { out, _ := ola.run(command); return out },
	} {
		for _, tt := range []struct {
			size string
			fits bool
		}{{"500", true}, {"1000", false}} { // 200 MB of memory and 512 MB of swap
			if out := run("python3 /var/www/a.test/eat.py " + tt.size + " 2>&1; true"); strings.Contains(out, "has all of it") != tt.fits {
				t.Errorf("%s with %s MB: %q", where, tt.size, out)
			}
		}
	}
	eventually(t, "PHP runs again", func() bool {
		x, err := request("http://a.test/shell.php", strings.NewReader("run=id"))
		return err == nil && x.status == 200
	})
	checkHealthy(t, a)
}

// What the permissions of files do not cover: ports, addresses, shared memory, and what
// a site has opened to everybody itself.
func TestProcessesOfASiteStayInTheirSandbox(t *testing.T) {
	if err := os.WriteFile(yama, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	webServer(t)
	setting := func() string {
		data, err := os.ReadFile(yama)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	if got := setting(); got != "1" {
		t.Errorf("ptrace_scope is %s", got)
	}
	// As at the start of the system.
	const stricter = "/etc/sysctl.d/10-sp-test.conf"
	for want, conf := range map[string]string{"1": "", "2": "kernel.yama.ptrace_scope = 2\n"} {
		os.WriteFile(yama, []byte("0\n"), 0o644)
		if err := os.WriteFile(stricter, []byte(conf), 0o644); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/lib/systemd/systemd-sysctl")
		if got := setting(); got != want {
			t.Errorf("ptrace_scope is %s after systemd-sysctl, want %s", got, want)
		}
	}
	if err := os.Remove(stricter); err != nil {
		t.Fatal(err)
	}

	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	put(t, a, "public/shell.php", shell)
	helper := prepareProbes(t, a, b)

	// Without a sandbox all of it is possible, so the probes prove something.
	os.WriteFile(yama, []byte("0\n"), 0o644)
	forbidden, allowed := sandboxProbes(b, helper)
	outside := func(p string) string { return asSite(t, a, "python3 "+probePath+" "+p) }
	for _, p := range append(forbidden, allowed...) {
		if out := outside(p); !strings.Contains(out, "done") && (!aboutGuards(p) && !aboutRules(p) || slices.Contains(allowed, p)) {
			t.Errorf("outside of a sandbox: %s: %s", p, out)
		}
	}
	// Ports and unusual sockets are closed for the user of a site everywhere, and only for him.
	for _, p := range forbidden {
		if !aboutGuards(p) {
			continue
		}
		if out := outside(p); !strings.Contains(out, "refused: EPERM") {
			t.Errorf("as the user of a site: %s: %s", p, out)
		}
		if out := output(t, "/usr/bin/setpriv", append([]string{"--reuid", "www-data", "--regid", "www-data", "--clear-groups", "python3", probePath}, strings.Fields(p)...)...); !strings.Contains(out, "done") {
			t.Errorf("as another user: %s: %s", p, out)
		}
	}
	if drift := status(t, a).Drift; len(drift) != 1 || !strings.Contains(drift[0], "ptrace_scope") {
		t.Errorf("drift %q", drift)
	}
	mustApply(t, a)
	checkHealthy(t, a)
	asSite(t, a, "rm -f /dev/shm/own /run/lock/own /tmp/own")

	// systemd forgets SocketBindDeny of what runs when it reads its units again.
	output(t, "/usr/bin/systemctl", "daemon-reload")
	checkProbes(t, "PHP", a, b, helper, func(command string) string { return php(t, a, command) })
	needCron(t)
	checkProbes(t, "a cron job", a, b, helper, func(command string) string {
		applyCron(t, a, cronJobSpec(t, 1, never, command))
		return string(runNow(t, a, 1).Output)
	})

	// A site that ends its PHP-FPM all the time neither keeps systemd busy nor stays down.
	unit := fpmUnit(a) + ".service"
	restarts := func() int {
		n, err := strconv.Atoi(property(t, unit, "NRestarts"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := restarts()
	for began := time.Now(); time.Since(began) < 6*time.Second; time.Sleep(20 * time.Millisecond) {
		asSite(t, a, "kill -TERM "+property(t, unit, "MainPID"))
	}
	if n := restarts() - before; n < 2 || n > 7 {
		t.Errorf("%d restarts in 6 seconds", n)
	}
	eventually(t, "the site answers again", func() bool {
		x, err := request("http://a.test/shell.php", strings.NewReader("run=id"))
		return err == nil && x.status == 200
	})
	checkHealthy(t, a)
}

// PHP-FPM is the first process of a namespace of its own there.
func TestPHPRunsInItsOwnNamespace(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/shell.php", shell)
	put(t, spec, "public/slow.php", "<?php function crawl() { sleep(3); } crawl(); echo 'done';")
	unit, uid := fpmUnit(spec)+".service", strconv.Itoa(int(siteUser(t, spec).Uid))
	eventually(t, "the site answers", func() bool {
		x, err := request("http://a.test/shell.php", strings.NewReader("run=id"))
		return err == nil && x.status == 200
	})
	if out := php(t, spec, "cat /proc/1/cmdline"); !strings.Contains(out, "php-fpm: master") {
		t.Errorf("process 1 is %q", out)
	}

	// A reload keeps the process and reads the pool again. Its slow log follows a child
	// with ptrace, which is allowed for the parent.
	pool := "/etc/simple-panel/fpm/" + spec.User.String() + ".conf"
	conf, err := os.ReadFile(pool)
	if err != nil {
		t.Fatal(err)
	}
	slow := "/var/www/a.test/slow.log"
	if err := os.WriteFile(pool, append(conf, "request_slowlog_timeout = 1s\nslowlog = "+slow+"\n"...), 0o640); err != nil {
		t.Fatal(err)
	}
	pid := property(t, unit, "MainPID")
	output(t, "/usr/bin/systemctl", "reload", unit)
	eventually(t, "the slow log has the function", func() bool {
		request("http://a.test/slow.php", nil)
		data, _ := os.ReadFile(slow)
		return strings.Contains(string(data), "crawl() /var/www/a.test/public/slow.php")
	})
	if now := property(t, unit, "MainPID"); now != pid || pid == "0" || property(t, unit, "ActiveState") != "active" {
		t.Errorf("main process %s, then %s", pid, now)
	}
	mustApply(t, spec) // the panel notices and reloads as well
	checkHealthy(t, spec)
	if now := property(t, unit, "MainPID"); now != pid {
		t.Errorf("main process %s, then %s", pid, now)
	}

	// Orphans of the site come to PHP-FPM, and everything ends with it.
	php(t, spec, "(setsid sleep 0.2 &) >/dev/null 2>&1; (setsid sleep 1000 &) >/dev/null 2>&1")
	time.Sleep(time.Second)
	if out := php(t, spec, "id -u"); strings.TrimSpace(out) != uid {
		t.Errorf("after an orphan has ended: %q", out)
	}
	if out, _ := exec.Command("/usr/bin/pgrep", "-U", uid, "sleep").Output(); len(strings.Fields(string(out))) != 1 {
		t.Errorf("processes in the background: %q", out)
	}
	start := time.Now()
	output(t, "/usr/bin/systemctl", "stop", fpmUnit(spec)+".socket", unit)
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("stopping took %v", d)
	}
	if out, _ := exec.Command("/usr/bin/pgrep", "-a", "-U", uid).Output(); len(out) > 0 {
		t.Errorf("left after the stop: %s", out)
	}
	mustApply(t, spec)
	checkHealthy(t, spec)
}

// Whoever visits a site cannot use up what it has for all.
func TestOneVisitorCannotTakeAllConnections(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", "<?php echo 'home';")
	eventually(t, "the site answers", func() bool { x, err := request("http://a.test/", nil); return err == nil && x.body == "home" })
	// Uploads that never end.
	open := func(address string, n int) (refused int) {
		dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(address)}}
		var conns []net.Conn
		for range n {
			conn, err := dialer.Dial("tcp", "127.0.0.1:80")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			fmt.Fprint(conn, "POST /index.php HTTP/1.1\r\nHost: a.test\r\nContent-Length: 1000\r\n\r\nx")
			conns = append(conns, conn)
		}
		time.Sleep(time.Second)
		for _, conn := range conns {
			buf := make([]byte, 20)
			conn.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
			if n, _ := conn.Read(buf); strings.HasPrefix(string(buf[:n]), "HTTP/1.1 503") {
				refused++
			}
		}
		return refused
	}
	if n := open("127.0.0.7", 420); n < 20 || n > 21 {
		t.Errorf("%d of 420 requests of one visitor were refused", n)
	}
	if n := open("127.0.0.8", 130); n != 0 { // as many as a browser sends at once
		t.Errorf("%d requests of another visitor were refused", n)
	}
}

// collectScript takes every port that the kernel gives to a program that asks for any, and
// prints them.
const collectScript = `
import socket
held = []
while True:
    s = socket.socket()
    try:
        s.bind(("127.0.0.1", 0))
    except OSError:
        break
    held.append(s)
print(*sorted(s.getsockname()[1] for s in held))
`

// The kernel gives ports of a range to whoever asks for any, also to a site. A proxy must not
// lead to such a port, and one that comes into the range later has it reserved.
func TestProxyTargetsThatAnotherSiteCouldTake(t *testing.T) {
	const kernelRange, reserved = "/proc/sys/net/ipv4/ip_local_port_range", "/proc/sys/net/ipv4/ip_local_reserved_ports"
	set := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(data)), " ")
	}
	a := webServer(t)
	usual := get(kernelRange)
	if usual != "32768 60999" {
		t.Errorf("the range is %s", usual)
	}
	proxy := func(name, target string) api.SiteSpec {
		spec, to := phpSpec(t, name, "8.4"), parse(t, ident.ParseProxyTarget, target)
		spec.Kind, spec.PHP, spec.PublicDir, spec.Proxy = api.KindProxy, nil, ident.PublicDir{}, &to
		return spec
	}
	own := ""
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range addresses {
		if ip := address.(*net.IPNet).IP; !ip.IsLoopback() && ip.To4() != nil {
			own = ip.String()
		}
	}
	for _, target := range []string{"http://127.0.0.1:40000", "https://localhost:40000", "http://[::1]:60999", "http://" + own + ":32768"} {
		if _, err := call[struct{}](t, api.OpSiteApply, proxy("refused.test", target)); err == nil || !strings.Contains(err.Error(), "a port below 32768") {
			t.Errorf("%s: %v", target, err)
		}
		verdict, err := call[api.TargetVerdict](t, api.OpSiteCheckTarget, api.SiteTarget{Target: parse(t, ident.ParseProxyTarget, target)})
		if err != nil || verdict.Refusal == "" {
			t.Errorf("the form accepts %s: %+v, %v", target, verdict, err)
		}
	}
	if exists("/var/www/refused.test")() {
		t.Error("the refused site left something")
	}

	// The range is changed afterwards, on a server whose owner has reserved something himself.
	set(kernelRange, "50000 50010")
	set(reserved, "7000-7003")
	old, other := proxy("old.test", "http://127.0.0.1:40005"), phpSpec(t, "other.test", "8.4")
	mustApply(t, old)
	mustApply(t, other)
	put(t, other, "public/shell.php", shell)
	put(t, other, "collect.py", collectScript)
	set(kernelRange, "40000 40010")
	defer set(kernelRange, usual)
	collect := func() string { return strings.TrimSpace(php(t, other, "python3 /var/www/other.test/collect.py")) }
	if got := collect(); !strings.Contains(got, "40005") {
		t.Errorf("without a reservation the other site gets %s, so this proves nothing", got)
	}
	a.signal(t, syscall.SIGTERM)
	startAgent(t)
	eventually(t, "the port is reserved", func() bool { return get(reserved) == "7000-7003,40005" })
	// Connections of the server have some of the others.
	if got := collect(); strings.Contains(got, "40005") || len(strings.Fields(got)) < 5 {
		t.Errorf("the other site gets %s", got)
	}
	if state := status(t, old); len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "The panel has reserved it") || len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("state %+v", state)
	}
	// The application itself asks for the very number.
	ln, err := net.Listen("tcp", "127.0.0.1:40005")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	// A change of the site does not wait for the loop, after somebody has run "sysctl --system".
	set(reserved, "7000-7003")
	old.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.old.test")}
	mustApply(t, old)
	if got := get(reserved); got != "7000-7003,40005" {
		t.Errorf("after a change of the site, reserved is %s", got)
	}
}
