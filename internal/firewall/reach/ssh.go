package reach

import (
	"cmp"
	"net/netip"
	"slices"
	"strconv"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// SSHPlan is what api.OpFirewallSSH does. The panel asks about it, and the agent makes the same plan again before it changes
// anything.
type SSHPlan struct {
	Before, After api.FirewallStatus // as WithSSH returns it

	Wanted []api.FirewallRule // one for each address at each port, or for everybody
	Adds   []SSHRule
	Goes   []int // the indexes of the rules in Before that are deleted, in the order in which they count

	// Others are those of Goes that neither the panel nor the setup has made, as ufw writes them.
	Others []string

	Opens bool // somebody may get in more freely than now, or would once a rule about more than SSH is gone

	// Wide is a rule that is not only about SSH, and lets in everybody whatever this does. Closing is one because of
	// which some do not get in whom this is to let in, see KeptOut. Policy says that the firewall lets others in without any rule, or that
	// nobody knows whether it does. With each of these, nothing can be done.
	Wide, Closing string
	Policy        bool
}

// SSHRule is one that is added.
type SSHRule struct {
	api.FirewallRule
	Action string // "allow", or "limit" if all rules of SSH have a limit now, or had one at its last port: nobody has asked to take it away

	// Kind is "IPv4" or "IPv6" if a rule for everybody is only missing there, because ufw would replace the other half.
	Kind string
}

// WithSSH returns a state in which the rules of SSH are among all others, each once. So they count where they stand, unlike in the state as
// the agent tells it, which only says of a port of the server itself whether it is open.
func WithSSH(state api.FirewallStatus) api.FirewallStatus {
	others := slices.DeleteFunc(slices.Clone(state.Rules), func(e api.FirewallEntry) bool {
		return slices.ContainsFunc(state.SSH, func(there api.FirewallEntry) bool {
			return there.Text == e.Text && there.IPv4 == e.IPv4 && there.IPv6 == e.IPv6
		})
	})
	state.Rules, state.SSH = slices.Concat(others, state.SSH), nil
	state.Fixed = slices.DeleteFunc(slices.Clone(state.Fixed), isSSH)
	return state
}

func isSSH(f api.FixedPort) bool { return f.Purpose == api.SSHPurpose }

// SSHPorts returns the ports of the SSH server, as rules for everybody.
func SSHPorts(state api.FirewallStatus) (ports []api.FirewallRule) {
	for _, f := range state.Fixed {
		if port, err := ident.ParsePort(f.Port); isSSH(f) && err == nil {
			ports = append(ports, api.FirewallRule{Port: port, Proto: f.Proto})
		}
	}
	return ports
}

// PlanSSH works out how only these networks can reach SSH, or everybody if there are none.
func PlanSSH(state api.FirewallStatus, from []netip.Prefix) SSHPlan {
	ports := SSHPorts(state)
	plan := SSHPlan{Before: WithSSH(state)}
	plan.After = plan.Before
	plan.After.Rules = nil
	action := ""
	for i, e := range plan.Before.Rules {
		left := e.Left && e.Opens()
		if !left && !OnlySSH(e, ports) {
			plan.After.Rules = append(plan.After.Rules, e)
			continue
		}
		if action != "allow" {
			action = e.Action
		}
		if left { // or its address would come back when SSH moves on, see SSHList
			plan.Goes = append(plan.Goes, i)
			continue
		}
		if isWanted(e.Match.From, from) {
			plan.After.Rules = append(plan.After.Rules, e)
			continue
		}
		plan.Goes = append(plan.Goes, i)
		if !e.Own && !e.Setup && !slices.Contains(plan.Others, e.Text) {
			plan.Others = append(plan.Others, e.Text)
		}
	}
	slices.SortStableFunc(plan.Goes, func(a, b int) int {
		one, other := plan.Before.Rules[a], plan.Before.Rules[b]
		return cmp.Or(cmp.Compare(one.IPv4, other.IPv4), cmp.Compare(one.IPv6, other.IPv6))
	})
	for _, port := range ports {
		if len(from) == 0 {
			plan.Wanted = append(plan.Wanted, port)
		}
		for _, network := range from {
			plan.Wanted = append(plan.Wanted, api.FirewallRule{Port: port.Port, Proto: port.Proto, From: &network})
		}
	}
	for _, r := range plan.Wanted {
		if missing := lacks(plan.After, r, ports); len(missing) > 0 {
			added := SSHRule{FirewallRule: r, Action: cmp.Or(action, "allow")}
			if len(missing) == 1 && len(kindsOf(plan.After, r)) == 2 {
				added.Kind = api.AddressKind(missing[0])
			}
			plan.Adds = append(plan.Adds, added)
			addLast(&plan.After, api.FirewallEntry{Setup: true, Action: added.Action, Rule: &r}, missing)
		}
	}
	for _, r := range plan.Wanted {
		// ufw would replace one about the same connections, wherever it stands.
		if i := slices.IndexFunc(plan.After.Rules, func(e api.FirewallEntry) bool { return e.Is(r) && !e.Opens() }); i >= 0 {
			plan.Closing = plan.After.Rules[i].Text
			return plan
		}
	}
	for _, port := range ports {
		if plan.Closing = KeptOut(plan.Before, plan.After, port, from); plan.Closing != "" {
			return plan
		}
	}
	for _, port := range ports {
		// What lets somebody in only as long as a rule about more is there would stay without it.
		alone := func(state api.FirewallStatus) api.FirewallStatus {
			state.Rules = slices.DeleteFunc(slices.Clone(state.Rules), func(e api.FirewallEntry) bool { return e.Opens() && !OnlySSH(e, ports) })
			return state
		}
		plan.Opens = plan.Opens || Looser(plan.Before, plan.After, port) || Looser(alone(plan.Before), alone(plan.After), port)
		if len(from) > 0 && plan.Wide == "" {
			plan.Wide = wideRule(plan.After, port, from, ports)
		}
		plan.Policy = plan.Policy || len(from) > 0 && letsOthersIn(plan.After, port, from)
	}
	return plan
}

// OnlySSH reports whether a rule lets somebody in at these ports and nowhere else. The setup, the agent and the panel all take just
// these for the ones that say who reaches SSH, whoever has made them.
func OnlySSH(e api.FirewallEntry, ports []api.FirewallRule) bool {
	if !e.Opens() || e.Match == nil || len(e.Match.Ports) == 0 || e.Match.Proto != "" && e.Match.Proto != "tcp" {
		return false
	}
	for _, r := range e.Match.Ports {
		for number := r.First; number <= r.Last; number++ {
			if !slices.ContainsFunc(ports, func(port api.FirewallRule) bool { return port.Port.String() == strconv.Itoa(number) }) {
				return false
			}
		}
	}
	return true
}

// SSHList returns the rules that let only some addresses reach SSH at these ports, one for each address, also if a rule is about other
// ports besides: whoever has reached SSH by it still is to once SSH moves. One that names no port lets in somebody at each one. If a rule is
// for everybody, or there are none, it returns nothing.
func SSHList(rules []api.FirewallEntry, ports []api.FirewallRule) (list []api.FirewallEntry) {
	for _, e := range rules {
		if !e.Opens() || e.Match == nil || len(e.Match.Ports) == 0 || !slices.ContainsFunc(ports, e.Overlaps) {
			continue
		}
		if e.Match.From == nil {
			return nil
		}
		if !slices.ContainsFunc(list, func(other api.FirewallEntry) bool { return *other.Match.From == *e.Match.From }) {
			list = append(list, e)
		}
	}
	return list
}

// KeptOut returns a rule because of which not all of those get in at a port whom the rules are to let in once a change is done, or "".
// Without networks, that is everybody. Everything that wants to know it asks here. It looks at each part of a network that the rules
// treat alike, because a rule can be about a part of it alone. Afterwards each of the networks has a rule, so none begins within a
// span.
//
//   - Nobody of a list may be kept out for certain, also if he does not get in now.
//   - Whoever gets in for certain now may not be in doubt afterwards. A new rule is the last one, so another one that has no effect
//     now, such as for an interface, can come before it.
//   - If everybody is to get in, the owner may keep out some, but not all with one kind of address.
//
// It counts what the rules say, also while the firewall is off.
func KeptOut(before, after api.FirewallStatus, port api.FirewallRule, from []netip.Prefix) string {
	for _, state := range []*api.FirewallStatus{&before, &after} {
		state.Active, state.Incoming = true, "deny"
	}
	someIn, against := map[bool]bool{}, map[bool]string{}
	for _, span := range Compare(before, after, port) {
		if span.IPv6 && !after.IPv6 || len(from) > 0 && !slices.ContainsFunc(from, func(network netip.Prefix) bool { return network.Contains(span.First) }) {
			continue
		}
		someIn[span.IPv6] = someIn[span.IPv6] || !span.StaysOut()
		if len(span.Against) == 0 {
			continue
		}
		text := after.Rules[span.Against[0]].Text
		if span.StaysOut() && len(from) > 0 || span.Before&Out == 0 && !span.GetsIn() {
			return text
		}
		against[span.IPv6] = cmp.Or(against[span.IPv6], text)
	}
	for ipv6, some := range someIn {
		if !some {
			return against[ipv6]
		}
	}
	return ""
}

// MayKeepOut returns a rule because of which it is not certain that all of these get in at a port, or "".
func MayKeepOut(state api.FirewallStatus, port api.FirewallRule, from []netip.Prefix) string {
	state.Active, state.Incoming = true, "deny"
	for _, span := range Compare(state, state, port) {
		if !span.GetsIn() && len(span.Against) > 0 && !(span.IPv6 && !state.IPv6) && slices.ContainsFunc(from, func(network netip.Prefix) bool { return network.Contains(span.First) }) {
			return state.Rules[span.Against[0]].Text
		}
	}
	return ""
}

// isWanted reports whether a rule for these is one of those that somebody has chosen.
func isWanted(who *netip.Prefix, from []netip.Prefix) bool {
	if who == nil {
		return len(from) == 0
	}
	return slices.Contains(from, *who)
}

// kindsOf returns for which kinds of addresses the firewall can have a rule.
func kindsOf(state api.FirewallStatus, r api.FirewallRule) []bool {
	return slices.DeleteFunc(r.Families(), func(ipv6 bool) bool { return ipv6 && !state.IPv6 })
}

// lacks returns for which kinds of addresses no rule about SSH alone lets in just those whom r is for.
func lacks(state api.FirewallStatus, r api.FirewallRule, ports []api.FirewallRule) []bool {
	return slices.DeleteFunc(kindsOf(state, r), func(ipv6 bool) bool {
		return slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool {
			if !OnlySSH(e, ports) || e.In(ipv6) == 0 || !e.Covers(r) {
				return false
			}
			return r.From == nil && e.Match.From == nil || r.From != nil && e.Match.From != nil && *r.From == *e.Match.From
		})
	})
}

// letsOthersIn reports whether somebody whom a list does not have gets in at a port only because no rule is about him, or whether that is
// not certain. A firewall that is off lets in everybody, which is no reason: the list counts once it is on.
func letsOthersIn(state api.FirewallStatus, port api.FirewallRule, from []netip.Prefix) bool {
	if !state.Active {
		return false
	}
	closed := state
	closed.Incoming = "deny"
	return slices.ContainsFunc(Compare(closed, state, port), func(span Span) bool {
		return span.Before != span.After && !slices.ContainsFunc(from, func(network netip.Prefix) bool { return network.Contains(span.First) })
	})
}

// wideRule returns a rule about more than SSH that lets in everybody whom the list does not have, whatever that says, or "".
func wideRule(state api.FirewallStatus, port api.FirewallRule, from []netip.Prefix, ports []api.FirewallRule) string {
	for _, span := range Compare(state, state, port) {
		if !span.GetsIn() || slices.ContainsFunc(from, func(network netip.Prefix) bool { return network.Contains(span.First) }) {
			continue
		}
		for _, i := range span.By {
			if e := state.Rules[i]; e.Match != nil && e.Match.From == nil && !OnlySSH(e, ports) {
				return e.Text
			}
		}
	}
	return ""
}
