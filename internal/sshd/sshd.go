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

// SessionProgram is what it starts for every connection.
const SessionProgram = "/usr/lib/openssh/sshd-session"

// Config is what the server does with its configuration as a whole: all files,
// defaults included. Match blocks are left out.
type Config struct {
	User            string     // for whom Match blocks were applied, "" if for nobody
	From            netip.Addr // from where, unset if that is not known
	Listen          []netip.AddrPort
	Password        bool // PasswordAuthentication
	Keyboard        bool // KbdInteractiveAuthentication, which also asks for passwords
	Root            bool // root can log in, in whatever way
	ExposesAuthInfo bool // sessions are told how they were opened

	// Settings are the values of every setting by its name in lower case, as
	// "sshd -T" prints them.
	Settings map[string][]string

	// Who can log in; no list allows everybody.
	AllowUsers, DenyUsers, AllowGroups, DenyGroups []string
}

// Passwords reports whether somebody can log in with a password.
func (c Config) Passwords() bool { return c.Password || c.Keyboard }

// Refuses reports whether sshd ends every connection without an answer. For one from this
// server itself, somebody can want that: it then says nothing about others.
func (c Config) Refuses() bool { return c.Setting("refuseconnection") == "yes" }

// Setting returns the value of a setting that has one, or "".
func (c Config) Setting(name string) string { return strings.Join(c.Settings[name], " ") }

// Effective asks sshd for its configuration in the files. The running server
// may have read other ones, or have options on its command line.
func Effective(ctx context.Context, r sysrun.Runner) (Config, error) {
	c, err := query(ctx, r, "-T")
	if err != nil && strings.Contains(err.Error(), "'lport' not in connection test specification") {
		// It wants to know the port if there is a Match block for one. With a port that
		// nobody uses, the answer is the same as without such a block.
		return query(ctx, r, "-T", "-C", "lport=1")
	}
	return c, err
}

// EffectiveFor is Effective with the Match blocks that apply to a user who comes
// from somewhere on the internet.
func EffectiveFor(ctx context.Context, r sysrun.Runner, user string, port int) (Config, error) {
	return EffectiveFrom(ctx, r, user, netip.Addr{}, port)
}

// EffectiveFrom is EffectiveFor for a user who comes from an address, if that is set.
func EffectiveFrom(ctx context.Context, r sysrun.Runner, user string, from netip.Addr, port int) (Config, error) {
	// sshd does not look up names unless it is told to: the host is then the address.
	host, address := "client.invalid", "203.0.113.1"
	if from.IsValid() {
		host, address = from.String(), from.String()
	}
	c, err := effectiveOn(ctx, r, user, host, address, netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port)))
	c.User, c.From = user, from
	return c, err
}

// EffectiveHere is Effective with the Match blocks that apply to a user whom this server
// itself connects to one of its addresses: he then comes from that address. host is what
// sshd takes for the name of the client.
func EffectiveHere(ctx context.Context, r sysrun.Runner, user, host string, at netip.AddrPort) (Config, error) {
	c, err := effectiveOn(ctx, r, user, host, at.Addr().String(), at)
	c.User, c.From = user, at.Addr()
	return c, err
}

func effectiveOn(ctx context.Context, r sysrun.Runner, user, host, address string, to netip.AddrPort) (Config, error) {
	// It refuses to answer if a Match block needs something that is missing here.
	return query(ctx, r, "-T", "-C", fmt.Sprintf("user=%s,host=%s,addr=%s,laddr=%s,lport=%d", user, host, address, to.Addr(), to.Port()))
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
	c := Config{Settings: map[string][]string{}}
	for line := range strings.Lines(res.Stdout) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		c.Settings[key] = append(c.Settings[key], value)
	}
	for _, value := range c.Settings["listenaddress"] {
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
	c.AllowUsers, c.DenyUsers = c.Settings["allowusers"], c.Settings["denyusers"]
	c.AllowGroups, c.DenyGroups = c.Settings["allowgroups"], c.Settings["denygroups"]
	c.Password = c.Setting("passwordauthentication") != "no"
	c.Keyboard = c.Setting("kbdinteractiveauthentication") != "no"
	c.Root = c.Setting("permitrootlogin") != "no"
	c.ExposesAuthInfo = c.Setting("exposeauthinfo") == "yes"
	return c, nil
}

// Scope says for which clients an entry of AllowUsers or DenyUsers, USER or
// USER@HOST, means a user.
type Scope int

const (
	Never Scope = iota
	Sometimes
	Always
)

// ScopeOf returns the Scope of an entry for a user. A list of hosts that is
// neither "*" nor has only negations, which never match, is Sometimes.
func ScopeOf(entry, user string) Scope {
	name, hosts, limited := strings.Cut(entry, "@")
	if !Match(name, user) {
		return Never
	}
	if !limited || hosts == "*" {
		return Always
	}
	for host := range strings.SplitSeq(hosts, ",") {
		if !strings.HasPrefix(host, "!") {
			return Sometimes
		}
	}
	return Never
}

// Access tells where a user can log in from: Always means from everywhere. If it
// is less, the directive is the reason. groups are all groups of the user.
func (c Config) Access(user string, groups []string) (where Scope, directive string) {
	widest := func(entries []string) Scope {
		scope := Never
		for _, entry := range entries {
			scope = max(scope, ScopeOf(entry, user))
		}
		return scope
	}
	named := func(patterns []string) bool {
		return slices.ContainsFunc(patterns, func(p string) bool {
			return slices.ContainsFunc(groups, func(group string) bool { return Match(p, group) })
		})
	}
	denied, allowed := widest(c.DenyUsers), Always
	if len(c.AllowUsers) > 0 {
		allowed = widest(c.AllowUsers)
	}
	switch {
	case denied == Always:
		return Never, "DenyUsers"
	case allowed == Never:
		return Never, "AllowUsers"
	case named(c.DenyGroups):
		return Never, "DenyGroups"
	case len(c.AllowGroups) > 0 && !named(c.AllowGroups):
		return Never, "AllowGroups"
	case denied == Sometimes:
		return Sometimes, "DenyUsers"
	case allowed == Sometimes:
		return Sometimes, "AllowUsers"
	}
	return Always, ""
}

// Match reports whether a name fits a pattern of sshd, which knows * and ?.
func Match(pattern, name string) bool {
	expression := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern))
	ok, err := regexp.MatchString("^(?:"+expression+")$", name)
	return ok && err == nil
}

// ListensAt reports whether sshd listens at an address with this configuration.
func (c Config) ListensAt(at netip.AddrPort) bool {
	return slices.ContainsFunc(c.Listen, func(l netip.AddrPort) bool {
		every := l.Addr().IsUnspecified() && l.Addr().Is4() == at.Addr().Is4()
		return l.Port() == at.Port() && (every || l.Addr().WithZone("") == at.Addr())
	})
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
