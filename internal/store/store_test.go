package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

var testTime = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

func openTemp(t *testing.T) *Store {
	t.Helper()
	return openAt(t, filepath.Join(t.TempDir(), "panel.db"))
}

func openAt(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *Store) mustExec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func TestOpenCreatesPrivateFiles(t *testing.T) {
	// The characters have a meaning in a URI and must not change the path.
	path := filepath.Join(t.TempDir(), "a b?c#d%20&e.db")
	s := openAt(t, path)
	s.mustExec(t, "INSERT INTO settings (key, value) VALUES ('k', 'v')")
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", filepath.Base(name), info.Mode().Perm())
		}
	}
}

func TestOpenReportsAMissingDirectory(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "missing", "panel.db")); err == nil {
		t.Fatal("Open succeeded")
	}
}

func TestPragmasApplyToEveryConnection(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	// Connections held at the same time are distinct ones.
	for i := range maxConns {
		c, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for pragma, want := range map[string]string{
			"journal_mode": "wal", "foreign_keys": "1", "busy_timeout": "5000",
		} {
			var got string
			if err := c.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("connection %d: %s = %s, want %s", i, pragma, got, want)
			}
		}
	}
}

// A deferred transaction would start without the lock, and fail instead of
// waiting when it turns from reading to writing.
func TestWriteTransactionsStartImmediate(t *testing.T) {
	s := openTemp(t)
	err := s.write(t.Context(), func(*sql.Tx) error {
		c, err := s.db.Conn(t.Context())
		if err != nil {
			return err
		}
		defer c.Close()
		if _, err := c.ExecContext(t.Context(), "PRAGMA busy_timeout = 0"); err != nil {
			return err
		}
		defer c.ExecContext(context.Background(), "PRAGMA busy_timeout = 5000")
		if _, err := c.ExecContext(t.Context(), "INSERT INTO settings (key, value) VALUES ('k', 'v')"); err == nil {
			t.Error("another connection could write during a write transaction")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReopenKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	s := openAt(t, path)
	s.mustExec(t, "INSERT INTO settings (key, value) VALUES ('k', 'v')")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openAt(t, path)
	var got string
	if err := s.db.QueryRow("SELECT value FROM settings WHERE key = 'k'").Scan(&got); err != nil || got != "v" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestConcurrentFirstOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			s, err := Open(path)
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		})
	}
	wg.Wait()
}

// TestMain lets the test binary act as another process that opens a database.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "open" {
		s, err := Open(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		s.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestConcurrentFirstOpenByProcesses(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		path := filepath.Join(t.TempDir(), "panel.db")
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				res, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: self, Args: []string{"open", path}})
				if err != nil {
					t.Errorf("%v: %s", err, res.Stderr)
				}
			})
		}
		wg.Wait()
	}
}

func TestADatabaseOfAnotherVersionIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	s := openAt(t, path)
	s.mustExec(t, "PRAGMA user_version = 999")
	s.Close()
	if _, err := Open(path); !errors.As(err, new(*OtherVersionError)) {
		t.Fatalf("got %v, want a refusal", err)
	}
}

func TestSchema(t *testing.T) {
	s := openTemp(t)
	for _, table := range []string{
		"users", "recovery_codes", "passkeys", "sessions", "setup_tokens", "sites", "site_names",
		"cron_jobs", "ssh_keys", "redis_instances", "programs", "firewall_ports", "jobs", "job_log", "audit", "settings",
	} {
		var n int
		if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Error(err)
		}
	}
}

// Which databases there are is the agent's to record, and only its.
func TestSchemaHasNoListOfDatabases(t *testing.T) {
	s := openTemp(t)
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name LIKE 'databases%'").Scan(&n); err != nil || n != 0 {
		t.Errorf("%d objects, %v", n, err)
	}
}

func TestSiteNamesAreUniqueAcrossSites(t *testing.T) {
	s := openTemp(t)
	s.mustExec(t, "INSERT INTO jobs (id, op, title, payload, created_at) VALUES (1, 'op', '', 'null', 0), (2, 'op', '', 'null', 0)")
	s.mustExec(t, "INSERT INTO sites (id, domain, spec, last_job_id, created_at, updated_at) VALUES (1, 'a.example', '{}', 1, 0, 0), (2, 'b.example', '{}', 2, 0, 0)")
	s.mustExec(t, "INSERT INTO site_names (name, site_id) VALUES ('a.example', 1), ('www.a.example', 1)")
	for _, name := range []string{"www.a.example", "WWW.A.example"} {
		if _, err := s.db.Exec("INSERT INTO site_names (name, site_id) VALUES (?, 2)", name); err == nil {
			t.Errorf("%s belongs to two sites", name)
		}
	}
	if _, err := s.db.Exec("INSERT INTO site_names (name, site_id) VALUES ('c.example', 3)"); err == nil {
		t.Error("a name belongs to a site that does not exist")
	}
	s.mustExec(t, "DELETE FROM sites WHERE id = 1")
	s.mustExec(t, "INSERT INTO site_names (name, site_id) VALUES ('www.a.example', 2)")
}

// claimOldest starts the oldest job that waits.
func claimOldest(s *Store, ctx context.Context, now time.Time) (Job, error) {
	jobs, err := s.UnfinishedJobs(ctx)
	if err != nil {
		return Job{}, err
	}
	for _, job := range jobs {
		if job.Status == JobQueued {
			return s.StartJob(ctx, job.ID, now)
		}
	}
	return Job{}, ErrNotFound
}
