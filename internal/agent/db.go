package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The databases of sites are in MariaDB, which root reaches through its socket
// without a password. Statements go to the client on its standard input.
//
// The record also has those of PostgreSQL. Whatever asks or tells MariaDB about the
// databases of a site or of all takes only its own, by ofKind: a name that it does not
// know would count as lost, or be that of a database that somebody else has made.
//
// What a site may do with a database is all on that database and nothing
// elsewhere. Which site has which database and user is recorded in
// databasesPath, and the agent changes and deletes only what is recorded there,
// whatever a request says.

const (
	mariadbClient = "/usr/bin/mariadb"
	databasesPath = configDir + "/databases.json"

	// maxDBConnections is how many connections one database user can have at
	// once: one site must not use up those of MariaDB, which all sites share and
	// of which the panel allows 400. MariaDB counts those over the socket and over
	// 127.0.0.1 together.
	maxDBConnections = 75

	// maxSiteConnections is the same for all databases of a site together, which share it
	// if they are more than two: see connectionsEach.
	maxSiteConnections = maxConnections / 2

	passwordLength = 32
	passwordChars  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

	// Creating a database and changing a password have this long for all they ask
	// of MariaDB, and each statement waits this long for a lock, instead of the
	// day that MariaDB allows by default. With dbChangeWait all of it is well
	// within api.DBSecretTimeout, so no password changes after the panel has
	// stopped waiting.
	dbSetTimeout  = 8 * time.Second
	dbSetLockWait = 4 * time.Second

	// Deleting is a job, and a large database takes its time.
	dbDropTimeout  = 10 * time.Minute
	dbDropLockWait = 30 * time.Second

	// dbSizeTimeout is how long adding up the sizes may take. The panel waits two
	// seconds for the list and needs it, with or without them.
	dbSizeTimeout = time.Second

	// dbChangeWait is how long an operation on a database waits for changeLock.
	// Somebody looks at the page meanwhile, and a password that is changed after
	// they gave up would be lost.
	dbChangeWait = 5 * time.Second
)

// databases is the record of the databases of all sites, by name.
type databases struct {
	Databases map[string]database
	part      bool // see ofKind
}

type database struct {
	Site ident.Domain
	User ident.DBName
	Kind api.DatabaseKind `json:",omitempty"`
	// ID tells it from any other database that had its name before or has it later.
	ID string
	// Complete: its server has everything. An entry is written before anything is
	// created and removed after everything of it is gone, so it is known at every
	// moment of its existence.
	Complete bool
	// Passwords is how many were asked for. It is written before the server gets a new one, so
	// no request, which names it, can ever run twice.
	Passwords int
	// Remote is about the access from other addresses, or nil if there never was one.
	Remote *remoteAccess
}

func (a *Agent) loadDatabases() (databases, error) {
	var dbs databases
	data, err := os.ReadFile(a.at(databasesPath))
	if err == nil {
		err = json.Unmarshal(data, &dbs)
		if err != nil {
			err = fmt.Errorf("%s: %w", databasesPath, err)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if dbs.Databases == nil {
		dbs.Databases = map[string]database{}
	}
	for name, db := range dbs.Databases {
		if db.ID == "" { // it would be the same as any other one that has none
			return databases{Databases: map[string]database{}}, fmt.Errorf("%s is damaged: the database %s has no ID", databasesPath, name)
		}
	}
	return dbs, err
}

func (a *Agent) saveDatabases(dbs databases) error {
	if dbs.part {
		return errors.New("the record of the databases was to be written without those of the other kind")
	}
	data, err := json.MarshalIndent(dbs, "", "  ")
	if err != nil {
		return err
	}
	return a.writeFile(file{path: databasesPath, data: append(data, '\n'), mode: 0o600})
}

// ofKind returns the databases of one kind, only to read: what changes there is not in the record, and it cannot be saved.
func (d databases) ofKind(k api.DatabaseKind) databases {
	some := databases{Databases: map[string]database{}, part: true}
	for name, db := range d.Databases {
		if db.Kind == k {
			some.Databases[name] = db
		}
	}
	return some
}

// needServer refuses if the server for a kind of databases is not there.
func (a *Agent) needServer(kind api.DatabaseKind) error {
	there, err := a.isInstalled(a.serverOf(kind))
	if err == nil && !there {
		err = &rpc.Error{Code: rpc.CodeNoServer, Message: kind.String() + " is not installed on this server"}
	}
	return err
}

// of returns the names of the databases of a site, sorted.
func (d databases) of(site ident.Domain) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(d.Databases)) {
		if d.Databases[name].Site == site {
			names = append(names, name)
		}
	}
	return names
}

// runSQL has the client run statements and returns what it printed. The caller
// limits how long that may take, and lockWait how long a statement waits for a
// lock. An error has the number of MariaDB's error but not its text, which
// repeats statements.
func (a *Agent) runSQL(ctx context.Context, lockWait time.Duration, statements ...string) (string, error) {
	sql := fmt.Sprintf("SET SESSION lock_wait_timeout = %d;\n%s;\n", int(lockWait.Seconds()), strings.Join(statements, ";\n"))
	res, err := a.run.Run(ctx, sysrun.Cmd{
		// --no-defaults has to come first. No option file must change anything.
		// A site can give a table a name with line breaks, which must reach the server as they are.
		Path:  mariadbClient,
		Args:  []string{"--no-defaults", "--batch", "--skip-column-names", "--protocol=socket", "--default-character-set=utf8mb4", "--binary-mode"},
		Stdin: strings.NewReader(sql),
	})
	if err != nil {
		if code := sqlErrorCode.FindString(res.Stderr); code != "" {
			err = fmt.Errorf("%w: %s", err, code)
		}
	}
	return res.Stdout, err
}

// heldBack explains an error of a statement that has waited for a lock on a database in vain.
// Everybody was thrown out before, so what holds it has no connection. MariaDB does not tell whose
// transaction that is, so the panel cannot end it by itself.
//
// Somebody is going to copy the command into a shell, and a site has chosen the ID of its
// transaction. So the command has nothing but digits of it.
func (a *Agent) heldBack(ctx context.Context, name string, err error) error {
	if err == nil || !strings.Contains(err.Error(), "ERROR 1205 ") {
		return err
	}
	const most = 3 // in one command
	text := fmt.Sprintf("something still holds a lock on the database %s", name)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	out, askErr := a.runSQL(ctx, dbSetLockWait, "XA RECOVER")
	ends, unread := rollbacks(out)
	count := len(ends) + unread
	switch {
	case askErr != nil:
		slog.Error("MariaDB does not tell which transactions were prepared", "error", askErr)
		text += ", maybe a transaction that was prepared and left"
	case count == 0:
		text += ", which is no transaction that was prepared. Try again"
	default:
		text += fmt.Sprintf(", most likely a transaction that was prepared and left, as somebody can do who has broken into a site. MariaDB has %d of them, and does not say to which site they belong; usual applications have none. ", count)
		if unread > 0 {
			text += fmt.Sprintf("The panel cannot read the ID of %d, so no command here ends that. ", unread)
		}
		if len(ends) == 0 {
			break
		}
		if len(ends) > most {
			text += fmt.Sprintf("To end the first %d, run this on the server, and then the same again as long as there are more", most)
		} else {
			text += "To end the transactions, run on the server"
		}
		text += ": sudo mariadb -e \"" + strings.Join(ends[:min(most, len(ends))], "; ") + "\". Then try again"
	}
	return fmt.Errorf("%s: %w", strings.TrimSuffix(text, ". "), err)
}

// maxXAFormat is the highest number that MariaDB takes for the format of the ID of a transaction, and
// 0 the lowest.
const maxXAFormat = 1<<31 - 1

// rollbacks returns a statement for each line of XA RECOVER that ends the transaction, and how many
// lines it could not read. An ID has two parts, of any bytes, which the client prints next to each
// other.
func rollbacks(recovered string) (statements []string, unread int) {
	for line := range strings.Lines(recovered) {
		if statement, ok := rollback(strings.TrimSuffix(line, "\n")); ok {
			statements = append(statements, statement)
		} else {
			unread++
		}
	}
	return statements, unread
}

func rollback(line string) (statement string, ok bool) {
	fields := strings.SplitN(line, "\t", 4)
	if len(fields) != 4 {
		return "", false
	}
	var numbers [3]int64 // the format, and the lengths of the parts
	for i := range numbers {
		n, err := strconv.ParseInt(fields[i], 10, 64)
		if err != nil || n < 0 || n > maxXAFormat {
			return "", false
		}
		numbers[i] = n
	}
	id := strings.NewReplacer(`\\`, `\`, `\n`, "\n", `\t`, "\t", `\0`, "\x00").Replace(fields[3]) // as with --batch
	if first := numbers[1]; first > 64 || int64(len(id)) != first+numbers[2] {
		return "", false
	}
	return fmt.Sprintf("XA ROLLBACK X'%x',X'%x',%d", id[:numbers[1]], id[numbers[1]:], numbers[0]), true
}

var sqlErrorCode = regexp.MustCompile(`ERROR \d+ \(\w+\)`)

// quoteName quotes an SQL identifier, which a user name can be written as.
func quoteName(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// grantPattern is a database in GRANT, where _ and % stand for other characters
// unless escaped.
func grantPattern(name string) string {
	return quoteName(strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(name))
}

// sqlString quotes a string literal.
func sqlString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
}

// accountsOf are the two accounts of a database user: for the socket, and for
// 127.0.0.1, where SSH tunnels end. suffix follows each.
func accountsOf(user ident.DBName, suffix string) string {
	name := quoteName(user.String())
	return name + "@`localhost`" + suffix + ", " + name + "@`127.0.0.1`" + suffix
}

// existing tells what of these MariaDB already has: "database" and "user".
func (a *Agent) existing(ctx context.Context, lockWait time.Duration, name string, user *ident.DBName) (string, error) {
	query := "SELECT 'database' FROM information_schema.schemata WHERE schema_name = " + sqlString(name)
	if user != nil {
		// Also a role, and a user of any host.
		query += " UNION ALL SELECT 'user' FROM mysql.global_priv WHERE User = " + sqlString(user.String())
	}
	return a.runSQL(ctx, lockWait, query)
}

func newPassword() string {
	password := make([]byte, passwordLength)
	for i := range password {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(passwordChars))))
		if err != nil {
			panic(err) // crypto/rand does not fail
		}
		password[i] = passwordChars[n.Int64()]
	}
	return string(password)
}

// nativeHash is what MariaDB stores for a password. It only gets this, so the
// password is in none of its logs. A password as long and random as these
// cannot be found from it.
func nativeHash(password string) string {
	once := sha1.Sum([]byte(password))
	return fmt.Sprintf("*%X", sha1.Sum(once[:]))
}

// provision brings MariaDB to what the record of a database says, with a new
// password, which it returns. Everything in it can be repeated.
//
// The accounts come first and need nothing of the database: its site can hold a
// lock on it for as long as it likes, which must not keep the password from
// being changed. Whoever is connected is thrown out then, and the lock with them.
// The database is only created if it is missing.
func (a *Agent) provision(ctx context.Context, dbs databases, name string) (api.DBSecret, error) {
	db := dbs.Databases[name]
	if err := a.needServer(db.Kind); err != nil {
		return api.DBSecret{}, err
	}
	if db.Kind == api.PostgreSQL {
		return a.provisionPostgres(ctx, dbs, name)
	}
	if a.letsSitesReachMariaDB() {
		// As for each one but the first. The rules are made from the records of all sites, and a damaged one of another site is no
		// reason to give nobody a password.
	} else if err := a.openWithLock(ctx); err != nil {
		return api.DBSecret{}, rpc.Failed("nothing was changed, because the rules for what sites reach in the network do not let them reach MariaDB yet", err)
	}
	there, err := a.existing(ctx, dbSetLockWait, name, nil)
	if err != nil {
		return api.DBSecret{}, rpc.Failed("cannot ask MariaDB, so nothing was changed", err)
	}
	db.Passwords++
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return api.DBSecret{}, rpc.Failed("the panel cannot write its record of the databases, so the password was not changed", err)
	}
	password := newPassword()
	identified := " IDENTIFIED BY PASSWORD " + sqlString(nativeHash(password))
	_, err = a.runSQL(ctx, dbSetLockWait,
		// With the password from the start: without one, anybody could log in.
		"CREATE USER IF NOT EXISTS "+accountsOf(db.User, identified),
		"ALTER USER "+accountsOf(db.User, identified)+" WITH MAX_USER_CONNECTIONS "+strconv.Itoa(connectionsEach(dbs.ofKind(api.MariaDB).users(db.Site))),
		"GRANT ALL PRIVILEGES ON "+grantPattern(name)+".* TO "+accountsOf(db.User, ""),
		"KILL CONNECTION USER "+quoteName(db.User.String()),
	)
	if err == nil && there == "" {
		_, err = a.runSQL(ctx, dbSetLockWait, "CREATE DATABASE IF NOT EXISTS "+quoteName(name)+" CHARACTER SET utf8mb4")
	}
	switch {
	case err != nil && db.Complete:
		return api.DBSecret{}, rpc.Failed("MariaDB did not finish, so the old password may no longer work, ask for a new one again", err)
	case err != nil:
		return api.DBSecret{}, rpc.Failed("MariaDB did not set up the database, a new password finishes that", err)
	}
	if !db.Complete {
		db.Complete = true
		dbs.Databases[name] = db
		if err := a.saveDatabases(dbs); err != nil {
			return api.DBSecret{}, rpc.Failed("the database is there, but the panel cannot write its record of the databases, a new password finishes that", err)
		}
	}
	if dbs.ofKind(api.MariaDB).users(db.Site) > fullShares {
		a.shareConnections(ctx, dbs, db.Site)
	}
	return api.DBSecret{Password: password}, nil
}

// fullShares is how many databases of a site can each have maxDBConnections.
const fullShares = maxSiteConnections / maxDBConnections

// connectionsEach returns how many connections each user can have at once if a site has n
// databases of MariaDB, which has no limit for several users together.
func connectionsEach(n int) int {
	return max(1, min(maxDBConnections, maxSiteConnections/max(1, n)))
}

// shareConnections gives every user of MariaDB of a site the same part of its connections. It
// changes neither passwords nor what is connected. If it fails, the site has its databases
// nevertheless, and the next change or start of the agent tries again.
func (a *Agent) shareConnections(ctx context.Context, dbs databases, site ident.Domain) {
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	dbs = dbs.ofKind(api.MariaDB)
	names := dbs.of(site)
	if len(names) == 0 {
		return
	}
	var accounts []string
	for _, name := range names {
		accounts = append(accounts, accountsOf(dbs.Databases[name].User, ""))
		if dbs.Databases[name].Remote != nil {
			accounts = append(accounts, remoteAccount(name))
		}
	}
	_, err := a.runSQL(ctx, dbSetLockWait, "ALTER USER IF EXISTS "+strings.Join(accounts, ", ")+" WITH MAX_USER_CONNECTIONS "+strconv.Itoa(connectionsEach(dbs.users(site))))
	if err != nil {
		slog.Error("the databases of a site can use more connections than one site should", "site", site.String(), "error", err)
	}
}

// ShareConnections does that for the sites that have had many databases since before there
// was a limit for a site. The agent calls it when it starts.
func (a *Agent) ShareConnections(ctx context.Context) {
	sites, err := a.manyDatabases()
	if err == nil && len(sites) == 0 {
		return
	}
	if err == nil {
		var release func()
		if release, err = a.acquireWithin(ctx, changeLock, changeLockWait); err == nil {
			defer release()
			ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
			defer cancel()
			var dbs databases
			if dbs, err = a.loadDatabases(); err == nil {
				for _, site := range sites {
					a.shareConnections(ctx, dbs, site)
				}
			}
		}
	}
	if err != nil && ctx.Err() == nil {
		slog.Error("cannot limit the connections of sites with many databases", "error", err)
	}
}

// manyDatabases returns the sites whose databases have to share their connections.
func (a *Agent) manyDatabases() ([]ident.Domain, error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, err
	}
	count := dbs.ofKind(api.MariaDB).usersOfSites()
	maps.DeleteFunc(count, func(_ ident.Domain, n int) bool { return n <= fullShares })
	return slices.Collect(maps.Keys(count)), nil
}

// MariaDBConf is the configuration of MariaDB, see MariaDBConfig. It is there as soon as the panel installs MariaDB.
const (
	MariaDBConf    = "/etc/mysql/mariadb.conf.d/90-simple-panel.cnf"
	maxConnections = 400
)

// mariadbLimits returns what is in it about connections and memory. A quarter of the memory of the server, which is in the file meminfo of
// the kernel, is for the data of MariaDB, in steps of 128 MB: the PHP of all sites needs the rest.
func mariadbLimits(meminfo string) (string, error) {
	total := memoryIn(meminfo)["MemTotal:"] / 1024
	if total == 0 {
		return "", fmt.Errorf("%s does not tell the size of the memory", meminfo)
	}
	return fmt.Sprintf(`# Each database user of a site may have 75 at once. With the 151 of MariaDB, two
# busy sites would leave none for the others.
max_connections = %d
# A quarter of the memory of this server. To have another size, use a file whose name comes
# later, and restart MariaDB.
innodb_buffer_pool_size = %dM
`, maxConnections, max(1, total/4/128)*128), nil
}

// checkSite refuses to give anything to a site that is not on this server or is
// being deleted.
func (a *Agent) checkSite(ctx context.Context, domain ident.Domain) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	if acct, ok := accts.Users[ident.DeriveSiteUser(domain).String()]; !ok || acct.Domain != domain {
		return rpc.Conflict(fmt.Sprintf("the site %s does not exist on this server", a.called(domain)))
	}
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return err
	}
	if kind == markDelete {
		return rpc.Conflict(fmt.Sprintf("the site %s is being deleted", a.called(domain)))
	}
	return a.checkRestored(ctx, domain)
}

// createDatabase implements api.OpDBCreate.
func (a *Agent) createDatabase(ctx context.Context, req api.DBCreate, p rpc.Progress) (api.DBSecret, error) {
	p("Creating the database")
	var none api.DBSecret
	if err := req.Check(); err != nil {
		return none, rpc.Invalid(err.Error())
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(ctx, dbs.secretTimeout(req.Kind, req.Site))
	defer cancel()
	if err := a.checkNotRestored(req.Site); err != nil {
		return none, err
	}
	if err := a.checkSite(ctx, req.Site); err != nil {
		return none, err
	}
	name := req.Name.String()
	exists := func(what string, n ident.DBName) error {
		return rpc.Conflict(fmt.Sprintf("the %s %s already exists", what, n))
	}
	if err := a.checkReserved(name, req.User, nil); err != nil {
		return none, err
	}
	db, ok := dbs.Databases[name]
	switch {
	case !ok:
		if n := len(dbs.of(req.Site)); n >= api.MaxSiteDatabases {
			return none, rpc.Conflict(fmt.Sprintf("%s has %d databases, and a site can have %d at most, because they share the connections that the site can have. Delete a database that nobody needs", a.called(req.Site), n, api.MaxSiteDatabases))
		}
		for _, other := range dbs.Databases {
			if other.User == req.User {
				return none, exists("user", req.User)
			}
		}
		if req.Kind == api.PostgreSQL { // before somebody installs it for nothing
			if err := a.canHavePostgres(dbs, req.Site); err != nil {
				return none, err
			}
		}
		if err := a.needServer(req.Kind); err != nil {
			return none, err
		}
		nameTaken, userTaken, err := a.takenName(ctx, req.Kind, req.Site, name, req.User)
		switch {
		case err != nil:
			return none, rpc.Failed("cannot ask "+req.Kind.String()+", so nothing was created", err)
		case nameTaken:
			return none, exists("database", req.Name)
		case userTaken:
			return none, exists("user", req.User)
		}
		dbs.Databases[name] = database{Site: req.Site, User: req.User, Kind: req.Kind, ID: rand.Text()}
		if err := a.saveDatabases(dbs); err != nil {
			return none, err
		}
	case db.Site != req.Site || db.User != req.User || db.Kind != req.Kind:
		return none, exists("database", req.Name)
	case db.Complete:
		return none, rpc.Conflict(fmt.Sprintf("the database %s already exists, give it a new password if you do not have it", name))
	}
	return a.provision(ctx, dbs, name)
}

// resetDatabasePassword implements api.OpDBResetPassword.
func (a *Agent) resetDatabasePassword(ctx context.Context, req api.DBReset, p rpc.Progress) (api.DBSecret, error) {
	p("Setting a new password")
	var none api.DBSecret
	if req.ID == "" {
		return none, withoutID(req.Name)
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	name := req.Name.String()
	ctx, cancel := context.WithTimeout(ctx, dbs.secretTimeout(dbs.Databases[name].Kind, req.Site))
	defer cancel()
	if err := a.checkNotRestored(req.Site); err != nil {
		return none, err
	}
	if err := a.checkSite(ctx, req.Site); err != nil {
		return none, err
	}
	switch db, ok := dbs.Databases[name]; {
	case !ok || db.Site != req.Site:
		return none, a.noDatabase(req.Site, req.Name)
	case db.ID != req.ID:
		return none, rpc.Conflict(fmt.Sprintf("the database %s was deleted and created again since this page was opened, so its password was not changed; load the page again", name))
	case db.Passwords != req.Passwords:
		return none, rpc.Conflict(fmt.Sprintf("a new password for the database %s was asked for since this page was opened, so nothing was changed now; load the page again if you need another one", name))
	}
	return a.provision(ctx, dbs, name)
}

func withoutID(name ident.DBName) error {
	return rpc.Invalid(fmt.Sprintf("the ID is missing that says which database %s is meant, so nothing was changed", name))
}

func (a *Agent) noDatabase(site ident.Domain, name ident.DBName) error {
	return rpc.Conflict(fmt.Sprintf("the site %s has no database %s", a.called(site), name))
}

// dropDatabase implements api.OpDBDrop.
func (a *Agent) dropDatabase(ctx context.Context, req api.DBDrop, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if req.ID == "" {
		return none, withoutID(req.Name)
	}
	if err := a.checkNotRestored(req.Site); err != nil {
		return none, err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	db, ok := dbs.Databases[req.Name.String()]
	switch {
	case !ok:
		return none, nil // gone already. One with this name that the record does not have is not the one that is meant
	case db.Site != req.Site:
		return none, a.noDatabase(req.Site, req.Name)
	case db.ID != req.ID:
		return none, rpc.Conflict(fmt.Sprintf("the database %s was deleted and created again since this deletion was asked for, so nothing was deleted", req.Name))
	}
	if err := a.checkReserved(req.Name.String(), db.User, nil); err != nil {
		return none, err
	}
	p("Deleting the database " + req.Name.String())
	if err := a.removeDatabase(ctx, dbs, req.Name.String()); err != nil {
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			return none, reported
		}
		return none, rpc.Failed("the deletion did not finish, delete the database again", err)
	}
	return none, nil
}

// removeDatabase deletes a recorded database and its user, and then the record.
// Nobody can log in any more and whoever is connected is thrown out before the
// database goes: an open connection would keep its rights to a later database of
// the same name, and could make DROP DATABASE wait.
func (a *Agent) removeDatabase(ctx context.Context, dbs databases, name string) error {
	ctx, cancel := context.WithTimeout(ctx, dbDropTimeout)
	defer cancel()
	db := dbs.Databases[name]
	if db.Kind == api.PostgreSQL {
		return a.dropPostgres(ctx, dbs, name)
	}
	var listens error // of its file, which does not keep the deletion
	statements := dbs.lockRemote(name)
	if len(statements) > 0 { // noted first, so that nothing opens it again if this breaks off
		statements = append(statements, "DROP USER IF EXISTS "+remoteAccount(name))
		off := *db.Remote
		off.From, db.Remote = nil, &off
		dbs.Databases[name] = db
		if err := a.saveDatabases(dbs); err != nil {
			return err
		}
		listens = a.renewMariaDB(ctx) // nobody can be left to listen for, also if MariaDB gives no answer now
		// Its addresses may have somebody connected to another database. That changes nothing in the record.
		if err := a.settleWithLock(ctx, func(string) {}); err != nil {
			slog.Warn("the port of the databases is not closed yet for the addresses of one that is deleted", "database", name, "error", err)
		}
	}
	if _, err := a.runSQL(ctx, dbDropLockWait, append(statements,
		"DROP USER IF EXISTS "+accountsOf(db.User, ""),
		"KILL CONNECTION USER "+quoteName(db.User.String()),
		"DROP DATABASE IF EXISTS "+quoteName(name),
	)...); err != nil {
		if held := a.heldBack(ctx, name, err); held != err { //nolint:errorlint // heldBack returns this very one if nothing holds it back
			return rpc.Failed("the deletion did not finish: "+plain(held), err)
		}
		return err
	}
	delete(dbs.Databases, name)
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	a.shareConnections(ctx, dbs, db.Site) // the others get what this one had, also if an earlier attempt has noted a part of it
	return listens
}

// dropSiteDatabases deletes all databases of a site that is being deleted, after removePostgres.
func (a *Agent) dropSiteDatabases(ctx context.Context, domain ident.Domain) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	for _, name := range dbs.ofKind(api.MariaDB).of(domain) {
		if err := a.removeDatabase(ctx, dbs, name); err != nil {
			return err
		}
	}
	if len(dbs.of(domain)) == 0 {
		return nil
	}
	return a.forgetPostgres(ctx, dbs, domain)
}

// listDatabases implements api.OpDBList.
func (a *Agent) listDatabases(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.DBList, error) {
	var list api.DBList
	dbs, err := a.loadDatabases()
	if err != nil {
		return list, err
	}
	for _, s := range a.databaseServers() {
		if there, err := a.isInstalled(s); err != nil {
			return list, err
		} else if !there {
			list.NotInstalled = append(list.NotInstalled, s.kind)
		}
	}
	kinds := map[api.DatabaseKind]bool{}
	for _, name := range dbs.of(ref.Domain) {
		n, err := ident.ParseDBName(name)
		if err != nil {
			return list, fmt.Errorf("%s: %w", databasesPath, err)
		}
		db := dbs.Databases[name]
		kinds[db.Kind] = true
		list.Databases = append(list.Databases, api.Database{Name: n, User: db.User, Kind: db.Kind, ID: db.ID, Passwords: db.Passwords, Size: -1, Unfinished: !db.Complete})
	}
	users := dbs.ofKind(api.MariaDB).users(ref.Domain)
	list.Connections, list.NextConnections = connectionsEach(users), connectionsEach(users+1)
	list.PostgresConnections = postgresConnections
	if _, uid, err := a.createdSite(ref.Domain); err == nil { // also before there is one, and while it does not answer
		list.PostgresPort = portOf(uid)
	}
	// Both at once: the panel does not wait long, and one that does not answer takes no time from the other. Each only
	// writes what is about its own databases.
	var both sync.WaitGroup
	if list.Postgres, err = a.exists(postgresUnitPath(ident.DeriveSiteUser(ref.Domain).String())); err != nil {
		return list, err
	}
	list.Postgres = list.Postgres || kinds[api.PostgreSQL]
	if kinds[api.MariaDB] {
		both.Go(func() { a.askAboutMariaDB(ctx, dbs.ofKind(api.MariaDB), ref.Domain, &list) })
	}
	if kinds[api.PostgreSQL] {
		both.Go(func() { a.askAboutPostgres(ctx, ref.Domain, &list) })
	}
	both.Wait()
	return list, nil
}

// askAboutMariaDB fills in what only MariaDB knows about its databases in a list.
func (a *Agent) askAboutMariaDB(ctx context.Context, dbs databases, site ident.Domain, list *api.DBList) {
	ctx, cancel := context.WithTimeout(ctx, dbSizeTimeout)
	defer cancel()
	var literals []string
	for _, name := range dbs.of(site) {
		literals = append(literals, sqlString(name))
	}
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT s.schema_name, COALESCE(SUM(COALESCE(t.data_length, 0) + COALESCE(t.index_length, 0)), 0) "+
		"FROM information_schema.schemata s LEFT JOIN information_schema.tables t ON t.table_schema = s.schema_name "+
		"WHERE s.schema_name IN ("+strings.Join(literals, ", ")+") GROUP BY s.schema_name")
	if err != nil {
		slog.Warn("cannot tell the sizes of databases", "site", site.String(), "error", err)
		list.Silent = true
	} else {
		sizes := map[string]int64{}
		for line := range strings.Lines(out) {
			name, size, _ := strings.Cut(strings.TrimSpace(line), "\t")
			sizes[name], _ = strconv.ParseInt(size, 10, 64)
		}
		fillIn(list.Databases, api.MariaDB, sizes)
	}
	a.describeRemote(ctx, dbs, site, list.Databases)
	if !list.Silent && slices.Contains(dbs.openSites(), site) {
		public, source, err := a.shownCertificate(ctx)
		if err != nil {
			slog.Warn("cannot tell which certificate MariaDB shows", "error", err)
		}
		list.Silent, list.Certificate, list.CertificateLater = err != nil, public, err == nil && source == ""
	}
}

// fillIn says how large the databases of a kind are, and that those are missing that their server has not named.
func fillIn(list []api.Database, kind api.DatabaseKind, sizes map[string]int64) {
	for i := range list {
		db := &list[i]
		if db.Kind != kind {
			continue
		}
		if size, there := sizes[db.Name.String()]; there {
			db.Size = size
		} else {
			db.Missing = !db.Unfinished
		}
	}
}
