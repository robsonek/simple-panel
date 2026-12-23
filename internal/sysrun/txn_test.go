package sysrun

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTxnRollbackRestoresEverything(t *testing.T) {
	dir := t.TempDir()
	changed, created, removed := filepath.Join(dir, "changed"), filepath.Join(dir, "created"), filepath.Join(dir, "removed")
	mustWrite(t, changed, "old", 0o640)
	mustWrite(t, removed, "gone", 0o604)

	var txn Txn
	for _, err := range []error{
		txn.Write(changed, []byte("new"), 0o600),
		txn.Write(changed, []byte("newer"), 0o644), // the first original counts
		txn.Write(created, []byte("fresh"), 0o644),
		txn.Remove(removed),
		txn.Remove(filepath.Join(dir, "never existed")),
		txn.Remove(filepath.Join(dir, "no directory", "either")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	checkFile(t, changed, "newer", 0o644)
	checkFile(t, created, "fresh", 0o644)
	checkMissing(t, removed)

	if err := txn.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkFile(t, changed, "old", 0o640)
	checkFile(t, removed, "gone", 0o604)
	checkNames(t, dir, "changed", "removed")
}

func TestTxnRollbackIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf")
	mustWrite(t, path, "old", 0o640)
	var txn Txn
	if err := txn.Write(path, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(); err != nil {
		t.Fatal(err)
	}
	// A change made after the rollback is not part of the transaction.
	mustWrite(t, path, "later", 0o600)
	if err := txn.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkFile(t, path, "later", 0o600)
}

func TestTxnRollbackAfterFailedWrite(t *testing.T) {
	skipIfRoot(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	locked := filepath.Join(dir, "locked")
	second := filepath.Join(locked, "second")
	mustWrite(t, first, "old", 0o640)
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, second, "old", 0o640)
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	var txn Txn
	if err := txn.Write(first, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := txn.Write(second, []byte("new"), 0o644); err == nil {
		t.Fatal("writing into a read-only directory succeeded")
	}
	// The second file never changed, so not being able to write it is no error.
	if err := txn.Rollback(); err != nil {
		t.Errorf("Rollback: %v", err)
	}
	checkFile(t, first, "old", 0o640)
	checkFile(t, second, "old", 0o640)
}

func TestTxnRollbackReportsAllErrorsAndCanBeRetried(t *testing.T) {
	skipIfRoot(t)
	dir := t.TempDir()
	free := filepath.Join(dir, "free")
	mustWrite(t, free, "old", 0o640)

	var txn Txn
	var locked, paths []string
	for _, name := range []string{"a", "b"} {
		sub := filepath.Join(dir, name)
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(sub, 0o700) })
		locked = append(locked, sub)
		paths = append(paths, filepath.Join(sub, "conf"))
	}
	mustWrite(t, paths[0], "old", 0o640) // the other one is created
	for _, path := range append([]string{free}, paths...) {
		if err := txn.Write(path, []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, sub := range locked {
		if err := os.Chmod(sub, 0o500); err != nil {
			t.Fatal(err)
		}
	}

	err := txn.Rollback()
	if err == nil {
		t.Fatal("Rollback in read-only directories succeeded")
	}
	for _, path := range paths {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error does not mention %s: %v", path, err)
		}
	}
	checkFile(t, free, "old", 0o640)

	for _, sub := range locked {
		if err := os.Chmod(sub, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := txn.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkFile(t, paths[0], "old", 0o640)
	checkMissing(t, paths[1])
}

// A created file that vanished together with its directory needs no rollback.
func TestTxnRollbackWithoutTheDirectory(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	var txn Txn
	if err := txn.Write(filepath.Join(sub, "created"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(); err != nil {
		t.Error(err)
	}
}

func TestTxnRefusesSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	mustWrite(t, target, "old", 0o640)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	var txn Txn
	if err := txn.Write(link, []byte("new"), 0o644); !errors.Is(err, ErrNotRegular) {
		t.Errorf("Write = %v, want ErrNotRegular", err)
	}
	if err := txn.Remove(link); !errors.Is(err, ErrNotRegular) {
		t.Errorf("Remove = %v, want ErrNotRegular", err)
	}
	if err := txn.Remove("relative"); err == nil {
		t.Error("Remove accepted a relative path")
	}
	if err := txn.Rollback(); err != nil {
		t.Error(err)
	}
	checkFile(t, target, "old", 0o640)
	checkNames(t, dir, "link", "target")
}
