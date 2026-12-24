package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// restic keeps locks in the repository, as files. A shared one, of a backup, keeps others
// from deleting anything; an exclusive one, of forget and prune, keeps everybody else out.
// A restic that is killed leaves its lock behind, and nothing ever removes that by itself:
// a power failure during the nightly prune would block the repository for good, also for the
// server that replaces this one.
//
// So the panel reads without locks, which works at any time, and removes the locks of this
// server before it writes. With repositoryLock (see backup.go) in hand it knows that nothing
// of this server is at work, whatever a lock says. Those of others it only tells about: they
// may be at work right now, and then removing the lock could destroy backups.

// staleLock is the age from which on restic takes a lock for left behind. As long as it
// works, it renews its lock every five minutes.
const staleLock = 30 * time.Minute

var resticID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// resticLock is a lock in a repository.
type resticLock struct {
	Time      time.Time // when it was last renewed
	Exclusive bool
	Hostname  string
	id        string
	// unreadable: the file is damaged, and restic refuses to work next to it.
	unreadable bool
}

// lockName is the name of this server in its locks. The host name alone is not enough: a
// server that replaces another one often has the same.
func (a *Agent) lockName() string {
	data, _ := os.ReadFile(a.at("/etc/hostname"))
	name := strings.Map(func(r rune) rune {
		if r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return -1
	}, strings.TrimSpace(string(data)))
	return cmp.Or(name[:min(len(name), 40)], "server") + "-" + a.serverID()
}

// ownLock reports whether a lock is one of this server. Only the ID counts: root may have
// given the server another name since.
func (a *Agent) ownLock(l resticLock) bool {
	return !l.unreadable && strings.HasSuffix(l.Hostname, "-"+a.serverID())
}

// LockedError means that others than this server have locks in a repository.
type LockedError struct {
	title string
	locks []resticLock // the last renewed one first
	now   time.Time
}

// NewLockedError is for tests of what is said about one: somebody was deleting backups.
func NewLockedError(host string, renewed, now time.Time) *LockedError {
	return &LockedError{"the remote repository", []resticLock{{Time: renewed, Exclusive: true, Hostname: host}}, now}
}

func (e *LockedError) exclusive() bool {
	return slices.ContainsFunc(e.locks, func(l resticLock) bool { return l.Exclusive || l.unreadable })
}

// fresh reports whether somebody may be at work right now.
func (e *LockedError) fresh() bool { return e.now.Sub(e.locks[0].Time) < staleLock }

// Facts says whose locks they are and how old.
func (e *LockedError) Facts() string {
	var all []string
	for _, l := range e.locks {
		if l.unreadable {
			all = append(all, fmt.Sprintf("the lock %.8s is damaged and cannot be read, so nobody knows whose it is", l.id))
			continue
		}
		did := "using it"
		if l.Exclusive {
			did = "deleting backups there"
		}
		all = append(all, fmt.Sprintf("restic on %q was %s and has left a lock, last renewed %s ago", tail(l.Hostname), did, roughly(e.now.Sub(l.Time))))
	}
	return e.title + " is locked by others: " + strings.Join(all, "; ")
}

func (e *LockedError) Error() string {
	text := e.Facts() + ". "
	if e.fresh() {
		text += "It may still be at work, so wait until it has ended. "
	}
	return text + "If you know that it is not at work any more, for example because that server is gone, run: sudo simple-panel backup unlock"
}

// roughly is a time span for people.
func roughly(d time.Duration) string {
	for _, unit := range []struct {
		of   time.Duration
		name string
	}{{24 * time.Hour, "days"}, {time.Hour, "hours"}} {
		if d >= 2*unit.of {
			return fmt.Sprintf("%d %s", d/unit.of, unit.name)
		}
	}
	return fmt.Sprintf("%d minutes", max(0, d/time.Minute))
}

// lockIDs returns the IDs of the locks in a repository.
func (a *Agent) lockIDs(ctx context.Context, r *repository) ([]string, error) {
	out, err := a.restic(ctx, r, probeTimeout, "list", "locks", "--no-lock")
	return slices.DeleteFunc(strings.Fields(out), func(id string) bool { return !resticID.MatchString(id) }), err
}

// locksIn returns the locks of restic in a repository.
func (a *Agent) locksIn(ctx context.Context, r *repository) ([]resticLock, error) {
	ids, err := a.lockIDs(ctx, r)
	if err != nil {
		return nil, err
	}
	var locks []resticLock
	for _, id := range ids {
		lock, err := a.readLock(ctx, r, id)
		if err != nil {
			// Its owner may have ended meanwhile, or the place did not answer for a moment.
			left, listErr := a.lockIDs(ctx, r)
			if listErr != nil {
				return nil, listErr
			}
			if !slices.Contains(left, id) {
				continue
			}
			if lock, err = a.readLock(ctx, r, id); err != nil {
				slog.Warn("a lock cannot be read", "repository", r.place, "lock", id, "error", err)
				lock = resticLock{unreadable: true}
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lock.id = id
		locks = append(locks, lock)
	}
	slices.SortStableFunc(locks, func(a, b resticLock) int { return b.Time.Compare(a.Time) })
	return locks, nil
}

func (a *Agent) readLock(ctx context.Context, r *repository, id string) (lock resticLock, err error) {
	out, err := a.restic(ctx, r, probeTimeout, "cat", "lock", id, "--no-lock")
	if err == nil {
		err = json.Unmarshal([]byte(out), &lock)
	}
	return lock, err
}

// clearLocks removes the locks of restic that a killed process of this server has left
// behind. If others have some, it leaves all and returns a LockedError. Only this server uses
// the local repository, so there also old ones of others go: they came with the copy of a
// disk, or from somebody who has used restic by hand.
func (a *Agent) clearLocks(ctx context.Context, r *repository) error {
	release, err := a.lockRepository(ctx, r, syscall.LOCK_EX, time.Second)
	if err != nil {
		return nil // it is in use, and will be cleared another time
	}
	defer release()
	locks, err := a.locksIn(ctx, r)
	if err != nil || len(locks) == 0 {
		return err
	}
	others := slices.DeleteFunc(slices.Clone(locks), a.ownLock)
	if len(others) > 0 {
		locked := &LockedError{r.title(), others, a.now()}
		if r.remote != nil || locked.fresh() {
			return locked
		}
		slog.Warn("old locks of others are removed from the local repository", "locks", locked.Facts())
	}
	_, err = a.restic(ctx, r, listTimeout, "unlock", "--remove-all")
	return err
}

// Unlock removes all locks of restic in one place, or in all if that is empty. Only the
// command of root calls it. With force it also removes those that may be in use.
func (a *Agent) Unlock(ctx context.Context, place string, force bool, p rpc.Progress) error {
	release, err := a.usePlaces(ctx)
	if err != nil {
		return err
	}
	defer release()
	repos, err := a.repositoriesAt(place)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range repos {
		errs = append(errs, a.unlock(ctx, r, force, p))
	}
	return errors.Join(errs...)
}

func (a *Agent) unlock(ctx context.Context, r *repository, force bool, p rpc.Progress) error {
	if _, err := a.probe(ctx, r); err != nil {
		return err
	}
	release, err := a.lockRepository(ctx, r, syscall.LOCK_EX, time.Second)
	if err != nil {
		return fmt.Errorf("a backup or restore of this server uses %s, so its locks stay. Run this again once that has ended", r.title())
	}
	defer release()
	locks, err := a.locksIn(ctx, r)
	if err != nil {
		return err
	}
	if len(locks) == 0 {
		p("There is no lock in " + r.title())
		return nil
	}
	others := slices.DeleteFunc(slices.Clone(locks), a.ownLock)
	if len(others) > 0 {
		locked := &LockedError{r.title(), others, a.now()}
		if locked.fresh() && !force {
			return fmt.Errorf("%s. It may still be at work, and without the lock its backups or yours could be damaged. Wait until the lock is %s old, or add --force if you know that it is not at work", locked.Facts(), roughly(staleLock))
		}
		p(locked.Facts())
	}
	if _, err := a.restic(ctx, r, listTimeout, "unlock", "--remove-all"); err != nil {
		return err
	}
	p(fmt.Sprintf("Removed %d locks from %s", len(locks), r.title()))
	return nil
}
