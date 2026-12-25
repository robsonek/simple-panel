package sysruntest

import (
	"os"

	"github.com/robsonek/simple-panel/internal/sysrun/internal/disk"
)

// WithoutSync has package sysrun not wait for the disk, for the rest of the process. Each change of
// a file waits twice, which takes some ten milliseconds on macOS, and no test can see the
// difference: a file is only lost if the power fails. It is for TestMain, or for a variable of a
// package that has none.
func WithoutSync() struct{} {
	disk.Sync = func(*os.File) error { return nil }
	return struct{}{}
}
