package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
)

const loginctl = "/usr/bin/loginctl"

// sshSession is somebody who has logged in from elsewhere, and not as a site.
type sshSession struct {
	id, user string
	from     netip.Addr
}

// loggedIn are those that logind knows, also if the connection has ended and something of them goes on, such as tmux. A session of a
// site is not one: its owner cannot run this. Neither is one that did not come over the network, or from this server itself, for example
// through a tunnel: the firewall is not asked about it.
func (s *Setup) loggedIn(ctx context.Context) (sessions []sshSession, err error) {
	all, err := s.listSessions(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(all)) {
		user := all[id]
		if strings.HasPrefix(user, "sp_") {
			continue
		}
		text, err := s.command(ctx, loginctl, "show-session", id, "--property=Remote", "--property=RemoteHost")
		if err != nil {
			if now, listErr := s.listSessions(ctx); listErr != nil || now[id] != "" {
				return nil, err
			}
			continue // it has ended meanwhile
		}
		is := map[string]string{}
		for line := range strings.Lines(text) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			is[name] = value
		}
		if is["Remote"] == "no" || is["RemoteHost"] == "UNKNOWN" { // what sshd says of a connection without an address
			continue
		}
		from, err := netip.ParseAddr(is["RemoteHost"])
		if is["Remote"] != "yes" || err != nil {
			return nil, fmt.Errorf("logind does not say from which address %s has logged in: %q", user, text)
		}
		if from = from.Unmap().WithZone(""); !from.IsLoopback() {
			sessions = append(sessions, sshSession{id, user, from})
		}
	}
	return sessions, nil
}

// listSessions returns the user of each session, by its ID.
func (s *Setup) listSessions(ctx context.Context) (map[string]string, error) {
	text, err := s.command(ctx, loginctl, "list-sessions", "--no-legend", "--full")
	users := map[string]string{}
	for line := range strings.Lines(text) {
		if fields := strings.Fields(line); len(fields) > 2 { // the second one is the UID
			users[fields[0]] = fields[2]
		} else if len(fields) > 0 {
			return nil, fmt.Errorf("the list of logind cannot be read: %q", line)
		}
	}
	return users, err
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
