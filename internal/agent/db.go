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
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The databases of sites are in MariaDB, which root reaches through its socket
// without a password. Statements go to the client on its standard input.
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
	// of which the setup allows 400. MariaDB counts those over the socket and over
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
type databases struct{ Databases map[string]database }

type database struct {
	Site ident.Domain
	User ident.DBName
	// ID tells it from any other database that had its name before or has it later.
	ID string
	// Complete: MariaDB has everything. An entry is written before anything is
	// created and removed after everything of it is gone, so it is known at every
	// moment of its existence.
	Complete bool
	// Passwords is how many were asked for. It is written before MariaDB gets a new one, so
	// no request, which names it, can ever run twice.
	Passwords int
	// Remote is about who comes in from other addresses, or nil if nobody ever did.
	Remote *remoteAccess `json:",omitempty"`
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
		if db.Remote.on() && !passwordHashSQL.MatchString(db.Remote.Hash) { // anybody could come in
			return databases{Databases: map[string]database{}}, fmt.Errorf("%s is damaged: the access to the database %s has no password", databasesPath, name)
		}
	}
	return dbs, err
}

func (a *Agent) saveDatabases(dbs databases) error {
	data, err := json.MarshalIndent(dbs, "", "  ")
	if err != nil {
		return err
	}
	return a.writeFile(file{path: databasesPath, data: append(data, '\n'), mode: 0o600})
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

// shares is among how many users the databases of a site share its connections: one for each, and another one for each that
// somebody comes in to from other addresses.
func (d databases) shares(site ident.Domain) int {
	n := 0
	for _, name := range d.of(site) {
		if n++; d.Databases[name].Remote.on() {
			n++
		}
	}
	return n
}

// sqlEnd comes after all statements, and its answer after all others. Without it, part of an answer would be one, and nothing
// would mean that there is nothing.
const (
	sqlEnd       = "SELECT 'simple-panel: that is all'"
	sqlEndAnswer = "simple-panel: that is all\n"
)

// runSQL has the client run statements and returns what it printed. The caller
// limits how long that may take, and lockWait how long a statement waits for a
// lock. An error has the number of MariaDB's error but not its text, which
// repeats statements.
func (a *Agent) runSQL(ctx context.Context, lockWait time.Duration, statements ...string) (string, error) {
	sql := fmt.Sprintf("SET SESSION lock_wait_timeout = %d;\n%s;\n%s;\n", int(lockWait.Seconds()), strings.Join(statements, ";\n"), sqlEnd)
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
		return res.Stdout, err
	}
	answer, whole := strings.CutSuffix(res.Stdout, sqlEndAnswer)
	if !whole {
		return "", errors.New("the answer of MariaDB is cut off")
	}
	return answer, nil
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
		"ALTER USER "+accountsOf(db.User, identified)+" WITH MAX_USER_CONNECTIONS "+strconv.Itoa(connectionsEach(dbs.shares(db.Site))),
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
	if dbs.shares(db.Site) > fullShares {
		a.shareConnections(ctx, dbs, db.Site)
	}
	return api.DBSecret{Password: password}, nil
}

// fullShares is how many databases of a site can each have maxDBConnections.
const fullShares = maxSiteConnections / maxDBConnections

// connectionsEach returns how many connections each user can have at once if n of them share those of
// a site. MariaDB has no limit for several users together.
func connectionsEach(n int) int {
	return max(1, min(maxDBConnections, maxSiteConnections/max(1, n)))
}

// shareConnections gives every database user of a site the same part of its connections. It
// changes neither passwords nor what is connected. If it fails, the site has its databases
// nevertheless, and the next change or start of the agent tries again.
func (a *Agent) shareConnections(ctx context.Context, dbs databases, site ident.Domain) {
	names := dbs.of(site)
	if len(names) == 0 {
		return
	}
	var accounts, statements []string
	var unknown error
	each := connectionsEach(dbs.shares(site))
	for _, name := range names {
		db := dbs.Databases[name]
		accounts = append(accounts, accountsOf(db.User, ""))
		if db.Remote.on() {
			present, err := a.remoteAccounts(ctx, name)
			unknown = errors.Join(unknown, err)
			statements = append(statements, db.Remote.letting(name, nil, each, present)...)
		}
	}
	_, err := a.runSQL(ctx, dbSetLockWait, append(statements, "ALTER USER IF EXISTS "+strings.Join(accounts, ", ")+" WITH MAX_USER_CONNECTIONS "+strconv.Itoa(each))...)
	if err = errors.Join(unknown, err); err != nil {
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
	count := map[ident.Domain]int{}
	for _, db := range dbs.Databases {
		count[db.Site] = dbs.shares(db.Site)
	}
	maps.DeleteFunc(count, func(_ ident.Domain, n int) bool { return n <= fullShares })
	return slices.Collect(maps.Keys(count)), nil
}

// MariaDBConf is the configuration of MariaDB, which the setup writes, and MariaDBOptions
// what is in it.
const (
	MariaDBConf    = "/etc/mysql/mariadb.conf.d/90-simple-panel.cnf"
	MariaDBOptions = `# Managed by simple-panel; changes are overwritten.
# Sites use the socket or 127.0.0.1; people come through an SSH tunnel.
[mariadbd]
bind-address = 127.0.0.1
# Each database user of a site may have 75 at once. With the 151 of MariaDB, two
# busy sites would leave none for the others.
max_connections = 400
`
	maxConnections = 400
)

// databaseMemory asks MariaDB how much of its data fits into its memory. unknown says why that is not
// known, in sentences.
//
// How much data there is comes from the statistics that InnoDB keeps, and not from
// information_schema: that has to open every table, which takes seconds on a server with thousands of
// them, and waits for whoever has locked one.
func (a *Agent) databaseMemory(ctx context.Context) (memory *api.DatabaseMemory, unknown string) {
	numbers, unknown := a.askDatabaseMemory(ctx)
	if unknown != "" {
		return nil, unknown
	}
	if numbers[1] == 0 {
		return nil, "MariaDB does not record how much data it has, because innodb_stats_persistent is turned off."
	}
	return &api.DatabaseMemory{PoolMB: numbers.poolMB(), DataMB: int((numbers[2] + megabyte - 1) / megabyte)}, ""
}

const megabyte = 1 << 20

// databaseNumbers are the size of the buffer pool, whether MariaDB records how much data it has, and
// how much that is, all in bytes.
type databaseNumbers [3]uint64

func (n databaseNumbers) poolMB() int { return int(n[0] / megabyte) }

// askDatabaseMemory asks MariaDB for them. If it does not get them, unknown says why.
func (a *Agent) askDatabaseMemory(ctx context.Context) (numbers databaseNumbers, unknown string) {
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT @@GLOBAL.innodb_buffer_pool_size, @@GLOBAL.innodb_stats_persistent, "+
		"(SELECT COALESCE(SUM(stat_value), 0) FROM mysql.innodb_index_stats WHERE stat_name = 'size') * @@GLOBAL.innodb_page_size")
	if fields := strings.Fields(out); err == nil && len(fields) == len(numbers) {
		for i, field := range fields {
			numbers[i], err = strconv.ParseUint(field, 10, 63)
			if err != nil {
				break
			}
		}
	} else if err == nil {
		err = fmt.Errorf("MariaDB has answered with %d values", len(fields))
	}
	if err == nil {
		return numbers, ""
	}
	slog.Warn("cannot ask MariaDB for its memory", "error", err)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return numbers, "MariaDB did not answer in time."
	case strings.Contains(err.Error(), "ERROR 2002 "):
		return numbers, "MariaDB does not answer. It may not be running."
	}
	return numbers, "MariaDB does not say how much data it has. The reason is in the log of the agent."
}

// checkSite refuses to give anything to a site that is not on this server or is
// being deleted.
func (a *Agent) checkSite(ctx context.Context, domain ident.Domain) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	if acct, ok := accts.Users[ident.DeriveSiteUser(domain).String()]; !ok || acct.Domain != domain {
		return rpc.Conflict(fmt.Sprintf("the site %s does not exist on this server", domain))
	}
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return err
	}
	if kind == markDelete {
		return rpc.Conflict(fmt.Sprintf("the site %s is being deleted", domain))
	}
	return a.checkRestored(ctx, domain)
}

// createDatabase implements api.OpDBCreate.
func (a *Agent) createDatabase(ctx context.Context, req api.DBCreate, p rpc.Progress) (api.DBSecret, error) {
	p("Creating the database")
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	var none api.DBSecret
	if err := a.checkSite(ctx, req.Site); err != nil {
		return none, err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	name := req.Name.String()
	exists := func(what string, n ident.DBName) error {
		return rpc.Conflict(fmt.Sprintf("the %s %s already exists", what, n))
	}
	if err := ident.CheckNewDatabase(req.Name); err != nil { // MariaDB would refuse to give rights to it, after its user is there
		return none, rpc.Invalid(err.Error())
	}
	if err := a.checkReserved(name, req.User, nil); err != nil {
		return none, err
	}
	db, ok := dbs.Databases[name]
	switch {
	case !ok:
		if n := len(dbs.of(req.Site)); n >= api.MaxSiteDatabases {
			return none, rpc.Conflict(fmt.Sprintf("%s has %d databases, and a site can have %d at most, because they share the connections to MariaDB that the site can have. Delete one that nobody needs", req.Site, n, api.MaxSiteDatabases))
		}
		for _, other := range dbs.Databases {
			if other.User == req.User {
				return none, exists("user", req.User)
			}
		}
		there, err := a.existing(ctx, dbSetLockWait, name, &req.User)
		switch {
		case err != nil:
			return none, rpc.Failed("cannot ask MariaDB, so nothing was created", err)
		case strings.Contains(there, "database"):
			return none, exists("database", req.Name)
		case strings.Contains(there, "user"):
			return none, exists("user", req.User)
		}
		dbs.Databases[name] = database{Site: req.Site, User: req.User, ID: rand.Text()}
		if err := a.saveDatabases(dbs); err != nil {
			return none, err
		}
	case db.Site != req.Site || db.User != req.User:
		return none, exists("database", req.Name)
	case db.Complete:
		return none, rpc.Conflict(fmt.Sprintf("the database %s already exists, give it a new password if you do not have it", name))
	}
	return a.provision(ctx, dbs, name)
}

// resetDatabasePassword implements api.OpDBResetPassword.
func (a *Agent) resetDatabasePassword(ctx context.Context, req api.DBReset, p rpc.Progress) (api.DBSecret, error) {
	p("Setting a new password")
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	var none api.DBSecret
	if req.ID == "" {
		return none, withoutID(req.Name)
	}
	if err := a.checkSite(ctx, req.Site); err != nil {
		return none, err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	name := req.Name.String()
	switch db, ok := dbs.Databases[name]; {
	case !ok || db.Site != req.Site:
		return none, noDatabase(req.Site, req.Name)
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

func noDatabase(site ident.Domain, name ident.DBName) error {
	return rpc.Conflict(fmt.Sprintf("the site %s has no database %s", site, name))
}

// dropDatabase implements api.OpDBDrop.
func (a *Agent) dropDatabase(ctx context.Context, req api.DBDrop, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if req.ID == "" {
		return none, withoutID(req.Name)
	}
	// Undoing a restore needs the database and its user.
	if err := a.checkRestored(ctx, req.Site); err != nil {
		return none, err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	db, ok := dbs.Databases[req.Name.String()]
	switch {
	case !ok:
		ctx, cancel := context.WithTimeout(ctx, dbDropTimeout)
		defer cancel()
		there, err := a.existing(ctx, dbDropLockWait, req.Name.String(), nil)
		if err != nil {
			return none, rpc.Failed("cannot ask MariaDB, so nothing was deleted", err)
		}
		if there != "" {
			return none, noDatabase(req.Site, req.Name) // somebody else has made it
		}
		return none, nil // gone already
	case db.Site != req.Site:
		return none, noDatabase(req.Site, req.Name)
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
	before, remote := dbs.shares(dbs.Databases[name].Site), dbs.Databases[name].Remote != nil
	statements, last, err := a.closeRemote(ctx, dbs, name)
	if err != nil {
		return err
	}
	db := dbs.Databases[name]
	statements = append(statements, "DROP USER IF EXISTS "+accountsOf(db.User, ""))
	statements = append(append(statements, throwOut(name, db)...), "DROP DATABASE IF EXISTS "+quoteName(name))
	if _, err := a.runSQL(ctx, dbDropLockWait, append(statements, last...)...); err != nil {
		a.pokeRemote()
		if held := a.heldBack(ctx, name, err); held != err { //nolint:errorlint // heldBack returns this very one if nothing holds it back
			return rpc.Failed("the deletion did not finish: "+plain(held), err)
		}
		return err
	}
	delete(dbs.Databases, name)
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	if before > fullShares || remote { // the others get what this one had, also after an attempt that has only closed the access
		a.shareConnections(ctx, dbs, db.Site)
	}
	return nil
}

// dropSiteDatabases deletes all databases of a site that is being deleted.
func (a *Agent) dropSiteDatabases(ctx context.Context, domain ident.Domain) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	for _, name := range dbs.of(domain) {
		if err := a.removeDatabase(ctx, dbs, name); err != nil {
			return err
		}
	}
	return nil
}

// listDatabases implements api.OpDBList.
func (a *Agent) listDatabases(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.DBList, error) {
	var list api.DBList
	dbs, err := a.loadDatabases()
	if err != nil {
		return list, err
	}
	var literals []string
	for _, name := range dbs.of(ref.Domain) {
		n, err := ident.ParseDBName(name)
		if err != nil {
			return list, fmt.Errorf("%s: %w", databasesPath, err)
		}
		db := dbs.Databases[name]
		list.Databases = append(list.Databases, api.Database{Name: n, User: db.User, ID: db.ID, Passwords: db.Passwords, Unfinished: !db.Complete})
		literals = append(literals, sqlString(name))
	}
	list.Connections, list.NextConnections = connectionsEach(dbs.shares(ref.Domain)), connectionsEach(dbs.shares(ref.Domain)+1)
	if len(literals) == 0 {
		return list, nil
	}
	ctx, cancel := context.WithTimeout(ctx, dbSizeTimeout)
	defer cancel()
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT s.schema_name, COALESCE(SUM(COALESCE(t.data_length, 0) + COALESCE(t.index_length, 0)), 0) "+
		"FROM information_schema.schemata s LEFT JOIN information_schema.tables t ON t.table_schema = s.schema_name "+
		"WHERE s.schema_name IN ("+strings.Join(literals, ", ")+") GROUP BY s.schema_name")
	if err != nil {
		slog.Warn("cannot tell the sizes of databases", "site", ref.Domain.String(), "error", err)
		list.Silent = true
	}
	sizes := map[string]int64{}
	for line := range strings.Lines(out) {
		name, size, _ := strings.Cut(strings.TrimSpace(line), "\t")
		sizes[name], _ = strconv.ParseInt(size, 10, 64)
	}
	for i := range list.Databases {
		db := &list.Databases[i]
		size, there := sizes[db.Name.String()]
		if db.Size = size; err != nil || !there {
			db.Size = -1
		}
		db.Missing = err == nil && !there && !db.Unfinished
		db.Remote = a.describeRemote(ctx, db.Name.String(), dbs.Databases[db.Name.String()].Remote, err != nil)
	}
	return list, nil
}
