package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// databaseLock is held, shared, by everything that a restart of MariaDB would spoil: the dumps
// of a backup, and a restore or its undoing from the first table to the last. Whoever restarts
// MariaDB, or has its packages do that, holds it exclusively meanwhile. So neither can begin
// while the other one is at work, whichever process that is.
//
// It comes after siteLock and before changeLock. Whoever takes it exclusively does not wait for
// it, so he may have changeLock, and never waits for a siteLock or changeLock afterwards.
//
// Everything else that uses MariaDB does without. Creating or deleting a database can be repeated
// after a restart, and what undoes a restore that was cut off is, until it succeeds; it only holds
// the lock if that is free. unattended-upgrades, which runs without the
// panel, does not know the lock: a backup or a restore that it cuts off is repeated or undone.
const databaseLock = "/run/simple-panel-mariadb.lock"

// databaseTurn is how long somebody tries who wants it alone. Replaced by tests.
var databaseTurn = time.Second

// useMariaDB keeps everybody from restarting MariaDB until release is called.
func (a *Agent) useMariaDB(ctx context.Context, limit time.Duration) (release func(), err error) {
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	release, err = a.acquireAs(limited, databaseLock, syscall.LOCK_SH)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		err = rpc.Conflict("MariaDB is being restarted or updated right now; try again once that has ended")
	}
	return release, err
}

// holdMariaDB is for who restarts MariaDB. what says why that is not possible now, or is "".
func (a *Agent) holdMariaDB(ctx context.Context) (release func(), what string, err error) {
	release, err = a.acquireWithin(ctx, databaseLock, databaseTurn)
	if err == nil || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
		return release, "", err
	}
	if what, err = a.backupWork(ctx); err != nil {
		return nil, "", err
	}
	return nil, cmp.Or(what, "a backup, a restore or another restart is using it"), nil
}

// sparingRunner runs programs as a.run does, and holds databaseLock while one of them can work with
// dpkg, whose scripts restart MariaDB. If another package manager is at work, apt and dpkg end at once
// and are tried again later: the lock is free that long, and taken anew for each attempt.
type sparingRunner struct{ a *Agent }

func (s sparingRunner) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if !apt.Changes(c) {
		return s.a.run.Run(ctx, c)
	}
	release, err := s.a.neededMariaDB(ctx, false)
	if err != nil {
		return sysrun.Result{}, err
	}
	defer release()
	return s.a.run.Run(ctx, c)
}

// mariaDBNeeded is the error if packages of MariaDB would restart it in the middle of something. Whoever
// has begun the work says what has become of it, and because says the rest.
type mariaDBNeeded struct{ what string }

func (e mariaDBNeeded) because() string {
	return "because MariaDB is needed right now: " + e.what + ". Its packages would restart it, so try again once that has ended"
}

func (e mariaDBNeeded) Error() string { return "it was not finished, " + e.because() }

// neededMariaDB is holdMariaDB for the packages of MariaDB, with mariaDBNeeded if something needs it. With
// early, a backup that only saves files right now counts as well: it could need MariaDB again soon.
func (a *Agent) neededMariaDB(ctx context.Context, early bool) (release func(), err error) {
	release, what, err := a.holdMariaDB(ctx)
	if early && err == nil && what == "" {
		what, err = a.backupWork(ctx)
	}
	if err == nil && what == "" {
		return release, nil
	}
	if release != nil {
		release()
	}
	if err != nil {
		return nil, rpc.Failed("it cannot be told whether something needs MariaDB right now", err)
	}
	return nil, mariaDBNeeded{what}
}

// sparesMariaDB keeps the packages of MariaDB from restarting it in the middle of a backup or a
// restore. names are the packages that are worked on. If those of MariaDB are among them, and nothing
// needs it now, run is what apt has to use for them. Otherwise they are not among allowed, which are
// the others of listed.
func (a *Agent) sparesMariaDB(ctx context.Context, names []string, listed []apt.Update) (run sysrun.Runner, allowed []apt.Update, err error) {
	of := func(name string) bool { return strings.HasPrefix(name, "mariadb-") }
	if !slices.ContainsFunc(names, of) {
		return a.run, slices.DeleteFunc(slices.Clone(listed), func(u apt.Update) bool { return of(u.Name) }), nil
	}
	release, err := a.neededMariaDB(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	release()
	return sparingRunner{a}, listed, nil
}

// runnerForPackages is for work on packages other than those of MariaDB. Apt and dpkg also finish
// what is half installed then, and that can be MariaDB.
func (a *Agent) runnerForPackages(ctx context.Context) (sysrun.Runner, error) {
	unfinished, err := a.packages.unfinished(ctx, a.run)
	if err != nil {
		return nil, rpc.Failed("it cannot be told which packages are only half installed", err)
	}
	run, _, err := a.sparesMariaDB(ctx, unfinished, nil)
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok {
		return nil, rpc.Conflict("Packages of MariaDB are only half installed, and apt finishes those first. It has not begun, " + needed.because())
	}
	return run, err
}

// RunnerForPackages is that for the setup.
func RunnerForPackages(ctx context.Context, r sysrun.Runner) (sysrun.Runner, error) {
	run, err := New(r).runnerForPackages(ctx)
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return nil, errors.New(reported.Message)
	}
	return run, err
}

// WhileNobodyNeedsMariaDB is for a command that restarts MariaDB. It returns an error if a backup or a
// restore needs it.
func WhileNobodyNeedsMariaDB(ctx context.Context, r sysrun.Runner, change func() error) error {
	release, what, err := New(r).holdMariaDB(ctx)
	if err != nil {
		return fmt.Errorf("find out whether something needs MariaDB: %w", err)
	}
	if what != "" {
		return fmt.Errorf("MariaDB has to be restarted, but %s. Run this again once that has ended", what)
	}
	defer release()
	return change()
}
