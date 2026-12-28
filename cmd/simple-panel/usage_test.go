package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// begin lets the count begin now, right after what the test has made.
func (c *counter) begin() { c.start = time.Now() }

// pass returns once whatever is made now is later than the beginning of the count, by the clock of the files as well.
func (c *counter) pass(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for i := 0; ; i++ {
		probe := filepath.Join(dir, strconv.Itoa(i))
		if err := os.Mkdir(probe, 0o755); err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Lstat(probe, &st); err != nil {
			t.Fatal(err)
		}
		if born, known := bornAt(unix.AT_FDCWD, probe, &st); !known || born.After(c.start) {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// first is the first look at a directory below root.
func (c *counter) first(t *testing.T, root *os.Root, name string, look func(*os.File, os.DirEntry, deviceID, int) *os.File) {
	t.Helper()
	top, st, err := openTop(root, name)
	if err != nil {
		t.Fatal(err)
	}
	if c.seen == nil {
		c.seen = map[uint64]bool{}
	}
	if !c.seen[st.Ino] {
		c.seen[st.Ino] = true
		c.add(&st)
	}
	c.walk(top, deviceID(st.Dev), look)
}

// A site can move something while it is counted, from where nobody has looked to where somebody has. There are two
// directories, "a" and "b", each with a directory with a large file and with a small file. When it is the turn of the
// second one, whichever that is on this file system, something of it goes to the first one, which has been read by then.
func TestWhatMovesIsNotMissing(t *testing.T) {
	const all = 9.0 // the top, and twice: a, the directory in it, the large and the small file
	oldLarge := usageLarge
	usageLarge = 4096
	defer func() { usageLarge = oldLarge }()
	for _, change := range []struct {
		name  string
		later bool // than the beginning of the count, by any clock
		do    func(first, second string) error
		files float64
		moved int64
	}{
		{"nothing", false, func(string, string) error { return nil }, all, 0},
		{"a directory", false, func(first, second string) error { return os.Rename(second+"/dir", first+"/moved") }, all - 2, 1},
		{"a directory into a new one", true, func(first, second string) error {
			return errors.Join(os.Mkdir(first+"/new", 0o755), os.Rename(second+"/dir", first+"/new/moved"))
		}, all - 2, 1},
		{"a large file", false, func(first, second string) error { return os.Rename(second+"/dir/large", first+"/moved") }, all - 1, 1},
		{"a large file into a new directory", true, func(first, second string) error {
			return errors.Join(os.Mkdir(first+"/new", 0o755), os.Rename(second+"/dir/large", first+"/new/moved"))
		}, all - 1, 1},
		{"a large file with two names, both of them", false, func(first, second string) error {
			return errors.Join(os.Rename(second+"/dir/large", first+"/moved"), os.Link(first+"/moved", first+"/again"))
		}, all - 1, 2},
		{"a small file, which nobody notices", false, func(first, second string) error { return os.Rename(second+"/small", first+"/moved") }, all - 1, 0},
		{"a new directory and a new large file", true, func(first, _ string) error {
			return errors.Join(os.Mkdir(first+"/new", 0o755), os.WriteFile(first+"/new/large", make([]byte, 5000), 0o644))
		}, all, 0},
		{"a deleted one", false, func(_, second string) error { return os.RemoveAll(second + "/dir") }, all - 2, 0},
	} {
		c, root, in := counting(t)
		for _, dir := range []string{"files/a", "files/b"} {
			if err := errors.Join(os.MkdirAll(in(dir+"/dir"), 0o755), os.WriteFile(in(dir+"/dir/large"), make([]byte, 5000), 0o644), os.WriteFile(in(dir+"/small"), nil, 0o644)); err != nil {
				t.Fatal(err)
			}
		}
		c.begin()
		first := ""
		c.first(t, root, "files", func(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File {
			name := entry.Name()
			switch {
			case name != "a" && name != "b":
			case first == "":
				first = name
			default:
				if change.later {
					c.pass(t)
				}
				if err := change.do(in("files/"+first), in("files/"+name)); err != nil {
					t.Fatal(err)
				}
			}
			return c.look(dir, entry, disk, depth)
		})
		c.unseen = 3 // from the first look
		if err := c.again(root, "files"); err != nil {
			t.Fatal(err)
		}
		if c.files != change.files || c.moved != change.moved || c.unseen != 3+change.moved {
			t.Errorf("%s: %v files, %d moved, %d unseen", change.name, c.files, c.moved, c.unseen)
		}
	}
}

// Moved to where it is met again, it counts once. A file with two names counts with both of them, which is once.
func TestNothingCountsTwice(t *testing.T) {
	oldLarge := usageLarge
	usageLarge = 4096
	defer func() { usageLarge = oldLarge }()
	c, root, in := counting(t)
	if err := errors.Join(os.MkdirAll(in("files/a/large"), 0o755), os.WriteFile(in("files/a/b"), make([]byte, 5000), 0o644), os.WriteFile(in("files/c"), make([]byte, 5000), 0o644), os.Link(in("files/c"), in("files/d"))); err != nil {
		t.Fatal(err)
	}
	c.begin()
	c.first(t, root, "files", c.look)
	c.first(t, root, "files/a", c.look)
	if c.files != 5 {
		t.Errorf("%v files", c.files)
	}
	// The second look meets all of them again, because something new is beside them, and takes none for moved.
	c.pass(t)
	if err := errors.Join(os.WriteFile(in("files/new"), nil, 0o644), os.WriteFile(in("files/a/new"), nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	if err := c.again(root, "files"); err != nil || c.unseen != 0 || c.files != 5 {
		t.Errorf("%d unseen, %v files, %v", c.unseen, c.files, err)
	}
}

// The whole count takes the second look. As soon as the second of two directories is open and not read yet, what is in
// it goes to the first one, which is closed by then.
func TestTheWholeCountLooksTwice(t *testing.T) {
	c, root, in := counting(t)
	for _, dir := range []string{"files/a/of-a", "files/b/of-b"} {
		if err := os.MkdirAll(in(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c.begin()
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

// What only the second look cannot see is said as well, and what neither can see is said once.
func TestTheSecondLookSaysWhatItCannotSee(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can look into everything")
	}
	c, root, in := counting(t)
	closed := func(name string, mode os.FileMode) {
		if err := os.Chmod(in("files/"+name), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"always", "later", "open"} {
		if err := os.MkdirAll(in("files/"+name), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { closed(name, 0o755) })
	}
	closed("always", 0)
	c.first(t, root, "files", c.look)
	if c.unseen != 1 || c.files != 4 {
		t.Errorf("the first look: %d unseen, %v files", c.unseen, c.files)
	}
	if err := c.again(root, "files"); err != nil || c.unseen != 1 {
		t.Errorf("the same twice: %d unseen, %v", c.unseen, err)
	}
	closed("later", 0)
	if err := c.again(root, "files"); err != nil || c.unseen != 2 {
		t.Errorf("one more: %d unseen, %v", c.unseen, err)
	}
}

// Only directories in which something has changed are looked at again for large files.
func TestWhatHasChanged(t *testing.T) {
	c, root, _ := counting(t)
	dir, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for ago, want := range map[time.Duration]bool{-time.Minute: true, 0: true, time.Minute: false} {
		if c.start = time.Now().Add(ago); c.changed(int(dir.Fd())) != want {
			t.Errorf("a directory of right now, and a count that began %s later", ago)
		}
	}
}

func TestNothingElseIsCounted(t *testing.T) {
	c, root, in := counting(t)
	if err := errors.Join(os.MkdirAll(in("files/a"), 0o755), os.Mkdir(in("elsewhere"), 0o755), os.Symlink("../elsewhere", in("files/link"))); err != nil {
		t.Fatal(err)
	}
	c.seen = map[uint64]bool{}
	top, st, err := openTop(root, "files")
	if err != nil {
		t.Fatal(err)
	}
	defer top.Close()
	entries, err := top.ReadDir(-1)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if next := c.look(top, entry, deviceID(st.Dev)+1, 1); next != nil || c.files != 0 {
			t.Errorf("%s is on another disk and was counted", entry.Name())
		}
	}
	if c.unseen != 2 || len(c.seen) != 0 {
		t.Errorf("%d unseen, %d remembered", c.unseen, len(c.seen))
	}
	// A link is a link, also to a directory, and what is open is what st is about.
	for name, want := range map[string]struct {
		found, open bool
	}{"link": {true, false}, "gone": {false, false}, "a": {true, true}} {
		var is, open unix.Stat_t
		c.unseen = 0
		next, found := c.enter(top, name, &is, deviceID(st.Dev), 1)
		if found != want.found || (next != nil) != want.open || c.unseen != 0 {
			t.Errorf("%s: found %v, open %v, %d unseen", name, found, next != nil, c.unseen)
		}
		if next == nil {
			continue
		}
		if err := unix.Fstat(int(next.Fd()), &open); err != nil || open.Ino != is.Ino {
			t.Errorf("%s: another one is open, %v", name, err)
		}
		next.Close()
	}
}

func TestUsageTakesOnlyNames(t *testing.T) {
	for _, args := range [][]string{{"."}, {".", "60"}, {".", "60", "../x"}, {".", "60", "a/b"}, {".", "60", ".."}, {"a", "60", "x"}, {".", "-1", "x"}, {".", "x", "x"}} {
		if _, ok := parseFsop(append([]string{"usage", "/a"}, args...)); ok {
			t.Errorf("%q was accepted", args)
		}
	}
}
