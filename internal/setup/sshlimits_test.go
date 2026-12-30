package setup

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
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

const office, home = "192.0.2.9", "198.51.100.9"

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

// Of the ports of the websites, one half can be gone as well.
func TestMissingHalvesAreOpened(t *testing.T) {
	h := newHost(t)
	h.write(ufw, "")
	h.halves = map[string]string{}
	for port, half := range map[string]string{"22/tcp": "6", "80/tcp": "6", "443/tcp": "4", "443/udp": "6"} {
		h.rules = append(h.rules, "ufw allow "+port+"\n")
		h.halves["ufw allow "+port] = half
	}
	h.record = new(record)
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
