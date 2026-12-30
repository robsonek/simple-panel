package setup

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const stranger, office, office6 = "203.0.113.9", "192.0.2.9", "2001:db8::9"

// The first setup installs ufw, writes what is wanted and turns it on.
func TestTheFirstSetupTurnsTheFirewallOn(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.inSession(stranger, 22)
	h.mustSetup(answers())
	if !h.fw.On || !h.fw.Enabled || !h.fw.LetsIn(stranger, 22, "tcp") || !h.fw.LetsIn(stranger, 80, "tcp") || !h.fw.LetsIn(stranger, 443, "tcp") || !h.fw.LetsIn(stranger, 443, "udp") || h.fw.LetsIn(stranger, 25, "tcp") || len(h.fw.Has()) != 8 {
		t.Errorf("%v, %q", h.fw.On, h.rules())
	}
	if strings.Contains(h.out.String(), "rule of the firewall") || strings.Contains(h.out.String(), "not from the panel") {
		t.Errorf("%s", h.out)
	}
}

// Whatever somebody else has made goes, and is named once, also if ufw replaces it.
func TestALaterSetupRemovesRulesOfOthers(t *testing.T) {
	t.Parallel()
	h := ready(t)
	h.somebody("allow from 198.51.100.9", "deny 80/tcp", "limit 22/tcp", "delete allow 443/udp", "allow 2022/tcp comment 'simple-panel: SSH'", "default allow incoming")
	h.mustSetup(answers())
	if strings.Contains(h.rules(), "198.51.100.9") || strings.Contains(h.rules(), "limit") || !h.fw.LetsIn(stranger, 80, "tcp") || !h.fw.LetsIn(stranger, 443, "udp") || h.fw.LetsIn(stranger, 2022, "tcp") || h.fw.LetsIn(stranger, 25, "tcp") {
		t.Errorf("%q", h.rules())
	}
	for _, name := range []string{"ufw allow from 198.51.100.9", "ufw deny 80/tcp", "ufw limit 22/tcp"} {
		if n := strings.Count(h.out.String(), "Removing a rule of the firewall: "+name+"\n"); n != 1 {
			t.Errorf("%q is named %d times in\n%s", name, n, h.out)
		}
	}
	// The list of the panel, and who reaches SSH.
	want, _, err := h.firewallServer().Read()
	if err != nil {
		t.Fatal(err)
	}
	want.SSH = must(ParseNetworks([]string{"192.0.2.0/24"}))
	if err := h.firewallServer().Change(t.Context(), want, nil, []int{22}); err != nil {
		t.Fatal(err)
	}
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "Only these addresses can reach SSH: 192.0.2.0/24. Make sure that you are one of them") {
		t.Errorf("%v", err)
	}
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if h.fw.LetsIn(stranger, 2222, "tcp") || !h.fw.LetsIn(office, 2222, "tcp") || h.fw.LetsIn(office, 22, "tcp") || !strings.Contains(h.out.String(), "Only these addresses can reach SSH: 192.0.2.0/24") {
		t.Errorf("%q\n%s", h.rules(), h.out)
	}
}

// The owner moves SSH to another port on a server that is set up.
func TestMovingSSHLocksNobodyOut(t *testing.T) {
	t.Parallel()
	const move = "/etc/ssh/sshd_config.d/10-port.conf"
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
		if !h.fw.LetsIn(stranger, 22, "tcp") || !h.fw.LetsIn(stranger, 2222, "tcp") || strings.Contains(h.loaded[sshService], "2222") {
			t.Fatalf("%s: %q, or sshd was reloaded", name, h.rules())
		}
		h.systemctl([]string{"reload", sshService})
		h.mustSetup(answers())
		if h.fw.LetsIn(stranger, 22, "tcp") || !h.fw.LetsIn(stranger, 2222, "tcp") || strings.Count(h.read(jailConf), "port = 2222\n") != 1 {
			t.Errorf("%s: %q\n%s", name, h.rules(), h.read(jailConf))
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
	if err := h.setup(answers()); err == nil || !h.fw.LetsIn(stranger, 2222, "tcp") {
		t.Errorf("Apache: %v, %q", err, h.rules())
	}
	h = ready(t)
	h.sshdListens(650, 0, "/usr/sbin/sshd", 2200)
	h.fail["/usr/sbin/sshd -T"] = "bad line"
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "bad line") || !h.fw.LetsIn(stranger, 2200, "tcp") {
		t.Errorf("broken configuration: %v, %q", err, h.rules())
	}
	// sshd does not run right now. It may come back at the port that it had.
	h = ready(t)
	h.write(move, "Port 2222\n")
	h.sshdListens(650, 0, "/usr/sbin/sshd")
	if err := h.setup(answers()); err == nil || !h.fw.LetsIn(stranger, 22, "tcp") || !h.fw.LetsIn(stranger, 2222, "tcp") {
		t.Errorf("without sshd: %v, %q", err, h.rules())
	}
	// Not before the server is ours.
	h = newHost(t)
	h.write(ufw, "")
	h.fw = firewalltest.New()
	h.somebody()
	h.write(move, "Port 2222\n")
	if err := h.setup(answers()); err == nil || h.rules() != "" || strings.Contains(err.Error(), "open in the firewall") {
		t.Errorf("a server that is not set up: %v, %q", err, h.rules())
	}
}

// SSH is to get another port, and a rule by hand closes that, or keeps out a network. The message names the rule and what removes it.
func TestMovingSSHBesideRulesOfOthers(t *testing.T) {
	t.Parallel()
	for rule, closed := range map[string]bool{"deny 2222/tcp": true, "deny from 203.0.113.0/24": false} {
		h := ready(t)
		h.somebody(rule)
		h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
		err := h.setup(answers())
		for _, want := range []string{"may keep you out: ufw " + rule + ".", "\"Remove these rules\" on the page Firewall"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: no %q in %v", rule, want, err)
			}
		}
		if err == nil || strings.Contains(err.Error(), "All these ports are open") || strings.Contains(err.Error(), "Do not reload") != closed {
			t.Errorf("%s: %v", rule, err)
		}
	}
}

// Somebody has locked himself out with a rule, and has turned the firewall off to get in again. The setup turns it on without that rule.
func TestALaterSetupTurnsTheFirewallOnWithoutRulesOfOthers(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{"deny 22/tcp", "deny from 203.0.113.0/24", "reject in on eth0"} {
		h := ready(t)
		h.somebody(rule, "disable")
		if h.mustSetup(answers()); !h.fw.On || !h.fw.Enabled || !h.fw.LetsIn(stranger, 22, "tcp") || strings.Count(h.out.String(), "Removing a rule of the firewall: ufw "+rule+"\n") != 1 {
			t.Errorf("%q: on %v, %q\n%s", rule, h.fw.On, h.rules(), h.out)
		}
	}
}

// Whoever runs the setup over SSH must get in at his next login. He may have let himself in on the console.
func TestTheSetupLetsInWhoeverRunsIt(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		client string
		list   string
		change func(h *host)
		says   string
	}{
		"a rule by hand":        {stranger, "192.0.2.0/24", func(h *host) { h.somebody("allow from " + stranger + " to any port 22") }, "Put this address on the list for SSH first"},
		"the firewall is off":   {stranger, "192.0.2.0/24", func(h *host) { h.somebody("disable") }, "Put this address on the list for SSH first"},
		"no rules for IPv6":     {office6, "", func(h *host) { h.somebody("disable"); h.fw.NoIPv6 = true; h.somebody() }, "set IPV6=yes"},
		"somebody of the list":  {office, "192.0.2.0/24", func(h *host) { h.somebody("allow from " + stranger) }, ""},
		"on the console":        {"", "192.0.2.0/24", func(h *host) { h.somebody("allow from " + stranger) }, ""},
		"everybody reaches SSH": {stranger, "", func(h *host) { h.somebody("disable") }, ""},
	} {
		h := ready(t)
		h.accounts = []string{"admin"}
		if tt.list != "" {
			if err := h.firewallServer().Change(t.Context(), firewall.Wanted{SSH: must(ParseNetworks([]string{tt.list}))}, nil, []int{22}); err != nil {
				t.Fatal(err)
			}
		}
		if tt.change(h); tt.client != "" {
			h.inSession(tt.client, 22)
		}
		h.stop("simple-panel.service")
		was, on := h.rules(), h.fw.On
		err := h.setup(answers())
		if tt.says == "" {
			if err != nil || !h.fw.On || strings.Contains(h.rules(), stranger) {
				t.Errorf("%s: %v, on %v, %q", name, err, h.fw.On, h.rules())
			}
		} else if err == nil || !strings.Contains(err.Error(), "the firewall stays as it is, because you come from "+tt.client) || !strings.Contains(err.Error(), tt.says) || h.rules() != was || h.fw.On != on || h.active("simple-panel.service") != "active" {
			t.Errorf("%s: %v, on %v, %q", name, err, h.fw.On, h.rules())
		}
	}
}

// In tmux, for example, nobody can tell which connection is his. The setup goes on, and says so.
func TestTheSetupDoesNotKnowWhoRunsIt(t *testing.T) {
	t.Parallel()
	const says = "Only these addresses can reach SSH: 192.0.2.0/24. It is not known from which address you come"
	for list, want := range map[string]bool{"192.0.2.0/24": true, "": false} {
		h := ready(t)
		if list != "" {
			if err := h.firewallServer().Change(t.Context(), firewall.Wanted{SSH: must(ParseNetworks([]string{list}))}, nil, []int{22}); err != nil {
				t.Fatal(err)
			}
		}
		h.connect(stranger, 22, 690)
		h.connect(office, 22, 691)
		if h.mustSetup(answers()); strings.Contains(strings.Join(strings.Fields(h.out.String()), " "), says) != want {
			t.Errorf("%q:\n%s", list, h.out)
		}
	}
}

func TestASecondSetupDoesNotTouchTheFileOfTheFirewall(t *testing.T) {
	t.Parallel()
	h := ready(t)
	path, old := h.at("/etc/simple-panel/firewall.json"), time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	h.mustSetup(answers())
	if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(old) {
		t.Errorf("%v, written at %v", err, info.ModTime())
	}
}

// Many guides begin with "ufw allow 22/tcp" or a limit. ufw has one rule for the same connections, so that of the panel is gone.
func TestSetupAfterARuleForSSHByHand(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{"allow 22/tcp", "limit 22/tcp"} {
		h := ready(t)
		h.somebody(rule)
		if err := h.ConfirmSSH(t.Context(), session()); err != nil {
			t.Errorf("%s: %v", rule, err)
		}
		h.somebody(rule)
		h.mustSetup(answers())
		if n := strings.Count(h.rules(), "allow tcp 22 "); n != 2 || strings.Count(h.rules(), "# simple-panel: SSH") != 2 || strings.Contains(h.rules(), "limit") {
			t.Errorf("%s: %q", rule, h.rules())
		}
		if gone := strings.Contains(h.out.String(), "Removing a rule of the firewall"); gone != strings.HasPrefix(rule, "limit") {
			t.Errorf("%s:\n%s", rule, h.out)
		}
	}
	// The file of the panel is gone. It begins anew, and says so.
	h := ready(t)
	if err := os.Remove(h.at("/etc/simple-panel/firewall.json")); err != nil {
		t.Fatal(err)
	}
	if h.mustSetup(answers()); strings.Count(h.out.String(), "firewall.json is gone, so the firewall begins anew") != 1 || !h.fw.LetsIn(stranger, 22, "tcp") {
		t.Errorf("%s", h.out)
	}
}

// ufw writes a rule to its files and then gives it to the kernel, and it turns the firewall off while it loads all rules. A setup that is
// ended there must not make the next one believe that all is well.
func TestAnInterruptedChangeOfTheFirewall(t *testing.T) {
	t.Parallel()
	for name, at := range map[string]string{"a rule": "allow", "a deletion": "delete", "all rules": "default"} {
		h := ready(t)
		h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
		h.systemctl([]string{"reload", sshService})
		h.fw.Forget("allow udp 443")
		h.fw.Disturb = func(args []string) error {
			if args[0] == at {
				if h.fw.Halfway = true; at == "default" {
					h.fw.On = false
					h.fw.Write(t, h.root)
					panic(killed{})
				}
			} else if h.fw.Halfway {
				panic(killed{})
			}
			return nil
		}
		func() {
			defer func() {
				if v := recover(); v != nil && v != (killed{}) {
					panic(v)
				}
			}()
			_ = h.setup(answers())
		}()
		if !h.fw.Halfway {
			t.Errorf("%s: ufw was not ended", name)
		}
		h.fw.Disturb, h.fw.Halfway = nil, false
		h.somebody()
		if h.mustSetup(answers()); !h.fw.On || !h.fw.Enabled || !h.fw.Agrees() || !h.fw.LetsIn(stranger, 2222, "tcp") || h.fw.LetsIn(stranger, 22, "tcp") {
			t.Errorf("%s: on %v, %q", name, h.fw.On, h.rules())
		}
	}
}

func (h *host) connect(client string, port, pid int) {
	h.t.Helper()
	inode := pid*1000 + 7
	address, file, local := netip.MustParseAddr(client), "/proc/net/tcp", "0700A8C0"
	if address.Is6() {
		file, local = "/proc/net/tcp6", "B80D0120000000000000000007000000"
	}
	data, remote := address.AsSlice(), ""
	for word := range slices.Chunk(data, 4) {
		remote += fmt.Sprintf("%02X%02X%02X%02X", word[3], word[2], word[1], word[0])
	}
	h.write(file, h.read(file)+strings.Replace(procSocket(fmt.Sprintf("%s:%04X", local, port), "01", inode), "00000000:0000", remote+":C001", 1))
	h.mkdir(fmt.Sprintf("/proc/%d/fd", pid))
	if err := os.Symlink(fmt.Sprintf("socket:[%d]", inode), h.at(fmt.Sprintf("/proc/%d/fd/4", pid))); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) inSession(client string, port int) {
	h.t.Helper()
	h.connect(client, port, 690)
	h.write("/proc/690/status", "Name:\tsshd-session\nPPid:\t650\n")
	h.write("/proc/695/status", "Name:\tbash\nPPid:\t690\n")
	h.write("/proc/700/status", "Name:\tsimple-panel\nPPid:\t695\n")
}

func TestParseProcAddress(t *testing.T) {
	for text, want := range map[string]string{
		"090200C0":                         "192.0.2.9",
		"0000000000000000FFFF0000090200C0": "192.0.2.9",
		"B80D0120000000000000000001000000": "2001:db8::1",
	} {
		if got, err := parseProcAddress(text); err != nil || got.String() != want {
			t.Errorf("%s: %v, %v", text, got, err)
		}
	}
	for _, text := range []string{"", "x", "0902", "090200C000"} {
		if got, err := parseProcAddress(text); err == nil {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// All that the setup does with nginx has to wait for the agent.
func TestNginxChangesOnlyWhileTheAgentWaits(t *testing.T) {
	h := ready(t)
	inside := false
	exclusively := func(s *Setup) {
		s.exclusively = func(_ context.Context, _ sysrun.Runner, change func() error) error {
			inside = true
			defer func() { inside = false }()
			return change()
		}
	}
	h.before = func(line string) {
		if !inside && (strings.HasPrefix(line, "/usr/sbin/nginx") || strings.HasSuffix(line, "nginx.service") && !strings.Contains(line, "systemctl show ") || strings.HasPrefix(line, "/test/nginx-base")) {
			t.Errorf("%q while the agent may change a site", line)
		}
	}
	h.remove(panelConf)
	exclusively(h.Setup)
	if err := h.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := h.Setup.Run(t.Context(), answers()); err != nil {
		t.Fatal(err)
	}
	if err := h.AllowAccess(t.Context(), must(ParseNetworks([]string{"192.0.2.0/24"}))); err != nil {
		t.Error(err)
	}
	if err := h.ResetGate(t.Context()); err != nil {
		t.Error(err)
	}
	if err := h.Setup.SetDomain(t.Context(), must(ident.ParseDomain("other.example.com"))); err != nil {
		t.Error(err)
	}
}
