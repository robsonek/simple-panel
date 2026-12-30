package agent

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// What becomes of the access to databases from other addresses when a database is deleted, when a restore needs it, and when
// something was cut off.

// closeRemote takes the access from outside out of the record of a database that is being deleted. first locks its accounts,
// and last deletes them once the database is gone. If the deletion breaks off, whoever keeps the database has it without that
// access, and nothing brings it back, but what belongs to these accounts goes on.
func (a *Agent) closeRemote(ctx context.Context, dbs databases, name string) (first, last []string, err error) {
	db := dbs.Databases[name]
	if db.Remote == nil {
		return nil, nil, nil
	}
	accounts, err := a.remoteAccounts(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	off := *db.Remote
	off.From, off.Unfinished, off.Opening, off.Going = nil, true, nil, nil
	db.Remote = &off
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return nil, nil, err
	}
	if len(accounts) == 0 {
		return nil, nil, nil
	}
	var hosts []string
	for _, account := range accounts {
		hosts = append(hosts, account.Host)
	}
	all := remoteAccountsOf(name, hosts, "")
	return []string{"ALTER USER IF EXISTS " + all + " ACCOUNT LOCK", "KILL CONNECTION USER " + quoteName(remoteUser(name))}, []string{"DROP USER IF EXISTS " + all}, nil
}

// holdRemote keeps everybody from other addresses out of a database whose tables a restore is about to move. The record notes
// who was in, so reopenRemote or the repair lets them in again, whatever becomes of the restore. The caller has changeLock.
func (a *Agent) holdRemote(ctx context.Context, dbs databases, name string) error {
	db := dbs.Databases[name]
	if db.Remote == nil {
		return nil
	}
	accounts, err := a.remoteAccounts(ctx, name)
	if err != nil {
		return err
	}
	held := *db.Remote
	held.Unfinished, held.Opening = true, db.Remote.opening(db.Remote, false, accounts)
	db.Remote = &held
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	var hosts []string
	for _, account := range accounts {
		hosts = append(hosts, account.Host)
	}
	_, err = a.rootSQL(ctx, held.closing(name, hosts, accounts, true)...)
	return err
}

// reopenRemote lets them in again once a restore has ended, one way or the other. If that fails, the agent does it later. The
// caller has changeLock.
func (a *Agent) reopenRemote(ctx context.Context, site ident.Domain) {
	dbs, err := a.loadDatabases()
	for _, name := range dbs.of(site) {
		if r := dbs.Databases[name].Remote; r != nil && r.Unfinished {
			_, finishErr := a.finishRemote(ctx, dbs, name, true)
			err = errors.Join(err, finishErr)
		}
	}
	if err != nil {
		slog.Error("nobody comes in to a database from other addresses until the agent has tried again", "site", site.String(), "error", err)
	}
}

// KeepRemote finishes what was cut off, and locks what lets in more than the record says: when the agent starts, some minutes
// after something has failed, also in another process such as a restore, and now and then. Without a database that somebody has
// opened, it asks nobody.
func (a *Agent) KeepRemote(ctx context.Context) {
	for looked := (time.Time{}); ; {
		if looked.IsZero() || time.Since(looked) >= renewSlowly || a.remoteUnfinished() {
			if looked = time.Now(); !a.repairRemote(ctx) {
				looked = time.Time{}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(renewAgain):
		}
	}
}

func (a *Agent) remoteUnfinished() bool {
	dbs, err := a.loadDatabases()
	for _, db := range dbs.Databases {
		if db.Remote != nil && db.Remote.Unfinished {
			return true
		}
	}
	return err != nil
}

func (a *Agent) repairRemote(ctx context.Context) (done bool) {
	dbs, err := a.loadDatabases()
	if err != nil {
		slog.Error("cannot tell who may come in to databases from other addresses", "error", err)
		return false
	}
	done = true
	for name, db := range dbs.Databases {
		if db.Remote == nil {
			continue
		}
		if err := a.repairRemoteOf(ctx, name); err != nil && ctx.Err() == nil {
			slog.Error("the access to a database from other addresses may not be as it was asked for", "database", name, "error", err)
			done = false
		}
	}
	return done
}

// repairRemoteOf lets nobody in who does not come in now, unless that was asked for and is not finished: somebody can have
// locked an account on the server.
func (a *Agent) repairRemoteOf(ctx context.Context, name string) error {
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	dbs, err := a.loadDatabases() // again, with the lock
	if err != nil {
		return err
	}
	db, ok := dbs.Databases[name]
	if !ok || db.Remote == nil {
		return nil
	}
	if !db.Remote.Unfinished {
		accounts, err := a.remoteAccounts(ctx, name)
		if err != nil {
			return err
		}
		if len(db.Remote.out(accounts)) > 0 {
			slog.Warn("somebody has changed the accounts of a database on the server, so not everybody comes in who may", "database", name)
		}
		open := db.Remote.comingIn(accounts)
		if db.Remote.right(name, open, connectionsEach(dbs.shares(db.Site)), accounts) {
			return nil
		}
		// Noted before, like everything else: this locks accounts for a moment that are to stay open.
		mended := *db.Remote
		mended.Unfinished, mended.Opening = true, open
		db.Remote = &mended
		dbs.Databases[name] = db
		if err := a.saveDatabases(dbs); err != nil {
			return err
		}
		_, err = a.finishRemote(ctx, dbs, name, false)
		return err
	}
	if db.Remote.on() && (!a.remoteAllowed || a.checkSite(ctx, db.Site) != nil) {
		// Nobody is let in while a restore moves the tables, or the site is being deleted. But whoever has to go does.
		_, err := a.bringRemote(ctx, dbs, name, nil, nil, true)
		return err
	}
	_, err = a.finishRemote(ctx, dbs, name, true)
	return err
}
