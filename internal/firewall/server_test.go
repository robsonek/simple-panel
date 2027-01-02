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

	loading bool     // another ufw has loaded the rules for IPv4, and not yet those for IPv6
	loadsAt int      // at which question to the kernel it begins with that
	asked   []string // what ufw was told
}

func newHost(t *testing.T, rules ...string) *host {
	h := &host{Ufw: firewalltest.New(rules...), t: t, root: t.TempDir(), look: func() {}}
	h.Write(t, h.root)
	return h
}

func (h *host) Run(_ context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	switch c.Path {
	case Program:
		h.loading = false // it waits for the other one
		h.asked = append(h.asked, strings.Join(c.Args, " "))
		defer func() { h.Write(h.t, h.root); h.look() }()
		out, err := h.Ufw.Run(c.Args)
		if err != nil {
			return sysrun.Result{Stderr: err.Error()}, errors.New("exit status 1")
		}
		return sysrun.Result{Stdout: out}, nil
	case "/usr/sbin/iptables", "/usr/sbin/ip6tables":
		if h.loadsAt--; h.loadsAt == 0 {
			h.loading = true
		}
		if h.loading && c.Args[1] == "INPUT" {
			return sysrun.Result{Stdout: "-P INPUT ACCEPT\n"}, nil
		}
		if !h.HasChain(c.Args[1]) || h.loading && c.Args[1] == "ufw6-user-input" {
			return sysrun.Result{Stderr: firewalltest.NoChain}, errors.New("exit status 1")
		}
		return sysrun.Result{Stdout: h.Iptables(c.Path == "/usr/sbin/ip6tables", c.Args[1])}, nil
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

// MariaDB is open for the addresses of the databases. Without any it is open for nobody, whatever the list of the panel says, and rules
// about other ports stay, also those by hand about a port of the panel.
func TestDatabasesAreOpenForNobodyElse(t *testing.T) {
	h := newHost(t, "allow 25/tcp", "limit 22/tcp", "deny 80/tcp", "deny from 192.0.2.66")
	s, others := h.server(), h.Has()
	if err := s.save(Wanted{Rules: []api.FirewallRule{rule(t, "3306/tcp", "")}}); err != nil {
		t.Fatal(err)
	}
	for _, networks := range [][]netip.Prefix{{netip.MustParsePrefix("203.0.113.9/32"), netip.MustParsePrefix("2001:db8::/64")}, {netip.MustParsePrefix("198.51.100.0/24")}, nil} {
		if err := s.OpenDatabases(t.Context(), networks, nil, []int{22}); err != nil {
			t.Fatal(err)
		}
		for _, from := range []string{"203.0.113.9", "203.0.113.10", "2001:db8::1", "2001:db9::1", "198.51.100.7"} {
			is := slices.ContainsFunc(networks, func(network netip.Prefix) bool { return network.Contains(netip.MustParseAddr(from)) })
			if h.LetsIn(from, 3306, "tcp") != is {
				t.Errorf("%v: %s gets in: %t", networks, from, !is)
			}
		}
		if on, open, err := s.LetsIntoDatabases(t.Context(), 3306, networks); err != nil || !on || !open {
			t.Errorf("%v: %t, %t, %v", networks, on, open, err)
		}
		if has, err := s.HasDatabases(); err != nil || has != (networks != nil) {
			t.Errorf("%v: a rule is there: %t, %v", networks, has, err)
		}
	}
	if has := h.Has(); !slices.Equal(has, others) {
		t.Errorf("%q, and before %q", has, others)
	}
}

// Each PostgreSQL has a port and addresses of its own, beside MariaDB. A rule of the list about such a port opens nothing while it is open
// to somebody, and is there again afterwards.
func TestEachPostgresIsOpenForItsOwnAddresses(t *testing.T) {
	h := newHost(t, "allow 25/tcp")
	s := h.server()
	if err := s.save(Wanted{Rules: []api.FirewallRule{rule(t, "20001/tcp", "")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Keep(t.Context(), []int{22}); err != nil || !h.LetsIn("192.0.2.1", 20001, "tcp") {
		t.Fatal(err)
	}
	one, two := []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32")}, []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
	for _, tt := range []struct {
		mariadb  []netip.Prefix
		postgres map[int][]netip.Prefix
	}{{nil, map[int][]netip.Prefix{20001: one, 20002: two}}, {two, map[int][]netip.Prefix{20001: two}}, {one, map[int][]netip.Prefix{20001: nil}}, {nil, nil}} {
		if err := s.OpenDatabases(t.Context(), tt.mariadb, tt.postgres, []int{22}); err != nil {
			t.Fatal(err)
		}
		if h.LetsIn("192.0.2.1", 20001, "tcp") && len(tt.postgres[20001]) > 0 { // before anybody looks at the whole firewall again
			t.Errorf("%+v: the rule of the list lets in everybody", tt)
		}
		if err := s.Keep(t.Context(), []int{22}); err != nil {
			t.Fatal(err)
		}
		for port, networks := range map[int][]netip.Prefix{3306: tt.mariadb, 20001: tt.postgres[20001], 20002: tt.postgres[20002]} {
			for _, from := range []string{"203.0.113.9", "198.51.100.7", "192.0.2.1"} {
				want := slices.ContainsFunc(networks, func(network netip.Prefix) bool { return network.Contains(netip.MustParseAddr(from)) })
				want = want || port == 20001 && len(networks) == 0 // the rule of the list
				if h.LetsIn(from, port, "tcp") != want {
					t.Errorf("%+v: %s gets in at %d: %t", tt, from, port, !want)
				}
			}
			if on, open, err := s.LetsIntoDatabases(t.Context(), port, networks); len(networks) > 0 && (err != nil || !on || !open) {
				t.Errorf("%+v: %d: %t, %t, %v", tt, port, on, open, err)
			}
		}
		if has, err := s.HasDatabases(); err != nil || has != (len(tt.mariadb)+len(tt.postgres[20001]) > 0) {
			t.Errorf("%+v: a rule is there: %t, %v", tt, has, err)
		}
	}
}

// Two databases that are open for one half of the internet each are open to everybody. The file must not say that: nobody could read it again,
// and nothing about the firewall would work until root has repaired it.
func TestAFileThatNobodyCouldReadIsNotWritten(t *testing.T) {
	h := newHost(t)
	s := h.server()
	office := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	if err := errors.Join(s.save(Wanted{SSH: office}), s.OpenDatabases(t.Context(), office, nil, []int{22})); err != nil {
		t.Fatal(err)
	}
	was := h.file()
	if err := s.OpenDatabases(t.Context(), []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}, nil, []int{22}); !errors.Is(err, ident.ErrEverybody) {
		t.Errorf("everybody: %v", err)
	}
	if now := h.file(); !reflect.DeepEqual(now, was) || h.LetsIn("203.0.113.9", 3306, "tcp") {
		t.Errorf("%+v, and before %+v", now, was)
	}
	if err := s.OpenDatabases(t.Context(), nil, nil, []int{22}); err != nil || h.LetsIn("192.0.2.7", 3306, "tcp") {
		t.Errorf("to close it afterwards: %v", err)
	}
}

// The page says that somebody gets in only if that is certain.
func TestWhetherTheFirewallLetsIntoDatabases(t *testing.T) {
	for by, tt := range map[string]struct{ on, open, unsure bool }{
		"":                          {on: true, open: true},
		"deny 25/tcp":               {on: true, open: true},
		"deny from 198.51.100.0/24": {on: true, open: true},
		"deny 3306/udp":             {on: true, open: true},
		"limit 22/tcp":              {on: true, open: true},
		"no IPv6":                   {on: true, unsure: true},
		"deny 3306/tcp":             {on: true, unsure: true},
		"deny 3000:4000/tcp":        {on: true, unsure: true},
		"deny from 203.0.113.9 to any port 3306 proto tcp":         {on: true, unsure: true},
		"limit from 203.0.113.9 to any port 3306 proto tcp":        {on: true, unsure: true},
		"reject from 203.0.113.0/24":                               {on: true, unsure: true},
		"delete allow from 203.0.113.9 to any port 3306 proto tcp": {on: true},
		"default allow incoming":                                   {},
		"disable":                                                  {},
		"lost":                                                     {on: true},
		"left at 3306":                                             {on: true, unsure: true},
		"allow 3306":                                               {on: true, unsure: true},
		"allow 3306/udp":                                           {on: true, open: true},
		"allow from 203.0.113.0/24 to any port 3306 proto tcp": {on: true, unsure: true},
		"allow from 10.0.0.0/8":                                {on: true, unsure: true},
		"allow 3000:4000/tcp":                                  {on: true, unsure: true},
		"allow 'Nginx Full'":                                   {on: true, open: true},
		"allow 8000:9000/tcp":                                  {on: true, open: true},
		"allow from 203.0.113.9":                               {on: true, open: true},
		"left at 25":                                           {on: true, open: true},
	} {
		h, networks := newHost(t), []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32")}
		s := h.server()
		if err := s.save(Wanted{}); err != nil {
			t.Fatal(err)
		}
		if err := s.OpenDatabases(t.Context(), networks, nil, []int{22}); err != nil {
			t.Fatal(err)
		}
		if by == "no IPv6" {
			h.NoIPv6 = true
			networks = append(networks, netip.MustParsePrefix("2001:db8::/64"))
		} else if by == "lost" {
			h.Forget("allow tcp 3306")
		} else if port, is := strings.CutPrefix(by, "left at "); is { // the kernel does not give it back
			h.Keeps = "allow tcp " + port
			h.Do("allow from 198.51.100.7 to any port " + port + " proto tcp")
			h.Do("delete allow from 198.51.100.7 to any port " + port + " proto tcp")
		} else if by != "" {
			h.Do(by)
		}
		h.Write(t, h.root)
		if strings.Contains(by, "from 203.0.113.9 to") && !strings.HasPrefix(by, "delete") { // one by hand about the same connections stays
			if err := s.OpenDatabases(t.Context(), networks, nil, []int{22}); err != nil {
				t.Errorf("%q: %v", by, err)
			}
		}
		if on, open, err := s.LetsIntoDatabases(t.Context(), 3306, networks); on != tt.on || open != tt.open || (err != nil) != tt.unsure {
			t.Errorf("%q: on %t, open %t, %v", by, on, open, err)
		} else if errors.Is(err, ErrNoIPv6) != (by == "no IPv6") {
			t.Errorf("%q: %v", by, err)
		}
	}
}

func TestAChangeLeavesOnlyWhatIsWanted(t *testing.T) {
	h := newHost(t, "deny 22/tcp", "allow from 10.0.0.0/8 to any port 22 proto tcp", "allow in on wg0", "limit 443/tcp", "allow 'Nginx Full'", "reject log from 203.0.113.0/24", "allow out 25/tcp", "route allow 28", "default allow incoming")
	h.On, h.Enabled = false, false
	s := h.server()
	if err := s.Change(t.Context(), Wanted{}, h.others(Wanted{}, []int{22}), []int{22}); err != nil {
		t.Fatal(err)
	}
	if h.On {
		t.Error("it is on, and nobody has turned it on")
	}
	if err := s.Enable(t.Context(), h.file(), []int{22}); err != nil || !h.On || !h.Enabled {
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

// The regular look leaves what somebody else has made: he may have closed a port over SSH, or opened one in an emergency.
func TestTheRegularLookLeavesRulesOfOthers(t *testing.T) {
	h := newHost(t)
	s := h.server()
	want := Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", ""), rule(t, "3001/tcp", "192.0.2.0/24")}}
	if err := s.Change(t.Context(), want, nil, []int{22}); err != nil {
		t.Fatal(err)
	}
	h.Do("deny 22/tcp")
	h.Do("limit 3000/tcp")
	h.Do("allow from 198.51.100.9")
	h.Do("delete allow from 192.0.2.0/24 to any port 3001 proto tcp")
	h.Do("delete allow 443/udp")
	h.Write(t, h.root)
	if err := s.Keep(t.Context(), []int{22, 2222}); err != nil {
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
	going := []string{"ufw deny 22/tcp", "ufw limit 3000/tcp"}
	unnamed := (*UnnamedError)(nil)
	if err := s.Change(t.Context(), Wanted{}, going, []int{2222}); !errors.As(err, &unnamed) || !slices.Equal(unnamed.Rules, []string{"ufw allow from 198.51.100.9"}) || !slices.Equal(h.Has(), was) || !reflect.DeepEqual(h.file(), next) {
		t.Errorf("%v, %q", err, h.Has())
	}
	if err := s.Change(t.Context(), next, append(going, "ufw allow from 198.51.100.9"), []int{2222}); err != nil || h.LetsIn("192.0.2.7", 22, "tcp") || !h.LetsIn("192.0.2.7", 2222, "tcp") || h.LetsIn("198.51.100.9", 25, "tcp") {
		t.Errorf("%v, %q", err, h.Has())
	}
}

// Somebody makes a rule by hand that the panel has already. ufw has only one for these connections, so it takes the place of that one.
func TestARuleByHandInPlaceOfOneOfThePanel(t *testing.T) {
	h := newHost(t)
	s, ssh := h.server(), []int{22, 2222}
	if err := s.Change(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", ""), rule(t, "3001/tcp", "")}}, nil, ssh); err != nil {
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
		if err := s.Keep(t.Context(), ssh); err != nil || len(h.said) > 0 {
			t.Errorf("%s: %v, %q", when, err, h.said)
		}
	}
	text := strings.Join(h.Has(), "\n")
	for _, there := range []string{"allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in # simple-panel: SSH", "allow tcp 80 0.0.0.0/0 any 0.0.0.0/0 in # simple-panel: websites", "allow tcp 3000 0.0.0.0/0 any 0.0.0.0/0 in # simple-panel rule", "limit tcp 2222 ", "limit tcp 3001 "} {
		if !strings.Contains(text, there) {
			t.Errorf("no %q in\n%s", there, text)
		}
	}
	h.Do("delete allow 8080/tcp")
	h.Do("allow 443/tcp") // since the question, and nothing goes by that
	h.Write(t, h.root)
	if err := s.Change(t.Context(), h.file(), []string{"ufw limit 2222/tcp", "ufw limit 3001/tcp"}, ssh); err != nil || !slices.Equal(slices.Sorted(slices.Values(h.Has())), slices.Sorted(slices.Values(was))) {
		t.Errorf("%v, %q", err, h.Has())
	}
}

// Somebody has closed or limited a port for one kind of address by hand, and the half of the panel for the other one is missing. The look
// brings that one alone, and closes the policy, because nobody needs it to get in.
func TestTheLookBringsHalfARuleBesideOneByHand(t *testing.T) {
	client := map[string]string{"::/0": "2001:db8::1", "0.0.0.0/0": "192.0.2.7"}
	for _, action := range []string{"deny", "limit"} {
		for _, halves := range [][]string{{"0.0.0.0/0", "::/0"}, {"::/0", "0.0.0.0/0"}} {
			for _, port := range []string{"22", "3000"} {
				h := newHost(t)
				s, ssh := h.server(), []int{22}
				if err := s.Change(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}}, nil, ssh); err != nil {
					t.Fatal(err)
				}
				h.Do("default allow incoming")
				h.Do("delete allow proto tcp from " + halves[0] + " to any port " + port)
				h.Do(action + " proto tcp from " + halves[1] + " to any port " + port)
				h.Write(t, h.root)
				number, was := map[string]int{"22": 22, "3000": 3000}[port], h.closing()
				h.look = func() {
					if !h.LetsIn(client[halves[0]], number, "tcp") || h.LetsIn(client[halves[1]], number, "tcp") != (action == "limit") {
						t.Errorf("%s %s %q: for a moment %q", action, port, halves, h.Has())
					}
				}
				for _, when := range []string{"the half is missing", "the kernel lacks it"} {
					if err := s.Keep(t.Context(), ssh); err != nil || len(was) != 1 || !slices.Equal(h.closing(), was) || !h.LetsIn(client[halves[0]], number, "tcp") || h.LetsIn("192.0.2.7", 5432, "tcp") {
						t.Errorf("%s %s %q, %s: %v, %q", action, port, halves, when, err, h.Has())
					}
					h.look = func() {}
					h.Forget("allow tcp " + port)
				}
				if others := h.others(h.file(), ssh); len(others) != 1 || others[0] != "ufw "+action+" "+port+"/tcp" {
					t.Errorf("%s %s %q: the page names %q", action, port, halves, others)
				}
			}
		}
	}
}

// A setup on a server that is as it should be changes nothing, also if a rule by hand is in the place of one of the panel.
func TestASecondCleanChangesNothing(t *testing.T) {
	h := newHost(t, "allow 25/tcp")
	s, ssh := h.server(), []int{22}
	want := Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}}
	if err := s.Clean(t.Context(), want, ssh); err != nil || h.LetsIn("192.0.2.7", 25, "tcp") {
		t.Fatalf("%v, %q", err, h.Has())
	}
	path := filepath.Join(h.root, Path)
	was, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write := s.Write
	s.Write = func(path string, data []byte) error {
		if string(data) != string(was) {
			t.Errorf("it writes %s", data)
		}
		return write(path, data)
	}
	for _, by := range []string{"", "allow 22/tcp"} {
		if by != "" {
			h.Do(by)
			h.Write(t, h.root)
		}
		h.said = nil
		if err := s.Clean(t.Context(), h.file(), ssh); err != nil || len(h.said) > 0 {
			t.Errorf("after %q: %v, %q", by, err, h.said)
		}
	}
}

// A run about some rules touches no other one, whoever has made it, and none by hand in the place of its own.
func TestARunForAPart(t *testing.T) {
	h := newHost(t)
	s, ssh := h.server(), []int{22}
	list := func(ports ...string) (want Wanted) {
		for _, port := range ports {
			want.Rules = append(want.Rules, rule(t, port, ""))
		}
		return want
	}
	if err := s.Clean(t.Context(), list("3000/tcp"), ssh); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{"deny 80/tcp", "delete allow 443/udp", "allow 2200/tcp comment 'simple-panel: SSH'", "allow 25/tcp"} {
		h.Do(args)
	}
	h.Write(t, h.root)
	was := h.Has()
	if err := s.save(list("3001/tcp")); err != nil {
		t.Fatal(err)
	}
	if err := s.Part(t.Context(), ownComment, ssh); err != nil {
		t.Fatal(err)
	}
	// What it leaves behind goes, also beside a deny.
	without := func(rules []string, begin string) []string {
		return slices.DeleteFunc(slices.Clone(rules), func(r string) bool { return strings.HasPrefix(r, begin) })
	}
	if !h.LetsIn("192.0.2.7", 3001, "tcp") || h.LetsIn("192.0.2.7", 3000, "tcp") || !slices.Equal(without(h.Has(), "allow tcp 3001 "), without(was, "allow tcp 3000 ")) {
		t.Errorf("%q\nbefore %q", h.Has(), was)
	}
	h.Do("delete deny 80/tcp")
	h.Do("limit 3001/tcp")
	h.Write(t, h.root)
	was = h.Has()
	if err := s.Part(t.Context(), ownComment, ssh); err != nil || !slices.Equal(h.Has(), was) {
		t.Errorf("beside a limit by hand: %v, %q\nbefore %q", err, h.Has(), was)
	}
	h.Do("allow 3001/tcp")
	h.Write(t, h.root)
	if err := s.Part(t.Context(), ownComment, ssh); err != nil || !h.LetsIn("192.0.2.7", 2200, "tcp") || !h.LetsIn("192.0.2.7", 25, "tcp") || h.LetsIn("192.0.2.7", 80, "tcp") {
		t.Errorf("%v, %q", err, h.Has())
	}
	// Anything else is not for a part.
	for name, change := range map[string]func(){
		"cut off":        func() { h.On = false },
		"another policy": func() { h.Policy = "ACCEPT" },
		"no list": func() {
			if err := os.Remove(filepath.Join(h.root, Path)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		h.On, h.Policy = true, "DROP"
		if err := s.save(list("3002/tcp")); err != nil {
			t.Fatal(err)
		}
		change()
		h.Write(t, h.root)
		was, on := h.Has(), h.On
		if err := s.Part(t.Context(), ownComment, ssh); err == nil || !slices.Equal(h.Has(), was) || h.On != on {
			t.Errorf("%s: %v, %q", name, err, h.Has())
		}
	}
}

// Nobody has looked yet whether whoever runs the command gets in without a rule by hand or an open policy.
func TestOpenOnlyAdds(t *testing.T) {
	h := newHost(t)
	s := h.server()
	if err := s.Clean(t.Context(), Wanted{}, []int{22}); err != nil {
		t.Fatal(err)
	}
	h.Do("default allow incoming")
	h.Do("deny 25/tcp")
	h.Write(t, h.root)
	h.Forget("allow tcp 80")
	was := h.Has()
	if err := s.Open(t.Context(), []int{2222}); err != nil || h.Policy != "ACCEPT" || !h.LetsIn("192.0.2.7", 5432, "tcp") {
		t.Errorf("%v, policy %s", err, h.Policy)
	}
	if now := slices.DeleteFunc(h.Has(), func(r string) bool { return strings.HasPrefix(r, "allow tcp 2222 ") }); !slices.Equal(now, was) || len(h.Has()) != len(was)+2 {
		t.Errorf("%q", h.Has())
	}
	h.On = false // cut off while ufw loaded the rules
	if err := s.Open(t.Context(), []int{2223}); err != nil || h.On {
		t.Errorf("%v, on: %v", err, h.On)
	}
}

// Beside a rule by hand that keeps people out, an old rule of the panel can be all that lets them in.
func TestALeftoverBesideARuleByHand(t *testing.T) {
	h := newHost(t)
	s, ssh := h.server(), []int{22}
	if err := s.Clean(t.Context(), Wanted{SSH: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}, ssh); err != nil {
		t.Fatal(err)
	}
	h.Do("deny from 192.0.2.7")
	h.Write(t, h.root)
	if err := s.save(Wanted{}); err != nil { // everybody reaches SSH, and the run is cut off
		t.Fatal(err)
	}
	if err := s.Keep(t.Context(), ssh); err != nil || !h.LetsIn("192.0.2.7", 22, "tcp") {
		t.Errorf("%v, %q", err, h.Has())
	}
	if err := s.Change(t.Context(), Wanted{}, []string{"ufw deny from 192.0.2.7"}, ssh); err != nil || !h.LetsIn("192.0.2.7", 22, "tcp") || strings.Contains(strings.Join(h.Has(), "\n"), "192.0.2") {
		t.Errorf("%v, %q", err, h.Has())
	}
}

// A rule of somebody else is only a doubt about the ports that it can be about, and for the addresses that it can be about.
func TestWhichPortsAreCertain(t *testing.T) {
	const all = "22/tcp 3000/tcp 3000/udp 3001/tcp 443/tcp 443/udp 80/tcp"
	for by, want := range map[string]string{
		"":                       "",
		"deny 3001":              "3001/tcp", // which takes the place of nothing
		"allow 25/tcp":           "",
		"allow 8000:9000/tcp":    "",
		"allow 2999:3000/tcp":    "3000/tcp",
		"limit 80,443/tcp":       "443/tcp 80/tcp",
		"allow 3000/udp":         "", // everybody gets in there anyway
		"deny from 203.0.113.9":  "", // an attacker
		"deny from 0.0.0.0/1":    "",
		"deny from 192.0.2.7":    "",
		"deny from 192.0.2.0/25": "",
		"deny from 192.0.2.0/24": "22/tcp 3000/tcp 3001/tcp",
		"deny from 192.0.2.0/23": "22/tcp 3000/tcp 3001/tcp",
		"deny in on wg0":         all,
		"reject from ::/0 to any port 80 proto tcp":   "80/tcp",
		"reject from ::/0 to any port 3001 proto tcp": "", // its list has only IPv4
		"limit from 192.0.2.7":                        "",
		"allow from 192.0.2.7":                        "",
		"allow from 192.0.2.0/23":                     "22/tcp 3000/tcp 3001/tcp",
		"limit from 10.0.0.0/8":                       "22/tcp 3000/tcp 3001/tcp",
		"allow in on wg0":                             "22/tcp 3000/tcp 3001/tcp",
		"reject 443/udp":                              "443/udp",
		"allow proto esp from 10.0.0.1":               "",
		"allow out 3000/tcp":                          "",
		"route deny 3000":                             "",
	} {
		h := newHost(t)
		s := h.server()
		want22 := Wanted{SSH: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, Rules: []api.FirewallRule{rule(t, "3000/tcp", "192.0.2.0/25"), rule(t, "3000/tcp", "192.0.2.128/25"), rule(t, "3000/udp", ""), rule(t, "3001/tcp", "192.0.2.0/24")}}
		if err := s.Clean(t.Context(), want22, []int{22}); err != nil {
			t.Fatal(err)
		}
		if by != "" {
			h.Do(by)
			h.Write(t, h.root)
		}
		if state, err := s.Look(t.Context(), h.file(), []int{22}); err != nil || strings.Join(state.Unsure, " ") != want {
			t.Errorf("%q: %v, unsure of %q, want %q", by, err, state.Unsure, want)
		}
	}
	// So does one of the panel that is not wanted any more, and one that only the kernel still has.
	h := newHost(t)
	s, some := h.server(), []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	if err := s.Clean(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", ""), rule(t, "3001/tcp", "198.51.100.7/32")}}, []int{22}); err != nil {
		t.Fatal(err)
	}
	want := Wanted{SSH: some, Rules: []api.FirewallRule{rule(t, "3000/tcp", "192.0.2.0/24")}}
	if state, err := s.Look(t.Context(), want, []int{22}); err != nil || !slices.Equal(state.Unsure, []string{"22/tcp", "3000/tcp"}) {
		t.Errorf("%v, %q", err, state.Unsure)
	}
	if err := s.Clean(t.Context(), want, []int{22}); err != nil {
		t.Fatal(err)
	}
	h.Keeps = "allow tcp 3000"
	h.Do("allow from 198.51.100.7 to any port 3000 proto tcp")
	h.Do("delete allow from 198.51.100.7 to any port 3000 proto tcp")
	h.Write(t, h.root)
	if state, err := s.Look(t.Context(), want, []int{22}); err != nil || !slices.Equal(state.Unsure, []string{"3000/tcp"}) {
		t.Errorf("only in the kernel: %v, %q", err, state.Unsure)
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
		"change": func() error { return s.Change(t.Context(), want, nil, []int{22}) },
		"setup":  func() error { return s.Clean(t.Context(), want, []int{22}) },
	} {
		if err := bring(); err == nil || !strings.Contains(err.Error(), "IPV6=yes") || !slices.Equal(h.Has(), was) || !reflect.DeepEqual(h.file(), file) {
			t.Errorf("%s: %v, %q, %+v", name, err, h.Has(), h.file())
		}
	}
	want.SSH = append(want.SSH, netip.MustParsePrefix("192.0.2.7/32"))
	if err := s.Change(t.Context(), want, nil, []int{22}); err != nil || !h.LetsIn("192.0.2.7", 22, "tcp") || h.LetsIn("192.0.2.8", 22, "tcp") {
		t.Errorf("%v, %q", err, h.Has())
	}
}

// ufw takes a rule out of its files first, and can fail before the kernel has let go of it. Then neither the list nor the files have it, and
// the port is open.
func TestThePageSeesWhatTheRunsSee(t *testing.T) {
	h := newHost(t)
	s, ssh := h.server(), []int{22}
	before, after := Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "192.0.2.7/32"), rule(t, "3001/tcp", "")}}, Wanted{Rules: []api.FirewallRule{rule(t, "3001/tcp", "")}}
	if err := s.Change(t.Context(), before, nil, ssh); err != nil {
		t.Fatal(err)
	}
	look := func(when string, missing int, differs ...string) {
		t.Helper()
		state, err := s.Look(t.Context(), h.file(), ssh)
		if err != nil || len(state.Missing) != missing || len(state.Own) != 1 || len(state.Others) > 0 || !slices.Equal(state.Differs, differs) || !state.Refuses {
			t.Errorf("%s: %v, %+v", when, err, state)
		}
	}
	h.Keeps = "allow tcp 3000"
	h.Disturb = func(args []string) error {
		if args[0] == "default" { // which would load all rules
			return errors.New("ERROR: busy")
		}
		return nil
	}
	if err := s.Change(t.Context(), after, nil, ssh); err == nil {
		t.Error("the run has seen nothing")
	}
	h.Keeps, h.Disturb = "", nil
	if !h.LetsIn("192.0.2.7", 3000, "tcp") {
		t.Fatal("the port is closed, so this tests nothing")
	}
	look("one rule too many", 0, "ufw allow from 192.0.2.7 to any port 3000 proto tcp")
	if err := s.Keep(t.Context(), ssh); err != nil || h.LetsIn("192.0.2.7", 3000, "tcp") {
		t.Errorf("%v, %s", err, h.Iptables(false, "ufw-user-input"))
	}
	look("the next run", 0)
	h.Forget("allow tcp 3001")
	look("one rule too few", 1, "ufw allow 3001/tcp")
}

// The kernel can let in everybody although the files of ufw say something else, for example after a run that was cut off. Nothing is noted
// anywhere: the next run sees it.
func TestTheKernelGetsThePolicyOfTheFiles(t *testing.T) {
	const web = 443
	h := newHost(t)
	s, ssh := h.server(), []int{22}
	if err := s.Clean(t.Context(), Wanted{}, ssh); err != nil {
		t.Fatal(err)
	}
	look := func() State {
		t.Helper()
		state, err := s.Look(t.Context(), h.file(), ssh)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	h.ForgetPolicy()
	if state := look(); !state.On || state.Refuses {
		t.Errorf("the page takes it for closed: %+v", state)
	}
	if err := s.Keep(t.Context(), ssh); err != nil || h.LetsIn("192.0.2.7", 5432, "tcp") || !look().Refuses {
		t.Errorf("%v, %+v", err, look())
	}

	// ufw was ended while it loaded the rules. It is to be on, and is not. SSH has another port since, which the files do not have.
	off := func() {
		h.Halfway = true
		h.Do("default deny incoming") // which Do does without that
		h.On, h.Halfway = false, false
		h.Write(t, h.root)
	}
	off()
	if err := s.Keep(t.Context(), nil); err != nil || h.On {
		t.Errorf("without the ports of SSH: %v, on: %v", err, h.On)
	}
	h.look = func() {
		if !h.LetsIn("192.0.2.7", 2222, "tcp") || !h.LetsIn("192.0.2.7", web, "tcp") {
			t.Errorf("somebody is out for a moment: %q", h.Has())
		}
	}
	if err := s.Keep(t.Context(), []int{2222}); err != nil || !h.On || h.LetsIn("192.0.2.7", 22, "tcp") || h.LetsIn("192.0.2.7", 5432, "tcp") {
		t.Errorf("%v, on: %v, %q", err, h.On, h.Has())
	}
	h.look = func() {}
	off()
	if err := s.Keep(t.Context(), []int{2222}); err != nil || !h.On || h.LetsIn("192.0.2.7", 5432, "tcp") {
		t.Errorf("with all rules there: %v, on: %v", err, h.On)
	}

	// The policy belongs to the panel, whoever has set another one, and in whichever of the two.
	for name, open := range map[string]func(){"both": func() { h.Do("default allow incoming") }, "only the files": func() { h.Policy = "ACCEPT" }} {
		open()
		h.Write(t, h.root)
		h.look = func() {
			if name == "only the files" && h.LetsIn("192.0.2.7", 5432, "tcp") {
				t.Errorf("%s: open for a moment", name)
			}
		}
		if err := s.Keep(t.Context(), []int{2222}); err != nil || h.LetsIn("192.0.2.7", 5432, "tcp") || !look().Refuses {
			t.Errorf("%s: %v, %+v", name, err, look())
		}
		h.look = func() {}
	}
	// ufw is busy, or the run is cut off, just when the kernel lets in everybody because a rule is missing.
	h.Do("delete allow 80/tcp")
	off()
	h.Disturb = func(args []string) error {
		if args[0] == "allow" {
			return errors.New("ERROR: busy")
		}
		return nil
	}
	if err := s.Keep(t.Context(), []int{2222}); err == nil || h.Policy != "ACCEPT" {
		t.Errorf("%v, policy %s: the test shows nothing", err, h.Policy)
	}
	h.Disturb = nil
	if err := s.Keep(t.Context(), []int{2222}); err != nil || h.LetsIn("192.0.2.7", 5432, "tcp") || !h.LetsIn("192.0.2.7", 80, "tcp") {
		t.Errorf("after that: %v, %q", err, h.Has())
	}

	// The kernel filters, and ufw is to be off after the next start: it only writes its files then. That is no success.
	h.Enabled = false
	h.Write(t, h.root)
	if err := s.Change(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "4000/tcp", "")}}, nil, []int{2222}); err == nil || h.LetsIn("192.0.2.7", 4000, "tcp") {
		t.Errorf("a port that nobody reaches: %v", err)
	}
	if err := s.Clean(t.Context(), h.file(), []int{2222}); err != nil || !h.Enabled || !h.LetsIn("192.0.2.7", 4000, "tcp") {
		t.Errorf("the setup: %v, %v", err, h.Enabled)
	}
	// Somebody has turned it off.
	h.Do("disable")
	h.Write(t, h.root)
	for _, run := range []func() error{func() error { return s.Keep(t.Context(), ssh) }, func() error { return s.Change(t.Context(), h.file(), nil, ssh) }} {
		if err := run(); err != nil || h.On || h.Enabled || look().StaysOn {
			t.Errorf("%v, on: %v", err, h.On)
		}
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
		err := h.server().Change(t.Context(), Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}}, []string{"ufw allow from 198.51.100.9", "ufw allow 25/tcp"}, tt.ssh)
		if text := strings.Join(h.Has(), "\n"); err == nil || !strings.Contains(text, "198.51.100.9") || !strings.Contains(text, "allow tcp 25") {
			t.Errorf("%s: %v\n%s", name, err, text)
		}
	}
	// Neither the ports of sshd nor the list: the rules of the panel stay. With both, those go that are not wanted any more.
	h := newHost(t)
	want := Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}}
	if err := h.server().Clean(t.Context(), want, []int{22}); err != nil {
		t.Fatal(err)
	}
	if err := h.server().save(Wanted{}); err != nil {
		t.Fatal(err)
	}
	if err := h.server().Keep(t.Context(), nil); err != nil || !h.LetsIn("192.0.2.7", 22, "tcp") || !h.LetsIn("192.0.2.7", 3000, "tcp") {
		t.Errorf("without the ports: %v, %q", err, h.Has())
	}
	path := filepath.Join(h.root, Path)
	for content, fails := range map[string]bool{"": false, "{": true} {
		err := os.Remove(path)
		if content != "" {
			err = os.WriteFile(path, []byte(content), 0o600)
		}
		if err != nil && content != "" {
			t.Fatal(err)
		}
		if err := h.server().Keep(t.Context(), []int{22}); (err != nil) != fails || !h.LetsIn("192.0.2.7", 3000, "tcp") {
			t.Errorf("the file has %q: %v, %q", content, err, h.Has())
		}
	}
	if err := h.server().save(Wanted{}); err != nil {
		t.Fatal(err)
	}
	if err := h.server().Keep(t.Context(), []int{22}); err != nil || h.LetsIn("192.0.2.7", 3000, "tcp") || !h.LetsIn("192.0.2.7", 22, "tcp") {
		t.Errorf("with both: %v, %q", err, h.Has())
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
	want, going := Wanted{Rules: []api.FirewallRule{rule(t, "3000/tcp", "")}}, []string{"ufw allow 25/tcp", "ufw allow 26/tcp", "ufw allow 27/tcp"}
	if err := h.server().Change(t.Context(), want, going, []int{22}); err == nil {
		t.Error("the kernel loses the rule each time, also after all are loaded again")
	}
	if deletions != 1 {
		t.Errorf("%d deletions, %+v", deletions, h.file())
	}
	h.look = func() {}
	if err := h.server().Change(t.Context(), want, going, []int{22}); err != nil || deletions < 3 || !h.LetsIn("192.0.2.7", 3000, "tcp") || h.LetsIn("192.0.2.7", 27, "tcp") {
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
	sure := 0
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
		everybodyIn := []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}
		// listOf has whom the page names at a port.
		listOf := func(w wish, port string) (all []netip.Prefix) {
			number, _, _ := strings.Cut(port, "/")
			switch {
			case strings.HasSuffix(port, "/tcp") && slices.Contains(w.ssh, map[string]int{"22": 22, "2222": 2222}[number]):
				if len(w.SSH) == 0 {
					return everybodyIn
				}
				return w.SSH
			case number == "80" || number == "443":
				return everybodyIn
			}
			for _, r := range w.Rules {
				if r.Port.String()+"/"+r.Proto != port {
					continue
				} else if r.From == nil {
					return everybodyIn
				}
				all = append(all, *r.From)
			}
			return all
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
			t.Errorf("%s\nwanted %+v\nfiles %q\nkernel:\n%s%s\non %v, %+v", what, w, h.Has(), h.Iptables(false, "ufw-user-input"), h.Iptables(true, "ufw-user-input"), h.On, h.file())
		}
		// The page is only calm if the kernel does what the files say, whatever became of a run. It names nothing if all is the same.
		looks := func(w wish) {
			t.Helper()
			state, err := h.server().Look(t.Context(), h.file(), w.ssh)
			if err != nil {
				t.Fatal(err)
			}
			if h.On && h.Agrees() != (len(state.Differs) == 0 && state.Refuses == (h.Policy == "DROP")) {
				say(fmt.Sprintf("the page sees %+v", state), w)
			}
			// Whatever it calls open lets in nobody else, and nobody has shut out all of somebody who is on the list.
			is := wish{h.file(), w.ssh}
			for _, port := range ports {
				number, proto := 0, ""
				_, _ = fmt.Sscanf(strings.Replace(port, "/", " ", 1), "%d %s", &number, &proto)
				lists := listOf(is, port)
				lacks := slices.ContainsFunc(state.Missing, func(r api.FirewallRule) bool { return r.Port.String()+"/"+r.Proto == port })
				if !h.On || !state.Refuses || len(state.Differs) > 0 || lacks || slices.Contains(state.Unsure, port) || len(lists) == 0 {
					continue
				}
				sure++
				for _, card := range cards {
					for _, from := range addresses {
						if h.Connects(from, card, number, proto) && !isWanted(is, from, port) {
							say(fmt.Sprintf("%s is certain, and %s gets in over %s. Unsure: %q", port, from, card, state.Unsure), is)
							return
						}
					}
					for _, network := range lists {
						if !(h.NoIPv6 && network.Addr().Is6()) && !slices.ContainsFunc(addresses, func(from string) bool {
							return network.Contains(netip.MustParseAddr(from)) && h.Connects(from, card, number, proto)
						}) {
							say(fmt.Sprintf("%s is certain, and nobody of %s gets in over %s. Unsure: %q", port, network, card, state.Unsure), is)
							return
						}
					}
				}
			}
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
		if err := h.server().Change(t.Context(), now.Wanted, h.others(now.Wanted, now.ssh), now.ssh); err != nil {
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
			going := h.others(h.file(), next.ssh)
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
			if h.Policy == "DROP" && strings.HasPrefix(h.Iptables(false, "INPUT"), "-P INPUT ACCEPT") {
				stays = nil // the kernel lets them in by mistake, and not by a rule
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
			switch random.IntN(7) {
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
			case 5:
				h.ForgetPolicy()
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
					return h.server().Keep(t.Context(), ssh)
				case "setup":
					return h.server().Clean(t.Context(), h.file(), ssh)
				}
				return h.server().Change(t.Context(), next.Wanted, going, ssh)
			}()
			if h.Disturb, h.Halfway, h.Refuses, h.Keeps = nil, false, "", ""; err == nil && h.On != was {
				say("the firewall is turned on or off", next)
			}
			looks(next)
			if ssh == nil && errors.As(err, new(*UnnamedError)) {
				h.look = func() {}
				continue // one in place of the rule for SSH, and nothing is changed
			}
			if ssh != nil && err != nil && random.IntN(3) == 0 { // the next run does not know them
				kept, ssh = h.closing(), nil
				_ = h.server().Keep(t.Context(), nil)
			}
			lost = lost || ssh == nil // nor is it asked then whether it has one that was added
			if left := h.closing(); ssh == nil && !slices.Equal(left, kept) {
				say(fmt.Sprintf("without the ports of SSH, a run leaves %q of %q", left, kept), next)
			}
			if err != nil || ssh == nil {
				if err := h.server().Keep(t.Context(), next.ssh); err != nil {
					say("the next run fails: "+err.Error(), next)
				}
				if h.On != was {
					say("the next run leaves the firewall on or off, and it was not", next)
				}
			}
			h.look = func() {}
			looks(next)
			// Nothing is noted, so what a run was to take away of somebody else is under the other rules again, and he asks once more.
			if does != "look" && (err != nil || ssh == nil) {
				err := h.server().Change(t.Context(), next.Wanted, h.others(h.file(), next.ssh), next.ssh)
				if err != nil {
					say("once more: "+err.Error(), next)
				}
			}
			if h.On && h.Policy != "DROP" { // each of them has ended with a run that knows the list and the ports of SSH
				say("the policy is open after the "+does, next)
			}
			if does == "look" { // it takes nothing away, and nobody gets in whom a rule by hand keeps out
				// It does not ask whether the kernel has the rules of somebody else.
				if left := h.closing(); !slices.Equal(left, kept) || !lost && !h.Agrees() {
					say(fmt.Sprintf("the look leaves %q of %q", left, kept), next)
					return
				}
				continue
			}
			isRight(next)
			if t.Failed() {
				t.Logf("the %s: %v", does, err)
				return
			}
			now, lost = next, false
		}
	})
	if sure == 0 {
		t.Error("the page was never certain of anything")
	}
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

// Without the file, the list for SSH is what the rules of ufw say, in the form in which the page writes it.
func TestTheListForSSHWithoutItsFile(t *testing.T) {
	h := newHost(t)
	networks := func(texts ...string) (list []netip.Prefix) {
		for _, text := range texts {
			list = append(list, netip.MustParsePrefix(text))
		}
		return list
	}
	for _, tt := range []struct{ wanted, read []netip.Prefix }{
		{networks("2001:db8::/32", "198.51.100.7/32", "192.0.2.128/25", "192.0.2.0/25"), networks("192.0.2.0/24", "198.51.100.7/32", "2001:db8::/32")},
		{nil, nil},
	} {
		if err := h.server().Clean(t.Context(), Wanted{SSH: tt.wanted}, []int{22, 2222}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(h.root, Path)); err != nil {
			t.Fatal(err)
		}
		if want, there, err := h.server().Read(); err != nil || there || !slices.Equal(want.SSH, tt.read) {
			t.Errorf("%v is read as %v, %v, %v", tt.wanted, want.SSH, there, err)
		}
	}
}

// "ufw status" can take half a minute on a busy server, so it is only asked if the kernel lacks something. Then another ufw can be loading the
// rules, and that is no firewall that is off.
func TestWhetherItIsOn(t *testing.T) {
	h := newHost(t)
	for name, tt := range map[string]struct {
		prepare func()
		on      bool
		asked   int
	}{
		"on":               {func() {}, true, 0},
		"without IPv6":     {func() { h.NoIPv6 = true; h.Write(t, h.root) }, true, 0},
		"it is loading":    {func() { h.loading = true }, true, 1},
		"it is turned off": {func() { h.On = false }, false, 1},
	} {
		h.On, h.NoIPv6, h.loading, h.asked = true, false, false, nil
		h.Write(t, h.root)
		tt.prepare()
		if on, err := h.server().Closes(t.Context()); err != nil || on != tt.on || len(h.asked) != tt.asked {
			t.Errorf("%s: %v, %v, asked %q", name, on, err, h.asked)
		}
	}

	h.On = true
	for at := range 7 { // it has two questions about the chains, and four about the rules
		h.loading, h.loadsAt = false, at
		if on, err := h.server().Closes(t.Context()); err != nil || !on {
			t.Errorf("another ufw begins at question %d: %v, %v", at, on, err)
		}
	}
}
