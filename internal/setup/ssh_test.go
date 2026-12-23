package setup

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

const authFile = "/tmp/sshauth.abc"

// ready is a server after the setup, on which SSH still accepts passwords.
func ready(t *testing.T) *host {
	t.Helper()
	h := newHost(t)
	h.write("/etc/ssh/sshd_config.d/50-cloud-init.conf", "PasswordAuthentication yes\n")
	h.mustSetup(answers())
	h.write(authFile, "publickey "+testKey+"\n")
	h.start(h.root)
	return h
}

// session is the environment of a command that admin has started with sudo.
func session(changes ...string) func(string) string {
	env := map[string]string{"SUDO_USER": "admin", "SUDO_UID": strconv.Itoa(max(os.Getuid(), 1)), "SSH_USER_AUTH": authFile}
	for i := 0; i < len(changes); i += 2 {
		env[changes[i]] = changes[i+1]
	}
	return func(name string) string { return env[name] }
}

func open(h *host) bool {
	conf := h.sshdConfig()
	return strings.Contains(conf, "passwordauthentication yes") && strings.Contains(conf, "permitrootlogin without-password")
}

func TestSetupLeavesSSHLoginsAsTheyAre(t *testing.T) {
	h := ready(t)
	if !open(h) || !strings.Contains(h.loaded[sshService], "exposeauthinfo yes") {
		t.Errorf("sshd uses:\n%s", h.loaded[sshService])
	}
}

func TestConfirmSSHTurnsPasswordsAndRootOff(t *testing.T) {
	h := ready(t)
	if err := h.ConfirmSSH(t.Context(), session()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"passwordauthentication no", "kbdinteractiveauthentication no", "permitrootlogin no", "exposeauthinfo yes"} {
		if !strings.Contains(h.loaded[sshService], want) {
			t.Errorf("sshd does not use %q:\n%s", want, h.loaded[sshService])
		}
	}
	golden(t, "sshd-confirmed.conf", []byte(h.read(sshDropIn)))

	// Again, now from anywhere.
	calls := len(h.Calls())
	if err := h.ConfirmSSH(t.Context(), func(string) string { return "" }); err != nil || len(h.Calls()) != calls+1 {
		t.Errorf("a second time: %v, %v", err, h.lines()[calls:])
	}
	// The setup does not take it back.
	h.mustSetup(answers())
	if open(h) || strings.Contains(h.out.String(), "NEXT STEP") {
		t.Errorf("the setup opened SSH again:\n%s", h.out)
	}
}

func TestConfirmSSHRefusesOtherSessions(t *testing.T) {
	for name, tt := range map[string]struct {
		env  func(string) string
		auth string // content of the file
		want string
	}{
		"root":               {session("SUDO_USER", "", "SUDO_UID", ""), "publickey x\n", "not as root"},
		"sudo by root":       {session("SUDO_USER", "root", "SUDO_UID", "0"), "publickey x\n", "not as root"},
		"console":            {session("SSH_USER_AUTH", ""), "", "not an SSH session"},
		"ended session":      {session("SSH_USER_AUTH", "/tmp/sshauth.gone"), "", "has ended"},
		"password":           {session(), "password\n", "opened with password"},
		"keyboard":           {session(), "keyboard-interactive\n", "opened with keyboard-interactive"},
		"key and password":   {session(), "publickey ssh-ed25519 AAAA\npassword\n", "opened with password"},
		"empty":              {session(), "", "unknown method"},
		"session of another": {session("SUDO_UID", "54321"), "publickey x\n", "not opened by admin"},
		"directory":          {session("SSH_USER_AUTH", "/tmp"), "", "not opened by admin"},
	} {
		h := ready(t)
		h.owner = func(uid, gid int) (int, int) { return uid, gid }
		h.write(authFile, tt.auth)
		before := h.snapshot()
		calls := len(h.Calls())
		err := h.ConfirmSSH(t.Context(), tt.env)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
		if len(h.snapshot()) != len(before) || !open(h) {
			t.Errorf("%s: something was changed", name)
		}
		for _, line := range h.lines()[calls:] {
			if line != "/usr/sbin/sshd -T" {
				t.Errorf("%s: ran %s", name, line)
			}
		}
	}
}

func TestConfirmSSHRollsBack(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(*host)
		want    string
	}{
		"invalid configuration": {func(h *host) { h.fail["/usr/sbin/sshd -t"] = "bad line" }, "bad line"},
		"reload fails":          {func(h *host) { h.fail["systemctl reload ssh.service"] = "no reload" }, "no reload"},
		"another file is first": {func(h *host) { h.write("/etc/ssh/sshd_config.d/00-a.conf", "PasswordAuthentication yes\n") }, "would still accept"},
		"root by another file":  {func(h *host) { h.write("/etc/ssh/sshd_config.d/00-a.conf", "PermitRootLogin yes\n") }, "would still accept"},
		"sshd does not come back": {func(h *host) {
			h.greeting = func(context.Context, string) (string, error) { return "", errors.New("connection refused") }
		}, "connection refused"},
		"something else answers": {func(h *host) {
			h.greeting = func(context.Context, string) (string, error) { return "HTTP/1.1 400\r\n", nil }
		}, "something else than sshd"},
	} {
		h := ready(t)
		tt.prepare(h)
		err := h.ConfirmSSH(t.Context(), session())
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
		if h.read(sshDropIn) != string(render("sshd.conf", false)) {
			t.Errorf("%s: the drop-in stays:\n%s", name, h.read(sshDropIn))
		}
		if strings.Contains(h.loaded[sshService], "passwordauthentication no") {
			t.Errorf("%s: sshd still uses it", name)
		}
	}
}

func TestConfirmSSHRefusesOpenMatchBlocks(t *testing.T) {
	for conf, refused := range map[string]bool{
		"Match Address 192.0.2.0/24\n  PasswordAuthentication yes\n":    true,
		"match user root\n\tpermitrootlogin prohibit-password\n":        true,
		"Match Group x\nPasswordAuthentication=\"yes\"\n":               true,
		"Match Group sp-sites\n  PasswordAuthentication no\n":           false,
		"Match Group sp-sites\n  # PasswordAuthentication yes\n X no\n": false,
	} {
		h := ready(t)
		h.write("/etc/ssh/sshd_config", h.read("/etc/ssh/sshd_config")+conf)
		err := h.ConfirmSSH(t.Context(), session())
		if (err != nil) != refused || open(h) != refused {
			t.Errorf("%q: %v", conf, err)
		}
	}
}

func TestSetupReportsAnotherFileThatHidesTheSession(t *testing.T) {
	h := newHost(t)
	h.write("/etc/ssh/sshd_config.d/00-a.conf", "ExposeAuthInfo no\n")
	err := h.setup(answers())
	if err == nil || !strings.Contains(err.Error(), "ExposeAuthInfo") {
		t.Errorf("error %v", err)
	}
	if ok, _ := h.exists(sshDropIn); ok {
		t.Error("the drop-in stays")
	}
}
