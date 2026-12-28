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
