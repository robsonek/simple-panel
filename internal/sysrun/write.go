package sysrun

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/robsonek/simple-panel/internal/sysrun/internal/disk"
)

// ErrNotRegular means that a path names something other than a regular file,
// for example a symbolic link, a directory or a FIFO.
var ErrNotRegular = errors.New("not a regular file")

// DamagedError is about a record of the panel that nobody can read. The setup makes a new one if there is none, but never in place of one
// that is there.
type DamagedError struct {
	Path, Lost string // Lost says what is not known any more without it
	Err        error
}

func (e *DamagedError) Unwrap() error { return e.Err }

func (e *DamagedError) Error() string {
	return fmt.Sprintf("%[1]s is damaged (%[2]v). Move it away and run the setup again: sudo mv %[1]s %[1]s.old; sudo simple-panel setup. %[3]s", e.Path, e.Err, e.Lost)
}

// WriteFile atomically creates or replaces the file at path, which must be
// absolute. Readers see either the old file or the complete new one, which has
// its final owner and mode from the start. An existing path must be a regular
// file. If only the final sync of the directory fails, the new file is in place
// although an error is returned.
//
// It is for root-owned directories only. Never use it below a site directory:
// that is what SiteFS is for.
func WriteFile(path string, data []byte, mode fs.FileMode, uid, gid int) error {
	if uid < 0 || gid < 0 {
		return fmt.Errorf("write %s: invalid owner %d:%d", path, uid, gid)
	}
	if err := checkMode(mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return writePath(path, data, mode, uid, gid)
}

// checkMode accepts permission bits only. Among others this catches 0o4755,
// which is not how Go spells setuid.
func checkMode(mode fs.FileMode) error {
	if mode&^fs.ModePerm != 0 {
		return fmt.Errorf("mode %#o has bits other than permissions", uint32(mode))
	}
	return nil
}

// writePath is WriteFile without the checks that do not apply when Txn puts
// back an original file.
func writePath(path string, data []byte, mode fs.FileMode, uid, gid int) error {
	dir, name, err := openParent(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := WriteIn(dir, name, data, mode, uid, gid); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// openParent opens the directory that contains path.
func openParent(path string) (dir *os.Root, name string, err error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, "", fmt.Errorf("%q is not a clean absolute file path", path)
	}
	dir, err = os.OpenRoot(filepath.Dir(path))
	return dir, filepath.Base(path), err
}

// WriteIn is the atomic write behind WriteFile and the fsop subcommand: a
// temporary file in dir gets the content, owner and mode, is synced and then
// renamed to name, which must not contain a slash. A uid or gid of -1 keeps
// what the system assigns to a new file.
func WriteIn(dir *os.Root, name string, data []byte, mode fs.FileMode, uid, gid int) error {
	tmp := ".simple-panel-" + rand.Text() + ".tmp"
	err := writeIn(dir, tmp, name, data, mode, uid, gid)
	// The random name says nothing to anybody, and would make the same error another one each time.
	if of, ok := errors.AsType[*fs.PathError](err); ok {
		of.Path = strings.Replace(of.Path, tmp, name, 1)
	}
	if of, ok := errors.AsType[*os.LinkError](err); ok {
		of.Old = strings.Replace(of.Old, tmp, name, 1)
	}
	return err
}

func writeIn(dir *os.Root, tmp, name string, data []byte, mode fs.FileMode, uid, gid int) (err error) {
	switch info, err := dir.Lstat(name); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return ErrNotRegular
	}

	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			_ = dir.Remove(tmp) // fails harmlessly once the file has been renamed
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	// The owner comes first because changing it clears setuid and setgid.
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if err := disk.Sync(f); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := dir.Rename(tmp, name); err != nil {
		return err
	}
	return syncDir(dir)
}

// OpenRegular opens name in dir for reading. It fails instead of blocking if
// that is a FIFO or a device, even if it is swapped in at the last moment.
func OpenRegular(dir *os.Root, name string) (*os.File, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNotRegular
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if info, err = f.Stat(); err == nil && !info.Mode().IsRegular() {
		err = ErrNotRegular
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// syncDir makes a rename or removal in dir survive a power failure.
func syncDir(dir *os.Root) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return disk.Sync(f)
}
