package agent

// How cron finds out that something in /etc/cron.d has changed. That of Debian looks there once a minute, and
// compares nothing but times, in whole seconds (load_database in database.c of cron 3.0pl1):
//
//   - The directory: if its time is another one than at the last look, cron goes through all files.
//   - Each file: if its time is another one than when cron has read it, cron reads it again. If not, it goes on with
//     what it had read, also if the directory has changed.
//
// So with the times of the file system, a change can stay unseen for ever, although every file is right:
//
//   - A file is written next to its place and then renamed. If cron looks in between, and the rename falls into the
//     same second, the directory has the time that cron has noted. A new table is not seen.
//   - A table is written twice within a second, or once more after the clock was set back, and cron has read the first
//     one. The second one is not seen: a job that is gone goes on, and a new one does not start.
//
// Hence whatever the agent has changed there gets a time that it has never given before: a number that only grows,
// counted from a date long gone. cron asks only whether two times are equal. No clock is involved, and the kernel gives
// no time from back then to anybody else, so a change by apt or by the owner is still seen as well. A time in the future
// would not do: the clock gets there, and what somebody else changes in just that second would be missed.

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// cronTold is an empty file whose time is the last number. A time needs no room, so that also works on a full disk. The
// directory and the tables are not enough: anybody can change the one, and the others can be deleted.
const cronTold = stateDir + "/cron-told"

// The times that belong to the numbers. There is one second for each change, so ten years of them do not run out.
var (
	firstCronTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	lastCronTime  = time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
)

// cronLeap is how many numbers are left out at least if nobody knows the last one, because cronTold is missing or from
// before. What was given since the highest one that can still be seen is fewer. How many more is up to chance, so that
// it is another number each time, as long as there is no room for cronTold.
const cronLeap = 1_000_000

// inCronTable reports whether cron may read the file at path. Files that begin with a dot are none for cron.
func inCronTable(path string) bool {
	return filepath.Dir(path) == crontabDir && !strings.HasPrefix(filepath.Base(path), ".")
}

// tellCron has cron see that the file at path was written or deleted. It has to be called after every change there,
// also after one that has failed, because the file may be in place nevertheless. Without that, tellCronAll does it when
// the agent starts. For other files it does nothing. The caller has changeLock.
func (a *Agent) tellCron(path string) error {
	if !inCronTable(path) {
		return nil
	}
	return a.giveCronTimes(path)
}

// tellCronAll finds changes that were not finished, because the agent was killed or is from before there was
// tellCron: then the directory or a table has a time from the clock. Somebody else may have changed something there as
// well. That costs cron a look at all files, and nothing else.
//
// It also puts cronTold right if that is missing or from before, as long as the highest number can still be seen: the
// next change could take it away, and get it again. The caller has changeLock.
func (a *Agent) tellCronAll() error {
	dir, err := os.Stat(a.at(crontabDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // cron is not installed
	}
	if err != nil {
		return err
	}
	times, err := a.cronTimes()
	if err != nil {
		return err
	}
	times[crontabDir] = dir.ModTime()
	var paths []string
	for _, path := range slices.Sorted(maps.Keys(times)) {
		if !isCronTime(times[path]) {
			paths = append(paths, path)
			// Whoever looks for what somebody has done here would miss it.
			slog.Info("cron looks at its tables again, because one was changed", "path", path, "changed", times[path].UTC().Format(time.RFC3339))
		}
	}
	told, err := a.lastCronTime()
	if err != nil {
		return err
	}
	if len(paths) == 0 && told >= highestCronTime(times) {
		return nil
	}
	return a.giveCronTimes(paths...)
}

// cronTimes returns the times of the tables of all sites.
func (a *Agent) cronTimes() (map[string]time.Time, error) {
	tables, err := filepath.Glob(a.at(cronTablePath("*")))
	if err != nil {
		return nil, err
	}
	times := map[string]time.Time{}
	for _, table := range tables {
		info, err := os.Lstat(table)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			times[filepath.Join(crontabDir, filepath.Base(table))] = info.ModTime()
		}
	}
	return times, nil
}

// isCronTime reports whether a time is one of giveCronTimes.
func isCronTime(at time.Time) bool { return at.Unix() >= firstCronTime && at.Unix() < lastCronTime }

// giveCronTimes gives the next number to files and to the directory, which comes last: a directory with a number says
// that all files had theirs.
func (a *Agent) giveCronTimes(paths ...string) error {
	dir, err := os.Stat(a.at(crontabDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	times, err := a.cronTimes()
	if err != nil {
		return err
	}
	times[crontabDir] = dir.ModTime()
	told, err := a.lastCronTime()
	if err != nil {
		return err
	}
	next := nextCronTime(told, highestCronTime(times))
	for path, at := range times {
		if isCronTime(at) && at.Unix() > next {
			paths = append(paths, path) // from the end of the ten years, or it would stay the highest one
		}
	}
	if err := a.setCronTold(next); err != nil {
		// A job has to end nevertheless. Without this file, the next number is far above this one.
		slog.Warn("cannot record what cron was told", "error", err)
	}
	for _, path := range append(paths, crontabDir) {
		if err := a.setCronTime(path, next); err != nil {
			return rpc.Failed(fmt.Sprintf("cron may not see a change of the jobs, because the time of %[1]s cannot be set. If it was made unchangeable, \"sudo chattr -i %[1]s\" undoes that", path), err)
		}
	}
	return nil
}

func highestCronTime(times map[string]time.Time) int64 {
	highest := firstCronTime
	for _, at := range times {
		if isCronTime(at) {
			highest = max(highest, at.Unix())
		}
	}
	return highest
}

// lastCronTime returns the time of cronTold, or 0 if that does not say it.
func (a *Agent) lastCronTime() (int64, error) {
	info, err := os.Lstat(a.at(cronTold))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || !isCronTime(info.ModTime()) {
		return 0, nil
	}
	return info.ModTime().Unix(), nil
}

// nextCronTime returns a time that was not given before. told is the last one, if that is known, and highest that of
// the directory and the tables.
func nextCronTime(told, highest int64) int64 {
	next := told + 1
	if told < highest {
		next = highest + cronLeap + rand.Int64N(cronLeap) //nolint:gosec // no secret, it only has to differ
	}
	if next < lastCronTime {
		return next
	}
	// Nobody gets here by counting: somebody has given one of them a time from the end of these ten years.
	if told > 0 && told+1 < lastCronTime {
		return told + 1
	}
	return firstCronTime + 1 + rand.Int64N(cronLeap-1) //nolint:gosec // the same. The first one ever was above these
}

func (a *Agent) setCronTold(at int64) error {
	info, err := os.Lstat(a.at(cronTold))
	if err == nil && !info.Mode().IsRegular() {
		// Nobody but the agent has anything here. A directory with files in it stays, and that is an error.
		if err := os.Remove(a.at(cronTold)); err != nil {
			return err
		}
		err = fs.ErrNotExist
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		uid, gid := a.owner(0, 0)
		if err := a.write(a.at(cronTold), nil, 0o600, uid, gid); err != nil {
			return err
		}
	}
	return a.setCronTime(cronTold, at)
}

// setCronTime leaves a link alone, which is not from the panel: the time would go to the file that it leads to.
func (a *Agent) setCronTime(path string, at int64) error {
	info, err := os.Lstat(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() && path != crontabDir {
		return nil
	}
	return a.setTime(a.at(path), time.Time{}, time.Unix(at, 0))
}
