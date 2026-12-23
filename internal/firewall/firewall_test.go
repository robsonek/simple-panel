package firewall

import (
	"net/netip"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func rule(t *testing.T, port, proto, from string) api.FirewallRule {
	t.Helper()
	number, err := ident.ParsePort(port)
	if err != nil {
		t.Fatal(err)
	}
	r := api.FirewallRule{Port: number, Proto: proto}
	if from != "" {
		network := netip.MustParsePrefix(from)
		r.From = &network
	}
	return r
}

// The lines are what ufw 0.36.2 prints.
func TestParse(t *testing.T) {
	const added = `Added user rules (see 'ufw status' for running firewall):
ufw allow 22/tcp comment 'simple-panel: SSH'
ufw allow log 3000/tcp
ufw limit log-all 3004/tcp comment 'mine'
ufw deny log from 192.0.2.0/24 to any port 3001 proto tcp
ufw deny 3005
ufw deny from 192.0.2.9
ufw deny from 192.0.2.10 proto tcp
ufw deny 5000,5002:5004/tcp
ufw deny to any
ufw deny to any proto udp
ufw deny from 2001:db8::/32 to any port 3006
ufw deny in on eth0
ufw deny OpenSSH
ufw allow to 192.0.2.99 port 3009 proto tcp
ufw allow from any port 53 to any port 3010 proto udp
ufw deny out 3008/tcp
ufw route allow 3012/tcp
`
	rules := Parse(added)
	want := []struct {
		text, action, log, comment string
		unclear                    bool
		covers, not                []api.FirewallRule
	}{
		{"ufw allow 22/tcp", "allow", "", "simple-panel: SSH", false, []api.FirewallRule{rule(t, "22", "tcp", ""), rule(t, "22", "tcp", "192.0.2.1/32")}, []api.FirewallRule{rule(t, "22", "udp", ""), rule(t, "23", "tcp", "")}},
		{"ufw allow log 3000/tcp", "allow", "log", "", false, []api.FirewallRule{rule(t, "3000", "tcp", "")}, nil},
		{"ufw limit log-all 3004/tcp", "limit", "log-all", "mine", false, []api.FirewallRule{rule(t, "3004", "tcp", "")}, nil},
		{"ufw deny log from 192.0.2.0/24 to any port 3001 proto tcp", "deny", "log", "", false, []api.FirewallRule{rule(t, "3001", "tcp", "192.0.2.0/24"), rule(t, "3001", "tcp", "192.0.2.7/32")}, []api.FirewallRule{rule(t, "3001", "tcp", ""), rule(t, "3001", "tcp", "192.0.0.0/16"), rule(t, "3001", "tcp", "2001:db8::/32")}},
		{"ufw deny 3005", "deny", "", "", false, []api.FirewallRule{rule(t, "3005", "tcp", ""), rule(t, "3005", "udp", "192.0.2.0/24")}, []api.FirewallRule{rule(t, "3006", "tcp", "")}},
		{"ufw deny from 192.0.2.9", "deny", "", "", false, []api.FirewallRule{rule(t, "1", "udp", "192.0.2.9/32")}, []api.FirewallRule{rule(t, "1", "udp", ""), rule(t, "1", "udp", "192.0.2.8/31")}},
		{"ufw deny from 192.0.2.10 proto tcp", "deny", "", "", false, []api.FirewallRule{rule(t, "1", "tcp", "192.0.2.10/32")}, []api.FirewallRule{rule(t, "1", "udp", "192.0.2.10/32")}},
		{"ufw deny 5000,5002:5004/tcp", "deny", "", "", false, []api.FirewallRule{rule(t, "5000", "tcp", ""), rule(t, "5003", "tcp", ""), rule(t, "5004", "tcp", "")}, []api.FirewallRule{rule(t, "5001", "tcp", ""), rule(t, "5005", "tcp", "")}},
		{"ufw deny to any", "deny", "", "", false, []api.FirewallRule{rule(t, "1", "udp", ""), rule(t, "9", "tcp", "2001:db8::/32")}, nil},
		{"ufw deny to any proto udp", "deny", "", "", false, []api.FirewallRule{rule(t, "1", "udp", "")}, []api.FirewallRule{rule(t, "1", "tcp", "")}},
		{"ufw deny from 2001:db8::/32 to any port 3006", "deny", "", "", false, []api.FirewallRule{rule(t, "3006", "tcp", "2001:db8:1::/48")}, []api.FirewallRule{rule(t, "3006", "tcp", "")}},
		{"ufw deny in on eth0", "deny", "", "", true, nil, nil},
		{"ufw deny OpenSSH", "deny", "", "", true, nil, nil},
		{"ufw allow to 192.0.2.99 port 3009 proto tcp", "allow", "", "", true, nil, nil},
		{"ufw allow from any port 53 to any port 3010 proto udp", "allow", "", "", true, nil, nil},
		{"ufw deny out 3008/tcp", "deny", "", "", false, nil, []api.FirewallRule{rule(t, "3008", "tcp", "")}},
	}
	if len(rules) != len(want) {
		t.Fatalf("%d rules, want %d: %+v", len(rules), len(want), rules)
	}
	for i, w := range want {
		r := rules[i]
		if r.Text != w.text || r.Action != w.action || r.Log != w.log || r.Comment != w.comment || r.Unclear != w.unclear {
			t.Errorf("%+v, want %+v", r, w)
		}
		for _, c := range w.covers {
			if !r.Covers(c) {
				t.Errorf("%s does not cover %v", r.Text, c)
			}
		}
		for _, c := range w.not {
			if r.Covers(c) {
				t.Errorf("%s covers %v", r.Text, c)
			}
		}
	}
	for i, exact := range map[int]api.FirewallRule{0: rule(t, "22", "tcp", ""), 1: rule(t, "3000", "tcp", ""), 3: rule(t, "3001", "tcp", "192.0.2.0/24")} {
		if !rules[i].Is(exact) || rules[i].Rule == nil || !rules[i].Rule.Same(exact) {
			t.Errorf("%s is not taken for %v", rules[i].Text, exact)
		}
	}
	for _, i := range []int{4, 5, 7, 8} { // for ufw these are about other connections
		if rules[i].Rule != nil {
			t.Errorf("%s is taken for %v", rules[i].Text, rules[i].Rule)
		}
	}
}

func TestClosedBy(t *testing.T) {
	wanted := rule(t, "3000", "tcp", "")
	for added, want := range map[string][2]string{
		"":                                        {"", ""},
		"ufw deny 3000":                           {"ufw deny 3000", ""},
		"ufw reject log 3000/tcp":                 {"ufw reject log 3000/tcp", ""},
		"ufw deny 3000\nufw allow 3000/tcp":       {"ufw deny 3000", ""},
		"ufw allow 3000/tcp\nufw deny 3000":       {"", ""}, // the first one counts
		"ufw allow 3000\nufw deny 3000/tcp":       {"", ""},
		"ufw limit 3000/tcp\nufw deny 3000":       {"", ""},
		"ufw deny 3000/udp":                       {"", ""},
		"ufw deny from 192.0.2.9":                 {"", ""}, // everybody else gets in
		"ufw deny out 3000/tcp":                   {"", ""},
		"ufw allow in on eth0":                    {"", ""},
		"ufw deny in on eth0":                     {"", "ufw deny in on eth0"},
		"ufw allow 3000/tcp\nufw deny in on eth0": {"", ""},
		// About another port or protocol for certain, whatever the rest means.
		"ufw deny in on eth0 to any port 9999":                     {"", ""},
		"ufw deny in on eth0 to any port 3000 proto udp":           {"", ""},
		"ufw deny in on eth0 to any port 2999:3001":                {"", "ufw deny in on eth0 to any port 2999:3001"},
		"ufw deny from any port 9999 to 192.0.2.1 proto tcp":       {"", "ufw deny from any port 9999 to 192.0.2.1 proto tcp"},
		"ufw allow in on eth0 to any port 3000\nufw deny 3000/tcp": {"ufw deny 3000/tcp", ""}, // only at one interface
		"ufw deny in on eth0\nufw allow 3000/tcp":                  {"", "ufw deny in on eth0"},
		"ufw deny in on eth0\nufw deny 3000:3010/tcp":              {"ufw deny 3000:3010/tcp", ""},
	} {
		var entries []api.FirewallEntry
		for _, r := range Parse(added) {
			entries = append(entries, r.FirewallEntry)
		}
		if closed, unclear := api.ClosedBy(entries, wanted); closed != want[0] || unclear != want[1] {
			t.Errorf("%q: %q %q, want %q", added, closed, unclear, want)
		}
	}
}
