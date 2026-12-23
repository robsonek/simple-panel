//go:build vm

package vm

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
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

// console logs in like a person at the console of the provider, runs a command
// and returns everything that is on the screen.
func console(t *testing.T, user, password, command string) string {
	t.Helper()
	// script provides the terminal that login needs.
	cmd := exec.Command("/usr/bin/script", "--quiet", "--return", "--command", "/usr/bin/login "+user, "/dev/null")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var screen lockedBuffer
	cmd.Stdout, cmd.Stderr = &screen, &screen
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	eventually(t, "login asks for the password", func() bool { return strings.Contains(screen.String(), "assword") })
	time.Sleep(200 * time.Millisecond) // until login has turned the echo off
	io.WriteString(in, password+"\n")
	eventually(t, "a shell starts", func() bool {
		return strings.Contains(screen.String(), "$ ") || strings.Contains(screen.String(), "incorrect")
	})
	io.WriteString(in, command+"; echo done-$?\nexit\n")
	eventually(t, "the command ends", func() bool { return regexp.MustCompile(`done-\d`).MatchString(screen.String()) })
	return screen.String()
}

// checkSSHClosed asks sshd whether it refuses passwords and root.
func checkSSHClosed(t *testing.T, want bool) {
	t.Helper()
	conf := output(t, "/usr/sbin/sshd", "-T")
	for _, line := range []string{"passwordauthentication no", "permitrootlogin no"} {
		if strings.Contains(conf, line+"\n") != want {
			t.Errorf("sshd -T has %q: %v, want %v", line, !want, want)
		}
	}
	// The image has this from the start.
	if !strings.Contains(conf, "kbdinteractiveauthentication no\n") {
		t.Error("sshd accepts keyboard-interactive")
	}
}

func TestSSHConfirm(t *testing.T) {
	freshInstall(t)
	outsideNetwork(t)
	key, public := newKey(t, "admin")
	rootKey, rootPublic := newKey(t, "root")
	const port = 2222

	// A server as a provider hands it out, with SSH on another port.
	for path, content := range map[string]string{
		"/etc/ssh/sshd_config.d/50-cloud-init.conf": "PasswordAuthentication yes\n",
		"/etc/ssh/sshd_config.d/60-provider.conf":   fmt.Sprintf("Port %d\nPermitRootLogin yes\n", port),
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll("/root/.ssh", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/root/.ssh/authorized_keys", []byte(rootPublic+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const rootPassword = "root-password-of-the-provider"
	chpasswd := exec.Command("/usr/sbin/chpasswd")
	chpasswd.Stdin = strings.NewReader("root:" + rootPassword + "\n")
	if err := chpasswd.Run(); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "restart", "ssh.service")

	out := mustRun(t, "setup", "--non-interactive", "--domain", "panel.test", "--email", "admin@example.com", "--admin-key", public)
	t.Logf("simple-panel setup:\n%s", out)
	emergency := out.emergency(t)
	if !strings.Contains(string(out), fmt.Sprintf("ssh -p %d admin@panel.test", port)) {
		t.Error("the setup does not tell the port of SSH")
	}

	// Only the real port of SSH is open.
	if probe, err := net.Listen("tcp", ":22"); err != nil {
		t.Error(err)
	} else {
		if reaches(clientIP(2), serverIP, 22) {
			t.Error("port 22 is open, although sshd listens elsewhere")
		}
		probe.Close()
	}
	if jails, err := os.ReadFile("/etc/fail2ban/jail.d/simple-panel.conf"); err != nil || strings.Count(string(jails), "port = 2222,8443\n") != 3 {
		t.Errorf("fail2ban does not know the port of SSH: %v\n%s", err, jails)
	}

	login := func(user string, by proof, command string) (string, error) {
		t.Helper()
		return ssh(t, clientIP(2), user+"@"+serverIP, by, command, "-p", fmt.Sprint(port))
	}
	attempts := []struct {
		name, user string
		by         proof
	}{
		{"root with a password", "root", proof{password: rootPassword}},
		{"root with a key", "root", proof{key: rootKey}},
		{"admin with a password", "admin", proof{password: emergency}},
	}

	// Before: everything works as it did, and the panel warns.
	for _, a := range attempts {
		if out, err := login(a.user, a.by, "true"); err != nil {
			t.Errorf("before: %s: %v %s", a.name, err, out)
		}
	}
	b := newBrowser(clientIP(2))
	b.gate = out.gate(t)
	totp := b.createAccount(t, out.link(t), "admin")
	b.signIn(t, "admin", totp)
	const warning = "sudo simple-panel ssh confirm"
	if page := b.get(t, "/sites"); !strings.Contains(page.body, warning) {
		t.Errorf("no warning in the panel: %d", page.status)
	}
	checkDomain(t)

	// Not from the console, from sessions with a password or of root.
	refused := func(name, out, want string) {
		t.Helper()
		if !strings.Contains(out, want) || strings.Contains(out, "Done.") {
			t.Errorf("confirm from %s:\n%s", name, out)
		}
		checkSSHClosed(t, false)
	}
	refused("the console", console(t, "admin", emergency, "sudo simple-panel ssh confirm"), "not an SSH session")
	text, _ := login("admin", proof{password: emergency}, "sudo simple-panel ssh confirm")
	refused("a session with a password", text, "opened with password")
	text, _ = login("root", proof{key: rootKey}, "simple-panel ssh confirm")
	refused("a session of root", text, "not as root")
	text, _ = login("root", proof{key: rootKey}, "su admin --command 'sudo simple-panel ssh confirm'")
	refused("a session of root that became admin", text, "not opened by admin")

	// Another file wins: everything comes back.
	const first = "/etc/ssh/sshd_config.d/00-a.conf"
	if err := os.WriteFile(first, []byte("PasswordAuthentication yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	text, _ = login("admin", proof{key: key}, "sudo simple-panel ssh confirm")
	refused("a server where another file wins", text, "would still accept")
	if out, err := login("admin", proof{password: emergency}, "true"); err != nil {
		t.Errorf("after the rollback: %v %s", err, out)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}

	// A session with the key. Another one that is open meanwhile goes on.
	open := sshClient(t, clientIP(2), "admin@"+serverIP, proof{key: key}, "echo ready; read word; echo got-$word", "-p", fmt.Sprint(port))
	in, err := open.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var screen lockedBuffer
	open.Stdout, open.Stderr = &screen, &screen
	if err := open.Start(); err != nil {
		t.Fatal(err)
	}
	defer open.Process.Kill()
	eventually(t, "the other session is open", func() bool { return strings.Contains(screen.String(), "ready") })
	text, err = login("admin", proof{key: key}, "sudo simple-panel ssh confirm; echo still here")
	if err != nil || !strings.Contains(text, "Done.") || !strings.Contains(text, "still here") {
		t.Fatalf("confirm with a key: %v\n%s", err, text)
	}
	t.Logf("simple-panel ssh confirm:\n%s", text)
	io.WriteString(in, "word\n")
	if err := open.Wait(); err != nil || !strings.Contains(screen.String(), "got-word") {
		t.Errorf("the open session was cut: %v %s", err, screen.String())
	}

	checkSSHClosed(t, true)
	if out, err := login("admin", proof{key: key}, "sudo -n id -u"); err != nil || strings.TrimSpace(out) != "0" {
		t.Fatalf("the administrator cannot log in any more: %v %s", err, out)
	}
	for _, a := range attempts {
		if out, err := login(a.user, a.by, "true"); err == nil || !strings.Contains(out, "Permission denied (publickey)") {
			t.Errorf("after: %s: %v %s", a.name, err, out)
		}
	}
	if page := b.get(t, "/sites"); page.status != 200 || strings.Contains(page.body, warning) {
		t.Errorf("the panel still warns: %d", page.status)
	}
	if screen := console(t, "admin", emergency, "sudo id"); !strings.Contains(screen, "uid=0(root)") {
		t.Errorf("the emergency password at the console:\n%s", screen)
	}
	again := mustRun(t, "setup", "--non-interactive")
	checkSSHClosed(t, true)
	if strings.Contains(string(again), warning) {
		t.Errorf("the setup asks for the confirmation again:\n%s", again)
	}
}

// checkDomain looks at the domain of the panel on port 80 and at who can have
// it.
func checkDomain(t *testing.T) {
	t.Helper()
	challenge := "/var/lib/simple-panel/acme/.well-known/acme-challenge"
	if err := os.MkdirAll(challenge, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(challenge+"/token", []byte("proof"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newBrowser(clientIP(8))
	if a := b.get(t, "http://panel.test/.well-known/acme-challenge/token"); a.status != 200 || a.body != "proof" {
		t.Errorf("ACME challenge: %d %q", a.status, a.body)
	}
	for path, want := range map[string]string{"/": "/", "/sites?a=b": "/sites?a=b", "/.well-known/x": "/.well-known/x"} {
		if a := b.get(t, "http://panel.test"+path); a.status != 302 || a.header.Get("Location") != "https://panel.test:8443"+want {
			t.Errorf("%s on port 80: %d %s", path, a.status, a.header.Get("Location"))
		}
	}
	if a := b.get(t, "http://panel.test/.well-known/acme-challenge/none"); a.status != 404 {
		t.Errorf("unknown challenge: %d", a.status)
	}
	for _, name := range []string{"panel.test", serverIP} {
		if a := b.get(t, "https://"+name+":8443/"); a.status != 401 {
			t.Errorf("https://%s:8443/: %d", name, a.status)
		}
	}
	if _, err := b.try("GET", "http://"+serverIP+"/", nil); err == nil {
		t.Error("port 80 answers for the address of the server")
	}

	site := phpSpec(t, "panel.test", "8.4")
	if _, err := call[struct{}](t, api.OpSiteApply, site); err == nil || !strings.Contains(err.Error(), "address of the panel") {
		t.Errorf("a site with the domain of the panel: %v", err)
	}
	site = phpSpec(t, "shop.test", "8.4")
	site.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "panel.test")}
	if _, err := call[struct{}](t, api.OpSiteApply, site); err == nil || !strings.Contains(err.Error(), "address of the panel") {
		t.Errorf("an alias with the domain of the panel: %v", err)
	}
	if _, err := os.Lstat("/var/www/shop.test"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused site left something: %v", err)
	}
}

func banned(jail, address string) bool {
	out, _ := exec.Command("/usr/bin/fail2ban-client", "get", jail, "banip").Output()
	return strings.Contains(" "+strings.Join(strings.Fields(string(out)), " ")+" ", " "+address+" ")
}

// checkBanned waits for the ban of an address and looks at what it can reach.
func checkBanned(t *testing.T, jail, address string) {
	t.Helper()
	eventually(t, address+" is banned by "+jail, func() bool { return banned(jail, address) })
	host := serverIP
	if strings.Contains(address, ":") {
		host = serverIPv6
	}
	for port, want := range map[int]bool{22: false, 8443: false, 443: true, 80: true} {
		eventually(t, fmt.Sprintf("%s reaches port %d: %v", address, port, want), func() bool { return reaches(address, host, port) == want })
	}
}

func checkFree(t *testing.T, address string) {
	t.Helper()
	for _, jail := range []string{"sshd", "simple-panel-gate", "simple-panel-login"} {
		if banned(jail, address) {
			t.Errorf("%s is banned by %s", address, jail)
		}
	}
	if !strings.Contains(address, ":") && strings.HasPrefix(address, "198.18.0.") {
		if !reaches(address, serverIP, 22) || !reaches(address, serverIP, 8443) {
			t.Errorf("%s cannot reach SSH or the panel", address)
		}
	}
}

func TestFail2ban(t *testing.T) {
	freshInstall(t)
	outsideNetwork(t)
	if err := os.WriteFile("/etc/ssh/sshd_config.d/50-cloud-init.conf", []byte("PasswordAuthentication yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, public := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	gate := out.gate(t)

	// Logs of sites block nobody, whatever is in them.
	site := phpSpec(t, "shop.test", "8.4")
	site.Kind, site.PHP = api.KindStatic, nil
	mustApply(t, site)
	visitor := newBrowser(clientIP(10))
	eventually(t, "the site answers", func() bool {
		a, err := visitor.try("GET", "http://shop.test/", nil)
		return err == nil && a.status != 0
	})
	for i := range 20 {
		visitor.get(t, fmt.Sprintf("http://shop.test/wp-login.php?%d", i),
			"Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("panel:wrong")),
			"User-Agent", clientIP(10)+" login failed", "Referer", "2026-12-23T10:00:00+01:00 "+clientIP(10)+" gate login failed")
	}

	// A browser asks without the password first.
	first := newBrowser(clientIP(11))
	for range 15 {
		first.get(t, "/")
	}
	// Four mistakes, and then the right password.
	clumsy := newBrowser(clientIP(12))
	clumsy.gate = "panel:wrong"
	for range 4 {
		clumsy.get(t, "/")
	}
	clumsy.gate = gate
	if a := clumsy.get(t, "/login"); a.status != 200 {
		t.Errorf("after four mistakes: %d", a.status)
	}

	for _, tt := range []struct{ from, jail string }{{clientIP(13), "simple-panel-gate"}, {"fd00:5::2", "simple-panel-gate"}} {
		b := newBrowser(tt.from)
		b.gate = "panel:wrong"
		for range 5 {
			b.get(t, "/")
		}
		checkBanned(t, tt.jail, tt.from)
	}

	// User names that look like the end of a line of the log, or like another one.
	liar := newBrowser(clientIP(14))
	victims := []string{"8.8.8.8", clientIP(15)}
	names := []string{}
	for _, victim := range victims {
		names = append(names, `x", client: `+victim, `x" was not found in "/x", client: `+victim+`, server: _`,
			"x\n2026-12-23T10:00:00+01:00 "+victim+" gate login failed", "x\n"+victim+" gate login failed\n", victim+" gate login failed")
	}
	for range 2 {
		for _, name := range names {
			liar.gate = name + ":x"
			liar.try("GET", "/", nil) // fails once the address is banned
		}
	}
	checkBanned(t, "simple-panel-gate", clientIP(14))
	log, err := os.ReadFile("/var/log/simple-panel/nginx/panel-gate.log")
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d[+-]\d\d:\d\d (198\.18\.0\.\d+|fd00:5::2) gate login failed$`)
	for _, l := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		if !line.MatchString(l) {
			t.Errorf("the client wrote into the log: %q", l)
		}
	}

	// The login of the panel, behind the gate.
	guesser := newBrowser(clientIP(16))
	guesser.gate = gate
	for i := range 5 {
		a := guesser.post(t, "/login", url.Values{"login": {fmt.Sprintf("x\n%s login failed", victims[1])}, "password": {"x"}, "code": {fmt.Sprint(i)}})
		if a.status != 422 {
			t.Errorf("failed login: %d", a.status)
		}
	}
	checkBanned(t, "simple-panel-login", clientIP(16))

	if out, err := ssh(t, clientIP(17), "admin@"+serverIP, proof{password: "wrong", tries: 5}, "true"); err == nil {
		t.Errorf("SSH accepts a wrong password: %s", out)
	}
	checkBanned(t, "sshd", clientIP(17))

	for _, address := range append(victims, clientIP(10), clientIP(11), clientIP(12)) {
		checkFree(t, address)
	}
}

func TestSetupInterrupted(t *testing.T) {
	freshInstall(t)
	_, public := newKey(t, "eve")

	// A server that is already in use is refused before anything changes.
	busy, err := net.Listen("tcp", ":80")
	if err != nil {
		t.Fatal(err)
	}
	before := etc(t)
	text, err := simplePanel("setup", "--non-interactive", "--email", "eve@example.com", "--admin-key", public)
	if err == nil || !strings.Contains(text, "port 80 is in use by vm.test (PID ") || !strings.Contains(text, "Nothing was changed") {
		t.Errorf("with something on port 80: %v\n%s", err, text)
	}
	if changed := different(before, etc(t)); len(changed) > 0 {
		t.Errorf("the refused setup changed %v", changed)
	}
	busy.Close()

	// An administrator who was there before.
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "eve")
	chpasswd := exec.Command("/usr/sbin/chpasswd")
	chpasswd.Stdin = strings.NewReader("eve:password-of-eve\n")
	if err := chpasswd.Run(); err != nil {
		t.Fatal(err)
	}
	shadow := output(t, "/usr/bin/getent", "shadow", "eve")
	const oldKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE3dLtrRaUJ/1hTAKl/OxpQ9Tx5N4eBYBnnNYRP2ztWT old"
	output(t, "/usr/bin/install", "-d", "-o", "eve", "-g", "eve", "-m", "0700", "/home/eve/.ssh")
	if err := os.WriteFile("/home/eve/.ssh/authorized_keys", []byte(oldKey), 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/chown", "eve:eve", "/home/eve/.ssh/authorized_keys")

	// The first run asks its questions on the terminal, although stdin is
	// something else, as in "curl ... | bash".
	first := startOnTerminal(t, "simple-panel setup --admin-user eve </dev/null")
	first.answer("Domain of the panel", "panel..test")
	first.answer("invalid domain", "panel.test")
	first.answer("E-mail address", "eve@example.com")
	first.answer("public SSH key", public)
	first.killAt("[ 2/13]")
	for _, stop := range []struct {
		step  string
		after time.Duration
		sig   syscall.Signal
	}{
		{"Setting up fail2ban", 0, syscall.SIGKILL}, // in the middle of dpkg
		{"[ 4/13]", 0, syscall.SIGKILL},
		{"[ 5/13]", 0, syscall.SIGKILL},
		{"[ 8/13]", 2 * time.Second, syscall.SIGHUP}, // the connection is lost
		{"Setting up php8.4-common", 0, syscall.SIGKILL},
		{"[10/13]", 0, syscall.SIGINT},
		{"[11/13]", 0, syscall.SIGKILL},
		{"[13/13]", 0, syscall.SIGKILL},
	} {
		runUntil(t, stop.step, stop.after, stop.sig)
	}

	out := mustRun(t, "setup", "--non-interactive")
	t.Logf("the last run:\n%s", out)
	if strings.Contains(string(out), "Emergency password") || output(t, "/usr/bin/getent", "shadow", "eve") != shadow {
		t.Error("the password of the administrator was replaced")
	}
	keys, err := os.ReadFile("/home/eve/.ssh/authorized_keys")
	if err != nil || string(keys) != oldKey+"\n"+public+"\n" {
		t.Errorf("keys of the administrator: %v %q", err, keys)
	}
	outsideNetwork(t)
	checkGate(t, clientIP(2))
	b := newBrowser(clientIP(2))
	b.gate = out.gate(t)
	b.signIn(t, "eve", b.createAccount(t, out.link(t), "eve"))
	checkOpenPorts(t)
	checkInstalledServices(t)
	checkOwnedByPanel(t)
	if audit := output(t, "/usr/bin/dpkg", "--audit"); audit != "" {
		t.Errorf("dpkg is not done:\n%s", audit)
	}
}

// runUntil starts the setup and sends it a signal when it has printed text.
func runUntil(t *testing.T, text string, after time.Duration, sig syscall.Signal) {
	t.Helper()
	cmd := exec.Command("/usr/bin/simple-panel", "setup", "--non-interactive")
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for deadline := time.Now().Add(10 * time.Minute); !strings.Contains(out.String(), text); time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-exited:
			t.Fatalf("the setup ended before %q: %v\n%s", text, err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the setup does not get to %q:\n%s", text, out.String())
		}
	}
	time.Sleep(after)
	cmd.Process.Signal(sig)
	err := <-exited
	if err == nil {
		t.Errorf("the setup was not interrupted at %q", text)
	}
	if sig != syscall.SIGKILL && !strings.Contains(out.String(), `Run "simple-panel setup" again to continue`) {
		t.Errorf("signal %v at %q:\n%s", sig, text, out.String())
	}
	t.Logf("ended at %q by %v: %v", text, sig, err)
}

// typist is a person at a terminal.
type typist struct {
	t      *testing.T
	cmd    *exec.Cmd
	in     io.Writer
	screen lockedBuffer
	seen   int
}

func startOnTerminal(t *testing.T, command string) *typist {
	t.Helper()
	p := &typist{t: t, cmd: exec.Command("/usr/bin/script", "--quiet", "--return", "--command", command, "/dev/null")}
	in, err := p.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	p.in, p.cmd.Stdout, p.cmd.Stderr = in, &p.screen, &p.screen
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.cmd.Process.Kill() })
	return p
}

// wait waits for a text after what was seen before.
func (p *typist) wait(text string) {
	p.t.Helper()
	eventually(p.t, fmt.Sprintf("%q on the terminal", text), func() bool {
		i := strings.Index(p.screen.String()[p.seen:], text)
		if i >= 0 {
			p.seen += i + len(text)
		}
		return i >= 0
	})
}

func (p *typist) answer(question, answer string) {
	p.t.Helper()
	p.wait(question)
	p.wait("> ")
	io.WriteString(p.in, answer+"\n")
}

// killAt ends the setup when a text appears.
func (p *typist) killAt(text string) {
	p.t.Helper()
	p.wait(text)
	output(p.t, "/usr/bin/pkill", "--signal", "KILL", "--full", "^simple-panel setup")
	p.cmd.Wait()
}
