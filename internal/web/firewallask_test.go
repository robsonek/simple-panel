package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	saysLockout = "you lock yourself out."
	saysNoOther = " and nobody else."
	saysAllDone = "the server has all of them already."
)

func listed(rules ...*api.FirewallRule) (list store.FirewallRules) {
	for i, rule := range rules {
		list.Rules = append(list.Rules, store.FirewallRule{ID: int64(i + 1), FirewallRule: *rule})
	}
	return list
}

// ruled is a firewall that is on, with rules as ufw prints them. Those that begin with a + are of the panel.
func ruled(t *testing.T, texts ...string) api.FirewallStatus {
	t.Helper()
	state := api.FirewallStatus{Installed: true, Active: true, Incoming: "deny", IPv6: true}
	for _, text := range texts {
		text, own := strings.CutPrefix(text, "+")
		state.Rules = append(state.Rules, serverRule(t, "ufw "+text, own))
	}
	inOrder(state.Rules...)
	return state
}

// withSSH has SSH listen at port 3000, which the setup has opened to everybody. Its rule is not in the answer of the agent.
func withSSH(state api.FirewallStatus) api.FirewallStatus {
	state.Fixed = []api.FixedPort{{Port: "3000", Proto: "tcp", Purpose: "SSH", Open: true}}
	return state
}

// The question before a port is closed is wrong at the worst moment if it says that a port stays open which closes for whoever
// reads it.
func TestTheQuestionBeforeAPortIsClosedSaysWhoIsShutOut(t *testing.T) {
	everybody, one, other, vpn := portRule("3000", "tcp", ""), portRule("3000", "tcp", "192.0.2.7/32"), portRule("3000", "tcp", "192.0.2.8/32"), portRule("51820", "udp", "")
	const mine, ofOne, ofOther = "+allow 3000/tcp", "+allow from 192.0.2.7 to any port 3000 proto tcp", "+allow from 192.0.2.8 to any port 3000 proto tcp"
	const closes = "This closes port 3000/tcp to everybody"
	for name, tt := range map[string]struct {
		state api.FirewallStatus
		list  store.FirewallRules // without the rule
		rule  *api.FirewallRule
		says  []string
		loses bool
	}{
		"another for one address": {ruled(t, mine, "allow from 192.0.2.8 to any port 3000 proto tcp"), listed(), everybody,
			[]string{closes + ", except whom these other rules let in: ufw allow from 192.0.2.8 to any port 3000 proto tcp."}, true},
		"another of the list":      {ruled(t, mine, ofOther), listed(other), everybody, []string{closes + ", except whom these other rules let in: 3000/tcp to 192.0.2.8."}, true},
		"a network that is let in": {ruled(t, mine, "allow from 10.0.0.0/8"), listed(), everybody, []string{closes + ", except whom these other rules let in: ufw allow from 10.0.0.0/8."}, true},
		"the VPN itself": {ruled(t, "+allow 51820/udp", "allow in on wg0"), listed(), vpn,
			[]string{"This closes port 51820/udp to everybody. It is not certain whether another rule still lets somebody in: ufw allow in on wg0."}, true},
		"an interface and a range":     {ruled(t, mine, "allow in on wg0", "allow 2990:3010/tcp"), listed(), everybody, []string{"The port stays open to those whom this rule is for, because of another rule: ufw allow 2990:3010/tcp."}, false},
		"one half":                     {ruled(t, mine, "allow 2990:3010/tcp"), listed(), everybody, []string{closes + ", except whom these other rules let in: ufw allow 2990:3010/tcp (only for IPv4)."}, true},
		"the other address stays":      {ruled(t, ofOne, ofOther), listed(other), one, []string{"This closes port 3000/tcp to 192.0.2.7. "}, true},
		"the job opens it again":       {ruled(t, ofOne), listed(everybody), one, []string{"The port stays open to those whom this rule is for, because of another rule: 3000/tcp to everybody.", "gets them as well: 3000/tcp to everybody."}, false},
		"the job brings back the rest": {ruled(t, mine), listed(other), everybody, []string{closes + ", except whom these other rules let in: 3000/tcp to 192.0.2.8.", "gets them as well: 3000/tcp to 192.0.2.8."}, true},
		"half a rule of the list":      {ruled(t, "+allow 3000/tcp", ofOne), listed(everybody), one, []string{"The port stays open to those whom this rule is for, because of another rule: 3000/tcp to everybody."}, false},
		"used by SSH now":              {withSSH(ruled(t, ofOne)), listed(), one, []string{"This deletes the rule of the panel that opens port 3000/tcp to 192.0.2.7. The port stays as it is, because this server itself uses it (SSH)."}, false},
		"before a limit": {ruled(t, ofOne, "limit 2990:3010/tcp"), listed(), one,
			[]string{"The port stays open to those whom this rule is for, because of another rule: ufw limit 2990:3010/tcp.", "Some get in less often afterwards, because another rule limits how often one can connect: ufw limit 2990:3010/tcp."}, false},
		"changed to deny":                {ruled(t, "+deny 3000/tcp"), listed(), everybody, []string{"Somebody has changed that rule on the server, so that it lets nobody in. It stays there"}, false},
		"changed to deny, before others": {ruled(t, "+deny 3000/tcp", "allow 2990:3010/tcp"), listed(), everybody, []string{"so this changes nothing about who gets in."}, false},
		"closed already":                 {ruled(t, "deny 3000", mine), listed(), everybody, []string{"Another rule already keeps the port closed to those whom this one is for: ufw deny 3000."}, false},
		"perhaps closed":                 {ruled(t, "deny in on eth0", mine), listed(), everybody, []string{closes + "."}, true},
		"a limited one":                  {ruled(t, "+limit 3000/tcp"), listed(), everybody, []string{closes + "."}, true},
		"a limit goes along":             {ruled(t, mine, "+limit from 192.0.2.8 to any port 3000 proto tcp"), listed(other), everybody, []string{"This takes that limit away: 3000/tcp to 192.0.2.8."}, true},
		"another is always refused": {func() api.FirewallStatus { s := ruled(t, mine, "deny 3001/tcp"); s.IPv6 = false; return s }(), listed(portRule("3001", "tcp", ""), portRule("3002", "tcp", "2001:db8::7/128")), everybody,
			[]string{"The server refuses these rules of your list, so the job ends with an error, after everything else: 3001/tcp to everybody and 3002/tcp to 2001:db8::7."}, true},
		"policy not known": {func() api.FirewallStatus { s := ruled(t, mine); s.Incoming = ""; return s }(), listed(), everybody, []string{closes + ".", "It is not certain what the firewall does with connections that no rule is about"}, true},
	} {
		if name == "one half" {
			tt.state.Rules[1] = half(tt.state.Rules[1], "IPv4")
		}
		got := inQuestion(closingQuestion(tt.state, nil, tt.list, *tt.rule))
		for _, want := range tt.says {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q lacks %q", name, got, want)
			}
		}
		if strings.Contains(got, saysLockout) != tt.loses || strings.Contains(got, "This closes") != tt.loses {
			t.Errorf("%s: %q", name, got)
		}
	}
	// It is not certain where the rule of the setup stands, so one that keeps the address out may count once that of the panel is gone.
	got := inQuestion(closingQuestion(withSSH(ruled(t, ofOne, "deny from 192.0.2.0/24")), nil, listed(), *one))
	if !strings.Contains(got, "that opens port 3000/tcp to 192.0.2.7. This server itself uses the port (SSH), but without this rule, another one may keep somebody out: ufw deny from 192.0.2.0/24.") || !strings.Contains(got, saysLockout) {
		t.Errorf("a port of SSH with a rule against the address: %s", got)
	}
	// Such a port that goes along is no way in that is lost.
	along := listed()
	along.Closing = []api.FirewallRule{*one}
	if got := inQuestion(applyQuestion(withSSH(ruled(t, ofOne)), nil, along)); strings.Contains(got, saysLockout) || !strings.Contains(got, "this does it as well: 3000/tcp to 192.0.2.7.") {
		t.Errorf("a port of SSH along: %s", got)
	}
	// While the change that brings a rule waits, nobody can say that it is not there.
	waiting := listed()
	waiting.Apply = &store.Job{Status: store.JobQueued, NewJob: store.NewJob{Payload: []byte(`{"Rules":[],"Remove":[{"Port":"3001","Proto":"tcp","From":"192.0.2.8/32","Note":""}]}`)}}
	if got := inQuestion(closingQuestion(ruled(t, "+allow from 192.0.2.8 to any port 3001 proto tcp"), nil, waiting, *everybody)); !strings.Contains(got, "The change that brings this rule to the server still waits.") || !strings.Contains(got, "does it as well: 3001/tcp to 192.0.2.8.") || !strings.Contains(got, saysLockout) {
		t.Errorf("a change waits: %s", got)
	}
}

func TestTheQuestionsBeforeRulesAreAddedOrApplied(t *testing.T) {
	everybody, one := portRule("3000", "tcp", ""), portRule("3000", "tcp", "192.0.2.7/32")
	on, off, none, open, odd := ruled(t), ruled(t), api.FirewallStatus{}, ruled(t), ruled(t)
	off.Active, open.Incoming, odd.Incoming = false, "allow", ""
	withoutIPv6 := ruled(t)
	withoutIPv6.IPv6 = false
	closing := listed()
	closing.Closing = []api.FirewallRule{*portRule("3005", "tcp", "")}
	silent := errors.New("no")
	open1 := func(state api.FirewallStatus, problem error, list store.FirewallRules) string {
		return inQuestion(openingQuestion(state, problem, list, *one))
	}
	for name, tt := range map[string]struct {
		got  string
		says []string
		not  []string
	}{
		"open, on":                {open1(on, nil, listed()), []string{"This opens port 3000/tcp to 192.0.2.7 and nobody else."}, []string{saysLockout}},
		"open, others too":        {open1(ruled(t, "allow 2990:3010/tcp"), nil, listed()), []string{"to 192.0.2.7. Others get in there as well, because of another rule: ufw allow 2990:3010/tcp."}, []string{saysNoOther}},
		"open, others perhaps":    {open1(ruled(t, "allow in on wg0"), nil, listed()), []string{"It is not certain whether others get in there as well, because of another rule: ufw allow in on wg0."}, []string{saysNoOther}},
		"open, a deny is no way":  {open1(ruled(t, "deny 3000:3001/udp", "deny from 10.0.0.0/8"), nil, listed()), []string{saysNoOther}, []string{"Others", "others"}},
		"open, behind a limit":    {open1(ruled(t, "limit 2990:3010/tcp"), nil, listed()), []string{"Another rule limits how often one can connect there: ufw limit 2990:3010/tcp."}, []string{saysNoOther, "less often"}},
		"open, policy not known":  {open1(odd, nil, listed()), []string{"This opens port 3000/tcp to 192.0.2.7. ", "It is not certain what the firewall does with connections"}, []string{saysNoOther}},
		"open, no answer":         {open1(none, silent, listed()), []string{"This opens port 3000/tcp to 192.0.2.7. ", "If the server lacks rules of your list, this adds them as well."}, []string{saysNoOther, saysLockout}},
		"open, and one goes":      {open1(ruled(t, "+allow 3005/tcp"), nil, closing), []string{"this does it as well: 3005/tcp to everybody.", saysLockout}, nil},
		"open what was to go":     {inQuestion(openingQuestion(none, silent, closing, *portRule("3005", "tcp", ""))), []string{"This opens port 3005/tcp to everybody"}, []string{saysLockout, "3005/tcp to everybody."}},
		"apply, nothing to do":    {inQuestion(applyQuestion(ruled(t, "+allow 3000/tcp"), nil, listed(everybody))), []string{saysAllDone}, []string{saysLockout}},
		"apply, none":             {inQuestion(applyQuestion(none, nil, listed(everybody))), []string{"This server has no firewall, so no rule can be applied", "sudo simple-panel setup"}, []string{saysAllDone}},
		"apply, off":              {inQuestion(applyQuestion(off, nil, listed(everybody))), []string{"The firewall is off, so everybody reaches every port, before and after this.", "gets them as well: 3000/tcp to everybody."}, []string{saysAllDone}},
		"apply, no policy":        {inQuestion(applyQuestion(open, nil, listed(one))), []string{"so these rules keep nobody out."}, []string{saysAllDone}},
		"apply, policy not known": {inQuestion(applyQuestion(odd, nil, listed(one))), []string{"It is not certain what the firewall does with connections"}, []string{saysAllDone}},
		"apply, always refused":   {inQuestion(applyQuestion(withoutIPv6, nil, listed(portRule("3002", "tcp", "2001:db8::7/128")))), []string{"The server refuses these rules of your list, so the job ends with an error, after everything else: 3002/tcp to 2001:db8::7."}, []string{saysAllDone}},
		"apply, limited":          {inQuestion(applyQuestion(ruled(t, "+limit 3000/tcp"), nil, listed(everybody))), []string{"This takes that limit away: 3000/tcp to everybody."}, []string{saysAllDone, saysLockout}},
		"apply, no answer":        {inQuestion(applyQuestion(none, silent, closing)), []string{"Whether it lacks any is not known now.", "as well: 3005/tcp to everybody.", saysLockout}, []string{saysAllDone}},
	} {
		for _, want := range tt.says {
			if !strings.Contains(tt.got, want) {
				t.Errorf("%s: %q lacks %q", name, tt.got, want)
			}
		}
		for _, not := range tt.not {
			if strings.Contains(tt.got, not) {
				t.Errorf("%s: %q has %q", name, tt.got, not)
			}
		}
	}
}

func connects(state api.FirewallStatus, port api.FirewallRule, from netip.Addr, on string) bool {
	return decides(state, port, from, on) != "deny"
}

// decides looks up one connection in the rules, as the kernel does, and returns "allow", "limit" or "deny". The interface is what a
// rule of the panel cannot know. A port of the server itself has a rule of the setup behind all others.
func decides(state api.FirewallStatus, port api.FirewallRule, from netip.Addr, on string) string {
	if !state.Installed || !state.Active {
		return "allow"
	}
	if from.Is6() && !state.IPv6 {
		return "deny"
	}
	first, action := 0, map[string]string{"deny": "deny", "reject": "deny"}[state.Incoming]
	if _, ok := fixedPortOf(state, port); ok {
		action = "allow"
	}
	for _, e := range state.Rules {
		about := e.Match
		if about == nil {
			about = e.Unclear
		}
		place := e.In(from.Is6())
		if place == 0 || first > 0 && place > first || about == nil || about.From != nil && !about.From.Contains(from) || about.Proto != "" && about.Proto != port.Proto {
			continue
		}
		number := 0
		fmt.Sscan(port.Port.String(), &number)
		if len(about.Ports) > 0 && !slices.ContainsFunc(about.Ports, func(p api.PortRange) bool { return p.First <= number && number <= p.Last }) {
			continue
		}
		if e.Match == nil && !strings.Contains(e.Text, " on "+on) {
			continue
		}
		first, action = place, e.Action
	}
	switch action {
	case "reject":
		return "deny"
	case "":
		return "allow"
	}
	return action
}

// withSetup has the rules of the setup for the ports of the server itself at one place among the others, as they are on the server. The
// answer of the agent leaves them out, and nobody can tell from it where they are.
func withSetup(state api.FirewallStatus, place int) api.FirewallStatus {
	rules := slices.Clone(state.Rules)
	for i := range rules {
		if rules[i].IPv4 >= place {
			rules[i].IPv4 += len(state.Fixed)
		}
		if rules[i].IPv6 >= place {
			rules[i].IPv6 += len(state.Fixed)
		}
	}
	for i, port := range state.Fixed {
		number := portNumber(portRule(port.Port, port.Proto, "").Port)
		rules = append(rules, api.FirewallEntry{Text: "ufw allow " + port.Port + "/" + port.Proto, Action: "allow", IPv4: place + i, IPv6: place + i,
			Match: &api.FirewallMatch{Ports: []api.PortRange{{First: number, Last: number}}, Proto: port.Proto}})
	}
	state.Rules, state.Fixed = rules, nil
	return state
}

// checkRowsOfOthers looks up connections at some ports, and compares them with what the page says about rules that others have made,
// which can be for ranges and lists of ports, and about the ports of the server, of which several share a row.
func checkRowsOfOthers(t *testing.T, state api.FirewallStatus, view firewallView, addresses []netip.Addr) {
	t.Helper()
	const everybody, only = "Everybody on the internet", "Only "
	each := func(check func(port api.FirewallRule, from netip.Addr, on string)) {
		for _, number := range []string{"80", "2995", "3000", "3001", "3002", "3003", "3005"} {
			for _, proto := range []string{"tcp", "udp"} {
				for _, from := range addresses {
					for _, on := range []string{"eth0", "wg0"} {
						if !from.Is6() || state.IPv6 {
							check(*portRule(number, proto, ""), from, on)
						}
					}
				}
			}
		}
	}
	for place := 1; place <= len(state.Rules)+1; place++ {
		server, rows := withSetup(state, place), view.Opening
		for _, e := range state.Rules {
			if e.Own || !e.Opens() || e.Match == nil && e.Unclear == nil {
				continue
			}
			row := rows[0]
			if rows = rows[1:]; e.Match == nil || len(row.Facts) == 0 {
				continue
			}
			fact, label := inQuestion(row.Facts[0]), inQuestion(row.State.Label.(texts.Text))
			some, none := false, false // of those whom it is for get in, or do not
			alone := e
			alone.Action, alone.IPv4, alone.IPv6 = "allow", 1, 1
			with := api.FirewallStatus{Installed: true, Active: true, Incoming: "deny", IPv6: true, Rules: []api.FirewallEntry{alone}}
			each(func(port api.FirewallRule, from netip.Addr, on string) {
				if connects(with, port, from, on) && isPlaced(e, from.Is6()) {
					in := connects(server, port, from, on)
					some, none = some || in, none || !in
				}
			})
			plain := fact == everybody || strings.HasPrefix(fact, only) && !strings.Contains(fact, "except")
			if row.State == portClosed && some || row.State == portOpenToo && !some && none || row.State == portOpenToo && none && plain || row.State == portClosedToo {
				t.Fatalf("%s: %q, %q; some get in: %t, some do not: %t\n%v", e.Text, label, fact, some, none, server.Rules)
			}
		}
		for _, row := range view.Fixed {
			if len(row.Facts) < 2 || inQuestion(row.Facts[1]) != everybody {
				continue
			}
			each(func(port api.FirewallRule, from netip.Addr, on string) {
				if strings.Contains(inQuestion(row.Name), portName(port)) && !connects(server, port, from, on) {
					t.Fatalf("%s: everybody, but not %s over %s at %s\n%v", inQuestion(row.Name), from, on, portName(port), server.Rules)
				}
			})
		}
	}
}

// freely has how freely somebody gets in, by the answers of decides.
var freely = map[string]int{"deny": 0, "limit": 1, "allow": 2}

// turnedOn is a firewall once it is on and refuses what no rule is about.
func turnedOn(state api.FirewallStatus) api.FirewallStatus {
	state.Active, state.Incoming = true, "deny"
	return state
}

// Whatever the rules are: if somebody gets in now and not afterwards, the question warns of that, and what it says about the
// others is so. TestRandomChangesOfTheFirewallDoWhatThePanelSays in the agent looks whether the server does what is planned.
func TestRandomQuestionsAboutPortsAreTrue(t *testing.T) {
	var ports []*api.FirewallRule
	for _, port := range []string{"3000", "3001"} {
		for _, from := range []string{"", "192.0.2.7/32", "192.0.2.0/24", "2001:db8::/32"} {
			ports = append(ports, portRule(port, "tcp", from))
		}
	}
	var addresses []netip.Addr
	for _, address := range []string{"192.0.2.7", "192.0.2.8", "192.0.2.200", "10.0.0.1", "198.51.100.1", "2001:db8::1", "2001:db9::1"} {
		addresses = append(addresses, netip.MustParseAddr(address))
	}
	randomtest.Each(t, 400, 100, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 971))
		one := func(all ...string) string { return all[random.IntN(len(all))] }
		var lines []string
		about := map[string]bool{}
		for range random.IntN(7) {
			rule := *ports[random.IntN(len(ports))]
			what := rule.Port.String() + "/tcp"
			if rule.From != nil {
				what = "from " + networkName(*rule.From) + " to any port " + rule.Port.String() + " proto tcp"
			}
			what = one(what, what, "3000", "2990:3010/tcp", "2990:3010/tcp", "3001,3005/tcp", "3001:3009/tcp", "3000,3001/udp", "from 192.0.2.0/25 to any port 2990:3010 proto tcp", "from 192.0.2.0/25 to any port 3002 proto tcp", "from 10.0.0.0/8 to any port 3001,3005 proto tcp", "in on wg0", "in on eth0 to any port 3000", "from 192.0.2.0/25", "from 10.0.0.0/8", "3000/udp")
			if !about[what] {
				about[what] = true
				lines = append(lines, one("+", "+", "")+one("allow", "allow", "allow", "limit", "deny", "reject")+" "+what)
			}
		}
		if random.IntN(4) == 0 { // a range that is closed for all or for some before it is opened
			lines = append(lines, one("deny 3001:3010/tcp", "deny 3001:3010/tcp", "deny from 192.0.2.0/24 to any port 3001:3010 proto tcp"), "allow "+one("3001:3009/udp", "3002,3003/tcp", "3003:3005/tcp"))
		}
		pair := len(lines)
		if !about["3000/tcp"] && random.IntN(3) == 0 { // somebody has changed one half of a rule for itself
			lines = append(lines, "+"+one("allow", "allow", "limit", "deny")+" 3000/tcp", one("+", "+", "")+one("allow", "allow", "limit", "deny")+" 3000/tcp")
		}
		state := ruled(t, lines...)
		if len(lines) > pair {
			state.Rules[pair], state.Rules[pair+1] = half(state.Rules[pair], "IPv4"), half(state.Rules[pair+1], "IPv6")
			if random.IntN(2) == 0 {
				state.Rules[pair], state.Rules[pair+1] = state.Rules[pair+1], state.Rules[pair]
			}
		}
		for i, e := range state.Rules {
			if e.IPv4 > 0 && e.IPv6 > 0 && random.IntN(5) == 0 {
				state.Rules[i] = half(e, one("IPv4", "IPv6"))
			}
		}
		state.IPv6, state.Active, state.Incoming = random.IntN(5) > 0, random.IntN(10) > 0, one("deny", "deny", "deny", "reject", "allow")
		if random.IntN(3) == 0 { // SSH has moved to a port of the list
			state.Fixed = []api.FixedPort{{Port: "3001", Proto: "tcp", Purpose: "SSH", Open: true}, {Port: "3002", Proto: "tcp", Purpose: "SSH", Open: true}}
		}
		list := listed()
		for _, rule := range ports {
			switch random.IntN(4) {
			case 0:
				list.Rules = append(list.Rules, store.FirewallRule{FirewallRule: *rule})
			case 1:
				list.Closing = append(list.Closing, *rule)
			}
		}

		check := func(what, question string, adds, deletes *api.FirewallRule) {
			t.Helper()
			plan := planFirewall(state, nil, list, adds, deletes)
			subject := adds
			if deletes != nil {
				subject = deletes
			}
			lost := false
			for _, port := range []*api.FirewallRule{ports[0], ports[4]} {
				for _, from := range addresses {
					for _, on := range []string{"eth0", "wg0"} {
						before, after := connects(state, *port, from, on), connects(plan.After, *port, from, on)
						lost = lost || before && !after
						if decides(state, *port, from, on) == "allow" && decides(plan.After, *port, from, on) == "limit" && !strings.Contains(question, "limits how often one can connect") {
							t.Errorf("%s: %s over %s gets in less often, and nobody says it", what, from, on)
						}
						if _, fixed := fixedPortOf(state, *port); fixed && !strings.Contains(question, "without this rule, another one may keep somebody out") && deletes != nil && deletes.Port == port.Port && strings.Contains(question, "This closes") {
							t.Errorf("%s: a port of the server itself is not closed", what)
						}
						if subject == nil || subject.Port != port.Port {
							continue
						}
						inside := subject.From == nil || subject.From.Contains(from)
						switch {
						case !inside && after && strings.Contains(question, saysNoOther):
							t.Errorf("%s: %s over %s gets in as well", what, from, on)
						case inside && !after && strings.Contains(question, "The port stays open"):
							t.Errorf("%s: it does not stay open to %s over %s", what, from, on)
						case inside && before && !after && strings.Contains(question, "This deletes the rule") && !strings.Contains(question, "without this rule, another one may keep somebody out"):
							t.Errorf("%s: it closes for %s over %s", what, from, on)
						case inside && !after && adds != nil && !strings.Contains(question, "keeps the port closed") && !strings.Contains(question, "stays out: ") && !(from.Is6() && !state.IPv6) && len(plan.Refused) == 0:
							t.Errorf("%s: %s over %s does not get in", what, from, on)
						}
						if before != after && strings.Contains(question, saysAllDone) {
							t.Errorf("%s: something changes for %s over %s", what, from, on)
						}
					}
				}
			}
			if lost && !strings.Contains(question, saysLockout) {
				t.Errorf("%s: somebody is shut out, and nobody says it", what)
			}
			if t.Failed() {
				t.Fatalf("%s\nserver, %+v: %q %v\nlist: %+v\nclosing: %+v", question, []any{state.Active, state.Incoming, state.IPv6}, lines, state.Rules, list.Rules, list.Closing)
			}
		}
		// Whatever opens something needs a code, by the connections as well as by the rules.
		for _, deletes := range append([]*api.FirewallRule{nil}, ports...) {
			plan, question := planFirewall(state, nil, list, nil, deletes), inQuestion(applyQuestion(state, nil, list))
			if deletes != nil {
				question = inQuestion(closingQuestion(state, nil, list, *deletes))
			}
			limits := slices.ContainsFunc(plan.Removed, func(rule api.FirewallRule) bool {
				return slices.ContainsFunc(ownRules(state, rule), func(e api.FirewallEntry) bool { return e.Action == "limit" })
			})
			if len(plan.Added) == 0 && !limits && plan.opens() {
				t.Fatalf("%v only closes something, and takes a code\n%q %v", plan.Removed, lines, state.Rules)
			}
			for _, port := range []*api.FirewallRule{ports[0], ports[4]} {
				for _, from := range addresses {
					for _, on := range []string{"eth0", "wg0"} {
						was, is := decides(state, *port, from, on), decides(plan.After, *port, from, on)
						wasOn, isOn := decides(turnedOn(state), *port, from, on), decides(turnedOn(plan.After), *port, from, on)
						if (freely[is] > freely[was] || freely[isOn] > freely[wasOn]) && !plan.opens() {
							t.Fatalf("%s at %s over %s: %s, then %s, without a code\n%q %v\nlist: %+v\nclosing: %+v", from, port.Port, on, was, is, lines, state.Rules, list.Rules, plan.Going)
						}
						if was == "limit" && is == "allow" && !strings.Contains(question, "limited on the server") {
							t.Fatalf("%s at %s over %s loses his limit, and nobody says it: %s\n%q", from, port.Port, on, question, lines)
						}
					}
				}
			}
			for _, rule := range plan.Wanted {
				own := slices.DeleteFunc(ownRules(state, rule), func(e api.FirewallEntry) bool { return !state.IPv6 && e.IPv4 == 0 })
				lacks := !slices.ContainsFunc(own, func(e api.FirewallEntry) bool { return e.Action == "allow" }) || slices.ContainsFunc(own, func(e api.FirewallEntry) bool { return e.Action != "allow" })
				foreign := slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return !e.Own && e.Is(rule) })
				if _, fixed := fixedPortOf(state, rule); lacks && !foreign && !fixed && !slices.ContainsFunc(plan.Refused, rule.Same) && (state.IPv6 || rule.From == nil || !rule.From.Addr().Is6()) && !plan.opens() {
					t.Fatalf("%s to %s is not there as it should be, and comes without a code\n%q %v", portName(rule), sourceName(rule), lines, state.Rules)
				}
			}
			if len(plan.kept())+len(plan.Added)+len(plan.lifted()) != len(plan.Wanted)+len(plan.Going) || slices.ContainsFunc(plan.kept(), func(rule api.FirewallRule) bool {
				return slices.ContainsFunc(append(plan.lifted(), plan.Added...), rule.Same)
			}) {
				t.Fatalf("%v is kept, %v added and %v rid of a limit, of %v and %v", plan.kept(), plan.Added, plan.lifted(), plan.Wanted, plan.Going)
			}
		}
		// What the page says about the same rules.
		view := newFirewallView(state, nil, list)
		checkRowsOfOthers(t, state, view, addresses)
		for i, rule := range list.Rules {
			for _, from := range addresses {
				in := connects(state, rule.FirewallRule, from, "eth0")
				listed := slices.ContainsFunc(list.Rules, func(r store.FirewallRule) bool {
					return r.Port == rule.Port && r.Proto == rule.Proto && (r.From == nil || r.From.Contains(from))
				})
				inside, row := rule.From == nil || rule.From.Contains(from), view.Ports[i]
				if inside && in && row.State.Label == portClosed.Label || !inside && !listed && in && row.State.isUsual() && !slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Own && e.Rule != nil && e.Rule.From != nil && e.Opens() }) || in && !listed && view.Calm {
					t.Fatalf("%s to %s, from %s, who gets in: %t; the page is calm: %t; %+v\n%q %v", portName(rule.FirewallRule), sourceName(rule.FirewallRule), from, in, view.Calm, row, lines, state.Rules)
				}
			}
		}
		for _, rule := range list.Rules {
			is := compareRule(state, rule.FirewallRule)
			for _, from := range addresses {
				for _, on := range []string{"eth0", "wg0"} {
					if in := connects(state, rule.FirewallRule, from, on); !in && is.State == portOpenToAll && !(from.Is6() && !state.IPv6) {
						t.Fatalf("%s to %s is open to everybody, but not to %s over %s\n%v %q %v", portName(rule.FirewallRule), sourceName(rule.FirewallRule), from, on, state.Incoming, lines, state.Rules)
					}
				}
			}
		}
		check("apply", inQuestion(applyQuestion(state, nil, list)), nil, nil)
		for _, rule := range ports {
			listed := slices.ContainsFunc(list.Rules, func(known store.FirewallRule) bool { return known.Same(*rule) })
			switch {
			case listed:
				check("close "+portName(*rule)+" "+sourceName(*rule), inQuestion(closingQuestion(state, nil, list, *rule)), nil, rule)
			case portProblem(state, list, *rule) == nil && (rule.From == nil || state.IPv6 || !rule.From.Addr().Is6()):
				check("open "+portName(*rule)+" "+sourceName(*rule), inQuestion(openingQuestion(state, nil, list, *rule)), rule, nil)
			}
		}
	})
}

// A half of a rule is named as one. The other half is gone, and nobody asks for it here.
func TestTheNameOfAHalfInAQuestion(t *testing.T) {
	state := ruled(t, "+allow 3000/tcp", "+deny 3001/tcp")
	if got := inQuestion(ruleName(half(state.Rules[0], "IPv4"))); got != "ufw allow 3000/tcp (only for IPv4)" {
		t.Error(got)
	}
	if got := inQuestion(ruleName(state.Rules[0])); got != "3000/tcp to everybody" {
		t.Error(got)
	}
}

// The question before a rule is deleted that is not in the list, and what is refused there.
func TestAnUnlistedRuleIsAskedAbout(t *testing.T) {
	p := calmFirewall(t)
	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw allow 5432/tcp", true))
	send := func(port string) response {
		return p.post("/firewall/unlisted/delete", firewallVersionField, fmt.Sprint(p.rules().Version()), "port", port, "proto", "tcp")
	}
	if res := send("5432"); !strings.Contains(res.text(), "Close the port This closes port 5432/tcp to everybody.") || !strings.Contains(res.text(), saysLockout) {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if res := send("3000"); res.StatusCode != http.StatusConflict || !strings.Contains(res.text(), "it is in your list now. Nothing was deleted.") {
		t.Errorf("one of the list: %d %s", res.StatusCode, res.text())
	}
}

// answer confirms a question about the firewall, with a code if it wants one.
func (p *firewallPanel) answer(question response) response {
	p.t.Helper()
	if question.inputs().Has(codeField) {
		return p.confirm(question)
	}
	return p.agree(question)
}

// server changes what the agent says. It answers in another goroutine, and there is nothing else that tells the race detector that
// the last answer is over.
func (p *firewallPanel) server(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// A session alone must not open a port that somebody has closed on the server, whatever he asks for: each job brings the whole list.
func TestWhatOpensAPortNeedsACode(t *testing.T) {
	kept := func(p *firewallPanel) (ports []string) {
		t.Helper()
		var request api.FirewallApply
		if err := json.Unmarshal(p.rules().Apply.Payload, &request); err != nil {
			t.Fatal(err)
		}
		for _, rule := range request.Kept {
			ports = append(ports, rule.Port.String())
		}
		return ports
	}
	routes := map[string]func(p *firewallPanel) (path string, fields []string){
		"apply": func(*firewallPanel) (string, []string) { return "/firewall/apply", nil },
		"close": func(p *firewallPanel) (string, []string) {
			return fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID), nil
		},
		"unlisted": func(*firewallPanel) (string, []string) {
			return "/firewall/unlisted/delete", []string{"port", "5432", "proto", "tcp"}
		},
	}
	for state, tt := range map[string]struct {
		change func(p *firewallPanel)
		code   bool
		kept   string // the ports that the job must not open
	}{
		"as the list wants it": {func(*firewallPanel) {}, false, "3000 9100"},
		"one is gone":          {func(p *firewallPanel) { p.state.Rules = slices.Delete(p.state.Rules, 1, 2) }, true, "3000"},
		"one was closed": {func(p *firewallPanel) {
			p.state.Rules[1] = inOrder(serverRule(t, "ufw deny from 192.0.2.7 to any port 9100 proto tcp", true))[0]
		}, true, "3000"},
		"gone, and the firewall is off":     {func(p *firewallPanel) { p.state.Rules, p.state.Active = slices.Delete(p.state.Rules, 1, 2), false }, true, "3000"},
		"gone, and no policy":               {func(p *firewallPanel) { p.state.Rules, p.state.Incoming = slices.Delete(p.state.Rules, 1, 2), "allow" }, true, "3000"},
		"gone, and the policy is not known": {func(p *firewallPanel) { p.state.Rules, p.state.Incoming = slices.Delete(p.state.Rules, 1, 2), "" }, true, "3000"},
		"gone, and refused": {func(p *firewallPanel) {
			p.state.Rules[1] = inOrder(serverRule(t, "ufw deny from 192.0.2.7 to any port 9100 proto tcp", false))[0]
		}, false, "3000 9100"},
		"limited": {func(p *firewallPanel) {
			p.state.Rules[1] = inOrder(serverRule(t, "ufw limit from 192.0.2.7 to any port 9100 proto tcp", true))[0]
		}, true, "3000"},
		"gone, and covered by a range": {func(p *firewallPanel) {
			p.state.Rules = inOrder(p.state.Rules[0], p.state.Rules[2], serverRule(t, "ufw allow 9000:9200/tcp", false))
		}, true, "3000"},
		"gone, and covered by a network": {func(p *firewallPanel) {
			p.state.Rules = inOrder(p.state.Rules[0], p.state.Rules[2], serverRule(t, "ufw allow from 192.0.2.0/24", false))
		}, true, "3000"},
		"only left by SSH":                     {func(p *firewallPanel) { p.state.Rules[1].Own, p.state.Rules[1].Left = false, true }, true, "3000"},
		"a rule of somebody else in its place": {func(p *firewallPanel) { p.state.Rules[1].Own = false }, false, "3000 9100"},
		"off":                                  {func(p *firewallPanel) { p.state.Active = false }, false, "3000 9100"},
	} {
		for route, form := range routes {
			p := calmFirewall(t)
			p.server(func() {
				p.state.Rules = append(p.state.Rules, serverRule(t, "ufw allow 5432/tcp", true))
				tt.change(p)
			})
			path, fields := form(p)
			jobs := p.jobs()
			send := func() response {
				return p.post(path, append(slices.Clone(fields), firewallVersionField, fmt.Sprint(p.rules().Version()))...)
			}
			question := send()
			if question.inputs().Has(codeField) != tt.code {
				t.Errorf("%s, %s: asks for a code: %t: %s", state, route, !tt.code, question.text())
				continue
			}
			if tt.code { // whoever only agrees gets the question once more
				if res := p.submit(path, question.form(path)); res.StatusCode != http.StatusOK || !res.inputs().Has(codeField) || p.jobs() != jobs {
					t.Errorf("%s, %s: without the code: %d, %d jobs", state, route, res.StatusCode, p.jobs()-jobs)
				}
			}
			if res := p.answer(question); res.StatusCode != http.StatusSeeOther {
				t.Errorf("%s, %s: %d %s", state, route, res.StatusCode, res.text())
				continue
			}
			want := strings.Fields(tt.kept)
			if route == "close" {
				want = append(want[1:], "3000") // that is not in the list any more, and must not lose a limit
			}
			if route == "unlisted" {
				want = append(want, "5432")
			}
			if got := kept(p); !slices.Equal(got, want) {
				t.Errorf("%s, %s: the job must not open %q, want %q", state, route, got, want)
			}
		}
	}

	// A new port takes a code anyway. That is for this one and what the question names, and for nothing else.
	opening := calmFirewall(t)
	if opening.add("port", "3001"); !slices.Equal(kept(opening), []string{"3000", "9100"}) {
		t.Errorf("opening a port: the job must not open %q", kept(opening))
	}

	// What counts is how the server is when the answer comes.
	for route, form := range routes {
		p := calmFirewall(t)
		p.server(func() { p.state.Rules = append(p.state.Rules, serverRule(t, "ufw allow 5432/tcp", true)) })
		path, fields := form(p)
		question := p.post(path, append(fields, firewallVersionField, fmt.Sprint(p.rules().Version()))...)
		jobs := p.jobs()
		p.server(func() { p.state.Rules = slices.Delete(p.state.Rules, 1, 2) }) // somebody closes port 9100
		if res := p.agree(question); res.StatusCode != http.StatusConflict || !res.inputs().Has(codeField) || !strings.Contains(res.text(), "gets them as well: 9100/tcp to 192.0.2.7.") || p.jobs() != jobs {
			t.Errorf("%s: closed since the question: %d %s", route, res.StatusCode, res.text())
		}
	}

	// Nobody knows what comes along if the agent does not answer. Without a rule in the list, nothing does.
	p := calmFirewall(t)
	was := p.state
	p.server(func() { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") })
	question := p.post("/firewall/apply", firewallVersionField, fmt.Sprint(p.rules().Version()))
	if !question.inputs().Has(codeField) || p.answer(question).StatusCode != http.StatusSeeOther {
		t.Errorf("without an answer: %s", question.text())
	}
	if ports := kept(p); len(ports) > 0 { // he has confirmed that whatever is missing comes along
		t.Errorf("without an answer: the job must not open %q", ports)
	}
	p.finish(store.JobSucceeded, "")
	p.server(func() { p.state, p.stateErr = was, nil })
	p.answer(p.post(fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID), firewallVersionField, fmt.Sprint(p.rules().Version())))
	p.finish(store.JobSucceeded, "")
	p.server(func() { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") })
	if question = p.post(fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID), firewallVersionField, fmt.Sprint(p.rules().Version())); question.inputs().Has(codeField) {
		t.Errorf("the last rule goes, and nothing can come: %s", question.text())
	}
}

// Closing a port, and opening it again before that has happened: the server still has the rule then, and will not have it when the
// second job runs. He has confirmed with a code that it opens.
func TestAPortThatIsOpenedAgainWhileItsClosingWaits(t *testing.T) {
	p := calmFirewall(t)
	p.answer(p.post(fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID), firewallVersionField, fmt.Sprint(p.rules().Version())))
	if res := p.add("port", "3000"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	var request api.FirewallApply
	if err := json.Unmarshal(p.rules().Apply.Payload, &request); err != nil {
		t.Fatal(err)
	}
	if len(request.Kept) != 1 || request.Kept[0].Port.String() != "9100" || len(request.Remove) > 0 {
		t.Errorf("the job must not open %v, and deletes %v", request.Kept, request.Remove)
	}
}

// Closing is what somebody does in a hurry. If the server has the list, nothing else about its rules makes that take a code.
func TestClosingTakesNoCodeWhateverOthersHave(t *testing.T) {
	for _, others := range [][]string{{"ufw deny in on eth0", "ufw allow 2990:3010/tcp"}, {"ufw deny in on eth0", "ufw allow in on wg0"}, {"ufw deny in on eth0"}, {"ufw allow 2990:3010/tcp"}} {
		for _, incoming := range []string{"deny", "allow", ""} {
			p := calmFirewall(t)
			var rules []api.FirewallEntry
			for i, text := range others {
				if rules = append(rules, serverRule(t, text, false)); i == 0 {
					rules = append(rules, p.state.Rules...)
				}
			}
			p.state.Rules, p.state.Incoming = inOrder(rules...), incoming
			if question := p.post(fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID), firewallVersionField, fmt.Sprint(p.rules().Version())); question.inputs().Has(codeField) {
				t.Errorf("%q, policy %q: %s", others, incoming, question.text())
			}
		}
	}
}

// The rule that goes can have a limit from somebody on the server, and another one behind it lets everybody in without. That is
// also so for a closing that comes along, and it is all the same what the limit was before the question.
func TestWhoeverTakesALimitAwayNeedsACode(t *testing.T) {
	const says = "limited on the server how often one can connect, with a rule that goes: 3000/tcp to everybody."
	limit, allow := "ufw limit 3000/tcp", "ufw allow 3000/tcp"
	for name, tt := range map[string]struct {
		own, behind, incoming string
		off, code             bool
	}{
		"a range":                 {limit, "ufw allow 2990:3010/tcp", "deny", false, true},
		"a network":               {limit, "ufw allow from 192.0.2.0/24", "deny", false, true},
		"an interface":            {limit, "ufw allow in on wg0", "deny", false, true},
		"a range, but it is off":  {limit, "ufw allow 2990:3010/tcp", "deny", true, true},
		"no policy":               {limit, "", "allow", false, true},
		"an unknown policy":       {limit, "", "", false, true},
		"nothing":                 {limit, "", "deny", false, false},
		"another port":            {limit, "ufw allow 4000:4010/tcp", "deny", false, false},
		"another limit":           {limit, "ufw limit 2990:3010/tcp", "deny", false, false},
		"nothing, and it is off":  {limit, "", "deny", true, false},
		"a range, without limits": {allow, "ufw allow 2990:3010/tcp", "deny", false, false},
	} {
		for _, way := range []string{"close", "unlisted", "comes along"} {
			p := calmFirewall(t)
			id := p.rules().Rules[0].ID
			path, fields := fmt.Sprintf("/firewall/%d/delete", id), []string(nil)
			set := func(own string) {
				p.server(func() {
					p.state.Rules[0] = serverRule(t, own, true)
					p.state.Rules = p.state.Rules[:2]
					if tt.behind != "" {
						p.state.Rules = append(p.state.Rules, serverRule(t, tt.behind, false))
					}
					p.state.Rules, p.state.Incoming, p.state.Active = inOrder(p.state.Rules...), tt.incoming, !tt.off
				})
			}
			if way != "close" { // the panel has closed it, and the server has not
				p.answer(p.post(path, firewallVersionField, fmt.Sprint(p.rules().Version())))
				p.finish(store.JobFailed, "no")
				path = "/firewall/apply"
			}
			if way == "unlisted" {
				path, fields = "/firewall/unlisted/delete", []string{"port", "3000", "proto", "tcp"}
			}
			set(allow)
			before := p.post(path, append(slices.Clone(fields), firewallVersionField, fmt.Sprint(p.rules().Version()))...)
			if before.inputs().Has(codeField) {
				t.Errorf("%s, %s: a code without a limit: %s", name, way, before.text())
			}
			set(tt.own)
			question := p.post(path, append(slices.Clone(fields), firewallVersionField, fmt.Sprint(p.rules().Version()))...)
			if question.inputs().Has(codeField) != tt.code || strings.Contains(question.text(), says) != tt.code {
				t.Errorf("%s, %s: want a code: %t: %s", name, way, tt.code, question.text())
			}
			if jobs := p.jobs(); tt.code { // the limit is from after the question
				if res := p.agree(before); !res.inputs().Has(codeField) || p.jobs() != jobs {
					t.Errorf("%s, %s: limited since the question: %d %s", name, way, res.StatusCode, res.text())
				}
			}
			if res := p.answer(question); res.StatusCode != http.StatusSeeOther {
				t.Errorf("%s, %s: %d %s", name, way, res.StatusCode, res.text())
				continue
			}
			var request api.FirewallApply
			if err := json.Unmarshal(p.rules().Apply.Payload, &request); err != nil {
				t.Fatal(err)
			}
			is := func(rule api.FirewallRule) bool { return rule.Port.String() == "3000" }
			if !slices.ContainsFunc(request.Remove, is) || slices.ContainsFunc(request.Kept, is) == tt.code {
				t.Errorf("%s, %s: the job deletes %v and keeps %v", name, way, request.Remove, request.Kept)
			}
		}
	}
}

// Nothing is queued unless its question was confirmed, also if a route forgets to ask.
func TestAJobOfTheFirewallNeedsItsQuestion(t *testing.T) {
	p := calmFirewall(t)
	p.handle("POST /test/apply", p.applyFirewall)
	jobs := p.jobs()
	if res := p.post("/test/apply", firewallVersionField, fmt.Sprint(p.rules().Version())); res.StatusCode != http.StatusConflict || p.jobs() != jobs {
		t.Errorf("%d, %d jobs", res.StatusCode, p.jobs()-jobs)
	}
}
