package api

import (
	"errors"
	"net/netip"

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
	Rules     []FirewallEntry // all others
	Services  []Service
}

// FixedPort is a port that the setup opens and the panel does not touch.
type FixedPort struct {
	Port, Proto, Purpose string
	Open                 bool // for everybody
}

// FirewallEntry is a rule that the setup has not made.
type FirewallEntry struct {
	Text   string // as ufw writes it
	Own    bool   // made by OpFirewallApply
	Action string // "allow", "limit", "deny" or "reject"
	// Rule is nil if the rule cannot be expressed as one.
	Rule *FirewallRule
}

// Service is a program that listens on a port.
type Service struct {
	Port, Proto string
	Program     string // "" if it is not known
	Local       bool   // it only listens for programs on this server
}
