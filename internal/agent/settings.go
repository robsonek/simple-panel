package agent

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// factWait is how long each program has for its answer about the settings of the server. They are
// asked at the same time, and the page waits two seconds for all.
const factWait = 1500 * time.Millisecond

// clockWait is how long after a start of the server the clock may take until something has set it.
const clockWait = 5 * time.Minute

// serverSettings implements api.OpServerSettings. What cannot be read is not known, and does not keep
// the rest from being said.
func (a *Agent) serverSettings(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServerSettings, error) {
	s := api.ServerSettings{SwapMB: -1, FreeMB: -1}
	ctx, cancel := context.WithTimeout(ctx, factWait)
	defer cancel()
	var all sync.WaitGroup
	all.Go(func() {
		s.ClockSynced, s.ClockKnown = a.clockSynced(ctx)
		if up, err := a.uptime(); err == nil && s.ClockKnown && !s.ClockSynced && time.Duration(up)*tick < clockWait {
			s.ClockKnown, s.ClockSoon = false, true
		}
	})
	all.Go(func() { s.Database, s.DatabaseUnknown = a.databaseMemory(ctx) })
	memory := a.memory()
	s.MemoryMB = memory["MemTotal:"] / 1024
	if swap, ok := memory["SwapTotal:"]; ok {
		s.SwapMB = swap / 1024
	}
	if free, _, err := a.space(a.at("/")); err != nil {
		slog.Warn("cannot tell how much space is left", "path", "/", "error", err)
	} else {
		s.FreeMB = int(free >> 20)
	}
	if ok, err := a.exists("/swapfile"); err == nil {
		s.SwapFile = ok
	}
	s.Redis, s.Overcommit = a.redisOvercommit()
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
	all.Wait()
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

// redisOvercommit returns whether any site has an instance of Redis, and how the kernel gives out memory
// then, see api.ServerSettings.
func (a *Agent) redisOvercommit() (some bool, value int) {
	records, err := filepath.Glob(filepath.Join(a.at(redisDir), "*.json"))
	if err != nil {
		slog.Warn("cannot tell whether a site has Redis", "error", err)
		return true, -1
	}
	if len(records) == 0 {
		return false, 0
	}
	value, ok, err := a.kernelValue(overcommit)
	if err != nil || !ok {
		slog.Warn("cannot tell how the kernel gives out memory", "error", err)
		return true, -1
	}
	return true, value
}
