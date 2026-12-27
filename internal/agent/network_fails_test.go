package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// world is a server with sites, of which a.test is to be closed at the end: the disk, the kernel, and systemd with what it has
// read. All of it can be kept at a moment, to go on from there with another agent.
type world struct {
	*netKernel
	read map[string]string // the files of units that systemd has read
}

// units are the files that systemd reads and that the rules for the network have.
func (w *world) units() map[string]string {
	w.t.Helper()
	files := map[string]string{}
	dir := w.at(unitDir)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() && strings.Contains(path, "simple-panel") {
			data, readErr := os.ReadFile(path)
			files[strings.TrimPrefix(path, dir)], err = string(data), readErr
		}
		return err
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return files
}

// Run is systemd as far as it matters here: it knows a unit only after it has read its file, and enables none without one.
func (w *world) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if c.Path == systemctl && len(c.Args) > 0 {
		fail := func(what string) (sysrun.Result, error) {
			return sysrun.Result{Stderr: what}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: what}
		}
		switch unit := c.Args[len(c.Args)-1]; {
		case c.Args[0] == "daemon-reload":
			w.read = w.units()
		case c.Args[0] == "enable" && unit == networkUnit:
			if there, _ := w.exists(networkPath); !there {
				return fail("Unit file " + unit + " does not exist.")
			}
		case c.Args[0] == "start" && unit == networkUnit:
			if w.read["/"+networkUnit] == "" {
				return fail("Unit " + unit + " not found.")
			}
		}
	}
	return w.netKernel.Run(ctx, c)
}

// moment is a world as it was.
type moment struct {
	tree                             string
	table                            string
	elements                         map[string][]string
	running, enabled, waits          map[string]bool
	states, read                     map[string]string
	content, given, seen, now, ports string // what the agent knows
	looked                           bool
}

func (w *world) keep() moment {
	return moment{
		tree: copyTree(w.t, w.at("/")), table: w.table, elements: maps.Clone(w.elements), running: maps.Clone(w.running), enabled: maps.Clone(w.enabled),
		waits: maps.Clone(w.waits), states: maps.Clone(w.states), read: maps.Clone(w.read),
		content: w.networkContent, given: w.networkGiven, seen: w.networkSeen, now: w.networkTable, ports: w.networkRange, looked: w.networkLooked,
	}
}

// copy is for a moment that is needed more than once.
func (m moment) copy(t *testing.T) moment {
	t.Helper()
	m.tree = copyTree(t, m.tree)
	m.elements, m.running, m.enabled = maps.Clone(m.elements), maps.Clone(m.running), maps.Clone(m.enabled)
	m.waits, m.states, m.read = maps.Clone(m.waits), maps.Clone(m.states), maps.Clone(m.read)
	return m
}

// goOn goes on from a moment, with another agent or with the one of that time.
func (w *world) goOn(m moment, another bool) {
	owner, clock, start := w.owner, w.now, w.networkStart
	w.Agent = New(w)
	w.root, w.owner, w.now = m.tree, owner, clock
	w.table, w.elements, w.running, w.enabled, w.waits, w.states, w.read = m.table, m.elements, m.running, m.enabled, m.waits, m.states, m.read
	if !another {
		w.networkContent, w.networkGiven, w.networkSeen, w.networkTable, w.networkRange, w.networkLooked, w.networkStart = m.content, m.given, m.seen, m.now, m.ports, m.looked, start
	}
}

// strideOf is how many steps such a test goes on after each. "make race" takes one seed of the random tests because it is slow,
// and here fewer steps for the same reason.
func strideOf(usual int) int {
	if os.Getenv("RANDOM_SEEDS") == "1" {
		return 4*usual + 1
	}
	return usual
}

// newWorld makes a server as it is before the renewal of a test.
func newWorld(t *testing.T, prepare func(w *world)) *world {
	t.Helper()
	w := &world{netKernel: newNetKernel(t)}
	w.t = t
	w.run = w
	for _, name := range []string{"a.test", "b.test"} {
		w.apply(phpSite(t, name))
	}
	prepare(w)
	return w
}

// wrong says what is not in order in the end, or "".
func (w *world) wrong(closed bool) string {
	w.t.Helper()
	var all []string
	add := func(format string, args ...any) { all = append(all, fmt.Sprintf(format, args...)) }
	sites, err := w.networkSites(nil)
	if err != nil {
		w.t.Fatal(err)
	}
	rules, err := w.networkFile(sites)
	if err != nil {
		w.t.Fatal(err)
	}
	if data, err := os.ReadFile(w.at(networkRules)); err != nil || string(data) != string(rules.data) {
		add("the file with the rules is not the right one: %v", err)
	}
	if table, _ := w.loaded(); table != string(rules.data) {
		add("the kernel has other rules")
	}
	a := phpSite(w.t, "a.test")
	files := []file{networkUnitFile(), nftablesFile()}
	if closed {
		files = append(files, networkDropIns(a.User.String(), 20000)...)
	} else if n := w.dropIns(a); n > 0 {
		add("the open site has %d files", n)
	}
	for _, f := range files {
		if problem, err := w.check(f); err != nil || problem != "" {
			add("%s %v", problem, err)
		}
		if byHand, err := w.handmade(f.path); err != nil || byHand {
			add("%s counts as changed by somebody", f.path)
		}
	}
	if !maps.Equal(w.read, w.units()) {
		add("systemd has not read its files")
	}
	if !w.enabled[networkUnit] || !w.running[networkUnit] && !strings.HasPrefix(w.states[networkUnit], "active") {
		add("the unit is enabled: %t, and runs: %t", w.enabled[networkUnit], w.running[networkUnit])
	}
	if service := fpmUnit(a.User.String()) + ".service"; !w.running[service] {
		add("the site does not run")
	}
	for _, marker := range []string{networkMarker, waitingMarker} {
		if kind, err := w.unfinished(marker); err != nil || kind != "" {
			add("the marker %s is there", marker)
		}
	}
	if status := w.machine(); status.NetworkProblem != "" || status.NetworkLoose != "" || status.NetworkUnknown || status.NetworkClosed != closed {
		add("the pages say %q, %q, unknown %t, closed %t", status.NetworkProblem, status.NetworkLoose, status.NetworkUnknown, status.NetworkClosed)
	}
	return strings.Join(all, "\n\t")
}

// Whichever command or write of a renewal or a repair fails, and wherever it is cut off: the next rounds bring everything into
// order, without a new start of the agent and without somebody's hand.
func TestEachStepOfARenewalCanFail(t *testing.T) {
	a := func(w *world) api.SiteSpec { return phpSite(w.t, "a.test") }
	renewed := func(w *world) {
		w.t.Helper()
		if err := w.renewNetwork(w.t.Context()); err != nil {
			w.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		prepare func(w *world)
		closed  bool
	}{
		"the first renewal":                     {func(*world) {}, false},
		"the first renewal, with a closed site": {func(w *world) { w.close(a(w), true) }, true},
		"a site is closed":                      {func(w *world) { renewed(w); w.close(a(w), true) }, true},
		"a site is opened":                      {func(w *world) { w.close(a(w), true); renewed(w); w.close(a(w), false) }, false},
		"the rules did not load when the server started": {func(w *world) {
			w.close(a(w), true)
			renewed(w)
			w.netKernel.write(networkRules, "nonsense")
			w.table, w.elements = "", nil
			w.states[networkUnit] = "failed failed"
			w.neverStarted(a(w))
			w.networkTable, w.networkContent, w.networkStart = "", "", ""
		}, true},
		"files of an earlier version": {func(w *world) {
			w.close(a(w), true)
			renewed(w)
			for _, path := range []string{networkPath, nftablesDropIn, networkDropIns(a(w).User.String(), 20000)[0].path} {
				before := []byte("[Unit]\n# of an earlier version\n")
				if err := os.Remove(w.at(writtenPath(path))); err != nil {
					w.t.Fatal(err)
				}
				w.netKernel.write(path, string(before))
				if err := w.recordWritten(path, before); err != nil {
					w.t.Fatal(err)
				}
			}
			w.read = w.units()
		}, true},
		"somebody has removed the table and the file": {func(w *world) {
			w.close(a(w), true)
			renewed(w)
			w.flush()
			if err := os.Remove(w.at(networkRules)); err != nil {
				w.t.Fatal(err)
			}
		}, true},
	} {
		// A step fails, from it on all fail for one round, as with a full disk or a systemd that is away, or the agent ends there.
		for _, how := range []string{"one fails", "all fail", "the agent ends"} {
			t.Run(name+", "+how, func(t *testing.T) {
				w := newWorld(t, c.prepare)
				begin := w.keep()
				stride := strideOf(1)
				if how == "all fail" {
					stride = strideOf(5) // the other two find nearly everything, and all of it takes long
				}
				for at := 0; ; at += stride {
					if at > 0 {
						w.goOn(begin.copy(t), false)
					}
					number, broken, what := -1, true, ""
					var cut moment
					step := func(line string) error {
						if number++; !broken || number != at && (how != "all fail" || number < at) {
							return nil
						}
						if number == at {
							what = line
						}
						if how != "the agent ends" {
							return errors.New("injected")
						}
						cut = w.keep()
						return nil
					}
					w.run = sysrunFunc(func(ctx context.Context, cmd sysrun.Cmd) (sysrun.Result, error) {
						if err := step(cmd.Path + " " + strings.Join(cmd.Args, " ")); err != nil {
							return sysrun.Result{Stderr: err.Error()}, &sysrun.ExitError{Cmd: cmd.Path, Code: 1, Stderr: err.Error()}
						}
						return w.Run(ctx, cmd)
					})
					w.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
						if err := step("write " + path); err != nil {
							return err
						}
						return sysrun.WriteFile(path, data, mode, uid, gid)
					}
					due := true       // as when the agent starts, or a site was changed
					round := func() { // of the two loops of KeepNetwork
						if stays, _ := w.networkStays(t.Context()); due || !stays {
							due = w.renewNetwork(t.Context()) != nil
						}
					}
					round()
					broken = false
					if number < at {
						if at < 5 {
							t.Errorf("only %d steps", at)
						}
						return
					}
					if how == "the agent ends" {
						w.goOn(cut, true)
						due = true
					}
					for range 4 { // a site that is started is looked at once more
						round()
					}
					if wrong := w.wrong(c.closed); wrong != "" {
						t.Fatalf("step %d, %s:\n\t%s", at, what, wrong)
					}
				}
			})
		}
	}
}

// copyTree copies what the agent has on the disk, as it is at a moment.
func copyTree(t *testing.T, from string) (to string) {
	t.Helper()
	to = t.TempDir()
	err := filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(to, strings.TrimPrefix(path, from))
		switch entry.Type() {
		case fs.ModeDir:
			return os.MkdirAll(target, 0o755)
		case fs.ModeSymlink:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case 0:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, 0o600)
		}
		return nil // a socket
	})
	if err != nil {
		t.Fatal(err)
	}
	return to
}

// A file whose creation was cut off was deleted by nobody, whoever writes it.
func TestAFileThatWasNeverCreatedComes(t *testing.T) {
	s := newServer(t)
	for _, path := range []string{modulesConf, kernelConf} {
		if err := errors.Join(os.Remove(s.at(path)), os.RemoveAll(s.at(writtenPath(path)))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	full := errors.New("no space left on device")
	s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
		if path == s.at(modulesConf) {
			return full
		}
		return sysrun.WriteFile(path, data, mode, uid, gid)
	}
	if err := s.hardenKernel(gently(t.Context())); !errors.Is(err, full) {
		t.Fatal(err)
	}
	if byHand, err := s.handmade(modulesConf); err != nil || byHand {
		t.Errorf("somebody seems to have deleted it: %v", err)
	}
	s.Agent.write = sysrun.WriteFile
	if err := s.hardenKernel(gently(t.Context())); err != nil || s.read(modulesConf) == "" {
		t.Errorf("%v, %q", err, s.read(modulesConf))
	}
	// Once it was there, it is the decision of the owner.
	if err := os.Remove(s.at(modulesConf)); err != nil {
		t.Fatal(err)
	}
	if err := s.hardenKernel(gently(t.Context())); err != nil {
		t.Fatal(err)
	}
	if there, err := s.exists(modulesConf); err != nil || there {
		t.Errorf("what somebody has deleted is back: %v", err)
	}
}
