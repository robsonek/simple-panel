package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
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
	chains   string // what "nft list chains" says about those of others
	losing   int    // how many loads somebody undoes at once
	meddling int    // how often somebody takes the open sites out right after a load

	changed  func()              // what hearNetwork calls
	elements map[string][]string // of the sets that a load has filled
	noted    map[string][]string // of those that the kernel fills itself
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
		read := func() ([]byte, error) { return os.ReadFile(c.Args[1]) }
		if c.Args[1] == "-" {
			read = func() ([]byte, error) { return io.ReadAll(c.Stdin) }
		}
		data, err := read()
		if err != nil || strings.Contains(string(data), "nonsense") {
			return fail("syntax error")
		}
		if n.broken != "" {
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
		if set == "started" {
			said.WriteString("\t\telements = { 1 expires 3649d23h }\n")
		} else if noted := n.noted[set]; len(noted) > 0 {
			fmt.Fprintf(&said, "\t\telements = { %s }\n", strings.Join(noted, ",\n\t\t\t     "))
		} else if len(n.elements[set]) > 0 {
			n.elements[set] = append(n.elements[set][1:], n.elements[set][0]) // never in the same order
			fmt.Fprintf(&said, "\t\telements = { %s }\n", strings.Join(n.elements[set], ",\n\t\t\t     "))
		}
		said.WriteString("\t}\n}\n")
		defer n.mu.Unlock()
		return sysrun.Result{Stdout: said.String()}, nil
	case args == "list chains":
		defer n.mu.Unlock()
		return sysrun.Result{Stdout: "table inet simple_panel {\n\tchain output {\n\t\ttype filter hook output priority filter; policy accept;\n\t}\n}\n" + n.chains}, nil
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
	n.bridges = func() ([]netip.Prefix, error) { return nil, nil }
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

// close makes the network of a site closed or open in its record alone, as if a change was cut off right after that.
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
	if !strings.Contains(all, "start "+networkUnit) || !strings.Contains(all, "enable "+networkUnit) || strings.Contains(all, "--no-block") || strings.Contains(all, b.User.String()) || strings.Contains(all, "restart") {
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
	n.neverStarted(a)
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
	// The site first: nobody says that its record has changed, so whoever sees the new range has to see it as well.
	n.close(phpSite(t, "a.test"), true)
	n.write(portRange, "1024 65535\n")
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
	// A removal right between a load and the look after it costs one load more, and after networkRepairs of them nobody
	// listens until the next look, see TestTheRulesAreNotLoadedWithoutEnd. So these are few enough for any order.
	for i := range networkRepairs / 3 {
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
	if stays, err := n.networkStays(t.Context()); stays || err == nil {
		t.Error("it is not known whether the table is there")
	}
	if _, now := n.loaded(); now != loads {
		t.Error("the rules were loaded because of a question without an answer")
	}
	if stays, _ := n.networkStays(t.Context()); !stays {
		if _, now := n.loaded(); now == loads {
			t.Error("the table may be away, and nobody loads it")
		}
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
	if stays, _ := n.networkStays(t.Context()); stays {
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
	if status := n.machine(); status.NetworkLoose != "a.test" || status.NetworkProblem != "" {
		t.Errorf("%q, %q", status.NetworkLoose, status.NetworkProblem)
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

// neverStarted is a closed site after a start of the server without the rules.
func (n *netKernel) neverStarted(spec api.SiteSpec) {
	n.t.Helper()
	programs, _, err := n.loadPrograms(spec.User.String())
	if err != nil {
		n.t.Fatal(err)
	}
	units := []string{fpmUnit(spec.User.String()) + ".socket", fpmUnit(spec.User.String()) + ".service"}
	for _, program := range programs {
		units = append(units, programUnit(spec.User.String(), program.Name.String()))
	}
	if n.waits == nil {
		n.waits = map[string]bool{}
	}
	for _, unit := range units {
		delete(n.running, unit)
		n.waits[unit] = true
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
		n.neverStarted(waits)
		n.neverStarted(off)
		n.reset()
		n.run = n
		n.mustEnsure()
		return n.machine().NetworkWaited
	}
	if waited := down("failed failed"); waited != "waits.test, static.test" {
		t.Errorf("%q have waited", waited)
	}
	all := strings.Join(n.lines(), "\n")
	if strings.Contains(all, off.User.String()) || strings.Contains(all, runs.User.String()) || !strings.Contains(all, waits.User.String()+".service") {
		t.Errorf("not the sites that have waited were started: %s", all)
	}
	// Somebody has started the rules by hand, or turned their unit off.
	for _, state := range []string{"active exited", "inactive dead"} {
		if waited := down(state); waited != "waits.test" {
			t.Errorf("%s: %q have waited", state, waited)
		}
	}
	// What was so at the start stays, whatever comes later: a site that somebody has stopped with the unit did start.
	delete(n.running, fpmUnit(runs.User.String())+".service")
	n.states[networkUnit] = "inactive dead"
	n.mustEnsure()
	if waited := n.machine().NetworkWaited; waited != "waits.test" {
		t.Errorf("%q have waited", waited)
	}
	// systemd does not answer about the units at first. The one that is missing is added once it does.
	if err := n.remove(networkRecord); err != nil {
		t.Fatal(err)
	}
	n.states[networkUnit] = "failed failed"
	n.neverStarted(waits)
	n.fail["InactiveExitTimestampMonotonic"] = "no"
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.machine().NetworkWaited != "static.test" {
		t.Errorf("%v, %q have waited", err, n.machine().NetworkWaited)
	}
	delete(n.fail, "InactiveExitTimestampMonotonic")
	n.mustEnsure()
	if waited := n.machine().NetworkWaited; waited != "static.test, waits.test" {
		t.Errorf("%q have waited", waited)
	}
	// The server is only starting, and systemd has yet to come to the site.
	if err := n.remove(networkRecord); err != nil {
		t.Fatal(err)
	}
	n.before = func(line string) {
		if strings.HasSuffix(line, " start "+networkUnit) {
			n.states[networkUnit] = "active exited"
		}
	}
	n.states[networkUnit] = "activating start"
	n.neverStarted(waits)
	for _, unit := range []string{".socket", ".service"} {
		n.shown[fpmUnit(waits.User.String())+unit] = "Job=17\n"
	}
	n.reset()
	n.run = n
	if n.mustEnsure(); n.machine().NetworkWaited != "" || strings.Contains(strings.Join(n.lines(), "\n"), "--no-block") {
		t.Errorf("%q have waited, %q", n.machine().NetworkWaited, n.lines())
	}
	clear(n.shown)
	n.before = nil
	// /run is the same after "systemctl soft-reboot", and so is the kernel.
	down("failed failed")
	other := New(n)
	other.root, other.owner = n.root, n.owner
	if waited, known, err := other.networkWaited(); err != nil || known || waited != "" {
		t.Errorf("nobody has asked systemd yet: %q, %t, %v", waited, known, err)
	}
	if status := other.machine(); !status.NetworkUnknown {
		t.Error("a page says that all is well before that is known")
	}
	if _, err := other.startOfServer(t.Context()); err != nil {
		t.Fatal(err)
	}
	if waited, known, err := other.networkWaited(); err != nil || !known || waited == "" {
		t.Errorf("a restart of the agent has forgotten it: %q, %v", waited, err)
	}
	other.networkStart = "another start"
	if waited, known, err := other.networkWaited(); err != nil || !known || waited != "" {
		t.Errorf("%q, %v", waited, err)
	}
}

// Sites that could not start with the server are due until they have, also if systemd refuses once, if that only shows later,
// and for an agent that has started since.
func TestSitesThatHaveWaitedStartInTheEnd(t *testing.T) {
	n := newNetKernel(t)
	a := phpSite(t, "a.test")
	n.apply(a)
	n.close(a, true)
	n.mustEnsure()
	n.states[networkUnit] = "failed failed"
	n.neverStarted(a)
	n.fail["start --no-block"] = "Transport endpoint is not connected"
	if err := n.renewNetwork(t.Context()); err == nil {
		t.Fatal("the site was not started, and nobody says so")
	}
	if n.running[fpmUnit(a.User.String())+".socket"] || !strings.Contains(n.machine().NetworkProblem, "Transport endpoint") {
		t.Errorf("%q", n.machine().NetworkProblem)
	}
	delete(n.fail, "start --no-block")
	other := New(n)
	other.root, other.owner, other.now = n.root, n.owner, n.now
	// systemd takes it on, and it fails again.
	n.before = func(line string) {
		if strings.Contains(line, "start --no-block") {
			n.t.Log(line)
		}
	}
	socket := fpmUnit(a.User.String()) + ".socket"
	if err := other.renewNetwork(t.Context()); !errors.Is(err, errSitesWait) || !n.running[socket] || other.machine().NetworkProblem != "" {
		t.Errorf("%v, runs %t, %q", err, n.running[socket], other.machine().NetworkProblem)
	}
	n.neverStarted(a)
	if err := other.renewNetwork(t.Context()); !errors.Is(err, errSitesWait) || !strings.Contains(other.machine().NetworkProblem, "do not start: a.test") || !other.machine().NetworkInPlace || other.machine().NetworkIdle != "a.test" {
		t.Errorf("%v, %q", err, other.machine().NetworkProblem)
	}
	if err := other.renewNetwork(t.Context()); err != nil || other.machine().NetworkProblem != "" {
		t.Errorf("%v, %q", err, other.machine().NetworkProblem)
	}
}

// The unit of the rules was stopped, and with it what needs it. That is repaired as after a start of the server, and a site
// that somebody has stopped while the rules are there stays off.
func TestSitesThatWereStoppedWithTheRules(t *testing.T) {
	n := newNetKernel(t)
	a := phpSite(t, "a.test")
	n.apply(a)
	n.close(a, true)
	n.mustEnsure()
	service := fpmUnit(a.User.String()) + ".service"
	delete(n.running, service)
	if n.mustEnsure(); n.running[service] {
		t.Error("what somebody has stopped was started")
	}
	delete(n.running, networkUnit)
	n.fail["start --no-block"] = "Transport endpoint is not connected"
	if err := n.ensureNetwork(gently(t.Context())); err == nil || !n.running[networkUnit] {
		t.Fatalf("%v, the unit runs: %t", err, n.running[networkUnit])
	}
	clear(n.fail)
	if n.mustEnsure(); !n.running[service] {
		t.Error("the site stays down although the rules are there")
	}
	n.mustEnsure()
	delete(n.running, service)
	if n.mustEnsure(); n.running[service] {
		t.Error("what somebody has stopped later was started")
	}
}

// Whatever keeps new rules from being made, or something from being written down: with those that are there, a site that waits
// for them can start.
func TestAWaitingSiteStartsWithTheRulesThatAreThere(t *testing.T) {
	for name, wrong := range map[string]func(n *netKernel){
		"the record of another site is broken": func(n *netKernel) { n.write(specPath(domain(t, "b.test")), "{") },
		"nft refuses the new rules": func(n *netKernel) {
			n.write(portRange, "1024 65535\n")
			n.refuse = "no"
		},
		"a file of systemd cannot be written": func(n *netKernel) {
			if err := errors.Join(n.remove(nftablesDropIn), os.Remove(n.at(writtenPath(networkPath))), os.WriteFile(n.at(networkPath), []byte("of an earlier version"), 0o600), n.recordWritten(networkPath, []byte("of an earlier version"))); err != nil {
				t.Fatal(err)
			}
			n.write(nftablesDropIn, "x")
			if err := n.recordWritten(nftablesDropIn, []byte("x")); err != nil {
				t.Fatal(err)
			}
			n.fail["daemon-reload"] = "no"
		},
		"the programs of another closed site are damaged": func(n *netKernel) {
			b := phpSite(t, "b.test")
			n.apply(b)
			n.close(b, true)
			n.write(programRecords(b.User.String())+"/work.json", "{")
		},
		"the Redis of the site itself is damaged": func(n *netKernel) {
			n.write(redisRecordPath(phpSite(t, "a.test").User.String(), ident.RedisNames()[0]), "{")
		},
		"nothing can be written down": func(n *netKernel) {
			if err := os.MkdirAll(n.at(markerPath(waitingMarker))+"/x", 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNetKernel(t)
			n.t = t
			a := phpSite(t, "a.test")
			n.apply(a)
			n.close(a, true)
			n.mustEnsure()
			n.states[networkUnit] = "failed failed"
			n.neverStarted(a)
			wrong(n)
			if err := n.ensureNetwork(gently(t.Context())); err == nil && name != "nothing can be written down" && !strings.HasSuffix(name, "damaged") { // others say that
				t.Error("nobody says that something is wrong")
			}
			if service := fpmUnit(a.User.String()) + ".service"; !n.running[service] {
				t.Error("the site stays down")
			}
		})
	}
}

// If the previous file could not be written back after rules that the kernel does not take, the next attempt does it.
func TestTheRulesThatHaveWorkedAreWrittenBack(t *testing.T) {
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.mustEnsure()
	working := n.read(networkRules)
	n.apply(phpSite(t, "b.test"))
	n.broken = "no"
	sites, err := n.networkSites(nil)
	if err != nil {
		t.Fatal(err)
	}
	refused, err := n.networkFile(sites)
	if err != nil {
		t.Fatal(err)
	}
	n.write(networkRules, string(refused.data)) // as an attempt has left it on a disk that was full
	if err := n.ensureNetwork(gently(t.Context())); err == nil || n.read(networkRules) != working {
		t.Errorf("%v: the server would start with rules that the kernel does not take", err)
	}
}

// Whatever others hold, and however slow systemd is: the last rules that have worked are back at once.
func TestTheRepairWaitsForNobody(t *testing.T) {
	every := networkEvery
	networkEvery = time.Hour
	defer func() { networkEvery = every }()
	for name, blocked := range map[string]func(n *netKernel) (free func()){
		"another command has the server": func(n *netKernel) func() {
			release, err := n.acquire(t.Context(), changeLock)
			if err != nil {
				t.Fatal(err)
			}
			return release
		},
		"systemd does not answer": func(n *netKernel) func() {
			hangs := make(chan struct{})
			run := n.run
			n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
				if c.Path == systemctl {
					select {
					case <-hangs:
					case <-ctx.Done():
						return sysrun.Result{}, ctx.Err()
					}
				}
				return run.Run(ctx, c)
			})
			return func() { close(hangs) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNetKernel(t)
			n.t, n.now = t, time.Now
			n.apply(phpSite(t, "a.test"))
			n.mustEnsure()
			free := blocked(n)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { n.KeepNetwork(ctx); close(done) }()
			defer func() { cancel(); free(); <-done }()
			back := func(what string) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
					if table, _ := n.loaded(); table != "" {
						return
					}
					if time.Now().After(deadline) {
						t.Fatal(what)
					}
				}
			}
			for range 5 {
				time.Sleep(10 * time.Millisecond)
				n.flush()
				back("the table is still away")
			}
			// Also if the file is not a good one any more. A new one needs the lock.
			n.write(networkRules, "table inet simple_panel { nonsense }\n")
			time.Sleep(10 * time.Millisecond)
			n.flush()
			back("the last rules that have worked did not come back")
			if status := n.machine(); !status.NetworkUnknown {
				t.Error("the agent has looked at nothing else yet, and does not say so")
			}
		})
	}
}

// A page does not wait for systemd.
func TestThePagesDoNotWaitForSystemd(t *testing.T) {
	n := newNetKernel(t)
	n.write(networkRecord, "some start\na.test\n")
	n.run = sysrunFunc(func(_ context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		t.Errorf("%s %v", c.Path, c.Args)
		return sysrun.Result{}, errors.New("no")
	})
	if status := n.machine(); !status.NetworkUnknown || status.NetworkWaited != "" {
		t.Errorf("%+v", status)
	}
}

// What a closed site is refused is noted for an open one, or the owner would close it without knowing what that breaks.
func TestWhatIsNotedIsWhatClosingRefuses(t *testing.T) {
	n := newNetKernel(t)
	a, b := phpSite(t, "a.test"), phpSite(t, "b.test")
	n.apply(a)
	n.apply(b)
	n.close(a, true)
	n.mustEnsure()
	rules := n.read(networkRules)
	chain := func(name string) (lines []string) {
		t.Helper()
		_, body, ok := strings.Cut(rules, "\tchain "+name+" {\n")
		if !ok {
			t.Fatalf("there is no chain %s", name)
		}
		body, _, _ = strings.Cut(body, "\n\t}\n")
		for line := range strings.Lines(body) {
			if line = strings.TrimSpace(line); !strings.HasPrefix(line, "#") {
				lines = append(lines, line)
			}
		}
		return lines
	}
	// These are the exceptions, about the way in which a site reaches its own helpers, and about answers. A closed site is refused all
	// others of these ports, which is why they are noted as well, in a list of their own.
	apart := map[string][]string{
		"site": {"ct direction reply oif lo jump answer", "tcp flags & (fin | syn | rst | ack) != syn accept",
			"meta skuid . ip daddr . tcp dport @targets4 accept", "meta skuid . ip6 daddr . tcp dport @targets6 accept"},
		"away": {"meta skuid . ip daddr @nets4 accept", "meta skuid . ip6 daddr @nets6 accept",
			"meta l4proto { tcp, udp } meta skuid . ip daddr . th dport @netports4 accept", "meta l4proto { tcp, udp } meta skuid . ip6 daddr . th dport @netports6 accept"},
		"here": {"meta l4proto { tcp, udp } meta skuid . th dport @ports accept",
			"tcp dport 32768-60999 tcp flags & (syn | ack | rst | fin) == syn goto ask", "tcp dport 32768-60999 meta skuid . ct mark @own accept", "meta l4proto { tcp, udp } th dport 32768-60999 goto note_helper"},
	}
	seen := 0
	for _, name := range []string{"site", "here", "away"} {
		lines := func(name, prefix string, verdicts ...string) (all []string) {
			for _, line := range chain(prefix + name) {
				if slices.Contains(apart[name], line) {
					seen++
					continue
				}
				all = append(all, strings.NewReplacer(verdicts...).Replace(line))
			}
			return all
		}
		closed, open := lines(name, "", "goto rest", "REFUSED", "goto refuse", "REFUSED"), lines(name, "open_", "goto note", "REFUSED", "goto open_", "goto ")
		if !slices.Equal(closed, open) {
			t.Errorf("chain %s\nclosed: %s\nopen:   %s", name, strings.Join(closed, "\n        "), strings.Join(open, "\n        "))
		}
		if !slices.ContainsFunc(closed, func(line string) bool { return strings.Contains(line, "REFUSED") }) {
			t.Errorf("chain %s refuses nothing", name)
		}
	}
	if seen != 12 {
		t.Errorf("%d of the lines apart are there", seen)
	}
	if !strings.Contains(rules, translated) || strings.Count(rules, translated) != 2 {
		t.Error("the translated networks are not in both")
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
	if rules := n.read(networkRules); strings.Contains(rules, "simple_panel open { ") {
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
	if !poked() {
		t.Error("not after a repair with a code")
	}
	if len(r.Problems) > 0 || n.read(networkPath) != want {
		t.Errorf("%v, %s", r.Problems, n.read(networkPath))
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

// Rules that nft loads and cannot list are tried less and less often, although the kernel says after each load that they have
// changed.
func TestTheRepairBecomesRarer(t *testing.T) {
	every, soon := networkEvery, networkSoon
	networkEvery, networkSoon = 1200*time.Millisecond, 100*time.Millisecond
	defer func() { networkEvery, networkSoon = every, soon }()
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.mustEnsure()
	n.silent = "netlink: Error: cache initialization failed: Resource temporarily unavailable"
	changed := make(chan struct{}, 1)
	var tries atomic.Int32
	run := n.run
	n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		if len(c.Args) > 1 && c.Args[0] == "-f" {
			tries.Add(1)
			select {
			case changed <- struct{}{}:
			default:
			}
		}
		return run.Run(ctx, c)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 1100*time.Millisecond)
	defer cancel()
	n.repairNetwork(ctx, changed, make(chan struct{}, 1))
	// The first look asks, the second one after 0.1 s loads, and then after 0.2, 0.4 and 0.8 s: the last is too late.
	if got := tries.Load(); got < 1 || got > 3 {
		t.Errorf("%d loads", got)
	}
}

// Whoever keeps changing the rules does not keep the server busy: after some loads, only the look counts.
func TestTheRulesAreNotLoadedWithoutEnd(t *testing.T) {
	every := networkEvery
	networkEvery = time.Hour
	defer func() { networkEvery = every }()
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.mustEnsure()
	changed := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { n.repairNetwork(ctx, changed, make(chan struct{}, 1)); close(done) }()
	defer func() { cancel(); <-done }()
	_, before := n.loaded()
	flushed := 0
	for ; flushed < 3*networkRepairs; flushed++ {
		n.flush()
		select {
		case changed <- struct{}{}:
		case <-time.After(300 * time.Millisecond): // nobody listens any more
		}
		back, limit := false, 10*time.Second
		if flushed >= networkRepairs {
			limit = 300 * time.Millisecond
		}
		for deadline := time.Now().Add(limit); !back && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			table, _ := n.loaded()
			back = table != ""
		}
		if !back {
			break
		}
	}
	if _, now := n.loaded(); flushed != networkRepairs || now-before != networkRepairs {
		t.Errorf("%d loads after %d removals", now-before, flushed)
	}
}

// Nothing is loaded while nothing changes.
func TestALookLoadsNothing(t *testing.T) {
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	if err := n.renewNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, before := n.loaded()
	for range 5 {
		if stays, err := n.networkStays(t.Context()); !stays || err != nil {
			t.Errorf("%t, %v", stays, err)
		}
	}
	if _, now := n.loaded(); now != before {
		t.Errorf("%d loads", now-before)
	}
}

// The server would start with the file. If somebody has damaged or deleted it, the renewal makes it anew at once, and a table
// that is removed comes back nevertheless.
func TestAFileThatSomebodyHasDamaged(t *testing.T) {
	for name, damage := range map[string]func(n *netKernel){
		"damaged": func(n *netKernel) { n.write(networkRules, "nonsense") },
		"deleted": func(n *netKernel) {
			if err := os.Remove(n.at(networkRules)); err != nil {
				t.Fatal(err)
			}
		},
		"deleted, and the last load has failed": func(n *netKernel) {
			n.losing = 1
			if err := n.ensureNetwork(gently(t.Context())); err == nil {
				t.Fatal("it has worked")
			}
			if err := os.Remove(n.at(networkRules)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		n := newNetKernel(t)
		n.apply(phpSite(t, "a.test"))
		if err := n.renewNetwork(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := n.read(networkRules)
		damage(n)
		if stays, _ := n.networkStays(t.Context()); stays {
			t.Errorf("%s: nobody asks for a new file", name)
		}
		n.flush()
		if stays, err := n.networkStays(t.Context()); stays || err != nil {
			t.Errorf("%s: %t, %v", name, stays, err)
		}
		if table, _ := n.loaded(); table == "" {
			t.Errorf("%s: the table is away", name)
		}
		if err := n.renewNetwork(t.Context()); err != nil || n.read(networkRules) != want {
			t.Errorf("%s: %v, %s", name, err, n.read(networkRules))
		}
		// Rules that the kernel does not take leave the last good ones there.
		damage(n)
		n.broken = "no"
		n.apply(phpSite(t, "b.test"))
		if err := n.ensureNetwork(gently(t.Context())); err == nil || n.read(networkRules) != want {
			t.Errorf("%s: %v, the server would start with %q", name, err, n.read(networkRules))
		}
	}
}

// Without the numbers of the users nobody knows which rules there have to be. A closed site stays closed, and who waits is not
// forgotten.
func TestWithoutTheNumbersOfTheUsers(t *testing.T) {
	for name, content := range map[string]string{"missing": "", "damaged": "{"} {
		n := newNetKernel(t)
		a := phpSite(t, "a.test")
		n.apply(a)
		n.close(a, true)
		if err := n.renewNetwork(t.Context()); err != nil {
			t.Fatal(err)
		}
		rules, numbers := n.read(networkRules), n.read(accountsPath)
		damage := func() {
			if err := os.Remove(n.at(accountsPath)); err != nil {
				t.Fatal(err)
			}
			if content != "" {
				n.write(accountsPath, content)
			}
		}
		damage()
		if err := n.renewNetwork(t.Context()); err == nil || n.read(networkRules) != rules {
			t.Errorf("%s: %v, the closed site is open", name, err)
		}
		if status := n.machine(); status.NetworkProblem == "" || !status.NetworkClosed || status.NetworkInPlace {
			t.Errorf("%s: %+v", name, status)
		}
		if _, err := n.forgetNetwork(t.Context()); err == nil || n.read(networkRules) != rules || !strings.Contains(err.Error(), "nft delete table") {
			t.Errorf("%s: a removal: %v", name, err)
		}
		// The unit and the site were stopped meanwhile.
		service := fpmUnit(a.User.String()) + ".service"
		delete(n.running, networkUnit)
		delete(n.running, service)
		if err := n.renewNetwork(t.Context()); err == nil || !n.running[networkUnit] {
			t.Errorf("%s: %v, the unit runs: %t", name, err, n.running[networkUnit])
		}
		n.write(accountsPath, numbers)
		if err := n.renewNetwork(t.Context()); !errors.Is(err, errSitesWait) || !n.running[service] {
			t.Errorf("%s: %v, the site runs: %t", name, err, n.running[service])
		}
	}
}

// If systemd does not say how often it has started, nobody knows who has waited. That is asked again.
func TestTheStartOfTheServerIsAskedAgain(t *testing.T) {
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.write(networkRecord, "another start\na.test\n")
	n.fail["--property=SoftRebootsCount"] = "no"
	if err := n.renewNetwork(t.Context()); err == nil || !n.machine().NetworkUnknown {
		t.Errorf("%v, unknown: %t", err, n.machine().NetworkUnknown)
	}
	clear(n.fail)
	if err := n.renewNetwork(t.Context()); err != nil || n.machine().NetworkUnknown {
		t.Errorf("%v, unknown: %t", err, n.machine().NetworkUnknown)
	}
}

// Somebody removes the table each time right after it was loaded. That is no look that has failed, so nobody waits for the
// next one.
func TestATableThatIsRemovedRightAfterEachLoad(t *testing.T) {
	every, soon := networkEvery, networkSoon
	networkEvery, networkSoon = time.Hour, time.Hour
	defer func() { networkEvery, networkSoon = every, soon }()
	n := newNetKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.mustEnsure()
	changed := make(chan struct{}, 1)
	n.losing = 5
	run := n.run
	n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		res, err := run.Run(ctx, c)
		if len(c.Args) > 1 && c.Args[0] == "-f" {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
		return res, err
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { n.repairNetwork(ctx, changed, make(chan struct{}, 1)); close(done) }()
	defer func() { cancel(); <-done }()
	n.flush()
	changed <- struct{}{}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		n.mu.Lock()
		back := n.losing == 0 && n.table != ""
		n.mu.Unlock()
		if back {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the table is away")
		}
	}
}
