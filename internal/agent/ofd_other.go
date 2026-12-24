//go:build !linux

package agent

// F_OFD_SETLK of macOS, for the tests.
const setOpenFileLock = 90
