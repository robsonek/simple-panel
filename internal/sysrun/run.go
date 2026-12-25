// Package sysrun starts programs and changes files for the agent. It is the
// only package that may start a process, and it never involves a shell: a
// program is an absolute path plus a list of arguments.
//
// Files come in two kinds. WriteFile and Txn are for root-owned locations such
// as /etc/simple-panel, where nobody but root can plant a symbolic link. A site
// directory belongs to its possibly hostile user, so the only way into it is
// SiteFS, which does the work in a child process with that user's permissions.
package sysrun

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	// maxCapture is how much of each output stream Run keeps in memory.
	maxCapture = 4 << 20

	// waitDelay is how long Run waits for the output streams to close after the
	// program itself has ended, in case it left a process behind that holds them.
	waitDelay = 10 * time.Second

	// cancelDelay replaces waitDelay once the context is cancelled.
	cancelDelay = time.Second

	// setpriv is part of util-linux, which every Debian system has.
	setpriv = "/usr/bin/setpriv"

	truncatedMark = "[earlier output truncated]\n"
)

// baseEnv is the whole environment of a program, apart from Cmd.Env.
var baseEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}

// ErrOutputTooLarge means that a program wrote more to stdout than Run
// captures. The program was not interrupted and exited successfully.
var ErrOutputTooLarge = errors.New("output too large to capture")

// Cred is the unprivileged identity a program runs with. Neither ID may be 0 or
// 4294967295, which is -1 to the system calls and means "keep the current one".
type Cred struct{ UID, GID uint32 }

func (c Cred) validate() error {
	if c.UID == 0 || c.GID == 0 {
		return fmt.Errorf("refusing to use UID %d and GID %d: neither may be 0", c.UID, c.GID)
	}
	if c.UID == math.MaxUint32 || c.GID == math.MaxUint32 {
		return fmt.Errorf("refusing to use UID %d and GID %d: %d would keep the current one", c.UID, c.GID, uint32(math.MaxUint32))
	}
	return nil
}

// Cmd describes one run of a program.
type Cmd struct {
	// Path is the absolute path of the program; PATH is never searched.
	Path string
	// Args are the arguments after the program name. Every local user can read
	// them in the process list, so secrets belong in Stdin.
	Args []string
	// Env is added to the minimal environment, as "NAME=value".
	Env []string
	// Dir is the working directory, an absolute path; "/" if empty. It cannot be
	// combined with As, because the caller would enter it with its own rights.
	Dir string
	// MergeStderr sends stderr where Stdout goes, in the order in which the
	// program writes. Result.Stderr is then empty.
	MergeStderr bool
	// Stdin is empty if nil. If it fails, so does Run, unless the program does.
	//
	// Run does not wait for a Read that blocks after the program has ended, so
	// one may still be in progress when Run returns, with or without an error.
	// The caller may then only close Stdin to unblock it, provided that Close may
	// be called during a Read, as with io.PipeReader, os.File and net.Conn.
	Stdin io.Reader
	// Stdout receives the output as it is produced and without a size limit.
	// If nil, the output is captured in Result.Stdout.
	//
	// If Run returns nil or an *ExitError, Stdout is no longer in use and has
	// received everything, unless it failed itself: that error is then joined to
	// the *ExitError. After any other error it may be incomplete, and a Write may
	// still be in progress; the caller may then only close it, as above.
	//
	// A *bytes.Buffer, *bytes.Reader or *strings.Reader never blocks. As Stdin or
	// Stdout it is never in use after Run has returned.
	Stdout io.Writer
	// As runs the program as another user, without supplementary groups or
	// capabilities. If nil, it runs with the identity of the calling process.
	//
	// no_new_privs is set as well, so setuid and setgid helpers do not work for
	// the program and its children. The program is started by setpriv with
	// execvp, which runs an executable text file without a "#!" line through
	// /bin/sh, still as that user.
	//
	// If the program cannot be executed, As turns that into an *ExitError with
	// Code 126 or 127, the reason being in Stderr.
	As *Cred
}

// Validate reports whether a Runner would refuse to start c.
func (c Cmd) Validate() error {
	if !filepath.IsAbs(c.Path) {
		return fmt.Errorf("program path %q is not absolute", c.Path)
	}
	for _, e := range c.Env {
		// The entry may hold a secret, so it is not repeated here.
		if strings.IndexByte(e, '=') < 1 {
			return fmt.Errorf("run %s: malformed environment entry", c.Path)
		}
	}
	if c.Dir != "" && (!filepath.IsAbs(c.Dir) || c.As != nil) {
		return fmt.Errorf("run %s: a working directory must be absolute and without As", c.Path)
	}
	if c.As != nil {
		if err := c.As.validate(); err != nil {
			return fmt.Errorf("run %s: %w", c.Path, err)
		}
		// setpriv gets Env too, while it is still root.
		for _, e := range c.Env {
			if name, _, _ := strings.Cut(e, "="); loaderVariable.MatchString(name) {
				return fmt.Errorf("run %s: environment variable %s is not allowed together with As", c.Path, name)
			}
		}
	}
	return nil
}

// loaderVariable matches what makes the C library load code or data from
// elsewhere.
var loaderVariable = regexp.MustCompile(`^(LD_.*|GCONV_PATH|GLIBC_TUNABLES|LANGUAGE|LOCPATH|NLSPATH)$`)

// commandLine returns the program to start and its arguments.
//
// The Go runtime could change the user by itself, but does that in the child
// before it executes the program. Until then it blocks every other start of a
// process, and no context applies. A site user who sends SIGSTOP to all of his
// processes would hit that child and freeze the agent. setpriv changes the user
// after it was executed, when it can be killed like any other program.
func (c Cmd) commandLine() (path string, args []string) {
	if c.As == nil {
		return c.Path, c.Args
	}
	// Without inheritable capabilities there are no ambient ones either, and the
	// change to a UID other than 0 drops the rest.
	return setpriv, append([]string{
		fmt.Sprintf("--reuid=%d", c.As.UID),
		fmt.Sprintf("--regid=%d", c.As.GID),
		"--clear-groups",
		"--inh-caps=-all",
		"--no-new-privs",
		"--", c.Path,
	}, c.Args...)
}

// Result holds the captured output of a program.
type Result struct {
	// Stdout is empty if Cmd.Stdout was set. Output over 4 MiB is cut off, which
	// Run reports as ErrOutputTooLarge.
	Stdout string
	// Stderr holds the last 4 MiB, after a line that marks the truncation.
	Stderr string
}

// ExitError reports a program that ran but did not exit with status 0.
type ExitError struct {
	Cmd    string         // path of the program, without its arguments
	Code   int            // exit status, or -1 if a signal ended the program
	Signal syscall.Signal // that ended the program, or 0
	Stderr string         // as in Result
}

// Error leaves out the arguments and Stderr, because programs like to repeat
// their input, secrets included, when they complain about it. A caller that
// knows its program to be harmless can add Stderr itself.
func (e *ExitError) Error() string {
	if e.Code < 0 {
		return e.Cmd + ": ended by a signal"
	}
	return fmt.Sprintf("%s: exit status %d", e.Cmd, e.Code)
}

// Runner starts programs. Exec is the real one; tests use sysruntest.Fake.
type Runner interface {
	// Run runs c and waits for it to end. A non-zero exit status is reported as
	// *ExitError, to be found with errors.As, and a cancelled ctx as ctx.Err().
	// Result is filled in as far as possible even when there is an error.
	Run(ctx context.Context, c Cmd) (Result, error)
}

// Exec is the Runner that really starts programs. They run in / and in a
// session of their own, so they have no access to the caller's terminal.
type Exec struct{}

// Run implements Runner. When ctx is cancelled it kills the program's whole
// process group and returns shortly after, even if Cmd.Stdin or Cmd.Stdout
// blocks. That includes what the program has left behind, for as long as Run
// waits for the rest of the output.
func (Exec) Run(ctx context.Context, c Cmd) (Result, error) {
	if err := c.Validate(); err != nil {
		return Result{}, err
	}
	path, args := c.commandLine()
	// Not CommandContext, which may still kill the group when cmd.Wait has just given
	// up its ID.
	cmd := exec.Command(path, args...)
	cmd.Dir = cmp.Or(c.Dir, "/")
	cmd.Env = append(append([]string{}, baseEnv...), c.Env...)
	// A new session also makes the program the leader of a new process group,
	// whose ID equals its PID.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	captured := &headBuffer{limit: maxCapture}
	stderr := &tailBuffer{limit: maxCapture}
	if c.Stdout == nil {
		c.Stdout = captured
	}
	var errOut io.Writer = stderr
	if c.MergeStderr {
		errOut = nil
	}
	s, err := connect(cmd, c.Stdin, c.Stdout, errOut)
	if err != nil {
		return Result{}, fmt.Errorf("run %s: %w", c.Path, err)
	}
	if err = ctx.Err(); err == nil {
		err = cmd.Start()
	}
	if err != nil {
		s.close()
		return Result{}, fmt.Errorf("run %s: %w", c.Path, err)
	}
	stop := killOnCancel(ctx, cmd.Process.Pid)
	s.start()
	waitForExit(cmd.Process.Pid)
	stdinErr, stdoutErr, stderrErr := s.finish(ctx)
	killed := stop()
	// Only this gives up the ID of the process group, so it comes after the last kill.
	err = cmd.Wait()

	res := Result{Stdout: captured.buf.String(), Stderr: stderr.String()}
	var exit *exec.ExitError
	abandoned := errors.Is(stdoutErr, exec.ErrWaitDelay)
	switch {
	case killed || ctx.Err() != nil && (err != nil || abandoned || stderrErr != nil):
		err = ctx.Err()
	case abandoned && c.Stdout != captured:
		// Not an ExitError, because that promises that Stdout is not in use.
		err = fmt.Errorf("%v, but its output could not be delivered: %w", cmd.ProcessState, stdoutErr)
	case errors.As(err, &exit):
		failed := &ExitError{Cmd: c.Path, Code: exit.ExitCode(), Stderr: res.Stderr}
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			failed.Signal = status.Signal()
		}
		err = failed
		if stdoutErr != nil && !abandoned {
			err = errors.Join(err, fmt.Errorf("write stdout: %w", stdoutErr))
		}
		return res, err
	case err != nil:
	case stdinErr != nil:
		err = fmt.Errorf("read stdin: %w", stdinErr)
	case stdoutErr != nil:
		err = stdoutErr
	case stderrErr != nil:
		err = stderrErr
	case captured.truncated:
		err = ErrOutputTooLarge
	}
	if err != nil {
		return res, fmt.Errorf("run %s: %w", c.Path, err)
	}
	return res, nil
}

// killOnCancel kills a process group as soon as ctx is done. stop ends that and
// reports whether it has happened. The leader must not be waited for before stop has
// returned: until then its PID, which is the ID of the group, stays taken, even if
// nobody else is in the group any more.
func killOnCancel(ctx context.Context, group int) (stop func() bool) {
	done := make(chan struct{})
	cancel := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = syscall.Kill(-group, syscall.SIGKILL) // nobody may be left
	})
	return func() bool {
		if cancel() {
			return false
		}
		<-done
		return true
	}
}

// waitForExit returns when a child process has ended, and leaves it to be waited for.
func waitForExit(pid int) {
	const idIsPID = 1   // P_PID
	var info [16]uint64 // room for a siginfo_t, which is not needed
	for errno := syscall.EINTR; errno == syscall.EINTR; {
		_, _, errno = syscall.Syscall6(syscall.SYS_WAITID, idIsPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
	}
}

// headBuffer keeps the first limit bytes written to it. It accepts and drops
// the rest, because an error would break the pipe and kill the program.
type headBuffer struct {
	limit     int64
	buf       bytes.Buffer
	truncated bool
}

func (b *headBuffer) Write(p []byte) (int, error) {
	keep := p
	if room := b.limit - int64(b.buf.Len()); int64(len(p)) > room {
		keep = p[:room]
		b.truncated = true
	}
	b.buf.Write(keep)
	return len(p), nil
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	limit     int
	buf       []byte
	truncated bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	// Trimming only at twice the limit keeps the cost per byte constant.
	if len(b.buf) > 2*b.limit {
		b.trim()
	}
	return len(p), nil
}

func (b *tailBuffer) trim() {
	if over := len(b.buf) - b.limit; over > 0 {
		b.buf = b.buf[:copy(b.buf, b.buf[over:])]
		b.truncated = true
	}
}

func (b *tailBuffer) String() string {
	b.trim()
	if b.truncated {
		return truncatedMark + string(b.buf)
	}
	return string(b.buf)
}
