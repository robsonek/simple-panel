package apt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	aptGet    = "/usr/bin/apt-get"
	dpkgQuery = "/usr/bin/dpkg-query"

	waitingMessage = "Waiting for another package operation to finish"
)

// Replaced by tests. Together they make ten minutes.
var (
	lockDelay   = 5 * time.Second
	lockRetries = 120
)

// packageName is Debian's format, without a trailing "-", which apt-get reads as
// "remove this package".
var packageName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]*[a-z0-9+.]$`)

// Install installs the packages that are not installed yet, with the packages
// they recommend and keeping changed configuration files. It waits up to ten
// minutes for other package operations. p may be nil.
//
// Cancelling ctx stops the wait, the update of the package lists and the
// download. It does not stop the installation itself: the Runner kills the
// whole process group of a cancelled program, and dpkg killed in the middle of
// its work leaves packages broken. That last step therefore runs without the
// cancellation of ctx and Install returns only once it has ended.
func Install(ctx context.Context, r sysrun.Runner, p rpc.Progress, pkgs ...string) error {
	for _, name := range pkgs {
		if !packageName.MatchString(name) {
			return fmt.Errorf("%q is not a package name", name)
		}
	}
	if p == nil {
		p = func(string) {}
	}
	if len(pkgs) == 0 {
		return nil
	}
	done, err := installed(ctx, r, pkgs)
	if err != nil || done {
		return err
	}

	w := newWaiter(p)
	lines := &progressLines{p: p}
	p("Updating package lists")
	if err := w.aptGet(ctx, r, nil, "update"); err != nil {
		return fmt.Errorf("update package lists: %w", err)
	}
	args := func(extra ...string) []string {
		a := append([]string{"install", "-y",
			// A name is a name: no patterns, even if no package has it.
			"-o", "APT::Cmd::Pattern-Only=true",
			"-o", "Dpkg::Options::=--force-confdef",
			"-o", "Dpkg::Options::=--force-confold",
		}, extra...)
		return append(append(a, "--"), pkgs...)
	}
	list := strings.Join(pkgs, ", ")
	p("Downloading packages")
	if err := w.aptGet(ctx, r, lines, args("--download-only")...); err != nil {
		return fmt.Errorf("download %s: %w", list, err)
	}
	p("Installing " + list)
	w.run = context.WithoutCancel(ctx)
	if err := w.aptGet(ctx, r, lines, args()...); err != nil {
		return fmt.Errorf("install %s: %w", list, err)
	}
	return nil
}

// installed reports whether dpkg has all of pkgs fully installed.
func installed(ctx context.Context, r sysrun.Runner, pkgs []string) (bool, error) {
	res, err := r.Run(ctx, sysrun.Cmd{
		Path: dpkgQuery,
		Args: append([]string{"-W", "-f=${Package} ${db:Status-Status}\n", "--"}, pkgs...),
	})
	// Status 1 means that dpkg does not know some of the names.
	var exit *sysrun.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.Code == 1) {
		return false, fmt.Errorf("query installed packages: %w", err)
	}
	lines := strings.Split(res.Stdout, "\n")
	return !slices.ContainsFunc(pkgs, func(name string) bool {
		return !slices.Contains(lines, name+" installed")
	}), nil
}

// waiter runs apt-get and waits while another process holds a lock. All its
// calls share one allowance of time.
type waiter struct {
	p        rpc.Progress
	retries  int
	reported bool
	// run is the context apt-get runs with, if not the one of the call.
	run context.Context
}

func newWaiter(p rpc.Progress) *waiter {
	if p == nil {
		p = func(string) {}
	}
	return &waiter{p: p, retries: lockRetries}
}

// aptGet runs apt-get, whose output goes to out if that is not nil. ctx ends the
// waiting and prevents further attempts.
func (w *waiter) aptGet(ctx context.Context, r sysrun.Runner, out *progressLines, args ...string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		run := w.run
		if run == nil {
			run = ctx
		}
		cmd := sysrun.Cmd{
			Path: aptGet,
			// apt-get is to fail at once on a lock, so that the wait can be shown.
			Args: append([]string{"-o", "DPkg::Lock::Timeout=0"}, args...),
			Env:  []string{"DEBIAN_FRONTEND=noninteractive"},
		}
		if out != nil {
			cmd.Stdout = out
		}
		res, err := r.Run(run, cmd)
		var exit *sysrun.ExitError
		if !errors.As(err, &exit) {
			return err
		}
		if !lockBusy(res.Stderr) {
			return withStderr(err)
		}
		if w.retries <= 0 {
			return fmt.Errorf("another package operation still holds the lock: %w", withStderr(err))
		}
		w.retries--
		if !w.reported {
			w.reported = true
			w.p(waitingMessage)
		}
		if err := sleep(ctx, lockDelay); err != nil {
			return err
		}
	}
}

// lockError matches what apt reports when another process holds one of the
// locks of dpkg, of the package lists or of the downloaded packages.
var lockError = regexp.MustCompile(`(?m)^E: (Could not get lock|Unable to lock|Unable to acquire the dpkg)`)

func lockBusy(stderr string) bool { return lockError.MatchString(stderr) }

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// withStderr adds the end of what a program complained about. It is only for
// programs that are given nothing secret.
func withStderr(err error) error {
	var exit *sysrun.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	msg := strings.TrimSpace(exit.Stderr)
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
}

var usefulLine = regexp.MustCompile(`^(Need to get [1-9]|Unpacking |Setting up )`)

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
		l.rest = rest
	}
}
