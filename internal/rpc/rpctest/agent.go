// Package rpctest provides a stand-in for the root agent, for tests of code
// that calls it, and for the demo of the panel, which has no server. It answers
// everybody and checks nothing.
package rpctest

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// Handler answers a request. An *rpc.Error is sent to the client; any other
// error closes the connection without an answer, like an agent that died.
type Handler func(op string, req json.RawMessage, p rpc.Progress) (result any, err error)

// Start runs an agent until the test ends and returns the path of its socket.
func Start(t testing.TB, h Handler) (socket string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sp-rpc-") // t.TempDir is too long for a socket on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket = filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go Serve(ln, h)
	return socket
}

// Serve answers connections until ln is closed.
func Serve(ln net.Listener, h Handler) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go answer(conn, h)
	}
}

func answer(conn net.Conn, h Handler) {
	defer conn.Close()
	var req struct {
		Op  string          `json:"op"`
		Req json.RawMessage `json:"req"`
	}
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		return
	}
	out := json.NewEncoder(conn)
	result, err := h(req.Op, req.Req, func(msg string) { out.Encode(map[string]any{"progress": msg}) })
	var reported *rpc.Error
	switch {
	case errors.As(err, &reported):
		out.Encode(map[string]any{"error": reported})
	case err == nil:
		out.Encode(map[string]any{"result": result})
	}
}
