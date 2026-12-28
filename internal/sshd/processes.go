package sshd

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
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

// Listeners reads the TCP sockets of the system whose files are below root, which
// is / except in tests.
func Listeners(root string) ([]Listener, error) {
	found, err := sockets(context.Background(), root, tcp, nil)
	if err != nil {
		return nil, err
	}
	return found, nameAll(context.Background(), root, found)
}

// UDPListeners is Listeners for UDP. That has no connections, so these are the
// sockets that take packets from anybody.
func UDPListeners(root string) ([]Listener, error) {
	found, err := sockets(context.Background(), root, udp, nil)
	if err != nil {
		return nil, err
	}
	return found, nameAll(context.Background(), root, found)
}

// ListenersAt returns those of both kinds at some ports. It goes through the open files of
// all processes once, which takes long on a large server, and gives up when ctx ends. If
// something cannot be read, that is an error: without it, nobody would seem to listen.
func ListenersAt(ctx context.Context, root string, wanted func(port int) bool) ([]Listener, error) {
	var found []Listener
	for _, k := range []kind{tcp, udp} {
		some, err := sockets(ctx, root, k, wanted)
		if err != nil {
			return nil, err
		}
		found = append(found, some...)
	}
	return found, nameAll(ctx, root, found)
}

// kind is where the kernel lists sockets, and their state while they wait.
type kind struct {
	state string
	files []string
}

var (
	tcp = kind{"0A", []string{"/proc/net/tcp", "/proc/net/tcp6"}} // TCP_LISTEN
	udp = kind{"07", []string{"/proc/net/udp", "/proc/net/udp6"}}
)

// sockets returns those that wait at the ports that are wanted, or at all if that is nil,
// without their programs. There is a line for each connection of the server.
func sockets(ctx context.Context, root string, k kind, wanted func(port int) bool) (found []Listener, err error) {
	read := func(path string) error {
		f, err := os.Open(filepath.Join(root, path))
		if errors.Is(err, os.ErrNotExist) && (wanted == nil || strings.HasSuffix(path, "6")) {
			return nil // no IPv6
		}
		if err != nil {
			return err
		}
		defer f.Close()
		lines := bufio.NewScanner(f)
		for n := 0; lines.Scan(); n++ {
			if n%1000 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			fields := strings.Fields(lines.Text())
			if len(fields) < 10 || fields[3] != k.state {
				continue
			}
			address, hex, _ := strings.Cut(fields[1], ":")
			port, err := strconv.ParseUint(hex, 16, 16)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if wanted != nil && !wanted(int(port)) {
				continue
			}
			uid, err := strconv.Atoi(fields[7])
			if err != nil {
				uid = -1
			}
			found = append(found, Listener{Address: address, Port: int(port), UID: uid, inode: fields[9]})
		}
		return lines.Err()
	}
	for _, path := range k.files {
		if err := read(path); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// nameAll finds the programs that have these sockets. It keeps nothing of all other files.
func nameAll(ctx context.Context, root string, found []Listener) error {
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
		err := eachFile(ctx, filepath.Join(process, "fd"), func(link string) {
			// It may have been closed since.
			target, err := os.Readlink(link)
			if pids, ok := holders[target]; err == nil && ok && !slices.Contains(pids, pid) {
				holders[target] = append(pids, pid)
			}
		})
		if err != nil {
			return err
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

// eachFile calls do with each file in a directory of a process, which may have ended. A process can have a million of them.
func eachFile(ctx context.Context, dir string, do func(path string)) error {
	d, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		names, err := d.Readdirnames(1000)
		for _, name := range names {
			do(filepath.Join(dir, name))
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, io.EOF), errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ESRCH), errors.Is(err, syscall.EINVAL): // or it has ended
			return nil
		case err != nil:
			return err
		}
	}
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
}

// Processes returns every running sshd, with root as for Listeners.
func Processes(root string) ([]Process, error) {
	waiting, err := sockets(context.Background(), root, tcp, nil)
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
