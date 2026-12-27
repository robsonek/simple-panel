package agent

import (
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// otherName has the tests use a name of their own, because one counts for the whole machine.
func otherName(t *testing.T) string {
	t.Helper()
	before, name := spokenNames, "simple-panel-test-"+rand.Text()
	spokenNames = []string{name}
	t.Cleanup(func() { spokenNames = before })
	return name
}

func TestANameIsTakenAndRefusesEverybody(t *testing.T) {
	name := otherName(t)
	fresh, err := takeNames()
	if err != nil || len(fresh) != 1 {
		t.Fatal(len(fresh), err)
	}
	defer fresh[0].Close()
	if _, err := takeName(name); !errors.Is(err, unix.EADDRINUSE) {
		t.Errorf("somebody else could have it: %v", err)
	}
	if _, err := net.Dial("unix", "@"+name); !errors.Is(err, unix.ECONNREFUSED) {
		t.Errorf("who connects gets %v", err)
	}
	if state, err := lookAtNames(); err != nil || state != (nameState{}) {
		t.Errorf("%+v, %v", state, err)
	}
}

// What systemd has kept from the run before comes as files 3 and so on, here with another number: 3 is one that Go itself
// uses, for the log that "go test" reads or to wait for the network.
func TestANameFromTheRunBeforeIsUsedAgain(t *testing.T) {
	name := otherName(t)
	before, err := takeName(name)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	passed, err := unix.Dup(int(before.Fd())) // takeNames has it from here on, and it is closed with that
	if err != nil {
		t.Fatal(err)
	}
	defer func(first int) { firstPassed = first }(firstPassed)
	firstPassed = passed
	t.Setenv("LISTEN_FDS", "1")
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()+1))
	if kept, err := passedNames(); err != nil || len(kept) > 0 {
		t.Errorf("files of another process: %v, %v", kept, err)
	}
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	if fresh, err := takeNames(); err != nil || len(fresh) > 0 {
		t.Errorf("%d new ones, %v", len(fresh), err)
	}
}

// Plymouth listens before the unit runs. In a test all of this belongs to one process, so it is one of root or of nobody.
func TestTheSocketOfPlymouthIsShutAfterIt(t *testing.T) {
	name := otherName(t)
	plymouth, err := net.Listen("unix", "@"+name)
	if err != nil {
		t.Fatal(err)
	}
	defer plymouth.Close()
	if hears, err := heard(name); err != nil || !hears {
		t.Fatal(hears, err)
	}
	if state, err := lookAtNames(); err != nil || !state.loose { // nobody else has it but this process
		t.Errorf("%+v, %v", state, err)
	}
	file, err := borrowName(name)
	if os.Getuid() != 0 {
		if err == nil || !strings.Contains(err.Error(), "a program of the user ") || !strings.Contains(err.Error(), " has the name (process "+strconv.Itoa(os.Getpid())+")") {
			t.Errorf("a socket of a user was taken: %v", err)
		}
		return
	}
	if err != nil {
		t.Skip("this container does not let root copy files of processes: ", err)
	}
	defer file.Close()
	plymouth.Close()
	if _, err := takeName(name); !errors.Is(err, unix.EADDRINUSE) {
		t.Errorf("the name is free after its end: %v", err)
	}
	if err := settleName(name, file); err != nil {
		t.Error(err)
	}
	if hears, err := heard(name); err != nil || hears {
		t.Errorf("it still listens: %v, %v", hears, err)
	}
	table, err := os.ReadFile("/proc/net/unix")
	if n := strings.Count(string(table), "@"+name); err != nil || n != 1 {
		t.Errorf("%d sockets are left, %v", n, err)
	}
}

// systemd connects with a stream, so another kind with the same name hears nothing.
func TestOnlyStreamsCountAsHolders(t *testing.T) {
	name := otherName(t)
	datagrams, err := net.ListenPacket("unixgram", "@"+name)
	if err != nil {
		t.Fatal(err)
	}
	defer datagrams.Close()
	if holders, err := holdersOf(name); err != nil || len(holders) > 0 {
		t.Errorf("%v, %v", holders, err)
	}
}

// systemd reads what it is told in this order, and knows from whom it is only as long as the process is there.
func TestNamesAreLeftToSystemd(t *testing.T) {
	name := otherName(t)
	file, err := takeName(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, address := range []string{"", "@somewhere"} {
		t.Setenv("NOTIFY_SOCKET", address)
		if err := handOver([]*os.File{file}); err == nil {
			t.Errorf("it works with NOTIFY_SOCKET=%s", address)
		}
		if err := handOver(nil); err != nil {
			t.Errorf("nothing to say is an error: %v", err)
		}
	}
	path := filepath.Join(t.TempDir(), "notify")
	systemd, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	t.Setenv("NOTIFY_SOCKET", path)
	ended := make(chan error, 1)
	go func() { ended <- handOver([]*os.File{file}) }()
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
		t.Fatalf("it has not waited: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unix.Close(barrier[0])
	select {
	case err := <-ended:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it waits although systemd has read all")
	}
}
