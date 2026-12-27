package agent

import (
	"context"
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
	mu     sync.Mutex
	table  string // the content of the last file that was loaded, or ""
	loads  int
	refuse string // what "nft -c" says about any file
	broken string // what "nft -f" says, although -c was fine

	gone func() // what hearRemovals calls
}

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
		n.table, n.loads = string(data), n.loads+1
	case args == "--terse list table inet "+networkTable:
		if n.table == "" {
			return fail("Error: No such file or directory\nlist table inet simple_panel")
		}
		defer n.mu.Unlock()
		return sysrun.Result{Stdout: n.table}, nil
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
	gone := n.gone
	n.table = ""
	n.mu.Unlock()
	if gone != nil {
		gone()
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
	n.hearRemovals = func(ctx context.Context, gone func()) error {
		n.mu.Lock()
		n.gone = gone
		n.mu.Unlock()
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
	n.mustEnsure()
	n.states[networkUnit] = "active exited"
	n.mustEnsure()
	if waited := n.machine().NetworkWaited; waited != "a.test" {
		t.Errorf("%q has waited", waited)
	}
	// It is freed before the rules change.
	n.close(a, false)
	n.refuse = "syntax error"
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.dropIns(a) != 3 {
		t.Errorf("%v: nothing may change if the new rules are wrong, %d drop-ins", err, n.dropIns(a))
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
	wait("a change of a site is followed", func() bool { now, _ := n.loaded(); return !strings.Contains(now, "1024-65535") })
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
	for i := range 20 {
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
	if err != nil || !strings.Contains(said, "a.test") {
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

// No operation closes a site yet, and an open one has the same fingerprint as before there was a choice.
func TestNoSiteIsClosedYet(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	before := spec.Fingerprint()
	spec.Network.Closed = true
	if spec.Fingerprint() == before {
		t.Error("a closed one looks the same")
	}
	if _, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: spec}, quiet); err == nil || !strings.Contains(err.Error(), "cannot be closed yet") {
		t.Errorf("%v", err)
	}
}
