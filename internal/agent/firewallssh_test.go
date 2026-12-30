package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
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

// Whoever asked has left in the middle.
func TestACancelledChangeOfSSHIsTakenBack(t *testing.T) {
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
	if _, err := s.firewallSSH(ctx, req, func(string) {}); err == nil || !slices.Equal(s.rules, setupRules) {
		t.Errorf("%v, %q", err, s.rules)
	}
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
				"from 192.0.2.7 to any port 2222 proto tcp", "from 192.0.2.7 to any app OpenSSH", "from 10.0.0.0/8", "in on wg0", "3000/tcp")
			if !s.noIPv6 && random.IntN(4) == 0 {
				about = "from 2001:db8:1:2::/64 to any port 22 proto tcp"
			}
			if have[about] {
				continue // ufw has one rule about the same connections
			}
			have[about] = true
			line := one("allow", "allow", "allow", "limit", "deny") + one("", "", " log") + " " + about + one("", " comment 'mine'", " comment 'simple-panel: SSH'", " comment 'simple-panel: SSH'")
			if strings.HasPrefix(about, "in on") || strings.HasPrefix(about, "from 10.") || about == "3000/tcp" {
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
		if random.IntN(3) == 0 {
			s.cutAt = 1 + random.IntN(4)
		}
		_, err := s.changeSSH(req)
		want, cut := plan.After, s.cutAt > 0 && s.changes >= s.cutAt
		if refused := plan.Wide != "" || plan.Closing != ""; refused || cut {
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
			if !plan.Opens && !cut && reach.Looser(plan.Before, now, port) {
				t.Errorf("port %s is open to more than before, and the plan does not say it", port.Port)
			}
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
