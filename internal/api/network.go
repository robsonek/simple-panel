package api

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations that only look at what sites reach in the network. It is changed like everything else of a site, with
// OpSiteApply.
const (
	// OpSiteNetwork takes a NetworkQuery and returns a SiteNetwork. testdata/site-network.json has an example.
	OpSiteNetwork = "site.network"

	// OpBackupNetwork takes a SiteRestore and returns a BackupNetwork: what the site would reach if this backup was
	// brought back. It reads the backup where it is, which can take up to BackupNetworkWait for a remote one.
	OpBackupNetwork = "backup.network"
)

// NetworkDropIn is the name of the files that keep a closed site from starting without the rules. The user of the site does not
// get to read that one is missing or was changed.
const NetworkDropIn = "simple-panel-network.conf"

// BackupNetworkWait is after how long OpBackupNetwork gives up.
const BackupNetworkWait = time.Minute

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

// NetworkQuery asks about the network of one site.
type NetworkQuery struct {
	Site ident.Domain
	// Ports of this server that SiteNetwork.Ports has to tell about besides those of the exceptions, such as one that
	// somebody wants to allow. At most MaxNetworkExceptions.
	Ports []ident.Port `json:",omitempty"`
}

func (q NetworkQuery) Check() error {
	if len(q.Ports) > MaxNetworkExceptions {
		return fmt.Errorf("at most %d ports can be asked about at once", MaxNetworkExceptions)
	}
	return nil
}

// Values of SiteNetwork.Rules.
const (
	NetworkRulesLoaded  = "loaded"
	NetworkRulesMissing = "missing" // a closed site is open until they are there again, which the agent sees to
	NetworkRulesUnknown = "unknown"
)

// SiteNetwork is what a site reaches, and what it has tried.
//
// Whoever is in the site writes the notes in it, by connecting to whatever he wants to have there. So a page never
// ticks a box because of a note, says next to each what listens there, and has a button for it only with Offer.
type SiteNetwork struct {
	// Network is what counts on the server. The settings of the panel can already be others.
	Network NetworkSpec
	Rules   string // one of those above
	Problem string `json:",omitempty"` // why they are missing or it is not known, for people

	// Since is when the kernel began to take notes, mostly at the start of the server: it forgets all of them with a
	// restart. What the site has done before is not in them. Zero if that is not known.
	Since time.Time
	// Reached is what an open site has reached and a closed one would be refused, for NetworkReachedFor. A site that was
	// closed meanwhile still has it.
	Reached NetworkNotes
	// Refused is what a closed site was refused, for NetworkRefusedFor. Addresses at which clouds hand out secrets are
	// not in it, and neither are pings.
	Refused NetworkNotes

	// Ports tells about those of the exceptions and those that were asked for, each once, in ascending order.
	Ports []NetworkPort
	// Unknown is what could not be found out about ports of this server, each as a sentence for people. No note about
	// this server has Offer then.
	Unknown []string `json:",omitempty"`
}

// How long a note stays. It is not renewed: what goes on is noted again afterwards.
const (
	NetworkReachedFor = 30 * 24 * time.Hour
	NetworkRefusedFor = 7 * 24 * time.Hour
)

// MaxNetworkNotes is how many notes each list has at most.
const MaxNetworkNotes = 100

// NetworkNotes are lists with the newest note first.
//
// A site can add 20 notes about this server and 20 about networks at once, then one of each kind every hour. Full says
// that it has used all that up at some time, so that others may be missing: somebody may be looking around in the site.
type NetworkNotes struct {
	Here     []NetworkNote `json:",omitempty"` // about ports of this server
	HereFull bool          `json:",omitempty"`
	Away     []NetworkNote `json:",omitempty"` // about addresses in private networks
	AwayFull bool          `json:",omitempty"`
	// Helpers are ports of this server that the kernel gives to programs which ask for any. Most of them are helpers of
	// the site itself, such as a browser, each time at another port. No exception is possible for them. In Reached, they
	// have room of their own, five at once, and in Refused they share that of Here.
	Helpers     []NetworkNote `json:",omitempty"`
	HelpersFull bool          `json:",omitempty"`
	// More is how many notes were left out of the three lists, because of MaxNetworkNotes.
	More int `json:",omitempty"`
}

// NetworkNote is something that a site has reached or was refused.
type NetworkNote struct {
	First time.Time // it may have happened many times since
	// Address is nil for this server: the port counts there, at whichever of its addresses.
	Address   *netip.Addr `json:",omitempty"`
	Port      *ident.Port `json:",omitempty"` // nil for a ping
	Protocols []string    // some of "tcp", "udp" and "icmp" (a ping), in this order
	Use       *NetworkUse `json:",omitempty"` // of a port of this server
	// Allowed: a closed site with the exceptions of this one reaches it, so nothing has to be done. An exception came
	// after the note, or it is the application of the site itself.
	Allowed bool `json:",omitempty"`
	// Offer: a button may allow it. Whatever else an owner wants to allow, he types himself: what belongs to the panel, SSH
	// or another site, a whole address, and what cannot be allowed at all.
	Offer bool `json:",omitempty"`
}

// NetworkPort tells about a port of this server.
type NetworkPort struct {
	Port ident.Port
	Use  NetworkUse
}

// NetworkUse is what a port of this server is there for today. When a note was taken, that could be something else.
type NetworkUse struct {
	Panel bool `json:",omitempty"` // the port of the panel
	SSH   bool `json:",omitempty"` // sshd listens there or will
	// TargetOf are the sites that forward their requests there, so it is their application. Whoever reaches it directly
	// is past the password and the other rules of such a site.
	TargetOf []ident.Domain `json:",omitempty"`
	// Listeners has whoever listens there, for TCP or UDP, each once. Without any, the panel sees none: a container
	// whose port only the firewall forwards is not seen.
	Listeners []NetworkListener `json:",omitempty"`
	// More: TargetOf or Listeners were cut after MaxNetworkUses.
	More bool `json:",omitempty"`
}

// MaxNetworkUses is how many sites and how many listeners a NetworkUse names.
const MaxNetworkUses = 10

// NetworkListener is a program that waits for connections. One of the first three says what it is, if any does.
type NetworkListener struct {
	Site      *ident.Domain `json:",omitempty"` // it runs as the user of this site
	Container bool          `json:",omitempty"` // it forwards to a container of Docker
	Service   string        `json:",omitempty"` // of systemd, without its ending: "postfix", "redis-server"
	Program   string        `json:",omitempty"` // the name of the process, not for a site: that could choose it
}

// BackupNetwork is what a site reaches according to a backup.
type BackupNetwork struct {
	Network NetworkSpec
	// Ports tells for each exception for a port what is there on this server today. The backup may be from another one.
	Ports   []NetworkPort
	Unknown []string `json:",omitempty"` // as in SiteNetwork
}
