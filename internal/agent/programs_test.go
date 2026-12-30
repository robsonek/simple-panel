package agent

import (
	"cmp"
	"errors"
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
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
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

// The script that ends a program says until when it waits, and says it again whenever that changes. systemctl is
// called once in each round, and does here what happens meanwhile.
func TestTheEndOfAProgramSaysUntilWhen(t *testing.T) {
	const unit, clock = "sp-program-sp_a-queue.service", 2_000_000_000
	for name, tt := range map[string]struct {
		minutes, happens string
		then             string // a round later
		want             []int  // seconds from the beginning
	}{
		"its own time":          {"180", "", "", []int{180 * 60}},
		"the site is off":       {"180", `: >"$dir/` + unit + `.soon"`, "", []int{180 * 60, 30}},
		"it is on again":        {"180", `: >"$dir/` + unit + `.soon"`, `rm "$dir/` + unit + `.soon"`, []int{180 * 60, 30, 180 * 60}},
		"it was off, and is on": {"180", `rm "$dir/` + unit + `.soon"`, "", []int{30, 180 * 60}},
		"the server restarts":   {"180", "echo stopping", "", []int{180 * 60, 600}},
		"it was off before":     {"180", "", "", []int{30}},
		"both":                  {"180", `: >"$dir/` + unit + `.soon"; echo stopping`, "", []int{180 * 60, 30}},
		"it has less anyway":    {"1", "echo stopping", "", []int{60}},
	} {
		root := t.TempDir()
		dir := filepath.Join(root, "programs")
		write := func(name, content string) string {
			t.Helper()
			path := filepath.Join(root, name)
			if err := sysruntest.WriteProgram(path, []byte(content), 0o755); err != nil {
				t.Fatal(err)
			}
			return path
		}
		uptime := write("uptime", "1000.99 1.00\n")
		happens := cmp.Or(tt.happens, ":")
		if strings.Contains(happens, "stopping") {
			// Nobody asks for that any more then, so there is no fifth round, and the time passes while it sleeps.
			happens += `; : >"` + root + `/down"`
		}
		sleep := write("sleep", `#!/bin/sh
[ ! -e "`+root+`/down" ] || echo x >>"`+root+`/slept"
[ "$(grep -c x "`+root+`/slept" 2>/dev/null)" != 3 ] || echo "99999.00 1.00" >"`+uptime+`"
exec /bin/sleep "$1"
`)
		// The fifth round is after the end of any time.
		systemctl := write("systemctl", `#!/bin/sh
dir="`+dir+`"
case $1 in
is-system-running)
	[ ! -e "$dir/`+unit+`.until" ] || cat "$dir/`+unit+`.until" >>"`+root+`/said"
	echo x >>"`+root+`/rounds"
	case $(grep -c x "`+root+`/rounds") in
	2) `+happens+` ;;
	3) `+cmp.Or(tt.then, ":")+` ;;
	5) echo "99999.00 1.00" >"`+uptime+`" ;;
	esac ;;
kill) cat "$dir/`+unit+`.until" >>"`+root+`/said"; echo "$*" >>"`+root+`/killed" ;;
esac
`)
		end := write("end", strings.NewReplacer("/usr/bin/systemctl", systemctl, `sleep "$pause"`, sleep+` "$pause"`, "/run/simple-panel-programs", dir, "/proc/uptime", uptime, "/proc/$MAINPID", root+"/none", "date +%s", fmt.Sprintf("echo %d", clock)).Replace(string(programEndScript)))
		program := write("program", `#!/bin/sh
sleep 60 &
export MAINPID=$!
echo $MAINPID >"`+root+`/pid"
"`+end+`" stop `+unit+` `+tt.minutes+`
kill $MAINPID
`)
		if strings.HasPrefix(name, "it was off") {
			if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, unit+".soon"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := (sysrun.Exec{}).Run(t.Context(), sysrun.Cmd{Path: program}); err != nil {
			t.Fatal(name, err)
		}
		read := func(name string) string {
			data, _ := os.ReadFile(filepath.Join(root, name)) // none if nothing was called
			return strings.TrimSpace(string(data))
		}
		var want []string
		for _, seconds := range tt.want {
			want = append(want, fmt.Sprintf("%s %d", read("pid"), clock+seconds))
		}
		if said := slices.Compact(strings.Split(read("said"), "\n")); !slices.Equal(said, want) || read("killed") != "kill --kill-whom=main --signal=KILL "+unit {
			t.Errorf("%s: said %q, want %q; then %q", name, said, want, read("killed"))
		}
		if _, err := (sysrun.Exec{}).Run(t.Context(), sysrun.Cmd{Path: end, Args: []string{"note", unit}}); err != nil {
			t.Fatal(name, err)
		}
		if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
			t.Errorf("%s: left %v, %v", name, left, err)
		}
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

	// Its site is disabled while it still finishes its work, and enabled again. It stays off, and has its own time again.
	s.mustSetPrograms(spec, []string{"queue 10 four"})
	s.programs.busy[unit] = true
	s.mustSetPrograms(spec, []string{"queue off 10 four"})
	disable()
	spec.Enabled = true
	s.apply(spec)
	if hurried() {
		t.Error("a program that is switched off by itself is still in a hurry after its site was enabled again")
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
	inBubble(t, "it does not come to that", func(t *testing.T) {
		if err := s.DeleteSite(s.noTurnAfter("stop --no-block --job-mode=ignore-dependencies "+unitOfProgram(spec, "queue")), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err == nil {
			t.Error("the site was deleted while something else changes the server")
		}
		time.Sleep(time.Second) // the other one is done
	})
	runs := func(starts int) {
		t.Helper()
		if got := s.programsOf(spec); got != "queue: php current/artisan queue:work with php8.3" || s.programs.starts[unitOfProgram(spec, "queue")] < starts {
			t.Errorf("runs %q, %d starts", got, s.programs.starts[unitOfProgram(spec, "queue")])
		}
	}
	runs(2)
	s.write(accountsPath, strings.Replace(s.read(accountsPath), `"NextUID": 20002`, `"NextUID": 20000`, 1)) // an earlier one that somebody has put back
	s.noRecord()
	if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err == nil {
		t.Error("the site was deleted without its number written down")
	}
	runs(3)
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
	// stopped reports whether the page can say that a restore has stopped the programs, which starts them again.
	stopped := func(s *server, spec api.SiteSpec) bool {
		status, err := s.programsStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
		if err != nil || len(status.Programs) != 2 {
			t.Fatalf("%+v, %v", status, err)
		}
		return status.Programs[1].Restoring
	}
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
				if !stopped(s, spec) {
					t.Errorf("%s: nobody says before %.100q that this is a restore", name, line)
				}
			}
		}
		if err := s.Restore(t.Context(), o, quiet); err != nil {
			t.Fatal(err)
		}
		if got := s.programsOf(spec); got != runs || !looked || stopped(s, spec) {
			t.Errorf("%s: runs %q, looked %v, still a restore: %v", name, got, looked, stopped(s, spec))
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
	inBubble(t, "no turn", func(t *testing.T) {
		if err := s.Restore(s.noTurnAfter("stop --no-block --job-mode=ignore-dependencies "+unitOfProgram(spec, "queue")), o, quiet); err == nil {
			t.Error("the site was restored while something else changes the server")
		}
		time.Sleep(time.Second) // the other one is done
	})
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
			if s.programsOf(spec) == "" && !stopped(s, spec) {
				t.Errorf("before %q, power %v: nobody says that a restore has stopped the programs", point.line, power)
			}
			if err := s.finishRestores(t.Context()); err != nil {
				t.Errorf("before %q: %v", point.line, err)
			}
			if got := s.programsOf(spec); got != runs {
				t.Errorf("cut off before %q, power %v: runs %q", point.line, power, got)
			}
			if hurried, _ := s.exists(hurryPath(unitOfProgram(spec, "queue"))); hurried || stopped(s, spec) {
				t.Errorf("cut off before %q, power %v: its programs have half a minute: %v, and wait for a restore: %v", point.line, power, hurried, stopped(s, spec))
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

// While a restore or a deletion waits for the programs of a site, the script that ends them has to know that they
// have half a minute, because it says until when. If neither comes to it, they have all of their time again.
func TestAProgramHasHalfAMinuteBeforeARestore(t *testing.T) {
	s, spec := programSite(t, "queue 180 x")
	unit := unitOfProgram(spec, "queue")
	hurried := func() bool { ok, _ := s.exists(hurryPath(unit)); return ok }
	knew := false
	s.before = func(line string) {
		if strings.Contains(line, "stop --no-block") {
			knew = hurried()
		}
	}
	if err := s.quietPrograms(t.Context(), spec.Domain, quiet); err != nil || !knew {
		t.Errorf("%v, the script knows it: %v", err, knew)
	}
	if err := s.wakePrograms(t.Context(), spec.Domain); err != nil || hurried() || s.programsOf(spec) == "" {
		t.Errorf("%v, still in a hurry: %v, runs %q", err, hurried(), s.programsOf(spec))
	}
	// If none was at work, a restore has nobody to wait for, and only its journal tells of it.
	s.mustDo(os.MkdirAll(s.at(journalDir(spec.Domain)), 0o700))
	for phase, want := range map[string]bool{phasePreparing: false, phaseReplacing: true, phaseDone: false} {
		s.mustDo(s.saveJournal(&restoreJournal{Site: spec.Domain, Phase: phase}))
		if status, err := s.programsStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet); err != nil || status.Programs[0].Restoring != want {
			t.Errorf("%s: %+v, %v", phase, status, err)
		}
	}
	// Without the journal nobody knows whether a restore has stopped them.
	s.write(filepath.Join(journalDir(spec.Domain), journalFile), "{")
	if _, err := s.programsStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet); err == nil {
		t.Error("a damaged journal says nothing")
	}
}

// One that somebody has just switched off still finishes its work. If neither a restore nor a deletion comes to it, it is not started
// again, but has its own time again as well, unless its site was disabled since.
func TestAProgramThatIsSwitchedOffHasItsTimeAgain(t *testing.T) {
	inBubble(t, "", func(t *testing.T) {
		s, spec := programSite(t, "queue 180 x")
		unit := unitOfProgram(spec, "queue")
		hurried := func() bool { ok, _ := s.exists(hurryPath(unit)); return ok }
		s.programs.busy[unit] = true
		s.mustSetPrograms(spec, []string{"queue off 180 x"})
		for _, enabled := range []bool{true, false} {
			if err := s.quietPrograms(t.Context(), spec.Domain, quiet); err != nil || !hurried() {
				t.Fatalf("%v, one that is switched off and still at work is in a hurry: %v", err, hurried())
			}
			if spec.Enabled = enabled; !enabled {
				s.apply(spec)
			}
			if err := s.wakePrograms(t.Context(), spec.Domain); err != nil || hurried() == enabled || s.programsOf(spec) != "queue: x with php8.3, finishing, then stop" {
				t.Errorf("site enabled %v, switched off: %v, still in a hurry: %v, runs %q", enabled, err, hurried(), s.programsOf(spec))
			}
		}
	})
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

func TestWhichRecordsOfProgramsAreRight(t *testing.T) {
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
	if queue := status()[1]; !queue.Until.IsZero() {
		t.Errorf("it runs until %v", queue.Until)
	}
	// Only the script knows until when a program may finish its work. The minutes say nothing about that.
	s.pids[unit], s.states[unit] = 77, "deactivating stop"
	for content, want := range map[string]time.Time{"77 1800000900\n": time.Unix(1800000900, 0), "": {}, "76 1800000900\n": {}, "77 \n": {}, "77 1800000900 x\n": {}} {
		s.write(untilPath(unit), content)
		if queue := status()[1]; queue.State != api.ProgramFinishing || !queue.Until.Equal(want) {
			t.Errorf("%q: %s until %v, want %v", content, queue.State, queue.Until, want)
		}
	}
	s.mustDo(os.Remove(s.at(untilPath(unit)))) // or it is a script from before this file
	if queue := status()[1]; queue.State != api.ProgramFinishing || !queue.Until.IsZero() {
		t.Errorf("without the file: %s until %v", queue.State, queue.Until)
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
	// The log belongs to the site. What it has made unreadable is not empty.
	for name, tt := range map[string]struct {
		change  func()
		allRead bool
	}{
		"as it was":                       {func() {}, true},
		"no older one":                    {func() { s.mustDo(os.Remove(s.at(log + ".1"))) }, true},
		"nothing yet":                     {func() { s.mustDo(os.Remove(s.at(log + ".1"))); s.write(log, "") }, true},
		"none at all":                     {func() { s.mustDo(errors.Join(os.Remove(s.at(log+".1")), os.Remove(s.at(log)))) }, true},
		"the newest":                      {func() { s.mustDo(errors.Join(os.Remove(s.at(log)), os.Mkdir(s.at(log), 0o755))) }, false},
		"an older one that is unreadable": {func() { s.mustDo(errors.Join(os.Remove(s.at(log+".1")), os.Mkdir(s.at(log+".1"), 0o755))) }, false},
		"only an older": {func() {
			s.write(log, "")
			s.mustDo(errors.Join(os.Remove(s.at(log+".1")), os.Mkdir(s.at(log+".1"), 0o755)))
		}, false},
		"no answer": {func() { s.fail["fsop read-tails"] = "no" }, false},
	} {
		s.write(log+".1", "old\n")
		s.write(log, "new\n")
		tt.change()
		if out, err := s.programOutput(t.Context(), ref, quiet); err != nil || out.AllRead != tt.allRead {
			t.Errorf("%s: %q, all read: %v, %v", name, out.Output, out.AllRead, err)
		}
		delete(s.fail, "fsop read-tails")
		s.mustDo(errors.Join(os.RemoveAll(s.at(log+".1")), os.RemoveAll(s.at(log))))
	}
	ref.Name = programNamed(t, "none")
	_, err = s.programOutput(t.Context(), ref, quiet)
	wantError(t, err, rpc.CodeConflict, "the program is not on the server")
	if status, err := s.programsStatus(t.Context(), api.SiteRef{Domain: domain(t, "none.test")}, quiet); err != nil || status.Programs == nil || len(status.Programs) > 0 {
		t.Errorf("%+v, %v", status, err)
	}
}

// pausedProgram has the script of a program say that the site has paused it, or is about to.
func (s *server) pausedProgram(spec api.SiteSpec, name, says string, since int64) {
	s.write(programPause(spec.Domain, name), fmt.Sprintf("%d\n", since))
	s.write(programSays(spec.Domain, name), says+"\n")
}

func (s *server) programStates(spec api.SiteSpec) string {
	s.t.Helper()
	status, err := s.programsStatus(s.t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
	if err != nil {
		s.t.Fatal(err)
	}
	var all []string
	for _, one := range status.Programs {
		text := one.Name.String() + " " + one.State
		if !one.Since.IsZero() {
			text += fmt.Sprintf(" %d", one.Since.Unix())
		}
		if one.PauseUnknown {
			text += " or paused"
		}
		all = append(all, text)
	}
	return strings.Join(all, ", ")
}

// The site writes all of this itself. So it can only change what is said about its own programs, and only if systemd
// says that they run.
func TestAPauseIsWhatTheSiteSays(t *testing.T) {
	s, spec := programSite(t, queueWorker, "chat 10 x")
	unit := unitOfProgram(spec, "queue")
	const since = 1_700_000_000
	for name, tt := range map[string]struct {
		pause, says, want string
	}{
		"nothing":                          {"", "runs\n", "running 1690000000"},
		"it does not know it yet":          {"1700000000\n", "runs\n", "running 1690000000"},
		"it finishes its work":             {"1700000000\n", "ends\n", "pausing 1700000000"},
		"it is paused":                     {"1700000000\n", "paused\n", "paused 1700000000"},
		"the pause has just ended":         {"", "paused\n", "running 1690000000"},
		"a script from an earlier version": {"1700000000\n", "", "running 1690000000 or paused"},
		"with more in the line":            {"1700000000 0a1b2c3d s\n", "paused \n", "paused 1700000000"},
		"by hand":                          {"x\n", "paused\n", "paused"},
		"in the future":                    {"99999999999\n", "paused\n", "paused"},
		"before all times":                 {"-5\n", "paused\n", "paused"},
		"no number":                        {"999999999999999999999999999\n", "paused\n", "paused"},
		"something else":                   {"1700000000\n", "<b>paused</b>\n", "running 1690000000 or paused"},
		"far too much":                     {strings.Repeat("9", 1<<20), strings.Repeat("paused\n", 1<<18), "running 1690000000 or paused"},
		"something else without a pause":   {"", "<b>\n", "running 1690000000"},
	} {
		s.shown[unit] = "ActiveEnterTimestamp=@1690000000\nStateChangeTimestamp=@1690000000\n"
		s.write(programPause(spec.Domain, "queue"), tt.pause)
		s.write(programSays(spec.Domain, "queue"), tt.says)
		if got := s.programStates(spec); got != "chat running, queue "+tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
	reads := 0
	for _, c := range s.Calls() {
		if c.Path != panelProgram {
			continue
		}
		if c.As == nil || c.As.UID < minUID {
			t.Errorf("a pause is read as %v", c.As)
		}
		// The number is the most that is read of each file, however large the site has made it.
		if len(c.Args) < 5 || c.Args[1] != "read-tails" || c.Args[4] != "64" {
			t.Errorf("a pause is read with %q", c.Args)
		}
		reads++
	}
	if reads == 0 {
		t.Error("nobody has read a pause")
	}
	// It is being written at that moment. If it still makes no sense then, the script is one of before there were
	// pauses, and the program runs.
	for _, first := range []string{"", "pau"} {
		s.pausedProgram(spec, "queue", first, since)
		reads := 0
		s.before = func(line string) {
			if strings.Contains(line, "fsop read-tails") {
				if reads++; reads == 2 {
					s.pausedProgram(spec, "queue", "paused", since)
				}
			}
		}
		if got := s.programStates(spec); got != "chat running, queue paused 1700000000" {
			t.Errorf("%q at first: %q", first, got)
		}
	}
	s.before = nil
	// What systemd knows counts more.
	s.pausedProgram(spec, "queue", "paused", since)
	for state, want := range map[string]string{"deactivating stop": "finishing", "activating auto-restart": "waiting", "inactive dead": "off"} {
		s.states[unit], s.pids[unit] = state, 77
		if got := s.programStates(spec); !strings.Contains(got, "queue "+want) {
			t.Errorf("%s: %q", state, got)
		}
	}
	delete(s.states, unit)
	// It has crashed again and again, and is paused since.
	s.write(filepath.Join(programEndsDir, unit), "crashes=5\nquick=5\nat=1\nhow=1\nstatus=1\n")
	s.shown[unit] = fmt.Sprintf("ActiveEnterTimestamp=@%d\n", s.now().Unix())
	if got := s.programStates(spec); !strings.Contains(got, "queue paused 1700000000") {
		t.Errorf("after crashes: %q", got)
	}
	// It is no difference to what the panel wants.
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
	// If nobody answers, or the files are gone, the state is that of systemd. Without an answer, that is not all.
	s.fail["fsop read-tails"] = "no"
	if got := s.programStates(spec); strings.Contains(got, "queue paused") || strings.Count(got, " or paused") != 2 {
		t.Errorf("without an answer: %q", got)
	}
	s.states[unit] = "inactive dead"
	if got := s.programStates(spec); strings.Count(got, " or paused") != 1 {
		t.Errorf("one that does not run is not paused: %q", got)
	}
	delete(s.states, unit)
	delete(s.fail, "fsop read-tails")
	s.mustDo(errors.Join(os.Remove(s.at(programPause(spec.Domain, "queue"))), os.Remove(s.at(programSays(spec.Domain, "queue")))))
	if got := s.programStates(spec); strings.Contains(got, "paused") {
		t.Errorf("without the files: %q", got)
	}
}

// A site can stop whatever reads its files with its rights.
func TestNobodyWaitsForASiteThatDoesNotTellItsPauses(t *testing.T) {
	inBubble(t, "", func(t *testing.T) {
		s, spec := programSite(t, queueWorker)
		s.hang = func(line string) bool { return strings.Contains(line, "fsop read-tails") }
		began := time.Now()
		if got := s.programStates(spec); got != "queue running or paused" || time.Since(began) > pauseLimit+time.Second {
			t.Errorf("%q after %s", got, time.Since(began))
		}
	})
}

// A pause is the matter of the site. The panel ends it if somebody restarts the program or switches it on, and one
// that is new or restored has none.
func TestWhatEndsAPause(t *testing.T) {
	paused := func(s *server, spec api.SiteSpec) bool {
		s.t.Helper()
		info, err := os.Lstat(s.at(programPause(spec.Domain, "queue")))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != phpLogMode {
			s.t.Errorf("the file for a pause: %v, %v", info, err)
			return false
		}
		return info.Size() > 0
	}
	for name, tt := range map[string]struct {
		do   func(s *server, spec api.SiteSpec)
		want bool
	}{
		"another command":           {func(s *server, spec api.SiteSpec) { s.mustSetPrograms(spec, []string{"queue 10 other"}) }, true},
		"another time":              {func(s *server, spec api.SiteSpec) { s.mustSetPrograms(spec, []string{"queue 11 x"}) }, true},
		"the site is applied again": {func(s *server, spec api.SiteSpec) { s.apply(spec) }, true},
		"another PHP": {func(s *server, spec api.SiteSpec) {
			spec.PHP.Version, _ = ident.ParsePHPVersion("8.5")
			s.apply(spec)
		}, true},
		"the site is disabled for a while": {func(s *server, spec api.SiteSpec) {
			spec.Enabled = false
			s.apply(spec)
			spec.Enabled = true
			s.apply(spec)
		}, true},
		"the files are renewed": {func(s *server, spec api.SiteSpec) {
			s.outdate(programUnitPath(spec.User.String(), "queue"))
			s.mustDo(s.renewSite(gently(t.Context()), spec.Domain))
		}, true},
		"a restore": {func(s *server, spec api.SiteSpec) {
			s.mustDo(s.Restore(t.Context(), RestoreOptions{Site: spec.Domain, WithoutBackup: true}, quiet))
		}, true},
		"a restart": {func(s *server, spec api.SiteSpec) {
			_, err := s.restartProgram(t.Context(), api.ProgramRef{Site: spec.Domain, Name: programNamed(t, "queue")}, quiet)
			s.mustDo(err)
		}, false},
		"it is switched off and on": {func(s *server, spec api.SiteSpec) {
			s.mustSetPrograms(spec, []string{"queue off 10 x"})
			s.mustSetPrograms(spec, []string{"queue 10 x"})
		}, false},
		"it is deleted and added": {func(s *server, spec api.SiteSpec) {
			s.mustSetPrograms(spec, nil, "queue")
			s.mustSetPrograms(spec, []string{"queue 10 x"})
		}, false},
		"the site is deleted and restored": {func(s *server, spec api.SiteSpec) {
			s.mustDo(s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet))
			s.mustDo(s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, quiet))
		}, false},
	} {
		s, _, _ := backupServer(t)
		s.write(SetupPath, `{"Finished": true}`)
		s.running[nginxService] = true
		spec := phpSite(t, "a.test")
		s.mustSetPrograms(spec, []string{"queue 10 x"})
		s.backUp(t)
		s.pausedProgram(spec, "queue", "paused", 1_700_000_000)
		s.mustDo(os.Chmod(s.at(programPause(spec.Domain, "queue")), 0o640))
		// As long as it is open, a new file cannot get its number.
		held, err := os.Open(s.at(programPause(spec.Domain, "queue")))
		s.mustDo(err)
		t.Cleanup(func() { _ = held.Close() })
		before, err := held.Stat()
		s.mustDo(err)
		if tt.do(s, spec); paused(s, spec) != tt.want {
			t.Errorf("%s: it is paused: %v", name, !tt.want)
		}
		// A command of the site can be writing into the file at that moment.
		if after, err := os.Stat(s.at(programPause(spec.Domain, "queue"))); err != nil || os.SameFile(before, after) == strings.Contains(name, "deleted") {
			t.Errorf("%s: it is the same file: %v, %v", name, os.SameFile(before, after), err)
		}
		if s.programsOf(spec) == "" {
			t.Errorf("%s: its script does not run", name)
		}
	}
	// What the job of a restart says.
	for says, want := range map[string]string{"paused": "The program was paused. That has ended, and it was started", "ends": "The program was about to be paused. That is over, and it starts again once it has finished what it is doing, after at most 10 minutes", "runs": "The program starts again once"} {
		s, spec := programSite(t, "queue 10 x")
		s.pausedProgram(spec, "queue", says, 1_700_000_000)
		said := ""
		if _, err := s.restartProgram(t.Context(), api.ProgramRef{Site: spec.Domain, Name: programNamed(t, "queue")}, func(line string) { said += line }); err != nil || !strings.HasPrefix(said, want) || paused(s, spec) {
			t.Errorf("%s: said %q, %v", says, said, err)
		}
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
	// It can have other minutes by now than those that count for its present end.
	s.programs.busy[unit] = true
	s.programs.next[unit], s.states[unit] = "start", "deactivating stop"
	if said, err = restart(); err != nil || said != "The program is finishing its work already, and starts again after that" {
		t.Errorf("%q, %v", said, err)
	}
	s.finishes(unit)
	ref.Name = programNamed(t, "off")
	_, err = restart()
	wantError(t, err, rpc.CodeConflict, "the program is switched off")
	ref.Name = programNamed(t, "none")
	_, err = restart()
	wantError(t, err, rpc.CodeConflict, "the program is not on the server")
	ref.Name = programNamed(t, "queue")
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
	// It is set to go on over updates. Somebody can read in the journal what that means.
	s, unit = server(t, "r-xp /usr/bin/php8.3 (deleted)")
	apart := aProgram(t, queueWorker)
	apart.Apart = true
	s.mustDo(s.writeJSON(programRecordPath("a", "queue"), programRecord{Program: apart, PHP: "8.3"}))
	s.fail["fpm-test.conf"] = "no such symbol"
	did, reported = s.refresh()
	if slices.Contains(did, restart+unit) || !strings.Contains(strings.Join(reported, "\n"), unit+" goes on with a replaced \"/usr/bin/php8.3\", because it is set not to restart for that") {
		t.Errorf("did %q, reported %q", did, reported)
	}
	if old, err := s.oldPrograms(); err != nil || len(old) > 0 {
		t.Errorf("it is tried again: %v, %v", old, err)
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

// reloads returns which programs the unit on the server has simple-panel site reload restart, and what the command then says.
func (s *server) reloads(spec api.SiteSpec) (names []string) {
	s.t.Helper()
	unit := s.read(reloadServicePath(spec.User.String()))
	_, line, some := strings.Cut(unit, " try-restart ")
	line, _, _ = strings.Cut(line, "\n")
	for _, program := range s.presentPrograms(spec) {
		if hit := slices.ContainsFunc(strings.Fields(line), func(pattern string) bool {
			ok, err := filepath.Match(pattern, unitOfProgram(spec, program))
			s.mustDo(err)
			return ok
		}); hit {
			names = append(names, program)
		}
	}
	said := "\nExecStart=/usr/bin/echo " + api.SiteReloadPrograms + " " + strings.Join(names, " ") + "\n"
	if some != (len(names) > 0) || some != strings.Contains(unit, said) || strings.Count(line, " ")+1 != max(1, len(names)) {
		s.t.Errorf("it restarts %q, and says something else:\n%s", names, unit)
	}
	return names
}

func (s *server) presentPrograms(spec api.SiteSpec) (names []string) {
	paths, err := filepath.Glob(s.at(programUnitPath(spec.User.String(), "*")))
	s.mustDo(err)
	for _, path := range paths {
		names = append(names, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "sp-program-"+spec.User.String()+"-"), ".service"))
	}
	return names
}

// simple-panel site reload restarts the programs of its site that are to have the new code, and no others.
func TestSiteReloadRestartsPrograms(t *testing.T) {
	spec := phpSite(t, "a.test")
	_, service := reloadFiles(spec, []api.Program{aProgram(t, "queue 10 x"), aProgram(t, "chat apart 10 x"), aProgram(t, "other off 10 x"), aProgram(t, "horizon 10 x")})
	_, line, ok := strings.Cut(string(service.data), "try-restart ")
	line, _, _ = strings.Cut(line, "\n")
	if !ok || !strings.Contains(string(service.data), "\nExecStart=/usr/bin/systemctl --no-block --job-mode=ignore-dependencies try-restart "+line+"\nExecStart=/usr/bin/echo programs queue horizon\n") {
		t.Fatalf("%s", service.data)
	}
	php := strings.Index(string(service.data), " reload "+fpmUnit(spec.User.String()))
	if programs := strings.Index(string(service.data), "try-restart "); php < 0 || programs < php {
		t.Error("the programs start again before PHP was reloaded")
	}
	for unit, want := range map[string]bool{
		unitOfProgram(spec, "queue"): true, unitOfProgram(spec, "horizon"): true, unitOfProgram(spec, "chat"): false, unitOfProgram(spec, "other"): false, unitOfProgram(phpSite(t, "b.test"), "queue"): false,
		programUnit(spec.User.String()+"0", "queue"): false, fpmUnit(spec.User.String()) + ".service": false,
	} {
		got := slices.ContainsFunc(strings.Fields(line), func(pattern string) bool {
			// With a name instead of a pattern, systemctl fails if the unit is not there.
			hit, err := filepath.Match(pattern, unit)
			if err != nil || !strings.Contains(pattern, "[") {
				t.Errorf("%q, %v", pattern, err)
			}
			return hit
		})
		if got != want {
			t.Errorf("%s matches %s: %v", line, unit, got)
		}
	}
	if _, none := reloadFiles(spec, []api.Program{aProgram(t, "chat apart 10 x")}); strings.Contains(string(none.data), "try-restart") || strings.Contains(string(none.data), "/echo programs") {
		t.Errorf("without a program to restart:\n%s", none.data)
	}
}

// What simple-panel site reload restarts follows each change, and nothing starts again because of that.
func TestProgramsApartGoOn(t *testing.T) {
	s, _, _ := extensionServer(t)
	s.write(SetupPath, `{"Finished": true}`)
	s.running[nginxService] = true
	spec := phpSite(t, "a.test")
	s.apply(spec)
	starts := func() string {
		return fmt.Sprint(s.programs.starts[unitOfProgram(spec, "queue")], s.programs.starts[unitOfProgram(spec, "chat")])
	}
	check := func(when, wantReloads, wantStarts string) {
		t.Helper()
		if got := strings.Join(s.reloads(spec), " "); got != wantReloads || starts() != wantStarts {
			t.Errorf("%s: simple-panel site reload restarts %q, want %q; %s starts, want %s", when, got, wantReloads, starts(), wantStarts)
		}
		if state := s.status(spec); len(state.Drift) > 0 || len(state.ByHand) > 0 {
			t.Errorf("%s: drift %q, by hand %q", when, state.Drift, state.ByHand)
		}
		if marks := s.files(unfinishedDir); marks != "" {
			t.Errorf("%s: markers %q", when, marks)
		}
	}
	check("no program", "", "0 0")
	loaded := ""
	s.before = func(line string) {
		if there, _ := s.exists(reloadServicePath(spec.User.String())); there && strings.Contains(line, "daemon-reload") {
			loaded = s.read(reloadServicePath(spec.User.String()))
		}
		if strings.Contains(line, " start --no-block "+unitOfProgram(spec, "chat")) && !strings.Contains(loaded, "/echo programs queue\n") {
			t.Error("a program starts before simple-panel site reload knows of it")
		}
	}
	s.mustSetPrograms(spec, []string{"queue 10 x", "chat apart 10 y"})
	check("both are new", "queue", "1 1")
	s.mustSetPrograms(spec, []string{"queue apart 10 x"})
	check("one gets apart", "", "1 1")
	s.mustSetPrograms(spec, []string{"queue 10 x", "chat 10 y"})
	check("none is apart", "chat queue", "1 1")
	s.mustSetPrograms(spec, []string{"chat apart 10 y"})
	check("one is", "queue", "1 1")

	if _, err := s.addsExtension(phpExtension(t, "8.3", "imagick")); err != nil {
		t.Fatal(err)
	}
	check("another extension", "queue", "2 1")
	spec.PHP.Version, _ = ident.ParsePHPVersion("8.5")
	s.apply(spec)
	check("another PHP", "queue", "3 1")
	// It has nothing to catch up with once it is to be restarted again.
	s.mustSetPrograms(spec, []string{"chat 10 y"})
	check("none is apart any more", "chat queue", "3 1")
	s.mustSetPrograms(spec, []string{"chat apart 10 z"})
	check("another command", "queue", "3 2")
	s.mustSetPrograms(spec, []string{"queue off 10 x"})
	check("the other one is switched off", "", "3 2")
	s.mustSetPrograms(spec, []string{"queue 10 x"})
	s.mustSetPrograms(spec, nil, "queue")
	check("it is deleted", "", "4 2")
	if loaded != s.read(reloadServicePath(spec.User.String())) {
		t.Error("systemd has not read the present unit of simple-panel site reload")
	}

	// The unit is not there while the site is disabled, and then it is right at once.
	spec.Enabled = false
	s.apply(spec)
	s.mustSetPrograms(spec, []string{"queue 10 x"})
	spec.Enabled = true
	s.apply(spec)
	check("enabled again", "queue", "5 3")

	// Who has changed the unit by hand keeps it, and hears what that means.
	path := reloadServicePath(spec.User.String())
	mine := s.read(path) + "# mine\n"
	s.write(path, mine)
	said := ""
	if _, err := s.applyPrograms(t.Context(), programsApply(t, spec, []string{"queue apart 10 x"}), func(line string) { said += line + "\n" }); err != nil {
		t.Fatal(err)
	}
	if s.read(path) != mine || !strings.Contains(said, "Somebody has changed "+path+" by hand") {
		t.Errorf("said %q", said)
	}
	s.apply(spec)
	check("applied again", "", "5 3")
}

// If the agent dies before systemd has read the unit of simple-panel site reload, the next look has it do that.
func TestSiteReloadKnowsAChangeThatWasCutOff(t *testing.T) {
	s, spec := programSite(t, "queue 10 x")
	s.write(SetupPath, `{"Finished": true}`)
	n := 0
	s.before = func(line string) {
		if strings.Contains(line, "daemon-reload") {
			if n++; n == 2 { // the first one is for the unit of the program
				s.fail["daemon-reload"] = "no"
			}
		}
	}
	if err := s.setsPrograms(spec, []string{"queue apart 10 x"}); err == nil {
		t.Fatal("no error")
	}
	s.before = nil
	delete(s.fail, "daemon-reload")
	if state := s.status(spec); len(state.Drift) != 1 || !strings.Contains(state.Drift[0], "which programs \"simple-panel site reload\" restarts was interrupted") {
		t.Errorf("drift %q", state.Drift)
	}
	s.reset()
	if err := s.renewSite(gently(t.Context()), spec.Domain); err != nil || !strings.Contains(strings.Join(s.lines(), "\n"), "daemon-reload") {
		t.Errorf("%v: %q", err, s.lines())
	}
	if state := s.status(spec); len(state.Drift) > 0 || s.programs.starts[unitOfProgram(spec, "queue")] != 1 {
		t.Errorf("drift %q, %d starts", state.Drift, s.programs.starts[unitOfProgram(spec, "queue")])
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
	s.finishes(unit)
	// Each of these alone is enough: it would start with the server, or it runs.
	s.enabled[unit] = true
	if got := unfinished(); got != "last" {
		t.Errorf("enabled although it is switched off: %q", got)
	}
	s.enabled[unit], s.running[unit] = false, true
	if got := unfinished(); got != "last" {
		t.Errorf("running although it is switched off: %q", got)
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
		if site.ProgramsUnknown {
			t.Errorf("%s: they are not known", site.Domain)
		}
	}
	// What cannot be read is not the same as none.
	s.write(programRecordPath(spec.User.String(), "queue"), "{")
	if check, err = s.checkSites(t.Context(), struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, site := range check.Sites {
		if site.ProgramsUnknown != (site.Domain == spec.Domain) || len(site.Programs) > 0 {
			t.Errorf("%s: unknown %v, %v", site.Domain, site.ProgramsUnknown, site.Programs)
		}
	}
}
