package agent

import (
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests are not for root alone, and a name counts for the whole machine.
func otherName(t *testing.T) string {
	t.Helper()
	before, name := spokenNames, "simple-panel-test-"+rand.Text()
	spokenNames = []string{name}
	t.Cleanup(func() {
		spokenNames = before
		if file := heldNames.files[name]; file != nil {
			file.Close()
			delete(heldNames.files, name)
		}
	})
	return name
}

func TestANameIsTakenAndRefusesEverybody(t *testing.T) {
	name := otherName(t)
	for range 2 { // the second time there is nothing to do
		if err := holdNames(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := takeName(name); !errors.Is(err, unix.EADDRINUSE) {
		t.Errorf("somebody else could have it: %v", err)
	}
	if _, err := net.Dial("unix", "@"+name); !errors.Is(err, unix.ECONNREFUSED) {
		t.Errorf("who connects gets %v", err)
	}
}

func TestSomebodyElseHasAName(t *testing.T) {
	name := otherName(t)
	other, err := takeName(name)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	switch err := holdNames(); {
	case os.Getuid() == 0 && err != nil:
		t.Errorf("root may have it: %v", err)
	case os.Getuid() != 0 && (err == nil || !strings.Contains(err.Error(), "@"+name+": a program of the user ")):
		t.Errorf("a user has it: %v", err)
	}
}

// systemd reads what it is told in this order, and knows from whom it is only as long as the process is there.
func TestNamesAreLeftToSystemd(t *testing.T) {
	name := otherName(t)
	if err := HandOver(); err == nil {
		t.Error("it works without systemd")
	}
	path := filepath.Join(t.TempDir(), "notify")
	systemd, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	t.Setenv("NOTIFY_SOCKET", path)
	if err := HandOver(); err != nil { // no name, nothing to say
		t.Fatal(err)
	}
	if err := holdNames(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- HandOver() }()
	read := func() (what string, fds []int) {
		t.Helper()
		data, oob := make([]byte, 200), make([]byte, 200)
		systemd.SetReadDeadline(time.Now().Add(10 * time.Second))
		n, m, _, _, err := systemd.ReadMsgUnix(data, oob)
		if err != nil {
			t.Fatal(err)
		}
		messages, err := unix.ParseSocketControlMessage(oob[:m])
		if err != nil || len(messages) != 1 {
			t.Fatal(len(messages), err)
		}
		if fds, err = unix.ParseUnixRights(&messages[0]); err != nil {
			t.Fatal(err)
		}
		return string(data[:n]), fds
	}
	what, names := read()
	if what != "FDSTORE=1\nFDPOLL=0\nFDNAME=names" || len(names) != 1 {
		t.Fatalf("%q with %d files", what, len(names))
	}
	defer unix.Close(names[0])
	if address, err := unix.Getsockname(names[0]); err != nil || address.(*unix.SockaddrUnix).Name != "@"+name {
		t.Errorf("another socket: %v, %v", address, err)
	}
	what, barrier := read()
	if what != "BARRIER=1" || len(barrier) != 1 {
		t.Fatalf("%q with %d files", what, len(barrier))
	}
	select {
	case err := <-ended:
		t.Errorf("it has not waited: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unix.Close(barrier[0])
	if err := <-ended; err != nil {
		t.Error(err)
	}
}
