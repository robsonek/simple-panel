package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A database can be open to other addresses, without SSH. It has one account more for that, for any address, which demands encryption
// and has rights for this one database. Who gets as far as MariaDB is only a matter of the firewall, so the account is locked as long
// as that is off. MariaDB listens for others only while a database is open, see dblisten.go.
//
// How accounts are locked is about MariaDB alone: pgremote.go has what is different with PostgreSQL. What a method of the record says
// about MariaDB is asked of ofKind(api.MariaDB).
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

// networks are all addresses that get as far as MariaDB, in their shortest form: the firewall cannot tell its databases apart.
func (d databases) networks() (all []netip.Prefix) {
	for _, db := range d.Databases {
		if db.Remote != nil {
			all = append(all, db.Remote.From...)
		}
	}
	return ident.Shortest(all)
}

// openSites are the sites with a database that is open to other addresses.
func (d databases) openSites() (sites []ident.Domain) {
	for _, db := range d.Databases {
		if db.Remote.on() {
			sites = append(sites, db.Site)
		}
	}
	slices.SortFunc(sites, func(a, b ident.Domain) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(sites)
}

// users is among how many users the databases of a site share its connections.
func (d databases) users(site ident.Domain) int { return d.usersOfSites()[site] }

func (d databases) usersOfSites() map[ident.Domain]int {
	count := map[ident.Domain]int{}
	for _, db := range d.Databases {
		if count[db.Site]++; db.Remote.on() {
			count[db.Site]++
		}
	}
	return count
}

// remoteState returns how the account of a database is in MariaDB, for a comparison with wanted: whether it is locked, and whatever
// SHOW GRANTS says, so that no right is overlooked that somebody has given it anywhere. "" is one that is not there.
func (a *Agent) remoteState(ctx context.Context, name string) (string, error) {
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT COALESCE(JSON_VALUE(Priv, '$.account_locked'), 0) FROM mysql.global_priv WHERE User = "+sqlString(api.RemoteUser(name))+" AND Host = '%'",
		"SHOW GRANTS FOR "+remoteAccount(name))
	if err != nil && strings.Contains(err.Error(), "ERROR 1141 ") { // there is none
		return "", nil
	}
	return strings.ReplaceAll(strings.TrimSpace(out), `\\`, `\`), err // the client writes each backslash twice
}

// wanted is what remoteState returns if the account is as the record says.
func (r *remoteAccess) wanted(name string, open bool, most int) string {
	locked := "1"
	if open {
		locked = "0"
	}
	return fmt.Sprintf("%s\nGRANT USAGE ON *.* TO %s IDENTIFIED BY PASSWORD '%s' REQUIRE SSL WITH MAX_USER_CONNECTIONS %d\n%s", locked, remoteAccount(name), r.Hash, most, r.rights(name))
}

func (r *remoteAccess) rights(name string) string {
	rights := "ALL PRIVILEGES"
	if r.ReadOnly {
		rights = "SELECT, SHOW VIEW"
	}
	return "GRANT " + rights + " ON " + grantPattern(name) + ".* TO " + remoteAccount(name)
}

// bringRemote makes the account of a database what the record says, open or locked, and looks whether it is. If anything has to be
// changed, all of its connections are ended. Those of a locked one are ended each time, because an earlier run can have ended right after
// it had locked the account. Only settleWithLock may ask for an open one.
func (a *Agent) bringRemote(ctx context.Context, dbs databases, name string, open bool) error {
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout) // the caller has changeLock
	defer cancel()
	db := dbs.Databases[name]
	most, account := connectionsEach(dbs.ofKind(api.MariaDB).users(db.Site)), remoteAccount(name)
	throwOut := "KILL CONNECTION USER " + quoteName(api.RemoteUser(name))
	state, err := a.remoteState(ctx, name)
	if err == nil && state == db.Remote.wanted(name, open, most) {
		if !open {
			_, err = a.runSQL(ctx, dbSetLockWait, throwOut)
		}
		return err
	}
	// If that is not known, it is locked nevertheless. It stays so until it has exactly what it is to have.
	identified, wanted := " IDENTIFIED BY PASSWORD "+sqlString(db.Remote.Hash)+" REQUIRE SSL", db.Remote.wanted(name, false, most)
	statements := []string{
		"CREATE USER IF NOT EXISTS " + account + identified + " ACCOUNT LOCK",
		"ALTER USER " + account + identified + " WITH MAX_USER_CONNECTIONS " + strconv.Itoa(most) + " ACCOUNT LOCK",
		throwOut, // before any right, or who only reads could change something meanwhile
	}
	if rights := db.Remote.rights(name); !strings.HasSuffix(state, "\n"+rights) || strings.Count(state, "\n") != 2 {
		statements = append(statements, "REVOKE ALL PRIVILEGES, GRANT OPTION FROM "+account, rights)
	}
	if _, err := a.runSQL(ctx, dbSetLockWait, statements...); err != nil {
		return err
	}
	if err := a.isRemote(ctx, name, wanted); err != nil || !open {
		return err
	}
	if _, err := a.runSQL(ctx, dbSetLockWait, "ALTER USER "+account+" ACCOUNT UNLOCK"); err != nil {
		return err
	}
	return a.isRemote(ctx, name, db.Remote.wanted(name, true, most))
}

// isRemote makes sure that MariaDB has done what it was told.
func (a *Agent) isRemote(ctx context.Context, name, wanted string) error {
	state, err := a.remoteState(ctx, name)
	if err == nil && state != wanted {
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
		return db, a.noDatabase(site, name)
	case db.ID != id:
		return db, rpc.Conflict(fmt.Sprintf("the database %s was deleted and created again since this was asked for, so nothing was changed; load the page again", name))
	default:
		return db, nil
	}
}

// resetRemotePassword implements api.OpDBRemotePassword. It locks the account, and whether it opens again is a matter of the regular look.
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
	var of postgresOf
	if db.Kind == api.PostgreSQL {
		spec, uid, err := a.createdSite(db.Site)
		if err != nil {
			return none, err
		}
		of = postgresOf{spec.User.String(), uid}
	}
	next := remoteAccess{}
	if db.Remote != nil {
		next = *db.Remote
	} else if there, err := a.hasRemoteAccount(ctx, of, name, db.Kind); err != nil {
		return none, rpc.Failed(db.Kind.String()+" does not say which accounts it has, so nothing was changed", err)
	} else if there {
		return none, rpc.Conflict(fmt.Sprintf("somebody has made an account %s in %s, which this access needs for itself, so nothing was changed. Rename or delete it on the server first", remoteAccountText(name, db.Kind), db.Kind))
	}
	switch {
	case !db.Complete:
		return none, rpc.Conflict(fmt.Sprintf("the database %s was not completely created, give it a new password first", name))
	case next.Passwords != req.Passwords:
		return none, rpc.Conflict(fmt.Sprintf("a new password for the access to the database %s was asked for since this page was opened, so nothing was changed now; load the page again if you need another one", name))
	}
	password := newPassword()
	next.Hash, next.Passwords = nativeHash(password), next.Passwords+1
	if db.Kind == api.PostgreSQL {
		if next.Hash, err = scramVerifier(password); err != nil {
			return none, err
		}
	}
	db.Remote = &next
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so the password was not changed", err)
	}
	if db.Kind == api.PostgreSQL {
		err = a.bringRemoteRole(ctx, of, name, db)
	} else {
		err = a.bringRemote(ctx, dbs, name, false)
	}
	if err != nil {
		return none, rpc.Failed(db.Kind.String()+" did not finish, so the old password may no longer work, ask for a new one again", err)
	}
	if next.on() {
		if err := a.settleWithLock(ctx, p); err != nil { // the password counts nevertheless, and the row says why nobody gets in
			slog.Warn("a database with a new password may not be open to other addresses yet", "error", err)
		}
	}
	return api.DBSecret{Password: password}, nil
}

// hasRemoteAccount reports whether there is an account with the name of the one for other addresses.
func (a *Agent) hasRemoteAccount(ctx context.Context, of postgresOf, name string, kind api.DatabaseKind) (bool, error) {
	if kind == api.PostgreSQL {
		return a.hasRemoteRole(ctx, of, name)
	}
	state, err := a.remoteState(ctx, name)
	return state != "", err
}

func remoteAccountText(name string, kind api.DatabaseKind) string {
	if kind == api.PostgreSQL {
		return api.RemoteUser(name)
	}
	return api.RemoteUser(name) + "@%"
}

// firewallLimit is how long the kernel may take to say what the firewall has, before direct access ends for everybody until the next look. It
// takes some milliseconds, and has taken five seconds on a server with far too much to do.
const firewallLimit = 30 * time.Second

// firewallOn reports whether the firewall keeps out whom no rule lets in. With an error it is not known, which counts as no.
func (a *Agent) firewallOn(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, firewallLimit) // its callers have changeLock
	defer cancel()
	if ok, err := a.exists(firewall.Program); err != nil || !ok {
		return false, err
	}
	return a.firewall(nil).Closes(ctx)
}

// unsettled is what setRemote returns if the record is changed, and the look has to finish the rest.
type unsettled struct{ error }

func (u unsettled) Unwrap() error { return u.error }

// changeRemote implements api.OpDBRemote. If MariaDB has to be restarted for it, nobody has changeLock meanwhile, and the operation then
// begins again with all of its checks.
func (a *Agent) changeRemote(ctx context.Context, req api.DBRemote, p rpc.Progress) (struct{}, error) {
	if dbs, err := a.loadDatabases(); err != nil {
		return struct{}{}, err
	} else if dbs.Databases[req.Name.String()].Kind == api.PostgreSQL {
		return a.changePostgresRemote(ctx, req, p)
	}
	set := exclusively(a, a.setRemote)
	none, err := set(ctx, req, p)
	if _, restart := errors.AsType[occupied](err); !restart {
		return none, err
	}
	return none, a.sparing(ctx, a.mariadbServer(), func() error {
		err := a.noteRemote(ctx, func(dbs databases) {
			if db := dbs.Databases[req.Name.String()]; db.ID == req.ID {
				dbs.Databases[req.Name.String()] = db.openTo(req.From, req.ReadOnly)
			}
		})
		if err == nil {
			err = a.restartOutside(ctx, p)
		}
		if err == nil {
			_, err = set(ctx, req, p)
		}
		if _, later := errors.AsType[unsettled](err); later || err == nil {
			return err
		}
		p("Taking everything back")
		if back := a.closeAgain(context.WithoutCancel(ctx)); back != nil {
			return rpc.Failed("the database was not opened: "+why(err)+". It is not certain that MariaDB runs as before: "+why(back)+". Look at \"sudo systemctl status mariadb\" on the server", errors.Join(err, back))
		}
		return rpc.Failed("the database was not opened: "+why(err)+". MariaDB runs as before", err)
	})
}

// openTo returns a database that is open to these, or closed without any.
func (db database) openTo(from []netip.Prefix, readOnly bool) database {
	next := *db.Remote
	next.From, next.ReadOnly = slices.Clone(from), readOnly
	db.Remote = &next
	return db
}

// setRemote changes who gets in to a database. The caller has changeLock, and must not give it back before the record and what it closes are
// the same: somebody else could have it for half an hour then. It returns occupied if MariaDB has to be restarted first.
func (a *Agent) setRemote(ctx context.Context, req api.DBRemote, p rpc.Progress) (struct{}, error) {
	var none struct{}
	dbs, db, err := a.checkedRemote(ctx, req)
	if err != nil || req.Off && db.Remote == nil {
		return none, err
	}
	name := req.Name.String()
	dbs.Databases[name] = db.openTo(req.From, req.ReadOnly || req.Off && db.Remote.ReadOnly)
	if !req.Off {
		// The firewall lets in the addresses of all open databases together.
		if err := checkOpenNetworks(dbs.ofKind(api.MariaDB).networks()); err != nil {
			return none, err
		}
		if listens, err := a.listensOutside(req.Restart); err != nil {
			return none, err
		} else if !listens {
			return none, occupied{rpc.Failed("MariaDB listens only for this server again. Try again", nil)}
		}
	}
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so nothing was changed", err)
	}
	if req.Off {
		p("Closing the database " + name + " for other addresses")
	} else {
		p("Opening the database " + name + " only to the addresses that were asked for")
	}
	a.shareConnections(ctx, dbs, db.Site)
	file := a.renewMariaDB(ctx) // for its next start
	if err := a.settleWithLock(ctx, p); err != nil {
		return none, unsettled{rpc.Failed("not all of this is done yet, and the panel tries again within a minute: "+err.Error(), errors.Join(err, file))}
	}
	return none, file
}

// checkOpenNetworks refuses addresses that the firewall is not to let in at one port, all together.
func checkOpenNetworks(networks []netip.Prefix) error {
	if err := api.CheckFirewallNetworks(networks); errors.Is(err, ident.ErrEverybody) {
		return rpc.Conflict("together with the addresses of the other open databases, this lets in everybody, so nothing was changed. Take some off another database first")
	} else if err != nil {
		return rpc.Conflict(fmt.Sprintf("all open databases together can have at most %d addresses and networks, and with these there are %d, so nothing was changed. Take some off another database first", api.MaxFirewallRules, len(networks)))
	}
	return nil
}

// checkedRemote returns the database that a request is about, with the record, once it has looked at all that does not depend on the kind.
// Without a Remote, the access never was on.
func (a *Agent) checkedRemote(ctx context.Context, req api.DBRemote) (dbs databases, db database, err error) {
	if err := req.Check(); err != nil {
		return dbs, db, rpc.Invalid(err.Error())
	}
	if dbs, err = a.loadDatabases(); err != nil {
		return dbs, db, err
	}
	if db, err = a.remoteOf(dbs, req.Site, req.Name, req.ID); err == nil && !req.Off {
		err = a.checkRemote(ctx, db, req)
	}
	return dbs, db, err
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
		return rpc.Conflict("the firewall is off or lets everybody in, so everybody could reach " + db.Kind.String() + ", and nothing was changed. \"sudo simple-panel setup\" turns it on")
	}
	if !req.ReadOnly || db.Remote.ReadOnly || db.Kind == api.PostgreSQL { // there, all of it belongs to the user of the application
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
// that it asks nobody. What is wrong for longer is in the log once.
func (a *Agent) KeepRemote(ctx context.Context) {
	said := ""
	for {
		err := a.settleRemote(ctx, func(text string) {
			if said == "" {
				slog.Info("looking after the databases that are open to other addresses", "progress", text)
			}
		})
		a.noteTroubles(ctx)
		if err == nil {
			said = ""
		} else if ctx.Err() == nil && err.Error() != said {
			said = err.Error()
			slog.Error("the access to databases from other addresses may not be as it is to", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(remoteLook):
		}
	}
}

// settleRemote brings the accounts and the firewall to what the record says, wherever an operation was cut off and whatever somebody has
// changed. First everybody goes who is to be out. Nobody comes in as long as the firewall is not certain to let in only whom it is to.
// Only once all of that is done for all sites, it asks each PostgreSQL, because a site decides how long that takes.
func (a *Agent) settleRemote(ctx context.Context, p rpc.Progress) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	needed := dbs.anyRemote()
	if !needed {
		left, err := a.firewall(p).HasDatabases()
		going, markErr := a.unfinished(goingMarker)
		lines, globErr := filepath.Glob(a.at(markerPath(outsideMarker("*"))))
		if err = errors.Join(err, markErr, globErr); err != nil {
			return err
		}
		needed = left || going != "" || len(lines) > 0
	}
	if needed {
		err = func() error {
			release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
			if err != nil {
				return err
			}
			defer release()
			return a.settleAll(ctx, p).all()
		}()
	}
	return errors.Join(err, a.lookAtPostgres(ctx, dbs))
}

// settled is what settleAll has not managed. Trouble with one server of databases is none of another one, and the PostgreSQL of a site is a
// server of its own, whose trouble the site can bring about.
type settled struct {
	port     error // about the firewall, which is for all of them
	mariadb  error
	postgres error            // about all of them
	sites    map[string]error // about the PostgreSQL of each, by the user of the site
}

func (s settled) ofMariaDB() error { return errors.Join(s.port, s.mariadb) }

func (s settled) ofSite(user string) error { return errors.Join(s.port, s.postgres, s.sites[user]) }

func (s settled) all() error {
	err := errors.Join(s.port, s.mariadb, s.postgres)
	for _, user := range slices.Sorted(maps.Keys(s.sites)) {
		err = errors.Join(err, s.sites[user])
	}
	return err
}

func (a *Agent) lastSettled() settled {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastSettle
}

// settleWithLock is settleAll for whoever has to do with MariaDB.
func (a *Agent) settleWithLock(ctx context.Context, p rpc.Progress) error {
	return a.settleAll(ctx, p).ofMariaDB()
}

// settleAll is settleRemote for whoever has changeLock. Nothing else opens an account or lets somebody into PostgreSQL.
func (a *Agent) settleAll(ctx context.Context, p rpc.Progress) (s settled) {
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.lastSettle = s
	}()
	all, err := a.loadDatabases()
	if err != nil {
		return settled{port: err}
	}
	var postgres []outsidePostgres
	postgres, s.postgres = a.postgresOutside(all) // without an answer, their ports are closed
	dbs := all.ofKind(api.MariaDB)
	bring := func(which, open bool) (failed error) {
		for _, name := range slices.Sorted(maps.Keys(dbs.Databases)) {
			if db := dbs.Databases[name]; db.Remote != nil && db.Remote.on() == which {
				// As long as a restore moves the tables, nobody comes in.
				failed = errors.Join(failed, a.bringRemote(ctx, dbs, name, open && a.checkSite(ctx, db.Site) == nil))
			}
		}
		return failed
	}
	s.sites = a.takeLines(ctx, postgres)
	s.mariadb = bring(false, false)
	ports := postgresNetworks(postgres)
	port, ended := a.databasePort(ctx, dbs, ports, func() error { return bring(true, false) }, p)
	on := false
	if port == nil && (dbs.open() || len(ports) > 0) {
		on, port = a.firewallOn(ctx)
	}
	changed := a.setAllLines(ctx, postgres, on) // takes no time, and MariaDB can
	s.port, s.mariadb = port, errors.Join(s.mariadb, ended, bring(true, on && ended == nil))
	for user, err := range a.finishLines(ctx, postgres) {
		s.sites[user] = errors.Join(s.sites[user], changed[user], err)
	}
	return s
}

// goingMarker is there from the moment at which an address of the port goes until every connection from outside has ended after that.
const goingMarker = "databases-port"

// databasePort has the firewall let in whoever a database is open to, at the port of its server, and nobody else. postgres are those for each
// port of a PostgreSQL, whose own lines keep people out. All else is about MariaDB: ufw leaves open connections
// alone, and nobody knows with which account somebody has come in from an address that goes: it can be one that the owner has made. So lock
// locks those of the panel, the port is closed, and then every connection from outside ends. Their programs connect again. A run that ends in
// between is done again, because of the marker. ended is what is wrong with these connections, such as a MariaDB that does not answer, and
// port all that is about the firewall.
func (a *Agent) databasePort(ctx context.Context, dbs databases, postgres map[int][]netip.Prefix, lock func() error, p rpc.Progress) (port, ended error) {
	ssh, err := a.sshPorts(ctx)
	if err != nil {
		return err, nil
	}
	server, networks := a.firewall(p), dbs.networks()
	before, _, err := server.Read()
	if err != nil {
		return err, nil
	}
	if slices.ContainsFunc(before.Databases, func(network netip.Prefix) bool { return !ident.Covers(networks, network) }) {
		if err := a.mark(goingMarker, markApply); err != nil {
			return err, nil
		}
	}
	going, err := a.unfinished(goingMarker)
	if err != nil {
		return err, nil
	}
	if going != "" {
		ended = lock()
	}
	if err := server.OpenDatabases(ctx, networks, postgres, ssh); err != nil || going == "" {
		return err, ended
	}
	if on, err := a.firewallOn(ctx); err != nil || !on { // everybody would be back at once, so that is for when it is on again
		return err, ended
	}
	if ended = errors.Join(ended, a.endOutside(ctx)); ended == nil {
		ended = a.remove(markerPath(goingMarker))
	}
	return nil, ended
}

// outsideConnections are all that come neither through the socket nor from this server itself, also with accounts of the owner and before
// anybody has signed in. MariaDB writes them as "localhost", "127.0.0.1:40312" or "::1:40312", and has no host for its own threads.
const outsideConnections = "SELECT ID FROM information_schema.PROCESSLIST WHERE COMMAND <> 'Killed' AND HOST NOT REGEXP '^((localhost|127[.][0-9.]+|::1|::ffff:127[.][0-9.]+)(:[0-9]+)?)?$'"

// endOutside ends every connection to MariaDB from outside.
func (a *Agent) endOutside(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout) // the caller has changeLock
	defer cancel()
	for {
		out, err := a.runSQL(ctx, dbSetLockWait, outsideConnections)
		if err != nil {
			return err
		}
		var statements []string
		for id := range strings.FieldsSeq(out) {
			if _, err := strconv.ParseUint(id, 10, 64); err != nil {
				return fmt.Errorf("MariaDB does not say which connections it has: %q", out)
			}
			statements = append(statements, "KILL CONNECTION "+id)
		}
		if len(statements) == 0 {
			return nil
		}
		if _, err = a.runSQL(ctx, dbSetLockWait, statements...); err == nil || !strings.Contains(err.Error(), "ERROR 1094 ") {
			return err
		}
		// One has ended by itself since, and those behind it are still there.
	}
}

// whyNobody says why nobody of these comes in to databases that are open, or returns "". Of several reasons it says the one that keeps out
// more. It does not look at their accounts. listensOutside says whether their server listens for others.
func (a *Agent) whyNobody(ctx context.Context, port int, networks []netip.Prefix, listensOutside func() (bool, error)) string {
	on, open, err := a.firewall(func(string) {}).LetsIntoDatabases(ctx, port, networks)
	if err == nil && !on {
		return api.RemoteNoFirewall
	}
	if listens, err := listensOutside(); err != nil {
		slog.Warn("cannot tell whether a server of databases listens for other addresses", "port", port, "error", err)
		return api.RemoteUnknown
	} else if !listens {
		return api.RemoteNotListening
	}
	switch {
	case errors.Is(err, firewall.ErrNoIPv6):
		return api.RemoteNoIPv6
	case err != nil:
		slog.Warn("cannot tell whether databases can be reached from other addresses", "error", err)
		return api.RemoteUnknown
	case !open:
		return api.RemoteNoRule
	}
	return ""
}

// remoteTroubles returns the RemoteAccess.Trouble of each database that has such an access, open or not, by name. known is false if MariaDB
// has not said which accounts are locked. For PostgreSQL, that is remoteSilent. roles says how the users for other addresses are there.
func (a *Agent) remoteTroubles(ctx context.Context, dbs databases, roles func(outsidePostgres) rolesSeen) (of map[string]string, known bool) {
	of = map[string]string{}
	a.postgresTroubles(ctx, dbs, roles, of)
	if dbs = dbs.ofKind(api.MariaDB); !dbs.anyRemote() {
		return of, true
	}
	all := ""
	if dbs.open() {
		all = a.whyNobody(ctx, mariadbPort, dbs.networks(), func() (bool, error) { return a.listensOutside(true) })
	}
	accounts, err := a.accountsOutside(ctx)
	if err != nil {
		slog.Warn("cannot tell which accounts are open to other addresses", "error", err)
	}
	for name, db := range dbs.Databases {
		if db.Remote == nil {
			continue
		}
		isLocked := !slices.Contains(accounts, api.RemoteUser(name)+"@%")
		switch {
		case !db.Remote.on():
			if of[name] = ""; err != nil || !isLocked { // the record says that it is off, and MariaDB does not
				of[name] = api.RemoteUnknown
			}
		case slices.Contains([]string{api.RemoteNoFirewall, api.RemoteNoRule, api.RemoteNotListening}, all): // that says more
			of[name] = all
		case err != nil:
			of[name] = api.RemoteUnknown
		case isLocked:
			of[name] = api.RemoteLocked
		default:
			of[name] = forThese(all, db.Remote.From)
		}
	}
	return of, err == nil
}

// forThese is what whyNobody has said about all networks, for some of them.
func forThese(all string, from []netip.Prefix) string {
	if all == api.RemoteNoIPv6 && !slices.ContainsFunc(from, func(network netip.Prefix) bool { return network.Addr().Is6() }) {
		return ""
	}
	return all
}

// describeRemote says for the list of a site how the access to each of its databases is.
func (a *Agent) describeRemote(ctx context.Context, dbs databases, site ident.Domain, list []api.Database) {
	troubles, _ := a.remoteTroubles(ctx, dbs, func(o outsidePostgres) rolesSeen { return a.seeRoles(ctx, o) })
	for i := range list {
		db := &list[i]
		r := dbs.Databases[db.Name.String()].Remote
		if r == nil {
			continue
		}
		db.Remote = &api.RemoteAccess{From: r.From, ReadOnly: r.ReadOnly, Passwords: r.Passwords, Trouble: troubles[db.Name.String()]}
		if db.Remote.Trouble == remoteSilent {
			db.Remote.Trouble = api.RemoteUnknown
		}
		if db.Remote.Trouble != api.RemoteLocked {
			continue
		}
		last := a.lastSettled()
		reason := last.ofMariaDB()
		if db.Kind == api.PostgreSQL {
			reason = last.ofSite(ident.DeriveSiteUser(site).String())
		}
		if err := a.checkSite(ctx, site); err != nil {
			reason = err
		}
		if reason != nil {
			db.Remote.Reason = plain(reason)
		}
	}
}

// remoteLooks is what the looks so far have found. What nobody can tell at one of them stays as it was, or a report would call it solved.
type remoteLooks struct {
	done      bool                  // there was one
	silent    bool                  // MariaDB did not answer at the last one
	last      []api.DatabaseTrouble // at the last one that could tell
	lasting   []api.DatabaseTrouble // the same at two of them, one after the other
	isUnknown bool
}

// noteTroubles keeps what is wrong with databases for the warnings about the server. Only what is still so at the next look counts, so a
// restart of MariaDB is none.
func (a *Agent) noteTroubles(ctx context.Context) {
	a.mu.Lock()
	before := a.remoteLooks // only this changes it
	a.mu.Unlock()
	now := before
	now.done, now.silent = true, true
	fresh, unsure := false, false
	if dbs, err := a.loadDatabases(); err == nil {
		troubles, known := a.remoteTroubles(ctx, dbs, a.rolesAtTheLook)
		now.silent, now.last, now.lasting = !known, nil, nil
		for _, name := range slices.Sorted(maps.Keys(troubles)) {
			db, trouble := dbs.Databases[name], troubles[name]
			one := api.DatabaseTrouble{Site: db.Site, Name: name, Open: !db.Remote.on()}
			wasThere, hasLasted := slices.Contains(before.last, one), slices.Contains(before.lasting, one)
			switch {
			case trouble == api.RemoteUnknown && !known && db.Kind == api.MariaDB, trouble == remoteSilent, trouble != "" && !one.Open && a.checkSite(ctx, db.Site) != nil:
				// The last is a site that is being restored, for example. That can take hours, and keeps everybody out by itself.
				unsure = true
			case trouble == "", !one.Open && (trouble == api.RemoteUnknown || trouble == api.RemoteNoIPv6 && slices.ContainsFunc(db.Remote.From, func(network netip.Prefix) bool { return network.Addr().Is4() })):
				continue // it is off, or somebody gets in
			default:
				wasThere, hasLasted = true, wasThere
				fresh = fresh || !hasLasted
			}
			if wasThere {
				now.last = append(now.last, one)
			}
			if hasLasted {
				now.lasting = append(now.lasting, one)
			}
		}
	}
	// The agent before this one, or a look before MariaDB fell silent, can have told somebody of a trouble.
	wasUnknown := !before.done || before.isUnknown
	now.isUnknown = now.silent && (before.silent || wasUnknown) || wasUnknown && (fresh || unsure)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.remoteLooks = now
}

// accountsOutside returns all accounts of MariaDB that can sign in from other addresses, as USER@HOST. One that is locked cannot.
func (a *Agent) accountsOutside(ctx context.Context) (all []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT CONCAT(User, '@', Host) FROM mysql.global_priv WHERE Host NOT IN ('', 'localhost', '127.0.0.1', '::1') AND COALESCE(JSON_VALUE(Priv, '$.account_locked'), 0) = 0 ORDER BY User, Host")
	for line := range strings.Lines(out) {
		all = append(all, strings.TrimSuffix(line, "\n"))
	}
	return all, err
}

// outsideDatabases implements api.OpDBOutside.
func (a *Agent) outsideDatabases(ctx context.Context, of api.DBOutsideOf, _ rpc.Progress) (api.DBOutside, error) {
	var all api.DBOutside
	if of.Kind == api.PostgreSQL { // only its own files let somebody in there
		_, uid, err := a.createdSite(of.Site)
		if err != nil {
			return all, err
		}
		listens, err := a.listensAt(portOf(uid), "postgres")
		all.Restart = !listens
		return all, err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return all, err
	}
	accounts, err := a.accountsOutside(ctx)
	if err != nil {
		return all, rpc.Failed("MariaDB does not say who else can sign in from other addresses", err)
	}
	dbs = dbs.ofKind(api.MariaDB)
	for _, account := range accounts {
		if name, ours := strings.CutSuffix(account, "-remote@%"); !ours || dbs.Databases[name].Remote == nil {
			all.Others = append(all.Others, account)
		}
	}
	listens, err := a.listensOutside(true)
	if err != nil {
		return all, err
	}
	all.Restart = !listens
	return all, nil
}
