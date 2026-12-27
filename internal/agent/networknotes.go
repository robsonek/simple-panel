package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Whoever is in a site decides what the kernel notes about it, see network.nft.tmpl. So nothing here goes by a note alone,
// each list has an end, and what is not known about a port takes away the button for it.

const (
	// noteRoom is the size of each set of notes, for all sites together.
	noteRoom = 16384
	// noteBurst and helperBurst are how many notes a site can add at once. Then it is one an hour.
	noteBurst, helperBurst = 20, 5
	// startedFor is the time limit of the element whose rest tells when the kernel got the table.
	startedFor = 3650 * 24 * time.Hour

	// networkNotesLimit is how long the answer may take. nft and systemd can be slow.
	networkNotesLimit = 30 * time.Second
)

// How long the names of the targets of all sites together may take to be looked up for one answer. Replaced by tests.
var noteLookups = 5 * time.Second

// siteNetwork implements api.OpSiteNetwork.
func (a *Agent) siteNetwork(ctx context.Context, req api.NetworkQuery, _ rpc.Progress) (api.SiteNetwork, error) {
	var answer api.SiteNetwork
	if err := req.Check(); err != nil {
		return answer, rpc.Invalid(err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, networkNotesLimit)
	defer cancel()
	spec, uid, err := a.createdSite(req.Site)
	if err != nil {
		return answer, err
	}
	answer.Network = spec.Network
	answer.Rules, answer.Problem = a.rulesFor(ctx, spec, uid)

	noted, err := a.allNotes(ctx, uid)
	if err != nil {
		slog.Error("the notes about what a site reaches in the network cannot be read", "site", spec.Domain.String(), "error", err)
		// The exceptions and what is at their ports are known nevertheless.
		answer.Rules, answer.Problem = api.NetworkRulesUnknown, cmp.Or(answer.Problem, "what the kernel has noted about the site cannot be read, so the lists are empty")
	}
	answer.Since = noted.since

	sorting, err := a.sorting(spec)
	if err != nil {
		return answer, err
	}
	if answer.Reached, err = sorting.lists(noted.reached, true, noted.reachedFull); err != nil {
		return answer, err
	}
	if answer.Refused, err = sorting.lists(noted.refused, false, noted.refusedFull); err != nil {
		return answer, err
	}

	asked := slices.Concat(spec.Network.Ports, req.Ports)
	ports := slices.Clone(asked)
	here := slices.Concat(answer.Reached.Here, answer.Reached.Helpers, answer.Refused.Here, answer.Refused.Helpers)
	for _, note := range here {
		if note.Port != nil {
			ports = append(ports, *note.Port)
		}
	}
	uses := a.usesOf(ctx, ports)
	answer.Unknown = append(sorting.unknown, uses.unknown...)
	answer.Ports = uses.tell(asked)
	for _, list := range [][]api.NetworkNote{answer.Reached.Here, answer.Reached.Helpers, answer.Refused.Here, answer.Refused.Helpers} {
		for i := range list {
			note := &list[i]
			if note.Port == nil {
				continue
			}
			use := uses.of(*note.Port)
			note.Use = &use.NetworkUse
			note.Offer = note.Offer && len(answer.Unknown) == 0 && !use.Panel && !use.SSH && !use.ofOthers(req.Site)
		}
	}
	return answer, nil
}

// rulesFor says whether the kernel has the rules that the panel has made, and this site in them.
func (a *Agent) rulesFor(ctx context.Context, spec api.SiteSpec, uid int) (rules, problem string) {
	known, _, _ := a.networkTrouble()
	const again = "The panel makes the rules again by itself, which takes some seconds. If this stays, look at the dashboard"
	for range 3 {
		before, ok := a.tableAfterLoad(ctx)
		if !ok {
			return api.NetworkRulesUnknown, "the rules are being loaded right now"
		}
		// Without the lock: the repair must not wait for this.
		table, err := a.listNetwork(ctx)
		if err != nil {
			slog.Error("cannot tell which rules for the network the kernel has", "error", err)
			return api.NetworkRulesUnknown, "it is not known whether the rules are there: " + plain(err)
		}
		if after, ok := a.tableAfterLoad(ctx); !ok || after != before {
			continue // they were loaded meanwhile
		}
		switch {
		case table == "":
			return api.NetworkRulesMissing, cmp.Or(known, "somebody has removed the rules. "+again)
		case before == "":
			return api.NetworkRulesUnknown, cmp.Or(known, "the panel has not looked at the rules yet, because it has only just started")
		case table != before:
			return api.NetworkRulesUnknown, cmp.Or(known, "somebody has changed the rules. "+again)
		case !hasSite(table, uid, spec.Network.Closed):
			return api.NetworkRulesUnknown, cmp.Or(known, "the rules do not have the settings of this site yet. "+again)
		}
		return api.NetworkRulesLoaded, known
	}
	return api.NetworkRulesUnknown, "the rules are being loaded right now"
}

// tableAfterLoad returns what the kernel had after the last load, or "". A load can take half a minute, so it is not waited
// for.
func (a *Agent) tableAfterLoad(ctx context.Context) (table string, ok bool) {
	for range 40 {
		if a.networkLock.TryLock() {
			defer a.networkLock.Unlock()
			return a.networkTable, true
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "", false
}

// hasSite reports whether a table, as listNetwork returns it, has a site as closed or as open. Once no site is closed, the
// last ones stay in the set of the closed, which no rule asks any more.
func hasSite(table string, uid int, closed bool) bool {
	in := func(set string) bool {
		_, elements, _ := strings.Cut(table, "\n"+set+": ")
		elements, _, _ = strings.Cut(elements, "\n")
		return slices.ContainsFunc(strings.Split(elements, ", "), func(element string) bool {
			user, _, _ := strings.Cut(element, " ")
			return user == strconv.Itoa(uid)
		})
	}
	return in("open") == !closed && (!closed || in("own"))
}

// kernelNote is an element of a set of notes.
type kernelNote struct {
	uid     int
	address netip.Addr
	proto   string // "tcp", "udp" or "icmp"
	port    int    // 0 for a ping
	first   time.Time
}

// noteElement is one of them as nft writes it.
var (
	noteElement   = regexp.MustCompile(`^(\d+) \. ([0-9a-f.:]+) \. ([a-z0-9-]+) \. (\d+) (?:timeout \S+ )?expires (\S+)$`)
	markerElement = regexp.MustCompile(`^1 (?:timeout \S+ )?expires (\S+)$`)
	nftTime       = regexp.MustCompile(`^(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?(?:(\d+)ms)?$`)
)

// parseNFTTime reads a duration such as 6d23h59m56s980ms.
func parseNFTTime(text string) (time.Duration, error) {
	parts := nftTime.FindStringSubmatch(text)
	if text == "" || parts == nil {
		return 0, fmt.Errorf("nft writes a time as %q", text)
	}
	var sum time.Duration
	for i, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute, time.Second, time.Millisecond} {
		if parts[i+1] == "" {
			continue
		}
		n, err := strconv.Atoi(parts[i+1])
		if err != nil || n > 1e6 {
			return 0, fmt.Errorf("nft writes a time as %q", text)
		}
		sum += time.Duration(n) * unit
	}
	return sum, nil
}

// notes returns the elements of a set, which stay for lasting after they were added. A set that is not there has none: the
// rules have those for closed sites only once there is one. full says that it had no room for more.
func (a *Agent) notes(ctx context.Context, set string, lasting time.Duration, now time.Time) (all []kernelNote, full bool, err error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: nftProgram, Args: []string{"list", "set", "inet", networkTable, set}})
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && strings.Contains(exit.Stderr, "No such file or directory") {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("the notes about the network: %w", withStderr(err))
	}
	_, elements, any := strings.Cut(res.Stdout, "elements = {")
	if !any {
		if !strings.Contains(res.Stdout, "set "+set+" {") {
			return nil, false, fmt.Errorf("nft says about the set %s: %s", set, tail(res.Stdout))
		}
		return nil, false, nil
	}
	elements, _, whole := strings.Cut(elements, "}")
	if !whole {
		return nil, false, fmt.Errorf("nft has not written all of the set %s", set)
	}
	for element := range strings.SplitSeq(elements, ",") {
		element = strings.TrimSpace(element)
		var note kernelNote
		var rest string
		if parts := noteElement.FindStringSubmatch(element); parts != nil {
			uid, uidErr := strconv.Atoi(parts[1])
			address, addressErr := netip.ParseAddr(parts[2])
			port, portErr := strconv.ParseUint(parts[4], 10, 16)
			if err := errors.Join(uidErr, addressErr, portErr); err != nil {
				return nil, false, fmt.Errorf("the set %s: %w", set, err)
			}
			note, rest = kernelNote{uid: uid, address: address, proto: parts[3], port: int(port)}, parts[5]
			if note.proto == "ipv6-icmp" {
				note.proto = "icmp"
			}
		} else if parts := markerElement.FindStringSubmatch(element); parts != nil {
			rest = parts[1]
		} else {
			return nil, false, fmt.Errorf("the set %s has an element %q", set, tail(element))
		}
		left, err := parseNFTTime(rest)
		if err != nil {
			return nil, false, err
		}
		note.first = now.Add(min(left-lasting, 0)).UTC()
		all = append(all, note)
	}
	return all, len(all) >= noteRoom, nil
}

// siteNotes is what the kernel has noted about a site.
type siteNotes struct {
	since                    time.Time // zero if there are no rules
	reached, refused         []kernelNote
	reachedFull, refusedFull bool // no site had room for more
}

func (a *Agent) allNotes(ctx context.Context, uid int) (noted siteNotes, err error) {
	now := a.now()
	started, _, err := a.notes(ctx, "started", startedFor, now)
	if err != nil {
		return siteNotes{}, err
	}
	if len(started) > 0 {
		noted.since = started[0].first
	}
	if noted.reached, noted.reachedFull, err = a.notesOf(ctx, "seen", uid, api.NetworkReachedFor, now); err != nil {
		return siteNotes{}, err
	}
	if noted.refused, noted.refusedFull, err = a.notesOf(ctx, "refused", uid, api.NetworkRefusedFor, now); err != nil {
		return siteNotes{}, err
	}
	return noted, nil
}

// notesOf returns the notes about one user in both sets of a kind.
func (a *Agent) notesOf(ctx context.Context, kind string, uid int, lasting time.Duration, now time.Time) (all []kernelNote, full bool, err error) {
	for _, set := range []string{kind + "4", kind + "6"} {
		notes, setFull, err := a.notes(ctx, set, lasting, now)
		if err != nil {
			return nil, false, err
		}
		full = full || setFull
		all = append(all, slices.DeleteFunc(notes, func(n kernelNote) bool { return n.uid != uid })...)
	}
	return all, full, nil
}

// usedUp reports whether whoever has added these notes had no room for another one at some time. The kernel counts by what
// kind of address it is, and does not say how much is left, but the times of the notes tell it. Those that are gone by now
// are so old that all of their room is back.
func usedUp(notes []kernelNote, burst float64) bool {
	notes = slices.SortedFunc(slices.Values(notes), func(a, b kernelNote) int { return a.first.Compare(b.first) })
	left := burst
	for i, note := range notes {
		if i > 0 {
			left = min(burst, left+note.first.Sub(notes[i-1].first).Hours())
		}
		if left--; left < 1 {
			return true
		}
	}
	return false
}

// noteSorting is what it takes to make lists of the notes about a site.
type noteSorting struct {
	spec        api.SiteSpec
	own         []netip.Addr // of this server
	first, last int          // the ports that the kernel chooses

	target     []netip.Addr // of the site itself, if it is a proxy
	targetPort ident.Port

	unknown []string
}

func (a *Agent) sorting(spec api.SiteSpec) (s noteSorting, err error) {
	s.spec = spec
	if s.first, s.last, err = a.localRange(); err != nil {
		return s, err
	}
	if s.last == 0 {
		s.first, s.last = 32768, 60999 // as in networkFile
	}
	if s.own, err = a.interfaces(); err != nil {
		slog.Error("cannot read the addresses of this server", "error", err)
		s.unknown = append(s.unknown, "The addresses of this server cannot be read, so what is said about a network here could be about this server.")
	}
	s.target, s.targetPort, err = reachableTarget(spec)
	return s, err
}

func (s noteSorting) isHere(address netip.Addr) bool {
	return address.IsLoopback() || address.IsUnspecified() || slices.Contains(s.own, address)
}

// allows reports whether a closed site with the exceptions of this one reaches what a note is about.
func (s noteSorting) allows(n kernelNote, here bool) bool {
	port := strconv.Itoa(n.port)
	if n.proto == "tcp" && port == s.targetPort.String() && slices.Contains(s.target, n.address) {
		return true
	}
	if here {
		return n.port != 0 && slices.ContainsFunc(s.spec.Network.Ports, func(p ident.Port) bool { return p.String() == port })
	}
	if n.address.IsLinkLocalUnicast() || slices.Contains(ident.Metadata, n.address) {
		return false // the rules refuse it before they come to the exceptions
	}
	return slices.ContainsFunc(s.spec.Network.Networks, func(access api.NetworkAccess) bool {
		return access.Network.Contains(n.address) && (access.Port == nil || access.Port.String() == port)
	})
}

// lists sorts notes. Offer is only right for networks: what is at a port of this server is not known here.
func (s noteSorting) lists(all []kernelNote, reached, full bool) (lists api.NetworkNotes, err error) {
	var here, helpers, away, many []kernelNote
	for _, note := range all {
		switch {
		case !s.isHere(note.address) && note.address.IsMulticast():
			many = append(many, note)
		case !s.isHere(note.address):
			away = append(away, note)
		case note.port >= s.first && note.port <= s.last:
			helpers = append(helpers, note)
		default:
			here = append(here, note)
		}
	}
	// The kernel counts what goes to many by itself.
	lists.AwayFull = full || usedUp(away, noteBurst) || usedUp(many, noteBurst)
	if reached {
		lists.HereFull, lists.HelpersFull = full || usedUp(here, noteBurst), full || usedUp(helpers, helperBurst)
	} else {
		lists.HereFull = full || usedUp(slices.Concat(here, helpers), noteBurst)
	}
	for _, list := range []struct {
		to    *[]api.NetworkNote
		notes []kernelNote
	}{{&lists.Here, here}, {&lists.Away, slices.Concat(away, many)}, {&lists.Helpers, helpers}} {
		merged, err := s.merge(list.notes)
		if err != nil {
			return lists, err
		}
		if more := len(merged) - api.MaxNetworkNotes; more > 0 {
			lists.More += more
			merged = merged[:api.MaxNetworkNotes]
		}
		*list.to = merged
	}
	return lists, nil
}

// merge makes one note of those about the same port, with the newest one first. For this server, it is the same whichever of
// its addresses it was, because an exception opens the port at all of them.
func (s noteSorting) merge(notes []kernelNote) (merged []api.NetworkNote, err error) {
	type target struct {
		address netip.Addr // the zero one for this server
		port    int
	}
	about := map[target][]kernelNote{}
	for _, note := range notes {
		if note.port == 0 && note.proto != "icmp" {
			continue // no program listens at port 0, and it cannot be allowed
		}
		to := target{note.address, note.port}
		if s.isHere(note.address) {
			to.address = netip.Addr{}
		}
		about[to] = append(about[to], note)
	}
	for to, notes := range about {
		note := api.NetworkNote{First: notes[0].first, Allowed: true}
		if to.port != 0 {
			port, err := ident.ParsePort(strconv.Itoa(to.port))
			if err != nil {
				return nil, err
			}
			note.Port = &port
		}
		if to.address.IsValid() {
			note.Address = &to.address
		}
		for _, n := range notes {
			if n.first.Before(note.First) {
				note.First = n.first
			}
			note.Allowed = note.Allowed && s.allows(n, note.Address == nil)
		}
		for _, proto := range []string{"tcp", "udp", "icmp"} {
			if slices.ContainsFunc(notes, func(n kernelNote) bool { return n.proto == proto }) {
				note.Protocols = append(note.Protocols, proto)
			}
		}
		switch {
		case note.Allowed || note.Port == nil:
		case note.Address == nil:
			note.Offer = to.port < s.first || to.port > s.last // otherwise refuseExceptions has something against it
		default:
			access := api.NetworkAccess{Network: netip.PrefixFrom(to.address, to.address.BitLen()), Port: note.Port}
			note.Offer = access.Check() == nil
		}
		merged = append(merged, note)
	}
	slices.SortFunc(merged, func(a, b api.NetworkNote) int {
		return cmp.Or(b.First.Compare(a.First), cmp.Compare(textOf(a.Address), textOf(b.Address)), cmp.Compare(textOf(a.Port), textOf(b.Port)))
	})
	return merged, nil
}

func textOf[T fmt.Stringer](value *T) string {
	if value == nil {
		return ""
	}
	return (*value).String()
}

// portUse is what is known about a port of this server.
type portUse struct {
	api.NetworkUse
	foreign bool // it belongs to somebody of whom the panel does not know more, but not to a site that is there
	targets []ident.Domain
	sites   []ident.Domain // whose programs listen there
}

// ofOthers reports whether the port belongs to another site than this one.
func (u portUse) ofOthers(site ident.Domain) bool {
	other := func(d ident.Domain) bool { return d != site }
	return u.foreign || slices.ContainsFunc(u.targets, other) || slices.ContainsFunc(u.sites, other)
}

// portUses is what is known about some ports of this server.
type portUses struct {
	ports   map[ident.Port]*portUse
	unknown []string // what could not be found out, in sentences
}

// of returns what is known about a port that usesOf was asked for.
func (u portUses) of(port ident.Port) portUse {
	return *u.ports[port]
}

// tell returns some of the ports, each once and in ascending order.
func (u portUses) tell(asked []ident.Port) []api.NetworkPort {
	ports := []api.NetworkPort{}
	for _, port := range asked {
		if !slices.ContainsFunc(ports, func(p api.NetworkPort) bool { return p.Port == port }) {
			ports = append(ports, api.NetworkPort{Port: port, Use: u.of(port).NetworkUse})
		}
	}
	slices.SortFunc(ports, func(a, b api.NetworkPort) int {
		return cmp.Or(cmp.Compare(len(a.Port.String()), len(b.Port.String())), cmp.Compare(a.Port.String(), b.Port.String()))
	})
	return ports
}

// usesOf finds out what these ports of this server are there for today.
func (a *Agent) usesOf(ctx context.Context, ports []ident.Port) portUses {
	uses := portUses{ports: map[ident.Port]*portUse{}}
	for _, port := range ports {
		uses.ports[port] = new(portUse)
	}
	if len(ports) == 0 {
		return uses
	}
	unknown := func(sentence string, err error) {
		slog.Error("not everything is known about the ports of this server", "problem", sentence, "error", err)
		uses.unknown = append(uses.unknown, sentence)
	}
	at := func(number string) *portUse {
		port, err := ident.ParsePort(number)
		if err != nil {
			return nil
		}
		return uses.ports[port]
	}
	if use := at(PanelPort); use != nil {
		use.Panel = true
	}
	fixed, err := a.fixedPorts(ctx)
	if err != nil {
		unknown("It is not known at which ports SSH listens.", err)
	}
	for _, port := range fixed {
		if use := at(port.Port); use != nil && port.Purpose == sshPurpose {
			use.SSH = true
		}
	}
	if err := a.findTargets(ctx, at); err != nil {
		unknown("The settings of some site cannot be read, so its application may be at one of these ports.", err)
	}
	if err := a.findListeners(uses); err != nil {
		unknown("It cannot be told which programs listen at the ports of this server.", err)
	}
	for _, use := range uses.ports {
		slices.SortFunc(use.targets, func(a, b ident.Domain) int { return cmp.Compare(a.String(), b.String()) })
		use.TargetOf = use.targets
		if len(use.TargetOf) > api.MaxNetworkUses {
			use.TargetOf, use.More = use.TargetOf[:api.MaxNetworkUses], true
		}
		if len(use.Listeners) > api.MaxNetworkUses {
			use.Listeners, use.More = use.Listeners[:api.MaxNetworkUses], true
		}
	}
	return uses
}

// findTargets adds the sites that forward their requests to one of the ports. at returns nil for a port that nobody has
// asked for.
func (a *Agent) findTargets(ctx context.Context, at func(port string) *portUse) error {
	ctx, cancel := context.WithTimeout(ctx, noteLookups)
	defer cancel()
	var unclear error
	err := a.eachSpec(func(spec api.SiteSpec) {
		if spec.Proxy == nil {
			return
		}
		host, port, err := hostPort(*spec.Proxy)
		if err != nil {
			unclear = errors.Join(unclear, err)
			return
		}
		use := at(strconv.Itoa(port))
		if use == nil {
			return
		}
		here, known, err := a.leads(ctx, host)
		if err != nil {
			unclear = errors.Join(unclear, err)
		}
		// Of a name that nobody can look up now, the worse is said.
		if here || !known {
			use.targets = append(use.targets, spec.Domain)
		}
	})
	if errors.Is(err, fs.ErrNotExist) {
		err = nil // no site was ever made here
	}
	return errors.Join(err, unclear)
}

// findListeners adds the programs that listen at the ports.
func (a *Agent) findListeners(uses portUses) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	sites := map[int]ident.Domain{}
	for _, acct := range accts.Users {
		sites[acct.UID] = acct.Domain
	}
	for _, read := range []func(string) ([]sshd.Listener, error){sshd.Listeners, sshd.UDPListeners} {
		sockets, err := read(a.at("/"))
		if err != nil {
			return err
		}
		for _, socket := range sockets {
			port, err := ident.ParsePort(strconv.Itoa(socket.Port))
			if err != nil {
				continue // a socket that has no port yet
			}
			use := uses.ports[port]
			if use == nil {
				continue
			}
			listener := api.NetworkListener{}
			if domain, ok := sites[socket.UID]; ok {
				listener.Site = &domain
				if !slices.Contains(use.sites, domain) {
					use.sites = append(use.sites, domain)
				}
			} else if socket.UID >= minUID && socket.UID <= maxUID {
				use.foreign = true // of a site that is being created or deleted
			} else {
				listener.Program = tail(socket.Program)
				listener.Service = a.serviceOf(socket.PID)
				listener.Container = socket.UID == 0 && socket.Program == "docker-proxy"
			}
			if !slices.ContainsFunc(use.Listeners, func(l api.NetworkListener) bool { return sameListener(l, listener) }) {
				use.Listeners = append(use.Listeners, listener)
			}
		}
	}
	return nil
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
