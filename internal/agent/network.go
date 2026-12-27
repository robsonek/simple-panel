package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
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

	// networkLoad is how long a load may take. A thousand sites took two seconds on a busy machine.
	networkLoad = 30 * time.Second
)

// How often KeepNetwork looks at the table, and how long it waits at most to try again what has failed. Replaced by tests.
var networkEvery, networkAgain = 10 * time.Second, 5 * time.Minute

type networkData struct {
	Open, Closed []int // the users
	Names        map[int]ident.Domain

	FirstUID, LastUID, FirstPort, LastPort int
	Private4, Private6, Translated         string // see below
}

// The networks that are not the internet, and the IPv4 ones among them as NAT64 and 6to4 write them.
const (
	private4 = "0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/3"
	private6 = "::/96, fc00::/7, fe80::/10, fec0::/10, ff00::/8"

	translated = "64:ff9b::/104, 64:ff9b::a00:0/104, 64:ff9b::6440:0/106, 64:ff9b::7f00:0/104, 64:ff9b::a9fe:0/112, 64:ff9b::ac10:0/108, " +
		"64:ff9b::c0a8:0/112, 64:ff9b::e000:0/99, 64:ff9b:1::/48, 2002:a00::/24, 2002:6440::/26, 2002:7f00::/24, 2002:a9fe::/32, 2002:ac10::/28, 2002:c0a8::/32"
)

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
		files = append(files, file{path: filepath.Join(unitDir, unit+".d", "simple-panel-network.conf"), data: data, mode: 0o644})
	}
	return files
}

// networkSites are the sites with a user, by whether they are closed.
type networkSites struct{ open, closed []networkSite }

type networkSite struct {
	spec api.SiteSpec
	uid  int
}

// networkSites reads all records. If one cannot be read, there is no answer: that site would be cut off, or open.
func (a *Agent) networkSites() (sites networkSites, err error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return sites, err
	}
	err = a.eachSpec(func(spec api.SiteSpec) {
		acct, ok := accts.Users[spec.User.String()]
		switch site := (networkSite{spec, acct.UID}); {
		case !ok: // it is being created or deleted, and nothing of it runs
		case spec.Network.Closed:
			sites.closed = append(sites.closed, site)
		default:
			sites.open = append(sites.open, site)
		}
	})
	if errors.Is(err, fs.ErrNotExist) {
		return sites, nil // no site was ever made here
	}
	return sites, err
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
	data := networkData{Names: map[int]ident.Domain{}, FirstUID: minUID, LastUID: maxUID, FirstPort: first, LastPort: last, Private4: private4, Private6: private6, Translated: translated}
	numbers := func(sites []networkSite) (uids []int) {
		for _, site := range sites {
			uids = append(uids, site.uid)
			data.Names[site.uid] = site.spec.Domain
		}
		slices.Sort(uids)
		return uids
	}
	data.Open, data.Closed = numbers(sites.open), numbers(sites.closed)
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
// If the kernel does not take the rules, nothing at all has changed: there is no unit and no drop-in that something could
// wait for. A site depends on the unit only once its rules were seen to be there, and an open one is freed before.
func (a *Agent) ensureNetwork(ctx context.Context) error {
	if ok, err := a.exists(nftProgram); err != nil {
		return err
	} else if !ok {
		return errors.New("the package nftables is not installed. To install it, run on the server: sudo apt-get install nftables")
	}
	sites, err := a.networkSites()
	if err != nil {
		return fmt.Errorf("the record of a site cannot be read, so they stay as they were: %w", err)
	}
	rules, err := a.networkFile(sites)
	if err != nil {
		return err
	}
	previous, err := os.ReadFile(a.at(networkRules))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fresh := errors.Is(err, fs.ErrNotExist)
	if string(previous) != string(rules.data) {
		if err := a.testNetwork(ctx, rules); err != nil {
			return err
		}
		if err := a.writeFile(rules); err != nil {
			return err
		}
	}
	if err := a.freeOpenSites(ctx, sites.open); err != nil {
		return err
	}
	if err := a.loadNetwork(ctx); err != nil {
		if _, ok := errors.AsType[notSeen](err); ok {
			return err // the one from before would be wrong for a site that was closed since
		}
		if fresh {
			return errors.Join(err, a.remove(networkRules))
		}
		if string(previous) != string(rules.data) {
			rules.data = previous
			err = errors.Join(err, a.writeFile(rules))
		}
		return err
	}
	first, err := a.writeNetworkUnits(ctx)
	if err != nil {
		return err
	}
	// Before the start of the unit, which may fail: closed sites have to wait for the rules nevertheless.
	if err := a.bindClosedSites(ctx, sites.closed); err != nil {
		return err
	}
	return a.startNetworkUnit(ctx, sites.closed, first)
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
	return table, nil
}

// notSeen is why it is not known whether rules are there that nft has loaded. So nothing is wrong with the file.
type notSeen struct{ error }

func (e notSeen) Unwrap() error { return e.error }

// loadNetwork loads the file, which is a complete one at every moment, and remembers what the kernel has then. If the file is
// a new one, it does so until the kernel has the same twice: what somebody changes between a load and the first look would
// otherwise count as right from then on.
func (a *Agent) loadNetwork(ctx context.Context) error {
	a.networkLock.Lock()
	defer a.networkLock.Unlock()
	a.networkTable = ""
	content, err := os.ReadFile(a.at(networkRules))
	if err != nil {
		return err
	}
	seen := ""
	if a.networkContent == string(content) {
		seen = a.networkSeen
	}
	for range 4 {
		if err := a.nft(ctx, "-f", a.at(networkRules)); err != nil {
			return err
		}
		table, err := a.listNetwork(ctx)
		if err == nil && !strings.Contains(table, "hook output") {
			err = errors.New("nft has loaded the rules, but the kernel does not have them")
		}
		if err != nil {
			return notSeen{err}
		}
		if table == seen {
			a.networkTable, a.networkSeen, a.networkContent = table, table, string(content)
			return nil
		}
		seen = table
	}
	return notSeen{errors.New("somebody changes the rules again as soon as they are loaded")}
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
	a.networkReload = true
	return a.writeFile(f)
}

// reloadForNetwork has systemd read what was written since it has done so last, also by an attempt that has failed.
func (a *Agent) reloadForNetwork(ctx context.Context) error {
	if !a.networkReload {
		return nil
	}
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	a.networkReload = false
	return nil
}

// startNetworkUnit makes sure that the unit counts as started. If it had not, what needs it did not start with the server.
func (a *Agent) startNetworkUnit(ctx context.Context, closed []networkSite, first bool) error {
	state, err := a.unitState(ctx, networkUnit)
	if err != nil {
		return err
	}
	if state.active == "activating" {
		// The server is only starting. This waits for the end of it, and what needs the unit then goes on by itself.
		if err := a.systemctl(ctx, "start", networkUnit); err == nil {
			return nil
		}
		if state, err = a.unitState(ctx, networkUnit); err != nil {
			return err
		}
	}
	if state.running() {
		return nil
	}
	if !first { // otherwise this is what brings the unit, and not a start of the server
		if err := a.recordNetworkStart(ctx, closed, state); err != nil {
			return err
		}
	}
	if err := a.systemctl(ctx, "start", networkUnit); err != nil {
		return err
	}
	return a.startClosedSites(ctx, closed)
}

// recordNetworkStart writes down which sites have waited, before that is repaired. An open one has missed nothing, and
// neither has one that is turned off, or whose PHP runs. If the unit was only never started, a site without PHP has not
// asked for it.
func (a *Agent) recordNetworkStart(ctx context.Context, closed []networkSite, state unitState) error {
	var names []string
	for _, site := range closed {
		waited := site.spec.Enabled && state.failing()
		if site.spec.Enabled && runsPHP(site.spec) {
			socket, err := a.unitState(ctx, fpmUnit(site.spec.User.String())+".socket")
			if err != nil {
				return err
			}
			waited = !socket.running()
		}
		if waited {
			names = append(names, site.spec.Domain.String())
		}
	}
	if present, err := a.networkWaited(ctx); err != nil || present != "" || len(names) == 0 {
		return err
	}
	return a.writeFile(file{path: networkRecord, data: []byte(a.startOfServer(ctx) + "\n" + strings.Join(names, ", ") + "\n"), mode: 0o600})
}

// startOfServer is another text after each start of the system, also after one that keeps the kernel and /run ("systemctl
// soft-reboot"). It asks systemd only once: such a start ends the agent as well.
func (a *Agent) startOfServer(ctx context.Context) string {
	a.networkBoot.Do(func() {
		a.networkStart = a.bootID()
		// Versions of systemd without it have no such start.
		if res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--property=SoftRebootsCount"}}); err == nil {
			a.networkStart += " " + strings.TrimSpace(res.Stdout)
		}
	})
	return a.networkStart
}

// networkWaited returns the sites of networkRecord, or "".
func (a *Agent) networkWaited(ctx context.Context) (string, error) {
	data, err := os.ReadFile(a.at(networkRecord))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	start, names, _ := strings.Cut(string(data), "\n")
	if err != nil || start != a.startOfServer(ctx) {
		return "", err
	}
	return strings.TrimSpace(names), nil
}

// freeOpenSites takes the dependency away from sites that are open.
func (a *Agent) freeOpenSites(ctx context.Context, open []networkSite) error {
	for _, site := range open {
		for _, f := range networkDropIns(site.spec.User.String(), site.uid) {
			if there, err := a.exists(f.path); err != nil {
				return err
			} else if !there {
				continue
			}
			a.networkReload = true
			if err := a.removeDropIn(f.path); err != nil {
				return err
			}
		}
	}
	return a.reloadForNetwork(ctx)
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

// bindClosedSites makes closed sites wait for the rules at the next start of the server. It restarts nothing.
func (a *Agent) bindClosedSites(ctx context.Context, closed []networkSite) error {
	for _, site := range closed {
		for _, f := range networkDropIns(site.spec.User.String(), site.uid) {
			if err := a.writeNetworkUnit(ctx, f); err != nil {
				return err
			}
		}
	}
	return a.reloadForNetwork(ctx)
}

// startClosedSites starts what could not start with the server because the rules were not there. Nobody waits for it: a
// program can take long, and a unit that somebody has turned off stays off.
func (a *Agent) startClosedSites(ctx context.Context, closed []networkSite) error {
	var units []string
	for _, site := range closed {
		if !site.spec.Enabled {
			continue
		}
		user := site.spec.User.String()
		if runsPHP(site.spec) {
			units = append(units, fpmUnit(user)+".socket", fpmUnit(user)+".service")
		}
		redis, _, err := a.loadRedis(user)
		if err != nil {
			return err
		}
		for _, instance := range redis {
			units = append(units, redisUnit(user, instance.Name)+".service")
		}
		programs, _, err := a.loadPrograms(user)
		if err != nil {
			return err
		}
		for _, program := range programs {
			if program.Enabled {
				units = append(units, programUnit(user, program.Name.String()))
			}
		}
	}
	if len(units) == 0 {
		return nil
	}
	return a.systemctl(ctx, append([]string{"--no-block", "start"}, units...)...)
}

// networkFilesOf are the files of a site that has them because it is closed. Before there is a unit that they could name,
// there are none: with them, the site could not start at all.
func (a *Agent) networkFilesOf(spec api.SiteSpec, uid int) ([]file, error) {
	if there, err := a.exists(networkPath); err != nil || !there || !spec.Network.Closed {
		return nil, err
	}
	return networkDropIns(spec.User.String(), uid), nil
}

// looseSites says which closed sites could start without the rules, or returns "": somebody has changed their files, which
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
	return "these closed sites could start without the rules for what they reach in the network, because somebody has changed or deleted a file simple-panel-network.conf of theirs: " + strings.Join(names, ", ") + ". The page of the site names the file, and applying the settings of the site again writes it anew", nil
}

// networkChanged has KeepNetwork make the rules again soon: a site was added, changed or deleted.
func (a *Agent) networkChanged() {
	select {
	case a.networkPoke <- struct{}{}:
	default: // it will do that anyway
	}
}

// networkRepairs is how often within networkEvery the rules are loaded again because of what the kernel says. Whoever keeps
// changing them, or a list that is never the same twice, must not keep the server busy: the kernel also says what a load
// has changed.
const networkRepairs = 30

// KeepNetwork makes the rules once the server is set up, follows changes of the sites, and brings the table back if
// somebody has removed it.
func (a *Agent) KeepNetwork(ctx context.Context) {
	removed := make(chan struct{}, 1)
	var watching sync.WaitGroup
	defer watching.Wait()
	watching.Go(func() { a.watchNetwork(ctx, removed) })
	look := time.NewTicker(networkEvery)
	defer look.Stop()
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
			continue
		case <-removed:
			if a.networkRepaired >= networkRepairs {
				continue
			}
		case <-look.C:
			a.networkRepaired = 0
		}
		// Also while something else could not be done: what closed sites are kept from must not wait for that.
		stays := a.networkStays(ctx)
		switch {
		case due:
		case !stays:
			due, next = true, a.now()
		case a.now().Sub(looked) >= networkAgain:
			looked = a.now()
			if err := a.reportNetwork(); err != nil {
				slog.Error("cannot tell whether closed sites need the rules", "error", err)
			}
		}
	}
}

// networkStays reports whether the table is as it was, or is again. Otherwise all of it has to be done anew.
func (a *Agent) networkStays(ctx context.Context) bool {
	a.networkLock.Lock()
	known := a.networkTable != ""
	a.networkLock.Unlock()
	loaded, err := false, error(nil)
	if known {
		loaded, err = a.networkLoaded(ctx)
	} else if there, existsErr := a.exists(networkRules); existsErr != nil || !there {
		return false // nothing was ever loaded here, or nobody can tell
	}
	if err == nil && !loaded {
		if known {
			slog.Warn("somebody has removed or changed the rules for what sites reach in the network, so they are loaded again")
		}
		a.networkRepaired++
		// After a load that has failed as well: the file is a complete one at every moment.
		err = a.loadNetwork(ctx)
	}
	said := ""
	if err != nil {
		said = plain(err)
	}
	if ctx.Err() == nil && said != a.networkSaid {
		if a.networkSaid = said; err != nil {
			slog.Error("the rules for what sites reach in the network", "error", err)
		}
	}
	return known && err == nil && a.networkPorts() == a.networkRange
}

// networkPorts is the range of ports that the rules have, in words.
func (a *Agent) networkPorts() string {
	data, err := os.ReadFile(a.at(portRange))
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(data)), "-")
}

// renewNetwork is ensureNetwork for whoever does not have changeLock. What is wrong is said by the server.
func (a *Agent) renewNetwork(ctx context.Context) error {
	setup, err := a.panelSetup()
	if err == nil && !setup.Finished {
		a.sayNetwork("", false)
		return errNotSetUp
	}
	ports := a.networkPorts()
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
	a.networkRange = ports
	if err == nil {
		return a.reportNetwork()
	}
	slog.Error("the rules for what sites reach in the network are not in place", "error", err)
	sites, sitesErr := a.networkSites()
	a.sayNetwork(networkText(err), sitesErr != nil || len(sites.closed) > 0)
	return err
}

// reportNetwork says how closed sites are once the rules are in place.
func (a *Agent) reportNetwork() error {
	sites, err := a.networkSites()
	problem := ""
	if err == nil {
		problem, err = a.looseSites(sites)
	}
	if err != nil {
		problem = "it cannot be told whether closed sites need the rules for what they reach in the network: " + plain(err)
	}
	a.sayNetwork(problem, err != nil || len(sites.closed) > 0)
	return err
}

// sayNetwork has the pages say how the rules are.
func (a *Agent) sayNetwork(problem string, closed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.networkProblem, a.networkLooked, a.networkClosed = problem, true, closed
}

// watchNetwork listens to the kernel until ctx ends, and says at once when somebody changes the table.
func (a *Agent) watchNetwork(ctx context.Context, removed chan<- struct{}) {
	for wait := networkEvery; ctx.Err() == nil; wait = min(2*wait, networkAgain) {
		since := time.Now()
		err := a.hearNetwork(ctx, func() {
			select {
			case removed <- struct{}{}:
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

// ForgetNetwork takes everything away again before the package is removed, and says what it has done. If a site is closed,
// all of it stays: without the rules that site would be open, and nobody would have decided that.
func ForgetNetwork(ctx context.Context, r sysrun.Runner) (string, error) {
	a := New(r)
	release, err := a.acquireSaying(ctx, changeLock, time.Minute, nil)
	if err != nil {
		return "", err
	}
	defer release()
	return a.forgetNetwork(ctx)
}

func (a *Agent) forgetNetwork(ctx context.Context) (string, error) {
	sites, err := a.networkSites()
	if err != nil {
		return "", fmt.Errorf("the rules for what sites reach in the network stay, because it cannot be told whether a site is closed: %w", err)
	}
	if len(sites.closed) > 0 {
		var names []string
		for _, site := range sites.closed {
			names = append(names, site.spec.Domain.String())
		}
		return "The network of these sites stays closed, also after a restart of the server: " + strings.Join(names, ", ") + ". The rules for that stay with them, in " + networkRules + " and " + networkUnit + ".\n" +
			"To change what a site reaches, install simple-panel again. To let all of them reach everything without it, run as root:\n" + openAll, nil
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
	return "", errors.Join(errs...)
}
