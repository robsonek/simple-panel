package api

import (
	"errors"
	"net/netip"
	"slices"

	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// OpFirewallApply takes a FirewallApply.
	OpFirewallApply = "firewall.apply"

	// OpFirewallStatus takes an empty object and returns a FirewallStatus.
	OpFirewallStatus = "firewall.status"
)

const (
	MaxFirewallRules = 100
	MaxFirewallNote  = 100 // characters
)

// FirewallApply has the whole list of the panel. The firewall has these rules afterwards, those of the setup and no others.
type FirewallApply struct {
	Rules []FirewallRule

	// SSH is who reaches it afterwards, or nil to leave that as it is: only the server knows it, so a panel that was installed again
	// does not open it to everybody.
	SSH *FirewallSSH

	// Others are the rules of somebody else that go, as FirewallStatus names them. If there is another one by then, nothing is done: nobody
	// was asked about it. It must be there even if it is empty.
	Others []string
}

// FirewallSSH says who reaches SSH, at each port of the SSH server.
type FirewallSSH struct {
	From []netip.Prefix // or everybody, if it is empty. It must be there
}

// Check returns what is wrong with it, or nil.
func (s FirewallSSH) Check() error {
	if s.From == nil {
		return errors.New("it is missing who reaches SSH")
	}
	return CheckFirewallNetworks(s.From)
}

// CheckFirewallNetworks returns what is wrong with a list of addresses that reach a port, or nil. It has to be in its shortest form: only
// then can somebody tell from two lists who comes and who goes.
func CheckFirewallNetworks(networks []netip.Prefix) error {
	if len(networks) > MaxFirewallRules {
		return ident.Rule("a port can be open to at most %d addresses and networks", MaxFirewallRules)
	}
	for _, network := range networks {
		if err := ident.CheckNetwork(network); err != nil {
			return err
		}
	}
	if ident.CoveredFamily(networks) != "" {
		return ident.ErrEverybody
	}
	if !slices.Equal(ident.Shortest(networks), networks) {
		return errors.New("a list of addresses is not in its shortest form")
	}
	return nil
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
	Refuses   bool // whatever no rule lets in
	IPv6      bool // it has rules for IPv6; without them nobody gets in that way

	SSH []netip.Prefix // who reaches SSH, or everybody if there is none

	// Databases is who reaches the port of MariaDB, and nobody if there is none. DatabaseSites have a database that is open to somebody.
	Databases     []netip.Prefix
	DatabaseSites []ident.Domain
	// PostgresPorts are those of the PostgreSQL of each site, whether it is open or not. No rule of the list can be about one.
	PostgresPorts []string
	Postgres      []OpenPostgres // those that are open to somebody

	Fixed  []FixedPort
	Rules  []FirewallRule  // those of the list of the panel that are there, also if the present panel does not know them
	Others []FirewallOther // which go with the next change

	// Unsure are the ports of SSH, of the websites and of the list, such as "3000/tcp", of which another rule lets in others or keeps out a
	// whole entry of their list.
	Unsure []string

	// Differs are rules that only the files of ufw have or only the kernel, after a change that has failed halfway.
	Differs []string

	Services []Service
}

// Purposes of a FixedPort: that of the SSH server, and those of the servers of databases, each of which is only there while a database is open to somebody.
const (
	SSHPurpose       = "SSH"
	DatabasesPurpose = "Databases"
)

// FixedPort is a port that this server itself uses.
type FixedPort struct {
	Port, Proto, Purpose string
	Open                 bool // there are its rules
}

// OpenPostgres is the PostgreSQL of a site that somebody reaches from other addresses. Its port is one of FirewallStatus.Fixed.
type OpenPostgres struct {
	Port string
	Site ident.Domain
	From []netip.Prefix
}

// Is reports whether a rule is about this port.
func (f FixedPort) Is(r FirewallRule) bool { return f.Port == r.Port.String() && f.Proto == r.Proto }

// FirewallOther is a rule that the panel does not want.
type FirewallOther struct {
	Text   string // as somebody can give it to ufw
	Closes bool   // it keeps somebody out, or whoever connects often, who may get in without it
}

// Service is a program that listens on a port.
type Service struct {
	Port, Proto string
	Program     string // "" if it is not known
	Local       bool   // it only listens for programs on this server
}
