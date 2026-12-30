package api

import (
	"net/netip"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations that only look at what sites reach in the network. It is changed like everything else of a site, with
// OpSiteApply.
const (
	// OpSiteNetwork takes a SiteRef and returns a SiteNetwork. testdata/site-network.json has an example.
	OpSiteNetwork = "site.network"

	// OpBackupNetwork takes a SiteRestore and returns a BackupNetwork: what the site would reach if this backup was
	// brought back. It reads the backup where it is, which can take up to BackupNetworkWait for a remote one.
	OpBackupNetwork = "backup.network"
)

const (
	// SiteNetworkWait is after how long OpSiteNetwork has answered or gives up. Mostly it takes a fraction of a second. It
	// can be all of that if others ask at the same time, or if nft or sshd do not answer.
	SiteNetworkWait = 30 * time.Second
	// BackupNetworkWait is after how long OpBackupNetwork gives up to read a backup.
	BackupNetworkWait = time.Minute
)

// NetworkDropIn is the name of the files that keep a site from starting without the rules. The user of the site does not
// get to read that one is missing or was changed.
const NetworkDropIn = "simple-panel-network.conf"

// MaxNetworkExceptions is how many exceptions the network of a site can have, of both kinds together.
const MaxNetworkExceptions = 20

// NetworkSpec are the exceptions of a site. Every site reaches the internet, and of this server only its database, the websites
// and names, and nothing of private networks but names.
type NetworkSpec struct {
	// Ports of this server, for TCP and UDP.
	Ports []ident.Port `json:",omitempty"`
	// Networks never open this server itself, also if one of its addresses is in them.
	Networks []NetworkAccess `json:",omitempty"`
	// NoTarget: the site does not reach the application that it forwards requests to, which it does otherwise. Only the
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
	var leftOut NetworkSpec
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

// openable are the networks that a site does not reach and that an exception can open. The others are this server
// itself, link-local ones, at which clouds hand out secrets, and what no program connects to.
var openable = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fec0::/10"),
}

// Check returns the first thing that is wrong, or nil.
func (s NetworkSpec) Check() error {
	if len(s.Ports)+len(s.Networks) > MaxNetworkExceptions {
		return ident.Rule("the network of a site can have at most %d exceptions", MaxNetworkExceptions)
	}
	for i, port := range s.Ports {
		if slices.Contains(s.Ports[:i], port) {
			return ident.Rule("port %s of this server is given twice", port)
		}
	}
	for i, access := range s.Networks {
		if err := access.Check(); err != nil {
			return err
		}
		if slices.ContainsFunc(s.Networks[:i], func(other NetworkAccess) bool { return other.Text() == access.Text() }) {
			return ident.Rule("%s is given twice", access.Text())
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
		return ident.Rule("%s is this server itself: allow a port of this server instead", n.Network)
	// A larger network can contain such an address, which the rules refuse nevertheless.
	case address.IsLinkLocalUnicast() || n.Network.IsSingleIP() && slices.Contains(ident.Metadata, address):
		return ident.Rule("%s cannot be allowed: at such addresses, clouds hand out the secrets of the server", n.Network)
	case n.Network.IsSingleIP() && address == ident.AzurePlatform:
		return ident.Rule("%s cannot be allowed: there, Azure tells this server what to do. A site only reaches the name server at this address", address)
	case !slices.ContainsFunc(openable, func(whole netip.Prefix) bool { return whole.Bits() <= n.Network.Bits() && whole.Contains(address) }):
		return ident.Rule("%s is not within a private network, such as 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10 or fc00::/7. What is in the internet, a site reaches without an exception", n.Network)
	}
	return nil
}

// Values of SiteNetwork.Rules.
const (
	NetworkRulesLoaded  = "loaded"
	NetworkRulesMissing = "missing" // sites reach everything until they are there again, which the agent sees to
	NetworkRulesUnknown = "unknown"
)

// SiteNetwork is what a site reaches, and what it was refused. Whoever is in the site writes the notes in it, by connecting to
// whatever he wants to have there: so a page only lists them.
type SiteNetwork struct {
	// Applied are the settings of the site as they count on the server. Those of the panel can already be others.
	Applied SiteSpec
	Rules   string // one of those above
	Problem string `json:",omitempty"` // why they are missing or it is not known, for people

	// Since is when the kernel began to take notes, mostly at the start of the server: it forgets all of them with a
	// restart. It is zero if the notes cannot be read, and an empty list says nothing then.
	Since time.Time
	// Refused is what the site was refused within NetworkRefusedFor, with the newest first. Never in it are pings and attempts
	// to reach the addresses at which clouds hand out secrets: they are refused, and the kernel does not note them.
	Refused []NetworkNote `json:",omitempty"`
	// More: others may be missing. A site can add 20 notes at once, then one every hour.
	More bool `json:",omitempty"`
}

// NetworkRefusedFor is how long a note stays. It is not renewed: what goes on is noted again afterwards.
const NetworkRefusedFor = 7 * 24 * time.Hour

// NetworkNote is something that a site was refused.
type NetworkNote struct {
	First     time.Time   // it may have happened many times since
	Address   *netip.Addr `json:",omitempty"` // nil for this server, at whichever of its addresses
	Port      ident.Port
	Protocols []string // "tcp", "udp" or both
	// Target: only the application that the site forwards to by now, which it reaches without an exception.
	Target bool `json:",omitempty"`
}

// Open reports whether the site reaches by now what a note is about.
func (s SiteNetwork) Open(note NetworkNote) bool {
	return note.Target || s.Applied.Network.Allows(note)
}

// Allows reports whether the exceptions open what a note is about.
func (s NetworkSpec) Allows(note NetworkNote) bool {
	if note.Address == nil {
		return slices.Contains(s.Ports, note.Port)
	}
	access := NetworkAccess{Network: netip.PrefixFrom(*note.Address, note.Address.BitLen()), Port: &note.Port}
	return slices.ContainsFunc(s.Networks, func(other NetworkAccess) bool { return other.Covers(access) })
}

// BackupNetwork is what a site reached when a backup of it was made.
type BackupNetwork struct {
	Network NetworkSpec
	Target  *ident.ProxyTarget `json:",omitempty"` // of a proxy site: its application, which nothing restricts
}
