package main

import (
	"time"

	"golang.org/x/sys/unix"
)

// bornAt returns when a file was created, which nobody can change, if the file system knows it. Without a name it is about
// what is open as dir.
func bornAt(dir int, name string, _ *unix.Stat_t) (at time.Time, known bool) {
	var st unix.Statx_t
	if err := unix.Statx(dir, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_EMPTY_PATH, unix.STATX_BTIME, &st); err != nil || st.Mask&unix.STATX_BTIME == 0 {
		return at, false
	}
	return time.Unix(st.Btime.Sec, int64(st.Btime.Nsec)), true
}

func changedAt(st *unix.Stat_t) time.Time { return time.Unix(st.Ctim.Unix()) }

// fileClock is the clock from which the kernel takes the times of files. It is behind the usual one, by some milliseconds or
// by more if the server is busy, so the two must not be compared.
func fileClock() time.Time {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now); err != nil {
		return time.Now().Add(-time.Second) // what is a little older counts as new then
	}
	return time.Unix(now.Unix())
}
