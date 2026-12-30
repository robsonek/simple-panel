package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/robsonek/simple-panel/internal/api"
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
	firewallAsWas              // it has failed, and everything is as it was before it began
	firewallBroken             // it has failed, and the kernel may have other rules than the files
	firewallUnfit              // it never began, because what it was about is not so any more
)

// closeFirewallNote is the only one that takes something out of the note, once a change of one kind has ended. part returns the place
// of this kind in it.
//
//   - A change that is done, or that is not possible any more, goes.
//   - One that was cut off and is to be finished stays with any other end, so that the agent tries again. Nobody has read that it has
//     failed.
//   - One that somebody waits for goes if it has failed, because he reads that. Nobody makes it again by itself.
//
// If something could not be found out before a change began, nobody calls this, and the note stays as it is. The note itself only goes if no change is in it and the kernel has what the files say.
func (a *Agent) closeFirewallNote(part func(*firewallCut) firewallPart, end firewallEnd) error {
	cut, there, err := a.readFirewallCut()
	if err != nil || !there {
		return err
	}
	if finishing := a.finishingFirewall.Load(); end == firewallDone || end == firewallUnfit || !finishing {
		part(&cut).drop()
	}
	loaded := end == firewallDone || end == firewallAsWas // both have looked at the kernel
	if loaded && cut == (firewallCut{}) {
		return a.remove(markerPath(firewallMarker))
	}
	return a.noteFirewallCut(cut)
}

// firewallPart is the place of a change of one kind in the note.
type firewallPart struct {
	set, drop func()
	there     bool
}

// onceFirewall makes a change of the firewall and notes it before. do tells how it has ended, and why it has failed.
func (a *Agent) onceFirewall(needed bool, part func(*firewallCut) firewallPart, do func(interrupted bool) (firewallEnd, error)) error {
	cut, interrupted, err := a.readFirewallCut()
	if err != nil || !interrupted && !needed {
		return err
	}
	part(&cut).set()
	if err := a.noteFirewallCut(cut); err != nil {
		return err
	}
	end, failed := do(interrupted)
	if err := a.closeFirewallNote(part, end); err != nil {
		if failed == nil {
			return err
		}
		slog.Error("the note about a change of the firewall stays", "error", err)
	}
	return failed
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

// turnOnAgain turns the firewall on if ufw has turned it off to load its rules. That loads them as well. If it is on, nobody knows
// whether the kernel has got them, and loaded is false.
func (a *Agent) turnOnAgain(ctx context.Context) (loaded bool, err error) {
	active, _, err := a.firewallMode(ctx)
	if err != nil {
		return false, err
	}
	if !active {
		if _, err := a.ufw(ctx, "--force", "enable"); err != nil {
			return false, rpc.Failed("the firewall is off, because it could not load its rules, and does not turn on again", err)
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
	loaded := true
	if text, err := a.unfinished(firewallReload); err != nil {
		return err
	} else if text != "" {
		slog.Warn("the firewall was loading its rules when the agent or the server was ended")
		if loaded, err = a.turnOnAgain(ctx); err != nil {
			return err
		}
	}
	cut, there, err := a.readFirewallCut()
	if err != nil {
		return err
	}
	if !there {
		if !loaded {
			return a.reloadFirewall(ctx)
		}
		return nil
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
	if cut, there, err = a.readFirewallCut(); err != nil || !there {
		return errors.Join(failed, err)
	}
	if cut != (firewallCut{}) {
		return cmp.Or(failed, errors.New("a change of the firewall is still in the note"))
	}
	if err := a.reloadFirewall(ctx); err != nil {
		return err
	}
	return a.remove(markerPath(firewallMarker))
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
	return a.closeFirewallNote(part, firewallUnfit)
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
