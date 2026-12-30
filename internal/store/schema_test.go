package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

// The tables come at once, or none of them.
func TestAStoppedFirstStartLeavesNothingBehind(t *testing.T) {
	was := schema
	t.Cleanup(func() { schema = was })
	path := filepath.Join(t.TempDir(), "panel.db")
	schema += "\nINSERT INTO missing VALUES (1);"
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("no error")
	}
	schema = was
	createSite(t, openAt(t, path), "a.example")
}

func TestForeignKeysAreOn(t *testing.T) {
	s := openTemp(t)
	for range maxConns {
		c, err := s.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var on int
		if err := c.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&on); err != nil || on != 1 {
			t.Errorf("foreign_keys = %d, %v", on, err)
		}
	}
}

// openWith opens a new database with these rows.
func openWith(t *testing.T, statements ...string) *Store {
	t.Helper()
	s := openTemp(t)
	for _, statement := range statements {
		s.mustExec(t, statement)
	}
	return s
}

// siteWithJob returns statements that add a static site and its job.
func siteWithJob(t *testing.T, id int, domain string) string {
	t.Helper()
	return fmt.Sprintf(`INSERT INTO jobs (id, op, title, payload, status, created_at) VALUES (%d, 'site.apply', 'Create', '{}', 'succeeded', 0);
		INSERT INTO sites (id, domain, spec, last_job_id, created_at, updated_at) VALUES (%[1]d, '%s', '%s', %[1]d, 0, 0);
		INSERT INTO site_names (name, site_id) VALUES ('%[2]s', %[1]d);`, id, domain, mustJSON(t, staticSite(t, domain)))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
