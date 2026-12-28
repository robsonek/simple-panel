//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const programCommand = "/usr/bin/simple-panel program "

// pausedWork are the jobs of the two workers of programs_test.go in the test below.
type pausedWork struct {
	t    *testing.T
	spec api.SiteSpec
}

func (w pausedWork) events() []string {
	return strings.Split(strings.TrimSpace(string(readOptional("/var/www/a.test/done.txt"))), "\n")
}

func (w pausedWork) happened(event string) func() bool {
	return func() bool { return slices.Contains(w.events(), event) }
}

// asks gives a worker a job that takes so many seconds.
func (w pausedWork) asks(kind, job string, seconds int) {
	w.t.Helper()
	put(w.t, w.spec, "jobs/"+kind+"/"+job+".job", fmt.Sprint(seconds))
}

func (w pausedWork) begins(kind, job, release string) {
	w.t.Helper()
	within(w.t, 30*time.Second, kind+" begins "+job, w.happened(kind+" "+job+" begins with "+release))
}

// once makes sure that a job was done from its beginning to its end, one time.
func (w pausedWork) once(kind, job, release string) {
	w.t.Helper()
	within(w.t, 30*time.Second, kind+" has done "+job, w.happened(kind+" "+job+" is done"))
	var mine []string
	for _, event := range w.events() {
		if rest, ok := strings.CutPrefix(event, kind+" "+job+" "); ok {
			mine = append(mine, rest)
		}
	}
	if want := []string{"begins with " + release, "is done"}; !slices.Equal(mine, want) {
		w.t.Errorf("%s %s: %q, want %q", kind, job, mine, want)
	}
}

// stands makes sure that nobody begins a job, and that the agent says why.
func (w pausedWork) stands(what, kind, job string) {
	w.t.Helper()
	time.Sleep(5 * time.Second)
	if out := strings.Join(w.events(), "\n"); strings.Contains(out, kind+" "+job+" begins") {
		w.t.Errorf("%s: %s works although it is paused", what, kind)
	}
	if out := programOutput(w.t, w.spec, kind); out.State != api.ProgramPaused || time.Since(out.Since) > time.Hour || time.Since(out.Since) < 0 {
		w.t.Errorf("%s: %s is %s since %s", what, kind, out.State, out.Since)
	}
}

const pausedState = "/var/lib/sp-test-paused" // from before a restart of the server

// A program that has nothing to do with the project goes on over whatever gives the others new code. And the site
// has its own programs stand still while it changes something, from wherever its code runs.
func TestProgramsThatStayAndPause(t *testing.T) {
	spec := phpSpec(t, "a.test", "8.4")
	w := pausedWork{t, spec}
	if before, err := os.ReadFile(pausedState); err == nil {
		pausedAfterReboot(t, w, string(before))
		return
	}
	webServer(t)
	needCron(t)
	needSandbox(t)
	outsideNetwork(t)
	mustApply(t, spec)
	put(t, spec, "public/shell.php", shell)
	put(t, spec, "worker.php", programWorker)
	put(t, spec, "master.php", programMaster)
	put(t, spec, "chat.php", `<?php file_put_contents('chat.txt', PHP_VERSION . "\n", FILE_APPEND); while (true) sleep(1);`)
	put(t, spec, "release", "0")
	for _, kind := range []string{"queue", "horizon"} {
		w.asks(kind, "first", 0)
	}
	mustSetPrograms(t, spec, []string{"queue 1 php worker.php queue", "horizon 5 php master.php horizon", "chat apart 5 php chat.php"})
	w.once("queue", "first", "0")
	w.once("horizon", "first", "0")
	chats := func() []string { return strings.Fields(string(readOptional("/var/www/a.test/chat.txt"))) }
	eventually(t, "the one that is apart runs", func() bool { return len(chats()) == 1 })
	checkHealthy(t, spec)

	checkApartStays(t, w, chats)
	spec.PHP.Version = parse(t, ident.ParsePHPVersion, "8.5") // which checkApartStays has given it
	w.spec = spec

	ola := reloadVisitor(t, spec, "ola")
	session := func(command string) string {
		t.Helper()
		out, code := ola.run(command)
		if code != 0 {
			t.Fatalf("%s: exit %d %q", command, code, out)
		}
		return out
	}
	checkPauses(t, w, session)
	checkPauseFromEverywhere(t, w)

	// The server restarts during a pause.
	session("simple-panel program stop queue")
	put(t, spec, "release", "reboot")
	w.asks("queue", "reboot", 0)
	w.stands("before a restart of the server", "queue", "reboot")
	data, err := json.Marshal(bootID(t))
	if err != nil {
		t.Fatal(err)
	}
	write(t, pausedState, string(data))
	write(t, rebootFile, "")
	output(t, "/usr/bin/sync")
}

func pausedAfterReboot(t *testing.T, w pausedWork, before string) {
	var boot string
	if err := json.Unmarshal([]byte(before), &boot); err != nil {
		t.Fatal(err)
	}
	if bootID(t) == boot {
		t.Fatal("the server has not restarted")
	}
	startAgent(t)
	w.asks("horizon", "after", 0)
	w.once("horizon", "after", "reboot")
	w.stands("after a restart of the server", "queue", "reboot")
	if out := asSite(t, w.spec, programCommand+"start queue"); out != "queue runs.\n" {
		t.Errorf("%q", out)
	}
	w.once("queue", "reboot", "reboot")
}

// checkApartStays does all that has a program load new code, up to PHP 8.5 for the site.
func checkApartStays(t *testing.T, w pausedWork, chats func() []string) {
	t.Helper()
	spec := w.spec
	unit := programUnit(spec, "chat")
	run := func(name string) string { return property(t, programUnit(spec, name), "InvocationID") }
	chat := run("chat")
	stays := func(what string, do func()) {
		t.Helper()
		started := map[string]string{"queue": run("queue"), "horizon": run("horizon")}
		do()
		for kind, before := range started {
			within(t, 30*time.Second, what+": "+kind+" starts again", func() bool { return run(kind) != before && programState(t, spec, kind) == api.ProgramRuns })
		}
		if run("chat") != chat || len(chats()) != 1 {
			t.Errorf("%s: the one that is apart was started again: %q", what, chats())
		}
		checkHealthy(t, spec)
	}
	stays("a reload", func() {
		if out, want := asSite(t, spec, reloadCommand), reloaded+"Programs that start again with the new files, each once it has finished what it is doing: horizon, queue.\n"; out != want {
			t.Errorf("it says %q, want %q", out, want)
		}
	})
	aptGet(t, "install", "--reinstall", "php8.4-cli", "php8.4-common")
	stays("an update of PHP", func() {
		var said []string
		agent.New(sysrun.Exec{}).Refresh(t.Context(), func(_ bool, line string) { said = append(said, line) })
		if text := strings.Join(said, "\n"); !strings.Contains(text, unit+" goes on with a replaced ") || !strings.Contains(text, programUnit(spec, "queue")+" starts again once") {
			t.Errorf("the refresh says:\n%s", text)
		}
	})
	stays("another version of PHP", func() {
		spec.PHP.Version = parse(t, ident.ParsePHPVersion, "8.5")
		mustApply(t, spec)
	})
	if got := chats(); !strings.HasPrefix(got[0], "8.4.") {
		t.Errorf("it runs PHP %q", got)
	}

	// The site restarts one alone, also this one, and then it has what is new.
	queue := run("queue")
	if out := asSite(t, spec, programCommand+"restart chat"); !strings.HasSuffix(out, "chat has started again.\n") {
		t.Errorf("%q", out)
	}
	// The command says so once PHP was started, which writes its line a moment later.
	eventually(t, "the one that is apart runs again", func() bool { return len(chats()) >= 2 })
	if got := chats(); len(got) != 2 || !strings.HasPrefix(got[1], "8.5.") {
		t.Errorf("it runs PHP %q", got)
	}
	// The other way round: one that is there gets apart, and none starts again because of that.
	mustSetPrograms(t, spec, []string{"queue apart 1 php worker.php queue", "chat 5 php chat.php"})
	if out := asSite(t, spec, reloadCommand); !strings.HasSuffix(out, ": chat, horizon.\n") {
		t.Errorf("the reload says %q", out)
	}
	within(t, 20*time.Second, "the one that is not apart any more starts again", func() bool { return len(chats()) == 3 })
	if run("queue") != queue {
		t.Error("the one that is apart now was started again")
	}
	mustSetPrograms(t, spec, []string{"queue 1 php worker.php queue", "chat apart 5 php chat.php"})
	// With a unit that somebody has deleted, the site goes on to reload its PHP.
	mustSetPrograms(t, spec, []string{"gone 1 exec sleep 1000"})
	output(t, "/usr/bin/systemctl", "stop", "--job-mode=ignore-dependencies", programUnit(spec, "gone"))
	output(t, "/usr/bin/systemctl", "disable", programUnit(spec, "gone"))
	if err := os.Remove("/etc/systemd/system/" + programUnit(spec, "gone")); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	if out := asSite(t, spec, reloadCommand); !strings.HasPrefix(out, reloaded) {
		t.Errorf("without the unit of a program: %q", out)
	}
	mustSetPrograms(t, spec, nil, "gone")
	checkHealthy(t, spec)
}

// checkPauses pauses the worker and the stand-in for Horizon at work, with everything that can come in between.
func checkPauses(t *testing.T, w pausedWork, session func(string) string) {
	t.Helper()
	spec := w.spec
	runs := func(kind string) {
		t.Helper()
		eventually(t, kind+" runs", func() bool { return programState(t, spec, kind) == api.ProgramRuns })
	}
	for _, kind := range []string{"queue", "horizon", "chat"} {
		runs(kind)
	}
	time.Sleep(time.Second) // the script says so a moment later than systemd
	if out := session("simple-panel program list"); strings.Join(strings.Fields(out), " ") != "chat running horizon running queue running" {
		t.Errorf("the list: %q", out)
	}
	if out := session("simple-panel help"); !strings.HasPrefix(out, "usage: simple-panel site reload\n") || strings.Contains(out, "backup") {
		t.Errorf("the help for a site: %q", out)
	}
	for _, kind := range []string{"queue", "horizon"} {
		put(t, spec, "release", "1")
		session("simple-panel program restart " + kind)
		w.asks(kind, "pause", 80) // longer than the queue has for a restart
		w.begins(kind, "pause", "1")
		put(t, spec, "release", "2")
		out, lasted := "", make(chan time.Duration, 1)
		go func() { lasted <- took(func() { out = asSite(t, spec, programCommand+"stop "+kind) }) }()
		within(t, 10*time.Second, kind+" is asked to end", func() bool { return programState(t, spec, kind) == api.ProgramPausing })
		if text := session("simple-panel program list"); !strings.Contains(text, "finishing its work, then paused") {
			t.Errorf("the list while it finishes: %q", text)
		}
		w.asks(kind, "next", 0)
		if waited := <-lasted; waited < 60*time.Second || waited > 100*time.Second {
			t.Errorf("%s: the command has waited for %s", kind, waited)
		}
		if want := "Waiting until " + kind + " has finished what it is doing. This has no time limit.\n" + kind + " is paused. It starts again with: simple-panel program start " + kind + "\n"; out != want {
			t.Errorf("it says %q, want %q", out, want)
		}
		w.once(kind, "pause", "1")
		w.stands("after the command", kind, "next")
		// A deployment ends, and the one in the pause stays so. The others start again.
		if text := session("simple-panel site reload"); !strings.Contains(text, "Programs that are paused, and start with the new files after \"simple-panel program start\": "+kind+".\n") {
			t.Errorf("the reload says %q", text)
		}
		w.stands("after a reload", kind, "next")
		if text := session("simple-panel program list"); !strings.Contains(text, "paused since ") || strings.Count(text, "running") != 2 {
			t.Errorf("the list during a pause: %q", text)
		}
		put(t, spec, "release", "3")
		if text := session("simple-panel program start " + kind); text != kind+" runs.\n" {
			t.Errorf("the start says %q", text)
		}
		// As at the end of a deployment: at no moment of a reload may the pause be overlooked.
		for i := range 5 {
			session("simple-panel program stop " + kind)
			if text := session("simple-panel site reload >/dev/null && simple-panel program list && simple-panel program start --if-paused " + kind); !strings.Contains(text, " paused since ") || !strings.HasSuffix(text, kind+" runs.\n") {
				t.Errorf("reload %d with a pause: %q", i, text)
			}
		}
		if text := session("simple-panel program start --if-paused " + kind); text != "Nothing was started: "+kind+" is not paused.\n" {
			t.Errorf("without a pause it says %q", text)
		}
		w.once(kind, "next", "3")

		// A restart by the site cuts nothing off either, and the next job has the present release.
		w.asks(kind, "restart", 8)
		w.begins(kind, "restart", "3")
		put(t, spec, "release", "1")
		w.asks(kind, "restarted", 0)
		if text := session("simple-panel program restart " + kind); !strings.HasSuffix(text, kind+" has started again.\n") {
			t.Errorf("the restart says %q", text)
		}
		w.once(kind, "restart", "3")
		w.once(kind, "restarted", "1")
		runs(kind)
	}

	// Somebody ends the waiting. The pause stays, and a restart that comes then loses nothing either.
	session("simple-panel program restart queue") // it has another release since the last reload
	w.asks("queue", "left", 15)
	w.begins("queue", "left", "1")
	if out := asSite(t, spec, "timeout --signal=INT 4 "+programCommand+"stop queue"); !strings.Contains(out, "nobody waits any more. queue goes on finishing its work, and is paused after that.") {
		t.Errorf("it says %q", out)
	}
	session("simple-panel site reload")
	eventually(t, "it is finishing for the reload", func() bool { return programState(t, spec, "queue") == api.ProgramFinishing })
	w.once("queue", "left", "1")
	w.asks("queue", "later", 0)
	within(t, 30*time.Second, "it is paused", func() bool { return programState(t, spec, "queue") == api.ProgramPaused })
	w.stands("after both", "queue", "later")
	// A paused one is asked to end, and is gone at once.
	unit := programUnit(spec, "queue")
	if lasted := took(func() { output(t, "/usr/bin/systemctl", "stop", "--job-mode=ignore-dependencies", unit) }); lasted > 5*time.Second {
		t.Errorf("a paused program has ended after %s", lasted)
	}
	if out := asSite(t, spec, programCommand+"stop queue"); !strings.Contains(out, "queue is paused.") {
		t.Errorf("while its script does not run: %q", out)
	}
	output(t, "/usr/bin/systemctl", "start", unit)
	w.stands("after its script has started again", "queue", "later")
	// The panel ends the pause.
	restartProgram(t, spec, "queue")
	w.once("queue", "later", "1")
	runs("queue")
	if out := programOutput(t, spec, "queue"); out.Crashes != 0 {
		t.Errorf("a pause counts as a crash: %+v", out.ProgramStatus)
	}

	// Root does the same with the name of the site.
	if out := mustRun(t, "program", "stop", "a.test", "queue"); !strings.HasSuffix(string(out), "queue is paused. It starts again with: sudo simple-panel program start a.test queue\n") {
		t.Errorf("root: %q", out)
	}
	if state := programState(t, spec, "queue"); state != api.ProgramPaused {
		t.Errorf("paused by root it is %s", state)
	}
	if out := string(mustRun(t, "program", "list", "a.test")); !strings.Contains(out, "paused since ") {
		t.Errorf("root: %q", out)
	}
	mustRun(t, "program", "start", "a.test", "queue")
	mustRun(t, "program", "restart", "a.test", "queue")
	if out := string(mustRun(t, "site", "reload", "a.test")); !strings.HasPrefix(out, reloaded) || !strings.HasSuffix(out, ": horizon, queue.\n") {
		t.Errorf("root: %q", out)
	}
	runs("queue")
	pause := strings.TrimSuffix(programLog(spec, "queue"), ".log") + ".pause"
	cred := siteUser(t, spec)
	checkOwner(t, pause, cred.Uid, cred.Gid, 0o640)

	// What it says about one that is off, about none, and about what is not for a site.
	mustSetPrograms(t, spec, []string{"horizon off 5 php master.php horizon"})
	for command, want := range map[string]string{
		"program stop horizon": "horizon is off", "program start horizon": "horizon is off", "program restart horizon": "horizon is off",
		"program stop none": `there is no program "none". This site has: chat, horizon, queue`, "program stop ../x": "this is always about your own site",
		"program stop a.test queue": "this is always about your own site", "program x": "usage: simple-panel site reload",
		"site delete a.test --yes": "only the administrator of the server can use", "backup run": "only the administrator of the server can use",
	} {
		if out := asSite(t, spec, "/usr/bin/simple-panel "+command); !strings.Contains(out, want) || !strings.Contains(out, "exit status") {
			t.Errorf("%s: %q", command, out)
		}
	}
	mustSetPrograms(t, spec, []string{"horizon 5 php master.php horizon"})
	checkHealthy(t, spec)
}

// checkPauseFromEverywhere has PHP, a cron job and a program do it. Each has a sandbox of its own.
func checkPauseFromEverywhere(t *testing.T, w pausedWork) {
	t.Helper()
	spec := w.spec
	round := 0
	program := func(command string) string {
		round++
		answer := fmt.Sprintf("said%d.txt", round)
		put(t, spec, "once.sh", command+"\n")
		mustSetPrograms(t, spec, []string{fmt.Sprintf("other apart 1 bash once.sh >%s.new 2>&1; mv %s.new %s; exec sleep 900", answer, answer, answer)})
		within(t, time.Minute, "the program has an answer", exists("/var/www/a.test/"+answer))
		return string(readOptional("/var/www/a.test/" + answer))
	}
	cron := func(command string) string {
		os.Remove("/var/www/a.test/cron.txt")
		put(t, spec, "cron.sh", command+"\n")
		applyCron(t, spec, cronJobSpec(t, 1, never, "bash cron.sh >cron.new 2>&1; mv cron.new cron.txt"))
		startCron(t, spec, 1)
		within(t, time.Minute, "the cron job has an answer", exists("/var/www/a.test/cron.txt"))
		return string(readOptional("/var/www/a.test/cron.txt"))
	}
	for where, way := range map[string]func(string) string{"PHP": func(command string) string { return php(t, spec, command) }, "a cron job": cron, "a program": program} {
		if out := way("simple-panel program stop queue"); !strings.Contains(out, "queue is paused.") {
			t.Errorf("%s: %q", where, out)
		}
		if state := programState(t, spec, "queue"); state != api.ProgramPaused {
			t.Errorf("%s: it is %s", where, state)
		}
		if out := way("simple-panel program start queue"); !strings.Contains(out, "queue runs.") {
			t.Errorf("%s: %q", where, out)
		}
		if state := programState(t, spec, "queue"); state != api.ProgramRuns {
			t.Errorf("%s: it is %s", where, state)
		}
		if out := way("simple-panel site reload"); !strings.Contains(out, reloaded) {
			t.Errorf("%s: %q", where, out)
		}
		eventually(t, "the worker runs", func() bool { return programState(t, spec, "queue") == api.ProgramRuns })
	}
	mustSetPrograms(t, spec, nil, "other")
}

// Whoever has taken over a site does to the files of a pause what he can, and to those of another site. Nothing of
// root follows him, and the other site does not notice.
func TestPausesBelongToTheirSite(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	w := pausedWork{t, spec}
	mustApply(t, spec)
	put(t, spec, "public/shell.php", shell)
	put(t, spec, "worker.php", programWorker)
	put(t, spec, "release", "0")
	w.asks("queue", "first", 0)
	mustSetPrograms(t, spec, []string{"queue 1 php worker.php queue"})
	w.once("queue", "first", "0")
	files := func(spec api.SiteSpec) (pause, state string) {
		log := strings.TrimSuffix(programLog(spec, "queue"), ".log")
		return log + ".pause", log + ".state"
	}
	pause, state := files(spec)
	b := phpSpec(t, "b.test", "8.4")
	mustApply(t, b)
	mustSetPrograms(t, b, []string{"queue 1 exec sleep 5000"})
	eventually(t, "the one of the other site runs", func() bool { return programState(t, b, "queue") == api.ProgramRuns })
	other := property(t, programUnit(b, "queue"), "InvocationID")
	theirs, _ := files(b)

	script := ""
	try := func(command string) { script += "if " + command + "; then echo 'DONE " + command + "'; fi\n" }
	for _, path := range []string{pause, state} {
		for _, command := range []string{"rm -f ", "ln -sf /etc/shadow ", "ln -sf " + theirs + " ", "touch /tmp/x && mv -f /tmp/x ", "mkfifo /tmp/y$RANDOM && mv -T /tmp/y* ", "mkdir -p /tmp/z && mv -T /tmp/z "} {
			try(command + path)
		}
	}
	for _, command := range []string{"echo 1 >" + theirs, "cat " + theirs, "ls /var/log/simple-panel/sites/b.test", programCommand + "stop b.test queue", programCommand + "list b.test"} {
		try(command)
	}
	put(t, spec, "replace.sh", script+"echo end\n")
	for where, way := range map[string]func(string) string{"PHP": func(command string) string { return php(t, spec, command) }, "outside of a sandbox": func(command string) string { return asSite(t, spec, command) }} {
		if out := way("bash /var/www/a.test/replace.sh 2>&1"); strings.Contains(out, "DONE") || !strings.Contains(out, "end") {
			t.Errorf("%s: %s", where, out)
		}
	}
	cred := siteUser(t, spec)
	for _, path := range []string{pause, state} {
		checkOwner(t, path, cred.Uid, cred.Gid, 0o640)
	}

	// Files that look as if they had ten terabytes: nobody reads them.
	asSite(t, spec, "truncate -s 10T "+pause+" "+state)
	if lasted := took(func() { programState(t, spec, "queue"); mustRun(t, "program", "list", "a.test") }); lasted > 5*time.Second {
		t.Errorf("to ask for the state has taken %s", lasted)
	}
	restartProgram(t, spec, "queue")
	eventually(t, "it runs again", func() bool {
		info, err := os.Stat(pause)
		return err == nil && info.Size() == 0 && programState(t, spec, "queue") == api.ProgramRuns && strings.TrimSpace(string(readOptional(state))) == "runs"
	})

	// Another process of the site has the lock for good, and the modes are gone. It starts nevertheless, a moment
	// later, and ends as soon as before.
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-lock", "--uid="+spec.User.String(), "/usr/bin/flock", state, "/usr/bin/sleep", "1000")
	asSite(t, spec, "chmod 0 "+pause+" "+state)
	w.asks("queue", "locked", 0)
	restartProgram(t, spec, "queue")
	within(t, 20*time.Second, "it works without the lock", w.happened("queue locked is done"))
	if lasted := took(func() {
		output(t, "/usr/bin/systemctl", "restart", "--job-mode=ignore-dependencies", programUnit(spec, "queue"))
	}); lasted > 15*time.Second {
		t.Errorf("it has started again after %s", lasted)
	}
	output(t, "/usr/bin/systemctl", "stop", "sp-test-lock.service")
	restartProgram(t, spec, "queue")
	within(t, 20*time.Second, "it runs with the lock", func() bool { return strings.TrimSpace(string(readOptional(state))) == "runs" })
	time.Sleep(time.Second)
	if out := asSite(t, spec, programCommand+"list"); !strings.HasSuffix(out, "running\n") {
		t.Errorf("the list: %q", out)
	}

	if now := property(t, programUnit(b, "queue"), "InvocationID"); now != other || programState(t, b, "queue") != api.ProgramRuns || len(readOptional(theirs)) > 0 {
		t.Error("the program of the other site was changed")
	}
	checkHealthy(t, spec)
	checkHealthy(t, b)
}
