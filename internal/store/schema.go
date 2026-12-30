package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

// schema is the whole database. It is made at the first start of the panel.
//
//go:embed schema.sql
var schema string

// schemaVersion is what a database with this schema has as the user_version of SQLite. A program refuses one with
// another version: before version 1.0 there is no way from one to the next.
const schemaVersion = 100

// makeSchema gives a new database its tables. All of them come at once, or none.
func makeSchema(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, nil, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version == schemaVersion {
			return err
		}
		if version != 0 {
			return &OtherVersionError{version, schemaVersion}
		}
		_, err := tx.ExecContext(ctx, schema+fmt.Sprintf("\nPRAGMA user_version = %d;", schemaVersion))
		return err
	})
}
