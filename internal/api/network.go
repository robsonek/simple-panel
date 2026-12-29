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

const (
	// SiteNetworkWait is after how long OpSiteNetwork has answered or gives up. Mostly it takes a fraction of a second. It
	// can be all of that if others ask at the same time, or if nft or sshd do not answer.
	SiteNetworkWait = 30 * time.Second
	// BackupNetworkWait is after how long OpBackupNetwork gives up to read a backup. Whoever asks has to wait BackupNetworkAnswer:
	// who is at the ports is found out afterwards, and a command that has not ended is stopped.
	BackupNetworkWait   = time.Minute
	BackupNetworkAnswer = BackupNetworkWait + 25*time.Second
)

// NetworkDropIn is the name of the files that keep a closed site from starting without the rules. The user of the site does not
// get to read that one is missing or was changed.
const NetworkDropIn = "simple-panel-network.conf"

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
	// NoTarget: a closed site does not reach the application that it forwards requests to, which it does otherwise. Only the
	// agent sets that in its record, see SiteApply.NoWiderNetwork. The next request without it ends it.
	NoTarget bool `json:",omitempty"`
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

// Covers reports whether an exception opens all that another one opens.
func (n NetworkAccess) Covers(part NetworkAccess) bool {
	if n.Port != nil && (part.Port == nil || *n.Port != *part.Port) {
		return false
	}
	return n.Network.Bits() <= part.Network.Bits() && n.Network.Contains(part.Network.Addr())
}

// Within returns what of these settings opens no more than others do, and names for people what it has left out. The target of
// a proxy site is not among them: the agent looks at all of it.
func (s NetworkSpec) Within(limit NetworkSpec) (within NetworkSpec, wider []string) {
	switch {
	case !limit.Closed:
		return s, nil
	case !s.Closed:
		return limit, []string{"everything"}
	}
	within.Closed = true
	leftOut := NetworkSpec{Closed: true}
	for _, port := range s.Ports {
		if slices.Contains(limit.Ports, port) {
			within.Ports = append(within.Ports, port)
		} else {
			leftOut.Ports = append(leftOut.Ports, port)
		}
	}
	for _, access := range s.Networks {
		if slices.ContainsFunc(limit.Networks, func(other NetworkAccess) bool { return other.Covers(access) }) {
			within.Networks = append(within.Networks, access)
		} else {
			leftOut.Networks = append(leftOut.Networks, access)
		}
	}
	return within, leftOut.Texts()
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
	if !s.Closed && s.NoTarget {
		return errors.New("a site whose network is open reaches everything, so also its application")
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
	// Networks are the same for SiteNetwork.Networks.
	Networks []NetworkAccess `json:",omitempty"`
}

func (q NetworkQuery) Check() error {
	if len(q.Ports) > MaxNetworkExceptions || len(q.Networks) > MaxNetworkExceptions {
		return fmt.Errorf("at most %d ports and as many networks can be asked about at once", MaxNetworkExceptions)
	}
	for _, access := range q.Networks {
		// What cannot be allowed can be asked about: the answer says why.
		if err := ident.CheckNetwork(access.Network); err != nil {
			return err
		}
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
// ticks a box because of a note, says next to each what is there, and has a button for it only with Offer. Everything else the
// owner types himself, so a page says what was refused in the way in which he has to type it, and what Use has against it. What
// is offered can belong to somebody else a moment later. So whoever is about to allow something asks for that very port or
// network again, and says in the question what Use has about it.
//
// All of this is for the administrator. If the user of a site is shown his own notes one day, then only when, to which
// address and port and how, and what was left out: not Applied, Use, Offer, Never, Ports, Networks, Unknown and Problem, which tell about
// other sites and the server.
type SiteNetwork struct {
	// Network is what counts on the server. The settings of the panel can already be others.
	Network NetworkSpec
	// Applied are all settings of the site as they count on the server, from the same record: a change of the network brings
	// all those of the panel. Nil if the agent does not tell.
	Applied *SiteSpec `json:",omitempty"`
	Rules   string    // one of those above
	Problem string    `json:",omitempty"` // why they are missing or it is not known, or what is wrong or missing in the lists nevertheless, for people

	// Since is when the kernel began to take notes, mostly at the start of the server: it forgets all of them with a
	// restart. What the site has done before is not in them. Zero if that is not known. If the notes cannot be read, Rules is
	// NetworkRulesUnknown and both lists are empty.
	Since time.Time
	// Reached is what an open site has reached and a closed one would be refused, for NetworkReachedFor. A site that was
	// closed meanwhile still has it.
	Reached NetworkNotes
	// Refused is what a closed site was refused, for NetworkRefusedFor. Never in it are attempts to reach link-local
	// addresses, such as 169.254.169.254, and the others at which clouds hand out secrets, and pings: they are refused, and
	// the kernel does not note them. So an empty list does not say that the site has tried nothing.
	Refused NetworkNotes

	// Ports tells about those of the exceptions and those that were asked for, each once, in ascending order.
	Ports []NetworkPort
	// Networks does the same for networks, in the order in which the exceptions and the question have them.
	Networks []NetworkPlace
	// Unknown is what could not be found out about ports of this server and about networks, each as a sentence for people.
	// Nothing has Offer then, and Use may lack something.
	Unknown []string `json:",omitempty"`
}

// How long a note stays. It is not renewed: what goes on is noted again afterwards.
const (
	NetworkReachedFor = 30 * 24 * time.Hour
	NetworkRefusedFor = 7 * 24 * time.Hour
)

// MaxNetworkNotes is how many notes each list has at most. If there are more, it has the newest and the oldest, half of each,
// because what a site has needed for long counts as much as what it has tried now.
const MaxNetworkNotes = 100

// NetworkNotes are lists with the newest note first.
//
// A site can add 20 notes about this server and 20 about networks at once, then one of each kind every hour. Full says
// that it has used all that up at some time, or that the kernel had no room because of all sites together, so that others may be
// missing: somebody may be looking around in the site. That can also be so with More and without Full: one new port every hour fits.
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
	Use       *NetworkUse `json:",omitempty"` // of a port of this server, or of an address about which something is known
	// Allowed: a closed site with the exceptions of this one reaches it, so nothing has to be done. An exception came
	// after the note, or it is the application of the site itself.
	Allowed bool `json:",omitempty"`
	// Never says what the address is if no exception opens it, such as one of multicast, as a sentence for people.
	Never string `json:",omitempty"`
	// Offer: a button may allow it, because the panel has found out who takes connections to this port at every address of
	// this server, and that it is no matter of anybody else. That is only so for its mail server, on a server without
	// containers. Never for an address: nobody here knows whose it is.
	Offer bool `json:",omitempty"`
}

// NetworkPort tells about a port of this server.
type NetworkPort struct {
	Port  ident.Port
	Use   NetworkUse
	Offer bool `json:",omitempty"` // as in NetworkNote, at this moment, also if it is an exception already
}

// NetworkPlace tells about a private network, or an address in it. Its Use has only TargetOf, OtherSite, Bridge and More. There
// is no Offer for it.
type NetworkPlace struct {
	Network NetworkAccess
	Use     NetworkUse
	Never   string `json:",omitempty"` // as in NetworkNote
}

// NetworkUse is what a port of this server, or an address in a network, is there for today. When a note was taken, that could
// be something else.
type NetworkUse struct {
	Panel bool `json:",omitempty"` // the port of the panel
	SSH   bool `json:",omitempty"` // sshd listens there or will
	// TargetOf are the sites that forward their requests there, so it is their application. Whoever reaches it directly
	// is past the password and the other rules of such a site. A site whose target is a name that cannot be looked up now is
	// among them, because it could lead there.
	TargetOf []ident.Domain `json:",omitempty"`
	// Listeners has whoever listens there, for TCP or UDP, each once. Without any, the panel sees none: a container
	// whose port only the firewall forwards is not seen. With ListenersUnknown, it could not look.
	Listeners        []NetworkListener `json:",omitempty"`
	ListenersUnknown bool              `json:",omitempty"`
	// Bridge: the address is in the network of a bridge of this server, so mostly it is a container, and can belong to the
	// application of another site without anybody knowing. For a port of this server: it has such bridges, or rules that can
	// send a connection somewhere else, so behind the port there can be a container or another program than the one that
	// listens, whether anybody listens there or not. That is so for all its ports.
	Bridge bool `json:",omitempty"`
	// OtherSite: it belongs to another site than the one that was asked about. That is so for some in TargetOf and Listeners,
	// and for a program of a site that is being created or deleted, which has no name there.
	OtherSite bool `json:",omitempty"`
	// More: TargetOf or Listeners were cut after MaxNetworkUses.
	More bool `json:",omitempty"`
}

// MaxNetworkUses is how many sites and how many listeners a NetworkUse names.
const MaxNetworkUses = 10

// NetworkListener is a program that waits for connections. One of the first three says what it is, if any does. Of a service with
// several processes at the same socket, it is the one that has started the others, so it is the same each time.
type NetworkListener struct {
	Site      *ident.Domain `json:",omitempty"` // it runs as the user of this site
	Container bool          `json:",omitempty"` // it forwards to a container of Docker
	Service   string        `json:",omitempty"` // of systemd, without its ending: "postfix", "redis-server"
	Program   string        `json:",omitempty"` // the name of the process, not for a site: that could choose it
}

// BackupNetwork is what a site reaches according to a backup.
type BackupNetwork struct {
	Network NetworkSpec
	// Target is the application of a proxy site. The site reaches that as well, and what the application reaches is not
	// restricted. Nil for other sites.
	Target *ident.ProxyTarget `json:",omitempty"`
	// Ports and Networks tell for each exception what is there today, without Offer. The backup may be from another server.
	Ports    []NetworkPort
	Networks []NetworkPlace
	Unknown  []string `json:",omitempty"` // as in SiteNetwork
}
