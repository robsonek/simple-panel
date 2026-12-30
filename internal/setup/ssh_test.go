package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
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

	// Again. The files look right, but only a reload proves anything.
	calls := len(h.Calls())
	if err := h.ConfirmSSH(t.Context(), session()); err != nil {
		t.Errorf("a second time: %v", err)
	}
	if !slices.Contains(h.lines()[calls:], systemctl+" reload ssh.service") {
		t.Errorf("no reload the second time: %v", h.lines()[calls:])
	}
	// The setup does not take it back.
	h.mustSetup(answers())
	if open(h) || strings.Contains(h.out.String(), "YOU CAN ALSO") {
		t.Errorf("the setup opened SSH again:\n%s", h.out)
	}
}

// Started by root, there is nobody else who could log in.
func TestConfirmSSHOfRoot(t *testing.T) {
	asRoot := session("SUDO_USER", "", "SUDO_UID", "")
	server := func() *host {
		h := newHost(t)
		h.write("/etc/ssh/sshd_config.d/50-cloud-init.conf", "PasswordAuthentication yes\nPermitRootLogin yes\n")
		a := answers()
		a.AdminUser = "root"
		h.mustSetup(a)
		if !strings.Contains(h.out.String(), "This turns off passwords for SSH.") || !strings.Contains(h.out.String(), "It also works over SSH, until you have run") {
			t.Errorf("the end promises something else:\n%s", h.out)
		}
		h.write(authFile, "publickey "+testKey+"\n")
		h.start(h.root)
		return h
	}
	h := server()
	if err := h.ConfirmSSH(t.Context(), asRoot); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"passwordauthentication no", "kbdinteractiveauthentication no", "permitrootlogin prohibit-password"} {
		if !strings.Contains(h.loaded[sshService], want) {
			t.Errorf("sshd does not use %q:\n%s", want, h.loaded[sshService])
		}
	}
	if out := h.out.String(); !strings.Contains(out, "only keys now, also from root") || !strings.Contains(out, "log in as root") {
		t.Errorf("%s", out)
	}
	a := *h.Earlier()
	h.mustSetup(a)
	if conf := h.sshdConfig(); !strings.Contains(conf, "permitrootlogin prohibit-password") || !strings.Contains(h.out.String(), "The server is ready.") || strings.Contains(h.out.String(), "YOU CAN ALSO") {
		t.Errorf("a later setup: %s\n%s", conf, h.out)
	}
	// Whoever closes more keeps that, and whoever opens it again gets it closed as before.
	for content, want := range map[string]string{"ExposeAuthInfo yes\nPermitRootLogin no\n": "permitrootlogin no\n", "ExposeAuthInfo yes\n": "permitrootlogin prohibit-password\n"} {
		h.write(sshDropIn, content)
		_ = h.setup(a) // without root, nobody can log in, which is an error
		if conf := h.sshdConfig(); !strings.Contains(conf, want) || !strings.Contains(conf, "passwordauthentication no\n") {
			t.Errorf("%q: %s", content, conf)
		}
	}

	// A user with sudo and a key can do it as well. Root keeps what he had, and gets nothing back.
	for value, want := range map[string][2]string{
		"yes": {"prohibit-password", "also from root"}, "without-password": {"prohibit-password", "also from root"},
		"no": {"no", "root cannot log in over SSH"}, sshd.RootCommands: {sshd.RootCommands, "those of root can only run fixed commands, as before"},
	} {
		h = server()
		h.write("/etc/ssh/sshd_config.d/50-cloud-init.conf", "PasswordAuthentication yes\nPermitRootLogin "+value+"\n")
		if err := h.ConfirmSSH(t.Context(), session()); err != nil || !strings.Contains(h.loaded[sshService], "permitrootlogin "+want[0]+"\n") ||
			!strings.Contains(h.out.String(), want[1]) || strings.Contains(h.out.String(), "They cannot any more") {
			t.Errorf("%s: %v\n%s\n%s", value, err, h.loaded[sshService], h.out)
		}
		_ = h.setup(*h.Earlier()) // without a login for root it ends with an error
		if conf := h.sshdConfig(); !strings.Contains(conf, "permitrootlogin "+want[0]+"\n") {
			t.Errorf("%s, after another setup: %s", value, conf)
		}
	}
	// Nobody has shown that root can log in with a key if somebody else has opened the session, and then used su.
	h = server()
	h.owner = func(uid, gid int) (int, int) { return uid, gid }
	if err := h.ConfirmSSH(t.Context(), asRoot); os.Getuid() != 0 && (err == nil || !strings.Contains(err.Error(), "not opened by root")) {
		t.Errorf("su from another session: %v", err)
	}
	// Without passwords, a block for root lets him in with a key alone.
	h = server()
	h.write("/etc/ssh/sshd_config", h.read("/etc/ssh/sshd_config")+"Match Address 192.0.2.0/24\n  PermitRootLogin yes\n")
	if err := h.ConfirmSSH(t.Context(), asRoot); err != nil {
		t.Error(err)
	}
}

func TestConfirmSSHRefusesOtherSessions(t *testing.T) {
	t.Parallel()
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
		asks := regexp.MustCompile(`^/usr/sbin/sshd -T$|^/usr/sbin/ufw (show added|status verbose)$`)
		err := h.ConfirmSSH(t.Context(), tt.env)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
		if len(h.snapshot()) != len(before) || !open(h) {
			t.Errorf("%s: something was changed", name)
		}
		for _, line := range h.lines()[calls:] {
			if !asks.MatchString(line) {
				t.Errorf("%s: ran %s", name, line)
			}
		}
	}
}

func TestConfirmSSHRollsBack(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		prepare func(*host)
		want    string
	}{
		"invalid configuration":  {func(h *host) { h.fail["/usr/sbin/sshd -t"] = "bad line" }, "bad line"},
		"reload fails":           {func(h *host) { h.fail["systemctl reload ssh.service"] = "no reload" }, "no reload"},
		"sshd goes on as before": {func(h *host) { h.deaf = true }, "still offers password"},
		"the firewall closes the port": {func(h *host) {
			h.before = func(line string) {
				if line == systemctl+" reload ssh.service" {
					h.rules = nil
				}
			}
		}, "port 22 is not open in the firewall"},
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
		if h.read(sshDropIn) != string(render("sshd.conf", closed{Keyboard: true})) {
			t.Errorf("%s: the drop-in stays:\n%s", name, h.read(sshDropIn))
		}
		if h.deaf = false; strings.Contains(h.loaded[sshService], "passwordauthentication no") {
			t.Errorf("%s: sshd still uses it", name)
		}
	}
}

func TestConfirmSSHRefusesOpenMatchBlocks(t *testing.T) {
	t.Parallel()
	for conf, refused := range map[string]bool{
		"Match Address 192.0.2.0/24\n  PasswordAuthentication yes\n":    true,
		"match user root\n\tpermitrootlogin prohibit-password\n":        true,
		"Match Group x\nPasswordAuthentication=\"yes\"\n":               true,
		"Include /etc/other/ssh.conf\n":                                 true,
		"Include extra.d/*.conf\n":                                      true,
		"Match Group sp-sites\n  PasswordAuthentication no\n":           false,
		"Match Group sp-sites\n  # PasswordAuthentication yes\n X no\n": false,
	} {
		h := ready(t)
		h.write("/etc/other/ssh.conf", "Match Address 192.0.2.0/24\nPermitRootLogin yes\n")
		h.write("/etc/ssh/extra.d/a.conf", "Include /etc/other/ssh.conf\n")
		h.write("/etc/ssh/sshd_config", h.read("/etc/ssh/sshd_config")+conf)
		err := h.ConfirmSSH(t.Context(), session())
		if (err != nil) != refused || open(h) != refused {
			t.Errorf("%q: %v", conf, err)
		}
	}
}

// What the agent writes for the users of sites is in the way of nothing.
func TestSetupAcceptsTheRulesForSites(t *testing.T) {
	rules, err := os.ReadFile("../agent/templates/sshd-sites.conf")
	if err != nil {
		t.Fatal(err)
	}
	h := ready(t)
	const path = "/etc/ssh/sshd_config.d/01-simple-panel-sites.conf"
	h.write(path, string(rules))
	h.write("/etc/passwd", h.read("/etc/passwd")+"sp_shop_test_123456:x:20000:20000::/:/bin/sh\n")
	if err := h.ConfirmSSH(t.Context(), session()); err != nil || open(h) {
		t.Errorf("confirm: %v, open: %v", err, open(h))
	}
	h.mustSetup(answers())
	if h.read(path) != string(rules) || open(h) {
		t.Error("another setup changed SSH")
	}
}

// Everything is closed already, but not for everybody.
func TestConfirmSSHLooksAtMatchBlocksFirst(t *testing.T) {
	h := ready(t)
	if err := h.ConfirmSSH(t.Context(), session()); err != nil {
		t.Fatal(err)
	}
	h.write("/etc/ssh/sshd_config", h.read("/etc/ssh/sshd_config")+"Match User root\n  PermitRootLogin yes\n")
	h.start(h.root)
	if err := h.ConfirmSSH(t.Context(), session()); err == nil || strings.Contains(h.out.String(), "already") {
		t.Errorf("confirmed with an open Match block: %v\n%s", err, h.out)
	}
}

// What sshd says about single users counts, in whatever way it got there.
func TestConfirmSSHAsksForSingleUsers(t *testing.T) {
	t.Parallel()
	for _, user := range []string{"root", "admin", "sp_shop_test_123456"} {
		h := ready(t)
		h.write("/etc/passwd", h.read("/etc/passwd")+"sp_shop_test_123456:x:20000:20000::/:/usr/sbin/nologin\n")
		handle := h.Handle
		h.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
			res, err := handle(c)
			if len(c.Args) == 3 && strings.HasPrefix(c.Args[2], "user="+user+",") {
				res.Stdout = strings.Replace(res.Stdout, "passwordauthentication no", "passwordauthentication yes", 1)
			}
			return res, err
		}
		if err := h.ConfirmSSH(t.Context(), session()); err == nil || !strings.Contains(err.Error(), user) || !open(h) {
			t.Errorf("%s: %v", user, err)
		}
	}
}

func TestConfirmSSHDoesNotMoveThePort(t *testing.T) {
	h := ready(t)
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	if err := h.ConfirmSSH(t.Context(), session()); err == nil || !strings.Contains(err.Error(), "2222") {
		t.Errorf("error %v", err)
	}
	if strings.Contains(h.loaded[sshService], "2222") {
		t.Error("sshd was made to listen on a port that the firewall closes")
	}
}

// A backup from another server can work like that, and would fail from then on without a word.
func TestConfirmSSHNamesTheKeysOfRoot(t *testing.T) {
	const text = "keys of root could run fixed commands"
	for value, want := range map[string]bool{"forced-commands-only": true, "prohibit-password": false} {
		h := ready(t)
		h.write("/etc/ssh/sshd_config.d/60-root.conf", "PermitRootLogin "+value+"\n")
		if err := h.ConfirmSSH(t.Context(), session()); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(h.out.String(), text); got != want {
			t.Errorf("%s: %s", value, h.out)
		}
	}
}

func TestSetupNeverLoosensSSH(t *testing.T) {
	t.Parallel()
	const all = "PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin no\n"
	forget := func(h *host) {
		h.write("/etc/simple-panel/setup.json", strings.Replace(h.read("/etc/simple-panel/setup.json"), `"SSHConfirmed": true`, `"SSHConfirmed": false`, 1))
	}
	for name, change := range map[string]func(*host){
		"another template": func(h *host) { h.write(sshDropIn, "# An older version wrote this.\nExposeAuthInfo yes\n"+all) },
		"another template, record lost": func(h *host) {
			forget(h)
			h.write(sshDropIn, "# An older version wrote this.\nExposeAuthInfo yes\n"+all)
		},
		"edited, record lost": func(h *host) {
			forget(h)
			h.write(sshDropIn, "permitrootlogin=no\n  passwordauthentication \"no\"\nKbdInteractiveAuthentication no\n")
		},
		"edited open": func(h *host) { h.write(sshDropIn, "ExposeAuthInfo yes\n") },
		"deleted":     func(h *host) { h.remove(sshDropIn) },
		"edited with an old name, record lost": func(h *host) {
			forget(h)
			h.write("/etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf\n")
			h.write(sshDropIn, strings.Replace(all, "KbdInteractive", "ChallengeResponse", 1))
		},
		"closed by another file": func(h *host) {
			forget(h)
			h.write("/etc/ssh/sshd_config.d/00-a.conf", all)
			h.remove(sshDropIn)
		},
	} {
		h := ready(t)
		if err := h.ConfirmSSH(t.Context(), session()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(h.read("/etc/simple-panel/setup.json"), `"SSHConfirmed": true`) {
			t.Fatal("the confirmation is not recorded")
		}
		change(h)
		h.mustSetup(answers())
		const again = "SSH accepted passwords and logins of root again"
		if said, want := strings.Contains(h.out.String(), again), name == "edited open" || name == "deleted"; said != want {
			t.Errorf("%s: told that something was turned off again: %v, want %v\n%s", name, said, want, h.out)
		}
		for _, want := range []string{"passwordauthentication no\n", "kbdinteractiveauthentication no\n", "permitrootlogin no\n"} {
			if !strings.Contains(h.sshdConfig(), want) {
				t.Errorf("%s: the setup turned %q back on:\n%s", name, want, h.read(sshDropIn))
			}
		}
	}
	// What the owner has turned off in part stays off, and the rest stays on.
	h := ready(t)
	h.write(sshDropIn, "PasswordAuthentication no\n")
	h.mustSetup(answers())
	if conf := h.sshdConfig(); !strings.Contains(conf, "passwordauthentication no") || !strings.Contains(conf, "permitrootlogin without-password") {
		t.Errorf("partly closed:\n%s", conf)
	}
}

func TestWhatIsMoreOpenThanBefore(t *testing.T) {
	conf := func(password bool, root string) sshd.Config {
		return sshd.Config{Password: password, Settings: map[string][]string{"permitrootlogin": {root}}}
	}
	order := []string{"no", "forced-commands-only", "without-password", "yes"}
	for i, before := range order {
		for j, now := range order {
			if got := moreOpen(conf(true, before), conf(true, now)); got != (j > i) {
				t.Errorf("%s, then %s: %v", before, now, got)
			}
			// Without passwords, the last two are the same.
			if got := moreOpen(conf(false, before), conf(false, now)); got != (min(j, 2) > min(i, 2)) {
				t.Errorf("without passwords, %s, then %s: %v", before, now, got)
			}
		}
	}
	if !moreOpen(conf(false, "no"), conf(true, "no")) || moreOpen(conf(true, "no"), conf(false, "no")) || !moreOpen(sshd.Config{}, sshd.Config{Keyboard: true}) {
		t.Error("passwords do not count")
	}
}

// Whatever the drop-in and a file after it say about root, he never gets in with more than before, neither after a setup nor
// after the confirmation.
func TestRootIsNeverLetInWithMore(t *testing.T) {
	t.Parallel()
	values := []string{"", "no", "forced-commands-only", "prohibit-password", "yes"}
	line := func(value string) string {
		if value == "" {
			return ""
		}
		return "PermitRootLogin " + value + "\n"
	}
	open := func(h *host) int {
		t.Helper()
		conf, err := sshd.Effective(t.Context(), h.run)
		if err != nil {
			t.Fatal(err)
		}
		return sshd.RootNow(conf)
	}
	for _, administrator := range []string{"admin", "root"} {
		a := answers()
		a.AdminUser = administrator
		for _, present := range values {
			for _, other := range append(values, "without-password") { // its old name
				for _, confirm := range []bool{false, true} {
					name := fmt.Sprintf("%s, the drop-in %q, another file %q, confirm %v", administrator, present, other, confirm)
					h := newHost(t)
					h.write("/etc/ssh/sshd_config.d/50-cloud-init.conf", "PasswordAuthentication yes\n")
					h.mustSetup(a)
					h.write(authFile, "publickey "+testKey+"\n")
					h.write("/etc/ssh/sshd_config.d/60-provider.conf", line(other))
					h.write(sshDropIn, "ExposeAuthInfo yes\n"+line(present))
					h.start(h.root)
					before := open(h)
					limit := before
					if confirm {
						if err := h.ConfirmSSH(t.Context(), session()); err != nil {
							t.Errorf("%s: %v", name, err)
						}
						if limit = min(limit, sshd.RootOpen(sshd.RootWithKey)); administrator != "root" {
							limit = 0
						}
					} else {
						_ = h.setup(a) // it can end with an error, because root as the administrator needs a login
					}
					// The setup takes a "yes" out of its own file, which only counts there.
					if now := open(h); now > limit || now < limit && (confirm || present != "yes") {
						t.Errorf("%s: %q before, and now %q, want %q\n%s", name, sshd.RootLogins[before], sshd.RootLogins[now], sshd.RootLogins[limit], h.read(sshDropIn))
					}
					// Nor if the setup runs once more, and what the other file says is gone.
					h.write("/etc/ssh/sshd_config.d/60-provider.conf", "PermitRootLogin yes\n")
					was := open(h)
					_ = h.setup(a) // as above
					if now := open(h); now > was || confirm && now > limit {
						t.Errorf("%s, and another file opens it: %q\n%s", name, sshd.RootLogins[now], h.read(sshDropIn))
					}
				}
			}
		}
	}
}

func TestMatchBlockInTheDropInIsNotForEverybody(t *testing.T) {
	h := ready(t)
	h.write(sshDropIn, "ExposeAuthInfo yes\nMatch User bob\n  PasswordAuthentication no\n  PermitRootLogin no\n")
	h.mustSetup(answers())
	if !open(h) {
		t.Errorf("SSH was closed without a confirmation:\n%s", h.read(sshDropIn))
	}
}

func TestConfirmSSHDoesNotTrustTheFiles(t *testing.T) {
	h := ready(t)
	if err := h.ConfirmSSH(t.Context(), session()); err != nil {
		t.Fatal(err)
	}
	// The running sshd has read something else.
	h.loaded[sshService] = "passwordauthentication yes\npermitrootlogin yes\n"
	if err := h.ConfirmSSH(t.Context(), session("SSH_USER_AUTH", "")); err == nil {
		t.Error("the console may close what this sshd still allows")
	}
	if err := h.ConfirmSSH(t.Context(), session()); err != nil || !strings.Contains(h.loaded[sshService], "passwordauthentication no") {
		t.Errorf("%v: sshd uses\n%s", err, h.loaded[sshService])
	}
}

func TestConfirmSSHChecksWhoIsLetInBeforeTheReload(t *testing.T) {
	t.Parallel()
	for conf, want := range map[string]string{
		"AllowUsers root\n": "AllowUsers root admin", "DenyUsers admin@*\n": "delete it", "AllowGroups x\n": "AllowGroups x admin", "DenyGroups admin\n": "delete it",
	} {
		h := ready(t)
		// At the last moment, after everything else was looked at.
		h.before = func(line string) {
			if line == "/usr/sbin/sshd -t" {
				h.write("/etc/ssh/sshd_config.d/70-users.conf", conf)
			}
		}
		calls := len(h.Calls())
		err := h.ConfirmSSH(t.Context(), session())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", conf, err)
		}
		if slices.ContainsFunc(h.lines()[calls:], func(l string) bool { return strings.Contains(l, "reload") }) || !open(h) {
			t.Errorf("%q: sshd was reloaded or the drop-in stays", conf)
		}
	}
}

// The owner moves SSH to another port on a server that is set up.
func TestMovingSSHLocksNobodyOut(t *testing.T) {
	t.Parallel()
	const move = "/etc/ssh/sshd_config.d/10-port.conf"
	rule := func(port string) string { return "ufw allow " + port + "/tcp comment 'simple-panel: SSH'\n" }
	for name, command := range map[string]func(*host) error{
		"setup":       func(h *host) error { return h.setup(answers()) },
		"ssh confirm": func(h *host) error { return h.ConfirmSSH(h.t.Context(), session()) },
	} {
		h := ready(t)
		h.write(move, "Port 2222\n")
		err := command(h)
		for _, want := range []string{"PID 650", "port 22,", "port 2222", "open in the firewall", "systemctl reload ssh"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: no %q in: %v", name, want, err)
			}
		}
		if !slices.Contains(h.rules, rule("22")) || !slices.Contains(h.rules, rule("2222")) {
			t.Fatalf("%s: rules %v", name, h.rules)
		}
		if strings.Contains(h.loaded[sshService], "2222") {
			t.Errorf("%s: sshd was reloaded", name)
		}
		h.systemctl([]string{"reload", sshService})
		h.mustSetup(answers())
		if slices.Contains(h.rules, rule("22")) || !slices.Contains(h.rules, rule("2222")) {
			t.Errorf("%s: rules afterwards %v", name, h.rules)
		}
		if strings.Count(h.read(jailConf), "port = 2222\n") != 1 { // the jail of SSH
			t.Errorf("%s: jails\n%s", name, h.read(jailConf))
		}
		h.start(h.root)
		if err := h.ConfirmSSH(t.Context(), session()); err != nil {
			t.Errorf("%s: confirm afterwards: %v", name, err)
		}
	}

	// Another reason to refuse, and even a configuration that does not work.
	h := ready(t)
	h.packages["apache2"] = "installed"
	h.write(move, "Port 2222\n")
	if err := h.setup(answers()); err == nil || !slices.Contains(h.rules, rule("2222")) {
		t.Errorf("Apache: %v, rules %v", err, h.rules)
	}
	h = ready(t)
	h.sshdListens(650, 0, "/usr/sbin/sshd", 2200)
	h.fail["/usr/sbin/sshd -T"] = "bad line"
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "bad line") || !slices.Contains(h.rules, rule("2200")) {
		t.Errorf("broken configuration: %v, rules %v", err, h.rules)
	}

	// Not before the server is ours.
	h = newHost(t)
	h.filtering = true
	h.write(ufw, "")
	h.write(move, "Port 2222\n")
	if err := h.setup(answers()); err == nil || len(h.rules) > 0 || strings.Contains(err.Error(), "open in the firewall") {
		t.Errorf("a server that is not set up: %v, rules %v", err, h.rules)
	}
}

// Whoever is told to reload sshd must be able to log in afterwards.
func TestRefusalDoesNotPromiseAnOpenPort(t *testing.T) {
	t.Parallel()
	const move = "/etc/ssh/sshd_config.d/10-port.conf"
	reload := []string{"run: systemctl reload ssh", "are open in the firewall", "systemctl enable --now ssh.service", "Stop it"}
	for name, tt := range map[string]struct {
		prepare func(*host)
		want    []string
	}{
		"ufw fails": {func(h *host) {
			h.write(move, "Port 2222\n")
			h.fail[ufw+" allow 2222/tcp"] = "ERROR: could not write rules"
		}, []string{"ERROR: could not write rules", "port 2222 is not open in the firewall", "Do not reload"}},
		"ufw loses the rule": {func(h *host) {
			h.write(move, "Port 2222\n")
			h.lost = "2222/tcp"
		}, []string{"port 2222 is not open in the firewall", "Do not reload"}},
		"another reason": {func(h *host) {
			h.write(move, "Port 2222\n")
			h.sshdListens(650, 0, "/usr/sbin/sshd", 2222)
			h.packages["apache2"] = "installed"
			h.fail[ufw+" allow 2222/tcp"] = "ERROR: could not write rules"
		}, []string{"apache2", "ERROR: could not write rules"}},
		"no other reason": {func(h *host) {
			h.write(move, "Port 2222\n")
			h.sshdListens(650, 0, "/usr/sbin/sshd", 2222)
			h.fail[ufw+" allow 2222/tcp"] = "ERROR: could not write rules"
		}, []string{"ERROR: could not write rules"}},
	} {
		h := ready(t)
		tt.prepare(h)
		err := h.setup(answers())
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		for _, want := range tt.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: no %q in: %v", name, want, err)
			}
		}
		for _, unwanted := range reload {
			if strings.Contains(err.Error(), unwanted) {
				t.Errorf("%s: says %q: %v", name, unwanted, err)
			}
		}
	}

	h := ready(t)
	h.write(move, "Port 2222\n")
	h.lost = "2222/tcp"
	if err := h.ConfirmSSH(t.Context(), session()); err == nil || !strings.Contains(err.Error(), "Do not reload") || strings.Contains(err.Error(), "are open") {
		t.Errorf("ssh confirm: %v", err)
	}
}

func TestBrokenSSHConfigurationIsNotToBeReloaded(t *testing.T) {
	h := ready(t)
	h.fail["/usr/sbin/sshd -T"] = "line 1: Bad configuration option: Prot"
	err := h.setup(answers())
	if err == nil || strings.Count(err.Error(), "Prot") != 1 || !strings.Contains(err.Error(), "Correct it and run this command again before you reload sshd") {
		t.Errorf("error %v", err)
	}
	h = newHost(t)
	h.fail["/usr/sbin/sshd -T"] = "line 1: Bad configuration option: Prot"
	if err := h.setup(answers()); err == nil || strings.Contains(err.Error(), "firewall") {
		t.Errorf("before the first setup: %v", err)
	}
}

func TestOnlySSHServerIsNotToBeStopped(t *testing.T) {
	h := newHost(t)
	h.mainPID = "0"
	h.sshdListens(650, 0, "/usr/sbin/sshd")
	h.sshdListens(812, 0, "/usr/sbin/sshd", 2200)
	err := h.setup(answers())
	for _, want := range []string{"ssh.service does not run", "PID 812", "port 2200", "systemctl enable --now ssh.service", "Only when you can log in at port 22"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "Stop it") {
		t.Errorf("leaves the server without SSH: %v", err)
	}
}

func TestLimitedSSHPortIsLeftAlone(t *testing.T) {
	t.Parallel()
	for _, limit := range []string{"ufw limit 22/tcp\n", "ufw limit 22/tcp comment 'mine'\n", "ufw limit 22\n"} {
		h := newHost(t)
		h.rules, h.filtering = []string{limit}, true
		h.mustSetup(answers())
		h.write(authFile, "publickey x\n")
		h.start(h.root)
		if err := h.ConfirmSSH(t.Context(), session()); err != nil {
			t.Errorf("%q: %v", limit, err)
		}
		check := func(when string) {
			if !slices.Contains(h.rules, limit) || slices.ContainsFunc(h.rules, func(r string) bool { return strings.HasPrefix(r, "ufw allow 22/tcp") }) {
				t.Errorf("%q %s: rules %v", limit, when, h.rules)
			}
		}
		check("after the setup")
		// It is not removed either when SSH has moved.
		h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
		h.setup(answers())
		h.systemctl([]string{"reload", sshService})
		h.mustSetup(answers())
		check("after a change of the port")
	}
	// The same for the other ports: ufw would replace the rule.
	h := newHost(t)
	mine := []string{"ufw limit 443/tcp\n", "ufw limit log 80\n"}
	h.rules, h.filtering = slices.Clone(mine), true
	h.mustSetup(answers())
	for _, rule := range mine {
		if !slices.Contains(h.rules, rule) {
			t.Errorf("%q is gone: %q", rule, h.rules)
		}
	}
}

func TestOldSSHPortIsClosedOnlyWhenUnused(t *testing.T) {
	const old, mine = "ufw allow 22/tcp comment 'simple-panel: SSH'\n", "ufw allow 23/tcp comment 'mine'\n"
	// One that the agent has handed over, see planFirewall.
	const some = "ufw allow log from 192.0.2.0/24 to any port 22 proto tcp comment 'simple-panel: SSH'\n"
	for name, tt := range map[string]struct {
		conf    string
		running []int
		kept    bool
	}{
		"unused":           {"Port 2222\n", []int{2222}, false},
		"still configured": {"Port 22\nPort 2222\n", []int{2222}, true},
		"still listening":  {"Port 2222\n", []int{22, 2222}, true},
		"sshd stopped":     {"Port 2222\n", nil, true},
	} {
		h := newHost(t)
		h.begun()
		h.rules, h.filtering = []string{old, some, mine}, true
		h.write("/etc/ssh/sshd_config.d/10-port.conf", tt.conf)
		h.sshdListens(650, 0, "/usr/sbin/sshd", tt.running...)
		if err := h.firewall(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		const advice = "Run \"sudo simple-panel setup\" before you reload SSH with another port"
		if strings.Contains(h.out.String(), advice) == tt.kept {
			t.Errorf("%s: output %s", name, h.out)
		}
		if slices.Contains(h.rules, old) != tt.kept || slices.Contains(h.rules, some) != tt.kept || !slices.Contains(h.rules, mine) {
			t.Errorf("%s: rules %v", name, h.rules)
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

// A killed run may have left files that sshd has never read. A later one that changes
// nothing in the end must not forget that.
func TestARefusedChangeOfSSHKeepsTheNoteOfAnEarlierRun(t *testing.T) {
	h := ready(t)
	h.write(authFile, "publickey x\n")
	if err := h.load(); err != nil {
		t.Fatal(err)
	}
	if err := h.mark(sshPart); err != nil {
		t.Fatal(err)
	}
	h.write("/etc/ssh/sshd_config.d/10-users.conf", "AllowUsers root\n") // the administrator would be locked out
	if err := h.ConfirmSSH(t.Context(), session()); err == nil {
		t.Fatal("no error")
	}
	if err := h.load(); err != nil || !slices.Contains(h.record.Unfinished, sshPart) {
		t.Errorf("%v, unfinished %q", err, h.record.Unfinished)
	}
}

// "All these ports are open" is not true for somebody whom a rule leaves out.
func TestTheAdviceTellsAboutLimitedPorts(t *testing.T) {
	h := ready(t)
	h.rules = []string{officeRule}
	if err := h.load(); err != nil {
		t.Fatal(err)
	}
	advice, err := h.sshAdvice(t.Context(), "Do this.")
	if err != nil || strings.Contains(advice, "All these ports are open") || !strings.HasPrefix(advice, "Only some addresses can reach SSH at port 22") || !strings.HasSuffix(advice, "Do this.") {
		t.Errorf("%v %q", err, advice)
	}
}

// The files of sshd can have changed since the session was opened. The reload would keep
// the administrator out.
func TestConfirmKeepsTheAdministratorIn(t *testing.T) {
	t.Parallel()
	const file = "/etc/ssh/sshd_config.d/70-users.conf"
	for conf, want := range map[string]string{
		"Match User admin\nDenyUsers admin\n":                        `"DenyUsers admin" below "Match User admin"`,
		"Match Group admin\nAllowGroups wheel\n":                     `"AllowGroups wheel" below "Match Group admin"`,
		"Match Address 192.0.2.0/24\nAllowUsers bob\n":               `"AllowUsers bob" below "Match Address 192.0.2.0/24"`,
		"Match User admin\nPubkeyAuthentication no\n":                "accepts no keys",
		"Match User admin\nAuthorizedKeysFile none\n":                "reads none",
		"Match Address 10.0.0.0/8\nDenyUsers admin\n":                "",
		"Match Address 10.0.0.0/8 User bob\nAllowGroups nobody\n":    "",
		"DenyUsers admin\nMatch Address 192.0.2.0/24\nDenyUsers x\n": "",
	} {
		h := ready(t)
		h.inSession("192.0.2.9", 22)
		h.write(file, conf)
		loaded := h.loaded[sshService]
		err := h.ConfirmSSH(t.Context(), session())
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", conf, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", conf, err)
		}
		if h.loaded[sshService] != loaded {
			t.Errorf("%q: sshd was reloaded", conf)
		}
	}
}

// A later run of the setup must not load what somebody has written since.
func TestLaterSetupKeepsTheAdministratorIn(t *testing.T) {
	for name, change := range map[string]func(h *host){
		"another drop-in": func(h *host) { h.write(sshDropIn, "# changed\n") },
		"unfinished": func(h *host) {
			if err := errors.Join(h.loadFinished(), h.mark(sshPart)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		h := ready(t)
		change(h)
		h.sshRead = time.Now().Add(-time.Hour) // before somebody wrote this
		h.write("/etc/ssh/sshd_config.d/70-users.conf", "Match User admin\nDenyUsers admin\n")
		loaded := h.loaded[sshService]
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), `"DenyUsers admin" below "Match User admin"`) {
			t.Errorf("%s: %v", name, err)
		}
		if h.loaded[sshService] != loaded {
			t.Errorf("%s: sshd was reloaded", name)
		}
		h.write("/etc/ssh/sshd_config.d/70-users.conf", "AuthorizedKeysFile /etc/ssh/keys/%u\n") // he has moved them
		if err := h.setup(answers()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Another user who can use sudo may have his keys elsewhere, and the setup did not put
// them there.
func TestConfirmByAnotherUser(t *testing.T) {
	h := ready(t)
	h.addUser("eve:x:1000:1000:Eve:/home/eve:/bin/bash", "$y$hash")
	h.write("/etc/ssh/sshd_config.d/70-users.conf", "Match User eve\nAuthorizedKeysFile /etc/ssh/keys/%u\nPubkeyAuthentication no\n")
	if err := h.ConfirmSSH(t.Context(), session("SUDO_USER", "eve")); err == nil || !strings.Contains(err.Error(), "the user eve could not log in with the key: the SSH server accepts no keys") {
		t.Errorf("%v", err)
	}
	h.write("/etc/ssh/sshd_config.d/70-users.conf", "Match User eve\nAuthorizedKeysFile /etc/ssh/keys/%u\n")
	if err := h.ConfirmSSH(t.Context(), session("SUDO_USER", "eve")); err != nil {
		t.Error(err)
	}
}

func TestConfirmWithoutTheMethodsOfTheSession(t *testing.T) {
	h := ready(t)
	h.write("/etc/ssh/sshd_config.d/70-users.conf", "Match User bob\nExposeAuthInfo no\nMatch User admin\nExposeAuthInfo no\n")
	err := h.ConfirmSSH(t.Context(), session("SSH_USER_AUTH", ""))
	if err == nil || !strings.Contains(err.Error(), `70-users.conf has the line "ExposeAuthInfo no" below "Match User admin"`) || strings.Contains(err.Error(), "bob") {
		t.Errorf("%v", err)
	}
}

// What sshd offers to one user on one connection says nothing about the settings for
// everybody.
func TestSSHIsComparedWithWhatItsFilesSayAboutTheConnection(t *testing.T) {
	const (
		file    = "/etc/ssh/sshd_config.d/70-users.conf"
		no, yes = "PasswordAuthentication no\nKbdInteractiveAuthentication no\n", "PasswordAuthentication yes\nKbdInteractiveAuthentication yes\n"
		notRead = "Letting sshd read its files again"
	)
	for _, match := range []string{
		"User admin", "Group admin", "Address 127.0.0.0/8", "Address ::1/128", "LocalPort 22", "LocalAddress 127.0.0.1", "LocalAddress ::1", "Host 127.0.0.1",
		"User admin Address 127.0.0.0/8 LocalPort 22",
		"UseDNS yes, Host localhost",
	} {
		general, match, more := strings.Cut(match, ", ")
		if !more {
			general, match = "", general
		}
		for name, tt := range map[string]struct{ before, after string }{ // for everybody, and in the block
			"allowed": {no, yes},
			"refused": {yes, no},
		} {
			t.Run(match+" "+name, func(t *testing.T) {
				t.Parallel()
				h := ready(t)
				h.accounts = []string{"admin"}
				conf := func(everybody, block string) {
					h.write("/etc/ssh/sshd_config.d/50-cloud-init.conf", general+"\n"+everybody)
					h.write(file, "Match "+match+"\n"+block)
				}
				// The owner writes it and lets sshd read it.
				h.write("/etc/ssh/sshd_config", strings.Replace(h.read("/etc/ssh/sshd_config"), "KbdInteractiveAuthentication no\n", "", 1))
				h.remove(sshDropIn)
				conf(tt.before, tt.after)
				h.systemctl([]string{"reload", sshService})
				h.mustSetup(answers()) // brings its drop-in back
				h.mustSetup(answers())
				if out := h.out.String(); strings.Contains(out, notRead) || !strings.Contains(out, "\nThe server is ready.\n") {
					t.Errorf("sshd has read its files:\n%s", out)
				}
				if name == "refused" {
					return
				}
				// Now the files refuse what this sshd still offers, and their times do not tell.
				conf(tt.before, no)
				h.mustSetup(answers())
				if out := h.out.String(); !strings.Contains(out, notRead) {
					t.Errorf("sshd has not read its files:\n%s", out)
				}
				h.write(file, "Match "+match+"\n"+yes)
				h.systemctl([]string{"reload", sshService})
				h.write(file, "Match "+match+"\n"+no)
				h.deaf = true
				if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "the SSH server does not do what its files say: sshd still offers") {
					t.Errorf("sshd does not read its files: %v", err)
				}
			})
		}
	}
	// It forbids something for him alone, and the settings for everybody do not say so.
	h := ready(t)
	h.write(file, "Match User admin\n"+no)
	h.mustSetup(answers())
	if !strings.Contains(h.out.String(), notRead+": sshd still offers") {
		t.Errorf("sshd has not read the block:\n%s", h.out)
	}
}

// The drop-in has to be written again whenever the owner turns something off for
// everybody. Whom he lets in, and from where, is up to him.
func TestLaterSetupChangesSSHAlsoIfTheOwnerClosedIt(t *testing.T) {
	const deny = "ufw deny 22/tcp\n"
	for name, tt := range map[string]struct {
		change func(h *host)
		says   string
	}{
		"for the administrator": {func(h *host) {
			h.write("/etc/ssh/sshd_config.d/70-users.conf", "AllowUsers bob\n")
			h.systemctl([]string{"reload", sshService})
		}, "the SSH server does not let the user admin in"},
		"the administrator is gone": {func(h *host) {
			h.write("/etc/ssh/sshd_config.d/70-users.conf", "AllowUsers bob\n")
			h.write("/etc/passwd", strings.Replace(h.read("/etc/passwd"), "admin:x:1001", "bob:x:1000", 1))
			h.sshRead = time.Now().Add(-time.Hour)
		}, "the administrator admin does not exist any more"},
		"in the firewall": {func(h *host) {
			h.rules = append([]string{deny}, slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 22/tcp") })...)
		}, "to remove it, run: ufw delete deny 22/tcp"},
	} {
		h := ready(t)
		h.write("/etc/ssh/sshd_config.d/50-cloud-init.conf", "PasswordAuthentication no\n")
		tt.change(h)
		if err := h.setup(answers()); err != nil || !strings.Contains(h.out.String(), tt.says) {
			t.Errorf("%s: %v\n%s", name, err, h.out)
		}
		if h.read(sshDropIn) != string(render("sshd.conf", closed{Password: true, Keyboard: true})) || !strings.Contains(h.loaded[sshService], "passwordauthentication no") {
			t.Errorf("%s: the drop-in was not written, or sshd has not read it:\n%s", name, h.read(sshDropIn))
		}
	}
}

// Nothing changes about who gets in if the firewall is on, whoever is still connected.
func TestLaterSetupGoesOnForSomebodyWhomTheRulesKeepOut(t *testing.T) {
	for _, rules := range [][]string{{officeRule}, {"ufw deny from " + home + "\n", "ufw allow 22/tcp\n"}} {
		h := ready(t)
		h.rules = append(rules, slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 22/tcp") })...)
		h.inSession(home, 22)
		before := slices.Clone(h.rules)
		if err := h.setup(answers()); err != nil || !slices.Equal(h.rules, before) {
			t.Errorf("%q: %v, rules %q", rules, err, h.rules)
		}
		// The firewall lets in everybody, and closing that would keep him out.
		h.allows = true
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "you could lock yourself out") || !h.allows {
			t.Errorf("%q: %v, lets everybody in %v", rules, err, h.allows)
		}
	}
}

// The times of the files do not always tell that sshd has not read them. A reload would
// then keep out the administrator, whom the running sshd still lets in.
func TestLaterSetupDoesNotTrustTheTimesOfTheFiles(t *testing.T) {
	t.Parallel()
	const own = "/etc/ssh/sshd_config.d/50-cloud-init.conf"
	for name, tt := range map[string]struct {
		conf    string
		sshRead time.Duration // when sshd was reloaded, from now; 0 if its time says that it has read all
		dropIn  bool          // the setup has to write its own file
	}{
		"sshd still offers passwords":  {"PasswordAuthentication no\nAllowUsers bob\n", 0, false},
		"an old file, only AllowUsers": {"PasswordAuthentication yes\nAllowUsers bob\n", -30 * time.Minute, true},
		"an old file, both":            {"PasswordAuthentication no\nAllowUsers bob\n", -30 * time.Minute, false},
	} {
		h := ready(t)
		h.write(own, tt.conf) // for example with "cp -p"
		if tt.dropIn {
			// As after an upgrade that brings another one.
			h.write(sshDropIn, "ExposeAuthInfo yes\n")
		}
		if tt.sshRead != 0 {
			h.sshRead = time.Now().Add(tt.sshRead)
		}
		old := time.Now().Add(-time.Hour)
		h.touchSSH(old)
		if err := os.Chtimes(h.at(own), old, old); err != nil {
			t.Fatal(err)
		}
		calls := len(h.Calls())
		err := h.setup(answers())
		if err == nil || !strings.Contains(err.Error(), `Change it to "AllowUsers bob admin"`) {
			t.Errorf("%s: %v\n%s", name, err, h.out)
		}
		if slices.ContainsFunc(h.lines()[calls:], func(l string) bool { return strings.Contains(l, "reload") }) {
			t.Errorf("%s: sshd was reloaded", name)
		}
	}
}

// ufw would replace the rule, and with it the logging that the owner wants.
func TestLoggingRulesAreLeftAlone(t *testing.T) {
	h := newHost(t)
	mine := []string{"ufw allow log 443/tcp\n", "ufw allow log-all 80/tcp comment 'mine'\n"}
	h.rules, h.filtering = slices.Clone(mine), true
	h.mustSetup(answers())
	for _, port := range []string{"443/tcp", "80/tcp"} {
		if slices.ContainsFunc(h.rules, func(r string) bool { return strings.HasPrefix(r, "ufw allow "+port) }) {
			t.Errorf("rules %v", h.rules)
		}
	}

	// It also closes its own old port if somebody has turned on logging for it.
	h = newHost(t)
	h.mkdir("/etc/simple-panel") // the package has made it
	old := "ufw allow log 22/tcp comment 'simple-panel: SSH'\n"
	h.rules, h.filtering = []string{old}, true
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	h.sshdListens(650, 0, "/usr/sbin/sshd", 2222)
	if err := h.firewall(t.Context()); err != nil || slices.Contains(h.rules, old) {
		t.Errorf("%v, rules %v", err, h.rules)
	}
}
