package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const cronUser = "sp_a_test_0a1b2c"

// newCronEnv is what cron-run works with, in directories of the test.
func newCronEnv(t *testing.T) cronEnv {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := cronEnv{user: cronUser, home: filepath.Join(root, "site"), configDir: filepath.Join(root, "cron"), binDir: filepath.Join(root, "bin")}
	for _, dir := range []string{e.home, filepath.Join(e.configDir, cronUser)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func addCronJob(t *testing.T, e cronEnv, id int64, command string) {
	t.Helper()
	schedule, err := ident.ParseCronExpr("* * * * *")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(api.CronJob{ID: id, Schedule: schedule, Command: command, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.configDir, e.user, api.CronJobFile(id))
	if err := os.WriteFile(path, data, 0o640); err != nil {
		t.Fatal(err)
	}
}

func cronResult(t *testing.T, e cronEnv, id int64) (run api.CronRun, output string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.home, api.CronRunFile(id, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &run); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(filepath.Join(e.home, api.CronLogFile(id, 0)))
	if err != nil {
		t.Fatal(err)
	}
	return run, string(out)
}

// waitForOutput waits until job 1 has written that.
func waitForOutput(t *testing.T, e cronEnv, slot int, want string) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		data, _ := os.ReadFile(filepath.Join(e.home, api.CronLogFile(1, slot))) // it may not be there yet
		if string(data) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot %d: output %q, want %q", slot, data, want)
		}
	}
}

// runJob runs a command as cron-run does it.
func runJob(t *testing.T, command string) (e cronEnv, run api.CronRun, output string) {
	t.Helper()
	e = newCronEnv(t)
	addCronJob(t, e, 7, command)
	before := time.Now()
	if err := e.run(t.Context(), 7, 0); err != nil {
		t.Fatal(err)
	}
	run, output = cronResult(t, e, 7)
	if run.Start.Before(before.Add(-time.Second)) || run.End.Before(run.Start) || run.End.After(time.Now()) {
		t.Errorf("times %v to %v", run.Start, run.End)
	}
	return e, run, output
}

func TestCronRunRunsTheCommandAsTyped(t *testing.T) {
	const command = `printf '%s\n' "100%" 'a $(b) "c"' "$(echo substituted)" \$HOME; date +%Y >year; echo to stderr >&2; pwd`
	e, run, output := runJob(t, command)
	want := "100%\na $(b) \"c\"\nsubstituted\n$HOME\nto stderr\n" + e.home + "\n"
	if output != want || run.ExitCode != 0 || run.Signal != 0 || run.Truncated || run.Error != "" {
		t.Errorf("run %+v, output %q, want %q", run, output, want)
	}
	if year, err := os.ReadFile(filepath.Join(e.home, "year")); err != nil || len(year) != 5 {
		t.Errorf("year %q, %v", year, err)
	}
}

// A command that begins with "-" is a command and not an option of bash.
func TestCronRunCommandThatLooksLikeAnOption(t *testing.T) {
	_, run, output := runJob(t, "-x-no-such-program; echo after")
	if run.ExitCode != 0 || !strings.Contains(output, "command not found") || !strings.HasSuffix(output, "after\n") {
		t.Errorf("%+v %q", run, output)
	}
}

// A record that cannot be written does not keep the job from running, and the
// unit fails.
func TestCronRunRunsAlthoughItCannotRecord(t *testing.T) {
	for name, block := range map[string]func(e cronEnv) error{
		"a file in place of the directory": func(e cronEnv) error {
			return os.WriteFile(filepath.Join(e.home, ident.PanelDir), nil, 0o600)
		},
		"a directory in place of the record": func(e cronEnv) error {
			return os.MkdirAll(filepath.Join(e.home, api.CronRunFile(1, 0)), 0o700)
		},
	} {
		e := newCronEnv(t)
		addCronJob(t, e, 1, "touch ran")
		if err := block(e); err != nil {
			t.Fatal(err)
		}
		if err := e.run(t.Context(), 1, 0); err == nil {
			t.Errorf("%s: no error", name)
		}
		if _, err := os.Stat(filepath.Join(e.home, "ran")); err != nil {
			t.Errorf("%s: the job did not run: %v", name, err)
		}
	}
}

func TestCronRunGivesASmallEnvironment(t *testing.T) {
	t.Setenv("SIMPLE_PANEL_LEAK", "secret")
	e, _, output := runJob(t, "env")
	got := slices.DeleteFunc(strings.Split(strings.TrimSpace(output), "\n"), func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		return name == "PWD" || name == "SHLVL" || name == "_" // bash adds these
	})
	slices.Sort(got)
	want := []string{
		"HOME=" + e.home, "LANG=C.UTF-8",
		"PATH=" + e.binDir + "/" + cronUser + ":/usr/local/bin:/usr/bin:/bin", "PHP_INI_SCAN_DIR=" + e.binDir + "/" + cronUser + ":", "USER=" + cronUser,
	}
	if !slices.Equal(got, want) {
		t.Errorf("environment %q, want %q", got, want)
	}
}

func TestCronRunRecordsHowTheCommandEnded(t *testing.T) {
	if _, run, _ := runJob(t, "exit 3"); run.ExitCode != 3 || run.Signal != 0 {
		t.Errorf("exit 3: %+v", run)
	}
	if _, run, _ := runJob(t, "kill -KILL $$"); run.Signal != int(syscall.SIGKILL) {
		t.Errorf("kill: %+v", run)
	}
}

func TestCronRunKeepsOnlyTheEndOfALongOutput(t *testing.T) {
	e, run, output := runJob(t, "yes x | head -c 20000000; echo END")
	if !run.Truncated || len(output) != api.CronOutputLimit || !strings.HasSuffix(output, "x\nEND\n") || run.ExitCode != 0 {
		t.Errorf("run %+v, %d bytes ending in %q", run, len(output), output[max(0, len(output)-10):])
	}
	entries, err := os.ReadDir(filepath.Join(e.home, api.CronResultDir))
	if err != nil || len(entries) != 2 {
		t.Errorf("files %v, %v, want the two of the job", entries, err)
	}
}

func TestCronRunShowsTheOutputWhileItRuns(t *testing.T) {
	e := newCronEnv(t)
	addCronJob(t, e, 1, "echo first; while [ ! -e go ]; do sleep 0.05; done; echo last")
	done := make(chan error, 1)
	go func() { done <- e.run(context.Background(), 1, 0) }()
	waitForOutput(t, e, 0, "first\n")
	var run api.CronRun
	data, err := os.ReadFile(filepath.Join(e.home, api.CronRunFile(1, 0)))
	if err != nil || json.Unmarshal(data, &run) != nil || run.Start.IsZero() || !run.End.IsZero() {
		t.Errorf("record while running: %s, %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(e.home, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, output := cronResult(t, e, 1); output != "first\nlast\n" {
		t.Errorf("output %q", output)
	}
}

func TestCronRunIsStopped(t *testing.T) {
	e := newCronEnv(t)
	addCronJob(t, e, 1, "echo begun; sleep 60; echo ended")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.run(ctx, 1, 0) }()
	waitForOutput(t, e, 0, "begun\n")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	run, output := cronResult(t, e, 1)
	if run.Signal != int(syscall.SIGKILL) || run.End.IsZero() || output != "begun\n" {
		t.Errorf("run %+v, output %q", run, output)
	}
}

func TestCronRunDoesNotWaitForWhatTheCommandLeavesBehind(t *testing.T) {
	start := time.Now()
	_, run, output := runJob(t, "sleep 20 & echo $! >pid; echo done")
	if run.ExitCode != 0 || output != "done\n" || time.Since(start) > 10*time.Second {
		t.Errorf("after %v: %+v, %q", time.Since(start), run, output)
	}
}

func TestCronRunWithoutACommand(t *testing.T) {
	e := newCronEnv(t)
	if err := e.run(t.Context(), 1, 0); err == nil {
		t.Error("a job that does not exist ran")
	}
	var run api.CronRun
	data, err := os.ReadFile(filepath.Join(e.home, api.CronRunFile(1, 0)))
	if err != nil || json.Unmarshal(data, &run) != nil || run.Error == "" || run.End.IsZero() {
		t.Errorf("record: %s, %v", data, err)
	}
	// A file that is not one of the agent's.
	path := filepath.Join(e.configDir, e.user, api.CronJobFile(2))
	if err := os.WriteFile(path, []byte(`{"ID":2,"Command":"a\nb","Schedule":"@daily","Enabled":true}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t.Context(), 2, 0); err == nil {
		t.Error("a command of two lines ran")
	}
}

func TestCronRunStaysInTheSiteDirectory(t *testing.T) {
	e := newCronEnv(t)
	addCronJob(t, e, 1, "touch ran")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(e.home, ident.PanelDir)); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t.Context(), 1, 0); err == nil {
		t.Error("no error although the result cannot be written")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("written outside: %v", entries)
	}
}

func TestCronRunArguments(t *testing.T) {
	for _, tt := range []struct {
		uid  int
		args []string
		want string
	}{
		{0, []string{"1"}, "refusing to run as root"},
		{os.Getuid(), nil, "usage"},
		{os.Getuid(), []string{"x"}, "usage"},
		{os.Getuid(), []string{"-1"}, "usage"},
		{os.Getuid(), []string{"1", "2", "3"}, "usage"},
		{os.Getuid(), []string{"1", "0"}, "usage"},
		{os.Getuid(), []string{"1", "11"}, "usage"},
		{os.Getuid(), []string{"1", "x"}, "usage"},
		{os.Getuid(), []string{"1", "10"}, "not the user of a site"},
		// Whoever runs the tests is not the user of a site.
		{os.Getuid(), []string{"1"}, "not the user of a site"},
	} {
		var stderr strings.Builder
		if code := cronRunCommand(tt.uid, tt.args, &stderr); code == 0 || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("uid %d %q: %d %q, want %q", tt.uid, tt.args, code, stderr.String(), tt.want)
		}
	}
}

func TestCronRunSaysWhichCommandItWas(t *testing.T) {
	if _, run, _ := runJob(t, "echo a"); run.Of != api.CronCommandID("echo a") || run.Of == api.CronCommandID("echo b") {
		t.Errorf("%+v", run)
	}
}

// Runs that overlap do not write into the files of each other.
func TestCronRunKeepsTheResultsOfASlotApart(t *testing.T) {
	e := newCronEnv(t)
	addCronJob(t, e, 1, `echo "run $(ls | grep -c begun)"; touch begun$$; while [ ! -e go ]; do sleep 0.05; done; exit $(cat go)`)
	done := make(chan error, 2)
	for i, slot := range []int{3, 10} {
		go func() { done <- e.run(context.Background(), 1, slot) }()
		waitForOutput(t, e, slot, "run "+strconv.Itoa(i)+"\n")
	}
	// With its content at once: a job that finds it empty would end with 0.
	path := filepath.Join(e.home, "go")
	if err := errors.Join(os.WriteFile(path+".new", []byte("4"), 0o644), os.Rename(path+".new", path)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for _, slot := range []int{3, 10} {
		var run api.CronRun
		data, err := os.ReadFile(filepath.Join(e.home, api.CronRunFile(1, slot)))
		if err != nil || json.Unmarshal(data, &run) != nil || run.ExitCode != 4 || run.End.IsZero() {
			t.Errorf("slot %d: %s, %v", slot, data, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.home, api.CronRunFile(1, 0))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the files of a job that does not overlap: %v", err)
	}
}

func TestReserveThreads(t *testing.T) {
	reserveThreads(32)
	if n := pprof.Lookup("threadcreate").Count(); n < 32 {
		t.Errorf("%d threads", n)
	}
}
