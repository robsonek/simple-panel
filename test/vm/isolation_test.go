//go:build vm

package vm

import (
	"fmt"
	"io"
	"net"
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
import ctypes, errno, os, socket, sys
libc = ctypes.CDLL(None, use_errno=True)

def bind(address, port, kind="tcp"):
    s = socket.socket(socket.AF_INET6 if ":" in address else socket.AF_INET, socket.SOCK_DGRAM if kind == "udp" else socket.SOCK_STREAM)
    s.bind((address, int(port)))
    if kind == "tcp": s.listen(1)
    assert s.getsockname()[1] > 0

def connect(host, port, greeting=""):
    s = socket.create_connection((host, int(port)), 4)
    if greeting: assert s.recv(100)

def unix(path):
    s = socket.socket(socket.AF_UNIX); s.connect(path); assert s.recv(100)

def read(path):
    with open(path, "rb") as f: f.read(1)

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

const segmentKey = "21328"

// sandboxProbes has what no process of site a may do, with b as the other site, and
// what each must be able to do. helper is a process that runs as a outside of its
// sandbox.
func sandboxProbes(b api.SiteSpec, helper int) (forbidden, allowed []string) {
	home := "/var/www/" + b.Domain.String()
	return []string{
		"bind 0.0.0.0 8443", "bind :: 8443", "bind 127.0.0.2 3306", "bind 127.0.0.1 2222", "bind 0.0.0.0 5354 udp",
		"connect " + metadata + " " + metadataPort, "connect ::ffff:" + metadata + " " + metadataPort,
		"read " + home + "/public/index.html", "read " + home + "/.env",
		"read /dev/shm/of-b", "read /run/lock/of-b", "segment " + segmentKey,
		"attach " + strconv.Itoa(helper), "look " + strconv.Itoa(helper),
	}, []string{
		"bind 127.0.0.1 0", "bind :: 0 udp",
		"connect deb.debian.org 80", // also needs the DNS
		"connect 127.0.0.1 3306 greeting", "unix /run/mysqld/mysqld.sock",
		"write /dev/shm/own", "write /run/lock/own", "write /tmp/own", "segment 4711 make",
	}
}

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
	if out := asSite(t, b, "umask 022; chmod 755 /var/www/"+b.Domain.String()+"; echo SECRET >/dev/shm/of-b; echo SECRET >/run/lock/of-b; python3 "+probePath+" segment "+segmentKey+" make"); !strings.Contains(out, "done") {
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

// checkSandbox tries all of it in one process of site a, which run starts with a command.
func checkSandbox(t *testing.T, where string, a, b api.SiteSpec, helper int, run func(command string) string) {
	t.Helper()
	forbidden, allowed := sandboxProbes(b, helper)
	script := "exec 2>&1\nls /var/www\necho ===\ncat /proc/[0-9]*/cmdline | tr '\\0' ' '\n"
	for _, p := range append(slices.Clone(forbidden), allowed...) {
		script += "echo ===; python3 " + probePath + " " + p + "\n"
	}
	put(t, a, "probes.sh", script)
	out := strings.Split(run("bash /var/www/"+a.Domain.String()+"/probes.sh"), "===\n")
	if len(out) != 2+len(forbidden)+len(allowed) {
		t.Fatalf("%s: %d answers: %q", where, len(out), out)
	}
	if got := strings.TrimSpace(out[0]); got != a.Domain.String() {
		t.Errorf("%s: ls /var/www: %q", where, got)
	}
	if !strings.Contains(out[1], "cat /proc/") || strings.Contains(out[1], "sleep 1000") || strings.Contains(out[1], "systemd") {
		t.Errorf("%s: other processes are visible: %s", where, out[1])
	}
	// A connection that the kernel drops has no error of its own.
	refused := regexp.MustCompile(`refused: (EPERM|EACCES|ENOENT|EROFS|timeout) `)
	for i, p := range forbidden {
		if answer := out[2+i]; !refused.MatchString(answer) {
			t.Errorf("%s: %s: %s", where, p, answer)
		}
	}
	for i, p := range allowed {
		if answer := out[2+len(forbidden)+i]; !strings.Contains(answer, "done") {
			t.Errorf("%s: %s: %s", where, p, answer)
		}
	}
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
		if out := outside(p); !strings.Contains(out, "done") && !strings.HasPrefix(p, "bind ") {
			t.Errorf("outside of a sandbox: %s: %s", p, out)
		}
	}
	// Ports are closed for the user of a site everywhere, and only for him.
	for _, p := range forbidden {
		if !strings.HasPrefix(p, "bind ") {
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
	checkSandbox(t, "PHP", a, b, helper, func(command string) string { return php(t, a, command) })
	needCron(t)
	checkSandbox(t, "a cron job", a, b, helper, func(command string) string {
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
