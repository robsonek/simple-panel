package store

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
)

// schema is the whole database. It is made at the first start of the panel.
//
//go:embed schema.sql
var schema string

// firstVersion is what the databases of version 0.8.0 of the panel have as the user_version of SQLite. Those from before
// are refused.
const firstVersion = 102

// steps bring the database of an earlier version of the panel along, as SQL without BEGIN and COMMIT: the first one makes
// version 103 of 102, the next one 104, and so on. Whoever changes schema.sql adds the one that does the same, for example
//
//	//go:embed steps/103.sql
//	var step103 string
//
//	var steps = []string{step103}
//
// One that is in a release never changes again.
var steps []string

// schemaVersion is the user_version of a database with this schema.
func schemaVersion() int { return firstVersion + len(steps) }

// makeSchema gives a new database its tables. All of them come at once, or none.
func makeSchema(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, nil, func(tx *sql.Tx) error {
		version, err := versionOf(ctx, tx)
		if err != nil || version == schemaVersion() {
			return err
		}
		if version != 0 {
			return &OtherVersionError{version, schemaVersion()}
		}
		_, err = tx.ExecContext(ctx, schema+setVersion())
		return err
	})
}

func versionOf(ctx context.Context, db queryer) (version int, err error) {
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

func setVersion() string { return fmt.Sprintf("\nPRAGMA user_version = %d;", schemaVersion()) }

// takeAlong brings the database of an earlier version of the panel to this schema: with all steps, or it stays as it was. The
// caller holds the lock of lockDir. Every other database stays as it is.
func takeAlong(ctx context.Context, path string) error {
	// With foreign keys, a step that makes a table anew would delete all that refers to its rows. SQLite cannot turn them
	// off in a transaction, so this has a connection of its own, and looks at them at the end.
	db, err := connect(path, "foreign_keys(OFF)")
	if err != nil {
		return err
	}
	defer db.Close()
	version, err := versionOf(ctx, db)
	if err != nil || version < firstVersion || version >= schemaVersion() {
		return err
	}
	release, err := LockForPanel(path)
	if errors.Is(err, ErrInUse) { // for a moment during an update, when a command of root comes before the restart
		return fmt.Errorf("the panel still runs in its version from before the update, restart it with \"sudo systemctl restart simple-panel.service\": %w", err)
	}
	if err != nil {
		return err
	}
	defer release()
	err = inTx(ctx, db, nil, func(tx *sql.Tx) error {
		for i, step := range steps[version-firstVersion:] {
			if _, err := tx.ExecContext(ctx, step); err != nil {
				return fmt.Errorf("version %d: %w", version+i+1, err)
			}
		}
		var table string
		err := tx.QueryRowContext(ctx, `SELECT "table" FROM pragma_foreign_key_check`).Scan(&table)
		if err == nil {
			return fmt.Errorf("the table %s refers to rows that are gone", table)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, setVersion()); err != nil {
			return err
		}
		// Last, so that a step that fails at every start neither writes a copy each time nor takes the place of an earlier one.
		// Another connection sees the database as it is until the commit.
		if err := keepBefore(ctx, db, path); err != nil {
			return fmt.Errorf("there is no copy of it for the case that something goes wrong: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("it could not be changed for this version and is as it was: %w", err)
	}
	return nil
}

// keepBefore copies a database, as it was before the steps, next to it and in the place of the copy from the time before, so
// that a mistake in one can be repaired.
func keepBefore(ctx context.Context, db *sql.DB, path string) error {
	name := path + "-before"
	f, err := os.OpenFile(name+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // SQLite takes a file that is empty
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", f.Name())
	if err := cmp.Or(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}
