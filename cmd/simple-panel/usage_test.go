package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// counts runs the count for these directories in dir and returns what it says about each, and its last line.
func counts(t *testing.T, dir, seconds string, names ...string) (of map[string][3]int64, end string) {
	t.Helper()
	var out, stderr strings.Builder
	if code := fsop(1000, append([]string{"usage", dir, ".", seconds}, names...), nil, &out, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr.String())
	}
	of = map[string][3]int64{}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	for _, line := range lines[:len(lines)-1] {
		var name string
		var n [3]int64
		if _, err := fmt.Sscanf(line, "%s %d %d %d", &name, &n[0], &n[1], &n[2]); err != nil {
			of[strings.Fields(line)[0]] = [3]int64{-1, -1, -1}
			continue
		}
		of[name] = n
	}
	return of, lines[len(lines)-1]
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

	got, end := counts(t, root, "60", "files", "redis0", "gone")
	if want := [3]int64{onDisk(t, plain...), int64(len(plain)), 0}; got["files"] != want || end != "done" {
		t.Errorf("files %v, want %v, then %q", got["files"], want, end)
	}
	if want := [3]int64{onDisk(t, in("redis0"), in("redis0/dump.rdb")), 2, 0}; got["redis0"] != want {
		t.Errorf("redis0 %v, want %v", got["redis0"], want)
	}
	if got["gone"][0] != -1 {
		t.Errorf("a directory that is not there: %v", got["gone"])
	}

	// More names of a file are no more files. Rounding may take a byte.
	for i := range 7 {
		if err := os.Link(in("files/a/one"), in(fmt.Sprintf("files/a/b/again%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	got, _ = counts(t, root, "60", "files")
	if want := onDisk(t, plain...); got["files"][1] != int64(len(plain)) || max(got["files"][0], want)-min(got["files"][0], want) > 1 {
		t.Errorf("with hard links %v, want %d bytes", got["files"], want)
	}

	if os.Getuid() != 0 {
		if err := os.Chmod(in("files/closed"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(in("files/closed"), 0o755) })
		got, _ = counts(t, root, "60", "files")
		if got["files"][1] != int64(len(plain)-1) || got["files"][2] != 1 {
			t.Errorf("with a closed directory %v", got["files"])
		}
		// All of it: the agent knows from this that nothing was counted.
		if err := os.Chmod(in("files"), 0); err != nil {
			t.Fatal(err)
		}
		got, end := counts(t, root, "60", "files")
		if err := os.Chmod(in("files"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got["files"] != [3]int64{0, 0, 1} || end != "done" {
			t.Errorf("closed as a whole: %v, %q", got["files"], end)
		}
	}
}

func TestCountUsageHasAnEnd(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "files", strings.Repeat("d/", 20)), 0o755); err != nil {
		t.Fatal(err)
	}
	old := usageDepth
	usageDepth = 5
	defer func() { usageDepth = old }()
	if got, end := counts(t, root, "60", "files"); got["files"][1] != 6 || got["files"][2] != 1 || end != "done" {
		t.Errorf("with a limit of 5: %v, %q", got["files"], end)
	}
	usageDepth = old
	if got, end := counts(t, root, "0", "files", "files"); got["files"][1] >= 21 || end != "late" {
		t.Errorf("without time: %v, %q", got["files"], end)
	}

	// It rests as long as it has worked.
	var rested time.Duration
	c := counter{began: time.Now().Add(-time.Hour), until: time.Now().Add(time.Hour), rest: func(d time.Duration) { rested += d }}
	if c.over() || rested < time.Hour || c.over() || rested > 2*time.Hour {
		t.Errorf("rested %s", rested)
	}
}

// counting is a counter at work, whose look is under the control of a test.
func counting(t *testing.T) (*counter, *os.Root, func(path string) string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return &counter{start: time.Now(), began: time.Now(), until: time.Now().Add(time.Minute), rest: func(time.Duration) {}}, root, func(path string) string { return filepath.Join(dir, path) }
}

// A site knows its own directories and can move one while they are counted, from where nobody has looked to where
// somebody has, and the other way round.
func TestADirectoryThatMovesIsNotMissing(t *testing.T) {
	oldLarge := usageLarge
	usageLarge = 4096
	defer func() { usageLarge = oldLarge }()
	for _, change := range []struct {
		name  string
		do    func(in func(string) string) error
		files float64
		moved int64
	}{
		{"nothing", func(func(string) string) error { return nil }, 7, 0},
		{"out of sight", func(in func(string) string) error { return os.Rename(in("files/unread/large"), in("files/large")) }, 5, 1},
		{"a new one", func(in func(string) string) error {
			time.Sleep(20 * time.Millisecond)
			return os.Mkdir(in("files/new"), 0o755)
		}, 7, 0},
		{"deleted", func(in func(string) string) error { return os.RemoveAll(in("files/unread/large")) }, 5, 0},
		{"out of sight, into a new one", func(in func(string) string) error {
			time.Sleep(20 * time.Millisecond)
			return errors.Join(os.Mkdir(in("files/read/new"), 0o755), os.Rename(in("files/unread/large"), in("files/read/new/large")))
		}, 5, 1},
		{"a large file", func(in func(string) string) error {
			return os.Rename(in("files/unread/large/b"), in("files/read/b"))
		}, 6, 1},
		{"a large file into a new directory", func(in func(string) string) error {
			time.Sleep(20 * time.Millisecond)
			return errors.Join(os.Mkdir(in("files/read/new"), 0o755), os.Rename(in("files/unread/large/b"), in("files/read/new/b")))
		}, 6, 1},
		{"a new large file", func(in func(string) string) error {
			time.Sleep(20 * time.Millisecond)
			return os.WriteFile(in("files/read/new"), make([]byte, 5000), 0o644)
		}, 7, 0},
		{"a small file", func(in func(string) string) error {
			return os.Rename(in("files/unread/small"), in("files/read/small"))
		}, 6, 0},
	} {
		c, root, in := counting(t)
		for _, dir := range []string{"files/read", "files/unread/large"} {
			if err := os.MkdirAll(in(dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for file, size := range map[string]int{"files/read/a": 5000, "files/unread/large/b": 5000, "files/unread/small": 0} {
			if err := os.WriteFile(in(file), make([]byte, size), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(20 * time.Millisecond)
		c.start = time.Now()
		// All names of the top are read before the first of them is looked at. The change comes when it is the turn of "unread".
		c.seen = map[uint64]bool{}
		if err := c.walk(root, "files", func(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File {
			if entry.Name() == "unread" {
				if err := change.do(in); err != nil {
					t.Fatal(err)
				}
			}
			return c.look(dir, entry, disk, depth)
		}); err != nil {
			t.Fatal(err)
		}
		c.unseen = 3 // from the first look
		if err := c.again(root, "files"); err != nil {
			t.Fatal(err)
		}
		if c.files != change.files || c.moved != change.moved || c.unseen != 3+change.moved {
			t.Errorf("%s: %v files, %d moved, %d unseen", change.name, c.files, c.moved, c.unseen)
		}
	}

	// Moved to where it is met again: it counts once. A file with two names counts with both of them, which is once.
	c, root, in := counting(t)
	if err := errors.Join(os.MkdirAll(in("files/a/large"), 0o755), os.WriteFile(in("files/a/b"), make([]byte, 5000), 0o644), os.WriteFile(in("files/c"), make([]byte, 5000), 0o644), os.Link(in("files/c"), in("files/d"))); err != nil {
		t.Fatal(err)
	}
	c.seen = map[uint64]bool{}
	if err := errors.Join(c.walk(root, "files", c.look), c.walk(root, "files/a", c.look)); err != nil || c.files != 5 {
		t.Errorf("counted twice: %v, %v", c.files, err)
	}

	// The whole count takes the second look. As soon as the second of two directories is open and not read yet, what is
	// in it goes to the first one, which is closed by then.
	c, root, in = counting(t)
	for _, dir := range []string{"files/a/of-a", "files/b/of-b"} {
		if err := os.MkdirAll(in(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	c.start = time.Now()
	seen := func(path string) bool {
		info, err := os.Lstat(in(path))
		return err == nil && c.seen[info.Sys().(*syscall.Stat_t).Ino]
	}
	oldTurn, moved := usageTurn, false
	usageTurn = 0
	defer func() { usageTurn = oldTurn }()
	c.rest = func(time.Duration) {
		for first, second := range map[string]string{"a": "b", "b": "a"} {
			if !moved && seen("files/"+first+"/of-"+first) && seen("files/"+second) {
				moved = true
				if err := os.Rename(in("files/"+second+"/of-"+second), in("files/"+first+"/of-"+second)); err != nil {
					t.Error(err)
				}
			}
		}
	}
	if err := c.count(root, "files"); err != nil || !moved || c.files != 4 || c.unseen != 1 {
		t.Errorf("moved during a count (%v): %v files, %d unseen, %v", moved, c.files, c.unseen, err)
	}

	old := usageRemembered
	usageRemembered, c.unseen = 2, 0
	defer func() { usageRemembered = old }()
	if err := c.count(root, "files"); err != nil || c.unseen != 1 {
		t.Errorf("more than can be remembered: %d unseen, %v", c.unseen, err)
	}
}

func TestNothingElseIsCounted(t *testing.T) {
	c, root, in := counting(t)
	if err := errors.Join(os.MkdirAll(in("files/a"), 0o755), os.Mkdir(in("elsewhere"), 0o755), os.Symlink("../elsewhere", in("files/link"))); err != nil {
		t.Fatal(err)
	}
	c.seen = map[uint64]bool{}
	top, err := root.Open("files")
	if err != nil {
		t.Fatal(err)
	}
	defer top.Close()
	entries, err := top.ReadDir(-1)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if next := c.look(top, entry, 1<<40, 1); next != nil || c.files != 0 {
			t.Errorf("%s is on another disk and was counted", entry.Name())
		}
	}
	if c.unseen != 2 {
		t.Errorf("%d unseen", c.unseen)
	}
	// Something else takes the place of a directory after somebody has looked at it.
	if next := c.open(int(top.Fd()), "link"); next != nil || c.unseen != 2 {
		t.Errorf("a link was followed, %d unseen", c.unseen)
	}
	if next := c.open(int(top.Fd()), "gone"); next != nil || c.unseen != 2 {
		t.Errorf("%d unseen", c.unseen)
	}
}

func TestUsageTakesOnlyNames(t *testing.T) {
	for _, args := range [][]string{{"."}, {".", "60"}, {".", "60", "../x"}, {".", "60", "a/b"}, {".", "60", ".."}, {"a", "60", "x"}, {".", "-1", "x"}, {".", "x", "x"}} {
		if _, ok := parseFsop(append([]string{"usage", "/a"}, args...)); ok {
			t.Errorf("%q was accepted", args)
		}
	}
}
