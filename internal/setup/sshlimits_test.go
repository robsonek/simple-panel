package setup

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

func TestWhoGetsIn(t *testing.T) {
	for rule, want := range map[string]struct {
		everybody bool
		from      string // of a limited rule; "?" if it depends on more
	}{
		"ufw allow 22/tcp":                                  {everybody: true},
		"ufw limit 22/tcp comment 'mine'":                   {everybody: true},
		"ufw allow 22":                                      {everybody: true},
		"ufw allow log 22/tcp":                              {everybody: true},
		"ufw allow 20:30/tcp":                               {everybody: true},
		"ufw allow 22,80/tcp":                               {everybody: true},
		"ufw allow OpenSSH":                                 {everybody: true},
		"ufw allow 22/udp":                                  {},
		"ufw allow 2222/tcp":                                {},
		"ufw allow 'Nginx Full'":                            {},
		"ufw deny 22/tcp":                                   {},
		"ufw deny from 192.0.2.7 to any port 22 proto tcp":  {},
		"ufw allow out 22/tcp":                              {},
		"ufw allow out on eth0 to any port 22":              {},
		"ufw allow from 192.0.2.7 to any port 22 proto tcp": {from: "192.0.2.7/32"},
		"ufw limit from 192.0.2.7 to any port 22 proto tcp comment 'x'": {from: "192.0.2.7/32"},
		"ufw allow from 2001:db8::/32 to any port 22":                   {from: "2001:db8::/32"},
		"ufw allow from 10.0.0.0/8":                                     {from: "10.0.0.0/8"},
		"ufw allow from 192.0.2.7 to any port 80,22 proto tcp":          {from: "192.0.2.7/32"},
		"ufw allow from 192.0.2.7 to any port 22 proto udp":             {},
		"ufw allow from 192.0.2.7 to any port 80 proto tcp":             {},
		"ufw allow from 192.0.2.7 to any app OpenSSH":                   {from: "192.0.2.7/32"},
		"ufw allow from 192.0.2.7 to any app 'Nginx Full'":              {},
		"ufw allow in on wg0 to any port 22 proto tcp":                  {from: "?"},
		"ufw allow in on wg0":                                           {from: "?"},
		"ufw allow in on eth0 from 192.0.2.7 to any port 22":            {from: "?"},
		"ufw allow from 192.0.2.7 port 1000 to any port 22 proto tcp":   {from: "?"},
		"ufw allow from any to 203.0.113.7 port 22 proto tcp":           {from: "?"},
		"ufw route allow from 192.0.2.7 to any port 22":                 {},
	} {
		everybody, limited := whoGetsIn("Added user rules (see 'ufw status' for running firewall):\n"+rule+"\n", 22)
		got := ""
		for _, r := range limited {
			got = r.from.String()
			if !r.from.IsValid() {
				got = "?"
			}
		}
		if everybody != want.everybody || got != want.from {
			t.Errorf("%s: everybody %v, from %q", rule, everybody, got)
		}
	}
}

// connect makes a client connected to a port of this server, through a process of sshd.
func (h *host) connect(client string, port, pid int) {
	h.t.Helper()
	address := netip.MustParseAddr(client).As4()
	inode := pid*1000 + 7
	h.write("/proc/net/tcp", h.read("/proc/net/tcp")+strings.Replace(
		procSocket(fmt.Sprintf("0700A8C0:%04X", port), "01", inode), "00000000:0000",
		fmt.Sprintf("%02X%02X%02X%02X:C001", address[3], address[2], address[1], address[0]), 1))
	h.mkdir(fmt.Sprintf("/proc/%d/fd", pid))
	if err := os.Symlink(fmt.Sprintf("socket:[%d]", inode), h.at(fmt.Sprintf("/proc/%d/fd/4", pid))); err != nil {
		h.t.Fatal(err)
	}
}

// inSession makes the setup a process of an SSH session from this address.
func (h *host) inSession(client string, port int) {
	h.t.Helper()
	h.connect(client, port, 690)
	h.write("/proc/690/status", "Name:\tsshd-session\nPPid:\t650\n")
	h.write("/proc/695/status", "Name:\tbash\nPPid:\t690\n")
	h.write("/proc/700/status", "Name:\tsimple-panel\nPPid:\t695\n")
}

const officeRule = "ufw allow from 192.0.2.0/24 to any port 22 proto tcp\n"

func TestSSHStaysOpenForSomeAddressesOnly(t *testing.T) {
	for _, active := range []bool{false, true} {
		h := newHost(t)
		h.write(ufw, "")
		h.rules, h.filtering = []string{officeRule}, active
		h.inSession("192.0.2.9", 22)
		h.connect("198.51.100.66", 22, 691) // somebody who guesses passwords
		h.mustSetup(answers())
		if !h.filtering || !slices.Contains(h.rules, officeRule) {
			t.Errorf("active %v: %v %q", active, h.filtering, h.rules)
		}
		h.mustSetup(answers())
		if slices.ContainsFunc(h.rules, func(r string) bool { return strings.Contains(r, "22/tcp") }) {
			t.Errorf("active %v: SSH was opened for everybody: %q", active, h.rules)
		}
		if n := strings.Count(h.out.String(), `Only some addresses can reach SSH at port 22, because of your firewall rules: "ufw allow from 192.0.2.0/24 to any port 22 proto tcp"`); n != 2 {
			t.Errorf("active %v: said %d times:\n%s", active, n, h.out)
		}
	}
}

// Nobody may be locked out by the firewall that the setup turns on.
func TestSetupDoesNotCutOffTheSessionItRunsIn(t *testing.T) {
	const other = "198.51.100.9"
	for name, tt := range map[string]struct {
		rule   string
		active bool
		client func(h *host)
		want   string // part of the reason; "" if it goes on
	}{
		"another address":          {officeRule, false, func(h *host) { h.inSession(other, 22) }, "this session comes from " + other + ", and the rules of the firewall for SSH do not let that address in"},
		"another address, active":  {officeRule, true, func(h *host) { h.inSession(other, 22) }, "ufw allow from " + other + " to any port 22 proto tcp"},
		"an interface":             {"ufw allow in on wg0 to any port 22\n", false, func(h *host) { h.inSession(other, 22) }, "may not let that address in"},
		"an interface, active":     {"ufw allow in on wg0 to any port 22\n", true, func(h *host) { h.inSession(other, 22) }, ""},
		"no session, the variable": {officeRule, false, func(h *host) { h.getenv = func(string) string { return other + " 50000 203.0.113.7 22" } }, "this session comes from " + other},
		"an unknown session":       {officeRule, false, func(h *host) { h.connect(other, 22, 690) }, "which may be yours"},
		"the console":              {officeRule, false, func(*host) {}, ""},
		"a tunnel":                 {officeRule, false, func(h *host) { h.inSession("127.0.0.1", 22) }, ""},
		"another port":             {officeRule, false, func(h *host) { h.connect(other, 443, 690) }, ""},
		"everybody":                {officeRule + "ufw limit 22/tcp\n", false, func(h *host) { h.inSession(other, 22) }, ""},
	} {
		h := newHost(t)
		h.write(ufw, "")
		h.rules, h.filtering = strings.SplitAfter(strings.TrimSuffix(tt.rule, "\n")+"\n", "\n"), tt.active
		h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return r == "" })
		tt.client(h)
		before, rules := h.snapshot(), slices.Clone(h.rules)
		err := h.Check(t.Context())
		if tt.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
		if !maps.Equal(h.snapshot(), before) || !slices.Equal(h.rules, rules) || h.filtering != tt.active {
			t.Errorf("%s: something was changed", name)
		}
	}
}

// The last look is right before the firewall is turned on.
func TestFirewallStaysOffForASessionThatCameLater(t *testing.T) {
	h := newHost(t)
	h.write(ufw, "")
	h.rules = []string{officeRule}
	h.before = func(line string) {
		if strings.HasSuffix(line, "443/udp comment simple-panel: websites") {
			h.inSession("198.51.100.9", 22)
		}
	}
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "you could lock yourself out") || h.filtering {
		t.Errorf("%v, active %v", err, h.filtering)
	}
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
		if !inside && (strings.HasPrefix(line, "/usr/sbin/nginx") || strings.HasSuffix(line, "nginx.service") || strings.HasPrefix(line, "/test/nginx-base")) {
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
}
