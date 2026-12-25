package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrInUse means that another panel serves the database already.
var ErrInUse = errors.New("another panel uses this database already")

// LockForPanel makes sure that no other process serves the panel from the database at
// path, until release is called or the process ends. A second one would take the jobs
// of the first for jobs that nobody runs any more. Commands may still open the
// database.
func LockForPanel(path string) (release func(), err error) {
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return nil, err
	}
	// SQLite has locks of its own on the database. The file can be read by others, in
	// case root has made it, and nobody but the owner gets into the directory.
	f, err := os.OpenFile(path+".panel-lock", os.O_RDONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = ErrInUse
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return func() { f.Close() }, nil
}
