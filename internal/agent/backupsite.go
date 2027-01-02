package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	mariadbDump = "/usr/bin/mariadb-dump"

	// PanelDatabase is where the web process keeps its state. Root must not open it:
	// the files that SQLite creates next to it would then keep the web process out.
	PanelDatabase = stateDir + "/panel/panel.db"

	// stallLimit is how long a dump may write nothing. A site can hold a lock on its
	// tables for as long as it likes, which must not stop the backups of others.
	stallLimit = 10 * time.Minute

	collectTimeout = 2 * time.Minute

	checkBackupsEvery = 7 * 24 * time.Hour
	pruneEvery        = 20 * time.Hour // every day, whatever the schedule
	checkTimeout      = 12 * time.Hour

	// recordVersion changes only if another version of the panel could misread a record. From version
	// 1.0 on, backups are read by every later version for as long as somebody keeps them. So never take
	// a field out of siteRecord or of what is in it: readRecord refuses fields that it does not
	// know, and would then tell the owner to update a panel that is too new. And if a rule of
	// validate gets stricter, readRecord has to bring the old value into line first, or the
	// sites that break it cannot be restored any more.
	recordVersion = 1
)

// siteTurn is how long a backup of everything waits for a site that is busy. Replaced by
// tests.
var siteTurn = time.Minute

// siteRecord is /site.json in a snapshot: everything about a site that is not in its
// directory or databases. It has secrets.
type siteRecord struct {
	Version int
	api.SiteRecord
	// Certificates are files of the directory of the site in tlsDir, by name, with
	// their keys.
	Certificates map[string]string
	Databases    []databaseRecord
	// Extensions are those that the PHP of the site has and that not every server has, see
	// extraExtensions. Without any it is left out, as all that a site need not have.
	Extensions []string `json:",omitempty"`
}

type databaseRecord struct {
	Name, User ident.DBName
	Kind       api.DatabaseKind `json:",omitempty"`

	Hash               string // of the password, which is also in the configuration of the application
	Charset, Collation string
	// Of the dump, to recognize an incomplete one.
	Size   int64
	SHA256 string

	// Settings are those that PostgreSQL has of it and of its user. pg_dump leaves them out.
	Settings []postgresSetting `json:",omitempty"`

	id string // in the record of the agent, only while the backup is made
	// strange: its server has a password of another kind, or none, and Hash is one that nobody knows.
	strange bool
}

// certificateNames are the certificates that a backup has. The self-signed one is
// made again.
var certificateNames = []string{"custom.pem", "letsencrypt.pem"}

// databaseDump is the name of the file with a database in a backup.
func databaseDump(kind api.DatabaseKind, name string) string {
	if kind == api.PostgreSQL {
		return name + ".pgdump"
	}
	return name + ".sql"
}

// lostDatabases are the names of databases that their server does not have any more.
type lostDatabases map[api.DatabaseKind][]string

// collectRecord reads the settings of a site, without the databases. missing are those that
// their server has lost, usually because their user has dropped them. That must not keep the
// rest of the site from being saved, nor the site from being deleted or restored.
func (a *Agent) collectRecord(ctx context.Context, domain ident.Domain) (record *siteRecord, found []databaseRecord, missing lostDatabases, err error) {
	release, err := a.acquireWithin(ctx, changeLock, collectTimeout)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("another command is changing this server: %w", err)
	}
	defer release()
	settings, ok, err := a.siteSettings(domain)
	if err == nil && !ok {
		err = rpc.Conflict("the site was not completely created, apply it again first")
	}
	if err != nil {
		return nil, nil, nil, err
	}
	record = &siteRecord{Version: recordVersion, SiteRecord: settings, Certificates: map[string]string{}}
	for _, name := range certificateNames {
		data, err := os.ReadFile(a.at(filepath.Join(tlsDir, domain.String(), name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		record.Certificates[name] = string(data)
	}
	if php := settings.Spec.PHP; php != nil {
		// The backup is of use without them.
		if states, err := a.phpStates(ctx); err != nil {
			slog.Warn("a backup does not say which extensions PHP has", "site", domain.String(), "error", err)
		} else {
			record.Extensions = extraExtensions(states, php.Version)
		}
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, nil, nil, err
	}
	missing = lostDatabases{}
	// The site decides how long its PostgreSQL takes for an answer, and how many databases it has there. So that comes first, and
	// a slow MariaDB does not count for it.
	asking, cancel := context.WithTimeout(ctx, 2*postgresPatience)
	defer cancel()
	for _, name := range slices.Concat(dbs.ofKind(api.PostgreSQL).of(domain), dbs.ofKind(api.MariaDB).of(domain)) {
		kind := dbs.Databases[name].Kind
		if !dbs.Databases[name].Complete {
			continue // nobody has its password yet, so there is nothing in it
		}
		parsed, err := ident.ParseDBName(name)
		if err != nil {
			return nil, nil, nil, err
		}
		var db databaseRecord
		if kind == api.PostgreSQL {
			if db, err = a.describePostgres(asking, domain, parsed, dbs.Databases[name].User); err != nil && asking.Err() != nil && ctx.Err() == nil {
				err = errors.New("PostgreSQL does not answer in time")
			}
		} else {
			db, err = a.describeDatabase(ctx, parsed, dbs.Databases[name].User)
		}
		if errors.Is(err, errDatabaseMissing) {
			missing[kind] = append(missing[kind], name)
			continue
		}
		if err != nil {
			return nil, nil, nil, fmt.Errorf("the database %s: %w", name, err)
		}
		db.id = dbs.Databases[name].ID
		found = append(found, db)
	}
	return record, found, missing, nil
}

// errDatabaseMissing: the server of a database answers, but does not have it.
var errDatabaseMissing = errors.New("its server does not have it any more")

var (
	passwordHashSQL = regexp.MustCompile(`^\*[0-9A-F]{40}$`)
	charsetName     = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

// describeDatabase asks MariaDB. With errDatabaseMissing, its user is still there, and only the hash is known.
func (a *Agent) describeDatabase(ctx context.Context, name, user ident.DBName) (databaseRecord, error) {
	db := databaseRecord{Name: name, User: user}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := a.runSQL(ctx, dbSetLockWait,
		"SELECT default_character_set_name, default_collation_name FROM information_schema.schemata WHERE schema_name = "+sqlString(name.String()),
		"SELECT CONCAT('=', IFNULL(JSON_VALUE(Priv, '$.authentication_string'), '')) FROM mysql.global_priv WHERE Host = 'localhost' AND User = "+sqlString(user.String()))
	if err != nil {
		return db, err
	}
	fields := strings.Fields(out)
	if last := len(fields) - 1; last >= 0 && strings.HasPrefix(fields[last], "=") {
		if fields[last] = fields[last][1:]; !passwordHashSQL.MatchString(fields[last]) {
			// The user has given himself a password of another kind, or none. That must not keep the
			// site from being saved, restored or deleted. In the backup he has one that nobody knows.
			slog.Warn("the user of a database has no password that a backup can keep", "database", name.String())
			fields[last], db.strange = nativeHash(rand.Text()), true
		}
	}
	if len(fields) == 1 && passwordHashSQL.MatchString(fields[0]) {
		db.Hash = fields[0]
		return db, errDatabaseMissing
	}
	if len(fields) != 3 || !charsetName.MatchString(fields[0]) || !charsetName.MatchString(fields[1]) || !passwordHashSQL.MatchString(fields[2]) {
		return db, errors.New("MariaDB does not have it, or its user, as the panel has left it")
	}
	db.Charset, db.Collation, db.Hash = fields[0], fields[1], fields[2]
	return db, nil
}

// dumpWriter counts and hashes a dump on its way to a file and remembers its end.
type dumpWriter struct {
	file  *os.File
	hash  hash.Hash
	size  int64
	end   []byte
	moved *atomic.Int64
}

func (w *dumpWriter) Write(p []byte) (int, error) {
	w.moved.Add(1)
	w.hash.Write(p)
	w.size += int64(len(p))
	w.end = append(w.end, p...)
	w.end = w.end[max(0, len(w.end)-256):]
	return w.file.Write(p)
}

// dumpEnd is how the last line of a complete dump begins.
const dumpEnd = "\n-- Dump completed"

// unlessStalled returns a context that ends when moved stays the same for limit.
func unlessStalled(ctx context.Context, moved *atomic.Int64, limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		for last := int64(-1); ; {
			now := moved.Load()
			if now == last {
				cancel()
				return
			}
			last = now
			select {
			case <-ctx.Done():
				return
			case <-time.After(limit):
			}
		}
	}()
	return ctx, cancel
}

// dumpDatabase writes a dump of a database to a new file of root. It is as the
// database was at one moment.
func (a *Agent) dumpDatabase(ctx context.Context, db *databaseRecord, path string, leaves func(total uint64) uint64, p rpc.Progress) error {
	name := db.Name.String()
	limited, cancel := context.WithTimeout(ctx, stallLimit)
	defer cancel()
	out, err := a.runSQL(limited, dbSetLockWait,
		// Tables that have no transactions need a lock instead.
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = "+sqlString(name)+" AND table_type IN ('BASE TABLE', 'SYSTEM VERSIONED') AND engine <> 'InnoDB'",
		// A view that uses something that is gone cannot be dumped and has no columns.
		// Nobody can use it, so it is left out instead of making every backup fail.
		"SELECT HEX(table_name) FROM information_schema.tables t WHERE table_schema = "+sqlString(name)+" AND table_type = 'VIEW'"+
			" AND NOT EXISTS (SELECT 1 FROM information_schema.columns c WHERE c.table_schema = t.table_schema AND c.table_name = t.table_name)")
	if err != nil {
		return err
	}
	lines := strings.Fields(out)
	if len(lines) == 0 {
		return errors.New("MariaDB does not tell its tables")
	}
	consistent := "--single-transaction"
	if lines[0] != "0" {
		consistent = "--lock-tables"
	}
	args := []string{"--no-defaults", "--protocol=socket", "--default-character-set=utf8mb4", "--max-allowed-packet=1G",
		consistent, "--routines", "--events", "--triggers", "--hex-blob"}
	for _, encoded := range lines[1:] {
		view, err := hex.DecodeString(encoded)
		if err != nil {
			return err
		}
		p(fmt.Sprintf("Leaving out the view %q of %s, which uses something that does not exist", view, name))
		args = append(args, "--ignore-table="+name+"."+string(view))
	}
	return a.writeDump(ctx, db, path, leaves, sysrun.Cmd{Path: mariadbDump, Args: append(args, "--", name)}, dumpEnd)
}

// writeDump runs a program that writes a dump to its output, and puts that into a new file of root. end is what a complete
// one has in its last line, or "" if only the program itself says whether it is.
func (a *Agent) writeDump(ctx context.Context, db *databaseRecord, path string, leaves func(total uint64) uint64, dump sysrun.Cmd, end string) error {
	f, err := os.OpenFile(a.at(path), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	moved := new(atomic.Int64)
	w := &dumpWriter{file: f, hash: sha256.New(), moved: moved}
	dumping, cancel := unlessStalled(ctx, moved, stallLimit)
	defer cancel()
	watched, stop := a.watchSpace(dumping, leaves, backupVarDir)
	defer stop()
	dump.Stdout = w
	_, err = a.run.Run(watched, dump)
	switch {
	case err != nil && ctx.Err() == nil && dumping.Err() != nil:
		return fmt.Errorf("nothing came for %s; does the site hold a lock on a table?", stallLimit)
	case err != nil:
		return spaceError(watched, withStderr(err))
	case w.size == 0 || !strings.Contains(string(w.end), end):
		return errors.New("the dump is not complete")
	}
	db.Size, db.SHA256 = w.size, hex.EncodeToString(w.hash.Sum(nil))
	return f.Close()
}

// stage puts everything of a site that is not in its directory into a directory of
// root, for restic to read. If anything is missing, so is the backup.
// Only the databases in missing are left out, see collectRecord. leaves is what the dumps have
// to leave free.
func (a *Agent) stage(ctx context.Context, domain ident.Domain, dir string, leaves func(total uint64) uint64, p rpc.Progress) (missing lostDatabases, err error) {
	if err := os.RemoveAll(a.at(dir)); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(a.at(filepath.Join(dir, "databases")), 0o700); err != nil {
		return nil, err
	}
	// A site without databases in MariaDB does not have to wait for this lock. Its PostgreSQL has that of the site.
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, err
	}
	if dbs.hasPostgres(domain) {
		if err := a.awaitPostgres(ctx, domain); err != nil { // as long as nobody waits for changeLock
			return nil, fmt.Errorf("the databases in PostgreSQL could not be dumped: %w", err)
		}
	}
	needed := len(dbs.ofKind(api.MariaDB).of(domain)) > 0
	var record *siteRecord
	var databases []databaseRecord
	release := func() {}
	defer func() { release() }()
	for held := false; ; needed = true {
		if needed {
			if release, err = a.useMariaDB(ctx, siteLockWait); err != nil {
				release = func() {}
				return nil, err
			}
			held = true
		}
		if record, databases, missing, err = a.collectRecord(ctx, domain); err != nil {
			return nil, err
		}
		if held || len(missing[api.MariaDB]) == 0 && !slices.ContainsFunc(databases, func(db databaseRecord) bool { return db.Kind == api.MariaDB }) {
			break // and not one that was created since
		}
	}
	// Those in MariaDB first: whoever wants to restart it does not wait for PostgreSQL of a site.
	slices.SortStableFunc(databases, func(a, b databaseRecord) int { return cmp.Compare(a.Kind, b.Kind) })
	for i := range databases {
		db := &databases[i]
		if db.Kind != api.MariaDB {
			release()
			release = func() {}
		}
		path := filepath.Join(dir, "databases", databaseDump(db.Kind, db.Name.String()))
		p("Dumping the database " + db.Name.String())
		// gone reports whether somebody has deleted the database since its name was read.
		// Another site may have one with this name now, whose data is in the dump then. No
		// other database ever gets the same ID, so what is checked after the dump was so all
		// the time.
		gone := func() (bool, error) {
			gone, err := a.databaseGone(domain, db)
			if err == nil && gone {
				p("The database " + db.Name.String() + " was deleted meanwhile, so it is not in the backup")
				err = a.remove(path)
			}
			return gone, err
		}
		dump := a.dumpDatabase
		if db.Kind == api.PostgreSQL {
			dump = func(ctx context.Context, db *databaseRecord, path string, leaves func(uint64) uint64, _ rpc.Progress) error {
				return a.dumpPostgres(ctx, domain, db, path, leaves)
			}
		}
		err := dump(ctx, db, path, leaves, p)
		if err != nil && ctx.Err() == nil {
			// That may be the reason, or somebody has changed a table.
			if gone, err := gone(); err != nil {
				return nil, err
			} else if gone {
				continue
			}
			if err := a.remove(path); err != nil {
				return nil, err
			}
			slog.Warn("a dump failed and is tried again", "site", domain.String(), "database", db.Name.String(), "error", err)
			if db.Kind == api.PostgreSQL {
				if err := a.awaitPostgres(ctx, domain); err != nil {
					return nil, fmt.Errorf("the database %s could not be dumped: %w", db.Name, err)
				}
			}
			err = dump(ctx, db, path, leaves, func(string) {})
		}
		if err != nil {
			return nil, fmt.Errorf("the database %s could not be dumped: %w", db.Name, err)
		}
		if gone, err := gone(); err != nil {
			return nil, err
		} else if gone {
			continue
		}
		record.Databases = append(record.Databases, *db)
	}
	return missing, a.writeJSON(filepath.Join(dir, "site.json"), record)
}

func (a *Agent) databaseGone(domain ident.Domain, db *databaseRecord) (bool, error) {
	dbs, err := a.loadDatabases()
	now, ok := dbs.Databases[db.Name.String()]
	return !ok || now.Site != domain || now.ID != db.id, err
}

// backUpSite makes a snapshot of a site in each repository. The caller has the lock
// of the site. staged is why there is none at all; otherwise failed has the
// repositories where it failed.
func (a *Agent) backUpSite(ctx context.Context, domain ident.Domain, reason string, repos []*repository, p rpc.Progress) (failed map[string]error, staged error) {
	failed = map[string]error{}
	whole, stall, err := a.backupLimits()
	if err != nil {
		return failed, err
	}
	// A disk that is too full for one place need not be so for another. If it is for all,
	// nobody has to dump the databases.
	var roomy []*repository
	leaves := lastReserve
	for _, r := range repos {
		if err := a.roomFor(r); err != nil {
			failed[r.place] = a.recordSiteBackup(r, domain, siteOutcome{err: err}, p)
			continue
		}
		roomy = append(roomy, r)
		if r.remote == nil {
			leaves = r.spareFor()
		}
	}
	if len(roomy) == 0 {
		return failed, nil
	}
	dir := filepath.Join(stagingDir, ident.DeriveSiteUser(domain).String())
	defer os.RemoveAll(a.at(dir))
	began, read := time.Now(), a.now()
	limited, cancel := context.WithTimeout(ctx, whole)
	missing, staged := a.stage(limited, domain, dir, leaves, p)
	if staged != nil && ctx.Err() == nil && limited.Err() != nil {
		staged = &slowError{whole, stall, false}
	}
	cancel()
	if tight, ok := errors.AsType[*noSpace](staged); ok && len(roomy) > 1 {
		// Without the local place, the dumps may take more of the disk.
		var others []*repository
		for _, r := range roomy {
			if r.remote != nil {
				others = append(others, r)
				continue
			}
			failed[r.place] = a.recordSiteBackup(r, domain, siteOutcome{err: tight}, p)
		}
		inOthers, staged := a.backUpSite(ctx, domain, reason, others, p)
		maps.Copy(failed, inOthers)
		return failed, staged
	}
	spent := time.Since(began)
	var tags []string
	if reason != "" {
		tags = append(tags, reasonTag+reason)
	}
	if len(missing) > 0 {
		tags = append(tags, lackingTag)
	}
	name := a.called(domain)
	if name == domain.String() {
		name = ""
	} else {
		tags = append(tags, calledTag+name)
	}
	for _, r := range roomy {
		err := staged
		var saved savedBackup
		if err == nil {
			p("Saving the files, databases and settings in " + r.title())
			saved, err = a.save(ctx, spent, r, domain.String(), tags, []source{
				{siteHome(domain), sandboxFiles},
				{filepath.Join(dir, "databases"), sandboxDatabases},
				{filepath.Join(dir, "site.json"), sandboxRecord},
			}, sandboxFiles+"/"+ident.PanelDir)
		}
		if ctx.Err() != nil {
			return failed, ctx.Err()
		}
		saves := err == nil
		if saves {
			snap := snapshot{ID: saved.ID, Host: domain.String(), Name: name, Time: a.now().UTC(), Size: saved.Size, Reason: reason, Lacking: len(missing) > 0}
			if err := a.addSnapshot(r, snap); err != nil {
				slog.Error("the panel does not show a backup yet", "site", domain.String(), "error", err)
			}
			if err = incomplete(missing, saved.LeftOut); err != nil {
				p("Warning: " + err.Error())
			}
		}
		err = a.recordSiteBackup(r, domain, siteOutcome{err: err, reason: reason, read: read}, p)
		if saves && reason != "" {
			err = nil // before a deletion or a restore it is as good as it can be, and what comes next only needs that
		}
		if err != nil {
			failed[r.place] = err
		}
	}
	return failed, staged
}

// incompleteError is why a backup is no success although it has everything that could be saved.
type incompleteError struct{ text string }

func (e *incompleteError) Error() string { return e.text }

// incomplete says what a backup lacks: databases that their server has lost, and files. It returns nil if it has everything.
func incomplete(databases lostDatabases, files int) error {
	var lacks, lost []string
	for _, kind := range slices.Sorted(maps.Keys(databases)) {
		lost = append(lost, fmt.Sprintf("%s does not have the database %s any more", kind, strings.Join(databases[kind], ", ")))
	}
	if len(lost) > 0 {
		lacks = append(lacks, "Restore the databases of the site from an earlier backup, or delete what can go in the panel, because the new one has everything but that: "+strings.Join(lost, ", and "))
	}
	if files > 0 {
		lacks = append(lacks, fmt.Sprintf("the new backup lacks directories or files whose paths are too long for any program to open: %d", files))
	}
	if len(lacks) == 0 {
		return nil
	}
	return &incompleteError{strings.Join(lacks, "\n")}
}

// unrecorded is what became of a backup that the panel does not get to know. err is why the backup failed, or nil.
type unrecorded struct{ err, why error }

func (e *unrecorded) Error() string {
	text := "what became of it could not be recorded: " + plain(e.why)
	if e.err != nil {
		text = plain(e.err) + "\n" + text
	}
	return text
}

func (e *unrecorded) Unwrap() []error {
	if e.err == nil {
		return []error{e.why}
	}
	return []error{e.err, e.why}
}

// siteOutcome is what became of a backup of a site.
type siteOutcome struct {
	err    error
	reason string
	read   time.Time // when it began to read the site
	busy   bool      // nobody has tried, because something else was at work with the site
}

// recordSiteBackup notes for the panel what became of a backup of a site, and returns why it failed. That is nil also if
// something else was at work with the site and another backup of it is recent enough. If it cannot be noted, the error is
// *unrecorded, and p gets to know it as well.
func (a *Agent) recordSiteBackup(r *repository, domain ident.Domain, outcome siteOutcome, p rpc.Progress) error {
	err, excused := outcome.err, false
	stateErr := a.changePlace(r, func(_ *backupState, place *placeState) error {
		accts, accountsErr := a.loadAccounts() // read under the lock of the state, or it could be that of an earlier site
		if accountsErr != nil {
			return accountsErr
		}
		uid := 0
		if acct := accts.Users[ident.DeriveSiteUser(domain).String()]; acct.Domain == domain {
			uid = acct.UID
		}
		of := place.Sites[domain.String()].of(uid)
		// Compared by when that one has read the site: it can have ended while this one was waiting for it.
		if excused = outcome.busy && a.isRecent(cmp.Or(of.Read, of.LastSuccess)); excused {
			return nil
		}
		_, slow := errors.AsType[*slowError](err)
		saved := a.now()
		of.Error, of.Slow = "", slow
		of.UID = cmp.Or(uid, of.UID)
		_, lacks := errors.AsType[*incompleteError](err)
		if err != nil {
			of.Error = plain(err)
		} else {
			of.LastSuccess = saved
		}
		if err == nil || lacks {
			of.LastSaved, of.Read = saved, outcome.read
			if outcome.reason == api.BackupBeforeDeletion {
				of.LastDeletion = of.LastSaved
			}
		}
		place.Sites[domain.String()] = of
		return nil
	})
	switch {
	case excused:
		return nil
	case stateErr == nil || errors.Is(stateErr, errLate): // the place has gone, and what was in it with it
		return err
	}
	slog.Error("the state of a backup is not recorded", "site", domain.String(), "error", stateErr)
	missed := &unrecorded{err, stateErr}
	p("Warning: the panel does not get to know how the backup of " + a.called(domain) + " went: " + plain(stateErr))
	return missed
}

// isRecent reports whether a backup that has read a site at this time is as good as the one that is due now. A run can
// come to a site a little later than the one before.
func (a *Agent) isRecent(read time.Time) bool {
	hours, err := a.scheduledHours()
	if err != nil {
		hours = defaultHours
	}
	return !read.IsZero() && a.now().Sub(read) < time.Duration(hours+1)*time.Hour
}

// plain is the text of an error for the user.
func plain(err error) string {
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return reported.Message
	}
	return tail(err.Error())
}

// reachable returns those of repos that can be used, and why the others cannot. To find out
// only once saves the 15 minutes that restic tries for every site.
func (a *Agent) reachable(ctx context.Context, repos []*repository) (open []*repository, failed map[string]error) {
	failed = map[string]error{}
	for _, r := range repos {
		if _, err := a.probe(ctx, r); err != nil {
			failed[r.place] = err
			continue
		}
		if err := a.clearLocks(ctx, r); err != nil {
			if locked, ok := errors.AsType[*LockedError](err); ok && locked.exclusive() {
				failed[r.place] = err
				continue
			}
			slog.Warn("old locks of a repository stay", "repository", r.place, "error", err)
		}
		open = append(open, r)
	}
	return open, failed
}

// RunBackup backs up one site now. The reason is one of the constants in package api,
// or "". If something is about to happen to the site, one place is enough.
func (a *Agent) RunBackup(ctx context.Context, domain ident.Domain, reason string, p rpc.Progress) error {
	releasePlaces, err := a.usePlaces(ctx)
	if err != nil {
		return err
	}
	defer releasePlaces()
	repos, err := a.repositories()
	if err != nil {
		return err
	}
	began := a.now()
	release, err := a.lockSite(ctx, domain, p)
	if err != nil {
		// Nobody may be there who reads this.
		for _, r := range repos {
			if reason == "" && ctx.Err() == nil {
				_, busy := errors.AsType[*rpc.Error](err)
				_ = a.recordSiteBackup(r, domain, siteOutcome{err: err, busy: busy}, p) // it is said already
			}
		}
		return err
	}
	defer release()
	if reason == "" && a.aboutToBeDeleted(domain, began) {
		p("The site is being deleted, and its last backup is made")
		return nil
	}
	// A mixture is no backup. A deletion has seen to that already, as far as it can.
	if reason != api.BackupBeforeDeletion {
		if err := a.checkRestored(ctx, domain); err != nil {
			for _, r := range repos {
				_ = a.recordSiteBackup(r, domain, siteOutcome{err: err}, p) // it is said already
			}
			return err
		}
	}
	return a.backUpNow(ctx, domain, reason, repos, p)
}

// backUpNow is RunBackup for a caller that has the lock of the site.
func (a *Agent) backUpNow(ctx context.Context, domain ident.Domain, reason string, repos []*repository, p rpc.Progress) error {
	if _, _, err := a.createdSite(domain); err != nil {
		return err
	}
	open, failed := a.reachable(ctx, repos)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, r := range repos {
		if err := failed[r.place]; err != nil {
			failed[r.place] = a.recordSiteBackup(r, domain, siteOutcome{err: err}, p)
		}
	}
	if len(open) > 0 {
		inPlace, staged := a.backUpSite(ctx, domain, reason, open, p)
		if staged != nil {
			return staged
		}
		for place, err := range inPlace {
			failed[place] = err
		}
	}
	var errs []error
	for _, r := range repos {
		if err := failed[r.place]; err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	err := errors.Join(errs...)
	if reason != "" && len(errs) < len(repos) {
		p("Warning: this backup is not in every place: " + plain(err))
		return nil
	}
	return err
}

// RunBackups backs up all sites and the panel, removes what has expired and checks
// the repositories once a week. An error means that something is not saved; what
// could be saved is.
//
// One place comes after the other, the local one first, so that no site has to wait for the
// upload of another one before it is saved on this server. The price is that databases are
// dumped twice. But as long as the remote part goes on, the timer starts no new run, so there
// is no new local backup either.
func (a *Agent) RunBackups(ctx context.Context, p rpc.Progress) error {
	releasePlaces, err := a.usePlaces(ctx)
	if err != nil {
		return err
	}
	defer releasePlaces()
	repos, err := a.repositories()
	if err != nil {
		return err
	}
	release, err := a.acquireWithin(ctx, runLock, time.Second)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("a backup of everything is running already")
	}
	defer release()
	a.cleanStaging(ctx)

	began := a.now()
	problems := map[string][]string{} // by place
	works := map[string]bool{}        // the panel itself could be saved
	own := map[string]*placeRun{}     // how each place does itself
	domains, err := a.siteDomains()
	if err != nil {
		return err
	}
	for _, r := range repos {
		if err := a.changePlace(r, func(_ *backupState, place *placeState) error {
			if !place.Began.IsZero() {
				place.cutOff() // until this run has ended
			}
			place.Began = began
			return nil
		}); err != nil { // nobody gets to know then if this run is cut off
			slog.Warn("the beginning of a backup is not recorded", "repository", r.place, "error", err)
		}
	}
	var open []*repository
	for _, r := range repos {
		run := new(placeRun)
		own[r.place] = run
		if opened, failed := a.reachable(ctx, []*repository{r}); len(opened) == 0 {
			problems[r.place], run.closed = []string{plain(failed[r.place])}, true
			p("Nothing can be saved in " + r.title() + ": " + problems[r.place][0])
			continue
		}
		open = append(open, r)
		p("Saving everything in " + r.title())
		for _, domain := range a.slowLast(domains, r) {
			p(a.called(domain))
			tried, err := a.backUpListed(ctx, domain, r, p)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if tried {
				run.sites++
			}
			if err != nil {
				problems[r.place] = append(problems[r.place], a.called(domain)+": "+plain(err))
				run.missed(a.called(domain), err)
			}
		}
		p("The panel")
		if err := a.backUpPanel(ctx, r); err != nil {
			run.problems = append(run.problems, "the panel: "+plain(err))
			problems[r.place] = append(problems[r.place], "the panel: "+plain(err))
		} else {
			works[r.place] = true
		}
	}
	for _, r := range open {
		if err := a.tendRepository(ctx, r, works[r.place], began, p); err != nil && ctx.Err() == nil {
			own[r.place].problems = append(own[r.place].problems, plain(err))
			problems[r.place] = append(problems[r.place], plain(err))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var errs []error
	for _, r := range repos {
		problem := summarize(problems[r.place])
		if problem != "" {
			errs = append(errs, fmt.Errorf("not everything is saved in %s: %s", r.title(), problem))
		}
		errs = append(errs, a.changePlace(r, func(_ *backupState, place *placeState) error {
			// Sites that were created since the beginning have a state as well.
			present, err := a.siteDomains()
			if err != nil {
				return err
			}
			var before time.Time
			if place.Own != nil {
				before = place.Own.LastSuccess
			}
			place.Began = time.Time{}
			// One time for all of it, so that whoever compares them sees that they are of the same run.
			ended := a.now()
			place.LastRun, place.Error, place.Own = ended, problem, own[r.place].result(problem, before, ended)
			maps.DeleteFunc(place.Sites, func(host string, _ siteBackupState) bool {
				return !slices.ContainsFunc(present, func(d ident.Domain) bool { return d.String() == host })
			})
			if problem == "" {
				place.LastSuccess = place.LastRun
			}
			return nil
		}))
	}
	return errors.Join(errs...)
}

// placeRun is how a place did in a run of everything, apart from single sites: one that cannot be saved must not look
// like a place that is broken, and must not hide it if that happens as well.
type placeRun struct {
	closed   bool     // nobody could save anything there
	problems []string // that no site has to do with
	sites    int      // to which it has come
	failed   int      // of these
	full     string   // the first of them that had no room, and why; the others can be smaller
}

func (r *placeRun) missed(name string, err error) {
	if lost, ok := errors.AsType[*unrecorded](err); ok { // the panel cannot name the site, so the place has to
		r.problems = append(r.problems, name+": "+plain(lost))
		if err = lost.err; err == nil {
			return
		}
	}
	if _, lacks := errors.AsType[*incompleteError](err); lacks {
		return // there is a backup
	}
	r.failed++
	_, here := errors.AsType[*noSpace](err)
	if _, there := errors.AsType[*fullStorage](err); (here || there) && r.full == "" {
		r.full = name + ": " + plain(err)
	}
}

// result is what the panel gets to know. all are the problems of the place and of the sites. If every site has failed,
// it is the place, but one alone only if that had no room. No room is a problem of the place in any case: that a small
// site still had some does not make it well.
func (r *placeRun) result(all string, before, now time.Time) *api.PlaceItself {
	problems := r.problems
	if r.full != "" {
		problems = append([]string{"there is not enough room for every site: " + r.full}, problems...)
	}
	itself := &api.PlaceItself{LastSuccess: before, Error: summarize(problems)}
	if r.closed || r.failed > 0 && r.failed == r.sites && (r.sites > 1 || r.full != "") {
		itself.Error, itself.Whole = all, true
	}
	if itself.Error == "" {
		itself.LastSuccess = now
	}
	return itself
}

// slowLast returns the sites with those at the end whose last backup in a repository was given
// up because of its limits.
func (a *Agent) slowLast(domains []ident.Domain, r *repository) []ident.Domain {
	state, err := a.loadBackupState()
	if err != nil {
		return domains
	}
	slow := func(d ident.Domain) int {
		if state.place(r.place).Sites[d.String()].Slow {
			return 1
		}
		return 0
	}
	return slices.SortedStableFunc(slices.Values(domains), func(a, b ident.Domain) int { return slow(a) - slow(b) })
}

// summarize joins the first problems.
func summarize(problems []string) string {
	const most = 5
	if more := len(problems) - most; more > 0 {
		problems = append(slices.Clone(problems[:most]), fmt.Sprintf("and %d more problems", more))
	}
	return strings.Join(problems, "\n")
}

// siteDomains returns the sites of this server, sorted.
func (a *Agent) siteDomains() ([]ident.Domain, error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	var domains []ident.Domain
	for _, acct := range accts.Users {
		domains = append(domains, acct.Domain)
	}
	slices.SortFunc(domains, func(a, b ident.Domain) int { return strings.Compare(a.String(), b.String()) })
	return domains, nil
}

// aboutToBeDeleted reports whether the last backup of a site has been made since a backup of it
// waits for its turn, or right before. Between that and the deletion the lock is free for a
// moment. No other backup may come there: that of the deletion has to stay the newest one, or
// the site would count as lost and not as deleted. If the deletion fails, the next one is made
// again.
func (a *Agent) aboutToBeDeleted(domain ident.Domain, began time.Time) bool {
	state, err := a.loadBackupState()
	if err != nil {
		return false // to save too much is the smaller mistake
	}
	for _, place := range state.Places {
		if last := place.Sites[domain.String()].LastDeletion; last.After(began.Add(-time.Minute)) {
			return true
		}
	}
	return false
}

// backUpListed backs up a site of a list in one repository. An error means that it has no new
// backup there. tried is false if the site is not there, or not there any more.
func (a *Agent) backUpListed(ctx context.Context, domain ident.Domain, r *repository, p rpc.Progress) (tried bool, err error) {
	skip := func(err error) (bool, error) {
		p("Not saved: " + plain(err))
		return true, err
	}
	// missed is skip for what backUpSite does not come to note: the panel has to name the site.
	missed := func(err error, busy bool) (bool, error) {
		if ctx.Err() != nil {
			return skip(err)
		}
		_, _ = skip(err) // it has to be said in any case
		return true, a.recordSiteBackup(r, domain, siteOutcome{err: err, busy: busy}, p)
	}
	began := a.now()
	release, err := a.acquireWithin(ctx, siteLock(domain), siteTurn)
	if errors.Is(err, context.DeadlineExceeded) {
		// A restore and a deletion begin with a backup of their own.
		return missed(errors.New("another backup, a restore or the deletion of this site is still running"), true)
	}
	if err != nil {
		return missed(err, false)
	}
	defer release()
	accts, err := a.loadAccounts()
	if err != nil {
		return skip(&unrecorded{err, err})
	}
	if acct, ok := accts.Users[ident.DeriveSiteUser(domain).String()]; !ok || acct.Domain != domain {
		p("It was deleted meanwhile")
		return false, nil
	}
	if a.aboutToBeDeleted(domain, began) {
		p("It is being deleted, and its last backup is made")
		return false, nil
	}
	if created, err := a.exists(specPath(domain)); err == nil && !created {
		// The account is there first. If the creation was cut off, the panel says that.
		p("It is not created yet, so there is nothing to save")
		return false, nil
	}
	if _, _, err := a.changingSite(ctx, domain); err != nil {
		return missed(err, false)
	}
	failed, staged := a.backUpSite(ctx, domain, "", []*repository{r}, p)
	if err := cmp.Or(failed[r.place], staged); err != nil { // the first one also says if it could not be noted
		return skip(err)
	}
	return true, nil
}

// copyPanelDatabase writes a consistent copy of the database of the web process to w.
// A process with the rights of that makes it.
func (a *Agent) copyPanelDatabase(ctx context.Context, w io.Writer) error {
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return err
	}
	uid, gid := users[api.PanelUser], groups[api.PanelUser]
	if uid == 0 || gid == 0 {
		return fmt.Errorf("there is no user %s", api.PanelUser)
	}
	_, err = a.run.Run(ctx, sysrun.Cmd{
		Path: panelProgram, Args: []string{"panel-copy", PanelDatabase},
		As: &sysrun.Cred{UID: uint32(uid), GID: uint32(gid)}, Stdout: w,
	})
	return withStderr(err)
}

// backUpPanel saves the state of the panel itself: the database of the web process,
// if there is one, the records of the agent, /etc/simple-panel and what root has added to
// the configuration of nginx. The secrets of the repositories stay out: whoever can read
// a backup has them already.
func (a *Agent) backUpPanel(ctx context.Context, r *repository) error {
	dir := filepath.Join(stagingDir, panelHost)
	defer os.RemoveAll(a.at(dir))
	if err := os.RemoveAll(a.at(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(a.at(dir), 0o700); err != nil {
		return err
	}
	if ok, err := a.exists(PanelDatabase); err != nil {
		return err
	} else if ok {
		f, err := os.OpenFile(a.at(filepath.Join(dir, "panel.db")), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		watched, stop := a.watchSpace(ctx, r.spareFor(), backupVarDir)
		defer stop()
		limited, cancel := context.WithTimeout(watched, time.Hour)
		defer cancel()
		err = a.copyPanelDatabase(limited, f)
		if err := cmp.Or(err, f.Close()); err != nil {
			return fmt.Errorf("its database could not be copied: %w", spaceError(watched, err))
		}
	}
	if _, err := a.loadAccounts(); err != nil {
		return err // so the newest backup of the panel always has a copy that can be used
	}
	data, err := os.ReadFile(a.at(accountsPath))
	if err != nil {
		return err
	}
	if err := os.WriteFile(a.at(filepath.Join(dir, "accounts.json")), data, 0o600); err != nil {
		return err
	}
	sources := []source{{dir, "/panel"}, {configDir, "/config"}}
	if ok, err := a.exists(customDir); err != nil {
		return err
	} else if ok {
		sources = append(sources, source{customDir, "/nginx"})
	}
	_, err = a.save(ctx, 0, r, panelHost, []string{serverTag + a.serverID()}, sources, "/config/"+filepath.Base(backupDir))
	return err
}

// serverID tells this server from another one that uses the same repository, or has used it.
// Servers that were made from one image have the same machine ID, so the recovery key of the
// local backups counts as well, which every setup makes anew. Nobody can find either from
// this.
func (a *Agent) serverID() string {
	machine, err := os.ReadFile(a.at("/etc/machine-id"))
	if err != nil {
		slog.Warn("this server has no ID", "error", err)
	}
	key, err := a.readKey(localKeyPath)
	if err != nil {
		slog.Warn("this server has no recovery key", "error", err)
	}
	sum := sha256.Sum256([]byte("simple-panel server " + string(machine) + key))
	return hex.EncodeToString(sum[:8])
}

// tendRepository removes what has expired, checks the repository when its week is over
// and brings the list for the panel up to date. works says whether new backups arrive
// there; if not, nothing expires. began is when this run has begun.
func (a *Agent) tendRepository(ctx context.Context, r *repository, works bool, began time.Time, p rpc.Progress) error {
	var errs []error
	state, err := a.loadBackupState()
	if err != nil {
		return err
	}
	place := state.place(r.place)
	errs = append(errs, a.markIncompletes(ctx, r))
	if works && !r.appendOnly() {
		why := ""
		if err := a.expire(ctx, r, began, p); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			why = plain(err)
			p("Warning: no old backup was deleted in " + r.title() + ": " + why)
		}
		// Everything is saved nevertheless, so this is no failure of the backup.
		errs = append(errs, a.changePlace(r, func(_ *backupState, place *placeState) error {
			place.ExpiryError = why
			return nil
		}))
	}
	if a.now().Sub(place.Checked) >= checkBackupsEvery {
		p("Checking " + r.title())
		err := a.checkRepository(ctx, r)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			p("The check has failed: " + plain(err))
		}
		errs = append(errs, a.changePlace(r, func(_ *backupState, place *placeState) error {
			place.Checked, place.CheckError = a.now(), ""
			if err != nil {
				// Tried again with the next backup.
				place.Checked, place.CheckError = time.Time{}, plain(err)
			}
			return nil
		}))
	}
	err = a.refreshSnapshots(ctx, r)
	return errors.Join(append(errs, err)...)
}

// checkRepository looks for damage. Of the local one it also reads a part of the
// data, because nobody else does; reading from a remote one may cost money.
func (a *Agent) checkRepository(ctx context.Context, r *repository) error {
	release, err := a.lockRepository(ctx, r, syscall.LOCK_SH, repositoryLockWait)
	if err != nil {
		return err
	}
	defer release()
	args := []string{"check", "--no-lock"}
	if r.remote == nil {
		args = append(args, "--read-data-subset", "5%")
	}
	_, err = a.restic(ctx, r, checkTimeout, args...)
	return err
}
