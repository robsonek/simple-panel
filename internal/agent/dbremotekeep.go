package agent

import (
	"context"
	"log/slog"
	"time"
)

// What becomes of the access to databases from other addresses when a database is deleted, when a restore needs it, and when
// something was cut off.

// throwOut returns the statements that end all connections of the users of a database.
func throwOut(name string, db database) []string {
	statements := []string{"KILL CONNECTION USER " + quoteName(db.User.String())}
	if db.Remote != nil {
		statements = append(statements, "KILL CONNECTION USER "+quoteName(remoteUser(name)))
	}
	return statements
}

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
	off.From, off.Unfinished, off.Opening = nil, true, nil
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
	return []string{"ALTER USER IF EXISTS " + all + " ACCOUNT LOCK"}, []string{"DROP USER IF EXISTS " + all}, nil
}

func (a *Agent) pokeRemote() {
	select {
	case a.remotePoke <- struct{}{}:
	default: // somebody has already
	}
}

// KeepRemote finishes what was cut off, and closes what lets in more than the record says, when the agent starts, some minutes
// after something has failed, and now and then. Without a database that somebody has opened, it asks nobody.
func (a *Agent) KeepRemote(ctx context.Context) {
	done := a.repairRemote(ctx)
	for wait := renewAgain; ; {
		pause := wait
		if done {
			pause = renewSlowly
		}
		select {
		case <-ctx.Done():
			return
		case <-a.remotePoke:
			done, wait = false, renewAgain
			continue
		case <-time.After(pause):
		}
		if done = a.repairRemote(ctx); done {
			wait = renewAgain
		} else {
			wait = min(2*wait, renewSlowly)
		}
	}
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
		if err == nil {
			accounts, err = a.bringRemote(ctx, dbs, name, db.Remote.open(accounts), false)
		}
		if err == nil && len(db.Remote.out(accounts)) > 0 {
			slog.Warn("somebody has changed the accounts of a database on the server, so not everybody comes in who may", "database", name)
		}
		return err
	}
	notNow := error(nil)
	if db.Remote.on() {
		if notNow = a.checkSite(ctx, db.Site); notNow == nil && !a.remoteAllowed {
			notNow = errRemoteNotYet
		}
	}
	if notNow != nil { // but whoever has to go does
		if _, err := a.bringRemote(ctx, dbs, name, nil, true); err != nil {
			return err
		}
		return notNow
	}
	_, err = a.finishRemote(ctx, dbs, name, true)
	return err
}
