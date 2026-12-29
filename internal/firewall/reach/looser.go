package reach

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
)

// Looser reports whether somebody whom a rule is for may get in more freely at its port after a change than before it: he gets in
// and did not, or is not limited any more. That is so as well if it cannot be told. Somebody at an interface that a rule names is
// there both times, so it does not count that nobody knows who that is.
//
// A firewall that is off, or lets in what no rule is about, is also looked at as if it were on and refused that, because the rules
// stay when that is over.
func Looser(before, after api.FirewallStatus, rule api.FirewallRule) bool {
	if looserNow(before, after, rule) {
		return true
	}
	if !before.Installed || before.Active && (before.Incoming == "deny" || before.Incoming == "reject") {
		return false
	}
	before.Active, before.Incoming, after.Active, after.Incoming = true, "deny", true, "deny"
	return looserNow(before, after, rule)
}

func looserNow(before, after api.FirewallStatus, rule api.FirewallRule) bool {
	return slices.ContainsFunc(Compare(before, after, rule), func(s Span) bool {
		return !s.same && s.Within(rule) && isLooser(before, after, rule, s)
	})
}

// maxOpen is for how many rules isLooser tries both, that a connection is one of theirs and that it is none.
const maxOpen = 8

func isLooser(before, after api.FirewallStatus, port api.FirewallRule, s Span) bool {
	was, placed := candidates(before, port, s.IPv6, s.First)
	is, placedToo := candidates(after, port, s.IPv6, s.First)
	if onlyLetIn(was, is) {
		return false
	}
	var open []string // the rules that only perhaps are about somebody there
	for _, e := range slices.Concat(was, is) {
		if name := nameOf(e); e.Match == nil && !slices.Contains(open, name) {
			open = append(open, name)
		}
	}
	if !placed || !placedToo || len(open) > maxOpen {
		return freest(s.After) > strictest(s.Before)
	}
	for _, refuses := range []bool{false, true} { // which only counts if the policy is not known
		for theirs := range 1 << len(open) {
			isTheirs := func(e api.FirewallEntry) bool {
				return e.Match != nil || theirs&(1<<slices.Index(open, nameOf(e))) != 0
			}
			if first(after, s.IPv6, is, port, isTheirs, refuses) > first(before, s.IPv6, was, port, isTheirs, refuses) {
				return true
			}
		}
	}
	return false
}

// onlyLetIn reports whether the difference between two lists of rules is that some are gone which let somebody in without a limit.
// Wherever they were, nobody gets in more freely without them.
func onlyLetIn(was, is []api.FirewallEntry) bool {
	left := 0
	for _, e := range was {
		if left < len(is) && nameOf(is[left]) == nameOf(e) {
			left++
		} else if e.Action != "allow" {
			return false
		}
	}
	return left == len(is)
}

// candidates returns the rules that can be about connections from an address, in their order. placed is false if nobody knows where
// one of them is, and then that comes first.
func candidates(state api.FirewallStatus, port api.FirewallRule, ipv6 bool, from netip.Addr) (rules []api.FirewallEntry, placed bool) {
	placed = true
	for _, e := range state.Rules {
		if about := cmp.Or(e.Match, e.Unclear); about == nil || !isAbout(*about, port, from) {
			continue
		}
		if e.IPv4 == 0 && e.IPv6 == 0 {
			rules, placed = append(rules, e), false
		} else if e.In(ipv6) > 0 {
			rules = append(rules, e)
		}
	}
	slices.SortStableFunc(rules, func(a, b api.FirewallEntry) int { return cmp.Compare(a.In(ipv6), b.In(ipv6)) })
	return rules, placed
}

// nameOf tells the rules of a firewall apart, and one that a change has made another one.
func nameOf(e api.FirewallEntry) string {
	return fmt.Sprint(e.Action, " ", e.Text, " ", e.IPv4, " ", e.IPv6)
}

// How freely somebody gets in.
const (
	refused = iota
	limited
	free
)

func strictest(can Outcome) int {
	switch {
	case can&Out != 0:
		return refused
	case can&Limited != 0:
		return limited
	}
	return free
}

func freest(can Outcome) int {
	switch {
	case can&In != 0:
		return free
	case can&Limited != 0:
		return limited
	}
	return refused
}

// first returns what happens to a connection for which it is known whose it is.
func first(state api.FirewallStatus, ipv6 bool, rules []api.FirewallEntry, port api.FirewallRule, isTheirs func(api.FirewallEntry) bool, refuses bool) int {
	switch {
	case !state.Installed || !state.Active:
		return free
	case ipv6 && !state.IPv6:
		return refused
	}
	for _, e := range rules {
		if !isTheirs(e) {
			continue
		}
		switch e.Action {
		case "allow":
			return free
		case "limit":
			return limited
		}
		return refused
	}
	switch incoming := incomingAt(state, port); incoming {
	case "allow":
		return free
	case "deny", "reject":
		return refused
	}
	if refuses {
		return refused
	}
	return free
}
