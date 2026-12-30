package agent

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// How a change of the firewall has ended is decided in one place, which looks at the files and the kernel, and only two others touch the
// note about it. Each place that decided for itself has forgotten something once.
func TestWhoSaysHowAChangeOfTheFirewallHasEnded(t *testing.T) {
	want := []string{
		"closeFirewallNote: firewallMarker", "closeFirewallNote: noteFirewallCut",
		"finished: closeFirewallNote",
		"isFirewallCut: firewallMarker", // reads
		"noteFirewallCut: firewallMarker",
		"onceFirewall: closeFirewallNote", "onceFirewall: endOfFirewall", "onceFirewall: noteFirewallCut",
		"readFirewallCut: firewallMarker", // reads
	}
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			f, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(f.Body, func(n ast.Node) bool {
				if name, ok := n.(*ast.Ident); ok && slices.Contains([]string{"firewallMarker", "noteFirewallCut", "closeFirewallNote", "endOfFirewall"}, name.Name) {
					found[f.Name.Name+": "+name.Name] = true
				}
				return true
			})
		}
	}
	if got := slices.Sorted(maps.Keys(found)); !slices.Equal(got, want) {
		t.Errorf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// busyReload has ufw refuse to load the rules, as long as somebody else uses it. The firewall stays on.
func (s *firewallServer) busyReload(busy *bool) {
	ufw := s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if *busy && args[0] == "reload" {
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: Another app is currently holding the xtables lock"}
		}
		return ufw(args)
	}
}

// The files have what somebody chooses once more, and the kernel does not. Nobody gets in, so this is not done before the kernel has it.
func TestTheSameChangeOnceMoreAsksTheKernel(t *testing.T) {
	list := []string{"allow from 192.0.2.7 to any port 22 proto tcp comment 'simple-panel: SSH'", "allow from 192.0.2.7 to any port 3000 proto tcp comment 'simple-panel rule'"}
	for name, tt := range map[string]struct {
		rules  []string
		lost   string
		port   string
		change func(*firewallServer) error
	}{
		"SSH for a list": {append(list, setupRules[1:]...), "ufw allow from 192.0.2.7 to any port 22 proto tcp", "22",
			func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home)); return err }},
		"SSH for everybody": {setupRules, "ufw allow 22/tcp", "22",
			func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor()); return err }},
		"a port": {append(list, setupRules...), "ufw allow from 192.0.2.7 to any port 3000 proto tcp", "3000",
			func(s *firewallServer) error { _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); return err }},
	} {
		s := newFirewall(t)
		s.rules, s.unloaded, s.broken = slices.Clone(tt.rules), map[string]bool{tt.lost: true}, true
		if err := tt.change(s); err == nil || !s.present().Unfinished {
			t.Errorf("%s: the kernel never takes it: %v, unfinished: %v", name, err, s.present().Unfinished)
		}
		s.broken = false
		if err := tt.change(s); err != nil || !s.letsIn("192.0.2.7", tt.port) || s.present().Unfinished {
			t.Errorf("%s: %v, gets in: %v", name, err, s.letsIn("192.0.2.7", tt.port))
		}
		s.reset()
		if err := tt.change(s); err != nil || len(s.changesOfUfw()) > 0 {
			t.Errorf("%s: in order: %v, ran %q", name, err, s.changesOfUfw())
		}
	}
}

// An earlier change has failed, and the kernel lets in somebody for whom the files have no rule. The next one cannot load the rules
// either. All is in order with its own rules, but that says nothing about the earlier one.
func TestAFailedChangeLeavesTheNoteOfAnEarlierOne(t *testing.T) {
	for name, change := range map[string]func(*firewallServer) error{
		"SSH":    func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home)); return err },
		"a port": func(s *firewallServer) error { _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); return err },
	} {
		s := newFirewall(t)
		s.kept = []string{"allow 4000/tcp"}
		s.mustDo(s.noteFirewallCut(firewallCut{}))
		busy := true
		s.busyReload(&busy)
		for range 2 {
			if err := change(s); err == nil || !s.present().Unfinished {
				t.Errorf("%s: %v, unfinished: %v", name, err, s.present().Unfinished)
			}
		}
		if err := s.finishFirewall(t.Context()); err == nil || !s.present().Unfinished {
			t.Errorf("%s: the agent by itself: %v", name, err)
		}
		busy = false
		if err := change(s); err != nil || s.present().Unfinished || s.letsIn("203.0.113.9", "4000") {
			t.Errorf("%s: later: %v, unfinished: %v, %q", name, err, s.present().Unfinished, s.kept)
		}
	}
}

// A change fails, and the kernel still does not have what the files say once it is taken back. That is not "as before".
func TestAFailedChangeSaysWhatTheKernelHas(t *testing.T) {
	// The rule for everybody comes back into the files, and the kernel does not take it any more.
	s := newFirewall(t)
	ufw := s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		res, err := ufw(args)
		if args[0] == "delete" {
			s.unloaded, s.broken = map[string]bool{"ufw allow 22/tcp": true, "ufw allow from 192.0.2.7 to any port 22 proto tcp": true}, true
		}
		return res, err
	}
	if _, err := s.changeSSH(s.sshFor(home)); err == nil || !strings.Contains(err.Error(), "may not have the rules for SSH from before either") || !s.present().Unfinished {
		t.Errorf("SSH: %v, unfinished: %v", err, s.present().Unfinished)
	}
	// The kernel lets go of nothing.
	s = newFirewall(t)
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
		t.Fatal(err)
	}
	busy := true
	s.busyReload(&busy)
	ufw = s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if args[0] == "delete" {
			s.kept = []string{"allow 3000/tcp"}
		}
		return ufw(args)
	}
	if _, err := s.applyRules(); err == nil || !s.present().Unfinished || !s.letsIn("203.0.113.9", "3000") {
		t.Errorf("a port: %v, unfinished: %v", err, s.present().Unfinished)
	}
	busy = false
	if err := s.finishFirewall(t.Context()); err != nil || s.letsIn("203.0.113.9", "3000") || s.present().Unfinished {
		t.Errorf("later: %v", err)
	}
}

// ufw cannot load a rule that was there before, so the firewall is off, and nothing else turns it on again. To delete just that rule has
// to work.
func TestARuleBecauseOfWhichTheFirewallIsOffCanBeDeleted(t *testing.T) {
	const bad = "from 198.51.100.9 "
	for name, tt := range map[string]struct {
		rule   string
		change func(*firewallServer) error
	}{
		"SSH": {"allow from 198.51.100.9 to any port 22 proto tcp comment 'simple-panel: SSH'",
			func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home)); return err }},
		"a port": {"allow from 198.51.100.9 to any port 3000 proto tcp comment 'simple-panel rule'",
			func(s *firewallServer) error { _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); return err }},
		"the only rule of a port": {"allow from 198.51.100.9 to any port 4000 proto tcp comment 'simple-panel rule'",
			func(s *firewallServer) error { _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); return err }},
		"beside a new one": {"allow from 198.51.100.9 to any port 4000 proto tcp comment 'simple-panel rule'",
			func(s *firewallServer) error {
				_, err := s.applyRules(rule(t, "3000", "tcp", home, ""), rule(t, "5000", "tcp", "", ""))
				return err
			}},
	} {
		for _, noted := range []bool{false, true} {
			s := newFirewall(t)
			s.rules = append([]string{"allow from 192.0.2.7 to any port 22 proto tcp comment 'simple-panel: SSH'",
				"allow from 192.0.2.7 to any port 3000 proto tcp comment 'simple-panel rule'", tt.rule}, setupRules[1:]...)
			s.refuses, s.offAfter = bad, true
			if noted {
				s.mustDo(s.noteFirewallCut(firewallCut{}))
			}
			s.mustDo(s.mark(firewallReload, markApply))
			s.active = false
			for range 2 {
				if err := s.finishFirewall(t.Context()); err == nil || s.active || !s.present().Unfinished {
					t.Errorf("%s: the agent by itself: %v, on: %v", name, err, s.active)
				}
			}
			if err := tt.change(s); err != nil || !s.active || s.present().Unfinished || strings.Contains(strings.Join(s.rules, "\n"), bad) {
				t.Errorf("%s, noted %v: %v, on: %v, unfinished: %v, %q", name, noted, err, s.active, s.present().Unfinished, s.rules)
			}
			if !s.letsIn("192.0.2.7", "22") || !s.letsIn("192.0.2.7", "3000") || s.letsIn("203.0.113.9", "22") {
				t.Errorf("%s: %q", name, s.rules)
			}
		}
	}
}

// The reason is a rule of the owner, which nobody touches here. So the firewall stays off, and a port that was to get a list keeps the
// rule for everybody: with neither, nobody would reach it once he has repaired that.
func TestNothingGoesForANewRuleWhileTheFirewallIsOff(t *testing.T) {
	const everybody = "allow 3000/tcp comment 'simple-panel rule'"
	s := newFirewall(t)
	s.rules = append(s.rules, "allow from 198.51.100.9 to any port 5000 proto tcp", everybody)
	s.refuses, s.offAfter, s.active = "from 198.51.100.9 ", true, false
	s.mustDo(s.mark(firewallReload, markApply))
	for range 2 {
		if _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); err == nil || !s.present().Unfinished {
			t.Errorf("%v", err)
		}
		if _, err := s.changeSSH(s.sshFor(home)); err == nil || !strings.Contains(err.Error(), "may not have the rules for SSH from before either") {
			t.Errorf("SSH: %v", err)
		}
		if !slices.Contains(s.rules, everybody) || !slices.Contains(s.rules, setupRules[0]) {
			t.Fatalf("%q", s.rules)
		}
	}
	if end, err := s.endOfFirewall(t.Context(), firewallChange{}, errors.New("failed")); end != firewallBroken || err == nil {
		t.Errorf("nothing can be asked, and it has ended as %d, %v", end, err)
	}
	s.refuses = ""
	if _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); err != nil || !s.active || !s.letsIn("192.0.2.7", "3000") || s.letsIn("203.0.113.9", "3000") {
		t.Errorf("later: %v, %q", err, s.rules)
	}
}

// The rule for everybody is gone already when ufw fails to load its rules, and leaves the firewall off. It turns on again with the new
// rules, so they stay: without them nobody would reach the port.
func TestWhatTheKernelHasTakenStaysAfterAReloadThatFails(t *testing.T) {
	s := newFirewall(t)
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
		t.Fatal(err)
	}
	ufw, refusals := s.server.ufw, 0
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		switch {
		case args[0] == "delete":
			s.kept = []string{"allow 3000/tcp"}
			refusals = 2 // the reload, and to turn it on after that
		case refusals > 0 && (args[0] == "reload" || args[0] == "--force"):
			refusals, s.active = refusals-1, false
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: problem running"}
		}
		return ufw(args)
	}
	if _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); err == nil {
		t.Error("no error")
	}
	if !s.active || !s.letsIn("192.0.2.7", "3000") || s.letsIn("203.0.113.9", "3000") {
		t.Errorf("on: %v, %q", s.active, s.rules)
	}
}

// ufw cannot load its rules with the new one, and turns on again without it. Whoever reads the job must not look for a firewall that is off.
func TestAFailedChangeDoesNotSayThatTheFirewallIsOff(t *testing.T) {
	for name, change := range map[string]func(*firewallServer) error{
		"SSH":    func(s *firewallServer) error { _, err := s.changeSSH(s.sshFor(home)); return err },
		"a port": func(s *firewallServer) error { _, err := s.applyRules(rule(t, "3000", "tcp", home, "")); return err },
	} {
		s := newFirewall(t)
		s.refuses, s.offAfter = "from 192.0.2.7 ", true
		err := change(s)
		if err == nil || !s.active || strings.Contains(err.Error(), "is off") || strings.Contains(err.Error(), "does not turn on") || !strings.Contains(err.Error(), "those that the kernel does not have were taken out again") {
			t.Errorf("%s: on: %v, %v", name, s.active, err)
		}
	}
	// It stays off, because of a rule that was there before.
	s := newFirewall(t)
	s.rules = append(s.rules, "allow from 192.0.2.7 to any port 5000 proto tcp")
	s.refuses, s.offAfter, s.active = "from 192.0.2.7 ", true, false
	s.mustDo(s.mark(firewallReload, markApply))
	if _, err := s.applyRules(rule(t, "3000", "tcp", phone, "")); err == nil || !strings.Contains(err.Error(), "the firewall is off") {
		t.Errorf("%v", err)
	}
}

// A list keeps nobody out if the firewall lets in whatever no rule is about, or if nobody knows what it does. Everybody can be chosen.
func TestAListNeedsAFirewallThatRefusesTheRest(t *testing.T) {
	for incoming, refused := range map[string]bool{"deny": false, "reject": false, "allow": true, "": true, "something": true} {
		s := newFirewall(t)
		s.incoming = incoming
		before := slices.Clone(s.rules)
		s.reset()
		_, err := s.changeSSH(s.sshFor(home))
		if (err != nil) != refused || refused && (!strings.Contains(err.Error(), "does not refuse every connection that no rule is about") || !strings.Contains(err.Error(), "sudo simple-panel setup") || !slices.Equal(s.rules, before) || len(s.changesOfUfw()) > 0) {
			t.Errorf("%q: %v, %q", incoming, err, s.rules)
		}
		if _, err := s.changeSSH(s.sshFor()); err != nil {
			t.Errorf("%q, everybody: %v", incoming, err)
		}
	}
	// While it is off, the list is only prepared.
	s := newFirewall(t)
	s.active, s.incoming = false, "allow"
	if _, err := s.changeSSH(s.sshFor(home)); err != nil {
		t.Error(err)
	}
	// What the rules say does not count, whether one closes the port behind the list, or two of them leave it open what happens to a stranger.
	for _, rules := range [][]string{
		{"allow from 192.0.2.7 to any port 22 proto tcp", "deny 22"},
		{"allow in on wg0", "deny in on eth1", "allow 22/tcp comment 'simple-panel: SSH'"},
	} {
		s = newFirewall(t)
		s.incoming, s.rules = "allow", slices.Clone(rules)
		if _, err := s.changeSSH(s.sshFor(home)); err == nil || !strings.Contains(err.Error(), "does not refuse every connection") || !slices.Equal(s.rules, rules) {
			t.Errorf("%v, %q", err, s.rules)
		}
	}
}

// A list of addresses is no promise that nobody else gets in. The job names each rule by which somebody does, or may, and refuses nothing for it.
func TestTheJobNamesWhoElseReachesSSH(t *testing.T) {
	const says = "Others can still reach SSH, or may, because of another rule: "
	for rule, named := range map[string]bool{
		"allow in on eth0 to any port 22":                     true,
		"allow in on wg0":                                     true,
		"allow to 203.0.113.5 port 22 proto tcp":              true,
		"allow from 10.0.0.0/8":                               true,
		"allow from 10.0.0.0/8 to any port 20:30 proto tcp":   true,
		"limit from 192.0.0.0/16 to any port 20:30 proto tcp": true, // wider than the list
		"allow from 192.0.2.7 to any port 20:30 proto tcp":    false,
		"allow in on wg0 to any port 3000":                    false,
		"deny in on eth0 to any port 25":                      false,
	} {
		s := newFirewall(t)
		s.rules = append([]string{rule}, s.rules...)
		s.reset()
		for range 2 { // the second one has nothing to do, and says it all the same
			log, err := s.changeSSH(s.sshFor("192.0.2.0/24"))
			if err != nil || strings.Contains(log, says+"ufw "+rule) != named || strings.Count(log, says) > 1 || !slices.Contains(s.rules, rule) {
				t.Errorf("%q: %v, %q", rule, err, log)
			}
		}
		if log, err := s.changeSSH(s.sshFor()); err != nil || strings.Contains(log, says) {
			t.Errorf("%q, everybody: %v, %q", rule, err, log)
		}
	}
	s := newFirewall(t)
	s.active = false
	if log, err := s.changeSSH(s.sshFor(home)); err != nil || !strings.Contains(log, "The firewall is off, so everybody can reach SSH") {
		t.Errorf("%v, %q", err, log)
	}
}

// access is the file for the setup.
func (s *firewallServer) access() (firewall.SSHAccess, bool) {
	s.t.Helper()
	access, there, err := firewall.ReadSSHAccess(s.root)
	if err != nil {
		s.t.Fatal(err)
	}
	return access, there
}

// Whoever chooses in the panel who reaches SSH is the one who knows it. What the owner changes with ufw counts at the next look, but only
// at a port that had all of it.
func TestTheAgentNotesWhoIsToReachSSH(t *testing.T) {
	list := func(a firewall.SSHAccess) string {
		text := fmt.Sprint(a.Ports, a.Everybody, a.Unclear)
		for _, sender := range a.List {
			text += " " + sender.Action + " " + firewall.Address(sender.From)
		}
		return text
	}
	wants := func(s *firewallServer, when, want string) {
		t.Helper()
		if access, there := s.access(); !there && want != "" || there && list(access) != want {
			t.Errorf("%s: %v, %q, want %q", when, there, list(access), want)
		}
	}
	look := func(s *firewallServer) {
		t.Helper()
		if err := s.finishFirewall(t.Context()); err != nil {
			t.Error(err)
		}
	}
	const office = "allow from 192.0.2.0/24 to any port 22 proto tcp"

	// An update from a version without the file.
	for rules, want := range map[string]string{
		"allow 22/tcp comment 'simple-panel: SSH'": "[22/tcp] true false",
		office:                           "[22/tcp] false false allow 192.0.2.0/24",
		"allow in on wg0 to any port 22": "[22/tcp] false true",
		"allow in on wg0":                "", // it names no port, so this is not clear
		"allow 2200/tcp comment 'simple-panel: SSH'\nallow from 10.0.0.0/8 to any port 22": "", // SSH has just moved
		"": "",
	} {
		s := newFirewall(t)
		s.rules = nil
		if rules != "" {
			s.rules = strings.Split(rules, "\n")
		}
		look(s)
		wants(s, "without a file, "+rules, want)
	}

	s := newFirewall(t)
	if _, err := s.changeSSH(s.sshFor("192.0.2.0/24")); err != nil {
		t.Fatal(err)
	}
	wants(s, "chosen", "[22/tcp] false false allow 192.0.2.0/24")
	s.rules = append(s.rules, "limit from 198.51.100.9 to any port 22 proto tcp")
	look(s)
	wants(s, "with ufw", "[22/tcp] false false allow 192.0.2.0/24 limit 198.51.100.9")

	// SSH moves, and somebody opens both ports for something else. That says nothing about SSH.
	s.sshPorts = strings.ReplaceAll(newFirewallPorts, "22", "2222")
	s.rules = append(s.rules, "allow 22/tcp", "allow 2222/tcp")
	look(s)
	wants(s, "moved", "[] false false allow 192.0.2.0/24 limit 198.51.100.9")

	// Everybody gets in there already, so nothing is left to do. It is chosen all the same.
	if _, err := s.changeSSH(s.sshFor()); err != nil {
		t.Fatal(err)
	}
	wants(s, "everybody", "[2222/tcp] true false")

	// The change is made, and cannot be noted.
	s = newFirewall(t)
	s.write(firewall.SSHAccessPath+"/x", "")
	if _, err := s.changeSSH(s.sshFor(home)); err == nil || !strings.Contains(err.Error(), "the server cannot note it") || s.letsIn("203.0.113.9", "22") {
		t.Errorf("%v, %q", err, s.rules)
	}
	// If the agent finishes one that was cut off, it tries that again.
	req := s.sshFor(home)
	if err := s.noteFirewallCut(firewallCut{SSH: &req}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishFirewall(t.Context()); err == nil {
		t.Error("no error, although who is to reach SSH is not noted")
	}
	if err := os.RemoveAll(filepath.Join(s.root, firewall.SSHAccessPath)); err != nil {
		t.Fatal(err)
	}
	look(s)
	wants(s, "finished", "[22/tcp] false false allow 192.0.2.7")
}

// Somebody opens the firewall for the rest while the list is made. Then the job is not green.
func TestAPolicyThatChangesMeanwhileIsNoticed(t *testing.T) {
	s := newFirewall(t)
	ufw := s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if args[0] == "allow" {
			s.incoming = "allow"
		}
		return ufw(args)
	}
	if _, err := s.changeSSH(s.sshFor(home)); err == nil || !strings.Contains(err.Error(), "somebody has changed the firewall meanwhile") {
		t.Errorf("%v, %q", err, s.rules)
	}
}

// He gets in by a rule that names no port, and the kernel does not have that one. Before the working rule goes, all are loaded again, or
// nothing goes.
func TestTheKernelIsAskedAboutEveryRuleThatStays(t *testing.T) {
	const wide = "allow 22/tcp comment 'simple-panel: SSH'"
	for his, who := range map[string][2]string{ // address and interface
		"allow from 192.0.2.7":                                    {"192.0.2.7", "eth9"},
		"limit from 192.0.2.0/24":                                 {"192.0.2.7", "eth9"},
		"allow from 2001:db9::/32":                                {"2001:db9::1", "eth9"},
		"allow in on wg0":                                         {"203.0.113.9", "wg0"},
		"allow in on wg0 to any port 22":                          {"203.0.113.9", "wg0"},
		"allow in on wg0 from 192.0.2.7 to any port 22 proto tcp": {"192.0.2.7", "wg0"},
		"allow from 192.0.2.7 to any port 20:25 proto tcp":        {"192.0.2.7", "eth9"},
	} {
		for _, broken := range []bool{false, true} {
			s := newFirewall(t)
			s.rules = append([]string{his}, s.rules...)
			s.unloaded, s.broken = map[string]bool{"ufw " + his: true}, broken
			_, err := s.changeSSH(s.sshFor("198.51.100.0/24"))
			if (err != nil) != broken || broken && !slices.Contains(s.rules, wide) {
				t.Errorf("%q, broken %v: %v, %q", his, broken, err, s.rules)
			}
			if !s.connects(s.iptables, who[0], who[1], "22") {
				t.Errorf("%q, broken %v: %s over %s is shut out: %q", his, broken, who[0], who[1], s.rules)
			}
			if !broken && s.letsIn("203.0.113.9", "22") {
				t.Errorf("%q: a stranger gets in", his)
			}
		}
		// The kernel has it. Then nothing is loaded again for it.
		s := newFirewall(t)
		s.rules = append([]string{his}, s.rules...)
		s.reset()
		if _, err := s.changeSSH(s.sshFor("198.51.100.0/24")); err != nil || slices.Contains(s.changesOfUfw(), "reload") {
			t.Errorf("%q: %v, ran %q", his, err, s.changesOfUfw())
		}
	}
	// Nobody has seen how the kernel prints this one, so all are loaded once, and he is not refused for ever.
	s := newFirewall(t)
	const odd = "allow from 192.0.2.7 port 1024 to 198.51.100.1 port 22 proto tcp"
	s.rules, s.unloaded, s.broken = append([]string{odd}, s.rules...), map[string]bool{"ufw " + odd: true}, true
	s.reset()
	if _, err := s.changeSSH(s.sshFor("198.51.100.0/24")); err != nil || strings.Count(strings.Join(s.changesOfUfw(), "\n"), "reload") != 1 || slices.Contains(s.rules, wide) {
		t.Errorf("%v, ran %q", err, s.changesOfUfw())
	}
}

// ufw has one rule for the same connections, so a new one would take the place of one that somebody else has made, whatever that does.
func TestNoRuleOfSomebodyElseIsReplaced(t *testing.T) {
	try := func(port, his, half, beside string) {
		rules := slices.DeleteFunc([]string{beside, his}, func(r string) bool { return r == "" })
		start := func() *firewallServer {
			s := newFirewall(t)
			s.rules = append(rules, setupRules[1:]...)
			if port != "22" {
				s.rules = append(s.rules, setupRules[0])
			}
			if half != "" {
				s.halves = map[string]string{"ufw " + his: half}
			}
			return s
		}
		for _, networks := range [][]string{{home}, {}} {
			s := start()
			if port == "22" {
				req := s.sshFor(networks...)
				req.Others = nil // so nobody has confirmed that one of his goes
				_, _ = s.changeSSH(req)
			} else { // it can be refused
				_, _ = s.applyRules(rule(t, port, "tcp", append(networks, "")[0], ""))
				_, _ = s.applyRules()
			}
			for _, r := range rules {
				if !slices.Contains(s.rules, r) || s.halves["ufw "+r] != start().halves["ufw "+r] {
					t.Errorf("port %s for %v: %q %v is gone: %q %v", port, networks, r, half, s.rules, s.halves)
				}
			}
		}
	}
	for _, port := range []string{"22", "3000"} {
		one := "from 192.0.2.7 to any port " + port + " proto tcp"
		for _, action := range []string{"allow", "limit", "deny", "reject log"} {
			for _, half := range []string{"", "4", "6"} {
				try(port, action+" "+port+"/tcp", half, "")
				try(port, action+" "+port+"/tcp", half, "allow in on eth0 to any port "+port+" proto tcp")
			}
			for _, beside := range []string{"", "allow " + port, "allow in on eth0 to any port " + port + " proto tcp", "deny from 192.0.2.0/24"} {
				try(port, action+" "+one, "", beside)
			}
		}
	}
}

// Somebody changes who reaches SSH and a port, again and again, while the kernel refuses rules or loses them, ufw is at work for somebody
// else, a reload leaves the firewall off, and the agent is killed. Whenever a job is green, the kernel has what the files say and all of the
// list get in. Whenever there is no note, the agent has left nothing in which the two differ.
func TestRandomJobsOfTheFirewallSayWhatIsSo(t *testing.T) {
	type killed struct{}
	randomtest.Each(t, 100, 20, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 1736))
		one := func(all ...string) string { return all[random.IntN(len(all))] }
		s := newFirewall(t)
		s.rules = append(s.rules, "allow 3000/tcp comment 'simple-panel rule'")
		if random.IntN(3) == 0 { // SSH has a list already
			s.rules[0] = "allow from 192.0.2.7 to any port 22 proto tcp comment 'simple-panel: SSH'"
		}
		var his []string
		for range random.IntN(4) {
			r := one("deny from 192.0.2.200 to any port 22 proto tcp", "deny from 198.51.100.1 to any port 3000 proto tcp", "deny from 192.0.2.7 to any port 3000 proto tcp", "allow 2999:3001/tcp",
				"allow from 10.0.0.0/8 to any port 22", "allow from 10.0.0.0/8 to any port 3000 proto tcp comment 'mine'", "limit from 203.0.113.0/24 to any port 3000 proto tcp", "reject 4000/tcp",
				// Every other reason for which somebody gets in or does not.
				"allow from 192.0.2.200", "limit from 2001:db9::/32", "deny from 203.0.113.0/24", "allow in on wg0", "allow in on eth0 to any port 22", "reject in on eth0 to any port 3000", "allow OpenSSH", "allow from 192.0.2.9 to any app OpenSSH",
				"allow from 192.0.2.9 to any port 22,2222 proto tcp", "allow 21:22/tcp", "limit 3000")
			if !slices.Contains(his, r) {
				his = append(his, r)
			}
		}
		if s.rules = append(s.rules, his...); random.IntN(2) == 0 {
			s.rules = slices.Concat(his, s.rules[:len(s.rules)-len(his)])
		}
		for _, r := range his { // somebody has deleted one half
			if !strings.Contains(r, " from ") && random.IntN(5) == 0 {
				s.halves = map[string]string{"ufw " + r: one("4", "6")}
			}
		}
		s.incoming = one("deny", "deny", "deny", "reject", "allow")
		some := func() (networks []string) {
			for _, network := range []string{home, phone, "198.51.100.0/24"} {
				if random.IntN(2) == 0 {
					networks = append(networks, network)
				}
			}
			return networks
		}

		calm := s.server.ufw
		kill, busy, halfway := -1, 0, false // the change of ufw during which the agent is killed, how many are refused, and of how many
		s.server.ufw = func(args []string) (sysrun.Result, error) {
			if args[0] == "show" || args[0] == "status" {
				if busy > 0 && random.IntN(12) == 0 {
					busy--
					return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: busy"}
				}
				return calm(args)
			}
			if kill == 0 {
				kill--
				if halfway {
					s.onlyInFiles(func() { _, _ = calm(args) })
				}
				panic(killed{})
			}
			kill--
			if busy > 0 && random.IntN(3) == 0 {
				busy--
				if args[0] == "reload" && random.IntN(2) == 0 {
					s.active = false
				}
				return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: busy"}
			}
			return calm(args)
		}
		undisturbed := func(do func()) {
			disturbed := s.server.ufw
			s.server.ufw = calm
			defer func() { s.server.ufw = disturbed }()
			do()
		}
		differ := func() (ports []string) { // where the files and the kernel do not agree
			undisturbed(func() {
				if !s.active {
					return
				}
				for _, port := range []string{"22", "3000", "4000"} {
					if !maps.Equal(s.everywhere(s.iptables, port), s.everywhere(s.loaded, port)) {
						ports = append(ports, port)
					}
				}
			})
			return ports
		}
		noted := func() (is bool) {
			undisturbed(func() { is = s.present().Unfinished })
			return is
		}
		inBefore := func(port string) (in map[string]bool) {
			undisturbed(func() { in = s.kernelSays(port) })
			return in
		}

		var walk []string
		lost := map[string]bool{} // ports at which the kernel has lost something by itself, which no note can say
		var toFinish []string     // the rules that go once the agent finishes a change of SSH that was cut off
		for range 3 + random.IntN(6) {
			kill, busy, s.refuses, s.offAfter = -1, 0, "", false
			switch random.IntN(5) {
			case 0:
				kill, halfway = random.IntN(5), random.IntN(2) == 0
			case 1:
				busy = 1 + random.IntN(4)
			case 2:
				s.refuses, s.offAfter = "allow from "+one("192.0.2.7 ", "2001:db8:1:2::/64 ", "198.51.100.0/24 "), random.IntN(2) == 0
				if strings.Contains(strings.Join(s.rules, "\n"), s.refuses) {
					lost["22"], lost["3000"] = true, true
				}
			case 3:
				if r := one(s.rules...); s.active { // whoever has made it
					text, _, _ := strings.Cut("ufw "+r, " comment ")
					s.unloaded = map[string]bool{text: true}
					lost["22"], lost["3000"], lost["4000"] = true, true, true
				}
			}
			networks, port := some(), one("22", "3000")
			got := map[string]map[string]bool{"22": s.everywhere(s.iptables, "22"), "3000": s.everywhere(s.iptables, "3000")}
			before := inBefore(port) // who gets in, by the files as well
			undisturbed(func() {
				already := strings.Contains(strings.Join(s.rules, "\n"), cmp.Or(s.refuses, "none")) // the kernel can lose it at each reload
				for address, in := range before {
					before[address] = in && s.active && !already && reachesByFiles(s.present(), address, rule(t, port, "tcp", "", ""))
				}
			})
			var req api.FirewallSSH
			undisturbed(func() { req = s.sshFor(networks...) })
			var err error
			alive := func() (alive bool) {
				defer func() {
					if v := recover(); v != nil && v != (killed{}) {
						panic(v)
					}
				}()
				switch {
				case random.IntN(5) == 0:
					port = "" // nobody has asked for anything
					err = s.finishFirewall(t.Context())
				case port == "22":
					_, err = s.firewallSSH(t.Context(), req, func(string) {})
				default:
					list := api.FirewallApply{Rules: []api.FirewallRule{}, Remove: []api.FirewallRule{rule(t, port, "tcp", "", "")}}
					if len(networks) == 0 {
						list.Rules, list.Remove = list.Remove, nil
					}
					for _, network := range []string{home, phone, "198.51.100.0/24"} {
						if r := rule(t, port, "tcp", network, ""); slices.Contains(networks, network) {
							list.Rules = append(list.Rules, r)
						} else {
							list.Remove = append(list.Remove, r)
						}
					}
					if list.Remove == nil {
						list.Remove = []api.FirewallRule{}
					}
					_, err = s.applyFirewall(t.Context(), list, func(string) {})
				}
				return true
			}()
			walk = append(walk, strings.TrimSpace(strings.Join([]string{port, strings.Join(networks, ","), s.refuses, map[bool]string{true: "", false: "killed"}[alive], func() string {
				if err != nil {
					return "failed: " + err.Error()
				}
				return ""
			}()}, " ")))
			apart := differ()
			if alive && err == nil && port != "" {
				if !s.active {
					t.Fatalf("%q: green, and the firewall is off", walk)
				}
				if slices.Contains(apart, port) {
					t.Fatalf("%q: green, and the kernel has something else than the files at port %s: %q, lacks %v, still has %q", walk, port, s.rules, s.unloaded, s.kept)
				}
				delete(lost, port)
			}
			if !noted() {
				if !s.active {
					t.Fatalf("%q: the firewall is off, and nothing says it", walk)
				}
				for _, port := range apart {
					if !lost[port] {
						t.Fatalf("%q: there is no note, and the kernel has something else than the files at port %s: %q, lacks %v, still has %q", walk, port, s.rules, s.unloaded, s.kept)
					}
				}
			}
			// Whoever got in, and still does by the files, was never shut out for a rule that the kernel lacks. That is so however it ended.
			for at, before := range got {
				if !s.active || s.refuses != "" && strings.Contains(strings.Join(s.rules, "\n"), s.refuses) {
					continue
				}
				now, files := s.everywhere(s.iptables, at), s.everywhere(s.loaded, at)
				for who, in := range before {
					address, _, _ := strings.Cut(who, " ")
					going := err != nil && at == port && !isListed(address, networks) // his rule was to go, and its deletion has failed
					if in && files[who] && !now[who] && alive && !going {
						t.Fatalf("%q: %s got in at port %s and does by the files, and the kernel lacks %v: %q", walk, who, at, s.unloaded, s.rules)
					}
				}
			}
			// A list that is done keeps out whoever has no other rule. No policy lets him in.
			if alive && err == nil && port == "22" && len(networks) > 0 && s.active && s.incoming == "allow" {
				t.Fatalf("%q: green, and the firewall lets in whatever no rule is about: %q", walk, s.rules)
			}
			if port != "" && s.active {
				kernel := inBefore(port)
				asBefore := alive && err != nil && strings.Contains(err.Error(), "the same ones can reach SSH as before")
				for _, address := range samples {
					// Rules of the owner decide about some, and keep them out before as well.
					if listed := isListed(address, networks); before[address] && !kernel[address] && (listed || asBefore) && s.reachable(address, port, his) {
						t.Fatalf("%q: %s got in at port %s and does not any more: %q, lacks %v", walk, address, port, s.rules, s.unloaded)
					}
					if alive && err == nil && !kernel[address] && isListed(address, networks) && s.reachable(address, port, his) {
						t.Fatalf("%q: green, and %s is kept out of port %s: %q", walk, address, port, s.rules)
					}
				}
			}
			if port == "22" && !alive {
				toFinish = append(toFinish, req.Others...)
			}
			for _, r := range his {
				if confirmed := slices.Contains(req.Others, "ufw "+r) || port == "" && slices.Contains(toFinish, "ufw "+r); !slices.Contains(s.rules, r) && !(confirmed && port != "3000") {
					t.Fatalf("%q: the rule %q of the owner is gone", walk, r)
				}
			}
			his = slices.DeleteFunc(his, func(r string) bool { return !slices.Contains(s.rules, r) })
		}

		kill, busy, s.refuses, s.offAfter = -1, 0, "", false
		if err := s.finishFirewall(t.Context()); err != nil || noted() || !s.active {
			t.Errorf("%q: nothing is in the way any more: %v, noted: %v, on: %v", walk, err, noted(), s.active)
		}
		for _, networks := range [][]string{some(), {}} {
			_, err := s.changeSSH(s.sshFor(networks...))
			if known := (*rpc.Error)(nil); err != nil && !(errors.As(err, &known) && known.Code == rpc.CodeConflict) {
				t.Errorf("%q: and then SSH for %v: %v", walk, networks, err)
			}
		}
	})
}

// reachable reports whether no rule of the owner closes a port to an address.
func (s *firewallServer) reachable(address, port string, his []string) bool {
	var closing []string
	for _, r := range his {
		if strings.HasPrefix(r, "deny") || strings.HasPrefix(r, "reject") {
			closing = append(closing, "ufw "+r)
		}
	}
	from := netip.MustParseAddr(address)
	number, _ := strconv.Atoi(port)
	return firewalltest.Connects((&firewalltest.Ufw{Rules: closing}).Kernel(from.Is6(), nil), "allow", from, "eth9", number, "tcp")
}

// Nobody takes an answer of ufw that says neither on nor off for a firewall that is off: then the kernel would not be asked, and a job
// would be done without anybody having looked.
func TestAnUnclearStateOfTheFirewallIsAnError(t *testing.T) {
	s := newFirewall(t)
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if slices.Contains(args, "status") {
			return sysrun.Result{Stdout: "WARN: something else\n"}, nil
		}
		return s.ufw(args)
	}
	before := slices.Clone(s.rules)
	if _, err := s.firewallStatus(t.Context(), struct{}{}, func(string) {}); err == nil {
		t.Error("the status is known")
	}
	if on, _, err := s.firewallMode(t.Context()); err == nil || on {
		t.Errorf("on is %v, error %v", on, err)
	}
	req := api.FirewallApply{Rules: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}}
	if _, err := s.applyFirewall(t.Context(), req, func(string) {}); err == nil {
		t.Error("a change is done, and nobody has asked the kernel")
	}
	if !slices.Equal(s.rules, before) {
		t.Errorf("rules: %q", s.rules)
	}
}
