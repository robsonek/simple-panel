package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// pausing has a program with its script, which systemd would run, and the command for it, in a directory of its own.
// How both do with systemd, in a sandbox and with real programs, the tests in VMs try.
type pausing struct {
	t      *testing.T
	root   string
	env    []string
	client programClient
	pid    int      // of the script of the program, if it runs
	end    chan int // gets its exit code
}

// onlyLinux are commands of the script that other systems do not have, or not with these options.
var onlyLinux = map[string]string{
	"flock": `#!/usr/bin/perl
use Fcntl ":flock";
open(my $f, ">>&=", $ARGV[2]) or exit 66;
for (1 .. $ARGV[1] * 100) { exit 0 if flock($f, LOCK_EX | LOCK_NB); select(undef, undef, undef, 0.01) }
exit 1;
`,
	"stat": "#!/bin/sh\nexec /usr/bin/stat -f %z \"$3\"\n",
}

const pausingWork = "work"

func newPausing(t *testing.T) *pausing {
	t.Helper()
	domain, err := ident.ParseDomain("a.test")
	if err != nil {
		t.Fatal(err)
	}
	p := &pausing{t: t, root: t.TempDir()}
	p.client = newProgramClient(siteAccount{domain, "sp_a"}, false)
	p.client.commands, p.client.logs, p.client.wanted = filepath.Join(p.root, "commands"), filepath.Join(p.root, "logs"), filepath.Join(p.root, "wants")
	p.client.poll, p.client.late = 10*time.Millisecond, 10*time.Second
	path := os.Getenv("PATH")
	if runtime.GOOS != "linux" {
		for name, script := range onlyLinux {
			p.write("bin/"+name, script)
		}
		path = filepath.Join(p.root, "bin") + ":" + path
	}
	p.env = []string{"PATH=" + path, "HOME=" + p.root}
	script, err := os.ReadFile("../../internal/agent/templates/program-run.sh")
	if err != nil {
		t.Fatal(err)
	}
	// The last one is what has come to the first process of a namespace. Here that would be those of the system.
	if runtime.GOOS != "linux" {
		script = bytes.Replace(script, []byte(`head -c 1000 "/proc/$1/cmdline"`), []byte(`ps -o args= -p "$1"`), 1)
	}
	if _, err := os.Stat("/bin/dash"); err == nil { // which is the shell of Debian, and each one deals with signals in its own way
		script = bytes.Replace(script, []byte("#!/bin/sh\n"), []byte("#!/bin/dash\n"), 1)
	}
	p.write("run", strings.NewReplacer("/etc/simple-panel/programs/$user", p.client.commands, " --default-signal=INT,QUIT", "", "sleep 2", "sleep 0.1", "sleep 1 ", "sleep 0.1 ",
		"/proc/1/task/1/children", p.root+"/none").Replace(string(script)))
	// What systemd does: nothing of the program is left once its first process has ended.
	p.write("systemd", `#!/bin/bash
set -m
"$HOME/run" "$@" &
echo $! >"$HOME/pid.new"
mv "$HOME/pid.new" "$HOME/pid"
wait $!
code=$?
kill -KILL -- -$! 2>/dev/null
exit $code
`)
	// It says when it begins and when it ends, and works for as long as there is a file. It has no "$(" after the trap, and
	// neither may anything else that a test here asks to end once: bash 5.2 reads that again each time it runs it. If a
	// signal has come right before, it reads the action in the middle of that and as a part of it, complains about a
	// missing ")" and drops it: the program goes on for ever. This shows it, with no "trapped":
	// bash -c 'trap "echo trapped" TERM; x="$(kill -TERM $$)$(true)"'
	p.write("worker", `#!/bin/bash
work() {
	if { true >&9; } 2>/dev/null; then echo "has the lock of the script" >>"$HOME/did"; fi
	read -r code <"$HOME/code"
	echo "begins with $code" >>"$HOME/did"
	while [ -z "$asked" ]; do /bin/sleep 0.02; done
	while [ -e "$HOME/`+pausingWork+`" ]; do /bin/sleep 0.02; done
	echo ends >>"$HOME/did"
}
trap 'asked=1' TERM
work
`)
	p.write("code", "one")
	p.program("queue", filepath.Join(p.root, "worker"))
	return p
}

// write keeps the file, because the script has a lock on one of them, and never empties it first: the script may look
// at that moment, and would take a pause that is only written again for one that has ended.
func (p *pausing) write(name, content string) {
	p.t.Helper()
	path := filepath.Join(p.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	err := sysruntest.WithoutForks(func() error { // some of them are programs, see sysruntest.WriteProgram
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o755)
		if err != nil {
			return err
		}
		_, err = f.WriteString(content)
		return errors.Join(err, f.Truncate(int64(len(content))), f.Close())
	})
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *pausing) remove(name string) {
	p.t.Helper()
	if err := os.Remove(filepath.Join(p.root, name)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pausing) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(p.root, name)) // "" if there is none
	return strings.TrimSpace(string(data))
}

// program adds one with the files that the agent makes, which systemd is to run.
func (p *pausing) program(name, command string) {
	p.t.Helper()
	p.write("commands/"+name+".command", command+"\n")
	for _, suffix := range []string{".log", ".log.1", ".pause", ".state"} {
		p.write("logs/program-"+name+suffix, "")
	}
	p.on(name)
}

func (p *pausing) link(name string) string { return "wants/sp-program-sp_a-" + name + ".service" }

func (p *pausing) on(name string) {
	p.t.Helper()
	path := filepath.Join(p.root, p.link(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.Symlink("nowhere", path); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pausing) start() {
	p.t.Helper()
	_ = os.Remove(filepath.Join(p.root, "pid")) // the one before
	p.end = make(chan int, 1)
	go func() {
		_, err := (sysrun.Exec{}).Run(context.Background(), sysrun.Cmd{Path: filepath.Join(p.root, "systemd"), Args: []string{"queue", filepath.Join(p.root, "logs/program-queue.log")}, Env: p.env})
		code := 0
		if exit, ok := errors.AsType[*sysrun.ExitError](err); ok {
			code = exit.Code
		} else if err != nil {
			code = -1
		}
		p.end <- code
	}()
	p.until("the script", func() bool {
		pid, err := strconv.Atoi(p.read("pid"))
		p.pid = pid
		return err == nil
	})
	pid := p.pid
	p.t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
}

// signals asks the script to end, as systemd does.
func (p *pausing) signals() {
	p.t.Helper()
	if err := syscall.Kill(p.pid, syscall.SIGTERM); err != nil {
		p.t.Fatal(err)
	}
}

// stop does the same, and returns how long that takes and its exit code.
func (p *pausing) stop() (took time.Duration, code int) {
	p.t.Helper()
	began := time.Now()
	p.signals()
	code = p.ended()
	return time.Since(began), code
}

// ended waits for the end of the script and of all that is left of it.
func (p *pausing) ended() (code int) {
	p.t.Helper()
	select {
	case code = <-p.end:
	case <-time.After(20 * time.Second):
		p.t.Fatalf("the script does not end. It did:\n%s\nits state: %s", p.read("did"), p.read("logs/program-queue.state"))
	}
	p.until("the end of its processes", func() bool { _, works := ownProgram{p.client, "queue"}.state(); return !works })
	return code
}

// longest is how long a command may take here. One that waits for ever would only end with all tests of the package,
// and nobody would know which one it was.
const longest = 30 * time.Second

// asks runs a command of the site to its end.
func (p *pausing) asks(ctx context.Context, args ...string) (out string, code int) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, longest)
	defer cancel()
	var both bytes.Buffer
	code = p.client.run(ctx, args[0], args[1:], &both, &both)
	return both.String(), code
}

func (p *pausing) must(want string, args ...string) {
	p.t.Helper()
	if out, code := p.asks(p.t.Context(), args...); code != 0 || !strings.Contains(out, want) {
		p.t.Fatalf("%q: exit %d, %q, want %q", args, code, out, want)
	}
}

func (p *pausing) refuses(want string, args ...string) {
	p.t.Helper()
	if out, code := p.asks(p.t.Context(), args...); code != 1 || out != "simple-panel program "+args[0]+": "+want+"\n" {
		p.t.Errorf("%q: exit %d, %q, want %q", args, code, out, want)
	}
}

// begins starts a command that goes on until its result is asked for.
func (p *pausing) begins(ctx context.Context, args ...string) (result func() (out string, code int)) {
	type ended struct {
		out  string
		code int
	}
	done := make(chan ended, 1)
	go func() {
		out, code := p.asks(ctx, args...)
		done <- ended{out, code}
	}()
	return func() (string, int) { e := <-done; return e.out, e.code }
}

func (p *pausing) until(what string, is func() bool) {
	p.t.Helper()
	for range 500 {
		if is() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	p.t.Fatalf("%s does not come. It did:\n%s\nits log: %s\nits state: %s", what, p.read("did"), p.read("logs/program-queue.log"), p.read("logs/program-queue.state"))
}

func (p *pausing) did(want ...string) {
	p.t.Helper()
	p.until(fmt.Sprintf("%q", want), func() bool { return p.read("did") == strings.Join(want, "\n") })
}

func (p *pausing) shows(want string) {
	p.t.Helper()
	if out, code := p.asks(p.t.Context(), "list"); code != 0 || strings.Join(strings.Fields(out), " ") != want {
		p.t.Errorf("exit %d, %q, want %q", code, out, want)
	}
}

// A pause waits for the end of the work, lasts over restarts, and what starts after it is new.
func TestASitePausesItsProgram(t *testing.T) {
	p := newPausing(t)
	p.write(pausingWork, "")
	p.start()
	p.did("begins with one")
	p.shows("queue running")
	p.must("queue runs.", "start", "queue") // it is no error

	stops := p.begins(t.Context(), "stop", "queue")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	p.shows("queue finishing its work, then paused")
	time.Sleep(300 * time.Millisecond) // the script looks at the pause again and again
	if p.read("did") != "begins with one" || p.read("logs/program-queue.state") != "ends" {
		t.Fatalf("it does not finish its work: %q", p.read("did"))
	}
	p.remove(pausingWork)
	if out, code := stops(); code != 0 || out != "Waiting until queue has finished what it is doing. This has no time limit.\nqueue is paused. It starts again with: simple-panel program start queue\n" {
		t.Errorf("exit %d, %q", code, out)
	}
	p.did("begins with one", "ends")
	p.write("logs/program-queue.pause", "1700000000\n")
	p.shows("queue paused since 14 Nov 2023, 22:13 UTC")
	p.must("queue is paused.", "stop", "queue")          // again
	p.shows("queue paused since 14 Nov 2023, 22:13 UTC") // it is the same pause

	// A restart, as by simple-panel site reload, and one of the server.
	if took, code := p.stop(); took > time.Second || code != 0 {
		t.Errorf("it ends after %s with %d", took, code)
	}
	// This is also the moment right after a reload by a deployment. It will not start, whatever it said last.
	p.shows("queue paused since 14 Nov 2023, 22:13 UTC")
	p.write("logs/program-queue.state", "begins \n")
	p.shows("queue paused since 14 Nov 2023, 22:13 UTC")
	p.must("queue is paused.", "stop", "queue")
	p.write("code", "two")
	p.start()
	p.until("the pause", func() bool { return p.read("logs/program-queue.state") == "paused" })
	time.Sleep(300 * time.Millisecond)
	p.did("begins with one", "ends")

	p.write("code", "three")
	p.must("queue runs.", "start", "queue")
	p.did("begins with one", "ends", "begins with three")
	p.shows("queue running")

	// And once more, without anything to wait for.
	p.must("queue is paused.", "stop", "queue")
	p.must("queue runs.", "start", "queue")
	p.did("begins with one", "ends", "begins with three", "ends", "begins with three")
	if _, code := p.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p.did("begins with one", "ends", "begins with three", "ends", "begins with three", "ends")
}

// Whoever pauses one that is about to begin, or ends a pause right after it, gets what he has asked for last.
func TestAPauseAtAnyMoment(t *testing.T) {
	p := newPausing(t)
	for i := range 15 {
		p.start()
		time.Sleep(time.Duration(i) * 7 * time.Millisecond)
		p.must("queue is paused.", "stop", "queue")
		before := p.read("did")
		if strings.Count(before, "begins") != strings.Count(before, "ends") {
			t.Fatalf("round %d: it is paused and runs: %q", i, before)
		}
		time.Sleep(150 * time.Millisecond)
		if now := p.read("did"); now != before {
			t.Fatalf("round %d: it has begun although it is paused: %q", i, now)
		}
		p.write("logs/program-queue.pause", "")
		time.Sleep(time.Duration(i) * 11 * time.Millisecond)
		p.must("queue is paused.", "stop", "queue")
		if now := p.read("did"); strings.Count(now, "begins") != strings.Count(now, "ends") {
			t.Fatalf("round %d: it is paused again and runs: %q", i, now)
		}
		p.must("queue runs.", "start", "queue")
		if _, code := p.stop(); code != 0 {
			t.Fatalf("round %d: exit code %d", i, code)
		}
	}
}

// If bash loses a signal in the program of these tests, that looks as if the script had not passed it on. Here it comes to the program
// where bash 5.2 would lose it, if there were one more "$(" in that line: see newPausing.
func TestTheProgramOfTheseTestsLosesNoSignal(t *testing.T) {
	p := newPausing(t)
	p.write("worker", change(t, p.read("worker")+"\n", `echo "begins`, `echo "$(kill -TERM $$)begins`))
	ctx, cancel := context.WithTimeout(t.Context(), longest)
	defer cancel()
	if _, err := (sysrun.Exec{}).Run(ctx, sysrun.Cmd{Path: filepath.Join(p.root, "worker"), Env: p.env}); err != nil {
		t.Fatalf("it does not end: %v", err)
	}
	p.did("begins with one", "ends")
}

// The copy of the script that is to become the command has its traps for a moment, and a signal is lost there.
func TestASignalRightBeforeTheCommandStarts(t *testing.T) {
	p := newPausing(t)
	const start = "\t/usr/bin/env -i"
	if script := p.read("run"); strings.Count(script, start) != 1 {
		t.Fatal("the script starts the command in another way")
	} else {
		p.write("run", strings.Replace(script, start, "\tkill -TERM $$\n"+start, 1))
	}
	for i := range 20 {
		p.start()
		if code := p.ended(); code != 0 {
			t.Fatalf("round %d: exit code %d", i, code)
		}
	}
}

// Whoever begins a pause while the script has looked for one already must not take the word from before for the end
// of the command: that begins a moment later.
func TestAPauseBetweenTheLookAndTheStart(t *testing.T) {
	p := newPausing(t)
	const start = "\t/usr/bin/env -i"
	p.write("run", strings.Replace(p.read("run"), start, "\t: >\"$HOME/looked\"; sleep 0.6; echo starts >>\"$HOME/starts\"\n"+start, 1))
	p.write("logs/program-queue.pause", "1\n")
	p.start()
	p.until("the pause", func() bool { return p.read("logs/program-queue.state") == "paused" })
	p.write("logs/program-queue.pause", "")
	p.until("the look", func() bool { _, err := os.Stat(filepath.Join(p.root, "looked")); return err == nil })
	p.must("queue is paused.", "stop", "queue") // it has looked, and has not started the command
	before := p.read("starts")
	time.Sleep(900 * time.Millisecond)
	if now := p.read("starts"); before != "starts" || now != before {
		t.Errorf("it is paused, and has started the command %q before and %q after that", before, now)
	}
}

// The state is still that of the run before when the script starts. Whoever finds the lock taken must not read that. The
// script waits here right after it has the lock, until the test has looked.
func TestTheRunBeforeSaysNothingAboutThisOne(t *testing.T) {
	const lock = "\tflock --timeout 5 9\n"
	for _, before := range []string{saysEnds, saysRuns, saysPaused} {
		p := newPausing(t)
		script := p.read("run")
		if strings.Count(script, lock) != 1 {
			t.Fatal("the script takes its lock in another way")
		}
		p.write("run", strings.Replace(script, lock, lock+"\twhile [ ! -e \"$HOME/looked\" ]; do /bin/sleep 0.02; done\n", 1))
		p.write("logs/program-queue.state", fmt.Sprintf("%-7s\n", before))
		p.start()
		p.until("the lock", func() bool { _, works := ownProgram{p.client, "queue"}.state(); return works })
		if said, _ := (ownProgram{p.client, "queue"}).state(); said != saysBegins {
			t.Errorf("it begins after %q, and says %q", before, said)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		if out, code := p.asks(ctx, "start", "queue"); code == 0 {
			t.Errorf("after %q, nothing runs yet, and the start says %q", before, out)
		}
		cancel()
		p.write("looked", "")
		p.must("queue runs.", "start", "queue")
		p.did("begins with one")
	}
}

// Whoever asks reads the state while the script may be writing it. There is never a moment in which it says nothing.
func TestTheStateIsThereAtEveryMoment(t *testing.T) {
	p := newPausing(t)
	say := regexp.MustCompile(`(?m)^say\(\) .*$`).FindString(p.read("run"))
	if say == "" {
		t.Fatal("the script writes its state in another way")
	}
	p.write("say", "#!/bin/dash\nplace=$HOME/logs/program-queue\n"+say+"\ni=0\nwhile [ $i -lt 20000 ]; do say paused; say runs; i=$((i + 1)); done\n")
	p.write("logs/program-queue.state", "paused\n")
	done := make(chan error, 1)
	go func() {
		_, err := (sysrun.Exec{}).Run(context.Background(), sysrun.Cmd{Path: filepath.Join(p.root, "say"), Env: p.env})
		done <- err
	}()
	for reads := 0; ; reads++ {
		select {
		case err := <-done:
			if err != nil || reads < 100 {
				t.Errorf("%d reads, %v", reads, err)
			}
			return
		default:
		}
		if said, _ := (ownProgram{p.client, "queue"}).state(); said != saysPaused && said != saysRuns {
			t.Fatalf("after %d reads it says %q", reads, said)
		}
	}
}

// If the state says nothing that makes sense, it may be about to. Otherwise it is not known, and nobody says that the
// program runs.
func TestAStateThatIsNotThereYet(t *testing.T) {
	p := newPausing(t)
	path := filepath.Join(p.root, "logs/program-queue.state")
	script, err := os.OpenFile(path, os.O_RDWR, 0) // it runs, because it has the lock
	if err != nil {
		t.Fatal(err)
	}
	defer script.Close()
	if err := syscall.Flock(int(script.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	for _, before := range []string{"", "pau", "\x00\x00", "something else\n"} {
		p.write("logs/program-queue.state", before)
		p.shows("queue not known right now")
		timer := time.AfterFunc(200*time.Millisecond, func() { p.write("logs/program-queue.state", "paused \n") })
		p.shows("queue paused")
		timer.Stop()
	}
	p.write("logs/program-queue.state", "begins \n")
	p.shows("queue about to start")
	p.write("logs/program-queue.pause", newPause(time.Now(), brief)) // a restart, which ends it itself
	p.shows("queue about to start")
	p.write("logs/program-queue.pause", newPause(time.Unix(1700000000, 0), lasting))
	p.shows("queue paused since 14 Nov 2023, 22:13 UTC")
}

// Two signals can come at the same moment, for a pause and for a restart. The second one then does the same in the
// middle of the first one, and some programs take a second TERM for "at once".
func TestTwoSignalsAtOnceAreOne(t *testing.T) {
	p := newPausing(t)
	script := p.read("run")
	for _, change := range [][2]string{
		{"\tsettle\n", "\t: >\"$HOME/asked\"; sleep 0.5\n\tsettle\n"},
		{"\t\tkill -TERM \"$pid\"\n", "\t\tkill -TERM \"$pid\"; echo told >>\"$HOME/told\"\n"},
	} {
		if strings.Count(script, change[0]) != 1 {
			t.Fatalf("the script has no %q", change[0])
		}
		script = strings.Replace(script, change[0], change[1], 1)
	}
	p.write("run", script)
	p.start()
	p.did("begins with one")
	p.write("logs/program-queue.pause", "1\n")
	p.until("the first signal", func() bool { _, err := os.Stat(filepath.Join(p.root, "asked")); return err == nil })
	if _, code := p.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if told := p.read("told"); told != "told" {
		t.Errorf("the program was told to end %d times", strings.Count(told, "told"))
	}
	p.did("begins with one", "ends")
}

// change replaces what is in the script. Of several, those are changed that are there, and one has to be.
func change(t *testing.T, script string, replace ...string) string {
	t.Helper()
	found := false
	for i := 0; i < len(replace); i += 2 {
		switch strings.Count(script, replace[i]) {
		case 0:
		case 1:
			found = true
			script = strings.Replace(script, replace[i], replace[i+1], 1)
		default:
			t.Fatalf("the script has %q more than once", replace[i])
		}
	}
	if !found {
		t.Fatalf("the script has nothing of %q", replace)
	}
	return script
}

// A second signal in the middle of the first one makes dash forget how the last command has ended. It must come at just that moment,
// so here the script sends it to itself: after it has found what it was looking for. $$ is the script also in a process of its own.
func TestASecondSignalInTheMiddleOfTheFirst(t *testing.T) {
	const (
		again = "kill -TERM $$"
		own   = `"$(exec perl -e 'print getppid')"` // the process that looks
		looks = "\ttrap '' TERM USR1\n"
		look  = "\techo look >>\"$HOME/looks\"\n"
	)
	for name, tt := range map[string]struct {
		change []string
		held   bool   // the command does not become its program before the test lets it
		looks  string // how often it has looked for the one to tell, if that matters
	}{
		// Otherwise a process of the program gets a signal as well, in the middle of its work.
		"the program has asked for the signal": {change: []string{"\nfirst() {\n", "\nsecond() {\n",
			"\ncatches() {\n", "\ncatches() { " + again + "; }\nfirst() { echo child >>\"$HOME/told\"; return 1; }\nunused() {\n"}},
		// Otherwise nobody tells the program at all. The second and third are ways to ask that are wrong: with a condition, and in two
		// steps with room for a signal between them.
		"it was counted": {change: []string{"\t\t1)\n", "\t\t1)\n" + again + "\n",
			`[ "$told" = 1 ] ||`, `{ [ "$told" = 1 ] && ` + again + `; } ||`,
			"told=$((told + 1))\n", "told=$((told + 1))\ncase $told in 1) " + again + " ;; esac\n"}},
		// Otherwise the copy of the script gets the signal, and drops it.
		"the copy is still there": {change: []string{`	[ "$its" = "$mine" ] || return 0`, `	{ [ "$its" = "$mine" ] && ` + again + `; } || return 0`}, held: true},
		// Any process of the site can end the one that looks, before it ignores that, and not afterwards.
		"the look is cut off":     {change: []string{looks, look + "\tif mkdir \"$HOME/once\"; then kill -TERM " + own + "; fi\n" + looks}, looks: "look\nlook"},
		"the look is not cut off": {change: []string{looks, look + looks, "\tsettle\n", "\tkill -TERM " + own + "; kill -USR1 " + own + "\n\tsettle\n"}, looks: "look"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPausing(t)
			const tells = "\t\tkill -TERM \"$pid\"\n"
			script := change(t, p.read("run"), tells, tells+"\t\techo \"$pid\" >>\"$HOME/told\"\n")
			script = change(t, script, tt.change...)
			if tt.held {
				script = heldBack(t, script)
			}
			p.write("run", script)
			p.start()
			if tt.held {
				p.until("the start", func() bool { return p.read("logs/program-queue.state") == "runs" })
			} else {
				p.did("begins with one")
			}
			p.signals()
			if tt.held {
				p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
				time.Sleep(500 * time.Millisecond)
				if told := p.read("told"); told != "" {
					t.Errorf("the copy was told: %q", told)
				}
				p.write("go", "")
			}
			// If the command was held, its shell can have started the program by now, which does not ask for the signal yet: then
			// both are told, as in TestASignalLongBeforeTheCommandIsThere.
			code, told := p.ended(), strings.Fields(p.read("told"))
			once := slices.Compact(slices.Sorted(slices.Values(told)))
			if code != 0 || len(told) == 0 || len(once) != len(told) || len(told) > 1 && !tt.held {
				t.Errorf("exit code %d, and these processes were told: %q", code, told)
			}
			if did := p.read("did"); strings.Count(did, "begins") != strings.Count(did, "ends") {
				t.Errorf("it did %q", did)
			}
			if tt.looks != "" && p.read("looks") != tt.looks {
				t.Errorf("it has looked %q, want %q", p.read("looks"), tt.looks)
			}
		})
	}
}

// Nobody has asked for a pause, but the signal for one comes, and more of them while the script looks whether there is one. All can be
// from any process of the site. An answer is then the status from before the first signal, whatever that is, and must not be taken for
// a pause.
func TestSignalsForAPauseThatIsNotThere(t *testing.T) {
	// Without a pause, the first look fails and the second one does not. Each sends one more signal and ends as before: "kill" fails for
	// a number that is nobody's.
	const (
		isOne = `[ -s "$place.pause" ]`
		none  = `[ ! -s "$place.pause" ]`
		fails = `{ [ -e "$HOME/first" ] && [ -z "$sent1" ] && sent1=1 && kill -USR1 $$ 999999999 2>/dev/null; }`
		works = `{ [ -n "$sent2" ] || { sent2=1; kill -USR1 $$; }; }`
	)
	for name, first := range map[string]string{
		"after something that went well": "\tchild=$!\n\t[ -e \"$HOME/first\" ] || { : >\"$HOME/first\"; sleep 0.5; kill -USR1 $$; }\n",
		"while the script waits":         "\tchild=$!\n\t[ -e \"$HOME/first\" ] || { (sleep 0.5; kill -USR1 $$) & : >\"$HOME/first\"; }\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := newPausing(t)
			script := change(t, p.read("run"), "\tchild=$!\n", first)
			// The last one is for a look with "paused".
			p.write("run", change(t, script, "\t"+isOne+" &&", "\t{ "+isOne+" || "+fails+"; } &&", "\t"+none+" ||", "\t{ "+none+" && "+works+"; } ||",
				"paused() { "+isOne+"; }", "paused() { "+isOne+" || "+fails+"; }"))
			p.start()
			p.did("begins with one")
			p.until("the first signal", func() bool { _, err := os.Stat(filepath.Join(p.root, "first")); return err == nil })
			time.Sleep(1200 * time.Millisecond)
			if did := p.read("did"); did != "begins with one" {
				t.Fatalf("the program was told to end without a pause: it did %q", did)
			}
			if _, code := p.stop(); code != 0 {
				t.Errorf("exit code %d", code)
			}
			p.did("begins with one", "ends")
		})
	}
}

// The site can write what it likes into the file of a pause, and as much. As long as something is in it, it is a pause, and the script
// must see it at once.
func TestAPauseWithSomethingElseInIt(t *testing.T) {
	for name, tt := range map[string]struct {
		change  []string
		content string
		size    int64
		paused  bool
	}{
		"a line":           {content: newPause(time.Now(), lasting), paused: true},
		"only white space": {content: " \n\t\n", paused: true},
		"no end of a line": {content: "x", size: 1 << 33, paused: true},
		"nothing":          {},
		// Between the two looks, somebody ends it.
		"gone in the middle": {content: "x", change: []string{"\t[ ! -s \"$place.pause\" ] || full=1\n", "\t: >\"$place.pause\"\n\t[ ! -s \"$place.pause\" ] || full=1\n"}},
		// The second one does the same in the middle of the first one.
		"two signals": {content: "x", paused: true, change: []string{" && some=1\n", " && some=1\n\t[ -n \"$sent\" ] || { sent=1; kill -USR1 $$; }\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPausing(t)
			const tells = "\t\tkill -TERM \"$pid\"\n"
			script := change(t, p.read("run"), tells, tells+"\t\techo told >>\"$HOME/told\"\n")
			script = change(t, script, "\t\t! paused || kill -USR1 $$\n", "\t\t:\n") // only the test sends it
			if tt.change != nil {
				script = change(t, script, tt.change...)
			}
			p.write("run", script)
			p.start()
			p.did("begins with one")
			p.write("logs/program-queue.pause", tt.content)
			if tt.size > 0 {
				if err := os.Truncate(filepath.Join(p.root, "logs/program-queue.pause"), tt.size); err != nil {
					t.Fatal(err)
				}
			}
			if err := syscall.Kill(p.pid, syscall.SIGUSR1); err != nil {
				t.Fatal(err)
			}
			if !tt.paused {
				time.Sleep(time.Second)
				if did, told := p.read("did"), p.read("told"); did != "begins with one" || told != "" {
					t.Errorf("without a pause: it did %q and was told %q", did, told)
				}
				return
			}
			p.did("begins with one", "ends")
			p.until("the pause", func() bool { return p.read("logs/program-queue.state") == "paused" })
			if told := p.read("told"); told != "told" {
				t.Errorf("it was told %q", told)
			}
			if _, code := p.stop(); code != 0 {
				t.Errorf("exit code %d", code)
			}
		})
	}
}

// Somebody restarts the program while the script looks whether it is paused.
func TestASignalToEndInTheMiddleOfTheLookForAPause(t *testing.T) {
	for _, paused := range []string{"", "x"} {
		t.Run(fmt.Sprintf("paused: %t", paused != ""), func(t *testing.T) {
			p := newPausing(t)
			const tells = "\t\tkill -TERM \"$pid\"\n"
			script := change(t, p.read("run"), tells, tells+"\t\techo told >>\"$HOME/told\"\n")
			p.write("run", change(t, script, " && some=1\n", " && some=1\n\tkill -TERM $$\n"))
			p.start()
			p.did("begins with one")
			p.write("logs/program-queue.pause", paused)
			if err := syscall.Kill(p.pid, syscall.SIGUSR1); err != nil {
				t.Fatal(err)
			}
			if code := p.ended(); code != 0 || p.read("told") != "told" {
				t.Errorf("exit code %d, and it was told %q", code, p.read("told"))
			}
			p.did("begins with one", "ends")
		})
	}
}

// The site has as many processes as it may, so nothing can look for the one to tell. The script must not end for that: with it,
// the program would be gone in the middle of its work. Root has no such limit.
func TestASignalWithoutRoomForAnotherProcess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may have any number of processes")
	}
	if _, err := os.Stat("/bin/dash"); err != nil {
		t.Skip("another shell tries again and again")
	}
	for name, begins := range map[string]func(p *pausing){
		"a restart": (*pausing).signals,
		"a pause":   func(p *pausing) { p.write("logs/program-queue.pause", newPause(time.Now(), lasting)) },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPausing(t)
			p.write(pausingWork, "")
			p.write("run", change(t, p.read("run"), "\tsay ends\n", "\tsay ends\n\tulimit -S -p 1\n"))
			p.start()
			p.did("begins with one")
			begins(p)
			p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
			time.Sleep(200 * time.Millisecond)
			if len(p.end) != 0 {
				t.Fatalf("the script has ended with %d, and the program with it", <-p.end)
			}
			p.remove(pausingWork)
			p.did("begins with one", "ends")
			if name == "a restart" {
				if code := p.ended(); code != 0 {
					t.Errorf("exit code %d", code)
				}
			}
		})
	}
}

// heldBack has the copy of the script wait for the file "go", with the arguments and the traps of the script, before it becomes the
// command.
func heldBack(t *testing.T, script string) string {
	t.Helper()
	held := regexp.MustCompile(`(?s)\t/usr/bin/env -i.*?9>&- &\n`).ReplaceAllStringFunc(script, func(starts string) string {
		return "\t{\n\t\ttrap : TERM\n\t\twhile [ ! -e \"$HOME/go\" ]; do sleep 0.05; done\n\t\texec " + strings.TrimPrefix(strings.TrimSuffix(starts, " &\n"), "\t") + "\n\t} &\n"
	})
	if !strings.Contains(held, "exec /usr/bin/env -i") {
		t.Fatal("the script starts the command in another way")
	}
	return held
}

// On a server without room, the copy of the script can take long to become the command. It is told after that.
func TestASignalLongBeforeTheCommandIsThere(t *testing.T) {
	p := newPausing(t)
	const tells = "\t\tkill -TERM \"$pid\"\n"
	script := heldBack(t, p.read("run"))
	if strings.Count(script, tells) != 1 {
		t.Fatal("the script tells the command to end in another way")
	}
	p.write("run", strings.Replace(script, tells, tells+"\t\techo \"$pid\" >>\"$HOME/told\"\n", 1))
	p.start()
	p.until("the start", func() bool { return p.read("logs/program-queue.state") == "runs" })
	p.signals()
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	time.Sleep(1500 * time.Millisecond) // it does not give up either
	if told := p.read("told"); told != "" || len(p.end) != 0 {
		t.Errorf("before the command is there, it was told %q, and the script has ended: %v", told, len(p.end) != 0)
	}
	p.write("go", "")
	// The shell of the command can have started the program by then, but nothing in it asks for the signal yet: then both are told.
	code, told := p.ended(), strings.Fields(p.read("told"))
	if once := slices.Compact(slices.Sorted(slices.Values(told))); code != 0 || len(told) == 0 || len(once) != len(told) {
		t.Errorf("exit code %d, and these processes were told: %q", code, told)
	}
	// It can be told before its first line, and then it does nothing at all.
	if did := p.read("did"); strings.Count(did, "begins") != strings.Count(did, "ends") {
		t.Errorf("it did %q", did)
	}
}

// Two deployments stop the program at the same moment. From the first of them on, the script must find the pause
// whenever it looks, or it would start the command in the middle of a migration.
func TestAPauseIsNeverEmptiedByAnotherStop(t *testing.T) {
	p := newPausing(t)
	queue := ownProgram{p.client, "queue"}
	for round := range 400 {
		p.write("logs/program-queue.pause", "")
		begin, done := make(chan struct{}), make(chan error, 4)
		for range cap(done) {
			go func() {
				<-begin
				_, err := queue.beginPause()
				done <- err
			}()
		}
		close(begin)
		seen := false
		for left := cap(done); left > 0; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				left--
			default:
			}
			if now := queue.isPaused(); seen && !now {
				t.Fatalf("round %d: the pause was there, and is gone for a moment", round)
			} else if now {
				seen = true
			}
		}
	}
}

// The agent empties the file without the lock, at any moment. What is there afterwards is a pause or none, and
// never something that nobody has written.
func TestAPauseThatTheAgentEndsMeanwhile(t *testing.T) {
	p := newPausing(t)
	queue := ownProgram{p.client, "queue"}
	stop, ended := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				ended <- nil
				return
			default:
			}
			if err := os.Truncate(queue.pause(), 0); err != nil {
				ended <- err
				return
			}
		}
	}()
	for round := range 20000 {
		if _, err := queue.beginPause(); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(queue.pause()); err != nil || bytes.ContainsRune(data, 0) {
			t.Errorf("round %d: %q, %v", round, data, err)
			break
		}
	}
	close(stop)
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

// The end of a deployment does not know whether anything is paused, and comes right after a reload.
func TestAStartOnlyIfPaused(t *testing.T) {
	const word = "start --if-paused"
	p := newPausing(t)
	p.program("chat", "x")
	p.remove(p.link("chat"))
	p.write("logs/program-chat.pause", newPause(time.Now(), lasting))
	p.must("Nothing was started: chat is off: it is switched off in the panel", word, "chat")
	p.must(`Nothing was started: there is no program "none". This site has: chat, queue`, word, "none")
	p.must("Nothing was started: queue is not paused.", word, "queue")
	p.start()
	p.did("begins with one")
	p.must("Nothing was started: queue is not paused.", word, "queue")
	p.write("logs/program-queue.pause", newPause(time.Now(), brief))
	p.must("Nothing was started: queue is not paused.", word, "queue") // a restart is at it
	p.write("logs/program-queue.pause", "")

	// The script of before has ended, and the next one has not begun.
	p.must("queue is paused.", "stop", "queue")
	if _, code := p.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p.write("code", "two")
	starts := p.begins(t.Context(), word, "queue")
	p.until("the end of the pause", func() bool { return p.read("logs/program-queue.pause") == "" })
	p.start()
	if out, code := starts(); code != 0 || out != "queue runs.\n" {
		t.Errorf("exit %d, %q", code, out)
	}
	p.did("begins with one", "ends", "begins with two")

	// One that was paused and does not start is an error, or a deployment would succeed without it.
	p.must("queue is paused.", "stop", "queue")
	if _, code := p.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p.client.late = 200 * time.Millisecond
	p.refuses("queue does not start. Its page in the panel says more", word, "queue")
}

// What several commands do that are at it at the same moment.
func TestCommandsAtTheSameMoment(t *testing.T) {
	// slow looks so seldom that something can happen in between.
	slow := func(p *pausing) *pausing {
		other := *p
		other.client.poll = 600 * time.Millisecond
		return &other
	}
	pause := func(p *pausing) bool { return p.read("logs/program-queue.pause") != "" }

	// A stop that comes while a restart is at it. It is told that the program stands still, and that stays so.
	p := newPausing(t)
	// The script looks for a pause again and again. As long as there is this file, it does not notice any.
	const deaf, notices = "deaf", "! paused || kill -USR1 $$"
	script := p.read("run")
	if strings.Count(script, notices) != 1 {
		t.Fatal("the script notices a pause in another way")
	}
	p.write("run", strings.Replace(script, notices, `[ -e "$HOME/`+deaf+`" ] || `+notices, 1))
	queue := ownProgram{p.client, "queue"}
	p.start()
	p.did("begins with one")
	p.write(deaf, "")
	restarts := p.begins(t.Context(), "restart", "queue")
	p.until("the pause of the restart", func() bool { return pause(p) })
	stops := p.begins(t.Context(), "stop", "queue")
	p.until("the pause of the stop", queue.isPausedForGood)
	p.remove(deaf)
	if out, code := stops(); code != 0 || !strings.Contains(out, "queue is paused.") {
		t.Errorf("the stop: exit %d, %q", code, out)
	}
	if out, code := restarts(); code != 1 || !strings.Contains(out, "somebody has paused queue meanwhile, so it stays paused. It starts again with: simple-panel program start queue") {
		t.Errorf("the restart: exit %d, %q", code, out)
	}
	time.Sleep(300 * time.Millisecond)
	p.did("begins with one", "ends")

	// The other way round, and one that gives up: the pause of somebody else stays.
	p.must("queue runs.", "start", "queue")
	p.write(pausingWork, "")
	p.until("the second start", func() bool { return strings.Count(p.read("did"), "begins") == 2 })
	p.write(deaf, "")
	stops = p.begins(t.Context(), "stop", "queue")
	p.until("the pause of the stop", func() bool { return pause(p) })
	gone, leave := context.WithCancel(t.Context())
	leave()
	if _, code := p.asks(gone, "restart", "queue"); code != 130 || !pause(p) {
		t.Errorf("a restart that gave up: exit %d, the pause is there: %v", code, pause(p))
	}
	p.write("logs/program-queue.pause", "")
	p.remove(deaf)
	p.remove(pausingWork)
	if out, code := stops(); code != 1 || !strings.Contains(out, "queue is not paused any more") {
		t.Errorf("the stop whose pause was ended: exit %d, %q", code, out)
	}

	// Several restarts, as by deployments that end together: each is done, and none is an error.
	p.until("it runs", func() bool { return p.read("logs/program-queue.state") == saysRuns })
	before := strings.Count(p.read("did"), "begins")
	var all []func() (string, int)
	for i := range 6 {
		who := p
		if i%2 == 0 {
			who = slow(p)
		}
		all = append(all, who.begins(t.Context(), "restart", "queue"))
	}
	for _, result := range all {
		if out, code := result(); code != 0 || !strings.HasSuffix(out, "queue has started again.\n") {
			t.Errorf("one of several restarts: exit %d, %q", code, out)
		}
	}
	if now := strings.Count(p.read("did"), "begins"); now == before || pause(p) {
		t.Errorf("%d starts before and %d after, the pause is there: %v", before, now, pause(p))
	}

	// One whose pause is ended by others each time before the script has seen it.
	p.until("it runs", func() bool { return p.read("logs/program-queue.state") == saysRuns })
	p.write(deaf, "")
	restarts = p.begins(t.Context(), "restart", "queue")
	for range 5 {
		p.until("the next attempt", func() bool { return pause(p) })
		if err := queue.endPause(); err != nil {
			t.Fatal(err)
		}
	}
	p.remove(deaf)
	if out, code := restarts(); code != 0 || !strings.HasSuffix(out, "queue has started again.\n") {
		t.Errorf("one that others get in the way of: exit %d, %q", code, out)
	}
}

// The script can still say that it is paused although somebody has just ended that. A stop that believes it would say
// that the program stands still.
func TestAStopWhosePauseIsGone(t *testing.T) {
	p := newPausing(t)
	script, err := os.OpenFile(filepath.Join(p.root, "logs/program-queue.state"), os.O_RDWR, 0) // it runs, because it has the lock
	if err != nil {
		t.Fatal(err)
	}
	defer script.Close()
	if err := syscall.Flock(int(script.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	p.write("logs/program-queue.state", "paused \n")
	queue := ownProgram{p.client, "queue"}
	mine, err := queue.beginPause()
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.noticed(t.Context(), mine, true, io.Discard); err != nil {
		t.Error(err)
	}
	if err := queue.endPause(); err != nil {
		t.Fatal(err)
	}
	if err := queue.noticed(t.Context(), mine, true, io.Discard); !errors.Is(err, errStarted) {
		t.Errorf("the pause is gone, and the stop says %v", err)
	}

	// Each takes back only what is his own.
	first, err := queue.beginPause()
	if err != nil {
		t.Fatal(err)
	}
	second, err := queue.beginPause()
	if err != nil || first == second || len(first) != len(second) || strings.Fields(first)[0] != strings.Fields(second)[0] {
		t.Errorf("%q and %q, %v", first, second, err)
	}
	if err := queue.takeBack(first); !errors.Is(err, errPausedAgain) || !queue.isPaused() {
		t.Errorf("the first one has ended the pause of the second one: %v", err)
	}
	if err := queue.takeBack(second); err != nil || queue.isPaused() {
		t.Errorf("%v, it is paused: %v", err, queue.isPaused())
	}

	// Nobody begins a pause between the look at the present one and what is written because of it: it would be gone.
	first, err = queue.beginPause()
	if err != nil {
		t.Fatal(err)
	}
	stops := make(chan error, 1)
	if err := queue.changePause(func(now string) string {
		if now != first {
			t.Errorf("%q is there, and not %q", now, first)
		}
		go func() {
			_, err := queue.beginPause()
			stops <- err
		}()
		time.Sleep(200 * time.Millisecond)
		return ""
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-stops; err != nil || !queue.isPaused() {
		t.Errorf("%v, the pause of the second one is there: %v", err, queue.isPaused())
	}

	// The site can have written whatever it likes. A pause that is not its own line could not be taken back.
	p.write("logs/program-queue.pause", "1700000000 and much more than a pause has\n")
	if mine, err = queue.beginPause(); err != nil || p.read("logs/program-queue.pause") != strings.TrimSpace(mine) || !strings.HasPrefix(mine, "1700000000 ") {
		t.Errorf("%q instead of %q, %v", p.read("logs/program-queue.pause"), mine, err)
	}
	if err := queue.takeBack(mine); err != nil || queue.isPaused() {
		t.Errorf("%v, it is paused: %v", err, queue.isPaused())
	}

	// A process of the site keeps the file. Nobody waits for ever, root least of all.
	other, err := os.OpenFile(queue.pause(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	p.client.turn = 100 * time.Millisecond
	p.refuses("another process of the site keeps the file for the pause of queue, so nothing was changed", "stop", "queue")
	if queue.isPaused() {
		t.Error("something was changed")
	}
}

// What was asked for while the program finishes its work counts after that.
func TestAPauseThatIsOverBeforeTheWork(t *testing.T) {
	p := newPausing(t)
	p.write(pausingWork, "")
	p.start()
	p.did("begins with one")
	p.write("logs/program-queue.pause", "1\n")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	p.must("queue is still finishing what it is doing, and starts again after that.", "start", "queue")
	p.shows("queue finishing its work")
	p.write("code", "two")
	p.remove(pausingWork)
	p.did("begins with one", "ends", "begins with two")

	// It is asked to end while it finishes its work for a pause: then the script ends as well.
	p.write(pausingWork, "")
	p.write("logs/program-queue.pause", "1\n")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	p.signals()
	time.Sleep(200 * time.Millisecond)
	if p.read("did") != "begins with one\nends\nbegins with two" {
		t.Errorf("its work was cut off: %q", p.read("did"))
	}
	p.remove(pausingWork)
	if code := p.ended(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p.did("begins with one", "ends", "begins with two", "ends")
}

// The code of a command that ends by itself is that of the script, with a pause before that or without.
func TestAProgramThatEndsByItselfAfterAPause(t *testing.T) {
	p := newPausing(t)
	p.write("commands/queue.command", `[ -e "$HOME/`+pausingWork+`" ] || exit 7; exec "$HOME/worker"`)
	p.write(pausingWork, "")
	p.start()
	p.did("begins with one")
	p.write("logs/program-queue.pause", "1\n")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	p.remove(pausingWork)
	p.must("queue is paused.", "stop", "queue")
	p.write("logs/program-queue.pause", "")
	if code := p.ended(); code != 7 {
		t.Errorf("exit code %d", code)
	}
	p.start()
	if code := p.ended(); code != 7 {
		t.Errorf("without a pause: exit code %d", code)
	}
}

// Without the files for a pause, whatever the reason is, a program runs as before.
func TestAProgramRunsWithoutTheFilesForAPause(t *testing.T) {
	for name, change := range map[string]func(p *pausing){
		"they are gone": func(p *pausing) { p.remove("logs/program-queue.pause"); p.remove("logs/program-queue.state") },
		"they are closed": func(p *pausing) {
			for _, file := range []string{"pause", "state"} {
				if err := os.Chmod(filepath.Join(p.root, "logs/program-queue."+file), 0); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		p := newPausing(t)
		change(p)
		if name == "they are gone" { // only root can make one in that directory
			if err := os.Chmod(filepath.Join(p.root, "logs"), 0o555); err != nil {
				t.Fatal(err)
			}
		}
		p.start()
		p.did("begins with one")
		if name == "they are gone" {
			if os.Getuid() != 0 {
				p.refuses("the files for a pause of queue are missing. Apply the settings of the site again in the panel", "stop", "queue")
			}
		} else {
			p.must("queue is paused.", "stop", "queue")
			p.must("queue runs.", "start", "queue")
		}
		if _, code := p.stop(); code != 0 {
			t.Errorf("%s: exit code %d", name, code)
		}
		if err := os.Chmod(filepath.Join(p.root, "logs"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// A restart is for one alone. It needs nobody who waits for the end of the work: the program starts again by itself.
func TestTheSiteRestartsItsProgram(t *testing.T) {
	p := newPausing(t)
	p.write(pausingWork, "")
	p.start()
	p.did("begins with one")
	p.write("code", "two")
	restarts := p.begins(t.Context(), "restart", "queue")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	p.until("the end of the pause", func() bool { return p.read("logs/program-queue.pause") == "" })
	p.remove(pausingWork)
	if out, code := restarts(); code != 0 || out != "Waiting until queue has finished what it is doing. This has no time limit.\nqueue has started again.\n" {
		t.Errorf("exit %d, %q", code, out)
	}
	p.did("begins with one", "ends", "begins with two")

	// Whoever waits gives up. What he has asked for happens nevertheless.
	p.write(pausingWork, "")
	p.write("code", "three")
	ctx, leave := context.WithCancel(t.Context())
	restarts = p.begins(ctx, "restart", "queue")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	leave()
	if out, code := restarts(); code != 130 || !strings.HasSuffix(out, "simple-panel program restart: nobody waits any more. If queue has begun to finish its work, it starts again after that\n") {
		t.Errorf("exit %d, %q", code, out)
	}
	if p.read("logs/program-queue.pause") != "" {
		t.Error("a pause stays that nobody has asked for")
	}
	p.remove(pausingWork)
	p.did("begins with one", "ends", "begins with two", "ends", "begins with three")
	// Or he gives up before the script has seen anything of it.
	gone, leave := context.WithCancel(t.Context())
	leave()
	if out, code := p.asks(gone, "restart", "queue"); code != 130 || p.read("logs/program-queue.pause") != "" {
		t.Errorf("exit %d, %q, the pause: %q", code, out, p.read("logs/program-queue.pause"))
	}
	// With a stop, he has asked for something that lasts.
	p.write(pausingWork, "")
	ctx, leave = context.WithCancel(t.Context())
	stops := p.begins(ctx, "stop", "queue")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	leave()
	if out, code := stops(); code != 130 || !strings.HasSuffix(out, "nobody waits any more. queue goes on finishing its work, and is paused after that. To have it run again: simple-panel program start queue\n") {
		t.Errorf("exit %d, %q", code, out)
	}
	p.remove(pausingWork)
	p.until("the pause", func() bool { return p.read("logs/program-queue.state") == "paused" })
	// It ends a pause as well.
	p.must("queue has started again.", "restart", "queue")
	p.did("begins with one", "ends", "begins with two", "ends", "begins with three", "ends", "begins with three")
}

func TestProgramsThatCannotBePaused(t *testing.T) {
	p := newPausing(t)
	p.program("chat", "x")
	p.remove(p.link("chat"))
	for _, name := range []string{"none", "", "../queue", "queue.command", "*", "Queue", "-", "a b"} {
		p.refuses(fmt.Sprintf("there is no program %q. This site has: chat, queue", name), "stop", name)
	}
	const off = "chat is off: it is switched off in the panel, or the site is disabled or being restored"
	p.refuses(off, "stop", "chat")
	p.refuses(off, "restart", "chat")
	if p.read("logs/program-chat.pause") != "" {
		t.Error("a program that is off gets a pause")
	}
	p.write("logs/program-chat.pause", "1\n")
	p.refuses(off+". It is not paused any more", "start", "chat")
	if p.read("logs/program-chat.pause") != "" {
		t.Error("its pause stays")
	}

	// The script that runs is from a version that knew no pauses, so it writes nothing.
	p.client.young = 100 * time.Millisecond
	p.client.running = filepath.Join(p.root, "units")
	p.shows("chat off queue not known right now") // nobody can see what systemd runs
	p.write("units/invocation:"+p.client.unitOf("other"), "")
	p.shows("chat off queue does not run")
	p.write("units/invocation:"+p.client.unitOf("queue"), "")
	p.shows("chat off queue running")
	for _, does := range []string{"stop", "start", "restart"} {
		out, code := p.asks(t.Context(), does, "queue")
		if code != 1 || !strings.Contains(out, "queue was started before the panel was updated, and cannot be paused until it has started once more. Have it do that with \"simple-panel site reload\" or in the panel, and then try this again") {
			t.Errorf("%s: exit %d, %q", does, code, out)
		}
		if p.read("logs/program-queue.pause") != "" {
			t.Errorf("%s: a pause that nobody has seen stays", does)
		}
	}

	p.client.young = 5 * time.Second

	// Somebody ends the pause while another one waits for it.
	p.write(pausingWork, "")
	p.start()
	p.did("begins with one")
	stops := p.begins(t.Context(), "stop", "queue")
	p.until("the signal", func() bool { return p.read("logs/program-queue.state") == "ends" })
	p.must("queue is still finishing", "start", "queue")
	if out, code := stops(); code != 1 || !strings.Contains(out, "queue is not paused any more: somebody has started it, or it was changed in the panel") {
		t.Errorf("exit %d, %q", code, out)
	}
	// It ends, and nothing starts its script again.
	p.remove(pausingWork)
	if _, code := p.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p.client.late = 200 * time.Millisecond
	p.refuses("queue does not start. Its page in the panel says more", "start", "queue")

	for _, name := range []string{"queue", "chat"} {
		p.remove("commands/" + name + ".command")
	}
	p.refuses("this site has no programs. They are added in the panel, on the tab Programs of the site", "list")
	p.refuses(`there is no program "queue": this site has none`, "stop", "queue")
}

// A site can make its files as large as it likes, and can put what it likes into them.
func TestAPauseWithOddFiles(t *testing.T) {
	p := newPausing(t)
	p.start()
	p.did("begins with one")
	for _, name := range []string{"pause", "state"} {
		if err := os.Truncate(filepath.Join(p.root, "logs/program-queue."+name), 1<<40); err != nil {
			t.Skip(err) // not every file system has files with holes
		}
	}
	began := time.Now()
	if out, code := p.asks(t.Context(), "list"); code != 0 || time.Since(began) > time.Second || strings.Contains(out, "\x00") {
		t.Errorf("exit %d after %s: %.200q", code, time.Since(began), out)
	}
	p.must("queue is paused.", "stop", "queue")
	for content, want := range map[string]string{"x\n": "queue paused", "99999999999\n": "queue paused", "-1\n": "queue paused", "\x1b[2J": "queue paused"} {
		p.write("logs/program-queue.pause", content)
		p.shows(want)
	}
	p.must("queue has started again.", "restart", "queue")
}

// Root has to name the site, also in what the command tells him to use.
func TestRootStopsAProgram(t *testing.T) {
	p := newPausing(t)
	p.client.root = true
	p.start()
	p.must("It starts again with: sudo simple-panel program start a.test queue\n", "stop", "queue")
	p.must("queue runs.", "start", "queue")
}
