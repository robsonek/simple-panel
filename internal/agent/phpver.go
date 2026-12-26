package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// listedSites is how many sites a refusal names at most.
const listedSites = 20

// packagesWait is how long the removal of a version waits for other package operations, and
// packagesPoll how often it tries again. Tests replace packagesPoll.
const packagesWait = 10 * time.Minute

var packagesPoll = 5 * time.Second

// countedPHP is an operation that installs or removes a version, with the limit for those.
func (a *Agent) countedPHP(h func(context.Context, api.PHPRef, rpc.Progress) (struct{}, error)) func(context.Context, api.PHPRef, rpc.Progress) (struct{}, error) {
	return func(ctx context.Context, ref api.PHPRef, p rpc.Progress) (struct{}, error) {
		if err := a.oncePer("a version of PHP was installed or removed", maxPHP, ""); err != nil {
			return struct{}{}, err
		}
		return h(ctx, ref, p)
	}
}

// installPHP implements api.OpPHPInstall, together with countedPHP. A restore uses it as well.
func (a *Agent) installPHP(ctx context.Context, ref api.PHPRef, p rpc.Progress) (struct{}, error) {
	return struct{}{}, a.whileItSays(followLimit, "The installation", p, func(p rpc.Progress) error { return a.installVersion(ctx, ref, p) })
}

// whileItSays does something with packages. A script of a package can wait for ever, for example
// for an answer. So if do says nothing for as long as limit, this returns an error, and do goes
// on without anybody who waits for it. What it does then is on the page about the server.
func (a *Agent) whileItSays(limit time.Duration, what string, p rpc.Progress, do func(rpc.Progress) error) error {
	says, ended, given := make(chan string), make(chan error, 1), make(chan struct{})
	defer close(given)
	a.packageWork.Go(func() {
		defer func() {
			if v := recover(); v != nil { // here it would end the agent
				ended <- fmt.Errorf("panic: %v", v)
			}
		}()
		ended <- do(func(line string) {
			select {
			case says <- line:
			case <-given:
			}
		})
	})
	for {
		silence := time.NewTimer(limit)
		select {
		case line := <-says:
			silence.Stop()
			p(line)
		case err := <-ended:
			silence.Stop()
			return err
		case <-silence.C:
			return rpc.Failed(fmt.Sprintf("%s has said nothing for %d minutes. It goes on, but nothing else waits for it any more. %sThe page Server shows what becomes of it. As long as it is at work, a restart of the server or of the agent waits for it for up to 15 minutes", what, int(limit/time.Minute), a.whatHangs()), nil)
		}
	}
}

// WaitForPackages returns when nothing of whileItSays is at work any more. The agent does not end
// before: apt and dpkg go on without it, but would have nobody who reads what they write.
// The same goes for a command of root, whose unit systemd would clean up. p, which may be nil,
// hears if that takes long.
func (a *Agent) WaitForPackages(p rpc.Progress) {
	done := make(chan struct{})
	go func() {
		a.packageWork.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(time.Second):
	}
	if p != nil {
		p("Waiting for dpkg, which is still at work and must not be cut off")
	}
	<-done
}

func (a *Agent) installVersion(ctx context.Context, ref api.PHPRef, p rpc.Progress) error {
	version := ref.Version
	runner, err := a.runnerForPHP(ctx)
	if err != nil {
		return err
	}
	p("Checking the package repository of PHP")
	if err := a.ensureSury(ctx, runner, p); err != nil {
		return err
	}
	// Masked before the installation, the service of the package never starts.
	// One that is installed already may run, so it is stopped as well.
	installed, err := a.exists(fpmProgram(version))
	if err != nil {
		return err
	}
	switch {
	case installed:
		err = a.maskDefaultFPM(ctx, version)
	case !a.masked(stockUnit(version)):
		err = a.systemctl(ctx, "mask", stockUnit(version))
	}
	if err != nil {
		return rpc.Failed("cannot turn off the default PHP-FPM service", err)
	}
	if err := a.finishFirst(ctx, "PHP "+version.String(), func() (bool, error) { return a.cutOffPHP(ctx, version) }, p); err != nil {
		return err
	}
	p("Installing PHP " + version.String())
	if err := a.install(ctx, runner, p, apt.PHPPackages(version)...); err != nil {
		return notInstalled("PHP "+version.String(), err)
	}
	p("PHP " + version.String() + " is installed")
	return nil
}

// finishFirst finishes what an earlier installation has left, if that keeps packages from being
// installed. what is their name for people, and cut reports whether that is so.
func (a *Agent) finishFirst(ctx context.Context, what string, cut func() (bool, error), p rpc.Progress) error {
	left, err := cut()
	if err != nil {
		return rpc.Failed("cannot find out what is installed of "+what, err)
	}
	if !left {
		return nil
	}
	err = a.finishPackages(ctx, nil, nil, p)
	if err == nil {
		return nil
	}
	// That can be about something else, which does not keep these from being installed.
	if left, again := cut(); again == nil && !left {
		slog.Warn("packages other than those of "+what+" are only half installed", "error", err)
		return nil
	}
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok { // by now
		return rpc.Conflict(what + " was not repaired completely, " + needed.because())
	}
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return reported
	}
	return rpc.Failed(fmt.Sprintf("cannot repair %s%s", what, aptErrors(err)), err)
}

func (a *Agent) ensureSury(ctx context.Context, runner apt.Runner, p rpc.Progress) error {
	err := a.ensureRepo(ctx, runner, apt.Sury, p)
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok { // by now
		return rpc.Conflict("The package repository of PHP is not set up, " + needed.because())
	}
	if err != nil {
		return rpc.Failed("cannot set up the package repository of PHP", err)
	}
	return nil
}

// notInstalled is the error for the panel if packages could not be installed.
func notInstalled(what string, err error) error {
	if more, ok := errors.AsType[*apt.MoreNeededError](err); ok {
		return rpc.Conflict(what + " was not installed, because apt also needs this for it: " + versions(more.Updates) + ". Install the updates on the page Server first, or finish there what was cut off, and then try this again")
	}
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok { // by now
		return rpc.Conflict(what + " was not installed completely, " + needed.because())
	}
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return reported
	}
	return rpc.Failed("cannot install "+what+aptErrors(err), err)
}

// cutOffPHP reports whether an installation was cut off so that PHP cannot be installed: some of
// this version is only half installed, or apt refuses everything because versions of other
// packages do not go together.
func (a *Agent) cutOffPHP(ctx context.Context, version ident.PHPVersion) (bool, error) {
	states, err := a.phpStates(ctx)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(versionPackages(version), func(name string) bool { return apt.Broken(states[name]) }) {
		return true, nil
	}
	return a.packages.unmet(ctx, a.run)
}

// runnerForPHP is runnerForPackages with the way out that the panel has.
func (a *Agent) runnerForPHP(ctx context.Context) (apt.Runner, error) {
	run, err := a.runnerForPackages(ctx)
	if reported, ok := errors.AsType[*rpc.Error](err); ok && reported.Code == rpc.CodeConflict {
		return nil, rpc.Conflict(reported.Message + ". The page Server has the button \"Finish the installation\" for them")
	}
	return run, err
}

// removalLock is held while the packages of a version go away. It is a file, because a restore is
// another process, and a lock, because that ends with whoever holds it.
func removalLock(version ident.PHPVersion) string {
	return "/run/simple-panel-removing-php" + version.String() + ".lock"
}

// aptErrors returns what apt said went wrong, to be appended to a message.
func aptErrors(err error) string {
	var exit *sysrun.ExitError
	if !errors.As(err, &exit) {
		return ""
	}
	var lines []string
	for line := range strings.Lines(tail(exit.Stderr)) {
		if strings.HasPrefix(line, "E: ") {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return ": " + strings.Join(lines, "\n")
}

// removePHP implements api.OpPHPRemove. From the check whether a site uses the version until
// that is gone, nothing else changes the server: a restore could create such a site.
func (a *Agent) removePHP(ctx context.Context, ref api.PHPRef, p rpc.Progress) (struct{}, error) {
	return onceFree(a, packagesWait, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(packagesPoll):
			return nil
		}
	}, a.removeUnusedPHP)(ctx, ref, p)
}

// removeUnusedPHP removes a version that no site uses. Its configuration stays, and nothing
// of any site is touched. It does not wait for other package operations, see onceFree. The
// caller has changeLock.
func (a *Agent) removeUnusedPHP(ctx context.Context, ref api.PHPRef, p rpc.Progress) (struct{}, error) {
	version := ref.Version
	sites, err := a.sitesUsing(version)
	if err != nil {
		return struct{}{}, rpc.Failed("cannot find out which sites use PHP "+version.String(), err)
	}
	if len(sites) > 0 {
		return struct{}{}, rpc.Conflict(fmt.Sprintf("PHP %s is used by %s. Choose another version for them first.", version, listSites(sites)))
	}
	if sites, err = a.sitesRunning(ctx, version); err != nil {
		return struct{}{}, rpc.Failed("cannot find out which sites run PHP "+version.String(), err)
	}
	if len(sites) > 0 {
		return struct{}{}, rpc.Conflict(fmt.Sprintf("PHP %s still runs for %s, although their settings name another version: a change was interrupted. Apply them again first.",
			version, listSites(sites)))
	}
	// To finish that first could take minutes, in which nobody can change a site.
	if unmet, err := a.packages.unmet(ctx, a.run); err != nil {
		return struct{}{}, rpc.Failed("cannot find out whether packages can be removed", err)
	} else if unmet {
		return struct{}{}, rpc.Conflict("An installation was cut off, and until it is finished apt removes nothing. Choose \"Finish the installation\" on the page Server first")
	}
	runner, err := a.runnerForPHP(ctx)
	if err != nil {
		return struct{}{}, err
	}
	p("Removing PHP " + version.String())
	// Meanwhile nobody can change any site, so this gives up earlier.
	err = a.whileItSays(packagesWait, "The removal", p, func(p rpc.Progress) error {
		// It can go on after this has given up, see checkInstalled.
		release, err := a.acquireWithin(ctx, removalLock(version), quietWait)
		if errors.Is(err, context.DeadlineExceeded) {
			return rpc.Conflict(fmt.Sprintf("PHP %s is being removed already", version))
		}
		if err != nil {
			return err
		}
		defer release()
		// A restore that has it may wait for changeLock, which is held here, so this gives up soon.
		restoring, err := a.acquireWithin(ctx, restoringLock(version), quietWait)
		if errors.Is(err, context.DeadlineExceeded) {
			return rpc.Conflict(fmt.Sprintf("PHP %s is being prepared for a site that is being restored", version))
		}
		if err != nil {
			return err
		}
		defer restoring()
		extensions, err := a.acquireWithin(ctx, extendingLock(version), quietWait)
		if errors.Is(err, context.DeadlineExceeded) {
			return rpc.Conflict(fmt.Sprintf("An extension of PHP %s is being added or removed. Try again once that has ended", version))
		}
		if err != nil {
			return err
		}
		defer extensions()
		return a.removePackages(ctx, runner, p, versionPackages(version)...)
	})
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return struct{}{}, reported
	}
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok {
		return struct{}{}, rpc.Conflict("PHP " + version.String() + " was not removed completely, " + needed.because())
	}
	if more, ok := errors.AsType[*apt.MoreNeededError](err); ok {
		return struct{}{}, rpc.Conflict(fmt.Sprintf("PHP %[1]s was not removed, because apt would also install this: %[2]s. Something that stays on this server needs one of them, or an installation was cut off, which the page Server can finish. To see what apt would do, run on the server: sudo apt-get -s remove php%[1]s-common", version, versions(more.Updates)))
	}
	if more, ok := errors.AsType[*apt.MoreRemovedError](err); ok {
		return struct{}{}, rpc.Conflict(fmt.Sprintf("PHP %s was not removed, because apt would also remove this, which the job has not named: %s. It has come since the job began. If it can go, remove PHP again", version, strings.Join(more.Names, ", ")))
	}
	if err != nil {
		failed := rpc.Failed(fmt.Sprintf("cannot remove PHP %s%s", version, aptErrors(err)), err)
		if errors.Is(err, apt.ErrLocked) {
			p("Waiting for another package operation to finish")
			return struct{}{}, occupied{failed}
		}
		return struct{}{}, failed
	}
	p("PHP " + version.String() + " is removed")
	return struct{}{}, nil
}

// listSites names the first sites of a list, and says how many there are besides.
func listSites(sites []string) string {
	if more := len(sites) - listedSites; more > 0 {
		sites = append(slices.Clone(sites[:listedSites]), fmt.Sprintf("%d more", more))
	}
	return strings.Join(sites, ", ")
}

// versionPackages are the packages of a version that the panel installs or
// removes. Every other package of the version depends on the common one, such as
// an extension that an administrator added.
func versionPackages(version ident.PHPVersion) []string {
	return append(apt.PHPPackages(version), "php"+version.String()+"-common")
}

func (a *Agent) phpStates(ctx context.Context) (map[string]string, error) {
	return apt.States(ctx, a.run, "php[0-9].[0-9]-*")
}

// brokenPHP returns the versions of which packages are missing or half done.
func brokenPHP(states map[string]string) []ident.PHPVersion {
	broken := []ident.PHPVersion{}
	for _, version := range ident.PHPVersions() {
		present, complete := false, true
		for _, name := range apt.PHPPackages(version) {
			present = present || apt.Present(states[name])
			complete = complete && states[name] == "installed"
		}
		if present && (!complete || apt.Broken(states["php"+version.String()+"-common"])) {
			broken = append(broken, version)
		}
	}
	return broken
}

// noExtensions are packages of a version that are programs or for developers.
var noExtensions = []string{"fpm", "cli", "common", "cgi", "phpdbg", "dev"}

// extensionsOf returns the installed packages with extensions, also those that somebody has
// added, by version.
func extensionsOf(states map[string]string) map[string][]string {
	extensions := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(states)) {
		version, extension, _ := strings.Cut(strings.TrimPrefix(name, "php"), "-")
		if states[name] == "installed" && !slices.Contains(noExtensions, extension) && !strings.HasSuffix(extension, "-dbgsym") {
			extensions[version] = append(extensions[version], extension)
		}
	}
	return extensions
}

// sitesRunning returns the domains of the sites whose PHP-FPM process is of a version,
// sorted, whatever their files say. If the agent was killed during a change to another
// version, the files name that one already.
func (a *Agent) sitesRunning(ctx context.Context, version ident.PHPVersion) ([]string, error) {
	pids, err := a.processesWith(ctx, version)
	return slices.Sorted(maps.Keys(pids)), err
}

// processesWith returns the main process of PHP-FPM of each site that runs a version, by domain.
func (a *Agent) processesWith(ctx context.Context, version ident.PHPVersion) (map[string]int, error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	domains, units := map[string]string{}, []string{}
	for user, account := range accts.Users {
		unit := fpmUnit(user) + ".service"
		domains[unit] = account.Domain.String()
		units = append(units, unit)
	}
	if len(units) == 0 {
		return nil, nil
	}
	states, err := a.mainProcesses(ctx, units)
	if err != nil {
		return nil, err
	}
	sites := map[string]int{}
	for unit, domain := range domains {
		pid := states[unit].pid
		if pid <= 0 {
			continue
		}
		program, err := os.Readlink(a.at(fmt.Sprintf("/proc/%d/exe", pid)))
		if errors.Is(err, os.ErrNotExist) {
			continue // it has ended
		}
		if err != nil {
			return nil, err
		}
		if program, _ = replacedPath(program); program == fpmProgram(version) {
			sites[domain] = pid
		}
	}
	return sites, nil
}

// sitesUsing returns the domains of the sites whose settings or service name a
// version, sorted. A disabled site counts.
func (a *Agent) sitesUsing(version ident.PHPVersion) ([]string, error) {
	var sites []string
	specs, err := filepath.Glob(a.at(filepath.Join(specDir, "*.json")))
	if err != nil {
		return nil, err
	}
	for _, path := range specs {
		spec, err := a.loadSpec(filepath.Join(specDir, filepath.Base(path)))
		if err != nil {
			return nil, err
		}
		if spec != nil && spec.PHP != nil && spec.PHP.Version == version {
			sites = append(sites, spec.Domain.String())
		}
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	for user, account := range accts.Users {
		unit, err := os.ReadFile(a.at(servicePath(user)))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(unit), "\nExecStart="+fpmProgram(version)+" ") {
			sites = append(sites, account.Domain.String())
		}
	}
	slices.Sort(sites)
	return slices.Compact(sites), nil
}
