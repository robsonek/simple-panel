package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "panel.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Still in the WAL file only.
	if err := db.AppendAudit(t.Context(), AuditEntry{At: time.Now(), Actor: "admin", Action: "test"}); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(dir, "copy-OLD.tmp")
	if err := os.WriteFile(left, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var copied bytes.Buffer
	if err := Copy(t.Context(), path, &copied); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(other, copied.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if entries, err := second.ListAudit(t.Context(), 0, 10); err != nil || len(entries) != 1 {
		t.Errorf("entries of the copy: %+v, %v", entries, err)
	}
	if names, _ := filepath.Glob(filepath.Join(dir, "copy-*")); len(names) > 0 {
		t.Errorf("left: %q", names)
	}
	if err := Copy(t.Context(), filepath.Join(dir, "missing.db"), &copied); err == nil {
		t.Error("a database that does not exist was copied")
	}
}
