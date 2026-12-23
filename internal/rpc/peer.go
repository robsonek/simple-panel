package rpc

import (
	"net"
	"sync"
	"syscall"
)

// peer watches the client of a request that was received completely. A client
// that sends nothing and keeps the connection open waits for the answer.
type peer struct {
	conn net.Conn
	raw  syscall.RawConn // nil for the in-memory connections of tests

	// peeking is held by peek. On macOS, a second call at the same time is told that
	// there is nothing to read.
	peeking sync.Mutex
}

func newPeer(conn net.Conn) *peer {
	p := &peer{conn: conn}
	if c, ok := conn.(syscall.Conn); ok {
		p.raw, _ = c.SyscallConn()
	}
	return p
}

// check returns errClientLeft or errTrailingData if the client has already left or
// sent something else. It may be called during wait.
func (p *peer) check() error {
	if p.raw == nil {
		return nil
	}
	var state error
	if err := p.raw.Control(func(fd uintptr) { state = p.peek(fd) }); err != nil {
		return errClientLeft
	}
	return state
}

// wait returns the same errors as check, once there is one, or when the connection
// is closed.
func (p *peer) wait() error {
	if p.raw == nil {
		if n, _ := p.conn.Read(make([]byte, 1)); n > 0 {
			return errTrailingData
		}
		return errClientLeft
	}
	var state error
	err := p.raw.Read(func(fd uintptr) (done bool) {
		state = p.peek(fd)
		return state != nil
	})
	if err != nil {
		return errClientLeft
	}
	return state
}

// peek looks at what waits on a socket. It reads nothing, so that every call sees
// the same.
func (p *peer) peek(fd uintptr) error {
	p.peeking.Lock()
	defer p.peeking.Unlock()
	for {
		n, _, err := syscall.Recvfrom(int(fd), make([]byte, 1), syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		switch {
		case err == syscall.EINTR:
		case err == syscall.EAGAIN:
			return nil
		case err == nil && n > 0:
			return errTrailingData
		default:
			return errClientLeft
		}
	}
}
