package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// hearNetwork calls changed whenever something of the table of the panel is changed by a program, until ctx ends. What the
// kernel itself notes in it is not said. "nft monitor" would say it as well, but reads all rules first, and what happens
// meanwhile it sometimes does not say at all.
func hearNetwork(ctx context.Context, changed func()) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_NETFILTER)
	if err != nil {
		return fmt.Errorf("listen to the kernel: %w", err)
	}
	socket := os.NewFile(uintptr(fd), "netlink")
	defer func() { _ = socket.Close() }() // it was only read
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: 1 << (unix.NFNLGRP_NFTABLES - 1)}); err != nil {
		return fmt.Errorf("listen to the kernel: %w", err)
	}
	defer context.AfterFunc(ctx, func() { _ = socket.Close() })() // which ends the Read below
	changed()                                                     // perhaps, before anybody has listened
	buffer := make([]byte, 1<<16)
	for {
		n, err := socket.Read(buffer)
		switch {
		case errors.Is(err, unix.ENOBUFS): // more than fits was said at once, and part of it is lost
			changed()
		case err != nil:
			return fmt.Errorf("listen to the kernel: %w", err)
		case aboutNetwork(buffer[:n]):
			changed()
		}
	}
}

// aboutNetwork reports whether the kernel says that something of the table of the panel has changed. What cannot be read
// counts as well: a look costs little.
func aboutNetwork(said []byte) bool {
	messages, err := syscall.ParseNetlinkMessage(said)
	if err != nil {
		return true
	}
	for _, m := range messages {
		// The last one of each change is about no table.
		if m.Header.Type>>8 == unix.NFNL_SUBSYS_NFTABLES && bytes.Contains(m.Data, []byte(networkTable+"\x00")) {
			return true
		}
	}
	return false
}
