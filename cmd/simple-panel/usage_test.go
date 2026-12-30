package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
)

// counts runs the count for these directories in dir and returns what it says.
func counts(t *testing.T, dir, seconds string, names ...string) (found api.CountedUsage) {
	t.Helper()
	var out, stderr strings.Builder
	if code := fsop(1000, append([]string{"usage", dir, ".", seconds}, names...), nil, &out, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr.String())
	}
	if err := json.Unmarshal([]byte(out.String()), &found); err != nil {
		t.Fatal(err)
	}
	return found
}

func onDisk(t *testing.T, paths ...string) (bytes int64) {
	t.Helper()
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		bytes += info.Sys().(*syscall.Stat_t).Blocks * 512
	}
	return bytes
}

func TestCountUsage(t *testing.T) {
	root := t.TempDir()
	in := func(path string) string { return filepath.Join(root, path) }
	for _, dir := range []string{"files/a/b", "files/closed", "outside", "redis0"} {
		if err := os.MkdirAll(in(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, size := range map[string]int{"files/a/one": 100_000, "files/a/b/two": 1, "files/closed/hidden": 50_000, "outside/large": 1_000_000, "redis0/dump.rdb": 5000} {
		if err := os.WriteFile(in(path), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, to := range map[string]string{"files/link": in("outside"), "files/a/around": ".."} {
		if err := os.Symlink(to, in(name)); err != nil {
			t.Fatal(err)
		}
	}
	// Both of these make it look larger than it is, and the second one would keep whoever opens it waiting.
	holes, err := os.Create(in("files/holes"))
	if err != nil {
		t.Fatal(err)
	}
	if err := holes.Truncate(1 << 40); err != nil {
		t.Fatal(err)
	}
	if err := holes.Close(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(in("files/pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := []string{in("files"), in("files/a"), in("files/a/b"), in("files/closed"), in("files/a/one"), in("files/a/b/two"), in("files/closed/hidden"), in("files/link"), in("files/a/around"), in("files/holes"), in("files/pipe")}

	got := counts(t, root, "60", "files", "redis0", "gone")
	if want := onDisk(t, plain...); got.Bytes["files"] != want || got.AtLeast {
		t.Errorf("%+v, want %d", got, want)
	}
	if want := onDisk(t, in("redis0"), in("redis0/dump.rdb")); got.Bytes["redis0"] != want || len(got.Bytes) != 2 {
		t.Errorf("%+v, want %d for redis0 and nothing for what is not there", got, want)
	}

	// More names of a file are no more files. Rounding may take a byte.
	for i := range 7 {
		if err := os.Link(in("files/a/one"), in(fmt.Sprintf("files/a/b/again%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	got = counts(t, root, "60", "files")
	if want := onDisk(t, plain...); max(got.Bytes["files"], want)-min(got.Bytes["files"], want) > 1 {
		t.Errorf("with hard links %+v, want %d bytes", got, want)
	}

	if os.Getuid() != 0 {
		if err := os.Chmod(in("files/closed"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(in("files/closed"), 0o755) })
		if closed := counts(t, root, "60", "files"); !closed.AtLeast || closed.Bytes["files"] > got.Bytes["files"]-50_000 {
			t.Errorf("with a closed directory %+v", closed)
		}
		// All of it: the agent knows from this that nothing was counted.
		if err := os.Chmod(in("files"), 0); err != nil {
			t.Fatal(err)
		}
		got := counts(t, root, "60", "files", "redis0")
		if err := os.Chmod(in("files"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, has := got.Bytes["files"]; has || !got.AtLeast || got.Bytes["redis0"] == 0 {
			t.Errorf("closed as a whole: %+v", got)
		}
	}
}

func TestCountUsageHasAnEnd(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "files", strings.Repeat("d/", 20)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "files", strings.Repeat("d/", 10), "large"), make([]byte, 100_000), 0o644); err != nil {
		t.Fatal(err)
	}
	old := usageDepth
	usageDepth = 5
	got := counts(t, root, "60", "files")
	if usageDepth = old; got.Bytes["files"] >= 100_000 || !got.AtLeast {
		t.Errorf("with a limit of 5: %+v", got)
	}
	if got := counts(t, root, "0", "files", "files"); got.Bytes["files"] >= 100_000 || !got.AtLeast {
		t.Errorf("without time: %+v", got)
	}
	if got := counts(t, root, "60", "files"); got.Bytes["files"] < 100_000 || got.AtLeast {
		t.Errorf("all of it: %+v", got)
	}

	// It rests as long as it has worked.
	var rested time.Duration
	c := counter{began: time.Now().Add(-time.Hour), until: time.Now().Add(time.Hour), rest: func(d time.Duration) { rested += d }}
	if c.over() || rested < time.Hour || c.over() || rested > 2*time.Hour {
		t.Errorf("rested %s", rested)
	}
}

func TestNothingElseIsCounted(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		t.Fatal(err)
	}
	c := counter{until: time.Now().Add(time.Minute), rest: func(time.Duration) {}}
	for _, name := range []string{"a", "b"} {
		top, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if next := c.look(top, name, deviceID(st.Dev)+1, 1); next != nil || c.bytes != 0 || !c.atLeast {
			t.Errorf("%s is on another disk and was counted: %+v", name, c)
		}
		c.atLeast = false
		if next := c.look(top, "gone", deviceID(st.Dev), 1); next != nil || c.atLeast {
			t.Error("what is gone is missing in the number")
		}
		top.Close()
	}
}

func TestUsageTakesOnlyNames(t *testing.T) {
	for _, args := range [][]string{{"."}, {".", "60"}, {".", "60", "../x"}, {".", "60", "a/b"}, {".", "60", ".."}, {"a", "60", "x"}, {".", "-1", "x"}, {".", "x", "x"}} {
		if _, ok := parseFsop(append([]string{"usage", "/a"}, args...)); ok {
			t.Errorf("%q was accepted", args)
		}
	}
}
