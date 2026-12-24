package agent

import "golang.org/x/sys/unix"

// exchangePaths makes two paths on one file system change places in one step, without
// following either.
func exchangePaths(one, other string) error {
	return unix.Renameat2(unix.AT_FDCWD, one, unix.AT_FDCWD, other, unix.RENAME_EXCHANGE)
}
