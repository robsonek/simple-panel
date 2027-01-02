package store

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"modernc.org/sqlite"
)

// Servers have databases with each schema that was in a release. So whoever changes schema.sql adds a step that does the same,
// see steps, and only then writes the two new values here. Comments do not count.
func TestWhoeverChangesTheSchemaAddsAStep(t *testing.T) {
	const version, hash = 102, "d0868b8c904f327151d20f1c5642d4fbeaa9923860b45246d9f35134a9967d54"
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte(plain(schema)))); got != hash || schemaVersion() != version {
		t.Errorf("schema.sql or the number of steps has changed: %d, %s", schemaVersion(), got)
	}
}

func TestTheDatabaseOfVersion080ComesAlong(t *testing.T) {
	path, db := from080(t)
	before := rowsOf(t, db, nil)
	for table, had := range before {
		if len(had.rows) == 0 {
			t.Errorf("no rows in %s to look at", table)
		}
	}
	if sites, err := openAt(t, path).Sites(t.Context()); err != nil || len(sites) != 3 {
		t.Errorf("%d sites, %v", len(sites), err)
	}
	isAsNew(t, db)
	hasRows(t, db, before)
}

// hasRows wants what there was before. A step that takes a column away or changes a value on purpose says so here.
func hasRows(t *testing.T, db *sql.DB, before map[string]content) {
	t.Helper()
	same(t, "rows", rowsOf(t, db, before), before)
}

// These come after the real steps: a new column, and a table that is made anew although others refer to it.
const addColumn = "ALTER TABLE programs ADD COLUMN color TEXT NOT NULL DEFAULT 'red';"

var makeAnew = strings.Replace(regexp.MustCompile(`(?s)CREATE TABLE users \(.*?\) STRICT;`).FindString(schema), "users", "new_users", 1) + `
	INSERT INTO new_users SELECT * FROM users;
	UPDATE sqlite_sequence SET seq = (SELECT seq FROM sqlite_sequence WHERE name = 'users') WHERE name = 'new_users';
	DROP TABLE users;
	ALTER TABLE new_users RENAME TO users;`

func TestSteps(t *testing.T) {
	path, db := from080(t)
	before := rowsOf(t, db, nil)
	withSteps(t, addColumn, makeAnew)
	schema = regexp.MustCompile(`(?s)(CREATE TABLE programs \(.*?)(\n    PRIMARY KEY)`).ReplaceAllString(schema, "$1\n    color TEXT NOT NULL DEFAULT 'red', -- of its label$2")
	openAt(t, path).Close()
	isAsNew(t, db)
	hasRows(t, db, before)

	// The copy is the one from before the steps, and later there is only the newest.
	copied := path + "-before"
	if info, err := os.Stat(copied); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the copy: %v, %v", info, err)
	}
	first := open080(t, copied)
	same(t, "version of the copy", versionIn(t, first), firstVersion)
	same(t, "rows of the copy", rowsOf(t, first, nil), before)
	first.Close()
	withSteps(t, "CREATE TABLE more (id INTEGER) STRICT;")
	openAt(t, path).Close()
	same(t, "version", versionIn(t, db), schemaVersion())
	same(t, "version of the next copy", versionIn(t, open080(t, copied)), schemaVersion()-1)
	if left, err := filepath.Glob(path + "*.tmp*"); err != nil || len(left) > 0 {
		t.Errorf("left behind: %q, %v", left, err)
	}
}

func TestStepsThatCannotBeDoneChangeNothing(t *testing.T) {
	for want, c := range map[string]struct {
		last  string
		block func(t *testing.T, path string) error
	}{
		fmt.Sprintf("version %d: ", schemaVersion()+2): {last: "INSERT INTO missing VALUES (1);"},
		"refers to rows that are gone":                 {last: "DELETE FROM jobs WHERE id = 1;"},
		"there is no copy":                             {block: func(_ *testing.T, path string) error { return os.Mkdir(path+"-before.tmp", 0o700) }},
		"systemctl restart simple-panel": {block: func(t *testing.T, path string) error {
			release, err := LockForPanel(path)
			if err == nil { // without it, nothing keeps the file open, and the lock goes at some moment
				t.Cleanup(release)
			}
			return err
		}},
	} {
		t.Run(want, func(t *testing.T) {
			path, db := from080(t)
			rows, tables := rowsOf(t, db, nil), schemaOf(t, db)
			withSteps(t, addColumn, c.last)
			copied := path + "-before"
			if err := os.WriteFile(copied, []byte("from an earlier change"), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.block != nil {
				if err := c.block(t, path); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Open(path); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v", err)
			}
			same(t, "version", versionIn(t, db), firstVersion)
			same(t, "rows", rowsOf(t, db, nil), rows)
			same(t, "tables", schemaOf(t, db), tables)
			if data, err := os.ReadFile(copied); err != nil || string(data) != "from an earlier change" {
				t.Errorf("the earlier copy is gone: %v", err)
			}
		})
	}
}

// The copy gets its name after the commit, or the one from before would be gone for a change that never was.
func TestTheEarlierCopyStaysUntilTheCommit(t *testing.T) {
	withSteps(t, addColumn)
	path, db := from080(t)
	earlier, rows := path+"-before", rowsOf(t, db, nil)
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	isEarlier := func(when string) {
		t.Helper()
		data, err := os.ReadFile(earlier)
		if err != nil {
			t.Fatal(err)
		}
		same(t, "the earlier copy "+when, string(data), "earlier")
		if _, err := os.Stat(newCopy(path)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: the new copy is there: %v", when, err)
		}
	}
	write(earlier, "earlier")

	failCommitAt.Store(&path)
	_, err := Open(path)
	failCommitAt.Store(nil)
	if err == nil || !strings.Contains(err.Error(), "is as it was: constraint failed") { // and not that there is no copy
		t.Fatalf("got %v", err)
	}
	isEarlier("after a commit that failed")
	same(t, "version", versionIn(t, db), firstVersion)
	same(t, "rows", rowsOf(t, db, nil), rows)

	openAt(t, path).Close()
	copied, err := os.ReadFile(earlier)
	if err != nil {
		t.Fatal(err)
	}
	// As if the panel was cut off between the commit and the name.
	for _, next := range []func() error{
		func() error { return openAt(t, path).Close() },
		func() error { // a later version, whose step fails
			was := steps
			defer func() { steps = was }()
			steps = slices.Concat(steps, []string{"INSERT INTO missing VALUES (1);"})
			if _, err := Open(path); err == nil {
				return errors.New("the step does not fail")
			}
			return nil
		},
	} {
		write(newCopy(path), string(copied))
		write(earlier, "earlier")
		if err := next(); err != nil {
			t.Fatal(err)
		}
		named := open080(t, earlier)
		same(t, "version of the copy", versionIn(t, named), firstVersion)
		same(t, "rows of the copy", rowsOf(t, named, nil), rows)
		named.Close()
	}

	// What a later version has left that was cut off before the commit, whole or not.
	whole := filepath.Join(t.TempDir(), "whole")
	if _, err := db.Exec("VACUUM INTO ?", whole); err != nil {
		t.Fatal(err)
	}
	present, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	for name, left := range map[string]string{"whole": string(present), "empty": "", "without its beginning": strings.Repeat("\x00", 4096)} {
		write(newCopy(path), left)
		write(earlier, "earlier")
		openAt(t, path).Close()
		isEarlier("beside one that is " + name)
	}
}

// failCommitAt is the database whose next steps cannot be committed.
var failCommitAt atomic.Pointer[string]

func init() {
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		conn.(sqlite.HookRegisterer).RegisterCommitHook(func() int32 {
			if path := failCommitAt.Load(); path != nil {
				if info, err := os.Stat(newCopy(*path)); err == nil && info.Size() > 0 {
					return 1
				}
			}
			return 0
		})
		return nil
	})
}

func TestADatabaseFromBefore080OrOfALaterVersionIsRefused(t *testing.T) {
	withSteps(t, addColumn)
	for _, version := range []int{firstVersion - 1, schemaVersion() + 1} {
		path, db := from080(t)
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path); !errors.As(err, new(*OtherVersionError)) {
			t.Errorf("version %d: %v", version, err)
		}
		same(t, "version", versionIn(t, db), version)
	}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n%v\nwant\n%v", what, got, want)
	}
}

// withSteps adds steps, and takes them and what the test has made of the schema back at its end.
func withSteps(t *testing.T, those ...string) {
	wasSteps, wasSchema := steps, schema
	t.Cleanup(func() { steps, schema = wasSteps, wasSchema })
	steps = slices.Concat(steps, those)
}

// from080 returns a new database that is as version 0.8.0 has made it.
func from080(t *testing.T) (path string, db *sql.DB) {
	t.Helper()
	data, err := os.ReadFile("testdata/0.8.0.sql")
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "panel.db")
	db = open080(t, path)
	if _, err := db.Exec(string(data)); err != nil {
		t.Fatal(err)
	}
	return path, db
}

// open080 opens a database as it is, without any step.
func open080(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := connect(path, "foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func versionIn(t *testing.T, db *sql.DB) int {
	t.Helper()
	version, err := versionOf(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// plain is a statement of the schema without comments, spaces and quotes around names, in which SQLite writes a changed table
// differently. Values stay as they are.
func plain(statement string) string {
	return regexp.MustCompile(`('(?:[^']|'')*')|--.*|"|\s`).ReplaceAllString(statement, "$1")
}

func TestPlainKeepsValues(t *testing.T) {
	column := func(value string) string {
		return plain("ALTER TABLE \"a\" ADD COLUMN b TEXT DEFAULT " + value + " -- it's\n;")
	}
	for value, other := range map[string]string{"''": "' '", "'a b'": "'ab'", `'"'`: "''", "'--x'": "'--y'", "'a'' b'": "'a''b'"} {
		if column(value) == column(other) {
			t.Errorf("DEFAULT %s and DEFAULT %s look the same: %s", value, other, column(value))
		}
	}
	same(t, "plain", column("''"), "ALTERTABLEaADDCOLUMNbTEXTDEFAULT'';")
}

// schemaOf returns the statements that make the tables and indexes of a database, sorted.
func schemaOf(t *testing.T, db *sql.DB) (statements []string) {
	t.Helper()
	for _, statement := range query(t, db, "SELECT sql FROM sqlite_master WHERE sql IS NOT NULL").rows {
		statements = append(statements, plain(statement))
	}
	slices.Sort(statements)
	return statements
}

// isAsNew compares the tables, columns, indexes and constraints of a database with those of a new one.
func isAsNew(t *testing.T, db *sql.DB) {
	t.Helper()
	fresh := openTemp(t).db
	same(t, "version", versionIn(t, db), versionIn(t, fresh))
	got, want := schemaOf(t, db), schemaOf(t, fresh)
	same(t, "after the steps, and not in schema.sql", slices.DeleteFunc(slices.Clone(got), func(s string) bool { return slices.Contains(want, s) }), []string{})
	same(t, "in schema.sql, and not after the steps", slices.DeleteFunc(slices.Clone(want), func(s string) bool { return slices.Contains(got, s) }), []string{})
}

type content struct{ columns, rows []string }

// rowsOf returns what is in each table, sorted, or in the tables and columns that there were before.
func rowsOf(t *testing.T, db *sql.DB, before map[string]content) map[string]content {
	t.Helper()
	if before == nil {
		before = map[string]content{}
		for _, table := range query(t, db, "SELECT name FROM sqlite_master WHERE type = 'table'").rows {
			before[table] = content{columns: []string{"*"}}
		}
	}
	found := map[string]content{}
	for table, had := range before {
		found[table] = query(t, db, "SELECT "+strings.Join(had.columns, ", ")+" FROM "+table)
	}
	return found
}

// query returns the rows of a query, each as one text.
func query(t *testing.T, db *sql.DB, q string) (c content) {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if c.columns, err = rows.Columns(); err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		values, into := make([]any, len(c.columns)), make([]any, len(c.columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		c.rows = append(c.rows, strings.TrimSuffix(fmt.Sprintln(values...), "\n"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(c.rows)
	return c
}
