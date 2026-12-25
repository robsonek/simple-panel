package agent

import "log/slog"

// GuardPorts keeps the processes of sites from opening ports, until the system is
// restarted. A program that listens at a port of the server could pose as the one that
// belongs there while that is not running. Only port 0, for which the kernel chooses the
// number, is left to them, and they cannot tell it from which range to choose.
//
// SocketBindDeny in the units says the same, but systemd 257 forgets it for everything
// that runs whenever its units are read again, which any package can cause. It still
// counts from the start of a unit on, so that nothing is open before the agent runs, and
// it is all that is left on a server whose panel was removed, after its next start.
//
// The rule is about the numbers from minUID to maxUID, which belong to sites. Another user
// with such a number cannot open ports either.
func (a *Agent) GuardPorts() {
	err := a.guard()
	if err != nil {
		slog.Error("sites can open ports after a change of the units of systemd", "error", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unguarded = err
}

// portsProblem says that GuardPorts has failed, or returns "".
func (a *Agent) portsProblem() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unguarded == nil {
		return ""
	}
	return "sites can open ports of this server after a change of the units of systemd: " + a.unguarded.Error()
}
