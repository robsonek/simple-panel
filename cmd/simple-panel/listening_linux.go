package main

import "golang.org/x/sys/unix"

// listening reports whether fd is a socket that waits for connections.
func listening(fd int) bool {
	on, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	return err == nil && on != 0
}
