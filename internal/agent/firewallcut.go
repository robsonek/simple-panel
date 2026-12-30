package agent

import (
	"context"
	"encoding/json"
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

// onceFirewall is once for a change of the firewall: set puts it into the note, or takes it out once it has ended. The note keeps
// a change of the other kind that was cut off before.
func (a *Agent) onceFirewall(needed bool, set func(cut *firewallCut, ends bool), do func(interrupted bool) error) error {
	cut, interrupted, err := a.readFirewallCut()
	if err != nil || !interrupted && !needed {
		return err
	}
	set(&cut, false)
	if err := a.noteFirewallCut(cut); err != nil {
		return err
	}
	failed := do(interrupted)
	set(&cut, true)
	if failed != nil || cut != (firewallCut{}) {
		if err := a.noteFirewallCut(cut); err != nil {
			slog.Error("the note about a change of the firewall stays", "error", err)
		}
		return failed
	}
	return a.remove(markerPath(firewallMarker))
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
	if text, err := a.unfinished(firewallReload); err != nil {
		return err
	} else if text != "" {
		slog.Warn("the firewall was loading its rules when the agent or the server was ended")
		if _, err := a.turnOnAgain(ctx); err != nil {
			return err
		}
	}
	cut, there, err := a.readFirewallCut()
	if err != nil || !there {
		return err
	}
	p := func(text string) { slog.Info("finishing a change of the firewall", "progress", text) }
	if cut.Apply != nil {
		if _, err := a.applyFirewall(ctx, *cut.Apply, p); err != nil {
			slog.Warn("a change of the firewall that was cut off could not be finished", "error", err)
		}
	}
	if cut.SSH != nil {
		if _, err := a.firewallSSH(ctx, *cut.SSH, p); err != nil {
			slog.Warn("a change of who reaches SSH that was cut off could not be finished", "error", err)
		}
	}
	if _, there, err = a.readFirewallCut(); err != nil || !there {
		return err
	}
	if err := a.reloadFirewall(ctx); err != nil {
		return err
	}
	return a.remove(markerPath(firewallMarker))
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
