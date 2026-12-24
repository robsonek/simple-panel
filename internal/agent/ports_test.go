package agent

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSitesCannotOpenPorts(t *testing.T) {
	s := newServer(t)
	guarded := 0
	s.guard = func() error { guarded++; return errors.New("no such system call") }
	spec := staticSite(t, "a.test")
	s.apply(spec)
	if guarded == 0 {
		t.Error("nothing keeps the site from opening ports")
	}
	problem := func() bool {
		return slices.ContainsFunc(s.status(spec).Drift, func(d string) bool {
			return strings.Contains(d, "sites can open ports") && strings.Contains(d, "no such system call")
		})
	}
	if !problem() {
		t.Errorf("drift %q", s.status(spec).Drift)
	}
	s.guard = func() error { return nil }
	s.apply(spec)
	if problem() {
		t.Errorf("drift %q after it worked", s.status(spec).Drift)
	}
}
