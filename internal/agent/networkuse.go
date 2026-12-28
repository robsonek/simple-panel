package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	// noteLookups is how long the names of the targets of all sites together may take to be looked up for one answer.
	noteLookups = 5 * time.Second
	// sshPortsWait is how long sshd and systemd may take to say at which ports SSH listens.
	sshPortsWait = 5 * time.Second
	// listenersWait is how long the look at the open files of all processes may take.
	listenersWait = 5 * time.Second
	// chainsWait is how long nft may take to say which chains there are.
	chainsWait = 2 * time.Second
)

// serverPlace is where this server is in the network.
type serverPlace struct {
	own     []netip.Addr
	bridges []netip.Prefix // of its own bridges, behind which containers are
	unknown []string       // what could not be found out, in sentences
}

func (a *Agent) whereabouts() (p serverPlace) {
	var err error
	if p.own, err = a.interfaces(); err == nil && len(p.own) == 0 { // every server has 127.0.0.1
		err = errors.New("there is none")
	}
	if err == nil {
		p.bridges, err = a.bridges()
	}
	if err != nil {
		slog.Error("cannot read the addresses of this server", "error", err)
		p.unknown = append(p.unknown, "The addresses of this server cannot be read, so what is said about a network here could be about this server.")
	}
	return p
}

func (p serverPlace) isHere(address netip.Addr) bool {
	return address.IsLoopback() || address.IsUnspecified() || slices.Contains(p.own, address)
}

// bridgeNetworks returns the networks of the bridges of this server, such as those of Docker.
func bridgeNetworks() (networks []netip.Prefix, err error) {
	const devices = "/sys/class/net"
	if _, err := os.Stat(devices); err != nil { // otherwise there would seem to be no bridge
		return nil, err
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, i := range interfaces {
		if _, err := os.Stat(filepath.Join(devices, i.Name, "bridge")); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		addresses, err := i.Addrs()
		if err != nil {
			return nil, err
		}
		for _, address := range addresses {
			network, err := netip.ParsePrefix(address.String())
			if err != nil {
				return nil, err
			}
			networks = append(networks, network.Masked())
		}
	}
	return networks, nil
}

// networkAsked is what somebody wants to know about for a site.
type networkAsked struct {
	site     ident.Domain
	ports    []ident.Port // of this server
	networks []api.NetworkAccess
}

// portUse is what is known about a port of this server.
type portUse struct {
	api.NetworkUse
	foreign bool           // a program there belongs to a site that the panel does not know, or nobody knows to whom
	sites   []ident.Domain // whose programs listen there
	mail    bool           // the mail server listens there, see isMailServer
	others  bool           // and so does anybody else
}

// siteTarget is where a site forwards its requests to.
type siteTarget struct {
	site      ident.Domain
	port      int
	host      string
	addresses []netip.Addr
	known     bool // otherwise it can be anywhere else as well, see whereTargetIs
}

// networkUses is what is known about some ports of this server and about networks.
type networkUses struct {
	place    serverPlace
	forwards bool // see mayForward
	ports    map[ident.Port]*portUse
	targets  []siteTarget
	unknown  []string // what could not be found out, in sentences
}

// usesOf finds out what these are there for today.
func (a *Agent) usesOf(ctx context.Context, place serverPlace, asked ...networkAsked) networkUses {
	uses := networkUses{place: place, ports: map[ident.Port]*portUse{}, unknown: slices.Clone(place.unknown)}
	unknown := func(sentence string, err error) {
		if ctx.Err() == nil {
			slog.Error("not everything is known about the ports of this server", "problem", sentence, "error", err)
		}
		uses.unknown = append(uses.unknown, sentence)
	}
	all := false // targets, because a network is asked about with all its ports
	targets := map[string]bool{}
	for _, some := range asked {
		for _, port := range some.ports {
			uses.ports[port] = new(portUse)
			targets[port.String()] = true
		}
		for _, network := range some.networks {
			all = all || network.Port == nil
			targets[textOf(network.Port)] = true
		}
	}
	if len(targets) == 0 {
		return uses
	}
	_, before := a.running()
	var err error
	uses.targets, err = a.findTargets(ctx, func(port int) bool { return all || targets[strconv.Itoa(port)] })
	if busy, after := a.running(); busy != (ident.Domain{}) || after != before { // its record says what it had
		unknown("A site is being changed right now, so its application may be at one of these places. Load this again in a moment.", nil)
	} else if err != nil {
		unknown("The settings of some site cannot be read, so its application may be at one of these places.", err)
	}
	if len(uses.ports) == 0 {
		return uses
	}
	limited, cancel := context.WithTimeout(ctx, sshPortsWait)
	defer cancel()
	fixed, err := a.fixedPorts(limited)
	if err != nil && limited.Err() != nil {
		unknown("It is not known at which ports SSH listens, because sshd or systemd does not answer.", err)
	} else if err != nil {
		unknown("It is not known at which ports SSH listens.", err)
	} else if !slices.ContainsFunc(fixed, func(f api.FixedPort) bool { return f.Purpose == sshPurpose }) {
		unknown("It is not known at which ports SSH listens: neither its settings nor systemd have any.", nil)
	}
	if uses.forwards, err = a.mayForward(ctx); err != nil {
		unknown("It is not known whether rules of this server send connections to its ports somewhere else.", err)
	}
	for port, use := range uses.ports {
		use.Panel = port.String() == PanelPort
		use.SSH = slices.ContainsFunc(fixed, func(f api.FixedPort) bool { return f.Purpose == sshPurpose && f.Port == port.String() })
	}
	if err := a.findListeners(ctx, uses); err != nil {
		for _, use := range uses.ports {
			use.ListenersUnknown = true
		}
		unknown("It cannot be told which programs listen at the ports of this server.", err)
	}
	return uses
}

// targetsAt returns the sites whose application may be at one of these addresses and ports. If it is not known where one is,
// the worse is said.
func (u networkUses) targetsAt(port string, at func(netip.Addr) bool) (sites []ident.Domain) {
	for _, target := range u.targets {
		if (port == "" || port == strconv.Itoa(target.port)) && (!target.known || slices.ContainsFunc(target.addresses, at)) {
			sites = append(sites, target.site)
		}
	}
	slices.SortFunc(sites, func(a, b ident.Domain) int { return cmp.Compare(a.String(), b.String()) })
	return sites
}

// cut is a list that has an end, and whether something was left out.
func cut[T any](all []T) ([]T, bool) {
	if len(all) > api.MaxNetworkUses {
		return all[:api.MaxNetworkUses], true
	}
	return all, false
}

// offers is the whole list of what has to be so before a page has a button that allows a port of this server to a site. An
// exception opens the port at every address of the server, and the button says that nobody else has anything there. So each line
// is something that was found out, and never only that nothing speaks against it: what is not on this list, or could not be
// found out, has no button. The owner can still allow it by hand. Who comes to the port later is not known to anybody, so the
// page asks again right before it allows it.
//
// A program that takes connections can pass them on to the application of another site, such as nginx, haproxy or socat, and a
// database can have what is of another site in it. Nothing tells that from outside. So only the mail server counts, which has
// mail from everybody on this server and belongs to no site.
func (u networkUses) offers(port ident.Port, site ident.Domain) bool {
	known := u.ports[port]
	return len(u.unknown) == 0 && // every question had its answer
		!u.ofOtherSite(port, site) && // in whatever way that is found out
		len(u.place.bridges) == 0 && !u.forwards && // who connects to an address gets to who listens there
		!known.Panel && !known.SSH && // also before they listen
		len(u.targetsAt(port.String(), u.place.isHere)) == 0 && // no site has its application there, running or not
		known.mail && !known.others // at every address, for TCP and UDP, only the mail server listens
}

// ofOtherSite reports whether anything at a port of this server belongs, or may belong, to another site.
func (u networkUses) ofOtherSite(port ident.Port, site ident.Domain) bool {
	known := u.ports[port]
	other := func(d ident.Domain) bool { return d != site }
	return known.foreign || slices.ContainsFunc(known.sites, other) || slices.ContainsFunc(u.targetsAt(port.String(), u.place.isHere), other)
}

// port tells about a port of this server that usesOf was asked for.
func (u networkUses) port(port ident.Port, site ident.Domain) api.NetworkPort {
	known := u.ports[port]
	answer := api.NetworkPort{Port: port, Use: known.NetworkUse, Offer: u.offers(port, site)}
	answer.Use.OtherSite = u.ofOtherSite(port, site)
	// What Docker forwards by itself comes before every listener, and the container behind it can be the application of another
	// site that has its address there.
	answer.Use.Bridge = len(u.place.bridges) > 0 || u.forwards
	var more, moreListeners bool
	answer.Use.TargetOf, more = cut(u.targetsAt(port.String(), u.place.isHere))
	answer.Use.Listeners, moreListeners = cut(known.Listeners)
	answer.Use.More = more || moreListeners
	return answer
}

// network tells about a private network or an address in it. There is never a button for one: who is in the site writes the
// notes, and nobody here knows whose database is behind an address.
func (u networkUses) network(access api.NetworkAccess, site ident.Domain) api.NetworkPlace {
	answer := api.NetworkPlace{Network: access}
	targets := u.targetsAt(textOf(access.Port), access.Network.Contains)
	answer.Use.Bridge = slices.ContainsFunc(u.place.bridges, access.Network.Overlaps)
	answer.Use.OtherSite = slices.ContainsFunc(targets, func(d ident.Domain) bool { return d != site })
	if answer.Never = neverOpened(access.Network); access.Network.IsSingleIP() && u.place.isHere(access.Network.Addr()) {
		answer.Never = access.Network.Addr().String() + " is this server itself. No exception for a network opens it: allow a port of this server instead."
	}
	answer.Use.TargetOf, answer.Use.More = cut(targets)
	return answer
}

// describe adds to a note who is there, and whether a button may allow a port.
func (u networkUses) describe(note *api.NetworkNote, site ident.Domain) {
	switch {
	case note.Address != nil:
		place := u.network(accessOf(*note), site)
		note.Never = place.Never
		if note.Port == nil { // of a ping, nobody has asked what is there
			return
		}
		if place.Use.Bridge || len(place.Use.TargetOf) > 0 {
			note.Use = &place.Use
		}
	case note.Port != nil:
		port := u.port(*note.Port, site)
		note.Use, note.Offer = &port.Use, port.Offer && !note.Allowed
	}
}

// neverOpened says what a network is that no exception opens, or returns "".
func neverOpened(network netip.Prefix) string {
	address := network.Addr()
	within := func(networks string) bool {
		return slices.ContainsFunc(strings.Split(networks, ", "), func(whole string) bool { return netip.MustParsePrefix(whole).Overlaps(network) })
	}
	var what string
	switch {
	case address.IsMulticast():
		what = "an address of many receivers at once (multicast)"
	case address == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
		what = "the address of all devices in a network at once (broadcast)"
	case network.IsSingleIP() && slices.Contains(ident.Metadata, address), address.IsLinkLocalUnicast():
		what = "one of the addresses at which clouds hand out the secrets of a server"
	case within(translated):
		what = "an address that is closed, in the form that NAT64 or 6to4 gives it"
	case api.NetworkAccess{Network: network}.Check() != nil && within(private4+", "+private6):
		what = "no address of another device"
	case network.IsSingleIP() && address == ident.AzurePlatform:
		return address.String() + " is where Azure tells this server what to do. No exception opens it: a closed site only reaches the name server there."
	default:
		return ""
	}
	return textOf(&address) + " is " + what + ". No exception opens it."
}

// tell returns what somebody has asked for, each once: the ports in ascending order, and the networks as they were given.
func (u networkUses) tell(asked networkAsked) ([]api.NetworkPort, []api.NetworkPlace) {
	ports, networks := []api.NetworkPort{}, []api.NetworkPlace{}
	numbers := slices.SortedFunc(slices.Values(asked.ports), func(a, b ident.Port) int { return cmp.Compare(portNumber(a), portNumber(b)) })
	for _, port := range slices.Compact(numbers) {
		ports = append(ports, u.port(port, asked.site))
	}
	for _, network := range asked.networks {
		if !slices.ContainsFunc(networks, func(n api.NetworkPlace) bool { return n.Network.Text() == network.Text() }) {
			networks = append(networks, u.network(network, asked.site))
		}
	}
	return ports, networks
}

func portNumber(port ident.Port) int {
	number, _ := strconv.Atoi(port.String()) // a port is a number, but for the zero value
	return number
}

// findTargets returns where sites forward their requests to, at the ports that are wanted. A site that has a user and no
// record is an error, and so is a record that cannot be read: nobody knows then what belongs to it.
func (a *Agent) findTargets(ctx context.Context, wanted func(port int) bool) (targets []siteTarget, err error) {
	var unclear error
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	err = a.eachSpec(func(spec api.SiteSpec) {
		delete(accts.Users, spec.User.String())
		if spec.Proxy == nil {
			return
		}
		host, port, err := hostPort(*spec.Proxy)
		if err != nil {
			unclear = errors.Join(unclear, err)
			return
		}
		if wanted(port) {
			targets = append(targets, siteTarget{site: spec.Domain, port: port, host: host})
		}
	})
	if errors.Is(err, fs.ErrNotExist) {
		err = nil // no site was ever made here
	}
	for _, acct := range accts.Users {
		unclear = errors.Join(unclear, fmt.Errorf("%s has no settings", acct.Domain))
	}
	a.lookUpTargets(ctx, targets)
	return targets, errors.Join(err, unclear)
}

// lookUpTargets finds out where the targets are. Many sites can have the same name, which is looked up once, and a slow name
// server must not make those that are left seem to be everywhere: so several are asked for at the same time.
func (a *Agent) lookUpTargets(ctx context.Context, targets []siteTarget) {
	ctx, cancel := context.WithTimeout(ctx, noteLookups)
	defer cancel()
	type place struct {
		addresses []netip.Addr
		known     bool
	}
	places := map[string]*place{}
	for _, target := range targets {
		places[target.host] = new(place)
	}
	var all sync.WaitGroup
	free := make(chan struct{}, 16)
	for host, found := range places {
		free <- struct{}{}
		all.Go(func() {
			defer func() { <-free }()
			found.addresses, found.known = a.whereTargetIs(ctx, host)
		})
	}
	all.Wait()
	for i := range targets {
		found := places[targets[i].host]
		targets[i].addresses, targets[i].known = found.addresses, found.known
	}
}

// whereTargetIs returns the addresses at which nginx may reach a target now. It asks in every way that there is, because one
// address too many costs a button, and one too few gives away the application of a site. known is only true if whatever nginx
// asks has answered, and with an address: a name that leads nowhere at this moment can lead somewhere in the next.
func (a *Agent) whereTargetIs(ctx context.Context, host string) (addresses []netip.Addr, known bool) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}, true // the unspecified one leads to this server, see isHere
	}
	// systemd-resolved answers from this file, and nginx reads it itself for localhost.
	listed, err := a.inHosts(host)
	if host == "localhost" {
		return append(listed, netip.AddrFrom4([4]byte{127, 0, 0, 1}), netip.IPv6Loopback()), err == nil
	}
	ctx, cancel := context.WithTimeout(ctx, targetLookup)
	defer cancel()
	var asNginx, public []netip.Addr
	var complete bool
	var both sync.WaitGroup
	both.Go(func() { asNginx, complete = a.asNginx(ctx, host) })
	both.Go(func() {
		var err error
		if public, err = a.lookup(ctx, host); err != nil {
			slog.Info("cannot look up the target of a proxy", "name", host, "error", err)
		}
	})
	both.Wait()
	for _, ip := range slices.Concat(listed, asNginx, public) {
		if ip = ip.Unmap(); !slices.Contains(addresses, ip) {
			addresses = append(addresses, ip)
		}
	}
	return addresses, err == nil && complete && len(asNginx) > 0
}

// addressesForNginx asks each of the name servers that the configuration of nginx has for the target of a proxy, because
// nginx takes one after the other. complete is false if one of them has not answered, or with more than what counts.
func (a *Agent) addressesForNginx(ctx context.Context, name string) (addresses []netip.Addr, complete bool) {
	conf, err := os.ReadFile(a.at(nginxConf))
	if err != nil {
		slog.Error("cannot read which name servers nginx asks", "error", err)
		return nil, false
	}
	var servers []netip.Addr
	texts := presentResolvers(conf)
	for _, text := range texts {
		if server, err := netip.ParseAddr(strings.Trim(text, "[]")); err == nil {
			servers = append(servers, server)
		}
	}
	complete = len(servers) > 0 && len(servers) == len(texts) // otherwise there is a port or an option, which the panel does not write
	var mu sync.Mutex
	var all sync.WaitGroup
	for _, server := range servers {
		for _, kind := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
			all.Go(func() {
				found, err := queryAny(ctx, []netip.Addr{server}, name, kind)
				mu.Lock()
				defer mu.Unlock()
				addresses = append(addresses, found...)
				complete = complete && err == nil && len(found) < maxAddresses
			})
		}
	}
	all.Wait()
	return addresses, complete
}

// inHosts returns the addresses that /etc/hosts has for a name. Without the file there are none.
func (a *Agent) inHosts(name string) (addresses []netip.Addr, err error) {
	data, err := os.ReadFile(a.at("/etc/hosts"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		words := strings.Fields(line)
		if len(words) < 2 || !slices.ContainsFunc(words[1:], func(word string) bool { return strings.EqualFold(strings.TrimSuffix(word, "."), name) }) {
			continue
		}
		if ip, err := netip.ParseAddr(words[0]); err == nil {
			addresses = append(addresses, ip.Unmap())
		}
	}
	return addresses, nil
}

// findListeners adds the programs that listen at the ports.
func (a *Agent) findListeners(ctx context.Context, uses networkUses) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	sites := map[int]ident.Domain{}
	for _, acct := range accts.Users {
		sites[acct.UID] = acct.Domain
	}
	people := a.peopleUIDs()
	numbers := map[int]*portUse{}
	for port, use := range uses.ports {
		numbers[portNumber(port)] = use
	}
	ctx, cancel := context.WithTimeout(ctx, listenersWait)
	defer cancel()
	sockets, err := sshd.ListenersAt(ctx, a.at("/"), func(port int) bool { return numbers[port] != nil })
	if err != nil {
		return err
	}
	for _, socket := range sockets {
		use := numbers[socket.Port]
		if a.isMailServer(socket) {
			use.mail = true
		} else {
			use.others = true
		}
		listener := api.NetworkListener{}
		if domain, ok := sites[socket.UID]; ok {
			listener.Site = &domain
			if !slices.Contains(use.sites, domain) {
				use.sites = append(use.sites, domain)
			}
		} else if socket.UID < 0 || socket.UID >= minUID && socket.UID <= maxUID && !slices.Contains(people, socket.UID) {
			use.foreign = true // of a site that is being created or deleted, or nobody knows
		} else {
			listener.Program = tail(socket.Program)
			listener.Service = a.serviceOf(socket.PID)
			listener.Container = socket.UID == 0 && socket.Program == "docker-proxy"
		}
		if !slices.ContainsFunc(use.Listeners, func(l api.NetworkListener) bool { return sameListener(l, listener) }) {
			use.Listeners = append(use.Listeners, listener)
		}
	}
	return nil
}

// mailServer is the service of one of the two mail servers that Debian sets up, with nothing below it, as a container would be.
var mailServer = regexp.MustCompile(`(?m)^0::/system\.slice/(postfix|exim4)\.service$`)

// isMailServer reports whether whoever listens is the mail server of Debian. The name of a process does not tell that, nor does
// the port: it has to be the program of the package, in its own service, at a port for mail, and the socket has to be one that
// root has made. The last counts because Postfix runs commands of users within its service, such as those in a .forward.
//
// What the owner has Postfix do at such a port, only its master.cf says: with a line for spawn, it hands each connection to a
// program of his. That is not looked at.
func (a *Agent) isMailServer(socket sshd.Listener) bool {
	if socket.UID != 0 || socket.PID == "" || !slices.Contains([]int{25, 465, 587}, socket.Port) {
		return false
	}
	process := a.at(filepath.Join("/proc", socket.PID))
	groups, err := os.ReadFile(filepath.Join(process, "cgroup"))
	if err != nil {
		return false
	}
	program, err := os.Readlink(filepath.Join(process, "exe"))
	service := mailServer.FindSubmatch(groups)
	return err == nil && service != nil && program == map[string]string{"postfix": "/usr/lib/postfix/sbin/master", "exim4": "/usr/sbin/exim4"}[string(service[1])]
}

// translating is a chain of nftables that can give the connections of this server another destination.
var translating = regexp.MustCompile(`type nat hook output`)

// mayForward reports whether a connection from this server to one of its own ports can end somewhere else than at whoever
// listens there: in a container, at another port or at another server. It only looks for the places where such rules are, as the
// server has them if Docker, Podman, systemd-nspawn or its owner has any, and not at the rules: what they do together, only the
// kernel can tell. So the place alone counts, also if there is no rule in it. It does not see programs in the kernel (eBPF),
// TPROXY, and rules of nftables that write another address or port into a packet in a chain of the type filter or route.
func (a *Agent) mayForward(ctx context.Context) (bool, error) {
	for _, tables := range []string{"/proc/net/ip_tables_names", "/proc/net/ip6_tables_names"} { // of the old iptables
		names, err := os.ReadFile(a.at(tables))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if slices.Contains(strings.Fields(string(names)), "nat") {
			return true, nil
		}
	}
	if virtual, err := a.exists("/proc/net/ip_vs"); err != nil || virtual { // addresses for several servers
		return virtual, err
	}
	ctx, cancel := context.WithTimeout(ctx, chainsWait)
	defer cancel()
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: nftProgram, Args: []string{"list", "chains"}})
	return translating.MatchString(res.Stdout), withStderr(err)
}

func sameListener(a, b api.NetworkListener) bool {
	return textOf(a.Site) == textOf(b.Site) && a.Container == b.Container && a.Service == b.Service && a.Program == b.Program
}

var systemService = regexp.MustCompile(`(?m)^0::/system\.slice/(?:[^/\n]+\.slice/)*([A-Za-z0-9:_.\\-]+)(?:@[^/\n]*)?\.service(?:/|$)`)

// serviceOf returns the service of systemd in which a process runs, without its ending and what comes after @, or "" if it is
// in none or has ended.
func (a *Agent) serviceOf(pid string) string {
	if pid == "" {
		return ""
	}
	data, err := os.ReadFile(a.at(filepath.Join("/proc", pid, "cgroup")))
	if err != nil {
		return "" // the name of the program has to do
	}
	if parts := systemService.FindSubmatch(data); parts != nil {
		return string(parts[1])
	}
	return ""
}
