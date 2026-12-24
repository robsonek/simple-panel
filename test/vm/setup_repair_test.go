//go:build vm

package vm

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The server works, and then something in every part of it breaks. Running the setup again
// is the documented way to repair that.
func TestSetupRepairsAFinishedServer(t *testing.T) {
	freshInstall(t)
	_, public := newKey(t, "admin")
	mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	// The timers are part of the test. What they start would upgrade libc and with it start
	// systemd again, at any moment.
	for _, name := range []string{"apt-daily", "apt-daily-upgrade"} {
		dir := "/run/systemd/system/" + name + ".service.d"
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/idle.conf", []byte("[Service]\nExecStartPre=\nExecStart=\nExecStart=/bin/true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/systemctl", "stop", name+".service")
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	const ready, except = "\nThe server is ready.\n", "\nThe server is ready, except for what somebody has turned off:\n"
	ctl := func(args ...string) { t.Helper(); output(t, "/usr/bin/systemctl", args...) }
	again := func(name string) string {
		t.Helper()
		out, err := simplePanel("setup", "--non-interactive")
		if err != nil || !strings.Contains(out, ready) {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		for _, want := range []string{"nginx.service", "mariadb.service", "fail2ban.service", "apt-daily.timer", "apt-daily-upgrade.timer", "cron.service"} {
			if property(t, want, "ActiveState") != "active" || property(t, want, "UnitFileState") != "enabled" {
				t.Errorf("%s: %s is not back", name, want)
			}
		}
		for _, unit := range panelUnits {
			if property(t, unit, "ActiveState") != "active" {
				t.Errorf("%s: %s does not run", name, unit)
			}
		}
		if status := output(t, "/usr/sbin/ufw", "status", "verbose"); !strings.Contains(status, "Status: active") || !strings.Contains(status, "deny (incoming)") {
			t.Errorf("%s: %s", name, status)
		}
		output(t, "/usr/bin/fail2ban-client", "status", "simple-panel-gate")
		output(t, "/usr/bin/mariadb-admin", "ping")
		if state := property(t, "php8.4-fpm.service", "UnitFileState") + property(t, "php8.4-fpm.service", "ActiveState"); state != "maskedinactive" {
			t.Errorf("%s: PHP of the package: %s", name, state)
		}
		return out
	}
	if out := again("nothing is broken"); strings.Contains(out, "which does not run") || strings.Contains(out, " again: ") || strings.Contains(out, "Masking ") || strings.Contains(out, "Correcting ") {
		t.Errorf("something was repaired:\n%s", out)
	}

	// Services and files.
	ctl("stop", "fail2ban.service", "nginx.service", "mariadb.service", "cron.service", "apt-daily-upgrade.timer")
	ctl(append([]string{"stop"}, panelUnits...)...)
	ctl("unmask", "php8.4-fpm.service")
	ctl("start", "php8.4-fpm.service")
	output(t, "/usr/sbin/ufw", "disable")
	aptGet(t, "remove", "restic")
	const sudoers, gate, source = "/etc/sudoers.d/simple-panel", "/etc/simple-panel/gate.htpasswd", "/etc/apt/sources.list.d/simple-panel-nginx.sources"
	for _, path := range []string{sudoers, source} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yama, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("simple-panel setup on a broken server:\n%s", again("stopped services"))
	checkOwner(t, sudoers, 0, 0, 0o440)
	checkOwner(t, gate, 0, uint32(gidOf(t, "www-data")), 0o640)
	if !exists(source)() || version(t, "restic") == "" {
		t.Error("the repository or the package is not back")
	}
	if data, _ := os.ReadFile(yama); strings.TrimSpace(string(data)) != "1" {
		t.Errorf("ptrace_scope is %s", data)
	}

	// Less visible: what is missing is in the kernel, in fail2ban, or in sshd.
	output(t, "/usr/sbin/iptables", "-D", "ufw-user-input", "-p", "tcp", "--dport", "8443", "-j", "ACCEPT")
	output(t, "/usr/bin/fail2ban-client", "stop", "simple-panel-gate")
	ctl("mask", "--now", "nginx.service")
	ctl("disable", "--now", serveSock)
	if err := os.RemoveAll("/etc/simple-panel/tls/panel"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // systemd says when sshd was reloaded in seconds
	if err := os.WriteFile("/etc/ssh/sshd_config.d/90-later.conf", []byte("# later\nMaxAuthTries 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := again("hidden damage")
	t.Logf("simple-panel setup after hidden damage:\n%s", out)
	for _, want := range []string{"Loading the rules of the firewall again", "Letting sshd read its files again", "Starting fail2ban.service again", "Turning nginx.service on again", "Creating a self-signed certificate"} {
		if !strings.Contains(out, want) {
			t.Errorf("the setup does not say %q", want)
		}
	}
	if rules := output(t, "/usr/sbin/iptables", "-S", "ufw-user-input"); !strings.Contains(rules, "--dport 8443 -j ACCEPT") {
		t.Errorf("the rule is not in the kernel:\n%s", rules)
	}

	// What the owner has turned off stays off, and is named.
	ctl("disable", "--now", "fail2ban.service")
	ctl("mask", "--now", "mariadb.service")
	out, err := simplePanel("setup", "--non-interactive")
	if err != nil || !strings.Contains(out, except) || !strings.Contains(out, "systemctl enable --now fail2ban.service") || !strings.Contains(out, "systemctl unmask mariadb.service") {
		t.Errorf("turned off: %v\n%s", err, out)
	}
	if property(t, "fail2ban.service", "ActiveState") == "active" || property(t, "mariadb.service", "UnitFileState") != "masked" {
		t.Error("the setup has turned something on")
	}
	ctl("unmask", "mariadb.service")
	ctl("enable", "--now", "mariadb.service", "fail2ban.service")

	// What it cannot repair it names, and does not call the server ready.
	const later, dropIn = "/etc/apt/apt.conf.d/99-mine", "/etc/systemd/system/simple-panel.service.d"
	if err := os.WriteFile(later, []byte("APT::Periodic::Unattended-Upgrade \"0\";\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropIn+"/broken.conf", []byte("[Service]\nEnvironment=GODEBUG=\nExecStart=\nExecStart=/bin/false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctl("daemon-reload")
	ctl("--no-block", "restart", serveUnit)
	time.Sleep(time.Second)
	out, err = simplePanel("setup", "--non-interactive")
	if err == nil || strings.Contains(out, "The server is ready") || !strings.Contains(out, "simple-panel.service") && !strings.Contains(out, "the panel does not answer") {
		t.Errorf("a panel that does not start: %v\n%s", err, out)
	}
	if err := os.RemoveAll(dropIn); err != nil {
		t.Fatal(err)
	}
	ctl("daemon-reload")
	out, err = simplePanel("setup", "--non-interactive")
	if err == nil || strings.Contains(out, "The server is ready") || !strings.Contains(out, "sets APT::Periodic::Unattended-Upgrade") {
		t.Errorf("updates are off: %v\n%s", err, out)
	}
	if err := os.Remove(later); err != nil {
		t.Fatal(err)
	}
	again("everything is repaired")
}

// Two firewalls work against each other, and apt removes one for the other.
func TestSetupRefusesAnotherFirewall(t *testing.T) {
	freshInstall(t)
	aptGet(t, "update")
	_, public := newKey(t, "admin")
	refused := func(name string, wants ...string) {
		t.Helper()
		before := etc(t)
		out, err := simplePanel("setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
		if err == nil || !strings.Contains(out, "Nothing was changed") {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("%s: no %q in\n%s", name, want, out)
			}
		}
		if changed := different(before, etc(t)); len(changed) > 0 {
			t.Errorf("%s: changed %v", name, changed)
		}
	}
	const rules = "#!/usr/sbin/nft -f\nflush ruleset\ntable inet mine {\n\tchain input {\n\t\ttype filter hook input priority 0; policy accept;\n\t\ttcp dport 9999 drop\n\t}\n}\n"
	aptGet(t, "install", "nftables")
	if err := os.WriteFile("/etc/nftables.conf", []byte(rules), 0o755); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "enable", "--now", "nftables.service")
	refused("nftables", "nftables.service loads /etc/nftables.conf", "systemctl disable --now nftables.service")
	if out := output(t, "/usr/sbin/nft", "list", "ruleset"); !strings.Contains(out, "tcp dport 9999 drop") {
		t.Errorf("the rules of the owner are gone:\n%s", out)
	}
	output(t, "/usr/bin/systemctl", "disable", "--now", "nftables.service")

	aptGet(t, "install", "iptables-persistent")
	refused("iptables-persistent", "the package iptables-persistent is installed", "apt-get remove iptables-persistent netfilter-persistent")
	// Nor does any other installation remove a package.
	err := apt.InstallMinimal(t.Context(), sysrun.Exec{}, nil, "ufw")
	if err == nil || !strings.Contains(err.Error(), "apt would remove ") || !strings.Contains(err.Error(), "iptables-persistent") {
		t.Errorf("installing ufw: %v", err)
	}
	if version(t, "iptables-persistent") == "" || version(t, "ufw") != "" {
		t.Error("apt has changed the packages")
	}
	// The advice leads on. From there a normal setup begins.
	aptGet(t, "remove", "iptables-persistent", "netfilter-persistent")
	aptGet(t, "install", "ufw")
	if out, _ := exec.Command("/usr/bin/simple-panel", "setup", "--non-interactive", "--email", "x").CombinedOutput(); strings.Contains(string(out), "firewall of its own") {
		t.Errorf("after the advice:\n%s", out)
	}
}
