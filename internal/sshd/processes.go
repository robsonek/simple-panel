package sshd

import (
	"bufio"
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
)

// Listener is a socket that waits for connections.
type Listener struct {
	Address string // as in /proc/net/tcp
	Port    int
	UID     int // of whoever has made the socket, or -1
	// Program and PID are empty if no process was found. Of several that share the socket it is the one that has started the
	// others, but not systemd, which only keeps it for them.
	Program, PID string

	inode string
}

// Loopback is 127.0.0.1 in /proc/net/tcp on the architectures that Debian calls
// amd64 and arm64.
const Loopback = "0100007F"

// Local reports whether only programs on this server can reach it.
func (l Listener) Local() bool {
	switch {
	case len(l.Address) == len(Loopback): // the first byte is the last one here
		return strings.HasSuffix(l.Address, "7F")
	case strings.HasPrefix(l.Address, "0000000000000000FFFF0000"): // IPv4 in IPv6
		return strings.HasSuffix(l.Address, "7F")
	}
	return l.Address == "00000000000000000000000001000000"
}

// address is Address as people write it. Each four bytes are in the order of this processor, the last one first.
func (l Listener) address() netip.Addr {
	raw, _ := hex.DecodeString(l.Address) // without an error, the kernel has written it
	for i := 0; i+4 <= len(raw); i += 4 {
		slices.Reverse(raw[i : i+4])
	}
	address, _ := netip.AddrFromSlice(raw)
	return address
}

// Listeners reads the TCP sockets of the system whose files are below root, which
// is / except in tests.
func Listeners(root string) ([]Listener, error) {
	return named(root, "tcp", "0A") // TCP_LISTEN
}

// UDPListeners is Listeners for UDP. That has no connections, so these are the
// sockets that take packets from anybody.
func UDPListeners(root string) ([]Listener, error) {
	return named(root, "udp", "07")
}

func named(root, protocol, state string) ([]Listener, error) {
	found, err := sockets(root, protocol, state)
	if err != nil {
		return nil, err
	}
	return found, nameAll(root, found)
}

// sockets returns those in this state, without their programs. There is a line for each connection of the server.
func sockets(root, protocol, state string) (found []Listener, err error) {
	read := func(path string) error {
		f, err := os.Open(filepath.Join(root, path))
		if errors.Is(err, os.ErrNotExist) {
			return nil // no IPv6
		}
		if err != nil {
			return err
		}
		defer f.Close()
		lines := bufio.NewScanner(f)
		for lines.Scan() {
			fields := strings.Fields(lines.Text())
			if len(fields) < 10 || fields[3] != state {
				continue
			}
			address, hex, _ := strings.Cut(fields[1], ":")
			port, err := strconv.ParseUint(hex, 16, 16)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			uid, err := strconv.Atoi(fields[7])
			if err != nil {
				uid = -1
			}
			found = append(found, Listener{Address: address, Port: int(port), UID: uid, inode: fields[9]})
		}
		return lines.Err()
	}
	for _, path := range []string{"/proc/net/" + protocol, "/proc/net/" + protocol + "6"} {
		if err := read(path); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// nameAll finds the programs that have these sockets. It keeps nothing of all other files.
func nameAll(root string, found []Listener) error {
	if len(found) == 0 {
		return nil
	}
	holders := map[string][]string{} // the numbers of the processes, by socket
	for _, l := range found {
		holders["socket:["+l.inode+"]"] = nil
	}
	processes, err := filepath.Glob(filepath.Join(root, "/proc/[0-9]*"))
	if err != nil {
		return err
	}
	for _, process := range processes {
		pid := filepath.Base(process)
		names, err := filesOf(filepath.Join(process, "fd"))
		if err != nil {
			return err
		}
		for _, name := range names {
			// It may have been closed since.
			target, err := os.Readlink(filepath.Join(process, "fd", name))
			if pids, ok := holders[target]; err == nil && ok && !slices.Contains(pids, pid) {
				holders[target] = append(pids, pid)
			}
		}
	}
	for i := range found {
		for _, pid := range inOrder(root, holders["socket:["+found[i].inode+"]"]) {
			// It may have ended since as well. Then another one that has the socket goes on.
			if name, err := os.ReadFile(filepath.Join(root, "/proc", pid, "comm")); err == nil {
				found[i].Program, found[i].PID = strings.TrimSpace(string(name)), pid
				break
			}
		}
	}
	return nil
}

// filesOf returns the names in a directory of a process, which may have ended.
func filesOf(dir string) ([]string, error) {
	d, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EINVAL) { // the same
		return nil, nil
	}
	return names, err
}

// inOrder returns these processes with the one first that has started the others, and systemd last.
func inOrder(root string, pids []string) []string {
	if len(pids) <= 1 {
		return pids // mostly
	}
	rank := map[string]int{}
	for _, pid := range pids {
		switch {
		case pid == "1":
			rank[pid] = 2
		case parent(root, pid) != "1" && slices.Contains(pids, parent(root, pid)):
			rank[pid] = 1
		}
	}
	return slices.SortedFunc(slices.Values(pids), func(a, b string) int {
		return cmp.Or(cmp.Compare(rank[a], rank[b]), cmp.Compare(len(a), len(b)), cmp.Compare(a, b)) // the lower number first
	})
}

// parent returns the process that has started another one, or "" if that has ended.
func parent(root, pid string) string {
	status, err := os.ReadFile(filepath.Join(root, "/proc", pid, "status"))
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(status)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "PPid:" {
			return fields[1]
		}
	}
	return ""
}

// Process is a running sshd that waits for connections.
type Process struct {
	PID, Command string
	Ports        []int // in ascending order
	Listen       []netip.AddrPort
}

// Processes returns every running sshd, with root as for Listeners.
func Processes(root string) ([]Process, error) {
	waiting, err := sockets(root, "tcp", "0A")
	if err != nil {
		return nil, err
	}
	programs, err := filepath.Glob(filepath.Join(root, "/proc/[0-9]*/exe"))
	if err != nil {
		return nil, err
	}
	var found []Process
	for _, exe := range programs {
		dir := filepath.Dir(exe)
		// After an upgrade the file of the running program is gone.
		target, err := os.Readlink(exe)
		if err != nil || strings.TrimSuffix(target, " (deleted)") != Program || !rootOwns(dir) {
			continue
		}
		links, err := filepath.Glob(filepath.Join(dir, "fd", "*"))
		if err != nil {
			return nil, err
		}
		p := Process{PID: filepath.Base(dir)}
		for _, link := range links {
			target, _ := os.Readlink(link)
			for _, socket := range waiting {
				if target == "socket:["+socket.inode+"]" {
					p.Ports = append(p.Ports, socket.Port)
					p.Listen = append(p.Listen, netip.AddrPortFrom(socket.address(), uint16(socket.Port)))
				}
			}
		}
		if len(p.Ports) == 0 {
			continue
		}
		slices.Sort(p.Ports)
		p.Ports = slices.Compact(p.Ports)
		command, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		p.Command = strings.Join(strings.FieldsFunc(string(command), func(r rune) bool { return r == 0 || unicode.IsSpace(r) }), " ")
		found = append(found, p)
	}
	return found, nil
}

// rootOwns reports whether a process, given as its directory in /proc, runs as
// root. The user of a site can start sshd as well.
func rootOwns(process string) bool {
	status, err := os.ReadFile(filepath.Join(process, "status"))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(status)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "Uid:" {
			return fields[1] == "0"
		}
	}
	return false
}

// RunningPorts returns the ports on which these processes listen, in ascending
// order.
func RunningPorts(processes []Process) []int {
	var ports []int
	for _, p := range processes {
		ports = append(ports, p.Ports...)
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}
