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
// Hence whatever the agent has changed there gets a time that nothing there has ever had: a number that only grows,
// counted from a date long gone. cron asks only whether two times are equal. No clock is involved, and the kernel gives
// no time from back then to anybody else, so a change by apt or by the owner is still seen as well. A time in the future
// would not do: the clock gets there, and what somebody else changes in just that second would be missed.

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// cronTold has the last number that was used, also if the file that got it is gone.
const cronTold = stateDir + "/cron-told"

// The times that belong to the numbers. There is one second for each change, so ten years of them do not run out.
var (
	firstCronTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	lastCronTime  = time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
)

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
// tellCron: then the directory has a time from the clock. Somebody else may have changed something there as well. That
// costs cron a look at all files, and nothing else. The caller has changeLock.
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
	var paths []string
	for path, at := range times {
		if !isCronTime(at) {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 && isCronTime(dir.ModTime()) {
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
	// The record can be from before, if somebody has put back an earlier state of the server.
	times[crontabDir] = dir.ModTime()
	next := a.lastCronTime() + 1
	for _, at := range times {
		if isCronTime(at) {
			next = max(next, at.Unix()+1)
		}
	}
	if next >= lastCronTime {
		next = firstCronTime + 1
	}
	uid, gid := a.owner(0, 0)
	if err := a.write(a.at(cronTold), []byte(strconv.FormatInt(next-firstCronTime, 10)+"\n"), 0o600, uid, gid); err != nil {
		// A job has to end also if the disk is full. The directory has the number as well.
		slog.Warn("cannot record what cron was told", "error", err)
	}
	at := time.Unix(next, 0)
	for _, path := range paths {
		if err := os.Chtimes(a.at(path), time.Time{}, at); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cron may not see a change: %w", err)
		}
	}
	if err := os.Chtimes(a.at(crontabDir), time.Time{}, at); err != nil {
		return fmt.Errorf("cron may not see a change: %w", err)
	}
	return nil
}

// lastCronTime is the time of the last number.
func (a *Agent) lastCronTime() int64 {
	data, err := os.ReadFile(a.at(cronTold))
	if errors.Is(err, fs.ErrNotExist) {
		return firstCronTime
	}
	var n int64
	if err == nil {
		n, err = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	}
	if err != nil || n < 0 || n >= lastCronTime-firstCronTime {
		// The directory has it too, unless somebody else has changed something there since.
		slog.Warn("the record of what cron was told is damaged, and begins again", "error", err)
		return firstCronTime
	}
	return firstCronTime + n
}
