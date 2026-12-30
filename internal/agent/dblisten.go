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

// listenOutside has MariaDB listen for other addresses, if it does not. If that fails, it runs as before. The caller has changeLock,
// and gets the record as it is then.
func (a *Agent) listenOutside(ctx context.Context, dbs databases, restart bool, p rpc.Progress) (databases, error) {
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
	if dbs, err = a.noteListening(ctx, dbs); err == nil {
		p("Restarting MariaDB. For some seconds, no site reaches its database")
		err = a.restartMariaDB(ctx, p)
	}
	if err == nil {
		if listeners, err = sshd.Listeners(a.at("/")); err == nil && !outside(listeners) {
			err = errors.New("it listens only for this server nevertheless. Another file below /etc/mysql may have a line with bind-address")
		}
	}
	if err == nil {
		return dbs, nil
	}
	p("Taking everything back")
	if undone := a.listenLocally(context.WithoutCancel(ctx), &dbs, true); undone != nil {
		return dbs, rpc.Failed("MariaDB could not be made to listen for other addresses: "+why(err)+". It does not run as before either: "+why(undone)+". Look at \"sudo systemctl status mariadb\" on the server", errors.Join(err, undone))
	}
	return dbs, rpc.Failed("MariaDB could not be made to listen for other addresses: "+why(err)+". It runs as before, and the database was not opened", err)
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

// listenLocally has MariaDB listen only for this server from its next start on. start is for one that may not run: if it has failed, it
// is started once. The record says it last, so that somebody goes on with this if the agent ends before that.
func (a *Agent) listenLocally(ctx context.Context, dbs *databases, start bool) error {
	if err := a.writeFile(file{path: MariaDBConf, data: mariadbConfig(false), mode: 0o644}); err != nil {
		return err
	}
	var failed error
	if start {
		if state, err := a.mariadbState(ctx); err != nil {
			return err
		} else if state != "active" {
			failed = a.startDatabaseAgain(ctx)
		}
	}
	if !dbs.Listen {
		return failed
	}
	dbs.Listen = false
	return errors.Join(failed, a.saveDatabases(*dbs))
}

func (a *Agent) mariadbState(ctx context.Context) (string, error) {
	shown, err := a.showUnits(ctx, "Id,ActiveState", []string{mariadbService})
	return shown[mariadbService]["ActiveState"], err
}

// settleListening goes back to local once no database is open any more, and if MariaDB has failed while it was to listen for others.
func (a *Agent) settleListening(ctx context.Context, dbs *databases) error {
	if !dbs.Listen {
		return nil
	}
	switch state, err := a.mariadbState(ctx); {
	case err != nil:
		return err
	case state == "failed":
		return a.listenLocally(ctx, dbs, true)
	case dbs.open(), !strings.HasSuffix(state, "active"): // or systemd is still at it
		return nil
	}
	return a.listenLocally(ctx, dbs, false)
}

// DatabasesListen reports whether MariaDB is to listen for other addresses, by the record below root.
func DatabasesListen(root string) bool { return bytes.Equal(MariaDBConfig(root), mariadbConfig(true)) }
