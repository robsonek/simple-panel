package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// usageDepth is how deep the count goes. A path has at most 4096 bytes, so no usual program can work with anything
// deeper, not even the backup. Each level needs an open directory, see LimitNOFILE in usage.go of the agent. Replaced
// by tests.
var usageDepth = 2048

// These are remembered to find what moves while it is counted: so many directories, and as many files as this large.
// If there are more, nobody can tell for all of them, and the number is "at least". Replaced by tests.
var (
	usageRemembered       = 1 << 19 // which is about 20 MB of memory
	usageLarge      int64 = 100 << 20
)

const (
	// usageBatch is how many names of a directory are read at once. Those of every open directory are in the memory.
	usageBatch = 64

	maxUsageSeconds = 24 * 60 * 60
)

// usageTurn is how long the count works before it rests for as long. Most disks of virtual servers know no
// priorities, so this is what leaves at least half of a slow one to the sites. Replaced by tests.
var usageTurn = 50 * time.Millisecond

// taken is what a directory needs with all that is in it.
type taken struct {
	// A file with several names counts for each of them with its part, so that they are one file together. This
	// needs no memory, whatever a site does. A name that is elsewhere takes its part away.
	bytes, files float64
	unseen       int64 // directories and files that could not be looked at
}

// counter counts for a limited time.
type counter struct {
	taken
	seen  map[uint64]bool // the directories and the large files that were counted, by their inode
	moved int64           // those that are there and were not
	start time.Time
	until time.Time
	began time.Time // the present turn
	rest  func(time.Duration)
	late  bool
}

// countUsage writes a line for each of names, which are directories in root: its name, the bytes on the disk, the
// number of files and directories, and how many of them could not be looked at. A line with "done" follows, or with
// "late" if the time was over before the end. The line of one that is not there only has "-". It changes nothing, follows no link and stays on the disk of each.
func countUsage(root *os.Root, names []string, limit time.Duration, stdout io.Writer) error {
	c := counter{start: time.Now(), began: time.Now(), until: time.Now().Add(limit), rest: time.Sleep}
	for _, name := range names {
		c.taken = taken{}
		if err := c.count(root, name); errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stdout, "%s -\n", name)
			continue
		} else if errors.Is(err, fs.ErrPermission) {
			c.unseen++
		} else if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := fmt.Fprintf(stdout, "%s %.0f %.0f %d\n", name, c.bytes, c.files, c.unseen); err != nil {
			return err
		}
	}
	end := "done"
	if c.late {
		end = "late"
	}
	_, err := fmt.Fprintln(stdout, end)
	return err
}

// deviceID is the number of a disk, whose type depends on the system.
type deviceID uint64

// level is a directory whose names are being read.
type level struct {
	dir   *os.File
	names []os.DirEntry
}

// count counts a directory, and then looks once more at the directories, and at the large files in those that have changed
// since. What was moved in between, from where nobody had looked to where somebody had, would otherwise be in neither place
// and missing without a word.
//
// A site works while it is counted, so no count can be proof against one that works against it: whoever moves files on
// purpose just then can hide some. The number is there to plan with, what is noticed makes it "at least", and there is no
// third look. Whether a disk is full, the file system says.
func (c *counter) count(root *os.Root, name string) error {
	c.seen = map[uint64]bool{}
	top, st, err := openTop(root, name)
	if err != nil {
		return err
	}
	c.seen[st.Ino] = true
	c.add(&st)
	if c.walk(top, deviceID(st.Dev), c.look); c.late {
		return nil
	}
	if len(c.seen) >= usageRemembered {
		c.unseen++
		return nil
	}
	return c.again(root, name)
}

// again is the second look.
func (c *counter) again(root *os.Root, name string) error {
	top, st, err := openTop(root, name)
	if err != nil {
		return err
	}
	first := c.unseen
	c.unseen, c.moved = 0, 0
	c.walk(top, deviceID(st.Dev), c.lookAgain)
	// Most of what it could not see is what the first look could not see either.
	c.unseen = max(first, c.unseen) + c.moved
	return nil
}

func openTop(root *os.Root, name string) (*os.File, unix.Stat_t, error) {
	var st unix.Stat_t
	// The trailing "/." makes opening anything but a directory fail.
	top, err := root.Open(filepath.Clean(name) + "/.")
	if err != nil {
		return nil, st, err
	}
	if err := unix.Fstat(int(top.Fd()), &st); err != nil {
		top.Close()
		return nil, st, err
	}
	return top, st, nil
}

// walk calls look for everything in a directory, which it closes. What that returns is gone through next.
func (c *counter) walk(top *os.File, disk deviceID, look func(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File) {
	open := []level{{dir: top}}
	defer func() {
		for _, l := range open {
			l.dir.Close()
		}
	}()
	for len(open) > 0 && !c.over() {
		here := &open[len(open)-1]
		if len(here.names) == 0 {
			var err error
			here.names, err = here.dir.ReadDir(usageBatch)
			if len(here.names) == 0 {
				if !errors.Is(err, io.EOF) {
					c.unseen++
				}
				here.dir.Close()
				open = open[:len(open)-1]
				continue
			}
		}
		next := here.names[0]
		here.names = here.names[1:]
		if dir := look(here.dir, next, disk, len(open)); dir != nil {
			open = append(open, level{dir: dir})
		}
	}
}

// look counts an entry of dir, and returns it opened if it is a directory to go on with.
func (c *counter) look(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File {
	var st unix.Stat_t
	next, found := c.enter(dir, entry.Name(), &st, disk, depth)
	if !found {
		return nil
	}
	isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	remember := isDir || large(&st)
	if remember && c.seen[st.Ino] && (isDir || st.Nlink == 1) {
		if next != nil { // it was moved here after it was counted
			next.Close()
		}
		return nil
	}
	c.add(&st)
	if remember && len(c.seen) < usageRemembered {
		c.seen[st.Ino] = true
	}
	return next
}

// lookAgain goes through all directories once more. What is older than this count and was not in it has been moved.
func (c *counter) lookAgain(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File {
	if !entry.IsDir() && !c.changed(int(dir.Fd())) {
		return nil
	}
	var st unix.Stat_t
	next, found := c.enter(dir, entry.Name(), &st, disk, depth)
	if !found {
		return nil
	}
	if (st.Mode&unix.S_IFMT == unix.S_IFDIR || large(&st)) && !c.seen[st.Ino] {
		at, name := int(dir.Fd()), entry.Name()
		if next != nil {
			at, name = int(next.Fd()), ""
		}
		if born, known := bornAt(at, name, &st); !known || !born.After(c.start) {
			c.moved++
			if next != nil {
				next.Close()
			}
			return nil
		}
		// It is new. What was moved into a new directory is not. The clock of the files can be a little behind, so what
		// was made right at the beginning can be taken for old. Then the number is "at least", and nothing is hidden.
	}
	return next
}

// large reports whether a file is remembered.
func large(st *unix.Stat_t) bool { return int64(st.Blocks)*512 >= usageLarge }

// enter says what an entry of a directory is, in st, and opens it if it is a directory to go on with. Then st is that of
// what is open: something else can have taken its place since somebody has looked at the name. found is false if there is
// nothing to count: it has gone, or it is on another disk. What cannot be looked at, or not into, is unseen.
func (c *counter) enter(dir *os.File, name string, st *unix.Stat_t, disk deviceID, depth int) (next *os.File, found bool) {
	at := int(dir.Fd())
	if err := unix.Fstatat(at, name, st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			c.unseen++
		}
		return nil, false
	}
	if deviceID(st.Dev) != disk {
		c.unseen++
		return nil, false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, true
	}
	if depth >= usageDepth {
		c.unseen++
		return nil, true
	}
	fd, err := unix.Openat(at, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return nil, false // it is not here any more, and was not counted
	case err != nil:
		c.unseen++ // it is there and closed
		return nil, true
	}
	// With this name, the kind of an entry is found out in the right place if the file system does not say it.
	next = os.NewFile(uintptr(fd), fmt.Sprintf("/dev/fd/%d", fd))
	if err := unix.Fstat(fd, st); err != nil || deviceID(st.Dev) != disk {
		c.unseen++
		next.Close()
		return nil, false
	}
	return next, true
}

// clockLag is more than the clock from which the kernel takes the times of files is behind the usual one: some
// milliseconds, and more if the server is busy.
const clockLag = time.Second

// changed reports whether something was put into a directory since the count began, or a moment before. A site cannot set
// this time.
func (c *counter) changed(dir int) bool {
	var st unix.Stat_t
	return unix.Fstat(dir, &st) != nil || !changedAt(&st).Before(c.start.Add(-clockLag))
}

func (c *counter) add(st *unix.Stat_t) {
	names := 1.0
	if st.Mode&unix.S_IFMT != unix.S_IFDIR && st.Nlink > 1 {
		names = float64(st.Nlink)
	}
	c.bytes += float64(st.Blocks) * 512 / names // what it takes on the disk, not how large it says it is
	c.files += 1 / names
}

// over reports whether the time is over, and rests if it is time for that.
func (c *counter) over() bool {
	now := time.Now()
	if worked := now.Sub(c.began); worked >= usageTurn {
		c.rest(worked)
		c.began = time.Now()
	}
	c.late = c.late || now.After(c.until)
	return c.late
}
