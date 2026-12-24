package sshd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Local returns the address at which this server reaches a sshd that listens at
// at, which may stand for all addresses.
func Local(at netip.AddrPort) netip.AddrPort {
	if !at.Addr().IsUnspecified() {
		return at
	}
	local := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	if at.Addr().Is6() {
		local = netip.IPv6Loopback()
	}
	return netip.AddrPortFrom(local, at.Port())
}

// Greeting returns the first line that the server at an address sends. That of
// sshd starts with "SSH-".
func Greeting(ctx context.Context, address string) (string, error) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	return bufio.NewReader(conn).ReadString('\n')
}

var deniedMethods = regexp.MustCompile(`Permission denied \(([^)]*)\)`)

// Offered asks the running sshd at an address with which methods a user can log
// in.
func Offered(ctx context.Context, r sysrun.Runner, user string, at netip.AddrPort) ([]string, error) {
	res, err := r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/ssh", Args: []string{
		"-F", "none", "-o", "BatchMode=yes", "-o", "PreferredAuthentications=none", "-o", "ConnectTimeout=5",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR",
		"-p", strconv.Itoa(int(at.Port())), "-l", user, "--", at.Addr().String(), "true",
	}})
	m := deniedMethods.FindStringSubmatch(res.Stderr)
	if m == nil {
		var exit *sysrun.ExitError
		if errors.As(err, &exit) && strings.TrimSpace(exit.Stderr) != "" {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("sshd at %s does not say how one can log in: %w", at, err)
	}
	return strings.Split(m[1], ","), nil
}
