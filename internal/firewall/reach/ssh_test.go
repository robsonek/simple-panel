package reach

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

const setupMade = " comment 'simple-panel: SSH'"

// sshState is a firewall with these rules, as the agent tells it. SSH has these ports.
func sshState(t *testing.T, ports string, rules ...string) api.FirewallStatus {
	t.Helper()
	all := state(t, "deny", rules...)
	is := all
	is.Rules = nil
	for i, e := range all.Rules {
		if e.Own = strings.Contains(rules[i], "'simple-panel rule"); strings.HasSuffix(rules[i], setupMade) {
			e.Setup = true
			is.SSH = append(is.SSH, e)
			continue
		}
		var only []api.FirewallRule
		for port := range strings.FieldsSeq(ports) {
			only = append(only, rule(t, port, ""))
		}
		if is.Rules = append(is.Rules, e); OnlySSH(e, only) {
			is.SSH = append(is.SSH, e)
		}
	}
	for port := range strings.FieldsSeq(ports) {
		is.Fixed = append(is.Fixed, api.FixedPort{Port: port, Proto: "tcp", Purpose: api.SSHPurpose})
	}
	is.Fixed = append(is.Fixed, api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites and the panel", Open: true})
	return is
}

func networks(list string) (found []netip.Prefix) {
	for text := range strings.FieldsSeq(list) {
		found = append(found, netip.MustParsePrefix(text))
	}
	return found
}

func TestPlanForSSH(t *testing.T) {
	const (
		made  = "allow 22/tcp" + setupMade
		home  = "192.0.2.7/32"
		both  = home + " 2001:db8::/64"
		given = "allow from 192.0.2.7 to any port 22 proto tcp"
	)
	for name, tt := range map[string]struct {
		ports string
		rules []string
		from  string
		want  string // what is added, "-" and what goes, and the rest that is not empty
	}{
		"from everybody to some":      {"22", []string{made}, both, "allow 192.0.2.7/32:22, allow 2001:db8::/64:22 - allow 22/tcp"},
		"as it is":                    {"22", []string{made}, "", " - "},
		"as it is, for one":           {"22", []string{given + setupMade}, home, " - "},
		"another one":                 {"22", []string{given + setupMade}, both, "allow 2001:db8::/64:22 -  opens"},
		"one less":                    {"22", []string{given + setupMade, "allow from 2001:db8::/64 to any port 22 proto tcp" + setupMade}, home, " - allow from 2001:db8::/64 to any port 22 proto tcp"},
		"wider":                       {"22", []string{given + setupMade}, "192.0.2.0/24", "allow 192.0.2.0/24:22 - " + given + " opens"},
		"narrower":                    {"22", []string{"allow from 192.0.2.0/24 to any port 22 proto tcp" + setupMade}, home, "allow 192.0.2.7/32:22 - allow from 192.0.2.0/24 to any port 22 proto tcp"},
		"everybody again":             {"22", []string{given + setupMade}, "", "allow all:22 - " + given + " opens"},
		"no rule at all":              {"22", nil, home, "allow 192.0.2.7/32:22 -  opens"},
		"all ports":                   {"22 2222", []string{made, "allow 2222/tcp" + setupMade}, home, "allow 192.0.2.7/32:22, allow 192.0.2.7/32:2222 - allow 22/tcp, allow 2222/tcp"},
		"one port is closed":          {"22 2222", []string{made}, home, "allow 192.0.2.7/32:22, allow 192.0.2.7/32:2222 - allow 22/tcp opens"},
		"rules of others":             {"22", []string{"allow OpenSSH", "allow 22", "allow from 192.0.2.0/24 to any port 22 proto tcp comment 'mine'"}, home, "allow 192.0.2.7/32:22 - allow OpenSSH, allow 22, allow from 192.0.2.0/24 to any port 22 proto tcp others OpenSSH, 22, from 192.0.2.0/24 to any port 22 proto tcp"},
		"one of others that is right": {"22", []string{made, given + " comment 'mine'"}, home, " - allow 22/tcp"},
		"others opened it to all":     {"22", []string{"allow OpenSSH"}, "", " - "},
		"of the panel":                {"2222", []string{"allow 2222/tcp comment 'simple-panel rule: x'"}, home, "allow 192.0.2.7/32:2222 - allow 2222/tcp"},
		"a rule for both ports":       {"22 2222", []string{"allow 22,2222/tcp"}, home, "allow 192.0.2.7/32:22, allow 192.0.2.7/32:2222 - allow 22,2222/tcp others 22,2222/tcp"},
		"a limit stays":               {"22", []string{"limit 22/tcp"}, home, "limit 192.0.2.7/32:22 - limit 22/tcp others 22/tcp"},
		"not all are limited":         {"22", []string{"limit 22/tcp" + setupMade, given + setupMade}, "198.51.100.0/24", "allow 198.51.100.0/24:22 - limit 22/tcp, " + given + " opens"},
		"wide":                        {"22", []string{made, "allow 20:25/tcp"}, home, "allow 192.0.2.7/32:22 - allow 22/tcp wide 20:25/tcp"},
		"everything":                  {"22", []string{made, "allow to any"}, home, "allow 192.0.2.7/32:22 - allow 22/tcp wide to any"},
		"wide, but not for all":       {"22", []string{made, "allow from 10.0.0.0/8", "allow in on wg0"}, home, "allow 192.0.2.7/32:22 - allow 22/tcp"},
		"wide, and closed before":     {"22", []string{made, "deny from 0.0.0.0/1", "deny from 128.0.0.0/1", "deny from ::/1", "deny from 8000::/1", "allow 20:25/tcp"}, "", " - "},
		"what a wide one lets in":     {"22", []string{given + setupMade, "allow from 10.0.0.0/8"}, "10.0.0.0/8", "allow 10.0.0.0/8:22 - " + given + " opens"},
		"closed":                      {"22", []string{"deny 22", made}, home, "allow 192.0.2.7/32:22 - allow 22/tcp closing 22"},
		"closed for this one":         {"22", []string{"deny from 192.0.2.0/24", made}, home, "allow 192.0.2.7/32:22 - allow 22/tcp closing from 192.0.2.0/24"},
		"perhaps open before that":    {"22", []string{"allow in on wg0", "deny from 192.0.2.7 to any port 22 proto tcp", made}, home, "allow 192.0.2.7/32:22 - allow 22/tcp closing from 192.0.2.7 to any port 22 proto tcp"},
		"perhaps closed after that":   {"22", []string{made, "deny in on eth0 to any port 22"}, home, "allow 192.0.2.7/32:22 - allow 22/tcp closing in on eth0 to any port 22"},
		"perhaps closed, to all":      {"22", []string{given + setupMade, "reject to 203.0.113.5 port 22 proto tcp"}, "", "allow all:22 - " + given + " closing to 203.0.113.5 port 22 proto tcp"},
		"perhaps closed before that":  {"22", []string{"deny in on eth0", made}, home, "allow 192.0.2.7/32:22 - allow 22/tcp"},
		"closed for a part":           {"22", []string{"deny from 192.0.2.0/25", made}, "192.0.2.0/24", "allow 192.0.2.0/24:22 - allow 22/tcp closing from 192.0.2.0/25"},
		"a part, and none got in":     {"22", []string{"deny from 192.0.2.0/25"}, "192.0.2.0/24", "allow 192.0.2.0/24:22 -  closing from 192.0.2.0/25"},
		"a part, and it is there":     {"22", []string{"reject from 192.0.2.8/29", "allow from 192.0.2.0/24 to any port 22 proto tcp" + setupMade}, "192.0.2.0/24", " -  closing from 192.0.2.8/29"},
		"a part of another port":      {"22", []string{"deny from 192.0.2.0/25 to any port 3000", made}, "192.0.2.0/24", "allow 192.0.2.0/24:22 - allow 22/tcp"},
		"closed to one kind":          {"22", []string{"deny from ::/1", "deny from 8000::/1", given + setupMade}, "", "allow all:22 - " + given + " closing from ::/1"},
		"closed for others":           {"22", []string{"deny from 203.0.113.0/24", made}, home, "allow 192.0.2.7/32:22 - allow 22/tcp"},
		"nothing about UDP":           {"22", []string{made, "allow 22/udp"}, home, "allow 192.0.2.7/32:22 - allow 22/tcp"},
	} {
		is := sshState(t, tt.ports, tt.rules...)
		plan := PlanSSH(is, networks(tt.from))
		var adds, goes []string
		for _, r := range plan.Adds {
			who := "all"
			if r.From != nil {
				who = r.From.String()
			}
			adds = append(adds, fmt.Sprintf("%s %s:%s%s", r.Action, who, r.Port, r.Kind))
		}
		for _, i := range plan.Goes {
			goes = append(goes, strings.TrimPrefix(plan.Before.Rules[i].Text, "ufw "))
		}
		got := strings.Join(adds, ", ") + " - " + strings.Join(goes, ", ")
		short := func(text string) string {
			_, text, _ = strings.Cut(strings.TrimPrefix(text, "ufw "), " ")
			return text
		}
		if len(plan.Others) > 0 {
			var others []string
			for _, text := range plan.Others {
				others = append(others, short(text))
			}
			got += " others " + strings.Join(others, ", ")
		}
		if plan.Wide != "" {
			got += " wide " + short(plan.Wide)
		}
		if plan.Closing != "" {
			got += " closing " + short(plan.Closing)
		}
		if plan.Opens {
			got += " opens"
		}
		if got != tt.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tt.want)
		}
		if plan.Closing != "" || plan.Wide != "" {
			continue
		}
		// Whoever is in the list gets in afterwards, and the same again changes nothing.
		for _, port := range SSHPorts(is) {
			for _, network := range networks(tt.from) {
				for _, span := range Compare(plan.Before, plan.After, port) {
					if network.Contains(span.First) && !span.GetsIn() && len(span.Against) == 0 { // what may keep him out now does so afterwards
						t.Errorf("%s: %s does not get in at port %s", name, span.First, port.Port)
					}
				}
			}
		}
		again := plan.After
		again.SSH, again.Fixed = nil, is.Fixed
		if again := PlanSSH(again, networks(tt.from)); len(again.Adds)+len(again.Goes) > 0 || again.Opens {
			t.Errorf("%s, again: %+v", name, again)
		}
	}
}

// ufw has a rule for everybody twice, and somebody can have deleted one half.
func TestPlanForSSHWithHalves(t *testing.T) {
	is := sshState(t, "22", "allow 22/tcp"+setupMade)
	is.SSH[0].IPv6, is.SSH[0].Only = 0, "IPv4"
	if plan := PlanSSH(is, nil); len(plan.Adds) != 1 || plan.Adds[0].Kind != "IPv6" || len(plan.Goes) > 0 || !plan.Opens {
		t.Errorf("%+v", plan)
	}
	if plan := PlanSSH(is, networks("192.0.2.7/32")); len(plan.Adds) != 1 || len(plan.Goes) != 1 || plan.Opens {
		t.Errorf("%+v", plan)
	}
	is.IPv6 = false
	if plan := PlanSSH(is, nil); len(plan.Adds) > 0 || plan.Opens {
		t.Errorf("without IPv6: %+v", plan)
	}
	if plan := PlanSSH(is, networks("2001:db8::/64")); len(plan.Adds) > 0 {
		t.Errorf("an address that the firewall has no rules for: %+v", plan)
	}
}

func TestPlanForSSHLeavesTheStateAlone(t *testing.T) {
	is := sshState(t, "22", "allow 22/tcp"+setupMade, "allow 3000/tcp")
	rules, made := slices.Clone(is.Rules), slices.Clone(is.SSH)
	PlanSSH(is, networks("192.0.2.7/32"))
	if !slices.Equal(is.Rules, rules) || !slices.Equal(is.SSH, made) || len(is.Fixed) != 2 {
		t.Errorf("%+v", is)
	}
	if with := WithSSH(is); len(with.Rules) != 2 || len(with.Fixed) != 1 {
		t.Errorf("%+v", with)
	}
}

// SSH has left a port and the setup has not run since. Its rules must not bring an address back that somebody has taken off the list.
func TestPlanForSSHClosesPortsThatSSHHasLeft(t *testing.T) {
	is := sshState(t, "22", "allow from 198.51.100.9 to any port 2222 proto tcp", "allow 22/tcp"+setupMade)
	is.Rules[0].Setup, is.Rules[0].Left = true, true
	plan := PlanSSH(is, networks("192.0.2.7/32"))
	if len(plan.Goes) != 2 || len(plan.Others) > 0 || plan.Opens || len(plan.After.Rules) != 1 {
		t.Errorf("%+v", plan)
	}
	// SSH has a limit there, and no rule yet at its new port.
	is = sshState(t, "22", "limit from 198.51.100.9 to any port 2222 proto tcp")
	is.Rules[0].Setup, is.Rules[0].Left = true, true
	if plan := PlanSSH(is, networks("192.0.2.7/32")); len(plan.Goes) != 1 || len(plan.Adds) != 1 || plan.Adds[0].Action != "limit" || !plan.Opens {
		t.Errorf("%+v", plan)
	}
}

func TestSSHList(t *testing.T) {
	ports := []api.FirewallRule{rule(t, "22", ""), rule(t, "2222", "")}
	for rules, want := range map[string]string{
		"":             "",
		"allow 22/tcp": "",
		"allow from 192.0.2.7 to any port 22 proto tcp" + setupMade + "\nallow from 192.0.2.0/24 to any port 22":             "192.0.2.7/32 192.0.2.0/24",
		"allow from 192.0.2.7 to any port 22 proto tcp\nlimit from 192.0.2.7 to any port 2222 proto tcp":                     "192.0.2.7/32",
		"allow from 192.0.2.7 to any port 22 proto tcp\nallow 2222/tcp":                                                      "",
		"allow from 192.0.2.7 to any port 22 proto tcp\ndeny from 192.0.2.8 to any port 22\nallow from 10.0.0.0/8\nallow 80": "192.0.2.7/32",
	} {
		var got []string
		for _, e := range SSHList(state(t, "deny", strings.Split(rules, "\n")...).Rules, ports) {
			got = append(got, e.Match.From.String())
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: %q, want %q", rules, got, want)
		}
	}
}
