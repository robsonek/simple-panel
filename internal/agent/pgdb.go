package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// The databases of a site in its PostgreSQL, see postgres.go. Each belongs to its user, as in MariaDB: he can do everything
// with it, and also delete it. The name of a database and of a user is there once on a server over all kinds and sites, by the
// record, so the rest of the panel needs neither the kind nor the site to tell two of them apart.

// postgresConnections is how many connections the users of a site have at once, all together: 100 are for everybody, and
// PostgreSQL keeps 3 of them for its superuser.
const postgresConnections = 97

// postgresFirst is dbSetTimeout for the first database of a site: with fifty sites on a slow server, its PostgreSQL takes eight
// seconds to come, most of them for systemd and the rules of the network. It is well within api.DBSecretTimeout.
const postgresFirst = 15 * time.Second

// secretTimeout is how long a request that returns a password may take.
func (d databases) secretTimeout(kind api.DatabaseKind, site ident.Domain) time.Duration {
	if kind == api.PostgreSQL && !d.hasPostgres(site) {
		return postgresFirst
	}
	return dbSetTimeout
}

// hasPostgres reports whether a site has a database in PostgreSQL that was ever complete.
func (d databases) hasPostgres(site ident.Domain) bool {
	for _, db := range d.ofKind(api.PostgreSQL).Databases {
		if db.Site == site && db.Complete {
			return true
		}
	}
	return false
}

// postgresDropLimit is how long a statement of a deletion may take. The caller has changeLock.
const postgresDropLimit = 30 * time.Second

// pgName and pgString quote a name and a text for PostgreSQL.
func pgName(s string) string   { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func pgString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func pgStrings(all []string) string {
	quoted := make([]string, len(all))
	for i, s := range all {
		quoted[i] = pgString(s)
	}
	return strings.Join(quoted, ", ")
}

// inPostgres is what the PostgreSQL of a site has of a database.
type inPostgres struct {
	database bool // there is one with this name
	ours     bool // and it belongs to its user
	role     bool // there is a role with the name of the user
}

func (a *Agent) lookInPostgres(ctx context.Context, of postgresOf, name string, user ident.DBName) (found inPostgres, err error) {
	out, err := a.postgresSQL(ctx, of, dbSetLockWait, fmt.Sprintf("SELECT d.oid IS NOT NULL, d.oid IS NOT NULL AND r.oid IS NOT NULL AND d.datdba = r.oid, r.oid IS NOT NULL"+
		" FROM (SELECT 1) one LEFT JOIN pg_database d ON d.datname = %s LEFT JOIN pg_roles r ON r.rolname = %s", pgString(name), pgString(user.String())))
	if err != nil {
		return found, err
	}
	words := strings.Split(out, "|")
	if len(words) != 3 || slices.ContainsFunc(words, func(word string) bool { return word != "t" && word != "f" }) {
		return found, errors.New("PostgreSQL does not say what it has")
	}
	return inPostgres{words[0] == "t", words[1] == "t", words[2] == "t"}, nil
}

// takenName says what of these the server of a kind has already, whoever has made it. What the panel has made elsewhere is in
// the record.
func (a *Agent) takenName(ctx context.Context, kind api.DatabaseKind, site ident.Domain, name string, user ident.DBName) (database, role bool, err error) {
	if kind != api.PostgreSQL {
		if there, err := a.isInstalled(a.mariadbServer()); err != nil || !there {
			return false, false, err // it has nothing yet. A restore asks before it installs one
		}
		found, err := a.existing(ctx, dbSetLockWait, name, &user)
		return strings.Contains(found, "database"), strings.Contains(found, "user"), err
	}
	if there, err := a.exists(postgresUnitPath(ident.DeriveSiteUser(site).String())); err != nil || !there {
		return false, false, err
	}
	spec, uid, err := a.createdSite(site)
	if err != nil {
		return false, false, err
	}
	found, err := a.lookInPostgres(ctx, postgresOf{spec.User.String(), uid}, name, user)
	return found.database, found.role, err
}

// diskOfPostgres refuses to make data if those of every other site are gone: their disk may not be there, and what is made in its
// place would be gone once it is.
func (a *Agent) diskOfPostgres(dbs databases, but ident.Domain) error {
	var lost []string
	for _, db := range dbs.ofKind(api.PostgreSQL).Databases {
		if !db.Complete || db.Site == but {
			continue
		}
		there, err := a.exists(postgresData(ident.DeriveSiteUser(db.Site).String())) // which no site can delete
		if err != nil || there {
			return err
		}
		if name := a.called(db.Site); !slices.Contains(lost, name) {
			lost = append(lost, name)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	slices.Sort(lost)
	return rpc.Conflict(fmt.Sprintf("The data of PostgreSQL are missing in %s for every site that has one: %s. So none is made there. If they are on another disk, mount it and try again. "+
		"If they are gone for good, delete the databases of these sites in PostgreSQL first", postgresDataDir, strings.Join(lost, ", ")))
}

// canHavePostgres refuses if a site cannot get a PostgreSQL of its own, before anything is changed.
func (a *Agent) canHavePostgres(dbs databases, domain ident.Domain) error {
	spec, uid, err := a.createdSite(domain)
	if err != nil {
		return err
	}
	if has, err := a.exists(postgresUnitPath(spec.User.String())); err != nil {
		return err
	} else if has {
		if there, err := a.hasPostgresData(spec.User.String()); err != nil || there {
			return err
		}
		return lostPostgres(spec.Name().String(), spec.User.String())
	}
	if slices.ContainsFunc(spec.Network.Ports, func(port ident.Port) bool { return port.String() == strconv.Itoa(postgresPort) }) {
		return rpc.Conflict(fmt.Sprintf("%s may use another PostgreSQL of this server, at port %d, by an exception on its tab Network. 127.0.0.1:%[2]d would lead it to its own from then on. "+
			"Remove that exception first if the site does not need the other one any more", spec.Name(), postgresPort))
	}
	if err := a.diskOfPostgres(dbs, domain); err != nil {
		return err
	}
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return rpc.Failed(fmt.Sprintf("it cannot be told who listens at port %d, which PostgreSQL of this site needs, so nothing was changed", portOf(uid)), err)
	}
	for _, l := range listeners {
		if l.Port == portOf(uid) {
			return rpc.Conflict(fmt.Sprintf("Another program of this server listens at port %d, which PostgreSQL of this site needs: %q. Give it another port and try again. Nothing was changed", l.Port, l.Program))
		}
	}
	return nil
}

// bringPostgres makes sure that the PostgreSQL of a site runs, and makes it if this is the first database. The caller has
// changeLock.
func (a *Agent) bringPostgres(ctx context.Context, spec api.SiteSpec, uid int, dbs databases) error {
	user := spec.User.String()
	if there, err := a.hasPostgresData(user); err != nil {
		return err
	} else if !there {
		if dbs.hasPostgres(spec.Domain) { // an empty one would look as if the site had lost it by itself
			return lostPostgres(spec.Name().String(), user)
		}
		if err := a.diskOfPostgres(dbs, spec.Domain); err != nil {
			return err
		}
		if err := a.makePostgresData(ctx, user, uid); err != nil {
			return err
		}
	}
	ready, err := a.settlePostgres(ctx, spec, uid, postgresPatience)
	if err == nil && !ready {
		return errStillMade
	}
	return err
}

// provisionPostgres is provision for a database in PostgreSQL. Everything in it can be repeated.
func (a *Agent) provisionPostgres(ctx context.Context, dbs databases, name string) (api.DBSecret, error) {
	var none api.DBSecret
	db := dbs.Databases[name]
	spec, uid, err := a.createdSite(db.Site)
	if err != nil {
		return none, err
	}
	of := postgresOf{spec.User.String(), uid}
	if !db.Complete {
		if err := a.bringPostgres(ctx, spec, uid, dbs); isReported(err) {
			return none, err
		} else if ctx.Err() != nil {
			return none, errStillMade
		} else if err != nil {
			return none, rpc.Failed("PostgreSQL of this site is not ready. A new password for the database, which is in the list already, tries it again", err)
		}
	}
	found, err := a.lookInPostgres(ctx, of, name, db.User)
	if err != nil && !db.Complete && ctx.Err() != nil { // it may just have come, and there is nothing to see in its journal
		return none, errStillMade
	}
	if err != nil {
		return none, rpc.Failed("PostgreSQL of this site does not answer, so nothing was changed. See why on the server: sudo journalctl -u "+postgresUnit(of.user), err)
	}
	if found.database && !found.ours && !db.Complete {
		return none, rpc.Conflict(fmt.Sprintf("PostgreSQL of this site has a database %s by now that the panel has not made. Delete the one in the panel, which leaves that alone, and take another name", name))
	}
	db.Passwords++
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so the password was not changed", err)
	}
	password := newPassword()
	verifier, err := scramVerifier(password)
	if err != nil {
		return none, err
	}
	role, database := pgName(db.User.String()), pgName(name)
	var statements []string
	if !found.role {
		statements = append(statements, "CREATE ROLE "+role)
	}
	statements = append(statements, "ALTER ROLE "+role+" LOGIN PASSWORD "+pgString(verifier),
		"SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE usename = "+pgString(db.User.String()))
	if !found.database {
		statements = append(statements, "CREATE DATABASE "+database+" OWNER "+role+" TEMPLATE template0") // which nobody can have changed
	}
	if !found.database || !db.Complete {
		statements = append(statements, "REVOKE ALL ON DATABASE "+database+" FROM PUBLIC") // or the users of the other ones get in
	}
	_, err = a.postgresSQL(ctx, of, dbSetLockWait, statements...)
	switch {
	case err != nil && db.Complete:
		return none, rpc.Failed("PostgreSQL did not finish, so the old password may no longer work, ask for a new one again", err)
	case err != nil:
		return none, rpc.Failed("PostgreSQL did not set up the database, a new password finishes that", err)
	}
	if !db.Complete {
		db.Complete = true
		dbs.Databases[name] = db
		if err := a.saveDatabases(dbs); err != nil {
			return none, rpc.Failed("the database is there, but the panel cannot write its record of the databases, a new password finishes that", err)
		}
	}
	return api.DBSecret{Password: password}, nil
}

// dropPostgres deletes a recorded database in PostgreSQL and its user, and then the record. With the last one goes the
// PostgreSQL of the site, unless somebody has made other databases there, which only it can tell.
func (a *Agent) dropPostgres(ctx context.Context, dbs databases, name string) error {
	db := dbs.Databases[name]
	spec, uid, err := a.createdSite(db.Site)
	if err != nil {
		return err
	}
	of, mine := postgresOf{spec.User.String(), uid}, dbs.ofKind(api.PostgreSQL).of(db.Site)
	// Not hasPostgresData: whatever is there can be what nobody knows of.
	there, err := a.exists(postgresData(of.user))
	if err != nil {
		return err
	}
	if db.Remote.on() { // noted first, so that nothing opens it again if this breaks off
		dbs.Databases[name] = db.openTo(nil, db.Remote.ReadOnly)
		if err := a.saveDatabases(dbs); err != nil {
			return err
		}
		if err := a.settleAll(ctx, func(string) {}).ofSite(of.user); err != nil {
			slog.Warn("a database that is deleted may still be open to other addresses", "database", name, "error", err)
		}
	}
	goes := len(mine) == 1
	if there {
		// Its data were made after somebody had stopped waiting for them, and nobody has asked for it again.
		if unit, err := a.exists(postgresUnitPath(of.user)); err != nil {
			return err
		} else if !unit {
			if ready, err := a.settlePostgres(ctx, spec, uid, postgresPatience); err != nil {
				return err
			} else if !ready {
				return rpc.Conflict("PostgreSQL of this site is still starting, so nothing was deleted. Try again in a minute")
			}
		} else if state, err := a.unitState(ctx, postgresUnit(of.user)); err != nil {
			return err
		} else if state.stopped() { // a deletion that was cut off has done that
			if _, err := a.settlePostgres(ctx, spec, uid, postgresPatience); err != nil {
				slog.Warn("the PostgreSQL of a site does not start, and is to be asked before something is deleted", "user", of.user, "error", err)
			}
		}
		strange, err := a.strangeInPostgres(ctx, of, db, name, mine)
		if err != nil {
			return rpc.Failed(fmt.Sprintf("PostgreSQL of this site does not answer, so nothing was deleted: it can have databases that the panel does not know. See why on the server: sudo journalctl -u %[1]s. "+
				"If it never runs again, this has it start without its data: sudo systemctl stop %[1]s; sudo mv %[2]s /root/. Then delete again", postgresUnit(of.user), postgresData(of.user)), err)
		}
		goes = goes && !strange
	}
	switch {
	case goes:
		if err := a.removePostgres(ctx, of.user); err != nil {
			return err
		}
	case there:
		if err := a.dropInPostgres(ctx, of, db, name); err != nil {
			return err
		}
	}
	delete(dbs.Databases, name)
	return a.saveDatabases(dbs)
}

// strangeInPostgres reports whether the PostgreSQL of a site has something that is not from the panel: another database, tables in the one
// that it has from the start, or a database with the name of an entry that was never complete, which somebody else has made meanwhile.
func (a *Agent) strangeInPostgres(ctx context.Context, of postgresOf, db database, name string, mine []string) (bool, error) {
	known := append([]string{"postgres", "template0", "template1"}, mine...)
	if !db.Complete {
		found, err := a.lookInPostgres(ctx, of, name, db.User)
		if err != nil {
			return false, err
		}
		if !found.ours {
			known = slices.DeleteFunc(known, func(other string) bool { return other == name })
		}
	}
	// What is there from the start has a lower number.
	out, err := a.postgresSQL(ctx, of, dbSetLockWait, "SELECT (SELECT count(*) FROM pg_database WHERE datname NOT IN ("+pgStrings(known)+")) + (SELECT count(*) FROM pg_class WHERE oid >= 16384)")
	return out != "0", err
}

func (a *Agent) dropInPostgres(ctx context.Context, of postgresOf, db database, name string) error {
	found, err := a.lookInPostgres(ctx, of, name, db.User)
	if err != nil {
		return err
	}
	var statements []string
	if found.ours || db.Complete { // or somebody else has made it while it was not
		statements = append(statements, "DROP DATABASE IF EXISTS "+pgName(name)+" WITH (FORCE)")
	}
	_, err = a.postgresSQL(ctx, of, postgresDropLimit, append(statements, "DROP ROLE IF EXISTS "+pgName(api.RemoteUser(name)), "DROP ROLE IF EXISTS "+pgName(db.User.String()))...)
	if errors.Is(err, postgresError{"2BP01"}) {
		return rpc.Failed(fmt.Sprintf("the database %s is deleted, but its user %s still owns something in another database of PostgreSQL or has rights there, which somebody has given him. Take that away, and then delete again", name, db.User), err)
	}
	return err
}

// askAboutPostgres fills in what only PostgreSQL knows about its databases in a list. Without the sizes, which it has to look
// for in each file, the list still says which are there.
func (a *Agent) askAboutPostgres(ctx context.Context, site ident.Domain, list *api.DBList) {
	ctx, cancel := context.WithTimeout(ctx, dbSizeTimeout)
	defer cancel()
	var names []string
	for i := range list.Databases { // no copy: what is about MariaDB is being written there
		if db := &list.Databases[i]; db.Kind == api.PostgreSQL {
			names = append(names, db.Name.String())
		}
	}
	spec, uid, err := a.createdSite(site)
	if err == nil {
		// Without the unit there is nothing yet that could answer, and the list says that the first one is not complete.
		has, unknown := a.hasPostgres(spec)
		if err = unknown; err == nil && !has {
			return
		}
	}
	var sizes map[string]int64
	if err == nil {
		sizes, err = a.postgresSizes(ctx, postgresOf{spec.User.String(), uid}, names)
	}
	if err != nil {
		slog.Warn("PostgreSQL does not say which databases it has", "site", site.String(), "error", err)
		list.PostgresSilent = true
	} else {
		fillIn(list.Databases, api.PostgreSQL, sizes)
	}
	if uid == 0 {
		return
	}
	dbs, err := a.loadDatabases()
	if err == nil {
		dbs = dbs.ofKind(api.PostgreSQL)
		maps.DeleteFunc(dbs.Databases, func(_ string, db database) bool { return db.Site != site })
		a.describeRemote(ctx, dbs, site, list.Databases)
		list.PostgresCertificate, err = a.postgresCertificate(postgresOf{spec.User.String(), uid}, dbs, site)
	}
	if err != nil {
		slog.Warn("cannot tell everything about databases in PostgreSQL for other addresses", "site", site.String(), "error", err)
	}
}

// postgresSizes returns how large these databases are, by name, without those that PostgreSQL does not have, and -1 for one
// whose size is not known.
func (a *Agent) postgresSizes(ctx context.Context, of postgresOf, names []string) (map[string]int64, error) {
	in := " FROM pg_database WHERE datname IN (" + pgStrings(names) + ")"
	there, err := a.postgresSQL(ctx, of, dbSizeTimeout, "SELECT datname"+in)
	if err != nil {
		return nil, err
	}
	sizes := map[string]int64{}
	for name := range strings.FieldsSeq(there) {
		sizes[name] = -1
	}
	if len(sizes) == 0 {
		return sizes, nil
	}
	out, err := a.postgresSQL(ctx, of, dbSizeTimeout, "SELECT datname, pg_database_size(oid)"+in)
	if err != nil {
		slog.Warn("cannot tell the sizes of databases in PostgreSQL", "user", of.user, "error", err)
		return sizes, nil
	}
	for line := range strings.FieldsSeq(out) {
		name, size, _ := strings.Cut(line, "|")
		if n, err := strconv.ParseInt(size, 10, 64); err == nil && n >= 0 && slices.Contains(names, name) {
			sizes[name] = n
		}
	}
	return sizes, nil
}

// forgetPostgres takes the databases of a site in PostgreSQL out of the record, once removePostgres has deleted them, and closes their port.
func (a *Agent) forgetPostgres(ctx context.Context, dbs databases, site ident.Domain) error {
	was := dbs.ofKind(api.PostgreSQL)
	maps.DeleteFunc(dbs.Databases, func(_ string, db database) bool { return db.Site == site && db.Kind == api.PostgreSQL })
	if err := a.saveDatabases(dbs); err != nil || !slices.Contains(was.openSites(), site) {
		return err
	}
	if err := a.settleAll(ctx, func(string) {}).ofSite(ident.DeriveSiteUser(site).String()); err != nil {
		slog.Warn("the port of a PostgreSQL that is deleted is not closed yet", "site", site.String(), "error", err)
	}
	return nil
}
