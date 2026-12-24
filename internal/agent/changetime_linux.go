package agent

import (
	"io/fs"
	"syscall"
	"time"
)

// changeTime returns when anything about a file has changed last, its name included.
// Unlike the time of its content, nobody can set that back, as a backup does.
func changeTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Ctim.Unix())
	}
	return info.ModTime()
}
