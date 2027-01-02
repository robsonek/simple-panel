package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// A database in PostgreSQL can be open to other addresses as well, see dbremote.go. Each site has a PostgreSQL at a port of its own,
// so its addresses are only those of its own databases, and PostgreSQL knows itself who reaches which of them: a line of
// pg_hba.conf names the database, its user for that, and the address. These lines are in a file of their own, which only
// settleAll writes. Without a line nobody gets in, whatever his password is, so no account has to be locked.
//
// The user for other addresses becomes the one of the application at once, so whatever he makes belongs to that. By himself he can
// do nothing but connect. Or he may read all tables, also those to come. Whatever changes about him makes him anew, in one
// transaction, and those who were connected go.
//
// PostgreSQL listens for others only while a database is open. It reads that at its start, which takes this one below a second.
//
// Whoever controls the site is the superuser there, so he can let in whom he likes, by an account without a password too. He
// gets no further than the firewall, which names the addresses, and only his own data are behind it.

// postgresOpen has the lines about other addresses, which no other site may read: so it has the group of the site, and not that of
// all these services. postgresTLS has the certificate with its key. Only root can read that, and systemd hands it to the service.
// It lies beside the data and not with the other files, because those are in the backups.
func postgresOpen(user string) string { return filepath.Join(postgresDir, user+".open") }
func postgresTLS(user string) string  { return postgresData(user) + ".pem" }

// outsideMarker is there from before its lines change until PostgreSQL goes by them, and until everybody from outside has ended
// if one of them goes. A restart does both, see settlePostgres.
func outsideMarker(user string) string { return "postgresql-outside:" + user }

const (
	markReload = "reload"
	markEnd    = "end"
)

// outsidePostgres is the PostgreSQL of a site for whoever comes from other addresses.
type outsidePostgres struct {
	postgresOf
	site     ident.Domain
	open     map[string]database
	lines    []string // who gets in to which database
	networks []netip.Prefix
}

// outsideOf returns what the record says about one.
func (d databases) outsideOf(of postgresOf, site ident.Domain) outsidePostgres {
	o := outsidePostgres{postgresOf: of, site: site, open: map[string]database{}}
	mine := d.ofKind(api.PostgreSQL)
	for _, name := range mine.of(site) {
		r := mine.Databases[name].Remote
		if !r.on() {
			continue
		}
		o.open[name] = mine.Databases[name]
		for _, network := range r.From {
			o.lines = append(o.lines, fmt.Sprintf("hostssl %s %s %s scram-sha-256\n", pgName(name), pgName(api.RemoteUser(name)), network))
		}
		o.networks = append(o.networks, r.From...)
	}
	o.networks = ident.Shortest(o.networks)
	return o
}

// postgresOutside returns the one of each site that has a database there.
func (a *Agent) postgresOutside(dbs databases) (all []outsidePostgres, err error) {
	var sites []ident.Domain
	for _, db := range dbs.ofKind(api.PostgreSQL).Databases {
		if !slices.Contains(sites, db.Site) {
			sites = append(sites, db.Site)
		}
	}
	if len(sites) == 0 {
		return nil, nil
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	for _, site := range sites {
		user := ident.DeriveSiteUser(site).String()
		acct, known := accts.Users[user]
		if there, err := a.exists(postgresUnitPath(user)); err != nil {
			return nil, err
		} else if there && known {
			all = append(all, dbs.outsideOf(postgresOf{user, acct.UID}, site))
		}
	}
	slices.SortFunc(all, func(x, y outsidePostgres) int { return x.uid - y.uid })
	return all, nil
}

// postgresNetworks are the addresses for which the port of each is open.
func postgresNetworks(all []outsidePostgres) map[int][]netip.Prefix {
	var ports map[int][]netip.Prefix // nil without any, as the file says it
	for _, o := range all {
		if len(o.networks) > 0 {
			if ports == nil {
				ports = map[int][]netip.Prefix{}
			}
			ports[portOf(o.uid)] = o.networks
		}
	}
	return ports
}

// linesNow returns the lines that are in the file.
func (a *Agent) linesNow(user string) (lines []string, err error) {
	data, err := os.ReadFile(a.at(postgresOpen(user)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for line := range strings.Lines(string(data)) {
		if !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines, err
}

// setLines has the PostgreSQL of a site let in by these lines and no others. It goes by them from the next connection on.
func (a *Agent) setLines(ctx context.Context, of postgresOf, lines []string) error {
	user := of.user
	before, err := a.linesNow(user)
	if err != nil || slices.Equal(before, lines) {
		return err
	}
	kind, err := a.unfinished(outsideMarker(user))
	if err != nil {
		return err
	}
	if slices.ContainsFunc(before, func(line string) bool { return !slices.Contains(lines, line) }) {
		kind = markEnd
	} else if kind == "" {
		kind = markReload
	}
	if err := a.mark(outsideMarker(user), kind); err != nil {
		return err
	}
	const head = "# Managed by simple-panel; changes are overwritten. Who gets in from other addresses.\n"
	if err := a.writeFile(file{path: postgresOpen(user), data: []byte(head + strings.Join(lines, "")), mode: 0o640, gid: of.uid}); err != nil {
		return err
	}
	_, err = a.rereadPostgres(ctx, user)
	return err
}

// rereadPostgres has one read its files again, if it runs.
func (a *Agent) rereadPostgres(ctx context.Context, user string) (runs bool, err error) {
	state, err := a.unitState(ctx, postgresUnit(user))
	if err != nil || state.stopped() {
		return false, err
	}
	return true, a.systemctl(ctx, "kill", "--kill-whom=main", "--signal=HUP", postgresUnit(user))
}

// endOfOutside ends the connections from other addresses that PostgreSQL knows, also those of a user that the site has made, and with a
// user that is gone.
const endOfOutside = "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE client_addr IS NOT NULL AND NOT client_addr <<= ANY ('{127.0.0.0/8,::1}'::inet[])"

// eachPostgres does something with each of them, all at once: a site decides how long its own takes, and no other one waits for it. Each
// has postgresPatience for all of its databases together.
func eachPostgres(ctx context.Context, all []outsidePostgres, do func(context.Context, outsidePostgres) error) map[string]error {
	ctx, cancel := context.WithTimeout(ctx, postgresPatience)
	defer cancel()
	failed, errs := map[string]error{}, make([]error, len(all))
	var each sync.WaitGroup
	for i, o := range all {
		errs[i] = errPostgresSilent // if it does not come to its end
		each.Go(func() { errs[i] = do(ctx, o) })
	}
	each.Wait()
	for i, o := range all {
		failed[o.user] = errs[i]
	}
	return failed
}

// setAllLines brings the lines to what the record says, or to none if the firewall is not certain. What goes wrong is by the user of the site.
func (a *Agent) setAllLines(ctx context.Context, all []outsidePostgres, on bool) map[string]error {
	failed := map[string]error{}
	for _, o := range all {
		lines := o.lines
		if !on {
			lines = nil
		}
		failed[o.user] = a.setLines(ctx, o.postgresOf, lines)
	}
	return failed
}

// takeLines takes away the lines that the record does not have any more, before the firewall is changed.
func (a *Agent) takeLines(ctx context.Context, all []outsidePostgres) map[string]error {
	failed := map[string]error{}
	for _, o := range all {
		present, err := a.linesNow(o.user)
		if err == nil {
			err = a.setLines(ctx, o.postgresOf, slices.DeleteFunc(present, func(line string) bool { return !slices.Contains(o.lines, line) }))
		}
		failed[o.user] = err
	}
	return failed
}

// finishLines makes sure that each PostgreSQL goes by its lines. If one has gone, since the last time that this came to its end, all
// connections from outside end. Their programs connect again. As long as PostgreSQL does not say that it has read the lines, the marker
// stays: whoever connects meanwhile can still come in by those from before.
func (a *Agent) finishLines(ctx context.Context, all []outsidePostgres) map[string]error {
	return eachPostgres(ctx, all, func(ctx context.Context, o outsidePostgres) error {
		kind, err := a.unfinished(outsideMarker(o.user))
		if err != nil || kind == "" {
			return err
		}
		since := a.now()
		runs, err := a.rereadPostgres(ctx, o.user)
		if err == nil && runs {
			if err = a.awaitLines(ctx, o.postgresOf, since); err == nil && kind == markEnd {
				err = a.endOutsidePostgres(ctx, o.postgresOf)
			}
		}
		if err != nil {
			return err
		}
		return a.remove(markerPath(outsideMarker(o.user)))
	})
}

// awaitLines returns once PostgreSQL has read its files again since then. A signal only asks for that. Each connection goes by what was
// read before it began, and so does the one that asks here.
func (a *Agent) awaitLines(ctx context.Context, of postgresOf, since time.Time) error {
	// Lines with a mistake would leave those from before in force.
	loaded := fmt.Sprintf("SELECT pg_conf_load_time() >= to_timestamp(%d / 1000000.0) AND NOT EXISTS (SELECT FROM pg_hba_file_rules WHERE error IS NOT NULL)", since.UnixMicro())
	for {
		if out, err := a.postgresSQL(ctx, of, dbSetLockWait, loaded); err != nil || out == "t" {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("PostgreSQL has not read its files again yet")
		case <-time.After(lockPoll):
		}
	}
}

const ssProgram = "/usr/bin/ss"

// endOutsidePostgres ends all connections from other addresses. PostgreSQL ends what it is at, but does not list a connection that has not
// said yet who it is, which can take a minute. So the kernel closes all of them as well.
func (a *Agent) endOutsidePostgres(ctx context.Context, of postgresOf) error {
	if _, err := a.postgresSQL(ctx, of, dbSetLockWait, endOfOutside); err != nil {
		return err
	}
	connected := func(how ...string) ([]string, error) {
		res, err := a.run.Run(ctx, sysrun.Cmd{Path: ssProgram, Args: append(how, "--tcp", "--numeric", "--no-header", "state", "established", "state", "close-wait",
			fmt.Sprintf("( sport = :%d ) and not ( dst 127.0.0.0/8 or dst [::1] )", portOf(of.uid)))})
		var peers []string
		for line := range strings.Lines(res.Stdout) {
			if fields := strings.Fields(line); len(fields) > 0 {
				peers = append(peers, fields[len(fields)-1])
			}
		}
		return peers, withStderr(err)
	}
	before, err := connected()
	if err != nil || len(before) == 0 {
		return err
	}
	if _, err := connected("--kill"); err != nil {
		return err
	}
	after, err := connected() // it says nothing if the kernel cannot do that
	if slices.ContainsFunc(after, func(peer string) bool { return slices.Contains(before, peer) }) {
		err = errors.New("the kernel has not closed all connections to PostgreSQL from other addresses")
	}
	return err
}

// withoutRole has the connections of users that are gone, whose rights go on.
const withoutRole = "FROM pg_stat_activity a LEFT JOIN pg_authid r ON r.oid = a.usesysid WHERE a.usesysid IS NOT NULL AND r.oid IS NULL"

// rolesSeen says of which open databases of a site the user for other addresses is as the record says.
type rolesSeen struct {
	right []string
	err   error // PostgreSQL has not said it
}

// seeRoles asks for all open databases of a site at once.
func (a *Agent) seeRoles(ctx context.Context, o outsidePostgres) rolesSeen {
	if len(o.open) == 0 {
		return rolesSeen{}
	}
	var asked []string
	for _, name := range slices.Sorted(maps.Keys(o.open)) {
		asked = append(asked, rightRole(name, o.open[name]))
	}
	out, err := a.postgresSQL(ctx, o.postgresOf, dbSetLockWait, strings.Join(asked, " UNION ALL "))
	return rolesSeen{strings.Fields(out), err}
}

// rolesAtTheLook is what the last look has seen, for whoever must not wait for a site again.
func (a *Agent) rolesAtTheLook(o outsidePostgres) rolesSeen {
	a.mu.Lock()
	defer a.mu.Unlock()
	if seen, ok := a.outsideRoles[o.user]; ok {
		return seen
	}
	return rolesSeen{err: errPostgresSilent}
}

// rightRole returns the name of a database if the user for other addresses is as the record says, and nobody is connected with one from
// before.
func rightRole(name string, db database) string {
	setting, member, rows := "ARRAY["+pgString("{role="+db.User.String()+"}")+"]", db.User.String(), "NOT r.rolbypassrls"
	if db.Remote.ReadOnly {
		setting, member, rows = "NULL", "pg_read_all_data", "r.rolbypassrls"
	}
	return fmt.Sprintf("SELECT d.datname FROM pg_authid r JOIN pg_database d ON d.datname = %s WHERE r.rolname = %s AND r.rolcanlogin AND r.rolpassword = %s AND %s"+
		" AND has_database_privilege(r.oid, d.oid, 'CONNECT') AND (SELECT array_agg(setconfig::text) FROM pg_db_role_setting WHERE setrole = r.oid) IS NOT DISTINCT FROM %s"+
		" AND (SELECT array_agg(pg_get_userbyid(roleid)::text) FROM pg_auth_members WHERE member = r.oid) = ARRAY[%s] AND NOT EXISTS (SELECT %s)",
		pgString(name), pgString(api.RemoteUser(name)), pgString(db.Remote.Hash), rows, setting, pgString(member), withoutRole)
}

// bringRemoteRole makes the user for other addresses what the record says. If he is not, he is made anew, and who was connected with
// the one before goes: of that one nothing is left in the database, neither what he owned nor a right that somebody has given him.
func (a *Agent) bringRemoteRole(ctx context.Context, of postgresOf, name string, db database) error {
	if right, err := a.postgresSQL(ctx, of, dbSetLockWait, rightRole(name, db)); err != nil || right == name {
		return err
	}
	remote, owner := pgName(api.RemoteUser(name)), pgName(db.User.String())
	there, err := a.hasRemoteRole(ctx, of, name)
	if err != nil {
		return err
	}
	statements := []string{"BEGIN"}
	if there {
		statements = append(statements, "REASSIGN OWNED BY "+remote+" TO "+owner, "DROP OWNED BY "+remote, "DROP ROLE "+remote)
	}
	statements = append(statements, "CREATE ROLE "+remote+" LOGIN PASSWORD "+pgString(db.Remote.Hash), "GRANT CONNECT ON DATABASE "+pgName(name)+" TO "+remote)
	if db.Remote.ReadOnly { // without the second one, a table with rules for its rows would look empty to him
		statements = append(statements, "GRANT pg_read_all_data TO "+remote, "ALTER ROLE "+remote+" BYPASSRLS")
	} else {
		statements = append(statements, "GRANT "+owner+" TO "+remote+" WITH INHERIT FALSE, SET TRUE", "ALTER ROLE "+remote+" SET role = "+pgString(db.User.String()))
	}
	statements = append(statements, "COMMIT",
		"SELECT count(pg_terminate_backend(a.pid)) "+withoutRole)
	if _, err = a.postgresSQLIn(ctx, of, name, dbSetLockWait, statements...); err != nil || !there {
		return err
	}
	return a.endOutsidePostgres(ctx, of) // one that is just signing in can have shown the password from before
}

func (a *Agent) hasRemoteRole(ctx context.Context, of postgresOf, name string) (bool, error) {
	out, err := a.postgresSQL(ctx, of, dbSetLockWait, "SELECT count(*) FROM pg_roles WHERE rolname = "+pgString(api.RemoteUser(name)))
	return out != "0", err
}

// lookAtPostgres is the part of each look that asks the PostgreSQL of each site: whether the users for other addresses are as the record
// says, which they are not after a restore of their database, for example. It also has each of them listen only for this server again that
// has no open database any more. A site that does not answer holds up no other one.
func (a *Agent) lookAtPostgres(ctx context.Context, dbs databases) error {
	all, err := a.postgresOutside(dbs)
	if err != nil || len(all) == 0 {
		return err
	}
	open := slices.DeleteFunc(slices.Clone(all), func(o outsidePostgres) bool { return len(o.open) == 0 })
	var lock sync.Mutex
	seen := map[string]rolesSeen{}
	note := func(o outsidePostgres, roles rolesSeen) {
		lock.Lock()
		defer lock.Unlock()
		seen[o.user] = roles
	}
	eachPostgres(ctx, open, func(ctx context.Context, o outsidePostgres) error {
		note(o, a.seeRoles(ctx, o))
		return nil
	})
	wrong := slices.DeleteFunc(open, func(o outsidePostgres) bool {
		roles, known := seen[o.user]
		return !known || roles.err != nil || len(roles.right) == len(o.open)
	})
	var failed error
	if len(wrong) > 0 {
		failed = a.repairRoles(ctx, wrong, note)
	}
	a.mu.Lock()
	a.outsideRoles = seen
	a.mu.Unlock()
	return errors.Join(failed, a.listenForNobody(ctx, all))
}

// repairRoles makes the users for other addresses anew that are wrong, by the record of now.
func (a *Agent) repairRoles(ctx context.Context, wrong []outsidePostgres, note func(outsidePostgres, rolesSeen)) error {
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return err
	}
	defer release()
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	failed := eachPostgres(ctx, wrong, func(ctx context.Context, o outsidePostgres) (failed error) {
		if a.checkSite(ctx, o.site) != nil {
			return nil //nolint:nilerr // it is being restored, for example, and a later look does it
		}
		now := dbs.outsideOf(o.postgresOf, o.site)
		for _, name := range slices.Sorted(maps.Keys(now.open)) {
			failed = errors.Join(failed, a.bringRemoteRole(ctx, o.postgresOf, name, now.open[name]))
		}
		note(o, a.seeRoles(ctx, now))
		return failed
	})
	return settled{sites: failed}.all()
}

// listenForNobody restarts each PostgreSQL that still listens for others although none of its databases is open any more, such as after one
// was deleted or was closed during a backup. As long as something is at work on the site, it is left for a later look.
func (a *Agent) listenForNobody(ctx context.Context, all []outsidePostgres) (failed error) {
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return err
	}
	for _, o := range all {
		if len(o.open) > 0 || !listensOutside(listeners, portOf(o.uid), "postgres") {
			continue
		}
		failed = errors.Join(failed, func() error {
			release, err := a.acquireWithin(ctx, siteLock(o.site), lockPoll)
			if errors.Is(err, context.DeadlineExceeded) {
				return nil // a later look does it
			} else if err != nil {
				return err
			}
			defer release()
			if release, err = a.acquireWithin(ctx, changeLock, changeLockWait); err != nil {
				return err
			}
			defer release()
			spec, uid, err := a.createdSite(o.site)
			if err != nil {
				return err
			}
			files, err := a.postgresFiles(spec, uid) // by the record of now
			if err != nil {
				return err
			}
			if due, err := a.stalePostgres(files); err != nil || !due { // the owner can have it listen as well
				return err
			}
			_, err = a.settlePostgres(ctx, spec, uid, postgresPatience)
			return err
		}())
	}
	return failed
}

// changePostgresRemote is changeRemote for PostgreSQL. turn: no backup and no restore of the site is at work, which a restart would
// spoil, and none begins.
func (a *Agent) changePostgresRemote(ctx context.Context, req api.DBRemote, p rpc.Progress) (struct{}, error) {
	release, err := a.acquireWithin(ctx, siteLock(req.Site), lockPoll)
	turn := err == nil
	if turn {
		defer release()
	} else if !errors.Is(err, context.DeadlineExceeded) {
		return struct{}{}, err
	}
	return exclusively(a, func(ctx context.Context, req api.DBRemote, p rpc.Progress) (struct{}, error) {
		return struct{}{}, a.setPostgresRemote(ctx, req, turn, p)
	})(ctx, req, p)
}

// setPostgresRemote is setRemote for PostgreSQL.
func (a *Agent) setPostgresRemote(ctx context.Context, req api.DBRemote, turn bool, p rpc.Progress) error {
	dbs, db, err := a.checkedRemote(ctx, req)
	if err != nil || req.Off && db.Remote == nil {
		return err
	}
	spec, uid, err := a.createdSite(req.Site)
	if err != nil {
		return err
	}
	name, of := req.Name.String(), postgresOf{spec.User.String(), uid}
	dbs.Databases[name] = db.openTo(req.From, req.ReadOnly || req.Off && db.Remote.ReadOnly)
	outside := dbs.outsideOf(of, req.Site)
	listens, err := a.listensAt(portOf(uid), "postgres")
	if err != nil && !req.Off {
		return err
	}
	listens = listens || err != nil // closing goes on in any case
	restart := listens != (len(outside.networks) > 0)
	if !req.Off {
		if err := checkOpenNetworks(outside.networks); err != nil {
			return err
		}
		switch {
		case restart && !req.Restart:
			return rpc.Conflict("PostgreSQL of this site has to be restarted for this, which nobody has confirmed, so nothing was changed; load the page again")
		case restart && !turn:
			return rpc.Conflict("PostgreSQL of this site has to be restarted for this, and a backup, a restore or another change of the site is at work, so nothing was changed. Try again once that has ended")
		}
	}
	if err := a.saveDatabases(dbs); err != nil {
		return rpc.Failed("the panel cannot write its record of the databases, so nothing was changed", err)
	}
	settle := func() error { return a.settleAll(ctx, p).ofSite(of.user) }
	unfinished := func(err error) error {
		return rpc.Failed("not all of this is done yet, and the panel tries again within a minute: "+why(err), err)
	}
	if req.Off {
		p("Closing the database " + name + " for other addresses")
		err := settle()
		if restart && turn { // or the next look at the files does it
			p("Restarting PostgreSQL of this site, which listens only for this server again")
			if _, again := a.settlePostgres(ctx, spec, uid, postgresPatience); again != nil {
				err = errors.Join(err, again)
			} else if err != nil { // such as one that does not answer. Nobody is connected any more now
				err = settle()
			}
		}
		if err != nil {
			return unfinished(err)
		}
		return nil
	}
	if restart {
		p("Restarting PostgreSQL of this site. It is away for a moment")
		if err := a.openPostgres(ctx, spec, uid); err != nil {
			p("Taking everything back")
			dbs.Databases[name] = db.openTo(nil, req.ReadOnly)
			back := a.saveDatabases(dbs)
			if back == nil {
				_, back = a.settlePostgres(ctx, spec, uid, postgresPatience)
			}
			if back != nil {
				return rpc.Failed("the database was not opened: "+why(err)+". It is not certain that PostgreSQL of this site runs as before: "+why(back), errors.Join(err, back))
			}
			return rpc.Failed("the database was not opened: "+why(err)+". PostgreSQL of this site runs as before", err)
		}
	}
	p("Opening the database " + name + " only to the addresses that were asked for")
	if err := errors.Join(a.bringRemoteRole(ctx, of, name, dbs.Databases[name]), settle()); err != nil {
		return unfinished(err)
	}
	return nil
}

// openPostgres restarts the one of a site, whose files say that it listens for others, and looks whether it does.
func (a *Agent) openPostgres(ctx context.Context, spec api.SiteSpec, uid int) error {
	ready, err := a.settlePostgres(ctx, spec, uid, postgresPatience)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("PostgreSQL of this site has not come back in time")
	}
	listens, err := a.listensAt(portOf(uid), "postgres")
	if err == nil && !listens {
		err = fmt.Errorf("it listens only for this server nevertheless. %s may have a line with listen_addresses, or another program has port %d at another address", postgresOwn, portOf(uid))
	}
	return err
}

// listensAt reports whether a program listens at a port for other addresses.
func (a *Agent) listensAt(port int, program string) (bool, error) {
	listeners, err := sshd.Listeners(a.at("/"))
	if err != nil {
		return false, rpc.Failed(fmt.Sprintf("it cannot be told who listens at port %d, so nothing was changed", port), err)
	}
	return listensOutside(listeners, port, program), nil
}

func listensOutside(listeners []sshd.Listener, port int, program string) bool {
	return slices.ContainsFunc(listeners, func(l sshd.Listener) bool { return l.Port == port && l.Program == program && !l.Local() })
}

// remoteSilent is a trouble that only noteTroubles and the list know: PostgreSQL does not say how the user for other addresses is.
const remoteSilent = "silent"

// postgresTroubles is the part of remoteTroubles about PostgreSQL.
func (a *Agent) postgresTroubles(ctx context.Context, dbs databases, roles func(outsidePostgres) rolesSeen, of map[string]string) {
	dbs = dbs.ofKind(api.PostgreSQL)
	sites := map[ident.Domain]bool{}
	for _, db := range dbs.Databases {
		sites[db.Site] = sites[db.Site] || db.Remote != nil
	}
	for site, some := range sites {
		if !some {
			continue
		}
		trouble := a.postgresTrouble(ctx, dbs, site, roles)
		for _, name := range dbs.of(site) {
			if db := dbs.Databases[name]; db.Remote != nil {
				of[name] = trouble(name, db)
			}
		}
	}
}

// postgresTrouble asks what is the same for all databases of a site only once, and returns what says it about each.
func (a *Agent) postgresTrouble(ctx context.Context, dbs databases, site ident.Domain, roles func(outsidePostgres) rolesSeen) func(name string, db database) string {
	unknown := func(err error) func(string, database) string {
		slog.Warn("cannot tell how the databases of a site are for other addresses", "site", site.String(), "error", err)
		return func(string, database) string { return api.RemoteUnknown }
	}
	spec, uid, err := a.createdSite(site)
	if err != nil {
		return unknown(err)
	}
	o := dbs.outsideOf(postgresOf{spec.User.String(), uid}, site)
	present, err := a.linesNow(o.user)
	kind, markErr := a.unfinished(outsideMarker(o.user))
	if err = errors.Join(err, markErr); err != nil {
		return unknown(err)
	}
	all, seen := "", rolesSeen{}
	if len(o.open) > 0 {
		all = a.whyNobody(ctx, portOf(uid), o.networks, func() (bool, error) { return a.listensAt(portOf(uid), "postgres") })
	}
	shut := slices.Contains([]string{api.RemoteNoFirewall, api.RemoteNoRule, api.RemoteNotListening}, all) // that says more
	if len(o.open) > 0 && !shut {
		seen = roles(o)
	}
	return func(name string, db database) string {
		switch {
		case !db.Remote.on():
			if kind != "" || slices.ContainsFunc(present, func(line string) bool { return strings.HasPrefix(line, "hostssl "+pgName(name)+" ") }) {
				return api.RemoteUnknown // the record says that it is off, and somebody may still be in
			}
			return ""
		case shut:
			return all
		case seen.err != nil:
			return remoteSilent
		case !slices.Contains(seen.right, name) || kind != "" || !slices.Equal(present, o.lines):
			return api.RemoteLocked
		}
		return forThese(all, db.Remote.From)
	}
}

// postgresCertificate is what a program at another address needs to check the PostgreSQL of a site, or "" if none of its databases is
// open. settlePostgres has restarted it with this file.
func (a *Agent) postgresCertificate(of postgresOf, dbs databases, site ident.Domain) (string, error) {
	if len(dbs.outsideOf(of, site).networks) == 0 {
		return "", nil
	}
	data, err := os.ReadFile(a.at(postgresTLS(of.user)))
	if err != nil {
		return "", err
	}
	return publicPart(data)
}
