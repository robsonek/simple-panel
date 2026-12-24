package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"syscall"
	"time"
)

// A site can fill the disk, and nobody but root has the rest that ext4 keeps then. The panel is
// needed at that moment more than ever, to disable or delete that site. So a file next to the
// database holds some room for it, which goes as soon as something cannot be stored.
const (
	reserveSize = 8 << 20
	// reserveNeeds has to be free to make the file: it must not be what fills the disk.
	reserveNeeds = 64 << 20
	reserveEvery = time.Hour // how often it is made again if it is gone
)

// Codes of SQLite, see https://www.sqlite.org/rescode.html.
const (
	sqliteFull         = 13
	sqliteIOErrShmSize = 4874 // the file that all connections share cannot grow
)

// FullError is an error for the reason that the disk is full.
type FullError struct {
	Freed bool // the reserve is gone now, so the same can work the next time
	Err   error
}

func (e *FullError) Error() string { return "the disk is full: " + e.Err.Error() }
func (e *FullError) Unwrap() error { return e.Err }

func isFull(err error) bool {
	var of interface{ Code() int }
	if errors.As(err, &of) && (of.Code()&0xff == sqliteFull || of.Code() == sqliteIOErrShmSize) {
		return true
	}
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func reservePath(database string) string { return database + "-reserve" }

// orFull returns err, as a FullError if that is what it is. Then it frees the reserve.
func orFull(err error, database string) error {
	if err == nil || !isFull(err) {
		return err
	}
	removed := os.Remove(reservePath(database))
	if removed != nil && !errors.Is(removed, fs.ErrNotExist) {
		slog.Error("the reserve of the panel on the disk cannot be freed", "error", removed)
	}
	return &FullError{Freed: removed == nil, Err: err}
}

// exec runs a single statement that writes.
func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := s.db.ExecContext(ctx, query, args...)
	return res, orFull(err, s.path)
}

// keepReserve makes the reserve if it is not there and the disk has room for it.
func (s *Store) keepReserve() error {
	path := reservePath(s.path)
	if info, err := os.Lstat(path); err == nil && info.Size() == reserveSize {
		return nil
	}
	free, err := available(s.path)
	if err != nil || free < reserveNeeds {
		return err
	}
	// Not with truncate, which would only set the length.
	if err = os.WriteFile(path, make([]byte, reserveSize), 0o600); err != nil {
		return fmt.Errorf("keep a reserve on the disk: %w", errors.Join(err, os.Remove(path)))
	}
	return nil
}

// available returns how many bytes this process can still write next to a file.
func available(path string) (uint64, error) {
	var disk syscall.Statfs_t
	if err := syscall.Statfs(path, &disk); err != nil {
		return 0, fmt.Errorf("free space of %s: %w", path, err)
	}
	return uint64(disk.Bavail) * uint64(disk.Bsize), nil
}
