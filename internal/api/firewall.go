package api

import (
	"cmp"
	"errors"
	"net/netip"
	"slices"
	"strconv"

	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// OpFirewallApply takes a FirewallApply. It only ever adds and removes rules that
	// it has made itself, and refuses the ports of the setup.
	OpFirewallApply = "firewall.apply"

	// OpFirewallStatus takes an empty object and returns a FirewallStatus.
	OpFirewallStatus = "firewall.status"
)

const (
	MaxFirewallRules = 100
	MaxFirewallNote  = 100 // characters
)

// FirewallApply has all rules that the panel wants besides those of the setup.
type FirewallApply struct{ Rules []FirewallRule }

// FirewallRule lets connections in.
type FirewallRule struct {
	Port  ident.Port
	Proto string        // "tcp" or "udp"
	From  *netip.Prefix // nil lets everybody in
	Note  string        // for people, may be empty
}

// Same reports whether both rules are about the same connections.
func (r FirewallRule) Same(other FirewallRule) bool {
	if r.Port != other.Port || r.Proto != other.Proto || (r.From == nil) != (other.From == nil) {
		return false
	}
	return r.From == nil || *r.From == *other.From
}

// Check returns what is wrong with a rule by itself, or nil.
func (r FirewallRule) Check() error {
	if r.Proto != "tcp" && r.Proto != "udp" {
		return errors.New("the protocol must be tcp or udp")
	}
	if r.From != nil {
		if err := ident.CheckNetwork(*r.From); err != nil {
			return err
		}
	}
	return ident.CheckLine("note", r.Note, MaxFirewallNote)
}

// FirewallStatus is the firewall as it is on the server.
type FirewallStatus struct {
	Installed bool
	Active    bool
	Incoming  string // what happens without a rule: "deny", "reject" or "allow"
	Fixed     []FixedPort
	Rules     []FirewallEntry // all others, in their order
	Services  []Service
}

// FixedPort is a port that the setup opens and the panel does not touch.
type FixedPort struct {
	Port, Proto, Purpose string
	Open                 bool   // for everybody
	Unclear              string // a rule that may keep connections out, see ClosedBy
}

// Is reports whether a rule is about this port.
func (f FixedPort) Is(r FirewallRule) bool { return f.Port == r.Port.String() && f.Proto == r.Proto }

// FirewallEntry is a rule as it is on the server.
type FirewallEntry struct {
	Text   string // as ufw writes it, without the comment
	Own    bool   // made by OpFirewallApply
	Action string // "allow", "limit", "deny" or "reject"

	// Match is about which connections to this server the rule is, exactly. It is nil
	// if the panel cannot tell, for example because of an interface. Unclear is then
	// what the rule is about at most, and nil for one in the other direction.
	Match, Unclear *FirewallMatch

	// IPv6 means that the rule is only for IPv6, whatever Match says. The place of
	// such a rule among the others is not known.
	IPv6 bool

	// Rule is what the panel would call this rule, or nil if it has none like it.
	Rule *FirewallRule
}

// FirewallMatch is a set of connections.
type FirewallMatch struct {
	Ports []PortRange   // empty for every port
	Proto string        // "" for every protocol
	From  *netip.Prefix // nil for everybody
}

// PortRange has all ports from First to Last.
type PortRange struct{ First, Last int }

// Is reports whether ufw takes a rule of the panel for this one.
func (e FirewallEntry) Is(r FirewallRule) bool { return e.Rule != nil && e.Rule.Same(r) }

// Opens reports whether the rule lets connections in.
func (e FirewallEntry) Opens() bool { return e.Action == "allow" || e.Action == "limit" }

// Covers reports whether the rule is about every connection that r is about.
func (e FirewallEntry) Covers(r FirewallRule) bool {
	return e.Match != nil && !(e.IPv6 && r.From == nil) && e.mayCover(r)
}

// mayCover is Covers for a rule that may be about fewer connections.
func (e FirewallEntry) mayCover(r FirewallRule) bool {
	m := cmp.Or(e.Match, e.Unclear)
	if m == nil || m.Proto != "" && m.Proto != r.Proto || e.IPv6 && r.From != nil && r.From.Addr().Is4() {
		return false
	}
	if m.From != nil && (r.From == nil || m.From.Bits() > r.From.Bits() || !m.From.Contains(r.From.Addr())) {
		return false
	}
	port, err := strconv.Atoi(r.Port.String())
	return err == nil && (len(m.Ports) == 0 || slices.ContainsFunc(m.Ports, func(p PortRange) bool { return p.First <= port && port <= p.Last }))
}

// ClosedBy returns the index of a rule that keeps the connections of r out although
// r would let them in, or -1. The first rule about a connection counts, and a new one
// comes last. It is only certain if the panel can interpret all the rules that
// matter and knows their order, which it does not for those about IPv6.
func ClosedBy(entries []FirewallEntry, r FirewallRule) (index int, certain bool) {
	index = -1
	opened, doubt := false, r.From != nil && r.From.Addr().Is6()
	for i, e := range entries {
		switch {
		case !e.mayCover(r):
		case e.Opens() && e.Covers(r):
			opened = true
		case e.Opens(): // some get in, if it comes first
			doubt = doubt || !certain || e.IPv6
		case opened && !e.IPv6: // it comes too late
		case e.Covers(r) && !opened && !certain:
			index, certain = i, true
		case index < 0:
			index = i
		}
	}
	return index, certain && !doubt
}

// Service is a program that listens on a port.
type Service struct {
	Port, Proto string
	Program     string // "" if it is not known
	Local       bool   // it only listens for programs on this server
}
