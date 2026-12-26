package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLookOnlyReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	if _, err := Look(t.Context(), path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without a database: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("it has made one")
	}
	panel, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := panel.HideAdvice(t.Context(), "swap", "make"); err != nil {
		t.Fatal(err)
	}
	for _, runs := range []bool{true, false} { // the panel, which has the file open then
		if !runs {
			panel.Close()
		}
		look, err := Look(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if hidden, err := look.HiddenAdvice(t.Context()); err != nil || hidden["swap"] != "make" {
			t.Errorf("the panel runs: %v: %v, %v", runs, hidden, err)
		}
		if err := look.HideAdvice(t.Context(), "clock", "x"); err == nil {
			t.Errorf("the panel runs: %v: it can write", runs)
		}
		if err := look.AppendAudit(t.Context(), AuditEntry{At: time.Now(), Action: "x"}); err == nil {
			t.Errorf("the panel runs: %v: it can write into the audit log", runs)
		}
		look.Close()
	}
}

// Whoever opens the database for the panel holds a lock on its directory. A site can have this called as often as it
// likes, so it must neither take that nor wait for it.
func TestLookWaitsForNobodyWhoOpensTheDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	panel, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer panel.Close()
	unlock, err := lockDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan error, 1)
	go func() {
		look, err := Look(t.Context(), path)
		if err == nil {
			look.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it waits")
	}
}

func TestLookRefusesAnotherVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	panel, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer panel.Close()
	var now int
	if err := panel.db.QueryRow("PRAGMA user_version").Scan(&now); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{now - 1, now + 1} {
		if _, err := panel.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
			t.Fatal(err)
		}
		if _, err := Look(t.Context(), path); !errors.As(err, new(*OtherVersionError)) {
			t.Errorf("version %d: %v", version, err)
		}
		var after int
		if err := panel.db.QueryRow("PRAGMA user_version").Scan(&after); err != nil || after == now {
			t.Errorf("it has changed the version to %d, %v", after, err)
		}
	}
}
