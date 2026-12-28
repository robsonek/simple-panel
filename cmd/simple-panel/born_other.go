//go:build !linux

package main

import (
	"time"

	"golang.org/x/sys/unix"
)

// bornAt is for tests on the computer of a developer.
func bornAt(_ int, _ string, st *unix.Stat_t) (at time.Time, known bool) {
	return time.Unix(st.Btim.Sec, st.Btim.Nsec), true
}

func changedAt(st *unix.Stat_t) time.Time { return time.Unix(st.Ctim.Unix()) }

func fileClock() time.Time { return time.Now() }
