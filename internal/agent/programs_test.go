package agent

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

const (
	queueWorker = "queue 10 php current/artisan queue:work"
	horizon     = "horizon 180 php current/artisan horizon"
)

func TestProgramGolden(t *testing.T) {
	spec := phpSite(t, "general.test")
	program := aProgram(t, "queue 25 php current/artisan queue:work --max-time=3600")
	unit := programUnitFile(spec, program)
	golden(t, "program.service", unit.data)
	command := programCommandFile(spec, 20001, program)
	if string(command.data) != program.Command+"\n" || command.mode != 0o640 || command.uid != 0 || command.gid != 20001 {
		t.Errorf("%s is %q, %o %d:%d, want one that only root writes and the site reads", command.path, command.data, command.mode, command.uid, command.gid)
	}
	if strings.Contains(string(unit.data), "artisan") {
		t.Error("the command is in the unit, which everybody can read")
	}
	// The sandbox is that of the cron jobs, line by line.
	jobs, _, err := cronFiles(spec, 20001, []api.CronJob{cronJob(t, 1, "@daily", "x", true)})
	if err != nil {
		t.Fatal(err)
	}
	cron := string(jobs[len(jobs)-1].data)
	_, sandbox, ok := strings.Cut(cron, "IgnoreSIGPIPE=no\n")
	if _, its, _ := strings.Cut(string(unit.data), "IgnoreSIGPIPE=no\n"); !ok || !strings.HasPrefix(its, sandbox) || len(sandbox) < 1000 {
		t.Error("a program is in another sandbox than a cron job")
	}
	for _, f := range programScripts() {
		if f.uid != 0 || f.gid != 0 || f.mode.Perm()&0o022 != 0 || !fromTemplate(f.path) {
			t.Errorf("%s is %o %d:%d", f.path, f.mode, f.uid, f.gid)
		}
	}
	if fromTemplate(command.path) || fromTemplate(programRecordPath("sp_a", "queue")) || !fromTemplate(unit.path) {
		t.Error("the panel takes the wrong files for its templates")
	}
	// The numbers that the scripts have as well.
	end := string(programEndScript)
	if !strings.Contains(end, fmt.Sprintf("down=$((now + %d * 60))", api.ShutdownMinutes)) || !strings.Contains(end, fmt.Sprintf("soon=$((now + %d))", int(api.ProgramGrace.Seconds()))) || !strings.Contains(end, fmt.Sprintf("-ge %d ]", programHealthy.Microseconds())) || !strings.Contains(end, "/run/simple-panel-programs/$unit") || !strings.Contains(string(programRunScript), programDir+"/$user/$1.command") {
		t.Error("the scripts have other numbers or places")
	}
}

func TestProgramsApply(t *testing.T) {
	s, spec := programSite(t)
	s.mustSetPrograms(spec, []string{queueWorker, "horizon off 180 php current/artisan horizon"})
	if got := s.programsOf(spec); got != "queue: php current/artisan queue:work with php8.3" {
		t.Errorf("runs %q", got)
	}
	if !s.enabled[unitOfProgram(spec, "queue")] || s.enabled[unitOfProgram(spec, "horizon")] {
		t.Errorf("starts with the server: %v", s.enabled)
	}
	for _, name := range []string{"queue", "horizon"} {
		for _, path := range []string{programLog(spec.Domain, name), programLog(spec.Domain, name) + ".1"} {
			if info, err := os.Stat(s.at(path)); err != nil || info.Mode().Perm() != phpLogMode {
				t.Errorf("%s: %v, %v", path, info, err)
			}
		}
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}

	// Again, nothing happens.
	s.reset()
	s.mustSetPrograms(spec, []string{queueWorker, "horizon off 180 php current/artisan horizon"})
	if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "start") || strings.Contains(lines, "stop") || strings.Contains(lines, "able ") {
		t.Errorf("a repetition does\n%s", lines)
	}
	// Another time to finish counts without a restart.
	s.mustSetPrograms(spec, []string{"queue 20 php current/artisan queue:work"})
	if n := s.programs.starts[unitOfProgram(spec, "queue")]; n != 1 || !strings.Contains(s.read(programUnitPath(spec.User.String(), "queue")), " stop %n 20\n") {
		t.Errorf("%d starts for another time", n)
	}
	// Another command does not.
	s.write(filepath.Join(programEndsDir, unitOfProgram(spec, "queue")), "crashes=7\nquick=7\nat=1\nhow=1\nstatus=1\n")
	s.mustSetPrograms(spec, []string{"queue 20 php other"})
	if got := s.programsOf(spec); got != "queue: php other with php8.3" || s.readEnds(unitOfProgram(spec, "queue")).crashes != 0 {
		t.Errorf("runs %q", got)
	}
	// What the request does not name stays, and is said.
	var said []string
	if _, err := s.applyPrograms(t.Context(), programsApply(t, spec, nil), func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "The program horizon stays as it is") || !strings.Contains(text, "The program queue stays as it is") {
		t.Errorf("said %q", said)
	}
	// Switched off and on again.
	s.mustSetPrograms(spec, []string{"queue off 20 php other"})
	if got := s.programsOf(spec); got != "" || s.enabled[unitOfProgram(spec, "queue")] {
		t.Errorf("runs %q", got)
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
	s.mustSetPrograms(spec, []string{"queue 20 php other"})
	if got := s.programsOf(spec); got != "queue: php other with php8.3" {
		t.Errorf("runs %q", got)
	}
}

// Whoever adds a program has not seen one of the server with the same name.
func TestANewProgramTakesNoPlace(t *testing.T) {
	s, spec := programSite(t, queueWorker)
	before := s.snapshot()
	req := programsApply(t, spec, []string{"queue 10 php other", "bot 10 php bot"})
	req.New = []ident.ProgramName{programNamed(t, "queue")}
	_, err := s.applyPrograms(t.Context(), req, quiet)
	wantError(t, err, rpc.CodeConflict, "the server has the program queue of a.test already, which the panel did not know. Nothing was changed.")
	if !maps.Equal(before, s.snapshot()) {
		t.Error("something was changed")
	}
	req.New = []ident.ProgramName{programNamed(t, "bot")}
	if _, err := s.applyPrograms(t.Context(), req, quiet); err != nil {
		t.Fatal(err)
	}
	if got := s.programsOf(spec); got != "bot: php bot with php8.3; queue: php other with php8.3" {
		t.Errorf("runs %q", got)
	}
}

// A program that is at work decides when that is done. Whatever is asked for meanwhile, it starts once after
// that, with what is wanted then.
func TestAProgramAtWorkIsLeftAlone(t *testing.T) {
	s, spec := programSite(t, "queue 10 one")
	unit := unitOfProgram(spec, "queue")
	busy := func(want string) {
		t.Helper()
		if got := s.programsOf(spec); got != want {
			t.Errorf("runs %q, want %q", got, want)
		}
		if s.programs.cut[unit] > 0 {
			t.Fatal("its work was cut off")
		}
	}
	s.programs.busy[unit] = true
	s.mustSetPrograms(spec, []string{"queue 10 two"})
	busy("queue: one with php8.3, finishing, then start")
	s.mustSetPrograms(spec, []string{"queue 10 three"})
	if _, err := s.restartProgram(t.Context(), api.ProgramRef{Site: spec.Domain, Name: programNamed(t, "queue")}, quiet); err != nil {
		t.Fatal(err)
	}
	spec.PHP.Version, _ = ident.ParsePHPVersion("8.5")
	s.apply(spec)
	busy("queue: one with php8.3, finishing, then start")
	s.finishes(unit)
	busy("queue: three with php8.5")
	if n := s.programs.starts[unit]; n != 2 {
		t.Errorf("it was started %d times", n)
	}

	// The site is disabled, and enabled again before it has ended. A disabled site may be one that somebody
	// has taken over, so its programs have half a minute, also those that were finishing before.
	hurried := func() bool { ok, _ := s.exists(hurryPath(unit)); return ok }
	disable := func() {
		t.Helper()
		var said []string
		spec.Enabled = false
		if _, err := s.applyCertified(t.Context(), spec, func(line string) { said = append(said, line) }); err != nil {
			t.Fatal(err)
		}
		if !hurried() || !strings.Contains(strings.Join(said, "\n"), "The programs of the site have 30 seconds to finish") {
			t.Errorf("in a hurry: %v, said %q", hurried(), said)
		}
	}
	if hurried() {
		t.Error("a program is in a hurry whose site is not disabled")
	}
	s.programs.busy[unit] = true
	if _, err := s.restartProgram(t.Context(), api.ProgramRef{Site: spec.Domain, Name: programNamed(t, "queue")}, quiet); err != nil {
		t.Fatal(err)
	}
	disable()
	busy("queue: three with php8.5, finishing, then stop")
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
	spec.Enabled = true
	s.apply(spec)
	busy("queue: three with php8.5, finishing, then start")
	if hurried() {
		t.Error("in an enabled site it is still in a hurry")
	}
	disable()
	s.finishes(unit)
	busy("")
	spec.Enabled = true
	s.apply(spec)
	busy("queue: three with php8.5")
	// Disabled while a restart was asked for.
	s.programs.busy[unit] = true
	s.mustSetPrograms(spec, []string{"queue 10 four"})
	s.mustSetPrograms(spec, []string{"queue off 10 four"})
	if hurried() {
		t.Error("a program that is switched off by itself does not keep its time")
	}
	s.finishes(unit)
	busy("")
}

func TestAnotherPHPForPrograms(t *testing.T) {
	s, spec := programSite(t, queueWorker, "horizon off 180 php current/artisan horizon")
	spec.PHP.MaxChildren++
	s.apply(spec)
	if n := s.programs.starts[unitOfProgram(spec, "queue")]; n != 1 {
		t.Errorf("another setting of PHP-FPM starts it again: %d", n)
	}
	spec.PHP.Version, _ = ident.ParsePHPVersion("8.5")
	s.apply(spec)
	if got := s.programsOf(spec); got != "queue: php current/artisan queue:work with php8.5" {
		t.Errorf("runs %q", got)
	}
}

func TestProgramRequestsThatAreRefused(t *testing.T) {
	s, spec := programSite(t, "one 10 x")
	var eleven []string
	for i := range api.MaxPrograms + 1 {
		eleven = append(eleven, fmt.Sprintf("p%d 10 x", i))
	}
	for name, tt := range map[string]struct {
		change func(req *api.ProgramsApply)
		code   string
		want   string
	}{
		"another user":                      {func(req *api.ProgramsApply) { req.User = phpSite(t, "b.test").User }, rpc.CodeInvalid, "the user of a.test must be"},
		"no list":                           {func(req *api.ProgramsApply) { req.Remove = nil }, rpc.CodeInvalid, "it is missing which programs are to go"},
		"twice":                             {func(req *api.ProgramsApply) { req.Programs = append(req.Programs, req.Programs[0]) }, rpc.CodeInvalid, "the program queue is given twice"},
		"goes and stays":                    {func(req *api.ProgramsApply) { req.Remove = append(req.Remove, req.Programs[0].Name) }, rpc.CodeInvalid, "is to go and to stay"},
		"two lines":                         {func(req *api.ProgramsApply) { req.Programs[0].Command = "x\ny" }, rpc.CodeInvalid, "use one line"},
		"no command":                        {func(req *api.ProgramsApply) { req.Programs[0].Command = " " }, rpc.CodeInvalid, "it is empty"},
		"no time":                           {func(req *api.ProgramsApply) { req.Programs[0].StopMinutes = 0 }, rpc.CodeInvalid, "must be from 1 to 180 minutes"},
		"too long":                          {func(req *api.ProgramsApply) { req.Programs[0].StopMinutes = 181 }, rpc.CodeInvalid, "must be from 1 to 180 minutes"},
		"too many":                          {func(req *api.ProgramsApply) { req.Programs = programsApply(t, spec, eleven).Programs }, rpc.CodeInvalid, "at most 10 programs"},
		"too many with those of the server": {func(req *api.ProgramsApply) { req.Programs = programsApply(t, spec, eleven[1:]).Programs }, rpc.CodeConflict, "and the server has 1 program besides"},
		"one is new that is not named":      {func(req *api.ProgramsApply) { req.New = []ident.ProgramName{programNamed(t, "bot")} }, rpc.CodeInvalid, "not among the programs"},
		"no site":                           {func(req *api.ProgramsApply) { req.Site, req.User = domain(t, "b.test"), phpSite(t, "b.test").User }, rpc.CodeConflict, "there is no site b.test"},
	} {
		req := programsApply(t, spec, []string{queueWorker})
		tt.change(&req)
		before := s.snapshot()
		_, err := s.applyPrograms(t.Context(), req, quiet)
		if wantError(t, err, tt.code, tt.want); t.Failed() {
			t.Fatal(name)
		}
		if after := s.snapshot(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("%s: something was changed", name)
		}
	}
	static := staticSite(t, "static.test")
	s.apply(static)
	wantError(t, s.setsPrograms(static, []string{queueWorker}), rpc.CodeConflict, "only a site with PHP can have programs")
	// And a site with some cannot become one without PHP.
	_, err := s.applyCertified(t.Context(), staticSite(t, "a.test"), quiet)
	wantError(t, err, rpc.CodeConflict, "a.test has programs, which only a site with PHP can have")
	s.mustSetPrograms(spec, nil, "one")
	s.apply(staticSite(t, "a.test"))
	if err := s.setsPrograms(staticSite(t, "a.test"), nil, "one"); err != nil {
		t.Errorf("there is nothing to remove, and that is an error: %v", err)
	}
}

func TestARemovedProgramIsGone(t *testing.T) {
	s, spec := programSite(t, queueWorker, "other 10 y")
	s.mustSetPrograms(spec, []string{"other 10 y"}, "queue")
	for _, left := range s.leftOfPrograms(spec) {
		if strings.Contains(left, "queue") {
			t.Errorf("%s is left", left)
		}
	}
	if got := s.programsOf(spec); got != "other: y with php8.3" {
		t.Errorf("runs %q", got)
	}
	s.mustSetPrograms(spec, nil, "other")
	if left := s.leftOfPrograms(spec); len(left) > 0 {
		t.Errorf("%q is left", left)
	}
}

// How long a program works after it was asked to end, the site decides. A program that goes has half a
// minute, for which nobody on the server waits, and is then killed.
func TestNobodyWaitsForAProgramWithTheLockOfTheServer(t *testing.T) {
	const most = 100 * time.Millisecond
	for name, tt := range map[string]struct {
		do   func(s *server, spec api.SiteSpec) error
		cut  bool // it is killed in the end
		runs string
	}{
		"a removal": {func(s *server, spec api.SiteSpec) error { return s.setsPrograms(spec, nil, "queue") }, true, ""},
		"a deletion": {func(s *server, spec api.SiteSpec) error {
			return s.DeleteSite(s.t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet)
		}, true, ""},
		"a restore": {func(s *server, spec api.SiteSpec) error {
			return s.Restore(s.t.Context(), RestoreOptions{Site: spec.Domain, WithoutBackup: true}, quiet)
		}, true, "queue: x with php8.3"},
		"a change": {func(s *server, spec api.SiteSpec) error { return s.setsPrograms(spec, []string{"queue 180 y"}) }, false, "queue: x with php8.3, finishing, then start"},
		"another PHP": {func(s *server, spec api.SiteSpec) error {
			spec.PHP.Version, _ = ident.ParsePHPVersion("8.5")
			_, err := s.applyCertified(s.t.Context(), spec, quiet)
			return err
		}, false, "queue: x with php8.3, finishing, then start"},
		"a restart": {func(s *server, spec api.SiteSpec) error {
			_, err := exclusively(s.Agent, s.restartProgram)(s.t.Context(), api.ProgramRef{Site: spec.Domain, Name: programNamed(s.t, "queue")}, quiet)
			return err
		}, false, "queue: x with php8.3, finishing, then start"},
	} {
		inBubble(t, name, func(t *testing.T) {
			s, _, _ := backupServer(t)
			spec := phpSite(t, "a.test")
			s.mustSetPrograms(spec, []string{"queue 180 x"})
			s.backUp(t)
			unit := unitOfProgram(spec, "queue")
			s.programs.busy[unit] = true
			began := time.Now()
			var err error
			worst := s.worstWait(func() { err = tt.do(s, spec) })
			took := time.Since(began)
			if err != nil {
				t.Fatal(err)
			}
			if worst > most {
				t.Errorf("others wait for %s", worst)
			}
			if cut := s.programs.cut[unit] > 0; cut != tt.cut || tt.cut && (took < programGrace || took > programGrace+5*time.Second) || !tt.cut && took > time.Second {
				t.Errorf("its work was cut off: %v, after %s", cut, took)
			}
			if got := s.programsOf(spec); got != tt.runs {
				t.Errorf("runs %q, want %q", got, tt.runs)
			}
		})
	}
	// One that ends within that time keeps nobody waiting for the rest of it.
	inBubble(t, "one that ends", func(t *testing.T) {
		s, spec := programSite(t, "queue 180 x")
		unit := unitOfProgram(spec, "queue")
		s.programs.busy[unit] = true
		began := time.Now()
		s.before = func(string) {
			if s.programs.busy[unit] && time.Since(began) >= 7*time.Second {
				s.finishes(unit)
			}
		}
		s.mustSetPrograms(spec, nil, "queue")
		if took := time.Since(began); took < 7*time.Second || took > 8*time.Second || s.programs.cut[unit] > 0 {
			t.Errorf("after %s, cut off %d times", took, s.programs.cut[unit])
		}
	})
}

// The agent can be killed at every moment, and the power can fail. What was asked for is there after the
// next attempt, or after somebody has applied the site, or once the agent has looked at its files.
func TestAChangeOfProgramsSurvivesACrash(t *testing.T) {
	s, r, m := backupServer(t)
	s.write(SetupPath, `{"Finished": true}`)
	s.running[nginxService] = true
	spec := phpSite(t, "a.test")
	s.mustSetPrograms(spec, []string{"queue 10 old", "goes 10 x", "stays 10 y"})
	var points crashes
	points.watch(t, s, r, m)
	const want = "new: z with php8.3; queue: new with php8.3; stays: y with php8.3"
	change := func(s *server) error {
		return s.setsPrograms(spec, []string{"queue 10 new", "stays 10 y", "new 10 z"}, "goes")
	}
	if err := change(s); err != nil || s.programsOf(spec) != want {
		t.Fatalf("%v, runs %q", err, s.programsOf(spec))
	}
	if len(points) < 15 {
		t.Errorf("only %d programs", len(points))
	}
	for _, point := range points {
		for _, power := range []bool{false, true} {
			for what, again := range map[string]func(s *server) error{
				"it is asked for again": change,
				"the site is applied":   func(s *server) error { _, err := s.applyCertified(t.Context(), spec, quiet); return err },
				"the files are renewed": func(s *server) error { return s.renewSite(gently(t.Context()), spec.Domain) },
			} {
				s, _, _ := point.start(t)
				if power {
					s.bootPrograms()
					if record, err := s.loadProgramRecord(spec.User.String(), "goes"); err != nil || record != nil && record.Gone && s.running[unitOfProgram(spec, "goes")] && !strings.HasSuffix(point.line, " disable "+unitOfProgram(spec, "goes")) {
						t.Errorf("before %q: a program that was deleted starts with the server (%v)", point.line, err)
					}
				}
				if err := again(s); err != nil {
					t.Errorf("before %q, then %s: %v", point.line, what, err)
				}
				if got := s.programsOf(spec); what == "it is asked for again" && got != want {
					t.Errorf("before %q, power %v, then %s: runs %q", point.line, power, what, got)
				}
				// Whatever is wanted now, it runs.
				programs, gone, err := s.loadPrograms(spec.User.String())
				if err != nil || len(gone) > 0 {
					t.Errorf("before %q, then %s: %q is half gone, %v", point.line, what, gone, err)
				}
				for _, program := range programs {
					if ran := s.programs.ran[unitOfProgram(spec, program.Name.String())]; ran != program.Command+" with php8.3" {
						t.Errorf("before %q, power %v, then %s: %s is wanted, and %q runs", point.line, power, what, program.Name, ran)
					}
				}
				if state := s.status(spec); len(state.Drift) > 0 {
					t.Errorf("before %q, power %v, then %s: drift %q", point.line, power, what, state.Drift)
				}
			}
		}
	}
}

// An update of the panel restarts no program, whatever it changes.
func TestTheRenewalRestartsNoProgram(t *testing.T) {
	s, spec := programSite(t, queueWorker)
	s.write(SetupPath, `{"Finished": true}`)
	unit := programUnitPath(spec.User.String(), "queue")
	want := s.read(unit)
	for _, path := range []string{unit, programScript, programEnd} {
		s.outdate(path)
	}
	s.reset()
	if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil {
		t.Fatal(err)
	}
	if s.read(unit) != want || s.read(programScript) != string(programRunScript) || s.read(programEnd) != string(programEndScript) || !strings.Contains(strings.Join(s.lines(), "\n"), "daemon-reload") {
		t.Error("the files are not those of this version, or systemd does not know that")
	}
	if n := s.programs.starts[unitOfProgram(spec, "queue")]; n != 1 {
		t.Errorf("it was started %d times", n)
	}
	// What somebody has changed by hand stays until the site is applied.
	s.write(unit, want+"# mine\n")
	if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil || !strings.HasSuffix(s.read(unit), "# mine\n") {
		t.Errorf("%v: %s", err, s.read(unit))
	}
	if state := s.status(spec); !slices.Equal(state.ByHand, []string{unit}) {
		t.Errorf("changed by hand: %q", state.ByHand)
	}
	s.apply(spec)
	if s.read(unit) != want {
		t.Error("applying the site leaves the unit as it was")
	}
}

func TestDriftOfPrograms(t *testing.T) {
	for want, change := range map[string]func(s *server, spec api.SiteSpec){
		"sp-program-sp_a_test_52dcf5-queue.service is not running": func(s *server, spec api.SiteSpec) { delete(s.running, unitOfProgram(spec, "queue")) },
		"sp-program-sp_a_test_52dcf5-off.service should not run":   func(s *server, spec api.SiteSpec) { s.running[unitOfProgram(spec, "off")] = true },
		"/queue.command was changed":                               func(s *server, spec api.SiteSpec) { s.write(programCommandPath(spec.User.String(), "queue"), "rm\n") },
		"the last change of the program queue was interrupted": func(s *server, spec api.SiteSpec) {
			s.mustDo(s.mark(programMarker(spec.User.String(), "queue"), markApply))
		},
		"the deletion of the program half was interrupted": func(s *server, spec api.SiteSpec) { s.write(programUnitPath(spec.User.String(), "half"), "") },
	} {
		s, spec := programSite(t, queueWorker, "off off 10 x")
		change(s, spec)
		if state := s.status(spec); len(state.Drift) != 1 || !strings.Contains(state.Drift[0], want) {
			t.Errorf("%q, want %q", state.Drift, want)
		}
		s.apply(spec)
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("%s: after the site was applied: %q", want, state.Drift)
		}
	}
	// One that waits for its next start, or is broken, is as it should be.
	s, spec := programSite(t, queueWorker)
	s.states[unitOfProgram(spec, "queue")] = "activating auto-restart"
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
	s.reset()
	s.apply(spec)
	if n := s.programs.starts[unitOfProgram(spec, "queue")]; n != 1 {
		t.Errorf("it was started %d times", n)
	}
}

func TestTheProgramsOfADeletedSiteAreGone(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	s.mustSetPrograms(spec, []string{queueWorker, "off off 10 x"})
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if left := s.leftOfPrograms(spec); len(left) > 0 {
		t.Errorf("%q is left", left)
	}
	s.apply(spec)
	if status, err := s.programsStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet); err != nil || len(status.Programs) > 0 {
		t.Errorf("a new site with this name has %+v, %v", status, err)
	}
	// If it does not come to the deletion, they start again.
	s.mustSetPrograms(spec, []string{queueWorker})
	if err := s.DeleteSite(s.noTurnAfter("stop --no-block --job-mode=ignore-dependencies "+unitOfProgram(spec, "queue")), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err == nil {
		t.Error("the site was deleted while something else changes the server")
	}
	if got := s.programsOf(spec); got != "queue: php current/artisan queue:work with php8.3" || s.programs.starts[unitOfProgram(spec, "queue")] < 2 {
		t.Errorf("runs %q, %d starts", got, s.programs.starts[unitOfProgram(spec, "queue")])
	}
}

// Nothing of a program is there while the files and databases change, and after that it runs again, also if
// that has failed or was cut off.
func TestProgramsAndRestore(t *testing.T) {
	prepare := func(t *testing.T) (*server, *fakeRestic, *mariaServer, api.SiteSpec) {
		s, r, m := backupServer(t)
		spec := phpSite(t, "a.test")
		s.mustSetPrograms(spec, []string{"queue 10 x", "off off 10 y"})
		s.backUp(t)
		return s, r, m, spec
	}
	const runs = "queue: x with php8.3"
	for name, o := range map[string]RestoreOptions{"everything": {}, "the databases": {Databases: true}, "the files": {Files: true}} {
		s, _, _, spec := prepare(t)
		o.Site, o.WithoutBackup = spec.Domain, true
		looked := false
		s.before = func(line string) {
			j, err := s.loadJournal(spec.Domain)
			if err == nil && j != nil && j.Phase == phaseReplacing && (strings.Contains(line, "/sync ") || strings.Contains(line, "mariadb")) {
				if looked = true; s.programsOf(spec) != "" {
					t.Errorf("%s: %q runs before %.100q", name, s.programsOf(spec), line)
				}
			}
		}
		if err := s.Restore(t.Context(), o, quiet); err != nil {
			t.Fatal(err)
		}
		if got := s.programsOf(spec); got != runs || !looked {
			t.Errorf("%s: runs %q, looked %v", name, got, looked)
		}
	}

	o := RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}
	s, _, _, spec := prepare(t)
	s.failOnce, s.fail["restart "+fpmUnit(spec.User.String())] = true, "no"
	if err := s.Restore(t.Context(), o, quiet); err == nil || !strings.Contains(err.Error(), "The site is as it was before") {
		t.Fatalf("%v", err)
	}
	if got := s.programsOf(spec); got != runs {
		t.Errorf("after a failure: runs %q", got)
	}
	// It does not get its turn.
	s, _, _, spec = prepare(t)
	if err := s.Restore(s.noTurnAfter("stop --no-block --job-mode=ignore-dependencies "+unitOfProgram(spec, "queue")), o, quiet); err == nil {
		t.Error("the site was restored while something else changes the server")
	}
	if got := s.programsOf(spec); got != runs || s.programs.starts[unitOfProgram(spec, "queue")] != 2 {
		t.Errorf("after a restore that did not get its turn: runs %q, %d starts", got, s.programs.starts[unitOfProgram(spec, "queue")])
	}

	s, r, m, spec := prepare(t)
	// What the site itself can see.
	content := func(s *server, m *mariaServer) string {
		return fmt.Sprintf("%s %v %v", readOrNothing(s, "/var/www/a.test/public/index.html"), m.tables["shop"], m.definitions["shop"])
	}
	restored := content(s, m)
	s.write("/var/www/a.test/public/index.html", "two")
	m.tables["shop"]["orders"] = "two"
	before, halves := content(s, m), 0
	var points crashes
	points.watch(t, s, r, m)
	if err := s.Restore(t.Context(), o, quiet); err != nil || content(s, m) != restored || before == restored {
		t.Fatalf("%v: %s", err, content(s, m))
	}
	for _, point := range points {
		for _, power := range []bool{false, true} {
			s, _, m := point.start(t)
			if now := content(s, m); now != before && now != restored {
				halves++
				if power {
					s.bootPrograms()
				}
				if got := s.programsOf(spec); got != "" {
					t.Errorf("before %q, power %v: %q runs on a mixture", point.line, power, got)
				}
			} else if power {
				s.bootPrograms()
			}
			if err := s.finishRestores(t.Context()); err != nil {
				t.Errorf("before %q: %v", point.line, err)
			}
			if got := s.programsOf(spec); got != runs {
				t.Errorf("cut off before %q, power %v: runs %q", point.line, power, got)
			}
			if !s.enabled[unitOfProgram(spec, "queue")] {
				t.Errorf("cut off before %q, power %v: it does not start with the server", point.line, power)
			}
		}
	}
	if halves == 0 {
		t.Error("no point is in the middle, so this proves nothing")
	}
}

// Until the deletion has begun, the site goes on as before, and with it its programs. From then on none
// comes back.
func TestADeletionThatWasCutOffLeavesNoProgramOff(t *testing.T) {
	s, r, m := backupServer(t)
	s.running[nginxService] = true
	spec := phpSite(t, "a.test")
	s.mustSetPrograms(spec, []string{"queue 10 x"})
	unit := unitOfProgram(spec, "queue")
	var points crashes
	points.watch(t, s, r, m)
	if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	stopped, begun := 0, 0
	for _, point := range points {
		for _, power := range []bool{false, true} {
			s, _, m := point.start(t)
			if !power && !s.running[unit] {
				stopped++
			}
			if power {
				s.bootPrograms()
			}
			kind, err := s.unfinished("a.test")
			if err != nil {
				t.Fatal(err)
			}
			if kind == markDelete {
				begun++
				if _, there := m.tables["shop"]; !there && s.running[unit] {
					t.Errorf("before %q, power %v: it runs without its database", point.line, power)
				}
				if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil || len(s.leftOfPrograms(spec)) > 0 {
					t.Errorf("before %q, power %v, once more: %v, left %q", point.line, power, err, s.leftOfPrograms(spec))
				}
				continue
			}
			if ok, _ := s.exists(specPath(spec.Domain)); !ok {
				continue // it was at its end
			}
			// While somebody is at it, the renewal leaves them alone.
			held, err := s.acquire(t.Context(), siteLock(spec.Domain))
			if err != nil {
				t.Fatal(err)
			}
			was := s.running[unit]
			if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil || s.running[unit] != was {
				t.Errorf("before %q: %v, it runs: %v", point.line, err, s.running[unit])
			}
			held()
			if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil || !s.running[unit] {
				t.Errorf("before %q, power %v: %v, it runs: %v", point.line, power, err, s.running[unit])
			}
		}
	}
	if stopped == 0 || begun == 0 {
		t.Errorf("%d points with the program stopped, %d in the deletion", stopped, begun)
	}
}

func TestARestoredSiteHasItsProgramsAgain(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	s.mustSetPrograms(spec, []string{horizon, "off off 10 x"})
	s.backUp(t)
	if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, quiet); err != nil {
		t.Fatal(err)
	}
	record, ok, err := s.siteSettings(spec.Domain)
	if err != nil || !ok || !slices.Equal(record.Programs, []api.Program{aProgram(t, horizon), aProgram(t, "off off 10 x")}) {
		t.Errorf("it gets %+v, %v", record.Programs, err)
	}
	if got := s.programsOf(spec); got != "horizon: php current/artisan horizon with php8.3" {
		t.Errorf("runs %q", got)
	}
}

// A version before 0.3 refuses a record with a field that it does not know.
func TestARecordWithoutProgramsIsAsBefore(t *testing.T) {
	data, err := json.Marshal(siteRecord{SiteRecord: api.SiteRecord{Spec: phpSite(t, "a.test")}})
	if err != nil || strings.Contains(string(data), "Programs") {
		t.Errorf("%s, %v", data, err)
	}
	s := newServer(t)
	record := &siteRecord{Version: recordVersion, SiteRecord: api.SiteRecord{Spec: phpSite(t, "a.test"), Programs: []api.Program{aProgram(t, queueWorker)}}}
	if err := s.checkRecord(record, record.Spec.Domain); err != nil {
		t.Error(err)
	}
	for name, change := range map[string]func(r *siteRecord){
		"no time":   func(r *siteRecord) { r.Programs[0].StopMinutes = 0 },
		"no PHP":    func(r *siteRecord) { r.Spec = staticSite(t, "a.test") },
		"twice":     func(r *siteRecord) { r.Programs = append(r.Programs, r.Programs[0]) },
		"no name":   func(r *siteRecord) { r.Programs[0].Name = ident.ProgramName{} },
		"two lines": func(r *siteRecord) { r.Programs[0].Command = "a\nb" },
	} {
		bad := *record
		bad.Programs = slices.Clone(record.Programs)
		change(&bad)
		if err := s.checkRecord(&bad, record.Spec.Domain); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestProgramState(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	ago := func(d time.Duration) string { return fmt.Sprintf("@%d", now.Add(-d).Unix()) }
	shown := func(active, sub, job string, since time.Duration) map[string]string {
		return map[string]string{"MainPID": map[bool]string{true: "77", false: "0"}[active == "active" || sub == "stop"], "LoadState": "loaded", "ActiveState": active, "SubState": sub, "Job": job, "ActiveEnterTimestamp": ago(since), "StateChangeTimestamp": ago(since), "UnitFileState": "enabled"}
	}
	fails := programEnds{quick: 3}
	for name, tt := range map[string]struct {
		shown map[string]string
		ends  programEnds
		want  string
	}{
		"it runs":                              {shown("active", "running", "", time.Hour), programEnds{}, api.ProgramRuns},
		"it has failed twice":                  {shown("active", "running", "", time.Second), programEnds{quick: 2}, api.ProgramRuns},
		"it has failed three times":            {shown("active", "running", "", time.Second), fails, api.ProgramBroken},
		"it has failed, and runs for a minute": {shown("active", "running", "", time.Minute), fails, api.ProgramRuns},
		"it waits for its next start":          {shown("activating", "auto-restart", "", time.Second), programEnds{quick: 1}, api.ProgramWaits},
		"it is broken and waits":               {shown("activating", "auto-restart", "", time.Second), fails, api.ProgramBroken},
		"it finishes its work":                 {shown("deactivating", "stop", "12", time.Hour), programEnds{}, api.ProgramFinishing},
		"a broken one is asked to end":         {shown("deactivating", "stop", "12", time.Second), fails, api.ProgramFinishing},
		"it has just ended by itself":          {shown("deactivating", "stop-post", "", 0), programEnds{}, api.ProgramWaits},
		"it waits for MariaDB":                 {shown("inactive", "dead", "7", time.Hour), programEnds{}, api.ProgramWaits},
		"it is off":                            {shown("inactive", "dead", "0", time.Hour), programEnds{}, api.ProgramOff},
		"a broken one is off":                  {shown("inactive", "dead", "", time.Hour), fails, api.ProgramOff},
		"it was given up":                      {shown("failed", "failed", "", time.Hour), programEnds{}, api.ProgramOff},
		"systemd does not know it":             {map[string]string{"LoadState": "not-found", "ActiveState": "inactive"}, programEnds{}, api.ProgramOff},
		"no answer":                            {nil, programEnds{}, api.ProgramOff},
		"systemd cannot start it":              {map[string]string{"LoadState": "loaded", "ActiveState": "activating", "SubState": "auto-restart", "Result": "resources", "StateChangeTimestamp": ago(time.Second)}, programEnds{}, api.ProgramBroken},
	} {
		state, since := programState(tt.shown, tt.ends, now)
		if state != tt.want {
			t.Errorf("%s: %s, want %s", name, state, tt.want)
		}
		if tt.shown["StateChangeTimestamp"] != "" && since.IsZero() || !since.IsZero() && since.After(now) {
			t.Errorf("%s: since %v", name, since)
		}
	}
}

func TestProgramStatusAndOutput(t *testing.T) {
	s, spec := programSite(t, queueWorker, "off off 10 x")
	unit := unitOfProgram(spec, "queue")
	s.shown[unit] = "Job=0\nMemoryCurrent=38420480\nActiveEnterTimestamp=@1800000000\nStateChangeTimestamp=@1800000000\n"
	s.shown[unitOfProgram(spec, "off")] = "MemoryCurrent=[not set]\n"
	status := func() []api.ProgramStatus {
		t.Helper()
		status, err := s.programsStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
		if err != nil || len(status.Programs) != 2 || status.Programs[0].Program != aProgram(t, "off off 10 x") || status.Programs[1].Program != aProgram(t, queueWorker) {
			t.Fatalf("%+v, %v", status, err)
		}
		return status.Programs
	}
	list := status()
	if off := list[0]; off.State != api.ProgramOff || off.MemoryBytes != 0 || off.LastEnd != nil {
		t.Errorf("%+v", off)
	}
	if queue := list[1]; queue.State != api.ProgramRuns || queue.MemoryBytes != 38420480 || !queue.Since.Equal(time.Unix(1800000000, 0)) || queue.Crashes != 0 || queue.LastEnd != nil {
		t.Errorf("%+v", queue)
	}
	at := time.Unix(1800000100, 0).UTC()
	for content, want := range map[string]*api.ProgramEnd{
		"crashes=4\nquick=1\nat=1800000100\nhow=1\nstatus=3\n":   {At: at, ExitCode: 3},
		"crashes=4\nquick=1\nat=1800000100\nhow=1\nstatus=139\n": {At: at, Signal: 11},
		"crashes=4\nquick=1\nat=1800000100\nhow=1\nstatus=255\n": {At: at, ExitCode: 255},
		"crashes=4\nquick=1\nat=1800000100\nhow=2\nstatus=9\n":   {At: at, Signal: 9},
		"crashes=4\nquick=1\nat=1800000100\nhow=1\nstatus=0\n":   {At: at},
		"crashes=x\n": nil, "": nil,
	} {
		s.write(filepath.Join(programEndsDir, unit), content)
		queue := status()[1]
		if fmt.Sprint(queue.LastEnd) != fmt.Sprint(want) && (queue.LastEnd == nil || want == nil || *queue.LastEnd != *want) || (want != nil) != (queue.Crashes == 4) {
			t.Errorf("%q: %+v, %d crashes", content, queue.LastEnd, queue.Crashes)
		}
	}
	s.pids[unit], s.states[unit] = 77, "deactivating stop"
	if state := status()[1].State; state != api.ProgramFinishing {
		t.Errorf("state %s", state)
	}

	// The end of the log, with what was moved away a moment ago.
	log := programLog(spec.Domain, "queue")
	ref := api.ProgramRef{Site: spec.Domain, Name: programNamed(t, "queue")}
	s.write(log+".1", strings.Repeat("old\n", api.ProgramOutputLimit))
	s.write(log, "new\n")
	out, err := s.programOutput(t.Context(), ref, quiet)
	if err != nil || len(out.Output) != api.ProgramOutputLimit || !strings.HasSuffix(string(out.Output), "old\nnew\n") || out.Program != aProgram(t, queueWorker) || out.State != api.ProgramFinishing {
		t.Errorf("%d bytes, %+v, %v", len(out.Output), out.ProgramStatus, err)
	}
	for _, c := range s.Calls() {
		if c.Path == panelProgram && (c.As == nil || c.As.UID < minUID) {
			t.Errorf("the log is read as %v", c.As)
		}
	}
	ref.Name = programNamed(t, "none")
	_, err = s.programOutput(t.Context(), ref, quiet)
	wantError(t, err, rpc.CodeConflict, "the program is not on the server")
	if status, err := s.programsStatus(t.Context(), api.SiteRef{Domain: domain(t, "none.test")}, quiet); err != nil || status.Programs == nil || len(status.Programs) > 0 {
		t.Errorf("%+v, %v", status, err)
	}
}

func TestRestartOfAProgram(t *testing.T) {
	s, spec := programSite(t, queueWorker, "off off 10 x")
	ref := api.ProgramRef{Site: spec.Domain, Name: programNamed(t, "queue")}
	unit := unitOfProgram(spec, "queue")
	restart := func() (said string, err error) {
		_, err = s.restartProgram(t.Context(), ref, func(line string) { said += line })
		return said, err
	}
	s.write(filepath.Join(programEndsDir, unit), "crashes=5\nquick=5\nat=1\nhow=1\nstatus=1\n")
	said, err := restart()
	if err != nil || s.programs.starts[unit] != 2 || !strings.Contains(said, "after at most 10 minutes") || s.readEnds(unit).crashes != 0 {
		t.Errorf("%q, %v, %d starts", said, err, s.programs.starts[unit])
	}
	ref.Name = programNamed(t, "off")
	_, err = restart()
	wantError(t, err, rpc.CodeConflict, "the program is switched off")
	ref.Name = programNamed(t, "none")
	_, err = restart()
	wantError(t, err, rpc.CodeConflict, "the program is not on the server")
	ref.Name = programNamed(t, "queue")
	for range maxProgramRestarts - 1 {
		if _, err := restart(); err != nil {
			t.Fatal(err)
		}
	}
	_, err = restart()
	wantError(t, err, rpc.CodeConflict, "within the last hour")
	spec.Enabled = false
	s.apply(spec)
	_, err = restart()
	wantError(t, err, rpc.CodeConflict, "the site is disabled")
}

// The main process of a program is a shell. What counts is what the program itself has loaded, and it
// starts again once it has finished its work.
func TestRefreshRestartsPrograms(t *testing.T) {
	const own = "r-xp /usr/bin/dash"
	server := func(t *testing.T, files ...string) (*server, string) {
		s := upgraded(t)
		s.mustDo(os.MkdirAll(s.at(programRecords("a")), 0o755))
		s.mustDo(s.writeJSON(programRecordPath("a", "queue"), programRecord{Program: aProgram(t, queueWorker), PHP: "8.3"}))
		unit := programUnit("a", "queue")
		s.write(filepath.Join(unitDir, unit), "")
		s.process(unit, 41, own)
		s.process("nothing.service", 42, files...)
		s.shown[unit] = "ControlGroup=/sp.slice/x\n"
		s.write("/sys/fs/cgroup/sp.slice/x/cgroup.procs", "41\n42\n43\n")
		s.write("/usr/bin/php8.3", "") // the new one
		return s, unit
	}
	restart := "try-restart --no-block --job-mode=ignore-dependencies "
	for name, tt := range map[string]struct {
		file string
		want bool
	}{
		"its PHP was replaced":   {"r-xp /usr/bin/php8.3 (deleted)", true},
		"a library was replaced": {"r-xp /usr/bin/php8.3\nx " + oldSSL, true},
		"nothing was replaced":   {"r-xp /usr/bin/php8.3", false},
		"a file of its own":      {"r-xp /var/www/a.test/tool (deleted)", false},
	} {
		s, unit := server(t, strings.Split(tt.file, "\nx ")...)
		did, _ := s.refresh()
		if got := slices.Contains(did, restart+unit); got != tt.want {
			t.Errorf("%s: did %q", name, did)
		}
		if old, err := s.oldPrograms(); err != nil || len(old) > 0 {
			t.Errorf("%s: %v, %v", name, old, err)
		}
	}
	// PHP that does not start would leave the site without its program.
	s, unit := server(t, "r-xp /usr/bin/php8.3 (deleted)")
	s.fail["fpm-test.conf"] = "no such symbol"
	did, reported := s.refresh()
	if slices.Contains(did, restart+unit) || !strings.Contains(strings.Join(reported, "\n"), "not restarting "+unit+": PHP 8.3 does not start") {
		t.Errorf("did %q, reported %q", did, reported)
	}
	if old, err := s.oldPrograms(); err != nil || old[unit].PID != 41 {
		t.Errorf("%v, %v", old, err)
	}
	// It is finishing already, and nobody asks again.
	s, unit = server(t, "r-xp /usr/bin/php8.3 (deleted)")
	s.states[unit] = "deactivating stop"
	if did, _ := s.refresh(); slices.Contains(did, restart+unit) {
		t.Errorf("did %q", did)
	}
	// A site can have a thousand processes with as many mappings as the kernel allows.
	s, unit = server(t, "r-xp /usr/bin/php8.3")
	var many strings.Builder
	for range 300_000 {
		many.WriteString("000000000000-000000001000 r-xp 00000000 fe:01 1    /var/www/a.test/x\n")
	}
	s.write("/proc/42/maps", many.String()+"0-1 r-xp 0 0 1 /usr/lib/x.so (deleted)\n")
	if did, _ := s.refresh(); slices.Contains(did, restart+unit) {
		t.Error("all of a list without an end was read")
	}
}

func TestProgramsGetTheExtensionsOfPHP(t *testing.T) {
	s, _, _ := extensionServer(t)
	site := phpSite(t, "a.test")
	s.mustSetPrograms(site, []string{queueWorker})
	other := phpSite(t, "other.test")
	other.PHP.Version = phpVersion(t, "8.5").Version
	s.mustSetPrograms(other, []string{queueWorker})
	if _, err := s.addsExtension(phpExtension(t, "8.3", "imagick")); err != nil {
		t.Fatal(err)
	}
	if n, m := s.programs.starts[unitOfProgram(site, "queue")], s.programs.starts[unitOfProgram(other, "queue")]; n != 2 || m != 1 {
		t.Errorf("%d starts, and %d of the one with another version", n, m)
	}
}

// site-reload restarts the programs of its site and of no other one.
func TestSiteReloadRestartsPrograms(t *testing.T) {
	spec := phpSite(t, "a.test")
	_, service, _ := reloadFiles(spec)
	_, line, ok := strings.Cut(string(service.data), "try-restart ")
	pattern, _, _ := strings.Cut(line, "\n")
	if !ok || !strings.Contains(string(service.data), "\nExecStart=/usr/bin/systemctl --no-block --job-mode=ignore-dependencies try-restart "+pattern+"\n") {
		t.Fatalf("%s", service.data)
	}
	php := strings.Index(string(service.data), " reload "+fpmUnit(spec.User.String()))
	if programs := strings.Index(string(service.data), "try-restart "); php < 0 || programs < php {
		t.Error("the programs start again before PHP was reloaded")
	}
	for unit, want := range map[string]bool{
		unitOfProgram(spec, "queue"): true, unitOfProgram(spec, "a"): true, unitOfProgram(phpSite(t, "b.test"), "queue"): false,
		programUnit(spec.User.String()+"0", "queue"): false, fpmUnit(spec.User.String()) + ".service": false,
	} {
		if got, err := filepath.Match(pattern, unit); err != nil || got != want {
			t.Errorf("%s matches %s: %v, %v", pattern, unit, got, err)
		}
	}
}

// The record says what is wanted before systemd follows it. If that is cut off, whoever asks has to hear
// of it, whatever succeeds afterwards.
func TestAnUnfinishedChangeOfAProgramIsTold(t *testing.T) {
	s, spec := programSite(t, "queue 10 old", "bot 10 bot", "last 10 last")
	unfinished := func() string {
		t.Helper()
		status, err := s.programsStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, one := range status.Programs {
			if one.Unfinished {
				names = append(names, one.Name.String())
			}
		}
		return strings.Join(names, " ")
	}
	if got := unfinished(); got != "" {
		t.Errorf("before anything has failed: %q", got)
	}
	for name, change := range map[string]string{"queue": "queue 10 new", "last": "last off 10 last"} {
		s.fail["daemon-reload"] = "no"
		if err := s.setsPrograms(spec, []string{change}); err == nil {
			t.Fatal("the change has succeeded")
		}
		delete(s.fail, "daemon-reload")
		s.mustSetPrograms(spec, []string{"bot 10 bot"})
		if got := unfinished(); !strings.Contains(got, name) {
			t.Errorf("%s: only %q", name, got)
		}
		ref := api.ProgramRef{Site: spec.Domain, Name: programNamed(t, name)}
		if out, err := s.programOutput(t.Context(), ref, quiet); err != nil || !out.Unfinished {
			t.Errorf("%s: its page: %+v, %v", name, out.ProgramStatus, err)
		}
		s.mustSetPrograms(spec, []string{change})
		if got := unfinished(); got != "" {
			t.Errorf("%s: once it is finished: %q", name, got)
		}
	}
	// One that is switched off may finish its work.
	s.mustSetPrograms(spec, []string{"last 10 last"})
	unit := unitOfProgram(spec, "last")
	s.programs.busy[unit], s.pids[unit] = true, 7
	s.mustSetPrograms(spec, []string{"last off 10 last"})
	if got := unfinished(); got != "" {
		t.Errorf("while it finishes its work: %q", got)
	}
}

func TestTheListOfSitesNamesTheirPrograms(t *testing.T) {
	s, spec := programSite(t, "queue 10 x", "bot off 10 y")
	s.apply(phpSite(t, "b.test"))
	check, err := s.checkSites(t.Context(), struct{}{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, site := range check.Sites {
		if want := map[bool]string{true: "[bot queue]", false: "[]"}[site.Domain == spec.Domain]; fmt.Sprint(site.Programs) != want {
			t.Errorf("%s: %v, want %s", site.Domain, site.Programs, want)
		}
	}
}
