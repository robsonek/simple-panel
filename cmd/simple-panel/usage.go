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

// usageRemembered is how many directories of a site are remembered, to find those that move while they are counted.
var usageRemembered = 1 << 20

const (
	// usageBatch is how many names of a directory are read at once. Those of every open directory are in the memory.
	usageBatch = 64

	maxUsageSeconds = 24 * 60 * 60
)

// usageTurn is how long the count works before it rests for as long. Most disks of virtual servers know no
// priorities, so this is what leaves at least half of a slow one to the sites.
const usageTurn = 50 * time.Millisecond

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
	seen  map[uint64]bool // the directories that were counted, by their inode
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
	// The time in a file system can be a little behind that of the clock.
	c := counter{start: time.Now().Add(-20 * time.Millisecond), began: time.Now(), until: time.Now().Add(limit), rest: time.Sleep}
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

// count counts a directory, and then looks once more at the directories alone. One that was moved in between, from where
// nobody had looked to where somebody had, would otherwise be in neither place and missing without a word.
func (c *counter) count(root *os.Root, name string) error {
	c.seen = map[uint64]bool{}
	if err := c.walk(root, name, c.look); err != nil || c.late {
		return err
	}
	if len(c.seen) >= usageRemembered {
		c.unseen++ // nobody can tell for all of them
		return nil
	}
	return c.again(root, name)
}

// again is the second look.
func (c *counter) again(root *os.Root, name string) error {
	unseen := c.unseen
	c.moved = 0
	err := c.walk(root, name, c.lookAgain)
	c.unseen = unseen + c.moved // the rest is the same as before
	return err
}

// walk calls look for everything in a directory. What it returns is opened, and gone through next.
func (c *counter) walk(root *os.Root, name string, look func(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File) error {
	// The trailing "/." makes opening anything but a directory fail.
	top, err := root.Open(filepath.Clean(name) + "/.")
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(top.Fd()), &st); err != nil {
		top.Close()
		return err
	}
	if !c.seen[st.Ino] {
		c.seen[st.Ino] = true
		c.add(&st)
	}
	disk := deviceID(st.Dev)
	open := []level{{dir: top}}
	defer func() {
		for _, l := range open {
			l.dir.Close()
		}
	}()
	for len(open) > 0 && !c.over() {
		here := &open[len(open)-1]
		if len(here.names) == 0 {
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
	return nil
}

// look counts an entry of dir, and returns it opened if it is a directory to go on with.
func (c *counter) look(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File {
	at, name := int(dir.Fd()), entry.Name()
	var st unix.Stat_t
	switch err := unix.Fstatat(at, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return nil // it has gone since. If it is a directory that was moved, lookAgain finds it
	case err != nil, deviceID(st.Dev) != disk:
		c.unseen++
		return nil
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		c.add(&st)
		return nil
	}
	if c.seen[st.Ino] {
		return nil // it was moved here after it was counted
	}
	c.add(&st)
	if len(c.seen) < usageRemembered {
		c.seen[st.Ino] = true
	}
	if depth >= usageDepth {
		c.unseen++
		return nil
	}
	return c.open(at, name)
}

// lookAgain only goes through the directories. One that is older than this count and was not in it has been moved.
func (c *counter) lookAgain(dir *os.File, entry os.DirEntry, disk deviceID, depth int) *os.File {
	if !entry.IsDir() || depth >= usageDepth {
		return nil
	}
	at, name := int(dir.Fd()), entry.Name()
	var st unix.Stat_t
	if err := unix.Fstatat(at, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || deviceID(st.Dev) != disk || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil // what it is about was said the first time
	}
	if !c.seen[st.Ino] {
		if born, known := bornAt(at, name, &st); !known || born.Before(c.start) {
			c.moved++
		}
		return nil
	}
	return c.open(at, name)
}

// open opens a directory, and nothing else that has taken its place.
func (c *counter) open(at int, name string) *os.File {
	fd, err := unix.Openat(at, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return nil
	case err != nil:
		c.unseen++
		return nil
	}
	// With this name, the kind of an entry is found out in the right place if the file system does not say it.
	return os.NewFile(uintptr(fd), fmt.Sprintf("/dev/fd/%d", fd))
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
