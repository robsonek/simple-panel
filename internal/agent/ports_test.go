package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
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
	socket := &socketError{unusualSockets, errors.New("socket: no such program")}
	ranged := &rangeError{errors.New("range: no such program")}
	const all, some = "sites can open ports of this server", "sites can choose which of the ports"
	for name, tt := range map[string]struct {
		err       error
		all, some bool
	}{
		"nothing":        {errors.Join(), false, false},
		"only bind":      {errors.Join(bind), true, false},
		"only range":     {errors.Join(nil, nil, ranged), false, true},
		"both":           {errors.Join(bind, bind, ranged), true, true},
		"no directory":   {errors.New("no bpf"), true, false},
		"sockets":        {errors.Join(socket), false, false},
		"nothing at all": {errors.Join(nothingGuarded(errors.New("no control groups"))...), true, false},
	} {
		s := newServer(t)
		s.unguarded = tt.err
		if got := s.portsProblem(); strings.Contains(got, all) != tt.all || strings.Contains(got, some) != tt.some || strings.Contains(got, "\n") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// That is about the server: no site differs for it, and applying one does not stop. The dashboard says it.
func TestUnusualSocketsAreAMatterOfTheServer(t *testing.T) {
	s := newServer(t)
	ports, sockets := errors.New("bind4: no such program"), &socketError{unusualSockets, errors.New("socket: no such program")}
	names, more := &socketError{abstractNames, errors.New("unixconnect: no such program")}, &socketError{abstractNames, errors.New("unixsend: no such program")}
	spec := staticSite(t, "a.test")
	for _, tt := range []struct {
		err   error
		drift int
		want  []string // parts of what the server says
	}{
		{errors.Join(sockets), 0, []string{"sites can open sockets of unusual kinds, such as SCTP, which none of them needs: socket: no such program"}},
		{errors.Join(ports, sockets, names, more), 1, []string{"sites can open ports of this server", "sites can open sockets of unusual kinds", "sites can reach programs of each other that listen at an abstract name: unixconnect: no such program, unixsend: no such program"}},
		{nil, 0, nil},
	} {
		s.guard = func() error { return tt.err }
		s.apply(spec)
		if drift := s.status(spec).Drift; len(drift) != tt.drift {
			t.Errorf("%v: drift %q", tt.err, drift)
		}
		got := s.machine().Unguarded
		if len(got) != len(tt.want) {
			t.Errorf("%v: %q", tt.err, got)
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], tt.want[i]) {
				t.Errorf("%v: %q", tt.err, got)
			}
		}
		var said []string
		if err := s.ensureNginxBase(t.Context(), func(m string) { said = append(said, m) }); err != nil {
			t.Fatal(err)
		}
		if warned := strings.Contains(strings.Join(said, "\n"), "Warning: sites can open sockets"); warned != errors.Is(tt.err, sockets) {
			t.Errorf("%v: the setup says %q", tt.err, said)
		}
	}
}

// If nothing could be loaded, the owner has to know all of it.
func TestNothingGuardedNamesAll(t *testing.T) {
	s := newServer(t)
	s.unguarded = errors.Join(nothingGuarded(errors.New("no control groups"))...)
	if got := s.machine().Unguarded; len(got) != 3 || !strings.Contains(got[0], "open ports") || !strings.Contains(got[1], "unusual kinds") || !strings.Contains(got[2], "abstract name") {
		t.Errorf("%q", got)
	}
}

func TestAModuleFromBeforeIsSaid(t *testing.T) {
	s := newServer(t)
	s.apply(staticSite(t, "a.test"))
	if got := s.machine().Unguarded; len(got) > 0 {
		t.Errorf("%q", got)
	}
	s.write("/sys/module/smc/refcnt", "0\n")
	if got := s.machine().Unguarded; len(got) != 1 || !strings.Contains(got[0], "module smc") || !strings.Contains(got[0], "restarts") {
		t.Errorf("%q", got)
	}
	s.write(modulesConf, "# I need it\n")
	if got := s.machine().Unguarded; len(got) > 0 {
		t.Errorf("although somebody wants it: %q", got)
	}
}

// If the unit has not kept sites from anything at the start of the server, the agent was the first to do it.
func TestSitesFromBeforeTheGuardAreSaid(t *testing.T) {
	for name, tt := range map[string]struct {
		state, shown string
		said         bool
	}{
		"it has done its work":    {"active exited", "", false},
		"the update starts it":    {"activating start", "", false},
		"it has failed":           {"failed failed", "", true},
		"somebody has turned off": {"inactive dead", "LoadState=masked\n", true},
		"there is no package":     {"inactive dead", "LoadState=not-found\n", false},
	} {
		s := newServer(t)
		s.states[guardUnit], s.shown[guardUnit] = tt.state, tt.shown
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s.KeepGuards(ctx); close(done) }()
		for range 200 { // it says so at once and then waits
			if len(s.machine().Unguarded) > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		<-done
		got := s.machine().Unguarded
		if len(got) > 1 || tt.said != (len(got) == 1 && strings.Contains(got[0], "systemctl status "+guardUnit)) {
			t.Errorf("%s: %q", name, got)
		}
	}
}
