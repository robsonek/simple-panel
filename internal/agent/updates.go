package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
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
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Updates come from apt. This file knows when the lists of packages were last read, what is
// pending, and what is installed by itself. It never holds changeLock while apt works.
//
// An installation runs as "simple-panel run-updates" in a service of its own, because it can
// replace the panel, whose package restarts the agent. That command writes what it does to
// updatesLog and the outcome to updatesRunFile. The agent only reads along, so whoever asks
// again gets everything from the beginning, also from an agent that was started since.

const (
	updatesDir     = stateDir + "/updates"
	updatesState   = updatesDir + "/state.json"
	updatesRunFile = updatesDir + "/run.json"
	updatesLog     = updatesDir + "/run.log" // a line per message

	updatesUnit = "simple-panel-updates.service"
	updatesLock = "/run/simple-panel-updates.lock" // for updatesState

	// updatesEvery is how often the lists of packages are read, and keysEvery how often the
	// keys of the repositories are looked at. retryEvery is the time after a failure.
	updatesEvery = 6 * time.Hour
	keysEvery    = 24 * time.Hour
	keyEndsSoon  = 30 * 24 * time.Hour // before that, there is often no newer one yet
	retryEvery   = time.Hour
	updatesTick  = 5 * time.Minute
	// firstLook is how long it is no reason to worry that the lists were never read. The agent
	// starts with the setup, and looks for the first time a few minutes after the end of that.
	firstLook = time.Hour

	// updateAttempts is how often an installation goes on that was cut off.
	updateAttempts = 3

	// lookLimit is how long apt may take to say what is pending, and lookWait how long a page
	// waits for that. The panel waits two seconds for all of its answer.
	lookLimit = 2 * time.Minute
	lookWait  = 1200 * time.Millisecond

	// updatesTurn is how long an installation waits for another request about one. If the panel
	// was restarted and asks again, the agent may not have noticed yet that nobody waits for
	// the first answer.
	updatesTurn = 15 * time.Second

	// followLimit is how long the agent waits for a sign of an installation. After that, other jobs
	// go on without waiting for its end. It is longer than apt waits for others.
	followLimit = time.Hour
)

// Replaced by tests.
var (
	// updatesDelay leaves the time after the start of the system to more important things.
	updatesDelay = 2 * time.Minute
	followPoll   = 500 * time.Millisecond
)

const unattendedUpgrade = "/usr/bin/unattended-upgrade"

// aptTimers start unattended-upgrades and what it needs.
var aptTimers = []string{"apt-daily.timer", "apt-daily-upgrade.timer"}

// packageManager is what this file needs of package apt. Tests replace it.
type packageManager struct {
	refresh       func(context.Context, sysrun.Runner, []apt.Repo) ([]apt.Problem, error)
	pending       func(context.Context, sysrun.Runner, []apt.Repo) (apt.Pending, error)
	unfinished    func(context.Context, sysrun.Runner) ([]string, error)
	unmet         func(context.Context, sysrun.Runner) (bool, error)
	finish        func(ctx context.Context, r apt.Runner, p rpc.Progress, listed []apt.Update) error
	upgrade       func(ctx context.Context, r apt.Runner, p rpc.Progress, updates, listed []apt.Update, remember func([]string) error) error
	markAutomatic func(context.Context, sysrun.Runner, []string) error
	altered       func(apt.Repo) (string, error)
	renew         func(context.Context, apt.Runner, apt.Repo, rpc.Progress) (apt.Key, error)
	outdated      func(apt.Repo) (bool, error)
	candidates    func(context.Context, sysrun.Runner, apt.Repo, ...string) error
	removeRepo    func(apt.Repo) error
}

func realPackages() packageManager {
	return packageManager{apt.Refresh, apt.FindPending, apt.Unfinished, apt.Unmet, apt.Finish, apt.Upgrade, apt.MarkAutomatic, apt.Repo.Altered, apt.RenewRepo, apt.Repo.Outdated, apt.CheckCandidates, apt.RemoveRepo}
}

// updatesRecord is what the agent remembers about the lists of packages.
type updatesRecord struct {
	Refreshed time.Time // the last time that all of them could be read
	Tried     time.Time
	Problems  []api.SourceProblem

	// Security is since when security updates of Debian have been pending, and Kept since when
	// updates have been held back, by package.
	Security, Kept map[string]time.Time

	Keys        time.Time // when the keys were last looked at
	KeyProblems []api.SourceProblem
	OldKeys     map[string]apt.Key // those that end soon, by repository
}

// updatesRun is an installation, in updatesRunFile.
type updatesRun struct {
	ID       string
	Sources  []string     // none: it only finishes what dpkg has begun
	Listed   []apt.Update // see api.UpdatesInstall
	Began    time.Time
	Attempts int
	Ended    time.Time // zero if it goes on or was cut off
	Error    string
	Updates  []apt.Update // that it is about, once it knows them
	// Automatic are the packages that apt has to take for installed for others again, see
	// apt.Upgrade.
	Automatic []string
}

// updateRepos returns the repositories of the server that updates can wait from, and the names
// of those that wait. unclear is the file of the one of the panel if that does not say where it is;
// the others do not depend on it.
func (a *Agent) updateRepos() (repos []apt.Repo, manual []string, unclear string, err error) {
	if repos, err = a.upstream(); err != nil {
		return nil, nil, "", err
	}
	panel, err := apt.ReadPanelRepo(a.at(apt.PanelSource))
	if errors.Is(err, apt.ErrNoAddress) {
		unclear = apt.PanelSource
	} else if err != nil {
		return nil, nil, "", err
	}
	if panel != nil {
		repos = append(repos, *panel)
	}
	manual, err = apt.ReadManual(a.at(apt.ManualPath))
	return repos, manual, unclear, err
}

// upstream returns the repositories of others that the server has: those of the setup, and that of Redis
// once a site has wanted it.
func (a *Agent) upstream() ([]apt.Repo, error) {
	repos := slices.Clone(apt.Upstream)
	ok, err := a.hasRedisRepo()
	if ok {
		repos = append(repos, apt.Redis)
	}
	return repos, err
}

// KeepUpdates reads the lists of packages again every few hours and renews the keys of the
// repositories in time, until ctx ends.
func (a *Agent) KeepUpdates(ctx context.Context) {
	wait := updatesDelay
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err := a.tendUpdates(ctx); err != nil && ctx.Err() == nil {
			slog.Error("cannot look for updates", "error", err)
		}
		wait = updatesTick
	}
}

// due reports whether something that was last done at last has to be done again. A clock that
// was ahead must not keep it from that.
func (a *Agent) due(last time.Time, every time.Duration) bool {
	since := a.now().Sub(last)
	return since >= every || since < 0
}

func (a *Agent) tendUpdates(ctx context.Context) error {
	// It must not end the agent.
	defer func() {
		if v := recover(); v != nil {
			slog.Error("updates: panic", "panic", v)
		}
	}()
	setup, err := a.panelSetup()
	if err != nil || !setup.Finished {
		return err // the setup still works with apt itself
	}
	repos, _, _, err := a.updateRepos()
	if err != nil {
		return err
	}
	record, err := a.loadUpdates()
	if err != nil {
		return err
	}
	every := keysEvery
	if len(record.KeyProblems) > 0 {
		every = retryEvery
	}
	outdated, err := a.outdatedRepo()
	if err != nil {
		return err
	}
	if outdated {
		every = retryEvery
	}
	if a.due(record.Keys, every) {
		problems, old, err := a.renewKeys(ctx)
		if _, ok := errors.AsType[mariaDBNeeded](err); ok {
			// Nothing is wrong with the repository, and the next look tries it again.
			slog.Info("looking at the keys of the repositories later", "reason", err)
		} else if err != nil {
			return err
		} else if err := a.changeUpdates(func(record *updatesRecord) {
			record.Keys, record.KeyProblems, record.OldKeys = a.now().UTC(), problems, old
		}); err != nil {
			return err
		}
	}
	every = updatesEvery
	if len(record.Problems) > 0 {
		every = retryEvery
	}
	if a.due(record.Tried, every) {
		if err := a.refreshUpdates(ctx, repos); errors.Is(err, apt.ErrLocked) {
			slog.Info("looking for updates later, because another program reads the lists of packages")
		} else if err != nil {
			return err
		}
	}
	// So that the first page after a change does not wait for apt.
	pending, err := a.findPending(ctx, repos)
	if err != nil {
		return ctx.Err() // the page says what is wrong
	}
	if pending.Unmet {
		return nil // nobody knows what is pending
	}
	return a.noteWaiting(pending)
}

// outdatedRepo reports whether this version of the panel allows other versions from a repository than its
// files do. That is not to wait until the keys are looked at.
func (a *Agent) outdatedRepo() (bool, error) {
	repos, err := a.upstream()
	if err != nil {
		return false, err
	}
	for _, repo := range repos {
		if outdated, err := a.packages.outdated(repo); err != nil || outdated {
			return outdated, err
		}
	}
	return false, nil
}

// lookForUpdates implements api.OpUpdatesLook. It does what tendUpdates does every few hours, but
// for the keys of the repositories.
func (a *Agent) lookForUpdates(ctx context.Context, _ struct{}, p rpc.Progress) (struct{}, error) {
	var none struct{}
	setup, err := a.panelSetup()
	if err != nil {
		return none, err
	}
	if !setup.Finished {
		return none, rpc.Conflict("the setup of this server has not finished; run on the server: sudo simple-panel setup")
	}
	if err := a.oncePer("updates were looked for", maxLooks, ". Until then, run on the server: sudo apt update"); err != nil {
		return none, err
	}
	repos, _, _, err := a.updateRepos()
	if err != nil {
		return none, err
	}
	p("Reading the lists of packages")
	if err := a.refreshUpdates(ctx, repos); errors.Is(err, apt.ErrLocked) {
		return none, rpc.Conflict("another program is reading the lists of packages right now. Load the page Server again in a moment")
	} else if err != nil {
		return none, err
	}
	record, err := a.loadUpdates()
	if err != nil {
		return none, err
	}
	if len(record.Problems) > 0 {
		var problems []string
		for _, problem := range record.Problems {
			problems = append(problems, problemText(problem))
		}
		return none, rpc.Failed("not every list could be read: "+strings.Join(problems, "; "), nil)
	}
	pending, err := a.findPending(ctx, repos)
	if err != nil {
		return none, rpc.Failed("the lists are up to date, but apt does not tell which updates are pending"+aptErrors(err), err)
	}
	if pending.Unmet {
		p("What is pending is only known once the installation is finished that was cut off. The page Server can do that")
		return none, nil
	}
	switch n := len(pending.Updates); n {
	case 0:
		p("Nothing is waiting to be installed")
	case 1:
		p("1 package can be installed, see the page Server")
	default:
		p(fmt.Sprintf("%d packages can be installed, see the page Server", n))
	}
	return none, a.noteWaiting(pending)
}

// noteWaiting remembers since when security updates of Debian have been pending, and since when
// others have been held back.
func (a *Agent) noteWaiting(pending apt.Pending) error {
	var security []string
	for _, u := range pending.Updates {
		if u.Source == apt.SourceSecurity {
			security = append(security, u.Name)
		}
	}
	return a.changeUpdates(func(record *updatesRecord) {
		note := func(before map[string]time.Time, names []string) map[string]time.Time {
			since := map[string]time.Time{}
			for _, name := range names {
				first, ok := before[name]
				if now := a.now().UTC(); !ok || first.After(now) {
					first = now
				}
				since[name] = first
			}
			return since
		}
		record.Security, record.Kept = note(record.Security, security), note(record.Kept, pending.HeldBack())
	})
}

// renewKeys calls RenewRepo for the repositories of others. One whose files somebody has
// changed is left alone: the setup would write them again, and that has to be asked for. old are
// the keys that end soon. The error is mariaDBNeeded if something first has to be finished for which
// MariaDB would restart.
func (a *Agent) renewKeys(ctx context.Context) (problems []api.SourceProblem, old map[string]apt.Key, err error) {
	old = map[string]apt.Key{}
	repos, err := a.upstream()
	if err != nil {
		return nil, nil, err
	}
	for _, repo := range repos {
		altered, err := a.packages.altered(repo)
		if err != nil {
			return nil, nil, err
		}
		if altered != "" {
			continue // see api.UpdateSource
		}
		key, err := a.packages.renew(ctx, a.packageRunner(), repo, func(string) {})
		if !key.Ends.IsZero() && key.Ends.Sub(a.now()) < keyEndsSoon {
			old[repo.Name] = key
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if _, ok := errors.AsType[mariaDBNeeded](err); ok {
				return nil, nil, err
			}
			slog.Error("a repository of packages cannot be used", "repository", repo.Name, "error", err)
			problems = append(problems, api.SourceProblem{Source: repo.Name, Message: tail(err.Error())})
		}
	}
	return problems, old, nil
}

func (a *Agent) refreshUpdates(ctx context.Context, repos []apt.Repo) error {
	problems, err := a.packages.refresh(ctx, a.run, repos)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, apt.ErrLocked) {
		return err // which says nothing about the sources
	}
	if err != nil {
		problems = []apt.Problem{{Message: tail(err.Error())}}
	}
	return a.changeUpdates(func(record *updatesRecord) {
		record.Tried, record.Problems = a.now().UTC(), nil
		for _, problem := range problems {
			slog.Warn("a list of packages cannot be read", "source", problem.Source, "reason", problem.Message)
			record.Problems = append(record.Problems, api.SourceProblem(problem))
		}
		if len(problems) == 0 {
			record.Refreshed = record.Tried
		}
	})
}

func (a *Agent) loadUpdates() (record updatesRecord, err error) {
	_, err = a.readJSON(updatesState, &record)
	return record, err
}

// changeUpdates changes what is remembered. An installation is another process than the agent, and
// both do that.
func (a *Agent) changeUpdates(change func(*updatesRecord)) error {
	release, err := a.acquireWithin(context.Background(), updatesLock, 30*time.Second)
	if err != nil {
		return err
	}
	defer release()
	record, err := a.loadUpdates()
	if err != nil {
		return err
	}
	before, err := json.Marshal(record)
	if err != nil {
		return err
	}
	change(&record)
	if after, err := json.Marshal(record); err != nil || bytes.Equal(after, before) {
		return err // the loop asks every few minutes, and mostly nothing has changed
	}
	if err := a.ensureDir(updatesDir, 0o700, 0, 0); err != nil {
		return err
	}
	return a.writeJSON(updatesState, record)
}

// pendingUpdates remembers what apt has said until something changes. To ask takes a second or
// more, and a page does not wait that long.
type pendingUpdates struct {
	mu      sync.Mutex
	stamp   string // of what the answer is about
	pending apt.Pending
	looking chan struct{} // closed once the present question is answered
	about   string        // the stamp of the present question
	err     error         // of the last question
}

// aptFiles are what the answer of apt depends on, besides the state of dpkg and aptLists: files, and
// directories with everything that is in them. An editor may change a file in place, which leaves the
// time of its directory as it is.
var aptFiles = []string{
	"/etc/apt/apt.conf", "/etc/apt/apt.conf.d", "/etc/apt/preferences", "/etc/apt/preferences.d", "/etc/apt/sources.list", "/etc/apt/sources.list.d",
	"/var/lib/apt/extended_states", "/var/lib/dpkg/updates", "/var/lib/dpkg/arch",
}

// aptLists has the lists of packages. Only apt writes there, and every time that it looks for updates
// it moves files that are the same as before. So only their times and sizes count, which it takes over
// from the repository.
const aptLists = "/var/lib/apt/lists"

// updatesStamp changes with whatever changes the answer.
func (a *Agent) updatesStamp() string {
	var b strings.Builder
	b.WriteString(a.packagesStamp())
	add := func(path string, info fs.FileInfo, err error) {
		if err != nil {
			fmt.Fprintf(&b, "\n%s: %v", path, err)
			return
		}
		fmt.Fprintf(&b, "\n%s %d %d", path, info.Size(), info.ModTime().UnixNano())
	}
	// Unlike the other time, nobody can set the one of the last change back.
	exactly := func(path string) {
		info, err := os.Stat(path) // where a link leads
		add(path, info, err)
		if changed, err := sshd.Changed(path); err == nil {
			fmt.Fprintf(&b, " %d", changed.Unix())
		}
	}
	for _, path := range aptFiles {
		exactly(a.at(path))
		entries, _ := os.ReadDir(a.at(path)) // none if it is a file
		for _, entry := range entries {
			exactly(a.at(filepath.Join(path, entry.Name())))
		}
	}
	entries, err := os.ReadDir(a.at(aptLists))
	if err != nil {
		add(aptLists, nil, err)
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && entry.Name() != "lock" {
			info, err := entry.Info()
			add(entry.Name(), info, err)
		}
	}
	return b.String()
}

// findPending returns what is pending. If ctx ends first, the question goes on, and the next
// caller gets the answer.
func (a *Agent) findPending(ctx context.Context, repos []apt.Repo) (apt.Pending, error) {
	c := &a.updates
	for {
		stamp := a.updatesStamp()
		c.mu.Lock()
		if c.stamp == stamp {
			defer c.mu.Unlock()
			return c.pending, nil
		}
		looking := c.looking
		if looking == nil {
			looking = make(chan struct{})
			c.looking, c.about = looking, stamp
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), lookLimit)
				defer cancel()
				pending, err := a.packages.pending(ctx, a.run, repos)
				c.mu.Lock()
				defer c.mu.Unlock()
				// After an error, the previous answer is not true any more.
				if c.pending, c.err, c.stamp = pending, err, stamp; err != nil {
					c.stamp = ""
				}
				c.looking = nil
				close(looking)
			}()
		}
		current := c.about == stamp
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return apt.Pending{}, ctx.Err()
		case <-looking:
		}
		if !current {
			continue // that question was from before a change
		}
		c.mu.Lock()
		pending, err := c.pending, c.err
		c.mu.Unlock()
		// It may have changed since the question, which the next page shows.
		return pending, err
	}
}

// listUpdates implements api.OpUpdatesList.
func (a *Agent) listUpdates(ctx context.Context, _ struct{}, _ rpc.Progress) (api.UpdatesList, error) {
	var list api.UpdatesList
	repos, manual, unclear, err := a.updateRepos()
	if err != nil {
		return list, err
	}
	record, err := a.loadUpdates()
	if err != nil {
		return list, err
	}
	// All of this shares the time that a page waits.
	look, cancel := context.WithTimeout(ctx, lookWait)
	defer cancel()
	var pending apt.Pending
	var unknown error
	looked := make(chan struct{})
	go func() {
		defer close(looked)
		pending, unknown = a.findPending(look, repos)
	}()
	defer func() { <-looked }()
	list.Refreshed, list.Tried = record.Refreshed, record.Tried
	list.Soon = record.Tried.IsZero() && time.Since(a.launched) < firstLook
	list.Problems = slices.Concat(record.KeyProblems, record.Problems)
	for _, path := range packageLocks {
		locked, err := a.locked(path)
		if err != nil {
			return list, rpc.Failed("it cannot be told whether packages are being installed", err)
		}
		list.Busy = list.Busy || locked
	}
	automatic, err := a.describeAutomatic(ctx, &list, repos, manual)
	if err != nil {
		return list, err
	}
	for i := range list.Sources {
		if key, ok := record.OldKeys[list.Sources[i].Name]; ok {
			list.Sources[i].KeyEnds, list.Sources[i].KeyProblem = key.Ends, key.Problem
		}
	}
	if unclear != "" {
		list.Sources = append(list.Sources, api.UpdateSource{Name: apt.PanelName, Altered: unclear, Auto: !slices.Contains(manual, apt.PanelName)})
	}
	if list.Last, err = a.lastUpdates(ctx); err != nil {
		return list, err
	}
	if !list.Busy {
		if list.Unfinished, err = a.packages.unfinished(ctx, a.run); err != nil {
			return list, err
		}
	} else if list.Script, err = a.packageScript(); err != nil {
		slog.Warn("cannot tell what the package manager does", "error", err)
	}
	// The rest is of use without this.
	<-looked
	switch {
	case unknown == nil:
	case look.Err() != nil:
		list.Unknown, list.Looking = "apt is still looking for them. Load this page again in a moment", true
	default:
		slog.Error("cannot tell which updates are pending", "error", unknown)
		list.Unknown = tail(unknown.Error())
	}
	list.Kept, list.Held = pending.Kept, pending.Held
	for _, name := range pending.HeldBack() {
		since, ok := record.Kept[name]
		if ok && a.now().Sub(since) > api.OverdueAfter && (list.KeptSince.IsZero() || since.Before(list.KeptSince)) {
			list.KeptSince = since
		}
	}
	if !list.Busy {
		list.Unmet, list.RepairProblem = pending.Unmet, pending.RepairProblem
		for _, u := range pending.Repair {
			list.Repair = append(list.Repair, api.Update(u))
		}
	}
	after := api.OverdueAfter
	if len(automatic.Days) > 0 {
		after = api.OverdueAfterDays
	}
	for _, u := range pending.Updates {
		list.Pending = append(list.Pending, api.Update(u))
		since, ok := record.Security[u.Name]
		if ok && u.Source == apt.SourceSecurity && a.now().Sub(since) > after && !automatic.LeavesOut(u.Name) {
			list.Overdue = append(list.Overdue, u.Name)
			if list.OverdueSince.IsZero() || since.Before(list.OverdueSince) {
				list.OverdueSince = since
			}
		}
	}
	return list, nil
}

// describeAutomatic says what is installed by itself, whoever has decided that.
func (a *Agent) describeAutomatic(ctx context.Context, list *api.UpdatesList, repos []apt.Repo, manual []string) (automatic apt.Automatic, err error) {
	automatic, err = apt.ReadAutomatic(ctx, a.run)
	if err != nil {
		return automatic, rpc.Failed("apt cannot read its configuration", err)
	}
	for _, repo := range repos {
		source := api.UpdateSource{Name: repo.Name, Host: repo.Host(), Auto: !slices.Contains(manual, repo.Name)}
		source.Pattern = automatic.Covers(repo)
		source.Really = source.Pattern != ""
		if repo.Name != apt.PanelName {
			if source.Altered, err = a.packages.altered(repo); err != nil {
				return automatic, err
			}
		}
		list.Sources = append(list.Sources, source)
	}
	list.Security, list.Left = automatic.CoversSecurity(), automatic.ForeignBlacklist()
	list.Days, list.Only = automatic.Days, automatic.Only
	for _, setting := range automatic.Off() {
		list.Off = append(list.Off, "a file in /etc/apt/apt.conf.d turns "+setting+" off")
	}
	if ok, err := a.exists(unattendedUpgrade); err != nil {
		return automatic, err
	} else if !ok {
		list.Off = append(list.Off, "the package unattended-upgrades is not installed")
	}
	shown, err := a.showUnits(ctx, "Id,LoadState,ActiveState", aptTimers)
	if err != nil {
		return automatic, err
	}
	for _, timer := range aptTimers {
		if unit := shown[timer]; unit["ActiveState"] != "active" {
			list.Off = append(list.Off, timer+" does not run")
		}
	}
	return automatic, nil
}

func (a *Agent) loadUpdatesRun() (*updatesRun, error) {
	run := new(updatesRun)
	ok, err := a.readJSON(updatesRunFile, run)
	if err != nil || !ok {
		return nil, err
	}
	return run, nil
}

func (a *Agent) saveUpdatesRun(run *updatesRun) error { return a.writeJSON(updatesRunFile, run) }

func (a *Agent) updatesRunning(ctx context.Context) (bool, error) {
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{updatesUnit})
	return jobRuns(shown[updatesUnit]), err
}

func (a *Agent) lastUpdates(ctx context.Context) (*api.UpdatesRun, error) {
	run, err := a.loadUpdatesRun()
	if err != nil || run == nil {
		return nil, err
	}
	last := &api.UpdatesRun{Sources: run.Sources, Began: run.Began, Ended: run.Ended, Error: run.Error}
	for _, u := range run.Updates {
		last.Updates = append(last.Updates, api.Update(u))
	}
	if run.Ended.IsZero() {
		if last.Running, err = a.updatesRunning(ctx); err != nil || last.Running {
			return last, err
		}
		// It may have ended since the file was read.
		if again, err := a.loadUpdatesRun(); err == nil && again != nil && again.ID == run.ID {
			last.Ended, last.Error = again.Ended, again.Error
		}
	}
	return last, nil
}

var errUpdatesBusy = rpc.Conflict("other updates are being installed right now, so nothing was started. Try again once that has ended")

// installUpdates implements api.OpUpdatesInstall. See api.GoingOn.
func (a *Agent) installUpdates(ctx context.Context, req api.UpdatesInstall, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := req.Check(); err != nil {
		return none, rpc.Invalid(err.Error())
	}
	stopping, begin := rpc.Waiting(ctx)
	for began := time.Now(); !a.updating.TryLock(); {
		if time.Since(began) >= updatesTurn {
			return none, errUpdatesBusy
		}
		select {
		case <-stopping.Done():
			return none, cmp.Or(begin(), stopping.Err())
		case <-time.After(followPoll):
		}
	}
	defer a.updating.Unlock()
	run, err := a.loadUpdatesRun()
	if err != nil {
		return none, err
	}
	if run == nil || run.ID != req.ID {
		if running, err := a.updatesRunning(ctx); err != nil {
			return none, err
		} else if running {
			return none, errUpdatesBusy
		}
		// What one that was cut off has left to put right is the work of this one.
		var left []string
		if run != nil && run.Ended.IsZero() {
			left = run.Automatic
		}
		needed := false // a repair that is needed has no limit
		if len(req.Sources) == 0 {
			if needed, err = a.cutOff(ctx); err != nil {
				return none, err
			}
		}
		if !needed {
			if err := a.oncePer("an installation of updates was begun", maxInstallations, ". Until then, run on the server: sudo apt upgrade"); err != nil {
				return none, err
			}
		}
		run = &updatesRun{ID: req.ID, Sources: req.Sources, Began: a.now().UTC(), Automatic: left}
		for _, u := range req.Listed {
			run.Listed = append(run.Listed, apt.Update(u))
		}
		if err := a.ensureDir(updatesDir, 0o700, 0, 0); err != nil {
			return none, err
		}
		if err := a.writeFile(file{path: updatesLog, mode: 0o600}); err != nil {
			return none, err
		}
		if err := a.saveUpdatesRun(run); err != nil {
			return none, err
		}
	}
	said, sign := 0, time.Now()
	for {
		// In this order: the outcome is written last, and then the service ends.
		running, err := a.updatesRunning(ctx)
		if err != nil {
			return none, err
		}
		if run, err = a.loadUpdatesRun(); err != nil {
			return none, err
		}
		if run == nil || run.ID != req.ID {
			return none, rpc.Failed("the record of the installation is gone, so its outcome is not known. The page Server shows what is still pending", nil)
		}
		before := said
		if said, err = a.followUpdates(said, p); err != nil {
			return none, err
		}
		if said > before {
			sign = time.Now()
		}
		if !run.Ended.IsZero() {
			a.lookAhead()
		}
		switch {
		case !run.Ended.IsZero() && run.Error != "":
			return none, rpc.Failed(run.Error, nil)
		case !run.Ended.IsZero():
			return none, nil
		case !running:
			if gone := begin(); gone != nil {
				return none, gone
			}
			if err := a.startUpdates(ctx, run); err != nil {
				return none, err
			}
			continue
		case time.Since(sign) >= followLimit:
			return none, rpc.Failed("The installation has said nothing for an hour. It goes on, but other jobs do not wait for it any more. "+a.whatHangs()+"The page Server shows what becomes of it", nil)
		}
		select {
		case <-stopping.Done():
			return none, &rpc.Error{Code: rpc.CodeGoesOn, Message: "the installation goes on without the agent"}
		case <-time.After(followPoll):
		}
	}
}

// whatHangs is a sentence about the script that is running, or "".
func (a *Agent) whatHangs() string {
	script, err := a.packageScript()
	if err != nil || script == nil {
		return ""
	}
	text := "This is running: " + script.Command
	if script.Waits != "" {
		text += ", which waits for: " + script.Waits
	}
	return text + ". "
}

// lookAhead has apt look for what is pending now, so that the next page has the answer.
func (a *Agent) lookAhead() {
	repos, _, _, err := a.updateRepos()
	if err != nil {
		return // the page says why
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = a.findPending(ctx, repos) // which goes on
}

// startUpdates starts the service that installs, for the first time or again after it was cut
// off.
func (a *Agent) startUpdates(ctx context.Context, run *updatesRun) error {
	if run.Attempts >= updateAttempts {
		run.Ended, run.Error = a.now().UTC(), "the installation was cut off several times. The reason is in the journal of the server: journalctl -u "+updatesUnit
		return a.saveUpdatesRun(run)
	}
	if run.Attempts > 0 {
		if err := a.sayUpdates("The installation was cut off. Going on with it"); err != nil {
			return err
		}
	}
	run.Attempts++
	if err := a.saveUpdatesRun(run); err != nil {
		return err
	}
	// When the server stops, dpkg gets the time to end what it does.
	properties := []string{"KillMode=mixed", "TimeoutStopSec=15min"}
	if err := a.startCommand(ctx, updatesUnit, false, func(string) {}, properties, "run-updates", run.ID); err != nil {
		run.Ended, run.Error = a.now().UTC(), "the installation could not be started"
		return errors.Join(rpc.Failed(run.Error, withStderr(err)), a.saveUpdatesRun(run))
	}
	return nil
}

// followUpdates passes on the lines after the first n of the log and returns how many there are.
func (a *Agent) followUpdates(n int, p rpc.Progress) (int, error) {
	data, err := os.ReadFile(a.at(updatesLog))
	if err != nil {
		return n, err
	}
	text := string(data)
	lines := strings.Split(text[:strings.LastIndex(text, "\n")+1], "\n")
	lines = lines[:len(lines)-1]
	for ; n < len(lines); n++ {
		p(lines[n])
	}
	return n, nil
}

// sayUpdates adds a line to the log.
func (a *Agent) sayUpdates(line string) error {
	f, err := os.OpenFile(a.at(updatesLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strings.ReplaceAll(tail(line), "\n", " ") + "\n")
	return errors.Join(err, f.Close())
}

// RunUpdates is what "simple-panel run-updates" does, see installUpdates. If ctx ends, it
// finishes what dpkg has begun and leaves the rest to the next attempt.
func (a *Agent) RunUpdates(ctx context.Context, id string, p rpc.Progress) error {
	run, err := a.loadUpdatesRun()
	if err != nil {
		return err
	}
	if run == nil || run.ID != id || !run.Ended.IsZero() {
		return errors.New("there is no such installation to do")
	}
	say := func(line string) {
		p(line)
		if err := a.sayUpdates(line); err != nil {
			slog.Error("the progress of an installation is not recorded", "error", err)
		}
	}
	err = a.upgradeSources(ctx, run, say)
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("stopped, and nothing is known about the rest: %w", err)
	}
	if run.Ended = a.now().UTC(); err != nil {
		run.Error = plain(err)
	}
	return errors.Join(err, a.saveUpdatesRun(run))
}

func (a *Agent) upgradeSources(ctx context.Context, run *updatesRun, p rpc.Progress) error {
	repos, manual, _, err := a.updateRepos()
	if err != nil {
		return err
	}
	if len(run.Automatic) > 0 { // of an attempt that was cut off
		if err := a.packages.markAutomatic(ctx, a.run, run.Automatic); err != nil {
			return err
		}
		run.Automatic = nil
	}
	if len(run.Sources) > 0 {
		p("Updating package lists")
		var record updatesRecord
		if err := a.refreshUpdates(ctx, repos); errors.Is(err, apt.ErrLocked) {
			p("Warning: another program has been reading the lists of packages for long. Installing what the present ones offer")
		} else if err != nil {
			return err
		} else if record, err = a.loadUpdates(); err != nil {
			return err
		}
		for _, problem := range record.Problems {
			p("Warning: " + problemText(problem) + ". Installing what the present list offers")
		}
	}
	// Some of the updates may need others. Those come too if they were on the page, unless the
	// owner lets them wait: nobody has said that then.
	listed := run.Listed
	if len(run.Sources) > 0 {
		listed = slices.DeleteFunc(slices.Clone(listed), func(u apt.Update) bool {
			return u.From != "" && !slices.Contains(run.Sources, u.Source) && (u.Source == apt.SourceOther || slices.Contains(manual, u.Source))
		})
	}
	// Maybe this installation itself was cut off, between packages that need each other.
	if err := a.finishPackages(ctx, run.Sources, listed, p); err != nil {
		return err
	}
	if len(run.Sources) == 0 {
		p("Nothing is only half installed any more")
		return nil
	}
	pending, err := a.packages.pending(ctx, a.run, repos)
	if err != nil {
		return err
	}
	if pending.Unmet {
		return rpc.Conflict("Nothing was installed, because the versions of some packages do not go together any more. Choose \"Finish the installation\" on the page Server first")
	}
	var chosen, since []apt.Update
	for _, u := range pending.Updates {
		switch {
		case !slices.Contains(run.Sources, u.Source):
		case slices.Contains(run.Listed, u):
			chosen = append(chosen, u)
		default:
			since = append(since, u)
		}
	}
	upgrades := func(updates []apt.Update) bool {
		return slices.ContainsFunc(updates, func(u apt.Update) bool { return u.From != "" })
	}
	const again = "Look at the list on the page Server again"
	switch {
	case !upgrades(chosen) && upgrades(since):
		return rpc.Conflict("They were not installed, because the list of updates has changed since it was shown. There is now: " + versions(since) + ". " + again)
	case !upgrades(chosen):
		p("Nothing is left to install")
		return nil
	case len(since) > 0:
		p("Not installed now, because they came after the list was shown: " + versions(since))
	}
	var names []string
	for _, u := range chosen {
		names = append(names, u.Name)
	}
	listed, err = a.sparesMariaDB(ctx, names, listed)
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok {
		return rpc.Conflict("The updates were not installed, " + needed.because() + ", or install the others alone")
	} else if err != nil {
		return err
	}
	run.Updates = chosen
	if err := a.saveUpdatesRun(run); err != nil {
		return err
	}
	for _, u := range chosen {
		if u.From == "" {
			p(fmt.Sprintf("New: %s %s", u.Name, u.To))
		} else {
			p(fmt.Sprintf("Update: %s from %s to %s", u.Name, u.From, u.To))
		}
	}
	err = a.packages.upgrade(ctx, a.packageRunner(), p, chosen, listed, func(automatic []string) error {
		run.Automatic = automatic
		return a.saveUpdatesRun(run)
	})
	if more, ok := errors.AsType[*apt.MoreNeededError](err); ok {
		return rpc.Conflict("Nothing was installed, because these updates need others that were not chosen: " + versions(more.Updates) + ". " + again + ", and install them together")
	}
	if err != nil {
		return err
	}
	run.Automatic = nil
	p("All of them are installed. Services that still use a replaced file are restarted within the next minutes")
	return nil
}

// cutOff reports whether an installation was cut off so that something is left to finish.
func (a *Agent) cutOff(ctx context.Context) (bool, error) {
	if broken, err := a.packages.unfinished(ctx, a.run); err != nil || len(broken) > 0 {
		return err == nil, err
	}
	return a.packages.unmet(ctx, a.run)
}

// finishPackages finishes what an installation has left that was cut off. It installs nothing that
// is not listed, besides what is there already. sources are those that were chosen, or none if this
// is all that somebody has asked for.
func (a *Agent) finishPackages(ctx context.Context, sources []string, listed []apt.Update, p rpc.Progress) error {
	if left, err := a.cutOff(ctx); err != nil || !left {
		return err
	}
	broken, err := a.packages.unfinished(ctx, a.run)
	if err != nil {
		return err
	}
	names := slices.Clone(broken)
	for _, u := range listed {
		if len(sources) == 0 || slices.Contains(sources, u.Source) {
			names = append(names, u.Name)
		}
	}
	listed, err = a.sparesMariaDB(ctx, names, listed)
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok {
		return rpc.Conflict("What an earlier installation has left is not finished, " + needed.because())
	} else if err != nil {
		return err
	}
	if len(broken) > 0 {
		p("Finishing what an earlier installation has left: " + strings.Join(broken, ", "))
	} else {
		p("Finishing what an earlier installation has left: the versions of some packages do not go together")
	}
	err = a.packages.finish(ctx, a.packageRunner(), p, listed)
	if more, ok := errors.AsType[*apt.MoreNeededError](err); ok {
		return rpc.Conflict("An installation that was cut off is not finished yet, because that needs updates that were not chosen: " + versions(more.Updates) + ". The page Server lists them now: choose \"Finish the installation\" there")
	}
	if err != nil {
		return fmt.Errorf("an earlier installation cannot be finished: %w", err)
	}
	return nil
}

func versions(updates []apt.Update) string {
	var list []string
	for _, u := range updates {
		list = append(list, u.Name+" "+u.To)
	}
	return strings.Join(list, ", ")
}

func problemText(problem api.SourceProblem) string {
	if problem.Source == "" {
		return "apt cannot read its lists: " + problem.Message
	}
	return "the repository " + problem.Source + " cannot be read or verified: " + problem.Message
}

// setUpdatesMode implements api.OpUpdatesMode. The caller has changeLock, because the setup
// writes the same file.
func (a *Agent) setUpdatesMode(ctx context.Context, req api.UpdatesMode, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := req.Check(); err != nil {
		return none, rpc.Invalid(err.Error())
	}
	setup, err := a.panelSetup()
	if err != nil {
		return none, err
	}
	if !setup.Finished {
		return none, rpc.Conflict("the setup of this server has not finished; run on the server: sudo simple-panel setup")
	}
	if !req.Auto {
		if err := a.oncePer("automatic updates were turned off", maxModes, ""); err != nil {
			return none, err
		}
	}
	repos, manual, unclear, err := a.updateRepos()
	if err != nil {
		return none, err
	}
	if unclear != "" { // the file below would lose that repository
		return none, rpc.Conflict(unclear + " does not say where the repository of the panel is, so the setting was not changed. Run install.sh again")
	}
	i := slices.IndexFunc(repos, func(repo apt.Repo) bool { return repo.Name == req.Source })
	if i < 0 {
		return none, rpc.Conflict("this server does not have the repository " + req.Source)
	}
	if byHand, err := a.handmade(apt.AutomaticConf); err != nil {
		return none, err
	} else if byHand {
		return none, rpc.Conflict("Somebody has changed " + apt.AutomaticConf + ", which this setting would replace, so nothing was changed. Write the file again on the page Server first")
	}
	manual = slices.DeleteFunc(manual, func(name string) bool { return name == req.Source })
	if !req.Auto {
		manual = append(manual, req.Source)
	}
	slices.Sort(manual)
	var txn sysrun.Txn
	// The record first: the setup writes the other one from it.
	if err := a.recordFile(file{path: apt.AutomaticConf, data: apt.RenderAutomatic(repos, manual)}); err != nil {
		return none, err
	}
	err = errors.Join(txn.Write(a.at(apt.ManualPath), apt.RenderManual(manual), 0o644), txn.Write(a.at(apt.AutomaticConf), apt.RenderAutomatic(repos, manual), 0o644))
	var automatic apt.Automatic
	if err == nil {
		automatic, err = apt.ReadAutomatic(ctx, a.run)
	}
	if err != nil {
		return none, rpc.Failed("the setting was not changed", errors.Join(err, txn.Rollback()))
	}
	if err := a.recordWritten(apt.AutomaticConf, apt.RenderAutomatic(repos, manual)); err != nil {
		return none, err
	}
	pattern := automatic.Covers(repos[i])
	switch {
	case req.Auto && pattern == "":
		p("The setting is stored, but another file in /etc/apt/apt.conf.d still keeps these updates from being installed by themselves")
	case req.Auto:
		p("Automatic updates from " + repos[i].Host() + " are turned on")
	case pattern != "":
		p(fmt.Sprintf("The setting is stored, but another file in /etc/apt/apt.conf.d still has these updates installed by themselves, with the pattern %q", pattern))
	default:
		p("Automatic updates from " + repos[i].Host() + " are turned off. Security updates wait as well, until somebody installs them on the page Server")
	}
	return none, nil
}
