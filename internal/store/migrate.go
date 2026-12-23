package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
)

// The files are applied in the order of their names. Never edit one that a database
// may have applied, because that database never sees the change: add another.
//
// Foreign keys are off while a file runs, and all of them are checked at its end. So
// it can replace a table that others refer to without losing their rows, the way
// https://www.sqlite.org/lang_altertable.html#otheralter describes.
//
//go:embed migrations/*.sql
var migrations embed.FS

// migrate applies the files in dir that the database has not seen yet, each in
// its own transaction. SQLite's user_version counts the applied ones.
func migrate(ctx context.Context, db *sql.DB, dir fs.FS) error {
	names, err := fs.Glob(dir, "*.sql")
	if err != nil {
		return err
	}
	for {
		var version int
		if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > len(names) {
			return fmt.Errorf("the database has version %d, newer than this program, which knows %d", version, len(names))
		}
		if version == len(names) {
			return nil
		}
		if err := applyMigration(ctx, db, dir, names[version], version); err != nil {
			return fmt.Errorf("migration %s: %w", names[version], err)
		}
	}
}

func applyMigration(ctx context.Context, db *sql.DB, dir fs.FS, name string, version int) (err error) {
	script, err := fs.ReadFile(dir, name)
	if err != nil {
		return err
	}
	// SQLite ignores this setting within a transaction. It belongs to a connection,
	// which goes back to all others afterwards.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	defer func() {
		_, on := conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON")
		err = errors.Join(err, on)
	}()
	return inTx(ctx, conn, nil, func(tx *sql.Tx) error {
		// Another process may have applied it while this one waited for the lock.
		var current int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
			return err
		}
		if current != version {
			return nil
		}
		if _, err := tx.ExecContext(ctx, string(script)); err != nil {
			return err
		}
		if err := checkReferences(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version+1))
		return err
	})
}

// checkReferences fails if a row refers to one that does not exist.
func checkReferences(ctx context.Context, tx *sql.Tx) error {
	var table, parent string
	var row sql.NullInt64
	var key int
	err := tx.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&table, &row, &parent, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("a row of %s refers to one of %s that does not exist", table, parent)
}
