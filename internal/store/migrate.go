package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
)

// The files are applied in the order of their names. Never edit one that has
// been released: add another.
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

func applyMigration(ctx context.Context, db *sql.DB, dir fs.FS, name string, version int) error {
	script, err := fs.ReadFile(dir, name)
	if err != nil {
		return err
	}
	return inTx(ctx, db, nil, func(tx *sql.Tx) error {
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
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version+1))
		return err
	})
}
