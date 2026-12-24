package store

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// SQLite says the same if a database may not grow as if the disk is full.
func TestWritingOnAFullDisk(t *testing.T) {
	s := openTemp(t)
	s.db.SetMaxOpenConns(1) // the limit is for one connection
	if err := s.keepReserve(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(reservePath(s.path))
	if err != nil || info.Size() != reserveSize || info.Mode().Perm() != 0o600 {
		t.Fatalf("the reserve: %+v, %v", info, err)
	}
	s.mustExec(t, "PRAGMA max_page_count = 1")
	entry := AuditEntry{At: time.Now(), Actor: "admin", Target: strings.Repeat("x", 100_000)}
	var full *FullError
	if err := s.AppendAudit(t.Context(), entry); !errors.As(err, &full) || !full.Freed {
		t.Errorf("the first time: %v", err)
	}
	if _, err := os.Stat(reservePath(s.path)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the reserve is still there: %v", err)
	}
	if err := s.AppendAudit(t.Context(), entry); !errors.As(err, &full) || full.Freed {
		t.Errorf("the second time: %v", err)
	}
	s.mustExec(t, "PRAGMA max_page_count = 1000000")
	if err := s.AppendAudit(t.Context(), entry); err != nil {
		t.Error(err)
	}
	if err := s.keepReserve(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(reservePath(s.path)); err != nil {
		t.Errorf("the reserve does not come back: %v", err)
	}
}
