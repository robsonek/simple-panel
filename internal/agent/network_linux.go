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

// hearRemovals calls gone whenever something of the table of the panel is deleted, until ctx ends. "nft monitor" would
// say it as well, but reads all rules first, and what happens meanwhile it sometimes does not say at all.
func hearRemovals(ctx context.Context, gone func()) error {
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
	gone()                                                        // perhaps, before anybody has listened
	buffer := make([]byte, 1<<16)
	for {
		n, err := socket.Read(buffer)
		switch {
		case errors.Is(err, unix.ENOBUFS): // more than fits was said at once, and part of it is lost
			gone()
		case err != nil:
			return fmt.Errorf("listen to the kernel: %w", err)
		case saysGone(buffer[:n]):
			gone()
		}
	}
}

// saysGone reports whether the kernel says that the table of the panel, or a chain or a rule in it, was deleted. What cannot
// be read counts as well: a look costs little.
func saysGone(said []byte) bool {
	messages, err := syscall.ParseNetlinkMessage(said)
	if err != nil {
		return true
	}
	for _, m := range messages {
		switch m.Header.Type {
		case unix.NFNL_SUBSYS_NFTABLES<<8 | unix.NFT_MSG_DELTABLE, unix.NFNL_SUBSYS_NFTABLES<<8 | unix.NFT_MSG_DELCHAIN,
			unix.NFNL_SUBSYS_NFTABLES<<8 | unix.NFT_MSG_DELRULE:
			if bytes.Contains(m.Data, []byte(networkTable+"\x00")) {
				return true
			}
		}
	}
	return false
}
