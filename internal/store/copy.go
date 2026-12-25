package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
)

// Copy writes a consistent copy of the database at path to w, while the web process
// may be using it. It needs the rights of that process and room for the copy next to
// the database. It does not touch the schema, which may be that of another version.
func Copy(ctx context.Context, path string, w io.Writer) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	// What an earlier copy has left that was killed.
	old, err := filepath.Glob(filepath.Join(filepath.Dir(path), "copy-*.tmp"))
	if err != nil {
		return err
	}
	for _, name := range old {
		_ = os.Remove(name) // the next copy tries again
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(30000)"}}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	defer db.Close()
	name := filepath.Join(filepath.Dir(path), "copy-"+rand.Text()+".tmp")
	defer os.Remove(name)
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", name); err != nil {
		return fmt.Errorf("copy the database %s: %w", path, err)
	}
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}
