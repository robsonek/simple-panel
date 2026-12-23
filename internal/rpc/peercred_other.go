//go:build !linux

package rpc

import (
	"errors"
	"net"
)

// peerUID always fails: the agent runs on Linux only, and elsewhere nobody may
// connect.
func peerUID(net.Conn) (uint32, error) {
	return 0, errors.New("peer credentials are only supported on Linux")
}
