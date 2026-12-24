package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// A backup or a restore takes hours, and what it records must be true at its end. So:
//
//   - Whoever uses a repository holds placesLock, shared, from reading the settings of the
//     places to the last record. Whoever changes these settings holds it exclusively.
//   - Every record belongs to a repository and not to a place: it has the ID that restic gave
//     the repository. A result about another one than that of the place now is thrown away.
//   - What is read from a repository, which can take minutes, counts only if nothing about it
//     has changed since the records were read. See repositoryNotes.Changes.

const placesLock = "/run/simple-panel-backup-places.lock"

// usePlaces keeps the settings of the places as they are until release is called.
func (a *Agent) usePlaces(ctx context.Context) (release func(), err error) {
	limited, cancel := context.WithTimeout(ctx, siteLockWait)
	defer cancel()
	release, err = a.acquireAs(limited, placesLock, syscall.LOCK_SH)
	if err != nil && ctx.Err() == nil {
		err = errors.New("the places for backups are being set up; try again once that has ended")
	}
	return release, err
}

// changePlaces lets the caller change the settings of the places, unless something uses them.
func (a *Agent) changePlaces(ctx context.Context) (release func(), err error) {
	release, err = a.acquireWithin(ctx, placesLock, time.Second)
	if err != nil && ctx.Err() == nil {
		err = errors.New("a backup, a restore or another setup is running on this server; run this again once it has ended")
	}
	return release, err
}

// repositoryNotes are what is known about the snapshots of a repository that cannot be seen
// from them.
type repositoryNotes struct {
	Unmarked []string `json:",omitempty"` // incomplete snapshots, see Agent.discard
	// Suspects are backups that could not read something and have not come to their end.
	Suspects []suspect `json:",omitempty"`
	// Changes counts all changes of these notes and of the list for the panel.
	Changes int
}

// notes returns the notes about a repository. They stay if the place changes, because the
// repository may be used again.
func (s *backupState) notes(id string) *repositoryNotes {
	if s.Notes == nil {
		s.Notes = map[string]*repositoryNotes{}
	}
	if s.Notes[id] == nil {
		s.Notes[id] = &repositoryNotes{}
	}
	return s.Notes[id]
}

// errLate means that a place has another repository by now than the one that a result is
// about.
var errLate = errors.New("the place for the backups was changed meanwhile, so this is not recorded")

// changePlace changes what is recorded about the place of a repository.
func (a *Agent) changePlace(r *repository, change func(*backupState, *placeState) error) error {
	return a.changeBackupState(func(s *backupState) error {
		place := s.place(r.place)
		now := place.Repository
		if r.remote != nil {
			// The settings are changed first and the state after that, so they decide.
			if present := a.remoteRepository(); present == nil {
				return errLate
			} else if present.id != "" {
				now = present.id
			}
		}
		if now != "" && r.id != now {
			return errLate
		}
		if place.Repository != now || r.id != "" && place.Repository == "" {
			if place.Repository != "" { // it is about the one before
				delete(s.Places, r.place)
				place = s.place(r.place)
				if err := a.writeJSON(snapshotsPath(r.place), []snapshot{}); err != nil {
					return err
				}
			}
			place.Repository = r.id
		}
		return change(s, place)
	})
}

// changeNotes changes the notes about a repository, wherever that is now.
func (a *Agent) changeNotes(r *repository, change func(*repositoryNotes)) error {
	if r.id == "" {
		return fmt.Errorf("%s has no ID yet", r.title())
	}
	return a.changeBackupState(func(s *backupState) error {
		notes := s.notes(r.id)
		change(notes)
		notes.Changes++
		return nil
	})
}

// replacePlace records that a place has another repository from now on, with these snapshots.
func (a *Agent) replacePlace(r *repository, snaps []snapshot) error {
	return a.changeBackupState(func(s *backupState) error {
		delete(s.Places, r.place)
		s.place(r.place).Repository = r.id
		s.notes(r.id).Changes++
		return a.writeJSON(snapshotsPath(r.place), snaps)
	})
}

// changeList changes the list of snapshots for the panel, sorted by their time. seen is the
// number of changes that the caller knows of, or -1 if it does not matter. If there were more,
// nothing happens, and stale is true.
func (a *Agent) changeList(r *repository, seen int, change func([]snapshot) []snapshot) (stale bool, err error) {
	err = a.changePlace(r, func(s *backupState, _ *placeState) error {
		notes := s.notes(r.id)
		if seen >= 0 && notes.Changes != seen {
			stale = true
			return nil
		}
		var snaps []snapshot
		if _, err := a.readJSON(snapshotsPath(r.place), &snaps); err != nil {
			slog.Error("the list of backups cannot be read and starts anew", "error", err)
			snaps = nil
		}
		snaps = change(snaps)
		if snaps == nil {
			snaps = []snapshot{}
		}
		slices.SortStableFunc(snaps, func(a, b snapshot) int { return a.Time.Compare(b.Time) })
		notes.Changes++
		return a.writeJSON(snapshotsPath(r.place), snaps)
	})
	return stale, err
}

// addSnapshot adds one to the list for the panel. Somebody who has just read the repository may
// have done that already.
func (a *Agent) addSnapshot(r *repository, snap snapshot) error {
	_, err := a.changeList(r, -1, func(snaps []snapshot) []snapshot {
		return append(slices.DeleteFunc(snaps, func(s snapshot) bool { return s.ID == snap.ID }), snap)
	})
	return err
}

// removeSnapshots takes some out of the list for the panel.
func (a *Agent) removeSnapshots(r *repository, ids []string) error {
	_, err := a.changeList(r, -1, func(snaps []snapshot) []snapshot {
		return slices.DeleteFunc(snaps, func(s snapshot) bool { return slices.Contains(ids, s.ID) })
	})
	return err
}

// mostReads is how often a repository is read again because something has changed meanwhile.
// Backups of single sites end minutes apart, so the second time usually is the last.
const mostReads = 20

// refreshSnapshots stores the list of snapshots of a repository for the panel, which
// cannot wait for a remote one.
func (a *Agent) refreshSnapshots(ctx context.Context, r *repository) ([]snapshot, error) {
	for range mostReads {
		found, err := a.contentsOf(ctx, r, "")
		if err != nil {
			return nil, err
		}
		stale, err := a.changeList(r, found.changes, func([]snapshot) []snapshot { return found.good })
		if err != nil || !stale {
			return found.good, err
		}
	}
	return nil, fmt.Errorf("the list of backups in %s changes all the time", r.title())
}

// currentPlace returns the state of a place for the panel, or an empty one if what is recorded
// is about another repository: the server may have lost power right after the settings were
// changed.
func (a *Agent) currentPlace(s *backupState, name string, remote *RemoteConfig) (state *placeState, current bool) {
	state = s.place(name)
	if name == api.BackupRemote && remote.Repository != "" && state.Repository != remote.Repository {
		return new(backupState).place(name), false
	}
	return state, true
}
