// Package sysruntest provides a Runner for tests that must not start programs.
package sysruntest

import (
	"context"
	"io"
	"slices"
	"sync"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Call is a recorded sysrun.Cmd, with everything that was sent to stdin.
type Call struct {
	Path      string
	Args, Env []string
	Stdin     string
	Dir       string
	As        *sysrun.Cred
}

// Fake is a sysrun.Runner that records every call and starts nothing. Commands
// that the real Runner would refuse are refused as well and not recorded. It is
// safe for concurrent use.
type Fake struct {
	// Handle provides the outcome of a call. If nil, every call succeeds without
	// output. Result.Stdout goes to Cmd.Stdout if that is set.
	Handle func(Call) (sysrun.Result, error)

	mu    sync.Mutex
	calls []Call
}

// Run implements sysrun.Runner.
func (f *Fake) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if err := c.Validate(); err != nil {
		return sysrun.Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return sysrun.Result{}, err
	}
	call := Call{Path: c.Path, Args: slices.Clone(c.Args), Env: slices.Clone(c.Env), Dir: c.Dir}
	if c.As != nil {
		as := *c.As
		call.As = &as
	}
	if c.Stdin != nil {
		in, err := io.ReadAll(c.Stdin)
		if err != nil {
			return sysrun.Result{}, err
		}
		call.Stdin = string(in)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()

	if f.Handle == nil {
		return sysrun.Result{}, nil
	}
	res, err := f.Handle(call)
	if c.Stdout != nil {
		if _, werr := io.WriteString(c.Stdout, res.Stdout); err == nil {
			err = werr
		}
		res.Stdout = ""
	}
	return res, err
}

// Changer makes any Runner what package apt needs to change packages, for tests that have no service
// which such a change could restart in the middle of something.
type Changer struct{ sysrun.Runner }

func (r Changer) Change(ctx context.Context, c sysrun.Cmd, _ []string) (sysrun.Result, error) {
	return r.Run(ctx, c)
}

// Change makes a Fake what package apt needs to change packages. There is no service that such a change
// could restart.
func (f *Fake) Change(ctx context.Context, c sysrun.Cmd, _ []string) (sysrun.Result, error) {
	return f.Run(ctx, c)
}

// Calls returns the calls so far, in order.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}
