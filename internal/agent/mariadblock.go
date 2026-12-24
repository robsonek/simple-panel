package agent

import (
	"cmp"
	"context"
	"errors"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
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
	release, err = a.acquireWithin(ctx, databaseLock, time.Second)
	if err == nil || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
		return release, "", err
	}
	if what, err = a.backupWork(ctx); err != nil {
		return nil, "", err
	}
	return nil, cmp.Or(what, "a backup, a restore or another restart is using it"), nil
}
