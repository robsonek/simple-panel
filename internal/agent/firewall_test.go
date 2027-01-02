package agent

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// firewallServer is a server with ufw, which has the rules of the setup.
type firewallServer struct {
	*server
	fw     *firewalltest.Ufw
	sshd   string // what sshd -T prints
	socket string // what systemd says about ssh.socket
}

// newFirewallPorts is what sshd -T prints about the ports of a new server.
const newFirewallPorts = "listenaddress 0.0.0.0:22\nlistenaddress [::]:22\n"

func newFirewall(t *testing.T) *firewallServer { t.Helper(); return withFirewall(t, newServer(t)) }

func withFirewall(t *testing.T, on *server) *firewallServer {
	t.Helper()
	s := &firewallServer{server: on, socket: "ActiveState=inactive\n", sshd: newFirewallPorts, fw: firewalltest.New("allow 22/tcp comment 'simple-panel: SSH'",
		"allow 80/tcp comment 'simple-panel: websites'", "allow 443/tcp comment 'simple-panel: websites'", "allow 443/udp comment 'simple-panel: websites'")}
	s.write(firewall.Program, "")
	s.write("/proc/net/tcp", "")
	s.fw.Write(t, s.root)
	s.write(firewall.Path, "{}")
	s.ufw = func(args []string) (sysrun.Result, error) {
		defer func() { s.fw.Write(t, s.root) }()
		out, err := s.fw.Run(args)
		if err != nil {
			return sysrun.Result{Stderr: err.Error()}, errors.New("exit status 1")
		}
		return sysrun.Result{Stdout: out}, nil
	}
	s.iptables = func(ipv6 bool, chain string) string {
		if !s.fw.HasChain(chain) {
			return firewalltest.NoChain
		}
		return s.fw.Iptables(ipv6, chain)
	}
	s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == systemctl {
			return sysrun.Result{Stdout: s.socket}, nil
		}
		return sysrun.Result{Stdout: s.sshd}, nil
	}
	return s
}

func rule(t *testing.T, port, proto, from, note string) api.FirewallRule {
	t.Helper()
	parsed, err := ident.ParsePort(port)
	if err != nil {
		t.Fatal(err)
	}
	r := api.FirewallRule{Port: parsed, Proto: proto, Note: note}
	if from != "" {
		network, err := ident.ParseNetwork(from)
		if err != nil {
			t.Fatal(err)
		}
		r.From = &network
	}
	return r
}

// somebody runs ufw on the server.
func (s *firewallServer) somebody(rules ...string) {
	for _, rule := range rules {
		s.fw.Do(rule)
	}
	s.fw.Write(s.t, s.root)
}

func (s *firewallServer) apply(others []string, rules ...api.FirewallRule) (log string, err error) {
	_, err = s.applyFirewall(s.t.Context(), api.FirewallApply{Rules: rules, Others: append([]string{}, others...)}, func(text string) { log += text + "\n" })
	return log, err
}

func (s *firewallServer) present() api.FirewallStatus {
	s.t.Helper()
	status, err := s.firewallStatus(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return status
}

func (s *firewallServer) keep() error {
	s.t.Helper()
	return s.keepFirewall(s.t.Context())
}

func TestTheFirewallGetsTheListOfThePanel(t *testing.T) {
	s := newFirewall(t)
	log, err := s.apply(nil, rule(t, "3000", "tcp", "", "Monitoring"), rule(t, "3001", "udp", "192.0.2.0/24", ""))
	if err != nil || !strings.Contains(log, "Opening port 3000/tcp for everybody") || !strings.Contains(log, "Opening port 3001/udp for 192.0.2.0/24") {
		t.Errorf("%v, %q", err, log)
	}
	if !s.fw.LetsIn("203.0.113.9", 3000, "tcp") || !s.fw.LetsIn("192.0.2.7", 3001, "udp") || s.fw.LetsIn("203.0.113.9", 3001, "udp") {
		t.Errorf("%q", s.fw.Has())
	}
	if now := s.present(); len(now.Rules) != 2 || len(now.Others) > 0 || slices.ContainsFunc(now.Fixed, func(f api.FixedPort) bool { return !f.Open }) || len(now.Fixed) != 4 {
		t.Errorf("%+v", now)
	}
	s.fw.Forget("allow udp 3001") // the page gets what a run would see
	if now := s.present(); len(now.Rules) != 1 || !slices.Equal(now.Differs, []string{"ufw allow from 192.0.2.0/24 to any port 3001 proto udp"}) {
		t.Errorf("the kernel has lost one: %+v", now)
	}
	if _, err := s.apply(nil, rule(t, "3001", "udp", "192.0.2.0/24", "")); err != nil || s.fw.LetsIn("203.0.113.9", 3000, "tcp") || !s.fw.LetsIn("203.0.113.9", 22, "tcp") || !s.fw.LetsIn("203.0.113.9", 443, "udp") {
		t.Errorf("%v, %q", err, s.fw.Has())
	}
}

// Who reaches SSH stays as it is until a change names it.
func TestWhoReachesSSHChangesOnlyIfItIsAsked(t *testing.T) {
	s := newFirewall(t)
	office := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/64")}
	change := func(ssh *api.FirewallSSH) error {
		t.Helper()
		_, err := s.applyFirewall(t.Context(), api.FirewallApply{Rules: []api.FirewallRule{rule(t, "3000", "tcp", "", "")}, SSH: ssh, Others: []string{}}, func(string) {})
		return err
	}
	for _, ssh := range []*api.FirewallSSH{{From: office}, nil} {
		if err := change(ssh); err != nil || !slices.Equal(s.present().SSH, office) || !s.fw.LetsIn("192.0.2.7", 22, "tcp") || s.fw.LetsIn("203.0.113.9", 22, "tcp") || !s.fw.LetsIn("203.0.113.9", 3000, "tcp") {
			t.Errorf("%+v: %v, %q", ssh, err, s.fw.Has())
		}
	}
	for name, ssh := range map[string]api.FirewallSSH{
		"nothing said":  {},
		"everybody":     {From: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/1"), netip.MustParsePrefix("128.0.0.0/1")}},
		"twice":         {From: []netip.Prefix{office[0], office[0]}},
		"no network":    {From: []netip.Prefix{{}}},
		"more than 100": {From: slices.Repeat(office, api.MaxFirewallRules)},
	} {
		if err := change(&ssh); err == nil || !slices.Equal(s.present().SSH, office) {
			t.Errorf("%s: %v, %+v", name, err, s.present())
		}
	}
	s.fw.NoIPv6 = true
	s.fw.Write(t, s.root)
	if err := change(&api.FirewallSSH{From: office[1:]}); !isConflict(err) || strings.Contains(err.Error(), "tries again") || !slices.Equal(s.present().SSH, office) {
		t.Errorf("only IPv6, without rules for that: %v, %+v", err, s.present())
	}
	if err := change(&api.FirewallSSH{From: []netip.Prefix{}}); err != nil || len(s.present().SSH) > 0 || !s.fw.LetsIn("203.0.113.9", 22, "tcp") {
		t.Errorf("everybody again: %v, %q", err, s.fw.Has())
	}
}

// A rule of somebody else goes with a change, if the question has named it. If there is another one by then, nothing is done.
func TestRulesOfOthersGoWithAChangeThatNamesThem(t *testing.T) {
	s := newFirewall(t)
	s.somebody("allow from 198.51.100.9", "deny from 203.0.113.0/24", "deny out 25/tcp")
	want := []api.FirewallOther{{Text: "ufw allow from 198.51.100.9"}, {Text: "ufw deny from 203.0.113.0/24", Closes: true}}
	if now := s.present(); !slices.Equal(now.Others, want) {
		t.Errorf("%+v", now.Others)
	}
	was := s.fw.Has()
	if _, err := s.apply([]string{want[0].Text}, rule(t, "3000", "tcp", "", "")); !isConflict(err) || !strings.Contains(err.Error(), want[1].Text) || !slices.Equal(s.fw.Has(), was) {
		t.Errorf("%v, %q", err, s.fw.Has())
	}
	if _, err := s.apply([]string{want[0].Text, want[1].Text}, rule(t, "3000", "tcp", "", "")); err != nil || len(s.present().Others) > 0 || s.fw.LetsIn("198.51.100.9", 25, "tcp") || !slices.ContainsFunc(s.fw.Has(), func(r string) bool { return strings.HasSuffix(r, " out") }) {
		t.Errorf("%v, %q", err, s.fw.Has())
	}
}

func isConflict(err error) bool {
	known := (*rpc.Error)(nil)
	return errors.As(err, &known) && known.Code == rpc.CodeConflict
}

// The regular look adds what is missing and finishes a change. It takes nothing away that nobody was asked about, and does not turn the
// firewall on.
func TestTheAgentKeepsTheFirewall(t *testing.T) {
	s := newFirewall(t)
	if _, err := s.apply(nil, rule(t, "3000", "tcp", "", "")); err != nil {
		t.Fatal(err)
	}
	s.somebody("delete allow 3000/tcp", "delete allow 443/udp", "allow from 198.51.100.9", "deny 80/tcp")
	s.sshd = strings.ReplaceAll(newFirewallPorts, "22", "2222")
	if err := s.keep(); err != nil || !s.fw.LetsIn("203.0.113.9", 3000, "tcp") || !s.fw.LetsIn("203.0.113.9", 443, "udp") || !s.fw.LetsIn("203.0.113.9", 2222, "tcp") {
		t.Errorf("%v, %q", err, s.fw.Has())
	}
	if !s.fw.LetsIn("198.51.100.9", 25, "tcp") || s.fw.LetsIn("203.0.113.9", 80, "tcp") {
		t.Errorf("a rule of somebody has gone by itself: %q", s.fw.Has())
	}
	// The kernel has lost a rule that the files have. The page does not say that the port is open, and the next look repairs it.
	s.fw.Forget("allow tcp 3000")
	if state := s.present(); len(state.Rules) > 0 {
		t.Errorf("%+v", state)
	}
	if err := s.keep(); err != nil || len(s.present().Rules) != 1 || !s.fw.LetsIn("203.0.113.9", 3000, "tcp") {
		t.Errorf("%v, %+v", err, s.present())
	}
	// The kernel refuses a rule, so the change fails. The next look adds what is wanted. The rules of somebody else are asked about again, and
	// until then what the list had before stays beside them.
	others := []string{"ufw allow from 198.51.100.9", "ufw deny 80/tcp"}
	s.fw.Refuses = "allow tcp 4000"
	if _, err := s.apply(others, rule(t, "4000", "tcp", "", "")); err == nil || !s.fw.LetsIn("203.0.113.9", 3000, "tcp") && s.fw.On {
		t.Errorf("%v, %+v", err, s.present())
	}
	if _, err := s.apply(others, rule(t, "4000", "tcp", "", "")); err == nil || !strings.Contains(err.Error(), "the firewall is off, because it cannot load its rules") {
		t.Errorf("the reader does not learn why: %v", err)
	}
	s.fw.Refuses = ""
	if err := s.keep(); err != nil || !s.fw.On || !s.fw.LetsIn("203.0.113.9", 4000, "tcp") || !s.fw.LetsIn("198.51.100.9", 25, "tcp") || len(s.present().Others) != 1 {
		t.Errorf("%v, %q, %+v", err, s.fw.Has(), s.present())
	}
	if _, err := s.apply(others, rule(t, "4000", "tcp", "", "")); err != nil || s.fw.LetsIn("203.0.113.9", 3000, "tcp") || !s.fw.LetsIn("203.0.113.9", 80, "tcp") || len(s.present().Others) > 0 {
		t.Errorf("%v, %q, %+v", err, s.fw.Has(), s.present())
	}
	// SSH has left a port. That rule goes by itself.
	s.somebody("allow 2200/tcp comment 'simple-panel: SSH'")
	if err := s.keep(); err != nil || s.fw.LetsIn("203.0.113.9", 2200, "tcp") {
		t.Errorf("%v, %q", err, s.fw.Has())
	}
	// The owner has turned it off.
	s.somebody("disable")
	if log, err := s.apply(nil); err != nil || s.fw.On || !strings.Contains(log, "The firewall is off") {
		t.Errorf("%v, %q", err, log)
	}
	if err := s.keep(); err != nil || s.fw.On {
		t.Errorf("%v, on: %v", err, s.fw.On)
	}
}

func TestTheFirewallRefusesWhatMakesNoSense(t *testing.T) {
	s := newFirewall(t)
	three := rule(t, "3000", "tcp", "", "")
	for name, req := range map[string]api.FirewallApply{
		"without the others": {Rules: []api.FirewallRule{three}},
		"twice the same":     {Rules: []api.FirewallRule{three, three}, Others: []string{}},
		"no protocol":        {Rules: []api.FirewallRule{{Port: three.Port}}, Others: []string{}},
		"too many":           {Rules: slices.Repeat([]api.FirewallRule{three}, api.MaxFirewallRules+1), Others: []string{}},
	} {
		if _, err := s.applyFirewall(t.Context(), req, func(string) {}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := os.Remove(filepath.Join(s.root, firewall.Program)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.apply(nil, three); !isConflict(err) || !strings.Contains(err.Error(), "is not installed") {
		t.Errorf("%v", err)
	}
	if now := s.present(); now.Installed {
		t.Errorf("%+v", now)
	}
	if err := s.keep(); err != nil {
		t.Error(err)
	}
}

// Both files say how to get a new one, and not only to run the setup, which stops at them as well.
func TestADamagedRecordSaysWhatToDo(t *testing.T) {
	for _, path := range []string{SetupPath, firewall.Path} {
		s := newFirewall(t)
		s.write(path, "{")
		_, err := s.panelSetup()
		if path == firewall.Path {
			_, err = wantedFirewall(s.firewall(nil))
		}
		if !isReported(err) || !strings.Contains(plain(err), path+" is damaged (unexpected end of JSON input). Move it away and run the setup again: sudo mv "+path+" "+path+".old; sudo simple-panel setup. ") {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// What nobody knows is an error, and nothing goes.
func TestWhatIsNotKnownAboutTheFirewallIsAnError(t *testing.T) {
	for name, spoil := range map[string]func(s *firewallServer){
		"the ports of sshd": func(s *firewallServer) { s.sshd = "" },
		"the socket":        func(s *firewallServer) { s.socket = "" },
		"what is wanted":    func(s *firewallServer) { s.write(firewall.Path, "{") },
		"the file is gone": func(s *firewallServer) {
			if err := os.Remove(filepath.Join(s.root, firewall.Path)); err != nil {
				s.t.Fatal(err)
			}
		},
		"whether it is on": func(s *firewallServer) {
			s.fail["iptables -S ufw-user-input"] = "iptables: Resource temporarily unavailable."
			ufw := s.ufw
			s.ufw = func(args []string) (sysrun.Result, error) {
				if args[0] == "status" {
					return sysrun.Result{Stdout: "WARN: Duplicate profile 'Nginx', using last found\n"}, nil
				}
				return ufw(args)
			}
		},
		"the rules in the kernel": func(s *firewallServer) { s.iptables = func(bool, string) string { return "" } },
	} {
		s := newFirewall(t)
		s.somebody("allow 25/tcp")
		spoil(s)
		if _, err := s.apply([]string{"ufw allow 25/tcp"}, rule(t, "3000", "tcp", "", "")); err == nil {
			t.Errorf("%s: no error", name)
		}
		if !s.fw.LetsIn("203.0.113.9", 25, "tcp") || !s.fw.LetsIn("203.0.113.9", 22, "tcp") {
			t.Errorf("%s: a rule has gone: %q", name, s.fw.Has())
		}
	}
}

func TestThePortOfTheSSHSocketBelongsToTheServer(t *testing.T) {
	s := newFirewall(t)
	s.socket = "ActiveState=active\nListen=0.0.0.0:2222 (Stream)\nListen=[::]:2222 (Stream)\n"
	if _, err := s.apply(nil, rule(t, "2222", "tcp", "192.0.2.0/24", "")); err != nil || !s.fw.LetsIn("203.0.113.9", 2222, "tcp") {
		t.Errorf("%v, %q", err, s.fw.Has())
	}
	if now := s.present(); !slices.ContainsFunc(now.Fixed, func(f api.FixedPort) bool { return f.Port == "2222" && f.Open }) || len(now.Rules) > 0 {
		t.Errorf("%+v", now)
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
		if _, err := s.server.sshPorts(t.Context()); (err != nil) != tt.fails {
			t.Errorf("%s: the ports of the server: %v", name, err)
		}
	}
}
