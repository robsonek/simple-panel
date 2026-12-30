package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	home  = "192.0.2.7/32"
	phone = "2001:db8:1:2::/64"
)

// sshFor is a request as the panel makes it once somebody has confirmed everything about it.
func (s *firewallServer) sshFor(networks ...string) api.FirewallSSH {
	s.t.Helper()
	req := api.FirewallSSH{Everybody: len(networks) == 0, Opens: true}
	for _, network := range networks {
		req.From = append(req.From, netip.MustParsePrefix(network))
	}
	state := s.present()
	for _, port := range reach.SSHPorts(state) {
		req.Ports = append(req.Ports, port.Port.String())
	}
	req.Others = reach.PlanSSH(state, req.From).Others
	return req
}

func (s *firewallServer) changeSSH(req api.FirewallSSH) (string, error) {
	var log []string
	_, err := s.firewallSSH(s.t.Context(), req, func(m string) { log = append(log, m) })
	return strings.Join(log, "\n"), err
}

// changesOfUfw returns the calls of ufw that change something.
func (s *firewallServer) changesOfUfw() (calls []string) {
	for _, line := range s.lines() {
		if text, ok := strings.CutPrefix(line, ufwProgram+" "); ok && !strings.HasPrefix(text, "show ") && !strings.HasPrefix(text, "status ") {
			calls = append(calls, text)
		}
	}
	return calls
}

// letsIn asks the kernel, and nothing that the files of ufw say, whether somebody gets in.
func (s *firewallServer) letsIn(address, port string) bool {
	s.t.Helper()
	return s.connects(s.iptables, address, "eth9", port)
}

// connects reports whether somebody gets in over an interface with these rules in the kernel.
func (s *firewallServer) connects(kernel func(ipv6 bool) string, address, on, port string) bool {
	s.t.Helper()
	from := netip.MustParseAddr(address)
	number, err := strconv.Atoi(port)
	if err != nil {
		s.t.Fatal(err)
	}
	return !s.active || !(from.Is6() && s.noIPv6) && firewalltest.Connects(kernel(from.Is6()), s.incoming, from, on, number, "tcp")
}

// everywhere tells who gets in at a port, from which address over which interface.
func (s *firewallServer) everywhere(kernel func(ipv6 bool) string, port string) map[string]bool {
	s.t.Helper()
	in := map[string]bool{}
	for _, address := range samples {
		for _, on := range []string{"eth0", "wg0", "eth9"} {
			in[address+" over "+on] = s.connects(kernel, address, on, port)
		}
	}
	return in
}

// loaded is the kernel once it has all that the files have, and nothing else.
func (s *firewallServer) loaded(ipv6 bool) string { return s.stored().Kernel(ipv6, nil) }

// The kernel never takes the rule for one address of the list. However often somebody tries, or the agent by itself, nobody who gets in
// now is shut out by that: the rule for everybody only goes once the kernel has all of the others.
func TestTheKernelIsAskedBeforeEachDeletion(t *testing.T) {
	const strange, listed = "203.0.113.9", "2001:db8:1:2::9"
	for _, off := range []bool{false, true} { // ufw can also fail to load the other rules because of this one
		for name, tt := range map[string]struct {
			rules  []string // more than those of the setup
			port   string
			change func(*firewallServer) error
		}{
			"SSH": {nil, "22", func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home, phone)); return err }},
			"SSH, and the rule is in the files already": {[]string{"allow from 192.0.2.7 to any port 22 proto tcp comment 'simple-panel: SSH'"}, "22",
				func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home)); return err }},
			"SSH, only a rule goes": {[]string{"allow from 192.0.2.7 to any port 22 proto tcp comment 'simple-panel: SSH'", "allow from 2001:db8:1:2::/64 to any port 22 proto tcp"}, "22",
				func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home, phone)); return err }},
			"a port": {[]string{"allow 3000/tcp comment 'simple-panel rule'"}, "3000", func(s *firewallServer) error {
				_, err := s.applyRules(rule(t, "3000", "tcp", home, ""), rule(t, "3000", "tcp", phone, ""))
				return err
			}},
			"a port, and the rule is in the files already": {[]string{"allow 3000/tcp comment 'simple-panel rule'", "allow from 192.0.2.7 to any port 3000 proto tcp comment 'simple-panel rule'"}, "3000",
				func(s *firewallServer) error { _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); return err }},
			"a port, and the rule is of somebody else": {[]string{"allow 3000/tcp comment 'simple-panel rule'", "allow from 192.0.2.7 to any port 3000 proto tcp"}, "3000",
				func(s *firewallServer) error { _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); return err }},
		} {
			s := newFirewall(t)
			s.rules = append(s.rules, tt.rules...)
			s.refuses, s.offAfter = "from 192.0.2.7 ", off
			for try := range 4 {
				err := tt.change(s)
				if try == 3 { // as after a power cut
					req := s.sshFor(home, phone)
					s.mustDo(s.noteFirewallCut(firewallCut{SSH: &req}))
					err = s.finishFirewall(t.Context())
				}
				if err == nil {
					t.Errorf("%s, off %v, try %d: no error", name, off, try)
				}
				for _, address := range []string{strange, listed, "192.0.2.7"} {
					if !s.letsIn(address, tt.port) {
						t.Errorf("%s, off %v, try %d: %s is shut out: %q", name, off, try, address, s.rules)
					}
				}
				if len(tt.rules) < 2 && !off && slices.ContainsFunc(s.rules, func(r string) bool { return strings.Contains(r, s.refuses) }) && !strings.Contains(strings.Join(tt.rules, " "), s.refuses) {
					t.Errorf("%s, try %d: the rule that the kernel does not take is still in the files: %q", name, try, s.rules)
				}
				if len(tt.rules) < 2 && !strings.Contains(strings.Join(tt.rules, " "), s.refuses) && !s.active {
					t.Errorf("%s, try %d: the firewall is off", name, try)
				}
			}
			s.refuses = ""
			if err := errors.Join(s.finishFirewall(t.Context()), tt.change(s)); err != nil || s.letsIn(strange, tt.port) || !s.letsIn("192.0.2.7", tt.port) {
				t.Errorf("%s, off %v: once the kernel takes it: %v, %q", name, off, err, s.rules)
			}
		}
	}
}

// samples are addresses in and beside all networks of the random tests.
var samples = []string{"192.0.2.7", "192.0.2.9", "192.0.2.200", "10.0.0.1", "198.51.100.1", "203.0.113.9", "2001:db8:1:2::9", "2001:db9::1"}

// kernelSays tells for each sample who gets in at a port, by the kernel.
func (s *firewallServer) kernelSays(port string) map[string]bool {
	s.t.Helper()
	in := map[string]bool{}
	for _, address := range samples {
		in[address] = s.letsIn(address, port)
	}
	return in
}

func reachesByFiles(state api.FirewallStatus, address string, port api.FirewallRule) (in bool) {
	from := netip.MustParseAddr(address)
	for _, span := range reach.Compare(reach.WithSSH(state), reach.WithSSH(state), port) {
		if span.IPv6 == from.Is6() && span.First.Compare(from) <= 0 {
			in = span.GetsIn() // the last one that begins before it
		}
	}
	return in
}

func isListed(address string, networks []string) bool {
	return len(networks) == 0 || slices.ContainsFunc(networks, func(network string) bool {
		return netip.MustParsePrefix(network).Contains(netip.MustParseAddr(address))
	})
}

func TestOnlySomeReachSSH(t *testing.T) {
	const (
		first  = "allow proto tcp from 192.0.2.7 to any port 22 comment simple-panel: SSH"
		second = "allow proto tcp from 2001:db8:1:2::/64 to any port 22 comment simple-panel: SSH"
		all    = "allow 22/tcp comment simple-panel: SSH"
	)
	s := newFirewall(t)
	s.rules = append(s.rules, "allow OpenSSH", "allow 3000/tcp comment 'simple-panel rule'")
	req := s.sshFor(home, phone)
	req.Opens = false // whoever is in the list gets in already
	s.reset()
	log, err := s.changeSSH(req)
	if err != nil {
		t.Fatal(err)
	}
	// Nobody whom both let in may be kept out in between, and the ordinary way never loads all rules again.
	if got, want := s.changesOfUfw(), []string{first, second, "delete allow OpenSSH", "delete " + all}; !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	if !strings.Contains(log, "Opening port 22/tcp for 192.0.2.7\n") || !strings.Contains(log, "Deleting the rule ufw allow OpenSSH") {
		t.Errorf("progress:\n%s", log)
	}
	if len(s.present().SSH) != 2 || len(s.present().Rules) != 1 {
		t.Errorf("%q", s.rules)
	}
	s.reset()
	if _, err := s.changeSSH(s.sshFor(phone, home)); err != nil || len(s.changesOfUfw()) > 0 {
		t.Errorf("again: %v, ran %q", err, s.changesOfUfw())
	}
	// The rules of the panel for its own ports do not touch those of SSH.
	if _, err := s.applyRules(); err != nil || len(s.present().SSH) != 2 {
		t.Errorf("%v, %q", err, s.rules)
	}
	s.reset()
	if _, err := s.changeSSH(s.sshFor()); err != nil {
		t.Fatal(err)
	}
	if got, want := s.changesOfUfw(), []string{all, "delete " + strings.Replace(first, "proto tcp from 192.0.2.7 to any port 22", "from 192.0.2.7 to any port 22 proto tcp", 1), "delete " + strings.Replace(second, "proto tcp from 2001:db8:1:2::/64 to any port 22", "from 2001:db8:1:2::/64 to any port 22 proto tcp", 1)}; !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	if !s.present().Fixed[0].Open {
		t.Errorf("%q", s.rules)
	}
}

// Whatever the server has come to since somebody was asked: nothing is done that he has not read.
func TestSSHChangesOnlyAsConfirmed(t *testing.T) {
	for name, tt := range map[string]struct {
		rules  []string
		change func(s *firewallServer, req *api.FirewallSSH)
		says   string
	}{
		"nobody": {nil, func(_ *firewallServer, req *api.FirewallSSH) { req.From = nil }, "say either that everybody can reach SSH"},
		"both":   {nil, func(_ *firewallServer, req *api.FirewallSSH) { req.Everybody = true }, "say either that everybody can reach SSH"},
		"everybody as an address": {nil, func(_ *firewallServer, req *api.FirewallSSH) {
			req.From = append(req.From, netip.MustParsePrefix("0.0.0.0/1"), netip.MustParsePrefix("128.0.0.0/1"))
		}, "everybody with an IPv4 address"},
		"twice":       {nil, func(_ *firewallServer, req *api.FirewallSSH) { req.From = append(req.From, req.From[0]) }, "twice"},
		"no ports":    {nil, func(_ *firewallServer, req *api.FirewallSSH) { req.Ports = nil }, "which ports"},
		"other ports": {nil, func(s *firewallServer, _ *api.FirewallSSH) { s.sshPorts += "listenaddress 0.0.0.0:2222\n" }, "SSH uses port 22 and 2222 now"},
		"no IPv6":     {nil, func(s *firewallServer, _ *api.FirewallSSH) { s.noIPv6 = true }, "no rules for IPv6"},
		"another rule": {nil, func(s *firewallServer, _ *api.FirewallSSH) {
			s.rules = append(s.rules, "allow from 203.0.113.0/24 to any port 22 proto tcp comment 'mine'")
		}, "nobody has confirmed that: ufw allow from 203.0.113.0/24"},
		"a wide rule":    {[]string{"allow 20:25/tcp"}, nil, "is about more than that, so the panel leaves it alone: ufw allow 20:25/tcp"},
		"a closing rule": {[]string{"deny from 192.0.2.0/24"}, nil, "keeps out some who are to reach SSH, and the panel leaves it alone: ufw deny from 192.0.2.0/24"},
		"closed since": {nil, func(s *firewallServer, req *api.FirewallSSH) {
			req.Opens = false
			s.rules = append(slices.Clone(setupRules[1:]), "allow from 2001:db8:1:2::/64 to any port 22 proto tcp comment 'simple-panel: SSH'")
		}, "it would open SSH to more than now"},
	} {
		s := newFirewall(t)
		s.rules = append(slices.Clone(tt.rules), s.rules...)
		req := s.sshFor(home, phone)
		if tt.change != nil {
			tt.change(s, &req)
		}
		before := slices.Clone(s.rules)
		_, err := s.changeSSH(req)
		var reported *rpc.Error
		if !errors.As(err, &reported) || !strings.Contains(reported.Message, tt.says) || reported.Code == rpc.CodeFailed {
			t.Errorf("%s: %v", name, err)
		}
		if !slices.Equal(s.rules, before) || s.changes > 0 {
			t.Errorf("%s: rules %q", name, s.rules)
		}
	}
}

// ufw fails, or the kernel does not take a rule. The same ones reach SSH as before then, and nobody is kept out on the way there.
func TestAFailedChangeOfSSHIsTakenBack(t *testing.T) {
	for name, rules := range map[string][]string{
		"from everybody": setupRules,
		"from a list": append([]string{"allow from 192.0.2.7 to any port 22 proto tcp comment 'simple-panel: SSH'", "limit log 22/tcp comment 'mine'",
			"allow from 203.0.113.0/24 to any port 22 proto tcp"}, setupRules[1:]...),
	} {
		reference := newFirewall(t)
		reference.rules = slices.Clone(rules)
		if _, err := reference.changeSSH(reference.sshFor(home, phone, "198.51.100.0/24")); err != nil {
			t.Fatal(err)
		}
		for cutAt := 1; cutAt <= reference.changes; cutAt++ {
			s := newFirewall(t)
			s.rules = slices.Clone(rules)
			s.cutAt = cutAt
			before := reach.WithSSH(s.present())
			log, err := s.changeSSH(s.sshFor(home, phone, "198.51.100.0/24"))
			if err == nil || !strings.Contains(err.Error(), "the same ones can reach SSH as before") || !strings.Contains(log, "SSH gets the rules from before again") {
				t.Errorf("%s, change %d: %v\n%s", name, cutAt, err, log)
			}
			if got, want := slices.Sorted(slices.Values(s.rules)), slices.Sorted(slices.Values(rules)); !slices.Equal(got, want) {
				t.Errorf("%s, change %d: %q, and it was %q", name, cutAt, got, want)
			}
			for _, span := range reach.Compare(before, reach.WithSSH(s.present()), rule(t, "22", "tcp", "", "")) {
				if span.Before != span.After {
					t.Errorf("%s, change %d: %+v", name, cutAt, span)
				}
			}
			if _, err := s.changeSSH(s.sshFor(home, phone, "198.51.100.0/24")); err != nil {
				t.Errorf("%s, change %d, again: %v", name, cutAt, err)
			}
		}
	}

	// The kernel is asked before anything goes, and a reload helps or does not.
	for _, broken := range []bool{false, true} {
		s := newFirewall(t)
		s.unloaded, s.broken = map[string]bool{"ufw allow from 192.0.2.7 to any port 22 proto tcp": true}, broken
		req := s.sshFor(home)
		s.reset()
		_, err := s.changeSSH(req)
		calls := s.changesOfUfw()
		if (err != nil) != broken || slices.Index(calls, "reload") != 1 {
			t.Errorf("broken %v: %v, ran %q", broken, err, calls)
		}
		if deleted := slices.Contains(calls, "delete allow 22/tcp comment simple-panel: SSH"); deleted == broken {
			t.Errorf("broken %v: ran %q", broken, calls)
		}
	}

	// It cannot be put back either. The next change loads the rules again first.
	s := newFirewall(t)
	ufw, dead := s.server.ufw, true
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if dead && args[0] == "delete" {
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: broken"}
		}
		return ufw(args)
	}
	if _, err := s.changeSSH(s.sshFor(home)); err == nil || !strings.Contains(err.Error(), "may not have the rules for SSH from before either") || !s.present().Fixed[0].Open {
		t.Errorf("%v, %q", err, s.rules)
	}
	dead = false
	s.reset()
	if _, err := s.changeSSH(s.sshFor(home)); err != nil || s.changesOfUfw()[0] != "reload" {
		t.Errorf("%v, ran %q", err, s.changesOfUfw())
	}
}

// Whoever asked has left in the middle. A change that has begun goes on to its end.
func TestAChangeOfSSHThatNobodyWaitsFor(t *testing.T) {
	s := newFirewall(t)
	ctx, cancel := context.WithCancel(t.Context())
	ufw := s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if args[0] == "allow" {
			cancel()
		}
		return ufw(args)
	}
	req := s.sshFor(home, phone)
	if _, err := s.firewallSSH(ctx, req, func(string) {}); err != nil || len(s.present().SSH) != 2 || s.present().Unfinished {
		t.Errorf("%v, %q", err, s.rules)
	}
	if _, err := s.firewallSSH(ctx, s.sshFor(), func(string) {}); err == nil || len(s.present().SSH) != 2 {
		t.Errorf("begun for nobody: %v, %q", err, s.rules)
	}
}

// The owner has made the rule for one address of the list himself. It stays, and is none that somebody else has added since.
func TestARuleOfTheOwnerInTheListForSSH(t *testing.T) {
	for _, his := range []string{"allow from 192.0.2.7 to any port 22", "allow from 192.0.2.7 to any port 22 proto tcp comment 'home'"} {
		s := newFirewall(t)
		s.rules = append([]string{his}, s.rules...)
		if _, err := s.changeSSH(s.sshFor(home, phone)); err != nil || !slices.Contains(s.rules, his) {
			t.Errorf("%s: %v, %q", his, err, s.rules)
		}
		if state := s.present(); len(state.SSH) != 2 || len(state.Rules) != 1 {
			t.Errorf("%s: %+v", his, state)
		}
		req := s.sshFor(phone)
		if len(req.Others) != 1 {
			t.Errorf("%s: %q", his, req.Others)
		}
		if _, err := s.changeSSH(req); err != nil || slices.Contains(s.rules, his) {
			t.Errorf("%s: %v, %q", his, err, s.rules)
		}
	}
}

// Everything was deleted when it fails, so what comes back is the last one, behind a rule that closes the port to some.
func TestTakingBackSSHSaysWhatIsNotAsBefore(t *testing.T) {
	fails := func(rules []string, halves map[string]string) (*firewallServer, error) {
		s := newFirewall(t)
		s.rules, s.halves = append(rules, setupRules[1:]...), halves
		ufw, failed := s.server.ufw, false
		s.server.ufw = func(args []string) (sysrun.Result, error) {
			if args[0] == "delete" && len(s.kept) == 0 && !failed { // the kernel goes on with a rule that is gone from the files
				s.kept = []string{"allow 22/tcp"}
			}
			if args[0] == "reload" && !failed {
				failed = true
				return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: broken"}
			}
			return ufw(args)
		}
		_, err := s.changeSSH(s.sshFor(home))
		return s, err
	}
	const all = "allow 22/tcp comment 'simple-panel: SSH'"
	s, err := fails([]string{all, "deny from 203.0.113.0/24"}, nil)
	if err == nil || !strings.Contains(err.Error(), "may not have the rules for SSH from before either") || !slices.Contains(s.rules, all) {
		t.Errorf("behind another rule: %v, %q", err, s.rules)
	}
	if s, err = fails([]string{all}, nil); err == nil || !strings.Contains(err.Error(), "the same ones can reach SSH as before") {
		t.Errorf("alone: %v, %q", err, s.rules)
	}
	// Only the half that was there comes back.
	for half, never := range map[string]string{"4": "6", "6": "4"} {
		s, err := fails([]string{all}, map[string]string{"ufw " + all: half})
		if err == nil || !strings.Contains(err.Error(), "the same ones can reach SSH as before") || s.halves["ufw "+all] != half {
			t.Errorf("the half for IPv%s: %v, %q %v, and never %s", half, err, s.rules, s.halves, never)
		}
	}
}

// A power cut, or somebody kills the agent. It finishes the change when it starts again, and until then the status says so.
func TestAChangeOfTheFirewallThatWasCutOffIsFinished(t *testing.T) {
	type killed struct{}
	list := []api.FirewallRule{rule(t, "3000", "tcp", home, ""), rule(t, "3000", "tcp", phone, "")}
	for name, change := range map[string]func(*firewallServer) error{
		"SSH": func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home, phone)); return err },
		"another port": func(s *firewallServer) error {
			_, err := s.applyRules(list...)
			return err
		},
	} {
		prepare := func() *firewallServer {
			s := newFirewall(t)
			if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
				t.Fatal(err)
			}
			return s
		}
		reference := prepare()
		if err := change(reference); err != nil {
			t.Fatal(err)
		}
		for at := 1; at <= 3; at++ {
			s := prepare()
			ufw, n := s.server.ufw, 0
			s.server.ufw = func(args []string) (sysrun.Result, error) {
				if args[0] == "allow" || args[0] == "delete" {
					if n++; n == at {
						panic(killed{})
					}
				}
				return ufw(args)
			}
			func() {
				defer func() {
					if recover() != (killed{}) {
						t.Fatal("it was not killed")
					}
				}()
				_ = change(s)
			}()
			if !s.present().Unfinished {
				t.Errorf("%s, %d: the status does not say it", name, at)
			}
			s.reset()
			s.server.ufw = func(args []string) (sysrun.Result, error) {
				if cut, err := s.isFirewallCut(); args[0] != "show" && args[0] != "status" && (!cut || err != nil) {
					t.Errorf("%s, %d: not said while it is being finished: %v", name, at, err)
				}
				return ufw(args)
			}
			if err := s.finishFirewall(t.Context()); err != nil {
				t.Errorf("%s, %d: %v", name, at, err)
			}
			s.server.ufw = ufw
			if !slices.Equal(slices.Sorted(slices.Values(s.rules)), slices.Sorted(slices.Values(reference.rules))) || s.present().Unfinished || s.changesOfUfw()[0] != "reload" {
				t.Errorf("%s, %d: %q, want %q", name, at, s.rules, reference.rules)
			}
			s.reset()
			if err := s.finishFirewall(t.Context()); err != nil || len(s.changesOfUfw()) > 0 {
				t.Errorf("%s, %d, again: %v, ran %q", name, at, err, s.changesOfUfw())
			}
		}
	}

	// It cannot be finished any more, because SSH has another port. Then the rules that the files have count.
	s := newFirewall(t)
	req := s.sshFor(home)
	s.mustDo(s.noteFirewallCut(firewallCut{SSH: &req}))
	s.sshPorts += "listenaddress 0.0.0.0:2222\n"
	s.reset()
	if err := s.finishFirewall(t.Context()); err != nil || !slices.Equal(s.changesOfUfw(), []string{"reload"}) || s.present().Unfinished || !slices.Equal(s.rules, setupRules) {
		t.Errorf("%v, ran %q", err, s.changesOfUfw())
	}
	// A note of an earlier version, which had nothing in it.
	s.mustDo(s.mark(firewallMarker, markApply))
	s.reset()
	if err := s.finishFirewall(t.Context()); err != nil || !slices.Equal(s.changesOfUfw(), []string{"reload"}) || s.present().Unfinished {
		t.Errorf("%v, ran %q", err, s.changesOfUfw())
	}
}

// The agent finishes it when it starts, and tries again as long as it cannot.
func TestTheAgentFinishesAChangeOfTheFirewallWhenItStarts(t *testing.T) {
	s := newFirewall(t)
	s.write(SetupPath, `{"Finished": true}`)
	s.write("/etc/apt/apt.conf.d/README", "")
	if !s.RenewFiles(t.Context()) {
		t.Fatal("something else is not up to date")
	}
	req := s.sshFor(home, phone)
	s.mustDo(s.noteFirewallCut(firewallCut{SSH: &req}))
	ufw, busy := s.server.ufw, true
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if busy && (args[0] == "reload" || args[0] == "allow") {
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: broken"}
		}
		return ufw(args)
	}
	if s.RenewFiles(t.Context()) || !s.present().Unfinished {
		t.Error("it counts as done, so nobody tries again")
	}
	busy = false
	s.mustDo(s.noteFirewallCut(firewallCut{SSH: &req}))
	if !s.RenewFiles(t.Context()) || len(s.present().SSH) != 2 || s.present().Unfinished {
		t.Errorf("%q", s.rules)
	}
}

// The agent cannot find out at its start which ports SSH has, or ufw is at work for somebody else. A change that was to let in fewer
// must not be forgotten because of that.
func TestAChangeThatWasCutOffStaysInTheNoteUntilItIsFinished(t *testing.T) {
	broken := func() (sysrun.Result, error) {
		return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: busy"}
	}
	for name, fails := range map[string]func(s *firewallServer, busy *bool){
		"systemctl": func(s *firewallServer, busy *bool) {
			ssh := s.ssh
			s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
				if *busy && c.Path == systemctl {
					return broken()
				}
				return ssh(c)
			}
		},
		"the state of ufw": func(s *firewallServer, busy *bool) {
			ufw := s.server.ufw
			s.server.ufw = func(args []string) (sysrun.Result, error) {
				if *busy && args[0] == "status" {
					return broken()
				}
				return ufw(args)
			}
		},
		"a change of ufw": func(s *firewallServer, busy *bool) {
			ufw := s.server.ufw
			s.server.ufw = func(args []string) (sysrun.Result, error) {
				if *busy && args[0] == "delete" {
					return broken()
				}
				return ufw(args)
			}
		},
	} {
		s := newFirewall(t)
		if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
			t.Fatal(err)
		}
		req, list := s.sshFor(home), api.FirewallApply{Rules: []api.FirewallRule{rule(t, "3000", "tcp", home, "")}, Remove: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}}
		s.mustDo(s.noteFirewallCut(firewallCut{Apply: &list, SSH: &req}))
		busy := true
		fails(s, &busy)
		for range 2 {
			if err := s.finishFirewall(t.Context()); err == nil {
				t.Errorf("%s: no error, so nobody tries again", name)
			}
			if cut, there, err := s.readFirewallCut(); err != nil || !there || cut.SSH == nil || cut.Apply == nil {
				t.Errorf("%s: the note has %+v, %v", name, cut, err)
			}
		}
		if busy = false; !s.present().Unfinished {
			t.Errorf("%s: the status is calm", name)
		}
		if err := s.finishFirewall(t.Context()); err != nil || s.present().Unfinished {
			t.Errorf("%s: %v", name, err)
		}
		for _, r := range s.rules {
			if strings.HasPrefix(r, "allow 22/tcp") || strings.HasPrefix(r, "allow 3000/tcp") {
				t.Errorf("%s: everybody still gets in: %q", name, s.rules)
			}
		}
	}
}

// onlyInFiles changes the rules, and the kernel hears nothing of it.
func (s *firewallServer) onlyInFiles(change func()) {
	was := slices.Clone(s.rules)
	change()
	for _, r := range was {
		if s.active && !slices.Contains(s.rules, r) {
			s.kept = append(s.kept, r)
		}
	}
	for _, r := range s.rules {
		if text, _, _ := strings.Cut("ufw "+r, " comment "); !slices.Contains(was, r) {
			if s.unloaded == nil {
				s.unloaded = map[string]bool{}
			}
			s.unloaded[text] = true
		}
	}
}

// Whatever ends the agent and whatever it cannot find out or do in between: a change is finished in the end, nobody of the list is
// kept out on the way, and until then the status says that something is left.
func TestRandomCutOffsOfTheFirewall(t *testing.T) {
	type killed struct{}
	randomtest.Each(t, 100, 20, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 1734))
		some := func() (networks []string) {
			for _, network := range []string{home, phone, "198.51.100.0/24"} {
				if len(networks) == 0 || random.IntN(2) == 0 {
					networks = append(networks, network)
				}
			}
			return networks
		}
		action := []string{"allow", "allow", "limit"}[random.IntN(3)]
		prepare := func() *firewallServer {
			s := newFirewall(t)
			s.rules = append(s.rules, "allow 3000/tcp comment 'simple-panel rule'", action+" 2200/tcp comment 'simple-panel: SSH'")
			s.rules[0] = action + " 22/tcp comment 'simple-panel: SSH'"
			return s
		}
		networks, ssh := some(), random.IntN(2) == 0
		port := "3000"
		if ssh {
			port = "22"
		}
		change := func(s *firewallServer) error {
			if ssh {
				_, err := s.changeSSH(s.sshFor(networks...))
				return err
			}
			req := api.FirewallApply{Remove: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}}
			for _, network := range networks {
				req.Rules = append(req.Rules, rule(t, "3000", "tcp", network, ""))
			}
			_, err := s.applyFirewall(t.Context(), req, func(string) {})
			return err
		}
		reference := prepare()
		if err := change(reference); err != nil {
			t.Fatal(err)
		}

		s := prepare()
		if random.IntN(3) == 0 { // the kernel never takes the rule for one address, until somebody has repaired that
			s.refuses, s.offAfter = "from "+[]string{"192.0.2.7 ", "2001:db8:1:2::/64 ", "198.51.100.0/24 "}[random.IntN(3)], random.IntN(3) == 0
		}
		kills, busy := 1+random.IntN(3), 1+random.IntN(12)
		next, halfway := random.IntN(4), false
		disturb := func(changes bool) error {
			if changes && kills > 0 {
				if next--; next < 0 {
					kills, next = kills-1, random.IntN(5)
					halfway = random.IntN(2) == 0
					if !halfway {
						panic(killed{})
					}
				}
			}
			if kills == 0 && busy > 0 && random.IntN(5) == 0 {
				busy--
				return &sysrun.ExitError{Code: 1, Stderr: "ERROR: busy"}
			}
			return nil
		}
		ufw, sshd := s.server.ufw, s.ssh
		s.server.ufw = func(args []string) (sysrun.Result, error) {
			if err := disturb(args[0] != "show" && args[0] != "status"); err != nil {
				return sysrun.Result{}, err
			}
			if halfway { // it has written its files and told the kernel nothing
				halfway = false
				s.onlyInFiles(func() { _, _ = ufw(args) })
				panic(killed{})
			}
			return ufw(args)
		}
		s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
			if err := disturb(false); err != nil {
				return sysrun.Result{}, err
			}
			return sshd(c)
		}
		try := func(do func() error) (err error, alive bool) {
			defer func() {
				if v := recover(); v != nil && v != (killed{}) {
					panic(v)
				}
			}()
			return do(), true
		}
		_, alive := try(func() error { return change(s) })
		if alive {
			return // it was killed at no change, because it needs fewer
		}
		if cut, _, err := s.readFirewallCut(); err != nil {
			t.Fatal(err)
		} else if cut == (firewallCut{}) { // it had failed, and was killed on the way back. Nobody makes it again
			reference = prepare()
			networks = nil
		}
		moves := ssh && random.IntN(4) == 0
		if moves { // SSH gets another port meanwhile, so nobody can finish this any more. What the files have counts then
			s.sshPorts = strings.ReplaceAll(s.sshPorts, ":22", ":2222")
		}
		look := func() api.FirewallStatus { // without anything in the way
			undisturbed, calm := s.server.ufw, s.ssh
			s.server.ufw, s.ssh = ufw, sshd
			defer func() { s.server.ufw, s.ssh = undisturbed, calm }()
			return s.present()
		}
		kernel := func() map[string]bool {
			undisturbed := s.server.ufw
			s.server.ufw = ufw
			defer func() { s.server.ufw = undisturbed }()
			return s.kernelSays(port)
		}
		finished := false
		for tries := 0; tries < 60 && !finished; tries++ {
			for address, in := range kernel() {
				if !in && isListed(address, networks) {
					t.Fatalf("%s is in the list, got in before, and is shut out: %q, only in the files: %v", address, s.rules, s.unloaded)
				}
			}
			before := !look().Unfinished
			if tries == 40 {
				s.refuses, s.offAfter = "", false
			}
			err, alive := try(func() error { return s.finishFirewall(t.Context()) })
			if finished = alive && err == nil; !finished && !before && !look().Unfinished {
				t.Fatalf("it has ended with %v, and nothing says that something is left", err)
			}
			// Only the kernel proves that it is done.
			if s.active && !look().Unfinished {
				for address, in := range kernel() {
					if files := reachesByFiles(look(), address, rule(t, port, "tcp", "", "")); in != files {
						t.Fatalf("nothing is left to do, and for the kernel %s gets in at port %s: %v, and for the files: %v", address, port, in, files)
					}
				}
			}
		}
		if moves {
			if !finished || look().Unfinished {
				t.Error("it is not over")
			}
			return
		}
		if got, want := kernel(), reference.kernelSays(port); !maps.Equal(got, want) {
			t.Errorf("for the kernel these get in at port %s: %v, want %v", port, got, want)
		}
		if got, want := slices.Sorted(slices.Values(s.rules)), slices.Sorted(slices.Values(reference.rules)); len(networks) == 0 {
			if !finished || look().Unfinished {
				t.Error("the way back is not finished")
			}
		} else if !finished || look().Unfinished || !slices.Equal(got, want) {
			t.Errorf("SSH %v, finished %v:\n%q\nwant\n%q", ssh, finished, got, want)
		}
	})
}

// Somebody has read that it has failed. It must not come by itself later.
func TestAChangeOfTheFirewallThatHasFailedIsNotRepeated(t *testing.T) {
	s := newFirewall(t)
	s.cutAt = 1
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err == nil || s.present().Unfinished { // the agent has looked at the kernel
		t.Errorf("%v", err)
	}
	if err := s.finishFirewall(t.Context()); err != nil || len(s.added()) > 0 || s.present().Unfinished {
		t.Errorf("%v, %q", err, s.added())
	}
}

// The way back is cut off as well. The agent must not make the change then that has failed, and only loads the rules.
func TestAChangeOfSSHIsNotRepeatedIfItsWayBackWasCutOff(t *testing.T) {
	type killed struct{}
	s := newFirewall(t)
	ufw, n := s.server.ufw, 0
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if args[0] == "allow" || args[0] == "delete" {
			switch n++; n {
			case 2:
				return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: broken"}
			case 4:
				panic(killed{})
			}
		}
		return ufw(args)
	}
	func() {
		defer func() {
			if recover() != (killed{}) {
				t.Fatal("it was not killed")
			}
		}()
		_, _ = s.changeSSH(s.sshFor(home, phone))
	}()
	s.server.ufw = ufw
	before := slices.Clone(s.rules)
	s.reset()
	if err := s.finishFirewall(t.Context()); err != nil || !slices.Equal(s.changesOfUfw(), []string{"reload"}) || !slices.Equal(s.rules, before) || s.present().Unfinished {
		t.Errorf("%v, ran %q, %q", err, s.changesOfUfw(), s.rules)
	}
}

// ufw does not load the rules, for example because somebody uses it at the same time, and leaves the firewall on. Nobody may take the
// rules in the files for those of the kernel then, and the agent tries again.
func TestAReloadThatFailsIsNotTakenForDone(t *testing.T) {
	s := newFirewall(t)
	s.rules = append(s.rules, "allow 3000/tcp comment 'simple-panel rule'")
	s.kept = []string{"allow 4000/tcp"}
	s.mustDo(s.noteFirewallCut(firewallCut{}))
	ufw, busy := s.server.ufw, true
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if busy && args[0] == "reload" {
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: Another app is currently holding the xtables lock"}
		}
		return ufw(args)
	}
	if err := s.finishFirewall(t.Context()); err == nil || !s.present().Unfinished {
		t.Errorf("%v, and the status is calm: %v", err, !s.present().Unfinished)
	}
	busy = false
	if err := s.finishFirewall(t.Context()); err != nil || s.present().Unfinished || len(s.kept) > 0 {
		t.Errorf("later: %v", err)
	}
}

// ufw turns the firewall off to load its rules, and was ended there.
func TestTheFirewallComesBackAfterAReloadThatWasCutOff(t *testing.T) {
	s := newFirewall(t)
	ufw := s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if strings.Join(args, " ") == "--force enable" {
			s.active = true
			return sysrun.Result{}, nil
		}
		return ufw(args)
	}
	s.mustDo(s.mark(firewallReload, markApply))
	s.active = false
	if !s.present().Unfinished {
		t.Error("the status does not say it")
	}
	if err := s.finishFirewall(t.Context()); err != nil || !s.active || s.present().Unfinished {
		t.Errorf("%v, active: %v", err, s.active)
	}
	// Whoever has turned it off himself, finds it off.
	s.active = false
	if err := s.finishFirewall(t.Context()); err != nil || s.active {
		t.Errorf("%v, active: %v", err, s.active)
	}
	s.mustDo(s.noteFirewallCut(firewallCut{}))
	if err := s.finishFirewall(t.Context()); err != nil || s.active {
		t.Errorf("%v, active: %v", err, s.active)
	}
}

// What the kernel lacks at another port is no reason to keep one open.
func TestAPortIsClosedAlthoughTheKernelLacksAnotherRule(t *testing.T) {
	s := newFirewall(t)
	other := rule(t, "4000", "tcp", "", "")
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", ""), other); err != nil {
		t.Fatal(err)
	}
	s.unloaded, s.broken = map[string]bool{"ufw allow 4000/tcp": true}, true
	if _, err := s.applyRules(rule(t, "3000", "tcp", home, ""), other); err == nil || !strings.Contains(err.Error(), "port 4000/tcp") {
		t.Errorf("%v", err)
	}
	s.wantAdded("closed at once", "allow 4000/tcp comment 'simple-panel rule'", "allow from 192.0.2.7 to any port 3000 proto tcp comment 'simple-panel rule'")
	s.unloaded, s.broken = nil, false
	if log, err := s.applyRules(rule(t, "3000", "tcp", phone, ""), other); err != nil || strings.Contains(log, "can still be reached") { // only by whom the list has
		t.Errorf("%v\n%s", err, log)
	}
	if _, err := s.applyRules(rule(t, "3000", "tcp", home, ""), other); err != nil {
		t.Error(err)
	}
	s.wantAdded("closed", "allow 4000/tcp comment 'simple-panel rule'", "allow from 192.0.2.7 to any port 3000 proto tcp comment 'simple-panel rule'")
}

// If the agent is killed at any moment, whoever is in the list gets in, and the same change once more finishes it.
func TestAChangeOfSSHThatWasCutOff(t *testing.T) {
	type killed struct{}
	for at := 1; at <= 3; at++ {
		s := newFirewall(t)
		ufw, n, alive := s.server.ufw, 0, false
		s.server.ufw = func(args []string) (sysrun.Result, error) {
			if args[0] == "allow" || args[0] == "delete" {
				if n++; n == at && !alive {
					panic(killed{})
				}
			}
			return ufw(args)
		}
		req := s.sshFor(home, phone)
		func() {
			defer func() {
				if recover() != (killed{}) {
					t.Fatal("it was not killed")
				}
			}()
			_, _ = s.changeSSH(req)
		}()
		alive = true
		for _, span := range reach.Compare(reach.WithSSH(s.present()), reach.WithSSH(s.present()), rule(t, "22", "tcp", "", "")) {
			if !span.GetsIn() {
				t.Errorf("killed at %d: %s does not get in", at, span.First)
			}
		}
		if _, err := s.changeSSH(req); err != nil || len(s.present().SSH) != 2 {
			t.Errorf("killed at %d: %v, %q", at, err, s.rules)
		}
	}
}

// The plan of the panel and what the agent does are the same one, but ufw has to do what the plan says of it.
func TestRandomChangesOfSSHDoWhatThePlanSays(t *testing.T) {
	randomtest.Each(t, 150, 30, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 173))
		one := func(all ...string) string { return all[random.IntN(len(all))] }
		s := newFirewall(t)
		s.noIPv6, s.active, s.incoming = random.IntN(5) == 0, random.IntN(8) > 0, one("deny", "deny", "reject", "allow")
		if random.IntN(2) == 0 {
			s.sshPorts += "listenaddress 0.0.0.0:2222\n"
		}
		s.rules, s.halves = slices.Clone(setupRules[1:]), map[string]string{}
		have := map[string]bool{}
		for range random.IntN(6) {
			about := one("22/tcp", "22/tcp", "2222/tcp", "22", "OpenSSH", "22,2222/tcp", "20:25/tcp", "from 192.0.2.7 to any port 22 proto tcp", "from 192.0.2.0/24 to any port 22 proto tcp",
				"from 192.0.2.7 to any port 2222 proto tcp", "from 192.0.2.7 to any app OpenSSH", "from 10.0.0.0/8", "from 192.0.2.0/25", "from 192.0.2.8/29 to any port 22", "in on wg0", "in on eth0 to any port 22", "3000/tcp", "2200/tcp")
			if !s.noIPv6 && random.IntN(4) == 0 {
				about = "from 2001:db8:1:2::/64 to any port 22 proto tcp"
			}
			if have[about] {
				continue // ufw has one rule about the same connections
			}
			have[about] = true
			line := one("allow", "allow", "allow", "limit", "deny") + one("", "", " log") + " " + about + one("", " comment 'mine'", " comment 'simple-panel: SSH'", " comment 'simple-panel: SSH'")
			if about == "2200/tcp" { // SSH has left it
				line = one("allow", "limit") + " 2200/tcp comment 'simple-panel: SSH'"
			}
			if about == "in on eth0 to any port 22" {
				line = one("allow", "deny") + " " + about
			}
			if about == "in on wg0" || strings.HasPrefix(about, "from 10.") || about == "3000/tcp" {
				line = "allow " + about
			}
			s.rules = append(s.rules, line)
			if !s.noIPv6 && !strings.Contains(about, " ") && random.IntN(4) == 0 {
				s.halves["ufw "+line] = one("4", "6")
			}
		}
		slices.SortStableFunc(s.rules, func(a, b string) int { // it prints the rules for IPv6 only after all others
			last := func(r string) int {
				if strings.Contains(r, "from 2001:") || s.halves["ufw "+r] == "6" {
					return 1
				}
				return 0
			}
			return last(a) - last(b)
		})
		var networks []string
		for _, network := range []string{home, phone, "192.0.2.0/24", "10.0.0.0/8"} {
			if random.IntN(3) == 0 && !(s.noIPv6 && network == phone) {
				networks = append(networks, network)
			}
		}
		rules, halves := slices.Clone(s.rules), fmt.Sprint(s.halves)
		state, req := s.present(), s.sshFor(networks...)
		plan := reach.PlanSSH(state, req.From)
		req.Opens = plan.Opens
		ports := req.Ports
		before := map[string]map[string]bool{}
		for _, port := range ports {
			before[port] = s.kernelSays(port)
		}
		switch random.IntN(4) {
		case 0:
			s.cutAt = 1 + random.IntN(4)
		case 1: // the kernel never takes the rule for one address
			s.refuses, s.offAfter = one("from 192.0.2.7 ", "from 192.0.2.0/24 ", "from 2001:"), random.IntN(3) == 0
			if strings.Contains(strings.Join(s.rules, "\n"), s.refuses) {
				s.refuses = "" // see TestTheKernelIsAskedBeforeEachDeletion
			}
		}
		_, err := s.changeSSH(req)
		refusing := s.refuses != "" && err != nil
		if s.refuses != "" { // the same once more, as somebody does who reads that it has failed
			_, again := s.changeSSH(req)
			err = cmp.Or(err, again)
		}
		// Whoever is in the list and got in gets in, whatever has happened, and that is so for the kernel.
		for _, port := range ports {
			for address, in := range s.kernelSays(port) {
				if before[port][address] && !in && isListed(address, networks) && plan.Closing == "" && !plan.Policy && (len(networks) > 0 || err != nil) {
					t.Errorf("%s got in at port %s and is shut out: %v", address, port, err)
				}
				if refusing && in != before[port][address] {
					t.Errorf("it has failed, and %s gets in at port %s: %v, and before: %v", address, port, in, before[port][address])
				}
			}
		}
		if s.refuses != "" && err != nil {
			if strings.Contains(strings.Join(s.rules, "\n"), s.refuses) || !s.active && state.Active {
				t.Errorf("what the kernel refuses is in the files, or the firewall is off, %v", s.active)
			}
			if t.Failed() {
				t.Logf("only %v, refuses %q\nbefore:\n%s\n%s\nafter:\n%s\n%v\n%v", networks, s.refuses, strings.Join(rules, "\n"), halves, strings.Join(s.rules, "\n"), s.halves, err)
			}
			return
		}
		want, cut := plan.After, s.cutAt > 0 && s.changes >= s.cutAt
		if refused := plan.Wide != "" || plan.Closing != "" || plan.Policy; refused || cut {
			want = plan.Before
			if err == nil {
				t.Errorf("no error, refused: %v", refused)
			}
		} else if err != nil {
			t.Error(err)
		}
		// A rule that has come back is the last one. If that makes a difference, the agent says that it is not as before.
		honest := cut && err != nil && strings.Contains(err.Error(), "may not have the rules for SSH from before either")
		now := reach.WithSSH(s.present())
		for _, port := range reach.SSHPorts(state) {
			for _, span := range reach.Compare(want, now, port) {
				if span.Before != span.After && !honest {
					t.Errorf("port %s, from %s: %03b was said, and it is %03b", port.Port, span.First, span.Before, span.After)
				}
			}
			for _, network := range req.From { // each part of it gets in, or the change is refused and names the rule
				own := api.FirewallRule{Port: port.Port, Proto: port.Proto, From: &network}
				for _, span := range reach.Compare(now, now, own) {
					if span.Within(own) && span.IPv6 == network.Addr().Is6() && err == nil && s.active && s.incoming != "allow" && span.StaysOut() {
						t.Errorf("port %s: %s of %s is in the list and does not get in", port.Port, span.First, network)
					}
				}
			}
			for _, span := range reach.Compare(plan.Before, now, port) {
				listed := len(req.From) == 0 || slices.ContainsFunc(req.From, func(network netip.Prefix) bool { return network.Contains(span.First) })
				if listed && err == nil && span.Before&reach.Out == 0 && span.After&reach.Out != 0 {
					t.Errorf("port %s: %s is in the list and may not get in any more", port.Port, span.First)
				}
			}
			for _, span := range reach.Compare(plan.Before, now, port) {
				if span.Before == reach.Out && span.After != reach.Out && !plan.Opens {
					t.Errorf("port %s is open to %s, who did not get in, and the plan does not say it", port.Port, span.First)
				}
			}
		}
		if err == nil && len(plan.Adds)+len(plan.Goes) > 0 && strings.Contains(strings.Join(s.rules, "\n"), " 2200/tcp") {
			t.Error("the rule at the port that SSH has left is still there")
		}
		for _, r := range rules {
			if !slices.Contains(s.rules, r) && (strings.HasPrefix(r, "deny") || strings.Contains(r, "20:25") || strings.Contains(r, "wg0") || strings.Contains(r, "3000") || strings.HasPrefix(r, "allow from 10.")) {
				t.Errorf("%q is gone", r)
			}
		}
		if t.Failed() {
			t.Logf("only %v, cut at %d\nbefore:\n%s\n%s\nafter:\n%s\n%v", networks, s.cutAt, strings.Join(rules, "\n"), halves, strings.Join(s.rules, "\n"), s.halves)
		}
	})
}

func TestARequestAboutSSHGoesThroughJSON(t *testing.T) {
	req := api.FirewallSSH{From: []netip.Prefix{netip.MustParsePrefix(home)}, Ports: []string{"22"}, Others: []string{"ufw allow OpenSSH"}, Opens: true}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var back api.FirewallSSH
	if err := json.Unmarshal(data, &back); err != nil || fmt.Sprint(back) != fmt.Sprint(req) {
		t.Errorf("%v: %+v", err, back)
	}
	if err := json.Unmarshal([]byte("{}"), &back); err != nil {
		t.Fatal(err)
	}
	if err := (api.FirewallSSH{Ports: []string{"22"}}).Check(); err == nil {
		t.Error("a request that names nobody opens SSH to everybody")
	}
}
