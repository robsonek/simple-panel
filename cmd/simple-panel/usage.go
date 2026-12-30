package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
)

// usageDepth is how deep the count goes. A path has at most 4096 bytes, so no usual program can work with anything
// deeper, not even the backup. Each level needs an open directory, see LimitNOFILE in usage.go of the agent. Replaced
// by tests.
var usageDepth = 2048

const (
	// usageBatch is how many names of a directory are read at once. Those of every open directory are in the memory.
	usageBatch = 64

	maxUsageSeconds = 24 * 60 * 60

	// usageTurn is how long the count works before it rests for as long. Most disks of virtual servers know no
	// priorities, so this is what leaves at least half of a slow one to the sites.
	usageTurn = 50 * time.Millisecond
)

// counter counts for a limited time.
type counter struct {
	// A file with several names counts for each of them with its part, so that they are one file together. This needs no
	// memory, whatever a site does.
	bytes   float64
	atLeast bool // something could not be looked at, or the time was over
	until   time.Time
	began   time.Time // the present turn
	rest    func(time.Duration)
}

// countUsage writes an api.CountedUsage about names, which are directories in root. It changes nothing, follows no link and
// stays on the disk of each. One that is not there has no number, and neither has one that is closed.
func countUsage(root *os.Root, names []string, limit time.Duration, stdout io.Writer) error {
	c := counter{began: time.Now(), until: time.Now().Add(limit), rest: time.Sleep}
	all := api.CountedUsage{Bytes: map[string]int64{}}
	for _, name := range names {
		c.bytes = 0
		// The trailing "/." makes opening anything but a directory fail.
		top, err := root.Open(filepath.Clean(name) + "/.")
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if errors.Is(err, fs.ErrPermission) {
			c.atLeast = true
			continue
		} else if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(int(top.Fd()), &st); err != nil {
			top.Close()
			return fmt.Errorf("%s: %w", name, err)
		}
		c.add(&st)
		c.walk(top, deviceID(st.Dev))
		all.Bytes[name] = int64(c.bytes)
	}
	all.AtLeast = c.atLeast
	return json.NewEncoder(stdout).Encode(all)
}

// deviceID is the number of a disk, whose type depends on the system.
type deviceID uint64

// level is a directory whose names are being read.
type level struct {
	dir   *os.File
	names []os.DirEntry
}

// walk counts everything in a directory, which it closes.
func (c *counter) walk(top *os.File, disk deviceID) {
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
				c.atLeast = c.atLeast || !errors.Is(err, io.EOF)
				here.dir.Close()
				open = open[:len(open)-1]
				continue
			}
		}
		next := here.names[0]
		here.names = here.names[1:]
		if dir := c.look(here.dir, next.Name(), disk, len(open)); dir != nil {
			open = append(open, level{dir: dir})
		}
	}
}

// look counts what has this name in a directory, and returns it opened if it is a directory to go on with. What counts is
// what is open: something else can have taken its place since somebody has looked at the name.
func (c *counter) look(dir *os.File, name string, disk deviceID, depth int) *os.File {
	at := int(dir.Fd())
	var st unix.Stat_t
	if err := unix.Fstatat(at, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		c.atLeast = c.atLeast || !errors.Is(err, unix.ENOENT)
		return nil
	}
	if deviceID(st.Dev) != disk {
		c.atLeast = true
		return nil
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		c.add(&st)
		return nil
	}
	if depth >= usageDepth {
		c.atLeast = true
		c.add(&st)
		return nil
	}
	fd, err := unix.Openat(at, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return nil // it is not here any more, and was not counted
	case err != nil:
		c.atLeast = true // it is there and closed
		c.add(&st)
		return nil
	}
	// With this name, the kind of an entry is found out in the right place if the file system does not say it.
	next := os.NewFile(uintptr(fd), fmt.Sprintf("/dev/fd/%d", fd))
	if err := unix.Fstat(fd, &st); err != nil || deviceID(st.Dev) != disk {
		c.atLeast = true
		next.Close()
		return nil
	}
	c.add(&st)
	return next
}

func (c *counter) add(st *unix.Stat_t) {
	names := 1.0
	if st.Mode&unix.S_IFMT != unix.S_IFDIR && st.Nlink > 1 {
		names = float64(st.Nlink)
	}
	c.bytes += float64(st.Blocks) * 512 / names // what it takes on the disk, not how large it says it is
}

// over reports whether the time is over, and rests if it is time for that.
func (c *counter) over() bool {
	now := time.Now()
	if worked := now.Sub(c.began); worked >= usageTurn {
		c.rest(worked)
		c.began = time.Now()
	}
	late := now.After(c.until)
	c.atLeast = c.atLeast || late
	return late
}
