package sysruntest

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

func TestFakeRecordsAndAnswers(t *testing.T) {
	boom := errors.New("boom")
	f := &Fake{Handle: func(c Call) (sysrun.Result, error) {
		if c.Path == "/bin/false" {
			return sysrun.Result{Stderr: "no"}, boom
		}
		return sysrun.Result{Stdout: "got " + c.Stdin}, nil
	}}
	args := []string{"a"}
	cred := sysrun.Cred{UID: 1, GID: 2}

	res, err := f.Run(t.Context(), sysrun.Cmd{Path: "/bin/cat", Args: args, Stdin: strings.NewReader("in"), As: &cred})
	if err != nil || res.Stdout != "got in" {
		t.Errorf("Run = %+v, %v", res, err)
	}
	args[0], cred.UID = "changed", 99 // must not alter the record

	var out bytes.Buffer
	res, err = f.Run(t.Context(), sysrun.Cmd{Path: "/bin/cat", Stdout: &out})
	if err != nil || res.Stdout != "" || out.String() != "got " {
		t.Errorf("with Cmd.Stdout: Run = %+v, %v, written %q", res, err, out.String())
	}
	if _, err := f.Run(t.Context(), sysrun.Cmd{Path: "/bin/false"}); !errors.Is(err, boom) {
		t.Errorf("error = %v, want the programmed one", err)
	}

	calls := f.Calls()
	if len(calls) != 3 {
		t.Fatalf("%d calls recorded, want 3", len(calls))
	}
	if c := calls[0]; c.Path != "/bin/cat" || c.Args[0] != "a" || c.Stdin != "in" || *c.As != (sysrun.Cred{UID: 1, GID: 2}) {
		t.Errorf("first call = %+v", c)
	}
}

func TestFakeRejectsWhatTheRealRunnerRejects(t *testing.T) {
	f := &Fake{}
	if _, err := f.Run(t.Context(), sysrun.Cmd{Path: "nginx"}); err == nil {
		t.Error("a relative path was accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.Run(ctx, sysrun.Cmd{Path: "/bin/true"}); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if n := len(f.Calls()); n != 0 {
		t.Errorf("%d calls recorded, want none", n)
	}
}
