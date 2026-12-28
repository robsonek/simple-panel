package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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

// Everybody who opens the site would read them. A site that has such a target from before stays changeable.
func TestNoTargetWhereCloudsKeepSecrets(t *testing.T) {
	addresses := append(slices.Clone(ident.Metadata[1:]), netip.MustParseAddr("::ffff:100.100.100.200"), ident.AzurePlatform) // the first one, no target can have
	for _, address := range addresses {
		s := portServer(t)
		spec := proxySite(t, "a.test", "http://"+netip.AddrPortFrom(address, 80).String())
		if _, err := s.applySite(t.Context(), spec, quiet); err == nil || !strings.Contains(err.Error(), map[bool]string{true: "Azure", false: "secrets"}[address == ident.AzurePlatform]) {
			t.Errorf("%s: %v", address, err)
		}
		record := spec
		record.Aliases = []ident.Domain{domain(t, "alias.test")}
		s.apply(proxySite(t, "a.test", "http://127.0.0.1:3000"))
		f, err := specFile(spec)
		if err != nil {
			t.Fatal(err)
		}
		s.write(f.path, string(f.data))
		s.apply(record)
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
	if got := s.read(reservedPorts); got != "8080,40000\n" {
		t.Errorf("reserved %q after a change of a site", got)
	}
	if err := s.reserveTargets(t.Context()); err != nil || s.read(reservedPorts) != "8080,40000,50005\n" {
		t.Errorf("reserved %q after a while, %v", s.read(reservedPorts), err)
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

// The name servers of the network do not know every name with which nginx gets to this server: systemd-resolved answers it from
// /etc/hosts, and only the one that nginx asks may have it.
func TestATargetThatOnlyNginxFindsHere(t *testing.T) {
	const target = "http://app.internal:40000"
	for name, prepare := range map[string]func(s *server){
		"hosts": func(s *server) { s.write("/etc/hosts", "127.0.0.1 localhost\n10.0.0.5 web App.Internal # mine\n") },
		"hosts, and the network says something else": func(s *server) {
			s.write("/etc/hosts", "::1 app.internal\n")
			s.lookup = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil
			}
		},
		"the server that nginx asks": func(s *server) {
			s.asNginx = func(context.Context, string) ([]netip.Addr, bool) {
				return []netip.Addr{netip.MustParseAddr("::ffff:10.0.0.5")}, true
			}
		},
		"one of those that nginx asks": func(s *server) {
			s.asNginx = func(context.Context, string) ([]netip.Addr, bool) {
				return []netip.Addr{netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("127.0.0.1")}, false
			}
		},
	} {
		s := portServer(t)
		spec := proxySite(t, "a.test", target)
		s.apply(spec) // nobody knows the name yet
		if err := s.reserveTargets(t.Context()); err != nil || s.read(reservedPorts) != "\n" {
			t.Errorf("%s: reserved %q before, %v", name, s.read(reservedPorts), err)
		}
		prepare(s)
		if _, err := s.applySite(t.Context(), proxySite(t, "b.test", target), quiet); err == nil || !strings.Contains(err.Error(), "a port below 32768") {
			t.Errorf("%s: another site got the target: %v", name, err)
		}
		if err := s.reserveTargets(t.Context()); err != nil || s.read(reservedPorts) != "40000\n" {
			t.Errorf("%s: reserved %q, %v", name, s.read(reservedPorts), err)
		}
		if state := s.status(spec); len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "port 40000 of this server") {
			t.Errorf("%s: state %+v", name, state)
		}
		s.apply(spec) // it goes on
	}
	s := portServer(t)
	s.write("/etc/hosts", "10.0.0.5 other.internal\n203.0.113.9 app.internal\n")
	s.apply(proxySite(t, "a.test", target))
}

// A target is accepted if not everybody has said where it leads. The log has it then, once for as long as it is so.
func TestATargetOfWhichNotAllIsKnown(t *testing.T) {
	elsewhere := []netip.Addr{netip.MustParseAddr("203.0.113.9")}
	for name, c := range map[string]struct {
		fails func(s *server)
		says  string
	}{
		"a name server of nginx": {func(s *server) {
			s.asNginx = func(context.Context, string) ([]netip.Addr, bool) { return elsewhere, false }
		}, "203.0.113.9"},
		"all name servers": {func(s *server) {
			s.asNginx = func(context.Context, string) ([]netip.Addr, bool) { return nil, false }
			s.lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no") }
		}, "app.internal"},
		"the file for names": {func(s *server) {
			s.mustRemove("/etc/hosts")
			if err := os.Mkdir(s.at("/etc/hosts"), 0o755); err != nil {
				s.t.Fatal(err)
			}
		}, "is a directory"},
	} {
		s := portServer(t)
		s.write("/etc/hosts", "127.0.0.1 localhost\n")
		s.lookup = func(context.Context, string) ([]netip.Addr, error) { return elsewhere, nil }
		log := captureLog(t)
		said := func() int { return strings.Count(log.String(), "it is not certain where the target of a proxy leads") }
		spec := proxySite(t, "a.test", "http://app.internal:40000")
		s.apply(spec)
		if said() != 0 {
			t.Errorf("%s: said although all is known: %s", name, log)
		}
		look := func() {
			if err := s.reserveTargets(t.Context()); err != nil || s.read(reservedPorts) != "\n" {
				t.Errorf("%s: reserved %q, %v", name, s.read(reservedPorts), err)
			}
		}
		asNginx, lookup := s.asNginx, s.lookup
		c.fails(s)
		s.apply(proxySite(t, "b.test", "http://app.internal:40000"))
		look()
		look()
		if said() != 1 || !strings.Contains(log.String(), c.says) {
			t.Errorf("%s: said %d times: %s", name, said(), log)
		}
		// It is over, and comes back.
		s.asNginx, s.lookup = asNginx, lookup
		if err := os.RemoveAll(s.at("/etc/hosts")); err != nil {
			t.Fatal(err)
		}
		s.write("/etc/hosts", "")
		look()
		c.fails(s)
		look()
		if said() != 2 {
			t.Errorf("%s: said %d times in all", name, said())
		}
	}
	// What leads here in one way is refused, whatever the others say.
	s := portServer(t)
	log := captureLog(t)
	s.asNginx = func(context.Context, string) ([]netip.Addr, bool) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, false
	}
	if here, err := s.leadsHere(t.Context(), "app.internal"); !here || err != nil || strings.Contains(log.String(), "not certain") {
		t.Errorf("%t, %v, %s", here, err, log)
	}
	for i := range 1500 {
		s.newlyUncertain(fmt.Sprint(i), true)
	}
	if len(s.uncertain) > 1000 {
		t.Errorf("%d names", len(s.uncertain))
	}
}

// Whoever changes one site must not wait for the names of all others: the lock is held then.
func TestAChangeLooksUpNoTargetOfAnotherSite(t *testing.T) {
	s := portServer(t)
	s.write(portRange, "61000\t62000\n")
	for _, name := range []string{"a", "b", "c"} {
		s.apply(proxySite(t, name+".test", "http://"+name+".example:40000"))
	}
	s.write(portRange, "32768\t60999\n")
	var mu sync.Mutex
	asked := map[string]int{}
	s.lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
		mu.Lock()
		asked[name]++
		mu.Unlock()
		if _, ok := ctx.Deadline(); !ok {
			t.Errorf("%s is looked up without a limit", name)
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	s.apply(staticSite(t, "static.test"))
	if len(asked) > 0 {
		t.Errorf("a static site looks up %v", asked)
	}
	if got := s.read(reservedPorts); got != "\n" {
		t.Errorf("reserved %q", got)
	}
	// Its own target counts, once.
	s.asNginx = func(context.Context, string) ([]netip.Addr, bool) { return nil, false } // which would ask the same function
	s.apply(proxySite(t, "a.test", "http://a.example:40000"))
	if !maps.Equal(asked, map[string]int{"a.example": 1}) || s.read(reservedPorts) != "40000\n" {
		t.Errorf("looked up %v, reserved %q", asked, s.read(reservedPorts))
	}
}

// Name servers that do not answer hold up neither the others nor the lock.
func TestTheScanLooksUpNamesSideBySide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // with a clock that only runs while everybody waits
		s := portServer(t)
		old, oldAll := targetLookup, allLookups
		targetLookup, allLookups = 200*time.Millisecond, 10*time.Second
		defer func() { targetLookup, allLookups = old, oldAll }()
		s.write(portRange, "61000\t62000\n")
		for i := range 12 {
			s.apply(proxySite(t, fmt.Sprintf("s%d.test", i), fmt.Sprintf("http://n%d.example:%d", i, 40000+i)))
		}
		s.apply(proxySite(t, "z.test", "http://127.0.0.1:50000"))
		s.write(portRange, "32768\t60999\n")
		s.lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
			// Ports of addresses do not wait for any name.
			s.reserving.Lock() // a file here, unlike that of the kernel, is empty for a moment
			got := s.read(reservedPorts)
			s.reserving.Unlock()
			if !strings.HasPrefix(got, "50000") {
				t.Errorf("%s is looked up before the port of an address is reserved: %q", name, got)
			}
			if name == "n3.example" {
				if release, err := s.acquireWithin(ctx, changeLock, 100*time.Millisecond); err != nil {
					t.Errorf("the lock is held during a lookup: %v", err)
				} else {
					release()
				}
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		began := time.Now()
		if err := s.reserveTargets(t.Context()); err != nil {
			t.Error(err)
		}
		if took := time.Since(began); took > 1500*time.Millisecond { // one after the other, 2.4 s
			t.Errorf("it took %v", took)
		}
		if got := s.read(reservedPorts); got != "50000,40003\n" {
			t.Errorf("reserved %q", got)
		}

		// All of them together have a limit as well, and what is missing is said.
		allLookups = 50 * time.Millisecond
		if err := s.reserveTargets(t.Context()); err == nil || !strings.Contains(err.Error(), "not all names") {
			t.Errorf("out of time: %v", err)
		}
	})
}

// The scan and a change of a site can both reserve something at the same moment.
func TestReservationsDoNotOverwriteEachOther(t *testing.T) {
	s := portServer(t)
	var all sync.WaitGroup
	for port := range 40 {
		all.Go(func() {
			if err := s.reserve(40000 + port); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	for port := range 40 {
		if !reserves(s.read(reservedPorts), 40000+port) {
			t.Errorf("port %d is lost: %s", 40000+port, s.read(reservedPorts))
		}
	}
}

// A site can collect ports until it has one of these while its server is being started again.
func TestPortsOfTheServerAreReserved(t *testing.T) {
	s := newFirewall(t)
	s.write(portRange, "32768\t60999\n")
	s.write(reservedPorts, "\n")
	s.sshPorts = "listenaddress 0.0.0.0:22\nlistenaddress 0.0.0.0:50022\n"
	s.rules = append(s.rules, "allow 51820/udp comment 'simple-panel rule: VPN'", "allow 45000/tcp comment 'mine'")
	for range 2 {
		if err := s.reserveOwn(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := s.read(reservedPorts); got != "50022,51820\n" {
			t.Errorf("reserved %q", got)
		}
	}
	// A busy server, whose owner has widened the range.
	s.write(portRange, "1024\t65535\n")
	if err := s.reserveOwn(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.read(reservedPorts); !reserves(got, 3306) || !reserves(got, 8443) || reserves(got, 443) {
		t.Errorf("reserved %q", got)
	}
}
