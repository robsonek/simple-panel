package firewall_test

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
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
	rules := firewalltest.Parse(t, added, nil).All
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
		if r.Text != w.text || r.Action != w.action || r.Log != w.log || r.Comment != w.comment || (r.Unclear != nil) != w.unclear || r.Unclear != nil && r.Match != nil {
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

func TestPort(t *testing.T) {
	const deny = "ufw deny 3000/tcp"
	for added, want := range map[string]struct {
		open    bool
		by      string
		certain bool
	}{
		"":                         {},
		"ufw allow 3000/tcp":       {open: true},
		"ufw limit log 3000":       {open: true},
		"ufw allow 2000:4000/tcp":  {open: true},
		"ufw allow to any":         {open: true},
		"ufw allow 3000/udp":       {},
		"ufw allow from 192.0.2.9": {},
		"ufw allow in on eth0":     {},
		"ufw allow in on eth0 to any port 3000 proto tcp":       {},
		"ufw allow to 192.0.2.99 port 3000 proto tcp":           {},
		"ufw allow from any port 53 to any port 3000 proto tcp": {},
		"ufw allow OpenSSH":                       {},
		"ufw deny 3000":                           {by: "ufw deny 3000", certain: true},
		"ufw reject log 3000/tcp":                 {by: "ufw reject log 3000/tcp", certain: true},
		"ufw deny 3000\nufw allow 3000/tcp":       {open: true, by: "ufw deny 3000", certain: true},
		"ufw allow 3000/tcp\nufw deny 3000":       {open: true}, // the first one counts
		"ufw allow 3000\n" + deny:                 {open: true},
		"ufw deny 3000/udp":                       {},
		"ufw deny from 192.0.2.9":                 {}, // everybody else gets in
		"ufw deny in on eth0 from 192.0.2.9":      {},
		"ufw deny out 3000/tcp":                   {},
		"ufw deny in on eth0":                     {by: "ufw deny in on eth0"},
		"ufw allow 3000/tcp\nufw deny in on eth0": {open: true},
		"ufw deny in on eth0\nufw allow 3000/tcp": {open: true, by: "ufw deny in on eth0"},
		"ufw deny in on eth0\n" + deny:            {by: deny, certain: true},
		// About another port or protocol for certain, whatever the rest means.
		"ufw deny in on eth0 to any port 9999":               {},
		"ufw deny in on eth0 to any port 3000 proto udp":     {},
		"ufw deny in on eth0 log to any port 2999:3001":      {by: "ufw deny in on eth0 log to any port 2999:3001"},
		"ufw deny from any port 9999 to 192.0.2.1 proto tcp": {by: "ufw deny from any port 9999 to 192.0.2.1 proto tcp"},
		"ufw deny to 192.0.2.99 port 443 proto tcp":          {},
		// Somebody may still get in.
		"ufw allow in on eth0 to any port 3000\n" + deny: {by: deny},
		// A rule for an address of IPv6 says nothing about the others.
		"ufw allow from 2001:db8::/32\nufw allow 3000/tcp":               {open: true},
		"ufw allow to 2001:db8::1 port 22 proto tcp\n" + deny:            {by: deny, certain: true},
		"ufw allow 3000/tcp\nufw deny from 2001:db8::/32\nufw deny 3000": {open: true},
		deny + "\nufw deny from 2001:db8::/32\nufw allow 3000":           {open: true, by: deny, certain: true},
	} {
		state := firewalltest.Parse(t, added, nil).Port("3000", "tcp")
		text := ""
		if state.By != nil {
			text = state.By.Text
		}
		if state.Open != want.open || text != want.by || state.Certain != want.certain {
			t.Errorf("%q: %+v, want %+v", added, state, want)
		}
	}
}

// Rules for some have the same doubts.
func TestClosedByForASource(t *testing.T) {
	for _, tt := range []struct {
		added, from string
		by          string
		certain     bool
	}{
		{"ufw deny from 192.0.2.0/24", "192.0.2.7/32", "ufw deny from 192.0.2.0/24", true},
		{"ufw deny in on eth0 from 192.0.2.0/24", "192.0.2.7/32", "ufw deny in on eth0 from 192.0.2.0/24", false},
		{"ufw deny in on eth0 from 192.0.2.0/24", "192.0.3.7/32", "", false},
		{"ufw deny 3000", "2001:db8::7/128", "ufw deny 3000", true},
		{"ufw deny from 2001:db8::/32", "2001:db8::7/128", "ufw deny from 2001:db8::/32", true},
		{"ufw deny from 2001:db8::/32", "192.0.2.7/32", "", false},
	} {
		rules := firewalltest.Parse(t, tt.added, nil)
		i, certain := api.ClosedBy(rules.Entries(), rule(t, "3000", "tcp", tt.from))
		by := ""
		if i >= 0 {
			by = rules.All[i].Text
		}
		if by != tt.by || certain != tt.certain {
			t.Errorf("%q for %s: %q %v", tt.added, tt.from, by, certain)
		}
	}
}

func TestRemove(t *testing.T) {
	for added, want := range map[string]string{
		"ufw deny log 22/tcp comment 'mine'": "ufw delete deny log 22/tcp",
		"ufw deny in on eth0":                "ufw delete deny in on eth0",
	} {
		if got := firewalltest.Parse(t, added, nil).All[0].Remove(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// Somebody has deleted one half of a rule by its number, or has a rule for one kind of
// address in front of another.
func TestPortWithHalvesOfRules(t *testing.T) {
	const allow, deny, any = "ufw allow 3000/tcp", "ufw deny 3000/tcp", "ufw deny 3000"
	for name, tt := range map[string]struct {
		added   string
		halves  map[string]string
		open    bool
		by      string
		certain bool
		kind    string
		missing string
		like    string
	}{
		"both":                      {added: allow, open: true},
		"only IPv4":                 {added: allow, halves: map[string]string{allow: "4"}, missing: "[IPv6]", like: allow},
		"only IPv6":                 {added: allow, halves: map[string]string{allow: "6"}, missing: "[IPv4]", like: allow},
		"another for the other":     {added: allow + "\nufw limit 2999:3001/tcp", halves: map[string]string{allow: "4", "ufw limit 2999:3001/tcp": "6"}, open: true},
		"closed for IPv6":           {added: allow + "\n" + deny, halves: map[string]string{allow: "4", deny: "6"}, by: deny, certain: true, kind: "IPv6", missing: "[IPv6]", like: allow},
		"closed for IPv4":           {added: allow + "\n" + deny, halves: map[string]string{allow: "6", deny: "4"}, by: deny, certain: true, kind: "IPv4", missing: "[IPv4]", like: allow},
		"half in front of a denial": {added: allow + "\n" + any, halves: map[string]string{allow: "6"}, by: any, certain: true, kind: "IPv4", missing: "[IPv4]", like: allow},
		"the denial comes first":    {added: any + "\n" + allow, halves: map[string]string{any: "6"}, open: true, by: any, certain: true, kind: "IPv6"},
		"maybe for one":             {added: "ufw deny in on eth0\n" + allow, halves: map[string]string{"ufw deny in on eth0": "6"}, open: true, by: "ufw deny in on eth0", kind: "IPv6"},
	} {
		state := firewalltest.Parse(t, tt.added, tt.halves).Port("3000", "tcp")
		by, like, missing := "", "", ""
		if state.By != nil {
			by = state.By.Text
		}
		if state.Like != nil {
			like = state.Like.Text
		}
		if len(state.Missing) > 0 {
			missing = fmt.Sprint(state.Missing)
		}
		if state.Open != tt.open || by != tt.by || state.Certain != tt.certain || state.Kind != tt.kind || missing != tt.missing || like != tt.like {
			t.Errorf("%s: %+v, by %q, like %q", name, state, by, like)
		}
	}
}

// Without rules for IPv6 only those for IPv4 matter.
func TestPortWithoutIPv6(t *testing.T) {
	u := firewalltest.Ufw{Rules: []string{"ufw allow 3000/tcp"}, NoIPv6: true}
	root := t.TempDir()
	u.Write(t, root)
	stored, err := firewall.ReadStored(root)
	if err != nil {
		t.Fatal(err)
	}
	rules := firewall.Parse(u.Rules[0]+"\n", stored)
	if state := rules.Port("3000", "tcp"); !state.Open || state.By != nil || rules.All[0].Only != "" || rules.IPv6 {
		t.Errorf("%+v, %+v", state, rules)
	}
}

// Two halves with the same text can have different owners.
func TestHalvesWithDifferentComments(t *testing.T) {
	const ours, theirs = "ufw allow 3000/tcp comment 'ours'", "ufw allow 3000/tcp comment 'theirs'"
	rules := firewalltest.Parse(t, ours+"\n"+theirs+"\n", map[string]string{ours: "4", theirs: "6"}).All
	if len(rules) != 2 || rules[0].Only != "IPv4" || rules[1].Only != "IPv6" || rules[0].Comment != "ours" {
		t.Errorf("%+v", rules)
	}
}
