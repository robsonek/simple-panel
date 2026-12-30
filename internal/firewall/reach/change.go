package reach

import (
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
)

// Change is what api.OpFirewallApply does with the rules of the panel.
type Change struct {
	Added     []api.FirewallRule // the server does not have them as they should be
	Unlimited []api.FirewallRule // those of Added that somebody has limited, which the change takes away
	Removed   []api.FirewallRule
	Refused   []api.FirewallRule // it ends with an error because of them, after everything else
}

// After returns the state of the firewall once the rules in wanted are there and those in remove are not, as planFirewall in the
// agent does it. A test there compares the two.
func After(state api.FirewallStatus, wanted, remove []api.FirewallRule) (api.FirewallStatus, Change) {
	var change Change
	if !state.Installed {
		return state, change
	}
	before := slices.Clone(state.Rules)
	state.Rules = nil
	for _, e := range before {
		if goes(state, e, wanted, remove) {
			if !slices.ContainsFunc(change.Removed, e.Is) { // each half can be a rule of its own
				change.Removed = append(change.Removed, *e.Rule)
			}
		} else {
			state.Rules = append(state.Rules, e)
		}
	}
	for _, r := range wanted {
		same := findSame(before, state.IPv6, r)
		if isRefused(state, before, r, same) {
			change.Refused = append(change.Refused, r)
			continue
		}
		if isFixed(state, r) || !same.differs(before) {
			continue
		}
		change.Added = append(change.Added, r)
		if slices.ContainsFunc(same.own, func(i int) bool { return before[i].Action == "limit" }) {
			change.Unlimited = append(change.Unlimited, r)
		}
		add(&state, r)
	}
	return state, change
}

// StillLimited returns those rules that a change is to delete and that stay: somebody has limited them, nobody has confirmed that
// the limit goes, and without it somebody would get in more freely. See Kept in api.FirewallApply.
func StillLimited(state api.FirewallStatus, change api.FirewallApply) (stay []api.FirewallRule) {
	confirmed := slices.DeleteFunc(slices.Clone(change.Rules), func(r api.FirewallRule) bool { return slices.ContainsFunc(change.Kept, r.Same) })
	with, _ := After(state, confirmed, nil)
	without := with
	leaves := func(e api.FirewallEntry) bool { return goes(with, e, change.Rules, change.Remove) }
	asks := func(e api.FirewallEntry) bool { return e.Action == "limit" && slices.ContainsFunc(change.Kept, e.Is) }
	without.Rules = slices.DeleteFunc(slices.Clone(with.Rules), leaves)
	with.Rules = slices.DeleteFunc(with.Rules, func(e api.FirewallEntry) bool { return leaves(e) && !asks(e) })
	for _, e := range with.Rules {
		if leaves(e) && Looser(with, without, *e.Rule) {
			stay = append(stay, *e.Rule)
		}
	}
	return stay
}

// same has what the firewall has about exactly the connections of a rule: the indexes of its rules for each kind of address.
type same struct {
	own, foreign []int // own has those as well that the setup has left
	missing      []bool
}

func findSame(rules []api.FirewallEntry, ipv6 bool, r api.FirewallRule) same {
	var found same
	for _, kind := range r.Families() {
		if kind && !ipv6 {
			continue
		}
		i := indexOf(rules, r, kind)
		switch {
		case i < 0:
			found.missing = append(found.missing, kind)
		case rules[i].Own || rules[i].Left:
			found.own = append(found.own, i)
		default:
			found.foreign = append(found.foreign, i)
		}
	}
	return found
}

func indexOf(rules []api.FirewallEntry, r api.FirewallRule, ipv6 bool) int {
	return slices.IndexFunc(rules, func(e api.FirewallEntry) bool { return e.Is(r) && (e.In(ipv6) > 0 || e.IPv4 == 0 && e.IPv6 == 0) })
}

// differs reports whether the agent has to add the rule. One that the setup has left becomes one of the panel.
func (s same) differs(rules []api.FirewallEntry) bool {
	return len(s.missing) > 0 || slices.ContainsFunc(s.own, func(i int) bool { return rules[i].Left || rules[i].Action != "allow" })
}

func isFixed(state api.FirewallStatus, r api.FirewallRule) bool {
	return slices.ContainsFunc(state.Fixed, func(f api.FixedPort) bool { return f.Is(r) })
}

// isRefused reports whether the agent does not add a rule: for a port of the server itself, for an address of IPv6 without rules
// for IPv6, or if somebody else has a rule that closes the port.
func isRefused(state api.FirewallStatus, before []api.FirewallEntry, r api.FirewallRule, same same) bool {
	switch {
	case isFixed(state, r):
		return len(same.own) == 0
	case r.From != nil && r.From.Addr().Is6() && !state.IPv6:
		return true
	case len(same.own) > 0:
		return false
	case slices.ContainsFunc(same.foreign, func(i int) bool { return before[i].Action != "allow" }):
		return true
	}
	_, certain := api.ClosedBy(before, r)
	return certain
}

// goes reports whether a rule on the server is deleted. One that somebody has changed so that it closes a port stays, and so
// does one that the server itself needs by now.
func goes(state api.FirewallStatus, e api.FirewallEntry, wanted, remove []api.FirewallRule) bool {
	if !e.Own || e.Left || e.Rule == nil || !e.Opens() || slices.ContainsFunc(wanted, e.Is) || !slices.ContainsFunc(remove, e.Is) {
		return false
	}
	i := slices.IndexFunc(state.Fixed, func(f api.FixedPort) bool { return f.Is(*e.Rule) })
	return i < 0 || e.Rule.From != nil && state.Fixed[i].Open
}

// add does what "ufw allow" does: a rule for the same connections becomes this one at its place, and otherwise it comes last.
// It leaves what somebody else has for one kind of address.
func add(state *api.FirewallStatus, r api.FirewallRule) {
	var missing []bool
	for _, ipv6 := range kindsOf(*state, r) {
		i := indexOf(state.Rules, r, ipv6)
		if i < 0 {
			missing = append(missing, ipv6)
		} else if state.Rules[i].Own || state.Rules[i].Left {
			state.Rules[i].Own, state.Rules[i].Left, state.Rules[i].Action = true, false, "allow"
		}
	}
	addLast(state, api.FirewallEntry{Own: true, Action: "allow", Rule: &r}, missing)
}

// addLast puts a rule behind all others for these kinds of addresses.
func addLast(state *api.FirewallStatus, made api.FirewallEntry, kinds []bool) {
	made.Match = &api.FirewallMatch{Ports: portsOf(*made.Rule), Proto: made.Rule.Proto, From: made.Rule.From}
	for _, ipv6 := range kinds {
		place := 1
		for _, e := range state.Rules {
			place = max(place, e.In(ipv6)+1)
		}
		if ipv6 {
			made.IPv6 = place
		} else {
			made.IPv4 = place
		}
	}
	if len(kinds) > 0 {
		state.Rules = append(state.Rules, made)
	}
}

func portsOf(r api.FirewallRule) []api.PortRange {
	number := 0
	for _, digit := range r.Port.String() {
		number = number*10 + int(digit-'0')
	}
	return []api.PortRange{{First: number, Last: number}}
}
