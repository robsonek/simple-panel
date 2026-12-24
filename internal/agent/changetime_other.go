//go:build !linux

package agent

import (
	"io/fs"
	"time"
)

// changeTime is only needed on Linux.
func changeTime(info fs.FileInfo) time.Time { return info.ModTime() }
