package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	mariadbService = "mariadb.service"

	// refreshTimer starts "simple-panel hook refresh" a while after the last time
	// it was armed.
	refreshTimer = "simple-panel-refresh.timer"

	refreshDir    = "/run/simple-panel-refresh"
	waitingFile   = refreshDir + "/waiting-since"
	fpmTestConfig = refreshDir + "/fpm-test.conf"

	// triedFile names the services that a refresh got to before its time was over, after
	// a line with the packagesStamp for which it did.
	triedFile = refreshDir + "/tried"

	mariadbProgram = "/usr/sbin/mariadbd"

	// maxWait is how long the refresh waits for the package manager.
	maxWait = time.Hour

	// siteBatch is how many services of sites are restarted at a time.
	siteBatch = 5

	nobody = 65534

	dpkgStatus = "/var/lib/dpkg/status"

	// packagedUnitDir is where packages put their units.
	packagedUnitDir = "/usr/lib/systemd/system"

	// nginxTests is how often the configuration of nginx is tested before its
	// restart is given up, because somebody may be editing it.
	nginxTests = 3

	deletedMark = " (deleted)"
)

// packageLocks are held while packages are installed or removed.
var packageLocks = []string{"/var/lib/dpkg/lock-frontend", "/var/lib/dpkg/lock", "/run/unattended-upgrades.lock"}

// Replaced by tests.
var (
	testDelay = 2 * time.Second

	// restartLimit is how long the refresh waits for one restart, and checkLimit
	// for one question or test. A user of a site controls its processes, which
	// can be slow to stop or to start. systemd goes on with a job whose
	// systemctl was ended.
	restartLimit = time.Minute
	checkLimit   = 30 * time.Second
)

var (
	stockUnitName = regexp.MustCompile(`^php[0-9]+\.[0-9]+-fpm\.service$`)
	unitProgram   = regexp.MustCompile(`(?m)^ExecStart=/usr/sbin/php-fpm([0-9]+\.[0-9]+) `)
)

// report takes a line about what the refresh did, or about what it could not do.
type report func(failed bool, message string)

// PostDpkg is what "simple-panel hook post-dpkg" does, which apt calls after
// dpkg. One upgrade runs dpkg many times, and a service that is restarted each
// time runs into the start limit of systemd and stays down. So this only (re)arms
// the timer of Refresh, which therefore runs once, after the last of them. On a
// server that was not set up it does nothing.
func (a *Agent) PostDpkg(ctx context.Context) error {
	if ok, err := a.exists(nginxConf); err != nil || !ok {
		return err
	}
	return a.armRefresh(ctx)
}

func (a *Agent) armRefresh(ctx context.Context) error {
	return a.systemctl(ctx, "--no-block", "restart", refreshTimer)
}

// Refresh follows up on installations and upgrades of packages. Packages arrive
// through unattended-upgrades without the panel, and their scripts know nothing
// of the services of the sites. A process goes on using the files that it has
// loaded, so a security fix is installed but not active until the service is
// restarted.
//
// It waits until no package manager works and dpkg has nothing half done, by
// arming its timer again, for up to an hour; after that it restarts what is safe,
// and comes back if MariaDB had to be left alone because a lock was still held, or if
// its own time was over before it got to every service. What refuses its restart is recorded, and
// KeepRestarts has it tried again.
// It then masks the stock PHP-FPM services that a package brought, and restarts
// MariaDB, nginx, the PHP of sites, their Redis, their PostgreSQL and their programs, in this order, that use a
// program or library that was replaced. Each at most once, and only if
// what it would start can start: a process that works, be it with an old file, is
// better than none. So the database servers, the configuration of nginx, every version of PHP and
// the pool of every site are tested first. It then checks that they run. No step waits
// for long, so that none holds up the rest. On a server that was not set up it does
// nothing.
//
// The agent may run an operation at the same time. Every step holds changeLock, so none
// meets files that are half changed: a service that is restarted with those would keep
// them, although the agent may put the previous ones back. Between the steps:
//   - systemd handles the jobs of a unit one at a time, and merges a restart
//     with a reload or restart that waits, which then succeeds as well.
//   - try-restart only acts on a unit that runs, so a service that the agent is
//     stopping or has removed is not started by it. Only a unit that failed or
//     is about to be started again is started a second time.
//   - Nothing here writes a file of the agent.
func (a *Agent) Refresh(ctx context.Context, report report) {
	switch ok, err := a.exists(nginxConf); {
	case err != nil:
		report(true, "cannot tell whether the server is set up: "+err.Error())
		return
	case !ok:
		return
	}
	before := a.packagesStamp()
	hold, wait := a.waitForPackages(ctx, report)
	again := wait
	if !wait {
		a.maskStockUnits(ctx, report)
		databases, left := a.restartOutdated(ctx, before, hold, report)
		if databases {
			// The next runs of the hour say nothing about it.
			if err := a.startWaiting(); err != nil {
				report(true, err.Error())
			}
		}
		if left {
			report(false, "not every service could be looked at in time, going on with the others shortly")
		}
		again = databases || left
		// The timer is lost if it elapses while this runs.
		again = again || a.packagesStamp() != before
	}
	if !again {
		return
	}
	// The run may have used up its time.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkLimit)
	defer cancel()
	if err := a.armRefresh(ctx); err != nil {
		report(true, "cannot try again later: "+err.Error())
	}
}

// startWaiting records from when on the hour of waiting counts.
func (a *Agent) startWaiting() error {
	return a.writeRefreshFile(waitingFile, []byte(strconv.FormatInt(time.Now().Unix(), 10)))
}

// packagesStamp changes whenever dpkg has done something.
func (a *Agent) packagesStamp() string {
	info, err := os.Stat(a.at(dpkgStatus))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d", info.ModTime().UnixNano(), info.Size())
}

// held says which services must not be restarted, because their packages are not
// ready.
type held struct {
	// reason is why the wait was given up, "" if there was nothing to wait for.
	reason string
	locked bool // a package manager still holds a lock

	nginx, mariadb, redis, postgres bool

	php map[string]bool // by version
}

// waitForPackages says whether the restarts have to wait for the package
// manager. If they have waited too long, it says what to leave alone.
func (a *Agent) waitForPackages(ctx context.Context, report report) (hold held, wait bool) {
	var reasons []string
	busy := false
	for _, path := range packageLocks {
		locked, err := a.locked(path)
		if err != nil {
			report(true, fmt.Sprintf("cannot tell whether %s is locked: %v", path, err))
		}
		busy = busy || locked
	}
	if busy {
		reasons = append(reasons, "a package manager still works")
	}
	check, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	states, err := apt.States(check, a.run)
	if err != nil {
		report(true, err.Error())
		reasons = append(reasons, "it is not known whether dpkg has finished")
	}
	var broken []string
	for _, name := range slices.Sorted(maps.Keys(states)) {
		if apt.Broken(states[name]) {
			broken = append(broken, name)
		}
	}
	if len(broken) > 0 {
		reasons = append(reasons, "dpkg has not finished "+strings.Join(broken, ", "))
	}
	if len(reasons) == 0 {
		if err := a.remove(waitingFile); err != nil {
			report(true, err.Error())
		}
		return held{}, false
	}
	reason := strings.Join(reasons, " and ")

	data, err := os.ReadFile(a.at(waitingFile))
	since, parseErr := strconv.ParseInt(string(data), 10, 64)
	if err != nil || parseErr != nil {
		err := a.startWaiting()
		if err == nil {
			report(false, "waiting to restart services: "+reason)
			return held{}, true
		}
		report(true, err.Error()) // without the file the wait would never end
	} else if time.Since(time.Unix(since, 0)) < maxWait {
		return held{}, true
	}
	if err := a.remove(waitingFile); err != nil {
		report(true, err.Error())
	}
	hold = held{reason: reason, locked: busy, mariadb: busy || slices.ContainsFunc(broken, ofMariaDB), php: map[string]bool{}}
	for _, name := range broken {
		switch {
		case strings.HasPrefix(name, "nginx"):
			hold.nginx = true
		case slices.Contains(apt.RedisPackages(), name):
			hold.redis = true
		case slices.Contains(apt.PostgreSQLPackages(), name):
			hold.postgres = true
		case strings.HasPrefix(name, "php"):
			version, _, _ := strings.Cut(strings.TrimPrefix(name, "php"), "-")
			hold.php[version] = true
		}
	}
	return hold, false
}

func (a *Agent) writeRefreshFile(path string, data []byte) error {
	if err := os.MkdirAll(a.at(refreshDir), 0o755); err != nil {
		return err
	}
	return a.writeFile(file{path: path, data: data, mode: 0o644})
}

// maskStockUnits masks the PHP-FPM services of PHP packages, and that of Redis, which no site uses.
func (a *Agent) maskStockUnits(ctx context.Context, report report) {
	paths, err := filepath.Glob(a.at(filepath.Join(packagedUnitDir, "php*-fpm.service")))
	if err != nil {
		report(true, err.Error())
		return
	}
	for _, path := range paths {
		unit := filepath.Base(path)
		if !stockUnitName.MatchString(unit) || a.masked(unit) {
			continue
		}
		if err := a.systemctlWithin(ctx, restartLimit, "mask", "--now", unit); err != nil {
			report(true, fmt.Sprintf("cannot mask %s: %v", unit, err))
			continue
		}
		report(false, "masked "+unit+", which no site uses")
	}
	if what, err := a.guardRedis(ctx); err != nil {
		report(true, fmt.Sprintf("cannot keep %s from running: %v", apt.RedisService, err))
	} else if what != "" {
		report(false, what+", which every site could reach")
	}
}

// outdated is a service that runs a replaced file.
type outdated struct {
	unit, file string
	pid        int
}

// refreshRun is one pass over the services. If the time is over before its end, the
// next pass begins with those that this one did not get to. Whatever holds up the
// others, such as many slow sites, is therefore tried once, and the passes end.
type refreshRun struct {
	a      *Agent
	report report
	stamp  string          // of the packages at the start
	tried  map[string]bool // by unit, in this pass and those before it
	busy   map[string]bool // those that something else needs now
	left   bool            // a service was not tried
}

func (a *Agent) newRefreshRun(stamp string, report report) *refreshRun {
	r := &refreshRun{a: a, report: report, stamp: stamp, tried: map[string]bool{}, busy: map[string]bool{}}
	data, err := os.ReadFile(a.at(triedFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		report(true, err.Error())
	}
	// After another upgrade, what was tried for the last one says nothing.
	last, units, _ := strings.Cut(string(data), "\n")
	if last != stamp {
		return r
	}
	for unit := range strings.FieldsSeq(units) {
		r.tried[unit] = true
	}
	return r
}

// step does something about these services while the agent changes nothing. If the time
// is over before it has ended, they count as not tried.
func (r *refreshRun) step(ctx context.Context, services []outdated, do func()) {
	untried := func(s outdated) bool { return !r.tried[s.unit] }
	if ctx.Err() == nil {
		release, err := r.a.acquireWithin(ctx, changeLock, changeLockWait)
		switch {
		case err == nil:
			do()
			release()
		case ctx.Err() == nil:
			r.report(true, fmt.Sprintf("not restarting %s now, because another command is changing this server", unitNames(services)))
			r.left = true
			return
		}
	}
	if ctx.Err() != nil {
		r.left = r.left || slices.ContainsFunc(services, untried)
		return
	}
	for _, s := range services {
		r.tried[s.unit] = !r.busy[s.unit]
	}
	maps.DeleteFunc(r.tried, func(_ string, tried bool) bool { return !tried })
}

// later leaves a service to the next pass, because something else needs it now.
func (r *refreshRun) later(s outdated) {
	r.busy[s.unit], r.left = true, true
}

// end keeps what was tried for the next pass if there is to be one.
func (r *refreshRun) end() {
	err := r.a.remove(triedFile)
	if r.left {
		err = r.a.writeRefreshFile(triedFile, []byte(r.stamp+"\n"+strings.Join(slices.Sorted(maps.Keys(r.tried)), "\n")))
	}
	if err != nil {
		r.report(true, err.Error())
	}
}

// restartOutdated restarts the services that run replaced files. databases is true if
// MariaDB is one of them and has to wait for a package manager, and left if the time was
// over before every service was tried.
func (a *Agent) restartOutdated(ctx context.Context, stamp string, hold held, report report) (databases, left bool) {
	// The line about a wait that was given up, unless MariaDB says it below.
	gaveUp := func() {
		if hold.reason != "" {
			report(true, "after waiting for long, restarting what is safe although "+hold.reason)
		}
	}
	var units []string
	if there, err := a.isInstalled(a.mariadbServer()); there {
		units = append(units, mariadbService)
	} else if err != nil {
		report(true, err.Error()) // it goes on with the others
	}
	units = append(units, nginxService)
	for _, pattern := range []string{"sp-fpm-*.service", "sp-redis-*.service", postgresUnit("*"), programUnit("*", "*")} {
		paths, err := filepath.Glob(a.at(filepath.Join(unitDir, pattern)))
		if err != nil {
			gaveUp()
			report(true, err.Error())
			return hold.locked, false
		}
		for _, path := range paths {
			units = append(units, filepath.Base(path))
		}
	}
	states, err := a.mainProcesses(ctx, units)
	if err != nil {
		gaveUp()
		report(true, "cannot ask systemd about the services: "+err.Error())
		return hold.locked, ctx.Err() != nil
	}

	servers, sites, instances, postgres, programs := a.sortOutdated(units, states, report)
	refused := refusals{map[string]string{}, map[string]bool{}}
	defer func() {
		if err := a.recordRefusals(refused, slices.Concat(servers, sites, instances, postgres, programs)); err != nil {
			report(true, "cannot record which services run an old program: "+err.Error())
		}
	}()
	for _, s := range servers {
		if hold.locked && s.unit == mariadbService {
			databases = true
			report(true, fmt.Sprintf("not restarting %s, which uses a replaced %q: after waiting for long, %s; trying again later",
				s.unit, s.file, hold.reason))
			refused.add(hold.reason, s)
		}
	}
	if !databases {
		gaveUp()
	}
	// MariaDB and nginx first: every site depends on them, and nothing that a
	// user of a site does can hold them up.
	run := a.newRefreshRun(stamp, report)
	for _, s := range servers {
		if s.unit == mariadbService && hold.mariadb || s.unit == nginxService && hold.nginx {
			if !hold.locked || s.unit == nginxService {
				report(true, fmt.Sprintf("not restarting %s, which uses a replaced %q, while its packages are not ready", s.unit, s.file))
				refused.add("its packages are not ready", s)
			}
			continue
		}
		test := a.testMariaDB
		if s.unit == nginxService {
			test = func(ctx context.Context) error {
				if err := a.testNginxPatiently(ctx); err != nil {
					return err
				}
				return a.nginxComesBack(ctx)
			}
		}
		run.step(ctx, []outdated{s}, func() {
			if s.unit != nginxService {
				release, what, err := a.holdDatabases(ctx)
				if ctx.Err() != nil {
					return
				}
				if err != nil || what != "" {
					report(err != nil, fmt.Sprintf("not restarting %s, which uses a replaced %q, now: %s", s.unit, s.file, cmp.Or(what, fmt.Sprint(err))))
					run.later(s)
					return
				}
				defer release()
			}
			if err := test(ctx); ctx.Err() != nil {
				return // that is no answer, and step remembers that it was not tried
			} else if err != nil {
				report(true, fmt.Sprintf("not restarting %s, which uses a replaced %q: %v", s.unit, s.file, err))
				refused.add(plain(err), s)
				return
			}
			refused.started[s.unit] = true
			a.restart(ctx, []outdated{s}, report)
		})
	}

	// Those that an earlier pass did not get to come first.
	slices.SortStableFunc(sites, func(x, y outdated) int { return order(run.tried[x.unit]) - order(run.tried[y.unit]) })
	versions, cut := a.startable(ctx, sites, hold, refused, report)
	run.left = run.left || cut
	slices.SortStableFunc(versions, func(x, y versionSites) int {
		return order(run.tried[x.sites[0].unit]) - order(run.tried[y.sites[0].unit])
	})
	for _, v := range versions {
		rest := v.sites
		for len(rest) > 0 {
			batch := rest[:min(siteBatch, len(rest))]
			rest = rest[len(batch):]
			runs := true
			run.step(ctx, batch, func() {
				if ready := a.withWorkingPool(ctx, v.version, batch, refused, report); len(ready) > 0 {
					for _, s := range ready {
						refused.started[s.unit] = true
					}
					runs = a.restart(ctx, ready, report)
				}
			})
			if !runs && ctx.Err() == nil && len(rest) > 0 {
				report(true, fmt.Sprintf("not restarting %s: no site of PHP %s that was restarted before them is known to run again",
					unitNames(rest), v.version))
				refused.add("no site with PHP "+v.version+" that was restarted before is known to run again", rest...)
				break
			}
		}
	}
	a.restartInstances(ctx, "Redis", instances, hold.redis, a.testRedis, nil, run, refused)
	a.restartInstances(ctx, "PostgreSQL", postgres, hold.postgres, nil, a.postgresTurn, run, refused)
	a.restartPrograms(ctx, programs, hold, run, refused)
	run.end()
	return databases, run.left
}

// sortOutdated returns those of these units that run a replaced file, in the order in which they are
// restarted.
func (a *Agent) sortOutdated(units []string, states map[string]processState, report report) (servers, sites, instances, postgres, programs []outdated) {
	for _, unit := range units {
		state := states[unit]
		if !state.running() || state.pid <= 0 {
			continue // it will load the present files when it starts
		}
		if ofProgram(unit) {
			// The main process is only the shell that waits for the program.
			if file := a.replacedInGroup(state.group); file != "" {
				programs = append(programs, outdated{unit, file, state.pid})
			}
			continue
		}
		// What a process has loaded is chosen by whoever controls it, for a site
		// its user. It only decides about the unit of that process, and is quoted.
		switch file, gone := a.replacedFile(state.pid); {
		case gone != "":
			report(false, fmt.Sprintf("not restarting %s, because its program %q was removed", unit, gone))
		case file == "":
		case unit == mariadbService || unit == nginxService:
			servers = append(servers, outdated{unit, file, state.pid})
		case ofRedis(unit):
			instances = append(instances, outdated{unit, file, state.pid})
		case ofPostgres(unit):
			postgres = append(postgres, outdated{unit, file, state.pid})
		default:
			sites = append(sites, outdated{unit, file, state.pid})
		}
	}
	return servers, sites, instances, postgres, programs
}

func ofRedis(unit string) bool    { return strings.HasPrefix(unit, "sp-redis-") }
func ofPostgres(unit string) bool { return strings.HasPrefix(unit, "sp-postgresql-") }
func ofProgram(unit string) bool  { return strings.HasPrefix(unit, "sp-program-") }

// restartPrograms has the programs of sites start again that use a replaced file. Each does so once it has
// finished what it is doing, which nobody waits for. Only a version of PHP that does not start keeps
// them from it.
func (a *Agent) restartPrograms(ctx context.Context, programs []outdated, hold held, run *refreshRun, refused refusals) {
	byVersion := map[string][]outdated{}
	for _, s := range programs {
		user, name, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(s.unit, "sp-program-"), ".service"), "-")
		record, err := a.loadProgramRecord(user, name)
		if err != nil {
			run.report(true, fmt.Sprintf("not restarting %s: %v", s.unit, err))
			refused.add(plain(err), s)
			continue
		}
		switch {
		case record == nil || record.Gone: // it is about to go
		case record.Apart:
			run.report(false, fmt.Sprintf("%s goes on with a replaced %q, because it is set not to restart for that", s.unit, s.file))
		default:
			byVersion[record.PHP] = append(byVersion[record.PHP], s)
		}
	}
	for _, version := range slices.Sorted(maps.Keys(byVersion)) {
		of := byVersion[version]
		refuse := func(why string) {
			run.report(true, fmt.Sprintf("not restarting %s: %s", unitNames(of), why))
			refused.add(why, of...)
		}
		if hold.php[version] {
			refuse("the packages of PHP " + version + " are not ready")
			continue
		}
		if err := a.testVersion(ctx, version); ctx.Err() != nil {
			run.left = true // that is no answer
			return
		} else if err != nil {
			refuse(fmt.Sprintf("PHP %s does not start: %v", version, err))
			continue
		}
		run.step(ctx, of, func() {
			var units []string
			for _, s := range of {
				run.report(false, fmt.Sprintf("%s starts again once it has finished what it is doing, because it uses a replaced %q", s.unit, s.file))
				refused.started[s.unit] = true
				units = append(units, s.unit)
			}
			if err := a.systemctlPrograms(ctx, "try-restart", units...); err != nil {
				run.report(true, fmt.Sprintf("cannot restart %s: %v", unitNames(of), err))
			}
		})
	}
}

// instanceLosses is of how many sites the Redis or PostgreSQL may fail to come back, before those of the others go on
// with what they have. One site alone can bring that about for its own, and must not keep the others from a fix.
const instanceLosses = 3

// restartInstances restarts the instances of Redis, or each PostgreSQL, that run a replaced file, one after the other, as long
// as some of them come back. held: the packages are not ready. test is for the program, and turn for each of them, until release
// is called; one that is busy is left for later.
func (a *Agent) restartInstances(ctx context.Context, what string, instances []outdated, held bool, test func(context.Context) error, turn func(ctx context.Context, unit string) (release func(), busy bool, err error), run *refreshRun, refused refusals) {
	if len(instances) == 0 {
		return
	}
	refuse := func(why string, rest []outdated) {
		run.report(true, fmt.Sprintf("not restarting %s: %s", unitNames(rest), why))
		refused.add(why, rest...)
	}
	if held {
		refuse("the packages of "+what+" are not ready", instances)
		return
	}
	slices.SortStableFunc(instances, func(x, y outdated) int { return order(run.tried[x.unit]) - order(run.tried[y.unit]) })
	if test != nil {
		if err := test(ctx); ctx.Err() != nil {
			run.left = true // that is no answer
			return
		} else if err != nil {
			refuse(what+" would not start again: "+plain(err), instances)
			return
		}
	}
	came, lost := false, map[string]bool{} // by site
	for i, s := range instances {
		release := func() {}
		if turn != nil {
			mine, busy, err := turn(ctx, s.unit)
			if ctx.Err() != nil {
				run.left = true
				return
			} else if err != nil {
				refuse(what+" would not start again: "+plain(err), []outdated{s})
				continue
			} else if busy {
				run.report(false, fmt.Sprintf("not restarting %s, which uses a replaced %q, now: a backup, a restore or a change of the site is at work", s.unit, s.file))
				run.later(s)
				continue
			}
			release = mine
		}
		asked := false
		run.step(ctx, []outdated{s}, func() {
			refused.started[s.unit] = true
			run.report(false, fmt.Sprintf("restarting %s, which uses a replaced %q", s.unit, s.file))
			err := a.systemctlWithin(ctx, restartLimit, "try-restart", "--no-block", s.unit)
			if asked = err == nil; !asked {
				run.report(true, fmt.Sprintf("cannot restart %s: %v", s.unit, err))
			}
		})
		// The site decides how long that takes, so nobody waits for it with changeLock.
		back := asked && a.instanceIsBack(ctx, s.unit, run.report)
		release()
		if back {
			came = true
		} else if refused.started[s.unit] {
			site := s.unit
			if ofRedis(s.unit) { // of which a site can have two
				site = s.unit[:strings.LastIndexByte(s.unit, '-')]
			}
			lost[site] = true
		}
		if rest := instances[i+1:]; !came && len(lost) == instanceLosses && ctx.Err() == nil && len(rest) > 0 {
			refuse("no instance that was restarted before them is known to run again", rest)
			return
		}
	}
}

// instanceIsBack waits until an instance runs after its restart, and stays up.
func (a *Agent) instanceIsBack(ctx context.Context, unit string, report report) bool {
	for began := time.Now(); ; {
		shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{unit})
		if err != nil {
			report(true, fmt.Sprintf("cannot tell whether %s runs: %v", unit, err))
			return false
		}
		if of := shown[unit]; (of["Job"] == "" || of["Job"] == "0") && of["ActiveState"] != "activating" {
			break
		}
		if time.Since(began) >= restartLimit {
			report(true, unit+" is not ready yet after its restart, going on with the others")
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(testDelay / 4):
		}
	}
	_, stopped, err := a.checkUnits(ctx, []string{unit})
	if err != nil {
		report(true, err.Error())
		return false
	}
	if len(stopped) > 0 {
		report(true, unit+" is not running after its restart")
	}
	return len(stopped) == 0
}

// testRedis has the installed Redis load its libraries. It runs as nobody.
func (a *Agent) testRedis(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	_, err := a.run.Run(ctx, sysrun.Cmd{Path: apt.RedisServer, Args: []string{"--version"}, As: &sysrun.Cred{UID: nobody, GID: nobody}})
	return withStderr(err)
}

func order(tried bool) int {
	if tried {
		return 1
	}
	return 0
}

// withWorkingPool returns those services of sites whose own pool PHP-FPM accepts. The
// test of the version says nothing about that: the user of a site can for example
// change the mode of its log, which the running process has open but a new one could
// not open.
func (a *Agent) withWorkingPool(ctx context.Context, version string, sites []outdated, refused refusals, report report) []outdated {
	accts, err := a.loadAccounts()
	if err != nil {
		report(true, fmt.Sprintf("not restarting %s: %v", unitNames(sites), err))
		refused.add(err.Error(), sites...)
		return nil
	}
	v, err := ident.ParsePHPVersion(version)
	if err != nil {
		report(true, fmt.Sprintf("not restarting %s: %v", unitNames(sites), err))
		refused.add(err.Error(), sites...)
		return nil
	}
	// At once, because the user of a site can also hold up the test.
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	problems := make([]error, len(sites))
	var tests sync.WaitGroup
	for i, s := range sites {
		tests.Go(func() {
			user := strings.TrimSuffix(strings.TrimPrefix(s.unit, "sp-fpm-"), ".service")
			account, ok := accts.Users[user]
			if !ok {
				problems[i] = errors.New("the panel does not know its user")
				return
			}
			err := a.runPoolTest(ctx, v, poolPath(user), account.UID)
			if errors.Is(err, context.DeadlineExceeded) {
				err = fmt.Errorf("the test did not end in time: %w", err)
			}
			problems[i] = withStderr(err)
		})
	}
	tests.Wait()
	if parent.Err() != nil {
		return nil // that is no answer
	}
	var ready []outdated
	for i, s := range sites {
		if problems[i] != nil {
			// The site chooses some of the text, so it is quoted.
			report(true, fmt.Sprintf("not restarting %s, which would not start again: %q", s.unit, problems[i]))
			refused.add(fmt.Sprintf("it would not start again: %q", problems[i]), s)
			continue
		}
		ready = append(ready, s)
	}
	return ready
}

// testMariaDB has the installed MariaDB load its libraries and read its configuration,
// as far as it does that without its data. It runs as nobody, who cannot read the file with
// the certificate: MariaDB leaves that out without a word. So another run is in the group of
// MariaDB. What it says is not passed on, because it can have lines of the key.
func (a *Agent) testMariaDB(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	args := append([]string{"--verbose", "--help"}, a.mariadbPlugins(ctx)...)
	run := func(group int) error {
		_, err := a.run.Run(ctx, sysrun.Cmd{Path: mariadbProgram, Args: args, As: &sysrun.Cred{UID: nobody, GID: uint32(group)}, Stdout: io.Discard})
		return err
	}
	if err := run(nobody); err != nil {
		return withStderr(err)
	}
	if there, err := a.exists(MariaDBCertificate); err != nil || !there {
		return err
	}
	groups, err := a.ids("/etc/group")
	if err != nil {
		return err
	}
	if group, there := groups["mysql"]; there {
		err = run(group)
	}
	if _, refused := errors.AsType[*sysrun.ExitError](err); refused {
		return errors.New("it does not take " + MariaDBCertificate)
	}
	return err
}

// pluginLibrary is the name of a file, so it can neither be an option nor a path.
var pluginLibrary = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*\.so$`)

// mariadbPlugins returns options that load the plugins of the running MariaDB. An owner
// can install them with SQL, and then the test, which does not read that table, would not
// know their settings. One whose file is gone is left out: the start would do that, too.
func (a *Agent) mariadbPlugins(ctx context.Context) []string {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: mariadbClient, Args: []string{
		"--no-defaults", "--batch", "--skip-column-names", "--connect-timeout=5",
		"--execute=SELECT DISTINCT PLUGIN_LIBRARY, @@plugin_dir FROM information_schema.PLUGINS WHERE PLUGIN_LIBRARY IS NOT NULL",
	}})
	if err != nil {
		slog.Warn("cannot ask MariaDB for its plugins", "error", withStderr(err))
		return nil
	}
	var options []string
	for line := range strings.Lines(res.Stdout) {
		library, dir, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if !pluginLibrary.MatchString(library) || !filepath.IsAbs(dir) {
			continue
		}
		if ok, _ := a.exists(filepath.Join(dir, library)); ok {
			options = append(options, "--plugin-load-add="+strings.TrimSuffix(library, ".so"))
		}
	}
	return options
}

func unitNames(services []outdated) string {
	names := make([]string, len(services))
	for i, s := range services {
		names[i] = s.unit
	}
	return strings.Join(names, ", ")
}

// versionSites are services of sites that run the same version of PHP.
type versionSites struct {
	version string
	sites   []outdated
}

// startable returns those services of sites whose version of PHP starts, by
// version. Each version is tested once. cut is true if the time was over before that: it
// says nothing about the version, whose sites have to be looked at again.
func (a *Agent) startable(ctx context.Context, sites []outdated, hold held, refused refusals, report report) (ok []versionSites, cut bool) {
	byVersion := map[string][]outdated{}
	for _, s := range sites {
		unit, err := os.ReadFile(a.at(filepath.Join(unitDir, s.unit)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // the agent has removed it
		}
		if err != nil {
			report(true, err.Error())
			continue
		}
		var version string
		if m := unitProgram.FindSubmatch(unit); m != nil {
			version = string(m[1])
		}
		byVersion[version] = append(byVersion[version], s)
	}
	for _, version := range slices.Sorted(maps.Keys(byVersion)) {
		names := unitNames(byVersion[version])
		if hold.php[version] {
			report(true, fmt.Sprintf("not restarting %s while the packages of PHP %s are not ready", names, version))
			refused.add("the packages of PHP "+version+" are not ready", byVersion[version]...)
			continue
		}
		err := a.testVersion(ctx, version)
		if ctx.Err() != nil {
			return ok, true
		}
		if err != nil {
			report(true, fmt.Sprintf("PHP %s does not start, so these keep running: %s: %v", version, names, err))
			refused.add(fmt.Sprintf("PHP %s does not start: %v", version, err), byVersion[version]...)
			continue
		}
		ok = append(ok, versionSites{version, byVersion[version]})
	}
	return ok, false
}

// testVersion has PHP-FPM of a version start as far as reading a configuration.
// It runs as nobody with a configuration of its own: a site could otherwise make
// the test fail, and so keep every site of the version from being restarted.
func (a *Agent) testVersion(ctx context.Context, version string) error {
	v, err := ident.ParsePHPVersion(version)
	if err != nil {
		return err
	}
	config := []byte("; Managed by simple-panel.\n[global]\nerror_log = /dev/null\n[test]\n" +
		"listen = " + refreshDir + "/unused.sock\npm = ondemand\npm.max_children = 1\n")
	if err := a.writeRefreshFile(fpmTestConfig, config); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, poolTestTimeout)
	defer cancel()
	_, err = a.run.Run(ctx, sysrun.Cmd{
		Path: fpmProgram(v),
		Args: []string{"--test", "--fpm-config", fpmTestConfig},
		As:   &sysrun.Cred{UID: nobody, GID: nobody},
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("its test did not end in time: %w", err)
	}
	return withStderr(err)
}

// restart restarts services at once and checks that they run afterwards. It
// returns false if none of them does, or if that cannot be told.
func (a *Agent) restart(ctx context.Context, services []outdated, report report) (runs bool) {
	var units []string
	for _, s := range services {
		report(false, fmt.Sprintf("restarting %s, which uses a replaced %q", s.unit, s.file))
		units = append(units, s.unit)
	}
	if err := a.systemctlWithin(ctx, restartLimit, append([]string{"try-restart"}, units...)...); err != nil {
		report(true, fmt.Sprintf("cannot restart %s: %v", strings.Join(units, ", "), err))
	}
	units, stopped, err := a.checkUnits(ctx, units)
	if err != nil {
		report(true, err.Error())
		return false
	}
	failed := 0
	for _, unit := range stopped {
		// A unit that is inactive was stopped by somebody, and one that is still
		// stopping or starting goes on with that, so both are left alone.
		if unit.state.failing() {
			err := a.systemctlWithin(ctx, restartLimit, "reset-failed", unit.name)
			if err == nil {
				err = a.systemctlWithin(ctx, restartLimit, "restart", unit.name)
			}
			if err != nil {
				report(true, fmt.Sprintf("cannot start %s again: %v", unit.name, err))
			}
			_, still, err := a.checkUnits(ctx, []string{unit.name})
			if err != nil {
				report(true, err.Error())
				failed++
				continue
			}
			if len(still) == 0 {
				continue
			}
		}
		report(true, unit.name+" is not running after its restart")
		failed++
	}
	return failed == 0 || failed < len(units)
}

// systemctlWithin is systemctl, which is ended after limit.
func (a *Agent) systemctlWithin(ctx context.Context, limit time.Duration, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return a.systemctl(ctx, args...)
}

type stoppedUnit struct {
	name  string
	state processState
}

// checkUnits returns those of the units that do not run a moment after their start.
// present are all of them except sites that were removed meanwhile.
func (a *Agent) checkUnits(ctx context.Context, units []string) (present []string, stopped []stoppedUnit, err error) {
	select {
	case <-ctx.Done():
	case <-time.After(testDelay):
	}
	states, err := a.mainProcesses(ctx, units)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot tell whether %s run: %w", strings.Join(units, ", "), err)
	}
	for _, unit := range units {
		if states[unit].running() {
			present = append(present, unit)
			continue
		}
		if strings.HasPrefix(unit, "sp-fpm-") || ofRedis(unit) || ofPostgres(unit) {
			if ok, err := a.exists(filepath.Join(unitDir, unit)); err == nil && !ok {
				continue
			}
		}
		present = append(present, unit)
		stopped = append(stopped, stoppedUnit{unit, states[unit]})
	}
	return present, stopped, nil
}

type processState struct {
	unitState
	pid   int    // of the main process
	group string // the control group, below /sys/fs/cgroup
}

func (a *Agent) mainProcesses(ctx context.Context, units []string) (map[string]processState, error) {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	shown, err := a.showUnits(ctx, "Id,ActiveState,SubState,MainPID,ControlGroup", units)
	if err != nil {
		return nil, err
	}
	states := map[string]processState{}
	for name, properties := range shown {
		pid, _ := strconv.Atoi(properties["MainPID"])
		states[name] = processState{unitState{active: properties["ActiveState"], sub: properties["SubState"]}, pid, properties["ControlGroup"]}
	}
	return states, nil
}

func (a *Agent) testNginxPatiently(ctx context.Context) error {
	for attempt := 1; ; attempt++ {
		check, cancel := context.WithTimeout(ctx, checkLimit)
		err := a.testNginx(check)
		cancel()
		if err == nil || attempt >= nginxTests {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(testDelay):
		}
	}
}

// replacedFile returns a program or library below /usr that a process has loaded
// and that was replaced or removed since. Other mappings are marked as deleted
// all the time, such as the shared memory of OPcache, and only root can put a
// file below /usr. If the program of the process is not there any more, only
// gone names it.
func (a *Agent) replacedFile(pid int) (file, gone string) { return a.replacedWithin(pid, mapsLimit) }

const (
	// mapsLimit is how much of the list of mappings of a process is read. PHP has less than 100 KB. A
	// site can have its own processes make a million mappings.
	mapsLimit = 4 << 20

	// groupProcesses is how many processes of a program are looked at. The first ones have loaded the
	// oldest files. groupMapsLimit is mapsLimit for each of them.
	groupProcesses = 40
	groupMapsLimit = 256 << 10
)

// replacedInGroup is replacedFile for all processes of a program together.
func (a *Agent) replacedInGroup(group string) string {
	data, err := os.ReadFile(a.at(filepath.Join("/sys/fs/cgroup", group, "cgroup.procs")))
	if err != nil || group == "" {
		return "" // it has ended
	}
	pids := strings.Fields(string(data))
	for _, text := range pids[:min(len(pids), groupProcesses)] {
		pid, err := strconv.Atoi(text)
		if err != nil {
			continue
		}
		if file, _ := a.replacedWithin(pid, groupMapsLimit); file != "" {
			return file
		}
	}
	return ""
}

func (a *Agent) replacedWithin(pid int, limit int64) (file, gone string) {
	proc := a.at("/proc/" + strconv.Itoa(pid))
	exe, err := os.Readlink(filepath.Join(proc, "exe"))
	if err != nil {
		return "", "" // it has ended
	}
	program, replaced := replacedPath(exe)
	if replaced && program == "/" {
		// In the namespace of an instance of Redis, its program is the only one that can be executed, for
		// which it is mounted by itself. Once it is replaced, the kernel takes that mount away, and nobody
		// knows any more where it was.
		program = apt.RedisServer
	}
	if replaced && strings.HasPrefix(program, "/usr/") {
		if _, err := os.Lstat(a.at(program)); errors.Is(err, fs.ErrNotExist) {
			return "", program
		}
		return program, ""
	}
	f, err := os.Open(filepath.Join(proc, "maps"))
	if err != nil {
		return "", ""
	}
	defer f.Close()
	mappings, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", ""
	}
	for line := range strings.Lines(string(mappings)) {
		// "address perms offset device inode path"
		fields := strings.Fields(line)
		slash := strings.IndexByte(line, '/')
		if len(fields) < 6 || slash < 0 {
			continue
		}
		path, replaced := replacedPath(strings.TrimSuffix(line[slash:], "\n"))
		code := strings.Contains(fields[1], "x") || strings.Contains(filepath.Base(path), ".so")
		if replaced && code && strings.HasPrefix(path, "/usr/") {
			return path, ""
		}
	}
	return "", ""
}

// replacedPath takes the mark of a deleted file off a path of /proc, and the
// name under which dpkg keeps a previous file while it unpacks a new one.
func replacedPath(path string) (string, bool) {
	path, replaced := strings.CutSuffix(path, deletedMark)
	return strings.TrimSuffix(path, ".dpkg-tmp"), replaced
}

// lockPackages takes the lock that apt and dpkg take before anything else, as they do it. It belongs
// to the open file and not to the process: otherwise it would be gone as soon as isLocked, in this
// process, closes the same file.
func (a *Agent) lockPackages() (release func(), err error) {
	f, err := lockOpenFile(a.at(packageLocks[0]), 0o640)
	if err != nil || f == nil {
		return nil, err
	}
	return func() { f.Close() }, nil
}

// lockOpenFile takes the kind of lock that apt, dpkg and certbot take, and holds it until the file
// is closed. It returns nil if somebody else has it.
func lockOpenFile(path string, mode os.FileMode) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, mode)
	if err != nil {
		return nil, err
	}
	lock := syscall.Flock_t{Type: syscall.F_WRLCK}
	err = syscall.FcntlFlock(f.Fd(), setOpenFileLock, &lock)
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

// isLocked reports whether a process holds a lock on the file, as apt and dpkg
// take them. It takes none itself.
func (a *Agent) isLocked(path string) (bool, error) {
	f, err := os.Open(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	lock := syscall.Flock_t{Type: syscall.F_WRLCK}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock); err != nil {
		return false, err
	}
	return lock.Type != syscall.F_UNLCK, nil
}
