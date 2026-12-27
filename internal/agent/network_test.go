package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// netKernel is nft and what the kernel has.
type netKernel struct {
	*server
	mu       sync.Mutex
	table    string // the content of the last file that was loaded, or ""
	loads    int
	refuse   string // what "nft -c" says about any file
	broken   string // what "nft -f" says, although -c was fine
	silent   string // what "nft list" says
	losing   int    // how many loads somebody undoes at once
	meddling int    // how often somebody takes the open sites out right after a load

	changed  func()              // what hearNetwork calls
	elements map[string][]string // of the sets that a load has filled
}

var addedElement = regexp.MustCompile(`(?m)^add element inet simple_panel (\w+) \{ (.*) \}.*\n`)

func (n *netKernel) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if c.Path != nftProgram {
		return n.server.Run(ctx, c)
	}
	n.mu.Lock()
	fail := func(what string) (sysrun.Result, error) {
		n.mu.Unlock()
		return sysrun.Result{Stderr: what}, &sysrun.ExitError{Cmd: nftProgram, Code: 1, Stderr: what}
	}
	switch args := strings.Join(c.Args, " "); {
	case strings.HasPrefix(args, "-c -f"):
		if n.refuse != "" {
			return fail(n.refuse)
		}
	case strings.HasPrefix(args, "-f"):
		data, err := os.ReadFile(c.Args[1])
		if err != nil || n.broken != "" {
			return fail(n.broken + "?")
		}
		n.elements = map[string][]string{}
		for _, line := range addedElement.FindAllStringSubmatch(string(data), -1) {
			n.elements[line[1]] = append(n.elements[line[1]], line[2])
		}
		n.table, n.loads = string(data), n.loads+1
		if n.meddling > 0 {
			n.meddling--
			delete(n.elements, "open")
		}
		if n.losing > 0 {
			n.losing--
			n.table = ""
		}
	case n.silent != "" && strings.Contains(args, "list "):
		return fail(n.silent)
	case strings.HasPrefix(args, "list set inet "):
		set := strings.TrimPrefix(args, "list set inet "+networkTable+" ")
		if strings.Contains(args, ";") || !strings.Contains(n.table, "\tset "+set+" {") {
			return fail("Error: No such file or directory; did you mean") // also for several sets that are all there
		}
		var said strings.Builder
		fmt.Fprintf(&said, "table inet simple_panel {\n\tset %s {\n\t\ttype uid # count 7\n", set)
		if len(n.elements[set]) > 0 {
			n.elements[set] = append(n.elements[set][1:], n.elements[set][0]) // never in the same order
			fmt.Fprintf(&said, "\t\telements = { %s }\n", strings.Join(n.elements[set], ",\n\t\t\t     "))
		}
		said.WriteString("\t}\n}\n")
		defer n.mu.Unlock()
		return sysrun.Result{Stdout: said.String()}, nil
	case args == "--terse list table inet "+networkTable:
		if n.table == "" {
			return fail("Error: No such file or directory\nlist table inet simple_panel")
		}
		defer n.mu.Unlock()
		return sysrun.Result{Stdout: addedElement.ReplaceAllString(n.table, "")}, nil
	case args == "delete table inet "+networkTable:
		n.table = ""
	default:
		n.t.Errorf("nft %s", args)
	}
	n.mu.Unlock()
	return sysrun.Result{}, nil
}

// flush is "nft flush ruleset" by somebody.
func (n *netKernel) flush() {
	n.mu.Lock()
	changed := n.changed
	n.table = ""
	n.mu.Unlock()
	if changed != nil {
		changed()
	}
}

func (n *netKernel) loaded() (table string, loads int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.table, n.loads
}

func newNetKernel(t *testing.T) *netKernel {
	t.Helper()
	n := &netKernel{server: newServer(t)}
	n.write(nftProgram, "")
	n.write(portRange, "32768\t60999\n")
	n.write(SetupPath, `{"Finished": true}`)
	n.run = n
	n.hearNetwork = func(ctx context.Context, changed func()) error {
		n.mu.Lock()
		n.changed = changed
		n.mu.Unlock()
		changed() // as the real one: something may have happened before
		<-ctx.Done()
		return ctx.Err()
	}
	return n
}

// close makes the network of a site closed, by hand: no operation does that yet.
func (n *netKernel) close(spec api.SiteSpec, closed bool) {
	n.t.Helper()
	spec.Network.Closed = closed
	f, err := specFile(spec)
	if err != nil {
		n.t.Fatal(err)
	}
	n.write(f.path, string(f.data))
}

func (n *netKernel) mustEnsure() {
	n.t.Helper()
	if err := n.ensureNetwork(gently(n.t.Context())); err != nil {
		n.t.Fatal(err)
	}
}

func TestTheRulesOfTheNetwork(t *testing.T) {
	n := newNetKernel(t)
	a, b := phpSite(t, "a.test"), staticSite(t, "b.test")
	n.apply(a)
	n.apply(b)
	n.mustEnsure()
	open := n.read(networkRules)
	golden(t, "network-open.nft", []byte(open))
	golden(t, "network.service", []byte(n.read(networkPath)))
	golden(t, "nftables.service.conf", []byte(n.read(nftablesDropIn)))
	n.close(a, true)
	n.mustEnsure()
	closed := n.read(networkRules)
	golden(t, "network-closed.nft", []byte(closed))
	for _, f := range networkDropIns(a.User.String(), 20001) {
		name := "network-site.conf"
		if strings.Contains(f.path, ".socket.d/") {
			name = "network-site-socket.conf"
		}
		golden(t, name, f.data)
	}

	// While all are open, nothing is refused, and the kernel follows no connections for it.
	withoutComments := regexp.MustCompile(`#.*`).ReplaceAllString(open, "")
	for _, word := range []string{"reject", "drop", "ct ", "mark", "20000-29999"} {
		if strings.Contains(withoutComments, word) {
			t.Errorf("the rules for open sites have %q", word)
		}
	}
	// No line is about anything but our table, whatever somebody else has.
	depth := 0
	for _, rules := range []string{open, closed} {
		for line := range strings.Lines(rules) {
			line, _, _ = strings.Cut(line, "#")
			line = strings.TrimSpace(line)
			if depth == 0 && line != "" && !strings.Contains(line, "inet simple_panel") {
				t.Errorf("a command about something else: %s", line)
			}
			if depth == 0 && (strings.HasPrefix(line, "delete") || strings.HasPrefix(line, "destroy")) {
				t.Errorf("what was noted would be gone: %s", line)
			}
			depth += strings.Count(line, "{") - strings.Count(line, "}")
		}
	}
	if info, err := os.Stat(n.at(networkRules)); err != nil || info.Mode() != 0o600 {
		t.Errorf("%v, %v: a site could read which others there are and what they may do", info.Mode(), err)
	}
}

// dropIns are those of a site that are there.
func (n *netKernel) dropIns(spec api.SiteSpec) (count int) {
	n.t.Helper()
	accts, err := n.loadAccounts()
	if err != nil {
		n.t.Fatal(err)
	}
	for _, f := range networkDropIns(spec.User.String(), accts.Users[spec.User.String()].UID) {
		if ok, _ := n.exists(f.path); ok {
			count++
		}
	}
	return count
}

// Only a closed site depends on the rules, and only once they were seen to work.
func TestOnlyClosedSitesWaitForTheRules(t *testing.T) {
	n := newNetKernel(t)
	a, b := phpSite(t, "a.test"), phpSite(t, "b.test")
	n.apply(a)
	n.apply(b)
	n.close(a, true)
	n.broken = "netlink: no"
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.dropIns(a) != 0 {
		t.Errorf("%v, %d drop-ins", err, n.dropIns(a))
	}
	for _, path := range []string{networkPath, nftablesDropIn, networkRules} {
		if ok, _ := n.exists(path); ok {
			t.Errorf("%s is there although the kernel does not take the rules", path)
		}
	}
	n.broken = ""
	n.reset()
	n.run = n
	n.mustEnsure()
	if n.dropIns(a) != 3 || n.dropIns(b) != 0 {
		t.Errorf("%d and %d drop-ins", n.dropIns(a), n.dropIns(b))
	}
	all := strings.Join(n.lines(), "\n")
	// The unit had not been there, so what needs it may be down.
	want := "systemctl --no-block start " + fpmUnit(a.User.String()) + ".socket " + fpmUnit(a.User.String()) + ".service"
	if !strings.Contains(all, "start "+networkUnit) || !strings.Contains(all, "enable "+networkUnit) || !strings.Contains(all, want) || strings.Contains(all, b.User.String()) || strings.Contains(all, "restart") {
		t.Errorf("%s", all)
	}
	if waited := n.machine().NetworkWaited; waited != "" {
		t.Errorf("the unit is new, and %s has waited", waited)
	}
	// Again, nothing is left to do but to load.
	n.running[networkUnit], n.enabled[networkUnit] = true, true
	n.reset()
	n.run = n
	if n.mustEnsure(); len(n.lines()) > 0 {
		t.Errorf("%q", n.lines())
	}
	// The unit has failed when the server started. That is repaired, and not forgotten.
	n.states[networkUnit] = "failed failed"
	delete(n.running, fpmUnit(a.User.String())+".socket")
	n.mustEnsure()
	n.states[networkUnit] = "active exited"
	n.mustEnsure()
	if waited := n.machine().NetworkWaited; waited != "a.test" {
		t.Errorf("%q has waited", waited)
	}
	// It is freed before the rules change.
	n.close(a, false)
	n.refuse = "syntax error"
	before := n.read(networkRules)
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.dropIns(a) != 0 || n.read(networkRules) != before {
		t.Errorf("%v: an open site must never wait for rules that are wrong, and the others stay: %d drop-ins", err, n.dropIns(a))
	}
	n.refuse, n.broken = "", "netlink: no"
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.dropIns(a) != 0 || !strings.Contains(n.read(networkRules), "20000 . 20000") {
		t.Errorf("%v: it is open, but its rules are those from before: %d drop-ins", err, n.dropIns(a))
	}
	n.broken = ""
	if n.mustEnsure(); strings.Contains(n.read(networkRules), "chain refuse") {
		t.Error("the last closed site has left its rules")
	}
	// A deletion takes everything of a closed site away.
	n.close(b, true)
	n.mustEnsure()
	if err := n.removeSite(t.Context(), b.Domain, quiet); err != nil {
		t.Fatal(err)
	}
	if left, err := filepath.Glob(n.at(unitDir) + "/*" + b.User.String() + "*.d"); err != nil || len(left) > 0 {
		t.Errorf("%v, %v", left, err)
	}
}

// Whatever systemd refuses is done with the next attempt, and a closed site depends on the rules although their unit does not
// start.
func TestSystemdRefusesTheRulesOfTheNetwork(t *testing.T) {
	n := newNetKernel(t)
	a := phpSite(t, "a.test")
	n.apply(a)
	n.close(a, true)
	for _, what := range []string{"daemon-reload", "enable " + networkUnit, "daemon-reload", "start " + networkUnit} {
		n.fail = map[string]string{what: "Transport endpoint is not connected"}
		if err := n.ensureNetwork(gently(t.Context())); err == nil {
			t.Fatalf("%s has failed, and nobody says so", what)
		}
	}
	if n.dropIns(a) != 3 {
		t.Errorf("%d drop-ins", n.dropIns(a))
	}
	n.fail = map[string]string{"daemon-reload": "Transport endpoint is not connected"}
	n.close(a, false)
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.dropIns(a) != 0 {
		t.Errorf("%v, %d drop-ins", err, n.dropIns(a))
	}
	n.fail = map[string]string{}
	n.reset()
	n.run = n
	n.mustEnsure()
	if all := strings.Join(n.lines(), "\n"); !strings.Contains(all, "daemon-reload") {
		t.Errorf("systemd still has the files of the closed site: %s", all)
	}
}

// Without an answer about each site there are no new rules: one would be cut off, or open.
func TestARecordThatCannotBeReadKeepsTheRules(t *testing.T) {
	n := newNetKernel(t)
	a := phpSite(t, "a.test")
	n.apply(a)
	n.close(a, true)
	n.mustEnsure()
	before := n.read(networkRules)
	n.write(specPath(domain(t, "b.test")), "{")
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.read(networkRules) != before || n.dropIns(a) != 3 {
		t.Errorf("%v", err)
	}
	if said, err := n.forgetNetwork(t.Context()); err == nil {
		t.Errorf("all of it was taken away: %s", said)
	}
	if table, _ := n.loaded(); table != before {
		t.Error("the kernel has other rules")
	}
}

func TestTheRulesComeBack(t *testing.T) {
	every, again := networkEvery, networkAgain
	networkEvery, networkAgain = 5*time.Millisecond, 20*time.Millisecond
	defer func() { networkEvery, networkAgain = every, again }()
	n := newNetKernel(t)
	n.now = time.Now
	n.apply(phpSite(t, "a.test"))
	n.refuse = "Could not process rule: Operation not supported"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { n.KeepNetwork(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("not within 10 s: %s", what)
			}
		}
	}
	problem := func() string { return n.machine().NetworkProblem }
	if status := n.machine(); !status.NetworkUnknown && status.NetworkProblem == "" {
		t.Error("all is said to be well before anybody has looked")
	}
	wait("it is said", func() bool { return strings.Contains(problem(), "Operation not supported") })
	n.mu.Lock()
	n.refuse = ""
	n.mu.Unlock()
	wait("it works later", func() bool { _, loads := n.loaded(); return problem() == "" && loads > 0 })

	// Whoever listens hears it at once, and the look finds what nobody has said.
	table, _ := n.loaded()
	n.flush()
	wait("the table is back", func() bool { now, _ := n.loaded(); return now == table })
	n.mu.Lock()
	n.table += "\tand something else\n"
	n.mu.Unlock()
	wait("a changed one as well", func() bool { now, _ := n.loaded(); return now == table })
	// Who is open is in a set, and what somebody takes out of it counts as closed.
	n.mu.Lock()
	n.elements["open"] = nil
	n.mu.Unlock()
	wait("the site is open again", func() bool { n.mu.Lock(); defer n.mu.Unlock(); return len(n.elements["open"]) == 1 })
	time.Sleep(50 * time.Millisecond)
	_, before := n.loaded()
	time.Sleep(50 * time.Millisecond)
	if _, now := n.loaded(); now != before {
		t.Errorf("%d loads although nothing has changed", now-before)
	}

	// Something else fails, for example systemd. A table that is removed comes back nevertheless.
	n.failing.Lock()
	n.fail["show --property=ActiveState"] = "Transport endpoint is not connected"
	n.failing.Unlock()
	n.networkChanged()
	wait("systemd does not answer", func() bool { return strings.Contains(problem(), "Transport endpoint") })
	n.flush()
	wait("the table is back without systemd", func() bool { now, _ := n.loaded(); return now == table })
	n.failing.Lock()
	delete(n.fail, "show --property=ActiveState")
	n.failing.Unlock()
	wait("all is well again", func() bool { return problem() == "" })

	// Another range of ports, and another site.
	n.write(portRange, "1024 65535\n")
	n.close(phpSite(t, "a.test"), true)
	wait("the rules have the new range", func() bool { now, _ := n.loaded(); return strings.Contains(now, "tcp dport 1024-65535") })
	n.close(phpSite(t, "a.test"), false)
	n.networkChanged()
	wait("a change of a site is followed", func() bool {
		now, _ := n.loaded()
		return !strings.Contains(now, "goto ask") && strings.Contains(now, "1024-65535")
	})
}

// What the kernel says is enough: nobody waits for the next look.
func TestARemovalIsHeard(t *testing.T) {
	every := networkEvery
	networkEvery = time.Hour
	defer func() { networkEvery = every }()
	n := newNetKernel(t)
	n.now = time.Now
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { n.KeepNetwork(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for i := range networkRepairs - 1 { // besides the one with which it begins
		deadline := time.Now().Add(10 * time.Second)
		for table := ""; table == ""; table, _ = n.loaded() {
			if time.Now().After(deadline) {
				t.Fatalf("the table is not there, after %d removals", i)
			}
			time.Sleep(time.Millisecond)
		}
		n.flush()
	}
}

// After a removal nothing is left, unless a site is closed.
func TestTheNetworkIsForgotten(t *testing.T) {
	n := newNetKernel(t)
	a := phpSite(t, "a.test")
	n.apply(a)
	n.write(unitDir+"/nftables.service.d/mine.conf", "")
	n.close(a, true)
	n.mustEnsure()
	n.running[networkUnit] = true
	said, err := n.forgetNetwork(t.Context())
	if err != nil || !strings.Contains(said, "a.test") || !strings.Contains(said, "nft delete table inet simple_panel") {
		t.Errorf("%q, %v", said, err)
	}
	if table, _ := n.loaded(); table == "" || n.dropIns(a) != 3 {
		t.Error("a closed site was opened")
	}
	n.close(a, false)
	n.mustEnsure()
	if said, err := n.forgetNetwork(t.Context()); err != nil || said != "" {
		t.Errorf("%q, %v", said, err)
	}
	if table, _ := n.loaded(); table != "" {
		t.Error("the table is still there")
	}
	for _, path := range []string{networkPath, nftablesDropIn, networkRules} {
		if ok, _ := n.exists(path); ok {
			t.Errorf("%s is still there", path)
		}
		if known, err := n.hashesOf(path); err != nil || len(known) > 0 {
			t.Errorf("a new installation would take %s for deleted by somebody", path)
		}
	}
	if !slices.ContainsFunc(n.lines(), func(line string) bool { return strings.HasSuffix(line, " stop "+networkUnit) }) {
		t.Errorf("%q", n.lines())
	}
	if ok, _ := n.exists(unitDir + "/nftables.service.d/mine.conf"); !ok {
		t.Error("a file of the owner is gone")
	}
	// A server that never had it.
	n = newNetKernel(t)
	os.Remove(n.at(nftProgram))
	if said, err := n.forgetNetwork(t.Context()); err != nil || said != "" {
		t.Errorf("%q, %v", said, err)
	}
}

// Somebody removes the table right after a load, and the attempt fails. The next look loads it nevertheless, and does not
// wait for the next attempt.
func TestATableThatGoesDuringALoadComesBack(t *testing.T) {
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.mustEnsure()
	n.losing = 1
	if err := n.ensureNetwork(gently(t.Context())); err == nil || !strings.Contains(err.Error(), "does not have them") {
		t.Errorf("nobody has looked whether the table is there: %v", err)
	}
	// The file is the new one nevertheless: one that was closed since would be open with that from before.
	n.networkStays(t.Context())
	if table, _ := n.loaded(); table == "" {
		t.Error("the table is still away")
	}
	n.close(phpSite(t, "a.test"), true)
	n.losing = 1
	if err := n.ensureNetwork(gently(t.Context())); err == nil || !strings.Contains(n.read(networkRules), "20000 . 20000") {
		t.Errorf("%v: the closed site is open", err)
	}
	n.networkStays(t.Context())
	// The kernel does not answer. That is no table that is missing.
	_, loads := n.loaded()
	n.silent = "netlink: Error: cache initialization failed: Resource temporarily unavailable"
	if n.networkStays(t.Context()) {
		t.Error("it is not known whether the table is there")
	}
	if _, now := n.loaded(); now != loads {
		t.Error("the rules were loaded because of a question without an answer")
	}
	n.silent = ""
	// Somebody changes the rules between the load and the first look. That must not count as right from then on.
	n.apply(phpSite(t, "c.test"))
	n.meddling = 1
	if err := n.ensureNetwork(gently(t.Context())); err != nil || len(n.elements["open"]) == 0 {
		t.Errorf("%v, %q", err, n.elements["open"])
	}
	// Without a file there is nothing to load.
	n = newNetKernel(t)
	if n.networkStays(t.Context()) {
		t.Error("there was never a table")
	}
	if _, loads := n.loaded(); loads != 0 {
		t.Error("something was loaded")
	}
}

// The pages say that somebody has changed what keeps a closed site from starting without the rules, and that stays until he
// asks for it.
func TestAClosedSiteThatNeedsNoRules(t *testing.T) {
	n := newNetKernel(t)
	a := phpSite(t, "a.test")
	n.apply(a)
	n.close(a, true)
	if err := n.renewNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status := n.machine(); status.NetworkProblem != "" || status.NetworkUnknown || !status.NetworkClosed {
		t.Errorf("%+v", status)
	}
	path := networkDropIns(a.User.String(), 20000)[0].path
	n.write(path, "")
	if err := n.renewNetwork(t.Context()); err != nil || n.read(path) != "" {
		t.Errorf("%v, %q", err, n.read(path))
	}
	if status := n.machine(); !strings.Contains(status.NetworkProblem, "could start without the rules") || !strings.Contains(status.NetworkProblem, "a.test") {
		t.Errorf("%q", status.NetworkProblem)
	}
	a.Network.Closed = true
	if state := n.status(a); !slices.Contains(state.ByHand, path) || len(state.Drift) != 1 {
		t.Errorf("by hand %q, drift %q", state.ByHand, state.Drift)
	}
	// One of an earlier version is that of this one again.
	if err := os.Remove(n.at(writtenPath(path))); err != nil {
		t.Fatal(err)
	}
	n.write(path, "[Unit]\n# of an earlier version\n")
	if err := n.recordWritten(path, []byte("[Unit]\n# of an earlier version\n")); err != nil {
		t.Fatal(err)
	}
	if due, err := n.staleSite(gently(t.Context()), a.Domain); err != nil || !due {
		t.Errorf("%t, %v", due, err)
	}
}

// Who has waited is only said if it is so, and only until the server starts again.
func TestWhoHasWaitedForTheRules(t *testing.T) {
	n := newNetKernel(t)
	runs, waits, off, static := phpSite(t, "runs.test"), phpSite(t, "waits.test"), phpSite(t, "off.test"), staticSite(t, "static.test")
	off.Enabled = false
	for _, spec := range []api.SiteSpec{runs, waits, off, static} {
		n.apply(spec)
		n.close(spec, true)
	}
	n.mustEnsure()
	down := func(state string) string {
		t.Helper()
		if err := n.remove(networkRecord); err != nil {
			t.Fatal(err)
		}
		n.states[networkUnit] = state
		n.running[fpmUnit(runs.User.String())+".socket"] = true
		delete(n.running, fpmUnit(waits.User.String())+".socket")
		n.reset()
		n.run = n
		n.mustEnsure()
		return n.machine().NetworkWaited
	}
	if waited := down("failed failed"); waited != "waits.test, static.test" && waited != "static.test, waits.test" {
		t.Errorf("%q have waited", waited)
	}
	all := strings.Join(n.lines(), "\n")
	if strings.Contains(all, off.User.String()) || !strings.Contains(all, waits.User.String()+".socket") {
		t.Errorf("not the sites that are on were started: %s", all)
	}
	// Somebody has turned the unit off, and nothing has asked for it.
	if waited := down("inactive dead"); waited != "waits.test" {
		t.Errorf("%q have waited", waited)
	}
	// What was so at the start stays, whatever comes later.
	n.running[fpmUnit(runs.User.String())+".socket"] = false
	n.mustEnsure()
	if waited := n.machine().NetworkWaited; waited != "waits.test" {
		t.Errorf("%q have waited", waited)
	}
	// It is only loading them.
	n.before = func(line string) {
		if strings.HasSuffix(line, " start "+networkUnit) {
			n.states[networkUnit] = "active exited"
		}
	}
	if waited := down("activating start"); waited != "" {
		t.Errorf("%q have waited", waited)
	}
	n.before = nil
	// /run is the same after "systemctl soft-reboot", and so is the kernel.
	down("failed failed")
	other := New(n)
	other.root, other.owner = n.root, n.owner
	if waited, err := other.networkWaited(t.Context()); err != nil || waited == "" {
		t.Errorf("a restart of the agent has forgotten it: %q, %v", waited, err)
	}
	other.networkStart = "another start"
	if waited, err := other.networkWaited(t.Context()); err != nil || waited != "" {
		t.Errorf("%q, %v", waited, err)
	}
}

// Nothing is made before the setup has come to its end, for a user that is no site, or again and again while it fails.
func TestWhenTheRulesAreMade(t *testing.T) {
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.write(SetupPath, `{}`)
	if err := n.renewNetwork(t.Context()); !errors.Is(err, errNotSetUp) || n.machine().NetworkProblem != "" {
		t.Errorf("%v, %q", err, n.machine().NetworkProblem)
	}
	if ok, _ := n.exists(networkRules); ok {
		t.Error("there are rules")
	}
	n.write(SetupPath, `{"Finished": true}`)
	accts, err := n.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	clear(accts.Users)
	if err := n.saveAccounts(accts); err != nil {
		t.Fatal(err)
	}
	n.mustEnsure()
	if rules := n.read(networkRules); strings.Contains(rules, "add element") {
		t.Errorf("a site without a user is among them: %s", rules)
	}

	every := networkEvery
	networkEvery = time.Millisecond
	defer func() { networkEvery = every }()
	n = newNetKernel(t)
	n.now = time.Now
	n.refuse = "no"
	tests := 0
	n.before = nil
	run := n.run
	n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		if len(c.Args) > 0 && c.Args[0] == "-c" {
			tests++
		}
		return run.Run(ctx, c)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	n.KeepNetwork(ctx)
	if tests == 0 || tests > 12 { // 1 ms, 2 ms, 4 ms and so on
		t.Errorf("tried %d times", tests)
	}
}

type sysrunFunc func(context.Context, sysrun.Cmd) (sysrun.Result, error)

func (f sysrunFunc) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) { return f(ctx, c) }

// Each change of a site has the rules made again, and the page Server knows their unit and writes it again after a code.
func TestWhoHasTheRulesMadeAgain(t *testing.T) {
	n := newNetKernel(t)
	poked := func() bool {
		select {
		case <-n.networkPoke:
			return true
		default:
			return false
		}
	}
	spec := phpSite(t, "a.test")
	if n.apply(spec); !poked() {
		t.Error("not after a new site")
	}
	n.mustEnsure()
	if err := n.delete(spec); err != nil || !poked() {
		t.Errorf("not after a deletion: %v", err)
	}
	files, err := n.serverFiles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{networkPath, nftablesDropIn} {
		if !slices.ContainsFunc(files, func(f file) bool { return f.path == path }) {
			t.Errorf("%s is not among the files of the server", path)
		}
	}
	want := n.read(networkPath)
	n.write(networkPath, "[Unit]\n")
	seen := []api.ChangedFile{{Path: networkPath, Hash: hashOf([]byte("[Unit]\n"))}}
	r := &renewal{}
	n.renewServer(gently(t.Context(), seen...), r, seen)
	if len(r.Problems) > 0 || n.read(networkPath) != want {
		t.Errorf("%v, %s", r.Problems, n.read(networkPath))
	}
}

// Whoever keeps changing the rules does not keep the server busy: after some loads, only the look counts.
func TestTheRulesAreNotLoadedWithoutEnd(t *testing.T) {
	every := networkEvery
	networkEvery = time.Hour
	defer func() { networkEvery = every }()
	n := newNetKernel(t)
	n.now = time.Now
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { n.KeepNetwork(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	back := func(limit time.Duration) bool {
		for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if table, _ := n.loaded(); table != "" {
				return true
			}
		}
		return false
	}
	if !back(10 * time.Second) {
		t.Fatal("there are no rules")
	}
	_, before := n.loaded()
	flushed := 0
	for ; flushed < 3*networkRepairs; flushed++ {
		if n.flush(); flushed < networkRepairs-1 && !back(10*time.Second) || flushed >= networkRepairs-1 && !back(200*time.Millisecond) {
			break
		}
	}
	// The one load that may belong to the beginning is one more.
	if _, now := n.loaded(); flushed < networkRepairs-1 || flushed > networkRepairs+1 || now-before > networkRepairs+1 {
		t.Errorf("%d loads after %d removals", now-before, flushed)
	}
}

// Before there is a unit, a closed site has no files that name it: it could not start at all. After all of it was taken away
// by hand and the panel was installed again, they come back.
func TestTheFilesOfAClosedSiteComeWithTheUnit(t *testing.T) {
	n := newNetKernel(t)
	a := phpSite(t, "a.test")
	n.apply(a)
	n.close(a, true)
	a.Network.Closed = true
	if files, err := n.networkFilesOf(a, 20000); err != nil || len(files) > 0 {
		t.Errorf("%v, %v", files, err)
	}
	if state := n.status(a); len(state.Drift) > 0 {
		t.Errorf("%q", state.Drift)
	}
	n.mustEnsure()
	if files, err := n.networkFilesOf(a, 20000); err != nil || len(files) != 3 || n.dropIns(a) != 3 {
		t.Errorf("%v, %v", files, err)
	}
	paths := []string{networkPath, nftablesDropIn}
	for _, f := range networkDropIns(a.User.String(), 20000) {
		paths = append(paths, f.path)
	}
	for _, path := range paths {
		if err := os.Remove(n.at(path)); err != nil {
			t.Fatal(err)
		}
	}
	n.mustEnsure() // the rules are still there, so somebody has deleted these alone
	if ok, _ := n.exists(networkPath); ok || n.dropIns(a) > 0 {
		t.Error("what somebody has deleted is back")
	}
	if err := os.Remove(n.at(networkRules)); err != nil {
		t.Fatal(err)
	}
	n.mustEnsure()
	for _, path := range paths {
		if ok, _ := n.exists(path); !ok {
			t.Errorf("%s does not come back", path)
		}
	}
}
