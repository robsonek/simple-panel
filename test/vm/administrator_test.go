//go:build vm

package vm

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// people are the users with a number that Debian gives to people.
func people(t *testing.T) string {
	t.Helper()
	return output(t, "/usr/bin/awk", "-F:", "$3 == 0 || $3 >= 1000 && $3 < 20000 { print $1, $6, $7 }", "/etc/passwd")
}

func passwordsForSSH(t *testing.T) {
	t.Helper()
	if err := os.WriteFile("/etc/ssh/sshd_config.d/50-cloud-init.conf", []byte("PasswordAuthentication yes\nPermitRootLogin yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "restart", "ssh.service")
}

// Somebody has nothing but root, whose key only prints a hint so far, as in the images of cloud providers. He keeps root, and
// with "ssh confirm" his key is the only way in.
func TestSetupStartedByRoot(t *testing.T) {
	freshInstall(t)
	defer holdDailyApt(t)()
	outsideNetwork(t)
	hintKey, hint := newKey(t, "hint")
	key, public := newKey(t, "root")
	if err := os.MkdirAll("/root/.ssh", 0o700); err != nil {
		t.Fatal(err)
	}
	const keys = "/root/.ssh/authorized_keys"
	forced := `no-port-forwarding,command="echo use another name" ` + hint + "\n"
	if err := os.WriteFile(keys, []byte(forced), 0o600); err != nil {
		t.Fatal(err)
	}
	passwordsForSSH(t)
	startedBy(t, "")
	before := people(t)
	if text, err := simplePanel("setup", "--non-interactive", "--email", "a@example.com"); err == nil || !strings.Contains(text, "--admin-key") || !strings.Contains(text, "The administrator of this server is root") {
		t.Errorf("without a key that lets him in: %v\n%s", err, text)
	}
	// sshd takes the first line with a key, so the same one again would not help him.
	if text, err := simplePanel("setup", "--non-interactive", "--email", "a@example.com", "--admin-key", hint); err == nil || !strings.Contains(text, "line 1 of "+keys+" has it already, and there it only runs a command") {
		t.Errorf("with the key of the provider: %v\n%s", err, text)
	}
	out := mustRun(t, "setup", "--non-interactive", "--email", "a@example.com", "--admin-key", public)
	t.Logf("simple-panel setup:\n%s", out)
	if !strings.Contains(string(out), "ssh root@") {
		t.Error("the end does not name root")
	}
	if now := people(t); now != before {
		t.Errorf("users before:\n%s\nand after:\n%s", before, now)
	}
	if now, err := os.ReadFile(keys); err != nil || string(now) != forced+public+"\n" {
		t.Errorf("keys of root: %v %q", err, now)
	}
	password := out.emergency(t)
	login := func(from int, by proof, command string) (string, error) {
		t.Helper()
		return ssh(t, clientIP(from), "root@"+serverIP, by, command)
	}
	if text, err := login(20, proof{password: password}, "simple-panel ssh confirm"); err == nil || !strings.Contains(text, "opened with password") {
		t.Errorf("confirm from a session with a password: %v\n%s", err, text)
	}
	if text, _ := login(21, proof{key: hintKey}, "simple-panel ssh confirm"); !strings.Contains(text, "use another name") || strings.Contains(text, "Done.") {
		t.Errorf("the key with a hint: %s", text)
	}
	text, err := login(22, proof{key: key}, "simple-panel ssh confirm")
	if err != nil || !strings.Contains(text, "only keys now, also from root") {
		t.Fatalf("confirm with the key: %v\n%s", err, text)
	}
	closed := func(when string) {
		t.Helper()
		if out, err := login(22, proof{key: key}, "id -u"); err != nil || strings.TrimSpace(out) != "0" {
			t.Errorf("%s, root cannot log in any more: %v %s", when, err, out)
		}
		if out, err := login(23, proof{password: password}, "true"); err == nil || !strings.Contains(out, "Permission denied (publickey)") {
			t.Errorf("%s, a password: %v %s", when, err, out)
		}
	}
	closed("afterwards")
	if out := mustRun(t, "setup", "--non-interactive"); !strings.Contains(string(out), "The server is ready.") || strings.Contains(string(out), "ssh confirm") {
		t.Errorf("a later setup:\n%s", out)
	}
	closed("after another setup")
}

// Somebody has a user of his own, with a key and a password that sudo asks for. The setup changes nothing about him.
func TestSetupStartedWithAPasswordForSudo(t *testing.T) {
	freshInstall(t)
	defer holdDailyApt(t)()
	outsideNetwork(t)
	key, public := newKey(t, "ola")
	const password = "password-of-ola"
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "--groups", "sudo", "ola")
	chpasswd := exec.Command("/usr/sbin/chpasswd")
	chpasswd.Stdin = strings.NewReader("ola:" + password + "\n")
	if err := chpasswd.Run(); err != nil {
		t.Fatal(err)
	}
	const keys = "/home/ola/.ssh/authorized_keys"
	output(t, "/usr/bin/install", "-d", "-o", "ola", "-g", "ola", "-m", "0700", "/home/ola/.ssh")
	if err := os.WriteFile(keys, []byte(public+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/chown", "ola:ola", keys)
	passwordsForSSH(t)
	before, shadow := people(t), output(t, "/usr/bin/getent", "shadow", "ola")

	// With the real sudo, in a session of his own.
	sudo := func(command string) (string, error) {
		t.Helper()
		return ssh(t, clientIP(2), "ola@"+serverIP, proof{key: key}, "echo "+password+" | sudo -S "+command)
	}
	out, err := sudo("simple-panel setup --non-interactive --email a@example.com")
	t.Logf("simple-panel setup:\n%s", out)
	if err != nil || !strings.Contains(out, "The administrator of this server is ola, who has started this with sudo") || !strings.Contains(out, "ssh ola@") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(out, "Emergency password") || output(t, "/usr/bin/getent", "shadow", "ola") != shadow || people(t) != before {
		t.Error("the setup has changed something about users")
	}
	if now, err := os.ReadFile(keys); err != nil || string(now) != public+"\n" {
		t.Errorf("his keys: %v %q", err, now)
	}
	if out, err := ssh(t, clientIP(2), "ola@"+serverIP, proof{key: key}, "sudo -n true"); err == nil {
		t.Errorf("sudo asks for no password any more: %s", out)
	}
	if out, err := sudo("simple-panel ssh confirm"); err != nil || !strings.Contains(out, "root cannot log in over SSH") {
		t.Fatalf("confirm: %v\n%s", err, out)
	}
	checkSSHClosed(t, true)
	if out, err := sudo("id -u"); err != nil || !strings.HasSuffix(strings.TrimSpace(out), "0") {
		t.Errorf("he cannot become root any more: %v %s", err, out)
	}
}
