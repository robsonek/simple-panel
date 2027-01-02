package agent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Databases of sites are on a server of their kind. Each server comes with the first database that is wanted on it,
// and then stays, as with a version of PHP. So each place that says something about servers asks for installedServers:
// that one is missing is as usual as that it is there. What differs between them is in their descriptions, and
// everything here is the same for all.
//
// All sites share one MariaDB. Of PostgreSQL, only the programs are for all, and each site has a service of its own, see
// postgres.go. So that has no unit, and nothing of what is about one.

// databaseServer describes a server.
type databaseServer struct {
	kind    api.DatabaseKind
	service string // its name in api.ServiceRef, and that of its files

	// unit is that for systemd, and port where it listens.
	unit string
	port int

	// installed is a file that is there from the end of the first installation on, or earlier, see isInstalled. Until
	// then, nobody reads anything about the server, and the next attempt may begin anew.
	installed string

	// repo has the packages, of which the first one is the server itself. line says which versions they are of.
	repo     apt.Repo
	packages []string
	line     string

	// strangers and traces are packages and files that only somebody else has brought, as patterns, if the panel has
	// not begun. program is what listens at port.
	strangers, traces []string
	program           string

	// first are files that are there before the packages, and go again if those do not come.
	first func() ([]file, error)
	// lost refuses to go on with a server whose data are gone, before anything makes empty ones in their place.
	lost func() error
	// bring has the server run with the files of the panel, once the packages are there. It can be repeated at any time.
	// anew: the installation has never come to its end, so what an attempt has left that was cut off can go. That is no proof
	// that nobody has used the server since.
	bring func(ctx context.Context, anew bool, p rpc.Progress) error

	marker string // of a change of its files
	files  func() ([]file, error)
	renew  func(context.Context) error // writes them, and never restarts the server
	test   func(context.Context) error // whether it would start with them
	ask    func(context.Context) error // whether it answers
}

func (s databaseServer) name() string { return s.kind.String() }

// databaseServers has the descriptions of all, in the order of the pages.
func (a *Agent) databaseServers() []databaseServer {
	return []databaseServer{a.mariadbServer(), a.postgresServer()}
}

func (a *Agent) serverOf(kind api.DatabaseKind) databaseServer {
	all := a.databaseServers()
	return all[slices.IndexFunc(all, func(s databaseServer) bool { return s.kind == kind })]
}

// installedServers are those that the panel has installed. With an error, there can be more.
func (a *Agent) installedServers() (servers []databaseServer, err error) {
	for _, s := range a.databaseServers() {
		ok, unknown := a.isInstalled(s)
		if err = errors.Join(err, unknown); ok {
			servers = append(servers, s)
		}
	}
	return servers, err
}

// isInstalled reports whether the panel has installed a server. With a database in the record it has: if the server or
// its files are gone then, that is a trouble and not as usual.
func (a *Agent) isInstalled(s databaseServer) (bool, error) {
	if marked, err := a.isMarked(s); err != nil || marked {
		return marked, err
	}
	dbs, err := a.loadDatabases()
	return len(dbs.ofKind(s.kind).Databases) > 0, err
}

// isMarked reports whether the files alone say that a server is installed.
func (a *Agent) isMarked(s databaseServer) (bool, error) {
	there, err := a.exists(s.installed)
	if err != nil || !there {
		return false, err
	}
	begun, err := a.unfinished(begunServer(s))
	return err == nil && begun == "", err
}

// hasRepo reports whether the server has a repository of apt.Wanted, or something of it.
func (a *Agent) hasRepo(repo apt.Repo) (bool, error) {
	for _, path := range repo.Files() {
		if ok, err := a.exists(path); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// installingServer is held while a server is being installed. A command of root can do that as well, which is another process.
// It comes before changeLock.
func installingServer(s databaseServer) string {
	return "/run/simple-panel-installing-" + s.service + ".lock"
}

// begunServer is the marker of an installation that has not ended. With it, what is there is the panel's own.
func begunServer(s databaseServer) string { return "install-" + s.service }

// installDatabaseServer implements api.OpDBInstall.
func (a *Agent) installDatabaseServer(ctx context.Context, req api.DBInstall, p rpc.Progress) (struct{}, error) {
	return struct{}{}, a.installServer(ctx, a.serverOf(req.Kind), p)
}

// serverRoom is about what a server takes with its first data, and what apt downloads for it.
const serverRoom = 600 << 20

// installServer makes sure that a server is there and runs as the panel wants it. It can be cut off at any point and
// repeated, and changes nothing if all is well. The caller does not have changeLock.
func (a *Agent) installServer(ctx context.Context, s databaseServer, p rpc.Progress) error {
	return a.whileItSays(followLimit, "The installation", p, func(p rpc.Progress) error {
		release, err := a.acquireSaying(ctx, installingServer(s), operationWait, p)
		if err != nil {
			return rpc.Failed("another installation of "+s.name()+" has not ended yet, try again in a moment", err)
		}
		defer release()
		there, err := a.isInstalled(s)
		if err != nil {
			return err
		}
		states, err := apt.States(ctx, a.run, s.packages...)
		if err != nil {
			return rpc.Failed("cannot find out whether "+s.name()+" is installed", err)
		}
		marker, err := a.unfinished(begunServer(s))
		if err != nil {
			return err
		}
		// Without these files, the attempt did not get as far as the packages, so what is there is not from it.
		begun := marker != "" && a.wroteFirst(s)
		first := !there && !begun
		if s.lost != nil && !first && (there || states[s.packages[0]] == "installed") {
			if err := s.lost(); err != nil {
				return err
			}
		}
		if !there {
			if err := a.refuseStranger(ctx, s, begun); err != nil {
				return err
			}
			if err := a.needSpace("/var/lib", serverRoom); first && err != nil {
				return rpc.Conflict(s.name() + " was not installed: " + err.Error())
			}
			if err := a.mark(begunServer(s), markApply); err != nil {
				return err
			}
		}
		if slices.ContainsFunc(s.packages, func(name string) bool { return states[name] != "installed" }) {
			if err := a.addServer(ctx, s, first, p); err != nil {
				return err
			}
		}
		if s.bring != nil {
			if err := s.bring(ctx, !there, p); err != nil {
				if isReported(err) {
					return err
				}
				return rpc.Failed(s.name()+" is installed, but not ready. Try again. What was in the way: "+strings.TrimSuffix(why(err), "."), err)
			}
		} else if err := s.renew(ctx); err != nil {
			return err
		}
		if ok, err := a.exists(s.installed); err != nil {
			return err
		} else if !ok { // that of MariaDB is among its files
			if err := a.writeFile(file{path: s.installed, mode: 0o600}); err != nil {
				return err
			}
		}
		if err := a.remove(markerPath(begunServer(s))); err != nil {
			return err
		}
		if err := a.openDatabases(ctx, p); err != nil {
			return rpc.Failed(s.name()+" is installed, but the rules for what sites reach in the network do not let them reach it yet. Try again", err)
		}
		a.updateAlone(ctx, s.name(), p)
		p(s.name() + " is installed")
		return nil
	})
}

// wroteFirst reports whether the files that come before the packages of a server are from the panel, also if another
// version of it has written them, or with another size of the memory.
func (a *Agent) wroteFirst(s databaseServer) bool {
	files, _ := s.first() // where they are it says in any case
	return !slices.ContainsFunc(files, func(f file) bool {
		data, err := os.ReadFile(a.at(f.path))
		return err != nil || !bytes.HasPrefix(data, []byte("# Managed by simple-panel"))
	})
}

// refuseStranger returns an error if somebody else has a server here, which the panel does not touch. begun: what is there
// is from an earlier attempt.
func (a *Agent) refuseStranger(ctx context.Context, s databaseServer, begun bool) error {
	const refused = " The panel does not touch it, and nothing was changed"
	if !begun {
		states, err := apt.States(ctx, a.run, s.strangers...)
		if err != nil {
			return rpc.Failed("cannot find out whether "+s.name()+" is installed", err)
		}
		var packages []string
		for name, state := range states {
			if apt.Present(state) {
				packages = append(packages, name)
			}
		}
		if slices.Sort(packages); len(packages) > 0 {
			return rpc.Conflict(fmt.Sprintf("A %s that the panel has not installed is on this server already: the package %s.%s. If nobody needs it, remove it together with its databases, and try again", s.name(), packages[0], refused))
		}
		for _, pattern := range s.traces {
			found, err := filepath.Glob(a.at(pattern))
			if err != nil {
				return err
			}
			if len(found) > 0 {
				path := "/" + strings.TrimPrefix(strings.TrimPrefix(found[0], a.root), "/")
				return rpc.Conflict(fmt.Sprintf("Something of another %s is on this server: %s.%s. If nobody needs it, move it away and try again", s.name(), path, refused))
			}
		}
	}
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return rpc.Failed(fmt.Sprintf("it cannot be told who listens at port %d, so nothing was changed", s.port), err)
	}
	for _, l := range listeners {
		if l.Port == s.port && (!begun || l.Program != s.program) {
			return rpc.Conflict(fmt.Sprintf("Another program listens at port %d of this server, which %s needs: %q.%s. Stop it or give it another port, and try again", s.port, s.name(), cmp.Or(l.Program, "unknown"), refused))
		}
	}
	return nil
}

// addServer adds the repository and installs the packages. If that does not get as far as the server itself, and this is
// the first attempt, everything is as before.
func (a *Agent) addServer(ctx context.Context, s databaseServer, first bool, p rpc.Progress) (err error) {
	hadRepo, err := a.hasRepo(s.repo)
	if err != nil {
		return err
	}
	if first {
		defer func() {
			if err != nil {
				a.withdrawServer(context.WithoutCancel(ctx), s, hadRepo)
			}
		}()
	}
	runner, err := a.runnerForPHP(ctx)
	if err != nil {
		return err
	}
	p("Checking the package repository of " + s.name())
	if err := a.ensureRepo(ctx, runner, s.repo, p); err != nil {
		return serverRepoProblem(s, err)
	}
	// Debian has packages of the same names, and apt would take those without a word.
	err = a.packages.candidates(ctx, a.run, s.repo, s.packages...)
	if other, ok := errors.AsType[*apt.OtherCandidateError](err); ok {
		return rpc.Failed(fmt.Sprintf("%[1]s was not installed: %[2]v. The panel only installs %[1]s %[3]s of %[4]s. Look for a file in /etc/apt/preferences.d or for another repository on this server that has %[5]s, and try again", s.name(), other, s.line, s.repo.Host(), other.Package), err)
	}
	if err != nil {
		return rpc.Failed("cannot find out which "+s.name()+" apt would install", err)
	}
	files, err := s.first()
	if err != nil {
		return err
	}
	for _, f := range files {
		dir := filepath.Dir(f.path)
		for _, dir := range []string{filepath.Dir(dir), dir} { // whatever umask somebody has: the server has to read them
			if err := a.ensureDir(dir, 0o755, 0, 0); err != nil {
				return err
			}
		}
		if err := a.writeDue(f); err != nil {
			return err
		}
	}
	// As cutOffPHP.
	if err := a.finishFirst(ctx, s.name(), func() (bool, error) {
		states, err := apt.States(ctx, a.run, s.packages...)
		if err != nil || slices.ContainsFunc(s.packages, func(name string) bool { return apt.Broken(states[name]) }) {
			return err == nil, err
		}
		return a.packages.unmet(ctx, a.run)
	}, p); err != nil {
		return err
	}
	p("Installing " + s.name())
	if err := a.installMinimal(ctx, runner, p, s.packages...); err != nil {
		return notInstalled(s.name(), err)
	}
	return nil
}

func serverRepoProblem(s databaseServer, err error) error {
	if needed, ok := errors.AsType[databaseNeeded](err); ok {
		return rpc.Conflict("The package repository of " + s.name() + " is not set up, " + needed.because())
	}
	if errors.Is(err, apt.ErrForeignKey) {
		return rpc.Failed(fmt.Sprintf("%s was not installed, because %s is signed with a key that this version of the panel does not know. The project may have changed its key, or somebody else pretends to be it. Update the panel and try again. Do not add the key yourself", s.name(), s.repo.Host()), err)
	}
	return rpc.Failed(fmt.Sprintf("%s was not installed, because its package repository cannot be used: %s. Nothing was changed. See whether this server reaches it: curl -I %sdists/%s/InRelease. Then try again", s.name(), strings.TrimSuffix(tail(err.Error()), "."), s.repo.URI, s.repo.Suite), err)
}

// withdrawServer takes back what addServer has prepared, unless something of the server is there by now, or a package is
// half installed, which somebody can finish later.
func (a *Agent) withdrawServer(ctx context.Context, s databaseServer, hadRepo bool) {
	states, err := apt.States(ctx, a.run, s.packages...)
	if err == nil && (apt.Present(states[s.packages[0]]) || slices.ContainsFunc(s.packages, func(name string) bool { return apt.Broken(states[name]) })) {
		return // the next attempt goes on from there
	}
	if err == nil {
		first, _ := s.first() // where they are it says in any case
		for _, f := range first {
			err = errors.Join(err, a.remove(f.path))
		}
	}
	if err == nil && !hadRepo {
		err = a.packages.removeRepo(s.repo)
	}
	if err == nil {
		err = a.remove(markerPath(begunServer(s)))
	}
	if err != nil {
		slog.Error("something stays although a database server was not installed", "server", s.name(), "error", err)
	}
}

// openDatabases has the rules for the network let sites reach each server that is installed, if they do not do that yet.
func (a *Agent) openDatabases(ctx context.Context, p rpc.Progress) error {
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return err
	}
	defer release()
	return a.openWithLock(ctx)
}

// openWithLock is openDatabases for whoever has changeLock.
func (a *Agent) openWithLock(ctx context.Context) error {
	sites, err := a.networkSites(nil)
	if err != nil {
		return err
	}
	rules, err := a.networkFile(sites)
	if err != nil {
		return err
	}
	if due, err := a.mustWrite(rules); err != nil || !due {
		return err
	}
	err = a.ensureNetwork(ctx)
	if _, files := errors.AsType[notBound](err); files {
		return nil // the rules are in place, and the look says what is wrong
	}
	return err
}

// updateAlone has the updates of a repository that has just come installed by themselves, like those of the others.
// If that does not work, RenewFiles tries it again.
func (a *Agent) updateAlone(ctx context.Context, name string, p rpc.Progress) {
	if ok, err := a.exists(apt.AutomaticConf); err == nil && !ok {
		return // the setup has not come to it yet, or somebody has deleted it
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err == nil {
		err = a.renewAutomatic(ctx)
		release()
	}
	if err != nil {
		slog.Error("updates of a database server are not installed by themselves yet", "server", name, "error", err)
		p("Warning: updates of " + name + " are not installed by themselves yet: " + strings.TrimSuffix(plain(err), ".") + ". The panel tries that again within some hours")
	}
}

// restartServer is for somebody who has asked for it, so it also ends a server that hangs, see endSilent. It does not take changeLock,
// which nobody may hold for minutes.
func (a *Agent) restartServer(ctx context.Context, s databaseServer, p rpc.Progress) error {
	if err := a.needServer(s.kind); err != nil {
		return err
	}
	return a.sparing(ctx, s, func() error {
		if err := a.testServer(ctx, s, p); err != nil {
			return err
		}
		defer a.endSilent(ctx, s, p)()
		return a.restartUnit(ctx, s.unit, databaseRestart, p)
	})
}

// sparing restarts a server, unless something needs it right now. restart has databaseLock.
func (a *Agent) sparing(ctx context.Context, s databaseServer, restart func() error) error {
	release, what, err := a.holdDatabases(ctx)
	if release != nil {
		defer release()
	}
	if err == nil && what == "" {
		// Packages have no lock that could be held here: if theirs are installed from now on,
		// their scripts and this restart come one after the other in systemd.
		what, err = a.longWork(ctx)
	}
	if err != nil {
		return rpc.Failed("it cannot be told whether something needs "+s.name()+" right now, so it was not restarted", err)
	} else if what != "" {
		return rpc.Conflict(s.name() + " was not restarted, because " + what + ". Try again once that has ended")
	}
	return restart()
}

func (a *Agent) testServer(ctx context.Context, s databaseServer, p rpc.Progress) error {
	p("Testing the configuration of " + s.name())
	if err := s.test(ctx); err != nil {
		return rpc.Failed(s.name()+" was not restarted and goes on as before, because it would not start again: "+why(err), err)
	}
	return nil
}

func (a *Agent) restartServerTested(ctx context.Context, s databaseServer, p rpc.Progress) error {
	if err := a.testServer(ctx, s, p); err != nil {
		return err
	}
	return a.restartUnit(ctx, s.unit, databaseRestart, p)
}

// serverAnswers is how long a server may take to answer after its start. Replaced by tests.
var serverAnswers = 30 * time.Second

// startServer has a server run, now and from each start of the system on, and waits until it answers. If one of settings,
// which are files, is later than the start of its process, it may not have read that and is restarted, unless something
// needs it now. With anew nothing can need it: its installation has not ended, and a restore that is waiting for that has
// the lock itself.
func (a *Agent) startServer(ctx context.Context, s databaseServer, anew bool, p rpc.Progress, settings ...string) error {
	unit, err := a.serverUnit(ctx, s)
	if err != nil {
		return err
	}
	if unit["LoadState"] == "masked" {
		if err := a.systemctl(ctx, "unmask", s.unit); err != nil {
			return err
		}
	}
	if unit["UnitFileState"] != "enabled" {
		if err := a.systemctl(ctx, "enable", s.unit); err != nil {
			return err
		}
	}
	isStarting := func() bool {
		return unit["ActiveState"] == "activating" && !strings.HasPrefix(unit["SubState"], "auto-restart")
	}
	if isStarting() { // after a power cut it repairs its data, and would begin with that again
		p(s.name() + " is starting")
		if err := a.waitForServer(ctx, s, true); err != nil {
			return err
		}
		if unit, err = a.serverUnit(ctx, s); err != nil { // before that, its process may not have begun
			return err
		}
	}
	if unit["ActiveState"] != "active" && !isStarting() {
		if err := a.restartUnit(ctx, s.unit, databaseRestart, p); err != nil {
			return err
		}
	} else if later, err := a.laterThan(unit["ExecMainStartTimestamp"], settings); err != nil {
		return err
	} else if later {
		restart := a.restartChanged
		if anew {
			restart = a.restartServerTested
		}
		if err := restart(ctx, s, p); err != nil {
			return err
		}
	}
	return a.waitForServer(ctx, s, false)
}

// serverUnit is what systemd says about a server.
func (a *Agent) serverUnit(ctx context.Context, s databaseServer) (map[string]string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--timestamp=us+utc", "--property=Id,LoadState,UnitFileState,ActiveState,SubState,ExecMainStartTimestamp", "--", s.unit}})
	return parseUnits(res.Stdout)[s.unit], withStderr(err)
}

// waitForServer returns once a server answers. With starting, it has begun with that by itself, which can take long.
func (a *Agent) waitForServer(ctx context.Context, s databaseServer, starting bool) error {
	for began := time.Now(); ; {
		err := s.ask(ctx)
		if err != nil && starting && time.Since(began) >= serverAnswers {
			return rpc.Conflict(s.name() + " is still starting, which can take minutes after a power cut. Try again once it runs")
		}
		if err == nil || time.Since(began) >= serverAnswers {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(4 * lockPoll):
		}
	}
}

// laterThan reports whether one of these files is from after a start, as systemd writes that with --timestamp=us+utc.
func (a *Agent) laterThan(start string, files []string) (bool, error) {
	if len(files) == 0 {
		return false, nil
	}
	began, err := time.Parse("Mon 2006-01-02 15:04:05.000000 MST", start)
	if err != nil {
		return false, fmt.Errorf("systemd does not say when it was started: %w", err)
	}
	for _, path := range files {
		changed, err := a.changed(a.at(path)) // and not when its content was written, which can have come into its place later
		if err != nil {
			return false, err
		}
		if changed.After(began) {
			return true, nil
		}
	}
	return false, nil
}

// restartChanged does not ask for longWork, which a command of root is itself.
func (a *Agent) restartChanged(ctx context.Context, s databaseServer, p rpc.Progress) error {
	release, err := a.neededDatabases(ctx, false)
	if needed, ok := errors.AsType[databaseNeeded](err); ok {
		return rpc.Conflict(s.name() + " has to be restarted, but " + needed.what + ". Try again once that has ended")
	}
	if err != nil {
		return err
	}
	defer release()
	return a.restartServerTested(ctx, s, p)
}

// DatabaseServer is a server for the setup.
type DatabaseServer struct {
	Kind     api.DatabaseKind
	Unit     string // "" if it runs for each site by itself
	Packages []string
}

// DatabaseServers returns those that are installed. With an error, there can be more.
func DatabaseServers(r sysrun.Runner) (list []DatabaseServer, err error) {
	servers, err := New(r).installedServers()
	for _, s := range servers {
		list = append(list, DatabaseServer{s.kind, s.unit, s.packages})
	}
	return list, err
}

// KeepDatabaseServers brings all of them back to what the panel wants, and finishes an installation that was cut off.
func KeepDatabaseServers(ctx context.Context, r sysrun.Runner, p rpc.Progress) error {
	a := New(r)
	defer a.WaitForPackages(p)
	return a.keepServers(ctx, p)
}

func (a *Agent) keepServers(ctx context.Context, p rpc.Progress) (err error) {
	none := true
	for _, s := range a.databaseServers() {
		there, unknown := a.isInstalled(s)
		begun, unread := a.unfinished(begunServer(s))
		if failed := errors.Join(unknown, unread); failed != nil {
			none, err = false, errors.Join(err, failed)
			continue
		}
		if !there && (begun == "" || !a.wroteFirst(s)) {
			continue
		}
		none = false
		if trouble := a.installServer(ctx, s, p); trouble != nil {
			err = errors.Join(err, errors.New(why(trouble)))
		}
	}
	if none {
		p("None is here yet: each one comes with the first database that somebody wants on it")
	}
	return err
}

// AskDatabaseServer says what is wrong with one of them. It listens for others only while a database is open.
func AskDatabaseServer(ctx context.Context, r sysrun.Runner, of DatabaseServer) error {
	a := New(r)
	s := a.serverOf(of.Kind)
	if s.unit == "" {
		return nil
	}
	if err := s.ask(ctx); err != nil {
		return fmt.Errorf("%s does not answer: %w", s.name(), err)
	}
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	for _, l := range listeners {
		if l.Port == s.port && !l.Local() && !dbs.ofKind(s.kind).open() {
			return fmt.Errorf("%s listens at more than 127.0.0.1, although the panel has told it otherwise. It reads that only at its start: if a database was open to other addresses until lately, its next restart ends this", s.name())
		}
	}
	return nil
}
