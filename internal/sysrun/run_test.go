package sysrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

func TestRunPassesArgumentsLiterally(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "x")
	args := []string{`"; touch ` + marker + `"`, "$(touch " + marker + ")", "", "a b", "*", "line\nbreak"}

	res, err := Exec{}.Run(t.Context(), helperCmd(t, "args", args...))
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for _, a := range args {
		fmt.Fprintf(&want, "%q\n", a)
	}
	if res.Stdout != want.String() {
		t.Errorf("program received:\n%s\nwant:\n%s", res.Stdout, want.String())
	}
	if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an argument was executed: %s exists (%v)", marker, err)
	}
}

func TestRunEnvironmentIsMinimal(t *testing.T) {
	t.Setenv("SIMPLE_PANEL_LEAK", "secret")
	c := helperCmd(t, "env")
	c.Env = []string{"EXTRA=1"}

	res, err := Exec{}.Run(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	slices.Sort(got)
	want := []string{"EXTRA=1", "LANG=C.UTF-8", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	if !slices.Equal(got, want) {
		t.Errorf("child environment = %q, want %q", got, want)
	}
}

func TestRunStartsInRootDirectory(t *testing.T) {
	res, err := Exec{}.Run(t.Context(), helperCmd(t, "cwd"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "/\n" {
		t.Errorf("working directory = %q, want /", res.Stdout)
	}
}

func TestRunNonZeroExit(t *testing.T) {
	c := helperCmd(t, "echo-stdin-and-fail")
	c.Args = append(c.Args, "argument-secret")
	c.Env = []string{"TOKEN=environment-secret"}
	c.Stdin = strings.NewReader("stdin-secret")

	_, err := Exec{}.Run(t.Context(), c)
	var exit *ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("error = %v (%T), want *ExitError", err, err)
	}
	if exit.Cmd != c.Path || exit.Code != 3 {
		t.Errorf("ExitError = {Cmd: %q, Code: %d}, want {%q, 3}", exit.Cmd, exit.Code, c.Path)
	}
	if exit.Stderr != "stdin-secret" {
		t.Errorf("Stderr = %q, want what the program wrote", exit.Stderr)
	}
	// The program echoed its input, so the message must not repeat its output.
	for _, format := range []string{"%v", "%+v", "%s", "%q"} {
		if msg := fmt.Sprintf(format, err); strings.Contains(msg, "secret") {
			t.Errorf("error formatted with %s leaks a secret: %s", format, msg)
		}
	}
}

func TestRunStdinAndStdoutStreams(t *testing.T) {
	var out bytes.Buffer
	c := helperCmd(t, "cat")
	c.Stdin = strings.NewReader("hello")
	c.Stdout = &out

	res, err := Exec{}.Run(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "hello" || res.Stdout != "" {
		t.Errorf("Cmd.Stdout got %q and Result.Stdout %q, want %q and nothing", out.String(), res.Stdout, "hello")
	}
}

func TestRunRejectsInvalidCommands(t *testing.T) {
	tests := map[string]Cmd{
		"empty path":    {},
		"bare name":     {Path: "true"},
		"relative path": {Path: "./true"},
		"root user":     {Path: "/usr/bin/true", As: &Cred{UID: 0, GID: 1000}},
		"root group":    {Path: "/usr/bin/true", As: &Cred{UID: 1000, GID: 0}},
		"zero Cred":     {Path: "/usr/bin/true", As: &Cred{}},
		"malformed Env": {Path: "/usr/bin/true", Env: []string{"NOVALUE"}},
		// setresuid and setresgid take -1 as "do not change".
		"unchanged user":  {Path: "/usr/bin/true", As: &Cred{UID: math.MaxUint32, GID: 1000}},
		"unchanged group": {Path: "/usr/bin/true", As: &Cred{UID: 1000, GID: math.MaxUint32}},
		"translation path for another user": {
			Path: "/usr/bin/true", Env: []string{"LANGUAGE=../../tmp"}, As: &Cred{UID: 1000, GID: 1000},
		},
		"loader variable for another user": {
			Path: "/usr/bin/true", Env: []string{"LD_PRELOAD=/tmp/x.so"}, As: &Cred{UID: 1000, GID: 1000},
		},
		"empty Env name": {Path: "/usr/bin/true", Env: []string{"=x"}},
	}
	for name, c := range tests {
		t.Run(name, func(t *testing.T) {
			if err := c.Validate(); err == nil {
				t.Error("Validate accepted it")
			}
			if _, err := (Exec{}).Run(t.Context(), c); err == nil {
				t.Error("Run accepted it")
			}
		})
	}
}

func TestRunMissingProgram(t *testing.T) {
	_, err := Exec{}.Run(t.Context(), Cmd{Path: filepath.Join(t.TempDir(), "missing")})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want fs.ErrNotExist", err)
	}
}

func TestRunStdoutOverLimitIsAnError(t *testing.T) {
	c := helperCmd(t, "flood", strconv.Itoa(maxCapture), "0")
	res, err := Exec{}.Run(t.Context(), c)
	if !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("error = %v, want ErrOutputTooLarge", err)
	}
	if len(res.Stdout) != maxCapture {
		t.Errorf("captured %d bytes, want the first %d", len(res.Stdout), maxCapture)
	}
}

func TestRunStderrOverLimitKeepsTheEnd(t *testing.T) {
	c := helperCmd(t, "flood", "0", strconv.Itoa(3*maxCapture))
	res, err := Exec{}.Run(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(truncatedMark) + maxCapture; len(res.Stderr) != want {
		t.Errorf("captured %d bytes, want %d", len(res.Stderr), want)
	}
	if !strings.HasPrefix(res.Stderr, truncatedMark) || !strings.HasSuffix(res.Stderr, "xEND") {
		t.Error("stderr does not start with the truncation mark and end with the last output")
	}
}

func TestCommandLineForAnotherUser(t *testing.T) {
	c := Cmd{Path: "/usr/bin/id", Args: []string{"--help", "-u"}, As: &Cred{UID: 1001, GID: 1002}}
	path, args := c.commandLine()
	want := []string{"--reuid=1001", "--regid=1002", "--clear-groups", "--inh-caps=-all", "--no-new-privs", "--", "/usr/bin/id", "--help", "-u"}
	if path != "/usr/bin/setpriv" || !slices.Equal(args, want) {
		t.Errorf("command line = %s %q, want setpriv %q", path, args, want)
	}
	c.As = nil
	if path, args := c.commandLine(); path != c.Path || !slices.Equal(args, c.Args) {
		t.Errorf("command line without As = %s %q", path, args)
	}
}

// blockingWriter blocks in every Write until release is closed.
type blockingWriter struct{ entered, release chan struct{} }

func (w blockingWriter) Write(p []byte) (int, error) {
	w.entered <- struct{}{}
	<-w.release
	return len(p), nil
}

// runInTime fails the test if Run needs longer than limit.
func runInTime(t *testing.T, ctx context.Context, limit time.Duration, c Cmd) (Result, error) {
	t.Helper()
	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := Exec{}.Run(ctx, c)
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		return o.res, o.err
	case <-time.After(limit):
		t.Fatalf("Run did not return within %v", limit)
		return Result{}, nil
	}
}

func TestRunCancelWithIdleStdin(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	c := helperCmd(t, "cat")
	c.Stdin = r

	if _, err := runInTime(t, ctx, waitDelay/2, c); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	r.Close() // what the doc comment allows
}

func TestRunCancelWithBlockedStdout(t *testing.T) {
	w := blockingWriter{make(chan struct{}, 100), make(chan struct{})}
	defer close(w.release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-w.entered
		cancel()
	}()
	c := helperCmd(t, "spawn-and-sleep")
	c.Stdout = w

	if _, err := runInTime(t, ctx, waitDelay/2, c); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// Until Run has stopped looking for a cancellation, no other program may get the ID of
// the process group that it would kill, even if nobody is left in that group.
func TestRunKeepsTheGroupIDWhileItWaits(t *testing.T) {
	w := heldWriter{make(chan string, 1), make(chan struct{})}
	c := helperCmd(t, "pid")
	c.Stdout = w
	done := make(chan error, 1)
	go func() {
		_, err := Exec{}.Run(t.Context(), c)
		done <- err
	}()
	pid, err := strconv.Atoi(strings.TrimSpace(<-w.text))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // the program ends meanwhile
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("the ID %d is free although Run may still kill the group: %v", pid, err)
	}
	close(w.release)
	if err := <-done; err != nil {
		t.Errorf("error = %v", err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("nobody has waited for the program: %v", err)
	}
}

// heldWriter passes on what it gets and then blocks.
type heldWriter struct {
	text    chan string
	release chan struct{}
}

func (w heldWriter) Write(p []byte) (int, error) {
	w.text <- string(p)
	<-w.release
	return len(p), nil
}

// The program is long gone here, so there is nothing left to kill.
func TestRunCancelAfterExitWithBlockedStdout(t *testing.T) {
	w := blockingWriter{make(chan struct{}, 100), make(chan struct{})}
	defer close(w.release)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c := helperCmd(t, "args", "x")
	c.Stdout = w

	if _, err := runInTime(t, ctx, waitDelay/2, c); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
}

func TestRunDoesNotWaitForUnreadStdin(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	c := helperCmd(t, "args", "x")
	c.Stdin = r
	if res, err := runInTime(t, t.Context(), waitDelay/2, c); err != nil || res.Stdout != "\"x\"\n" {
		t.Errorf("Run = %+v, %v, want success", res, err)
	}
}

// Otherwise a program could succeed on half of its input.
func TestRunReportsStdinAndStdoutErrors(t *testing.T) {
	broken := errors.New("source broke")
	c := helperCmd(t, "cat")
	c.Stdin = io.MultiReader(strings.NewReader("half"), iotest.ErrReader(broken))
	if _, err := (Exec{}).Run(t.Context(), c); !errors.Is(err, broken) {
		t.Errorf("error = %v, want the one of Stdin", err)
	}

	r, w := io.Pipe()
	r.CloseWithError(broken)
	c = helperCmd(t, "args", "x")
	c.Stdout = w
	if _, err := (Exec{}).Run(t.Context(), c); !errors.Is(err, broken) {
		t.Errorf("error = %v, want the one of Stdout", err)
	}
}

func TestRunReportsStdoutErrorNextToExitError(t *testing.T) {
	broken := errors.New("destination broke")
	r, w := io.Pipe()
	r.CloseWithError(broken)
	c := helperCmd(t, "print-and-fail")
	c.Stdout = w

	_, err := Exec{}.Run(t.Context(), c)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 3 {
		t.Errorf("error = %v, want an ExitError with code 3", err)
	}
	if !errors.Is(err, broken) {
		t.Errorf("error = %v, want it to include the one of Stdout", err)
	}
}

// Under -race this checks that memory passed to Run is free for reuse even
// after a cancellation.
func TestRunReleasesInMemoryStreams(t *testing.T) {
	for i := range 20 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i)*5*time.Millisecond)
		data := bytes.Repeat([]byte("x"), 8<<20)
		var out bytes.Buffer
		c := helperCmd(t, "cat")
		c.Stdin = bytes.NewReader(data)
		c.Stdout = &out
		Exec{}.Run(ctx, c)
		cancel()
		clear(data)
		out.Reset()
	}
}

// pidWriter passes on the first line written to it.
type pidWriter struct {
	buf  bytes.Buffer
	line chan string
}

func (w *pidWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	if line, err := w.buf.ReadString('\n'); err == nil {
		w.line <- strings.TrimSpace(line)
	}
	return len(p), nil
}

func TestRunCancelKillsTheProcessGroup(t *testing.T) {
	t.Run("while the program runs", func(t *testing.T) { testCancelKillsTheChild(t, "spawn-and-sleep", 0) })
	// The child holds the output, so Run still waits. The delay lets the program
	// end first.
	t.Run("after the program", func(t *testing.T) { testCancelKillsTheChild(t, "spawn-and-exit", 500*time.Millisecond) })
}

func testCancelKillsTheChild(t *testing.T, mode string, delay time.Duration) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := &pidWriter{line: make(chan string, 1)}
	c := helperCmd(t, mode)
	c.Stdout = out

	done := make(chan error, 1)
	go func() {
		_, err := Exec{}.Run(ctx, c)
		done <- err
	}()

	var child int
	select {
	case line := <-out.line:
		var err error
		if child, err = strconv.Atoi(line); err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("the program ended early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the program did not start its child")
	}

	time.Sleep(delay)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	case <-time.After(waitDelay / 2):
		t.Error("Run did not return promptly after the cancellation")
	}

	// init reaps the orphan a moment after it is killed.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if err := syscall.Kill(child, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			syscall.Kill(child, syscall.SIGKILL)
			t.Fatalf("child %d survived the cancellation", child)
		}
	}
}

func TestRunInADirectory(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := helperCmd(t, "cwd")
	c.Dir = dir
	res, err := Exec{}.Run(t.Context(), c)
	if err != nil || res.Stdout != dir+"\n" {
		t.Errorf("working directory = %q, %v, want %s", res.Stdout, err, dir)
	}
	for name, c := range map[string]Cmd{
		"a relative directory": {Path: "/bin/true", Dir: "x"},
		// Root would have to enter a directory that the user controls.
		"a directory with As": {Path: "/bin/true", Dir: "/tmp", As: &Cred{UID: 1, GID: 1}},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestRunMergesStderr(t *testing.T) {
	for _, toFile := range []bool{false, true} {
		var out bytes.Buffer
		c := helperCmd(t, "flood", "3", "4")
		c.Stdout, c.MergeStderr = &out, true
		var f *os.File
		if toFile {
			var err error
			if f, err = os.Create(filepath.Join(t.TempDir(), "out")); err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			c.Stdout = f
		}
		res, err := Exec{}.Run(t.Context(), c)
		if err != nil || res.Stderr != "" {
			t.Fatalf("%+v, %v", res, err)
		}
		if toFile {
			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			out.Write(data)
		}
		if got := out.String(); got != "xxxENDxxxxEND" {
			t.Errorf("to a file %v: output %q", toFile, got)
		}
	}
}

func TestExitErrorTellsTheSignal(t *testing.T) {
	_, err := Exec{}.Run(t.Context(), helperCmd(t, "kill-self"))
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != -1 || exit.Signal != syscall.SIGTERM {
		t.Errorf("error = %#v, want one that names SIGTERM", err)
	}
}
