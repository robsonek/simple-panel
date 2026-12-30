package setup

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
)

const loginctl = "/usr/bin/loginctl"

// sshSession is somebody who has logged in from elsewhere, and not as a site.
type sshSession struct {
	id, user string
	from     netip.Addr
}

// loggedIn are those that logind knows, also if the connection has ended and something of them goes on, such as tmux. A session of a
// site is not one: its owner cannot run this.
func (s *Setup) loggedIn(ctx context.Context) (sessions []sshSession, err error) {
	list, err := s.command(ctx, loginctl, "list-sessions", "--no-legend")
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(list) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		text, err := s.command(ctx, loginctl, "show-session", fields[0], "--property=Name", "--property=Remote", "--property=RemoteHost")
		if err != nil {
			return nil, err
		}
		is := map[string]string{}
		for line := range strings.Lines(text) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			is[name] = value
		}
		if is["Remote"] == "no" || strings.HasPrefix(is["Name"], "sp_") {
			continue
		}
		from, err := netip.ParseAddr(is["RemoteHost"])
		if is["Remote"] != "yes" || err != nil {
			return nil, fmt.Errorf("logind does not say from which address somebody has logged in: %q", text)
		}
		sessions = append(sessions, sshSession{fields[0], is["Name"], from.Unmap().WithZone("")})
	}
	return sessions, nil
}

// ownAddress returns from which address whoever runs this has logged in, or ok is false if nobody can tell.
func (s *Setup) ownAddress(ctx context.Context) (from netip.Addr, ok bool, err error) {
	id, err := os.ReadFile(s.at("/proc/self/sessionid")) // logind names a session by it
	if errors.Is(err, os.ErrNotExist) {
		return from, false, nil
	}
	if err != nil {
		return from, false, err
	}
	sessions, err := s.loggedIn(ctx)
	for _, session := range sessions {
		if session.id == strings.TrimSpace(string(id)) {
			return session.from, true, err
		}
	}
	return from, false, err
}
