package main

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// socketDir returns a directory with a path short enough for a socket on macOS.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sp-agent-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestListenSocketPermissions(t *testing.T) {
	path := filepath.Join(socketDir(t), "run", "agent.sock")
	ln, err := listenSocket(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for p, want := range map[string]fs.FileMode{
		path:               fs.ModeSocket | 0o660,
		filepath.Dir(path): fs.ModeDir | 0o755,
	} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s is %v, want %v", p, info.Mode(), want)
		}
	}
	if gid := lstat(t, path).Gid; gid != uint32(os.Getgid()) {
		t.Errorf("group = %d, want %d", gid, os.Getgid())
	}
}

func lstat(t *testing.T, path string) *syscall.Stat_t {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t)
}

func TestListenSocketReplacesAStaleSocket(t *testing.T) {
	path := filepath.Join(socketDir(t), "s")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	ln, err := listenSocket(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket is still there after closing: %v", err)
	}
}

func TestListenSocketLeavesOtherThingsAlone(t *testing.T) {
	dir := socketDir(t)
	live := filepath.Join(dir, "live")
	ln, err := net.Listen("unix", live)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(live, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{live, file, link} {
		before := lstat(t, path).Ino
		if ln, err := listenSocket(path, os.Getgid()); err == nil {
			ln.Close()
			t.Errorf("%s was replaced", path)
			continue
		}
		if after := lstat(t, path).Ino; after != before {
			t.Errorf("%s was replaced", path)
		}
	}
}

// Whoever can write to the directory could swap the socket for a link while
// root changes its owner and mode.
func TestListenSocketRefusesAWritableDirectory(t *testing.T) {
	for _, mode := range []fs.FileMode{0o775, 0o757} {
		dir := socketDir(t)
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if ln, err := listenSocket(filepath.Join(dir, "s"), os.Getgid()); err == nil {
			ln.Close()
			t.Errorf("listening in a directory with mode %v", mode)
		}
	}
	if os.Getuid() != 0 {
		if ln, err := listenSocket("/etc/sp-test.sock", os.Getgid()); err == nil || !strings.Contains(err.Error(), "owned") {
			if err == nil {
				ln.Close()
			}
			t.Errorf("directory of another user: %v", err)
		}
	}
}
