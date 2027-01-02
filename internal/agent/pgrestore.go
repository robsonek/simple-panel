package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// A restore of databases in PostgreSQL makes a new PostgreSQL next to that of the site, which goes on meanwhile. All
// databases that the site is to have are imported there, and then the two directories with the data change places in one
// step, as those of the files do. The previous one stays until the restore has ended, and undoing is the same step back.
//
// A site is often restored after somebody has broken into it. He can have been the superuser of its PostgreSQL, and left
// anything there: a role with a password, a setting, a function in another database. In a new one is only what the record of
// the panel and the backup know. He can still be in the site while that is filled, and run as the same user, also as the
// superuser of the present PostgreSQL. So it lies in a directory that only root can enter. systemd and bubblewrap get it for
// the service and for the programs that fill it while they are root, and those have a group that nothing of a site has: the
// kernel then keeps every other process of this user out of theirs, which would be a way in through /proc.
//
// Whoever has written a dump can have any statement run with it. So it is read with the rights of the site, in a sandbox, as
// the user of that one database, who is no superuser. What he can do for good outside of it, to his own password and
// settings, is set anew after the import.

const (
	pgRestore = postgresPrograms + "/bin/pg_restore"

	// postgresImports has the data of the new ones, by the user of the site. Only root can enter it. It is on the same file
	// system as those of the sites, with which they change places.
	postgresImports = postgresDataDir + "/.import"
	// importInside is where the service and the programs find them.
	importInside = stateDir + "/import"

	// importStarts is how long its start may take, on the slowest disk, and importWrites writing all to the disk in the end.
	importStarts = 5 * time.Minute
	importWrites = 10 * time.Minute
)

func importData(user string) string { return filepath.Join(postgresImports, user) }

func importUnit(user string) string { return "sp-import-postgresql-" + user + ".service" }

// importFiles are those of the new one while it is filled. It is like that of the site, but listens nowhere, and every role
// is open to the user of the site over its socket.
func (a *Agent) importFiles(spec api.SiteSpec, uid int) []file {
	user := spec.User.String()
	data := a.postgresTemplateOf(spec, uid)
	data.Data, data.Import, data.Group = importInside, importData(user), strconv.Itoa(nobody)
	data.Open = "" // nobody comes from other addresses, so it gets no group of the site either
	data.Conf, data.HBA, data.Ident = postgresConf(user+".import"), postgresHBA(user+".import"), postgresIdent(user+".import")
	return []file{
		{path: data.Conf, data: append(render("postgresql.conf", data), "\nlisten_addresses = ''\n"...), mode: 0o640, gid: nobody},
		{path: data.HBA, data: []byte("local all all peer map=own\n"), mode: 0o640, gid: nobody},
		{path: data.Ident, data: []byte("own " + user + " all\n"), mode: 0o640, gid: nobody},
		{path: filepath.Join(unitDir, importUnit(user)), data: render("postgresql.service", data), mode: 0o644},
	}
}

// besideImport is besidePostgres for the new one of a site. bubblewrap is still root when it gets the directory, and setpriv
// gives that up.
func besideImport(of postgresOf, command ...string) sysrun.Cmd {
	return sysrun.Cmd{Path: bubblewrap, Args: slices.Concat(emptySandbox(), []string{"--unshare-net", "--cap-add", "CAP_SETUID", "--cap-add", "CAP_SETGID",
		"--dir", "/etc", "--dir", "/var", "--dir", "/var/lib", "--dir", stateDir, // or only root could enter them
		"--ro-bind", "/etc/passwd", "/etc/passwd", "--tmpfs", "/tmp", "--bind", importData(of.user), importInside, "--",
		"/usr/bin/setpriv", fmt.Sprintf("--reuid=%d", of.uid), fmt.Sprintf("--regid=%d", nobody), "--clear-groups", "--inh-caps=-all", "--no-new-privs", "--",
		prlimit, fmt.Sprintf("--data=%d", postgresMemory)}, command)}
}

// inImport is postgresSQL for the new one of a site.
func (a *Agent) inImport(ctx context.Context, of postgresOf, limit time.Duration, statements ...string) (string, error) {
	return a.psql(ctx, besideImport(of, psqlAt(importInside, of.uid, "postgres")...), limit, statements...)
}

// startImport makes the new PostgreSQL of a site, and returns once it answers.
func (a *Agent) startImport(ctx context.Context, spec api.SiteSpec, uid int, p rpc.Progress) error {
	user := spec.User.String()
	if err := a.dropImport(ctx, user); err != nil {
		return err
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return fmt.Errorf("another command is changing this server: %w", err)
	}
	err = func() error {
		defer release()
		for _, dir := range []struct {
			path string
			mode os.FileMode
		}{{postgresDir, 0o711}, {postgresDataDir, 0o711}, {postgresImports, 0o700}} {
			if err := a.ensureDir(dir.path, dir.mode, 0, 0); err != nil {
				return err
			}
		}
		for _, f := range a.importFiles(spec, uid) {
			if err := a.writeFile(f); err != nil {
				return err
			}
		}
		return a.systemctl(ctx, "daemon-reload")
	}()
	if err != nil {
		return err
	}
	if err := a.ensureDir(importData(user), 0o700, uid, uid); err != nil {
		return err
	}
	making, cancel := context.WithTimeout(ctx, postgresMaking)
	defer cancel()
	if _, err := a.run.Run(making, besideImport(postgresOf{user, uid}, initdb(importInside)...)); err != nil {
		return withStderr(err)
	}
	ready, err := a.startInstance(ctx, importUnit(user), "The new PostgreSQL", "start", importStarts)
	if err == nil && !ready {
		err = errors.New("the new PostgreSQL does not start in time")
	}
	return err
}

// dropImport deletes what a restore has next to the PostgreSQL of a site: the new one, or the one from before.
func (a *Agent) dropImport(ctx context.Context, user string) error {
	unit := filepath.Join(unitDir, importUnit(user))
	if there, err := a.exists(unit); err != nil {
		return err
	} else if there {
		if err := a.systemctl(ctx, "stop", importUnit(user)); err != nil {
			return err
		}
		if err := a.remove(unit); err != nil {
			return err
		}
		if err := a.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	for _, path := range []string{postgresConf(user + ".import"), postgresHBA(user + ".import"), postgresIdent(user + ".import")} {
		if err := a.remove(path); err != nil {
			return err
		}
	}
	if there, err := a.exists(importData(user)); err != nil || !there {
		return err
	}
	return a.removeTree(ctx, importData(user))
}

// fetchPostgres fills a new PostgreSQL with the databases of a backup, and with those that the site has and the backup has
// not. The site goes on as it is. read has somebody read the backup, see fetchAll.
func (a *Agent) fetchPostgres(ctx context.Context, record *siteRecord, j *restoreJournal, read func(func(*repository, snapshot) error) error, p rpc.Progress) error {
	spec, uid, err := a.createdSite(j.Site)
	if err != nil {
		return err
	}
	live := postgresOf{spec.User.String(), uid}
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	if has, err := a.exists(postgresUnitPath(live.user)); err != nil {
		return err
	} else if !has {
		if err := a.canHavePostgres(dbs, j.Site); err != nil {
			return err
		}
	} else if there, err := a.hasPostgresData(live.user); err != nil {
		return err
	} else if !there {
		if err := a.diskOfPostgres(dbs, j.Site); err != nil {
			return err
		}
	}
	wanted, others, err := a.wantedInPostgres(ctx, record, j, p)
	if err != nil {
		return err
	}
	if err := a.saveJournal(j); err != nil {
		return err
	}
	p("Preparing a new PostgreSQL for the site")
	if err := a.startImport(ctx, spec, uid, p); err != nil {
		return err
	}
	var roles []string // all of them first, because rules for rows in one database can name the user of another one
	for _, db := range slices.Concat(wanted, others) {
		roles = append(roles, "CREATE ROLE "+pgName(db.User.String())+" LOGIN")
	}
	if len(roles) > 0 { // the site can have deleted all of them by itself
		if _, err := a.inImport(ctx, live, dbSetLockWait, roles...); err != nil {
			return err
		}
	}

	watched, stop := a.watchSpace(ctx, reserve, postgresDataDir)
	defer stop()
	for _, db := range wanted {
		p("Fetching the database " + db.Name.String())
		if err := read(func(r *repository, snap snapshot) error {
			return spaceError(watched, a.fromSnapshot(watched, r, []string{snap.ID, sandboxDatabases + "/" + databaseDump(db.Kind, db.Name.String())}, func(ctx context.Context, in io.Reader) error {
				return a.importPostgres(ctx, live, &db, in)
			}))
		}); err != nil {
			return fmt.Errorf("the database %s could not be restored: %w", db.Name, err)
		}
		a.setInPostgres(ctx, live, &db, p)
	}
	for _, db := range others {
		p("Taking over the database " + db.Name.String() + " as it is now, because the backup does not have it")
		if err := spaceError(watched, a.takeOver(watched, j.Site, live, &db)); err != nil {
			return fmt.Errorf("the database %s, which the backup does not have, could not be taken over: %w. Repair that first, or delete the database in the panel if it can go", db.Name, err)
		}
		a.setInPostgres(ctx, live, &db, p)
	}

	// None of the programs above can have made one. Whoever finds a way to do that has the whole PostgreSQL of the site.
	if supers, err := a.inImport(ctx, live, dbSetLockWait, "SELECT count(*) FROM pg_roles WHERE rolsuper"); err != nil {
		return err
	} else if supers != "1" {
		return errors.New("the new PostgreSQL has a superuser that the panel has not made, so it is not used")
	}
	// Otherwise its end could take too long, and the first start would have to do that again while the site is stopped.
	if _, err := a.inImport(ctx, live, importWrites, "CHECKPOINT"); err != nil {
		return err
	}
	if err := a.systemctl(ctx, "stop", importUnit(live.user)); err != nil {
		return err
	}
	info, err := os.Lstat(a.at(importData(live.user)))
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: inode unknown", importData(live.user))
	}
	j.NewPostgres = st.Ino
	return a.saveJournal(j)
}

// wantedInPostgres returns the databases of a backup with the passwords that they are to have, and the others that the site
// has. Those of the backup come into the journal.
func (a *Agent) wantedInPostgres(ctx context.Context, record *siteRecord, j *restoreJournal, p rpc.Progress) (wanted, others []databaseRecord, err error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, nil, err
	}
	known := dbs.ofKind(api.PostgreSQL)
	for _, db := range record.Databases {
		if db.Kind != api.PostgreSQL {
			continue
		}
		_, here := known.Databases[db.Name.String()]
		one := &restoredDatabase{Name: db.Name, User: db.User, Kind: db.Kind, Hash: db.Hash, KeepPassword: here && !j.Files}
		if !here {
			one.Created, one.CreatedID = true, rand.Text()
		}
		if one.KeepPassword { // the files stay, whose configuration has it
			if now, err := a.describePostgres(ctx, j.Site, db.Name, db.User); err == nil && !now.strange || errors.Is(err, errDatabaseMissing) && !now.strange {
				db.Hash = now.Hash
			} else if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			} else {
				slog.Warn("the present password of a database is not known", "site", j.Site.String(), "database", db.Name.String(), "error", err)
				p("Warning: PostgreSQL of the site does not tell the present password of " + db.User.String() + ", so he gets the one from the backup. If the application does not use that, choose \"New password\" on the tab Databases")
			}
		}
		j.Databases = append(j.Databases, one)
		wanted = append(wanted, db)
	}
	for _, name := range known.of(j.Site) {
		of := known.Databases[name]
		if !of.Complete || slices.ContainsFunc(wanted, func(db databaseRecord) bool { return db.Name.String() == name }) {
			continue
		}
		parsed, err := ident.ParseDBName(name)
		if err != nil {
			return nil, nil, err
		}
		now, err := a.describePostgres(ctx, j.Site, parsed, of.User)
		if errors.Is(err, errDatabaseMissing) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("the site has the database %s in PostgreSQL, which this backup does not have, and it cannot be taken over: %w. Repair that first, or delete the database in the panel if it can go", name, err)
		}
		others = append(others, now)
	}
	return wanted, others, nil
}

// takeOver imports a database of the site as it is now.
func (a *Agent) takeOver(ctx context.Context, site ident.Domain, of postgresOf, db *databaseRecord) error {
	path := filepath.Join(journalDir(site), databaseDump(db.Kind, db.Name.String()))
	if err := a.dumpPostgres(ctx, site, db, path, reserve); err != nil {
		return err
	}
	f, err := os.Open(a.at(path))
	if err != nil {
		return err
	}
	defer f.Close()
	if err := a.importPostgres(ctx, of, db, f); err != nil {
		return err
	}
	return a.remove(path)
}

// importPostgres makes a database of the new PostgreSQL from a dump. It can be repeated.
func (a *Agent) importPostgres(ctx context.Context, of postgresOf, db *databaseRecord, in io.Reader) error {
	name, user := pgName(db.Name.String()), pgName(db.User.String())
	if _, err := a.inImport(ctx, of, dbDropLockWait, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)",
		"CREATE DATABASE "+name+" OWNER "+user+" TEMPLATE template0", "REVOKE ALL ON DATABASE "+name+" FROM PUBLIC"); err != nil {
		return err
	}
	dump := &dumpReader{in: in, hash: sha256.New()}
	if err := a.loadDump(ctx, of, db, dump); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, dump); err != nil {
		return err
	}
	if dump.size != db.Size || hex.EncodeToString(dump.hash.Sum(nil)) != db.SHA256 {
		return errors.New("the dump in the backup is damaged")
	}
	_, err := a.inImport(ctx, of, dbDropLockWait, "ALTER DATABASE "+name+" RESET ALL", "ALTER ROLE "+user+" RESET ALL", "ALTER ROLE "+user+" IN DATABASE "+name+" RESET ALL",
		"ALTER ROLE "+user+" LOGIN PASSWORD "+pgString(db.Hash))
	return err
}

// loadDump has pg_restore read a dump as the user of its database.
func (a *Agent) loadDump(ctx context.Context, of postgresOf, db *databaseRecord, dump io.Reader) error {
	moved := new(atomic.Int64)
	ctx, cancel := unlessStalled(ctx, moved, importStallLimit)
	defer cancel()
	c := besideImport(of, slices.Concat([]string{pgRestore, "--format=custom", "--no-owner", "--no-privileges", "--exit-on-error"}, connectionOf(importInside, of.uid, db.User.String(), db.Name.String()))...)
	c.Env, c.Stdin = postgresNotices, movingReader{dump, moved}
	_, err := a.run.Run(ctx, c)
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && ctx.Err() == nil {
		// Whoever has written the dump chooses these words, so they are only in the log.
		slog.Warn("a dump was not imported", "database", db.Name.String(), "error", tail(exit.Stderr))
		if strings.Contains(exit.Stderr, "ERROR:") {
			return errors.New("PostgreSQL refuses something in the dump. Its words are in the log of the restore")
		}
		return errors.New("pg_restore cannot read the dump, or PostgreSQL did not answer to the end. Their words are in the log of the restore")
	}
	return err
}

// movingReader notes that something was read.
type movingReader struct {
	io.Reader
	moved *atomic.Int64
}

func (r movingReader) Read(p []byte) (int, error) {
	r.moved.Add(1)
	return r.Reader.Read(p)
}

// setInPostgres gives a database and its user the settings that they had. A site has chosen the texts. They are values and
// never run, and it is the user of the database who sets them: only a name with a dot, which belongs to an extension or to
// the application itself, takes the superuser. FROM CURRENT keeps a list a list. In one transaction, a setting does not count
// for its own change, for example that nothing is to be written. One that is refused is no reason to go without the rest.
func (a *Agent) setInPostgres(ctx context.Context, of postgresOf, db *databaseRecord, p rpc.Progress) {
	name, user := pgName(db.Name.String()), pgName(db.User.String())
	whose := map[string]string{settingOfUser: "ROLE " + user, settingOfDatabase: "DATABASE " + name, settingOfBoth: "ROLE " + user + " IN DATABASE " + name}
	for _, s := range db.Settings {
		statements := []string{"BEGIN", "SELECT set_config(" + pgString(s.Name) + ", " + pgString(s.Value) + ", true) IS NULL",
			"ALTER " + whose[s.Of] + " SET " + strings.ReplaceAll(pgName(s.Name), ".", `"."`) + " FROM CURRENT", "COMMIT"}
		if !strings.Contains(s.Name, ".") {
			statements = append([]string{"SET SESSION AUTHORIZATION " + user}, statements...)
		}
		if _, err := a.inImport(ctx, of, dbSetLockWait, statements...); err != nil {
			slog.Warn("a setting of a database is not restored", "database", db.Name.String(), "setting", s.Name, "error", err)
			p(fmt.Sprintf("Warning: the setting %s, which somebody had made for the database %s or its user, could not be made again", s.Name, db.Name))
		}
	}
}

// isInode reports whether a path is a certain file or directory, and whether there is any.
func (a *Agent) isInode(path string, inode uint64) (is, exists bool, err error) {
	info, err := os.Lstat(a.at(path))
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Ino == inode, true, nil
}

// replacePostgres puts the new PostgreSQL of a site in the place of the present one, if there is one. The site is stopped and
// the caller has changeLock. Its start makes all else that belongs to it.
func (a *Agent) replacePostgres(ctx context.Context, j *restoreJournal) error {
	if j.NewPostgres == 0 {
		return nil
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	for _, db := range j.Databases {
		if db.Kind != api.PostgreSQL {
			continue
		}
		of, ok := dbs.Databases[db.Name.String()]
		switch {
		case ok == db.Created:
			return fmt.Errorf("the database %s was created or deleted since the restore has begun", db.Name)
		case db.Created:
			of = database{Site: j.Site, User: db.User, Kind: db.Kind, ID: db.CreatedID, Complete: true}
		case !db.KeepPassword:
			of.Passwords++ // so a request that names the password from before is refused
		}
		dbs.Databases[db.Name.String()] = of
	}
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	user := ident.DeriveSiteUser(j.Site).String()
	return a.movePostgres(ctx, importData(user), postgresData(user))
}

// movePostgres gives the directory from the name to. What has that name gets the other one. That is on the disk before the
// journal goes on.
func (a *Agent) movePostgres(ctx context.Context, from, to string) error {
	there, err := a.exists(to)
	if err != nil {
		return err
	}
	if there {
		err = a.exchange(from, to)
	} else {
		err = os.Rename(a.at(from), a.at(to))
	}
	if err != nil {
		return err
	}
	_, err = a.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/sync", Args: []string{"--file-system", postgresDataDir}})
	return withStderr(err)
}

// isNewPostgresLive reports whether the PostgreSQL that a restore has made is in the place of that of the site, or still next
// to it. Where both are missing, or only the new one, the disk with them is not there. That says nothing about the restore, so
// whoever asks has to wait: with the disk, all of it comes back as it was.
func (a *Agent) isNewPostgresLive(j *restoreJournal) (bool, error) {
	user := ident.DeriveSiteUser(j.Site).String()
	for _, path := range []string{postgresData(user), importData(user)} {
		if is, _, err := a.isInode(path, j.NewPostgres); err != nil || is {
			return path == postgresData(user) && is, err
		}
	}
	return false, a.withoutPostgresDisk(j.Site)
}

func (a *Agent) withoutPostgresDisk(site ident.Domain) error {
	return rpc.Conflict(fmt.Sprintf("the data of PostgreSQL are not in %s as a restore of %s has left them. If they are on another disk, mount it: the restore is undone by itself then, usually within a minute. "+
		"If they are gone for good, delete the site, and then restore it from a backup. This deletes the site with all that is left of it: %s", postgresDataDir, a.called(site), a.commandFor(deletesSite, site, "--without-backup", "--drop-previous-tables")))
}

// putBackPostgres undoes replacePostgres, however far that has got. It can be repeated. The caller has tried to stop the site.
func (a *Agent) putBackPostgres(ctx context.Context, j *restoreJournal) error {
	if j.NewPostgres == 0 {
		return nil
	}
	user := ident.DeriveSiteUser(j.Site).String()
	live, next := postgresData(user), importData(user)
	is, err := a.isNewPostgresLive(j)
	if err != nil {
		return err
	}
	if is {
		if there, err := a.exists(postgresUnitPath(user)); err != nil {
			return err
		} else if there { // it can still run if the site did not stop
			if err := a.systemctl(ctx, "stop", postgresUnit(user)); err != nil {
				return err
			}
		}
		if before, err := a.exists(next); err != nil {
			return err
		} else if before {
			if err := a.movePostgres(ctx, next, live); err != nil {
				return err
			}
		} else if err := a.movePostgres(ctx, live, next); err != nil {
			return err
		}
	}
	here, err := a.exists(live)
	if err != nil {
		return err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	for _, db := range j.Databases {
		if of, ok := dbs.Databases[db.Name.String()]; db.Kind == api.PostgreSQL && db.Created && ok && j.ownsDatabase(db, of) {
			delete(dbs.Databases, db.Name.String())
		}
	}
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	if here || len(dbs.ofKind(api.PostgreSQL).of(j.Site)) > 0 {
		return nil
	}
	return a.removePostgres(ctx, user) // the site had none
}

// wakePostgres has the PostgreSQL of a stopped site run, and returns once it answers, but after postgresBack at the latest.
func (a *Agent) wakePostgres(ctx context.Context, site ident.Domain) (postgresOf, error) {
	of, err := a.postgresOfSite(site)
	if err != nil {
		return of, err
	}
	ctx, cancel := context.WithTimeout(ctx, postgresBack)
	defer cancel()
	if ready, err := a.startInstance(ctx, postgresUnit(of.user), "PostgreSQL", "start", postgresBack); err != nil {
		return of, err
	} else if !ready {
		return of, errPostgresSilent
	}
	return of, a.awaitPostgres(ctx, site)
}

// replacePasswords gives the users of databases in PostgreSQL the passwords from the backup, whose files have them. All else
// stays. All of them together get the time that one has, because everybody waits for changeLock.
func (a *Agent) replacePasswords(ctx context.Context, j *restoreJournal, p rpc.Progress) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	var all []*restoredDatabase
	var users []string
	for _, db := range j.Databases {
		if db.Kind == api.PostgreSQL && db.PasswordOnly && dbs.Databases[db.Name.String()].Complete {
			all, users = append(all, db), append(users, pgString(db.User.String()))
		}
	}
	if len(all) == 0 {
		return nil
	}
	p("Setting the earlier passwords of the databases in PostgreSQL")
	ctx, cancel := context.WithTimeout(ctx, postgresBack)
	defer cancel()
	of, err := a.wakePostgres(ctx, j.Site)
	if err != nil {
		return err
	}
	out, err := a.postgresSQL(ctx, of, postgresPatience, "SELECT json_object_agg(rolname, coalesce(rolpassword, '')) FROM pg_authid WHERE rolname IN ("+strings.Join(users, ", ")+")")
	if err != nil {
		return err
	}
	hashes := map[string]string{} // without those whose user is gone
	if out != "" && json.Unmarshal([]byte(out), &hashes) != nil {
		return errors.New("PostgreSQL does not say what it has")
	}
	var changed []*restoredDatabase
	for _, db := range all {
		now, there := hashes[db.User.String()]
		if db.OldHash = now; !scramHash.MatchString(now) {
			db.OldHash = ""
		}
		if db.PasswordSet = there && db.changesPassword(); db.PasswordSet {
			changed = append(changed, db)
		}
	}
	if err := a.saveJournal(j); err != nil {
		return err
	}
	return a.setPasswords(ctx, of, changed, func(db *restoredDatabase) string { return db.Hash })
}

// putBackPasswords undoes replacePasswords. A site decides whether its PostgreSQL answers, so nobody waits for that again and
// again with changeLock: it gets one chance, and then lostPassword says what to do.
func (a *Agent) putBackPasswords(ctx context.Context, j *restoreJournal) error {
	var changed []*restoredDatabase
	for _, db := range j.Databases {
		if db.Kind == api.PostgreSQL && db.PasswordSet && db.OldHash != "" {
			changed = append(changed, db)
		}
	}
	if len(changed) == 0 || j.PasswordsBack {
		return nil
	}
	if there, err := a.exists(postgresData(ident.DeriveSiteUser(j.Site).String())); err != nil { // which no site can delete
		return err
	} else if !there {
		return a.withoutPostgresDisk(j.Site)
	}
	limited, cancel := context.WithTimeout(ctx, postgresBack)
	defer cancel()
	of, err := a.wakePostgres(limited, j.Site)
	if err == nil {
		err = a.setPasswords(limited, of, changed, func(db *restoredDatabase) string { return db.OldHash })
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		slog.Error("the previous passwords of databases in PostgreSQL cannot be put back", "site", j.Site.String(), "error", err)
		for _, db := range changed {
			db.OldHash = ""
		}
	}
	j.PasswordsBack = true
	return a.saveJournal(j)
}

// setPasswords gives users the password that hash returns, all of them or nobody.
func (a *Agent) setPasswords(ctx context.Context, of postgresOf, dbs []*restoredDatabase, hash func(*restoredDatabase) string) error {
	if len(dbs) == 0 {
		return nil
	}
	var names []string
	statements := []string{"BEGIN"}
	for _, db := range dbs {
		names = append(names, db.Name.String())
		statements = append(statements, "ALTER ROLE "+pgName(db.User.String())+" PASSWORD "+pgString(hash(db)))
	}
	if err := a.countPasswords(names...); err != nil {
		return err
	}
	_, err := a.postgresSQL(ctx, of, dbDropLockWait, append(statements, "COMMIT")...)
	return err
}

// parkedPostgres returns the directory with the data from before a restore, as long as they are not back, or "".
func (a *Agent) parkedPostgres(j *restoreJournal) (string, error) {
	if j.NewPostgres == 0 || j.Phase != phaseReplacing {
		return "", nil
	}
	if live, err := a.isNewPostgresLive(j); err != nil || !live {
		return "", err
	}
	path := importData(ident.DeriveSiteUser(j.Site).String())
	if there, err := a.exists(path); err != nil || !there {
		return "", err
	}
	return path, nil
}
