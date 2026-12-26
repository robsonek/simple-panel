package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// An extension is a package of a version of PHP. All sites with this version have it: the package
// turns it on for PHP-FPM and for the command line. Programs that start from then on have it, such as
// a cron job, but the PHP-FPM of a site and its programs have read their extensions at their start. No file
// of them was replaced, so Refresh sees no reason to restart them, and this does that itself.

// countedExtension is an operation that adds or removes an extension, with the limit for those.
func (a *Agent) countedExtension(h func(context.Context, api.PHPExtensionRef, rpc.Progress) (struct{}, error)) func(context.Context, api.PHPExtensionRef, rpc.Progress) (struct{}, error) {
	return func(ctx context.Context, ref api.PHPExtensionRef, p rpc.Progress) (struct{}, error) {
		if err := a.oncePer("an extension of PHP was added or removed", maxPHP, ""); err != nil {
			return struct{}{}, err
		}
		return h(ctx, ref, p)
	}
}

// ghostscript is the program that ImageMagick runs for PDF files.
const ghostscript = "/usr/bin/gs"

// extendingLock is held while an extension of a version is added or removed, so that the version
// stays. A restore does that as well, which is another process, see removalLock.
func extendingLock(version ident.PHPVersion) string {
	return "/run/simple-panel-extending-php" + version.String() + ".lock"
}

// restoringLock is held while a restore creates the first site of a version, from the look whether
// there is another one until the site is there. Meanwhile it installs the extensions that the site
// had, about which nobody was asked, so no other site may take the version: see checkState, which asks
// for this lock, and takeVersion.
func restoringLock(version ident.PHPVersion) string {
	return "/run/simple-panel-restoring-php" + version.String() + ".lock"
}

// takesKey is for the context of whoever has the restoringLock of this version.
type takesKey struct{}

// takeVersion is called before a restore creates a site with this version. If no other site uses it,
// the context has takesKey and none can until release is called. The look counts because it is made
// with both locks: whoever had changeLock before is seen, and whoever gets it later is refused. A
// second restore waits for the first one here.
func (a *Agent) takeVersion(ctx context.Context, version ident.PHPVersion, p rpc.Progress) (taking context.Context, release func(), err error) {
	used := func() (bool, error) {
		sites, err := a.sitesUsing(version)
		return len(sites) > 0, err
	}
	nothing := func() {}
	// Without this, others would be refused for no reason while this one waits for changeLock.
	if yes, err := used(); err != nil || yes {
		return ctx, nothing, err
	}
	release, err = a.acquireSaying(ctx, restoringLock(version), operationWait, p)
	if err != nil {
		return ctx, nothing, fmt.Errorf("another restore prepares PHP %s: %w", version, err)
	}
	changes, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		release()
		return ctx, nothing, fmt.Errorf("another command is changing this server: %w", err)
	}
	yes, err := used()
	changes()
	if err != nil || yes {
		release()
		return ctx, nothing, err
	}
	return context.WithValue(ctx, takesKey{}, version), release, nil
}

// checkVersion refuses a version for a site if it is not there, or if a restore prepares it for
// another one. The caller has changeLock.
func (a *Agent) checkVersion(ctx context.Context, version ident.PHPVersion) error {
	if err := a.checkInstalled(version); err != nil || ctx.Value(takesKey{}) == version {
		return err
	}
	if held, err := a.isHeld(restoringLock(version)); err != nil {
		return err
	} else if held {
		return rpc.Conflict(fmt.Sprintf("PHP %s is being prepared for a site that is being restored, so no other site can take it right now. Try again once the restore has ended", version))
	}
	return nil
}

// addPHPExtension implements api.OpPHPExtensionAdd, together with countedExtension.
func (a *Agent) addPHPExtension(ctx context.Context, ref api.PHPExtensionRef, p rpc.Progress) (struct{}, error) {
	if err := a.installExtension(ctx, ref, p); err != nil {
		return struct{}{}, err
	}
	has := fmt.Sprintf("PHP %s has the extension %s now", ref.Version, ref.Extension)
	p(has)
	return struct{}{}, a.restartVersion(ctx, ref.Version, has, p)
}

// removePHPExtension implements api.OpPHPExtensionRemove, together with countedExtension.
func (a *Agent) removePHPExtension(ctx context.Context, ref api.PHPExtensionRef, p rpc.Progress) (struct{}, error) {
	var none struct{}
	err := a.whileItSays(followLimit, "The removal", p, func(p rpc.Progress) error {
		runner, release, err := a.beginExtension(ctx, ref.Version)
		if err != nil {
			return err
		}
		defer release()
		return a.removeOnceFree(ctx, runner, p, apt.PHPExtensionPackage(ref.Version, ref.Extension))
	})
	what := fmt.Sprintf("the extension %s of PHP %s", ref.Extension, ref.Version)
	switch {
	case err == nil:
	case isReported(err):
		return none, err
	default:
		if needed, ok := errors.AsType[mariaDBNeeded](err); ok {
			return none, rpc.Conflict("It is not certain that " + what + " is gone, " + needed.because())
		}
		if more, ok := errors.AsType[*apt.MoreNeededError](err); ok {
			return none, rpc.Conflict(what + " was not removed, because apt would also install this: " + versions(more.Updates) + ". Something that stays on this server needs one of them")
		}
		if more, ok := errors.AsType[*apt.MoreRemovedError](err); ok {
			return none, rpc.Conflict(what + " was not removed, because apt would also remove this, which the job has not named: " + strings.Join(more.Names, ", ") + ". It has come since the job began. If it can go, remove the extension again")
		}
		return none, rpc.Failed("cannot remove "+what+aptErrors(err), err)
	}
	gone := fmt.Sprintf("PHP %s does not have the extension %s any more", ref.Version, ref.Extension)
	p(gone)
	if err := a.testVersion(ctx, ref.Version.String()); ctx.Err() != nil {
		return none, ctx.Err() // that is no answer
	} else if err != nil {
		return none, rpc.Failed(gone+". No site was restarted, because PHP would not start again: "+complaintOr(err), err)
	}
	return none, a.restartVersion(ctx, ref.Version, gone, p)
}

func isReported(err error) bool {
	_, ok := errors.AsType[*rpc.Error](err)
	return ok
}

// complaintOr is complaint for an error that may be about something else than an exit.
func complaintOr(err error) string {
	if text := complaint(err); text != "" {
		return text
	}
	return "the reason is in the log of the agent"
}

// beginExtension makes sure that the version is there and stays, until release is called. Without it,
// apt would bring some other package that offers what the extension needs of PHP.
func (a *Agent) beginExtension(ctx context.Context, version ident.PHPVersion) (runner apt.Runner, release func(), err error) {
	release, err = a.acquireWithin(ctx, extendingLock(version), quietWait)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, nil, rpc.Conflict(fmt.Sprintf("Another extension of PHP %s is being added or removed. Try again once that has ended", version))
	}
	if err != nil {
		return nil, nil, err
	}
	unlock := release
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	if err := a.checkInstalled(version); err != nil {
		return nil, nil, err
	}
	states, err := a.phpStates(ctx)
	if err != nil {
		return nil, nil, rpc.Failed("cannot find out what is installed of PHP "+version.String(), err)
	}
	if slices.Contains(brokenPHP(states), version) {
		return nil, nil, rpc.Conflict(fmt.Sprintf("Packages of PHP %s are missing or half installed. Choose Repair beside it on the page PHP first", version))
	}
	if unmet, err := a.packages.unmet(ctx, a.run); err != nil {
		return nil, nil, rpc.Failed("cannot find out whether packages can be changed", err)
	} else if unmet {
		return nil, nil, rpc.Conflict("An installation was cut off, and until it is finished apt changes nothing else. Choose \"Finish the installation\" on the page Server first")
	}
	if runner, err = a.runnerForPHP(ctx); err != nil {
		return nil, nil, err
	}
	return runner, release, nil
}

// installExtension installs an extension and makes sure that PHP has it. If it does not, the
// extension goes again, and no site has seen anything of it.
func (a *Agent) installExtension(ctx context.Context, ref api.PHPExtensionRef, p rpc.Progress) error {
	return a.whileItSays(followLimit, "The installation", p, func(p rpc.Progress) error {
		runner, release, err := a.beginExtension(ctx, ref.Version)
		if err != nil {
			return err
		}
		defer release()
		name := apt.PHPExtensionPackage(ref.Version, ref.Extension)
		p("Checking the package repository of PHP")
		if err := a.ensureSury(ctx, runner, p); err != nil {
			return err
		}
		states, err := a.phpStates(ctx) // after that, which can take long
		if err != nil {
			return rpc.Failed("cannot find out what is installed of PHP "+ref.Version.String(), err)
		}
		p(fmt.Sprintf("Installing the extension %s for PHP %s", ref.Extension, ref.Version))
		// Without what it recommends: with Ghostscript, ImageMagick would run a program for the
		// PDF files that visitors upload.
		if err := a.installMinimal(ctx, runner, p, name); err != nil {
			return notInstalled(fmt.Sprintf("the extension %s for PHP %s", ref.Extension, ref.Version), err)
		}
		reason := a.extensionProblem(ctx, ref)
		if ctx.Err() != nil {
			return ctx.Err() // the agent is stopped, and what PHP was asked was cut off
		}
		if reason == "" {
			return nil
		}
		text := fmt.Sprintf("the extension %s is installed for PHP %s, but cannot be used: %s. No site was restarted", ref.Extension, ref.Version, reason)
		if apt.Present(states[name]) {
			return rpc.Failed(text, nil)
		}
		if err := a.removeOnceFree(ctx, runner, p, name); err != nil {
			slog.Error("an extension of PHP that cannot be used stays", "package", name, "error", err)
			return rpc.Failed(text+", but those that start again may show errors. Remove the extension on the page PHP"+aptErrors(err), err)
		}
		return rpc.Failed(fmt.Sprintf("the extension %s cannot be used with PHP %s and was removed again: %s. No site was restarted", ref.Extension, ref.Version, reason), nil)
	})
}

// removeOnceFree removes a package, and waits for other package managers.
func (a *Agent) removeOnceFree(ctx context.Context, runner apt.Runner, p rpc.Progress, name string) error {
	for began, said := time.Now(), false; ; {
		err := a.removePackages(ctx, runner, p, name)
		if !errors.Is(err, apt.ErrLocked) || time.Since(began) >= packagesWait {
			return err
		}
		if !said {
			said = true
			p("Waiting for another package operation to finish")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(packagesPoll):
		}
	}
}

// extensionProblem says why PHP cannot be started with an extension, or returns "". PHP that cannot
// load one starts without it, so it is asked what it has. It runs as nobody, see testVersion.
func (a *Agent) extensionProblem(ctx context.Context, ref api.PHPExtensionRef) string {
	limited, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	res, err := a.run.Run(limited, sysrun.Cmd{Path: fpmProgram(ref.Version), Args: []string{"-m"}, As: &sysrun.Cred{UID: nobody, GID: nobody}})
	if err != nil {
		slog.Error("PHP does not say which extensions it has", "version", ref.Version.String(), "error", withStderr(err))
		return complaintOr(err)
	}
	if !slices.ContainsFunc(strings.Split(res.Stdout, "\n"), func(line string) bool { return strings.EqualFold(strings.TrimSpace(line), ref.Extension.String()) }) {
		slog.Error("PHP does not load an extension", "version", ref.Version.String(), "extension", ref.Extension.String(), "says", tail(res.Stderr))
		return fmt.Sprintf("PHP %s does not load it", ref.Version)
	}
	if err := a.testVersion(ctx, ref.Version.String()); err != nil {
		slog.Error("PHP does not start with an extension", "version", ref.Version.String(), "error", err)
		return complaintOr(err)
	}
	return ""
}

// restartVersion restarts the PHP of all sites with a version that runs, one after the other. done is
// what has happened before that, for the message if a site was left out.
func (a *Agent) restartVersion(ctx context.Context, version ident.PHPVersion, done string, p rpc.Progress) error {
	const again = ". Restart their PHP on the page Server"
	sites, err := a.sitesUsing(version)
	if err != nil {
		return rpc.Failed(done+", but it cannot be told which sites use it, so none was restarted", err)
	}
	var left []string
	for i, name := range sites {
		domain, err := ident.ParseDomain(name)
		if err != nil {
			return err
		}
		outcome := a.restartWithVersion(ctx, domain, version, p)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rest := sites[i+1:]
		if outcome.busy {
			rest = sites[i:]
		} else if outcome.reason != "" {
			left = append(left, "- "+name+": "+outcome.reason)
		}
		if outcome.others != "" && len(rest) > 0 {
			left = append(left, "- "+listSites(rest)+": not restarted, because "+outcome.others)
			break
		}
	}
	if len(left) == 0 {
		return nil
	}
	return rpc.Failed(done+", but not every site uses it yet"+again+":\n"+strings.Join(left, "\n"), nil)
}

// restartOutcome is what has become of the restart of a site.
type restartOutcome struct {
	reason string // why it was not possible, "" if it was or if there was nothing to restart
	others string // why the sites after it are to be left alone, or ""
	busy   bool   // others is about this one as well
}

// restartWithVersion restarts the PHP of a site if that runs. Between two sites, others can change
// the server.
func (a *Agent) restartWithVersion(ctx context.Context, domain ident.Domain, version ident.PHPVersion, p rpc.Progress) restartOutcome {
	problem := func(err error) restartOutcome {
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			return restartOutcome{reason: reported.Message}
		}
		slog.Error("the PHP of a site was not restarted", "site", domain.String(), "error", err)
		return restartOutcome{reason: "the reason is in the log of the agent"}
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		// Whoever has it for that long has it for the next site as well.
		return restartOutcome{others: "something else is changing this server", busy: true}
	}
	defer release()
	if gone, err := a.isGone(domain); err != nil {
		return problem(err)
	} else if gone {
		return restartOutcome{} // since a moment ago
	}
	spec, uid, err := a.changingSite(ctx, domain)
	if err != nil {
		return problem(err)
	}
	if !runsPHP(spec) || spec.PHP.Version != version {
		return restartOutcome{} // the same
	}
	programs := func() restartOutcome {
		if err := a.restartSitePrograms(ctx, spec.User.String()); err != nil {
			slog.Error("the programs of a site were not restarted", "site", domain.String(), "error", err)
			return restartOutcome{reason: "its programs could not be restarted. Restart them on the tab Programs"}
		}
		return restartOutcome{}
	}
	unit := fpmUnit(spec.User.String()) + ".service"
	states, err := a.mainProcesses(ctx, []string{unit})
	if err != nil {
		return problem(err)
	}
	if state := states[unit]; !state.running() || state.pid <= 0 {
		return programs() // PHP has the present extensions once it starts
	}
	defer a.begin(domain)()
	if err := a.testPool(ctx, spec, uid); err != nil {
		return problem(err)
	}
	p("Restarting the PHP of " + domain.String())
	if err := a.restartCounted(ctx, unit, restartLimit, false, func(string) {}); err != nil {
		outcome := problem(err)
		// It may be the extension. What runs is better than what does not come back.
		outcome.others = domain.String() + " did not come back"
		return outcome
	}
	return programs()
}

// isGone reports whether a site was deleted, or whether that has begun.
func (a *Agent) isGone(domain ident.Domain) (bool, error) {
	if kind, err := a.unfinished(domain.String()); err != nil || kind == markDelete {
		return true, err
	}
	there, err := a.exists(specPath(domain))
	return !there, err
}

// withoutExtensions returns the sites whose PHP runs without an extension of the panel that its
// version has, by version. That is so if the restarts after an installation were cut off. It asks
// the processes for what they have loaded: a file such as /usr/lib/php/20250925/soap.so.
func (a *Agent) withoutExtensions(ctx context.Context, installed map[string][]string) (map[string][]string, error) {
	outdated := map[string][]string{}
	for name, extensions := range installed {
		version, err := ident.ParsePHPVersion(name)
		if err != nil {
			continue
		}
		var files []string
		for _, extension := range extensions {
			if _, err := ident.ParsePHPExtension(extension); err != nil {
				continue
			}
			// Without this, somebody has turned it off for all sites.
			on, err := filepath.Glob(a.at("/etc/php/" + name + "/fpm/conf.d/*-" + extension + ".ini"))
			if err != nil {
				return nil, err
			}
			if len(on) > 0 {
				files = append(files, "/"+extension+".so")
			}
		}
		if len(files) == 0 {
			continue
		}
		pids, err := a.processesWith(ctx, version)
		if err != nil {
			return nil, err
		}
		for _, site := range slices.Sorted(maps.Keys(pids)) {
			mapped, err := os.ReadFile(a.at(fmt.Sprintf("/proc/%d/maps", pids[site])))
			if err != nil {
				continue // it has ended
			}
			if slices.ContainsFunc(files, func(file string) bool { return !strings.Contains(string(mapped), file) }) {
				outdated[name] = append(outdated[name], site)
			}
		}
	}
	return outdated, nil
}

// extensionName is what an extension of a backup can be called. It can be one that somebody has added
// besides the panel, and only stands in messages. Among them is a command for apt, for which a minus at
// the end of a name means that the package goes.
var extensionName = regexp.MustCompile(`^[a-z0-9]([a-z0-9+.-]{0,60}[a-z0-9])?$`)

// alwaysThere are extensions that come with PHPPackages, some of them only with some versions.
var alwaysThere = []string{"igbinary", "json", "opcache", "readline"}

// extraExtensions returns the extensions of a version that somebody has added.
func extraExtensions(states map[string]string, version ident.PHPVersion) []string {
	return slices.DeleteFunc(extensionsOf(states)[version.String()], func(name string) bool {
		return slices.Contains(alwaysThere, name) || slices.Contains(apt.PHPPackages(version), "php"+version.String()+"-"+name)
	})
}

// restoreExtensions brings back the extensions that a site had if the caller has the version for
// himself, see takeVersion. It names those that are missing afterwards: that keeps no site from coming
// back.
func (a *Agent) restoreExtensions(ctx context.Context, version ident.PHPVersion, had []string, p rpc.Progress) {
	missing := func() []string {
		states, err := a.phpStates(ctx)
		if err != nil {
			slog.Warn("cannot find out which extensions PHP has", "error", err)
			return nil
		}
		return slices.DeleteFunc(slices.Clone(had), func(name string) bool { return states["php"+version.String()+"-"+name] == "installed" })
	}
	left := missing()
	if len(left) == 0 {
		return
	}
	if ctx.Value(takesKey{}) == version {
		left = slices.DeleteFunc(left, func(name string) bool {
			extension, err := ident.ParsePHPExtension(name)
			if err != nil {
				return false
			}
			if err = a.installExtension(ctx, api.PHPExtensionRef{Version: version, Extension: extension}, p); err != nil {
				slog.Error("an extension of a restored site is missing", "extension", name, "error", err)
			}
			return err == nil
		})
	}
	if len(left) == 0 {
		return
	}
	var add, packages []string
	for _, name := range left {
		if _, err := ident.ParsePHPExtension(name); err == nil {
			add = append(add, name)
		} else {
			packages = append(packages, "php"+version.String()+"-"+name)
		}
	}
	what := "this extension"
	if len(left) > 1 {
		what = "these extensions"
	}
	text := fmt.Sprintf("Warning: PHP %s does not have %s, which it had when the backup was made: %s.", version, what, strings.Join(left, ", "))
	if len(add) > 0 {
		text += " If the site needs it, add " + strings.Join(add, " and ") + " on the page PHP."
	}
	if len(packages) > 0 {
		text += " What the panel cannot add can be installed on the server: sudo apt install " + strings.Join(packages, " ")
	}
	p(text)
}
