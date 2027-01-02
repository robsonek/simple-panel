package agent

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// This is about MariaDB. For PostgreSQL see pgrestore.go.
//
// A dump is imported into a database next to the present one, "sp-new-NAME", by an
// account that can do nothing outside of it: whoever wrote the dump must not get the
// rights of root with it. Only root can use that account.
//
// Tables can move to another database in one step, all at once, and that is how they
// change places with the present ones, which go to "sp-old-NAME". Views, triggers,
// routines and events cannot. Their definitions are taken out of the new database
// before, and created again in the present one, with the rights of the user of the
// site, who then owns them.
//
// No database of a site has a dash in its name.

// importStallLimit is how long MariaDB may take for one statement of a dump, such as
// building the indexes of a large table.
const importStallLimit = 2 * time.Hour

const (
	mariadbSocketDir = "/run/mysqld"

	// keptDir has what a restore could not put back, for root to look at.
	keptDir = backupVarDir + "/kept"
)

// restoredDatabase is a database in the journal of a restore.
type restoredDatabase struct {
	Name, User         ident.DBName
	Kind               api.DatabaseKind `json:",omitempty"`
	Charset, Collation string
	Hash               string // of the password in the backup

	// KeepPassword: a database that exists keeps the one that it has, because the files
	// stay, whose configuration has that.
	KeepPassword bool

	// PasswordOnly: only the files are restored, whose configuration has this password.
	PasswordOnly bool
	Tables       []string // in the new database
	// Moved: all tables have changed places. Cleared: undoing has taken everything out of
	// the present database again that is not from before.
	Moved, Cleared bool

	// Set right before anything of the present database changes.
	Replacing                bool
	HadTables                bool
	Created                  bool   // the panel had no such database before
	CreatedID                string // of the one that this restore has created
	Own                      bool   // MariaDB has created it and its user for this restore
	Missing                  bool   // it had one, but its user had dropped it
	OldCharset, OldCollation string
	OldHash                  string // or "" if it is of a kind that cannot be put back
	// PasswordSet: the user has the password of the backup by now, or is about to get it.
	PasswordSet bool
}

// changesPassword reports whether an existing database gets another password.
func (db *restoredDatabase) changesPassword() bool {
	return !db.Created && !db.KeepPassword && db.Hash != db.OldHash
}

func (db *restoredDatabase) temporary() string { return "sp-new-" + db.Name.String() }
func (db *restoredDatabase) previous() string  { return "sp-old-" + db.Name.String() }

func definitions(j *restoreJournal, db *restoredDatabase, which string) string {
	return filepath.Join(journalDir(j.Site), db.Name.String()+"."+which+".sql")
}

// socketAccount is an account that only connects through the socket.
func socketAccount(name string) string { return quoteName(name) + "@`localhost`" }

// A restore takes hours, and changeLock is free for most of them. So it reserves the names of
// its databases and of their users: they are in the journal, which is written with changeLock
// in the same moment in which they were checked, and stays until the restore has ended or is
// undone and nothing of it is left. Whoever wants a name, which is the operation that creates
// a database or another restore, looks there, also with changeLock.

// reservedDatabase is a database that a restore is about to create or to change.
type reservedDatabase struct {
	Name, User ident.DBName
	Kind       api.DatabaseKind `json:",omitempty"`
	// ID is that of the database that the site has. It is empty if it has none.
	ID string
}

// reservedFor returns the site whose restore has reserved the name of a database or of its
// user, except for one site. The caller has changeLock.
func (a *Agent) reservedFor(name string, user ident.DBName, except *ident.Domain) (site ident.Domain, reserved bool, err error) {
	paths, err := a.journals()
	if err != nil {
		return site, false, err
	}
	for _, path := range paths {
		j, err := a.readJournal(path)
		if err != nil {
			// To go on could give away a name that the restore needs.
			slog.Error("the journal of a restore cannot be read", "error", err)
			return site, false, rpc.Conflict("nothing was changed, because it is not known which databases a restore needs: " + plain(err))
		} else if j == nil || except != nil && j.Site == *except {
			continue // it has ended since
		}
		for _, r := range j.Reserved {
			if r.Name.String() == name || r.User == user {
				return j.Site, true, nil
			}
		}
	}
	return site, false, nil
}

// checkReserved refuses a database whose name or user a restore has reserved.
func (a *Agent) checkReserved(name string, user ident.DBName, except *ident.Domain) error {
	site, reserved, err := a.reservedFor(name, user, except)
	if err == nil && reserved {
		err = rpc.Conflict(fmt.Sprintf("a restore of %s needs the database %s or its user %s, so nothing can be done with them now; try again once it has ended", a.called(site), name, user))
	}
	return err
}

// checkNotRestored refuses to change which databases a site has, and their passwords, from the moment in which a restore has
// looked what there is until it has ended or is undone. The caller has changeLock.
func (a *Agent) checkNotRestored(site ident.Domain) error {
	j, err := a.loadJournal(site)
	if err != nil || j == nil || j.Phase == phaseDone {
		return err
	}
	return rpc.Conflict(fmt.Sprintf("a restore of %s has begun at %s, and until it has ended, no database of the site is created or deleted and none gets a new password. Nothing was changed. Try again after that; one that was cut off is undone by itself, usually within a minute", a.called(site), backupTime(j.Began)))
}

// checkDatabaseNames refuses a restore whose databases would get into the way of
// something else, and returns what it needs. That holds only as long as the caller has
// changeLock.
func (a *Agent) checkDatabaseNames(ctx context.Context, wanted []databaseRecord, site ident.Domain) ([]reservedDatabase, error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, err
	}
	var needed []reservedDatabase
	for _, db := range wanted {
		if err := a.checkReserved(db.Name.String(), db.User, &site); err != nil {
			return nil, err
		}
		need := reservedDatabase{Name: db.Name, User: db.User, Kind: db.Kind}
		if present, ok := dbs.Databases[db.Name.String()]; ok {
			need.ID = present.ID
		}
		if err := a.checkDatabase(ctx, dbs, need, site); err != nil {
			return nil, err
		}
		needed = append(needed, need)
	}
	return needed, nil
}

// checkDatabase refuses a database of a restore unless it is the one that is meant, or there
// is none if none is meant.
func (a *Agent) checkDatabase(ctx context.Context, dbs databases, db reservedDatabase, site ident.Domain) error {
	name := db.Name.String()
	present, ok := dbs.Databases[name]
	switch {
	case ok && present.Site != site:
		return rpc.Conflict(fmt.Sprintf("the database %s belongs to another site on this server, %s", name, a.called(present.Site)))
	case ok && !present.Complete:
		return rpc.Conflict(fmt.Sprintf("the database %s was not completely created, give it a new password first", name))
	case ok && present.Kind != db.Kind:
		return rpc.Conflict(fmt.Sprintf("the database %s is one of %s now and was one of %s in the backup; delete it first if it can go", name, present.Kind, db.Kind))
	case ok && present.User != db.User:
		return rpc.Conflict(fmt.Sprintf("the database %s has the user %s now and had %s in the backup; delete it first if it can go", name, present.User, db.User))
	case ok && present.ID != db.ID:
		return rpc.Conflict(fmt.Sprintf("the database %s was created again since the restore has begun", name))
	case ok:
		return nil
	case db.ID != "":
		return rpc.Conflict(fmt.Sprintf("the database %s was deleted since the restore has begun", name))
	}
	for other, of := range dbs.Databases {
		if of.User == db.User {
			return rpc.Conflict(fmt.Sprintf("the database user %s belongs to the database %s of %s on this server", db.User, other, a.called(of.Site)))
		}
	}
	if db.Kind == api.PostgreSQL {
		return nil // whatever is in the PostgreSQL of the site, a restore brings a new one
	}
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	nameTaken, userTaken, err := a.takenName(ctx, db.Kind, site, name, db.User)
	if err != nil {
		return fmt.Errorf("cannot ask %s: %w", db.Kind, err)
	}
	if nameTaken || userTaken {
		return rpc.Conflict(fmt.Sprintf("%s has a database %s or a user %s already, which the panel has not created", db.Kind, name, db.User))
	}
	return nil
}

// checkStillReserved looks once more, right before a restore replaces anything: root may have
// created or changed something by hand. The caller has changeLock.
func (a *Agent) checkStillReserved(ctx context.Context, j *restoreJournal) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	for _, db := range j.Reserved {
		if err := a.checkDatabase(ctx, dbs, db, j.Site); err != nil {
			return err
		}
	}
	return nil
}

// ownsDatabase reports whether a database in the record is the one that a restore has changed
// or created.
func (j *restoreJournal) ownsDatabase(db *restoredDatabase, of database) bool {
	id := db.CreatedID
	if !db.Created {
		for _, r := range j.Reserved {
			if r.Name == db.Name {
				id = r.ID
			}
		}
	}
	return of.Site == j.Site && id != "" && of.ID == id
}

// rootSQL is runSQL for statements that may take as long as deleting a database.
func (a *Agent) rootSQL(ctx context.Context, statements ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, dbDropTimeout)
	defer cancel()
	return a.runSQL(ctx, dbDropLockWait, statements...)
}

// fetchDatabase imports a dump next to the present database, which stays as it is.
func (a *Agent) fetchDatabase(ctx context.Context, r *repository, snap snapshot, of *databaseRecord, j *restoreJournal) error {
	db := &restoredDatabase{Name: of.Name, User: of.User, Kind: of.Kind, Charset: of.Charset, Collation: of.Collation, Hash: of.Hash, KeepPassword: !j.Files}
	// There is one already if this is the second attempt, see fetchAll.
	j.Databases = append(slices.DeleteFunc(j.Databases, func(other *restoredDatabase) bool { return other.Name == db.Name }), db)
	if err := a.saveJournal(j); err != nil {
		return err
	}
	if err := a.dropRestoreDatabases(ctx, db); err != nil {
		return err
	}
	name, account := db.temporary(), socketAccount(db.temporary())
	if _, err := a.rootSQL(ctx,
		"CREATE DATABASE "+quoteName(name)+" CHARACTER SET "+db.Charset+" COLLATE "+db.Collation,
		// Nobody can log in with it. Root becomes this user.
		"CREATE USER "+account+" ACCOUNT LOCK",
		"GRANT ALL PRIVILEGES ON "+grantPattern(name)+".* TO "+account,
	); err != nil {
		return err
	}

	watched, stop := a.watchSpace(ctx, reserve, "/var/lib")
	defer stop()
	err := a.fromSnapshot(watched, r, []string{snap.ID, sandboxDatabases + "/" + databaseDump(db.Kind, db.Name.String())}, func(ctx context.Context, in io.Reader) error {
		dump := &dumpReader{in: in, hash: sha256.New()}
		if err := a.importSQL(ctx, account, name, db.Name.String(), dump); err != nil {
			return err
		}
		// MariaDB may have stopped reading at the end of the last statement.
		if _, err := io.Copy(io.Discard, dump); err != nil {
			return err
		}
		if dump.size != of.Size || hex.EncodeToString(dump.hash.Sum(nil)) != of.SHA256 {
			return errors.New("the dump in the backup is damaged")
		}
		return nil
	})
	if err != nil {
		return spaceError(watched, err)
	}

	if err := a.writeDefinitions(ctx, name, definitions(j, db, "new")); err != nil {
		return err
	}
	// Otherwise the tables cannot move.
	if err := a.dropDefinitions(ctx, name); err != nil {
		return err
	}
	if db.Tables, err = a.tablesIn(ctx, name); err != nil {
		return err
	}
	return a.saveJournal(j)
}

// dumpReader counts and hashes what is read.
type dumpReader struct {
	in   io.Reader
	hash hash.Hash
	size int64
}

func (d *dumpReader) Read(p []byte) (int, error) {
	n, err := d.in.Read(p)
	d.hash.Write(p[:n])
	d.size += int64(n)
	return n, err
}

// importSQL runs a dump of the database from as an account, in the database to.
//
// The client begins as root and gives that up with the first statement, for good. It
// is told not to connect again, which would make it root again, and not to accept
// commands of its own, which could start programs or write files. If the first
// statement fails, it ends.
//
// That is only what the server lets it do. The client itself has to stay a process of
// root, which is how MariaDB recognizes it, and it reads any file that a statement such as
// LOAD DATA LOCAL makes the server ask for. So that is turned off, and it runs in a sandbox
// that has nothing but the programs and the socket.
func (a *Agent) importSQL(ctx context.Context, account, to, from string, dump io.Reader) error {
	moved := new(atomic.Int64)
	ctx, cancel := unlessStalled(ctx, moved, importStallLimit)
	defer cancel()
	begin := "SET SESSION AUTHORIZATION " + account + ";\nUSE " + quoteName(to) + ";\n"
	res, err := a.run.Run(ctx, sysrun.Cmd{
		Path: bubblewrap,
		Args: append(emptySandbox(), "--unshare-net", "--ro-bind", mariadbSocketDir, mariadbSocketDir, "--",
			mariadbClient, "--no-defaults", "--batch", "--protocol=socket", "--default-character-set=utf8mb4",
			"--skip-reconnect", "--binary-mode", "--sandbox", "--skip-local-infile", "--max-allowed-packet=1G"),
		Stdin: io.MultiReader(strings.NewReader(begin), newDumpFilter(dump, from, to, moved)),
	})
	if err != nil {
		if refused := refusalOf(res.Stderr); refused != nil {
			return refused
		}
		if code := sqlErrorCode.FindString(res.Stderr); code != "" {
			err = fmt.Errorf("MariaDB does not answer: %s: %w", code, err)
		}
	}
	return err
}

// dumpFilter changes two kinds of lines of a dump of mariadb-dump. Within values,
// that writes line breaks as \n, so data never looks like one of them.
//
//   - An object belongs to whoever creates it, not to the account that is named: that
//     may not exist here, and only root could create something for others.
//   - The default character set is set for the database where the import goes.
type dumpFilter struct {
	in        *bufio.Reader
	moved     *atomic.Int64
	from, to  string
	rest      []byte // that has not been read yet
	lineStart bool
}

func newDumpFilter(in io.Reader, from, to string, moved *atomic.Int64) *dumpFilter {
	return &dumpFilter{in: bufio.NewReaderSize(in, 64<<10), moved: moved, lineStart: true,
		from: "ALTER DATABASE " + quoteName(from) + " ", to: "ALTER DATABASE " + quoteName(to) + " "}
}

const quotedAccount = "`(?:[^`]|``)*`@`(?:[^`]|``)*`"

var definer = regexp.MustCompile(`^(/\*!50013|/\*!\d+ CREATE\*/ /\*!\d+|CREATE) DEFINER=` + quotedAccount)

func (f *dumpFilter) Read(p []byte) (int, error) {
	for len(f.rest) == 0 {
		// A long line comes in several parts, of which only the first can be of interest.
		part, err := f.in.ReadSlice('\n')
		if len(part) == 0 {
			return 0, err
		}
		if f.lineStart {
			if text, ok := strings.CutPrefix(string(part[:min(len(part), len(f.from))]), f.from); ok && text == "" {
				part = append([]byte(f.to), part[len(f.from):]...)
			} else if part[0] == '/' || part[0] == 'C' {
				part = definer.ReplaceAll(part, []byte("$1"))
			}
		}
		f.rest = part
		f.lineStart = part[len(part)-1] == '\n'
	}
	f.moved.Add(1)
	n := copy(p, f.rest)
	f.rest = f.rest[n:]
	return n, nil
}

// names runs a query that returns names, which can have any character, as HEX().
func (a *Agent) names(ctx context.Context, query string) ([]string, error) {
	out, err := a.rootSQL(ctx, query)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, encoded := range strings.Fields(out) {
		name, err := hex.DecodeString(encoded)
		if err != nil {
			return nil, err
		}
		names = append(names, string(name))
	}
	return names, nil
}

// tablesIn returns the tables and sequences of a database, but not its views. There
// are none if it does not exist.
func (a *Agent) tablesIn(ctx context.Context, name string) ([]string, error) {
	return a.names(ctx, "SELECT HEX(table_name) FROM information_schema.tables WHERE table_schema = "+sqlString(name)+" AND table_type <> 'VIEW'")
}

// viewsIn returns the views of a database that work.
func (a *Agent) viewsIn(ctx context.Context, name string) ([]string, error) {
	return a.names(ctx, "SELECT DISTINCT HEX(t.table_name) FROM information_schema.tables t JOIN information_schema.columns c"+
		" ON c.table_schema = t.table_schema AND c.table_name = t.table_name WHERE t.table_schema = "+sqlString(name)+" AND t.table_type = 'VIEW'")
}

// writeDefinitions writes everything of a database that is not a table to a file. It can be
// loaded over what is there.
func (a *Agent) writeDefinitions(ctx context.Context, name, path string) error {
	f, err := os.OpenFile(a.at(path), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	common := []string{"--no-defaults", "--protocol=socket", "--default-character-set=utf8mb4", "--no-data"}
	calls := [][]string{append(slices.Clone(common), "--no-create-info", "--routines", "--events", "--triggers", "--add-drop-trigger", "--", name)}
	views, err := a.viewsIn(ctx, name)
	if err != nil {
		return err
	}
	if len(views) > 0 { // after the routines, which they may use
		calls = append(calls, append(append(slices.Clone(common), "--skip-triggers", "--", name), views...))
	}
	for _, args := range calls {
		w := &dumpWriter{file: f, hash: sha256.New(), moved: new(atomic.Int64)}
		if _, err := a.run.Run(ctx, sysrun.Cmd{Path: mariadbDump, Args: args, Stdout: w}); err != nil {
			return withStderr(err)
		}
		if !strings.Contains(string(w.end), dumpEnd) {
			return errors.New("the definitions of its views and routines are not complete")
		}
	}
	return errors.Join(f.Sync(), f.Close())
}

// readDefinitions creates in a database what writeDefinitions has written about from,
// as the user of the site.
func (a *Agent) readDefinitions(ctx context.Context, db *restoredDatabase, from, path string) error {
	f, err := os.Open(a.at(path))
	if err != nil {
		return err
	}
	defer f.Close()
	return a.importSQL(ctx, socketAccount(db.User.String()), db.Name.String(), from, f)
}

// dropDefinitions deletes everything of a database that is not a table.
func (a *Agent) dropDefinitions(ctx context.Context, name string) error {
	in := sqlString(name)
	out, err := a.rootSQL(ctx,
		"SELECT 'TRIGGER', HEX(trigger_name) FROM information_schema.triggers WHERE trigger_schema = "+in,
		"SELECT 'VIEW', HEX(table_name) FROM information_schema.tables WHERE table_type = 'VIEW' AND table_schema = "+in,
		"SELECT 'EVENT', HEX(event_name) FROM information_schema.events WHERE event_schema = "+in,
		// A package goes with its body.
		"SELECT routine_type, HEX(routine_name) FROM information_schema.routines WHERE routine_type IN ('PROCEDURE', 'FUNCTION', 'PACKAGE') AND routine_schema = "+in)
	if err != nil {
		return err
	}
	var drops []string
	for line := range strings.Lines(out) {
		kind, encoded, ok := strings.Cut(strings.TrimSpace(line), "\t")
		object, err := hex.DecodeString(encoded)
		if !ok || err != nil {
			return fmt.Errorf("MariaDB has answered %q", tail(line))
		}
		drops = append(drops, "DROP "+kind+" IF EXISTS "+quoteName(name)+"."+quoteName(string(object)))
	}
	if len(drops) == 0 {
		return nil
	}
	_, err = a.rootSQL(ctx, drops...)
	return a.heldBack(ctx, name, err)
}

// moveTables moves tables between databases in the given order. MariaDB does all of it or
// nothing, but undoing does not count on that.
func (a *Agent) moveTables(ctx context.Context, moves []tableMove) error {
	if len(moves) == 0 {
		return nil
	}
	var parts []string
	for _, m := range moves {
		parts = append(parts, quoteName(m.from)+"."+quoteName(m.table)+" TO "+quoteName(m.to)+"."+quoteName(m.as))
	}
	_, err := a.rootSQL(ctx, "RENAME TABLE "+strings.Join(parts, ", "))
	return a.heldBack(ctx, moves[0].from, err)
}

type tableMove struct{ from, table, to, as string }

func moves(tables []string, from, to string) []tableMove {
	var all []tableMove
	for _, table := range tables {
		all = append(all, tableMove{from, table, to, table})
	}
	return all
}

// setCharacterSet sets the default for new tables.
func (a *Agent) setCharacterSet(ctx context.Context, name, charset, collation string) error {
	_, err := a.rootSQL(ctx, "ALTER DATABASE "+quoteName(name)+" CHARACTER SET "+charset+" COLLATE "+collation)
	return err
}

// setPasswordHash gives the user of a database another password. As for one that somebody
// has asked for, the record counts it before MariaDB gets it, so a request that names the
// password from before is refused.
func (a *Agent) setPasswordHash(ctx context.Context, db *restoredDatabase, hash string) error {
	if err := a.countPasswords(db.Name.String()); err != nil {
		return err
	}
	_, err := a.rootSQL(ctx, "ALTER USER "+accountsOf(db.User, " IDENTIFIED BY PASSWORD "+sqlString(hash)))
	return err
}

// countPasswords notes that the users of these databases get another password.
func (a *Agent) countPasswords(names ...string) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	for _, name := range names {
		if of, ok := dbs.Databases[name]; ok {
			of.Passwords++
			dbs.Databases[name] = of
		}
	}
	return a.saveDatabases(dbs)
}

// replaceDatabase puts the new content of a database in place. The site is stopped and
// the caller has changeLock.
func (a *Agent) replaceDatabase(ctx context.Context, j *restoreJournal, db *restoredDatabase) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	name := db.Name.String()
	if _, ok := dbs.Databases[name]; !ok {
		if db.PasswordOnly {
			return nil // it was deleted meanwhile
		}
		if err := a.createForRestore(ctx, dbs, j, db); err != nil {
			return err
		}
	} else {
		now, err := a.describeDatabase(ctx, db.Name, db.User)
		if db.Missing = errors.Is(err, errDatabaseMissing); err != nil && !db.Missing {
			return err
		}
		if db.OldCharset, db.OldCollation, db.OldHash = now.Charset, now.Collation, now.Hash; now.strange {
			db.OldHash = ""
		}
		if !db.PasswordOnly {
			present, err := a.tablesIn(ctx, name)
			if err != nil {
				return err
			}
			db.HadTables = len(present) > 0 // until the move is due, see below
			if !db.Missing {
				if err := a.writeDefinitions(ctx, name, definitions(j, db, "old")); err != nil {
					return err
				}
			}
		}
		db.Replacing = true
		if err := a.saveJournal(j); err != nil {
			return err
		}
		if _, err := a.rootSQL(ctx, append(dbs.lockRemote(name), "KILL CONNECTION USER "+quoteName(db.User.String()))...); err != nil {
			return err
		}
	}
	if !db.PasswordOnly {
		if db.Missing {
			if _, err := a.rootSQL(ctx, "CREATE DATABASE IF NOT EXISTS "+quoteName(name)); err != nil {
				return err
			}
		}
		if err := a.dropDefinitions(ctx, name); err != nil {
			return err
		}
		present, err := a.tablesIn(ctx, name)
		if err != nil {
			return err
		}
		// This list is what moves. Somebody may have been faster over SSH since the last look.
		if had := len(present) > 0; had != db.HadTables {
			db.HadTables = had
			if err := a.saveJournal(j); err != nil {
				return err
			}
		}
		if _, err := a.rootSQL(ctx, "CREATE DATABASE IF NOT EXISTS "+quoteName(db.previous())); err != nil {
			return err
		}
		if err := a.moveTables(ctx, append(moves(present, name, db.previous()), moves(db.Tables, db.temporary(), name)...)); err != nil {
			return err
		}
		db.Moved = true
		if err := a.saveJournal(j); err != nil {
			return err
		}
		if err := a.setCharacterSet(ctx, name, db.Charset, db.Collation); err != nil {
			return err
		}
		if err := a.readDefinitions(ctx, db, db.temporary(), definitions(j, db, "new")); err != nil {
			return fmt.Errorf("its views, triggers and routines: %w", err)
		}
	}
	if !db.changesPassword() {
		return nil
	}
	db.PasswordSet = true
	if err := a.saveJournal(j); err != nil {
		return err
	}
	return a.setPasswordHash(ctx, db, db.Hash)
}

// putBackPassword undoes the change of the password. For one that cannot be put back see
// lostPassword.
func (a *Agent) putBackPassword(ctx context.Context, db *restoredDatabase) error {
	if !db.changesPassword() || db.OldHash == "" {
		return nil
	}
	return a.setPasswordHash(ctx, db, db.OldHash)
}

// lostPassword says that the user of a database does not have his previous password after a restore
// was undone, or returns "".
func (db *restoredDatabase) lostPassword() string {
	if db.OldHash != "" || !db.PasswordSet {
		return ""
	}
	return fmt.Sprintf("the previous password of the database user %s could not be put back, and he has the one of the backup now. If the application does not use that, choose \"New password\" on the tab Databases", db.User)
}

// Numbers of errors of MariaDB.
const (
	databaseExists = "ERROR 1007 "
	userExists     = "ERROR 1396 "
)

// createForRestore creates an empty database with its user and the password that it
// had in the backup.
//
// Root can create something with the same name by hand at any moment. So MariaDB says whose
// it is: each statement creates one thing and fails if that exists. Then the restore refuses
// and leaves it alone. That MariaDB has created everything is in the journal before the first
// table comes. If the restore is cut off before that, see removeUnproven.
func (a *Agent) createForRestore(ctx context.Context, dbs databases, j *restoreJournal, db *restoredDatabase) error {
	// Requests about an earlier one with this name do not mean this one, and undoing the
	// restore means no other.
	db.Created, db.CreatedID = true, rand.Text()
	if err := a.saveJournal(j); err != nil {
		return err
	}
	name := db.Name.String()
	created := database{Site: j.Site, User: db.User, Kind: db.Kind, ID: db.CreatedID}
	dbs.Databases[name] = created
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	// refuse takes back what was created and recorded so far.
	refuse := func(what string, accounts ...string) error {
		conflict := rpc.Conflict(fmt.Sprintf("MariaDB has a %s already, which the panel has not created", what))
		if len(accounts) > 0 {
			if _, err := a.rootSQL(ctx, "DROP USER "+strings.Join(accounts, ", ")); err != nil {
				return errors.Join(conflict, err)
			}
		}
		if what != "database "+name {
			if err := a.dropIfEmpty(ctx, name); err != nil {
				return errors.Join(conflict, err)
			}
		}
		delete(dbs.Databases, name)
		if err := a.saveDatabases(dbs); err != nil {
			return errors.Join(conflict, err)
		}
		db.Created, db.CreatedID = false, ""
		return cmp.Or[error](a.saveJournal(j), conflict)
	}
	if _, err := a.rootSQL(ctx, "CREATE DATABASE "+quoteName(name)+" CHARACTER SET "+db.Charset+" COLLATE "+db.Collation); err != nil {
		if strings.Contains(err.Error(), databaseExists) {
			return refuse("database " + name)
		}
		return err
	}
	var accounts []string
	// One by one: if one of several exists, MariaDB creates the others nevertheless.
	for account := range strings.SplitSeq(accountsOf(db.User, ""), ", ") {
		if _, err := a.rootSQL(ctx, "CREATE USER "+account+" IDENTIFIED BY PASSWORD "+sqlString(db.Hash)+fmt.Sprintf(" WITH MAX_USER_CONNECTIONS %d", connectionsEach(dbs.ofKind(api.MariaDB).users(j.Site)))); err != nil {
			if strings.Contains(err.Error(), userExists) {
				return refuse("user "+db.User.String(), accounts...)
			}
			return err
		}
		accounts = append(accounts, account)
	}
	if _, err := a.rootSQL(ctx, "GRANT ALL PRIVILEGES ON "+grantPattern(name)+".* TO "+accountsOf(db.User, "")); err != nil {
		return err
	}
	db.Own = true
	if err := a.saveJournal(j); err != nil {
		return err
	}
	created.Complete = true
	dbs.Databases[name] = created
	if err := a.saveDatabases(dbs); err != nil {
		return err
	}
	if dbs.ofKind(api.MariaDB).users(j.Site) > fullShares {
		a.shareConnections(ctx, dbs, j.Site)
	}
	return nil
}

// dropIfEmpty deletes a database that a restore has just created, unless somebody has put
// something into it.
func (a *Agent) dropIfEmpty(ctx context.Context, name string) error {
	in := sqlString(name)
	out, err := a.rootSQL(ctx, "SELECT (SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = "+in+")"+
		" + (SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = "+in+")"+
		" + (SELECT COUNT(*) FROM information_schema.events WHERE event_schema = "+in+")")
	if err != nil {
		return err
	}
	switch strings.TrimSpace(out) {
	case "0":
		_, err = a.rootSQL(ctx, "DROP DATABASE IF EXISTS "+quoteName(name))
		return err
	case "":
		return errors.New("MariaDB does not tell what is in a database")
	}
	slog.Warn("a database is not from the restore and stays", "database", name)
	return nil
}

// removeUnproven undoes createForRestore if that was cut off before the journal could say that
// MariaDB has created everything. What has these names may be made by root since. So the
// database goes only if it is empty, as that of the restore still is, and an account only if
// it has the password from the backup.
func (a *Agent) removeUnproven(ctx context.Context, dbs databases, db *restoredDatabase) error {
	name := db.Name.String()
	out, err := a.rootSQL(ctx, "SELECT Host, JSON_VALUE(Priv, '$.authentication_string') FROM mysql.global_priv WHERE User = "+sqlString(db.User.String())+" AND Host IN ('localhost', '127.0.0.1')")
	if err != nil {
		return err
	}
	var own []string
	for line := range strings.Lines(out) {
		if host, hash, _ := strings.Cut(strings.TrimSpace(line), "\t"); hash == db.Hash {
			own = append(own, quoteName(db.User.String())+"@"+quoteName(host))
		}
	}
	if len(own) > 0 {
		if _, err := a.rootSQL(ctx, "DROP USER IF EXISTS "+strings.Join(own, ", ")); err != nil {
			return err
		}
	}
	if err := a.dropIfEmpty(ctx, name); err != nil {
		return err
	}
	delete(dbs.Databases, name)
	return a.saveDatabases(dbs)
}

// removeCreated undoes createForRestore.
func (a *Agent) removeCreated(ctx context.Context, j *restoreJournal, db *restoredDatabase) error {
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	name := db.Name.String()
	of, ok := dbs.Databases[name]
	switch {
	case !ok || !j.ownsDatabase(db, of):
		return nil // that of somebody else, if any
	case db.Own || db.Moved:
		return a.removeDatabase(ctx, dbs, name)
	}
	return a.removeUnproven(ctx, dbs, db)
}

// putBackDatabase undoes replaceDatabase, however far that has got, except for what is not
// a table, see putBackDefinitions. It can be repeated, whatever has happened to the
// database since the last attempt: the site is stopped, but somebody may be faster over
// SSH, and after a start of the server PHP runs until the agent looks.
//
// It works in two steps, and neither relies on several tables moving at once. First
// everything leaves the present database that is not from before. Only then the previous
// tables come back, so the first step never meets one of them.
func (a *Agent) putBackDatabase(ctx context.Context, j *restoreJournal, db *restoredDatabase) error {
	if db.Kind == api.PostgreSQL {
		return nil // see putBackPostgres and putBackPasswords
	}
	if db.Created {
		return a.removeCreated(ctx, j, db)
	}
	if !db.Replacing {
		return nil
	}
	name := db.Name.String()
	dbs, err := a.loadDatabases()
	if err != nil {
		return err
	}
	of, ok := dbs.Databases[name]
	if ok && !j.ownsDatabase(db, of) {
		return fmt.Errorf("it belongs to %s now, or was created again, so it stays as it is. The tables that %s had before are in %s", of.Site, j.Site, db.previous())
	}
	if db.PasswordOnly {
		return a.putBackPassword(ctx, db)
	}
	if _, err := a.rootSQL(ctx, append(dbs.lockRemote(name),
		"KILL CONNECTION USER "+quoteName(db.User.String()),
		// Its user may even have dropped it.
		"CREATE DATABASE IF NOT EXISTS "+quoteName(name),
		"CREATE DATABASE IF NOT EXISTS "+quoteName(db.temporary()),
	)...); err != nil {
		return err
	}
	// A table with triggers cannot move, and a view can be in the way.
	if err := a.dropDefinitions(ctx, name); err != nil {
		return err
	}
	if !db.Cleared {
		arrived, err := a.newTablesArrived(ctx, db)
		if err != nil {
			return err
		}
		if arrived {
			present, err := a.tablesIn(ctx, name)
			if err != nil {
				return err
			}
			if err := a.park(ctx, db, present); err != nil {
				return err
			}
		}
		db.Cleared = true
		if err := a.saveJournal(j); err != nil {
			return err
		}
	}
	previous, err := a.tablesIn(ctx, db.previous())
	if err != nil {
		return err
	}
	present, err := a.tablesIn(ctx, name)
	if err != nil {
		return err
	}
	// The previous one is still there, so what has its name is not from before.
	strays := slices.DeleteFunc(present, func(table string) bool { return !slices.Contains(previous, table) })
	if err := a.park(ctx, db, strays); err != nil {
		return err
	}
	if err := a.moveTables(ctx, moves(previous, db.previous(), name)); err != nil {
		return err
	}
	if db.Missing {
		_, err = a.rootSQL(ctx, "DROP DATABASE "+quoteName(name))
	} else {
		err = a.setCharacterSet(ctx, name, db.OldCharset, db.OldCollation)
	}
	if err != nil {
		return err
	}
	return a.putBackPassword(ctx, db)
}

// newTablesArrived reports whether tables from the backup have come into the present
// database. The previous ones leave first, so then none of them is left there.
//
// What is missing among the new ones does not prove it alone: root may have dropped them.
// The previous ones must have left as well, or they would be taken for those of the backup
// and deleted in the end.
func (a *Agent) newTablesArrived(ctx context.Context, db *restoredDatabase) (bool, error) {
	if db.HadTables {
		previous, err := a.tablesIn(ctx, db.previous())
		if err != nil || len(previous) == 0 {
			return false, err
		}
	}
	if db.Moved {
		return true, nil
	}
	waiting, err := a.tablesIn(ctx, db.temporary())
	return slices.ContainsFunc(db.Tables, func(table string) bool { return !slices.Contains(waiting, table) }), err
}

// park moves tables out of the present database that are not from before. They go in the
// end. One with the same name may be there already.
func (a *Agent) park(ctx context.Context, db *restoredDatabase, tables []string) error {
	taken, err := a.tablesIn(ctx, db.temporary())
	if err != nil {
		return err
	}
	var all []tableMove
	for _, table := range tables {
		m := tableMove{db.Name.String(), table, db.temporary(), table}
		for n := 1; slices.Contains(taken, m.as); n++ {
			m.as = fmt.Sprintf("parked-%d", n)
		}
		taken = append(taken, m.as)
		all = append(all, m)
	}
	return a.moveTables(ctx, all)
}

// sqlRefused means that MariaDB has understood a statement of a dump and refused it. To
// try again would not help.
type sqlRefused struct{ code string }

func (e *sqlRefused) Error() string { return "MariaDB refused it: " + e.code }

var sqlAnswer = regexp.MustCompile(`ERROR (\d+) \(\w+\) at line \d+`)

// refusalOf returns why MariaDB has refused a statement, or nil if the connection or
// MariaDB itself was the reason.
func refusalOf(stderr string) *sqlRefused {
	found := sqlAnswer.FindStringSubmatch(stderr)
	if found == nil {
		return nil // not about a statement
	}
	switch code, _ := strconv.Atoi(found[1]); {
	case code >= 2000 && code < 3000: // of the client: there is no connection any more
		return nil
	case slices.Contains([]int{1040, 1053, 1152, 1158, 1159, 1160, 1161, 1184, 1203, 1317, 1927}, code):
		return nil // too many connections, shutting down, connection lost or killed
	}
	return &sqlRefused{sqlErrorCode.FindString(stderr)}
}

// putBackDefinitions creates the views, triggers, routines and events again that a
// database had. refused says why MariaDB does not take them: the user of the site may not
// be able to create one that root had made. The rest of them can be missing then as well.
func (a *Agent) putBackDefinitions(ctx context.Context, j *restoreJournal, db *restoredDatabase) (refused, err error) {
	if db.Created || db.Missing || !db.Replacing || db.PasswordOnly || db.Kind == api.PostgreSQL {
		return nil, nil
	}
	err = a.readDefinitions(ctx, db, db.Name.String(), definitions(j, db, "old"))
	if reason, ok := errors.AsType[*sqlRefused](err); ok && ctx.Err() == nil {
		return reason, nil
	}
	return nil, err
}

// keepDefinitions copies the file with the definitions of a database to where root finds
// it, and tells how to load it: as the user of the database. mariadb-dump writes the body of a
// routine as the site has written it, and the client does not see where a comment ends in all cases
// as the server does. So a body can have statements that the client takes for some of their own.
func (a *Agent) keepDefinitions(j *restoreJournal, db *restoredDatabase, refused error) (advice string, err error) {
	data, err := os.ReadFile(a.at(definitions(j, db, "old")))
	if err != nil {
		return "", err
	}
	if err := a.ensureDir(keptDir, 0o700, 0, 0); err != nil {
		return "", err
	}
	name := db.Name.String()
	kept := filepath.Join(keptDir, name+"-"+a.now().UTC().Format("20060102-150405")+".sql")
	if err := a.writeFile(file{path: kept, data: data, mode: 0o600}); err != nil {
		return "", err
	}
	return fmt.Sprintf("the views, triggers and routines of the database %[1]s could not all be created again, maybe because one of them needs more rights than the database user has (%[2]v). They are in %[3]s. The site has written what is in this file, so never load it as root: that would also run what may be hidden in it. "+
		"To create everything that the database user %[4]s may create, run this, which asks for his password: sudo cat %[3]s | mariadb --sandbox --binary-mode --skip-local-infile --force --user=%[4]s --password %[1]s. One that root had made has to be created by hand, by somebody who has read it", name, refused, kept, db.User), nil
}

// parkedTables returns the databases that hold the tables from before the restore, as
// long as those are not back, or the directory of PostgreSQL that does, and a command for each that makes a copy.
func (a *Agent) parkedTables(ctx context.Context, j *restoreJournal) (parked, copies []string, err error) {
	if path, err := a.parkedPostgres(j); err != nil {
		return nil, nil, err
	} else if path != "" {
		parked, copies = append(parked, path), append(copies, "sudo cp -a "+path+" /root/")
	}
	for _, db := range j.Databases {
		if j.Phase != phaseReplacing || db.Created || !db.Replacing || db.PasswordOnly {
			continue
		}
		tables, err := a.tablesIn(ctx, db.previous())
		if err != nil {
			return nil, nil, err
		}
		if len(tables) > 0 {
			parked, copies = append(parked, db.previous()), append(copies, fmt.Sprintf("sudo mariadb-dump %[1]s > %[1]s.sql", db.previous()))
		}
	}
	return parked, copies, nil
}

// dropRestoreDatabases deletes what a restore had next to a database.
func (a *Agent) dropRestoreDatabases(ctx context.Context, db *restoredDatabase) error {
	if db.PasswordOnly || db.Kind == api.PostgreSQL {
		return nil
	}
	_, err := a.rootSQL(ctx,
		"DROP DATABASE IF EXISTS "+quoteName(db.temporary()),
		"DROP DATABASE IF EXISTS "+quoteName(db.previous()),
		"DROP USER IF EXISTS "+socketAccount(db.temporary()))
	return err
}
