package agent

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// change replaces several files and has the services read them. Either all of it
// happens, or the previous files come back. If the agent is killed in between,
// a marker stays behind; the next change with the same name then treats every
// file as changed, because nobody knows what the services have read.
type change struct {
	a           *Agent
	name        string // of the marker
	files       []file
	differ      map[string]bool // by path
	interrupted bool
	created     []string // that no version has written before
	txn         sysrun.Txn
	failed      error    // why undo is called
	workers     []string // of nginx, before the files were written
}

// newChange compares files with those on disk, and leaves out what ctx says to leave alone, see
// mustWrite. They will be written in the given order, in which each must only refer to earlier
// ones: other sites need a valid configuration even if the agent is killed in between.
func (a *Agent) newChange(ctx context.Context, name string, files ...file) (*change, error) {
	kind, err := a.unfinished(name)
	if err != nil {
		return nil, err
	}
	c := &change{a: a, name: name, files: slices.Clone(files), differ: map[string]bool{}, interrupted: kind != ""}
	for i := range c.files {
		f := &c.files[i]
		var due bool
		if f.byHand {
			wrong, checkErr := a.check(*f)
			due, err = wrong != "", checkErr
		} else {
			due, err = a.mustWrite(ctx, f)
			if err == nil && !due && c.interrupted {
				due, err = a.neverWritten(*f)
			}
		}
		if err != nil {
			return nil, err
		}
		if due {
			c.differ[f.path] = true
		}
	}
	return c, nil
}

// changed reports whether services have to read any of paths again.
func (c *change) changed(paths ...string) bool {
	for _, path := range paths {
		if c.interrupted || c.differ[path] {
			return true
		}
	}
	return false
}

// pending reports whether there is anything to do.
func (c *change) pending() bool { return c.interrupted || len(c.differ) > 0 }

// commit writes the files and calls activate, which tests them and has the
// services read them. If that fails, undo has to call restore, which puts the
// previous files back, and to make the services use those again. Otherwise
// finish does what remains. It cannot be undone: if it fails, the new files stay,
// and so does the marker until the change is repeated.
func (c *change) commit(activate, finish func() error, undo func(ctx context.Context, restore func() error) error) error {
	if err := c.a.mark(c.name, markApply); err != nil {
		return err
	}
	c.workers, _ = c.a.nginxWorkers() // see afterUndo: without them, those of later count as new
	err := c.write()
	if err == nil {
		err = activate()
	}
	if err == nil {
		if err := finish(); err != nil {
			return err
		}
		return c.a.remove(markerPath(c.name))
	}
	c.failed = err
	// The end of the caller's context may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if undoErr := undo(ctx, c.restore); undoErr != nil || c.interrupted {
		return errors.Join(err, undoErr) // the marker stays
	}
	return errors.Join(err, c.a.remove(markerPath(c.name)))
}

func (c *change) write() error {
	for _, f := range c.files {
		if !c.differ[f.path] {
			continue
		}
		if fresh, err := c.a.unknown(f.path); err != nil {
			return err
		} else if fresh {
			c.created = append(c.created, f.path)
		}
		if err := c.a.recordFile(f); err != nil {
			return err
		}
		uid, gid := c.a.owner(f.uid, f.gid)
		if err := errors.Join(c.txn.WriteOwned(c.a.at(f.path), f.data, f.mode, uid, gid), c.a.tellCron(f.path)); err != nil {
			return err
		}
		if err := c.a.isThere(f.path); err != nil {
			return err
		}
	}
	return nil
}

// restore puts the previous files back. One that is gone again and was new must not leave a record,
// or somebody would seem to have deleted it, and nothing would write it by itself any more.
func (c *change) restore() error {
	err := c.txn.Rollback()
	for _, f := range c.files {
		if c.differ[f.path] {
			err = errors.Join(err, c.a.tellCron(f.path))
		}
	}
	for _, path := range c.created {
		if there, existsErr := c.a.exists(path); existsErr != nil || there {
			err = errors.Join(err, existsErr)
			continue
		}
		err = errors.Join(err, c.a.remove(path))
	}
	return err
}

// once does something that must not stay half done. If it fails or the agent is
// killed, a marker stays, and the next call does it again, whether it seems to be
// needed or not.
func (a *Agent) once(marker string, needed bool, do func() error) error {
	kind, err := a.unfinished(marker)
	if err != nil || kind == "" && !needed {
		return err
	}
	if err := a.mark(marker, markApply); err != nil {
		return err
	}
	if err := do(); err != nil {
		return err
	}
	return a.remove(markerPath(marker))
}
