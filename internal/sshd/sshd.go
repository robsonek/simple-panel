// Package sshd reads how the SSH server of the system is configured.
package sshd

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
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
	Password        bool // PasswordAuthentication
	Keyboard        bool // KbdInteractiveAuthentication, which also asks for passwords
	Root            bool // root can log in, in whatever way
	ExposesAuthInfo bool // sessions are told how they were opened

	// Who can log in; no list allows everybody.
	AllowUsers, DenyUsers, AllowGroups, DenyGroups []string
}

// Passwords reports whether somebody can log in with a password.
func (c Config) Passwords() bool { return c.Password || c.Keyboard }

// Effective asks sshd for its configuration in the files. The running server
// may have read other ones, or have options on its command line.
func Effective(ctx context.Context, r sysrun.Runner) (Config, error) {
	return query(ctx, r, "-T")
}

// EffectiveFor is Effective with the Match blocks that apply to a user who comes
// from somewhere on the internet.
func EffectiveFor(ctx context.Context, r sysrun.Runner, user string, port int) (Config, error) {
	// sshd refuses to answer if a Match block needs something that is missing here.
	return query(ctx, r, "-T", "-C", fmt.Sprintf("user=%s,host=client.invalid,addr=203.0.113.1,laddr=127.0.0.1,lport=%d", user, port))
}

func query(ctx context.Context, r sysrun.Runner, args ...string) (Config, error) {
	res, err := r.Run(ctx, sysrun.Cmd{Path: Program, Args: args})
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
		switch key {
		case "allowusers":
			c.AllowUsers = append(c.AllowUsers, value)
		case "denyusers":
			c.DenyUsers = append(c.DenyUsers, value)
		case "allowgroups":
			c.AllowGroups = append(c.AllowGroups, value)
		case "denygroups":
			c.DenyGroups = append(c.DenyGroups, value)
		}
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
	c.Password = values["passwordauthentication"] != "no"
	c.Keyboard = values["kbdinteractiveauthentication"] != "no"
	c.Root = values["permitrootlogin"] != "no"
	c.ExposesAuthInfo = values["exposeauthinfo"] == "yes"
	return c, nil
}

// Refusing returns the directive that keeps a user out, or "". groups are all
// groups of the user. An entry for certain addresses, USER@HOST, is not taken for
// a refusal.
func (c Config) Refusing(user string, groups []string) string {
	matches := func(patterns []string, names ...string) bool {
		return slices.ContainsFunc(patterns, func(p string) bool {
			return slices.ContainsFunc(names, func(name string) bool { return Match(p, name) })
		})
	}
	allowed := func(pattern string) bool {
		name, _, _ := strings.Cut(pattern, "@")
		return Match(name, user)
	}
	switch {
	case matches(c.DenyUsers, user):
		return "DenyUsers"
	case len(c.AllowUsers) > 0 && !slices.ContainsFunc(c.AllowUsers, allowed):
		return "AllowUsers"
	case matches(c.DenyGroups, groups...):
		return "DenyGroups"
	case len(c.AllowGroups) > 0 && !matches(c.AllowGroups, groups...):
		return "AllowGroups"
	}
	return ""
}

// Match reports whether a name fits a pattern of sshd, which knows * and ?.
func Match(pattern, name string) bool {
	expression := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern))
	ok, err := regexp.MatchString("^(?:"+expression+")$", name)
	return ok && err == nil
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
