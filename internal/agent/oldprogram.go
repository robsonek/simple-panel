package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"time"
)

// After an upgrade of packages, Refresh restarts what still runs the previous program. If that is not
// possible, for example because of a mistake in a file of the owner, the service goes on without the
// fix that was installed. Nobody would notice that. So it is recorded here, shown by listServices, and
// tried again until it succeeds.

// refusedFile has these services. It is gone after a restart of the server, and so are their programs.
const refusedFile = refreshDir + "/refused"

// oldProgram is a service that runs a program from before an upgrade.
type oldProgram struct {
	PID    int       // of the process that this is about: another one has another program
	Since  time.Time // when the restart was refused for the first time, right after the upgrade
	Reason string
}

// oldPrograms returns the record, by unit.
func (a *Agent) oldPrograms() (map[string]oldProgram, error) {
	data, err := os.ReadFile(a.at(refusedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var old map[string]oldProgram
	if err == nil {
		err = json.Unmarshal(data, &old)
	}
	return old, err
}

// refusals collects what one pass of Refresh finds out.
type refusals struct {
	reasons map[string]string // by unit
	started map[string]bool   // those that were started again
}

func (r *refusals) add(reason string, services ...outdated) {
	for _, s := range services {
		r.reasons[s.unit] = tail(reason)
	}
}

// recordRefusals writes the record after a pass. all are the services with an old program at its
// start. What it did not get to keeps the reason from before.
func (a *Agent) recordRefusals(r refusals, all []outdated) error {
	before, err := a.oldPrograms()
	if err != nil {
		slog.Warn("it is not known since when some services run an old program", "error", err)
	}
	old := map[string]oldProgram{}
	for _, s := range all {
		last, known := before[s.unit]
		if known = known && last.PID == s.pid; !known {
			last = oldProgram{PID: s.pid, Since: a.now().UTC()}
		}
		reason, refused := r.reasons[s.unit]
		if refused {
			last.Reason = reason
		} else if !known || r.started[s.unit] {
			continue
		}
		old[s.unit] = last
	}
	if len(old) == 0 {
		return a.remove(refusedFile)
	}
	data, err := json.Marshal(old)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.at(refreshDir), 0o755); err != nil {
		return err
	}
	// A reason can name something from a file that only root may read.
	return a.writeFile(file{path: refusedFile, data: data, mode: 0o600})
}

// KeepRestarts tries what Refresh could not restart again, until ctx ends.
func (a *Agent) KeepRestarts(ctx context.Context) {
	for wait := firstCheck; ; wait = checkEvery {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			if err := a.retryRestarts(ctx); err != nil && ctx.Err() == nil {
				slog.Error("services that run an old program cannot be restarted", "error", err)
			}
		}
	}
}

// retryRestarts starts Refresh again if a restart was refused.
func (a *Agent) retryRestarts(ctx context.Context) error {
	old, err := a.oldPrograms()
	if err == nil && len(old) == 0 {
		return nil
	}
	// If the record cannot be read, Refresh writes a new one.
	return errors.Join(err, a.armRefresh(ctx))
}
