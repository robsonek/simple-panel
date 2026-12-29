package sysrun_test

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const siteDir = "/var/www/example.com"

var siteCred = sysrun.Cred{UID: 1001, GID: 1002}

func newSiteFS(t *testing.T, r sysrun.Runner) sysrun.SiteFS {
	t.Helper()
	s, err := sysrun.NewSiteFS(r, siteDir, siteCred)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewSiteFSRejects(t *testing.T) {
	for name, tt := range map[string]struct {
		base string
		cred sysrun.Cred
	}{
		"relative base": {"example.com", siteCred},
		"unclean base":  {"/var/www/../../etc", siteCred},
		"file system":   {"/", siteCred},
		"root user":     {siteDir, sysrun.Cred{UID: 0, GID: 1002}},
		"root group":    {siteDir, sysrun.Cred{UID: 1001, GID: 0}},
	} {
		if _, err := sysrun.NewSiteFS(&sysruntest.Fake{}, tt.base, tt.cred); err == nil {
			t.Errorf("%s: NewSiteFS accepted it", name)
		}
	}
}

func TestSiteFSCommands(t *testing.T) {
	fake := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Args[1] == "read-tail" {
			return sysrun.Result{Stdout: "tail"}, nil
		}
		if c.Args[1] == "is-empty" {
			return sysrun.Result{Stdout: "yes\n"}, nil
		}
		return sysrun.Result{}, nil
	}}
	s := newSiteFS(t, fake)

	if err := s.MkdirAll(t.Context(), "a/b", 0o750); err != nil {
		t.Error(err)
	}
	if err := s.WriteFile(t.Context(), "a/b/c", []byte("content"), 0o640); err != nil {
		t.Error(err)
	}
	if data, err := s.ReadTail(t.Context(), "a/b/c", 100); err != nil || string(data) != "tail" {
		t.Errorf("ReadTail = %q, %v", data, err)
	}
	if empty, err := s.Empty(t.Context(), "a"); err != nil || !empty {
		t.Errorf("Empty = %v, %v", empty, err)
	}

	want := [][]string{
		{"fsop", "mkdir-all", siteDir, "a/b", "0750"},
		{"fsop", "write-file", siteDir, "a/b/c", "0640", "7"},
		{"fsop", "read-tail", siteDir, "a/b/c", "100"},
		{"fsop", "is-empty", siteDir, "a"},
	}
	calls := fake.Calls()
	if len(calls) != len(want) {
		t.Fatalf("%d calls, want %d", len(calls), len(want))
	}
	for i, c := range calls {
		if c.Path != "/usr/bin/simple-panel" || !slices.Equal(c.Args, want[i]) {
			t.Errorf("call %d = %s %q, want %q", i, c.Path, c.Args, want[i])
		}
		if c.As == nil || *c.As != siteCred {
			t.Errorf("call %d runs as %v, want %v", i, c.As, siteCred)
		}
	}
	if calls[1].Stdin != "content" {
		t.Errorf("stdin = %q, want the content", calls[1].Stdin)
	}
}

func TestSiteFSRejectsBeforeStartingAnything(t *testing.T) {
	fake := &sysruntest.Fake{}
	s := newSiteFS(t, fake)
	for _, rel := range []string{"", "/etc/shadow", "..", "../other", "a/../../other"} {
		if err := s.MkdirAll(t.Context(), rel, 0o750); err == nil {
			t.Errorf("MkdirAll accepted %q", rel)
		}
		if err := s.WriteFile(t.Context(), rel, nil, 0o640); err == nil {
			t.Errorf("WriteFile accepted %q", rel)
		}
		if _, err := s.ReadTail(t.Context(), rel, 1); err == nil {
			t.Errorf("ReadTail accepted %q", rel)
		}
	}
	if err := s.WriteFile(t.Context(), "x", nil, 0o4755); err == nil {
		t.Error("WriteFile accepted a setuid mode")
	}
	if err := s.MkdirAll(t.Context(), "x", 0o2755); err == nil {
		t.Error("MkdirAll accepted a setgid mode")
	}
	if _, err := s.ReadTail(t.Context(), "x", -1); err == nil {
		t.Error("ReadTail accepted a negative limit")
	}
	if _, err := s.Empty(t.Context(), "../x"); err == nil {
		t.Error("Empty accepted a path outside")
	}
	if err := s.Remove(t.Context(), "../x"); err == nil {
		t.Error("Remove accepted a path outside")
	}
	if n := len(fake.Calls()); n != 0 {
		t.Errorf("%d programs were started", n)
	}
}

// The child runs as the site user, who can tamper with it.
func TestSiteFSDoesNotTrustTheChild(t *testing.T) {
	fake := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Args[1] == "read-tail" {
			return sysrun.Result{Stdout: "too much"}, nil
		}
		return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: "bad\n\x1b[2J" + strings.Repeat("x", 10_000)}
	}}
	s := newSiteFS(t, fake)

	if data, err := s.ReadTail(t.Context(), "x", 3); err == nil {
		t.Errorf("ReadTail returned %q although the child exceeded the limit", data)
	}
	// Only its exit status says that a file is not there, and only for this operation.
	code := 0
	absent := newSiteFS(t, &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: code, Stderr: "file does not exist"}
	}})
	for _, code = range []int{1, sysrun.NoSuchFile} {
		if _, err := absent.ReadTail(t.Context(), "x", 3); err == nil || errors.Is(err, fs.ErrNotExist) != (code == sysrun.NoSuchFile) {
			t.Errorf("status %d: %v", code, err)
		}
		if err := absent.WriteFile(t.Context(), "x", nil, 0o640); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("status %d: %v", code, err)
		}
	}
	err := s.WriteFile(t.Context(), "x", []byte("secret"), 0o640)
	if err == nil {
		t.Fatal("WriteFile succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, "bad") || strings.ContainsAny(msg, "\n\x1b") || len(msg) > 1000 {
		t.Errorf("error must carry a short, escaped reason, got %q", msg)
	}
}

func TestSiteFSReadsSeveralFiles(t *testing.T) {
	answer := ""
	fake := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return sysrun.Result{Stdout: answer}, nil }}
	s := newSiteFS(t, fake)
	answer = "3\na\nb?\n0\n"
	if got, unread, err := s.ReadTails(t.Context(), "d", []string{"x", "y", "z"}, 5); err != nil || got[1] != nil || !slices.Equal(unread, []bool{false, true, false}) {
		t.Errorf("%q, %v, %v", got, unread, err)
	}
	answer = "3\na\nb-\n0\n"
	got, unread, err := s.ReadTails(t.Context(), "d", []string{"x", "y", "z"}, 5)
	if err != nil || len(got) != 3 || string(got[0]) != "a\nb" || got[1] != nil || got[2] == nil || len(got[2]) != 0 || slices.Contains(unread, true) {
		t.Errorf("%q, %v", got, err)
	}
	if want := []string{"fsop", "read-tails", siteDir, "d", "5", "x", "y", "z"}; !slices.Equal(fake.Calls()[0].Args, want) {
		t.Errorf("%q, want %q", fake.Calls()[0].Args, want)
	}
	// The child belongs to the site.
	for _, answer = range []string{"", "3\nabc", "3\nabc-\n", "6\nabcdef-\n-\n", "-1\n-\n-\n", "9\nabc", "-\n-\n-\n-\n", "x\n-\n-\n", "?", "??\n-\n-\n", strings.Repeat("-\n", 1000)} {
		if got, _, err := s.ReadTails(t.Context(), "d", []string{"x", "y", "z"}, 5); err == nil {
			t.Errorf("%.20q was understood: %q", answer, got)
		}
	}
	n := len(fake.Calls())
	if _, _, err := s.ReadTails(t.Context(), "../d", []string{"x"}, 5); err == nil {
		t.Error("a directory outside")
	}
	if _, _, err := s.ReadTails(t.Context(), "d", []string{"x"}, -1); err == nil {
		t.Error("a negative limit")
	}
	if len(fake.Calls()) != n {
		t.Error("something was started")
	}
}

func TestSiteFSLimitsTheChildInTime(t *testing.T) {
	r := runnerFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 5*time.Minute {
			t.Errorf("deadline = %v, %v; the site user can stop the child, so it needs one", deadline, ok)
		}
		return sysrun.Result{}, nil
	})
	if err := newSiteFS(t, r).MkdirAll(t.Context(), "x", 0o750); err != nil {
		t.Error(err)
	}
}

type runnerFunc func(context.Context, sysrun.Cmd) (sysrun.Result, error)

func (f runnerFunc) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) { return f(ctx, c) }
