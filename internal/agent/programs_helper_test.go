package agent

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// programFake is the part of a server that is about programs that run all the time. What it does was tried
// with systemd 257.
type programFake struct {
	busy   map[string]bool   // units whose program goes on for ever after it was asked to end
	next   map[string]string // units that were asked to end and have not: "start" or "stop" is what comes then
	ran    map[string]string // what a unit was started with: its command, and PHP
	starts map[string]int
	cut    map[string]int // how often a program was killed while it was at work

	// patient: somebody may wait for the end of a program, because the signal that ends it has failed.
	patient bool
}

func (f programFake) clone() programFake {
	return programFake{busy: maps.Clone(f.busy), next: maps.Clone(f.next), ran: maps.Clone(f.ran), starts: maps.Clone(f.starts), cut: maps.Clone(f.cut)}
}

func newProgramFake() programFake {
	return programFake{busy: map[string]bool{}, next: map[string]string{}, ran: map[string]string{}, starts: map[string]int{}, cut: map[string]int{}}
}

// programPresent is what a program would be started with now.
func (s *server) programPresent(unit string) string {
	user, name, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(unit, "sp-program-"), ".service"), "-")
	command, err := os.ReadFile(s.at(programCommandPath(user, name)))
	if err != nil {
		return "nothing"
	}
	php, _ := os.Readlink(s.at(filepath.Join(siteBin(user), "php"))) // some tests have none
	return strings.TrimSpace(string(command)) + " with " + filepath.Base(php)
}

func (s *server) startProgram(unit string) {
	if there, _ := s.exists(filepath.Join(unitDir, unit)); !there {
		s.t.Errorf("%s is started and has no file", unit)
	}
	delete(s.states, unit)
	delete(s.programs.next, unit)
	s.running[unit] = true
	s.programs.ran[unit] = s.programPresent(unit)
	s.programs.starts[unit]++
}

// endProgram is what follows once a program has ended that was asked to.
func (s *server) endProgram(unit string) {
	next := s.programs.next[unit]
	delete(s.programs.next, unit)
	delete(s.states, unit)
	delete(s.running, unit)
	delete(s.programs.ran, unit)
	if next == "start" {
		s.startProgram(unit)
	}
}

// finishes has a program end that was busy when it was asked to.
func (s *server) finishes(unit string) {
	s.t.Helper()
	delete(s.programs.busy, unit)
	if s.programs.next[unit] == "" {
		s.t.Errorf("%s was not asked to end", unit)
		return
	}
	s.endProgram(unit)
}

// programCall does what systemctl does for programs.
func (s *server) programCall(verb string, flags, units []string) {
	waits := !slices.Contains(flags, "--no-block")
	if (verb == "stop" || strings.HasSuffix(verb, "restart")) && !slices.Contains(flags, "--job-mode=ignore-dependencies") {
		s.t.Errorf("%s of %q: MariaDB would have to wait for them", verb, units)
	}
	for _, unit := range units {
		running, finishing := s.running[unit] && s.programs.next[unit] == "", s.programs.next[unit] != ""
		ask := func(next string) {
			if s.programs.next[unit] = next; !s.programs.busy[unit] {
				s.endProgram(unit)
				return
			}
			s.states[unit] = "deactivating stop"
			switch {
			case waits && s.programs.patient:
				s.finishes(unit)
			case waits:
				s.t.Errorf("somebody waits until %s has finished its work", unit)
			}
		}
		switch verb {
		case "start":
			switch {
			case finishing:
				s.programs.next[unit] = "start"
			case !running:
				s.startProgram(unit)
			}
		case "restart", "try-restart":
			switch {
			case finishing && verb == "try-restart": // systemd leaves what it was about to do
			case running || finishing:
				ask("start")
			case verb == "restart":
				s.startProgram(unit)
			}
		case "stop":
			if running || finishing {
				ask("stop")
			} else {
				delete(s.states, unit)
			}
		case "kill":
			if !slices.Contains(flags, "--signal=KILL") {
				s.t.Errorf("%s gets another signal: %q", unit, flags)
			}
			if s.programs.busy[unit] && (running || finishing) {
				s.programs.cut[unit]++
			}
			delete(s.programs.busy, unit)
			switch {
			case finishing:
				s.endProgram(unit)
			case running: // systemd starts it again
				s.startProgram(unit)
			}
		}
	}
}

// bootPrograms is what systemd does with them when the server starts.
func (s *server) bootPrograms() {
	paths, err := filepath.Glob(s.at(programUnitPath("*", "*")))
	s.mustDo(err)
	for unit := range s.running {
		if ofProgram(unit) {
			delete(s.running, unit)
			delete(s.states, unit)
		}
	}
	s.programs = newProgramFake()
	for _, path := range paths {
		if unit := filepath.Base(path); s.enabled[unit] {
			s.startProgram(unit)
		}
	}
}

func programNamed(t *testing.T, name string) ident.ProgramName {
	t.Helper()
	n, err := ident.ParseProgramName(name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// aProgram is one to ask for: "queue 10 php artisan queue:work", with "off" in front of the number if it is
// switched off, and before that "apart" if new code is nothing for it.
func aProgram(t *testing.T, text string) api.Program {
	t.Helper()
	name, rest, _ := strings.Cut(text, " ")
	rest, apart := strings.CutPrefix(rest, "apart ")
	rest, off := strings.CutPrefix(rest, "off ")
	number, command, _ := strings.Cut(rest, " ")
	minutes, err := strconv.Atoi(number)
	if err != nil {
		t.Fatal(err)
	}
	return api.Program{Name: programNamed(t, name), Command: command, StopMinutes: minutes, Enabled: !off, Apart: apart}
}

func programsApply(t *testing.T, spec api.SiteSpec, programs []string, remove ...string) api.ProgramsApply {
	t.Helper()
	req := api.ProgramsApply{Site: spec.Domain, User: spec.User, Remove: []ident.ProgramName{}}
	for _, text := range programs {
		req.Programs = append(req.Programs, aProgram(t, text))
	}
	for _, name := range remove {
		req.Remove = append(req.Remove, programNamed(t, name))
	}
	return req
}

func (s *server) setsPrograms(spec api.SiteSpec, programs []string, remove ...string) error {
	s.t.Helper()
	_, err := s.applyPrograms(s.t.Context(), programsApply(s.t, spec, programs, remove...), quiet)
	return err
}

func (s *server) mustSetPrograms(spec api.SiteSpec, programs []string, remove ...string) {
	s.t.Helper()
	if err := s.setsPrograms(spec, programs, remove...); err != nil {
		s.t.Fatal(err)
	}
}

func unitOfProgram(spec api.SiteSpec, name string) string {
	return programUnit(spec.User.String(), name)
}

// programsOf says what runs of a site: "NAME: COMMAND with PHP", and "finishing" for what was asked to end.
func (s *server) programsOf(spec api.SiteSpec) string {
	s.t.Helper()
	var all []string
	for unit, ran := range s.programs.ran {
		name, ok := strings.CutPrefix(unit, "sp-program-"+spec.User.String()+"-")
		if !ok {
			continue
		}
		text := strings.TrimSuffix(name, ".service") + ": " + ran
		if next := s.programs.next[unit]; next != "" {
			text += ", finishing, then " + next
		}
		all = append(all, text)
	}
	slices.Sort(all)
	return strings.Join(all, "; ")
}

// leftOfPrograms returns every file and unit that has something to do with the programs of a site.
func (s *server) leftOfPrograms(spec api.SiteSpec) (left []string) {
	user := spec.User.String()
	for _, pattern := range []string{programRecords(user), programRecords(user) + "/*", programUnitPath(user, "*"), programLog(spec.Domain, "*") + "*", programPause(spec.Domain, "*"), programSays(spec.Domain, "*"), markerPath(reloadMarker(user)), markerPath(programMarker(user, "*")), markerPath(sitePrograms(user)), programEndsDir + "/*" + user + "*"} {
		paths, err := filepath.Glob(s.at(pattern))
		s.mustDo(err)
		for _, path := range paths {
			left = append(left, strings.TrimPrefix(path, s.root))
		}
	}
	for _, units := range []map[string]bool{s.running, s.enabled} {
		for unit, on := range units {
			if on && strings.HasPrefix(unit, "sp-program-"+user+"-") {
				left = append(left, unit)
			}
		}
	}
	return left
}

// programSite is a server with a site that has these programs.
func programSite(t *testing.T, programs ...string) (*server, api.SiteSpec) {
	t.Helper()
	s := newServer(t)
	s.running[nginxService] = true
	spec := phpSite(t, "a.test")
	s.apply(spec)
	if len(programs) > 0 {
		s.mustSetPrograms(spec, programs)
	}
	s.reset()
	return s, spec
}

// noTurnAfter returns the context of somebody who gives up waiting: once a program with this in its command
// line runs, something else changes the server for a while. This belongs into a bubble: on a computer that is busy,
// the while could be over before it has given up.
func (s *server) noTurnAfter(line string) context.Context {
	ctx, cancel := context.WithCancel(s.t.Context())
	s.t.Cleanup(cancel)
	s.before = func(l string) {
		if !strings.Contains(l, line) {
			return
		}
		s.before = nil
		release, err := s.acquire(context.Background(), changeLock)
		if err != nil {
			s.t.Error(err)
			return
		}
		time.AfterFunc(100*time.Millisecond, func() {
			cancel()
			time.Sleep(100 * time.Millisecond)
			release()
		})
	}
	return ctx
}
