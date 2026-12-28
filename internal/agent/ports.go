package agent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// peopleLock is held while the kernel is told who is a person, by the agent, the setup and guardUnit, which starts with the server
// and has ten seconds. No other lock is taken with it.
const (
	peopleLock     = "/run/simple-panel-people.lock"
	peopleLockWait = 3 * time.Second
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
// does it again when it starts, with each change of a site and every guardEvery, to know what is missing. Sockets that a site has before the guard is there stay.
//
// The rules are about the numbers from minUID to maxUID, which belong to sites, without those of people.
func (a *Agent) GuardSites() {
	// Whoever asks first who is a person must also write it first. Otherwise somebody who is gone could be written after a site
	// has got his number. The guards are more important: without the lock, the next look puts that right.
	if release, err := a.acquireWithin(context.Background(), peopleLock, peopleLockWait); err != nil {
		slog.Warn("the guards of the kernel are looked at without a lock", "error", err)
	} else {
		defer release()
	}
	spared, err := a.guard(a.peopleUIDs)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil && (a.unguarded == nil || a.unguarded.Error() != err.Error()) { // once, and not every time
		slog.Error("the kernel does not keep sites from all that it should", "error", err)
	}
	a.unguarded, a.spared = err, spared
}

// sparedPeople are the people in the map of the guards.
type sparedPeople struct {
	uids  []int
	doubt string // why they can be kept from something nevertheless, or ""
}

// peopleSpared says why it is not certain that nothing of what keeps sites from something keeps these people from it, or returns
// "" if that was seen: every guard of the kernel lets them alone, and so does every rule of the table that the kernel has.
func (a *Agent) peopleSpared(ctx context.Context, people []api.Person) (doubt string) {
	a.mu.Lock()
	spared := a.spared
	a.mu.Unlock()
	rules := a.lookAtRules(ctx)
	switch {
	case slices.ContainsFunc(people, func(p api.Person) bool { return !slices.Contains(spared.uids, p.UID) }):
		return "the kernel has not heard of all these accounts yet"
	case spared.doubt != "":
		return spared.doubt
	case !rules.known:
		return "it cannot be seen which rules for the network the kernel has"
	case rules.refuse && slices.ContainsFunc(people, func(p api.Person) bool { return !slices.Contains(rules.people, strconv.Itoa(p.UID)) }):
		return "the rules for the network do not have all these accounts yet"
	}
	return ""
}

// seenRules is what the rules for the network say about the numbers of the range.
type seenRules struct {
	known  bool
	refuse bool     // whoever is no exception
	people []string // these are
}

// lookAtRules reads it from the table that the kernel has. While somebody loads rules, which can take long, it is what was seen
// last: the page does not wait for that.
func (a *Agent) lookAtRules(ctx context.Context) (seen seenRules) {
	if !a.networkLock.TryLock() {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.seenRules
	}
	table, never := a.networkTable, a.networkGiven == "" // repairNetwork compares it with that of the kernel every networkEvery
	a.networkLock.Unlock()
	a.mu.Lock()
	trouble := a.networkProblem != "" || a.networkAway != "" || !a.networkLooked
	a.mu.Unlock()
	if table == "" || trouble {
		if there, err := a.exists(networkRules); never && err == nil && !there {
			table = "" // there have never been any, as on a kernel that takes none
		} else {
			ctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if table, err = a.listNetwork(ctx); err != nil {
				return seen
			}
		}
	}
	seen.known, seen.refuse = true, strings.Contains(table, "goto site")
	if _, elements, ok := strings.Cut(table, "\npeople: "); ok && strings.Count(table, "goto site") == strings.Count(table, "!= @people goto site") {
		elements, _, _ = strings.Cut(elements, "\n")
		seen.people = strings.Split(elements, ", ")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seenRules = seen
	return seen
}

// portsProblem says what sites can do with ports because GuardSites has failed, or returns "".
func (a *Agent) portsProblem() string {
	for _, one := range a.guardProblems() {
		if one.About == api.UnguardedPorts {
			return one.What
		}
	}
	return ""
}

// guardProblems says what GuardSites has not managed.
func (a *Agent) guardProblems() (problems []api.Unguarded) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unguarded == nil {
		return nil
	}
	all := []error{a.unguarded} // or what errors.Join has put together, which must not be joined twice
	if joined, ok := a.unguarded.(interface{ Unwrap() []error }); ok {
		all = joined.Unwrap()
	}
	// Several programs can be about the same.
	var order []string
	because := map[string][]string{}
	for _, err := range all {
		what := openPorts
		if _, ok := errors.AsType[*peopleError](err); ok {
			what = keptPeople
		} else if socket, ok := errors.AsType[*socketError](err); ok {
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
		} else if what == keptPeople {
			problems = append(problems, api.Unguarded{About: api.UnguardedPeople, What: problem})
		} else {
			problems = append(problems, api.Unguarded{About: api.UnguardedKernel, What: problem})
		}
	}
	if len(ofPorts) > 0 {
		problems = append([]api.Unguarded{{About: api.UnguardedPorts, What: strings.Join(ofPorts, "; ")}}, problems...)
	}
	return problems
}

// rangeError is an error about IP_LOCAL_PORT_RANGE only.
type rangeError struct{ error }

func (e *rangeError) Unwrap() error { return e.error }

// socketError is an error about sockets and not about ports. what says what sites can do because of it.
type socketError struct {
	what string
	error
}

// peopleError is an error about people and not about sites, who are kept from all that they should be.
type peopleError struct{ error }

func (e *peopleError) Unwrap() error { return e.error }

const (
	keptPeople     = "accounts of people with a number from 20000 to 29999 can be kept from ports, unusual sockets and abstract names, as sites are"
	openPorts      = "sites can open ports of this server after a change of the units of systemd"
	chosenPorts    = "sites can choose which of the ports that the system gives to anybody they get, usually from 32768 on"
	unusualSockets = "sites can open sockets of unusual kinds, such as SCTP, which none of them needs"
	abstractNames  = "sites can reach programs of each other that listen at an abstract name"
)

// nothingGuarded has the errors if it has failed before the first program: then all of it is open.
func nothingGuarded(err error) []error {
	return []error{err, &socketError{unusualSockets, err}, &socketError{abstractNames, err}}
}

func (e *socketError) Unwrap() error { return e.error }
