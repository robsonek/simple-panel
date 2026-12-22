package rpc

import (
	"net"
	"os"
	"runtime"
	"testing"
)

// The check of a real socket. TestAgentRejectsOtherUsers in test/vm covers it
// with several users.
func TestPeerUID(t *testing.T) {
	ln, path := listenUnix(t)
	defer ln.Close()
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	uid, err := peerUID(server)
	if runtime.GOOS != "linux" {
		if err == nil {
			t.Errorf("peerUID = %d, want an error on %s", uid, runtime.GOOS)
		}
		return
	}
	if err != nil || uid != uint32(os.Getuid()) {
		t.Errorf("peerUID = %d, %v, want %d", uid, err, os.Getuid())
	}

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if uid, err := peerUID(a); err == nil {
		t.Errorf("peerUID of a pipe = %d, want an error", uid)
	}
}
