//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// programEnds is where the script of root keeps how programs have ended.
const programEnds = "/run/simple-panel-programs"

func programUnit(spec api.SiteSpec, name string) string {
	return "sp-program-" + spec.User.String() + "-" + name + ".service"
}

func programLog(spec api.SiteSpec, name string) string {
	return "/var/log/simple-panel/sites/" + spec.Domain.String() + "/program-" + name + ".log"
}

// setPrograms asks for programs such as "queue 10 php worker.php", where 10 are the minutes that it has to
// finish its work, or "queue off 10 php worker.php", or "queue apart 10 php worker.php" if new code is nothing for
// it. Those in remove go.
func setPrograms(t *testing.T, spec api.SiteSpec, programs []string, remove ...string) error {
	t.Helper()
	req := api.ProgramsApply{Site: spec.Domain, User: spec.User, Remove: []ident.ProgramName{}}
	for _, text := range programs {
		name, rest, _ := strings.Cut(text, " ")
		rest, apart := strings.CutPrefix(rest, "apart ")
		rest, off := strings.CutPrefix(rest, "off ")
		number, command, _ := strings.Cut(rest, " ")
		minutes, err := strconv.Atoi(number)
		if err != nil {
			t.Fatal(err)
		}
		req.Programs = append(req.Programs, api.Program{Name: parse(t, ident.ParseProgramName, name), Command: command, StopMinutes: minutes, Enabled: !off, Apart: apart})
	}
	for _, name := range remove {
		req.Remove = append(req.Remove, parse(t, ident.ParseProgramName, name))
	}
	_, err := call[struct{}](t, api.OpProgramsApply, req)
	return err
}

func mustSetPrograms(t *testing.T, spec api.SiteSpec, programs []string, remove ...string) {
	t.Helper()
	if err := setPrograms(t, spec, programs, remove...); err != nil {
		t.Fatalf("programs.apply %s %q: %v", spec.Domain, programs, err)
	}
}

func programOutput(t *testing.T, spec api.SiteSpec, name string) api.ProgramOutput {
	t.Helper()
	out, err := call[api.ProgramOutput](t, api.OpProgramOutput, api.ProgramRef{Site: spec.Domain, Name: parse(t, ident.ParseProgramName, name)})
	if err != nil {
		t.Fatalf("programs.output %s %s: %v", spec.Domain, name, err)
	}
	return out
}

func programState(t *testing.T, spec api.SiteSpec, name string) string {
	t.Helper()
	return programOutput(t, spec, name).State
}

// endsAsSaid compares when a process of a program has ended with the time that was said before.
func endsAsSaid(t *testing.T, what string, said, ended time.Time) {
	t.Helper()
	if early := said.Sub(ended); early > 2*time.Second || early < -4*time.Second {
		t.Errorf("%s: it was cut off at %s, and %s was said", what, ended.Format(time.TimeOnly), said.Format(time.TimeOnly))
	}
	t.Logf("%s: cut off %s after the time that was said", what, ended.Sub(said).Round(100*time.Millisecond))
}

func restartProgram(t *testing.T, spec api.SiteSpec, name string) {
	t.Helper()
	if _, err := call[struct{}](t, api.OpProgramRestart, api.ProgramRef{Site: spec.Domain, Name: parse(t, ident.ParseProgramName, name)}); err != nil {
		t.Fatalf("programs.restart %s %s: %v", spec.Domain, name, err)
	}
}

// took returns how long something takes.
func took(do func()) time.Duration {
	began := time.Now()
	do()
	return time.Since(began).Round(10 * time.Millisecond)
}

// jobs has what both workers below do. A job is a file with the seconds that it takes. What becomes of it is
// written down with the release, which was read when the worker began.
const programJobs = `<?php
$kind = $argv[1]; $home = '/var/www/a.test'; chdir($home);
$release = trim(file_get_contents('release'));
function work($kind, $release, &$ends) {
    while (!$ends) {
        $jobs = glob("jobs/$kind/*.job");
        if (!$jobs) { usleep(50000); continue; }
        $job = basename($jobs[0], '.job');
        rename($jobs[0], "jobs/$kind/$job.taken");
        $seconds = (float) file_get_contents("jobs/$kind/$job.taken");
        file_put_contents('done.txt', "$kind $job begins with $release\n", FILE_APPEND);
        for ($end = microtime(true) + $seconds; microtime(true) < $end;) usleep(20000);
        file_put_contents('done.txt', "$kind $job is done\n", FILE_APPEND);
    }
}
pcntl_async_signals(true);
$ends = false;
`

// programWorker does what "artisan queue:work" does: after a signal it finishes its job.
const programWorker = programJobs + `
pcntl_signal(SIGTERM, function () use (&$ends) { $ends = true; });
echo "a worker of $release begins\n";
work($kind, $release, $ends);
echo "a worker of $release ends\n";
`

// programMaster does what "artisan horizon" does, as far as it matters here. A master has a supervisor, and
// that a worker. A supervisor that is told to end takes its record away first. A master that finds no record
// has nobody to wait for, ends, and everything else with it. So if all of them get the signal at once, the
// job is lost.
const programMaster = programJobs + `
$record = "$home/supervisor";
$supervisor = pcntl_fork();
if (!$supervisor) {
    $worker = pcntl_fork();
    if (!$worker) {
        pcntl_signal(SIGTERM, function () use (&$ends) { $ends = true; });
        work($kind, $release, $ends);
        exit(0);
    }
    pcntl_signal(SIGTERM, function () use ($record, $worker) { @unlink($record); posix_kill($worker, SIGTERM); });
    file_put_contents($record, getmypid());
    while (pcntl_waitpid($worker, $status, WNOHANG) <= 0) usleep(50000);
    exit(0);
}
pcntl_signal(SIGTERM, function () use ($record, $supervisor) {
    usleep(300000);
    if (!file_exists($record)) exit(0);
    posix_kill($supervisor, SIGTERM);
});
echo "a master of $release begins\n";
while (pcntl_waitpid($supervisor, $status, WNOHANG) <= 0) usleep(50000);
`

func TestProgramFinishesItsJob(t *testing.T) {
	webServer(t)
	needCron(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "worker.php", programWorker)
	put(t, spec, "master.php", programMaster)
	put(t, spec, "release", "0")
	kinds := []string{"queue", "horizon"}
	for _, kind := range kinds {
		put(t, spec, "jobs/"+kind+"/first.job", "0")
	}
	programs := func(more string) []string {
		return []string{"queue 5 php worker.php queue" + more, "horizon 5 php master.php horizon" + more}
	}
	mustSetPrograms(t, spec, programs(""))
	events := func() []string {
		return strings.Split(strings.TrimSpace(string(readOptional("/var/www/a.test/done.txt"))), "\n")
	}
	happened := func(event string) func() bool {
		return func() bool { return slices.Contains(events(), event) }
	}
	for _, kind := range kinds {
		within(t, 20*time.Second, kind+" works", happened(kind+" first is done"))
	}

	round := 0
	// survives has both begin a job, does something, and then each has to finish it before it starts anew
	// with the release that came with it.
	survives := func(what string, do func()) {
		t.Helper()
		round++
		job := "job" + strconv.Itoa(round)
		starts := map[string]string{}
		for _, kind := range kinds {
			starts[kind] = property(t, programUnit(spec, kind), "ExecMainStartTimestampMonotonic")
			put(t, spec, "jobs/"+kind+"/"+job+".job", "12")
		}
		for _, kind := range kinds {
			within(t, 20*time.Second, what+": "+kind+" begins its job", happened(fmt.Sprintf("%s %s begins with %d", kind, job, round-1)))
		}
		put(t, spec, "release", strconv.Itoa(round))
		if lasted := took(do); lasted > 9*time.Second {
			t.Errorf("%s has taken %s", what, lasted)
		}
		for _, kind := range kinds {
			eventually(t, what+": "+kind+" is finishing", func() bool { return programState(t, spec, kind) == api.ProgramFinishing })
			if happened(kind + " " + job + " is done")() {
				t.Errorf("%s: %s has nothing to finish", what, kind)
			}
			put(t, spec, "jobs/"+kind+"/"+job+"-next.job", "0")
		}
		checkHealthy(t, spec)
		for _, kind := range kinds {
			within(t, 30*time.Second, what+": "+kind+" goes on", happened(kind+" "+job+"-next is done"))
			var mine []string
			for _, event := range events() {
				if strings.HasPrefix(event, kind+" "+job) {
					mine = append(mine, strings.TrimPrefix(event, kind+" "+job))
				}
			}
			if want := []string{fmt.Sprintf(" begins with %d", round-1), " is done", fmt.Sprintf("-next begins with %d", round), "-next is done"}; !slices.Equal(mine, want) {
				t.Errorf("%s: %s: %q, want %q", what, kind, mine, want)
			}
			eventually(t, kind+" runs", func() bool { return programState(t, spec, kind) == api.ProgramRuns })
			if now := property(t, programUnit(spec, kind), "ExecMainStartTimestampMonotonic"); now == starts[kind] {
				t.Errorf("%s: %s was not restarted", what, kind)
			}
		}
	}
	survives("simple-panel site reload", func() {
		if out := asSite(t, spec, reloadCommand); !strings.HasPrefix(out, reloaded+"Programs that start again with the new files, each once it has finished what it is doing: horizon, queue.\n") {
			t.Errorf("simple-panel site reload says %q", out)
		}
	})
	survives("a restart", func() {
		for _, kind := range kinds {
			restartProgram(t, spec, kind)
		}
	})
	// As three deployments within a moment. The last one counts, and there is only one start.
	survives("many of them at once", func() {
		for range 3 {
			asSite(t, spec, reloadCommand)
			restartProgram(t, spec, "queue")
			restartProgram(t, spec, "horizon")
		}
	})
	survives("another command", func() { mustSetPrograms(t, spec, programs(" again")) })
	aptGet(t, "install", "--reinstall", "php8.4-cli", "php8.4-common")
	survives("an update of PHP", func() {
		var said []string
		agent.New(sysrun.Exec{}).Refresh(t.Context(), func(_ bool, line string) { said = append(said, line) })
		if text := strings.Join(said, "\n"); !strings.Contains(text, programUnit(spec, "queue")+" starts again once it has finished") || !strings.Contains(text, programUnit(spec, "horizon")+" starts again once") {
			t.Errorf("the refresh says:\n%s", text)
		}
	})
	survives("another version of PHP", func() {
		spec.PHP.Version = parse(t, ident.ParsePHPVersion, "8.5")
		mustApply(t, spec)
	})
	if exe := asSite(t, spec, "readlink /proc/"+strings.TrimSpace(output(t, "/usr/bin/pgrep", "-o", "-f", "^php worker.php"))+"/exe"); strings.TrimSpace(exe) != "/usr/bin/php8.5" {
		t.Errorf("the worker runs %q", exe)
	}

	checkDatabaseDoesNotWait(t, spec)
	checkCommandsOfSeveralParts(t, spec)
	checkEveryEndIsClean(t, spec)
	checkSignalAtTheStart(t, spec)
	checkDeafProgram(t, spec)
}

// checkCommandsOfSeveralParts has the worker below something that does not pass the signal on, such as a shell
// that has another command to run after it. The job that is under way ends properly in each of them.
func checkCommandsOfSeveralParts(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	put(t, spec, "around.php", "<?php while (true) system('php worker.php around');")
	commands := map[string]string{
		"after":  "php worker.php after; echo stopped",
		"both":   "cd /var/www/a.test && php worker.php both && echo ok",
		"loop":   "while :; do php worker.php loop; done",
		"pipe":   "php worker.php pipe | tee -a tee.txt",
		"parens": "(php worker.php parens)",
		"lock":   "flock -n lock php worker.php lock",
		"around": "php around.php", // begins it anew each time, as artisan queue:listen does
		"beside": "sleep 1000 & php worker.php beside",
		"trap":   "trap 'kill -TERM $p; wait $p' TERM; php worker.php trap & p=$!; wait $p",
	}
	release := strings.TrimSpace(string(readOptional("/var/www/a.test/release")))
	var programs, names []string
	for name, command := range commands {
		programs, names = append(programs, name+" 1 "+command), append(names, name)
	}
	slices.Sort(names)
	mustSetPrograms(t, spec, nil, "queue", "horizon") // a site has ten at most
	mustSetPrograms(t, spec, programs)
	// Only now: to start nine of them can take as long as a job, and the first one would have finished it.
	for _, name := range names {
		within(t, 30*time.Second, name+" runs", func() bool { return programState(t, spec, name) == api.ProgramRuns })
	}
	for _, name := range names {
		put(t, spec, "jobs/"+name+"/one.job", "10")
	}
	done := func() string { return string(readOptional("/var/www/a.test/done.txt")) }
	started := map[string]string{}
	for _, name := range names {
		within(t, 30*time.Second, name+" begins its job", func() bool { return strings.Contains(done(), name+" one begins with "+release+"\n") })
		started[name] = property(t, programUnit(spec, name), "ExecMainStartTimestampMonotonic")
	}
	put(t, spec, "release", "several")
	asSite(t, spec, reloadCommand)
	for _, name := range names {
		if !becomes(5*time.Second, func() bool { return programState(t, spec, name) == api.ProgramFinishing }) || strings.Contains(done(), name+" one is done") {
			t.Errorf("%s: it is %s, or its job is done already", commands[name], programState(t, spec, name))
		}
		put(t, spec, "jobs/"+name+"/two.job", "0")
	}
	for _, name := range names {
		if !becomes(40*time.Second, func() bool { return strings.Contains(done(), name+" two is done\n") }) {
			t.Errorf("%s: the next one does not begin", commands[name])
		}
		var mine []string
		for line := range strings.Lines(done()) {
			if rest, ok := strings.CutPrefix(line, name+" "); ok {
				mine = append(mine, strings.TrimSpace(rest))
			}
		}
		if want := []string{"one begins with " + release, "one is done", "two begins with several", "two is done"}; !slices.Equal(mine, want) {
			t.Errorf("%s: %q, want %q", commands[name], mine, want)
		}
		if now := property(t, programUnit(spec, name), "ExecMainStartTimestampMonotonic"); now == started[name] {
			t.Errorf("%s: it was not restarted", commands[name])
		}
		// No other round of a loop, and all that the worker has said.
		output := string(programOutput(t, spec, name).Output)
		if n := strings.Count(output, "begins\n"); n != 2 {
			t.Errorf("%s: the worker was started %d times: %q", commands[name], n, output)
		}
		if name != "around" && !strings.Contains(output, "a worker of "+release+" ends\n") {
			t.Errorf("%s: the end of its output is lost: %q", commands[name], output)
		}
	}
	mustSetPrograms(t, spec, nil, names...)
}

// checkDatabaseDoesNotWait restarts MariaDB while a program finishes its work. An update of its package does
// that, and holds all of apt up for as long as it takes.
func checkDatabaseDoesNotWait(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	put(t, spec, "slow.sh", "trap 'sleep 40; exit 0' TERM\nwhile :; do sleep 0.1; done\n")
	mustSetPrograms(t, spec, []string{"slow 180 bash slow.sh"})
	eventually(t, "it runs", func() bool { return programState(t, spec, "slow") == api.ProgramRuns })
	time.Sleep(time.Second)
	asSite(t, spec, reloadCommand)
	eventually(t, "it finishes its work", func() bool { return programState(t, spec, "slow") == api.ProgramFinishing })
	if lasted := took(func() { output(t, "/usr/bin/systemctl", "restart", "mariadb.service") }); lasted > 15*time.Second {
		t.Errorf("a restart of MariaDB has taken %s", lasted)
	}
	if state := programState(t, spec, "slow"); state != api.ProgramFinishing {
		t.Errorf("it is %s already, so this proves nothing", state)
	}
	mustSetPrograms(t, spec, nil, "slow")
}

// checkEveryEndIsClean ends a program again and again on a busy server, right after its start and a moment
// later. systemd often does not take the first process of a namespace for its child, and then kills it right
// after the signal.
func checkEveryEndIsClean(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	// Whatever has begun, also ends.
	put(t, spec, "clean.sh", "trap 'sleep 0.5; echo end >>ends.txt; exit 0' TERM\necho begin >>ends.txt\nwhile :; do sleep 0.1; done\n")
	mustSetPrograms(t, spec, []string{"clean 1 bash clean.sh"})
	for range 3 {
		burner := exec.Command("/usr/bin/yes")
		if err := burner.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { burner.Process.Kill(); burner.Wait() }()
	}
	unit := programUnit(spec, "clean")
	count := func(what string) int { return strings.Count(string(readOptional("/var/www/a.test/ends.txt")), what) }
	const rounds = 45
	for i := range rounds {
		started := property(t, unit, "ExecMainStartTimestampMonotonic")
		if i%3 > 0 {
			time.Sleep(time.Duration(i%3) * 150 * time.Millisecond)
		}
		output(t, "/usr/bin/systemctl", "restart", "--no-block", "--job-mode=ignore-dependencies", unit)
		// A signal that is lost leaves it running until its minute is over.
		within(t, 15*time.Second, fmt.Sprintf("it starts again after restart %d", i+1), func() bool {
			return property(t, unit, "ExecMainStartTimestampMonotonic") != started && property(t, unit, "ActiveState") == "active"
		})
	}
	mustSetPrograms(t, spec, nil, "clean")
	if begun, ended := count("begin"), count("end"); begun != ended || begun < rounds/2 {
		t.Errorf("%d of %d ends were clean", ended, begun)
	}
	strange := strings.Count(output(t, "/usr/bin/journalctl", "--boot", "--output=cat", "--unit="+unit), "which is not our child")
	t.Logf("%d restarts, and %d times systemd did not take the program for its child", rounds, strange)
}

// checkSignalAtTheStart restarts a program while its script is not ready for the signal yet, which the kernel
// would throw away. On a server without a moment to spare, that can take as long as here.
func checkSignalAtTheStart(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	const script = api.ProgramDir + "/run"
	whole := string(readOptional(script))
	first, rest, ok := strings.Cut(whole, "\nchild=")
	if !ok {
		t.Fatal("the script has changed")
	}
	mustSetPrograms(t, spec, []string{"early 1 trap 'echo asked >>early.txt; exit 0' TERM; echo begins >>early.txt; while :; do sleep 0.1; done"})
	unit := programUnit(spec, "early")
	within(t, 10*time.Second, "it works", exists("/var/www/a.test/early.txt"))
	output(t, "/usr/bin/systemctl", "stop", unit)
	if err := os.Remove("/var/www/a.test/early.txt"); err != nil {
		t.Fatal(err)
	}
	// Only now: the panel writes its script again whenever programs are saved.
	if err := sysruntest.WriteProgram(script, []byte(first+"\nsleep 3\nchild="+rest), 0o755); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "start", "--no-block", unit)
	time.Sleep(time.Second)
	if exists("/var/www/a.test/early.txt")() {
		t.Error("it works already, so this proves nothing")
	}
	began := time.Now()
	started := property(t, unit, "ExecMainStartTimestampMonotonic")
	output(t, "/usr/bin/systemctl", "restart", "--no-block", "--job-mode=ignore-dependencies", unit)
	within(t, 40*time.Second, "it starts again", func() bool { return property(t, unit, "ExecMainStartTimestampMonotonic") != started })
	if lasted := time.Since(began); lasted > 10*time.Second {
		t.Errorf("a restart right after the start has taken %s", lasted)
	}
	// Either nothing of the site has begun, or it was told and has ended by itself.
	if text := string(readOptional("/var/www/a.test/early.txt")); text != "" && text != "begins\nasked\n" {
		t.Errorf("%q", text)
	}
	if err := sysruntest.WriteProgram(script, []byte(whole), 0o755); err != nil {
		t.Fatal(err)
	}
	mustSetPrograms(t, spec, nil, "early")
}

// checkDeafProgram has one that never asks for the signal to end, however a site brings that about. The site is
// disabled, and nobody waits for the ten minutes that the program has.
func checkDeafProgram(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	const script = api.ProgramDir + "/run"
	whole := string(readOptional(script))
	deaf := regexp.MustCompile(`(?m)^trap .*TERM$`).ReplaceAllString(whole, ":")
	if deaf == whole {
		t.Fatal("the script has changed")
	}
	mustSetPrograms(t, spec, []string{"deaf 10 while :; do sleep 0.1; done"})
	unit := programUnit(spec, "deaf")
	runs := func() bool { return property(t, unit, "ActiveState") == "active" }
	within(t, 10*time.Second, "it runs", runs)
	// Only now: the panel writes its script again whenever programs are saved. The one that runs goes on with this.
	if err := sysruntest.WriteProgram(script, []byte(deaf), 0o755); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "restart", unit)
	within(t, 10*time.Second, "it runs without an ear", runs)
	disabled := spec
	disabled.Enabled = false
	began := time.Now()
	mustApply(t, disabled)
	within(t, time.Minute, "it has ended", func() bool { return property(t, unit, "MainPID") == "0" })
	if lasted := time.Since(began); lasted < 20*time.Second || lasted > 45*time.Second {
		t.Errorf("a program that does not hear the signal has run for %s after its site was disabled", lasted)
	}
	if err := sysruntest.WriteProgram(script, []byte(whole), 0o755); err != nil {
		t.Fatal(err)
	}
	mustApply(t, spec)
	mustSetPrograms(t, spec, nil, "deaf")
}

func TestProgramThatFails(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	uid := siteUser(t, spec).Uid
	mustSetPrograms(t, spec, []string{
		"fails 10 date +%s >>fails.txt; echo 'no such queue' >&2; exit 3",
		"unknown 10 artisn queue:work",
		"dies 10 sleep 0.2; kill -SEGV $$",
		"empty 10 date +%s >>empty.txt",
		"hourly 10 date +%s >>hourly.txt; sleep 62", // what --max-time does, only sooner
	})
	starts := func(name string) (seconds []int) {
		for _, word := range strings.Fields(string(readOptional("/var/www/a.test/" + name + ".txt"))) {
			n, err := strconv.Atoi(word)
			if err != nil {
				t.Fatal(err)
			}
			seconds = append(seconds, n)
		}
		return seconds
	}
	within(t, 30*time.Second, "it is broken", func() bool { return programState(t, spec, "fails") == api.ProgramBroken })
	fails := programOutput(t, spec, "fails")
	if fails.Crashes < 3 || fails.LastEnd == nil || fails.LastEnd.ExitCode != 3 || fails.LastEnd.Signal != 0 || time.Since(fails.LastEnd.At) > time.Minute || !strings.HasSuffix(string(fails.Output), "no such queue\n") {
		t.Errorf("%+v, %q", fails.ProgramStatus, fails.Output)
	}
	within(t, 30*time.Second, "the others are broken", func() bool {
		return programState(t, spec, "unknown") == api.ProgramBroken && programState(t, spec, "dies") == api.ProgramBroken
	})
	if out := programOutput(t, spec, "unknown"); out.LastEnd == nil || out.LastEnd.ExitCode != 127 || !strings.Contains(string(out.Output), "artisn: command not found") {
		t.Errorf("%+v, %q", out.ProgramStatus, out.Output)
	}
	if out := programOutput(t, spec, "dies"); out.LastEnd == nil || out.LastEnd.Signal != 11 {
		t.Errorf("%+v, %+v", out.ProgramStatus, out.LastEnd)
	}
	checkHealthy(t, spec)
	// The journal has what somebody wants to know, and no line for each start and end.
	journal := output(t, "/usr/bin/journalctl", "--boot", "--output=cat", "--unit="+programUnit(spec, "fails"))
	if !strings.Contains(journal, "status=3/") || strings.Contains(journal, "Started ") || strings.Contains(journal, "Stopped ") {
		t.Errorf("the journal:\n%s", journal)
	}

	// The pauses grow, up to a minute. One that works for a while and ends has none.
	time.Sleep(4*time.Minute - 30*time.Second)
	for _, name := range []string{"fails", "empty"} {
		times := starts(name)
		if n := len(times); n < 7 || n > 10 {
			t.Errorf("%s was started %d times in four minutes: %v", name, n, times)
		} else if last := times[n-1] - times[n-2]; last < 25 {
			t.Errorf("%s: the last pause was %d s", name, last)
		}
	}
	if state := programState(t, spec, "fails"); state != api.ProgramBroken {
		t.Errorf("fails is %s", state)
	}
	if out := programOutput(t, spec, "empty"); out.State != api.ProgramWaits || out.Crashes != 0 || out.LastEnd == nil || out.LastEnd.ExitCode != 0 {
		t.Errorf("one that ends without an error: %+v", out.ProgramStatus)
	}
	times := starts("hourly")
	if len(times) < 4 {
		t.Errorf("hourly was started %d times", len(times))
	}
	for i := 1; i < len(times); i++ {
		if pause := times[i] - times[i-1] - 62; pause > 3 {
			t.Errorf("hourly: the pause %d was %d s: %v", i, pause, times)
		}
	}
	if out := programOutput(t, spec, "hourly"); out.State != api.ProgramRuns || out.Crashes != 0 {
		t.Errorf("hourly: %+v", out.ProgramStatus)
	}

	// With another command it is a new beginning.
	mustSetPrograms(t, spec, []string{"fails 10 echo works; exec sleep 1000"})
	eventually(t, "it works", func() bool { return strings.HasSuffix(string(programOutput(t, spec, "fails").Output), "works\n") })
	if out := programOutput(t, spec, "fails"); out.State != api.ProgramRuns || out.Crashes != 0 || out.LastEnd != nil || out.MemoryBytes < 100_000 || time.Since(out.Since) > time.Minute {
		t.Errorf("%+v", out.ProgramStatus)
	}
	mustSetPrograms(t, spec, []string{"fails off 10 echo works; exec sleep 1000"}, "unknown", "dies", "empty", "hourly")
	eventually(t, "it is off", func() bool { return programState(t, spec, "fails") == api.ProgramOff })
	checkHealthy(t, spec)
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--failed", "--plain", "--no-legend"); strings.Contains(failed, "sp-program-") {
		t.Errorf("failed units: %s", failed)
	}
	mustDelete(t, spec)
	if left := remains(t, spec, uid); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

func TestProgramsBelongToTheirSite(t *testing.T) {
	webServer(t)
	needSandbox(t)
	needCron(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	put(t, a, "public/shell.php", shell)
	helper := prepareProbes(t, a, b)
	mustSetPrograms(t, b, []string{"secret 10 echo SECRET of b; exec sleep 2000"})
	pid := mainPIDs(t, programUnit(b, "secret"))[programUnit(b, "secret")]

	// run has a program of the site do something once.
	round := 0
	run := func(command string) string {
		t.Helper()
		round++
		answer := fmt.Sprintf("answer%d.txt", round)
		put(t, a, "once.sh", command+"\n")
		mustSetPrograms(t, a, []string{fmt.Sprintf("probe 1 bash once.sh >%s.new 2>&1; mv %s.new %s; exec sleep 900", answer, answer, answer)})
		within(t, 3*time.Minute, "the program has an answer", exists("/var/www/a.test/"+answer))
		return string(readOptional("/var/www/a.test/" + answer))
	}
	// systemd forgets SocketBindDeny of what runs when it reads its units again.
	output(t, "/usr/bin/systemctl", "daemon-reload")
	checkProbes(t, "a program", a, b, helper, run)
	cred := siteUser(t, a)
	if out := run("id -u; id -G; grep -E '^(CapEff|CapBnd|NoNewPrivs)' /proc/self/status; echo $PATH; env | cut -d= -f1 | sort | tr '\\n' ' '; php -r 'echo PHP_VERSION, PHP_EOL;'"); !strings.HasPrefix(out, fmt.Sprintf("%d\n%d\nCapEff:\t0000000000000000\n", cred.Uid, cred.Gid)) || !strings.Contains(out, "NoNewPrivs:\t1\n") ||
		!strings.Contains(out, "\n/etc/simple-panel/bin/"+a.User.String()+":/usr/local/bin:/usr/bin:/bin\n") || strings.Contains(out, "INVOCATION_ID") || strings.Contains(out, "MAINPID") || !strings.Contains(out, "8.4.") {
		t.Errorf("a program is %q", out)
	}
	secret := programLog(b, "secret")
	refused := []string{
		"cat " + secret, "cat " + api.ProgramDir + "/" + b.User.String() + "/secret.command", "ls " + api.ProgramDir, "ls " + api.ProgramDir + "/" + b.User.String(),
		"kill -TERM " + pid, "ls /proc/" + pid, "ls " + programEnds, "touch " + programEnds + "/x", "cat " + api.ProgramDir + "/end", "touch " + api.ProgramDir + "/run",
		"echo x >>" + api.ProgramDir + "/" + a.User.String() + "/probe.command", "cat " + api.ProgramDir + "/" + a.User.String() + "/probe.json", "touch /var/log/simple-panel/sites/a.test/mine.log",
		"rm -f " + programLog(a, "probe"), "ln -sf /etc/shadow " + programLog(a, "probe"), "systemctl stop " + programUnit(b, "secret"), "systemctl restart " + programUnit(a, "probe"), "kill -KILL 1 && ! ls /proc/1",
	}
	script := "exec 2>&1\n"
	for _, command := range refused {
		script += "if " + command + "; then echo 'DONE " + strings.ReplaceAll(command, "'", "") + "'; fi\n"
	}
	ways := map[string]func(string) string{"a program": run, "PHP": func(command string) string { return php(t, a, command) }, "outside of a sandbox": func(command string) string { return asSite(t, a, command) }}
	for where, way := range ways {
		put(t, a, "refused.sh", script+"echo end\n")
		out := way("bash /var/www/a.test/refused.sh")
		for line := range strings.Lines(out) {
			if strings.HasPrefix(line, "DONE ") && !strings.Contains(line, "/proc/"+pid) && !strings.Contains(line, "kill -KILL 1 ") || strings.Contains(line, "SECRET") {
				t.Errorf("%s: %s", where, line)
			}
		}
		if !strings.Contains(out, "end") {
			t.Errorf("%s: %q", where, out)
		}
	}
	if now := property(t, programUnit(b, "secret"), "MainPID"); now != pid {
		t.Errorf("the program of the other site was restarted")
	}
	if out := string(programOutput(t, b, "secret").Output); out != "SECRET of b\n" {
		t.Errorf("the other site: %q", out)
	}

	checkOwnLog(t, a)
	checkRestlessProgram(t, a, b)
}

// checkOwnLog has the site do to its log what it can, which is no matter of anybody else.
func checkOwnLog(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	log := programLog(spec, "talks")
	mustSetPrograms(t, spec, []string{"talks 1 for i in $(seq 200000); do echo \"line $i, which is long enough to fill the log after a while\"; done; echo last; exec sleep 1000"}, "probe")
	size := func(path string) int64 {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	eventually(t, "it has said all", func() bool { return strings.HasSuffix(string(programOutput(t, spec, "talks").Output), "\nlast\n") })
	if n := size(log); n < 11<<20 {
		t.Errorf("the log has only %d bytes, so this proves nothing", n)
	}
	within(t, 80*time.Second, "the log was shortened", func() bool { return size(log) == 0 })
	if out := string(programOutput(t, spec, "talks").Output); size(log+".1") != 10<<20 || len(out) != api.ProgramOutputLimit || !strings.HasSuffix(out, "\nlast\n") {
		t.Errorf("%d bytes were kept, and the page has %d: %.100q", size(log+".1"), len(out), out)
	}
	// It looks as if it had ten terabytes. Neither the page nor the rotation of all logs reads that.
	asSite(t, spec, "truncate -s 10T "+log+"; echo mine >>"+log)
	if lasted := took(func() {
		if out := string(programOutput(t, spec, "talks").Output); !strings.HasSuffix(out, "mine\n") {
			t.Errorf("the page has %.100q", out)
		}
		output(t, "/usr/sbin/logrotate", "--force", "/etc/logrotate.d/simple-panel")
	}); lasted > 20*time.Second {
		t.Errorf("reading and rotating the logs has taken %s", lasted)
	}
	within(t, 80*time.Second, "the log was shortened again", func() bool { return size(log) == 0 })
	// It takes the mode away. The next start gives it back.
	asSite(t, spec, "chmod 0 "+log+" "+log+".1")
	if out := programOutput(t, spec, "talks"); out.State != api.ProgramRuns {
		t.Errorf("%+v", out.ProgramStatus)
	}
	mustSetPrograms(t, spec, []string{"talks 1 echo again; exec sleep 1000"})
	eventually(t, "it writes again", func() bool { return strings.HasSuffix(string(programOutput(t, spec, "talks").Output), "again\n") })
	mustSetPrograms(t, spec, nil, "talks")
	for _, path := range []string{log, log + ".1"} {
		if exists(path)() {
			t.Errorf("%s is left", path)
		}
	}
}

// checkRestlessProgram has the site do what it can to keep the server busy or waiting.
func checkRestlessProgram(t *testing.T, a, b api.SiteSpec) {
	t.Helper()
	// It uses up all processes that it may have, and does not want to end.
	mustSetPrograms(t, a, []string{"many 180 trap '' TERM; for i in $(seq 3000); do sleep 1000 & done 2>/dev/null; while :; do wait; sleep 1; done"})
	group := "/sys/fs/cgroup" + property(t, "sp-site-"+a.User.String()+".slice", "ControlGroup") + "/pids.current"
	eventually(t, "it has all processes", func() bool { return inFile(group, "102")() })
	usual := took(func() { mustApply(t, b) })
	done := make(chan time.Duration, 1)
	go func() { done <- took(func() { mustSetPrograms(t, a, nil, "many") }) }()
	time.Sleep(time.Second)
	for range 5 {
		if waited := took(func() { mustApply(t, b) }); waited > usual+5*time.Second {
			t.Errorf("another site has waited for %s, and usually takes %s", waited, usual)
		}
	}
	if lasted := <-done; lasted > 45*time.Second {
		t.Errorf("a program that does not want to end has gone after %s", lasted)
	}
	if exists("/etc/systemd/system/" + programUnit(a, "many"))() {
		t.Error("it is left")
	}

	// It ends its program all the time, and has it restarted as often as it can.
	mustSetPrograms(t, a, []string{"short 1 echo start >>starts.txt; exec sleep 1000"})
	unit := programUnit(a, "short")
	eventually(t, "it runs", func() bool { return property(t, unit, "ActiveState") == "active" })
	for since := time.Now(); time.Since(since) < 10*time.Second; time.Sleep(20 * time.Millisecond) {
		asSite(t, a, "pkill -KILL -x sleep")
	}
	if n := strings.Count(string(readOptional("/var/www/a.test/starts.txt")), "start"); n < 3 || n > 7 {
		t.Errorf("%d starts in 10 seconds", n)
	}
	mustApply(t, b)
	checkHealthy(t, b)
	mustSetPrograms(t, a, nil, "short")

	// Its PHP leaves no room for its program. The page says that it cannot be started, and it is not tried all
	// the time.
	filler := "/run/sp-test-fill.sh"
	write(t, filler, "trap '' TERM\nwhile :; do sleep 1000 & done 2>/dev/null\n")
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-filler", "--slice=sp-site-"+a.User.String()+".slice", "--uid="+a.User.String(), "/bin/bash", filler)
	time.Sleep(5 * time.Second)
	mustSetPrograms(t, a, []string{"crowded 1 exec sleep 1000"})
	within(t, 30*time.Second, "it cannot be started", func() bool { return programState(t, a, "crowded") == api.ProgramBroken })
	time.Sleep(20 * time.Second)
	if n, err := strconv.Atoi(property(t, programUnit(a, "crowded"), "NRestarts")); err != nil || n < 2 || n > 7 {
		t.Errorf("%d attempts within half a minute, %v", n, err)
	}
	output(t, "/usr/bin/systemctl", "kill", "--signal=KILL", "sp-test-filler.service")
	within(t, 80*time.Second, "it runs once there is room", func() bool { return programState(t, a, "crowded") == api.ProgramRuns })
	mustSetPrograms(t, a, nil, "crowded")
}

func TestProgramsAndRestore(t *testing.T) {
	webServer(t)
	needCron(t)
	needBackups(t)
	spec, password := shop(t, "shop.test", "8.4", "shop")
	other := phpSpec(t, "other.test", "8.4")
	mustApply(t, other)
	// It does not want to end, and writes into the files and the database all the time.
	put(t, spec, "busy.php", `<?php pcntl_signal(SIGTERM, SIG_IGN); $c = require __DIR__ . '/config.php';
// Each start has another one. The number of the process is often the same, in a namespace of its own. The files
// are found by the path each time: after a restore, the previous directory is another one.
$token = bin2hex(random_bytes(8)); $db = null; file_put_contents('/tmp/token', $token); echo $token, "\n";
while (true) {
    file_put_contents('/var/www/shop.test/written', $token . "\n", FILE_APPEND);
    try {
        $db ??= new PDO('mysql:unix_socket=/run/mysqld/mysqld.sock;dbname=' . $c['database'], $c['user'], $c['password']);
        $db->exec('CREATE TABLE IF NOT EXISTS written (token VARCHAR(20))'); $db->exec("INSERT INTO written VALUES ('$token')");
    } catch (Throwable $e) { $db = null; }
    usleep(20000);
}`)
	mustRun(t, "backup", "run")
	mustSetPrograms(t, spec, []string{"busy 180 php busy.php", "off off 10 true"})
	unit := programUnit(spec, "busy")
	works := func() bool { return exists("/var/www/shop.test/written")() }
	token := func() string {
		words := strings.Fields(string(programOutput(t, spec, "busy").Output))
		if len(words) == 0 {
			t.Fatal("the program has not begun")
		}
		return words[len(words)-1]
	}
	// writers are the starts of the program that have written into the files and into the database.
	writers := func() (files, tables []string) {
		files = slices.Compact(slices.Sorted(slices.Values(strings.Fields(string(readOptional("/var/www/shop.test/written"))))))
		out := client(t, spec, "socket", "shop", password, "USE shop; SELECT DISTINCT token FROM written")
		for _, word := range strings.Fields(out) {
			if len(word) == 16 {
				tables = append(tables, word)
			}
		}
		return files, tables
	}
	changeShop(t, spec, "shop", password)

	restore := func(files, databases bool, want string) {
		t.Helper()
		eventually(t, "it writes", works)
		pid, before := mainPIDs(t, unit)[unit], token()
		if a, b := writers(); !slices.Contains(a, before) || !slices.Contains(b, before) {
			t.Errorf("%s has written neither into the files nor the database, so this proves nothing: %q, %q", before, a, b)
		}
		list := siteBackups(t, spec)
		slices.Reverse(list.Snapshots) // the oldest one
		done := make(chan error, 1)
		began := time.Now()
		go func() {
			_, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: api.BackupLocal, Snapshot: list.Snapshots[0].ID, Files: files, Databases: databases})
			done <- err
		}()
		// Meanwhile another site is changed, over and over.
		worst, stopped := time.Duration(0), false
		var err error
		for going := true; going; {
			select {
			case err = <-done:
				going = false
			case <-time.After(200 * time.Millisecond):
				worst = max(worst, took(func() { mustApply(t, other) }))
				// What the page would say meanwhile. Its own time are three hours.
				list, err := call[api.ProgramsStatus](t, api.OpProgramsStatus, api.SiteRef{Domain: spec.Domain})
				if err != nil || len(list.Programs) != 2 {
					t.Errorf("programs.status during a restore: %+v, %v", list, err)
					continue
				}
				switch busy := list.Programs[0]; {
				case busy.State == api.ProgramFinishing && time.Until(busy.Until) > 36*time.Second:
					t.Errorf("a program that has half a minute may work until %s", busy.Until)
				case busy.State == api.ProgramOff && !busy.Restoring:
					t.Error("nobody says that a restore has stopped the program")
				case busy.State == api.ProgramOff:
					stopped = true
				}
			}
		}
		lasted := time.Since(began)
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		if lasted < 30*time.Second || lasted > 100*time.Second || worst > 20*time.Second {
			t.Errorf("the restore has taken %s, and another site up to %s", lasted, worst)
		}
		t.Logf("a restore with a program that does not want to end: %s; another site was applied within %s; its page was seen without the program: %v", lasted, worst, stopped)
		if out := programOutput(t, spec, "busy"); out.Restoring {
			t.Error("after the restore the program still waits for it")
		}
		checkNoLeftovers(t)
		checkHealthy(t, spec)
		checkShop(t, spec, want)
		if now := mainPIDs(t, unit)[unit]; now == pid {
			t.Error("the program goes on as if nothing had happened")
		}
		// Whatever was restored, nothing of the one before is in it.
		within(t, 20*time.Second, "the next one writes", func() bool {
			a, b := writers()
			return token() != before && slices.Contains(a, token()) && slices.Contains(b, token())
		})
		a, b := writers()
		if files && !slices.Equal(a, []string{token()}) {
			t.Errorf("the restored files have what %q have written, and not only %s", a, token())
		}
		if databases && !slices.Equal(b, []string{token()}) {
			t.Errorf("the restored database has what %q have written, and not only %s", b, token())
		}
	}
	restore(true, false, "apple,pear one")
	restore(false, true, "apple one")
	restore(true, true, "apple one")

	// A restore that fails leaves it running.
	uid := siteUser(t, spec).Uid
	began := time.Now()
	mustDelete(t, spec)
	if lasted := time.Since(began); lasted > 100*time.Second {
		t.Errorf("the deletion has taken %s", lasted)
	}
	if left := remains(t, spec, uid); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	mustRun(t, "backup", "restore", "--site", "shop.test")
	checkHealthy(t, spec)
	eventually(t, "it is back and writes", func() bool { return works() && programState(t, spec, "busy") == api.ProgramRuns })
	if state := programState(t, spec, "off"); state != api.ProgramOff {
		t.Errorf("the one that was off is %s", state)
	}
	// Somebody disables a site that was taken over. Its programs have half a minute, whatever their time is and
	// also if they were asked to end before. Nobody waits for that.
	restartProgram(t, spec, "busy")
	eventually(t, "it is finishing", func() bool { return programState(t, spec, "busy") == api.ProgramFinishing })
	spec.Enabled = false
	began = time.Now()
	if lasted := took(func() { mustApply(t, spec) }); lasted > 10*time.Second {
		t.Errorf("disabling the site has taken %s", lasted)
	}
	if state := programState(t, spec, "busy"); state != api.ProgramFinishing {
		t.Errorf("in a disabled site it is %s", state)
	}
	checkHealthy(t, spec)
	var said time.Time
	within(t, 8*time.Second, "the time that is said follows", func() bool {
		said = programOutput(t, spec, "busy").Until
		return !said.IsZero() && time.Until(said) < 40*time.Second
	})
	within(t, time.Minute, "it has ended", func() bool { return programState(t, spec, "busy") == api.ProgramOff })
	endsAsSaid(t, "in a disabled site", said, time.Now())
	if lasted := time.Since(began); lasted < 25*time.Second || lasted > 42*time.Second {
		t.Errorf("a program of a disabled site has ended after %s", lasted)
	}
	if left := asSite(t, spec, "pgrep -u $(id -u) -f busy.php"); strings.Contains(left, "\n1") {
		t.Errorf("processes are left: %s", left)
	}
	checkHealthy(t, spec)
	spec.Enabled = true
	mustApply(t, spec)
	eventually(t, "it runs again", func() bool { return programState(t, spec, "busy") == api.ProgramRuns })
	checkHealthy(t, spec)

	// Enabled again before the half minute is over, it has its three hours again.
	this := token()
	restartProgram(t, spec, "busy")
	eventually(t, "it is finishing", func() bool { return programState(t, spec, "busy") == api.ProgramFinishing })
	spec.Enabled = false
	mustApply(t, spec)
	began = time.Now()
	within(t, 8*time.Second, "the time that is said follows once more", func() bool {
		said = programOutput(t, spec, "busy").Until
		return !said.IsZero() && time.Until(said) < 40*time.Second
	})
	spec.Enabled = true
	mustApply(t, spec)
	within(t, 8*time.Second, "it has its own time again", func() bool { return time.Until(programOutput(t, spec, "busy").Until) > 2*time.Hour })
	time.Sleep(time.Until(began.Add(45 * time.Second)))
	if now, state := token(), programState(t, spec, "busy"); now != this || state != api.ProgramFinishing {
		t.Errorf("45 seconds after the site was disabled and enabled again it is %s, and the start %s and not %s", state, now, this)
	}
}

const programsState = "/var/lib/sp-test-programs" // from before a restart of the server

// The server restarts while programs work that have three hours for that. Each has ten minutes, which are one
// here. MariaDB stays that long, and the journal tells how each has ended.
func TestProgramsAndReboot(t *testing.T) {
	spec := phpSpec(t, "a.test", "8.4")
	if data, err := os.ReadFile(programsState); err == nil {
		programsAfterReboot(t, spec, string(data))
		return
	}
	webServer(t)
	mustApply(t, spec)
	put(t, spec, "never.sh", "trap '' TERM\n[ ! -e last-$1 ] || mv last-$1 before-$1\necho \"$1 begins\" >>events.txt\nwhile :; do sleep 0.2; date +%s >last-$1.new; mv last-$1.new last-$1; done\n")
	put(t, spec, "clean.sh", `echo "clean begins" >>events.txt
finish() {
	for i in $(seq 25); do sleep 1; php -r 'fsockopen("unix:///run/mysqld/mysqld.sock") or exit(1);' && echo "$i" >last; done
	echo "clean is done" >>events.txt
	exit 0
}
trap finish TERM
while :; do sleep 0.1; done
`)
	mustSetPrograms(t, spec, []string{"never 180 exec bash never.sh never", "finishing 180 exec bash never.sh finishing", "clean 180 exec bash clean.sh", "off off 10 exec bash never.sh off"})
	eventually(t, "all run", func() bool { return strings.Count(string(readOptional("/var/www/a.test/events.txt")), "begins") == 3 })
	end := api.ProgramDir + "/end"
	script := string(readOptional(end))
	short := strings.Replace(script, "down=$((now + 10 * 60))", "down=$((now + 60))", 1)
	if short == script {
		t.Fatal("the script has no such limit")
	}
	if err := sysruntest.WriteProgram(end, []byte(short), 0o700); err != nil {
		t.Fatal(err)
	}
	// This one was asked to end long before.
	asSite(t, spec, "echo restart >>/var/www/a.test/events.txt")
	restartProgram(t, spec, "finishing")
	eventually(t, "it is finishing", func() bool { return programState(t, spec, "finishing") == api.ProgramFinishing })
	// A deployment and somebody in the panel ask for a restart when the server goes down already. That must not
	// take the time of a program away.
	const late = "/root/sp-test-late"
	write(t, late+".sh", `until [ "$(systemctl is-system-running)" = stopping ]; do sleep 0.02; done
for i in $(seq 600); do
	cat `+programEnds+"/"+programUnit(spec, "finishing")+`.until >`+late+`.new && mv `+late+`.new `+late+`.until
	[ "$i" -le 30 ] || { sleep 0.1; continue; }
	setpriv --reuid=`+spec.User.String()+` --regid=`+spec.User.String()+` --clear-groups `+reloadCommand+`
	systemctl --no-block --job-mode=ignore-dependencies restart `+programUnit(spec, "clean")+`
	sync
done
`)
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-late", "--property=DefaultDependencies=no", "--property=StandardOutput=file:"+late+".txt", "--property=StandardError=file:"+late+".txt", "/bin/bash", late+".sh")
	boot := bootID(t)
	data, err := json.Marshal([]string{boot, strconv.FormatInt(time.Now().Unix(), 10)})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{programsState: string(data), ownRebootFile: boot, rebootFile: ""} {
		write(t, path, content)
	}
	output(t, "/usr/bin/sync")
	if !t.Failed() {
		output(t, "/usr/bin/systemctl", "reboot")
	}
}

func programsAfterReboot(t *testing.T, spec api.SiteSpec, before string) {
	var state []string
	if err := json.Unmarshal([]byte(before), &state); err != nil {
		t.Fatal(err)
	}
	if bootID(t) == state[0] {
		t.Fatal("the server has not restarted")
	}
	// They start once MariaDB is there, which can be after this test, and put away then what they have written before.
	within(t, time.Minute, "the programs have begun again", func() bool {
		return exists("/var/www/a.test/before-never")() && exists("/var/www/a.test/before-finishing")()
	})
	events := strings.Fields(strings.ReplaceAll(string(readOptional("/var/www/a.test/events.txt")), " ", "_"))
	_, after, _ := strings.Cut(strings.Join(events, " "), "restart ")
	if first, _, _ := strings.Cut(after, " "); first != "clean_is_done" {
		t.Errorf("the one that could finish its work has not: %q", events)
	}
	if last := strings.TrimSpace(string(readOptional("/var/www/a.test/last"))); last != "25" {
		t.Errorf("MariaDB was only there for %s of 25 seconds", last)
	}
	journal := output(t, "/usr/bin/journalctl", "--boot=-1", "--output=short-unix", "--no-hostname")
	at := func(text string) (seconds int) {
		for line := range strings.Lines(journal) {
			if strings.Contains(line, text) {
				number, _, _ := strings.Cut(line, ".")
				seconds, _ = strconv.Atoi(number)
			}
		}
		if seconds == 0 {
			t.Errorf("the journal does not have %q", text)
		}
		return seconds
	}
	asked, err := strconv.Atoi(state[1])
	if err != nil {
		t.Fatal(err)
	}
	// What the page would have said last about the one that was finishing long before.
	if words := strings.Fields(string(readOptional("/root/sp-test-late.until"))); len(words) != 2 {
		t.Errorf("nobody has said until when it may work: %q", words)
	} else if said, err := strconv.Atoi(words[1]); err != nil {
		t.Error(err)
	} else if end, err := strconv.Atoi(strings.TrimSpace(string(readOptional("/var/www/a.test/before-finishing")))); err == nil {
		endsAsSaid(t, "when the server restarts", time.Unix(int64(said), 0), time.Unix(int64(end), 0))
	}
	last := 0
	for _, name := range []string{"never", "finishing"} {
		end, err := strconv.Atoi(strings.TrimSpace(string(readOptional("/var/www/a.test/before-" + name))))
		if err != nil || end-asked < 45 || end-asked > 85 {
			t.Errorf("%s has ended after %d s, %v", name, end-asked, err)
		}
		last = max(last, end)
	}
	if stopped := at("Stopped mariadb.service"); stopped < last {
		t.Error("MariaDB has ended before the programs")
	}
	if tried := string(readOptional("/root/sp-test-late.txt")); !strings.Contains(tried, "is destructive") {
		t.Errorf("nobody has asked for a restart in the last moment, so this proves nothing about it: %q", tried)
	}
	startAgent(t)
	eventually(t, "all run again", func() bool {
		return programState(t, spec, "never") == api.ProgramRuns && programState(t, spec, "finishing") == api.ProgramRuns && programState(t, spec, "clean") == api.ProgramRuns
	})
	if out := programOutput(t, spec, "never"); out.Crashes != 0 || out.LastEnd != nil {
		t.Errorf("%+v", out.ProgramStatus)
	}
	if state := programState(t, spec, "off"); state != api.ProgramOff {
		t.Errorf("the one that was off is %s", state)
	}
}

// asAdministrator types a command as root.
func asAdministrator(t *testing.T, command string) {
	t.Helper()
	root := exec.Command("/bin/bash", "-s")
	root.Stdin = strings.NewReader(command)
	if out, err := root.CombinedOutput(); err != nil {
		t.Errorf("%s: %v, %s", command, err, out)
	}
}

// The package is removed, and then programs go on, start again after they have ended, and with the server.
func TestProgramsWithoutThePanel(t *testing.T) {
	spec := installedSite(t)
	put(t, spec, "tick.sh", "echo begins >>ticks.txt\ntrap 'echo asked >>ticks.txt; sleep 1; exit 0' TERM\nwhile :; do sleep 0.1; done\n")
	mustSetPrograms(t, spec, []string{"tick 10 exec bash tick.sh", "still 10 echo begins >>still.txt; exec sleep 100000"})
	unit := programUnit(spec, "tick")
	pid := mainPIDs(t, unit)[unit]
	begins := func() int { return strings.Count(string(readOptional("/var/www/package.test/ticks.txt")), "begins") }
	eventually(t, "it runs", func() bool { return begins() == 1 })
	still := func() int { return strings.Count(string(readOptional("/var/www/package.test/still.txt")), "begins") }
	eventually(t, "the other one runs", func() bool { return still() == 1 })
	// Neither a new version nor its removal is a reason to restart it.
	aptGet(t, "install", "--reinstall", "/tmp/simple-panel_new.deb")
	time.Sleep(3 * time.Second)
	// A pause that begins with the panel ends without it.
	if out := asSite(t, spec, "/usr/bin/simple-panel program stop still"); !strings.Contains(out, "still is paused.") {
		t.Errorf("%q", out)
	}
	removed := strings.ReplaceAll(aptGet(t, "remove", "simple-panel"), "\r", "") // dpkg writes to a terminal of apt
	if exists("/usr/bin/simple-panel")() {
		t.Fatal("the panel is still there")
	}
	time.Sleep(time.Second)
	if now := property(t, unit, "MainPID"); now != pid || begins() != 1 {
		t.Errorf("the program was restarted: %s, then %s", pid, now)
	}
	output(t, "/usr/bin/pkill", "-KILL", "-f", "^bash tick.sh")
	within(t, 20*time.Second, "it starts again after a crash", func() bool { return begins() == 2 })
	// The removal has said what root has to do from now on: after a deployment, and for a program that is paused.
	said := func(begins string) string {
		t.Helper()
		_, rest, ok := strings.Cut(removed, "\n  "+begins)
		line, _, _ := strings.Cut(rest, "\n")
		if !ok {
			t.Fatalf("the removal does not say %s: %s", begins, removed)
		}
		return strings.NewReplacer("USER", spec.User.String(), "DOMAIN", spec.Domain.String(), "NAME", "still").Replace(begins + line)
	}
	asAdministrator(t, said("systemctl reload "))
	asAdministrator(t, said("systemctl --job-mode"))
	within(t, 20*time.Second, "it starts again", func() bool { return begins() == 3 })
	if ticks := string(readOptional("/var/www/package.test/ticks.txt")); !strings.HasSuffix(ticks, "begins\nasked\nbegins\n") {
		t.Errorf("%q", ticks)
	}
	time.Sleep(5 * time.Second)
	if still() != 1 {
		t.Error("a pause has ended with the removal of the panel, or with a restart")
	}
	asAdministrator(t, said("truncate "))
	within(t, 20*time.Second, "the paused one goes on", func() bool { return still() == 2 })
	if property(t, unit, "UnitFileState") != "enabled" {
		t.Error("it does not start with the server")
	}
	left, err := filepath.Glob(programEnds + "/*")
	if err != nil || len(left) != 1 { // only one has crashed
		t.Errorf("%q, %v", left, err)
	}
}
