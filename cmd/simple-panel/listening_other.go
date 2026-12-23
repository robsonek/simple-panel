//go:build !linux

package main

import (
	"errors"
	"syscall"
)

// listening reports whether fd may be a socket that waits for connections.
// Without systemd this only serves the tests, and there is no system call that
// tells for sure.
func listening(fd int) bool {
	_, err := syscall.Getpeername(fd)
	return errors.Is(err, syscall.ENOTCONN)
}
