package setup

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// rulesOf returns the rules of a firewall, one per line. halves are as in host.
func rulesOf(t *testing.T, text, settings string, halves map[string]string) firewall.Rules {
	t.Helper()
	h := &host{Setup: New(nil, nil), t: t, settings: settings, halves: halves}
	h.root = t.TempDir()
	h.rules = slices.DeleteFunc(strings.SplitAfter(text, "\n"), func(r string) bool { return strings.TrimSpace(r) == "" })
	h.storeRules()
	stored, err := firewall.ReadStored(h.root)
	if err != nil {
		t.Fatal(err)
	}
	return firewall.Parse("Added user rules (see 'ufw status' for running firewall):\n"+text, stored)
}

func TestWhoGetsIn(t *testing.T) {
	for rule, want := range map[string]struct {
		everybody bool
		from      string // of a limited rule; "?" if it depends on more
		profile   bool   // for everybody, but at which port?
	}{
		"ufw allow 22/tcp":                                              {everybody: true},
		"ufw limit 22/tcp comment 'mine'":                               {everybody: true},
		"ufw allow 22":                                                  {everybody: true},
		"ufw allow log 22/tcp":                                          {everybody: true},
		"ufw allow 20:30/tcp":                                           {everybody: true},
		"ufw allow 22,80/tcp":                                           {everybody: true},
		"ufw allow OpenSSH":                                             {profile: true},
		"ufw allow 'My SSH'":                                            {profile: true},
		"ufw allow from 192.0.2.7 to any app 'My SSH'":                  {from: "?"},
		"ufw allow Remote":                                              {profile: true}, // which has port 22 too
		"ufw allow from 192.0.2.7 to any app Remote":                    {from: "?"},
		"ufw allow 22/udp":                                              {},
		"ufw allow 2222/tcp":                                            {},
		"ufw allow 'Nginx Full'":                                        {},
		"ufw deny 22/tcp":                                               {},
		"ufw deny from 192.0.2.7 to any port 22 proto tcp":              {},
		"ufw allow out 22/tcp":                                          {},
		"ufw allow out on eth0 to any port 22":                          {},
		"ufw allow from 192.0.2.7 to any port 22 proto tcp":             {from: "192.0.2.7/32"},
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
		access := rulesOf(t, rule+"\n", "", nil).SSH(22)
		everybody, some := access.WhoGetsIn()
		from, profile := "", false
		for _, r := range access.Rules {
			switch {
			case !r.Opens:
			case r.Unclear:
				from = "?"
			case r.From.IsValid():
				from = r.From.String()
			default:
				profile = r.Profile
			}
		}
		if everybody != want.everybody || some != (want.from != "") || from != want.from || profile != want.profile {
			t.Errorf("%s: everybody %v, some %v, from %q, profile %v", rule, everybody, some, from, profile)
		}
	}

	// The application of Debian is for port 22 only, and the SSH server may have another.
	for _, rule := range []string{"ufw allow OpenSSH", "ufw allow from 192.0.2.7 to any app OpenSSH"} {
		if access := rulesOf(t, rule+"\n", "", nil).SSH(2222); len(access.Rules) > 0 {
			t.Errorf("%s: %+v", rule, access.Rules)
		}
	}
}

// The first rule about a client counts.
func TestLetsIn(t *testing.T) {
	const office = "ufw allow from 192.0.2.0/24 to any port 22 proto tcp"
	for _, tt := range []struct {
		rules       string
		in, certain bool // for 192.0.2.9
	}{
		{"", true, true}, // the setup is going to open the port
		{office, true, true},
		{office + "\nufw deny 22", true, true},
		{"ufw deny 22\n" + office, false, true},
		{"ufw deny 22", false, true},
		{"ufw deny 22\nufw allow 22/tcp", false, true},
		{"ufw deny from 192.0.2.9\nufw allow 22/tcp", false, true},
		{"ufw deny from 198.51.100.7\nufw allow 22/tcp", true, true},
		{"ufw allow 22/tcp\nufw deny from 192.0.2.9", true, true},
		{"ufw deny in on eth0\nufw allow 22/tcp", true, false},
		{"ufw deny in on eth0 from 198.51.100.7\nufw allow 22/tcp", true, true},
		{"ufw deny OpenSSH", true, false},
		{"ufw allow OpenSSH", true, true},
		{"ufw allow in on eth0", false, false},
		{"ufw allow in on eth0 from 198.51.100.7", false, true},
		{"ufw allow from 198.51.100.7", false, true},
		{"ufw allow from 192.0.2.9 to any app OpenSSH", true, true},
	} {
		if in, certain := rulesOf(t, tt.rules+"\n", "", nil).SSH(22).LetsIn(netip.MustParseAddr("192.0.2.9")); in != tt.in || certain != tt.certain {
			t.Errorf("%q: %v, certain %v", tt.rules, in, certain)
		}
	}
}

// With an SSH server at another port, the rule for the application lets nobody in.
func TestTheApplicationOpenSSHDoesNotCountAsOpen(t *testing.T) {
	h := newHost(t)
	h.write(ufw, "")
	h.rules = []string{"ufw allow OpenSSH\n"}
	h.mustSetup(answers())
	if !slices.Contains(h.rules, "ufw allow 22/tcp comment 'simple-panel: SSH'\n") {
		t.Errorf("rules %q", h.rules)
	}
}

// connect makes a client connected to a port of this server, through a process of sshd.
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

// The rules that the agent makes if somebody chooses in the panel who reaches SSH.
const (
	listed4 = "ufw allow from 192.0.2.0/24 to any port 22 proto tcp comment 'simple-panel: SSH'\n"
	listed6 = "ufw allow from 2001:db8::/64 to any port 22 proto tcp comment 'simple-panel: SSH'\n"
)

// limited is a server that is set up, with SSH open for these rules only.
func limited(t *testing.T, rules ...string) *host {
	t.Helper()
	h := ready(t)
	h.rules = append(slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 22/tcp") }), rules...)
	h.agentLooks("22/tcp")
	return h
}

// agentLooks has the agent note who is to reach SSH, as it does at its start and every six hours, or chosen after a change in the panel.
func (h *host) agentLooks(port string, chosen ...bool) {
	h.t.Helper()
	present, err := h.Setup.rules(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	access, there, err := firewall.ReadSSHAccess(h.root)
	if !there || err != nil {
		h.t.Fatal(there, err)
	}
	if len(chosen) > 0 {
		access = present.SSHAt(port)
		access.Ports = []string{port}
	}
	if err := access.Renewed(present, []string{port}).Keep(h.root, func(path string, data []byte) error { h.write(path, string(data)); return nil }); err != nil {
		h.t.Fatal(err)
	}
}

// begun gives the first setup its record, for a test of one step alone.
func (h *host) begun() {
	h.t.Helper()
	h.mkdir("/etc/simple-panel")
	h.record = new(record)
}

func (h *host) sshRules() (rules []string) {
	return slices.DeleteFunc(slices.Clone(h.rules), func(r string) bool { return !strings.Contains(r, "'simple-panel: SSH'") })
}

func TestTheSetupLeavesAListForSSH(t *testing.T) {
	t.Parallel()
	for name, rules := range map[string][]string{"IPv4": {listed4}, "IPv6": {listed6}, "both": {listed4, listed6}} {
		for command, run := range map[string]func(*host) error{
			"setup":       func(h *host) error { return h.setup(answers()) },
			"ssh confirm": func(h *host) error { return h.ConfirmSSH(h.t.Context(), session()) },
			"another rule was cut off": func(h *host) error {
				h.unloaded = map[string]bool{strings.TrimSpace(strings.Split(rules[0], " comment")[0]): true}
				h.write("/etc/simple-panel/setup.json", strings.Replace(h.read("/etc/simple-panel/setup.json"), "{", `{"Unfinished":["firewall"],`, 1))
				return h.setup(answers())
			},
		} {
			h := limited(t, rules...)
			before := slices.Clone(h.rules)
			if err := run(h); err != nil {
				t.Errorf("%s, %s: %v", name, command, err)
			}
			if !slices.Equal(h.rules, before) {
				t.Errorf("%s, %s: %q, and it was %q", name, command, h.rules, before)
			}
		}
	}
	h := limited(t, listed4, listed6)
	h.mustSetup(answers())
	if want := "Only these addresses can reach SSH at port 22: 192.0.2.0/24, 2001:db8::/64"; !strings.Contains(h.out.String(), want) || strings.Contains(h.out.String(), "because of your firewall rules") {
		t.Errorf("no %q in\n%s", want, h.out)
	}
}

// Otherwise everybody would reach SSH as soon as it has another port.
func TestAnotherPortOfSSHHasTheSameList(t *testing.T) {
	t.Parallel()
	const move = "/etc/ssh/sshd_config.d/10-port.conf"
	at := func(port string, rules ...string) (moved []string) {
		for _, r := range rules {
			moved = append(moved, strings.Replace(r, "port 22 ", "port "+port+" ", 1))
		}
		return moved
	}
	h := limited(t, listed4, listed6)
	h.write(move, "Port 2222\n")
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "Only these addresses can reach SSH at port 2222: 192.0.2.0/24, 2001:db8::/64") {
		t.Errorf("before sshd has read it: %v", err)
	}
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if want := at("2222", listed4, listed6); !slices.Equal(h.sshRules(), want) {
		t.Errorf("%q, want %q", h.sshRules(), want)
	}

	// It is ended after the first address. The next run adds the other one, and does not take the half for the whole.
	h = limited(t, listed4, listed6)
	h.write(move, "Port 22\nPort 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.fail[ufw+" allow proto tcp from 2001:db8::/64"] = "broken"
	if err := h.setup(answers()); err == nil {
		t.Error("no error")
	}
	if want := slices.Concat([]string{listed4, listed6}, at("2222", listed4)); len(h.sshRules()) != len(want) {
		t.Fatalf("%q, want %q", h.sshRules(), want)
	}
	delete(h.fail, ufw+" allow proto tcp from 2001:db8::/64")
	h.mustSetup(answers())
	if got := h.sshRules(); len(got) != 4 || !slices.Contains(got, at("2222", listed6)[0]) {
		t.Errorf("%q", got)
	}
	// Somebody has taken one away by hand since. That stays so.
	h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return r == at("2222", listed6)[0] })
	h.mustSetup(answers())
	if len(h.sshRules()) != 3 {
		t.Errorf("%q", h.sshRules())
	}

	// The owner has made the rule for one of them himself, as nothing else than that comment tells. SSH moves, whether the setup runs
	// before sshd has read it or only afterwards.
	for _, first := range []bool{true, false} {
		h = limited(t, listed6, "ufw allow from 198.51.100.9 to any port 22\n")
		h.write(move, "Port 2222\n")
		if first {
			if err := h.setup(answers()); err == nil {
				t.Error("no error before sshd has read it")
			}
		}
		h.systemctl([]string{"reload", sshService})
		h.mustSetup(answers())
		if got := h.sshRules(); len(got) != 2 || !slices.ContainsFunc(got, func(r string) bool { return strings.Contains(r, "from 198.51.100.9 to any port 2222 proto tcp") }) {
			t.Errorf("first %v: %q", first, got)
		}
	}
	// All of them are his, and the setup only runs once SSH is somewhere else.
	h = limited(t, officeRule)
	h.mustSetup(answers())
	h.write(move, "Port 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if got := h.sshRules(); len(got) != 1 || !strings.Contains(got[0], "from 192.0.2.0/24 to any port 2222 proto tcp") {
		t.Errorf("%q", got)
	}
	// Everybody reached SSH beside the one address, so everybody does at the new port.
	h = limited(t, listed4, "ufw allow 22/tcp comment 'simple-panel: SSH'\n")
	h.write(move, "Port 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if got := h.sshRules(); len(got) != 1 || got[0] != "ufw allow 2222/tcp comment 'simple-panel: SSH'\n" {
		t.Errorf("%q", got)
	}

	// SSH has two ports, and he has one rule for both of them together. The setup has made the other one.
	for _, managed := range []string{listed6, strings.Replace(listed6, "port 22 ", "port 2222 ", 1)} {
		h = limited(t, "ufw allow from 192.0.2.0/24 to any port 22,2222 proto tcp\n", managed)
		h.write(move, "Port 22\nPort 2222\n")
		h.systemctl([]string{"reload", sshService})
		h.mustSetup(answers())
		h.write(move, "Port 3333\n")
		h.systemctl([]string{"reload", sshService})
		h.mustSetup(answers())
		if !h.letsIn("192.0.2.7", 3333) || !h.letsIn("2001:db8::9", 3333) || h.letsIn("203.0.113.9", 3333) {
			t.Errorf("%q", h.rules)
		}
	}

	// SSH comes to a port that the panel has opened to somebody else before, and the agent has handed that rule over. That is not the list.
	h = limited(t, officeRule, "ufw allow from 2001:db8::/64 to any port 22 proto tcp\n")
	h.mustSetup(answers())
	h.rules = append(h.rules, "ufw allow from 198.51.100.9 to any port 2200 proto tcp comment 'simple-panel: SSH'\n")
	h.write(move, "Port 2200\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if !h.letsIn("192.0.2.7", 2200) || !h.letsIn("2001:db8::9", 2200) || !h.letsIn("198.51.100.9", 2200) || h.letsIn("203.0.113.9", 2200) {
		t.Errorf("%q", h.rules)
	}

	// Somebody chooses another list in the panel while SSH is at a port that the setup has not seen, and SSH comes back. A rule of the owner
	// that is still at the port from before is not that list.
	h = limited(t, listed4, "ufw allow from 198.51.100.9 to any port 22 proto tcp\n")
	h.mustSetup(answers())
	h.without(listed4)
	h.rules = append(h.rules, strings.Replace(listed6, "port 22 ", "port 2222 ", 1))
	h.agentLooks("2222/tcp", true)
	h.write(move, "Port 22\nPort 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	h.write(move, "Port 22\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if !h.letsIn("2001:db8::9", 22) || h.letsIn("192.0.2.7", 22) || h.letsIn("203.0.113.9", 22) {
		t.Errorf("%q", h.rules)
	}
	// Without a firewall that refuses the rest, nobody says that only some reach SSH.
	h.allows = true
	if limits, err := h.sshLimits(t.Context()); err != nil || limits != "" {
		t.Errorf("%q, %v", limits, err)
	}

	// A rule for a VPN is no reason to leave the list out, and neither is one of the owner for the new port.
	for mine, want := range map[string]int{"ufw allow in on wg0\n": 2, "ufw allow from 203.0.113.7 to any port 2222 proto tcp\n": 2} {
		h = limited(t, listed4, listed6, mine)
		h.write(move, "Port 22\nPort 2222\n")
		h.systemctl([]string{"reload", sshService})
		h.mustSetup(answers())
		if strings.Contains(h.out.String(), "who is not in the list of addresses for SSH") != strings.Contains(mine, "203.0.113.7") {
			t.Errorf("%q:\n%s", mine, h.out)
		}
		if got := len(h.sshRules()) - 2; got != want || !slices.Contains(h.rules, mine) || slices.ContainsFunc(h.rules, func(r string) bool { return strings.Contains(r, " 2222/tcp") }) {
			t.Errorf("%q: %q", mine, h.rules)
		}
	}

	// Without a list everybody gets in, also if the rule for that is one of the owner.
	h = limited(t, "ufw allow 22/tcp\n", at("2200", listed4)[0])
	h.write(move, "Port 22\nPort 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if !slices.Contains(h.rules, "ufw allow 2222/tcp comment 'simple-panel: SSH'\n") {
		t.Errorf("%q", h.rules)
	}
}

// ufw has both rules for the new port in its files, and the kernel takes only one. The rules at the port before are all that knows the
// list, so they stay until everybody gets in at the new one.
func TestSSHKeepsItsOldRulesUntilTheKernelHasTheNewOnes(t *testing.T) {
	t.Parallel()
	h := limited(t, listed4, listed6)
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.unloaded, h.deadRules = map[string]bool{"ufw allow from 2001:db8::/64 to any port 2222 proto tcp": true}, true
	for range 2 {
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "2222/tcp for 2001:db8::/64") {
			t.Errorf("%v", err)
		}
		if got := h.sshRules(); !slices.Contains(got, listed4) || !slices.Contains(got, listed6) || strings.Contains(strings.Join(got, ""), "from 2001:db8::/64 to any port 2222") {
			t.Fatalf("%q", got) // what the kernel has not taken is not in the files either
		}
	}
	h.deadRules = false
	h.mustSetup(answers())
	if got := h.sshRules(); len(got) != 2 || strings.Contains(strings.Join(got, ""), "port 22 ") || len(h.unloaded) > 0 {
		t.Errorf("%q", got)
	}
}

// The owner has made each rule himself, SSH has moved, and the kernel takes only one of the two at the new port. That one must not count
// for the whole list the next time.
func TestAHalfCopiedListOfTheOwnerIsFinished(t *testing.T) {
	t.Parallel()
	h := limited(t, officeRule, "ufw allow from 198.51.100.9 to any port 22 proto tcp\n")
	h.mustSetup(answers())
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.refuses = "from 192.0.2.0/24 to any port 2222"
	for range 2 {
		if err := h.setup(answers()); err == nil {
			t.Error("no error, although the kernel lacks a rule")
		}
	}
	h.refuses = ""
	h.mustSetup(answers())
	if got := h.sshRules(); len(got) != 2 {
		t.Errorf("%q", got)
	}
}

// A rule of the owner closes the new port. The list is only at the port that SSH has left then, and must be there once he has deleted
// his rule: otherwise the port opens to everybody.
func TestTheListWaitsWhileTheNewPortOfSSHIsClosed(t *testing.T) {
	t.Parallel()
	const deny = "ufw deny 2222/tcp\n"
	h := limited(t, listed4, listed6, deny)
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	h.systemctl([]string{"reload", sshService})
	for range 2 {
		h.mustSetup(answers())
		if got := h.sshRules(); !slices.Equal(got, []string{listed4, listed6}) || !strings.Contains(h.out.String(), "ufw delete deny 2222/tcp") {
			t.Fatalf("%q\n%s", got, h.out)
		}
	}
	h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return r == deny })
	h.mustSetup(answers())
	if got := strings.Join(h.sshRules(), ""); len(h.sshRules()) != 2 || strings.Count(got, " port 2222 ") != 2 {
		t.Errorf("%q", h.sshRules())
	}
}

// ufw has deleted the rule for the port that SSH has left, and the kernel goes on with it.
func TestTheOldPortOfSSHIsClosedInTheKernel(t *testing.T) {
	t.Parallel()
	const strange = "203.0.113.9"
	h := ready(t)
	h.keeps = "22/tcp"
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if kernel := h.kernel(false); firewalltest.LetsIn(kernel, netip.MustParseAddr(strange), 22, "tcp") || !firewalltest.LetsIn(kernel, netip.MustParseAddr(strange), 2222, "tcp") {
		t.Errorf("%s", kernel)
	}
}

// Nobody is told to delete the rule through which he is connected, or one for somebody whom the list has.
func TestTheRuleThroughWhichHeComesIsNotToBeDeleted(t *testing.T) {
	t.Parallel()
	const advice = "who is not in the list of addresses for SSH"
	for rule, tt := range map[string]struct {
		client string
		named  bool
	}{
		"ufw allow from 203.0.113.7 to any port 2222 proto tcp\n":    {"", true},
		"ufw allow from 203.0.113.7 to any port 2222\n":              {"203.0.113.7", false},
		"ufw allow from 203.0.113.0/24 to any port 2222 proto tcp\n": {"203.0.113.7", false},
		"ufw allow from 192.0.2.7 to any port 2222 proto tcp\n":      {"", false}, // the list has 192.0.2.0/24
		"ufw allow from 192.0.0.0/16 to any port 2222 proto tcp\n":   {"", true},
	} {
		h := limited(t, listed4, listed6, rule)
		h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
		h.systemctl([]string{"reload", sshService})
		if tt.client != "" {
			h.inSession(tt.client, 2222)
		}
		h.mustSetup(answers())
		if strings.Contains(h.out.String(), advice) != tt.named || !slices.Contains(h.rules, rule) || len(h.sshRules()) != 2 {
			t.Errorf("%q, from %q: %q\n%s", rule, tt.client, h.rules, h.out)
		}
	}
}

// A rule of the owner about the new port keeps out some of the list. The setup leaves it and says so.
func TestARuleOfTheOwnerAtANewPortOfSSHIsNamed(t *testing.T) {
	t.Parallel()
	h := limited(t, "ufw deny from 192.0.2.0/25 to any port 2222\n", listed4)
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if want := `the firewall rule "ufw deny from 192.0.2.0/25 to any port 2222" keeps some out of SSH at port 2222/tcp who are to reach it`; !strings.Contains(h.out.String(), want) {
		t.Errorf("no %q in\n%s", want, h.out)
	}
}

// Somebody changes the list in the panel, SSH moves, the setup runs or does not, and the kernel refuses a rule now and then. Whenever
// the setup is content, exactly those of the last list reach SSH, and nothing is left at another port.
func TestRandomMovesOfSSHKeepTheList(t *testing.T) {
	randomtest.Each(t, 25, 5, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 1735))
		addresses := []string{"192.0.2.0/24", "198.51.100.9/32", "2001:db8::/64", "203.0.113.7/32"}
		some := func() (list []netip.Prefix) {
			for _, address := range addresses {
				if len(list) == 0 || random.IntN(2) == 0 {
					list = append(list, netip.MustParsePrefix(address))
				}
			}
			return list
		}
		action, list, port := []string{"allow", "allow", "limit"}[random.IntN(3)], some(), "22"
		var rules, his []string
		for _, network := range list {
			made := " comment 'simple-panel: SSH'"
			if random.IntN(3) == 0 {
				made, his = "", append(his, firewall.Address(network)) // the owner has made it himself
			}
			rules = append(rules, fmt.Sprintf("ufw %s from %s to any port 22 proto tcp%s\n", action, firewall.Address(network), made))
		}
		h := limited(t, rules...)
		if random.IntN(2) == 0 {
			h.mustSetup(answers())
		}
		var walk []string
		again := false // SSH has come back to the port at which the owner has made his rules, so they count
		for range 2 + random.IntN(5) {
			switch random.IntN(3) {
			case 0: // as the agent does it
				list, again = some(), false
				walk = append(walk, fmt.Sprint("list ", list))
				present, err := h.Setup.rules(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				fixed := []api.FixedPort{{Port: port, Proto: "tcp", Purpose: api.SSHPurpose}}
				state := api.FirewallStatus{Installed: true, Active: true, Incoming: "deny", IPv6: true, Fixed: fixed}
				for _, r := range present.All {
					r.Setup, r.Left = r.Comment == firewall.SSHComment, r.LeftBySSH(fixed)
					state.Rules = append(state.Rules, r.FirewallEntry)
				}
				plan, u := reach.PlanSSH(state, list), h.stored()
				if plan.Closing+plan.Wide != "" {
					t.Fatalf("%+v", plan)
				}
				for _, r := range plan.Adds {
					u.Change(r.Action, "proto", "tcp", "from", firewall.Address(*r.From), "to", "any", "port", port, "comment", firewall.SSHComment)
				}
				for _, i := range plan.Goes {
					words := strings.Fields(plan.Before.Rules[i].Text)[1:]
					u.Change(append([]string{"delete"}, words...)...)
				}
				h.rules = nil
				for _, r := range u.Rules {
					h.rules = append(h.rules, strings.TrimSpace(r)+"\n")
				}
				h.halves = u.Halves
				h.agentLooks(port+"/tcp", true)
			case 1:
				to := []string{"22", "2222", "3333"}[random.IntN(3)]
				walk = append(walk, "port "+to)
				h.without("ufw allow " + to + "/tcp\n") // it is not for something else any more
				h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port "+to+"\n")
				if to != port && random.IntN(2) == 0 {
					walk = append(walk, "setup before sshd has read it")
					if err := h.setup(answers()); err == nil {
						t.Error("no error")
					}
				}
				h.systemctl([]string{"reload", sshService})
				if to != port && random.IntN(3) == 0 { // the port before is for something else now
					walk = append(walk, "everybody reaches port "+port)
					h.rules = append(h.rules, "ufw allow "+port+"/tcp\n")
				}
				again = again || to != port && to == "22"
				port = to
			}
			if random.IntN(5) == 0 { // and sshd goes on at the same port once that is corrected
				walk = append(walk, "setup while sshd does not start")
				h.sshdStops()
				if err := h.setup(answers()); err == nil {
					t.Errorf("%q: the setup is content", walk)
				}
				h.sshdStarts()
			}
			if random.IntN(3) == 0 {
				text := fmt.Sprintf("from %s to any port %s proto tcp", firewall.Address(list[random.IntN(len(list))]), port)
				h.refuses = text
				walk = append(walk, "setup without "+text)
				if err := h.setup(answers()); err == nil {
					t.Errorf("%q: the kernel lacks a rule, and the setup is content", walk)
				}
				h.refuses = ""
			}
		}
		h.mustSetup(answers())
		var want, got []string
		for _, network := range list {
			want = append(want, firewall.Address(network)+" "+port)
		}
		for _, r := range h.rules {
			if words := strings.Fields(r); strings.Contains(r, "'simple-panel: SSH'") || strings.Contains(r, "from ") && words[7] == port {
				if words[2] != "from" {
					got = append(got, "everybody "+words[2])
					continue
				}
				got = append(got, words[3]+" "+words[7])
			}
		}
		// A rule of the owner stays at a port that SSH has left. If SSH comes back there, his address reaches it again, and the setup says so.
		// Otherwise nobody gets in whom somebody has taken off the list.
		got = slices.DeleteFunc(got, func(who string) bool {
			address, _, _ := strings.Cut(who, " ")
			return again && !slices.Contains(want, who) && slices.Contains(his, address)
		})
		for _, address := range []string{"192.0.2.9", "198.51.100.9", "203.0.113.7", "203.0.113.9", "2001:db8::9", "2001:db9::9"} {
			from := netip.MustParseAddr(address)
			number, _ := strconv.Atoi(port)
			in := firewalltest.LetsIn(h.kernel(from.Is6()), from, number, "tcp")
			listed := slices.ContainsFunc(list, func(network netip.Prefix) bool { return network.Contains(from) })
			owners := slices.ContainsFunc(his, func(text string) bool {
				return text == address || strings.Contains(text, "/") && netip.MustParsePrefix(text).Contains(from)
			})
			if in != listed && !(in && owners && again) {
				t.Errorf("%q\nfrom %q: for the kernel, %s gets in: %v", walk, rules, address, in)
			}
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%q\nfrom %q\n got %q\nwant %q", walk, rules, got, want)
		}
	})
}

// Nobody is connected who would notice.
func TestTheConsoleIsToldWhatMayCloseSSH(t *testing.T) {
	const (
		mayClose   = `Your firewall rule "ufw deny OpenSSH" may keep people from SSH at port 22`
		conditions = `The firewall opens port 22 only under conditions, because of your firewall rules: "ufw allow in on wg0 to any port 22"`
	)
	for rules, want := range map[string]string{
		"ufw deny OpenSSH\nufw allow 22/tcp\n":    mayClose,
		"ufw allow 22/tcp\nufw deny OpenSSH\n":    "",
		"ufw deny from 192.0.2.7\nufw allow 22\n": "",
		"ufw allow in on wg0 to any port 22\n":    conditions,
		"ufw allow in on wg0\nufw limit 22/tcp\n": "",
	} {
		h := newHost(t)
		h.write(ufw, "")
		h.rules = strings.SplitAfter(strings.TrimSuffix(rules, "\n"), "\n")
		h.rules[len(h.rules)-1] += "\n"
		h.mustSetup(answers())
		for _, text := range []string{mayClose, conditions} {
			if got := strings.Contains(h.out.String(), text); got != (text == want) {
				t.Errorf("%q: %v, want %q:\n%s", rules, got, want, h.out)
			}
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
		"a rule against it":        {"ufw deny from " + other + "\nufw allow 22/tcp\n", false, func(h *host) { h.inSession(other, 22) }, "ufw prepend allow from " + other},
		"closed for the others":    {officeRule + "ufw deny 22\n", false, func(h *host) { h.inSession("192.0.2.9", 22) }, ""},
		"closed for everybody":     {"ufw deny 22\n", false, func(h *host) { h.inSession(other, 22) }, "do not let that address in"},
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

const (
	office, home, office6 = "192.0.2.9", "198.51.100.9", "2001:db8::9"

	// What the setup does with a firewall that is off, on, or on but lets in what no rule
	// is about.
	opens = "opens" // it goes on, and SSH is open for everybody afterwards
	keeps = "keeps" // it goes on, and the rules for SSH are the same
	stops = "stops" // it ends before any change
)

// Whoever is connected must be able to connect again. Wherever that is not certain, and
// the setup would change who gets in, it stops.
func TestRulesOfTheFirewallAndThePresentSession(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		rules, half     string // half is the kind of addresses that is left of the first rule
		client          string
		off, on, allows string
	}{
		{"", "", office, opens, opens, opens},
		// For everybody.
		{"allow 22/tcp", "", office, keeps, keeps, keeps},
		{"allow 22/tcp", "", office6, keeps, keeps, keeps},
		{"limit 22", "", home, keeps, keeps, keeps},
		{"allow 22/tcp", "4", office, opens, opens, opens},
		{"allow 22/tcp", "6", office, opens, opens, opens},
		{"allow 22/tcp", "4", office6, opens, opens, opens},
		{"limit log 22", "6", office, opens, opens, opens},
		// For an interface.
		{"allow in on wg0 to any port 22", "", office, stops, keeps, stops},
		{"allow in on wg0", "", office6, stops, keeps, stops},
		{"allow in on wg0 to any port 22", "6", office, stops, stops, stops},
		// For an application.
		{"allow OpenSSH", "", office, opens, opens, opens},
		{"allow OpenSSH", "6", office, opens, opens, opens},
		{"allow from 192.0.2.0/24 to any app OpenSSH", "", office, keeps, keeps, keeps},
		{"allow from 192.0.2.0/24 to any app 'My SSH'", "", office, stops, keeps, stops},
		// For an address.
		{"allow from 192.0.2.0/24 to any port 22 proto tcp", "", office, keeps, keeps, keeps},
		{"allow from 192.0.2.0/24 to any port 22 proto tcp", "", home, stops, stops, stops},
		{"allow from 192.0.2.0/24 to any port 22 proto tcp", "", office6, stops, stops, stops},
		{"allow from 2001:db8::/32 to any port 22", "", office6, keeps, keeps, keeps},
		{"allow from 2001:db8::/32 to any port 22", "", office, stops, stops, stops},
		// Both.
		{"allow in on wg0\nallow from 192.0.2.9", "", office, keeps, keeps, keeps},
		{"allow 22/tcp\nallow from 192.0.2.0/24", "6", office, keeps, keeps, keeps},
		{"allow 22/tcp\nallow from 192.0.2.0/24", "6", home, stops, stops, stops},
		{"allow 22/tcp\nallow from 2001:db8::/32", "4", home, keeps, keeps, keeps},
		// Against somebody.
		{"deny 22", "", office, stops, stops, stops},
		{"deny 22", "6", office, stops, stops, stops},
		{"deny from 192.0.2.9\nallow 22/tcp", "", office, stops, stops, stops},
		{"allow 22/tcp\ndeny from 192.0.2.9", "", office, keeps, keeps, keeps},
		{"deny in on eth0\nallow 22/tcp", "", office, stops, keeps, stops},
		{"allow from 192.0.2.9\ndeny 22", "", office, keeps, keeps, keeps},
	} {
		for state, want := range map[string]string{"off": tt.off, "on": tt.on, "on, lets everybody in": tt.allows} {
			name := fmt.Sprintf("%q (%s) for %s, the firewall is %s", tt.rules, tt.half, tt.client, state)
			h := newHost(t)
			h.write(ufw, "")
			var rules []string
			for rule := range strings.Lines(tt.rules) {
				rules = append(rules, "ufw "+strings.TrimSpace(rule)+"\n")
			}
			h.rules, h.filtering, h.allows = slices.Clone(rules), state != "off", state == "on, lets everybody in"
			if tt.half != "" {
				h.halves = map[string]string{strings.TrimSpace(rules[0]): tt.half}
			}
			h.inSession(tt.client, 22)
			open := func() bool {
				present, err := h.Setup.rules(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				return present.Port("22/tcp").Open
			}
			before, was := h.snapshot(), open()
			err := h.Check(t.Context())
			if want == stops {
				if err == nil || !strings.Contains(err.Error(), "you could lock yourself out") && !strings.Contains(err.Error(), "closes port 22/tcp") || !maps.Equal(before, h.snapshot()) || !slices.Equal(h.rules, rules) {
					t.Errorf("%s: %v, rules %q", name, err, h.rules)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			// Only the step of the firewall matters here.
			h.begun()
			if err := h.firewall(t.Context()); err != nil || !h.filtering || h.allows {
				t.Errorf("%s: %v, on %v, lets everybody in %v", name, err, h.filtering, h.allows)
			}
			if is := open(); is != (was || want == opens) || was && want == opens {
				t.Errorf("%s: open for everybody: %v, before %v, rules %q", name, is, was, h.rules)
			}
			for _, rule := range rules {
				if !slices.Contains(h.rules, rule) {
					t.Errorf("%s: %q is gone", name, rule)
				}
			}
		}
	}
}

// Which address counts, with a rule for the office only. The variable is SSH_CONNECTION.
func TestWhereThePresentSessionComesFrom(t *testing.T) {
	for name, tt := range map[string]struct {
		parent, variable string // of this process
		connected        []string
		goesOn           bool
	}{
		"direct, office": {office, office, nil, true},
		"direct, home":   {home, home, nil, false},
		// sudo takes the variable away.
		"sudo, office": {office, "", []string{home}, true},
		"sudo, home":   {home, "", []string{office}, false},
		// Neither tmux nor screen are below sshd.
		"tmux, office": {"", office, []string{office}, true},
		"tmux, started in the office, attached from home":   {"", office, []string{home}, false},
		"tmux, the connection of the office is still there": {"", office, []string{office, home}, false},
		"tmux, started at home, attached from the office":   {"", home, []string{office}, false},
		"tmux with sudo, office":                            {"", "", []string{office}, true},
		"tmux with sudo, home":                              {"", "", []string{home}, false},
		// mosh has no connection.
		"mosh, office":                      {"", office, nil, true},
		"mosh, home":                        {"", home, nil, false},
		"mosh, home, a colleague is there":  {"", home, []string{office}, false},
		"mosh, office, a stranger is there": {"", office, []string{home}, false},
		"the console":                       {"", "", nil, true},
		"the console, a stranger is there":  {"", "", []string{home}, false},
	} {
		for _, active := range []bool{false, true} { // with a default that lets everybody in
			h := newHost(t)
			h.write(ufw, "")
			h.rules, h.filtering, h.allows = []string{officeRule}, active, active
			h.getenv = func(string) string {
				if tt.variable == "" {
					return ""
				}
				return tt.variable + " 50000 203.0.113.7 22"
			}
			if tt.parent != "" {
				h.inSession(tt.parent, 22)
			}
			for i, client := range tt.connected {
				h.connect(client, 22, 800+i)
			}
			if err := h.Check(t.Context()); (err == nil) != tt.goesOn || err != nil && !strings.Contains(err.Error(), "you could lock yourself out") {
				t.Errorf("%s, active %v: %v", name, active, err)
			}
		}
	}
}

// Without rules for IPv6, ufw closes everything there.
func TestSetupOverIPv6WithoutRulesForIt(t *testing.T) {
	for client, goesOn := range map[string]bool{office: true, office6: false} {
		h := newHost(t)
		h.write(ufw, "")
		h.rules, h.settings = []string{"ufw allow 22/tcp\n"}, map[bool]string{true: "IPV6=no\n", false: "# IPV6=yes\n"}[goesOn] // without a line it is off
		h.inSession(client, 22)
		if err := h.Check(t.Context()); (err == nil) != goesOn || err != nil && !strings.Contains(err.Error(), "IPV6=no") {
			t.Errorf("%s: %v", client, err)
		}
		if goesOn {
			h.begun()
			if err := h.firewall(t.Context()); err != nil || !slices.Contains(h.rules, "ufw allow 22/tcp\n") {
				t.Errorf("%v, rules %q", err, h.rules)
			}
		}
	}
}

// What the owner has chosen for one half of a rule counts. ufw would replace it by the
// rule of the setup.
func TestHalvesOfTheOwnerAreNeverReplaced(t *testing.T) {
	type half struct{ rule, family string }
	for name, tt := range map[string]struct {
		halves  []half
		port    string // of the reason, "" if the setup goes on
		closing half
		want    []string // rules afterwards
	}{
		"IPv6 denied":               {[]half{{"ufw allow 22/tcp", "4"}, {"ufw deny 22/tcp", "6"}}, "22/tcp", half{"ufw deny 22/tcp", "IPv6"}, nil},
		"IPv4 rejected, with a log": {[]half{{"ufw reject log 443/udp", "4"}, {"ufw allow 443/udp", "6"}}, "443/udp", half{"ufw reject log 443/udp", "IPv4"}, nil},
		"denied, nothing else":      {[]half{{"ufw deny 80/tcp", "6"}}, "80/tcp", half{"ufw deny 80/tcp", "IPv6"}, nil},
		"denied for every protocol": {[]half{{"ufw deny 443", "6"}}, "443/tcp", half{"ufw deny 443", "IPv6"}, nil},
		"both denied":               {[]half{{"ufw deny 22/tcp", "46"}}, "22/tcp", half{"ufw deny 22/tcp", "IPv4"}, nil},
		// The other half gets what this one has.
		"a limit":                       {[]half{{"ufw limit 22/tcp comment 'mine'", "6"}}, "", half{}, []string{"ufw limit 22/tcp comment 'mine'\n"}},
		"a limit for websites":          {[]half{{"ufw limit log 443/tcp", "4"}}, "", half{}, []string{"ufw limit log 443/tcp\n"}},
		"a log":                         {[]half{{"ufw allow log 80/tcp", "4"}}, "", half{}, []string{"ufw allow log 80/tcp\n"}},
		"each half for itself":          {[]half{{"ufw limit 22/tcp", "4"}, {"ufw allow 22/tcp", "6"}}, "", half{}, []string{"ufw limit 22/tcp\n", "ufw allow 22/tcp\n"}},
		"without effect behind another": {[]half{{"ufw allow 443", "4"}, {"ufw deny 443/tcp", "4"}}, "", half{}, []string{"ufw allow 443\n", "ufw deny 443/tcp\n", "ufw allow 443/tcp comment 'simple-panel: websites'\n"}},
		// It comes too late to close anything.
		"denied behind an open port": {[]half{{"ufw allow 22/tcp", "46"}, {"ufw deny 22", "6"}}, "", half{}, []string{"ufw allow 22/tcp\n", "ufw deny 22\n"}},
	} {
		h := newHost(t)
		h.write(ufw, "")
		h.halves = map[string]string{}
		for _, half := range tt.halves {
			h.rules = append(h.rules, half.rule+"\n")
			if text, _, _ := strings.Cut(half.rule, " comment "); half.family != "46" {
				h.halves[text] = half.family
			}
		}
		before, rules, halves := h.snapshot(), slices.Clone(h.rules), maps.Clone(h.halves)
		err := h.Check(t.Context())
		if tt.port != "" {
			want := fmt.Sprintf("the firewall rule %q closes port %s for %s, which this server needs; to remove it, run: ufw delete %s", tt.closing.rule, tt.port, tt.closing.family, strings.TrimPrefix(tt.closing.rule, "ufw "))
			if err == nil || !strings.Contains(err.Error(), want) || !maps.Equal(before, h.snapshot()) {
				t.Errorf("%s: no %q in %v", name, want, err)
			}
			// Also if the rule comes while the setup runs.
			h.begun()
			if err := h.firewall(t.Context()); err == nil || !strings.Contains(err.Error(), want) || h.filtering {
				t.Errorf("%s, later: %v, on %v", name, err, h.filtering)
			}
			for _, rule := range rules {
				if text := strings.TrimSpace(rule); !slices.Contains(h.rules, rule) || h.halves[text] != halves[text] {
					t.Errorf("%s: %q was changed: %q %v", name, rule, h.rules, h.halves)
				}
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		h.begun()
		if err := h.firewall(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, rule := range tt.want {
			if !slices.Contains(h.rules, rule) {
				t.Errorf("%s: no %q in %q", name, rule, h.rules)
			}
		}
	}
}

// Of the ports of the websites, one half can be gone as well.
func TestMissingHalvesAreOpened(t *testing.T) {
	h := newHost(t)
	h.write(ufw, "")
	h.halves = map[string]string{}
	for port, half := range map[string]string{"22/tcp": "6", "80/tcp": "6", "443/tcp": "4", "443/udp": "6"} {
		h.rules = append(h.rules, "ufw allow "+port+"\n")
		h.halves["ufw allow "+port] = half
	}
	h.begun()
	if err := h.firewall(t.Context()); err != nil || len(h.halves) > 0 {
		t.Errorf("%v, only half: %v", err, h.halves)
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

// If sshd does not say at which ports it listens, nobody knows whether that session stays possible.
func TestFirewallStaysOffIfOneLookAtSSHFails(t *testing.T) {
	for failing := 1; ; failing++ {
		h := newHost(t)
		h.write(ufw, "")
		h.rules = []string{officeRule}
		later, looks := false, 0
		h.before = func(line string) {
			delete(h.fail, "sshd -T")
			if strings.HasSuffix(line, "443/udp comment simple-panel: websites") {
				h.inSession("198.51.100.9", 22)
				later = true
			}
			if later && strings.HasSuffix(line, "/sshd -T") {
				if looks++; looks == failing {
					h.fail["sshd -T"] = "Cannot allocate memory"
				}
			}
		}
		if err := h.setup(answers()); err == nil || h.filtering {
			t.Errorf("look %d has failed: %v, active %v", failing, err, h.filtering)
		}
		if looks < failing {
			if failing < 3 {
				t.Errorf("only %d looks, so this proves nothing", looks)
			}
			return
		}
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

// Whoever lets only some addresses reach the panel or the websites has a reason. The setup
// opens a port only if nothing does.
func TestLimitedPortsOfTheServerAreNotOpened(t *testing.T) {
	const (
		opensAll   = ". To let everybody in, run: ufw "
		conditions = "The firewall opens port 80 only under conditions, because of"
		limitSays  = `Only some addresses can reach the websites at port 80, because of your firewall rules: "`
		webSays    = "Certificates of Let's Encrypt need port 80 from everywhere"
		ready      = "\nThe server is ready.\n"
		except     = "\nThe server is ready, except for:\n"
	)
	office := func(to string) string { return "ufw allow from 192.0.2.0/24 to any " + to + "\n" }
	for name, tt := range map[string]struct {
		about  string // the ports, whose other rules go
		rules  string
		half   string   // is left of the first rule
		opened []string // by the setup, for everybody
		says   string
	}{
		"nothing":                        {"80", "", "", []string{"80/tcp"}, ready},
		"port 80 for an office":          {"80", office("port 80 proto tcp"), "", nil, limitSays},
		"port 80 for an office, IPv6":    {"80", "ufw allow from 2001:db8::/32 to any port 80\n", "", nil, limitSays},
		"port 80 for an office, a limit": {"80", "ufw limit from 192.0.2.9 to any port 80 proto tcp\n", "", nil, limitSays},
		"an interface":                   {"80", "ufw allow in on wg0 to any port 80\n", "", nil, conditions},
		"one half":                       {"80", "ufw allow 80/tcp\nufw allow from 2001:db8::/32 to any port 80\n", "4", nil, limitSays},
		"the other half":                 {"80", "ufw allow 80/tcp\n" + office("port 80"), "6", nil, limitSays},
		"closed for the others":          {"80", office("port 80") + "ufw deny 80\n", "", nil, opensAll + "delete deny 80 && ufw allow 80/tcp"},
		"a way for everybody":            {"80", office("port 80"), "", nil, webSays + opensAll + "allow 80/tcp\n"},
		"a server address":               {"80", "ufw allow from any to 203.0.113.7 port 80\n", "", nil, conditions},
		"another port":                   {"80", office("port 9000 proto tcp"), "", []string{"80/tcp"}, ready},
		"another protocol":               {"80", office("port 80 proto udp"), "", []string{"80/tcp"}, ready},
		"against somebody":               {"80", "ufw deny from 192.0.2.9 to any port 80 proto tcp\n", "", []string{"80/tcp"}, ready},
		"port 80":                        {"80", office("port 80 proto tcp"), "", nil, webSays},
		"port 443":                       {"443", office("port 443"), "", nil, webSays},
		"port 443, only TCP":             {"443", office("port 443 proto tcp"), "", nil, webSays}, // HTTP/3 would be a way around it
		"port 443, only UDP":             {"443", office("port 443 proto udp"), "", []string{"443/tcp"}, webSays},
		"an application":                 {"80 443", office("app 'Nginx Full'"), "", nil, webSays},
		"an open application":            {"80 443", "ufw allow 'Nginx Full'\n", "", []string{"443/udp"}, ready},
		"port 80, denied after it":       {"80", office("port 80 proto tcp") + "ufw deny 80\n", "", nil, opensAll + "delete deny 80 && ufw allow 80/tcp"},
		"port 80, on an interface":       {"80", "ufw allow in on eth0 to any port 80 proto tcp\n", "", nil, "The firewall opens port 80 only under conditions, because of"},
		"port 443, denied in a list":     {"443", office("port 443") + "ufw deny 440:450/tcp\n", "", nil, opensAll + "delete deny 440:450/tcp && ufw allow 443/tcp"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			about := func(rule string) bool {
				return slices.ContainsFunc(strings.Fields(tt.about), func(port string) bool {
					return strings.HasPrefix(rule, "ufw allow "+port+"/")
				})
			}
			check := func(when string, h *host, err error) {
				t.Helper()
				var opened []string
				for _, rule := range h.rules {
					if about(rule) && !strings.Contains(tt.rules, rule) {
						opened = append(opened, strings.Fields(rule)[2])
					}
				}
				slices.Sort(opened)
				out := h.out.String()
				if err != nil || !h.filtering || !slices.Equal(opened, tt.opened) || !strings.Contains(out, tt.says) {
					t.Errorf("%s: %v, opened %q, rules %q\n%s", when, err, opened, h.rules, out)
				}
				if limited := tt.says != ready; strings.Contains(out, except) != limited || strings.Contains(out, ready) == limited {
					t.Errorf("%s:\n%s", when, out)
				}
				if everybody := !slices.Contains([]string{"port 443", "port 443, only TCP", "port 443, denied in a list", "an application"}, name); strings.Contains(out, "Everybody can reach its sign-in") != everybody {
					t.Errorf("%s, who reaches the panel:\n%s", when, out)
				}
				if n := strings.Count(out, " at port 443, because of"); n > 1 && name != "port 443, denied in a list" { // which only closes TCP, so UDP has other rules
					t.Errorf("%s: a limit is named %d times:\n%s", when, n, out)
				}
				for rule := range strings.Lines(tt.rules) {
					if text := strings.TrimSpace(rule); !slices.Contains(h.rules, rule) || strings.HasPrefix(tt.rules, rule) && h.halves[text] != tt.half {
						t.Errorf("%s: %q was changed: %q %q", when, rule, h.rules, h.halves)
					}
				}
			}
			limit := func(h *host) {
				h.rules = slices.DeleteFunc(h.rules, about)
				h.rules = append(slices.DeleteFunc(strings.SplitAfter(tt.rules, "\n"), func(r string) bool { return r == "" }), h.rules...)
				if tt.half != "" {
					h.halves = map[string]string{strings.TrimSpace(h.rules[0]): tt.half}
				}
			}
			h := newHost(t)
			h.write(ufw, "")
			limit(h)
			check("first setup", h, h.setup(answers()))
			h = newHost(t)
			h.mustSetup(answers())
			h.accounts = []string{"admin"}
			limit(h)
			check("later setup", h, h.setup(answers()))
		})
	}
}

// A rule without a port, for a VPN or a private network, is no decision about the ports of
// a panel that is not there yet. Afterwards it can be the way in that the owner has left.
func TestRulesWithoutAPortLimitOnlyALaterSetup(t *testing.T) {
	ports := []string{"443/tcp", "443/udp", "80/tcp"}
	for _, rule := range []string{"ufw allow in on tailscale0\n", "ufw allow from 10.0.0.0/8\n", "ufw allow from 10.0.0.0/8 to any proto tcp\n"} {
		for _, on := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, on %v", strings.TrimSpace(rule), on), func(t *testing.T) {
				t.Parallel()
				opened := func(h *host) (found []string) {
					for _, port := range ports {
						if slices.ContainsFunc(h.rules, func(r string) bool { return strings.HasPrefix(r, "ufw allow "+port) }) {
							found = append(found, port)
						}
					}
					return found
				}
				h := newHost(t)
				h.write(ufw, "")
				h.rules, h.filtering = []string{"ufw allow 22/tcp\n", rule}, on
				if err := h.setup(answers()); err != nil || !slices.Equal(opened(h), ports) || !strings.Contains(h.out.String(), "\nThe server is ready.\n") {
					t.Errorf("first setup: %v, rules %q\n%s", err, h.rules, h.out)
				}
				h.accounts = []string{"admin"}
				h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, "allow 80/tcp") })
				if err := h.setup(answers()); err != nil || !slices.Equal(opened(h), ports[:2]) || !strings.Contains(h.out.String(), "because of your firewall rules: "+strconv.Quote(strings.TrimSpace(rule))) {
					t.Errorf("later setup: %v, rules %q\n%s", err, h.rules, h.out)
				}
			})
		}
	}
}

// The first rule about a port counts, whatever way it names it. One behind it has no effect.
func TestARuleThatClosesAPortFirstIsNoticed(t *testing.T) {
	for _, tt := range []struct{ rule, port string }{
		{"ufw deny 'Nginx Full'", "80/tcp"},
		{"ufw reject 'Nginx Full'", "443/tcp"},
		{"ufw deny log 'Nginx Full'", "443/tcp"},
		{"ufw deny to any", "443/tcp"},
		{"ufw deny OpenSSH", "22/tcp"},
		{"ufw deny to any", "22/tcp"},
	} {
		t.Run(tt.rule+" "+tt.port, func(t *testing.T) {
			t.Parallel()
			want := fmt.Sprintf("the firewall rule %q closes port %s for IPv4, which this server needs; to remove it, run: ufw delete %s", tt.rule, tt.port, strings.TrimPrefix(tt.rule, "ufw "))
			h := newHost(t)
			h.write(ufw, "")
			h.rules = []string{tt.rule + "\n"}
			before := h.snapshot()
			if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), want) || !maps.Equal(before, h.snapshot()) {
				t.Errorf("first setup: %v", err)
			}
			// The rule of the setup is behind it, or not there at all.
			for _, behind := range []bool{true, false} {
				h = newHost(t)
				h.mustSetup(answers())
				h.accounts = []string{"admin"}
				if !behind {
					h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " "+tt.port) })
				}
				if tt.rule == "ufw deny OpenSSH" && behind {
					continue // for SSH the port of an application is not certain, see doubts
				}
				h.rules = append([]string{tt.rule + "\n"}, h.rules...)
				before := slices.Clone(h.rules)
				if err := h.setup(answers()); err != nil || !strings.Contains(h.out.String(), want) || !slices.Equal(before, h.rules) {
					t.Errorf("later setup, behind %v: %v, rules %q\n%s", behind, err, h.rules, h.out)
				}
			}
		})
	}
	// An allow rule that comes first counts.
	h := newHost(t)
	h.write(ufw, "")
	h.rules = []string{"ufw allow 22/tcp\n", "ufw allow 80\n", "ufw allow 443\n", "ufw deny 'Nginx Full'\n", "ufw deny to any\n"}
	before := slices.Clone(h.rules)
	if err := h.setup(answers()); err != nil || !slices.Equal(before, h.rules) || !strings.Contains(h.out.String(), "\nThe server is ready.\n") {
		t.Errorf("%v, rules %q\n%s", err, h.rules, h.out)
	}
}
