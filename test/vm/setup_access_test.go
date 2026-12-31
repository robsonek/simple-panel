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

	// What sshd does with the groups of the administrator counts as well.
	const blocks = "/etc/ssh/sshd_config.d/70-blocks.conf"
	block := func(conf string) {
		t.Helper()
		if err := os.WriteFile(blocks, []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	answers := []string{"setup", "--non-interactive", "--domain", "panel.test", "--email", "admin@example.com", "--admin-key", public}
	block("Match Group admin\nAllowGroups wheel\n")
	if text, err := simplePanel(answers...); err == nil || !strings.Contains(text, `does not let the user admin in: `+blocks+` has the line "AllowGroups wheel" below "Match Group admin"`) {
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
	if jails, err := os.ReadFile("/etc/fail2ban/jail.d/simple-panel.conf"); err != nil || strings.Count(string(jails), "port = 2222\n") != 1 {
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

	// Before: everything works as it did, and the panel recommends to change that.
	for _, a := range attempts {
		if out, err := login(a.user, a.by, "true"); err != nil {
			t.Errorf("before: %s: %v %s", a.name, err, out)
		}
	}
	b := newBrowser(clientIP(2))
	b.gate = out.gate(t)
	totp := b.createAccount(t, out.link(t), "admin")
	b.signIn(t, "admin", totp)
	const command = "sudo simple-panel ssh confirm"
	if page := b.get(t, "/server"); !strings.Contains(page.body, command) {
		t.Errorf("no recommendation in the panel: %d", page.status)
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
	if page := b.get(t, "/server"); page.status != 200 || strings.Contains(page.body, command) {
		t.Errorf("the panel still recommends it: %d", page.status)
	}
	if screen := console(t, "admin", emergency, "sudo id"); !strings.Contains(screen, "uid=0(root)") {
		t.Errorf("the emergency password at the console:\n%s", screen)
	}
	again := mustRun(t, "setup", "--non-interactive")
	checkSSHClosed(t, true)
	if strings.Contains(string(again), command) {
		t.Errorf("the setup asks for the confirmation again:\n%s", again)
	}
	// The file was edited, and the setup writes it anew.
	const dropIn = "/etc/ssh/sshd_config.d/00-simple-panel.conf"
	if err := os.WriteFile(dropIn, []byte("# mine\nExposeAuthInfo yes\nPasswordAuthentication no\nPermitRootLogin no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "setup", "--non-interactive")
	checkSSHClosed(t, true)
	// It is gone, and passwords would be on again after the next start of sshd. The setup says so and leaves SSH alone.
	time.Sleep(1100 * time.Millisecond) // systemd says when sshd was reloaded in seconds
	if err := os.Remove(dropIn); err != nil {
		t.Fatal(err)
	}
	if out, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(out, dropIn+" is gone") || strings.Contains(out, "reload ssh") || exists(dropIn)() {
		t.Errorf("the setup without the file of the panel: %v\n%s", err, out)
	}
	if out, err := refusedLogin("admin", proof{password: emergency}); err == nil || !strings.Contains(out, "Permission denied (publickey)") {
		t.Errorf("a password, after the file of the panel was gone: %v %s", err, out)
	}
	if text, err := login("admin", proof{key: key}, "sudo simple-panel ssh confirm"); err != nil {
		t.Errorf("confirm without the file of the panel: %v\n%s", err, text)
	}
	checkSSHClosed(t, true)
	// Somebody has let root in again on purpose.
	if err := os.WriteFile(dropIn, []byte("ExposeAuthInfo yes\nPasswordAuthentication no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(out, "SSH accepts passwords or logins of root again") {
		t.Errorf("the setup does not say that something is on again: %v\n%s", err, out)
	}
	if out, err := login("root", proof{key: rootKey}, "true"); err != nil {
		t.Errorf("the setup has shut root out: %v %s", err, out)
	}
	if text, err := login("admin", proof{key: key}, "sudo simple-panel ssh confirm"); err != nil {
		t.Errorf("confirm once more: %v\n%s", err, text)
	}
	checkSSHClosed(t, true)
	if out, err := refusedLogin("root", proof{key: rootKey}); err == nil {
		t.Errorf("root can log in again: %s", out)
	}
	// The server is started without an SSH server, and somebody runs the setup at the console.
	output(t, "/usr/bin/systemctl", "stop", "ssh.service")
	mustRun(t, "setup", "--non-interactive")
	if out, err := login("admin", proof{key: key}, "true"); err != nil {
		t.Errorf("SSH does not run again: %v %s", err, out)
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
	if out := mustRun(t, "setup", "--non-interactive"); !strings.Contains(string(out), "\nThe server is ready.\n") {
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
		for _, want := range []string{fmt.Sprintf("listens on port %d,", from), fmt.Sprintf("say port %d", to), "systemctl reload ssh"} {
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
	if jails, err := os.ReadFile("/etc/fail2ban/jail.d/simple-panel.conf"); err != nil || strings.Count(string(jails), fmt.Sprintf("port = %d\n", to)) != 1 {
		t.Errorf("fail2ban does not know the new port: %v\n%s", err, jails)
	}

	// Rules by hand for the port of SSH take the place of that of the panel. Neither the command nor the setup has anything against
	// them, and afterwards that of the panel is back.
	for _, action := range []string{"allow", "limit"} {
		output(t, "/usr/sbin/ufw", action, fmt.Sprintf("%d/tcp", to))
		if out, err := login(to, "sudo simple-panel ssh confirm"); err != nil {
			t.Errorf("confirm after \"ufw %s\": %v\n%s", action, err, out)
		}
		output(t, "/usr/sbin/ufw", action, fmt.Sprintf("%d/tcp", to))
		out := mustRun(t, "setup", "--non-interactive")
		if named := strings.Contains(string(out), fmt.Sprintf("Removing a rule of the firewall: ufw limit %d/tcp\n", to)); named != (action == "limit") {
			t.Errorf("setup after \"ufw %s\":\n%s", action, out)
		}
		if rules := output(t, "/usr/sbin/ufw", "show", "added"); strings.Count(rules, fmt.Sprintf("ufw allow %d/tcp comment 'simple-panel: SSH'\n", to)) != 1 || strings.Contains(rules, "limit") {
			t.Errorf("rules after \"ufw %s\" and the setup:\n%s", action, rules)
		}
	}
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
		if a := b.get(t, "http://panel.test"+path); a.status != 302 || a.header.Get("Location") != "https://panel.test"+want {
			t.Errorf("%s on port 80: %d %s", path, a.status, a.header.Get("Location"))
		}
	}
	if a := b.get(t, "http://panel.test/.well-known/acme-challenge/none"); a.status != 404 {
		t.Errorf("unknown challenge: %d", a.status)
	}
	for _, name := range []string{"panel.test", serverIP} {
		if a := b.get(t, "https://"+name+"/"); a.status != 303 {
			t.Errorf("https://%s/: %d", name, a.status)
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
	// Everybody behind the address keeps the websites, and the panel with them.
	for port, want := range map[int]bool{22: false, 443: true, 80: true} {
		eventually(t, fmt.Sprintf("%s reaches port %d: %v", address, port, want), func() bool { return reaches(address, host, port) == want })
	}
}

func checkFree(t *testing.T, address string) {
	t.Helper()
	if banned("sshd", address) {
		t.Errorf("%s is banned", address)
	}
	if !strings.Contains(address, ":") && strings.HasPrefix(address, "198.18.0.") {
		if !reaches(address, serverIP, 22) || !reaches(address, serverIP, 443) {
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
	// An earlier run was killed before it got to the administrator.
	record := fmt.Sprintf(`{"Email": "admin@example.com", "AdminUser": "admin", "AdminKey": %q, "EmergencyPassword": true, "NoGate": true}`, public)
	if err := os.WriteFile("/etc/simple-panel/setup.json", []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, "setup", "--non-interactive")
	if out.gate(t) != "" {
		t.Error("a new server has a password in front of the panel")
	}
	gate := withGate(t)
	admin := credential(t, "admin")
	checkOwner(t, "/home/admin/.ssh/authorized_keys", admin.Uid, admin.Gid, 0o600)

	for jail, want := range map[string]string{"sshd": "_SYSTEMD_UNIT=ssh.service"} {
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
			"User-Agent", clientIP(10)+" login failed")
	}

	// Wrong passwords in front of the panel, in whatever way they look like something else.
	clumsy := newBrowser(clientIP(12))
	for _, wrong := range []string{"panel:wrong", "x\n" + clientIP(15) + " login failed:x", ":", "team:" + strings.Repeat("x", 2000)} {
		clumsy.gate = wrong
		if a := clumsy.get(t, "/login"); a.status != 401 {
			t.Errorf("in front of the panel with %.20q: %d", wrong, a.status)
		}
	}
	clumsy.gate = gate
	if a := clumsy.get(t, "/login"); a.status != 200 {
		t.Errorf("after four mistakes: %d", a.status)
	}

	// The panel itself makes an address wait, and only at the panel. Whoever has signed in with his browser goes on there.
	owner := newBrowser(clientIP(16))
	owner.gate = gate
	totp := owner.createAccount(t, out.link(t), "admin")
	owner.signIn(t, "admin", totp)
	owner.post(t, "/logout", url.Values{}, "Origin", owner.base)
	guesser := newBrowser(clientIP(16))
	guesser.gate = gate
	victims := []string{"8.8.8.8", clientIP(15)}
	for i, want := range []int{422, 422, 422, 422, 422, 429} {
		a := guesser.post(t, "/login", url.Values{"login": {fmt.Sprintf("x\n%s login failed", victims[1])}, "password": {"x"}, "code": {fmt.Sprint(i)}})
		if a.status != want {
			t.Errorf("wrong password %d: %d, want %d", i+1, a.status, want)
		}
	}
	checkFree(t, clientIP(16))
	owner.freshCode(t)
	owner.signIn(t, "admin", totp)

	if out, err := ssh(t, clientIP(17), "admin@"+serverIP, proof{password: "wrong", tries: 5}, "true"); err == nil {
		t.Errorf("SSH accepts a wrong password: %s", out)
	}
	checkBanned(t, "sshd", clientIP(17))

	for _, address := range append(victims, clientIP(10), clientIP(12), clientIP(16)) {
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
	checkBanned(t, "sshd", clientIP(18))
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
	const dropIn = "/etc/ssh/sshd_config.d/10-sp-test.conf"
	for content, want := range map[string]string{"AllowUsers root\n": `"AllowUsers root admin"`, "DenyUsers *@*\n": "delete it"} {
		if err := os.WriteFile(dropIn, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		before := etc(t)
		text, err := simplePanel("setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
		if changed := different(before, etc(t)); len(changed) > 0 {
			t.Errorf("the refused setup changed %v", changed)
		}
		if err == nil || !strings.Contains(text, dropIn) || !strings.Contains(text, want) {
			t.Errorf("with %q: %v\n%s", content, err, text)
		}
		if err := os.Remove(dropIn); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSetupInterrupted(t *testing.T) {
	freshInstall(t)
	_, public := newKey(t, "eve")

	checkRefusals(t, public)

	// An administrator who was there before.
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "eve")
	chpasswd := exec.Command("/usr/sbin/chpasswd")
	chpasswd.Stdin = strings.NewReader("eve:password-of-eve\n")
	if err := chpasswd.Run(); err != nil {
		t.Fatal(err)
	}
	shadow := output(t, "/usr/bin/getent", "shadow", "eve")
	const oldKey = `command="echo a hint" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE3dLtrRaUJ/1hTAKl/OxpQ9Tx5N4eBYBnnNYRP2ztWT old`
	output(t, "/usr/bin/install", "-d", "-o", "eve", "-g", "eve", "-m", "0700", "/home/eve/.ssh")
	if err := os.WriteFile("/home/eve/.ssh/authorized_keys", []byte(oldKey), 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/chown", "eve:eve", "/home/eve/.ssh/authorized_keys")

	// The first run asks its questions on the terminal, although stdin is
	// something else, as in "curl ... | bash".
	startedBy(t, "eve")
	first := startOnTerminal(t, "simple-panel setup </dev/null")
	first.answer("Domain of the panel", "panel..test")
	first.answer("invalid domain", "panel.test")
	first.answer("E-mail address", "eve@example.com")
	first.answer("public SSH key", public)
	first.killAt("[ 2/15]")
	for _, stop := range []struct {
		step  string
		after time.Duration
		sig   syscall.Signal
	}{
		{"Setting up fail2ban", 0, syscall.SIGKILL}, // in the middle of dpkg
		{"[ 5/15]", 0, syscall.SIGKILL},
		{"[ 6/15]", 0, syscall.SIGKILL},
		{"[ 9/15]", 2 * time.Second, syscall.SIGHUP}, // the connection is lost
		{"Setting up php" + setupPHP + "-common", 0, syscall.SIGKILL},
		{"[11/15]", 0, syscall.SIGINT},
		{"Creating the repository", 0, syscall.SIGKILL},
		{"[13/15]", 0, syscall.SIGKILL},
		{"[15/15]", 0, syscall.SIGKILL},
	} {
		runUntil(t, stop.step, stop.after, stop.sig)
		if stop.step != "[ 9/15]" {
			continue
		}
		// Now the file of the setup for sshd is there. Another port that sshd has not read is no reason to have it read it.
		const port = "/etc/ssh/sshd_config.d/10-sp-test.conf"
		if err := os.WriteFile(port, []byte("Port 2222\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if text, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(text, "listens on port 22, and its files in /etc/ssh say port 2222") || !reachesHere(22) || reachesHere(2222) {
			t.Errorf("another port in the files: %v\n%s", err, text)
		}
		if err := os.Remove(port); err != nil {
			t.Fatal(err)
		}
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
	checkOpen(t, clientIP(2))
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
	limit  time.Duration // for each wait
}

// startOnTerminal starts a command of a shell, with others in front of it such as runuser.
func startOnTerminal(t *testing.T, command string, front ...string) *typist {
	t.Helper()
	args := append(front, "/usr/bin/script", "--quiet", "--return", "--command", command, "/dev/null")
	// Between two texts, a command may open a place for backups and read what is in it.
	p := &typist{t: t, cmd: exec.Command(args[0], args[1:]...), limit: time.Minute}
	p.cmd.Dir = "/"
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
	for deadline := time.Now().Add(p.limit); ; time.Sleep(200 * time.Millisecond) {
		screen := p.screen.String()
		if i := strings.Index(screen[p.seen:], text); i >= 0 {
			p.seen += i + len(text)
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("no %q on the terminal within %v:\n%s", text, p.limit, screen)
		}
	}
}

// ends waits until the command has ended, and returns all that was on the screen.
func (p *typist) ends(limit time.Duration) (string, error) {
	p.t.Helper()
	ended := make(chan error, 1)
	go func() { ended <- p.cmd.Wait() }()
	select {
	case err := <-ended:
		return strings.ReplaceAll(p.screen.String(), "\r", ""), err
	case <-time.After(limit):
		p.t.Fatalf("not at its end within %v:\n%s", limit, p.screen.String())
		return "", nil
	}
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
