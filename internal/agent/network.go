package agent

import (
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
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// What sites reach in the network is decided by one table of nftables, by the user of the site. networkRules is that
// table, made from the records of all sites. It is data and no file that somebody could change by hand: an exception that
// is missing there, or a site, would be a hole or a site that is cut off. Rules of the owner belong into a table of his
// own.
//
// While no site is closed, the table only notes what open ones reach. It then has nothing that refuses, and nothing that
// makes the kernel follow connections, so it changes nothing for anybody.
//
// networkUnit loads it when the server starts, without the panel. Only closed sites need that unit, by networkDropIns:
// whatever is wrong with the rules, everything else goes on. nftablesDropIn has nftables.service bring the table back,
// which removes the rules of all others when it starts and stops.
const (
	networkRules   = configDir + "/network.nft"
	networkUnit    = "simple-panel-network.service"
	networkPath    = unitDir + "/" + networkUnit
	nftablesDropIn = unitDir + "/nftables.service.d/simple-panel.conf"

	nftProgram   = "/usr/sbin/nft"
	networkTable = "simple_panel" // of the family inet

	// networkRecord says that closed sites could not start with the server. The agent repairs that within seconds, and
	// nobody would know why they were away. It is gone with the next start.
	networkRecord = "/run/simple-panel-network-start"

	// networkLoad is how long a load may take, with the look at it. A thousand sites took two seconds on a busy machine.
	networkLoad = 30 * time.Second
	// networkRenewal is how long everything may take once changeLock is there. systemd can be slow to answer.
	networkRenewal = 3 * time.Minute

	// networkMarker is the marker for units and drop-ins that systemd has not read yet.
	networkMarker = "network:units"
	// waitingMarker says that the unit of the rules was down, and that not all closed sites are known to run since.
	waitingMarker = "network:sites"
)

// How often KeepNetwork looks at the table, and how long it waits at most to try again what has failed. Replaced by tests.
// networkSoon is how long it waits at first after a look that has failed.
var networkEvery, networkAgain, networkSoon = 10 * time.Second, 5 * time.Minute, time.Second

type networkData struct {
	Open   []int // the users
	Closed []closedSite
	Names  map[int]ident.Domain // by user

	FirstUID, LastUID  int
	People             []int // the users among them who are no sites
	ForOpen, ForClosed networkReach
}

// networkReach is what the rules for a site need, of which there is one text: an open site is noted wherever a closed one is
// refused.
type networkReach struct {
	Open                           bool
	FirstPort, LastPort            int
	Private4, Private6, Translated string // see below
	Platform                       string // ident.AzurePlatform, of which a closed site only reaches the name server
	Secret4, Secret6               string // where clouds hand out secrets: link-local addresses, and ident.Metadata
}

// The networks that are not the internet, and the IPv4 ones among them, with ident.AzurePlatform, as NAT64 and 6to4 write them.
const (
	private4 = "0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/3"
	private6 = "::/96, fc00::/7, fe80::/10, fec0::/10, ff00::/8"

	translated = "64:ff9b::/104, 64:ff9b::a00:0/104, 64:ff9b::6440:0/106, 64:ff9b::7f00:0/104, 64:ff9b::a83f:8110/128, 64:ff9b::a9fe:0/112, 64:ff9b::ac10:0/108, " +
		"64:ff9b::c0a8:0/112, 64:ff9b::e000:0/99, 64:ff9b:1::/48, 2002:a00::/24, 2002:6440::/26, 2002:7f00::/24, 2002:a83f:8110::/48, 2002:a9fe::/32, 2002:ac10::/28, 2002:c0a8::/32"
)

// closedSite is a closed site with its exceptions, by the sets of the table. Each has the user again.
type closedSite struct {
	UID                  int
	Ports                []allowedPort
	Networks4, Networks6 []allowedNetwork
	NetPorts4, NetPorts6 []allowedNetwork
	Targets4, Targets6   []allowedTarget
}

type (
	allowedPort struct {
		UID  int
		Port ident.Port
	}
	allowedNetwork struct {
		UID     int
		Network netip.Prefix
		Port    ident.Port // only in NetPorts4 and NetPorts6
	}
	allowedTarget struct {
		UID     int
		Address netip.Addr
		Port    ident.Port
	}
)

// closedSiteOf leaves out what another exception of the site covers: nft refuses a file with networks that overlap.
func closedSiteOf(site networkSite) (closedSite, error) {
	c := closedSite{UID: site.uid}
	for _, port := range site.spec.Network.Ports {
		c.Ports = append(c.Ports, allowedPort{site.uid, port})
	}
	covers := func(whole, part api.NetworkAccess) bool {
		if whole.Port != nil && (part.Port == nil || *whole.Port != *part.Port) || !whole.Network.Contains(part.Network.Addr()) {
			return false
		}
		return whole.Network.Bits() < part.Network.Bits() || whole.Network.Bits() == part.Network.Bits() && whole.Port == nil && part.Port != nil
	}
	for _, access := range site.spec.Network.Networks {
		if slices.ContainsFunc(site.spec.Network.Networks, func(other api.NetworkAccess) bool { return covers(other, access) }) {
			continue
		}
		allowed := allowedNetwork{UID: site.uid, Network: access.Network}
		networks, ports := &c.Networks4, &c.NetPorts4
		if access.Network.Addr().Is6() {
			networks, ports = &c.Networks6, &c.NetPorts6
		}
		if access.Port == nil {
			*networks = append(*networks, allowed)
		} else {
			allowed.Port = *access.Port
			*ports = append(*ports, allowed)
		}
	}
	addresses, port, err := reachableTarget(site.spec)
	for _, address := range addresses {
		targets := &c.Targets4
		if address.Is6() {
			targets = &c.Targets6
		}
		*targets = append(*targets, allowedTarget{site.uid, address, port})
	}
	return c, err
}

// withinReach returns the settings that are asked for a site with nothing in the network that those it has refuse it, and names
// for people what it has left out. Whatever gives a site something there of its own goes through closedSiteOf, and what that has
// must not grow here: TestRandomSitesThatAreTurnedOffReachNoMore compares the rules.
func withinReach(asked, has api.SiteSpec) (within api.SiteSpec, wider []string) {
	within = asked
	within.Network, wider = asked.Network.Within(has.Network)
	if !has.Network.Closed || within.Proxy == nil {
		return within, wider
	}
	within.Network.NoTarget = false
	addresses, port, err := reachableTarget(within)
	had, hadPort, hadErr := reachableTarget(has)
	reached := func(address netip.Addr) bool {
		// Which other addresses are those of this server, nobody can say for certain here.
		return hadErr == nil && port == hadPort && slices.Contains(had, address) || address.IsLoopback() && (slices.Contains(has.Network.Ports, port) || port.String() == "80" || port.String() == "443") // the websites
	}
	if err != nil || slices.ContainsFunc(addresses, func(address netip.Addr) bool { return !reached(address) }) {
		within.Network.NoTarget = true
		if asked.Network.Closed { // otherwise it is among "everything"
			wider = append(wider, "the application at "+within.Proxy.String())
		}
	}
	return within, wider
}

// reachableTarget is where the application of a proxy site listens, which the site itself reaches, for example to test it
// after a deployment. It is exactly that address. A name is not looked up: its owner could lead it anywhere.
func reachableTarget(spec api.SiteSpec) (addresses []netip.Addr, port ident.Port, err error) {
	if spec.Proxy == nil || spec.Network.NoTarget {
		return nil, port, nil
	}
	host, number, err := hostPort(*spec.Proxy)
	if err == nil {
		port, err = ident.ParsePort(strconv.Itoa(number))
	}
	if err != nil {
		return nil, port, err
	}
	here := []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1}), netip.IPv6Loopback()}
	if host == "localhost" {
		return here, port, nil
	}
	if address, err := netip.ParseAddr(host); err == nil {
		switch address = address.Unmap(); {
		case address.IsUnspecified(): // it leads to the server itself
			return here, port, nil
		case slices.Contains(ident.Metadata, address), address == ident.AzurePlatform: // from before the panel refused it
		case !slices.ContainsFunc(strings.Split(translated, ", "), func(network string) bool { return netip.MustParsePrefix(network).Contains(address) }):
			return []netip.Addr{address}, port, nil
		}
		// It could be one at which a cloud hands out secrets.
	}
	return nil, port, nil
}

func networkUnitFile() file {
	return file{path: networkPath, data: render("network.service", networkRules), mode: 0o644}
}

func nftablesFile() file {
	return file{path: nftablesDropIn, data: render("nftables.service", networkRules), mode: 0o644}
}

// networkDropIns make what a site consists of wait for the rules: its slice, the socket of its PHP, for which systemd would
// otherwise try the service without end while nobody can start it, and the slice of its SSH sessions.
func networkDropIns(user string, uid int) (files []file) {
	for _, unit := range []string{sliceName(user), fpmUnit(user) + ".socket", userSlice(uid)} {
		data := render("network-site.conf", strings.HasSuffix(unit, ".socket"))
		files = append(files, file{path: filepath.Join(unitDir, unit+".d", api.NetworkDropIn), data: data, mode: 0o644})
	}
	return files
}

// networkSites are the sites with a user, by whether they are closed.
type networkSites struct {
	open, closed []networkSite
	incomplete   bool // there can be more
}

type networkSite struct {
	spec    api.SiteSpec
	uid     int
	closing bool // it is being closed, so it has never waited for the rules
}

// networkSites reads all records. If one cannot be read, there is no answer: that site would be cut off, or open. If with is
// not nil, it counts in place of the record of its site.
func (a *Agent) networkSites(with *api.SiteSpec) (sites networkSites, err error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return sites, err
	}
	var unknown error
	add := func(spec api.SiteSpec) {
		acct, ok := accts.Users[spec.User.String()]
		switch site := (networkSite{spec: spec, uid: acct.UID}); {
		case !ok && spec.Network.Closed: // its record comes after its number and goes before it, so one of the two is damaged
			unknown = fmt.Errorf("the number of the user of %s is not known, so its network cannot be closed", spec.Domain)
		case !ok: // there is nothing to open
		case spec.Network.Closed:
			sites.closed = append(sites.closed, site)
		default:
			sites.open = append(sites.open, site)
		}
	}
	if with != nil {
		add(*with)
	}
	wasClosed := false
	err = a.eachSpec(func(spec api.SiteSpec) {
		if with == nil || spec.Domain != with.Domain {
			add(spec)
		} else {
			wasClosed = spec.Network.Closed
		}
	})
	for i := range sites.closed {
		sites.closed[i].closing = with != nil && !wasClosed && sites.closed[i].spec.Domain == with.Domain
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = nil // no site was ever made here
	}
	return sites, errors.Join(err, unknown)
}

// networkFile is what networkRules should be.
func (a *Agent) networkFile(sites networkSites) (file, error) {
	first, last, err := a.localRange()
	if err != nil {
		return file{}, err
	}
	if last == 0 {
		first, last = 32768, 60999 // what the kernel has if nobody says otherwise
	}
	reach := networkReach{FirstPort: first, LastPort: last, Private4: private4, Private6: private6, Translated: translated, Platform: ident.AzurePlatform.String(), Secret4: "169.254.0.0/16", Secret6: "fe80::/10"}
	for _, address := range ident.Metadata {
		secrets := &reach.Secret4
		if address.Is6() {
			secrets = &reach.Secret6
		}
		*secrets += ", " + address.String()
	}
	data := networkData{Names: map[int]ident.Domain{}, FirstUID: minUID, LastUID: maxUID, People: a.peopleUIDs(), ForOpen: reach, ForClosed: reach}
	data.ForOpen.Open = true
	for _, site := range sites.open {
		data.Open = append(data.Open, site.uid)
	}
	for _, site := range sites.closed {
		closed, err := closedSiteOf(site)
		if err != nil {
			return file{}, fmt.Errorf("the network of %s: %w", site.spec.Domain, err)
		}
		data.Closed = append(data.Closed, closed)
	}
	for _, site := range slices.Concat(sites.open, sites.closed) {
		data.Names[site.uid] = site.spec.Domain
	}
	slices.Sort(data.Open)
	slices.SortFunc(data.Closed, func(a, b closedSite) int { return a.UID - b.UID })
	return file{path: networkRules, data: render("network.nft", data), mode: 0o600}, nil
}

// EnsureNetwork is ensureNetwork for the setup. It belongs into Exclusively, and returns what is wrong in words.
func EnsureNetwork(ctx context.Context, r sysrun.Runner) (problem string, err error) {
	a := New(r)
	if err := a.ensureNetwork(ctx); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return networkText(err), nil
	}
	return "", nil
}

// networkText says that the rules are not as they should be.
func networkText(err error) string {
	return "the rules for what sites reach in the network could not be brought up to date: " + plain(err)
}

// ensureNetwork makes the rules, loads them and has closed sites depend on them. The caller has changeLock.
//
// If the kernel does not take the rules, they stay as they were, and if there were none, there is no unit and no drop-in
// that something could wait for. A site depends on the unit only once its rules were seen to be there, and an open one is
// freed before anything else, so that it can always be opened.
func (a *Agent) ensureNetwork(ctx context.Context) error { return a.ensureNetworkWith(ctx, nil) }

// ensureNetworkWith is ensureNetwork for a site that is about to get this spec.
func (a *Agent) ensureNetworkWith(ctx context.Context, with *api.SiteSpec) error {
	ctx, cancel := context.WithTimeout(ctx, networkRenewal) // the caller has changeLock
	defer cancel()
	defer a.rememberPeople()() // the rules are made anew for each new one of them
	sites, err := a.networkSites(with)
	if err != nil {
		sites.incomplete = true
		return a.keepNetworkRules(ctx, sites, fmt.Errorf("it is not known which sites are closed, so they stay as they were: %w", err))
	}
	// The rules of all sites do not wait for the files of one.
	freeErr := a.freeOpenSites(ctx, sites.open)
	return withOther(a.makeRules(ctx, sites), freeErr)
}

// notBound is the error if the rules are loaded and seen, and all that is wrong are files that bind single closed sites to
// them. So others can still be closed.
type notBound struct{ error }

func (e notBound) Unwrap() error { return e.error }

// withOther adds another error to that of makeRules. If there is one, it is not only about files any more.
func withOther(err, other error) error {
	if other == nil {
		return err
	}
	if files, ok := errors.AsType[notBound](err); ok {
		err = files.error
	}
	return errors.Join(err, other)
}

// makeRules is ensureNetworkWith for sites of which the open ones are free.
func (a *Agent) makeRules(ctx context.Context, sites networkSites) error {
	if ok, err := a.exists(nftProgram); err != nil {
		return err
	} else if !ok {
		return errors.New("the package nftables is not installed. To install it, run on the server: sudo apt-get install nftables")
	}
	rules, err := a.networkFile(sites)
	if err != nil {
		return a.keepNetworkRules(ctx, sites, err)
	}
	previous, err := os.ReadFile(a.at(networkRules))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fresh := errors.Is(err, fs.ErrNotExist)
	if fresh {
		if err := a.forgetGoneNetwork(sites.closed); err != nil {
			return err
		}
	}
	if string(previous) != string(rules.data) {
		err := a.testNetwork(ctx, rules)
		if err == nil {
			err = a.writeFile(rules)
		}
		if err != nil {
			return a.keepNetworkRules(ctx, sites, err)
		}
	}
	if err := a.loadNetwork(ctx); err != nil {
		if _, ok := errors.AsType[notSeen](err); ok {
			return err // the one from before would be wrong for a site that was closed since
		}
		// What has worked last, if this process knows that: an earlier attempt may not have been able to write it, or somebody
		// has deleted it.
		if working := a.workingRules(); working != "" {
			previous = []byte(working)
		} else if fresh {
			return errors.Join(err, a.remove(networkRules))
		}
		if string(previous) != string(rules.data) {
			rules.data = previous
			err = errors.Join(err, a.writeFile(rules))
		}
		return err
	}
	first, err := a.writeNetworkUnits(ctx)
	if err != nil && first {
		return err
	}
	if err == nil {
		// Before the start of the unit, which may fail: closed sites have to wait for the rules nevertheless.
		err = a.bindClosedSites(ctx, sites.closed)
	}
	// Whatever is wrong with a file, sites that wait for the rules can start: these are there.
	return withOther(err, a.startNetworkUnit(ctx, sites, first))
}

func (a *Agent) workingRules() string {
	a.networkLock.Lock()
	defer a.networkLock.Unlock()
	return a.networkContent
}

// keepNetworkRules returns err, which is why there are no new rules. With those from before, closed sites can start that
// wait for them.
func (a *Agent) keepNetworkRules(ctx context.Context, sites networkSites, err error) error {
	if there, existsErr := a.exists(networkPath); existsErr != nil || !there {
		return err
	}
	if _, loadErr := a.reloadNetwork(ctx); loadErr != nil {
		return errors.Join(err, loadErr)
	}
	return errors.Join(err, a.startNetworkUnit(ctx, sites, false))
}

// forgetGoneNetwork has all of it made anew if nothing of it is left, as after openAll and a new installation. By the records
// of its files alone, somebody would seem to have deleted them for good.
func (a *Agent) forgetGoneNetwork(closed []networkSite) error {
	files := []string{networkPath, nftablesDropIn}
	for _, path := range files {
		if there, err := a.exists(path); err != nil || there {
			return err
		}
	}
	for _, site := range closed {
		for _, f := range networkDropIns(site.spec.User.String(), site.uid) {
			if there, err := a.exists(f.path); err != nil {
				return err
			} else if !there {
				files = append(files, f.path)
			}
		}
	}
	for _, path := range files {
		if err := a.remove(path); err != nil {
			return err
		}
	}
	return nil
}

// testNetwork asks nft and the kernel, without a change of anything. The file is not in its place yet: a server that stops
// at this moment must not start with one that nobody has tried.
func (a *Agent) testNetwork(ctx context.Context, rules file) error {
	next := rules
	next.path = networkRules + ".new"
	if err := a.writeFile(next); err != nil {
		return err
	}
	err := a.nft(ctx, "-c", "-f", a.at(next.path))
	return errors.Join(err, a.remove(next.path))
}

func (a *Agent) nft(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, networkLoad)
	defer cancel()
	_, err := a.run.Run(ctx, sysrun.Cmd{Path: nftProgram, Args: args})
	return withStderr(err)
}

// staticSet finds the sets in a table that has none of their elements. Those that the kernel fills itself are dynamic.
var (
	staticSet  = regexp.MustCompile(`(?m)^\tset (\w+) \{\n((?:\t\t.*\n)*)\t\}`)
	nftComment = regexp.MustCompile(`[ \t]*#.*`)
)

// listNetwork returns the table without what was noted, or "" if there is none.
func (a *Agent) listNetwork(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, networkLoad)
	defer cancel()
	list := func(args ...string) (string, error) {
		res, err := a.run.Run(ctx, sysrun.Cmd{Path: nftProgram, Args: args})
		if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && strings.Contains(exit.Stderr, "No such file or directory") {
			return "", nil
		}
		return nftComment.ReplaceAllString(res.Stdout, ""), withStderr(err)
	}
	table, err := list("--terse", "list", "table", "inet", networkTable)
	if err == nil && table == "" {
		a.sawRules(table)
	}
	if err != nil || table == "" {
		return "", err
	}
	// Who is open and who is closed is in sets, whose elements are not in that list. nft finds only the last one if it is
	// asked for several at once.
	for _, set := range staticSet.FindAllStringSubmatch(table, -1) {
		if strings.Contains(set[2], "dynamic") {
			continue
		}
		said, err := list("list", "set", "inet", networkTable, set[1])
		if err != nil || said == "" { // gone meanwhile
			return "", err
		}
		_, elements, _ := strings.Cut(said, "elements = {")
		elements, _, _ = strings.Cut(elements, "}")
		all := strings.Split(elements, ",")
		for i := range all {
			all[i] = strings.TrimSpace(all[i])
		}
		slices.Sort(all) // the kernel may keep them in any order
		table += set[1] + ": " + strings.Join(all, ", ") + "\n"
	}
	a.sawRules(table)
	return table, nil
}

// sawRules is for lookAtRules: whoever has read the table writes down what the page needs of it.
func (a *Agent) sawRules(table string) {
	seen := rulesIn(table)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seenRules = seen
}

// notSeen is why it is not known whether rules are there that nft has loaded. So nothing is wrong with the file.
type notSeen struct{ error }

func (e notSeen) Unwrap() error { return e.error }

// These are about somebody who is quicker than the first look, and not about a look that has failed.
var (
	errGoneAgain    = errors.New("nft has loaded the rules, but the kernel does not have them")
	errChangedAgain = errors.New("somebody changes the rules again as soon as they are loaded")
)

// loadNetwork loads the file, which is a complete one at every moment.
func (a *Agent) loadNetwork(ctx context.Context) error {
	a.networkLock.Lock()
	defer a.networkLock.Unlock()
	content, err := os.ReadFile(a.at(networkRules))
	if err != nil {
		return err
	}
	return a.loadRules(ctx, string(content), sysrun.Cmd{Path: nftProgram, Args: []string{"-f", a.at(networkRules)}})
}

// reloadNetwork is loadNetwork for a table that somebody has removed or changed. If the file is not a good one or gone, it
// takes the last rules that have worked, because a new file has to wait for changeLock. whole is false then.
func (a *Agent) reloadNetwork(ctx context.Context) (whole bool, err error) {
	err = a.loadNetwork(ctx)
	if _, unseen := errors.AsType[notSeen](err); err == nil || unseen || ctx.Err() != nil {
		return err == nil, err
	}
	a.networkLock.Lock()
	defer a.networkLock.Unlock()
	if a.networkContent == "" {
		return false, err
	}
	slog.Error("the file with the rules for what sites reach in the network cannot be loaded, so those from before are", "error", err)
	return false, a.loadRules(ctx, a.networkContent, sysrun.Cmd{Path: nftProgram, Args: []string{"-f", "-"}})
}

// loadRules has nft load rules with this content, and remembers what the kernel has then. If they are new ones, it does so
// until the kernel has the same twice: what somebody changes between a load and the first look would otherwise count as
// right from then on. The caller has networkLock, for which the repair of the table waits, so all of it has one limit.
func (a *Agent) loadRules(ctx context.Context, content string, load sysrun.Cmd) error {
	ctx, cancel := context.WithTimeout(ctx, networkLoad)
	defer cancel()
	a.networkTable = ""
	seen := ""
	if a.networkContent == content {
		seen = a.networkSeen
	}
	for range 4 {
		a.networkLoads++
		if load.Args[1] == "-" {
			load.Stdin = strings.NewReader(content)
		}
		before := a.networkGiven
		a.networkGiven = content
		if _, err := a.run.Run(ctx, load); err != nil {
			if _, ended := errors.AsType[*sysrun.ExitError](err); ended && ctx.Err() == nil {
				a.networkGiven = before // it is one transaction, so nothing has changed
			}
			return withStderr(err)
		}
		a.mu.Lock()
		a.rulesGiven = true
		a.mu.Unlock()
		table, err := a.listNetwork(ctx)
		if err == nil && !strings.Contains(table, "hook output") {
			err = errGoneAgain
		}
		if err != nil {
			return notSeen{err}
		}
		if table == seen {
			a.networkTable, a.networkSeen, a.networkContent = table, table, content
			return nil
		}
		seen = table
	}
	return notSeen{errChangedAgain}
}

// networkLoaded reports whether the kernel still has what it had after the last load.
func (a *Agent) networkLoaded(ctx context.Context) (bool, error) {
	a.networkLock.Lock()
	defer a.networkLock.Unlock()
	if a.networkTable == "" {
		return false, nil
	}
	table, err := a.listNetwork(ctx)
	return table == a.networkTable, err
}

// writeNetworkUnits writes the unit and the drop-in, and enables the unit when it is new: later, that is a decision of the
// owner. first says that it is. The drop-in comes last, so without it an earlier attempt has not come to its end.
func (a *Agent) writeNetworkUnits(ctx context.Context) (first bool, err error) {
	known, err := a.hashesOf(nftablesDropIn)
	if err != nil {
		return false, err
	}
	first = len(known) == 0
	if err := a.writeNetworkUnit(ctx, networkUnitFile()); err != nil {
		return first, err
	}
	if first {
		if err := a.reloadForNetwork(ctx); err != nil {
			return first, err
		}
		if err := a.systemctl(ctx, "enable", networkUnit); err != nil {
			return first, err
		}
	}
	if err := a.writeNetworkUnit(ctx, nftablesFile()); err != nil {
		return first, err
	}
	return first, a.reloadForNetwork(ctx)
}

// writeNetworkUnit writes f if it has to be written. reloadForNetwork is due afterwards.
func (a *Agent) writeNetworkUnit(ctx context.Context, f file) error {
	due, err := a.mustWrite(ctx, &f)
	if err != nil || !due {
		return err
	}
	if err := a.ensureDir(filepath.Dir(f.path), 0o755, 0, 0); err != nil {
		return err
	}
	if err := a.mark(networkMarker, markApply); err != nil {
		return err
	}
	return a.writeFile(f)
}

// reloadForNetwork has systemd read what was written since it has done so last, also by an attempt that has failed or an
// agent that was stopped.
func (a *Agent) reloadForNetwork(ctx context.Context) error {
	return a.once(networkMarker, false, func() error { return a.systemctl(ctx, "daemon-reload") })
}

// startNetworkUnit makes sure that the unit counts as started, and that everything of closed sites starts that could not
// start with the server without it.
func (a *Agent) startNetworkUnit(ctx context.Context, sites networkSites, first bool) error {
	state, err := a.unitState(ctx, networkUnit)
	if err != nil {
		return err
	}
	if state.active == "activating" {
		// The server is only starting. This waits for the end of it, and what needs the unit then goes on by itself.
		_ = a.systemctl(ctx, "start", networkUnit) // the state says how that went
		if state, err = a.unitState(ctx, networkUnit); err != nil {
			return err
		}
	}
	// It can also have been stopped, and everything that needs it with it.
	kind, err := a.unfinished(waitingMarker)
	if err != nil {
		slog.Error("it cannot be told whether closed sites still wait for the rules", "error", err)
		kind = markApply
	}
	if !state.running() && kind == "" && (len(sites.closed) > 0 || sites.incomplete) {
		kind = markApply
		if err := a.mark(waitingMarker, kind); err != nil { // the disk may be full, which must not keep them down
			slog.Error("it cannot be written down that closed sites wait for the rules", "error", err)
		}
	}
	waiting, askErr := a.waitingSites(ctx, sites.closed, kind != "") // the unit is started in any case
	if !first {                                                      // otherwise this is what brings the unit, and not a start of the server
		if err := a.recordNetworkStart(ctx, sites.closed, waiting, state); err != nil {
			slog.Error("it cannot be written down which closed sites did not start with the server", "sites", names(waiting), "error", err)
		}
	}
	if !state.running() {
		if err := a.systemctl(ctx, "start", networkUnit); err != nil {
			return errors.Join(err, askErr)
		}
	}
	a.mu.Lock()
	a.networkWaiting = names(waiting)
	a.mu.Unlock()
	if len(waiting) == 0 {
		if askErr != nil || sites.incomplete { // somebody may still wait
			return askErr
		}
		return a.remove(markerPath(waitingMarker))
	}
	var units []string
	for _, site := range waiting {
		units = append(units, site.units...)
	}
	// Nobody waits for it here: a program can take long. The next look finds out whether it has worked.
	return a.systemctl(ctx, append([]string{"start", "--no-block"}, units...)...)
}

// waitingSite is a closed site with those of its units that have not started with the server.
type waitingSite struct {
	domain ident.Domain
	units  []string
	never  bool // one of them has not started since the server has, and the site was closed then

	closing bool // see networkSite
}

func names(sites []waitingSite) string {
	var all []string
	for _, site := range sites {
		all = append(all, site.domain.String())
	}
	return strings.Join(all, ", ")
}

// waitingSites asks systemd which units of closed sites it should have started with the server and never has, because the
// rules were not there. So this needs no memory: it is so until they have started, whoever has repaired the rules. stopped
// asks also for those that have run before. A unit that somebody has turned off is none of them. The files say which units
// there are, and not the records of the site, one of which may be damaged.
func (a *Agent) waitingSites(ctx context.Context, closed []networkSite, stopped bool) ([]waitingSite, error) {
	var sites []waitingSite
	var all []string
	for _, site := range closed {
		if !site.spec.Enabled {
			continue
		}
		user := site.spec.User.String()
		var units []string
		for _, pattern := range []string{fpmUnit(user), "sp-redis-" + redisName(user, ident.RedisName{}) + "*", programUnit(user, "*")} { // the first one brings its socket
			files, err := filepath.Glob(a.at(filepath.Join(unitDir, strings.TrimSuffix(pattern, ".service")+".service")))
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				units = append(units, filepath.Base(file))
			}
		}
		if len(units) > 0 {
			sites, all = append(sites, waitingSite{domain: site.spec.Domain, units: units, closing: site.closing}), append(all, units...)
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	shown, err := a.showUnits(ctx, "Id,LoadState,UnitFileState,ActiveState,InactiveExitTimestampMonotonic,Job", all)
	if err != nil {
		return nil, err
	}
	for i := range sites {
		sites[i].units = slices.DeleteFunc(sites[i].units, func(unit string) bool {
			of := shown[unit]
			never := of["InactiveExitTimestampMonotonic"] == "0"
			waits := of["LoadState"] == "loaded" && of["UnitFileState"] == "enabled" && of["ActiveState"] == "inactive" && (stopped || never) && !jobRuns(of)
			sites[i].never = sites[i].never || waits && never && !sites[i].closing
			return !waits
		})
	}
	return slices.DeleteFunc(sites, func(site waitingSite) bool { return len(site.units) == 0 }), nil
}

// recordNetworkStart writes down which sites have waited, before that is repaired. An open one has missed nothing, and
// neither has one that is turned off or was stopped later. One without PHP has if the unit has failed: it had no SSH. Names are
// only added within a start of the server: systemd may not have answered about all of them at first.
func (a *Agent) recordNetworkStart(ctx context.Context, closed []networkSite, waiting []waitingSite, state unitState) error {
	var found []string
	for _, site := range waiting {
		if site.never {
			found = append(found, site.domain.String())
		}
	}
	for _, site := range closed {
		if state.failing() && site.spec.Enabled && !runsPHP(site.spec) && !site.closing {
			found = append(found, site.spec.Domain.String())
		}
	}
	if len(found) == 0 {
		return nil
	}
	start, err := a.startOfServer(ctx)
	if err != nil {
		return err
	}
	present, _, err := a.networkWaited()
	if err != nil {
		return err
	}
	var all []string
	if present != "" {
		all = strings.Split(present, ", ")
	}
	known := len(all)
	for _, name := range found {
		if !slices.Contains(all, name) {
			all = append(all, name)
		}
	}
	if len(all) == known {
		return nil
	}
	return a.writeFile(file{path: networkRecord, data: []byte(start + "\n" + strings.Join(all, ", ") + "\n"), mode: 0o600})
}

// startOfServer is another text after each start of the system, also after one that keeps the kernel and /run ("systemctl
// soft-reboot"), which ends the agent as well. It remembers the answer for networkWaited.
func (a *Agent) startOfServer(ctx context.Context) (string, error) {
	a.mu.Lock()
	known := a.networkStart
	a.mu.Unlock()
	if known != "" {
		return known, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--property=SoftRebootsCount"}}) // nothing before systemd 256
	if err != nil {
		return "", withStderr(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.networkStart = a.bootID() + " " + strings.TrimSpace(res.Stdout)
	return a.networkStart, nil
}

// networkWaited returns the sites of networkRecord, or "". It asks nobody, because every page needs it: known is false until
// startOfServer has had an answer.
func (a *Agent) networkWaited() (sites string, known bool, err error) {
	data, err := os.ReadFile(a.at(networkRecord))
	if errors.Is(err, fs.ErrNotExist) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	a.mu.Lock()
	now := a.networkStart
	a.mu.Unlock()
	start, sites, _ := strings.Cut(string(data), "\n")
	switch now {
	case "":
		return "", false, nil
	case start:
		return strings.TrimSpace(sites), true, nil
	}
	return "", true, nil // of an earlier start
}

// freeOpenSites takes the dependency away from sites that are open.
func (a *Agent) freeOpenSites(ctx context.Context, open []networkSite) error {
	free := func(path string) error {
		if there, err := a.exists(path); err != nil {
			return err
		} else if !there {
			// A removal may have been cut off right after the file. With what is left of it, the file would count as deleted by
			// somebody once the site is closed, and not come back.
			return a.remove(path)
		}
		if err := a.mark(networkMarker, markApply); err != nil {
			return err
		}
		return a.removeDropIn(path)
	}
	var errs []error
	for _, site := range open {
		for _, f := range networkDropIns(site.spec.User.String(), site.uid) {
			errs = append(errs, free(f.path))
		}
	}
	return errors.Join(append(errs, a.reloadForNetwork(ctx))...)
}

// freeLeftovers is freeOpenSites for one that changes, and may have files from a change that was cut off. If it has none, which
// is nearly always so, it does not depend on systemd: what is left to be read is no matter of this site.
func (a *Agent) freeLeftovers(ctx context.Context, site networkSite) error {
	for _, f := range networkDropIns(site.spec.User.String(), site.uid) {
		there, err := a.exists(f.path)
		if err != nil {
			return err
		}
		if there {
			return a.freeOpenSites(ctx, []networkSite{site})
		}
		if err := a.remove(f.path); err != nil { // what is left of one, see freeOpenSites
			return err
		}
	}
	return nil
}

func (a *Agent) removeNetworkDropIns(user string, uid int) error {
	var errs []error
	for _, f := range networkDropIns(user, uid) {
		errs = append(errs, a.removeDropIn(f.path))
	}
	return errors.Join(errs...)
}

// removeDropIn removes a file of ours, and its directory if nobody else has something in there.
func (a *Agent) removeDropIn(path string) error {
	if err := a.remove(path); err != nil {
		return err
	}
	dir := a.at(filepath.Dir(path))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || len(entries) > 0 {
		return err
	}
	return os.Remove(dir)
}

// bindClosedSites makes closed sites wait for the rules at the next start of the server. It restarts nothing. The files of one
// do not keep the others from it: the error is notBound then.
func (a *Agent) bindClosedSites(ctx context.Context, closed []networkSite) error {
	var errs []error
	for _, site := range closed {
		for _, f := range networkDropIns(site.spec.User.String(), site.uid) {
			if err := a.writeNetworkUnit(ctx, f); err != nil {
				errs = append(errs, err)
				break
			}
		}
	}
	if err := a.reloadForNetwork(ctx); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if len(errs) > 0 {
		return notBound{errors.Join(errs...)}
	}
	return nil
}

// networkFilesOf are the files of a site that has them because it is closed. Before there is a unit that they could name,
// there are none: with them, the site could not start at all.
func (a *Agent) networkFilesOf(spec api.SiteSpec, uid int) ([]file, error) {
	if there, err := a.exists(networkPath); err != nil || !there || !spec.Network.Closed {
		return nil, err
	}
	return networkDropIns(spec.User.String(), uid), nil
}

// looseSites names the closed sites that could start without the rules, or returns "": somebody has changed their files, which
// stay like all others of the panel until he asks for them.
func (a *Agent) looseSites(sites networkSites) (string, error) {
	var names []string
	for _, site := range sites.closed {
		for _, f := range networkDropIns(site.spec.User.String(), site.uid) {
			wrong, err := a.check(f)
			if err != nil {
				return "", err
			}
			if wrong != "" {
				names = append(names, site.spec.Domain.String())
				break
			}
		}
	}
	if len(names) == 0 {
		return "", nil
	}
	return strings.Join(names, ", "), nil
}

// refuseExceptions refuses an exception for a port that the kernel gives to anybody, as refuseTarget does for a proxy:
// while the application is not running, another site could take its place there. Those that the site had stay.
func (a *Agent) refuseExceptions(spec api.SiteSpec, before *api.SiteSpec) error {
	first, last, err := a.localRange()
	if err != nil {
		return err
	}
	for _, port := range spec.Network.Ports {
		number, err := strconv.Atoi(port.String())
		if err != nil {
			return err
		}
		if number < first || number > last || before != nil && slices.Contains(before.Network.Ports, port) {
			continue
		}
		return rpc.Conflict(fmt.Sprintf("port %d of this server cannot be allowed: it is one of those that the system also gives to programs which ask for any (%d to %d), those of other sites included. "+
			"While the application is not running, one of them could take its place. Let the application use %s", number, first, last, betterPort(first, last)))
	}
	return nil
}

// changeNetwork makes the rules for a site that is closed, or gets other exceptions, before anything of it runs with its
// new settings. They are made from the records of all sites, and that of this one comes later: so undo, for the case that
// it does not come, makes them from the records again. For a site that will be open, openNetwork does all of it afterwards.
// Only if the unit of the rules is down, the site loses its dependency on it here, because it could not start otherwise. If
// the server goes down between that and the record, a site that is closed by its record starts without waiting for the rules.
//
// So whatever fails and wherever it is cut off, the record says how the site is to be, and KeepNetwork makes it so. An error
// says if that has not been possible at once.
func (a *Agent) changeNetwork(ctx context.Context, spec api.SiteSpec, uid int, present *api.SiteSpec, p rpc.Progress) (undo func() error, err error) {
	nothing := func() error { return nil }
	changing, cancel := context.WithTimeout(ctx, networkRenewal)
	defer cancel()
	site := []networkSite{{spec: spec, uid: uid}}
	if present == nil || !present.Network.Closed {
		if err := a.freeLeftovers(changing, site[0]); err != nil {
			return nothing, rpc.Failed("the site still has files that bind it to the rules for closed sites, and they cannot be taken away: "+plain(err), err)
		}
		if !spec.Network.Closed {
			return nothing, nil
		}
	}
	undo = func() error {
		// The end of the caller's context may be the reason for the failure.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), networkRenewal)
		defer cancel()
		err := a.networkFromRecords(gently(ctx), spec, uid)
		if err != nil {
			slog.Error("the rules for what sites reach in the network cannot be made after a change that has failed", "site", spec.Domain.String(), "error", err)
			// What has kept the change from working mostly fails here as well, and then nothing had changed.
			if back, _, unknown := a.networkAsRecorded(spec, uid); unknown == nil && back {
				return nil
			}
		}
		return err
	}
	if !spec.Network.Closed {
		if state, err := a.unitState(changing, networkUnit); err != nil {
			return nil, rpc.Failed("the network of the site cannot be opened now, because systemd does not answer: "+plain(err), err)
		} else if state.running() {
			return undo, nil
		}
		if err := a.freeOpenSites(changing, site); err != nil {
			return nil, withUndo(rpc.Failed("the network of the site cannot be opened now: "+plain(err), err), undo())
		}
		return undo, nil
	}
	changed := present == nil || !sameNetwork(*present, spec)
	if changed && (present == nil || !present.Network.Closed) {
		p("Closing the network of the site")
	} else if changed {
		p("Changing what the site reaches in the network")
	}
	// Other files are not the matter of this site.
	err = a.ensureNetworkWith(gently(changing), &spec)
	if _, ok := errors.AsType[notBound](err); ok { // maybe about another site; this one comes next
		slog.Error("files that bind closed sites to the rules for the network", "error", err)
		err = nil
	}
	if err == nil {
		err = a.bindClosedSites(changing, site)
	}
	switch {
	case err == nil:
		return undo, nil
	case !changed && (present.Enabled || !spec.Enabled) && ctx.Err() == nil: // one that is off must not start without them
		// What the site reaches is not the matter of this change, and KeepNetwork goes on trying.
		slog.Error("the rules for what sites reach in the network could not be made again", "error", err)
		p("What the site reaches in the network could not be checked. The dashboard says what is wrong, and the panel tries it again")
		return nothing, nil
	}
	message := "the network of the site cannot be closed in this way on this server: "
	switch {
	case ctx.Value(newSiteKey{}) != nil && present == nil:
		message = "the site was not created, because this server cannot close its network at present. If it is to be open, choose \"Let this site reach everything\" on its tab Network. The reason: "
	case !changed:
		message = "the network of the site is closed, and the rules for that could not be made, so it was not changed: "
	}
	return nil, withUndo(rpc.Failed(message+plain(err), err), undo())
}

// withUndo adds to an error that the rules could not be set back at once either, if so.
func withUndo(err, undoErr error) error {
	if undoErr == nil {
		return err
	}
	const text = ". What the site reaches in the network could not be set back at once either: %s. The panel goes on trying that by itself, and the dashboard says so as long as something is wrong"
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		both := *reported
		both.Message += fmt.Sprintf(text, plain(undoErr))
		return &both
	}
	return rpc.Failed("the site could not be changed"+fmt.Sprintf(text, plain(undoErr)), errors.Join(err, undoErr))
}

// networkFromRecords makes the rules after a change of a site that did not come to its record.
func (a *Agent) networkFromRecords(ctx context.Context, spec api.SiteSpec, uid int) error {
	record, err := a.loadSpec(specPath(spec.Domain))
	if err == nil && record == nil { // it is no site yet, so nobody else would find these
		err = a.freeOpenSites(ctx, []networkSite{{spec: spec, uid: uid}})
	}
	return errors.Join(err, a.ensureNetwork(ctx))
}

// networkAsRecorded reports whether the rules are those of the records, and whether a site has the files that bind it to them
// exactly if its record says closed. Without a load by this process, no change of it can have come to the kernel. seen says
// that the kernel was seen to have these rules.
func (a *Agent) networkAsRecorded(spec api.SiteSpec, uid int) (as, seen bool, err error) {
	record, err := a.loadSpec(specPath(spec.Domain))
	if err != nil {
		return false, false, err
	}
	unit, err := a.exists(networkPath)
	if err != nil {
		return false, false, err
	}
	for _, f := range networkDropIns(spec.User.String(), uid) {
		there, err := a.exists(f.path)
		if err != nil || there != (unit && record != nil && record.Network.Closed) {
			return false, false, err
		}
	}
	sites, err := a.networkSites(nil)
	if err != nil {
		return false, false, err
	}
	rules, err := a.networkFile(sites)
	if err != nil {
		return false, false, err
	}
	present, err := os.ReadFile(a.at(networkRules)) // which the next start of the server loads
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, false, err
	}
	if err == nil && string(present) != string(rules.data) {
		return false, false, nil
	}
	a.networkLock.Lock()
	defer a.networkLock.Unlock()
	return a.networkGiven == "" || a.networkGiven == string(rules.data), a.networkTable != "" && a.networkContent == string(rules.data), nil
}

// openNetwork lets a site reach everything that was closed, or that is new and still counts as closed by its number, once
// its record says so.
func (a *Agent) openNetwork(ctx context.Context, spec api.SiteSpec, uid int, present *api.SiteSpec, p rpc.Progress) error {
	switch {
	case spec.Network.Closed || present != nil && !present.Network.Closed:
		return nil
	case present == nil:
		sites, err := a.networkSites(nil)
		if err == nil && len(sites.closed) == 0 {
			// Nothing is refused to anybody, unless the last rules are still those for a closed site.
			if still, err := a.stillClosed(ctx, []networkSite{{spec: spec, uid: uid}}); err == nil && len(still) == 0 {
				return nil
			}
		}
	default:
		p("Opening the network of the site")
	}
	if err := a.ensureNetwork(gently(ctx)); err != nil {
		if as, seen, unknown := a.networkAsRecorded(spec, uid); unknown == nil && as && seen {
			// It is open, so this is about something else, which KeepNetwork says and tries again.
			slog.Error("not everything about the rules for what sites reach in the network is in place", "error", err)
			return nil
		}
		return rpc.Failed("the site has its new settings, but the rules for what it reaches in the network could not be brought up to date, so it may still be closed. The panel tries it again by itself: "+plain(err), err)
	}
	return nil
}

// sameNetwork reports whether the rules for both are the same.
func sameNetwork(a, b api.SiteSpec) bool {
	target := func(s api.SiteSpec) string { return fmt.Sprint(reachableTarget(s)) }
	return a.Network.Closed == b.Network.Closed && slices.Equal(a.Network.Texts(), b.Network.Texts()) && target(a) == target(b)
}

// stillClosed names the sites that are to be open and that the rules refuse what a closed one is refused: new ones cannot be
// loaded. Whoever is not known as open is closed by his number as long as the rules are for a closed site, so a new site is
// among them.
func (a *Agent) stillClosed(ctx context.Context, open []networkSite) (names []string, err error) {
	a.networkLock.Lock()
	rules := a.networkGiven
	a.networkLock.Unlock()
	if rules == "" { // this agent has loaded none, so the kernel has those of the file, or none
		data, err := os.ReadFile(a.at(networkRules))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		rules = string(data)
	}
	const refuses = " goto site\n"
	if !strings.Contains(rules, refuses) {
		return nil, nil
	}
	isOpen := func(uid int) bool {
		return strings.Contains(rules, fmt.Sprintf("\nadd element inet %s open { %d }", networkTable, uid))
	}
	if table, err := a.listNetwork(ctx); err == nil { // otherwise nft may be gone, and the rules are not
		if !strings.Contains(table, refuses) { // also without a table, as after a start of the server
			return nil, nil
		}
		_, elements, _ := strings.Cut(table, "\nopen: ")
		elements, _, _ = strings.Cut(elements, "\n")
		users := strings.Split(elements, ", ")
		isOpen = func(uid int) bool { return slices.Contains(users, strconv.Itoa(uid)) }
	}
	for _, site := range open {
		if !isOpen(site.uid) {
			names = append(names, site.spec.Domain.String())
		}
	}
	return names, nil
}

// networkTrouble is what is wrong with the rules for all closed sites, or "", and the closed sites that do not start although
// the rules are there again. inPlace: there is a problem, but not with the rules. unknown: nobody has looked yet.
func (a *Agent) networkTrouble() (problem string, inPlace bool, idle []string, unknown bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	problem, inPlace = a.networkProblem, a.networkInPlace
	if (problem == "" || inPlace) && a.networkAway != "" {
		problem, inPlace = "the rules for what sites reach in the network cannot be loaded again: "+a.networkAway, false
	}
	return problem, inPlace, a.networkIdle, !a.networkLooked
}

// networkWarning is what the page of a closed site says if something is wrong with the rules, or "".
func (a *Agent) networkWarning(spec api.SiteSpec) string {
	problem, inPlace, idle, unknown := a.networkTrouble()
	a.mu.Lock()
	still := slices.Contains(a.networkStill, spec.Domain.String())
	a.mu.Unlock()
	switch {
	case !spec.Network.Closed && still:
		return "The network of this site is open, but the site may still be refused what a closed one is refused, because " + problem + ". The panel tries it again by itself."
	case !spec.Network.Closed:
		return ""
	case inPlace:
		return "The network of this site is closed, but " + problem + ". If that is about this site, it could start without them after a restart of the server."
	case problem != "":
		return "The network of this site is closed, but " + problem + ". Until that is repaired, the site may not start after a restart of the server, and it is not certain what it reaches."
	case slices.Contains(idle, spec.Domain.String()):
		return "Something of this site could not start with the server, because the rules for what it reaches in the network were not there. They are there again, but it still does not start. The logs of the site say why."
	case unknown:
		return "The network of this site is closed. Whether the rules for that are in place is not known yet: the agent has only just started and has not looked."
	}
	return ""
}

// networkChanged has KeepNetwork make the rules again soon: a site was added, changed or deleted.
func (a *Agent) networkChanged() {
	select {
	case a.networkPoke <- struct{}{}:
	default: // it will do that anyway
	}
}

// networkRepairs is how many loads there are within networkEvery before what the kernel says does not count any more until
// the next look. Whoever keeps changing the rules, or a list that is never the same twice, must not keep the server busy: the
// kernel also says what a load has changed.
const networkRepairs = 30

// KeepNetwork makes the rules once the server is set up, follows changes of the sites, and brings the table back if
// somebody has removed it. The last is a loop of its own: everything else waits for changeLock, which others can have for
// half an hour, and for systemd.
func (a *Agent) KeepNetwork(ctx context.Context) {
	changed, anew := make(chan struct{}, 1), make(chan struct{}, 1)
	var all sync.WaitGroup
	defer all.Wait()
	all.Go(func() { a.watchNetwork(ctx, changed) })
	all.Go(func() { a.repairNetwork(ctx, changed, anew) })
	due, next, again, looked := true, a.now(), networkEvery, a.now()
	for {
		if due && !a.now().Before(next) {
			err := a.renewNetwork(ctx)
			if ctx.Err() != nil {
				return
			}
			looked = a.now()
			if due = err != nil; !due {
				again = networkEvery
			} else {
				// Soon at first: systemd may only be starting itself again, or the setup has not come to its end.
				next = a.now().Add(again)
				if !errors.Is(err, errNotSetUp) {
					again = min(2*again, networkAgain)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-a.networkPoke:
			due, next = true, a.now()
		case <-anew:
			if !due {
				due, next = true, a.now()
			}
		case <-time.After(networkEvery):
		}
		if !due && a.now().Sub(looked) >= networkAgain {
			looked = a.now()
			if err := a.reportNetwork(); err != nil {
				slog.Error("cannot tell whether closed sites need the rules", "error", err)
			}
		}
	}
}

// repairNetwork looks at the table whenever the kernel says that it has changed, and every networkEvery, and brings it back.
// It waits for nobody but another load, and asks for the rest anew.
func (a *Agent) repairNetwork(ctx context.Context, changed <-chan struct{}, anew chan<- struct{}) {
	look := time.NewTicker(networkEvery)
	defer look.Stop()
	again := networkSoon
	for ctx.Err() == nil {
		stays, err := a.networkStays(ctx)
		if !stays {
			select {
			case anew <- struct{}{}:
			default:
			}
		}
		var soon <-chan time.Time
		deaf := false
		switch {
		case err == nil:
			again = networkSoon
		case errors.Is(err, errGoneAgain) || errors.Is(err, errChangedAgain): // that is heard like any other change
			soon = time.After(networkSoon)
		default:
			// The kernel may only have been busy with the change. Until the next try, it would report each of our own loads.
			soon, deaf = time.After(again), true
			again = min(2*again, networkEvery)
		}
		hears := changed
		if limited := a.networkRepaired >= networkRepairs; deaf || limited {
			if hears = nil; !deaf {
				soon = nil
			}
		}
		select {
		case <-ctx.Done():
		case <-hears:
		case <-soon:
		case <-look.C:
			a.networkRepaired = 0
		}
	}
}

// networkStays reports whether the table is as it was, or is again. Otherwise all of it has to be done anew.
func (a *Agent) networkStays(ctx context.Context) (stays bool, err error) {
	a.networkLock.Lock()
	known, basis, content, loads := a.networkTable != "", a.networkBasis, a.networkContent, a.networkLoads
	a.networkLock.Unlock()
	loaded, whole := false, true
	if known {
		if loaded, err = a.networkLoaded(ctx); err == nil {
			a.networkUnsure = 0
		} else if a.networkUnsure++; a.networkUnsure > 1 {
			// Twice without an answer: the table may be away, and to load the same rules once more does no harm.
			loaded, err = false, nil
		} else if ctx.Err() == nil {
			return false, err // the next look comes soon, and nobody has to hear of this one
		}
		// The server would start with this file. If somebody has changed or deleted it, it is made anew.
		if data, err := os.ReadFile(a.at(networkRules)); err != nil || string(data) != content {
			whole = false
		}
	} else if there, err := a.exists(networkRules); content == "" && (err != nil || !there) {
		return false, err // nothing was ever loaded here, or nobody can tell
	}
	if err == nil && !loaded {
		if known && a.networkUnsure == 0 {
			slog.Warn("somebody has removed or changed the rules for what sites reach in the network, so they are loaded again")
		}
		var good bool
		good, err = a.reloadNetwork(ctx) // after a load that has failed as well
		whole = whole && good
	}
	a.networkLock.Lock()
	a.networkRepaired += a.networkLoads - loads
	a.networkLock.Unlock()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	said := ""
	if err != nil {
		said = plain(err)
	}
	a.mu.Lock()
	before := a.networkAway
	a.networkAway = said
	a.mu.Unlock()
	if err != nil && said != before {
		slog.Error("the rules for what sites reach in the network", "error", err)
	}
	return known && whole && err == nil && a.networkFacts() == basis, err
}

// networkFacts is what the rules have from the server and not from the sites, in words: the range of ports and the numbers of
// people.
func (a *Agent) networkFacts() string {
	data, err := os.ReadFile(a.at(portRange))
	if err != nil {
		data = nil
	}
	return strings.Join(strings.Fields(string(data)), "-") + fmt.Sprint(a.peopleUIDs())
}

// errSitesWait: closed sites were only just started that could not start with the server. The next attempt sees whether
// that has worked.
var errSitesWait = errors.New("closed sites start only now")

// renewNetwork is ensureNetwork for whoever does not have changeLock. What is wrong is said by the server.
func (a *Agent) renewNetwork(ctx context.Context) error {
	_, startErr := a.startOfServer(ctx)
	if startErr != nil && ctx.Err() == nil {
		slog.Warn("systemd does not say how often it has started", "error", startErr)
	}
	setup, err := a.panelSetup()
	if err == nil && !setup.Finished {
		a.sayNetwork("", false, false)
		return errNotSetUp
	}
	a.mu.Lock()
	waited := a.networkWaiting
	a.networkWaiting = ""
	a.mu.Unlock()
	facts := a.networkFacts()
	if err == nil {
		err = func() error {
			release, err := a.acquire(ctx, changeLock)
			if err != nil {
				return err
			}
			defer release()
			return a.ensureNetwork(gently(ctx))
		}()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	a.networkLock.Lock()
	a.networkBasis = facts
	a.networkLock.Unlock()
	_, files := errors.AsType[notBound](err)
	if err != nil && !files {
		slog.Error("the rules for what sites reach in the network are not in place", "error", err)
		sites, sitesErr := a.networkSites(nil)
		still, stillErr := a.stillClosed(ctx, sites.open)
		a.sayNetwork(networkText(err), sitesErr != nil || stillErr != nil || len(sites.closed) > 0 || len(still) > 0, false)
		a.mu.Lock()
		a.networkStill = still
		a.mu.Unlock()
		return err
	}
	a.mu.Lock()
	waiting := a.networkWaiting
	a.mu.Unlock()
	var idle []string
	if waiting != "" && waited != "" {
		idle = strings.Split(waiting, ", ")
	}
	a.mu.Lock()
	a.networkIdle, a.networkStill = idle, nil
	a.mu.Unlock()
	if err := a.reportNetwork(); err != nil {
		return err
	}
	if files {
		slog.Error("the rules for what sites reach in the network are in place, but not the files of all closed sites", "error", err)
		a.sayNetwork("it is not certain that each closed site waits for the rules for what it reaches in the network: "+plain(err), true, true)
		return err
	}
	if waiting != "" {
		return errSitesWait
	}
	// Without an answer it is not known who has waited, and the pages say so. It is asked again.
	return startErr
}

// reportNetwork says how closed sites are once the rules are in place.
func (a *Agent) reportNetwork() error {
	sites, err := a.networkSites(nil)
	problem, loose, inPlace := "", "", err == nil // without one of the records, no new rules can be made either
	if err == nil {
		loose, err = a.looseSites(sites)
	}
	if err != nil {
		problem = "it cannot be told whether closed sites need the rules for what they reach in the network: " + plain(err)
	}
	a.sayNetwork(problem, err != nil || len(sites.closed) > 0, inPlace && err != nil)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.networkLoose = loose
	return err
}

// sayNetwork has the pages say how the rules are.
func (a *Agent) sayNetwork(problem string, closed, inPlace bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.networkProblem, a.networkLooked, a.networkClosed, a.networkInPlace = problem, true, closed, inPlace
}

// watchNetwork listens to the kernel until ctx ends, and says at once when somebody changes the table.
func (a *Agent) watchNetwork(ctx context.Context, changed chan<- struct{}) {
	for wait := networkEvery; ctx.Err() == nil; wait = min(2*wait, networkAgain) {
		since := time.Now()
		err := a.hearNetwork(ctx, func() {
			select {
			case changed <- struct{}{}:
			default: // a look is due already
			}
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(since) > networkAgain {
			wait = networkEvery // it has worked for some time
		}
		slog.Warn("nobody says at once when the rules for what sites reach are changed, until the agent listens again", "next try in", wait, "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// openAll is for root, once the package is gone. First no site needs the rules any more, and then they go.
const openAll = "  rm -f " + unitDir + "/*.d/simple-panel-network.conf " + nftablesDropIn + "\n" +
	"  systemctl disable " + networkUnit + "\n" +
	"  rm -f " + networkPath + " " + networkRules + "\n" +
	"  systemctl daemon-reload\n" +
	"  systemctl stop " + networkUnit + "\n" +
	"  nft delete table inet " + networkTable

// howToOpen is for a removal that has not come to its end, or did not begin.
const howToOpen = "That changes nothing for open sites. To take all of it away, which also opens closed sites, run as root:\n" + openAll

// ForgetNetwork takes everything away again before the package is removed, and says what it has done. If a site is closed,
// all of it stays: without the rules that site would be open, and nobody would have decided that.
func ForgetNetwork(ctx context.Context, r sysrun.Runner) (string, error) {
	a := New(r)
	release, err := a.acquireSaying(ctx, changeLock, time.Minute, nil)
	if err != nil {
		return "", fmt.Errorf("the rules for what sites reach in the network stay: %w. "+howToOpen, err)
	}
	defer release()
	return a.forgetNetwork(ctx)
}

func (a *Agent) forgetNetwork(ctx context.Context) (string, error) {
	sites, err := a.networkSites(nil)
	if err != nil {
		return "", fmt.Errorf("the rules for what sites reach in the network stay, because it cannot be told whether a site is closed: %w. "+howToOpen, err)
	}
	if len(sites.closed) > 0 {
		var names []string
		for _, site := range sites.closed {
			names = append(names, site.spec.Domain.String())
		}
		return "The network of these sites stays closed, also after a restart of the server: " + strings.Join(names, ", ") + ". The rules for that stay with them, in " + networkRules + " and " + networkUnit + ".\n" +
			"To change what a site reaches, install simple-panel again. To let all of them reach everything without it, run as root what follows. A new installation closes them again.\n" + openAll, nil
	}
	if there, err := a.exists(networkPath); err != nil {
		return "", err
	} else if there {
		if err := a.systemctl(ctx, "disable", networkUnit); err != nil {
			slog.Warn("a unit is not disabled before it is removed", "unit", networkUnit, "error", err)
		}
	}
	errs := []error{a.removeDropIn(nftablesDropIn), a.remove(networkPath), a.remove(networkRules), a.freeOpenSites(ctx, sites.open)}
	// Without its file it can be stopped, and does nothing at that.
	errs = append(errs, a.systemctl(ctx, "daemon-reload"))
	if state, err := a.unitState(ctx, networkUnit); err != nil || state.running() || state.failing() {
		errs = append(errs, err, a.systemctl(ctx, "stop", networkUnit))
		_ = a.systemctl(ctx, "reset-failed", networkUnit) // fails if there is nothing to forget
	}
	if ok, err := a.exists(nftProgram); err != nil || ok {
		table, listErr := a.listNetwork(ctx)
		errs = append(errs, err, listErr)
		if table != "" {
			errs = append(errs, a.nft(ctx, "delete", "table", "inet", networkTable))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return "", fmt.Errorf("the rules for what sites reach in the network may still be there: %w. "+howToOpen, err)
	}
	return "", nil
}
