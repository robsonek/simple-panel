package sysrun

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func mustWrite(t *testing.T, path, content string, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // not subject to the umask
		t.Fatal(err)
	}
}

func checkFile(t *testing.T, path, content string, mode fs.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
		return
	}
	if string(data) != content {
		t.Errorf("%s contains %q, want %q", path, data, content)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Error(err)
		return
	}
	if info.Mode() != mode {
		t.Errorf("%s has mode %v, want %v", path, info.Mode(), mode)
	}
}

func checkMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s exists (%v), want it gone", path, err)
	}
}

// checkNames verifies the whole content of a directory, so that a leftover
// temporary file is noticed.
func checkNames(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if len(got) != len(want) {
		t.Errorf("%s contains %q, want %q", dir, got, want)
		return
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("%s contains %q, want %q", dir, got, want)
			return
		}
	}
}

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is not stopped by permissions")
	}
}

func TestWriteFileCreatesAndReplaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf")
	uid, gid := os.Geteuid(), os.Getegid()

	// 0666 would become 0644 if the umask were applied.
	if err := WriteFile(path, []byte("one"), 0o666, uid, gid); err != nil {
		t.Fatal(err)
	}
	checkFile(t, path, "one", 0o666)
	if err := WriteFile(path, []byte("two"), 0o640, uid, gid); err != nil {
		t.Fatal(err)
	}
	checkFile(t, path, "two", 0o640)
	checkNames(t, dir, "conf")
}

func TestWriteFileFailureKeepsTheOldFile(t *testing.T) {
	skipIfRoot(t)
	uid, gid := os.Geteuid(), os.Getegid()

	t.Run("after writing the new content", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "conf")
		mustWrite(t, path, "old", 0o640)
		if err := WriteFile(path, []byte("new"), 0o644, 0, gid); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("error = %v, want fs.ErrPermission from changing the owner", err)
		}
		checkFile(t, path, "old", 0o640)
		checkNames(t, dir, "conf")
	})

	t.Run("creating the new file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "conf")
		mustWrite(t, path, "old", 0o640)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
		if err := WriteFile(path, []byte("new"), 0o644, uid, gid); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("error = %v, want fs.ErrPermission", err)
		}
		checkFile(t, path, "old", 0o640)
	})
}

// Who compares two errors, such as the mails, would take the random name of the temporary file for another error.
func TestTheErrorDoesNotNameTheTemporaryFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write everywhere")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	err := WriteFile(filepath.Join(dir, "conf"), nil, 0o600, os.Getuid(), os.Getgid())
	if err == nil || strings.Contains(err.Error(), ".tmp") || !strings.Contains(err.Error(), "conf") || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("%v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestWriteFileRejectsInvalidArguments(t *testing.T) {
	dir := t.TempDir()
	uid, gid := os.Geteuid(), os.Getegid()
	tests := []struct {
		name     string
		path     string
		mode     fs.FileMode
		uid, gid int
	}{
		{"relative path", "conf", 0o644, uid, gid},
		{"directory path", dir + "/", 0o644, uid, gid},
		{"setuid mode", filepath.Join(dir, "conf"), 0o755 | fs.ModeSetuid, uid, gid},
		{"octal setuid", filepath.Join(dir, "conf"), 0o4755, uid, gid},
		{"no owner", filepath.Join(dir, "conf"), 0o644, -1, gid},
		{"no group", filepath.Join(dir, "conf"), 0o644, uid, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := WriteFile(tt.path, nil, tt.mode, tt.uid, tt.gid); err == nil {
				t.Error("WriteFile accepted it")
			}
			checkNames(t, dir)
		})
	}
}

func TestWriteFileRefusesSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	mustWrite(t, target, "old", 0o640)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, fifo, dir} {
		if err := WriteFile(path, []byte("new"), 0o644, os.Geteuid(), os.Getegid()); !errors.Is(err, ErrNotRegular) {
			t.Errorf("WriteFile(%s) = %v, want ErrNotRegular", path, err)
		}
	}
	checkFile(t, target, "old", 0o640)
	checkNames(t, dir, "fifo", "link", "target")
}
