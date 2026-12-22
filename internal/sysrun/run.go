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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// maxCapture is how much of each output stream Run keeps in memory.
	maxCapture = 4 << 20

	// waitDelay is how long Run waits for the output streams to close after the
	// program itself has ended, in case it left a process behind that holds them.
	waitDelay = 10 * time.Second

	truncatedMark = "[earlier output truncated]\n"
)

// baseEnv is the whole environment of a program, apart from Cmd.Env.
var baseEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}

// ErrOutputTooLarge means that a program wrote more to stdout than Run
// captures. The program was not interrupted and exited successfully.
var ErrOutputTooLarge = errors.New("output too large to capture")

// Cred is the unprivileged identity a program runs with. Neither ID may be 0.
type Cred struct{ UID, GID uint32 }

func (c Cred) validate() error {
	if c.UID == 0 || c.GID == 0 {
		return fmt.Errorf("refusing to use UID %d and GID %d: neither may be 0", c.UID, c.GID)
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
	// Stdin is empty if nil.
	Stdin io.Reader
	// Stdout receives the output as it is produced and without a size limit.
	// If nil, the output is captured in Result.Stdout.
	Stdout io.Writer
	// As runs the program as another user without any supplementary groups.
	// If nil, it runs with the identity of the calling process.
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
	if c.As != nil {
		if err := c.As.validate(); err != nil {
			return fmt.Errorf("run %s: %w", c.Path, err)
		}
	}
	return nil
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
	Cmd    string // path of the program, without its arguments
	Code   int    // exit status, or -1 if a signal ended the program
	Stderr string // as in Result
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
	// *ExitError, and a cancelled ctx as ctx.Err(). Result is filled in as far
	// as possible even when there is an error.
	Run(ctx context.Context, c Cmd) (Result, error)
}

// Exec is the Runner that really starts programs. They run in / and in a
// session of their own, so they have no access to the caller's terminal.
type Exec struct{}

// Run implements Runner. When ctx is cancelled it kills the program's whole
// process group.
func (Exec) Run(ctx context.Context, c Cmd) (Result, error) {
	if err := c.Validate(); err != nil {
		return Result{}, err
	}
	stdout := &headBuffer{limit: maxCapture}
	stderr := &tailBuffer{limit: maxCapture}

	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Dir = "/"
	cmd.Env = append(append([]string{}, baseEnv...), c.Env...)
	cmd.Stdin = c.Stdin
	cmd.Stdout = stdout
	if c.Stdout != nil {
		cmd.Stdout = c.Stdout
	}
	cmd.Stderr = stderr
	// A new session also makes the program the leader of a new process group,
	// whose ID equals its PID.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if c.As != nil {
		// The empty group list is applied, which drops all supplementary groups.
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: c.As.UID, Gid: c.As.GID, Groups: []uint32{}}
	}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = waitDelay

	err := cmd.Run()
	res := Result{Stdout: stdout.buf.String(), Stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case err == nil && stdout.truncated:
		return res, fmt.Errorf("run %s: %w", c.Path, ErrOutputTooLarge)
	case err == nil:
		return res, nil
	case ctx.Err() != nil:
		return res, fmt.Errorf("run %s: %w", c.Path, ctx.Err())
	case errors.As(err, &exit):
		return res, &ExitError{Cmd: c.Path, Code: exit.ExitCode(), Stderr: res.Stderr}
	default:
		return res, fmt.Errorf("run %s: %w", c.Path, err)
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
