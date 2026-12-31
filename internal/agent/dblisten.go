package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// MariaDB listens only for this server, unless a database is open to other addresses: its file follows the record of the databases, as every
// other file of the panel. It reads that at its start, so the first open database takes a restart, which only the operation that opens it
// does. If MariaDB does not come up with that, the same operation takes it back and starts MariaDB once. After the last one is closed, it
// goes on to listen until its next start, with all accounts for that locked.

const mariadbPort = 3306

// mariadbOutside is the present setting for a database that is open to other addresses, in place of mariadbLocal.
const (
	mariadbLocal = `# Sites use the socket or 127.0.0.1; people come through an SSH tunnel.
[mariadbd]
bind-address = 127.0.0.1
`
	mariadbOutside = `# A database is open to other addresses. The firewall lets in only those.
[mariadbd]
bind-address = *
`
)

// MariaDBConfig returns what belongs into MariaDBConf.
func MariaDBConfig(root string) ([]byte, error) {
	return mariadbConfig(root, hasMariaDBCertificate(root))
}

// mariadbConfig names the certificate for other addresses if MariaDB has one.
func mariadbConfig(root string, certified bool) ([]byte, error) {
	limits, err := mariadbLimits(filepath.Join(root, "/proc/meminfo"))
	if err != nil {
		return nil, err
	}
	listens := mariadbLocal
	if DatabasesListen(root) {
		listens = mariadbOutside
		if certified {
			listens += mariadbCertified
		}
	}
	return []byte("# Managed by simple-panel; changes are overwritten.\n" + listens + limits), nil
}

// DatabasesListen reports whether MariaDB is to listen for other addresses, by the record of the databases below root. If nobody can read
// that, it is not to: then nobody can change an access either.
func DatabasesListen(root string) bool {
	dbs, err := (&Agent{root: root}).loadDatabases()
	return err == nil && dbs.open()
}

// listensOutside reports whether MariaDB listens for other addresses, and refuses if it cannot be restarted for that. confirmed says that
// somebody knows of the restart.
func (a *Agent) listensOutside(confirmed bool) (bool, error) {
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return false, rpc.Failed("it cannot be told who listens at port 3306, so nothing was changed", err)
	}
	if outside(listeners) {
		return true, nil
	}
	if !confirmed {
		return false, rpc.Conflict("MariaDB has to be restarted for this, which nobody has confirmed, so nothing was changed; load the page again")
	}
	for _, l := range listeners {
		if l.Port == mariadbPort && l.Program != "mariadbd" {
			return false, rpc.Conflict(fmt.Sprintf("another program listens at port 3306 of this server, which MariaDB needs at all addresses: %q. Stop it or give it another port first. Nothing was changed", l.Program))
		}
	}
	return false, nil
}

// outside reports whether MariaDB listens for others.
func outside(listeners []sshd.Listener) bool {
	return slices.ContainsFunc(listeners, func(l sshd.Listener) bool { return l.Port == mariadbPort && l.Program == "mariadbd" && !l.Local() })
}

// restartOutside restarts MariaDB, whose file says that it listens for others, and looks whether it does. The caller has databaseLock.
func (a *Agent) restartOutside(ctx context.Context, p rpc.Progress) error {
	p("Restarting MariaDB. For some seconds, no site reaches its database")
	if err := a.restartTested(ctx, p); err != nil {
		return err
	}
	listeners, err := sshd.Listeners(a.at("/"))
	if err == nil && !outside(listeners) {
		err = errors.New("it listens only for this server nevertheless. Another file below /etc/mysql may have a line with bind-address")
	}
	return err
}

// closeAgain closes all databases after such a restart that did not work, because nobody gets in to any of them, and starts MariaDB as before
// if it does not run. The caller has databaseLock.
func (a *Agent) closeAgain(ctx context.Context) error {
	if err := a.noteRemote(ctx, func(dbs databases) {
		for name, db := range dbs.Databases {
			if db.Remote.on() {
				dbs.Databases[name] = db.openTo(nil, db.Remote.ReadOnly)
			}
		}
	}); err != nil {
		return err
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState", []string{mariadbService})
	if err == nil && shown[mariadbService]["ActiveState"] != "active" {
		err = a.startDatabaseAgain(ctx)
	}
	return errors.Join(err, a.settleRemote(ctx, func(string) {}))
}

// noteRemote changes the record, and with it the file of MariaDB and whatever the record closes. If MariaDB gives no answer, the caller or
// the look goes on with that.
func (a *Agent) noteRemote(ctx context.Context, change func(databases)) error {
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return err
	}
	defer release()
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	change(dbs)
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	file := a.renewMariaDB(ctx)
	if err := a.settleWithLock(ctx, func(string) {}); err != nil {
		slog.Warn("the access to databases from other addresses is not as the record says yet", "error", err)
	}
	return file
}

// startDatabaseAgain restarts MariaDB and makes sure that it stays up. systemd counts how often a
// service is started, and would leave it stopped after five times within ten seconds.
func (a *Agent) startDatabaseAgain(ctx context.Context) error {
	if err := a.systemctl(ctx, "reset-failed", mariadbService); err != nil {
		return err
	}
	return a.restartUnit(ctx, mariadbService, databaseRestart, func(string) {})
}
