package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// spokenNames are abstract names at which nobody listens on a server, but to which root tells something nevertheless. A
// site could listen there. systemd tells Plymouth, the picture at the start of a desktop, the name of each unit that
// it starts, and with it which sites there are, what programs they have and when they start.
var spokenNames = []string{"/org/freedesktop/plymouthd"}

const (
	// guardUnit does at the start of the server what GuardSites does, and has the names above.
	guardUnit     = "simple-panel-guard.service"
	guardUnitFile = "/usr/lib/systemd/system/" + guardUnit

	// guardRecord has what was missing before the first site of this start of the server, one thing in each line. Whoever
	// is first writes it, the unit or an agent that finds that the unit has not, and it is gone with the next start.
	guardRecord = "/run/simple-panel-guard-start"

	unitMissed = guardUnit + " did not do its work"
	// writtenAt begins the record of an agent, before the start of the server that it is about, see startOfServer. The
	// unit has none: it cannot ask systemd yet.
	writtenAt = "written at "
)

// guardEvery is how often KeepGuards looks, and guardSoon the same while somebody has a name who will end: Plymouth,
// or a site that is being turned off. Replaced by tests.
var guardEvery, guardSoon = 5 * time.Minute, 5 * time.Second

// nameState is how it is with spokenNames.
type nameState struct {
	loose    bool   // systemd alone has a socket that still listens, because Plymouth has ended
	ending   bool   // Plymouth, or whatever else belongs to root, still listens
	stranger string // who has a name and is not root, or ""
	process  int    // of the stranger
}

// KeepGuards looks after the guards until ctx ends. The agent has none of the names itself: its next restart would give
// them to a site that waits.
func (a *Agent) KeepGuards(ctx context.Context) {
	for {
		// First of all: keepNames can have the unit run again, which would write down that nothing was missing.
		began, err := a.atTheStart(ctx)
		if err != nil {
			slog.Error("it cannot be told whether sites were kept from everything since the start of the server", "error", err)
			began = []api.Unguarded{{About: api.UnguardedStart, What: "it is not known whether " + guardUnit + " has done its work when the server started"}}
		}
		names, soon, err := a.keepNames(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Error("it cannot be told whether a site hears what systemd starts", "error", err)
			names = []api.Unguarded{{About: api.UnguardedStart, What: "it is not known whether a site hears what systemd starts"}}
		}
		a.mu.Lock()
		a.ofUnit = append(names, began...)
		a.mu.Unlock()
		wait := guardEvery
		if soon {
			wait = guardSoon
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			a.GuardSites()
		}
	}
}

// keepNames has the unit take the names if it does not have all of them, and shut what Plymouth has left behind. soon asks
// for another look before long.
func (a *Agent) keepNames(ctx context.Context) (missing []api.Unguarded, soon bool, err error) {
	if ok, err := a.exists(guardUnitFile); err != nil || !ok {
		return nil, false, err // the agent runs without the package, for tests
	}
	kept, err := a.keptNames(ctx)
	if err != nil {
		return nil, false, err
	}
	state, err := a.nameLook()
	if err != nil {
		return nil, false, err
	}
	if kept && !state.loose {
		return nil, state.ending, nil
	}
	if state.stranger != "" { // the unit could not have it either, until that program has ended
		if state.process != a.strangerSaid {
			slog.Warn("a site hears what systemd starts", "who", state.stranger, "process", state.process)
			a.strangerSaid = state.process
		}
		return heardBy(state.stranger), true, nil
	}
	started := a.systemctl(ctx, "restart", guardUnit)
	if kept, err = a.keptNames(ctx); err != nil {
		return nil, false, err
	}
	if state, err = a.nameLook(); err != nil {
		return nil, false, err
	}
	switch {
	case kept && !state.loose:
		return nil, state.ending, nil
	case state.stranger != "":
		return heardBy(state.stranger), true, nil
	}
	what := guardUnit + " cannot keep sites from hearing what systemd starts"
	if started != nil {
		what += ": " + started.Error()
	}
	return []api.Unguarded{{About: api.UnguardedStart, What: what}}, false, nil
}

func heardBy(stranger string) []api.Unguarded {
	return []api.Unguarded{{About: api.UnguardedName, What: listensToSystemd + ": " + stranger}}
}

const listensToSystemd = "systemd tells somebody the name of each unit that it starts, and so which sites there are and what they run"

// keptNames reports whether systemd has a socket for each name from the unit. That another process of root has a name says
// nothing: Plymouth ends a little after the start.
func (a *Agent) keptNames(ctx context.Context) (bool, error) {
	shown, err := a.showUnits(ctx, "Id,NFileDescriptorStore", []string{guardUnit})
	if err != nil {
		return false, err
	}
	n, err := strconv.Atoi(shown[guardUnit]["NFileDescriptorStore"])
	if err != nil {
		return false, fmt.Errorf("the store of %s: %w", guardUnit, err)
	}
	return n >= len(spokenNames), nil
}

// atTheStart returns what guardRecord says. Without a record the unit has not run, and this makes one: somebody may start
// it later, and what the sites have opened before stays.
//
// "systemctl soft-reboot" starts all sites again, but keeps the kernel with its guards, /run and the unit, which does not
// run again. So a record from before says nothing about this start, and what is missing now is found by GuardSites. The time
// of the record does not tell which start it is about: the clock may be set after the start.
func (a *Agent) atTheStart(ctx context.Context) (began []api.Unguarded, err error) {
	if ok, err := a.exists(guardUnitFile); err != nil || !ok {
		return nil, err
	}
	write := func(data []byte) error {
		uid, gid := a.owner(0, 0)
		return sysrun.WriteFile(a.at(guardRecord), data, 0o600, uid, gid)
	}
	start, startErr := a.startOfServer(ctx)
	data, err := os.ReadFile(a.at(guardRecord))
	if errors.Is(err, fs.ErrNotExist) {
		// Also without an answer of systemd: the next run of the unit would write down that nothing was missing.
		data = []byte(writtenAt + cmp.Or(start, "?") + "\n" + unitMissed + "\n")
		if err = write(data); err == nil && start == "" {
			a.guardUnsaid = true
		}
	}
	if err != nil || len(data) == 0 {
		return nil, err
	}
	if startErr != nil {
		return nil, startErr
	}
	_, count, _ := strings.Cut(start, "=")
	first := count == "" || count == "0" // the first start with this kernel, so the only one that a record can be about
	lines := string(data)
	if at, rest, ofAgent := strings.Cut(lines, "\n"); ofAgent && strings.HasPrefix(at, writtenAt) {
		switch strings.TrimPrefix(at, writtenAt) {
		case start:
		case "?":
			// A soft reboot ends the agent. So whoever has written this knows which start it is about, and another one does not.
			if !first && !a.guardUnsaid {
				return nil, nil
			}
			// From now on it is known, or the record would count for later starts as well.
			if err := write([]byte(writtenAt + start + "\n" + rest)); err != nil {
				return nil, err
			}
		default:
			return nil, nil
		}
		lines = rest
	} else if !first {
		return nil, nil // the unit only runs at the first start
	}
	for line := range strings.Lines(lines) {
		began = append(began, api.Unguarded{About: api.UnguardedStart, What: "when the server started, " + strings.TrimSpace(line)})
	}
	return began, nil
}

// AtBoot is what guardUnit does. It returns what is missing, in words.
func AtBoot() (missing []string, err error) {
	a := New(nil)
	a.GuardSites()
	for _, one := range a.guardProblems() {
		if one.About != api.UnguardedPeople { // the record is about what sites could do
			missing = append(missing, one.What)
		}
	}
	fresh, err := takeNames()
	if err != nil {
		missing = append(missing, listensToSystemd+": "+err.Error())
	}
	// The unit would lose the names if it failed for less than this.
	err = handOver(fresh)
	if notRecorded := a.recordStart(missing, err); notRecorded != nil {
		missing = append(missing, "this could not be written down for the agent: "+notRecorded.Error())
	}
	return missing, err
}

// recordStart writes guardRecord, unless there is one. notKept is why systemd does not keep the names, if so: they are
// free then once the unit has ended. If this is not the start of the server but an update that has brought the unit,
// nothing was missing that anybody had promised.
func (a *Agent) recordStart(missing []string, notKept error) error {
	if ok, err := a.exists(guardRecord); err != nil || ok {
		return err
	}
	// The directory of the socket of the agent comes after sysinit.target.
	running, err := a.exists(filepath.Dir(api.SocketPath))
	if err != nil {
		return err
	}
	if running {
		missing = nil
	}
	if notKept != nil && !running {
		missing = append(slices.Clone(missing), listensToSystemd+": "+notKept.Error())
	}
	var lines strings.Builder
	for _, what := range missing {
		lines.WriteString(strings.Join(strings.Fields(what), " ") + "\n")
	}
	uid, gid := a.owner(0, 0)
	return sysrun.WriteFile(a.at(guardRecord), []byte(lines.String()), 0o600, uid, gid)
}
