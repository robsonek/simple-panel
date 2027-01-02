package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// A site with a database in PostgreSQL has a PostgreSQL of its own, a service that runs as the user of the site, see
// postgresql.service.tmpl. So whatever a site takes of it, such as locks, connections and memory, it takes from itself, and
// there is nothing in it to keep from the site. It comes with the first database and goes with the last one. The programs
// are there once for all sites, see postgresinstall.go.
//
// Its data belong to the site. So root opens nothing of them and follows no link there, and it is asked only by programs with
// the rights of the site, in a sandbox. Each answer can be a lie, which only harms the site itself. The site can stop, fill
// or damage it, so nobody waits for it without a limit, and the rest of the site goes on without it.
//
// It listens at a port that has the number of the user of the site. So the port is its own for ever, as that number is, no
// record has to tell it, and the kernel can compare the two: see portGuard. Nobody has to know it, because the rules for the
// network lead each site from 127.0.0.1:5432 to its own, see network.nft.tmpl.
//
// A site has one if the unit is there, and is to have one if a database in the record is complete. Nothing but the creation
// of a database ever makes empty data: if they are gone, somebody has to say so.

const (
	postgresDir     = configDir + "/postgresql"
	postgresDataDir = stateDir + "/postgresql"
	postgresOwn     = postgresDir + "/own.conf" // the settings of the owner

	postgresPrograms = "/usr/lib/postgresql/" + apt.PostgreSQLMajor
	prlimit          = "/usr/bin/prlimit"

	// postgresPort is where every site finds its own.
	postgresPort = 5432

	// postgresGroup is the group of all these services and of nothing else. Its number is one that no site gets.
	postgresGroup = "simple-panel-db"
	postgresID    = maxUID

	// What is behind the name of the directory of the data while they are made, and once they are to go.
	postgresNew, postgresGone = ".new", ".gone"

	// postgresAnswer is how much an answer can have. postgresMemory is what a program that asks can have.
	postgresAnswer = 1 << 20
	postgresMemory = 384 << 20
)

// Replaced by tests.
var (
	// postgresPatience is how long everything about one may take while changeLock is held.
	postgresPatience = 5 * time.Second
	// postgresMakes is how long somebody waits until the data of a new one are made, which goes on without him.
	postgresMakes = 4 * time.Second
)

// postgresMaking is how long it may take to make them, on the slowest disk.
const postgresMaking = 10 * time.Minute

func postgresUnit(user string) string     { return "sp-postgresql-" + user + ".service" }
func postgresUnitPath(user string) string { return filepath.Join(unitDir, postgresUnit(user)) }
func postgresData(user string) string     { return filepath.Join(postgresDataDir, user) }
func postgresConf(user string) string     { return filepath.Join(postgresDir, user+".conf") }
func postgresHBA(user string) string      { return filepath.Join(postgresDir, user+".hba") }
func postgresIdent(user string) string    { return filepath.Join(postgresDir, user+".ident") }
func postgresSlice(user string) string {
	return filepath.Join(unitDir, sliceName(user)+".d", "simple-panel-postgresql.conf")
}

// postgresBefore is a drop-in for all programs of the site, also those to come: they start after PostgreSQL, and when the
// server goes down, it stays until they have ended.
func postgresBefore(user string) string {
	return filepath.Join(unitDir, "sp-program-"+user+"-.service.d", "simple-panel-postgresql.conf")
}

// portOf is the port at which the PostgreSQL of a site listens.
func portOf(uid int) int { return uid }

// postgresMarker is that of a change of its files. No domain has a colon.
func postgresMarker(user string) string { return "postgresql:" + user }

// makingPostgres is held while its data are made, and while they go.
func makingPostgres(user string) string { return "/run/simple-panel-postgresql-" + user + ".lock" }

// whoHasPostgres returns what reports whether a site has one, or is to have one. If the record of the databases cannot be
// read, the units alone say it: what is wrong with the record is said elsewhere, and nobody is to lose his PostgreSQL over it.
func (a *Agent) whoHasPostgres() func(api.SiteSpec) (bool, error) {
	wanted := map[ident.Domain]bool{}
	if dbs, err := a.loadDatabases(); err == nil {
		for _, db := range dbs.ofKind(api.PostgreSQL).Databases {
			wanted[db.Site] = wanted[db.Site] || db.Complete
		}
	}
	return func(spec api.SiteSpec) (bool, error) {
		if wanted[spec.Domain] {
			return true, nil
		}
		return a.exists(postgresUnitPath(spec.User.String()))
	}
}

func (a *Agent) hasPostgres(spec api.SiteSpec) (bool, error) { return a.whoHasPostgres()(spec) }

// hasPostgresData does not go into the directory by a link, because its name belongs to root, and opens nothing.
func (a *Agent) hasPostgresData(user string) (bool, error) {
	return a.exists(filepath.Join(postgresData(user), "PG_VERSION"))
}

type postgresTemplate struct {
	Domain                 ident.Domain
	User, Slice            string
	Data, Conf, HBA, Ident string
	Group, Programs, Own   string
	Zone                   string
	Port, BuffersMB        int
	Open, TLS              string // see pgremote.go. TLS is "" unless a database is open to other addresses
	Import                 string // where the data of one really are that a restore fills, see pgrestore.go
}

// postgresTemplateOf is what the files have to say about the one of a site.
func (a *Agent) postgresTemplateOf(spec api.SiteSpec, uid int) postgresTemplate {
	user := spec.User.String()
	zone, _ := a.zone()
	if zone == "" {
		zone = "UTC"
	}
	total, _ := a.memoryMB()
	return postgresTemplate{
		Domain: spec.Domain, User: user, Slice: sliceName(user), Data: postgresData(user), Conf: postgresConf(user), HBA: postgresHBA(user), Ident: postgresIdent(user),
		Group: postgresGroup, Programs: postgresPrograms, Own: postgresOwn, Zone: zone, Port: portOf(uid), BuffersMB: postgresBuffers(total),
		Open: postgresOpen(user),
	}
}

// postgresFiles are all files of the one of a site. The superuser has no password, so nobody is him but the user of the site
// over the socket, which the panel uses as well. If nobody can read the record of the databases, none is open to others.
func (a *Agent) postgresFiles(spec api.SiteSpec, uid int) ([]file, error) {
	user := spec.User.String()
	dbs, err := a.loadDatabases()
	outside := err == nil && len(dbs.outsideOf(postgresOf{user, uid}, spec.Domain).networks) > 0
	data := a.postgresTemplateOf(spec, uid)
	const head = "# Managed by simple-panel; changes are overwritten.\n"
	var files []file
	if outside { // the file stays once the last one is closed, for the next time
		pair, err := a.databaseCertificate(postgresTLS(user))
		if err != nil {
			return nil, err
		}
		data.TLS = postgresTLS(user)
		files = append(files, file{path: data.TLS, data: append([]byte(head+"# This has a private key: show it to nobody.\n"), pair...), mode: 0o600})
	}
	return append(files, []file{
		sliceFile(spec.Domain, user),
		{path: postgresSlice(user), data: render("postgresql.slice", data), mode: 0o644},
		{path: postgresBefore(user), data: []byte(head + "[Unit]\nAfter=" + postgresUnit(user) + "\n"), mode: 0o644},
		{path: postgresConf(user), data: render("postgresql.conf", data), mode: 0o640, gid: postgresID},
		{path: postgresHBA(user), data: []byte(head + "local all postgres peer map=own\nhost all all 127.0.0.1/32 scram-sha-256\ninclude_if_exists " + data.Open + "\n"), mode: 0o640, gid: postgresID},
		{path: postgresIdent(user), data: []byte(head + "own " + user + " postgres\n"), mode: 0o640, gid: postgresID},
		{path: postgresUnitPath(user), data: render("postgresql.service", data), mode: 0o644},
	}...), nil
}

// postgresBuffers is how much of the memory, in MB, each PostgreSQL keeps of its data. It never gives that back, and there is
// one for each site: a sixty-fourth of the memory of the server.
func postgresBuffers(total int) int { return min(128, max(32, total/64/32*32)) }

func (a *Agent) ensurePostgresGroup(ctx context.Context) error {
	return a.changeIDs(ctx, "/etc/group", func(groups map[string]int) (bool, error) {
		id, there := groups[postgresGroup]
		if there && id != postgresID {
			return false, fmt.Errorf("the group %s has the number %d and not %d. If nothing else needs it, remove it: sudo groupdel %[1]s", postgresGroup, id, postgresID)
		}
		return there, nil
	}, "/usr/sbin/groupadd", "--gid", strconv.Itoa(postgresID), postgresGroup)
}

// lostPostgres says that the data of a site are not where they should be.
func lostPostgres(called, user string) error {
	return rpc.Conflict(fmt.Sprintf("The data of PostgreSQL of %s are missing in %s. If they are on another disk, mount it: PostgreSQL goes on with them within some minutes, or at once if you apply the settings of the site again. "+
		"If they are gone for good, delete the databases of this site in PostgreSQL, create them again and restore a backup", called, postgresData(user)))
}

// settlePostgres brings the PostgreSQL of a site to its files, whose data are there, and has it run. ready is false if it is
// not by the end of patience: systemd then goes on with it. Everything can be repeated. The caller has changeLock.
func (a *Agent) settlePostgres(ctx context.Context, spec api.SiteSpec, uid int, patience time.Duration) (ready bool, err error) {
	user, unit := spec.User.String(), postgresUnit(spec.User.String())
	if there, err := a.hasPostgresData(user); err != nil {
		return false, err
	} else if !there {
		return false, instanceTroubleOf(lostPostgres(spec.Name().String(), user))
	}
	if err := a.ensurePostgresGroup(ctx); err != nil {
		return false, err
	}
	files, err := a.postgresFiles(spec, uid)
	if err != nil {
		return false, err
	}
	due, err := a.stalePostgres(files)
	if err != nil {
		return false, err
	}
	verb := "start"
	if err := a.once(postgresMarker(user), due, func() error {
		for dir, mode := range map[string]os.FileMode{postgresDir: 0o711, filepath.Dir(postgresSlice(user)): 0o755, filepath.Dir(postgresBefore(user)): 0o755} {
			if err := a.ensureDir(dir, mode, 0, 0); err != nil {
				return err
			}
		}
		for _, f := range files {
			if err := a.writeDue(f); err != nil {
				return err
			}
		}
		if err := a.reloadSlice(ctx, sliceName(user)); err != nil {
			return err
		}
		// Before it listens: if the kernel gives away numbers like this one, somebody could have it by accident.
		if err := a.reserveOwnPort(portOf(uid)); err != nil {
			return err
		}
		if !a.leadsToPostgres(uid) {
			if err := a.openWithLock(ctx); err != nil {
				return rpc.Failed("the rules for what sites reach in the network do not let "+spec.Name().String()+" reach its PostgreSQL yet", err)
			}
		}
		state, err := a.unitState(ctx, unit)
		if err != nil {
			return err
		}
		if !state.stopped() && !state.failing() { // otherwise it reads its files when it starts
			// The settings of the owner are for all sites, and can have a mistake that none has read yet.
			if err := a.testPostgres(ctx, user, patience); err != nil {
				return instanceTrouble{rpc.Failed("PostgreSQL of "+spec.Name().String()+" goes on with its files from before, because it would not start again: "+strings.TrimSuffix(why(err), "."), err)}
			}
			verb = "restart"
			if ready, err = a.startInstance(ctx, unit, "PostgreSQL", verb, patience); err == nil && ready {
				err = a.remove(markerPath(outsideMarker(user)))
			}
		}
		return err
	}); err != nil {
		return false, err
	}
	if state, err := a.unitState(ctx, unit); err != nil {
		return false, err
	} else if !state.enabled {
		if err := a.systemctl(ctx, "enable", unit); err != nil {
			return false, err
		}
	}
	if verb == "restart" {
		return ready, nil
	}
	return a.startInstance(ctx, unit, "PostgreSQL", verb, patience)
}

// followPostgres is settlePostgres after the settings of a site were applied. Trouble with it is no reason to go without the
// rest of the site.
func (a *Agent) followPostgres(ctx context.Context, spec api.SiteSpec, uid int) error {
	err := a.renewPostgres(ctx, spec, uid)
	if trouble, ok := errors.AsType[instanceTrouble](err); ok {
		slog.Error("the PostgreSQL of a site is not as it should be", "site", spec.Domain.String(), "error", err)
		tell(ctx, "Warning: "+trouble.reported.Message)
		return nil
	}
	return err
}

// errSiteAtWork: a backup, a restore or a change of the site is at work, which a restart of its PostgreSQL would spoil.
var errSiteAtWork = errors.New("something else is at work on the site")

// laterPostgres returns errSiteAtWork if the renewal of its files has to wait. It is for a caller without the lock of the site.
func (a *Agent) laterPostgres(spec api.SiteSpec, uid int) error {
	has, err := a.hasPostgres(spec)
	if err != nil || !has {
		return err
	}
	kind, err := a.unfinished(postgresMarker(spec.User.String()))
	if err != nil {
		return err
	}
	files, err := a.postgresFiles(spec, uid)
	if err != nil {
		return err
	}
	due, err := a.stalePostgres(files)
	if err != nil || !due && kind == "" {
		return err
	}
	if held, err := a.isHeld(siteLock(spec.Domain)); err != nil || !held {
		return err
	}
	return errSiteAtWork
}

func (a *Agent) stalePostgres(files []file) (due bool, err error) {
	for _, f := range files {
		must, err := a.mustWrite(f)
		if err != nil {
			return false, err
		}
		due = due || must
	}
	return due, nil
}

// renewPostgres is followPostgres for a caller who tries it again if there is instanceTrouble.
func (a *Agent) renewPostgres(ctx context.Context, spec api.SiteSpec, uid int) error {
	if has, err := a.hasPostgres(spec); err != nil || !has {
		return err
	}
	ready, err := a.settlePostgres(ctx, spec, uid, postgresPatience)
	if err == nil && !ready {
		tell(ctx, "PostgreSQL is not ready yet. It goes on by itself")
	}
	return err
}

// errStillMade is the error if the data of a new one are not there in time. It can be asked for again.
var errStillMade = rpc.Conflict("PostgreSQL of this site is not ready yet, because this server is busy or slow. It goes on by itself. Ask again in a minute: a new password finishes the database, which is in the list already")

// makePostgresData makes the empty data of a new one. It takes a second, and longer on a slow disk: then the caller, who has
// changeLock, does not wait for the end of it, and asks again later. They get their name only once they are complete, so what
// an attempt has left that was cut off is never taken for them, and nobody has ever had something in it.
func (a *Agent) makePostgresData(ctx context.Context, user string, uid int) error {
	if there, err := a.exists(postgresData(user)); err != nil {
		return err
	} else if there {
		if whole, err := a.hasPostgresData(user); err != nil || whole {
			return err // of a PostgreSQL of this site that the record has forgotten
		}
		return rpc.Conflict("Something else than the data of PostgreSQL is in " + postgresData(user) + ", so nothing was changed. Look at it, move it away and try again")
	}
	if err := a.ensureDir(postgresDataDir, 0o711, 0, 0); err != nil {
		return err
	}
	until := time.After(postgresMakes)
	release, err := a.acquireWithin(ctx, makingPostgres(user), postgresMakes)
	if errors.Is(err, context.DeadlineExceeded) {
		return errStillMade
	}
	if err != nil {
		return err
	}
	if there, err := a.exists(postgresData(user)); err != nil || there { // made while this has waited
		release()
		return err
	}
	a.mu.Lock()
	if a.postgresFailed == nil {
		a.postgresFailed = map[string]string{}
	}
	before := a.postgresFailed[user]
	a.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		defer release()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postgresMaking)
		defer cancel()
		err := a.initPostgres(ctx, user, uid)
		a.mu.Lock()
		if a.postgresFailed[user] = ""; err != nil {
			slog.Error("the data of a PostgreSQL could not be made", "user", user, "error", err)
			a.postgresFailed[user] = why(err)
		}
		a.mu.Unlock()
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-until:
	case <-ctx.Done():
	}
	if before != "" { // it has come after the answer, so nobody has read it
		return rpc.Failed("PostgreSQL of this site could not be made with the last attempt: "+strings.TrimSuffix(before, ".")+". Another one is under way. Ask for a new password in a minute, which finishes the database", nil)
	}
	return errStillMade
}

// initdb is the command that makes empty data.
func initdb(data string) []string {
	return []string{postgresPrograms + "/bin/initdb", "--pgdata=" + data, "--username=postgres", "--auth=reject", "--encoding=UTF8", "--locale=C.UTF-8", "--locale-provider=icu", "--icu-locale=und", "--data-checksums", "--no-instructions"}
}

// initPostgres is makePostgresData for whoever has makingPostgres.
func (a *Agent) initPostgres(ctx context.Context, user string, uid int) error {
	data := postgresData(user) + postgresNew
	if err := a.removeTree(ctx, data); err != nil {
		return err
	}
	if err := a.ensureDir(data, 0o700, uid, uid); err != nil {
		return err
	}
	command := initdb(data)
	if _, err := a.run.Run(ctx, sysrun.Cmd{Path: command[0], As: &sysrun.Cred{UID: uint32(uid), GID: uint32(uid)}, Args: command[1:]}); err != nil {
		return withStderr(err)
	}
	return os.Rename(a.at(data), a.at(postgresData(user)))
}

// reserveOwnPort keeps the kernel from giving a port to somebody who asks for any.
func (a *Agent) reserveOwnPort(port int) error {
	if first, last, err := a.localRange(); err != nil || port < first || port > last {
		return err
	}
	return a.reserve(port)
}

// removePostgres deletes the one of a site with all that is in it. It is not an error if there is nothing of it.
func (a *Agent) removePostgres(ctx context.Context, user string) error {
	unit, data := postgresUnit(user), postgresData(user)
	files := []string{postgresUnitPath(user), postgresConf(user), postgresHBA(user), postgresIdent(user), postgresOpen(user), postgresTLS(user), markerPath(postgresMarker(user)), markerPath(outsideMarker(user))}
	dropIns := []string{postgresSlice(user), postgresBefore(user)}
	some, err := a.isHeld(makingPostgres(user))
	if err != nil {
		return err
	}
	for _, path := range append([]string{data, data + postgresNew, data + postgresGone}, append(files, dropIns...)...) {
		there, err := a.exists(path)
		if err != nil {
			return err
		}
		some = some || there
	}
	if !some {
		return nil
	}
	release, err := a.acquireWithin(ctx, makingPostgres(user), postgresPatience)
	if err != nil {
		return rpc.Failed("PostgreSQL of this site is being made right now. Try again in a minute", err)
	}
	defer release()
	if there, err := a.exists(postgresUnitPath(user)); err != nil {
		return err
	} else if there {
		// Its data go with it, so it need not write what it has, for as long as the site likes.
		err := a.systemctl(ctx, "stop", "--no-block", unit)
		if err == nil {
			err = a.systemctl(ctx, "kill", "--kill-whom=all", "--signal=KILL", unit)
		}
		if err != nil {
			slog.Debug("a PostgreSQL is stopped in the usual way", "unit", unit, "error", err) // one that does not run cannot be killed
		}
		for _, verb := range []string{"stop", "disable"} {
			if err := a.systemctl(ctx, verb, unit); err != nil {
				return err
			}
		}
	}
	// In one step, so that nothing ever starts with half of them.
	if there, err := a.exists(data); err != nil {
		return err
	} else if there {
		if err := a.removeTree(ctx, data+postgresGone); err != nil {
			return err
		}
		if err := os.Rename(a.at(data), a.at(data+postgresGone)); err != nil {
			return err
		}
	}
	for _, path := range files {
		if err := a.remove(path); err != nil {
			return err
		}
	}
	for _, path := range dropIns {
		if err := a.removeDropIn(path); err != nil {
			return err
		}
	}
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := a.resetFailed(ctx, unit); err != nil {
		slog.Debug("nothing to reset", "unit", unit, "error", err)
	}
	a.networkChanged()
	return errors.Join(a.removeTree(ctx, data+postgresGone), a.removeTree(ctx, data+postgresNew))
}

// postgresTurn is before a restart of one for a new version of its program: it would start again, and no backup or restore of
// the site uses it until release is called. busy: one does.
func (a *Agent) postgresTurn(ctx context.Context, unit string) (release func(), busy bool, err error) {
	user := strings.TrimSuffix(strings.TrimPrefix(unit, "sp-postgresql-"), ".service")
	release, err = a.acquireWithin(ctx, lockOfUser(user), lockPoll)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := a.testPostgres(ctx, user, checkLimit); err != nil {
		release()
		return nil, false, err
	}
	return release, false, nil
}

// testPostgres has the installed PostgreSQL load its libraries and read the settings of a site, which has a part of them.
func (a *Agent) testPostgres(ctx context.Context, user string, limit time.Duration) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	acct, ok := accts.Users[user]
	if !ok {
		return errors.New("there is no site with the user " + user)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	_, err = a.run.Run(ctx, sysrun.Cmd{Path: postgresPrograms + "/bin/postgres", As: &sysrun.Cred{UID: uint32(acct.UID), GID: postgresID},
		Args: []string{"-C", "port", "-D", postgresData(user), "-c", "config_file=" + postgresConf(user)}})
	return withStderr(err)
}

// postgresDrift adds how the one of a site differs from what it should be.
func (a *Agent) postgresDrift(ctx context.Context, spec api.SiteSpec, uid int, add func(string, error) error) error {
	if has, err := a.hasPostgres(spec); err != nil || !has {
		return err
	}
	user := spec.User.String()
	if there, err := a.hasPostgresData(user); err != nil {
		return err
	} else if !there {
		add("the data of PostgreSQL are missing in "+postgresData(user), nil)
		return nil
	}
	files, err := a.postgresFiles(spec, uid)
	if err != nil {
		return err
	}
	for _, f := range files {
		if runsPHP(spec) && f.path == slicePath(user) {
			continue // checked with the other files of PHP
		}
		if err := add(a.check(f)); err != nil {
			return err
		}
	}
	if kind, err := a.unfinished(postgresMarker(user)); err != nil {
		return err
	} else if kind != "" {
		add("the last change of PostgreSQL was interrupted", nil)
	}
	state, err := a.unitState(ctx, postgresUnit(user))
	if err != nil {
		return err
	}
	switch {
	case state.failing():
		add(postgresUnit(user)+" keeps failing", nil)
	case state.stopped() || !state.enabled:
		add(postgresUnit(user)+" is not running", nil)
	}
	return nil
}

// postgresError is the answer to a statement that it refuses. Its words are left out: they can be anything.
type postgresError struct{ state string } // SQLSTATE

func (e postgresError) Error() string { return "PostgreSQL refuses a statement: " + e.state }

// errPostgresSilent: nobody knows what it would have said.
var errPostgresSilent = errors.New("PostgreSQL does not answer")

var sqlState = regexp.MustCompile(`(?m)^(?:psql:[^ ]* )?(?:ERROR|FATAL|PANIC):\s+([0-9A-Z]{5})$`)

// postgresOf is the PostgreSQL of a site for whoever asks it something.
type postgresOf struct {
	user string
	uid  int
}

// postgresSQL runs statements as the superuser, in the database "postgres". Each has limit to end, also if it waits for a
// lock. It returns the rows, with "|" between the columns.
func (a *Agent) postgresSQL(ctx context.Context, of postgresOf, limit time.Duration, statements ...string) (string, error) {
	return a.postgresSQLIn(ctx, of, "postgres", limit, statements...)
}

// postgresSQLIn is postgresSQL in another database.
func (a *Agent) postgresSQLIn(ctx context.Context, of postgresOf, database string, limit time.Duration, statements ...string) (string, error) {
	return a.psql(ctx, besidePostgres(of, psqlAt(postgresData(of.user), of.uid, database)...), limit, statements...)
}

// psqlAt is the program that postgresSQL runs, for one whose socket is in this directory.
func psqlAt(dir string, uid int, database string) []string {
	return slices.Concat([]string{postgresPrograms + "/bin/psql", "--no-psqlrc", "--quiet", "--no-align", "--tuples-only", "--set=ON_ERROR_STOP=1", "--set=VERBOSITY=sqlstate", "--file=-"}, connectionOf(dir, uid, "postgres", database))
}

// psql has a call of psqlAt run statements, see postgresSQL.
func (a *Agent) psql(ctx context.Context, cmd sysrun.Cmd, limit time.Duration, statements ...string) (string, error) {
	// PostgreSQL ends a statement itself. This is for one that does not get there.
	ctx, cancel := context.WithTimeout(ctx, limit*time.Duration(len(statements))+postgresPatience)
	defer cancel()
	cmd.Env = []string{"PGCONNECT_TIMEOUT=5", fmt.Sprintf("PGOPTIONS=-c statement_timeout=%[1]d -c lock_timeout=%[1]d", limit.Milliseconds())}
	cmd.Stdin = strings.NewReader(strings.Join(statements, ";\n") + ";\n")
	out := &limitedBuffer{limit: postgresAnswer}
	cmd.Stdout = out
	_, err := a.run.Run(ctx, cmd)
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok {
		if m := sqlState.FindStringSubmatch(exit.Stderr); m != nil {
			return "", postgresError{m[1]}
		}
		return "", errPostgresSilent
	}
	return strings.TrimSuffix(out.content.String(), "\n"), err
}

// besidePostgres is a call of a program that deals with what a site has written. It runs as the user of the site, in a sandbox
// that has nothing but the programs and the directory with the data and the socket.
func besidePostgres(of postgresOf, command ...string) sysrun.Cmd {
	data := postgresData(of.user)
	return sysrun.Cmd{
		Path: bubblewrap, As: &sysrun.Cred{UID: uint32(of.uid), GID: uint32(of.uid)},
		Args: slices.Concat(emptySandbox(), []string{"--unshare-user", "--unshare-net", "--ro-bind", data, data, "--", prlimit, fmt.Sprintf("--data=%d", postgresMemory)}, command),
	}
}
