package store

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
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
	if err != nil || version < firstVersion || version > schemaVersion() {
		return err
	}
	nameCopy(path, version) // that of the last steps, if the panel was cut off right after their commit
	if version == schemaVersion() {
		return nil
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
		if err := keepBefore(ctx, db, newCopy(path)); err != nil {
			return fmt.Errorf("there is no copy of it for the case that something goes wrong: %w", err)
		}
		return nil
	})
	if err != nil {
		_ = os.Remove(newCopy(path)) // the next try writes it anew
		return fmt.Errorf("it could not be changed for this version and is as it was: %w", err)
	}
	nameCopy(path, schemaVersion())
	return nil
}

// newCopy is the copy of a database until the steps count. Only then does it take the place of the copy from the time before.
func newCopy(path string) string { return path + "-before.tmp" }

// keepBefore copies a database, as it was before the steps, so that a mistake in one can be repaired.
func keepBefore(ctx context.Context, db *sql.DB, name string) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // SQLite takes a file that is empty
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", name)
	return cmp.Or(err, f.Sync(), f.Close())
}

// nameCopy puts the new copy, if there is one, in the place of that from the time before. version is that of the database. A copy
// that is not of an earlier one is from steps that never counted, and may be half written: it goes. The panel starts without any
// of this, and the next start tries it again.
func nameCopy(path string, version int) {
	f, err := os.Open(newCopy(path))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err == nil {
		var has [4]byte // the user_version, see https://www.sqlite.org/fileformat.html
		_, err = f.ReadAt(has[:], 60)
		f.Close()
		switch of := binary.BigEndian.Uint32(has[:]); {
		case err != nil && !errors.Is(err, io.EOF):
		case of >= firstVersion && of < uint32(version):
			err = os.Rename(newCopy(path), path+"-before")
		default:
			err = os.Remove(newCopy(path))
		}
	}
	if err != nil {
		slog.Error("the copy of the database from before the update has not got its name", "error", err)
	}
}
