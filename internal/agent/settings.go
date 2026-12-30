package agent

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// factWait is how long the programs have for their answers about the settings of the server. The page waits two seconds.
const factWait = 1500 * time.Millisecond

// clockWait is how long after a start of the server the clock may take until something has set it.
const clockWait = 5 * time.Minute

// serverSettings implements api.OpServerSettings. What cannot be read is not known, and does not keep
// the rest from being said.
func (a *Agent) serverSettings(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServerSettings, error) {
	var s api.ServerSettings
	ctx, cancel := context.WithTimeout(ctx, factWait)
	defer cancel()
	s.ClockSynced, s.ClockKnown = a.clockSynced(ctx)
	if up, err := a.uptime(); err == nil && s.ClockKnown && !s.ClockSynced && time.Duration(up)*tick < clockWait {
		s.ClockKnown, s.ClockSoon = false, true
	}
	s.Zone, _ = a.zone()
	if access, err := a.panelAccess(); err != nil {
		slog.Warn("cannot tell whether nginx asks for a password in front of the panel", "error", err)
	} else {
		s.Access = &access
	}
	people, err := a.people()
	_, users, _, numbersErr := a.userNumbers()
	shared, sharedErr := a.sharedNumbers()
	s.People, s.Shared, s.NumbersOfSites = people, shared, users.ofSites()
	if len(people) > 0 {
		s.PeopleDoubt = a.peopleSpared(ctx, people)
	}
	if err := errors.Join(err, sharedErr, numbersErr); err != nil {
		slog.Warn("cannot tell which numbers accounts have and get", "error", err)
		s.PeopleUnknown = true
	}
	return s, nil
}

// clockSynced reports whether the clock is set by the internet, whichever program does that.
func (a *Agent) clockSynced(ctx context.Context) (synced, known bool) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: timedatectl, Args: []string{"show", "--property=NTPSynchronized", "--value"}})
	if err != nil {
		slog.Warn("cannot tell whether the clock is synchronized", "error", withStderr(err))
		return false, false
	}
	answer := strings.TrimSpace(res.Stdout)
	return answer == "yes", answer == "yes" || answer == "no"
}
