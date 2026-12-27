package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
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

// listNetwork returns the table without what was noted, or "" if there is none.
func (a *Agent) listNetwork(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, networkLoad)
	defer cancel()
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: nftProgram, Args: []string{"--terse", "list", "table", "inet", networkTable}})
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && strings.Contains(exit.Stderr, "No such file or directory") {
		return "", nil
	}
	return res.Stdout, withStderr(err)
}

// loadNetwork loads the file, which is a complete one at every moment, and remembers what the kernel has then.
func (a *Agent) loadNetwork(ctx context.Context) error {
	a.networkLock.Lock()
	defer a.networkLock.Unlock()
	a.networkTable = ""
	if err := a.nft(ctx, "-f", a.at(networkRules)); err != nil {
		return err
	}
	table, err := a.listNetwork(ctx)
	if err != nil {
		return err
	}
	if !strings.Contains(table, "hook output") {
		return errors.New("nft has loaded the rules, but the kernel does not have them")
	}
	a.networkTable = table
	return nil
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
	if err != nil || state.running() {
		return err
	}
	if !first { // otherwise this is what brings the unit, and not a start of the server
		if err := a.recordNetworkStart(closed); err != nil {
			return err
		}
	}
	if err := a.systemctl(ctx, "start", networkUnit); err != nil {
		return err
	}
	return a.startClosedSites(ctx, closed)
}

// recordNetworkStart writes down which sites have waited, before that is repaired. An open one has missed nothing.
func (a *Agent) recordNetworkStart(closed []networkSite) error {
	var names []string
	for _, site := range closed {
		names = append(names, site.spec.Domain.String())
	}
	if ok, err := a.exists(networkRecord); err != nil || ok || len(names) == 0 {
		return err
	}
	return a.writeFile(file{path: networkRecord, data: []byte(strings.Join(names, ", ") + "\n"), mode: 0o600})
}

// networkWaited returns the sites of networkRecord, or "".
func (a *Agent) networkWaited() (string, error) {
	data, err := os.ReadFile(a.at(networkRecord))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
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

// networkChanged has KeepNetwork make the rules again soon: a site was added, changed or deleted.
func (a *Agent) networkChanged() {
	select {
	case a.networkPoke <- struct{}{}:
	default: // it will do that anyway
	}
}

// KeepNetwork makes the rules once the server is set up, follows changes of the sites, and brings the table back if
// somebody has removed it.
func (a *Agent) KeepNetwork(ctx context.Context) {
	removed := make(chan struct{}, 1)
	var watching sync.WaitGroup
	defer watching.Wait()
	watching.Go(func() { a.watchNetwork(ctx, removed) })
	due, next, again := true, a.now(), networkEvery
	for {
		if due && !a.now().Before(next) {
			err := a.renewNetwork(ctx)
			if ctx.Err() != nil {
				return
			}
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
		case <-time.After(networkEvery):
		}
		// Also while something else could not be done: what closed sites are kept from must not wait for that.
		if !a.networkStays(ctx) && !due {
			due, next = true, a.now()
		}
	}
}

// networkStays reports whether the table is as it was, or is again. Otherwise all of it has to be done anew.
func (a *Agent) networkStays(ctx context.Context) bool {
	a.networkLock.Lock()
	known := a.networkTable != ""
	a.networkLock.Unlock()
	if !known {
		return false
	}
	loaded, err := a.networkLoaded(ctx)
	if err == nil && !loaded {
		slog.Warn("somebody has removed or changed the rules for what sites reach in the network, so they are loaded again")
		err = a.loadNetwork(ctx)
	}
	if err != nil && ctx.Err() == nil {
		slog.Error("the rules for what sites reach in the network", "error", err)
	}
	return err == nil && a.networkPorts() == a.networkRange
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
	problem := ""
	if err != nil && !errors.Is(err, errNotSetUp) {
		problem = networkText(err)
		slog.Error("the rules for what sites reach in the network are not in place", "error", err)
	}
	a.networkRange = ports
	a.mu.Lock()
	defer a.mu.Unlock()
	a.networkProblem = problem
	return err
}

// watchNetwork listens to the kernel until ctx ends, and says at once when somebody deletes the table or a part of it.
func (a *Agent) watchNetwork(ctx context.Context, removed chan<- struct{}) {
	for ctx.Err() == nil {
		err := a.hearRemovals(ctx, func() {
			select {
			case removed <- struct{}{}:
			default: // a look is due already
			}
		})
		if ctx.Err() != nil {
			return
		}
		slog.Warn("nobody says at once when the rules for what sites reach are removed, until the agent listens again", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(networkEvery):
		}
	}
}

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
		return "The network of these sites stays closed, by " + networkUnit + " and " + networkRules + ": " + strings.Join(names, ", "), nil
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
