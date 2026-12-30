package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A change of the firewall goes on once it has begun, whoever has left. Only a power cut, or somebody who kills the agent, ends one
// in the middle. More get in than wanted then, never fewer, and the files of ufw may not be what the kernel has. So the change is
// noted before it begins, and the agent finishes it when it starts.

// firewallReload is noted while ufw loads all rules again. It turns the firewall off for that, also for the next start of the system.
const firewallReload = "firewall:reload"

// firewallCut is what the note has: the changes that were cut off. Without any, one has failed, which nobody makes again by itself:
// then the rules only have to be loaded again.
type firewallCut struct {
	Apply *api.FirewallApply `json:",omitempty"`
	SSH   *api.FirewallSSH   `json:",omitempty"`
}

func (a *Agent) readFirewallCut() (cut firewallCut, there bool, err error) {
	text, err := a.unfinished(firewallMarker)
	if err != nil || text == "" {
		return cut, false, err
	}
	if err := json.Unmarshal([]byte(text), &cut); err != nil {
		slog.Warn("the note about a change of the firewall cannot be read, so only its rules are loaded again", "error", err)
		return firewallCut{}, true, nil
	}
	return cut, true, nil
}

func (a *Agent) noteFirewallCut(cut firewallCut) error {
	text, err := json.Marshal(cut)
	if err != nil {
		return err
	}
	return a.mark(firewallMarker, string(text))
}

// How a change of the firewall has ended.
type firewallEnd int

const (
	firewallDone   firewallEnd = iota
	firewallAsWas              // it has failed, what could not be done was taken back, and the kernel has what the files say
	firewallBroken             // it has failed, and the kernel may have other rules than the files
	firewallUnfit              // it never began, because what it was about is not so any more
)

// firewallChange is a change of the rules, whoever plans it. onceFirewall makes it.
type firewallChange struct {
	steps  []firewallStep
	going  []firewall.Rule
	wanted []api.FirewallRule // by which rules somebody is to get in afterwards at the ports of going, see firewall.Server.Remove
	mine   []api.FirewallRule // all that this is about

	part func(*firewallCut) firewallPart // its place in the note
	left func(context.Context) error     // why the files do not have what they are to have, or nil
	back func(context.Context) error     // takes back what cannot be done
	done func(context.Context) error     // what else belongs to it once it is done, or nil. If this fails, the change stays

	// If all of a change is taken back, asBefore says why the files let in others than before, or nil. Otherwise it is nil.
	asBefore func(context.Context) error
	failed   func(firewallEnd, error) error // what somebody reads then
}

// firewallPart is the place of a change of one kind in the note.
type firewallPart struct {
	set, drop func()
	there     bool
}

// endOfFirewall is the only one that says how a change has ended, once it is made or, if it has failed, once that is taken back. It
// takes nobody's word for it: neither ufw nor the files prove that the kernel has a rule. Without an error the change is done, or it is
// as it was.
func (a *Agent) endOfFirewall(ctx context.Context, change firewallChange, failed error) (firewallEnd, error) {
	files, end := change.left, firewallDone
	if failed != nil {
		files, end = change.asBefore, firewallAsWas
	}
	if off, err := a.unfinished(firewallReload); err != nil {
		return firewallBroken, err
	} else if off != "" { // nothing can be asked
		return firewallBroken, rpc.Failed("the firewall is off, because it could not load its rules", nil)
	}
	if differ, err := a.notInKernel(ctx, change.mine); err != nil {
		return firewallBroken, err
	} else if len(differ) > 0 {
		return firewallBroken, kernelProblem(&firewall.DifferError{Rules: differ})
	}
	if files != nil {
		if err := files(ctx); err != nil {
			return firewallBroken, err
		}
	}
	return end, nil
}

// onceFirewall makes a change of the firewall and is the only one that does. It notes it before, has endOfFirewall look how it has ended,
// and brings the note up to date. If there is nothing to do, it asks the kernel all the same.
func (a *Agent) onceFirewall(ctx context.Context, change firewallChange, p rpc.Progress) error {
	cut, earlier, err := a.readFirewallCut()
	if err != nil {
		return err
	}
	off, err := a.unfinished(firewallReload)
	if err != nil {
		return err
	}
	missing, err := a.notInKernel(ctx, change.mine)
	if err != nil {
		return err
	}
	if change.done == nil {
		change.done = func(context.Context) error { return nil }
	}
	if earlier = earlier || off != ""; !earlier && len(change.steps)+len(change.going)+len(missing) == 0 {
		return change.done(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx) // from here on it goes on to the end
	a.changingFirewall.Store(true)
	defer a.changingFirewall.Store(false)
	change.part(&cut).set()
	if err := a.noteFirewallCut(cut); err != nil {
		return err
	}
	loaded, failed := a.changeRules(ctx, change, earlier, p)
	end := firewallBroken
	if failed == nil {
		end, failed = a.endOfFirewall(ctx, change, nil)
	}
	if failed != nil {
		if change.asBefore != nil { // now already, or it would be made again if this is cut off
			if err := a.closeFirewallNote(change.part, firewallBroken, false); err != nil {
				slog.Error("the note about a change of the firewall stays", "error", err)
			}
		}
		var unknown error
		if unknown = change.back(ctx); unknown == nil {
			end, unknown = a.endOfFirewall(ctx, change, failed)
		}
		if unknown != nil {
			slog.Error("a change of the firewall was not taken back", "error", unknown)
		} else if errors.Is(failed, errFirewallOff) { // it is on again
			failed = rpc.Failed("ufw could not load the rules with the new ones, and those that the kernel does not have were taken out again", failed)
		}
		if change.failed != nil {
			failed = change.failed(end, failed)
		}
	} else if failed = change.done(ctx); failed != nil && a.finishingFirewall.Load() {
		end = firewallBroken // it stays in the note, so that the agent tries again
	}
	if err := a.closeFirewallNote(change.part, end, loaded); err != nil {
		if failed == nil {
			return err
		}
		slog.Error("the note about a change of the firewall stays", "error", err)
	}
	return failed
}

// closeFirewallNote is the only one that takes something out of the note, once a change has ended.
//
//   - A change that is done, or that is not possible any more, goes.
//   - One that was cut off and is to be finished stays with any other end, so that the agent tries again. Nobody has read that it has
//     failed.
//   - One that somebody waits for goes if it has failed, because he reads that. Nobody makes it again by itself.
//
// The note itself only goes if no change is in it and the kernel has what the files say. The look at the end of a change is only about
// the rules of that one. So if an earlier one has left the note, the rules must have been loaded since, as loaded says.
//
// If something could not be found out before a change began, nobody calls this, and the note stays as it is.
func (a *Agent) closeFirewallNote(part func(*firewallCut) firewallPart, end firewallEnd, loaded bool) error {
	cut, there, err := a.readFirewallCut()
	if err != nil || !there {
		return err
	}
	if finishing := a.finishingFirewall.Load(); end == firewallDone || end == firewallUnfit || !finishing {
		part(&cut).drop()
	}
	if loaded && (end == firewallDone || end == firewallAsWas) && cut == (firewallCut{}) {
		return a.remove(markerPath(firewallMarker))
	}
	return a.noteFirewallCut(cut)
}

// loadFirewall has the kernel get what the files of ufw say. If ufw has turned the firewall off to load them, that turns it on again. If the
// owner has turned it off, there is nothing to load.
func (a *Agent) loadFirewall(ctx context.Context) error {
	if off, err := a.unfinished(firewallReload); err != nil {
		return err
	} else if off != "" {
		if loaded, err := a.turnOnAgain(ctx); err != nil || loaded {
			return err
		}
	}
	return a.reloadFirewall(ctx)
}

// reloadFirewall has ufw load all rules again, if the firewall is on. For a moment that refuses every new connection.
func (a *Agent) reloadFirewall(ctx context.Context) error {
	if active, _, err := a.firewallMode(ctx); err != nil || !active {
		return err
	}
	if err := a.mark(firewallReload, markApply); err != nil {
		return err
	}
	if _, err := a.ufw(ctx, "reload"); err != nil {
		failed := rpc.Failed("the firewall does not load its rules again", err) // for example because another ufw runs
		if loaded, err := a.turnOnAgain(ctx); err != nil || loaded {
			return err
		}
		return failed
	}
	return a.remove(markerPath(firewallReload))
}

var errFirewallOff = errors.New("ufw has turned the firewall off")

// turnOnAgain turns the firewall on if ufw has turned it off to load its rules. That loads them as well. If it is on, nobody knows
// whether the kernel has got them, and loaded is false.
func (a *Agent) turnOnAgain(ctx context.Context) (loaded bool, err error) {
	active, _, err := a.firewallMode(ctx)
	if err != nil {
		return false, err
	}
	if !active {
		if _, err := a.ufw(ctx, "--force", "enable"); err != nil {
			return false, rpc.Failed("the firewall is off, because it could not load its rules, and does not turn on again", errors.Join(errFirewallOff, err))
		}
	}
	return !active, a.remove(markerPath(firewallReload))
}

// finishFirewall finishes what was cut off, or loads the rules again if that cannot be done any more. The agent does it at its
// start, before anything else of the server is renewed, and tries again if it fails.
func (a *Agent) finishFirewall(ctx context.Context) error {
	release, err := a.acquire(ctx, changeLock)
	if err != nil {
		return err
	}
	defer release()
	a.finishingFirewall.Store(true)
	defer a.finishingFirewall.Store(false)
	ctx = context.WithoutCancel(ctx)
	cut, _, err := a.readFirewallCut()
	if err != nil {
		return err
	}
	p := func(text string) { slog.Info("finishing a change of the firewall", "progress", text) }
	var failed error
	if req := cut.Apply; req != nil {
		_, err := a.applyFirewall(ctx, *req, p)
		failed = errors.Join(failed, a.finished(applyPart(nil), err))
	}
	if req := cut.SSH; req != nil {
		_, err := a.firewallSSH(ctx, *req, p)
		failed = errors.Join(failed, a.finished(sshNotePart(nil), err))
	}
	if cut, _, err = a.readFirewallCut(); err != nil {
		return errors.Join(failed, err)
	}
	if cut != (firewallCut{}) {
		return cmp.Or(failed, errors.New("a change of the firewall is still in the note"))
	}
	// If a note is left, all that is to be done is to load the rules.
	rest := firewallChange{back: func(context.Context) error { return nil }, part: func(*firewallCut) firewallPart {
		return firewallPart{set: func() {}, drop: func() {}}
	}}
	if failed = errors.Join(failed, a.onceFirewall(ctx, rest, p)); failed == nil {
		if err := a.noteSSHAccess(ctx, false); err != nil {
			slog.Warn("whether somebody else is to reach SSH by now cannot be found out", "error", err)
		}
	}
	return failed
}

// finished looks at what has come of a change that was cut off, and returns why it is to be tried again, or nil. If it has begun, the
// note is up to date. If it has not, it goes only if the agent has found out that it cannot be done any more.
func (a *Agent) finished(part func(*firewallCut) firewallPart, err error) error {
	if err == nil {
		return nil
	}
	cut, _, noteErr := a.readFirewallCut()
	if noteErr != nil || !part(&cut).there {
		slog.Warn("a change of the firewall that was cut off is finished, but not all of it was possible", "error", err)
		return noteErr
	}
	if known := (*rpc.Error)(nil); !errors.As(err, &known) || known.Code != rpc.CodeConflict && known.Code != rpc.CodeInvalid {
		return err
	}
	slog.Warn("a change of the firewall that was cut off is not possible any more", "error", err)
	return a.closeFirewallNote(part, firewallUnfit, false)
}

func applyPart(req *api.FirewallApply) func(*firewallCut) firewallPart {
	return func(cut *firewallCut) firewallPart {
		return firewallPart{func() { cut.Apply = req }, func() { cut.Apply = nil }, cut.Apply != nil}
	}
}

func sshNotePart(req *api.FirewallSSH) func(*firewallCut) firewallPart {
	return func(cut *firewallCut) firewallPart {
		return firewallPart{func() { cut.SSH = req }, func() { cut.SSH = nil }, cut.SSH != nil}
	}
}

// isFirewallCut reports whether a change was cut off or has failed, and neither the agent nor another change has put that right yet.
func (a *Agent) isFirewallCut() (bool, error) {
	if a.changingFirewall.Load() && !a.finishingFirewall.Load() {
		return false, nil
	}
	for _, marker := range []string{firewallMarker, firewallReload} {
		if text, err := a.unfinished(marker); err != nil || text != "" {
			return true, err
		}
	}
	return false, nil
}
