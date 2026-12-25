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

// sparingRunner is the only apt.Runner there is. It holds databaseLock while apt or dpkg can work on
// packages of MariaDB, whose scripts restart it: if they are among those that are touched, or half
// installed, which is finished with whatever apt is asked for. If another package manager is at work,
// apt and dpkg end at once and are tried again later: the lock is free that long, and taken anew for
// each attempt.
type sparingRunner struct{ a *Agent }

func (a *Agent) packageRunner() apt.Runner { return sparingRunner{a} }

// Run is for what only looks. It does not rely on that.
func (s sparingRunner) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if apt.Changes(c) {
		return s.Change(ctx, c, nil)
	}
	return s.a.run.Run(ctx, c)
}

func (s sparingRunner) Change(ctx context.Context, c sysrun.Cmd, touched []string) (sysrun.Result, error) {
	if !slices.ContainsFunc(touched, ofMariaDB) {
		unfinished, err := s.a.packages.unfinished(ctx, s.a.run)
		if err != nil {
			return sysrun.Result{}, fmt.Errorf("find out which packages are only half installed: %w", err)
		}
		if !slices.ContainsFunc(unfinished, ofMariaDB) {
			return s.a.run.Run(ctx, c)
		}
	}
	release, err := s.a.neededMariaDB(ctx, false)
	if err != nil {
		return sysrun.Result{}, err
	}
	defer release()
	return s.a.run.Run(ctx, c)
}

// ofMariaDB reports whether a package belongs to MariaDB: it is to be ready before MariaDB is restarted,
// and is worked on only while nothing needs MariaDB. Of all packages of Debian 13 and of mariadb.org
// (12.3), only the scripts of mariadb-server stop and start it, and those of a plugin when it goes.
// Whatever changes a file below /etc/mysql, such as mysql-common, triggers no more than a daemon-reload
// under systemd. The libraries count as well: MariaDB is restarted soon after they were replaced.
func ofMariaDB(name string) bool {
	return name == "mysql-common" || slices.ContainsFunc([]string{"mariadb-", "libmariadb", "libmysqlclient", "galera-"}, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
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

// sparesMariaDB is a look before the work begins, so that it does not end in the middle; what counts is
// packageRunner. names are the packages that are worked on. If those of MariaDB are among them and
// something needs it now, the error is mariaDBNeeded. If they are not among them, they are not among
// allowed either, which are the others of listed.
func (a *Agent) sparesMariaDB(ctx context.Context, names []string, listed []apt.Update) (allowed []apt.Update, err error) {
	if !slices.ContainsFunc(names, ofMariaDB) {
		return slices.DeleteFunc(slices.Clone(listed), func(u apt.Update) bool { return ofMariaDB(u.Name) }), nil
	}
	release, err := a.neededMariaDB(ctx, true)
	if err != nil {
		return nil, err
	}
	release()
	return listed, nil
}

// runnerForPackages is packageRunner for work on packages other than those of MariaDB, with a look at
// what is half installed.
func (a *Agent) runnerForPackages(ctx context.Context) (apt.Runner, error) {
	unfinished, err := a.packages.unfinished(ctx, a.run)
	if err != nil {
		return nil, rpc.Failed("it cannot be told which packages are only half installed", err)
	}
	_, err = a.sparesMariaDB(ctx, unfinished, nil)
	if needed, ok := errors.AsType[mariaDBNeeded](err); ok {
		return nil, rpc.Conflict("Packages of MariaDB are only half installed, and apt finishes those first. It has not begun, " + needed.because())
	}
	if err != nil {
		return nil, err
	}
	return a.packageRunner(), nil
}

// RunnerForPackages is that for the setup.
func RunnerForPackages(ctx context.Context, r sysrun.Runner) (apt.Runner, error) {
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
