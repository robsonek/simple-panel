package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// MariaDB listens only for this server, unless a database is open to other addresses. It reads that at its start, so the first one
// takes a restart, and that can fail: if another program has the port at any address, MariaDB does not start, and no site has a
// database. So whenever it has failed with the file that has it listen for others, it is started once more without that. After the
// last one is closed, it goes on to listen until its next start, with all accounts for that locked.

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

// MariaDBConfig returns what belongs into MariaDBConf, by the record of the databases below root. If nobody can read that, what is
// there stays.
func MariaDBConfig(root string) []byte {
	a := &Agent{root: root}
	dbs, err := a.loadDatabases()
	if err != nil {
		present, unread := os.ReadFile(a.at(MariaDBConf))
		dbs.Listen = unread == nil && bytes.Equal(present, mariadbConfig(true))
	}
	return mariadbConfig(dbs.Listen)
}

func mariadbConfig(outside bool) []byte {
	listens := mariadbLocal
	if outside {
		listens = mariadbOutside
	}
	return []byte("# Managed by simple-panel; changes are overwritten.\n" + listens + mariadbLimits)
}

// toldOutside makes sure that MariaDB listens for other addresses, and returns the record as it is then. If it has to be restarted for that,
// it is only told to, and the error is occupied. The caller has changeLock.
func (a *Agent) toldOutside(ctx context.Context, dbs databases, restart bool) (databases, error) {
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return dbs, rpc.Failed("it cannot be told who listens at port 3306, so nothing was changed", err)
	}
	listeners = slices.DeleteFunc(listeners, func(l sshd.Listener) bool { return l.Port != mariadbPort })
	if outside(listeners) {
		if dbs.Listen { // or else only until its next start
			return dbs, nil
		}
		return a.noteListening(ctx, dbs)
	}
	if !restart {
		return dbs, rpc.Conflict("MariaDB has to be restarted for this, which nobody has confirmed, so nothing was changed; load the page again")
	}
	for _, l := range listeners {
		if l.Program != "mariadbd" {
			return dbs, rpc.Conflict(fmt.Sprintf("another program listens at port 3306 of this server, which MariaDB needs at all addresses: %q. Stop it or give it another port first. Nothing was changed", l.Program))
		}
	}
	if dbs, err = a.noteListening(ctx, dbs); err != nil {
		return dbs, rpc.Failed("MariaDB could not be told to listen for other addresses: "+why(err), err)
	}
	return dbs, occupied{rpc.Failed("MariaDB listens only for this server again, so the database was not opened. Try again", nil)}
}

// restartOutside restarts MariaDB, which was told to listen for others, and looks whether it does. Nobody has changeLock, because it can
// take minutes.
func (a *Agent) restartOutside(ctx context.Context, p rpc.Progress) error {
	p("Restarting MariaDB. For some seconds, no site reaches its database")
	if err := a.restartMariaDB(ctx, p); err != nil {
		return err
	}
	listeners, err := sshd.Listeners(a.at("/"))
	if err == nil && !outside(listeners) {
		err = errors.New("it listens only for this server nevertheless. Another file below /etc/mysql may have a line with bind-address")
	}
	return err
}

// outside reports whether MariaDB listens for others.
func outside(listeners []sshd.Listener) bool {
	return slices.ContainsFunc(listeners, func(l sshd.Listener) bool { return l.Port == mariadbPort && l.Program == "mariadbd" && !l.Local() })
}

// noteListening has MariaDB listen for others from its next start on.
func (a *Agent) noteListening(ctx context.Context, dbs databases) (databases, error) {
	dbs.Listen = true
	err := a.saveDatabases(dbs)
	if err == nil {
		err = a.renewMariaDB(ctx)
	}
	return dbs, err
}

// settleListening has MariaDB listen only for this server from its next start on, if no database is open any more, or if it does not listen
// for others although it runs. If it has failed while it was to do that, it is started once without it, and nobody has changeLock meanwhile.
func (a *Agent) settleListening(ctx context.Context) error {
	if dbs, err := a.loadDatabases(); err != nil || !dbs.Listen {
		return err
	}
	start, err := a.listenLocally(ctx, false)
	if err != nil || !start {
		return err
	}
	err = a.startDatabaseAgain(ctx)
	_, noted := a.listenLocally(ctx, true) // somebody can have opened a database since, so it looks at everything again
	return errors.Join(err, noted)
}

// listenLocally writes the file for that, if it is time. start says that MariaDB has to be started with it, unless that was tried. Whatever
// this goes by is read with changeLock: a database can be opened at any other moment.
func (a *Agent) listenLocally(ctx context.Context, tried bool) (start bool, err error) {
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return false, err
	}
	defer release()
	dbs, err := a.loadDatabases()
	if err != nil || !dbs.Listen || a.opening.Load() > 0 {
		return false, err
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState", []string{mariadbService})
	if err != nil {
		return false, err
	}
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return false, err
	}
	switch state := shown[mariadbService]["ActiveState"]; {
	case state == "failed":
		start = !tried
	case !strings.HasSuffix(state, "active"), dbs.open() && (state == "inactive" || outside(listeners)):
		return false, nil // systemd is still at it, somebody has stopped it for a while, or all is well
	}
	// The record says it last, so that somebody goes on with this if the agent ends before that.
	if err := a.writeFile(file{path: MariaDBConf, data: mariadbConfig(false), mode: 0o644}); err != nil || start {
		return start, err
	}
	dbs.Listen = false
	return false, a.saveDatabases(dbs)
}

// DatabasesListen reports whether MariaDB is to listen for other addresses, by the record below root.
func DatabasesListen(root string) bool { return bytes.Equal(MariaDBConfig(root), mariadbConfig(true)) }
