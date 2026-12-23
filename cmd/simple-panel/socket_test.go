package main

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	ln, release, err := listenSocket(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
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
	ln, release, err := listenSocket(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	release()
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
		if ln, _, err := listenSocket(path, os.Getgid()); err == nil {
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
		if ln, _, err := listenSocket(filepath.Join(dir, "s"), os.Getgid()); err == nil {
			ln.Close()
			t.Errorf("listening in a directory with mode %v", mode)
		}
	}
	if os.Getuid() != 0 {
		if ln, _, err := listenSocket("/etc/sp-test.sock", os.Getgid()); err == nil || !strings.Contains(err.Error(), "owned") {
			if err == nil {
				ln.Close()
			}
			t.Errorf("directory of another user: %v", err)
		}
	}
}

// Whoever can rename a directory above the socket could put another one in its
// place, whatever the mode of the last one is.
func TestListenSocketRefusesAReplaceablePath(t *testing.T) {
	dir := socketDir(t)
	open := filepath.Join(dir, "open")
	own := filepath.Join(open, "own")
	if err := os.MkdirAll(own, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(own, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"open/own", "link", "open/new", "open/new/deeper"} {
		if ln, _, err := listenSocket(filepath.Join(dir, sub, "s"), os.Getgid()); err == nil {
			ln.Close()
			t.Errorf("listening in %s", sub)
		}
	}
	if _, err := os.Lstat(filepath.Join(open, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a directory was created in a place that is not trusted: %v", err)
	}

	// As in /tmp, nobody can replace what belongs to others there.
	if err := os.Chmod(open, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	ln, release, err := listenSocket(filepath.Join(dir, "link", "s"), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	release()
}

// Processes that start at the same time all see that nobody listens on the socket
// that a dead one has left. One of them gets it and keeps it.
func TestListenSocketStartedTwice(t *testing.T) {
	path := filepath.Join(socketDir(t), "s")
	for range 50 {
		stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		stale.SetUnlinkOnClose(false)
		stale.Close()

		var wg sync.WaitGroup
		listeners := make([]net.Listener, 8)
		releases := make(chan func(), len(listeners))
		for i := range listeners {
			wg.Go(func() {
				ln, release, err := listenSocket(path, os.Getgid())
				if err == nil {
					listeners[i] = ln
					releases <- release
				}
			})
		}
		wg.Wait()
		listeners = slices.DeleteFunc(listeners, func(ln net.Listener) bool { return ln == nil })
		if len(listeners) != 1 {
			t.Fatalf("%d processes listen, want 1", len(listeners))
		}
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatalf("the process that listens has lost its socket: %v", err)
		}
		conn.Close()
		listeners[0].Close()
		(<-releases)()
	}
}

// A program that stops closes its socket first and then finishes what it does. Another
// one that starts meanwhile would do something at the same time.
func TestListenSocketWhileAnotherIsStopping(t *testing.T) {
	path := filepath.Join(socketDir(t), "s")
	ln, release, err := listenSocket(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if ln, _, err := listenSocket(path, os.Getgid()); err == nil {
		ln.Close()
		t.Error("another process listens although the first has not ended")
	} else if !strings.Contains(err.Error(), "not ended") {
		t.Errorf("error = %v", err)
	}
	release()
	ln, release, err = listenSocket(path, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	release()
}

// What is there already may be a link that somebody else has just made in /tmp.
func TestMakeDirsFollowsNoLinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(socketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(dir, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(dir, "new")); err != nil {
		t.Fatal(err)
	}
	if _, err := makeDirs(dir, slices.All([]string{"new", "deeper"})); err == nil {
		t.Error("no error")
	}
	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) > 0 {
		t.Errorf("created through the link: %v, %v", entries, err)
	}
}
