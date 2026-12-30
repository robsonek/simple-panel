package api

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"

	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// OpFirewallApply takes a FirewallApply. It only ever adds and removes rules that
	// it has made itself, and refuses the ports of the setup.
	OpFirewallApply = "firewall.apply"

	// OpFirewallSSH takes a FirewallSSH.
	OpFirewallSSH = "firewall.ssh"

	// OpFirewallStatus takes an empty object and returns a FirewallStatus.
	OpFirewallStatus = "firewall.status"
)

const (
	MaxFirewallRules = 100
	MaxFirewallNote  = 100 // characters

	// MaxSSHAddresses is the most that a FirewallSSH can have in From: each is a rule, and a call of ufw.
	MaxSSHAddresses = 100
)

// SSHPurpose is the purpose of a FixedPort of the SSH server.
const SSHPurpose = "SSH"

// FirewallSSH says who can reach the SSH server, at all of its ports. The panel does not keep that: the server alone knows it.
// The rules that say it are those that are about nothing but ports of SSH, whoever has made them. Package reach works out what
// becomes of them, for the question of the panel and for the agent.
type FirewallSSH struct {
	Everybody bool           `json:",omitempty"` // or else only From
	From      []netip.Prefix `json:",omitempty"`

	// Ports are those that the question was about. If sshd has others by now, nothing is changed.
	Ports []string

	// Others are the rules, as ufw writes them, that go although neither the panel nor the setup has made them. If another one
	// would have to go as well, nothing is changed.
	Others []string `json:",omitempty"`

	// Opens says that somebody has confirmed that more get in than now. Otherwise nothing is changed if that is so.
	Opens bool `json:",omitempty"`
}

// Check returns what is wrong with it by itself, or nil.
func (s FirewallSSH) Check() error {
	switch {
	case s.Everybody != (len(s.From) == 0): // a request that lacks something must never open SSH
		return errors.New("say either that everybody can reach SSH, or which addresses")
	case len(s.Ports) == 0:
		return errors.New("it is missing which ports this is about")
	}
	return CheckSSHAddresses(s.From)
}

// CheckSSHAddresses checks the only addresses that are to reach SSH.
func CheckSSHAddresses(networks []netip.Prefix) error {
	if len(networks) > MaxSSHAddresses {
		return fmt.Errorf("SSH can be open to at most %d addresses and networks", MaxSSHAddresses)
	}
	for i, network := range networks {
		if err := ident.CheckNetwork(network); err != nil {
			return err
		}
		if slices.Contains(networks[:i], network) {
			return errors.New("an address is there twice")
		}
	}
	if family := ident.CoveredFamily(networks); family != "" {
		return fmt.Errorf("this is everybody with an %s address. Let everybody in instead", family)
	}
	return nil
}

// FirewallApply has all rules that the panel wants besides those of the setup. The server can
// have others that the panel has made and does not know any more, for example from before it was
// installed again. Those stay unless Remove names them.
type FirewallApply struct {
	Rules []FirewallRule

	// Remove has rules that go, if they are there. It must be there even if it is empty: a
	// request without it is refused.
	Remove []FirewallRule

	// Kept has those of Rules that the server had when somebody asked for this, or that it refuses. Nobody has confirmed that
	// they open a port or lose a limit, so one that is not there any more as it should be is left, and the operation ends with an
	// error. It also has those of Remove of which nobody has confirmed that a limit goes with them: if somebody has limited one
	// since, and others would get in without the limit, it stays in the same way.
	Kept []FirewallRule
}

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
	IPv6      bool   // it has rules for IPv6; without them nobody gets in that way
	Fixed     []FixedPort
	Rules     []FirewallEntry // all others, in their order

	// SSH are the rules that are about nothing but the present ports of SSH. Those that neither the setup nor OpFirewallSSH has
	// made are among Rules as well.
	SSH []FirewallEntry

	// Unfinished: a change was cut off or has failed, so the kernel may have other rules than these, or more may get in than
	// somebody wanted. The agent puts it right when it starts.
	Unfinished bool
	Services   []Service
}

// FixedPort is a port that the setup opens and the panel does not touch.
type FixedPort struct {
	Port, Proto, Purpose string
	Open                 bool   // for everybody
	Only                 string // "IPv4" or "IPv6" if only those get in, because there is no rule for the others
	Unclear              string // a rule that may keep connections out although it is Open
	Limited              string // says for whom the owner has opened it, if not for everybody
	Closed               string // the rule that closes it, or the half that Only leaves out
	Alone                bool   // it is of an SSH server that the setup leaves as it is; only set with Only
}

// Is reports whether a rule is about this port.
func (f FixedPort) Is(r FirewallRule) bool { return f.Port == r.Port.String() && f.Proto == r.Proto }

// FirewallEntry is a rule as it is on the server.
type FirewallEntry struct {
	Text   string // as ufw writes it, without the comment
	Own    bool   // made by OpFirewallApply
	Setup  bool   // made by the setup for a port of SSH, or by OpFirewallSSH
	Left   bool   // the same, for a port that SSH has left; the next setup removes it
	Action string // "allow", "limit", "deny" or "reject"

	// Match is about which connections to this server the rule is, exactly. It is nil
	// if the panel cannot tell, for example because of an interface. Unclear is then
	// what the rule is about at most, and nil for one in the other direction.
	Match, Unclear *FirewallMatch

	// The places of the rule among those for IPv4 and for IPv6, from 1 on, in which order
	// they count, and 0 where it is not. Without either, nobody knows for whom it is. A
	// rule that names no address is in both, and somebody can delete one half of it by its
	// number. Only is then the kind of address that is left.
	IPv4, IPv6 int
	Only       string // "IPv4", "IPv6" or ""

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

// Covers reports whether the rule is about every connection that r is about, if it is
// for that kind of address at all, see In.
func (e FirewallEntry) Covers(r FirewallRule) bool { return e.Match != nil && e.mayCover(r) }

// mayCover is Covers for a rule that may be about fewer connections.
func (e FirewallEntry) mayCover(r FirewallRule) bool {
	m := cmp.Or(e.Match, e.Unclear)
	if m == nil || m.Proto != "" && m.Proto != r.Proto {
		return false
	}
	if m.From != nil && (r.From == nil || m.From.Bits() > r.From.Bits() || !m.From.Contains(r.From.Addr())) {
		return false
	}
	return m.hasPort(r)
}

func (m FirewallMatch) hasPort(r FirewallRule) bool {
	port, err := strconv.Atoi(r.Port.String())
	return err == nil && (len(m.Ports) == 0 || slices.ContainsFunc(m.Ports, func(p PortRange) bool { return p.First <= port && port <= p.Last }))
}

// Overlaps reports whether there can be connections that the rule and r are both about.
func (e FirewallEntry) Overlaps(r FirewallRule) bool {
	m := cmp.Or(e.Match, e.Unclear)
	if m == nil || m.Proto != "" && m.Proto != r.Proto || m.From != nil && r.From != nil && !m.From.Overlaps(*r.From) {
		return false
	}
	return m.hasPort(r)
}

// In returns the place of the rule among those for a kind of address, see IPv4.
func (e FirewallEntry) In(ipv6 bool) int {
	if ipv6 {
		return e.IPv6
	}
	return e.IPv4
}

// AddressKind returns "IPv4" or "IPv6".
func AddressKind(ipv6 bool) string {
	if ipv6 {
		return "IPv6"
	}
	return "IPv4"
}

// Families returns for which kinds of addresses the rule is: false for IPv4, true for IPv6.
func (r FirewallRule) Families() []bool {
	if r.From == nil {
		return []bool{false, true}
	}
	return []bool{r.From.Addr().Is6()}
}

// ClosedBy returns the index of a rule that keeps connections of r out although r would
// let them in, or -1. The first rule about a connection counts, and a new one comes last.
// It is only certain if the panel can interpret all the rules that matter. A rule that is
// there for one kind of address only closes the port for that one.
func ClosedBy(entries []FirewallEntry, r FirewallRule) (index int, certain bool) {
	index = -1
	for _, ipv6 := range r.Families() {
		switch i, sure := ClosedIn(entries, r, ipv6); {
		case i < 0:
		case sure:
			return i, true
		case index < 0:
			index = i
		}
	}
	return index, false
}

// ClosedIn is ClosedBy for one kind of address.
func ClosedIn(entries []FirewallEntry, r FirewallRule, ipv6 bool) (index int, certain bool) {
	index = -1
	doubt := false
	var order []int
	for i, e := range entries {
		switch {
		case !e.mayCover(r):
		case e.In(ipv6) > 0:
			order = append(order, i)
		case e.IPv4 == 0 && e.IPv6 == 0: // it may be anywhere
			if e.Opens() {
				doubt = true
			} else if index < 0 {
				index = i
			}
		}
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(entries[a].In(ipv6), entries[b].In(ipv6)) })
	for _, i := range order {
		switch e := entries[i]; {
		case e.Opens() && e.Covers(r):
			return index, false // what comes later does not count
		case e.Opens(): // some get in
			doubt = true
		case e.Covers(r):
			return i, !doubt
		case index < 0:
			index = i
		}
	}
	return index, false
}

// Service is a program that listens on a port.
type Service struct {
	Port, Proto string
	Program     string // "" if it is not known
	Local       bool   // it only listens for programs on this server
}
