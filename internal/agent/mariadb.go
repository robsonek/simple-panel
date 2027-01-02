package agent

import (
	"context"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// mariadbServer describes MariaDB. Its configuration is there before its packages, so it never listens elsewhere. The second
// package has the names mysql, mysqldump and so on, which scripts of sites and many applications use.
func (a *Agent) mariadbServer() databaseServer {
	return databaseServer{
		kind: api.MariaDB, service: api.ServiceMariaDB, unit: mariadbService, port: mariadbPort, installed: MariaDBConf,
		repo: apt.MariaDB, packages: []string{"mariadb-server", "mariadb-client-compat"}, line: apt.MariaDBLine,
		strangers: []string{"mariadb-server", "mysql-server*"}, traces: []string{mariadbDir + "/mysql"}, program: "mariadbd",
		first: a.mariadbSettings, lost: a.lostMariaDB, bring: a.bringMariaDB,
		marker: mariadbMarker, files: a.mariadbFiles, renew: a.renewMariaDB, test: a.testMariaDB, ask: a.askMariaDB,
	}
}

// mariadbSettings are the files that MariaDB and systemd read only at its start.
func (a *Agent) mariadbSettings() ([]file, error) {
	config, err := MariaDBConfig(a.root)
	return []file{{path: MariaDBConf, data: config, mode: 0o644}, {path: mariadbDropIn, data: render("mariadb.service", nil), mode: 0o644}}, err
}

// lostMariaDB implements databaseServer.lost. The package would make an empty MariaDB in the place of the other one.
func (a *Agent) lostMariaDB() error {
	if there, err := a.exists(mariadbDir + "/mysql"); err != nil || there {
		return err
	}
	return rpc.Conflict("The databases are missing in " + mariadbDir + ", so nothing was changed. If they are on another disk, mount it and try again. If they are gone for good, this makes an empty MariaDB: sudo apt-get install --reinstall mariadb-server. Then try again, and restore the databases of the sites from their backups")
}

// bringMariaDB implements databaseServer.bring.
func (a *Agent) bringMariaDB(ctx context.Context, anew bool, p rpc.Progress) error {
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return err
	}
	err = a.renewMariaDB(ctx)
	release()
	if err != nil {
		return err
	}
	return a.startServer(ctx, a.mariadbServer(), anew, p, MariaDBConf, mariadbDropIn)
}

func (a *Agent) askMariaDB(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	_, err := a.runSQL(ctx, dbSetLockWait, "SELECT 1")
	return err
}

// ofMariaDB reports whether a package belongs to MariaDB: it is to be ready before MariaDB is restarted,
// and is worked on only while nothing needs MariaDB. Of all packages of Debian 13 and of mariadb.org
// (12.3), only the scripts of mariadb-server stop and start it, and those of a plugin when it goes.
// Whatever changes a file below /etc/mysql, such as mysql-common, triggers no more than a daemon-reload
// under systemd. The libraries count as well: MariaDB is restarted soon after they were replaced.
func ofMariaDB(name string) bool {
	return name == "mysql-common" || slices.ContainsFunc([]string{"mariadb-", "libmariadb", "libmysqlclient", "galera-"}, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}
