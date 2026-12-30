package agent

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/randomtest"
)

// The panel says before a change of the firewall who gets in afterwards. This makes changes with all kinds of rules around them
// and looks at what the server has then: the same ones have to get in, and what the agent refuses has to be what was said.
func TestRandomChangesOfTheFirewallDoWhatThePanelSays(t *testing.T) {
	randomtest.Each(t, 150, 30, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 97))
		one := func(all ...string) string { return all[random.IntN(len(all))] }
		var mine []api.FirewallRule
		for _, port := range []string{"3000", "3001", "2222"} {
			for _, from := range []string{"", "192.0.2.7/32", "192.0.2.0/24", "2001:db8::/32"} {
				mine = append(mine, rule(t, port, "tcp", from, ""))
			}
		}
		some := func(chance int) (rules []api.FirewallRule) {
			for _, r := range mine {
				if random.IntN(100) < chance {
					rules = append(rules, r)
				}
			}
			return rules
		}

		s := newFirewall(t)
		s.noIPv6, s.active, s.incoming = random.IntN(5) == 0, random.IntN(8) > 0, one("deny", "deny", "reject", "allow")
		if random.IntN(3) == 0 { // SSH uses a port that the panel may have a rule for
			s.sshPorts = newFirewallPorts + "listenaddress 0.0.0.0:2222\nlistenaddress [::]:2222\n"
		}
		s.halves = map[string]string{}
		have := map[string]bool{}
		for range random.IntN(7) {
			r := mine[random.IntN(len(mine))]
			args := ufwArgs(one("allow", "allow", "allow", "limit", "deny", "reject"), one("", "", "log"), r, "", "")
			text := strings.Join(args[:len(args)-2], " ")
			if r.From != nil { // as ufw prints it
				text = args[0] + " from " + firewall.Address(*r.From) + " to any port " + r.Port.String() + " proto tcp"
			}
			text = one(text, text, text, one("allow", "deny", "limit")+" "+one("3000", "3000:3001/tcp", "in on wg0", "from 192.0.2.0/25", "from 192.0.2.0/25", "from 192.0.2.0/24 to any port 2222", "from 10.0.0.0/8 to any port 3000", "in on eth0 to any port 3001 proto tcp", "out 3000", "3000/udp"))
			about := strings.Join(strings.Fields(text)[1:], " ")
			if have[strings.TrimPrefix(about, "log ")] {
				continue // ufw has one rule about the same connections
			}
			have[strings.TrimPrefix(about, "log ")] = true
			comment := one("", "", " comment 'simple-panel rule'", " comment 'simple-panel rule: x'", " comment 'simple-panel: SSH'")
			s.rules = append(s.rules, text+comment)
			if !s.noIPv6 && !strings.Contains(text, "from ") && !strings.Contains(text, "wg0") && random.IntN(4) == 0 {
				half, other := "4", "6"
				if random.IntN(2) == 0 {
					half, other = other, half
				}
				s.halves["ufw "+text+comment] = half
				if fields := strings.Fields(about); len(fields) == 1 && random.IntN(2) == 0 { // somebody has something else there
					text = one("allow", "deny", "limit", "reject") + one("", "", " log") + " " + about
					if note := one(" comment 'mine'", " comment 'simple-panel rule'", " comment 'simple-panel rule: x'", " comment 'simple-panel: SSH'"); !slices.Contains(s.rules, text+note) {
						s.rules = append(s.rules, text+note)
						s.halves["ufw "+text+note] = other
					}
				}
			}
		}
		// ufw has a rule for everybody twice, and somebody can have changed each half for itself.
		for _, port := range []string{"3000", "3001", "2222"} {
			about := port + "/tcp"
			if s.noIPv6 || have[about] || random.IntN(3) > 0 {
				continue
			}
			have[about] = true
			for _, half := range []string{"4", "6"} {
				line := one("allow", "allow", "limit", "deny", "reject") + one("", "", " log", " log-all") + " " + about + one("", " comment 'mine'", " comment 'simple-panel rule'", " comment 'simple-panel rule'", " comment 'simple-panel rule: x'", " comment 'simple-panel: SSH'")
				if random.IntN(6) == 0 || slices.Contains(s.rules, line) {
					continue // it is missing, or both are the same
				}
				s.rules = slices.Insert(s.rules, len(setupRules)+random.IntN(len(s.rules)-len(setupRules)+1), line)
				s.halves["ufw "+line] = half
			}
		}
		// It prints the rules for IPv6 only after all others.
		slices.SortStableFunc(s.rules, func(a, b string) int {
			last := func(r string) int {
				if text, _, _ := strings.Cut(r, " comment "); strings.Contains(r, "from 2001:") || s.halves["ufw "+r] == "6" || s.halves["ufw "+text] == "6" {
					return 1
				}
				return 0
			}
			return last(a) - last(b)
		})
		// With the rules of the setup, which the answer leaves out.
		whole := func() api.FirewallStatus {
			state := s.present()
			rules, err := s.ufwRules(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			state.Rules = rules.Entries()
			return state
		}
		wholeBefore := whole()
		before, wanted, remove := s.present(), some(20), some(40)
		remove = slices.DeleteFunc(remove, func(r api.FirewallRule) bool { return slices.ContainsFunc(wanted, r.Same) })
		rules, halves := slices.Clone(s.rules), maps.Clone(s.halves)

		was, err := s.ufwRules(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		markLeft(was, before.Fixed)
		said, change := reach.After(before, wanted, remove)
		_, err = s.applyFirewall(t.Context(), api.FirewallApply{Rules: wanted, Remove: append([]api.FirewallRule{}, remove...)}, func(string) {})
		if (err != nil) != (len(change.Refused) > 0) {
			t.Errorf("refused %v, and the agent says: %v", change.Refused, err)
		}
		for _, r := range change.Refused {
			// A rule that somebody has made close a port opens it again in the same change. The agent then finds that another one
			// would not be refused any more, and says that something is left to do.
			if err != nil && !strings.Contains(err.Error(), r.Port.String()+"/tcp") && !strings.Contains(err.Error(), "does not have the rules that it was given") {
				t.Errorf("the agent does not refuse %s: %v", firewall.Describe(r), err)
			}
		}
		after := s.present()
		// The rules of a port of the server itself are not in the answer. Whatever lets somebody in there stays.
		managed := func(r api.FirewallRule) bool { return s.sshPorts != newFirewallPorts && r.Port.String() == "2222" }
		for _, r := range mine {
			if !managed(r) {
				continue
			}
			expected := reach.Compare(before, said, r) // with the same ranges of addresses
			for _, span := range reach.Compare(wholeBefore, whole(), r) {
				was := func(is func(reach.Span) bool) bool {
					return slices.ContainsFunc(expected, func(other reach.Span) bool { return is(other) && other.First == span.First })
				}
				if span.Loses() && !was(reach.Span.Loses) { // the panel cannot say it, as it does not see the rule of the setup
					t.Errorf("port %s of the server itself is closed for %s: %03b, then %03b", r.Port, span.First, span.Before, span.After)
				}
				if span.Gains() && !was(reach.Span.Gains) {
					t.Errorf("port %s of the server itself opens for %s, and nothing says it: %03b, then %03b", r.Port, span.First, span.Before, span.After)
				}
			}
		}
		for _, e := range before.Rules {
			if e.Own && e.Rule != nil && e.Opens() && managed(*e.Rule) {
				there := slices.ContainsFunc(s.stored().Rules, func(line string) bool {
					text, _, _ := strings.Cut(line, " comment ")
					return strings.HasSuffix(text, strings.TrimPrefix(e.Text, "ufw "+e.Action)) || strings.HasSuffix(text, strings.TrimPrefix(e.Text, "ufw "+e.Action+" log"))
				})
				if there == slices.ContainsFunc(change.Removed, e.Is) {
					t.Errorf("%s, a rule for a port of the server itself, is there: %t, and removed: %v", e.Text, there, change.Removed)
				}
			}
		}
		mine = slices.DeleteFunc(mine, managed)
		for _, r := range mine {
			for _, span := range reach.Compare(said, after, r) {
				if span.Before != span.After {
					t.Errorf("port %s, from %s: %03b was said, and it is %03b", r.Port, span.First, span.Before, span.After)
				}
			}
		}
		for _, e := range before.Rules {
			if e.Own && e.Rule != nil && !e.Opens() && !slices.ContainsFunc(wanted, e.Is) &&
				!slices.ContainsFunc(s.stored().Rules, func(line string) bool { return strings.HasPrefix(line, e.Text+" comment ") }) {
				t.Errorf("somebody has made %q close a port, and it is gone", e.Text)
			}
		}
		// Whatever the panel changes, each half goes on logging as somebody has set it.
		now, err := s.ufwRules(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range wanted {
			for _, ipv6 := range r.Families() {
				ours := func(u firewall.Rule) bool { return u.Is(r) && u.In(ipv6) > 0 && (u.Own || u.Left) }
				i, j := slices.IndexFunc(was.All, ours), slices.IndexFunc(now.All, ours)
				if i >= 0 && j >= 0 && was.All[i].Log != now.All[j].Log {
					t.Errorf("%s, %s: it logged %q and logs %q", firewall.Describe(r), api.AddressKind(ipv6), was.All[i].Log, now.All[j].Log)
				}
			}
		}
		// What was added and removed is what makes the difference: a change without any does nothing.
		if changed := len(change.Added)+len(change.Removed) > 0; !changed {
			for _, r := range mine {
				for _, span := range reach.Compare(before, after, r) {
					if span.Before != span.After {
						t.Errorf("nothing was to change, but port %s from %s: %03b, then %03b", r.Port, span.First, span.Before, span.After)
					}
				}
			}
		}
		// The same once more, with nothing that somebody has confirmed to open: nobody gets in who did not before.
		again := newFirewall(t)
		again.noIPv6, again.active, again.incoming, again.sshPorts, again.rules, again.halves = s.noIPv6, true, "deny", s.sshPorts, rules, halves
		first := again.present()
		_, change = reach.After(first, wanted, remove)
		_, err = again.applyFirewall(t.Context(), api.FirewallApply{Rules: wanted, Remove: append([]api.FirewallRule{}, remove...), Kept: slices.Concat(wanted, remove)}, func(string) {})
		if err != nil && strings.Contains(err.Error(), "does not have the rules that it was given") {
			t.Error(err)
		}
		if len(change.Added) > 0 && err == nil {
			t.Errorf("%v is missing, and the agent does not say it", change.Added)
		}
		for _, e := range first.Rules {
			if (e.Own || e.Left) && slices.ContainsFunc(wanted, e.Is) && !slices.ContainsFunc(again.present().Rules, func(now api.FirewallEntry) bool {
				return now.Text == e.Text && now.Own == e.Own && now.Left == e.Left
			}) {
				t.Errorf("nobody has confirmed it, and %q is another rule now", e.Text)
			}
		}
		for _, r := range mine {
			for _, span := range reach.Compare(first, again.present(), r) {
				// Where an interface decides, a limit that is another one now looks like a way in.
				if span.Gains() && (span.Before == reach.Out || span.GetsIn()) || span.Before == reach.Limited && span.After == reach.In {
					t.Errorf("nobody has confirmed it, and port %s opens for %s: %03b, then %03b", r.Port, span.First, span.Before, span.After)
				}
			}
		}
		if t.Failed() {
			t.Logf("wanted %+v\nremove %+v\nbefore:\n%s\n%v\nafter:\n%s\n%v", wanted, remove, strings.Join(rules, "\n"), s.halves, strings.Join(s.rules, "\n"), s.halves)
		}
	})
}
