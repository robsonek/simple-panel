package agent

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// portServer is a server that gives the ports from 32768 to 60999 to anybody.
func portServer(t *testing.T) *server {
	s := newServer(t)
	s.write(portRange, "32768\t60999\n")
	s.write(reservedPorts, "\n")
	s.interfaces = func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("2001:db8::5")}, nil
	}
	s.lookup = func(_ context.Context, name string) ([]netip.Addr, error) {
		switch name {
		case "here.example":
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		case "elsewhere.example":
			return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil
		}
		return nil, errors.New("no answer")
	}
	return s
}

func TestNoTargetAtAPortThatAnybodyGets(t *testing.T) {
	for target, refused := range map[string]bool{
		"http://127.0.0.1:32768": true, "http://127.0.0.1:60999": true, "https://localhost:40000": true, "http://127.9.9.9:40000": true,
		"http://[::1]:40000": true, "http://[::ffff:127.0.0.1]:40000": true, "http://0.0.0.0:40000": true, "http://[::]:40000": true,
		"http://10.0.0.5:40000": true, "http://[2001:db8::5]:40000": true, "http://here.example:40000": true,
		"http://127.0.0.1:32767": false, "http://127.0.0.1:61000": false, "http://localhost:3000": false, "http://localhost": false,
		"http://10.0.0.6:40000": false, "http://elsewhere.example:40000": false, "http://unknown.example:40000": false,
	} {
		s := portServer(t)
		parsed, err := ident.ParseProxyTarget(target)
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := s.checkTarget(t.Context(), api.SiteTarget{Target: parsed}, nil)
		if err != nil || (verdict.Refusal != "") != refused || refused && !strings.Contains(verdict.Refusal, "a port below 32768") {
			t.Errorf("%s: %+v, %v", target, verdict, err)
		}
		_, err = s.applySite(t.Context(), proxySite(t, "a.test", target), func(string) {})
		var reported *rpc.Error
		if got := errors.As(err, &reported) && reported.Code == rpc.CodeConflict && strings.Contains(reported.Message, "a port below 32768"); got != refused || !refused && err != nil {
			t.Errorf("%s: applied with %v", target, err)
		}
		if ok, _ := s.exists(specPath(domain(t, "a.test"))); ok == refused {
			t.Errorf("%s: the site is there: %v", target, ok)
		}
	}
}

func TestTheRangeIsThatOfTheKernel(t *testing.T) {
	s := portServer(t)
	s.write(portRange, "1024\t65535\n")
	verdict, err := s.checkTarget(t.Context(), api.SiteTarget{Target: *proxySite(t, "a.test", "http://127.0.0.1:3000").Proxy}, nil)
	if err != nil || !strings.Contains(verdict.Refusal, "a port outside of 1024 to 65535") {
		t.Errorf("%+v, %v", verdict, err)
	}
	s.write(portRange, "what\n")
	if _, err := s.checkTarget(t.Context(), api.SiteTarget{Target: *proxySite(t, "a.test", "http://127.0.0.1:3000").Proxy}, nil); err == nil {
		t.Error("a range that makes no sense is no error")
	}
}

// Before there was a check, any port was accepted. Such a site must go on and stay changeable.
func TestASiteKeepsTheTargetThatItHas(t *testing.T) {
	s := portServer(t)
	s.write(reservedPorts, "8080,50000-50010\n") // of the owner
	other := proxySite(t, "b.test", "http://127.0.0.1:50005")
	spec := proxySite(t, "a.test", "http://127.0.0.1:40000")
	s.write(portRange, "61000\t62000\n")
	s.apply(spec)
	s.apply(other)
	s.apply(proxySite(t, "c.test", "http://127.0.0.1:3000"))
	s.write(portRange, "32768\t60999\n")

	state := s.status(spec)
	if len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "port 40000 of this server") || !strings.Contains(state.Warnings[0], "While the application is not running") ||
		state.Attention != "" || len(state.Drift) > 0 {
		t.Errorf("state %+v", state)
	}
	if err := s.reserveTargets(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.read(reservedPorts); got != "8080,50000-50010,40000\n" {
		t.Errorf("reserved %q", got)
	}
	if state := s.status(spec); len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "The panel has reserved it") {
		t.Errorf("state %+v", state)
	}
	spec.Aliases = []ident.Domain{domain(t, "www.a.test")}
	s.apply(spec)
	// Off and on again.
	spec.Enabled = false
	s.apply(spec)
	spec.Enabled = true
	s.apply(spec)

	// Somebody has run "sysctl --system".
	s.write(reservedPorts, "8080\n")
	s.apply(spec)
	if got := s.read(reservedPorts); got != "8080,40000,50005\n" {
		t.Errorf("reserved %q after a change of a site", got)
	}

	another := proxySite(t, "a.test", "http://127.0.0.1:40001")
	if _, err := s.applySite(t.Context(), another, func(string) {}); err == nil {
		t.Error("another such port was accepted")
	}
	better := proxySite(t, "a.test", "http://127.0.0.1:3001")
	s.apply(better)
	if state := s.status(better); len(state.Warnings) > 0 {
		t.Errorf("state %+v", state)
	}
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
		t.Error("the port from before was accepted again")
	}
}

func TestNothingIsReservedWithoutNeed(t *testing.T) {
	s := portServer(t)
	s.apply(proxySite(t, "a.test", "http://127.0.0.1:3000"))
	s.write(reservedPorts, "5000\n")
	if err := s.reserveTargets(t.Context()); err != nil || s.read(reservedPorts) != "5000\n" {
		t.Errorf("%q, %v", s.read(reservedPorts), err)
	}
}

func TestOneBrokenRecordKeepsNoOtherPortFromBeingReserved(t *testing.T) {
	s := portServer(t)
	s.write(portRange, "61000\t62000\n")
	for name, target := range map[string]string{"a.test": "http://127.0.0.1:40000", "b.test": "http://127.0.0.1:40001", "c.test": "http://127.0.0.1:40002"} {
		s.apply(proxySite(t, name, target))
	}
	s.write(portRange, "32768\t60999\n")
	s.write(specPath(domain(t, "b.test")), "{")
	if err := s.reserveTargets(t.Context()); err == nil || !strings.Contains(err.Error(), "b.test") {
		t.Errorf("error %v", err)
	}
	if got := s.read(reservedPorts); got != "40000,40002\n" {
		t.Errorf("reserved %q", got)
	}
}

// Whoever controls the DNS of a target can have it lead here once it was accepted.
func TestATargetWhoseNameLeadsHereLater(t *testing.T) {
	s := portServer(t)
	leads := "203.0.113.9"
	s.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(leads)}, nil
	}
	spec := proxySite(t, "a.test", "http://app.example:40000")
	s.apply(spec)
	if state := s.status(spec); len(state.Warnings) > 0 {
		t.Errorf("state %+v", state)
	}
	leads = "127.0.0.1"
	if err := s.reserveTargets(t.Context()); err != nil || s.read(reservedPorts) != "40000\n" {
		t.Errorf("reserved %q, %v", s.read(reservedPorts), err)
	}
	if state := s.status(spec); len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "port 40000 of this server") {
		t.Errorf("state %+v", state)
	}
}
