// Package reach works out who reaches a port of the server, before and after a change of the rules of the panel. Whoever is asked
// whether he means such a change has to read what it does, so nothing here is taken for certain that is not.
//
// It knows what api.FirewallStatus has: the rules of ufw and what happens without one. The rules of the setup for the ports of the
// server itself are not in it, only that such a port is open to everybody. As nobody knows where such a rule stands, it is taken for
// the last one, so a rule that keeps somebody out counts before it. What passes ufw by is not in it, such as
// the ports of containers.
package reach

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
)

// Outcome is what can happen to a connection. If the rules do not tell for certain, it is more than one of these.
type Outcome uint8

const (
	In      Outcome = 1 << iota
	Limited         // in, but not too often
	Out
)

// Span is a range of addresses that the rules treat alike, and what they do with them at one port, before and after a change.
type Span struct {
	IPv6          bool
	First         netip.Addr
	Before, After Outcome

	// By are the rules that can let them in afterwards, as indexes. It is empty if they get in because no rule closes the port.
	By []int
	// Against are those that can keep them out afterwards.
	Against []int

	// same is true if the same rules decide, so it stays as it is, whatever that is. For sameWay they may have another limit.
	same, sameWay bool
}

// GetsIn reports whether they get in afterwards for certain, and StaysOut the opposite.
func (s Span) GetsIn() bool   { return s.After&Out == 0 }
func (s Span) StaysOut() bool { return s.After == Out }

// Loses reports whether somebody there may get in now and not afterwards.
func (s Span) Loses() bool { return !s.sameWay && s.Before != Out && s.After&Out != 0 }

// Gains reports whether somebody there may not get in now, and may afterwards.
func (s Span) Gains() bool { return !s.sameWay && s.Before&Out != 0 && s.After != Out }

// Slows reports whether somebody there may get in as often as he likes now, and only so often afterwards.
func (s Span) Slows() bool { return !s.same && s.Before&In != 0 && s.After&Limited != 0 }

// Within reports whether a rule is for them.
func (s Span) Within(r api.FirewallRule) bool { return r.From == nil || r.From.Contains(s.First) }

// Compare returns all addresses with what happens to them at the port of a rule in two states of the firewall. Those that the
// rule is for are spans of their own.
func Compare(before, after api.FirewallStatus, port api.FirewallRule) []Span {
	return compareWith(before, after, port, nil)
}

// compareWith is Compare, and each of the networks is a span of its own as well, or several.
func compareWith(before, after api.FirewallStatus, port api.FirewallRule, networks []netip.Prefix) []Span {
	var own []api.FirewallEntry
	for _, network := range networks {
		own = append(own, api.FirewallEntry{Match: &api.FirewallMatch{From: &network}})
	}
	var spans []Span
	for _, ipv6 := range []bool{false, true} {
		for _, first := range cuts(ipv6, port, before.Rules, after.Rules, own) {
			was, is := decide(before, port, ipv6, first), decide(after, port, ipv6, first)
			spans = append(spans, Span{IPv6: ipv6, First: first, Before: was.can, After: is.can, By: is.by, Against: is.against, same: was.trace == is.trace,
				sameWay: strings.ReplaceAll(was.trace, "limit ", "allow ") == strings.ReplaceAll(is.trace, "limit ", "allow ")})
		}
	}
	return spans
}

// cuts returns the first address of each range between the networks that the rules name.
func cuts(ipv6 bool, port api.FirewallRule, all ...[]api.FirewallEntry) []netip.Addr {
	first := netip.IPv4Unspecified()
	if ipv6 {
		first = netip.IPv6Unspecified()
	}
	starts := []netip.Addr{first}
	add := func(network *netip.Prefix) {
		if network == nil || network.Addr().Is6() != ipv6 {
			return
		}
		starts = append(starts, network.Masked().Addr())
		if after := last(*network).Next(); after.IsValid() {
			starts = append(starts, after)
		}
	}
	add(port.From)
	for _, rules := range all {
		for _, e := range rules {
			if about := cmp.Or(e.Match, e.Unclear); about != nil {
				add(about.From)
			}
		}
	}
	slices.SortFunc(starts, netip.Addr.Compare)
	return slices.Compact(starts)
}

// last returns the last address of a network.
func last(network netip.Prefix) netip.Addr {
	address := network.Masked().Addr().AsSlice()
	for bit := network.Bits(); bit < len(address)*8; bit++ {
		address[bit/8] |= 0x80 >> (bit % 8)
	}
	end, _ := netip.AddrFromSlice(address)
	return end
}

// verdict is what can happen to a connection.
type verdict struct {
	can         Outcome
	trace       string // names all that decides about it
	by, against []int
}

func (v *verdict) take(i int, e api.FirewallEntry) {
	switch e.Action {
	case "allow":
		v.can, v.by = v.can|In, append(v.by, i)
	case "limit":
		v.can, v.by = v.can|Limited, append(v.by, i)
	default:
		v.can, v.against = v.can|Out, append(v.against, i)
	}
	v.trace += fmt.Sprintf("%s %s %+v %+v|", e.Action, e.Text, e.Match, e.Unclear)
}

func decide(state api.FirewallStatus, port api.FirewallRule, ipv6 bool, from netip.Addr) (is verdict) {
	switch {
	case !state.Installed || !state.Active:
		return verdict{can: In, trace: "off"}
	case ipv6 && !state.IPv6:
		return verdict{can: Out, trace: "no IPv6"} // see api.FirewallStatus
	}
	var order []int
	for i, e := range state.Rules {
		if about := cmp.Or(e.Match, e.Unclear); about == nil || !isAbout(*about, port, from) {
			continue
		}
		switch {
		case e.In(ipv6) > 0:
			order = append(order, i)
		case e.IPv4 == 0 && e.IPv6 == 0: // nobody knows where it is, nor whether it is for this kind of address
			is.take(i, e)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(state.Rules[a].In(ipv6), state.Rules[b].In(ipv6)) })
	for _, i := range order {
		if is.take(i, state.Rules[i]); state.Rules[i].Match != nil {
			return is // the first one counts
		}
	}
	incoming := incomingAt(state, port)
	switch incoming {
	case "deny", "reject":
		is.can |= Out
	case "allow":
		is.can |= In
	default:
		is.can |= In | Out
	}
	is.trace += incoming
	return is
}

// incomingAt returns what happens at a port without any of the rules in a state. The setup has opened those of the server itself.
func incomingAt(state api.FirewallStatus, port api.FirewallRule) string {
	if slices.ContainsFunc(state.Fixed, func(f api.FixedPort) bool { return f.Is(port) && f.Open }) {
		return "allow"
	}
	return state.Incoming
}

func isAbout(m api.FirewallMatch, port api.FirewallRule, from netip.Addr) bool {
	if m.Proto != "" && m.Proto != port.Proto || m.From != nil && !m.From.Contains(from) {
		return false
	}
	number, err := strconv.Atoi(port.Port.String())
	return err == nil && (len(m.Ports) == 0 || slices.ContainsFunc(m.Ports, func(r api.PortRange) bool { return r.First <= number && number <= r.Last }))
}
