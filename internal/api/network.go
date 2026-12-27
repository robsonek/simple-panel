package api

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/robsonek/simple-panel/internal/ident"
)

// MaxNetworkExceptions is how many exceptions the network of a site can have, of both kinds together.
const MaxNetworkExceptions = 20

// NetworkSpec is what a site reaches besides the internet. One from before there was a choice has none of it, and is open:
// it reaches everything.
type NetworkSpec struct {
	// Closed: of this server the site only reaches its database, the websites and names, and nothing of private networks but
	// names. What follows are the exceptions, which an open site does not have.
	Closed bool
	// Ports of this server, for TCP and UDP.
	Ports []ident.Port `json:",omitempty"`
	// Networks never open this server itself, also if one of its addresses is in them.
	Networks []NetworkAccess `json:",omitempty"`
}

// NetworkAccess is an exception for a private network.
type NetworkAccess struct {
	Network netip.Prefix
	Port    *ident.Port `json:",omitempty"` // for TCP and UDP; without it, everything is open there
}

// Text names an exception for people.
func (n NetworkAccess) Text() string {
	network := n.Network.String()
	if n.Network.IsSingleIP() {
		network = n.Network.Addr().String()
	}
	if n.Port == nil {
		return network
	}
	return network + " port " + n.Port.String()
}

// Texts names all exceptions for people.
func (s NetworkSpec) Texts() (texts []string) {
	for _, port := range s.Ports {
		texts = append(texts, "port "+port.String()+" of this server")
	}
	for _, access := range s.Networks {
		texts = append(texts, access.Text())
	}
	return texts
}

// openable are the networks that a closed site does not reach and that an exception can open. The others are this server
// itself, link-local ones, at which clouds hand out secrets, and what no program connects to.
var openable = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fec0::/10"),
}

// Check returns the first thing that is wrong, or nil.
func (s NetworkSpec) Check() error {
	if !s.Closed && len(s.Ports)+len(s.Networks) > 0 {
		return errors.New("a site whose network is open reaches everything, so it has no exceptions")
	}
	if len(s.Ports)+len(s.Networks) > MaxNetworkExceptions {
		return fmt.Errorf("the network of a site can have at most %d exceptions", MaxNetworkExceptions)
	}
	for i, port := range s.Ports {
		if slices.Contains(s.Ports[:i], port) {
			return fmt.Errorf("port %s of this server is given twice", port)
		}
	}
	for i, access := range s.Networks {
		if err := access.Check(); err != nil {
			return err
		}
		if slices.ContainsFunc(s.Networks[:i], func(other NetworkAccess) bool { return other.Text() == access.Text() }) {
			return fmt.Errorf("%s is given twice", access.Text())
		}
	}
	return nil
}

// Check returns what is wrong with an exception by itself, or nil.
func (n NetworkAccess) Check() error {
	if err := ident.CheckNetwork(n.Network); err != nil {
		return err
	}
	address := n.Network.Addr()
	switch {
	case address.IsLoopback() || address.IsUnspecified():
		return fmt.Errorf("%s is this server itself: allow a port of this server instead", n.Network)
	// A larger network can contain such an address, which the rules refuse nevertheless.
	case address.IsLinkLocalUnicast() || n.Network.IsSingleIP() && slices.Contains(ident.Metadata, address):
		return fmt.Errorf("%s cannot be allowed: at such addresses, clouds hand out the secrets of the server", n.Network)
	case n.Network.IsSingleIP() && address == ident.AzurePlatform:
		return fmt.Errorf("%s cannot be allowed: there, Azure tells this server what to do. A site only reaches the name server at this address", address)
	case !slices.ContainsFunc(openable, func(whole netip.Prefix) bool { return whole.Bits() <= n.Network.Bits() && whole.Contains(address) }):
		return fmt.Errorf("%s is not within a private network, such as 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10 or fc00::/7. What is in the internet, a site reaches without an exception", n.Network)
	}
	return nil
}
