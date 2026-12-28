package sshd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// A port is known by the program that has opened it, whichever of its processes has the lowest number as text and however
// many there are at the moment.
func TestWhoListens(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755), os.WriteFile(filepath.Join(root, path), []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	process := func(pid, parent int, name string, sockets ...int) {
		t.Helper()
		write(fmt.Sprintf("/proc/%d/comm", pid), name+"\n")
		write(fmt.Sprintf("/proc/%d/status", pid), fmt.Sprintf("Name:\t%s\nPPid:\t%d\n", name, parent))
		for i, inode := range sockets {
			fd := filepath.Join(root, fmt.Sprintf("/proc/%d/fd/%d", pid, i+3))
			if err := errors.Join(os.MkdirAll(filepath.Dir(fd), 0o755), os.Symlink(fmt.Sprintf("socket:[%d]", inode), fd)); err != nil {
				t.Fatal(err)
			}
		}
	}
	line := func(port, uid any, state string, inode int) string {
		return fmt.Sprintf("   0: 0100007F:%04X 00000000:0000 %s 00000000:00000000 00:00000000 00000000  %v        0 %d 1\n", port, state, uid, inode)
	}
	write("/proc/net/tcp", "  sl  local_address rem_address   st\n"+line(25, 0, "0A", 100)+line(80, 0, "0A", 101)+line(22, 0, "0A", 102)+line(81, "what", "0A", 103)+line(82, 20001, "0A", 104)+line(83, 0, "0A", 106)+line(84, 0, "0A", 107))
	write("/proc/net/udp", "  sl  local_address rem_address   st\n"+line(53, 990, "07", 105))
	process(812, 1, "master", 100)
	process(10412, 812, "smtpd", 100)
	process(1200, 1, "nginx", 101)
	process(1100, 1200, "worker", 101)
	process(900, 1, "resolver", 105)
	// The first of these has ended since its sockets were listed, and the last one of the others is systemd.
	process(1, 0, "systemd", 101, 102, 106, 107)
	process(700, 1, "", 106, 107)
	process(701, 700, "child", 106)
	if err := os.Remove(filepath.Join(root, "/proc/700/comm")); err != nil {
		t.Fatal(err)
	}
	tcp, err := Listeners(root)
	udp, udpErr := UDPListeners(root)
	if err != nil || udpErr != nil || len(udp) != 1 {
		t.Fatal(err, udpErr, udp)
	}
	got := ""
	for _, l := range append(tcp, udp...) {
		got += fmt.Sprintf("%d %d %s %s\n", l.Port, l.UID, l.Program, l.PID)
	}
	if want := "25 0 master 812\n80 0 nginx 1200\n22 0 systemd 1\n81 -1  \n82 20001  \n83 0 child 701\n84 0 systemd 1\n53 990 resolver 900\n"; got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}

	// Both kinds at once, and only what is asked for.
	some, err := ListenersAt(t.Context(), root, func(port int) bool { return port == 25 || port == 53 || port == 9999 })
	if err != nil || len(some) != 2 || some[0].Program != "master" || some[1].Program != "resolver" {
		t.Errorf("%+v, %v", some, err)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ListenersAt(ended, root, func(int) bool { return true }); !errors.Is(err, context.Canceled) {
		t.Errorf("nobody waits any more: %v", err)
	}
	// It also ends within one process, which can have any number of files.
	for i := range 2500 {
		write(fmt.Sprintf("/proc/2000/fd/%d", i), "")
	}
	seen := 0
	ending, cancel := context.WithCancel(t.Context())
	if err := eachFile(ending, filepath.Join(root, "/proc/2000/fd"), func(string) { seen++; cancel() }); !errors.Is(err, context.Canceled) || seen > 1000 {
		t.Errorf("%d files, %v", seen, err)
	}
	seen = 0
	if err := eachFile(t.Context(), filepath.Join(root, "/proc/2000/fd"), func(string) { seen++ }); err != nil || seen != 2500 {
		t.Errorf("%d files, %v", seen, err)
	}
}
