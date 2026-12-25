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

// Each program guards something else, and the owner has to know what is open.
func TestPortsProblemNamesWhatIsOpen(t *testing.T) {
	bind := errors.New("bind4: no such program")
	ranged := &rangeError{errors.New("range: no such program")}
	const all, some = "sites can open ports of this server", "sites can choose which of the ports"
	for name, tt := range map[string]struct {
		err       error
		all, some bool
	}{
		"nothing":      {errors.Join(), false, false},
		"only bind":    {errors.Join(bind), true, false},
		"only range":   {errors.Join(nil, nil, ranged), false, true},
		"both":         {errors.Join(bind, bind, ranged), true, true},
		"no directory": {errors.New("no bpf"), true, false},
	} {
		s := newServer(t)
		s.unguarded = tt.err
		if got := s.portsProblem(); strings.Contains(got, all) != tt.all || strings.Contains(got, some) != tt.some || strings.Contains(got, "\n") {
			t.Errorf("%s: %q", name, got)
		}
	}
}
