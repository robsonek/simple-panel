package firewall

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// host has a firewall below a directory.
type host struct {
	*firewalltest.Ufw
	t    *testing.T
	root string
	said []string
	look func() // after each call of ufw
}

func newHost(t *testing.T, rules ...string) *host {
	h := &host{Ufw: firewalltest.New(rules...), t: t, root: t.TempDir(), look: func() {}}
	h.Write(t, h.root)
	return h
}

func (h *host) Run(_ context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	switch c.Path {
	case Program:
		defer func() { h.Write(h.t, h.root); h.look() }()
		out, err := h.Ufw.Run(c.Args)
		if err != nil {
			return sysrun.Result{Stderr: err.Error()}, errors.New("exit status 1")
		}
		return sysrun.Result{Stdout: out}, nil
	case "/usr/sbin/iptables", "/usr/sbin/ip6tables":
		return sysrun.Result{Stdout: h.Iptables(c.Path == "/usr/sbin/ip6tables")}, nil
	}
	return sysrun.Result{}, fmt.Errorf("nobody runs %s", c.Path)
}

func (h *host) server() Server {
	return Server{Root: h.root, Run: h, Say: func(text string) { h.said = append(h.said, text) }, Write: func(path string, data []byte) error {
		path = filepath.Join(h.root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, data, 0o600)
	}}
}

// file is what the server notes.
func (h *host) file() Wanted {
	h.t.Helper()
	want, _, err := h.server().Read()
	if err != nil {
		h.t.Fatal(err)
	}
	return want
}

func rule(t *testing.T, port, from string) api.FirewallRule {
	t.Helper()
	number, proto, _ := strings.Cut(port, "/")
	parsed, err := ident.ParsePort(number)
	if err != nil {
		t.Fatal(err)
	}
	r := api.FirewallRule{Port: parsed, Proto: proto}
	if from != "" {
		network := netip.MustParsePrefix(from)
		r.From = &network
	}
	return r
}

// MariaDB is open for the addresses of the databases. Without any it is open for nobody, whatever the list of the panel says.
func TestDatabasesAreOpenForNobodyElse(t *testing.T) {
	h := newHost(t, "allow 25/tcp")
	s, everybody := h.server(), rule(t, "3306/tcp", "")
	for _, networks := range [][]netip.Prefix{{netip.MustParsePrefix("203.0.113.9/32"), netip.MustParsePrefix("2001:db8::/64")}, {netip.MustParsePrefix("198.51.100.0/24")}, nil} {
		want := h.file()
		want.Rules = []api.FirewallRule{everybody}
		if err := s.OpenDatabases(t.Context(), want, networks, []int{22}); err != nil {
			t.Fatal(err)
		}
		for _, from := range []string{"203.0.113.9", "203.0.113.10", "2001:db8::1", "2001:db9::1", "198.51.100.7"} {
			is := slices.ContainsFunc(networks, func(network netip.Prefix) bool { return network.Contains(netip.MustParseAddr(from)) })
			if h.LetsIn(from, 3306, "tcp") != is {
				t.Errorf("%v: %s gets in: %t", networks, from, !is)
			}
		}
		if state, err := s.Look(t.Context(), h.file(), []int{22}); err != nil || len(state.Missing)+len(state.Own) > 0 || len(state.Others) != 1 || h.file().Due {
			t.Errorf("%v: %+v, %v", networks, state, err)
		}
	}
	if !h.LetsIn("192.0.2.1", 25, "tcp") {
		t.Error("a rule of somebody else is gone")
	}
}

func TestAChangeLeavesOnlyWhatIsWanted(t *testing.T) {
	h := newHost(t, "deny 22/tcp", "allow from 10.0.0.0/8 to any port 22 proto tcp", "allow in on wg0", "limit 443/tcp", "allow 'Nginx Full'", "reject log from 203.0.113.0/24", "allow out 25/tcp", "route allow 28", "default allow incoming")
	h.On, h.Enabled = false, false
	s := h.server()
	if err := s.Change(t.Context(), Wanted{Going: h.others(Wanted{}, []int{22})}, []int{22}); err != nil {
		t.Fatal(err)
	}
	if h.On {
		t.Error("it is on, and nobody has turned it on")
	}
	if err := s.Enable(t.Context(), h.file()); err != nil || !h.On || !h.Enabled {
		t.Errorf("%v, %v, %v", err, h.On, h.Enabled)
	}
	want := []string{"allow tcp 22", "allow tcp 443", "allow tcp 80", "allow udp 443"}
	var got []string
	for _, r := range h.Has() {
		if f := strings.Fields(r); f[6] == "in" && !strings.HasPrefix(r, "route:") {
			got = append(got, strings.Join(f[:3], " "))
		}
	}
	if slices.Sort(got); !slices.Equal(slices.Compact(slices.Clone(got)), want) || len(got) != 2*len(want) {
		t.Errorf("%q", h.Has())
	}
	if text := strings.Join(h.Has(), "\n"); !strings.Contains(text, "allow tcp 25 0.0.0.0/0 any 0.0.0.0/0 out") || !strings.Contains(text, "route:allow any 28") {
		t.Errorf("rules that are not about who reaches the server are gone: %s", text)
	}
	if h.LetsIn("192.0.2.7", 3000, "tcp") || !h.LetsIn("203.0.113.9", 22, "tcp") || !h.LetsIn("2001:db8::1", 443, "udp") {
		t.Errorf("%q", h.Has())
	}
	for _, name := range []string{"ufw allow from 10.0.0.0/8 to any port 22 proto tcp", "ufw allow in on wg0", "ufw allow 'Nginx Full'", "ufw reject log from 203.0.113.0/24"} {
		if n := strings.Count(strings.Join(h.said, "\n"), "Removing a rule of the firewall: "+name); n != 1 {
			t.Errorf("%q is named %d times in %q", name, n, h.said)
		}
	}
}

// The regular look only adds. Somebody may have closed a port over SSH, or opened one in an emergency.
func TestTheRegularLookTakesNothingAway(t *testing.T) {
	h := newHost(t)
	s := h.server()
	want := Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", ""), rule(t, "3001/tcp", "192.0.2.0/24")}}
	if err := s.Change(t.Context(), want, []int{22}); err != nil {
		t.Fatal(err)
	}
	h.Do("deny 22/tcp")
	h.Do("limit 3000/tcp")
	h.Do("allow from 198.51.100.9")
	h.Do("delete allow from 192.0.2.0/24 to any port 3001 proto tcp")
	h.Do("delete allow 443/udp")
	h.Write(t, h.root)
	if err := s.Keep(t.Context(), h.file(), []int{22, 2222}); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(h.Has(), "\n")
	for _, there := range []string{"deny tcp 22 ", "limit tcp 3000 ", "allow any any 0.0.0.0/0 any 198.51.100.9 in", "allow tcp 2222 ", "allow tcp 3001 0.0.0.0/0 any 192.0.2.0/24 in # simple-panel rule", "allow udp 443 "} {
		if !strings.Contains(text, there) {
			t.Errorf("no %q in\n%s", there, text)
		}
	}
	if strings.Contains(text, "allow tcp 22 ") {
		t.Errorf("a rule that somebody has made on purpose is replaced:\n%s", text)
	}
	// A change of the panel names them. If there is another one by then, nothing is done.
	was := h.Has()
	next := h.file()
	next.Going = []string{"ufw deny 22/tcp", "ufw limit 3000/tcp"}
	unnamed := (*UnnamedError)(nil)
	if err := s.Change(t.Context(), next, []int{2222}); !errors.As(err, &unnamed) || !slices.Equal(unnamed.Rules, []string{"ufw allow from 198.51.100.9"}) || !slices.Equal(h.Has(), was) || h.file().Due {
		t.Errorf("%v, %q", err, h.Has())
	}
	next.Going = append(next.Going, "ufw allow from 198.51.100.9")
	if err := s.Change(t.Context(), next, []int{2222}); err != nil || h.LetsIn("192.0.2.7", 22, "tcp") || !h.LetsIn("192.0.2.7", 2222, "tcp") || h.LetsIn("198.51.100.9", 25, "tcp") || h.file().Due || len(h.file().Going) > 0 {
		t.Errorf("%v, %q", err, h.Has())
	}
}

// Somebody makes a rule by hand that the panel has already. ufw has only one for these connections, so it takes the place of that one.
func TestARuleByHandInPlaceOfOneOfThePanel(t *testing.T) {
	h := newHost(t)
	s, ssh := h.server(), []int{22, 2222}
	if err := s.Change(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", ""), rule(t, "3001/tcp", "")}}, ssh); err != nil {
		t.Fatal(err)
	}
	was := h.Has()
	for _, args := range []string{"allow 22/tcp", "allow 3000/tcp", "allow log 80/tcp comment 'mine'", "limit 2222/tcp", "limit 3001/tcp", "allow 8080/tcp"} {
		h.Do(args)
	}
	h.Write(t, h.root)
	look := func() State {
		t.Helper()
		state, err := s.Look(t.Context(), h.file(), ssh)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	others := []api.FirewallOther{{Text: "ufw limit 2222/tcp", Closes: true}, {Text: "ufw limit 3001/tcp", Closes: true}, {Text: "ufw allow 8080/tcp"}}
	for _, when := range []string{"before", "after a look"} {
		if state := look(); len(state.Missing) > 0 || len(state.Own) != 2 || !slices.Equal(state.Others, others) {
			t.Errorf("%s: %+v", when, state)
		}
		h.said = nil
		if err := s.Keep(t.Context(), h.file(), ssh); err != nil || len(h.said) > 0 {
			t.Errorf("%s: %v, %q", when, err, h.said)
		}
	}
	text := strings.Join(h.Has(), "\n")
	for _, there := range []string{"allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in # simple-panel: SSH", "allow tcp 80 0.0.0.0/0 any 0.0.0.0/0 in # simple-panel: websites", "allow tcp 3000 0.0.0.0/0 any 0.0.0.0/0 in # simple-panel rule", "limit tcp 2222 ", "limit tcp 3001 "} {
		if !strings.Contains(text, there) {
			t.Errorf("no %q in\n%s", there, text)
		}
	}
	next := h.file()
	next.Going = []string{"ufw limit 2222/tcp", "ufw limit 3001/tcp"}
	h.Do("delete allow 8080/tcp")
	h.Do("allow 443/tcp") // since the question, and nothing goes by that
	h.Write(t, h.root)
	if err := s.Change(t.Context(), next, ssh); err != nil || !slices.Equal(slices.Sorted(slices.Values(h.Has())), slices.Sorted(slices.Values(was))) {
		t.Errorf("%v, %q", err, h.Has())
	}
}

// Somebody has taken away the half of a rule for one kind of address, and closed or limited the other one. ufw would open both again.
func TestTheLookLeavesHalvesOfRulesAlone(t *testing.T) {
	for _, action := range []string{"deny", "limit"} {
		for _, halves := range [][]string{{"0.0.0.0/0", "::/0"}, {"::/0", "0.0.0.0/0"}} {
			h := newHost(t)
			s, ssh := h.server(), []int{22}
			if err := s.Change(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}}, ssh); err != nil {
				t.Fatal(err)
			}
			h.Do("delete allow proto tcp from " + halves[0] + " to any port 3000")
			h.Do(action + " proto tcp from " + halves[1] + " to any port 3000")
			h.Do("delete allow 443/udp")
			h.Write(t, h.root)
			was := h.closing()
			if err := s.Keep(t.Context(), h.file(), ssh); err != nil || len(was) != 1 || !slices.Equal(h.closing(), was) || h.LetsIn("192.0.2.7", 3000, "tcp") && halves[0] == "0.0.0.0/0" || !h.LetsIn("192.0.2.7", 443, "udp") {
				t.Errorf("%s %q: %v, %q", action, halves, err, h.Has())
			}
			if others := h.others(h.file(), ssh); len(others) != 1 || others[0] != "ufw "+action+" 3000/tcp" {
				t.Errorf("%s %q: the page names %q", action, halves, others)
			}
		}
	}
}

// Without rules for IPv6, a list with only such addresses lets in nobody.
func TestAListForSSHThatLetsInNobody(t *testing.T) {
	h := newHost(t)
	h.NoIPv6 = true
	h.Write(t, h.root)
	s := h.server()
	if err := s.Clean(t.Context(), Wanted{}, []int{22}); err != nil {
		t.Fatal(err)
	}
	was, file := h.Has(), h.file()
	want := Wanted{SSH: []netip.Prefix{netip.MustParsePrefix("2001:db8::/64")}}
	for name, bring := range map[string]func() error{
		"change": func() error { return s.Change(t.Context(), want, []int{22}) },
		"keep":   func() error { return s.Keep(t.Context(), want, []int{22}) },
		"setup":  func() error { return s.Clean(t.Context(), want, []int{22}) },
	} {
		if err := bring(); err == nil || !strings.Contains(err.Error(), "IPV6=yes") || !slices.Equal(h.Has(), was) || !reflect.DeepEqual(h.file(), file) {
			t.Errorf("%s: %v, %q, %+v", name, err, h.Has(), h.file())
		}
	}
	want.SSH = append(want.SSH, netip.MustParsePrefix("192.0.2.7/32"))
	if err := s.Change(t.Context(), want, []int{22}); err != nil || !h.LetsIn("192.0.2.7", 22, "tcp") || h.LetsIn("192.0.2.8", 22, "tcp") {
		t.Errorf("%v, %q", err, h.Has())
	}
}

// ufw takes the new policy into its files, and cannot load it because another ufw runs. Nothing in the files tells the next run that the
// kernel still lets in everybody.
func TestAReloadThatFailsIsRepeated(t *testing.T) {
	h := newHost(t, "default allow incoming")
	s, ssh := h.server(), []int{22}
	h.Disturb = func(args []string) error {
		if args[0] == "reload" {
			return errors.New("ERROR: busy")
		}
		return nil
	}
	if err := s.Change(t.Context(), Wanted{}, ssh); err == nil || !h.LetsIn("192.0.2.7", 5432, "tcp") {
		t.Fatalf("%v, and the kernel has the policy already: the test shows nothing", err)
	}
	if err := s.Keep(t.Context(), h.file(), ssh); err == nil {
		t.Error("the next run takes it for done")
	}
	// The program is ended right after ufw has the policy in its files.
	h.Disturb = nil
	h.Do("default allow incoming")
	h.Load()
	h.Write(t, h.root)
	func() {
		defer func() { _ = recover() }()
		h.look = func() {
			if h.Policy == "DROP" {
				panic(killed{})
			}
		}
		_ = s.Clean(t.Context(), h.file(), ssh)
	}()
	if h.look = func() {}; !h.LetsIn("192.0.2.7", 5432, "tcp") {
		t.Fatal("the kernel has the policy already: the test shows nothing")
	}
	if err := s.Keep(t.Context(), h.file(), ssh); err != nil || h.LetsIn("192.0.2.7", 5432, "tcp") || !h.LetsIn("192.0.2.7", 22, "tcp") || h.file().Loading || h.file().Due {
		t.Errorf("%v, %+v, %q", err, h.file(), h.Has())
	}
}

// What nobody knows is never none, so nothing goes then.
func TestWithoutKnowingNothingGoes(t *testing.T) {
	for name, tt := range map[string]struct {
		break_ func(h *host)
		ssh    []int
	}{
		"a rule cannot be read": {func(h *host) {
			h.look = func() {
				if err := os.WriteFile(filepath.Join(h.root, "/etc/ufw/user6.rules"), []byte("### tuple ### what\n"), 0o600); err != nil {
					h.t.Fatal(err)
				}
			}
			h.look()
		}, []int{22}},
		"the kernel does not take what is wanted": {func(h *host) { h.Refuses = "allow tcp 3000" }, []int{22}},
	} {
		h := newHost(t, "allow from 198.51.100.9", "allow 25/tcp")
		tt.break_(h)
		err := h.server().Change(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}, Going: []string{"ufw allow from 198.51.100.9", "ufw allow 25/tcp"}}, tt.ssh)
		if text := strings.Join(h.Has(), "\n"); err == nil || !strings.Contains(text, "198.51.100.9") || !strings.Contains(text, "allow tcp 25") {
			t.Errorf("%s: %v\n%s", name, err, text)
		}
	}
	// The ports of sshd are not known: its rules stay.
	h := newHost(t)
	if err := h.server().Clean(t.Context(), Wanted{}, []int{22}); err != nil {
		t.Fatal(err)
	}
	if err := h.server().Keep(t.Context(), Wanted{}, nil); err != nil || !h.LetsIn("192.0.2.7", 22, "tcp") {
		t.Errorf("%v, %q", err, h.Has())
	}
	// Also if a run was cut off that was to delete something, such as the only way to a second SSH server. It goes once they are known.
	h = newHost(t, "allow 2300/tcp", "deny 25/tcp")
	want := Wanted{Due: true, Going: []string{"ufw allow 2300/tcp", "ufw deny 25/tcp"}}
	if err := h.server().save(want); err != nil {
		t.Fatal(err)
	}
	if err := h.server().Keep(t.Context(), want, nil); err != nil || !h.LetsIn("192.0.2.7", 2300, "tcp") || !h.file().Due || len(h.file().Going) != 2 {
		t.Errorf("%v, %q, %+v", err, h.Has(), h.file())
	}
	if err := h.server().Keep(t.Context(), h.file(), []int{22}); err != nil || h.LetsIn("192.0.2.7", 2300, "tcp") || !h.LetsIn("192.0.2.7", 22, "tcp") || h.file().Due {
		t.Errorf("%v, %q, %+v", err, h.Has(), h.file())
	}
}

// Something else can take rules out of the kernel between two deletions. Each one waits until the kernel has again what is wanted.
func TestTheKernelIsAskedBeforeEachDeletion(t *testing.T) {
	h := newHost(t, "allow 25/tcp", "allow 26/tcp", "allow 27/tcp")
	deletions := 0
	h.Disturb = func(args []string) error {
		if args[0] == "delete" {
			if deletions++; !h.LetsIn("192.0.2.7", 3000, "tcp") {
				t.Errorf("deletion %d begins without a rule that is wanted", deletions)
			}
		}
		return nil
	}
	h.look = func() {
		if deletions > 0 && deletions < 3 {
			h.Forget("allow tcp 3000")
		}
	}
	want := Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}, Going: []string{"ufw allow 25/tcp", "ufw allow 26/tcp", "ufw allow 27/tcp"}}
	if err := h.server().Change(t.Context(), want, []int{22}); err == nil {
		t.Error("the kernel loses the rule each time, also after all are loaded again")
	}
	if deletions != 1 || !h.file().Due {
		t.Errorf("%d deletions, %+v", deletions, h.file())
	}
	h.look = func() {}
	if err := h.server().Keep(t.Context(), h.file(), []int{22}); err != nil || deletions < 3 || !h.LetsIn("192.0.2.7", 3000, "tcp") || h.LetsIn("192.0.2.7", 27, "tcp") {
		t.Errorf("%v, %d deletions, %q", err, deletions, h.Has())
	}
}

type killed struct{}

// Whatever was there before, after a change that is done the kernel has exactly what is wanted. At every moment whoever is wanted before and
// after gets in. After a failure or a cut nobody who is wanted is out, and the next run ends right.
func TestRandomChangesEndWithWhatIsWanted(t *testing.T) {
	addresses := []string{"192.0.2.7", "192.0.2.200", "198.51.100.9", "10.0.0.1", "2001:db8::1", "2001:db9::1"}
	ports := []string{"22/tcp", "2222/tcp", "80/tcp", "443/tcp", "443/udp", "3000/tcp", "3000/udp", "3001/tcp", "25/tcp"}
	cards := []string{"eth0", "wg0", "eth9"}
	randomtest.Each(t, 400, 80, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 1761))
		one := func(all ...string) string { return all[random.IntN(len(all))] }
		some := func(all ...string) (few []string) {
			for _, text := range all {
				if random.IntN(3) == 0 {
					few = append(few, text)
				}
			}
			return few
		}
		noIPv6 := random.IntN(6) == 0
		type wish struct {
			Wanted
			ssh []int
		}
		wishes := func() (w wish) {
			w.ssh = [][]int{{22}, {22}, {2222}, {22, 2222}}[random.IntN(4)]
			if random.IntN(2) == 0 {
				for _, network := range some("192.0.2.0/24", "198.51.100.9/32", "2001:db8::/32") {
					w.SSH = append(w.SSH, netip.MustParsePrefix(network))
				}
				if noIPv6 && len(w.SSH) == 1 && w.SSH[0].Addr().Is6() { // see TestAListForSSHThatLetsInNobody
					w.SSH = nil
				}
			}
			for _, port := range some("3000/tcp", "3000/udp", "3001/tcp", "2222/tcp", "443/udp") {
				from := one("", "", "192.0.2.0/24", "192.0.2.7/32", "2001:db8::/32")
				r := rule(t, port, from)
				r.Note = one("", "Monitoring", "it's \"mine\"")
				w.Rules = append(w.Rules, r)
			}
			return w
		}
		// Who is to get in, worked out without the program.
		isWanted := func(w wish, address, port string) bool {
			from := netip.MustParseAddr(address)
			in := func(networks []netip.Prefix) bool {
				return len(networks) == 0 || slices.ContainsFunc(networks, func(n netip.Prefix) bool { return n.Contains(from) })
			}
			number, _, _ := strings.Cut(port, "/")
			switch {
			case strings.HasSuffix(port, "/tcp") && slices.Contains(w.ssh, map[string]int{"22": 22, "2222": 2222}[number]):
				return in(w.SSH)
			case number == "80" || number == "443":
				return true
			}
			return slices.ContainsFunc(w.Rules, func(r api.FirewallRule) bool {
				return r.Port.String()+"/"+r.Proto == port && (r.From == nil || r.From.Contains(from))
			})
		}
		h := newHost(t)
		h.NoIPv6 = noIPv6
		if random.IntN(4) == 0 {
			h.Policy = "ACCEPT"
			h.Load()
		}
		h.Write(t, h.root)
		strangers := func() {
			for range random.IntN(5) {
				h.Do(one("allow", "allow", "limit", "deny", "reject log") + " " + one("22/tcp", "3000/tcp", "from 192.0.2.0/24 to any port 22 proto tcp", "2000:4000/tcp", "3000", "OpenSSH", "'Nginx Full'", "80/tcp comment 'mine'", "443",
					"from 10.0.0.0/8", "in on wg0", "in on eth0 to any port 22", "from 192.0.2.7", "to 203.0.113.5 port 22 proto tcp", "from any port 53 to any port 3000 proto udp", "out 25/tcp", "from 2001:db8::/32 to any port 3001 proto tcp"))
			}
			if random.IntN(6) == 0 {
				h.Do("route allow 28")
			}
			// What is about a rule of the panel itself: in its place, for one kind of address, or taken away.
			for range random.IntN(4) {
				r := one("3000/tcp", "3001/tcp", "3000/udp", "443/udp", "22/tcp", "2222/tcp")
				port, proto, _ := strings.Cut(r, "/")
				half := "proto " + proto + " from " + one("0.0.0.0/0", "::/0") + " to any port " + port
				_, _ = h.Ufw.Run(strings.Fields(one("allow "+r, "allow "+r, "limit "+r, "delete allow "+r, "deny "+half, "limit "+half, "allow "+half, "delete allow "+half, "delete allow "+half)))
			}
			if random.IntN(8) == 0 {
				h.Do("default allow incoming")
			}
			h.Write(t, h.root)
		}
		say := func(what string, w wish) {
			t.Helper()
			t.Errorf("%s\nwanted %+v\nfiles %q\nkernel:\n%s%s\non %v, %+v", what, w, h.Has(), h.Iptables(false), h.Iptables(true), h.On, h.file())
		}
		isRight := func(w wish) {
			t.Helper()
			if !h.Agrees() {
				say("the kernel has something else than the files", w)
			}
			if !h.On {
				return
			}
			for _, address := range addresses {
				for _, port := range ports {
					for _, card := range cards {
						number, proto := 0, ""
						if _, err := fmt.Sscanf(strings.Replace(port, "/", " ", 1), "%d %s", &number, &proto); err != nil {
							t.Fatal(err)
						}
						want := isWanted(w, address, port) && !(h.NoIPv6 && strings.Contains(address, ":"))
						if in := h.Connects(address, card, number, proto); in != want {
							say(fmt.Sprintf("%s over %s gets in at %s: %v", address, card, port, in), w)
							return
						}
					}
				}
			}
		}

		strangers()
		now := wishes()
		now.Going = h.others(now.Wanted, now.ssh)
		if err := h.server().Change(t.Context(), now.Wanted, now.ssh); err != nil {
			t.Fatal(err)
		}
		if isRight(now); t.Failed() {
			return
		}
		lost := false // the kernel may lack a rule of somebody else, since the last change
		for range 1 + random.IntN(4) {
			strangers()
			// The page asks about what is so with the present list. The regular look and the setup have the same list as before.
			next, does := wishes(), one("change", "change", "look", "setup")
			if does != "change" {
				next = now
			}
			next.Wanted.Going = h.others(h.file(), next.ssh)
			kept := h.closing()
			ssh := next.ssh
			if random.IntN(6) == 0 { // nobody knows the ports of SSH, for example because systemd listens for it
				ssh = nil
			}
			// Whoever is wanted before and afterwards, and is not kept out by a stranger's rule right now.
			type visit struct{ address, port, card string }
			var stays []visit
			connects := func(v visit) bool {
				number, proto := 0, ""
				_, _ = fmt.Sscanf(strings.Replace(v.port, "/", " ", 1), "%d %s", &number, &proto)
				return h.Connects(v.address, v.card, number, proto)
			}
			for _, address := range addresses {
				for _, port := range ports {
					for _, card := range cards {
						if v := (visit{address, port, card}); isWanted(now, address, port) && isWanted(next, address, port) && connects(v) {
							stays = append(stays, v)
						}
					}
				}
			}
			h.look = func() {
				for _, v := range stays {
					if !connects(v) {
						say(fmt.Sprintf("%v does not get in for a moment, and is wanted before and afterwards", v), next)
						stays = nil
					}
				}
			}
			calls := random.IntN(8)
			switch random.IntN(6) {
			case 0: // ufw is busy a few times
				h.Disturb = func([]string) error {
					if calls--; calls < 0 && calls > -3 {
						return errors.New("ERROR: busy")
					}
					return nil
				}
			case 1: // the program is killed, before ufw begins or in its middle
				h.Disturb = func([]string) error {
					if calls--; calls == 0 {
						h.Halfway = random.IntN(2) == 0
						if !h.Halfway {
							panic(killed{})
						}
					} else if calls < 0 {
						panic(killed{})
					}
					return nil
				}
			case 2:
				h.Refuses = one("allow tcp 3000", "allow tcp 22", "192.0.2.0/24", "2001:db8::/32")
			case 3:
				h.Forget(one("allow tcp 3000", "allow tcp 443", "allow", "# simple-panel"))
				lost = true
				stays = slices.DeleteFunc(stays, func(v visit) bool { return !connects(v) })
			case 4:
				h.Keeps = one("tcp", "udp", "any")
			}
			was := h.On
			err := func() (err error) {
				defer func() {
					if v := recover(); v != nil {
						if _, is := v.(killed); !is {
							panic(v)
						}
						err = errors.New("killed")
						h.Write(t, h.root)
					}
				}()
				switch does {
				case "look":
					return h.server().Keep(t.Context(), h.file(), ssh)
				case "setup":
					return h.server().Clean(t.Context(), h.file(), ssh)
				}
				return h.server().Change(t.Context(), next.Wanted, ssh)
			}()
			if h.Disturb, h.Halfway, h.Refuses, h.Keeps = nil, false, "", ""; err == nil && h.On != was {
				say("the firewall is turned on or off", next)
			}
			if ssh == nil && errors.As(err, new(*UnnamedError)) {
				h.look = func() {}
				continue // one in place of the rule for SSH, and nothing is changed
			}
			if ssh != nil && err != nil && random.IntN(3) == 0 { // the next run does not know them
				kept, ssh = h.closing(), nil
				_ = h.server().Keep(t.Context(), h.file(), nil)
			}
			if left := h.closing(); ssh == nil && !slices.Equal(left, kept) {
				say(fmt.Sprintf("without the ports of SSH, a run leaves %q of %q", left, kept), next)
			}
			if err != nil || ssh == nil {
				if err := h.server().Keep(t.Context(), h.file(), next.ssh); err != nil {
					say("the next run fails: "+err.Error(), next)
				}
				if h.On != was {
					say("the next run leaves the firewall on or off, and it was not", next)
				}
			}
			h.look = func() {}
			if does == "look" { // it takes nothing away, and nobody gets in whom a rule by hand keeps out
				// It does not ask whether the kernel has the rules of somebody else.
				if left := h.closing(); !slices.Equal(left, kept) || !lost && !h.Agrees() || h.file().Loading {
					say(fmt.Sprintf("the look leaves %q of %q", left, kept), next)
					return
				}
				continue
			}
			if isRight(next); h.file().Due || h.file().Loading {
				say("it is not noted as done", next)
			}
			if t.Failed() {
				t.Logf("the %s: %v", does, err)
				return
			}
			now, lost = next, false
		}
	})
}

// closing are the rules of somebody else that are no plain allow.
func (h *host) closing() (rules []string) {
	for _, r := range h.Has() {
		if !strings.HasPrefix(r, "allow") && !strings.HasPrefix(r, "route") && !strings.Contains(r, "# simple-panel") {
			rules = append(rules, r)
		}
	}
	return rules
}

// others are the names of all rules that are not the panel's, as the page has them.
func (h *host) others(want Wanted, ssh []int) (names []string) {
	h.t.Helper()
	state, err := h.server().Look(h.t.Context(), want, ssh)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, other := range state.Others {
		names = append(names, other.Text)
	}
	return names
}
