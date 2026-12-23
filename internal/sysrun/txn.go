package sysrun

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

// Txn changes several files and can put all of them back. The zero value is
// ready to use; to keep the changes, just drop it. The originals are held in
// memory only, so they do not survive a crash. A Txn must not be used
// concurrently.
//
// Like WriteFile it is for root-owned directories only, never for anything
// below a site directory, and handles only regular files.
type Txn struct {
	originals []fileState
}

// fileState is a file as it was at some point.
type fileState struct {
	path     string
	exists   bool // if false, the fields below are unset
	data     []byte
	mode     fs.FileMode
	uid, gid int
}

// Write atomically creates or replaces a file, like WriteFile. The new file
// belongs to the user and group of the calling process, which is root:root for
// the agent, whoever owned the previous one.
func (t *Txn) Write(path string, data []byte, mode fs.FileMode) error {
	return t.WriteOwned(path, data, mode, os.Geteuid(), os.Getegid())
}

// WriteOwned is like Write, for a file that belongs to uid and gid.
func (t *Txn) WriteOwned(path string, data []byte, mode fs.FileMode, uid, gid int) error {
	old, err := readState(path)
	if err != nil {
		return err
	}
	t.remember(old)
	return WriteFile(path, data, mode, uid, gid)
}

// Remove deletes a file. It is not an error if there is none.
func (t *Txn) Remove(path string) error {
	old, err := readState(path)
	if err != nil || !old.exists {
		return err
	}
	t.remember(old)
	return removePath(path)
}

// remember keeps the state of a file before its first change.
func (t *Txn) remember(s fileState) {
	if !slices.ContainsFunc(t.originals, func(o fileState) bool { return o.path == s.path }) {
		t.originals = append(t.originals, s)
	}
}

// Rollback puts back the content, mode and owner of every changed file,
// recreates removed files and removes created ones. It is also meant for the
// case that one of the changes failed. It tries every file and returns all
// errors joined. Files that were put back are forgotten: another call retries
// only the failed ones.
func (t *Txn) Rollback() error {
	var failed []fileState
	var errs []error
	for _, s := range slices.Backward(t.originals) {
		if err := s.restore(); err != nil {
			failed = append(failed, s)
			errs = append(errs, fmt.Errorf("roll back %s: %w", s.path, err))
		}
	}
	slices.Reverse(failed)
	t.originals = failed
	return errors.Join(errs...)
}

func (s fileState) restore() error {
	// Leaving an unchanged file alone avoids needless failures, for example when
	// the change failed because the disk is full.
	if now, err := readState(s.path); err == nil && now.equal(s) {
		return nil
	}
	if !s.exists {
		return removePath(s.path)
	}
	return writePath(s.path, s.data, s.mode, s.uid, s.gid)
}

func (s fileState) equal(o fileState) bool {
	return s.exists == o.exists && s.mode == o.mode && s.uid == o.uid && s.gid == o.gid && bytes.Equal(s.data, o.data)
}

func readState(path string) (fileState, error) {
	dir, name, err := openParent(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileState{path: path}, nil
	}
	if err != nil {
		return fileState{}, err
	}
	defer dir.Close()
	f, err := OpenRegular(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return fileState{path: path}, nil
	}
	if err != nil {
		return fileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fileState{}, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileState{}, fmt.Errorf("read %s: owner unknown", path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return fileState{}, err
	}
	return fileState{path, true, data, info.Mode(), int(owner.Uid), int(owner.Gid)}, nil
}

func removePath(path string) error {
	dir, name, err := openParent(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return syncDir(dir)
}
