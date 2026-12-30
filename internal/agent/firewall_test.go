package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// firewallServer is a server with ufw, which has the rules of the setup.
type firewallServer struct {
	*server
	rules    []string          // as "ufw show added" prints them, without "ufw "
	halves   map[string]string // see firewalltest.Ufw
	last     *firewalltest.Ufw // after the last change, for the order of the rules for IPv6
	noIPv6   bool
	active   bool
	incoming string
	sshPorts string          // what sshd -T prints
	unloaded map[string]bool // rules that are not in the kernel, by their line without the comment
	broken   bool            // the kernel does not take them from a reload either
	kept     []string        // rules that only the kernel has
	refuses  string          // the kernel never takes a rule that has this in it
	offAfter bool            // and ufw leaves the firewall off if it is to load all rules with one of these
	socket   string          // what systemd says about ssh.socket
	mainPID  int             // of ssh.service
	changes  int
	cutAt    int // the change that ufw does not survive, 0 for none
}

var setupRules = []string{
	"allow 22/tcp comment 'simple-panel: SSH'",
	"allow 80/tcp comment 'simple-panel: websites'",
	"allow 443/tcp comment 'simple-panel: websites'",
	"allow 443/udp comment 'simple-panel: websites'",
}

// newFirewallPorts is what sshd -T prints about the ports of a new server.
const newFirewallPorts = "listenaddress 0.0.0.0:22\nlistenaddress [::]:22\n"

func newFirewall(t *testing.T) *firewallServer {
	t.Helper()
	s := &firewallServer{server: newServer(t), rules: slices.Clone(setupRules), active: true, incoming: "deny", socket: "ActiveState=inactive\n", mainPID: 650, sshPorts: newFirewallPorts}
	s.write(ufwProgram, "")
	s.write("/proc/net/tcp", "")
	s.server.ufw = s.ufw
	s.iptables = func(ipv6 bool) string {
		u := s.stored()
		for _, rule := range s.kept {
			u.Rules = append(u.Rules, "ufw "+rule)
		}
		without := maps.Clone(s.unloaded)
		if s.refuses != "" {
			if without == nil {
				without = map[string]bool{}
			}
			for _, rule := range s.rules {
				if text, _, _ := strings.Cut("ufw "+rule, " comment "); strings.Contains(text, s.refuses) {
					without[text] = true
				}
			}
		}
		return u.Kernel(ipv6, without)
	}
	s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == systemctl && slices.Contains(c.Args, "ssh.service") {
			return sysrun.Result{Stdout: fmt.Sprintf("Id=ssh.service\nMainPID=%d\n", s.mainPID)}, nil
		}
		if c.Path == systemctl {
			return sysrun.Result{Stdout: s.socket}, nil
		}
		return sysrun.Result{Stdout: s.sshPorts}, nil
	}
	return s
}

// ufw does what ufw 0.36.2 does with the few commands that the agent uses.
func (s *firewallServer) ufw(args []string) (sysrun.Result, error) {
	switch strings.Join(args, " ") {
	case "show added":
		s.stored().Write(s.t, s.root)
		if len(s.rules) == 0 {
			return sysrun.Result{Stdout: "Added user rules (see 'ufw status' for running firewall):\n(None)\n"}, nil
		}
		return sysrun.Result{Stdout: "Added user rules (see 'ufw status' for running firewall):\nufw " + strings.Join(s.rules, "\nufw ") + "\n"}, nil
	case "status verbose":
		if !s.active {
			return sysrun.Result{Stdout: "Status: inactive\n"}, nil
		}
		return sysrun.Result{Stdout: "Status: active\nLogging: on (low)\nDefault: " + s.incoming + " (incoming), allow (outgoing), disabled (routed)\nNew profiles: skip\n"}, nil
	case "reload":
		if s.offAfter && s.refuses != "" && strings.Contains(strings.Join(s.rules, "\n"), s.refuses) {
			s.active = false
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: problem running"}
		}
		if s.kept = nil; !s.broken {
			s.unloaded = nil
		}
		return sysrun.Result{}, nil
	case "--force enable":
		if s.offAfter && s.refuses != "" && strings.Contains(strings.Join(s.rules, "\n"), s.refuses) {
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: problem running"}
		}
		s.active, s.kept, s.unloaded = true, nil, nil
		return sysrun.Result{}, nil
	}
	if s.changes++; s.changes == s.cutAt {
		return sysrun.Result{}, errors.New("signal: killed")
	}
	i := slices.Index(args, "comment")
	if i < 0 && args[0] != "delete" && args[0] != "allow" && args[0] != "limit" || i >= 0 && strings.Contains(args[i+1], "'") {
		return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: "ERROR: Invalid syntax"}
	}
	u := s.stored()
	if !u.Change(args...) {
		return sysrun.Result{Stdout: "Could not delete non-existent rule\n"}, nil
	}
	s.halves, s.rules, s.last = u.Halves, nil, u
	for _, rule := range u.Rules {
		s.rules = append(s.rules, strings.TrimPrefix(rule, "ufw "))
	}
	return sysrun.Result{}, nil
}

// stored returns the rules as ufw has them.
func (s *firewallServer) stored() *firewalltest.Ufw {
	u := &firewalltest.Ufw{Halves: s.halves, NoIPv6: s.noIPv6, Applications: map[string]string{"'Nginx Full'": "80,443/tcp"}}
	for _, rule := range s.rules {
		u.Rules = append(u.Rules, "ufw "+rule)
	}
	if s.last != nil && slices.Equal(u.Rules, s.last.Rules) && maps.Equal(u.Halves, s.last.Halves) {
		u.Six = s.last.Six
	}
	return u
}

func (s *firewallServer) applyRules(rules ...api.FirewallRule) (string, error) {
	var log []string
	req := api.FirewallApply{Rules: rules, Remove: []api.FirewallRule{}}
	state, err := s.firewallStatus(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, e := range state.Rules {
		if e.Own && e.Rule != nil && !slices.ContainsFunc(req.Remove, e.Is) { // two halves can be the same rule
			req.Remove = append(req.Remove, *e.Rule)
		}
	}
	_, err = s.applyFirewall(s.t.Context(), req, func(m string) { log = append(log, m) })
	return strings.Join(log, "\n"), err
}

// added returns the rules without those of the setup.
func (s *firewallServer) added() []string {
	return slices.DeleteFunc(slices.Clone(s.rules), func(rule string) bool { return slices.Contains(setupRules, rule) })
}

func (s *firewallServer) wantAdded(what string, want ...string) {
	s.t.Helper()
	if got := s.added(); !slices.Equal(got, want) {
		s.t.Errorf("%s: rules %q, want %q", what, got, want)
	}
	if len(s.rules)-len(s.added()) != len(setupRules) {
		s.t.Errorf("%s: a rule of the setup is gone: %q", what, s.rules)
	}
}

func rule(t *testing.T, port, proto, from, note string) api.FirewallRule {
	t.Helper()
	p, err := ident.ParsePort(port)
	if err != nil {
		t.Fatal(err)
	}
	r := api.FirewallRule{Port: p, Proto: proto, Note: note}
	if from != "" {
		network := netip.MustParsePrefix(from)
		r.From = &network
	}
	return r
}

func TestFirewallHasExactlyTheRulesOfThePanel(t *testing.T) {
	s := newFirewall(t)
	const owners = "allow in on eth0 to any port 3000 proto tcp"
	s.rules = append(s.rules, owners, "allow 3001/tcp", "allow 3002/tcp comment 'simple-panel'")
	app, db := rule(t, "3000", "tcp", "", "App"), rule(t, "3306", "tcp", "192.0.2.7/32", "")
	game := rule(t, "27015", "udp", "2001:db8::/32", "it's a \"game\" $(x) \\ ż")
	log, err := s.applyRules(app, db, game)
	if err != nil {
		t.Fatal(err)
	}
	mine := []string{owners, "allow 3001/tcp", "allow 3002/tcp comment 'simple-panel'"}
	s.wantAdded("three rules", append(slices.Clone(mine), "allow 3000/tcp comment 'simple-panel rule: App'",
		"allow from 192.0.2.7 to any port 3306 proto tcp comment 'simple-panel rule'",
		"allow from 2001:db8::/32 to any port 27015 proto udp comment 'simple-panel rule: it_s a _game_ __x_ _ _'")...)
	if !strings.Contains(log, "Opening port 3000/tcp for everybody") || !strings.Contains(log, "Opening port 3306/tcp for 192.0.2.7") {
		t.Errorf("progress:\n%s", log)
	}

	changes := s.changes
	if _, err := s.applyRules(game, app, db); err != nil || s.changes != changes {
		t.Errorf("again: %v, %d more changes", err, s.changes-changes)
	}
	app.Note = "Another name"
	if log, err = s.applyRules(app); err != nil || !strings.Contains(log, "Closing port 3306/tcp for 192.0.2.7") {
		t.Errorf("%v\n%s", err, log)
	}
	s.wantAdded("one is left", append(slices.Clone(mine), "allow 3000/tcp comment 'simple-panel rule: Another name'")...)
	if _, err := s.applyRules(); err != nil {
		t.Fatal(err)
	}
	s.wantAdded("none", mine...)
	// Nobody but the owner turns the firewall on.
	s.active = false
	if _, err := s.applyRules(app); err != nil {
		t.Error(err)
	}
	for _, call := range s.Calls() {
		if call.Path == ufwProgram && slices.ContainsFunc(call.Args, func(a string) bool { return a == "enable" || a == "disable" || a == "reset" || a == "default" }) {
			t.Errorf("ran %q", call.Args)
		}
	}
}

// Somebody closes the port for one kind of address with a rule of his own. That is no rule of the list that is missing.
func TestFirewallDeletesBesideAHalfOfTheOwner(t *testing.T) {
	const mine, his = "allow 3000/tcp comment 'simple-panel rule'", "deny 3000/tcp"
	s := newFirewall(t)
	s.rules = append(s.rules, his, "allow from 192.0.2.7 to any port 3000 proto tcp comment 'simple-panel rule'", mine)
	s.halves = map[string]string{"ufw " + mine: "6", "ufw " + his: "4"}
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
		t.Error(err)
	}
	s.wantAdded("one is left", his, mine)

	// And the other way round: the panel deletes its own half, and his stays.
	for _, his := range []string{"deny 3000/tcp", "allow 3000/tcp"} {
		for half, other := range map[string]string{"4": "6", "6": "4"} {
			s := newFirewall(t)
			s.rules = append(s.rules, his, mine)
			s.halves = map[string]string{"ufw " + mine: half, "ufw " + his: other}
			if _, err := s.applyRules(); err != nil {
				t.Error(err)
			}
			s.wantAdded("only his is left", his)
			if s.halves["ufw "+his] != other || s.letsIn(map[string]string{"4": "192.0.2.7", "6": "2001:db8::9"}[half], "3000") {
				t.Errorf("%s for IPv%s: %q %v", his, other, s.rules, s.halves)
			}
		}
	}
}

// Whoever may connect before a change and afterwards is never kept out in between, not even if the change breaks off.
func TestFirewallOpensBeforeItCloses(t *testing.T) {
	s := newFirewall(t)
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", ""), rule(t, "3001", "tcp", "", "")); err != nil {
		t.Fatal(err)
	}
	list := []api.FirewallRule{rule(t, "3000", "tcp", "192.0.2.7/32", ""), rule(t, "3000", "tcp", "2001:db8::/64", "")}
	s.reset()
	if _, err := s.applyRules(list...); err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, call := range s.changesOfUfw() {
		action, _, _ := strings.Cut(call, " ")
		actions = append(actions, action)
	}
	if want := []string{"allow", "allow", "delete", "delete"}; !slices.Equal(actions, want) {
		t.Errorf("ran %q, want %q", actions, want)
	}

	// The kernel does not take one of them, so the port stays open to everybody.
	s = newFirewall(t)
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
		t.Fatal(err)
	}
	s.unloaded, s.broken = map[string]bool{"ufw allow from 192.0.2.7 to any port 3000 proto tcp": true}, true
	if _, err := s.applyRules(list...); err == nil || !slices.Contains(s.rules, "allow 3000/tcp comment 'simple-panel rule'") {
		t.Errorf("%v, %q", err, s.rules)
	}
}

func TestFirewallRefusesManagedPorts(t *testing.T) {
	s := newFirewall(t)
	s.sshPorts = "listenaddress 0.0.0.0:2222\nlistenaddress 0.0.0.0:2223\n"
	for _, port := range []string{"80", "443", "2222", "2223"} {
		refused := []api.FirewallRule{rule(t, port, "tcp", "", ""), rule(t, port, "tcp", "192.0.2.0/24", "")}
		if port == "443" {
			refused = append(refused, rule(t, port, "udp", "", ""))
		}
		for _, r := range refused {
			_, err := s.applyRules(r)
			var reported *rpc.Error
			if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.Contains(reported.Message, "Port "+port+"/"+r.Proto+" is used") {
				t.Errorf("%s: %v", port, err)
			}
		}
	}
	for name, rules := range map[string][]api.FirewallRule{
		"twice":     {rule(t, "3000", "tcp", "", "a"), rule(t, "3000", "tcp", "", "b")},
		"protocol":  {rule(t, "3000", "any", "", "")},
		"everybody": {rule(t, "3000", "tcp", "0.0.0.0/0", "")},
		"note":      {rule(t, "3000", "tcp", "", "a\nb")},
	} {
		_, err := s.applyRules(rules...)
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
	many := make([]api.FirewallRule, api.MaxFirewallRules+1)
	for i := range many {
		many[i] = rule(t, string(rune('1'+i/100))+string(rune('0'+i/10%10))+string(rune('0'+i%10)), "tcp", "", "")
	}
	if _, err := s.applyRules(many...); err == nil {
		t.Error("too many are accepted")
	}
	if s.changes > 0 {
		t.Errorf("rules %q", s.rules)
	}
}

// ufw has one rule for the same connections, and would give that of the owner to
// the panel.
func TestFirewallLeavesEqualRulesOfTheOwnerAlone(t *testing.T) {
	s := newFirewall(t)
	s.rules = append(s.rules, "allow 3000/tcp comment 'mine'")
	log, err := s.applyRules(rule(t, "3000", "tcp", "", "App"), rule(t, "3001", "tcp", "", ""))
	if err != nil || !strings.Contains(log, "Port 3000/tcp is open already") {
		t.Errorf("%v\n%s", err, log)
	}
	s.wantAdded("equal rule", "allow 3000/tcp comment 'mine'", "allow 3001/tcp comment 'simple-panel rule'")
	if _, err := s.applyRules(); err != nil {
		t.Fatal(err)
	}
	s.wantAdded("all removed", "allow 3000/tcp comment 'mine'")

	for _, action := range []string{"deny", "reject", "limit"} {
		s.rules[len(s.rules)-1] = action + " from 192.0.2.0/24 to any port 3000 proto tcp"
		_, err := s.applyRules(rule(t, "3000", "tcp", "192.0.2.0/24", ""))
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.Contains(err.Error(), "ufw "+action+" from 192.0.2.0/24") {
			t.Errorf("%s: %v", action, err)
		}
		s.wantAdded(action, action+" from 192.0.2.0/24 to any port 3000 proto tcp")
	}
}

// Logging is part of a rule, but ufw also replaces a rule that differs in it only.
func TestFirewallLeavesLoggingRulesOfTheOwnerAlone(t *testing.T) {
	s := newFirewall(t)
	const mine = "allow log 3000/tcp"
	s.rules = append(s.rules, mine)
	if log, err := s.applyRules(rule(t, "3000", "tcp", "", "App")); err != nil || !strings.Contains(log, "Port 3000/tcp is open already, by a rule that the panel has not made: ufw allow log 3000/tcp") {
		t.Errorf("%v\n%s", err, log)
	}
	s.wantAdded("opened", mine)
	if _, err := s.applyRules(); err != nil {
		t.Fatal(err)
	}
	s.wantAdded("closed", mine)
	for _, foreign := range []string{"deny log 3000/tcp", "reject log-all 3000/tcp", "limit log-all 3000/tcp comment 'mine'"} {
		s.rules[len(s.rules)-1] = foreign
		text, _, _ := strings.Cut("ufw "+foreign, " comment ")
		var reported *rpc.Error
		if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.HasSuffix(reported.Message, text) {
			t.Errorf("%s: %v", foreign, err)
		}
		s.wantAdded(foreign, foreign)
	}

	// Somebody has turned on logging for rules of the panel.
	s.rules = append(slices.Clone(setupRules), "allow log 3000/tcp comment 'simple-panel rule'", "allow log-all from 192.0.2.0/24 to any port 3001 proto tcp comment 'simple-panel rule'")
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "App")); err != nil {
		t.Fatal(err)
	}
	s.wantAdded("one is left", "allow log 3000/tcp comment 'simple-panel rule: App'")
	if _, err := s.applyRules(); err != nil {
		t.Fatal(err)
	}
	s.wantAdded("none is left")
}

// The first rule that fits counts. An allow behind a deny opens nothing.
func TestFirewallRefusesPortsThatTheOwnerHasClosed(t *testing.T) {
	for _, foreign := range []string{"deny 3005", "reject 3000:3010/tcp", "deny to any", "deny log 3005"} {
		s := newFirewall(t)
		s.rules = append(s.rules, foreign)
		var reported *rpc.Error
		if _, err := s.applyRules(rule(t, "3005", "tcp", "", "")); !errors.As(err, &reported) || reported.Code != rpc.CodeConflict ||
			reported.Message != "The firewall has another rule about port 3005/tcp for everybody, which the panel has not made and leaves alone: ufw "+foreign {
			t.Errorf("%s: %v", foreign, err)
		}
		s.wantAdded(foreign, foreign)
	}
	s := newFirewall(t)
	s.rules = append(s.rules, "deny from 192.0.2.0/24")
	if _, err := s.applyRules(rule(t, "3005", "tcp", "192.0.2.7/32", "")); err == nil {
		t.Error("a source that is shut out is let in")
	}
	// Everybody else gets in.
	if _, err := s.applyRules(rule(t, "3005", "tcp", "", "")); err != nil {
		t.Error(err)
	}
	// A deny behind the rule has no effect on it.
	s.rules = append(s.rules, "deny 3005")
	if _, err := s.applyRules(rule(t, "3005", "tcp", "", "")); err != nil {
		t.Error(err)
	}

	s = newFirewall(t)
	s.rules = append(s.rules, "deny in on eth0")
	if log, err := s.applyRules(rule(t, "3005", "tcp", "", "")); err != nil || !strings.Contains(log, "It is not certain whether this rule keeps port 3005/tcp closed: ufw deny in on eth0") {
		t.Errorf("%v\n%s", err, log)
	}
}

// Whoever closes a port here must not be stopped by a rule about another one.
func TestFirewallDoesWhatItCan(t *testing.T) {
	s := newFirewall(t)
	old, kept := rule(t, "3000", "tcp", "", ""), rule(t, "3001", "tcp", "", "")
	if _, err := s.applyRules(old, kept); err != nil {
		t.Fatal(err)
	}
	s.rules = append([]string{"deny 3005"}, append(s.rules, "deny 3006/udp comment 'mine'")...)
	log, err := s.applyRules(kept, rule(t, "3005", "tcp", "", ""), rule(t, "3006", "udp", "", ""), rule(t, "80", "tcp", "", ""), rule(t, "3007", "tcp", "", ""))
	var reported *rpc.Error
	if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict {
		t.Fatalf("%v\n%s", err, log)
	}
	for _, want := range []string{"port 3005/tcp for everybody, which the panel has not made and leaves alone: ufw deny 3005\n", "port 3006/udp for everybody, which the panel has not made and leaves alone: ufw deny 3006/udp\n", "Port 80/tcp is used by this server itself", "All other changes were made."} {
		if !strings.Contains(reported.Message, want) {
			t.Errorf("no %q in %q", want, reported.Message)
		}
	}
	if strings.Contains(reported.Message, "3001") || strings.Contains(reported.Message, "3007") {
		t.Errorf("message %q", reported.Message)
	}
	s.wantAdded("the rest", "deny 3005", "allow 3001/tcp comment 'simple-panel rule'", "deny 3006/udp comment 'mine'", "allow 3007/tcp comment 'simple-panel rule'")

	// A rule that is there already is no addition, whatever has come before it.
	s.rules = append([]string{"deny 3001"}, s.rules...)
	if log, err = s.applyRules(kept); err != nil || !strings.Contains(log, "Port 3001/tcp stays closed by a rule that the panel has not made: ufw deny 3001") {
		t.Errorf("%v\n%s", err, log)
	}
	s.wantAdded("closed later", "deny 3001", "deny 3005", "allow 3001/tcp comment 'simple-panel rule'", "deny 3006/udp comment 'mine'")
	// SSH has moved to the port of a rule that is still in the list.
	s.sshPorts = "listenaddress 0.0.0.0:3001\n"
	if log, err = s.applyRules(kept); err != nil || !strings.Contains(log, "Port 3001/tcp is used by this server itself") {
		t.Errorf("%v\n%s", err, log)
	}
}

// Nothing is refused because of a guess.
func TestFirewallDoesNotRefuseWhatIsNotCertain(t *testing.T) {
	for _, tt := range []struct{ foreign, from string }{
		{"deny in on eth0", ""}, {"deny to 192.0.2.99 port 3005 proto tcp", ""}, {"deny in on eth0", "2001:db8::7/128"},
	} {
		s := newFirewall(t)
		s.rules = append(s.rules, tt.foreign)
		log, err := s.applyRules(rule(t, "3005", "tcp", tt.from, ""))
		if err != nil || !strings.Contains(log, "It is not certain whether this rule keeps port 3005/tcp closed: ufw "+tt.foreign) || len(s.added()) != 2 {
			t.Errorf("%s: %v\n%s", tt.foreign, err, log)
		}
	}
}

// ufw has a rule without an address twice, and somebody can delete one half by its number
// or replace it. The panel opens what is missing and never touches a half of the owner.
func TestFirewallMendsHalvesOfRules(t *testing.T) {
	const own, noted = "allow 3005/tcp comment 'simple-panel rule'", "allow 3005/tcp comment 'simple-panel rule: New'"
	const theirs, denied = "allow 3005/tcp", "deny 3005/tcp"
	for name, tt := range map[string]struct {
		rules  []string // the first one is for IPv4 only, the second one for IPv6 only
		note   string
		remove bool
		want   []string
		halves string // of want
		says   string
		fails  bool
	}{
		"only IPv4 is left":            {rules: []string{own}, want: []string{own}, says: "Opening port 3005/tcp"},
		"only IPv6 is left":            {rules: []string{"", own}, want: []string{own}, says: "Opening port 3005/tcp"},
		"half of the owner's is left":  {rules: []string{theirs}, want: []string{theirs, own}, halves: "46", says: "is open already"},
		"the same for IPv6":            {rules: []string{"", theirs}, want: []string{own, theirs}, halves: "46"},
		"the owner closes IPv6":        {rules: []string{own, denied}, want: []string{own, denied}, halves: "46", says: "stays closed by a rule that the panel has not made: ufw deny 3005/tcp"},
		"another note next to that":    {rules: []string{own, denied}, note: "New", want: []string{noted, denied}, halves: "46"},
		"nothing of ours next to that": {rules: []string{"", denied}, want: []string{denied}, halves: "6", fails: true},
		"deleted next to the owner's":  {rules: []string{own, theirs}, remove: true, want: []string{theirs}, halves: "6"},
	} {
		s := newFirewall(t)
		s.halves = map[string]string{}
		for i, r := range tt.rules {
			if r != "" {
				s.rules = append(s.rules, r)
				s.halves["ufw "+r] = []string{"4", "6"}[i]
			}
		}
		var wanted []api.FirewallRule
		if !tt.remove {
			wanted = append(wanted, rule(t, "3005", "tcp", "", tt.note))
		}
		log, err := s.applyRules(wanted...)
		if (err != nil) != tt.fails || !strings.Contains(log, tt.says) {
			t.Errorf("%s: %v\n%s", name, err, log)
		}
		s.wantAdded(name, tt.want...)
		halves := ""
		for _, r := range s.added() {
			halves += s.halves["ufw "+r]
		}
		if halves != tt.halves {
			t.Errorf("%s: halves %q, want %q", name, halves, tt.halves)
		}
		s.changes = 0
		if _, err := s.applyRules(wanted...); (err != nil) != tt.fails || s.changes > 0 {
			t.Errorf("%s: %d changes the second time, %v", name, s.changes, err)
		}
	}
}

// Somebody has changed one half of a rule of the panel. The other one, which is as it should be, must not stand for both.
func TestFirewallMendsAHalfThatWasChanged(t *testing.T) {
	const mine = " 3000/tcp comment 'simple-panel rule'"
	for _, action := range []string{"deny", "reject", "limit"} {
		for changed, whole := range map[string]string{"4": "6", "6": "4"} {
			s := newFirewall(t)
			s.rules = append(s.rules, action+mine, "allow"+mine)
			s.halves = map[string]string{"ufw " + action + mine: changed, "ufw allow" + mine: whole}
			log, err := s.applyRules(rule(t, "3000", "tcp", "", ""))
			if err != nil || strings.Contains(log, "not made") {
				t.Errorf("%s for %s: %v %s", action, changed, err, log)
			}
			if s.wantAdded(action+" for "+changed, "allow"+mine); len(s.halves) > 0 || s.changes != 1 {
				t.Errorf("%s for %s: %d changes, halves %q", action, changed, s.changes, s.halves)
			}
			if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil || s.changes != 1 {
				t.Errorf("%s for %s: %d changes the second time, %v", action, changed, s.changes, err)
			}
		}
	}

	// SSH moves to the port. Only the half that lets somebody in goes on as a rule of the setup.
	s := newFirewall(t)
	s.rules = append(s.rules, "deny"+mine, "allow"+mine)
	s.halves = map[string]string{"ufw deny" + mine: "4", "ufw allow" + mine: "6"}
	s.sshPorts += "listenaddress 0.0.0.0:3000\nlistenaddress [::]:3000\n"
	if _, err := s.applyRules(); err != nil {
		t.Error(err)
	}
	s.wantAdded("a port of SSH", "deny"+mine, "allow 3000/tcp comment 'simple-panel: SSH'")
}

// Each half goes on logging as somebody has set it, whatever else the panel mends.
func TestFirewallLeavesTheLogOfEachHalf(t *testing.T) {
	const left = " 3000/tcp comment 'simple-panel: SSH'"
	mine := func(note string) string {
		return " 3000/tcp comment '" + strings.TrimSuffix("simple-panel rule: "+note, ": ") + "'"
	}
	for name, tt := range map[string]struct {
		four, six  string // the halves, "" for one that is missing
		want       []string
		wantHalves int
		changes    int
	}{
		"as they should be":     {"allow log" + mine(""), "allow log-all" + mine(""), []string{"allow log" + mine(""), "allow log-all" + mine("")}, 2, 0},
		"one is closed":         {"deny log" + mine(""), "allow log-all" + mine(""), []string{"allow log" + mine(""), "allow log-all" + mine("")}, 2, 1},
		"the other is limited":  {"allow log" + mine(""), "limit" + mine(""), []string{"allow log" + mine(""), "allow" + mine("")}, 2, 1},
		"both are closed":       {"deny log" + mine(""), "reject log-all" + mine(""), []string{"allow log" + mine(""), "allow log-all" + mine("")}, 2, 2},
		"both have an old note": {"allow log" + mine("old"), "allow log-all" + mine("old"), []string{"allow log" + mine(""), "allow log-all" + mine("")}, 2, 2},
		"the same log":          {"deny log" + mine(""), "allow log" + mine("old"), []string{"allow log" + mine("")}, 0, 1},
		"one is missing":        {"", "allow log-all" + mine(""), []string{"allow log-all" + mine("")}, 0, 1},
		"one is left by SSH":    {"allow log" + left, "allow log-all" + mine(""), []string{"allow log" + mine(""), "allow log-all" + mine("")}, 2, 1},
	} {
		s := newFirewall(t)
		s.halves = map[string]string{}
		for half, line := range map[string]string{"4": tt.four, "6": tt.six} {
			if line != "" {
				s.halves["ufw "+line] = half
			}
		}
		s.rules = append(s.rules, slices.DeleteFunc([]string{tt.four, tt.six}, func(line string) bool { return line == "" })...)
		for range 2 { // the second time, nothing is left to do
			if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if s.wantAdded(name, tt.want...); len(s.halves) != tt.wantHalves || s.changes != tt.changes {
				t.Errorf("%s: %d changes, want %d; halves %q", name, s.changes, tt.changes, s.halves)
			}
		}
	}

	// SSH moves to the port, and both halves go on as rules of the setup.
	s := newFirewall(t)
	s.rules = append(s.rules, "allow log"+mine(""), "allow log-all"+mine(""))
	s.halves = map[string]string{"ufw allow log" + mine(""): "4", "ufw allow log-all" + mine(""): "6"}
	s.sshPorts += "listenaddress 0.0.0.0:3000\nlistenaddress [::]:3000\n"
	if _, err := s.applyRules(); err != nil {
		t.Error(err)
	}
	s.wantAdded("a port of SSH", "allow log"+left, "allow log-all"+left)
}

// SSH moves to a port on which somebody has put a limit. The limit stays, whoever changes something else.
func TestFirewallLeavesALimitOnThePortOfSSH(t *testing.T) {
	const limited = "limit 3000/tcp comment 'simple-panel rule'"
	for _, remove := range [][]api.FirewallRule{{}, {rule(t, "3000", "tcp", "", "")}} {
		s := newFirewall(t)
		s.rules = append(s.rules, limited)
		s.sshPorts += "listenaddress 0.0.0.0:3000\nlistenaddress [::]:3000\n"
		log := ""
		if _, err := s.applyFirewall(t.Context(), api.FirewallApply{Remove: remove}, func(m string) { log += m + "\n" }); err != nil || !strings.Contains(log, "Port 3000/tcp for everybody stays open with its limit") {
			t.Errorf("%v %s", err, log)
		}
		s.wantAdded("a limit", limited)
	}
}

// A rule that the panel took for there when somebody asked is not added: he was not told that it opens a port. Everything else is done.
func TestFirewallAddsNothingThatNobodyHasConfirmed(t *testing.T) {
	const mine = " 3000/tcp comment 'simple-panel rule'"
	app, mail := rule(t, "3000", "tcp", "", ""), rule(t, "25", "tcp", "", "")
	for name, tt := range map[string]struct {
		rules  []string
		halves map[string]string
		fails  bool
	}{
		"there":              {[]string{"allow" + mine}, nil, false},
		"with another note":  {[]string{"allow 3000/tcp comment 'simple-panel rule: old'"}, nil, false},
		"gone":               {nil, nil, true},
		"closed":             {[]string{"deny" + mine}, nil, true},
		"limited":            {[]string{"limit" + mine}, nil, true},
		"half of it is gone": {[]string{"allow" + mine}, map[string]string{"ufw allow" + mine: "4"}, true},
		"left by SSH":        {[]string{"allow 3000/tcp comment 'simple-panel: SSH'"}, nil, true},
	} {
		s := newFirewall(t)
		s.rules, s.halves = append(s.rules, tt.rules...), tt.halves
		_, err := s.applyFirewall(t.Context(), api.FirewallApply{Rules: []api.FirewallRule{app, mail}, Remove: []api.FirewallRule{}, Kept: []api.FirewallRule{app}}, func(string) {})
		if (err != nil) != tt.fails || err != nil && !strings.Contains(err.Error(), "The firewall no longer has the rule for port 3000/tcp for everybody as the panel has it. Nobody has confirmed to open that again") {
			t.Errorf("%s: %v", name, err)
		}
		if !slices.Contains(s.rules, "allow 25/tcp comment 'simple-panel rule'") {
			t.Errorf("%s: the other one is missing: %q", name, s.rules)
		}
		if tt.fails != !(slices.Contains(s.rules, "allow"+mine) && len(s.halves) == 0) {
			t.Errorf("%s: %q %q", name, s.rules, s.halves)
		}
	}
}

// Somebody has limited a rule after it was confirmed that it goes. Without it, another one would let everybody in as often as he likes.
func TestFirewallLiftsNoLimitThatNobodyHasConfirmed(t *testing.T) {
	const mine = " 3000/tcp comment 'simple-panel rule'"
	app, mail := rule(t, "3000", "tcp", "", ""), rule(t, "25", "tcp", "", "")
	for name, tt := range map[string]struct {
		rules          []string
		halves         map[string]string
		incoming       string
		confirmed, off bool
		stays          bool
	}{
		"a range behind it":        {rules: []string{"limit" + mine, "allow 2990:3010/tcp"}, stays: true},
		"confirmed":                {rules: []string{"limit" + mine, "allow 2990:3010/tcp"}, confirmed: true},
		"not limited":              {rules: []string{"allow" + mine, "allow 2990:3010/tcp"}},
		"nothing behind it":        {rules: []string{"limit" + mine}},
		"a limit behind it":        {rules: []string{"limit" + mine, "limit 2990:3010/tcp"}},
		"no policy":                {rules: []string{"limit" + mine}, incoming: "allow", stays: true},
		"off":                      {rules: []string{"limit" + mine, "allow 2990:3010/tcp"}, off: true, stays: true},
		"only one half is limited": {rules: []string{"limit" + mine, "allow" + mine, "allow 2990:3010/tcp"}, halves: map[string]string{"ufw limit" + mine: "4", "ufw allow" + mine: "6"}, stays: true},
	} {
		s := newFirewall(t)
		s.rules, s.halves, s.active, s.incoming = append(s.rules, tt.rules...), tt.halves, !tt.off, cmp.Or(tt.incoming, "deny")
		req := api.FirewallApply{Rules: []api.FirewallRule{mail}, Remove: []api.FirewallRule{app}, Kept: []api.FirewallRule{app}}
		if tt.confirmed {
			req.Kept = nil
		}
		_, err := s.applyFirewall(t.Context(), req, func(string) {})
		if (err != nil) != tt.stays || err != nil && (strings.Count(err.Error(), "Somebody has limited since this was asked for") != 1 || !strings.Contains(err.Error(), "All other changes were made.")) {
			t.Errorf("%s: %v", name, err)
		}
		if slices.Contains(s.rules, "limit"+mine) != tt.stays || slices.Contains(s.rules, "allow"+mine) || !slices.Contains(s.rules, "allow 25/tcp comment 'simple-panel rule'") {
			t.Errorf("%s: %q", name, s.rules)
		}
	}
}

func (s *firewallServer) present() api.FirewallStatus {
	s.t.Helper()
	status, err := s.firewallStatus(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return status
}

func TestFirewallStatusWithHalvesOfRules(t *testing.T) {
	s := newFirewall(t)
	s.rules = append(s.rules, "deny 443/udp")
	s.halves = map[string]string{"ufw allow 22/tcp": "4", "ufw allow 80/tcp": "6", "ufw allow 443/udp": "4", "ufw deny 443/udp": "6"}
	status := s.present()
	want := map[string]string{"22/tcp": "IPv4", "80/tcp": "IPv6", "443/tcp": "", "443/udp": "IPv4"}
	for _, f := range status.Fixed {
		port := f.Port + "/" + f.Proto
		if f.Only != want[port] || f.Open != (want[port] == "") {
			t.Errorf("%s: %+v", port, f)
		}
	}
	if len(status.Rules) != 1 || status.Rules[0].Only != "IPv6" || !status.IPv6 {
		t.Errorf("%+v", status)
	}
	// Without IPv6 there are no halves.
	s.noIPv6, s.rules, s.halves = true, setupRules, nil
	if status = s.present(); status.IPv6 || !status.Fixed[0].Open || status.Fixed[0].Only != "" {
		t.Errorf("without IPv6: %+v", status)
	}
	if _, err := s.applyRules(rule(t, "3005", "tcp", "2001:db8::/32", "")); err == nil || !strings.Contains(err.Error(), "has no rules for IPv6") {
		t.Errorf("a rule for IPv6: %v", err)
	}
}

// The owner opens a port here, and then SSH moves there. Without this rule he would
// lock himself out.
func TestFirewallKeepsThePortOfSSHOpen(t *testing.T) {
	general, some, udp := rule(t, "2222", "tcp", "", ""), rule(t, "2222", "tcp", "192.0.2.0/24", "Office"), rule(t, "2222", "udp", "", "")
	const keptGeneral, keptSome = "allow 2222/tcp comment 'simple-panel: SSH'", "allow from 192.0.2.0/24 to any port 2222 proto tcp comment 'simple-panel: SSH'"
	for name, tt := range map[string]struct {
		foreign string
		rules   []api.FirewallRule
		want    []string
	}{
		"for everybody":        {"", []api.FirewallRule{general}, []string{keptGeneral}},
		"for some":             {"", []api.FirewallRule{some}, []string{keptSome}},
		"for both":             {"", []api.FirewallRule{some, general}, []string{keptGeneral}},
		"another protocol":     {"", []api.FirewallRule{udp}, nil},
		"opened by the setup":  {"allow 2222/tcp comment 'simple-panel: SSH'", []api.FirewallRule{some}, []string{keptGeneral}},
		"closed for the world": {"deny 2222", []api.FirewallRule{}, []string{"deny 2222"}},
	} {
		s := newFirewall(t)
		if _, err := s.applyRules(tt.rules...); err != nil {
			t.Fatal(err)
		}
		if tt.foreign != "" {
			s.rules = append(s.rules, tt.foreign)
		}
		s.sshPorts = "listenaddress 0.0.0.0:2222\n"
		log, err := s.applyRules()
		if stays := strings.Contains(log, "stays open, because this server itself uses it now"); err != nil || stays != (tt.foreign == "" && tt.want != nil) {
			t.Errorf("%s: %v\n%s", name, err, log)
		}
		s.wantAdded(name, tt.want...)
		changes := s.changes
		if _, err := s.applyRules(); err != nil || s.changes != changes {
			t.Errorf("%s, again: %v", name, err)
		}
	}
}

// Somebody has deleted one half of a rule of the panel, and SSH uses its port by now. The job says that the port stays open, so the
// other half must not come back with it.
func TestAPortOfSSHStaysOpenOnlyForWhomItIs(t *testing.T) {
	const (
		text   = "allow 2222/tcp comment 'simple-panel rule'"
		made   = "allow 2222/tcp comment 'simple-panel: SSH'"
		theirs = "allow from 192.0.2.7 to any port 2222 proto tcp"
	)
	mine := rule(t, "2222", "tcp", "", "")
	for half, kind := range map[string]string{"4": "IPv4", "6": "IPv6"} {
		for name, remove := range map[string][]api.FirewallRule{"it is closed": {mine}, "another change": {}} {
			s := newFirewall(t)
			s.sshPorts = "listenaddress 0.0.0.0:2222\nlistenaddress [::]:2222\n"
			s.rules, s.halves = append(s.rules, theirs, text), map[string]string{"ufw " + text: half}
			if _, err := s.applyFirewall(t.Context(), api.FirewallApply{Remove: remove}, func(string) {}); err != nil {
				t.Error(err)
			}
			if s.wantAdded(name, theirs, made); s.halves["ufw "+made] != half {
				t.Errorf("%s, only for %s: %q", name, kind, s.halves)
			}
		}
	}
}

// A port that the setup manages for one protocol is free for the other.
func TestFirewallTellsTheProtocolsApart(t *testing.T) {
	s := newFirewall(t)
	udp := rule(t, "22", "udp", "", "")
	if _, err := s.applyRules(udp); err != nil {
		t.Fatal(err)
	}
	s.wantAdded("opened", "allow 22/udp comment 'simple-panel rule'")
	if _, err := s.applyRules(); err != nil {
		t.Fatal(err)
	}
	s.wantAdded("closed")
}

func TestFirewallCanBeRepeatedAfterAnInterruption(t *testing.T) {
	for cutAt := 1; cutAt <= 3; cutAt++ {
		s := newFirewall(t)
		if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil {
			t.Fatal(err)
		}
		s.changes, s.cutAt = 0, cutAt
		want := []api.FirewallRule{rule(t, "3001", "tcp", "", ""), rule(t, "3002", "udp", "", "")}
		if _, err := s.applyRules(want...); err == nil {
			t.Fatalf("change %d: no error", cutAt)
		}
		s.reset()
		if _, err := s.applyRules(want...); err != nil {
			t.Fatal(err)
		}
		s.wantAdded("repeated", "allow 3001/tcp comment 'simple-panel rule'", "allow 3002/udp comment 'simple-panel rule'")
		s.reset()
		if _, err := s.applyRules(want...); err != nil || slices.Contains(s.lines(), ufwProgram+" reload") {
			t.Errorf("a third time: %v, ran %q", err, s.lines())
		}
	}
}

// ufw also ends without an error when it has not done what it was told.
func TestFirewallChecksWhatUfwHasDone(t *testing.T) {
	s := newFirewall(t)
	ufw := s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if args[0] == "allow" {
			return sysrun.Result{Stdout: "Skipping adding existing rule\n"}, nil
		}
		return ufw(args)
	}
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err == nil {
		t.Error("no error")
	}
}

// ufw writes a rule to its files first, and says nothing if the kernel then refuses it.
func TestFirewallChecksWhatTheKernelHas(t *testing.T) {
	everybody, some, six := rule(t, "3000", "tcp", "", ""), rule(t, "3001", "udp", "192.0.2.7/32", ""), rule(t, "3002", "tcp", "2001:db8::/32", "")
	reload := ufwProgram + " reload"
	for text, want := range map[string]api.FirewallRule{
		"ufw allow 3000/tcp": everybody,
		"ufw allow from 192.0.2.7 to any port 3001 proto udp":     some,
		"ufw allow from 2001:db8::/32 to any port 3002 proto tcp": six,
	} {
		s := newFirewall(t)
		s.unloaded = map[string]bool{text: true}
		log, err := s.applyRules(want)
		if err != nil || !slices.Contains(s.lines(), reload) || !strings.Contains(log, "the kernel does not have all of them") {
			t.Errorf("%s: %v, %s, ran %q", text, err, log, s.lines())
		}
		s.reset()
		if _, err := s.applyRules(want); err != nil || slices.Contains(s.lines(), reload) {
			t.Errorf("%s again: %v, ran %q", text, err, s.lines())
		}

		s = newFirewall(t)
		s.unloaded, s.broken = map[string]bool{text: true}, true
		for range 2 { // the second time there is nothing to do for the files
			if _, err := s.applyRules(want); err == nil || !strings.Contains(err.Error(), "port "+want.Port.String()+"/"+want.Proto) || !strings.Contains(err.Error(), "kernel") {
				t.Errorf("%s: %v", text, err)
			}
		}
		s.broken = false
		if _, err := s.applyRules(want); err != nil {
			t.Errorf("%s: later: %v", text, err)
		}
	}

	// A rule that is gone from the files is still in the kernel.
	s := newFirewall(t)
	if _, err := s.applyRules(everybody, some); err != nil {
		t.Fatal(err)
	}
	s.kept = []string{"allow 3000/tcp"}
	s.reset()
	if _, err := s.applyRules(some); err != nil || !slices.Contains(s.lines(), reload) {
		t.Errorf("a closed port: %v, ran %q", err, s.lines())
	}

	// Rules of the owner that open the same port in another way, and what others miss.
	s = newFirewall(t)
	s.rules = append(s.rules, "allow 3000", "allow 4000/tcp", "allow OpenSSH")
	s.unloaded = map[string]bool{"ufw allow 4000/tcp": true}
	if _, err := s.applyRules(some); err != nil || slices.Contains(s.lines(), reload) {
		t.Errorf("rules of the owner: %v, ran %q", err, s.lines())
	}
	if _, err := s.applyRules(everybody); err != nil {
		t.Errorf("the same port: %v", err)
	}
	if _, err := s.applyRules(); err != nil || slices.Contains(s.lines(), reload) {
		t.Errorf("the same port, closed: %v, ran %q", err, s.lines())
	}

	// A firewall that is off has no rules in the kernel, and without IPv6 only half.
	s = newFirewall(t)
	s.active, s.unloaded = false, map[string]bool{"ufw allow 3000/tcp": true}
	if _, err := s.applyRules(everybody); err != nil || slices.Contains(s.lines(), reload) {
		t.Errorf("off: %v, ran %q", err, s.lines())
	}
	s = newFirewall(t)
	s.noIPv6 = true
	if _, err := s.applyRules(everybody); err != nil || slices.Contains(s.lines(), reload) {
		t.Errorf("without IPv6: %v, ran %q", err, s.lines())
	}
}

// ufw writes its files first, and a reload turns the firewall off before it loads the rules, so nothing may end it in
// between.
func TestFirewallChangesAreNotCutOff(t *testing.T) {
	s := newFirewall(t)
	ctx, cancel := context.WithCancel(t.Context())
	ufw := s.server.ufw
	s.server.ufw = func(args []string) (sysrun.Result, error) {
		if args[0] == "allow" {
			cancel()
		}
		return ufw(args)
	}
	s.context = func(ctx context.Context, c sysrun.Cmd) {
		if c.Path == ufwProgram && slices.Contains([]string{"allow", "delete", "reload"}, c.Args[0]) && ctx.Done() != nil {
			t.Errorf("ufw %q can be ended", c.Args)
		}
	}
	if _, err := s.applyFirewall(ctx, api.FirewallApply{Rules: []api.FirewallRule{rule(t, "3000", "tcp", "", ""), rule(t, "3001", "tcp", "", "")}, Remove: []api.FirewallRule{}}, func(string) {}); err != nil {
		t.Error(err)
	}
	s.wantAdded("a change that nobody waits for", "allow 3000/tcp comment 'simple-panel rule'", "allow 3001/tcp comment 'simple-panel rule'")
	// Nobody waits any more before it begins.
	if _, err := s.applyFirewall(ctx, api.FirewallApply{Remove: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}}, func(string) {}); err == nil || len(s.added()) != 2 {
		t.Errorf("%v, %q", err, s.added())
	}
}

// SSH has moved to 2222, and the setup has not run since.
func TestFirewallTakesOverAnOldPortOfSSH(t *testing.T) {
	s := newFirewall(t)
	const some = "allow from 192.0.2.0/24 to any port 23 proto tcp comment 'simple-panel: SSH'"
	s.rules = append(s.rules, "allow 2222/tcp comment 'simple-panel: SSH'", some)
	s.sshPorts = "listenaddress 0.0.0.0:2222\nlistenaddress [::]:2222\n"
	left := func() (texts []string) {
		for _, e := range s.present().Rules {
			if e.Left {
				texts = append(texts, e.Text)
			}
			if e.Own && e.Left {
				t.Errorf("%+v is both", e)
			}
		}
		return texts
	}
	if got := left(); !slices.Equal(got, []string{"ufw allow 22/tcp", "ufw allow from 192.0.2.0/24 to any port 23 proto tcp"}) {
		t.Errorf("left %q", got)
	}
	// Without a rule of the owner for them they stay as they are, for the setup.
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "")); err != nil || !slices.Contains(s.rules, setupRules[0]) || !slices.Contains(s.rules, some) {
		t.Errorf("%v, rules %q", err, s.rules)
	}
	want := []api.FirewallRule{rule(t, "22", "tcp", "", "Git"), rule(t, "23", "tcp", "192.0.2.0/24", "")}
	log, err := s.applyRules(want...)
	if err != nil || strings.Contains(log, "not made") {
		t.Errorf("%v %s", err, log)
	}
	if slices.Contains(s.rules, setupRules[0]) || slices.Contains(s.rules, some) || !slices.Contains(s.rules, "allow 22/tcp comment 'simple-panel rule: Git'") ||
		!slices.Contains(s.rules, "allow from 192.0.2.0/24 to any port 23 proto tcp comment 'simple-panel rule'") {
		t.Errorf("the setup would close the port: %q", s.rules)
	}
	if got := left(); len(got) > 0 {
		t.Errorf("left %q", got)
	}
	if _, err := s.applyRules(); err != nil || slices.ContainsFunc(s.rules, func(r string) bool { return strings.Contains(r, " 22/tcp") || strings.Contains(r, "port 23 ") }) {
		t.Errorf("deleted: %v, rules %q", err, s.rules)
	}

	// While SSH uses the port, nobody takes the rule.
	s = newFirewall(t)
	if _, err := s.applyRules(rule(t, "22", "tcp", "", "")); err == nil || !slices.Contains(s.rules, setupRules[0]) {
		t.Errorf("%v, rules %q", err, s.rules)
	}
}

func TestFirewallWithoutUfw(t *testing.T) {
	s := newFirewall(t)
	if err := os.Remove(s.at(ufwProgram)); err != nil {
		t.Fatal(err)
	}
	if state, err := s.firewallStatus(t.Context(), struct{}{}, nil); err != nil || state.Installed || state.Active {
		t.Errorf("%+v %v", state, err)
	}
	if _, err := s.applyRules(); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("apply: %v", err)
	}
}

func TestFirewallStatus(t *testing.T) {
	s := newFirewall(t)
	s.write("/proc/net/tcp", "  sl  local_address rem_address   st\n"+
		"   0: 00000000:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 111 1\n"+
		"   1: 0100007F:0CEA 00000000:0000 0A 00000000:00000000 00:00000000 00000000   111        0 222 1\n"+
		"   2: 0100007F:0CEA 0100007F:9999 01 00000000:00000000 00:00000000 00000000   111        0 333 1\n")
	s.write("/proc/net/udp", "  sl  local_address rem_address   st\n"+
		"   0: 3500007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000   100        0 444 1\n")
	s.write("/proc/7/comm", "node\n")
	if err := os.MkdirAll(s.at("/proc/7/fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[111]", s.at("/proc/7/fd/3")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applyRules(rule(t, "3000", "tcp", "", "App"), rule(t, "3001", "udp", "192.0.2.0/24", "")); err != nil {
		t.Fatal(err)
	}
	s.rules = append(s.rules, "deny 3005", "limit log 3006/tcp", "allow in on eth0")
	state := func() api.FirewallStatus {
		t.Helper()
		got, err := s.firewallStatus(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := state()
	if !got.Installed || !got.Active || got.Incoming != "deny" {
		t.Errorf("%+v", got)
	}
	var fixed []string
	for _, f := range got.Fixed {
		if f.Open {
			fixed = append(fixed, f.Port+"/"+f.Proto)
		}
	}
	if !slices.Equal(fixed, []string{"22/tcp", "80/tcp", "443/tcp", "443/udp"}) || len(got.Fixed) != 4 {
		t.Errorf("fixed %+v", got.Fixed)
	}
	if len(got.Rules) != 5 || !got.Rules[0].Own || !got.Rules[0].Rule.Same(rule(t, "3000", "tcp", "", "")) || !got.Rules[1].Own || got.Rules[1].Rule.From.String() != "192.0.2.0/24" ||
		got.Rules[2].Own || got.Rules[2].Rule != nil || got.Rules[2].Text != "ufw deny 3005" || !got.Rules[2].Covers(rule(t, "3005", "udp", "", "")) ||
		got.Rules[3].Action != "limit" || got.Rules[3].Rule == nil || got.Rules[4].Rule != nil || got.Rules[4].Unclear == nil {
		t.Errorf("rules %+v", got.Rules)
	}
	if want := []api.Service{{Port: "53", Proto: "udp", Local: true}, {Port: "3000", Proto: "tcp", Program: "node"}, {Port: "3306", Proto: "tcp", Local: true}}; !slices.Equal(got.Services, want) {
		t.Errorf("services %+v, want %+v", got.Services, want)
	}

	// The first rule that fits counts.
	s.rules = append([]string{"deny in on eth0", "deny 80"}, s.rules...)
	for _, f := range state().Fixed {
		if f.Open != (f.Port != "80") || (f.Unclear == "ufw deny in on eth0") != f.Open {
			t.Errorf("%s/%s behind other rules: %+v", f.Port, f.Proto, f)
		}
	}

	// What was changed by hand is told as it is.
	s.active = false
	s.rules = []string{"allow 80", "limit log 22/tcp", "allow from 192.0.2.0/24 to any port 443 proto tcp"}
	got = state()
	if got.Active || got.Incoming != "" {
		t.Errorf("%+v", got)
	}
	for _, f := range got.Fixed {
		if want := f.Port == "80" || f.Port == "22"; f.Open != want {
			t.Errorf("%s/%s: open %v", f.Port, f.Proto, f.Open)
		}
	}
}

// The rules about SSH alone are told apart from all others, whoever has made them, and only for its present ports.
func TestTheStatusHasTheRulesOfSSH(t *testing.T) {
	s := newFirewall(t)
	s.rules = append(s.rules, "allow from 192.0.2.7 to any port 22 proto tcp comment 'simple-panel: SSH'", "allow 22", "allow 2222/tcp comment 'simple-panel: SSH'")
	status := s.present()
	var ssh, others []string
	for _, e := range status.SSH {
		ssh = append(ssh, e.Text)
	}
	for _, e := range status.Rules {
		others = append(others, e.Text)
	}
	if want := []string{"ufw allow 22/tcp", "ufw allow from 192.0.2.7 to any port 22 proto tcp", "ufw allow 22"}; !slices.Equal(ssh, want) {
		t.Errorf("%q, want %q", ssh, want)
	}
	if want := []string{"ufw allow 22", "ufw allow 2222/tcp"}; !slices.Equal(others, want) {
		t.Errorf("%q, want %q", others, want)
	}
}

// The page says about the ports of the server what the setup would say, and nothing that the
// panel starts opens more than the owner wants.
func TestLimitedPortsOfTheServer(t *testing.T) {
	const web = "allow from 192.0.2.0/24 to any port 443 proto tcp"
	s := newFirewall(t)
	s.rules = []string{setupRules[0], setupRules[1], web}
	fixed := map[string]api.FixedPort{}
	look := func() {
		t.Helper()
		for _, f := range s.present().Fixed {
			fixed[f.Port+"/"+f.Proto] = f
		}
	}
	look()
	for port, want := range map[string]string{
		"443/tcp": "Only some addresses can reach the websites and the panel at port 443, because of your firewall rules: \"ufw " + web + "\"",
		"443/udp": "Only some addresses can reach the websites at port 443, because of your firewall rules: \"ufw " + web + "\"",
	} {
		if f := fixed[port]; f.Open || f.Limited != want {
			t.Errorf("%s: %+v", port, f)
		}
	}
	if !fixed["22/tcp"].Open || !fixed["80/tcp"].Open || fixed["80/tcp"].Limited != "" {
		t.Errorf("%+v", fixed)
	}
	before := slices.Clone(s.rules)
	if _, err := s.applyRules(rule(t, "443", "tcp", "", "")); err == nil || !slices.Equal(s.rules, before) {
		t.Errorf("a rule for everybody: %v, rules %q", err, s.rules)
	}

	// SSH for some, a rule that closes the websites, and one that may do that for the panel and them.
	s.rules = append([]string{"allow from 192.0.2.0/24 to any port 22 proto tcp", "deny 80", "deny in on eth0 to any port 443"}, setupRules[1:]...)
	look()
	if f := fixed["22/tcp"]; f.Open || !strings.Contains(f.Limited, "can reach SSH at port 22") {
		t.Errorf("%+v", f)
	}
	if f := fixed["80/tcp"]; f.Open || f.Closed != "ufw deny 80" || f.Limited != "" {
		t.Errorf("%+v", f)
	}
	if f := fixed["443/tcp"]; !f.Open || f.Unclear != "ufw deny in on eth0 to any port 443" {
		t.Errorf("%+v", f)
	}
	// Whom a rule names is kept out, and the others are not.
	s.rules = append([]string{"deny from 192.0.2.9"}, setupRules...)
	look()
	if f := fixed["443/tcp"]; !f.Open || f.Unclear != "" {
		t.Errorf("%+v", f)
	}
}

// With ssh.socket, sshd knows nothing of its port.
func TestThePortOfTheSSHSocketBelongsToTheServer(t *testing.T) {
	s := newFirewall(t)
	s.socket = "ActiveState=active\nListen=0.0.0.0:2222 (Stream)\nListen=[::]:2222 (Stream)\n"
	const own = "allow 2222/tcp comment 'simple-panel rule'"
	s.rules = append(s.rules, own)
	if !slices.ContainsFunc(s.present().Fixed, func(f api.FixedPort) bool { return f.Port == "2222" && f.Purpose == sshPurpose }) {
		t.Errorf("%+v", s.present().Fixed)
	}
	if _, err := s.applyRules(); err != nil || !slices.Contains(s.rules, "allow 2222/tcp comment 'simple-panel: SSH'") {
		t.Errorf("%v, rules %q", err, s.rules)
	}
	s.socket = "ActiveState=inactive\nListen=[::]:2222 (Stream)\n"
	if slices.ContainsFunc(s.present().Fixed, func(f api.FixedPort) bool { return f.Port == "2222" }) {
		t.Error("a socket that nobody has started")
	}
}

// A mistake here would let the panel close a port of SSH.
func TestEveryPortOfTheSSHSocketIsRead(t *testing.T) {
	for name, tt := range map[string]struct {
		shown string
		want  []int
		fails bool
	}{
		"systemd 257": {"ActiveState=active\nListen=[::1]:39022 (Stream)\nListen=127.0.0.1:39023 (Stream)\nListen=[::]:39024 (Stream)\n", []int{39022, 39023, 39024}, false},
		"one line":    {"Listen=[::]:22 (Stream) 0.0.0.0:2222 (Stream) 127.0.0.1:39023 (Stream)\nActiveState=active\n", []int{22, 2222, 39023}, false},
		"both, and other properties": {"FileDescriptorName=ssh:9999\nListen=[::]:22 (Stream) 0.0.0.0:2222 (Stream)\nAccept=no\nActiveState=active\nTriggers=ssh.service\nListen=[::]:2223 (Stream)\nBindIPv6Only=both\n",
			[]int{22, 2222, 2223}, false},
		"a line without a name":   {"ActiveState=active\nListen=[::]:22 (Stream)\n0.0.0.0:2222 (Stream)\n", []int{22, 2222}, false},
		"without the kind":        {"ActiveState=active\nListen=[::]:22 0.0.0.0:2222\n", []int{22, 2222}, false},
		"an interface":            {"ActiveState=active\nListen=[fe80::1%eth0]:22 (Stream) [fe80::1]:2222%eth0 (Stream)\n", []int{22, 2222}, false},
		"a path":                  {"ActiveState=active\nListen=/run/ssh.sock (Stream) [::]:2222 (Stream)\n", []int{2222}, false},
		"a path, no kind":         {"ActiveState=active\nListen=/run/ssh.sock [::]:2222\n", []int{2222}, false},
		"a path with a space":     {"ActiveState=active\nListen=/run/my ssh:23.sock (Stream)\nListen=[::]:2222 (Stream)\n", []int{2222}, false},
		"only Unix sockets":       {"ActiveState=active\nListen=/run/ssh.sock (Stream)\nListen=@ssh (Stream)\n", nil, false},
		"vsock":                   {"ActiveState=active\nListen=vsock:2:22 (Stream)\nListen=vsock::23 (Stream) 0.0.0.0:2222 (Stream)\n", []int{2222}, false},
		"inactive":                {"ActiveState=inactive\nListen=[::]:2222 (Stream)\n", nil, false},
		"failed":                  {"ActiveState=failed\nListen=[::]:2222 (Stream)\n", nil, false},
		"not there":               {"ActiveState=inactive\n", nil, false},
		"no answer":               {"", nil, true},
		"active without a socket": {"ActiveState=active\n", nil, true},
		"an empty list":           {"ActiveState=active\nListen=\n", nil, true},
		"something new":           {"ActiveState=active\nListen=[::]:22 (Stream) tcp!0.0.0.0!2222 (Stream)\n", nil, true},
		"no port":                 {"ActiveState=active\nListen=0.0.0.0 (Stream)\n", nil, true},
	} {
		s := newFirewall(t)
		s.socket = tt.shown
		got, _, err := s.sshSocket(t.Context())
		if (err != nil) != tt.fails || !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, %v", name, got, err)
		}
		if _, err := s.fixedPorts(t.Context()); (err != nil) != tt.fails {
			t.Errorf("%s: the ports of the server: %v", name, err)
		}
	}
}

// The page asks for the setup only if that helps.
func TestThePageKnowsWhenTheSetupLeavesSSHAlone(t *testing.T) {
	const main, dropIns = "/etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf\n"
	// Two sshd, the second at another port.
	second := func(s *firewallServer) {
		s.write("/proc/net/tcp", "  sl  local_address rem_address   st\n"+
			"   0: 00000000:0016 00000000:0000 0A 0:0 00:0 0 0 0 111\n   1: 00000000:08FC 00000000:0000 0A 0:0 00:0 0 0 0 112\n")
		for pid, inode := range map[string]string{"650": "111", "812": "112"} {
			s.write("/proc/"+pid+"/status", "Uid:\t0\t0\t0\t0\n")
			if err := errors.Join(os.MkdirAll(s.at("/proc/"+pid+"/fd"), 0o755), os.Symlink("/usr/sbin/sshd", s.at("/proc/"+pid+"/exe")),
				os.Symlink("socket:["+inode+"]", s.at("/proc/"+pid+"/fd/3"))); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tt := range map[string]struct {
		change func(s *firewallServer)
		alone  bool
	}{
		"the usual server":    {func(*firewallServer) {}, false},
		"empty options":       {func(s *firewallServer) { s.write("/etc/default/ssh", "# x\nSSHD_OPTS=\"\"\n") }, false},
		"options":             {func(s *firewallServer) { s.write("/etc/default/ssh", "SSHD_OPTS=-4\n") }, true},
		"no Include":          {func(s *firewallServer) { s.write(main, "PasswordAuthentication no\n") }, true},
		"a socket":            {func(s *firewallServer) { s.socket = "ActiveState=active\nListen=0.0.0.0:22 (Stream)\n" }, true},
		"a second sshd":       {second, true},
		"one started by hand": {func(s *firewallServer) { second(s); s.mainPID = 0 }, false}, // the setup refuses that
	} {
		s := newFirewall(t)
		s.write(main, dropIns)
		s.halves = map[string]string{"ufw allow 22/tcp": "4", "ufw allow 80/tcp": "4"}
		tt.change(s)
		for _, f := range s.present().Fixed {
			switch f.Port {
			case "22":
				if f.Only != "IPv4" || f.Alone != tt.alone {
					t.Errorf("%s: %+v", name, f)
				}
			case "80":
				if f.Only != "IPv4" || f.Alone {
					t.Errorf("%s: %+v", name, f)
				}
			}
		}
	}
}

// The setup does not trust the name of an application for SSH. The files of ufw have its
// ports, so the page can say who gets in.
func TestSSHThatIsOpenThroughAnApplication(t *testing.T) {
	for rules, want := range map[string]api.FixedPort{
		"allow OpenSSH":          {Open: true},
		"limit OpenSSH":          {Open: true},
		"deny OpenSSH":           {Closed: "ufw deny OpenSSH"},
		"deny 22\nallow OpenSSH": {Closed: "ufw deny 22"},
		"deny in on eth0 to any port 22\nallow OpenSSH": {Open: true, Unclear: "ufw deny in on eth0 to any port 22"},
		"allow 'Nginx Full'":                            {},
	} {
		s := newFirewall(t)
		s.rules = append(strings.Split(rules, "\n"), setupRules[1:]...)
		got := s.present().Fixed[0]
		want.Port, want.Proto, want.Purpose = "22", "tcp", sshPurpose
		if got != want {
			t.Errorf("%q: %+v", rules, got)
		}
		// The setup is as careful as before.
		present, err := s.ufwRules(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if everybody, some := present.SSH(22).WhoGetsIn(); everybody || some {
			t.Errorf("%q: the setup would not open the port", rules)
		}
	}
}

// After a new installation the panel does not know its earlier rules. Somebody may need them.
func TestRulesThatAreNotListedStay(t *testing.T) {
	s := newFirewall(t)
	old, kept := rule(t, "3000", "tcp", "", ""), rule(t, "3001", "tcp", "", "")
	if _, err := s.applyRules(old, kept); err != nil {
		t.Fatal(err)
	}
	apply := func(req api.FirewallApply) (string, error) {
		var log []string
		_, err := s.applyFirewall(t.Context(), req, func(m string) { log = append(log, m) })
		return strings.Join(log, "\n"), err
	}
	both := s.added()
	app := rule(t, "4000", "tcp", "", "")
	log, err := apply(api.FirewallApply{Rules: []api.FirewallRule{app}, Remove: []api.FirewallRule{}})
	if err != nil || !strings.Contains(log, "Port 3000/tcp for everybody stays open") {
		t.Errorf("%v: %s", err, log)
	}
	s.wantAdded("after another change", append(both, "allow 4000/tcp comment 'simple-panel rule'")...)
	// One that does not say what goes must not end as if it had closed a port.
	if _, err := apply(api.FirewallApply{Rules: []api.FirewallRule{app}}); err == nil || !strings.Contains(err.Error(), "it is missing which rules are to go") {
		t.Errorf("a request without what goes: %v", err)
	}
	if _, err := apply(api.FirewallApply{Rules: []api.FirewallRule{app}, Remove: []api.FirewallRule{old}}); err != nil {
		t.Error(err)
	}
	s.wantAdded("after the deletion", both[1], "allow 4000/tcp comment 'simple-panel rule'")
}

// SSH has moved to a port since somebody has asked to close it. A repeated request must not lock
// anybody out.
func TestARepeatedClosingLeavesThePortsOfTheServer(t *testing.T) {
	s := newFirewall(t)
	app := rule(t, "3000", "tcp", "", "")
	if _, err := s.applyRules(app); err != nil {
		t.Fatal(err)
	}
	s.sshPorts = "listenaddress 0.0.0.0:3000\nlistenaddress [::]:3000\n"
	_, err := s.applyFirewall(t.Context(), api.FirewallApply{Remove: []api.FirewallRule{app, rule(t, "22", "tcp", "", ""), rule(t, "443", "tcp", "", "")}}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(s.rules, "\n")
	for _, port := range []string{"3000/tcp", "22/tcp", "443/tcp"} {
		if !strings.Contains(all, "allow "+port) {
			t.Errorf("port %s is closed:\n%s", port, all)
		}
	}
}

// To delete a rule is to close a port. Somebody can have made one of the panel close it, and without
// that the port could be open.
func TestARuleThatClosesAPortIsNotDeletedToCloseIt(t *testing.T) {
	s := newFirewall(t)
	s.rules = append(s.rules, "deny 3000/tcp comment 'simple-panel rule'", "allow 3000:3010/tcp")
	want := s.added()
	log := ""
	_, err := s.applyFirewall(t.Context(), api.FirewallApply{Remove: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}}, func(m string) { log += m + "\n" })
	if err != nil || !slices.Equal(s.added(), want) || !strings.Contains(log, "was changed outside of the panel and stays: ufw deny 3000/tcp") {
		t.Errorf("%v\n%s\n%q", err, log, s.added())
	}
}

// The job is called "Close port 3000/tcp", so it says if somebody can still get in.
func TestAPortThatStaysOpenByAnotherRule(t *testing.T) {
	for other, warns := range map[string]bool{
		"allow 3000:3010/tcp":                                true,
		"allow from 192.0.2.0/24 to any port 3000 proto tcp": true,
		"allow 3001/tcp":                                     false,
		"allow 3000/udp":                                     false,
	} {
		s := newFirewall(t)
		s.rules = append(s.rules, "allow 3000/tcp comment 'simple-panel rule'", other)
		log := ""
		_, err := s.applyFirewall(t.Context(), api.FirewallApply{Remove: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}}, func(m string) { log += m + "\n" })
		if err != nil || strings.Contains(log, "Port 3000/tcp can still be reached") != warns || warns && !strings.Contains(log, "ufw "+other) {
			t.Errorf("%s: %v\n%s", other, err, log)
		}
	}
}

// A deleted rule closes nothing if the firewall lets everybody in anyway.
func TestAPortIsNotClosedWithoutAFirewall(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(s *firewallServer)
		want    string
	}{
		"off":               {func(s *firewallServer) { s.active = false }, "The firewall is off, so port 3000/tcp can still be reached"},
		"lets everybody in": {func(s *firewallServer) { s.incoming = "allow" }, "lets in every connection that no rule is about, so port 3000/tcp can still be reached"},
		"as it should be":   {func(*firewallServer) {}, ""},
	} {
		s := newFirewall(t)
		s.rules = append(s.rules, "allow 3000/tcp comment 'simple-panel rule'")
		tt.prepare(s)
		log := ""
		_, err := s.applyFirewall(t.Context(), api.FirewallApply{Remove: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}}, func(m string) { log += m + "\n" })
		if err != nil || !strings.Contains(log, tt.want) || (tt.want == "") == strings.Contains(log, "still be reached") {
			t.Errorf("%s: %v\n%s", name, err, log)
		}
	}
}
