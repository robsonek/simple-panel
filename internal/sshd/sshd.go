// Package sshd reads how the SSH server of the system is configured.
package sshd

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Program is the SSH server.
const Program = "/usr/sbin/sshd"

// Config is what the server does with its configuration as a whole: all files,
// defaults included. Match blocks are left out.
type Config struct {
	Listen          []netip.AddrPort
	Passwords       bool // somebody can log in with a password
	Root            bool // root can log in, in whatever way
	ExposesAuthInfo bool // sessions are told how they were opened
}

// Effective asks sshd for its configuration.
func Effective(ctx context.Context, r sysrun.Runner) (Config, error) {
	res, err := r.Run(ctx, sysrun.Cmd{Path: Program, Args: []string{"-T"}})
	if err != nil {
		var exit *sysrun.ExitError
		if errors.As(err, &exit) && exit.Stderr != "" {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(exit.Stderr))
		}
		return Config{}, err
	}
	c := Config{}
	values := map[string]string{}
	for line := range strings.Lines(res.Stdout) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		values[key] = value
		if key != "listenaddress" {
			continue
		}
		address, _, _ := strings.Cut(value, " ") // "rdomain NAME" may follow
		at, err := netip.ParseAddrPort(address)
		if err != nil {
			return Config{}, fmt.Errorf("sshd -T: %w", err)
		}
		c.Listen = append(c.Listen, at)
	}
	if len(c.Listen) == 0 {
		return Config{}, errors.New("sshd -T does not say where sshd listens")
	}
	c.Passwords = values["passwordauthentication"] != "no" || values["kbdinteractiveauthentication"] != "no"
	c.Root = values["permitrootlogin"] != "no"
	c.ExposesAuthInfo = values["exposeauthinfo"] == "yes"
	return c, nil
}

// Ports returns the TCP ports that sshd listens on, in ascending order.
func (c Config) Ports() []int {
	var ports []int
	for _, at := range c.Listen {
		ports = append(ports, int(at.Port()))
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}
