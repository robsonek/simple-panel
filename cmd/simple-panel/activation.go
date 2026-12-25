package main

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"syscall"
)

// listenFD is the first descriptor that systemd passes. Replaced by tests.
var listenFD = 3

// inheritedListener returns the socket that systemd opened for this process, or
// nil if it passed none, see sd_listen_fds(3). The services of the package
// listen this way; the flags of the commands are for running them by hand.
func inheritedListener() (net.Listener, error) {
	owner := os.Getenv("LISTEN_PID")
	if owner == "" {
		return nil, nil
	}
	pid, err := strconv.Atoi(owner)
	if err != nil {
		return nil, fmt.Errorf("LISTEN_PID is %q, not a number", owner)
	}
	if pid != os.Getpid() {
		return nil, nil // meant for a parent
	}
	count := os.Getenv("LISTEN_FDS")
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		_ = os.Unsetenv(name) // it only refuses names that cannot be
	}
	if count != "1" {
		return nil, fmt.Errorf("expected one socket from systemd, LISTEN_FDS is %q", count)
	}

	fd := listenFD
	syscall.CloseOnExec(fd)
	if !listening(fd) {
		return nil, fmt.Errorf("descriptor %d is not a listening Unix socket", fd)
	}
	file := os.NewFile(uintptr(fd), "socket of systemd")
	defer file.Close() // the listener has a copy
	ln, err := net.FileListener(file)
	if err != nil {
		return nil, fmt.Errorf("socket of systemd: %w", err)
	}
	if ln.Addr().Network() != "unix" {
		ln.Close()
		return nil, fmt.Errorf("descriptor %d is not a listening Unix socket", fd)
	}
	// Closing the listener leaves the file, which belongs to systemd.
	return ln, nil
}
