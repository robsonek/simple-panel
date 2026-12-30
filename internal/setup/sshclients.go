package setup

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// sshClients returns the address from which the SSH session of this process comes. If
// there is none, or it cannot be told, own is false and the addresses are all that may be
// it: those of all connections to the SSH server.
func (s *Setup) sshClients() (clients []netip.Addr, own bool, err error) {
	ports, err := s.runningSSH()
	if err != nil {
		return nil, false, err
	}
	connections, err := s.connections(ports)
	if err != nil {
		return nil, false, err
	}
	// The processes of sshd above this one have the socket of the session.
	for pid := s.self; pid > 1; pid = s.parent(pid) {
		links, _ := filepath.Glob(s.at(fmt.Sprintf("/proc/%d/fd/*", pid)))
		for _, link := range links {
			target, _ := os.Readlink(link)
			if client, ok := connections[target]; ok {
				return []netip.Addr{client}, true, nil
			}
		}
	}
	for _, client := range connections {
		if !slices.Contains(clients, client) {
			clients = append(clients, client)
		}
	}
	// In tmux and screen this is the address of the connection that has started them, and
	// the one that is attached now may come from elsewhere. With mosh there is no
	// connection any more. So this is one more that may be it.
	if fields := strings.Fields(s.getenv("SSH_CONNECTION")); len(fields) > 0 {
		if client, err := netip.ParseAddr(fields[0]); err == nil {
			if client = client.Unmap().WithZone(""); !slices.Contains(clients, client) {
				clients = append(clients, client)
			}
			own = len(clients) == 1
		}
	}
	slices.SortFunc(clients, netip.Addr.Compare)
	return clients, own, nil
}

// parent returns the PID of the parent of a process, or 0.
func (s *Setup) parent(pid int) int {
	status, err := os.ReadFile(s.at(fmt.Sprintf("/proc/%d/status", pid)))
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(status)) {
		if value, ok := strings.CutPrefix(line, "PPid:"); ok {
			parent, _ := strconv.Atoi(strings.TrimSpace(value))
			return parent
		}
	}
	return 0
}

// connections returns the clients that are connected to these ports, by what the links
// in /proc/PID/fd say about the socket.
func (s *Setup) connections(ports []int) (map[string]netip.Addr, error) {
	found := map[string]netip.Addr{}
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(s.at(path))
		if errors.Is(err, os.ErrNotExist) {
			continue // no IPv6
		}
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "01" { // TCP_ESTABLISHED
				continue
			}
			_, local, _ := strings.Cut(fields[1], ":")
			port, err := strconv.ParseUint(local, 16, 16)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if !slices.Contains(ports, int(port)) {
				continue
			}
			remote, _, _ := strings.Cut(fields[2], ":")
			client, err := parseProcAddress(remote)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			found["socket:["+fields[9]+"]"] = client
		}
	}
	return found, nil
}

// parseProcAddress reads an address as the kernel prints it on the architectures that
// Debian calls amd64 and arm64: in words of four bytes, the last one first.
func parseProcAddress(text string) (netip.Addr, error) {
	data, err := hex.DecodeString(text)
	if err != nil || len(data)%4 != 0 {
		return netip.Addr{}, fmt.Errorf("%q is not an address", text)
	}
	for word := range slices.Chunk(data, 4) {
		slices.Reverse(word)
	}
	address, ok := netip.AddrFromSlice(data)
	if !ok {
		return netip.Addr{}, fmt.Errorf("%q is not an address", text)
	}
	return address.Unmap(), nil
}
