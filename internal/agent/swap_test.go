package agent

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// The unit is one of the files of the server once the setup has turned it on, and only then: a server with other swap has none.
func TestTheUnitOfTheSwap(t *testing.T) {
	s := newServer(t)
	if err := os.MkdirAll(s.at("/etc/apt/apt.conf.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	renew := func() {
		t.Helper()
		r := &renewal{}
		if s.renewServer(t.Context(), r); len(r.Problems) > 0 {
			t.Errorf("%v", r.Problems)
		}
		if stale, err := s.compareServer(t.Context()); err != nil || len(stale) > 0 {
			t.Errorf("still to be done: %v, %v", stale, err)
		}
	}
	renew()
	if there, err := s.exists(SwapPath); err != nil || there {
		t.Errorf("the agent makes a unit for swap that the setup has not made: %v", err)
	}
	s.link(SwapPath, swapWanted)
	s.write(SwapPath, "[Swap]\nWhat=/swapfile\nPriority=5\n")
	if stale, err := s.compareServer(t.Context()); err != nil || !strings.Contains(stale[swapPart], SwapPath) || len(stale) != 1 {
		t.Errorf("another content: %v, %v", stale, err)
	}
	for _, spoil := range []func(){func() {}, func() {
		if err := os.Remove(s.at(SwapPath)); err != nil {
			t.Fatal(err)
		}
	}} {
		spoil()
		s.reset()
		if renew(); s.read(SwapPath) != string(SwapConf()) || !slices.ContainsFunc(s.lines(), func(l string) bool { return strings.HasSuffix(l, "systemctl daemon-reload") }) {
			t.Errorf("not written again: %s, %q", s.read(SwapPath), s.lines())
		}
	}
	s.reset()
	if renew(); slices.ContainsFunc(s.lines(), func(l string) bool { return strings.HasSuffix(l, "systemctl daemon-reload") }) {
		t.Errorf("written twice: %q", s.lines())
	}
}
