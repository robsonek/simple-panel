package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// guardedServer has the package installed, and a unit that has kept so many names and has run at the start.
func guardedServer(t *testing.T, kept string) *server {
	t.Helper()
	s := newServer(t)
	s.write(guardUnitFile, "")
	s.write(guardRecord, "")
	s.shown[guardUnit] = "NFileDescriptorStore=" + kept + "\n"
	return s
}

// onRestart calls do right before the unit runs again, with how often it has.
func onRestart(s *server, do func(n int)) (restarts *int) {
	restarts = new(int)
	s.before = func(line string) {
		if strings.HasSuffix(line, " restart "+guardUnit) {
			*restarts++
			do(*restarts)
		}
	}
	return restarts
}

// The agent has no name itself. It starts the unit, and only if that is of use.
func TestTheUnitTakesTheNames(t *testing.T) {
	const stranger = "@x: a program of the user sp_x has the name (process 7)"
	for name, tt := range map[string]struct {
		kept, after string // in the store, before and after the unit has run again
		now, then   nameState
		restarts    int
		about       string // "" if all is well
		want        string
	}{
		"all is well":                    {"1", "1", nameState{}, nameState{}, 0, "", ""},
		"the unit has failed before":     {"0", "1", nameState{}, nameState{}, 1, "", ""},
		"Plymouth still runs":            {"1", "1", nameState{ending: true}, nameState{ending: true}, 0, "", ""},
		"the unit came after Plymouth":   {"0", "1", nameState{ending: true}, nameState{ending: true}, 1, "", ""},
		"Plymouth has ended":             {"1", "1", nameState{loose: true}, nameState{}, 1, "", ""},
		"a site was there first":         {"0", "0", nameState{stranger: stranger}, nameState{stranger: stranger}, 0, api.UnguardedName, stranger},
		"it does not work":               {"0", "0", nameState{}, nameState{}, 1, api.UnguardedStart, "cannot keep sites from hearing"},
		"what was left still takes it":   {"1", "1", nameState{loose: true}, nameState{loose: true}, 1, api.UnguardedStart, "cannot keep sites from hearing"},
		"another process of root has it": {"0", "0", nameState{}, nameState{}, 1, api.UnguardedStart, guardUnit},
		"a site was faster":              {"0", "0", nameState{}, nameState{stranger: stranger}, 1, api.UnguardedName, stranger},
	} {
		s := guardedServer(t, tt.kept)
		restarts := onRestart(s, func(int) { s.shown[guardUnit] = "NFileDescriptorStore=" + tt.after + "\n" })
		s.nameLook = func() (nameState, error) {
			if *restarts == 0 {
				return tt.now, nil
			}
			return tt.then, nil
		}
		got, soon, err := s.keepNames(t.Context())
		if soon != (tt.then.ending || tt.then.stranger != "") {
			t.Errorf("%s: it looks again soon: %v", name, soon)
		}
		if err != nil || *restarts != tt.restarts || (len(got) > 0) != (tt.about != "") {
			t.Errorf("%s: %v, %v, %d restarts", name, got, err, *restarts)
			continue
		}
		if len(got) > 0 && (got[0].About != tt.about || !strings.Contains(got[0].What, tt.want)) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// What was so at the start counts until the next one, also if somebody has started the unit since.
func TestTheStartIsRemembered(t *testing.T) {
	s := guardedServer(t, "1")
	if got, err := s.atTheStart(t.Context()); err != nil || len(got) > 0 {
		t.Errorf("%v, %v", got, err)
	}
	if err := os.Remove(s.at(guardRecord)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second time there is a record
		if got, err := s.atTheStart(t.Context()); err != nil || len(got) != 1 || got[0].About != api.UnguardedStart || !strings.Contains(got[0].What, unitMissed) {
			t.Errorf("the unit has not run: %v, %v", got, err)
		}
	}
	if err := s.recordStart(nil, nil); err != nil || !strings.HasSuffix(s.read(guardRecord), unitMissed+"\n") {
		t.Errorf("a later run of the unit has changed it: %v, %q", err, s.read(guardRecord))
	}

	s = guardedServer(t, "1")
	os.Remove(s.at(guardRecord))
	if err := s.recordStart([]string{"sites can open ports: load:\nno", "more"}, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := s.atTheStart(t.Context()); err != nil || len(got) != 2 || got[0].What != "when the server started, sites can open ports: load: no" {
		t.Errorf("%v, %v", got, err)
	}
	// A soft reboot keeps the file, and starts all sites again. It ends the agent.
	reboot := func(count int) { s.softReboots, s.networkStart, s.guardUnsaid = count, "", false }
	reboot(1)
	if got, err := s.atTheStart(t.Context()); err != nil || len(got) > 0 {
		t.Errorf("after a soft reboot: %v, %v", got, err)
	}
	// What an agent writes is about the start at which it has done so.
	os.Remove(s.at(guardRecord))
	for _, count := range []int{1, 1, 2} {
		reboot(count)
		if got, err := s.atTheStart(t.Context()); err != nil || len(got) != map[int]int{1: 1}[count] {
			t.Errorf("after soft reboot %d: %v, %v", count, got, err)
		}
	}
	// Without an answer, the unit must not be the first one to write that nothing was missing.
	os.Remove(s.at(guardRecord))
	reboot(0)
	s.fail[systemctl+" show --property=SoftRebootsCount"] = "no answer"
	if got, err := s.atTheStart(t.Context()); err == nil {
		t.Errorf("nobody knows which start this is: %v", got)
	}
	clear(s.fail)
	if err := s.recordStart(nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := s.atTheStart(t.Context()); err != nil || len(got) != 1 {
		t.Errorf("once systemd answers: %v, %v", got, err)
	}
	reboot(1)
	if got, err := s.atTheStart(t.Context()); err != nil || len(got) > 0 {
		t.Errorf("after a soft reboot once it was known: %v, %v", got, err)
	}
	// If the server starts softly before systemd has answered, the next agent cannot know which start the record is about.
	noAnswer := func(count int) {
		t.Helper()
		os.Remove(s.at(guardRecord))
		reboot(count)
		s.fail[systemctl+" show --property=SoftRebootsCount"] = "no answer"
		if got, err := s.atTheStart(t.Context()); err == nil {
			t.Errorf("nobody knows which start this is: %v", got)
		}
		clear(s.fail)
	}
	noAnswer(0)
	reboot(1)
	for range 2 {
		if got, err := s.atTheStart(t.Context()); err != nil || len(got) > 0 {
			t.Errorf("a record from before the soft reboot: %v, %v", got, err)
		}
	}
	// The agent that has written it knows that, also after a soft reboot.
	noAnswer(1)
	for range 2 {
		if got, err := s.atTheStart(t.Context()); err != nil || len(got) != 1 {
			t.Errorf("once systemd answers after a soft reboot: %v, %v", got, err)
		}
	}
	reboot(0)
	// Names that systemd did not take over were free from then on, whatever else was there.
	os.Remove(s.at(guardRecord))
	if err := s.recordStart(nil, errors.New("systemd did not answer")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.atTheStart(t.Context()); err != nil || len(got) != 1 || !strings.Contains(got[0].What, "systemd did not answer") {
		t.Errorf("%v, %v", got, err)
	}
	// An update that brings the unit is not the start of the server.
	os.Remove(s.at(guardRecord))
	s.write(api.SocketPath, "")
	if err := s.recordStart([]string{"something"}, errors.New("systemd did not answer")); err != nil || s.read(guardRecord) != "" {
		t.Errorf("%v, %q", err, s.read(guardRecord))
	}
}

func TestTheAgentGoesOnLookingAtTheGuards(t *testing.T) {
	every, soon := guardEvery, guardSoon
	guardEvery = time.Millisecond
	defer func() { guardEvery, guardSoon = every, soon }()
	said := func(s *server, want ...string) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s.KeepGuards(ctx); close(done) }()
		all := func() bool {
			got := s.machine().Unguarded
			return len(got) == len(want) && !slices.ContainsFunc(want, func(w string) bool {
				return !slices.ContainsFunc(got, func(one api.Unguarded) bool { return strings.Contains(one.What, w) })
			})
		}
		for deadline := time.Now().Add(10 * time.Second); !all() && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		}
		if !all() {
			t.Errorf("want %q, got %+v", want, s.machine().Unguarded)
		}
		cancel()
		<-done
	}
	// It looks again at the kernel and at the names, and what is solved is gone.
	s := guardedServer(t, "0")
	guarded := 0
	s.guard = func(func() []int) (sparedPeople, error) {
		if guarded++; guarded < 5 {
			return sparedPeople{}, errors.New("bind4: no")
		}
		return sparedPeople{}, nil
	}
	s.GuardSites()
	onRestart(s, func(n int) {
		if n > 3 {
			s.shown[guardUnit] = "NFileDescriptorStore=1\n"
		}
	})
	said(s)
	if guarded < 5 {
		t.Errorf("it has looked %d times", guarded)
	}
	// The unit was cut off before it could write anything down. That the agent has it run again changes nothing about
	// the start.
	s = guardedServer(t, "0")
	os.Remove(s.at(guardRecord))
	s.write(api.SocketPath, "")
	onRestart(s, func(int) {
		s.shown[guardUnit] = "NFileDescriptorStore=1\n"
		if err := s.recordStart(nil, nil); err != nil { // what the unit does
			t.Error(err)
		}
	})
	said(s, unitMissed)
	// It does not wait that long while Plymouth ends.
	guardEvery, guardSoon = time.Hour, time.Millisecond
	s = guardedServer(t, "1")
	var looks atomic.Int32
	s.nameLook = func() (nameState, error) { return nameState{ending: looks.Add(1) < 5}, nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.KeepGuards(ctx); close(done) }()
	for deadline := time.Now().Add(10 * time.Second); looks.Load() < 5 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	if <-done; looks.Load() != 5 {
		t.Errorf("%d looks", looks.Load())
	}
	guardEvery = time.Millisecond
	// Nothing is well that could not be asked.
	s = guardedServer(t, "what")
	said(s, "it is not known whether a site hears")
	s = guardedServer(t, "1")
	s.nameLook = func() (nameState, error) { return nameState{}, errors.New("no such file") }
	said(s, "it is not known whether a site hears")
	s = guardedServer(t, "1")
	os.Remove(s.at(guardRecord))
	if err := os.Mkdir(s.at(guardRecord), 0o755); err != nil {
		t.Fatal(err)
	}
	said(s, "it is not known whether "+guardUnit)
	// The agent of a test has no package around it.
	said(newServer(t))
}
