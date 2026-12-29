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
	"path/filepath"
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
	// The setup turns the daily run of apt on. If that upgrades the C library, systemd starts itself
	// anew, and for a moment systemctl fails.
	defer holdDailyApt(t)()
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

	// sshd does not know the groups of a user who does not exist: the setup stops once he does.
	const blocks = "/etc/ssh/sshd_config.d/70-blocks.conf"
	block := func(conf string) {
		t.Helper()
		if err := os.WriteFile(blocks, []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	answers := []string{"setup", "--non-interactive", "--domain", "panel.test", "--email", "admin@example.com", "--admin-key", public}
	block("Match Group admin\nAllowGroups wheel\n")
	if text, err := simplePanel(answers...); err == nil || !strings.Contains(text, "SSH may refuse the user admin as soon as he exists") || !strings.Contains(text, `does not let the user admin in: `+blocks+` has the line "AllowGroups wheel" below "Match Group admin"`) {
		t.Errorf("a block for the group of the administrator: %v\n%s", err, text)
	}
	// It cannot know from where he will come.
	const elsewhere = "Match Address 10.0.0.0/8\nDenyUsers admin\n"
	block(elsewhere)
	out := mustRun(t, answers...)
	t.Logf("simple-panel setup:\n%s", out)
	if strings.Count(string(out), "SSH does not let admin in on some connections, because "+blocks) != 2 {
		t.Error("the setup does not warn about the block for some addresses")
	}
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
	if jails, err := os.ReadFile("/etc/fail2ban/jail.d/simple-panel.conf"); err != nil || strings.Count(string(jails), "port = 2222,8443\n") != 1 {
		t.Errorf("fail2ban does not know the port of SSH: %v\n%s", err, jails)
	}

	login := func(user string, by proof, command string) (string, error) {
		t.Helper()
		return ssh(t, clientIP(2), user+"@"+serverIP, by, command, "-p", fmt.Sprint(port))
	}
	// Each from another address, because fail2ban counts these.
	stranger := 20
	refusedLogin := func(user string, by proof) (string, error) {
		t.Helper()
		stranger++
		return ssh(t, clientIP(stranger), user+"@"+serverIP, by, "true", "-p", fmt.Sprint(port))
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

	// The administrator would be locked out by what sshd has not read yet.
	for conf, want := range map[string]string{
		"Match User admin\nDenyUsers admin\n":                     `"DenyUsers admin" below "Match User admin"`,
		"Match Group admin\nAllowGroups wheel\n":                  `"AllowGroups wheel" below "Match Group admin"`,
		"Match Address " + clientIP(2) + "/32\nAllowUsers root\n": `"AllowUsers root" below "Match Address`,
		"Match User admin\nPubkeyAuthentication no\n":             "accepts no keys",
	} {
		block(conf)
		text, _ = login("admin", proof{key: key}, "sudo simple-panel ssh confirm")
		refused(conf, text, want)
		if out, err := login("admin", proof{key: key}, "true"); err != nil {
			t.Errorf("%q was loaded: %v %s", conf, err, out)
		}
	}
	block(elsewhere)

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
		if out, err := refusedLogin(a.user, a.by); err == nil || !strings.Contains(out, "Permission denied (publickey)") {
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
	// The file was edited, and the setup writes it anew.
	const dropIn = "/etc/ssh/sshd_config.d/00-simple-panel.conf"
	if err := os.WriteFile(dropIn, []byte("# mine\nExposeAuthInfo yes\nPasswordAuthentication no\nPermitRootLogin no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "setup", "--non-interactive")
	checkSSHClosed(t, true)
	// Somebody has let root in again on purpose.
	if err := os.WriteFile(dropIn, []byte("ExposeAuthInfo yes\nPasswordAuthentication no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, "setup", "--non-interactive"); !strings.Contains(string(out), "SSH accepted logins of root again") {
		t.Errorf("the setup does not say that it turned something off again:\n%s", out)
	}
	checkSSHClosed(t, true)
	if out, err := refusedLogin("root", proof{key: rootKey}); err == nil {
		t.Errorf("root can log in again: %s", out)
	}
	// A Match block that would let root in is found, wherever it is.
	if err := os.WriteFile("/etc/ssh/elsewhere.conf", []byte("Match User root\nPermitRootLogin yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conf, err := os.OpenFile("/etc/ssh/sshd_config", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf.WriteString("\nInclude /etc/ssh/elsewhere.conf\n")
	conf.Close()
	if text, err := login("admin", proof{key: key}, "sudo simple-panel ssh confirm"); err == nil || !strings.Contains(text, "/etc/ssh/elsewhere.conf") {
		t.Errorf("an open Match block: %v\n%s", err, text)
	}
	// The owner may let the administrator use a password again. That is no reason for a later
	// setup to fail, and the command still refuses.
	time.Sleep(1100 * time.Millisecond) // systemd says when sshd was reloaded in seconds
	if err := os.WriteFile("/etc/ssh/elsewhere.conf", []byte("Match User admin\nPasswordAuthentication yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh.service")
	eventually(t, "admin with a password", func() bool { _, err := login("admin", proof{password: emergency}, "true"); return err == nil })
	if out := mustRun(t, "setup", "--non-interactive"); !strings.Contains(string(out), "\nThe server is ready.\n") || strings.Contains(string(out), "Letting sshd read its files again") {
		t.Errorf("a Match block of the owner:\n%s", out)
	}
	if text, err := login("admin", proof{key: key}, "sudo simple-panel ssh confirm"); err == nil || !strings.Contains(text, "/etc/ssh/elsewhere.conf") {
		t.Errorf("a Match block for the administrator: %v\n%s", err, text)
	}
	if err := os.WriteFile("/etc/ssh/elsewhere.conf", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	reloadSSH(t) // or sshd could read the new port of the next step already
	moveSSH(t, key, port, 2022)
}

// moveSSH gives SSH another port on a server that is set up, as its owner would,
// and checks at each step from outside that nobody is locked out.
func moveSSH(t *testing.T, key string, from, to int) {
	t.Helper()
	login := func(port int, command string) (string, error) {
		t.Helper()
		return ssh(t, clientIP(2), "admin@"+serverIP, proof{key: key}, command, "-p", fmt.Sprint(port))
	}
	const conf = "/etc/ssh/sshd_config.d/60-provider.conf"
	if err := os.WriteFile(conf, []byte(fmt.Sprintf("Port %d\n", to)), 0o600); err != nil {
		t.Fatal(err)
	}
	refuses := func(name, text string, err error) {
		t.Helper()
		for _, want := range []string{fmt.Sprintf("listens on port %d,", from), fmt.Sprintf("says port %d", to), "open in the firewall"} {
			if err == nil || !strings.Contains(text, want) {
				t.Errorf("%s while sshd has not read its new port: no %q: %v\n%s", name, want, err, text)
			}
		}
		if rules := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(rules, fmt.Sprintf("allow %d/tcp", from)) || !strings.Contains(rules, fmt.Sprintf("allow %d/tcp", to)) {
			t.Errorf("%s left a port of SSH closed:\n%s", name, rules)
		}
	}
	text, err := simplePanel("setup", "--non-interactive")
	refuses("setup", text, err)
	t.Logf("simple-panel setup after a change of the port:\n%s", text)
	text, err = login(from, "sudo simple-panel ssh confirm")
	refuses("ssh confirm", text, err)

	output(t, "/usr/bin/systemctl", "reload", "ssh.service")
	eventually(t, "a new connection to the new port", func() bool { _, err := login(to, "true"); return err == nil })
	if reaches(clientIP(2), serverIP, from) {
		t.Errorf("sshd still listens on port %d", from)
	}
	if out := mustRun(t, "setup", "--non-interactive"); !strings.Contains(string(out), fmt.Sprintf("ssh -p %d admin@", to)) {
		t.Errorf("the setup does not tell the new port:\n%s", out)
	}
	if out, err := login(to, "sudo simple-panel ssh confirm"); err != nil || !strings.Contains(out, "Done.") {
		t.Errorf("confirm at the new port: %v\n%s", err, out)
	}
	if _, err := login(to, "true"); err != nil {
		t.Errorf("the new port after the setup: %v", err)
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); strings.Contains(rules, fmt.Sprintf("allow %d/tcp", from)) {
		t.Errorf("the old port stays open:\n%s", rules)
	}
	if jails, err := os.ReadFile("/etc/fail2ban/jail.d/simple-panel.conf"); err != nil || strings.Count(string(jails), fmt.Sprintf("port = %d,8443\n", to)) != 1 {
		t.Errorf("fail2ban does not know the new port: %v\n%s", err, jails)
	}

	// The owner limits the connections. That is his rule now.
	limit := fmt.Sprintf("ufw limit %d/tcp", to)
	output(t, "/usr/sbin/ufw", "limit", fmt.Sprintf("%d/tcp", to))
	mustRun(t, "setup", "--non-interactive")
	if out, err := login(to, "sudo simple-panel ssh confirm"); err != nil {
		t.Errorf("confirm with a limited port: %v\n%s", err, out)
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(rules, limit) || strings.Contains(rules, fmt.Sprintf("allow %d/tcp", to)) {
		t.Errorf("the rule of the owner was replaced:\n%s", rules)
	}

	// A second SSH server that somebody has started on purpose. A later run respects that: it
	// leaves SSH and its ports alone, does everything else, and names it.
	second := exec.Command("/usr/sbin/sshd", "-D", "-p", "2300", "-o", "PidFile=none")
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second sshd listens", func() bool { return reachesHere(2300) })
	text, err = simplePanel("setup", "--non-interactive")
	for _, want := range []string{"Leaving SSH and its ports in the firewall alone", "The server is ready, except for:", fmt.Sprintf("another SSH server (PID %d", second.Process.Pid), "-p 2300", "port 2300"} {
		if err != nil || !strings.Contains(text, want) {
			t.Errorf("a second sshd: no %q: %v\n%s", want, err, text)
		}
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(rules, limit) || strings.Contains(rules, "2300") {
		t.Errorf("rules after a run with a second sshd:\n%s", rules)
	}
	second.Process.Kill()
	second.Wait()
}

func reachesHere(port int) bool {
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	conn.Close()
	return true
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
		if a := b.get(t, "https://"+name+":8443/"); a.status != 303 {
			t.Errorf("https://%s:8443/: %d", name, a.status)
		}
	}
	if _, err := b.try("GET", "http://"+serverIP+"/", nil); err == nil {
		t.Error("port 80 answers for the address of the server")
	}

	site := phpSpec(t, "panel.test", setupPHP)
	if _, err := call[struct{}](t, api.OpSiteApply, site); err == nil || !strings.Contains(err.Error(), "address of the panel") {
		t.Errorf("a site with the domain of the panel: %v", err)
	}
	site = phpSpec(t, "shop.test", setupPHP)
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
	// Whoever fails at the panel needs SSH to help himself.
	for port, want := range map[int]bool{22: jail != "sshd", 8443: false, 443: true, 80: true} {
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
	// An earlier run was killed when useradd had written /etc/passwd but not made
	// the home directory.
	output(t, "/usr/sbin/useradd", "--no-create-home", "--user-group", "--shell", "/bin/bash", "admin")
	record := fmt.Sprintf(`{"Email": "admin@example.com", "AdminUser": "admin", "AdminKey": %q, "AdminCreated": true, "EmergencyPassword": true}`, public)
	if err := os.WriteFile("/etc/simple-panel/setup.json", []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, "setup", "--non-interactive")
	if out.gate(t) != "" {
		t.Error("a new server has a password in front of the panel")
	}
	gate := withGate(t)
	admin := credential(t, "admin")
	checkOwner(t, "/home/admin", admin.Uid, admin.Gid, fs.ModeDir|0o700)
	checkOwner(t, "/home/admin/.bashrc", admin.Uid, admin.Gid, 0o600)
	checkOwner(t, "/home/admin/.ssh/authorized_keys", admin.Uid, admin.Gid, 0o600)

	for jail, want := range map[string]string{"sshd": "_SYSTEMD_UNIT=ssh.service", "simple-panel-login": "_SYSTEMD_UNIT=simple-panel.service"} {
		if got := strings.Split(strings.TrimSpace(output(t, "/usr/bin/fail2ban-client", "get", jail, "journalmatch")), "\n"); got[len(got)-1] != want {
			t.Errorf("the jail %s believes %q", jail, got)
		}
	}

	// Logs of sites block nobody, whatever is in them.
	site := phpSpec(t, "shop.test", setupPHP)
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

	// Processes of sites that call themselves like the services. journald usually
	// keeps their lines in files of their own, which fail2ban does not read, but not
	// if it only writes to memory.
	const volatile = "/etc/systemd/journald.conf.d/sp-test.conf"
	if err := os.MkdirAll(filepath.Dir(volatile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(volatile, []byte("[Journal]\nStorage=volatile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "restart", "systemd-journald.service")
	output(t, "/usr/bin/systemctl", "restart", "fail2ban.service")
	eventually(t, "fail2ban runs again", func() bool { return exec.Command("/usr/bin/fail2ban-client", "ping").Run() == nil })
	forged := []string{"203.0.113.77", "203.0.113.78", "203.0.113.79"}
	forge(t, site, "sshd", "Failed password for root from "+forged[0]+" port 4242 ssh2")
	forge(t, site, "sshd-session", "Failed password for root from "+forged[1]+" port 4242 ssh2")
	forge(t, site, "simple-panel", forged[2]+" login failed")
	// Real failures afterwards, so fail2ban has read the forged lines when these
	// are banned.
	ssh(t, clientIP(18), "admin@"+serverIP, proof{password: "wrong", tries: 5}, "true")
	guesser = newBrowser(clientIP(19))
	guesser.gate = gate
	for i := range 5 {
		guesser.post(t, "/login", url.Values{"login": {fmt.Sprintf("other%d", i)}, "password": {"x"}, "code": {"1"}})
	}
	checkBanned(t, "sshd", clientIP(18))
	checkBanned(t, "simple-panel-login", clientIP(19))
	for _, address := range forged {
		checkFree(t, address)
	}
}

// forge writes lines to the journal as a process of a site with a name of its
// choice.
func forge(t *testing.T, site api.SiteSpec, name, line string) {
	t.Helper()
	program := filepath.Join(t.TempDir(), name)
	output(t, "/usr/bin/install", "-m", "0755", "/usr/bin/logger", program)
	for dir := filepath.Dir(program); dir != "/tmp"; dir = filepath.Dir(dir) {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cred := siteUser(t, site)
	cmd := exec.Command(program, "--tag", name, "--id")
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	io.WriteString(in, strings.Repeat(line+"\n", 10))
	time.Sleep(time.Second) // the journal looks up who wrote a line
	in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	exec.Command("/usr/bin/journalctl", "--sync").Run()
	if got := output(t, "/usr/bin/journalctl", "--no-pager", "--output=cat", "_COMM="+name, fmt.Sprintf("_UID=%d", cred.Uid)); strings.Count(got, line) != 10 {
		t.Errorf("the journal does not have the forged lines of %s:\n%s", name, got)
	}
}

// checkRefusals tries servers on which the setup would lock somebody out.
func checkRefusals(t *testing.T, public string) {
	t.Helper()
	const option, dropIn = "/etc/systemd/system/ssh.service.d/sp-test.conf", "/etc/ssh/sshd_config.d/10-sp-test.conf"
	if err := os.MkdirAll(filepath.Dir(option), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		path, content string
		restart       bool
		want          []string
	}{
		{option, "[Service]\nExecStart=\nExecStart=/usr/sbin/sshd -D -p 2200\n", true, []string{"listens on port 2200", "says port 22"}},
		{dropIn, "Port 2222\n", false, []string{"listens on port 22,", "says port 2222"}},
		{dropIn, "AllowUsers root\n", true, []string{dropIn, `"AllowUsers root admin"`}},
		{dropIn, "DenyUsers *@*\n", true, []string{dropIn, "delete it"}},
	} {
		if err := os.WriteFile(tt.path, []byte(tt.content), 0o644); err != nil {
			t.Fatal(err)
		}
		restart := func() {
			output(t, "/usr/bin/systemctl", "daemon-reload")
			output(t, "/usr/bin/systemctl", "reset-failed", "ssh.service") // so many restarts are not allowed
			output(t, "/usr/bin/systemctl", "restart", "ssh.service")
		}
		if tt.restart {
			restart()
		}
		before := etc(t)
		text, err := simplePanel("setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
		for _, want := range tt.want {
			if err == nil || !strings.Contains(text, want) {
				t.Errorf("with %q: no %q: %v\n%s", tt.content, want, err, text)
			}
		}
		if changed := different(before, etc(t)); len(changed) > 0 {
			t.Errorf("the refused setup changed %v", changed)
		}
		if err := os.Remove(tt.path); err != nil {
			t.Fatal(err)
		}
		if tt.restart {
			restart()
		}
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
	checkRefusals(t, public)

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
	first.killAt("[ 2/14]")
	for _, stop := range []struct {
		step  string
		after time.Duration
		sig   syscall.Signal
	}{
		{"Setting up fail2ban", 0, syscall.SIGKILL}, // in the middle of dpkg
		{"[ 4/14]", 0, syscall.SIGKILL},
		{"[ 5/14]", 0, syscall.SIGKILL},
		{"[ 8/14]", 2 * time.Second, syscall.SIGHUP}, // the connection is lost
		{"Setting up php" + setupPHP + "-common", 0, syscall.SIGKILL},
		{"[10/14]", 0, syscall.SIGINT},
		{"Creating the repository", 0, syscall.SIGKILL},
		{"[12/14]", 0, syscall.SIGKILL},
		{"[14/14]", 0, syscall.SIGKILL},
	} {
		runUntil(t, stop.step, stop.after, stop.sig)
	}
	// As if restic had been killed after the key of the repository and before its config.
	if err := os.Remove("/var/backups/simple-panel/config"); err != nil {
		t.Fatal(err)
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
	if sig != syscall.SIGKILL && !strings.Contains(out.String(), `Run "sudo simple-panel setup" again to continue`) {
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
	// Between two texts, a command may open a place for backups and read what is in it.
	within(p.t, time.Minute, fmt.Sprintf("%q on the terminal", text), func() bool {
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
