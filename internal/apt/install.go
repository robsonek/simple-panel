package apt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	aptGet    = "/usr/bin/apt-get"
	dpkg      = "/usr/bin/dpkg"
	dpkgQuery = "/usr/bin/dpkg-query"

	noninteractive = "DEBIAN_FRONTEND=noninteractive"

	waitingMessage = "Waiting for another package operation to finish"
	repairMessage  = "Finishing an interrupted package installation"
)

// Replaced by tests. Together they make ten minutes.
var (
	lockDelay   = 5 * time.Second
	lockRetries = 120
)

// packageName is Debian's format, without a trailing "-", which apt-get reads as
// "remove this package".
var packageName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]*[a-z0-9+.]$`)

// Install installs those of pkgs that are not installed yet, with the packages
// they recommend and keeping changed configuration files. An installed package
// is not upgraded by naming it here. If dpkg was interrupted earlier, Install
// first lets it finish. It waits up to ten minutes for other package operations.
// p may be nil.
//
// A failed update of the package lists is only a warning, so that one broken
// repository does not keep anybody from installing from the others. Install fails
// if the packages cannot be installed.
//
// It never removes a package, which apt would do for one that breaks another: that may
// be something of the owner. The error names them. p hears which other packages come along or are
// updated, and apt then does just what was said.
//
// Cancelling ctx stops the wait, the update of the package lists and the
// download. It does not stop dpkg: the Runner kills the whole process group of a
// cancelled program, and dpkg killed in the middle of its work leaves packages
// broken. The installation and the repair therefore run without the
// cancellation of ctx, and Install returns only once they have ended.
func Install(ctx context.Context, r Runner, p rpc.Progress, pkgs ...string) error {
	return newWaiter(p).install(ctx, r, pkgs)
}

// Remove removes those of pkgs that are installed, completely or not, keeping their
// configuration files. apt also removes what depends on them, which p hears. If apt would install
// something, nothing is removed, and the error is a MoreNeededError. It repairs like Install,
// and like Install does not stop dpkg when ctx is cancelled. p may be nil.
//
// It does not wait for other package operations: with ErrLocked, it has removed nothing.
// Whoever waits has to look again afterwards whether something needs the packages by now.
func Remove(ctx context.Context, r Runner, p rpc.Progress, pkgs ...string) error {
	w := newWaiter(p)
	w.retries = 0
	return w.remove(ctx, r, pkgs)
}

// PHPPackages are the packages of a PHP version on a server of the panel.
func PHPPackages(version ident.PHPVersion) []string {
	var names []string
	for _, name := range []string{"fpm", "cli", "mbstring", "xml", "bcmath", "curl", "intl", "zip", "gd", "redis", "mysql", "sqlite3"} {
		names = append(names, "php"+version.String()+"-"+name)
	}
	return names
}

// PHPExtensionPackage is the package with an extension of a PHP version.
func PHPExtensionPackage(version ident.PHPVersion, extension ident.PHPExtension) string {
	return "php" + version.String() + "-" + extension.String()
}

// InstallMinimal is Install without the packages that pkgs only recommend.
func InstallMinimal(ctx context.Context, r Runner, p rpc.Progress, pkgs ...string) error {
	w := newWaiter(p)
	w.minimal = true
	return w.install(ctx, r, pkgs)
}

func (w *waiter) install(ctx context.Context, r Runner, pkgs []string) error {
	if err := checkPackageNames(pkgs); err != nil {
		return err
	}
	if len(pkgs) == 0 {
		return nil
	}
	missing, err := notInstalled(ctx, r, pkgs)
	if err != nil || len(missing) == 0 {
		return err
	}

	lines := &progressLines{p: w.p}
	w.p("Updating package lists")
	res, err := w.aptGet(ctx, ctx, r, nil, "update")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrLocked) {
		return fmt.Errorf("update package lists: %w", err)
	}
	if err != nil {
		slog.Warn("apt-get update failed", "error", err)
		w.p("Warning: the package lists could not be updated, installing what the present ones offer")
	}
	// apt-get exits with 0 even if some sources failed.
	for line := range strings.Lines(res.Stderr) {
		if strings.HasPrefix(line, "W: ") || strings.HasPrefix(line, "E: ") {
			slog.Warn("apt-get update", "message", strings.TrimSuffix(line, "\n"))
		}
	}

	arguments := func(extra ...string) []string {
		args := append([]string{"install", "-y", "--no-upgrade",
			// A name is a name: no patterns, even if no package has it.
			"-o", "APT::Cmd::Pattern-Only=true",
			"-o", "Dpkg::Options::=--force-confdef",
			"-o", "Dpkg::Options::=--force-confold",
		}, extra...)
		if w.minimal {
			args = append(args, "--no-install-recommends")
		}
		return append(append(args, "--"), missing...)
	}
	list := strings.Join(missing, ", ")
	w.p("Downloading packages")
	if err := w.repairing(ctx, ctx, r, lines, arguments("--download-only")); err != nil {
		if len(lines.removals) > 0 {
			return fmt.Errorf("install %s: %w", list, lines.explain(err))
		}
		return fmt.Errorf("download %s: %w", list, err)
	}
	// Nobody has seen a list, but apt does no more than what is said here.
	for attempt := 1; ; attempt++ {
		plan, _, err := planOf(ctx, r, arguments("--no-remove"))
		if err != nil {
			return fmt.Errorf("install %s: %w", list, err)
		}
		w.p("Installing " + list)
		var added, updated []string
		for _, u := range plan {
			name, _, _ := strings.Cut(u.Name, ":")
			switch {
			case u.From == "" && !slices.Contains(missing, name):
				added = append(added, u.Name+" "+u.To)
			case u.From != "" && u.From != u.To:
				updated = append(updated, fmt.Sprintf("%s from %s to %s", u.Name, u.From, u.To))
			}
		}
		if len(added) > 0 {
			w.p("Also installing, because they need it: " + strings.Join(added, ", "))
		}
		if len(updated) > 0 {
			w.p("Also updating what is there, because they need it: " + strings.Join(updated, ", "))
		}
		err = w.guarded(allowance{Updates: plan}, arguments(), func(args []string) error { return w.repairing(ctx, context.WithoutCancel(ctx), r, lines, args) })
		if _, refused := err.(*MoreNeededError); refused && attempt < installAttempts { //nolint:errorlint // one that is wrapped is about something else, see guarded
			w.p("The lists of packages have changed, so apt plans again")
			continue
		}
		if err != nil {
			return fmt.Errorf("install %s: %w", list, err)
		}
		return nil
	}
}

// removeLine is what a simulation prints for a package that would go.
var removeLine = regexp.MustCompile(`(?m)^(?:Remv|Purg) (\S+)`)

// installAttempts is how often an installation plans again if apt then wants something else.
const installAttempts = 3

func (w *waiter) remove(ctx context.Context, r Runner, pkgs []string) error {
	if err := checkPackageNames(pkgs); err != nil {
		return err
	}
	if len(pkgs) == 0 {
		return nil
	}
	states, err := States(ctx, r, pkgs...)
	if err != nil {
		return err
	}
	// What an interrupted installation has left has files as well.
	installed := slices.DeleteFunc(slices.Clone(pkgs), func(name string) bool { return !Present(states[name]) })
	if len(installed) == 0 {
		return nil
	}
	list := strings.Join(installed, ", ")
	w.p("Removing " + list)
	args := append([]string{"remove", "-y", "-o", "APT::Cmd::Pattern-Only=true", "--"}, installed...)
	res, err := simulate(ctx, r, args...)
	if err != nil && !isUnmet(err) { // for that, repairing says what to do
		return fmt.Errorf("ask apt what it would remove: %w", withStderr(err))
	}
	// Something that stays can need one of several packages. If the one that it has goes, apt would
	// install another one.
	plan, _ := parseUpgrade(res.Stdout)
	if len(plan.Updates) > 0 {
		return fmt.Errorf("remove %s: %w", list, &MoreNeededError{plan.Updates})
	}
	others, removed := []string(nil), slices.Clone(installed)
	for _, m := range removeLine.FindAllStringSubmatch(res.Stdout, -1) {
		if name, _, _ := strings.Cut(m[1], ":"); !slices.Contains(installed, name) {
			others, removed = append(others, m[1]), append(removed, name)
		}
	}
	if len(others) > 0 {
		w.p("Also removing, because it needs them: " + strings.Join(others, ", "))
	}
	err = w.guarded(allowance{Removed: removed}, args, func(args []string) error {
		return w.repairing(ctx, context.WithoutCancel(ctx), r, &progressLines{p: w.p}, args)
	})
	if err != nil {
		return fmt.Errorf("remove %s: %w", list, err)
	}
	return nil
}

// repairing runs apt-get. If apt says that an earlier run was cut off, that is finished first,
// see Finish. That installs again what is there and updates nothing, because nobody has chosen that.
func (w *waiter) repairing(ctx, run context.Context, r Runner, out *progressLines, args []string) error {
	_, err := w.aptGet(ctx, run, r, out, args...)
	var exit *sysrun.ExitError
	if errors.As(err, &exit) && dpkgInterrupted.MatchString(exit.Stderr) {
		// This fails for packages that need another version of others, for which apt has to help.
		configured := w.configurePending(ctx, r, out)
		if _, err = w.aptGet(ctx, run, r, out, args...); err != nil && configured != nil && !isUnmet(err) {
			return fmt.Errorf("finish the interrupted installation: %w", errors.Join(configured, err))
		}
	}
	if !isUnmet(err) {
		return err
	}
	if err := w.finish(ctx, r, out, nil); err != nil {
		if _, ok := errors.AsType[*MoreNeededError](err); ok {
			return fmt.Errorf("an installation that was cut off has to be finished first, which needs updates that nobody has chosen. The page Server lists them: choose \"Finish the installation\" there, or run on the server: sudo apt --fix-broken install. %w", err)
		}
		return fmt.Errorf("finish the interrupted installation: %w", err)
	}
	_, err = w.aptGet(ctx, run, r, out, args...)
	return err
}

func checkPackageNames(pkgs []string) error {
	for _, name := range pkgs {
		if !packageName.MatchString(name) {
			return fmt.Errorf("%q is not a package name", name)
		}
	}
	return nil
}

// configurePending lets dpkg configure what an interrupted run left behind.
func (w *waiter) configurePending(ctx context.Context, r Runner, out *progressLines) error {
	w.p(repairMessage)
	_, err := w.run(ctx, context.WithoutCancel(ctx), r, sysrun.Cmd{
		Path:   dpkg,
		Args:   []string{"--force-confdef", "--force-confold", "--configure", "-a"},
		Env:    []string{noninteractive},
		Stdout: out,
	})
	return err
}

// notInstalled returns those of pkgs that dpkg does not have fully installed.
func notInstalled(ctx context.Context, r sysrun.Runner, pkgs []string) ([]string, error) {
	res, err := r.Run(ctx, sysrun.Cmd{
		Path: dpkgQuery,
		Args: append([]string{"-W", "-f=${Package} ${db:Status-Status}\n", "--"}, pkgs...),
	})
	// Status 1 means that dpkg does not know some of the names.
	var exit *sysrun.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.Code == 1) {
		return nil, fmt.Errorf("query installed packages: %w", err)
	}
	lines := strings.Split(res.Stdout, "\n")
	return slices.DeleteFunc(slices.Clone(pkgs), func(name string) bool {
		return slices.Contains(lines, name+" installed")
	}), nil
}

// waiter runs apt-get and dpkg and waits while another process holds a lock. All
// its calls share one allowance of time.
type waiter struct {
	p        rpc.Progress
	retries  int
	reported bool
	minimal  bool     // install leaves recommended packages out
	touched  []string // what the present apt-get may work on, see Runner
}

func newWaiter(p rpc.Progress) *waiter {
	if p == nil {
		p = func(string) {}
	}
	return &waiter{p: p, retries: lockRetries}
}

// aptGet runs apt-get, whose output goes to out if that is not nil. See run for
// the two contexts. An installation never removes other packages: with "-y", apt would do
// that without asking, whatever they are.
func (w *waiter) aptGet(ctx, run context.Context, r sysrun.Runner, out *progressLines, args ...string) (sysrun.Result, error) {
	if args[0] == "install" || args[0] == fixBroken[0] {
		args = noRemove(args)
	}
	cmd := sysrun.Cmd{
		Path: aptGet,
		// apt-get is to fail at once on a lock, so that the wait can be shown.
		Args: append([]string{"-o", "DPkg::Lock::Timeout=0"}, args...),
		Env:  []string{noninteractive},
	}
	if out != nil {
		cmd.Stdout = out
	}
	return w.run(ctx, run, r, cmd)
}

// run runs cmd with the context run. ctx ends the waiting and prevents further
// attempts.
func (w *waiter) run(ctx, run context.Context, r sysrun.Runner, cmd sysrun.Cmd) (sysrun.Result, error) {
	for {
		if err := ctx.Err(); err != nil {
			return sysrun.Result{}, err
		}
		res, err := w.start(run, r, cmd)
		res.Stderr = hideLogins(res.Stderr)
		var exit *sysrun.ExitError
		if !errors.As(err, &exit) {
			return res, err
		}
		exit.Stderr = hideLogins(exit.Stderr)
		if !lockBusy(res.Stderr) {
			return res, withStderr(err)
		}
		if w.retries <= 0 {
			return res, fmt.Errorf("%w: %w", ErrLocked, withStderr(err))
		}
		w.retries--
		if !w.reported {
			w.reported = true
			w.p(waitingMessage)
		}
		if err := sleep(ctx, lockDelay); err != nil {
			return res, err
		}
	}
}

// ErrLocked means that another package operation has a lock, and that the wait for it was
// given up if there was one.
var ErrLocked = errors.New("another package operation still holds the lock")

// lockError matches what apt and dpkg report when another process holds one of
// the locks of dpkg, of the package lists or of the downloaded packages.
var lockError = regexp.MustCompile(`(?m)^(E: (Could not get lock|Unable to lock|Unable to acquire the dpkg)|dpkg: error: .* (is|was) locked by )`)

// dpkgInterrupted matches apt's refusal to work until dpkg has finished.
var dpkgInterrupted = regexp.MustCompile(`(?m)^E: dpkg was interrupted`)

func lockBusy(stderr string) bool { return lockError.MatchString(stderr) }

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// hideLogins takes names and passwords out of addresses such as https://user:secret@host/, which the
// owner can have in a source or in the settings of a proxy. apt repeats the address in messages, and
// those are stored and shown.
func hideLogins(text string) string { return login.ReplaceAllString(text, "://") }

var login = regexp.MustCompile(`://[^/\s]*@`)

// withStderr adds the end of what a program complained about. It is only for
// programs that are given nothing secret.
func withStderr(err error) error {
	var exit *sysrun.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	msg := strings.TrimSpace(hideLogins(exit.Stderr))
	if len(msg) > 2000 {
		msg = "..." + msg[len(msg)-2000:]
	}
	if msg == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, msg)
}

// progressLines passes on the lines of apt-get's output that tell a user how far
// it has got. After the download apt says that it needs 0 B, which is left out.
type progressLines struct {
	p    rpc.Progress
	rest []byte // of an unfinished line

	removals []string // the packages that apt wants to remove
	listing  bool     // the present lines name them
}

// explain says which packages apt would have to remove, if that is why it has failed.
func (l *progressLines) explain(err error) error {
	if len(l.removals) == 0 {
		return err
	}
	return fmt.Errorf("apt would remove %s, which does not go together with that. Nothing was installed. If you do not need it, remove it yourself and try again: %w", strings.Join(l.removals, ", "), err)
}

var usefulLine = regexp.MustCompile(`^(Need to get [1-9]|Unpacking |Setting up |Removing )`)

func (l *progressLines) Write(data []byte) (int, error) {
	l.rest = append(l.rest, data...)
	for {
		line, rest, ok := bytes.Cut(l.rest, []byte("\n"))
		if !ok {
			return len(data), nil
		}
		if usefulLine.Match(line) {
			l.p(string(line))
		}
		// The names follow in lines that begin with spaces.
		if l.listing = l.listing && bytes.HasPrefix(line, []byte(" ")); l.listing {
			l.removals = append(l.removals, strings.Fields(string(line))...)
		}
		if bytes.HasPrefix(line, []byte("The following packages will be REMOVED")) {
			l.listing, l.removals = true, nil
		}
		l.rest = rest
	}
}
