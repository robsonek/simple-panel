package setup

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const stranger, office, office6 = "203.0.113.9", "192.0.2.9", "2001:db8::9"

// The first setup installs ufw, writes what is wanted and turns it on.
func TestTheFirstSetupTurnsTheFirewallOn(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.inSession(stranger)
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

// Whatever removes the rules of ufw at its start or end is ended before ufw loads them, in each run, and named once.
func TestOtherFirewallsAreMasked(t *testing.T) {
	t.Parallel()
	for _, unit := range otherFirewalls {
		for _, first := range []bool{true, false} {
			h := newHost(t)
			if !first {
				h.mustSetup(answers())
				h.fw.On = false // it has flushed the rules of ufw
				h.fw.Write(t, h.root)
			}
			h.units[unit], h.enabled[unit] = "active", "enabled"
			before := len(h.lines())
			h.mustSetup(answers())
			lines := h.lines()[before:]
			mask := slices.Index(lines, systemctl+" mask --now "+unit)
			rules := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, ufw+" ") })
			if h.enabled[unit] != "masked" || h.active(unit) == "active" || mask < 0 || rules < mask || strings.Count(h.out.String(), "Masking "+unit) != 1 {
				t.Errorf("%s, first %v: masked at %d, ufw at %d\n%s", unit, first, mask, rules, h.out)
			}
			if !h.fw.On || !h.fw.Agrees() || h.fw.LetsIn(stranger, 25, "tcp") || !slices.Contains(lines, systemctl+" restart fail2ban.service") {
				t.Errorf("%s, first %v: on %v, %q, or fail2ban did not start again", unit, first, h.fw.On, h.rules())
			}
			if h.mustSetup(answers()); strings.Contains(h.out.String(), "Masking") {
				t.Errorf("%s, first %v: once more\n%s", unit, first, h.out)
			}
		}
	}
}

// The owner moves SSH to another port on a server that is set up, or before a second run of the first setup.
func TestMovingSSHLocksNobodyOut(t *testing.T) {
	t.Parallel()
	const move = "/etc/ssh/sshd_config.d/10-port.conf"
	for name, command := range map[string]func(*host) error{
		"setup":       func(h *host) error { return h.setup(answers()) },
		"ssh confirm": func(h *host) error { return h.ConfirmSSH(h.t.Context(), session()) },
		"the first setup, cut off": func(h *host) error {
			if err := h.load(); err != nil {
				return err
			}
			next := *h.record
			next.Finished = false
			if err := h.save(next); err != nil {
				return err
			}
			return h.setup(answers())
		},
	} {
		h := ready(t)
		h.write(move, "Port 2222\n")
		h.sshRead = time.Now().Add(-time.Hour) // so sshd has not read its files, which is no reason to reload it
		err := command(h)
		for _, want := range []string{"port 22,", "port 2222", "open in the firewall", "systemctl reload ssh"} {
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
	// A configuration that does not work.
	h := ready(t)
	h.sshdListens(650, 0, "/usr/sbin/sshd", 2200)
	h.fail["/usr/sbin/sshd -T"] = "bad line"
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "bad line") || !h.fw.LetsIn(stranger, 2200, "tcp") {
		t.Errorf("broken configuration: %v, %q", err, h.rules())
	}
	// The first setup, whose firewall is off until then.
	h = newHost(t)
	h.write(move, "Port 2222\n")
	if err := h.setup(answers()); err == nil || !h.fw.On || !h.fw.LetsIn(stranger, 22, "tcp") || !h.fw.LetsIn(stranger, 2222, "tcp") {
		t.Errorf("the first setup: %v, %q", err, h.rules())
	}
}

// SSH is to get another port, and a rule by hand closes that, or keeps out a network. The message names the rule and what removes it.
func TestMovingSSHBesideRulesOfOthers(t *testing.T) {
	t.Parallel()
	for rule, closed := range map[string]bool{"deny 2222/tcp": true, "deny from 203.0.113.0/24": false} {
		h := ready(t)
		h.somebody(rule)
		h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
		err := h.ConfirmSSH(t.Context(), session()) // the setup removes such rules before it looks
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

// Whoever is logged in over SSH must get in at the next login: he may run the setup, also in tmux, and have let himself in on the console.
func TestTheSetupLocksOutNobodyWhoIsLoggedIn(t *testing.T) {
	t.Parallel()
	const list, byHand = "192.0.2.0/24", "allow from " + stranger + " to any port 22"
	office2 := "192.0.2.77"
	for name, tt := range map[string]struct {
		sessions []string
		list     string
		change   func(h *host)
		says     []string
	}{
		"a rule by hand":            {[]string{"admin " + stranger}, list, func(h *host) { h.somebody(byHand) }, []string{"admin is logged in over SSH from " + stranger, "Choose \"Change\" beside the port of SSH on the page Firewall and add this address first", "with whatever runs in it: sudo loginctl terminate-session 3"}},
		"an open policy":            {[]string{"admin " + stranger}, list, func(h *host) { h.somebody("default allow incoming") }, []string{stranger}},
		"the firewall is off":       {[]string{"admin " + stranger}, list, func(h *host) { h.somebody("disable") }, []string{stranger}},
		"one of several":            {[]string{"admin " + office, "", "eve " + stranger, "admin " + office2}, list, func(h *host) { h.somebody(byHand) }, []string{"eve is logged in over SSH from " + stranger}},
		"no address":                {[]string{"admin office.example"}, list, func(h *host) { h.somebody(byHand) }, []string{"it is not known who is logged in", "office.example"}},
		"no answer about one":       {[]string{"admin broken"}, list, func(h *host) { h.somebody(byHand) }, []string{"it is not known who is logged in", "No session known"}},
		"one has ended":             {[]string{"admin ended", "admin " + office}, list, func(h *host) { h.somebody(byHand) }, nil},
		"a site that is not asked":  {[]string{"sp_shop_example_abcdef broken"}, list, func(h *host) { h.somebody(byHand) }, nil},
		"through a tunnel":          {[]string{"admin 127.0.0.1", "admin ::1", "admin ::ffff:127.0.0.5"}, list, func(h *host) { h.somebody(byHand) }, nil},
		"without a network":         {[]string{"admin UNKNOWN"}, list, func(h *host) { h.somebody(byHand) }, nil},
		"logind does not answer":    {nil, list, func(h *host) { h.somebody(byHand); h.noLogind = true }, []string{"it is not known who is logged in", "systemd-logind"}},
		"no rules for IPv6":         {[]string{"admin " + office6}, "", func(h *host) { h.somebody("disable"); h.fw.NoIPv6 = true; h.somebody() }, []string{office6, "set IPV6=yes"}},
		"all of the list":           {[]string{"admin " + office, "admin ::ffff:" + office2}, list, func(h *host) { h.somebody(byHand) }, nil},
		"a site":                    {[]string{"sp_shop_example_abcdef " + stranger}, list, func(h *host) { h.somebody(byHand) }, nil},
		"on the console":            {[]string{"admin"}, list, func(h *host) { h.somebody(byHand) }, nil},
		"nobody is logged in":       {nil, list, func(h *host) { h.somebody(byHand) }, nil},
		"everybody reaches SSH":     {[]string{"admin " + stranger}, "", func(h *host) { h.somebody("disable") }, nil},
		"everybody, without logind": {nil, "", func(h *host) { h.somebody("disable"); h.noLogind = true }, nil},
	} {
		h := ready(t)
		h.accounts, h.sessions = []string{"admin"}, tt.sessions
		if tt.list != "" {
			if err := h.firewallServer().Change(t.Context(), firewall.Wanted{SSH: must(ParseNetworks([]string{tt.list}))}, nil, []int{22}); err != nil {
				t.Fatal(err)
			}
		}
		tt.change(h)
		h.stop("simple-panel.service")
		was, on, policy := h.rules(), h.fw.On, h.fw.Policy
		err := h.setup(answers())
		if tt.says == nil {
			if err != nil || !h.fw.On || h.fw.Policy != "DROP" || strings.Contains(h.rules(), stranger) {
				t.Errorf("%s: %v, on %v, %q", name, err, h.fw.On, h.rules())
			}
			continue
		}
		for _, want := range append(tt.says, "the firewall stays as it is") {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: no %q in %v", name, want, err)
			}
		}
		if h.rules() != was || h.fw.On != on || h.fw.Policy != policy || h.active("simple-panel.service") != "active" {
			t.Errorf("%s: on %v, policy %s, %q", name, h.fw.On, h.fw.Policy, h.rules())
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
	// The file of the panel is gone. The list begins anew, and SSH is for those for whom it was: also for "ssh confirm", which only adds.
	for _, limited := range []bool{true, false} {
		h := ready(t)
		if limited {
			h.write(firewall.Path, `{"SSH": ["192.0.2.0/24", "2001:db8::/32"], "Rules": []}`)
			h.mustSetup(answers())
		}
		h.remove(firewall.Path)
		h.start(h.root)
		if err := h.ConfirmSSH(t.Context(), session()); err != nil {
			t.Error(err)
		}
		confirmed := h.rules()
		if h.mustSetup(answers()); strings.Count(h.out.String(), "firewall.json is gone, so the firewall begins anew") != 1 || h.rules() != confirmed || h.fw.LetsIn(stranger, 22, "tcp") == limited || !h.fw.LetsIn(office, 22, "tcp") {
			t.Errorf("limited %v, %q, after ssh confirm %q\n%s", limited, h.rules(), confirmed, h.out)
		}
		if h.mustSetup(answers()); strings.Contains(h.out.String(), "is gone") || h.rules() != confirmed {
			t.Errorf("limited %v, once more: %q\n%s", limited, h.rules(), h.out)
		}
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

// inSession has the administrator run the setup in a session from an address.
func (h *host) inSession(client string) {
	h.t.Helper()
	h.sessions = append(h.sessions, "admin "+client)
	h.write("/proc/self/sessionid", fmt.Sprintln(len(h.sessions)+2))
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
	if err := h.RemoveGate(t.Context()); err != nil {
		t.Error(err)
	}
	if err := h.Setup.SetDomain(t.Context(), must(ident.ParseDomain("other.example.com"))); err != nil {
		t.Error(err)
	}
}
