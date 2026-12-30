package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// A database can be open to other addresses, without SSH. It has one account more for that, for any address, which demands encryption
// and has rights for this one database. Who gets as far as MariaDB is only a matter of the firewall, so the account is locked as long
// as that is off. MariaDB listens for others only while a database is open, see dblisten.go.
//
// The account belongs to the panel: settleRemote makes it what the record says, whatever somebody has done to it. It stays, locked,
// when the access is turned off, because a view or a trigger that was made with it would fail in the application without it. It is
// deleted with the database.

func remoteAccount(database string) string { return quoteName(api.RemoteUser(database)) + "@`%`" }

// remoteAccess is the part of the record about that.
type remoteAccess struct {
	From      []netip.Prefix // nobody without any
	ReadOnly  bool
	Hash      string // of the password
	Passwords int    // how many were asked for, see database.Passwords
}

func (r *remoteAccess) on() bool { return r != nil && len(r.From) > 0 }

// open reports whether any database is open to other addresses.
func (d databases) open() bool {
	for _, db := range d.Databases {
		if db.Remote.on() {
			return true
		}
	}
	return false
}

// anyRemote reports whether any database has an account for other addresses, open or not.
func (d databases) anyRemote() bool {
	for _, db := range d.Databases {
		if db.Remote != nil {
			return true
		}
	}
	return false
}

// networks are all addresses that get as far as MariaDB: the firewall cannot tell its databases apart. There are none while MariaDB is not
// told to listen for them.
func (d databases) networks() (all []netip.Prefix) {
	if !d.Listen {
		return nil
	}
	for _, db := range d.Databases {
		if db.Remote != nil {
			all = append(all, db.Remote.From...)
		}
	}
	slices.SortFunc(all, netip.Prefix.Compare)
	return slices.Compact(all)
}

// users is among how many users the databases of a site share its connections.
func (d databases) users(site ident.Domain) (n int) {
	for _, name := range d.of(site) {
		if n++; d.Databases[name].Remote.on() {
			n++
		}
	}
	return n
}

// remoteRights are the columns of mysql.db for the rights of ALL PRIVILEGES. The first two are those of who only reads.
var remoteRights = []string{"Select", "Show_view", "Insert", "Update", "Delete", "Create", "Drop", "References", "Index", "Alter", "Create_tmp_table", "Lock_tables",
	"Create_view", "Create_routine", "Alter_routine", "Execute", "Event", "Trigger", "Delete_history"}

// remoteState returns how the account of a database is in MariaDB, for a comparison with wanted. "" is one that is not there.
func (a *Agent) remoteState(ctx context.Context, name string) (string, error) {
	of := func(property string) string { return "COALESCE(JSON_VALUE(p.Priv, '$." + property + "'), 0)" }
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT CONCAT_WS(' ', "+of("account_locked")+", "+of("ssl_type")+", "+of("max_user_connections")+", "+of("authentication_string")+
		", COALESCE(CONCAT(d."+strings.Join(remoteRights, "_priv, d.")+"_priv), '')) FROM mysql.global_priv p LEFT JOIN mysql.db d ON d.User = p.User AND d.Host = p.Host AND d.Db = "+
		sqlString(strings.Trim(grantPattern(name), "`"))+" WHERE p.User = "+sqlString(api.RemoteUser(name))+" AND p.Host = '%'")
	return strings.TrimSpace(out), err
}

// wanted is what remoteState returns if the account is as the record says.
func (r *remoteAccess) wanted(open bool, most int) string {
	locked, rights := "1", strings.Repeat("Y", len(remoteRights))
	if open {
		locked = "0"
	}
	if r.ReadOnly {
		rights = "YY" + strings.Repeat("N", len(remoteRights)-2)
	}
	return strings.Join([]string{locked, "1", strconv.Itoa(most), r.Hash, rights}, " ")
}

// bringRemote makes the account of a database what the record says, open or locked, and looks whether it is. If anything has to be
// changed, or throwOut is set, all of its connections are ended.
func (a *Agent) bringRemote(ctx context.Context, dbs databases, name string, open, throwOut bool) error {
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout) // the caller has changeLock
	defer cancel()
	db := dbs.Databases[name]
	most := connectionsEach(dbs.users(db.Site))
	wanted, account := db.Remote.wanted(open, most), remoteAccount(name)
	state, err := a.remoteState(ctx, name)
	if err != nil || state == wanted && !throwOut {
		return err
	}
	// It is locked until it has everything that it is to have.
	identified, on := " IDENTIFIED BY PASSWORD "+sqlString(db.Remote.Hash)+" REQUIRE SSL", " ON "+grantPattern(name)+".*"
	statements := []string{
		"CREATE USER IF NOT EXISTS " + account + identified + " ACCOUNT LOCK",
		"ALTER USER " + account + identified + " WITH MAX_USER_CONNECTIONS " + strconv.Itoa(most) + " ACCOUNT LOCK",
		"KILL CONNECTION USER " + quoteName(api.RemoteUser(name)), // before any right, or who only reads could change something meanwhile
		"GRANT ALL PRIVILEGES" + on + " TO " + account,
	}
	if db.Remote.ReadOnly {
		statements = append(statements, "REVOKE ALL PRIVILEGES"+on+" FROM "+account, "GRANT SELECT, SHOW VIEW"+on+" TO "+account)
	}
	if open {
		statements = append(statements, "ALTER USER "+account+" ACCOUNT UNLOCK")
	}
	if _, err := a.runSQL(ctx, dbSetLockWait, statements...); err != nil {
		return err
	}
	if state, err = a.remoteState(ctx, name); err == nil && state != wanted {
		err = fmt.Errorf("the account %s is not as MariaDB was told", api.RemoteUser(name))
	}
	return err
}

// lockRemote returns the statements that keep everybody from other addresses out of a database, or none if nobody ever came from there.
func (d databases) lockRemote(name string) []string {
	if d.Databases[name].Remote == nil {
		return nil
	}
	return []string{"ALTER USER IF EXISTS " + remoteAccount(name) + " ACCOUNT LOCK", "KILL CONNECTION USER " + quoteName(api.RemoteUser(name))}
}

// remoteObjects names what in a database was made with its account for other addresses, and needs its rights.
func (a *Agent) remoteObjects(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	var all []string
	for _, of := range []struct{ kind, column, table, schema string }{
		{"view", "TABLE_NAME", "VIEWS", "TABLE_SCHEMA"}, {"trigger", "TRIGGER_NAME", "TRIGGERS", "TRIGGER_SCHEMA"},
		{"routine", "ROUTINE_NAME", "ROUTINES", "ROUTINE_SCHEMA"}, {"event", "EVENT_NAME", "EVENTS", "EVENT_SCHEMA"},
	} {
		all = append(all, fmt.Sprintf("SELECT CONCAT('%s ', %s) AS what FROM information_schema.%s WHERE %s = %s AND DEFINER = %s", of.kind, of.column, of.table, of.schema, sqlString(name), sqlString(api.RemoteUser(name)+"@%")))
	}
	// The number is there also without any, so an answer that is missing is no "none".
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT CONCAT(COUNT(*), ' ', COALESCE(GROUP_CONCAT(what ORDER BY what SEPARATOR ', '), '')) FROM ("+strings.Join(all, " UNION ALL ")+") o")
	if err != nil {
		return "", err
	}
	number, names, _ := strings.Cut(strings.TrimSpace(out), " ")
	if n, err := strconv.Atoi(number); err != nil || (n > 0) != (names != "") {
		return "", errors.New("MariaDB has not said what was made from other addresses")
	}
	return names, nil
}

// remoteOf returns the database that a request about the access from other addresses means.
func (a *Agent) remoteOf(dbs databases, site ident.Domain, name ident.DBName, id string) (database, error) {
	switch db, ok := dbs.Databases[name.String()]; {
	case !ok || db.Site != site:
		return db, noDatabase(site, name)
	case db.ID != id:
		return db, rpc.Conflict(fmt.Sprintf("the database %s was deleted and created again since this was asked for, so nothing was changed; load the page again", name))
	default:
		return db, nil
	}
}

// resetRemotePassword implements api.OpDBRemotePassword.
func (a *Agent) resetRemotePassword(ctx context.Context, req api.DBReset, p rpc.Progress) (api.DBSecret, error) {
	p("Setting a new password")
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
	db, err := a.remoteOf(dbs, req.Site, req.Name, req.ID)
	if err != nil {
		return none, err
	}
	next := remoteAccess{}
	if db.Remote != nil {
		next = *db.Remote
	}
	switch {
	case !db.Complete:
		return none, rpc.Conflict(fmt.Sprintf("the database %s was not completely created, give it a new password first", name))
	case next.Passwords != req.Passwords:
		return none, rpc.Conflict(fmt.Sprintf("a new password for the access to the database %s was asked for since this page was opened, so nothing was changed now; load the page again if you need another one", name))
	}
	password := newPassword()
	next.Hash, next.Passwords = nativeHash(password), next.Passwords+1
	db.Remote = &next
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so the password was not changed", err)
	}
	open := a.mayBeOpen(ctx, db)
	if open {
		if open, err = a.firewallOn(ctx); err != nil {
			slog.Warn("cannot tell whether the firewall is on, so nobody gets in to a database for now", "error", err)
		}
	}
	if err := a.bringRemote(ctx, dbs, name, open, true); err != nil {
		return none, rpc.Failed("MariaDB did not finish, so the old password may no longer work, ask for a new one again", err)
	}
	return api.DBSecret{Password: password}, nil
}

// mayBeOpen reports whether whoever has the password may come in to a database, if the firewall is on. As long as a restore moves the
// tables, nobody may.
func (a *Agent) mayBeOpen(ctx context.Context, db database) bool {
	return db.Remote.on() && a.checkSite(ctx, db.Site) == nil
}

// firewallOn reports whether the firewall keeps out whom no rule lets in. With an error it is not known, which counts as no.
func (a *Agent) firewallOn(ctx context.Context) (bool, error) {
	if ok, err := a.exists(firewall.Program); err != nil || !ok {
		return false, err
	}
	return a.firewall(func(string) {}).KeepsOut(ctx)
}

// setRemote implements api.OpDBRemote.
func (a *Agent) setRemote(ctx context.Context, req api.DBRemote, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := req.Check(); err != nil {
		return none, rpc.Invalid(err.Error())
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	name := req.Name.String()
	db, err := a.remoteOf(dbs, req.Site, req.Name, req.ID)
	if err != nil {
		return none, err
	}
	if req.Off && db.Remote == nil {
		return none, nil // it never was on
	}
	if !req.Off {
		if err := a.checkRemote(ctx, db, req); err != nil {
			return none, err
		}
		if dbs, err = a.listenOutside(ctx, dbs, req.Restart, p); err != nil {
			return none, err
		}
	}
	before, next := db.Remote, *db.Remote
	next.From, next.ReadOnly = slices.Clone(req.From), req.ReadOnly || req.Off && before.ReadOnly
	db.Remote = &next
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so nothing was changed", err)
	}
	if req.Off {
		p("Closing the database " + name + " for other addresses")
	} else {
		p("Opening the database " + name + " only to the addresses that were asked for")
	}
	// The port is opened last and closed first.
	opens := !before.on()
	var port error
	if !opens {
		port = a.databasePort(ctx, dbs, p)
	}
	// Whoever has to go is thrown out, and all others with him: their programs connect again.
	narrower := slices.ContainsFunc(before.From, func(network netip.Prefix) bool { return !slices.Contains(next.From, network) })
	if err := a.bringRemote(ctx, dbs, name, !req.Off, narrower); err != nil {
		return none, rpc.Failed(fmt.Sprintf("MariaDB did not finish, so it is not certain who can reach the database %s from other addresses. The panel goes on with it by itself within a minute", name), err)
	}
	a.shareConnections(ctx, dbs, db.Site)
	if opens {
		port = a.databasePort(ctx, dbs, p)
	}
	if port != nil {
		return none, rpc.Failed("the firewall does not have all of this yet: "+complaint(port)+". The panel tries again every minute", port)
	}
	if !dbs.open() {
		return none, a.listenLocally(ctx, &dbs, false)
	}
	return none, nil
}

// databasePort has the firewall let in whoever a database is open to, at the port of MariaDB, and nobody else.
func (a *Agent) databasePort(ctx context.Context, dbs databases, p rpc.Progress) error {
	server := a.firewall(p)
	want, err := wantedFirewall(server)
	if err != nil {
		return err
	}
	networks := dbs.networks()
	if !want.Due && slices.Equal(want.Databases, networks) {
		return nil
	}
	ssh, err := a.sshPorts(ctx)
	if err != nil {
		return err
	}
	return server.OpenDatabases(ctx, want, networks, ssh)
}

// checkRemote refuses to open a database as long as that cannot work.
func (a *Agent) checkRemote(ctx context.Context, db database, req api.DBRemote) error {
	if err := a.checkSite(ctx, req.Site); err != nil {
		return err
	}
	if db.Remote == nil {
		return rpc.Conflict(fmt.Sprintf("there is no password yet for the access to the database %s from other addresses, ask for one first", req.Name))
	}
	if on, err := a.firewallOn(ctx); err != nil {
		return rpc.Failed("it cannot be told whether the firewall is on, so nothing was changed", err)
	} else if !on {
		return rpc.Conflict("the firewall is off or lets everybody in, so everybody could reach MariaDB, and nothing was changed. \"sudo simple-panel setup\" turns it on")
	}
	if !req.ReadOnly || db.Remote.ReadOnly {
		return nil
	}
	objects, err := a.remoteObjects(ctx, req.Name.String())
	if err != nil {
		return rpc.Failed("it cannot be told what in the database was made from other addresses, so nothing was changed", err)
	} else if objects != "" {
		return rpc.Conflict(fmt.Sprintf("whoever comes in cannot be made to only read, because this was made from other addresses in the database %s and needs the other rights: %s. Delete it or create it again as the user of the application first. Nothing was changed", req.Name, tail(objects)))
	}
	return nil
}

// remoteLook is how often KeepRemote looks.
const remoteLook = time.Minute

// KeepRemote looks after databases that are open to other addresses, when the agent starts and from then on. Without an account for
// that it asks nobody.
func (a *Agent) KeepRemote(ctx context.Context) {
	for {
		if err := a.settleRemote(ctx); err != nil && ctx.Err() == nil {
			slog.Error("the access to databases from other addresses may not be as it is to", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(remoteLook):
		}
	}
}

// settleRemote brings MariaDB and its accounts for other addresses to what the record says, wherever an operation was cut off and
// whatever somebody has changed.
func (a *Agent) settleRemote(ctx context.Context) error {
	if dbs, err := a.loadDatabases(); err != nil || !dbs.Listen && !dbs.anyRemote() {
		return err
	}
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return err
	}
	defer release()
	dbs, err := a.loadDatabases() // again, with the lock
	if err != nil {
		return err
	}
	say := func(text string) { slog.Info("the firewall gets what the databases need", "progress", text) }
	var failed error
	if !dbs.open() { // the port is closed first, and as long as that fails, MariaDB goes on to listen, so that this goes on as well
		failed = a.databasePort(ctx, dbs, say)
	}
	if failed == nil {
		failed = a.settleListening(ctx, &dbs)
	}
	on := false
	if dbs.open() {
		keepsOut, err := a.firewallOn(ctx) // if that is not known, nobody gets in
		on, failed = keepsOut, errors.Join(failed, err)
	}
	for _, name := range slices.Sorted(maps.Keys(dbs.Databases)) {
		if db := dbs.Databases[name]; db.Remote != nil {
			failed = errors.Join(failed, a.bringRemote(ctx, dbs, name, on && a.mayBeOpen(ctx, db), false))
		}
	}
	if dbs.open() {
		failed = errors.Join(failed, a.databasePort(ctx, dbs, say))
	}
	return failed
}

// remoteTrouble says why nobody comes in to databases that are open, or returns "".
func (a *Agent) remoteTrouble(ctx context.Context, dbs databases) string {
	if !dbs.open() {
		return ""
	}
	switch on, err := a.firewallOn(ctx); {
	case err != nil:
		slog.Warn("cannot tell whether databases can be reached from other addresses", "error", err)
		return api.RemoteUnknown
	case !on:
		return api.RemoteNoFirewall
	case !dbs.Listen:
		return api.RemoteNotListening
	}
	return ""
}

// closedDatabases returns those that are open while MariaDB does not listen for them: it has failed with that, see settleListening.
func (a *Agent) closedDatabases() (closed []api.SiteDatabase, err error) {
	dbs, err := a.loadDatabases()
	if err != nil || dbs.Listen {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(dbs.Databases)) {
		if db := dbs.Databases[name]; db.Remote.on() {
			parsed, err := ident.ParseDBName(name)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", databasesPath, err)
			}
			closed = append(closed, api.SiteDatabase{Site: db.Site, Name: parsed})
		}
	}
	return closed, nil
}

// describe says for the list how the access is.
func (r *remoteAccess) describe(trouble string) *api.RemoteAccess {
	if r == nil {
		return nil
	}
	said := &api.RemoteAccess{From: r.From, ReadOnly: r.ReadOnly, Passwords: r.Passwords}
	if r.on() {
		said.Trouble = trouble
	}
	return said
}

// outsideDatabases implements api.OpDBOutside.
func (a *Agent) outsideDatabases(ctx context.Context, _ struct{}, _ rpc.Progress) (api.DBOutside, error) {
	var all api.DBOutside
	dbs, err := a.loadDatabases()
	if err != nil {
		return all, err
	}
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT CONCAT(User, '@', Host) FROM mysql.global_priv WHERE Host NOT IN ('', 'localhost', '127.0.0.1', '::1') AND COALESCE(JSON_VALUE(Priv, '$.account_locked'), 0) = 0 ORDER BY User, Host")
	if err != nil {
		return all, rpc.Failed("MariaDB does not say who else can sign in from other addresses", err)
	}
	for line := range strings.Lines(out) {
		account := strings.TrimSuffix(line, "\n")
		if name, ours := strings.CutSuffix(account, "-remote@%"); !ours || dbs.Databases[name].Remote == nil {
			all.Others = append(all.Others, account)
		}
	}
	all.Restart = true
	if dbs.anyRemote() { // or else MariaDB never had to listen for others
		listeners, err := sshd.Listeners(a.at("/"))
		if err != nil {
			return all, rpc.Failed("it cannot be told who listens at port 3306", err)
		}
		all.Restart = !outside(listeners)
	}
	return all, nil
}
