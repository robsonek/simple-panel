package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// A site decides itself what restic has to read. It can put a pipe in the place of a file
// between two looks of restic, which then waits for ever, and a file with holes of 15 TB
// needs no space on the disk, but an hour to read. Neither may keep the other sites from
// being backed up, so every site has a limit, for each place by itself.

const (
	// restic waits up to 15 minutes itself if a remote place does not answer. On a slow line,
	// it counts nothing as done until the first 80 MB have arrived.
	backupStall = 30 * time.Minute

	defaultBackupHours = 6
	maxBackupHours     = 7 * 24

	// unfinishedPrune is how long the data of unfinished backups stays in the remote
	// repository. The next attempt goes on with it, which a prune in between would undo.
	unfinishedPrune = 7 * 24 * time.Hour
)

// backupLimits returns how long the backup of a site may take in one place, and how long it
// may get no further.
func (a *Agent) backupLimits() (whole, stall time.Duration, err error) {
	hours := defaultBackupHours
	data, err := os.ReadFile(a.at(limitPath))
	if err == nil {
		if hours, err = strconv.Atoi(strings.TrimSpace(string(data))); err != nil || checkBackupHours(hours) != nil {
			return 0, 0, fmt.Errorf("%s does not have a number of hours from 1 to %d", limitPath, maxBackupHours)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, 0, err
	}
	whole = time.Duration(hours) * time.Hour
	// Whoever allows more time has a slow line.
	return whole, max(backupStall, whole/12), nil
}

func checkBackupHours(hours int) error {
	if hours < 1 || hours > maxBackupHours {
		return fmt.Errorf("the backup of a site can take from 1 to %d hours", maxBackupHours)
	}
	return nil
}

// SetBackupLimit sets how many hours the backup of a site may take in one place. Only the
// command of root calls it.
func (a *Agent) SetBackupLimit(hours int) error {
	if err := checkBackupHours(hours); err != nil {
		return err
	}
	if err := a.backupsReady(); err != nil {
		return err
	}
	return a.writeFile(file{path: limitPath, data: fmt.Appendf(nil, "%d\n", hours), mode: 0o600})
}

// slowError says that a backup was given up because of its limits. It is for the user.
type slowError struct {
	whole, stall time.Duration
	stalled      bool
}

func (e *slowError) Error() string {
	if e.stalled {
		return fmt.Sprintf("the backup got no further for %s and was given up. Something in the files may keep it waiting, such as a pipe in the place of a file, or the line is too slow", roughly(e.stall))
	}
	return fmt.Sprintf("the backup was not done after %s and was given up. If the files are that large or the line is that slow, allow more time: sudo simple-panel backup limit --hours %d. No other backup starts while this one runs, so set it back to %d after the first one that succeeds", roughly(e.whole), min(4*int(e.whole/time.Hour), maxBackupHours), defaultBackupHours)
}

// withinLimits returns a context that ends when a backup takes longer than whole, or when
// moved stays the same for longer than stall. why turns the error of what ran with it into a
// slowError if that was the reason.
func withinLimits(ctx context.Context, whole, stall time.Duration, left time.Duration, moved *atomic.Int64) (limited context.Context, why func(error) error, cancel func()) {
	timed, stop := context.WithTimeout(ctx, left)
	moving, stopMoving := unlessStalled(timed, moved, stall)
	return moving, func(err error) error {
		switch {
		case err == nil || ctx.Err() != nil:
			return err
		case timed.Err() != nil:
			return &slowError{whole, stall, false}
		case moving.Err() != nil:
			return &slowError{whole, stall, true}
		}
		return err
	}, func() { stopMoving(); stop() }
}
