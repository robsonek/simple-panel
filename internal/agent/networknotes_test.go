package agent

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"golang.org/x/net/dns/dnsmessage"
)

// notingKernel is a server whose kernel has noted something, at a fixed time.
type notingKernel struct {
	*netKernel
	at0 time.Time
}

func newNotingKernel(t *testing.T) notingKernel {
	t.Helper()
	n := newNetKernel(t)
	n.noted = map[string][]string{}
	n.interfaces = func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("fd00::7")}, nil
	}
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	n.now = func() time.Time { return at }
	return notingKernel{n, at}
}

// refused adds what the kernel has noted about a user some hours ago.
func (n notingKernel) refused(uid int, address, proto string, port, hours int) {
	set, left := "refused4", 7*24-hours
	if strings.Contains(address, ":") {
		set = "refused6"
	}
	n.noted[set] = append(n.noted[set], fmt.Sprintf("%d . %s . %s . %d expires %dd%dh", uid, address, proto, port, left/24, left%24))
}

func (n notingKernel) ask(site ident.Domain) api.SiteNetwork {
	n.t.Helper()
	answer, err := n.siteNetwork(n.t.Context(), api.SiteRef{Domain: site}, quiet)
	if err != nil {
		n.t.Fatal(err)
	}
	return answer
}

// brief writes notes as "here 3000 tcp,udp 5h".
func (n notingKernel) brief(notes []api.NetworkNote) string {
	var texts []string
	for _, note := range notes {
		place := "here"
		if note.Address != nil {
			place = note.Address.String()
		}
		texts = append(texts, fmt.Sprintf("%s %s %s %.0fh", place, note.Port, strings.Join(note.Protocols, ","), n.at0.Sub(note.First).Hours()))
	}
	return strings.Join(texts, "\n")
}

// Each port of this server is there once, whichever of its addresses it was, and nothing of another site.
func TestWhatASiteWasRefused(t *testing.T) {
	n := newNotingKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	n.apply(phpSite(t, "b.test"))
	got := n.ask(spec.Domain)
	if got.Refused != nil || got.More || !got.Since.Equal(n.at0.Add(-time.Hour)) || got.Applied.Fingerprint() != spec.Fingerprint() || got.Rules != api.NetworkRulesLoaded {
		t.Errorf("nothing was refused: %+v", got)
	}
	n.refused(20000, "127.0.0.1", "tcp", 25, 2)
	n.refused(20000, "203.0.113.7", "tcp", 25, 30)
	n.refused(20000, "::1", "udp", 25, 3)
	n.refused(20000, "fd00::7", "tcp", 6379, 100)
	n.refused(20000, "10.0.0.5", "tcp", 5432, 1)
	n.refused(20000, "fd00:1::5", "udp", 53000, 20)
	n.refused(20000, "10.0.0.5", "tcp", 0, 1) // no program listens there
	n.refused(20001, "10.0.0.6", "tcp", 5432, 1)
	n.refused(200000, "10.0.0.7", "tcp", 5432, 1)
	got = n.ask(spec.Domain)
	if want := "10.0.0.5 5432 tcp 1h\nfd00:1::5 53000 udp 20h\nhere 25 tcp,udp 30h\nhere 6379 tcp 100h"; n.brief(got.Refused) != want || got.More {
		t.Errorf("%s\nwant\n%s, more: %t", n.brief(got.Refused), want, got.More)
	}
	for text, want := range map[string]bool{"25": true, "6379": false} {
		if allows := (api.NetworkSpec{Ports: ports(t, "25"), Networks: networks(t, "10.0.0.0/24 5432")}).Allows(got.Refused[map[string]int{"25": 2, "6379": 3}[text]]); allows != want {
			t.Errorf("port %s is allowed: %t", text, allows)
		}
	}
	if !(api.NetworkSpec{Networks: networks(t, "10.0.0.0/24 5432")}).Allows(got.Refused[0]) || (api.NetworkSpec{Ports: ports(t, "5432"), Networks: networks(t, "10.0.0.5 5433")}).Allows(got.Refused[0]) {
		t.Error("an exception for a network")
	}
}

// Whatever can be missing in the list, it says so.
func TestARefusalThatIsMissing(t *testing.T) {
	n := newNotingKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	for port := range noteBurst - 1 {
		n.refused(20000, "127.0.0.1", "tcp", 3000+port, 5)
	}
	n.noted["lost"] = []string{"20001 expires 6d", "200000 expires 6d"}
	if got := n.ask(spec.Domain); got.More || len(got.Refused) != noteBurst-1 {
		t.Errorf("%d notes: %+v", noteBurst-1, got)
	}
	n.noted["lost"] = append(n.noted["lost"], "20000 expires 6d")
	if got := n.ask(spec.Domain); !got.More {
		t.Error("the kernel had no room, and nobody says so")
	}
	delete(n.noted, "lost")
	n.refused(20000, "127.0.0.1", "tcp", 4000, 5)
	if got := n.ask(spec.Domain); !got.More {
		t.Error("the site has used up its room, and nobody says so")
	}
	for port := range 2 * maxNotes {
		n.refused(20000, "10.0.0.5", "tcp", 3000+port, 1)
	}
	if got := n.ask(spec.Domain); !got.More || len(got.Refused) != maxNotes || got.Refused[0].Address == nil {
		t.Errorf("%d notes, more: %t", len(got.Refused), got.More)
	}

	// The numbers are those of the rules.
	rules := n.read(networkRules)
	for text, count := range map[string]int{
		fmt.Sprintf("rate over 1/hour burst %d packets", noteBurst):         1,
		fmt.Sprintf("timeout %dd\n", int(startedFor.Hours()/24)):            1,
		fmt.Sprintf("timeout %dd\n", int(api.NetworkRefusedFor.Hours()/24)): 4,
	} {
		if got := strings.Count(rules, text); got != count {
			t.Errorf("%q is in the rules %d times, want %d", text, got, count)
		}
	}
}

func TestWhetherASiteHasItsRules(t *testing.T) {
	n := newNotingKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	check := func(what, rules, problem string) {
		t.Helper()
		if got := n.ask(spec.Domain); got.Rules != rules || !strings.Contains(got.Problem, problem) || (got.Problem == "") != (problem == "") {
			t.Errorf("%s: %s %q", what, got.Rules, got.Problem)
		}
	}
	n.mustEnsure()
	check("loaded", api.NetworkRulesLoaded, "")
	n.sayNetwork("a problem", false)
	check("loaded with a problem", api.NetworkRulesLoaded, "a problem")
	n.sayNetwork("a problem with a file of some site", true)
	check("the rules are in place", api.NetworkRulesLoaded, "")
	n.sayNetwork("", false)

	n.mu.Lock()
	n.elements["own"] = nil
	n.mu.Unlock()
	check("changed", api.NetworkRulesUnknown, "somebody has changed")
	n.silent = "Operation not permitted"
	check("without an answer of the kernel", api.NetworkRulesUnknown, "it is not known whether the rules are there")
	n.silent = ""
	n.flush()
	check("removed", api.NetworkRulesMissing, "somebody has removed")
	if got := n.ask(spec.Domain); !got.Since.IsZero() {
		t.Errorf("notes since %s", got.Since)
	}

	n.mustEnsure()
	n.allow(spec, "3000") // its record is newer than the rules
	check("a site that was changed right now", api.NetworkRulesUnknown, "settings of this site")
	n.networkLock.Lock()
	n.networkTable = ""
	n.networkLock.Unlock()
	check("after a start of the agent", api.NetworkRulesUnknown, "only just started")
}

// While a site gets other exceptions, the rules have them before its record does.
// They may not be said to be loaded.
func TestExceptionsThatTheRulesDoNotHave(t *testing.T) {
	n := newNotingKernel(t)
	a := allowing(proxySite(t, "a.test", "http://127.0.0.1:3100"), ports(t, "3000"), networks(t, "10.0.0.5 5432", "10.9.0.0/16"))
	n.apply(a)
	n.apply(allowing(phpSite(t, "other.test"), ports(t, "3001"), nil))
	n.mustEnsure()
	for name, change := range map[string]func(spec *api.SiteSpec){
		"nothing":           func(*api.SiteSpec) {},
		"another port":      func(s *api.SiteSpec) { s.Network.Ports = ports(t, "3000", "3001") },
		"a port less":       func(s *api.SiteSpec) { s.Network.Ports = nil },
		"another network":   func(s *api.SiteSpec) { s.Network.Networks = networks(t, "10.0.0.5 5433", "10.9.0.0/16") },
		"the whole address": func(s *api.SiteSpec) { s.Network.Networks = networks(t, "10.0.0.5", "10.9.0.0/16") },
		"another target":    func(s *api.SiteSpec) { s.Proxy = proxySite(t, "a.test", "http://127.0.0.1:3200").Proxy },
	} {
		spec := a
		change(&spec)
		if got, problem, err := n.rulesFor(t.Context(), spec, 20000); err != nil || (got == api.NetworkRulesLoaded) != (name == "nothing") || (problem == "") != (name == "nothing") {
			t.Errorf("%s: %s %q, %v", name, got, problem, err)
		}
	}
	if got, _, err := n.rulesFor(t.Context(), a, 20001); err != nil || got == api.NetworkRulesLoaded {
		t.Errorf("another number: %s, %v", got, err)
	}
}

// The PostgreSQL of a site is in the rules as well. It is no setting of the site.
func TestTheRulesOfASiteWithPostgres(t *testing.T) {
	n := newNotingKernel(t)
	a, b := phpSite(t, "a.test"), phpSite(t, "b.test")
	n.apply(a)
	n.apply(b)
	check := func(when string, want map[ident.Domain]string) {
		t.Helper()
		for site, rules := range want {
			if got := n.ask(site); got.Rules != rules {
				t.Errorf("%s: %s: %s %q", when, site, got.Rules, got.Problem)
			}
		}
	}
	n.write(postgresUnitPath(a.User.String()), "")
	check("before the rules lead it there", map[ident.Domain]string{a.Domain: api.NetworkRulesUnknown, b.Domain: api.NetworkRulesLoaded})
	n.mustEnsure()
	check("with a PostgreSQL", map[ident.Domain]string{a.Domain: api.NetworkRulesLoaded, b.Domain: api.NetworkRulesLoaded})
	if err := n.remove(postgresUnitPath(a.User.String())); err != nil {
		t.Fatal(err)
	}
	check("the rules still lead it there", map[ident.Domain]string{a.Domain: api.NetworkRulesUnknown, b.Domain: api.NetworkRulesLoaded})
	n.mustEnsure()
	check("without it", map[ident.Domain]string{a.Domain: api.NetworkRulesLoaded, b.Domain: api.NetworkRulesLoaded})
}

// An empty list says that a site was refused nothing, so it needs a kernel that has said so.
func TestAListThatTheKernelDoesNotGive(t *testing.T) {
	const gone = "Error: No such file or directory"
	missing := func(string) (sysrun.Result, error) {
		return sysrun.Result{Stderr: gone}, &sysrun.ExitError{Cmd: nftProgram, Code: 1, Stderr: gone}
	}
	one := func(element string) func(string) (sysrun.Result, error) {
		return func(string) (sysrun.Result, error) {
			return sysrun.Result{Stdout: "table inet simple_panel {\n\tset refused4 {\n\t\telements = { " + element + " }\n\t}\n}\n"}, nil
		}
	}
	for name, c := range map[string]struct {
		set string
		say func(whole string) (sysrun.Result, error)
	}{
		"the table has gone since": {"started", missing},
		"no sign of when it began": {"started", func(string) (sysrun.Result, error) {
			return sysrun.Result{Stdout: "table inet simple_panel {\n\tset started {\n\t\ttype inet_service\n\t}\n}\n"}, nil
		}},
		"a set that is cut": {"refused4", func(whole string) (sysrun.Result, error) {
			whole, _, _ = strings.Cut(whole, "}")
			return sysrun.Result{Stdout: whole}, nil
		}},
		"something else": {"refused4", func(string) (sysrun.Result, error) { return sysrun.Result{Stdout: "what?\n"}, nil }},
		"an error": {"refused6", func(string) (sysrun.Result, error) {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: nftProgram, Code: 1, Stderr: "Operation not permitted"}
		}},
		"no time":        {"refused4", one("20000 . 127.0.0.1 . tcp . 3000")},
		"a named port":   {"refused4", one("20000 . 127.0.0.1 . tcp . http expires 1d")},
		"a large port":   {"refused4", one("20000 . 127.0.0.1 . tcp . 70000 expires 1d")},
		"half a address": {"refused4", one("20000 . 1.2.3 . tcp . 3000 expires 1d")},
		"another time":   {"refused4", one("20000 . 127.0.0.1 . tcp . 3000 expires 5x")},
		"a long time":    {"refused4", one("20000 . 127.0.0.1 . tcp . 3000 expires 99999999999999999999d")},
	} {
		n := newNotingKernel(t)
		spec := phpSite(t, "a.test")
		n.apply(spec)
		n.refused(20000, "127.0.0.1", "tcp", 3000, 1)
		n.run = sysrunFunc(func(ctx context.Context, cmd sysrun.Cmd) (sysrun.Result, error) {
			res, err := n.Run(ctx, cmd)
			if cmd.Path == nftProgram && cmd.Args[len(cmd.Args)-1] == c.set {
				return c.say(res.Stdout)
			}
			return res, err
		})
		if got := n.ask(spec.Domain); !got.Since.IsZero() || len(got.Refused) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	n := newNotingKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	n.interfaces = func() ([]netip.Addr, error) { return nil, errors.New("no") }
	if got := n.ask(spec.Domain); !got.Since.IsZero() {
		t.Errorf("without the addresses of this server: %+v", got)
	}
}

// The rules go away right after the look at them. Then the site is not closed, whatever that look has found.
func TestRulesThatGoAwayDuringALook(t *testing.T) {
	n := newNotingKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	n.mustEnsure()
	n.sayNetwork("a problem", false)
	n.run = sysrunFunc(func(ctx context.Context, cmd sysrun.Cmd) (sysrun.Result, error) {
		if cmd.Path == nftProgram && cmd.Args[len(cmd.Args)-1] == "refused4" {
			n.flush()
		}
		return n.Run(ctx, cmd)
	})
	if got := n.ask(spec.Domain); got.Rules != api.NetworkRulesMissing || !strings.Contains(got.Problem, "somebody has removed the rules") || !got.Since.IsZero() {
		t.Errorf("%+v", got)
	}
}

// What was refused before the site got its target works by now, over TCP and at just the addresses that the rules open.
func TestARefusalOfWhatIsTheTargetNow(t *testing.T) {
	for _, c := range []struct {
		target, address, proto string
		port                   int
		open                   bool
	}{
		{"http://127.0.0.1:3000", "127.0.0.1", "tcp", 3000, true},
		{"http://localhost:3000", "::1", "tcp", 3000, true},
		{"http://203.0.113.7:3000", "203.0.113.7", "tcp", 3000, true}, // this server as well
		{"http://10.0.0.5:3000", "10.0.0.5", "tcp", 3000, true},
		{"http://127.0.0.1:3000", "127.0.0.1", "udp", 3000, false},
		{"http://127.0.0.1:3000", "127.0.0.1", "tcp", 3001, false},
		{"http://127.0.0.1:3000", "203.0.113.7", "tcp", 3000, false},
		{"http://10.0.0.5:3000", "10.0.0.6", "tcp", 3000, false},
		{"http://app.internal:3000", "10.0.0.5", "tcp", 3000, false}, // a name opens nothing
	} {
		n := newNotingKernel(t)
		spec := proxySite(t, "a.test", c.target)
		n.apply(spec)
		n.refused(20000, c.address, c.proto, c.port, 1)
		if got := n.ask(spec.Domain); len(got.Refused) != 1 || got.Open(got.Refused[0]) != c.open {
			t.Errorf("%+v: %+v", c, got.Refused)
		}
	}
	// One note is about all addresses of this server and both protocols, so all of it has to be open.
	n := newNotingKernel(t)
	spec := proxySite(t, "a.test", "http://127.0.0.1:3000")
	n.apply(spec)
	n.refused(20000, "127.0.0.1", "tcp", 3000, 1)
	n.refused(20000, "127.0.0.1", "udp", 3000, 2)
	if got := n.ask(spec.Domain); len(got.Refused) != 1 || got.Open(got.Refused[0]) {
		t.Errorf("%+v", got.Refused)
	}
	n.allow(spec, "3000")
	if got := n.ask(spec.Domain); len(got.Refused) != 1 || !got.Open(got.Refused[0]) {
		t.Errorf("with an exception: %+v", got.Refused)
	}
}

// The rules are loaded between two looks at them.
func TestRulesThatAreLoadedDuringALook(t *testing.T) {
	n := newNotingKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	n.mustEnsure()
	table := n.networkTable
	n.networkTable = "those from before"
	n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		if c.Path == nftProgram && c.Args[0] == "--terse" {
			n.networkLock.Lock()
			n.networkTable = table
			n.networkLock.Unlock()
		}
		return n.Run(ctx, c)
	})
	if got := n.ask(spec.Domain); got.Rules != api.NetworkRulesLoaded {
		t.Errorf("%s %q", got.Rules, got.Problem)
	}
}

// A load goes on for longer than anybody wants to wait for a page.
func TestAQuestionDuringALongLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNotingKernel(t)
		spec := phpSite(t, "a.test")
		n.apply(spec)
		n.mustEnsure()
		n.networkLock.Lock()
		defer n.networkLock.Unlock()
		began := time.Now()
		if got := n.ask(spec.Domain); got.Rules != api.NetworkRulesUnknown || !strings.Contains(got.Problem, "right now") || time.Since(began) != 2*time.Second {
			t.Errorf("%s %q after %s", got.Rules, got.Problem, time.Since(began))
		}
	})
}

// Whoever has taken over the panel can ask as often as he likes, and nft writes the notes of all sites each time.
func TestManyQuestionsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNotingKernel(t)
		spec := phpSite(t, "a.test")
		n.apply(spec)
		n.mustEnsure()
		var at, most, answered, refused atomic.Int32
		n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
			if c.Path == nftProgram {
				most.Store(max(most.Load(), at.Add(1))) // good enough: they all sleep at the same time
				defer at.Add(-1)
				time.Sleep(500 * time.Millisecond)
			}
			return n.Run(ctx, c)
		})
		began := time.Now()
		var all sync.WaitGroup
		for range 64 {
			all.Go(func() {
				got, err := n.siteNetwork(t.Context(), api.SiteRef{Domain: spec.Domain}, quiet)
				switch reported, isReported := errors.AsType[*rpc.Error](err); {
				case err == nil && got.Rules == api.NetworkRulesLoaded:
					answered.Add(1)
				case isReported && reported.Code == rpc.CodeConflict:
					refused.Add(1)
				default:
					t.Errorf("%+v, %v", got, err)
				}
			})
		}
		all.Wait()
		if most.Load() != networkAnswers || answered.Load() == 0 || refused.Load() == 0 || time.Since(began) > api.SiteNetworkWait+nftWait {
			t.Errorf("%d at once, %d answered and %d refused in %s", most.Load(), answered.Load(), refused.Load(), time.Since(began))
		}
	})
}

// nginx takes one of its name servers after the other, and each may say something else.
func TestTheNameServersOfNginx(t *testing.T) {
	answers := map[string][]dnsmessage.Resource{}
	a := func(name string, last byte) dnsmessage.Resource {
		full := dnsmessage.MustNewName(name)
		return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: full, Class: dnsmessage.ClassINET}, Body: &dnsmessage.AResource{A: [4]byte{10, 0, 0, last}}}
	}
	answers["app.internal.TypeA"] = []dnsmessage.Resource{a("app.internal.", 1), a("app.internal.", 2)}
	answers["broken.internal.TypeA"] = []dnsmessage.Resource{a("broken.internal.", 3)}
	for i := range maxAddresses + 3 {
		answers["many.internal.TypeA"] = append(answers["many.internal.TypeA"], a("many.internal.", byte(i)))
	}
	dnsServer(t, func(q dnsmessage.Question) (dnsmessage.RCode, []dnsmessage.Resource) {
		if q.Name.String() == "broken.internal." && q.Type == dnsmessage.TypeAAAA {
			return dnsmessage.RCodeServerFailure, nil
		}
		return dnsmessage.RCodeSuccess, slices.Clone(answers[q.Name.String()+q.Type.String()]) // it is written to on its way
	})
	n := newNotingKernel(t)
	for _, c := range []struct {
		servers, name string
		found         int
		complete      bool
	}{
		{"127.0.0.1", "app.internal", 2, true},
		{"127.0.0.1", "none.internal", 0, true},
		{"127.0.0.1", "broken.internal", 1, false},
		{"127.0.0.1", "many.internal", maxAddresses, false},
		{"127.0.0.1:5353", "app.internal", 0, false},
		{"", "app.internal", 0, false},
	} {
		n.write("/etc/resolv.conf", "nameserver "+c.servers+"\n")
		if found, complete := n.addressesForNginx(t.Context(), c.name); len(found) != c.found || complete != c.complete {
			t.Errorf("%q, %s: %v, %t", c.servers, c.name, found, complete)
		}
	}
	remove := os.Remove(n.at("/etc/resolv.conf"))
	if found, complete := n.addressesForNginx(t.Context(), "app.internal"); remove != nil || len(found) != 0 || complete {
		t.Errorf("without the file: %v, %t", found, complete)
	}
}
