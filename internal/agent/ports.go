package agent

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// GuardSites keeps the processes of sites from opening ports and unusual kinds of sockets, until the
// system is restarted. This is for what no unit can say, or not for good. It also holds for what the
// agent runs as the user of a site, outside of every sandbox.
//
// A program that listens at a port of the server could pose as the one that
// belongs there while that is not running. Only port 0, for which the kernel chooses the
// number, is left to them, and they cannot tell it from which range to choose.
//
// SocketBindDeny in the units says the same, but systemd 257 forgets it for everything
// that runs whenever its units are read again, which any package can cause. It still
// counts from the start of a unit on, so that nothing is open before the agent runs, and
// it is all that is left on a server whose panel was removed, after its next start.
//
// RestrictAddressFamilies in the units, and filter.go for SSH sessions, let IPv4 and IPv6 through as a
// whole. But within these, a program can ask for other protocols than TCP, UDP and ping. No site needs
// them, much of the kernel behind them is hardly ever used, and some open connections in the name of the
// kernel, which a rule of the firewall about the user does not see. SMC does that, and modulesFile keeps
// it away without this guard as well. Other families, such as AF_SMC, AF_RDS and AF_VSOCK, do not get
// here: only those two lists keep them from a site, and nothing does for what the agent runs itself.
//
// A unix socket can have an abstract name, which is in no directory, belongs to nobody and has no mode. All
// sites are in the network of the server, so each could connect to that of another one, past nginx. The
// kernel does not say whose a name is, so a site cannot connect to its own either. What it wants to share
// between its programs has a path. A site can still listen at such a name, for which there is no hook, and
// other users of the server can connect there. The names to which root itself connects are taken, see spokenNames.
//
// After a start of the server, simple-panel-guard.service does all this before anything of a site runs. The agent
// does it again when it starts, with each change of a site and every guardEvery, for a server without that unit and to
// know what is missing. Sockets that a site has before the guard is there stay.
//
// The rules are about the numbers from minUID to maxUID, which belong to sites. They hold for another
// user with such a number as well.
func (a *Agent) GuardSites() {
	err := a.guard()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil && (a.unguarded == nil || a.unguarded.Error() != err.Error()) { // once, and not every time
		slog.Error("the kernel does not keep sites from all that it should", "error", err)
	}
	a.unguarded = err
}

// guardEvery is how often KeepGuards looks.
const guardEvery = 5 * time.Minute

// guardUnit does at the start of the server what GuardSites does, see packaging.
const guardUnit = "simple-panel-guard.service"

// KeepGuards repeats GuardSites until ctx ends: a name that somebody had is free once his program has ended.
func (a *Agent) KeepGuards(ctx context.Context) {
	for {
		late, err := a.guardedLate(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("cannot tell whether sites were kept from everything since the start of the server", "error", err)
			late = "it is not known whether " + guardUnit + " has run at the start of the server"
		}
		a.mu.Lock()
		a.late = late
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(guardEvery):
			a.GuardSites()
		}
	}
}

// guardedLate says that nothing kept sites from all this before the agent did, or returns "".
func (a *Agent) guardedLate(ctx context.Context) (string, error) {
	shown, err := a.showUnits(ctx, "Id,LoadState,ActiveState", []string{guardUnit})
	if err != nil {
		return "", err
	}
	// Without the package there is no such unit. "activating" is the update that starts it.
	switch unit := shown[guardUnit]; {
	case unit["LoadState"] == "not-found", unit["ActiveState"] == "active", unit["ActiveState"] == "activating":
		return "", nil
	}
	return guardUnit + " did not do its work when the server started. So sites were not kept from any of this until the agent ran, and what they opened before that stays. To see why, run on the server: systemctl status " + guardUnit, nil
}

// AtBoot is what simple-panel-guard.service does. It returns what is missing, in words.
func AtBoot() (missing []string, err error) {
	a := &Agent{guard: guardSites}
	a.GuardSites()
	ports, sockets := a.guardProblems()
	if ports != "" {
		missing = append(missing, ports)
	}
	return append(missing, sockets...), HandOver()
}

// portsProblem says what sites can do with ports because GuardSites has failed, or returns "".
func (a *Agent) portsProblem() string {
	ports, _ := a.guardProblems()
	return ports
}

// guardProblems says what GuardSites has not managed, or returns "".
func (a *Agent) guardProblems() (ports string, sockets []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unguarded == nil {
		return "", nil
	}
	all := []error{a.unguarded}
	if joined, ok := a.unguarded.(interface{ Unwrap() []error }); ok {
		all = joined.Unwrap()
	}
	// Several programs can be about the same.
	var order []string
	because := map[string][]string{}
	for _, err := range all {
		what := openPorts
		if socket, ok := errors.AsType[*socketError](err); ok {
			what = socket.what
		} else if _, ok := errors.AsType[*rangeError](err); ok {
			what = chosenPorts
		}
		if because[what] == nil {
			order = append(order, what)
		}
		because[what] = append(because[what], err.Error())
	}
	var ofPorts []string
	for _, what := range order {
		problem := what + ": " + strings.Join(because[what], ", ")
		if what == openPorts || what == chosenPorts {
			ofPorts = append(ofPorts, problem)
		} else {
			sockets = append(sockets, problem)
		}
	}
	return strings.Join(ofPorts, "; "), sockets
}

// rangeError is an error about IP_LOCAL_PORT_RANGE only.
type rangeError struct{ error }

func (e *rangeError) Unwrap() error { return e.error }

// socketError is an error about sockets and not about ports. what says what sites can do because of it.
type socketError struct {
	what string
	error
}

const (
	openPorts      = "sites can open ports of this server after a change of the units of systemd"
	chosenPorts    = "sites can choose which of the ports that the system gives to anybody they get, usually from 32768 on"
	unusualSockets = "sites can open sockets of unusual kinds, such as SCTP, which none of them needs"
	abstractNames  = "sites can reach programs of each other that listen at an abstract name"

	listensToSystemd = "systemd tells somebody the name of each unit that it starts, and so which sites there are and what they run"
)

// nothingGuarded is the error if it has failed before the first program: then all of it is open.
func nothingGuarded(err error) error {
	return errors.Join(err, &socketError{unusualSockets, err}, &socketError{abstractNames, err})
}

func (e *socketError) Unwrap() error { return e.error }
