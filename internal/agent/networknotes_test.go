package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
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
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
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
	n.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == systemctl {
			return sysrun.Result{Stdout: "ActiveState=inactive\n"}, nil
		}
		return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\nlistenaddress [::]:2222\n"}, nil
	}
	n.interfaces = func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("fd00::7")}, nil
	}
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	n.now = func() time.Time { return at }
	n.write("/proc/net/tcp", "")
	n.write("/proc/net/udp", "")
	return notingKernel{n, at}
}

// note adds what the kernel has noted about a user some hours ago.
func (n notingKernel) note(set string, uid int, address, proto string, port, hours int) {
	left := map[string]int{"seen": 30, "refused": 7}[strings.TrimRight(set, "46")]*24 - hours
	n.noted[set] = append(n.noted[set], fmt.Sprintf("%d . %s . %s . %d expires %dd%dh", uid, address, proto, port, left/24, left%24))
}

// postfix is the mail server for listeners.
const postfix = "25 0 7 /usr/lib/postfix/sbin/master /system.slice/postfix.service"

// listeners replaces who listens, given as "port uid pid program service". The port can have an address as in /proc/net/tcp in
// front of it, and the program its path.
func (n notingKernel) listeners(all ...string) {
	n.t.Helper()
	before, err := filepath.Glob(n.at("/proc/[0-9]*"))
	for _, process := range before {
		err = errors.Join(err, os.RemoveAll(process))
	}
	if err != nil {
		n.t.Fatal(err)
	}
	table := "  sl  local_address rem_address   st\n"
	for i, listener := range all {
		var port, uid int
		var pid, program, service string
		address, rest, given := strings.Cut(listener, ":")
		if !given || len(address) != 8 {
			address, rest = "0100007F", listener
		}
		if _, err := fmt.Sscan(rest, &port, &uid, &pid, &program, &service); err != nil {
			n.t.Fatal(err)
		}
		if strings.HasPrefix(program, "/") {
			n.link(program, "/proc/"+pid+"/exe")
			program = filepath.Base(program)
		}
		table += fmt.Sprintf("   %d: %s:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000  %d        0 %d 1\n", i, address, port, uid, 100+i)
		n.write("/proc/"+pid+"/comm", program+"\n")
		n.write("/proc/"+pid+"/cgroup", "0::"+service+"\n")
		n.link(fmt.Sprintf("socket:[%d]", 100+i), fmt.Sprintf("/proc/%s/fd/%d", pid, 3+i))
	}
	n.write("/proc/net/tcp", table)
}

func (n notingKernel) link(target, path string) {
	n.t.Helper()
	if err := os.MkdirAll(filepath.Dir(n.at(path)), 0o755); err != nil {
		n.t.Fatal(err)
	}
	os.Remove(n.at(path)) // one process can listen at several ports
	if err := os.Symlink(target, n.at(path)); err != nil {
		n.t.Fatal(err)
	}
}

func (n notingKernel) ask(site ident.Domain, asked ...string) api.SiteNetwork {
	n.t.Helper()
	answer, err := n.siteNetwork(n.t.Context(), api.NetworkQuery{Site: site, Ports: ports(n.t, asked...)}, quiet)
	if err != nil {
		n.t.Fatal(err)
	}
	return answer
}

// brief writes notes as "port 3000 tcp,udp 5h Offer".
func (n notingKernel) brief(notes []api.NetworkNote) (texts []string) {
	for _, note := range notes {
		text := cmp.Or(textOf(note.Address), "here") + " " + cmp.Or(textOf(note.Port), "-") + " " + strings.Join(note.Protocols, ",") + fmt.Sprintf(" %.0fh", n.at0.Sub(note.First).Hours())
		if note.Allowed {
			text += " Allowed"
		}
		if note.Offer {
			text += " Offer"
		}
		texts = append(texts, text)
	}
	return texts
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n%s\nwant:\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func useOf(t *testing.T, use any) string {
	t.Helper()
	data, err := json.Marshal(use)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWhatASiteHasTried(t *testing.T) {
	n := newNotingKernel(t)
	a := closedSpec(phpSite(t, "a.test"), ports(t, "3001"), networks(t, "10.0.0.5 5432", "10.9.0.0/16", "100.64.0.0/10"))
	b := phpSite(t, "b.test")
	n.apply(a)
	n.apply(b)
	n.apply(proxySite(t, "app.test", "http://localhost:4000"))
	n.apply(proxySite(t, "named.test", "http://app.internal:4100"))
	n.apply(proxySite(t, "away.test", "http://192.0.2.1:4200"))
	n.apply(proxySite(t, "container.test", "http://172.18.0.2:3000"))
	n.apply(proxySite(t, "far.test", "http://10.0.0.9:3000"))
	n.apply(proxySite(t, "byname.test", "http://db.internal:3300"))
	n.lookup = func(_ context.Context, name string) ([]netip.Addr, error) {
		if name == "db.internal" {
			return []netip.Addr{netip.MustParseAddr("10.0.0.10")}, nil
		}
		return nil, errors.New("no answer")
	}
	n.bridges = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")}, nil }
	n.mustEnsure()
	n.listeners("25 0 7 master /system.slice/postfix.service", "4000 0 8 docker-proxy /system.slice/docker.service", "4300 20001 9 evil /user.slice",
		"4400 20000 10 evil /user.slice", "4500 1000 11 node /user.slice/user-1000.slice/session-1.scope", "4600 20777 12 evil /x", "80 1000 13 docker-proxy /user.slice")
	for _, port := range []int{25, 3001, 4000, 4100, 4200, 4300, 4400, 4500, 4600} {
		n.note("refused4", 20000, "127.0.0.1", "tcp", port, 10)
	}
	n.note("refused6", 20000, "::1", "tcp", 25, 30)
	n.note("refused4", 20000, "203.0.113.7", "udp", 25, 2)
	n.note("refused6", 20000, "fd00::7", "tcp", 8443, 40)
	n.note("refused4", 20000, "127.0.0.1", "tcp", 22, 41)
	n.note("refused4", 20000, "127.0.0.1", "tcp", 2222, 42)
	n.note("refused4", 20000, "127.0.0.1", "tcp", 40123, 43)
	n.note("refused4", 20000, "127.0.0.1", "tcp", 0, 44)
	n.note("refused4", 20001, "127.0.0.1", "tcp", 9999, 1) // another site
	n.note("refused4", 20000, "10.0.0.5", "tcp", 5432, 5)
	n.note("refused4", 20000, "10.0.0.5", "tcp", 5433, 6)
	n.note("refused4", 20000, "10.9.1.1", "udp", 1, 7)
	n.note("refused4", 20000, "224.0.0.1", "udp", 5353, 8)
	n.note("refused4", 20000, "172.18.0.2", "tcp", 3000, 11) // the applications of other sites
	n.note("refused4", 20000, "10.0.0.9", "tcp", 3000, 12)
	n.note("refused4", 20000, "10.0.0.10", "tcp", 3300, 13)
	n.note("refused4", 20000, "10.0.0.11", "tcp", 4100, 14)  // where the name leads that nobody can look up
	n.note("refused4", 20000, "172.18.0.3", "tcp", 9000, 15) // some container
	n.note("refused4", 20000, "10.0.0.9", "tcp", 3001, 16)
	n.note("seen4", 20000, "10.0.0.8", "icmp", 0, 200)
	n.note("seen4", 20000, "169.254.169.254", "tcp", 80, 201)
	n.note("seen6", 20000, "fd00::8", "ipv6-icmp", 0, 202)
	n.note("seen4", 20000, "100.100.100.200", "tcp", 80, 204) // no exception opens this one
	n.note("seen4", 20000, "100.100.100.201", "icmp", 0, 205)
	n.note("seen4", 20000, "127.0.0.1", "tcp", 41000, 203)

	got := n.ask(a.Domain, "4000", "3001", "80")
	if got.Rules != api.NetworkRulesLoaded || got.Problem != "" || !got.Since.Equal(n.at0.Add(-time.Hour)) || !got.Network.Closed || len(got.Unknown) != 0 {
		t.Errorf("%+v", got)
	}
	same(t, "refused here", n.brief(got.Refused.Here), []string{
		"here 3001 tcp 10h Allowed", "here 4000 tcp 10h", "here 4100 tcp 10h", "here 4200 tcp 10h", "here 4300 tcp 10h", "here 4400 tcp 10h", "here 4500 tcp 10h",
		"here 4600 tcp 10h", "here 25 tcp,udp 30h", "here 8443 tcp 40h", "here 22 tcp 41h", "here 2222 tcp 42h"})
	same(t, "refused away", n.brief(got.Refused.Away), []string{
		"10.0.0.5 5432 tcp 5h Allowed", "10.0.0.5 5433 tcp 6h", "10.9.1.1 1 udp 7h Allowed", "224.0.0.1 5353 udp 8h",
		"172.18.0.2 3000 tcp 11h", "10.0.0.9 3000 tcp 12h", "10.0.0.10 3300 tcp 13h", "10.0.0.11 4100 tcp 14h", "172.18.0.3 9000 tcp 15h", "10.0.0.9 3001 tcp 16h"})
	same(t, "refused helpers", n.brief(got.Refused.Helpers), []string{"here 40123 tcp 43h"})
	same(t, "reached away", n.brief(got.Reached.Away), []string{"10.0.0.8 - icmp 200h", "169.254.169.254 80 tcp 201h", "fd00::8 - icmp 202h", "100.100.100.200 80 tcp 204h", "100.100.100.201 - icmp 205h Allowed"})
	same(t, "reached helpers", n.brief(got.Reached.Helpers), []string{"here 41000 tcp 203h"})

	uses := map[string]string{}
	for _, note := range slices.Concat(got.Refused.Here, got.Refused.Helpers) {
		uses[note.Port.String()] = useOf(t, note.Use)
	}
	for port, want := range map[string]string{
		"3001": `{"Bridge":true}`,
		"4000": `{"TargetOf":["app.test"],"Listeners":[{"Container":true,"Service":"docker","Program":"docker-proxy"}],"Bridge":true,"OtherSite":true}`,
		"4100": `{"TargetOf":["named.test"],"Bridge":true,"OtherSite":true}`, // nobody knows where that name leads
		"4200": `{"Bridge":true}`,
		"4300": `{"Listeners":[{"Site":"b.test"}],"Bridge":true,"OtherSite":true}`,
		"4400": `{"Listeners":[{"Site":"a.test"}],"Bridge":true}`,
		"4500": `{"Listeners":[{"Program":"node"}],"Bridge":true}`,
		"4600": `{"Listeners":[{}],"Bridge":true,"OtherSite":true}`, // of a site that is being created or deleted
		"25":   `{"Listeners":[{"Service":"postfix","Program":"master"}],"Bridge":true}`,
		"8443": `{"Panel":true,"Bridge":true}`, "22": `{"SSH":true,"Bridge":true}`, "2222": `{"SSH":true,"Bridge":true}`, "40123": `{"Bridge":true}`,
	} {
		if uses[port] != want {
			t.Errorf("port %s: %s, want %s", port, uses[port], want)
		}
	}
	// Unless a person has that number.
	n.person("jan", 20777)
	for _, note := range n.ask(a.Domain).Refused.Here {
		if use := useOf(t, note.Use); note.Port.String() == "4600" && use != `{"Listeners":[{"Program":"evil"}],"Bridge":true}` {
			t.Errorf("the program of a person: %s", use)
		}
	}
	n.dropLine("/etc/passwd", "jan")
	for i, want := range []string{"null", "null", "null", "null", `{"TargetOf":["container.test"],"Bridge":true,"OtherSite":true}`, `{"TargetOf":["far.test"],"OtherSite":true}`,
		`{"TargetOf":["byname.test"],"OtherSite":true}`, `{"TargetOf":["named.test"],"OtherSite":true}`, `{"Bridge":true}`, "null"} {
		note := got.Refused.Away[i]
		if text := useOf(t, note.Use); text != want || (note.Never != "") != note.Address.IsMulticast() {
			t.Errorf("%s: %s %q, want %s", textOf(note.Address), text, note.Never, want)
		}
	}
	if text, want := useOf(t, got.Ports), `[{"Port":"80","Use":{"Listeners":[{"Program":"docker-proxy"}],"Bridge":true}},{"Port":"3001","Use":{"Bridge":true}},{"Port":"4000","Use":`+uses["4000"]+`}]`; text != want {
		t.Errorf("ports %s, want %s", text, want)
	}
	// What is asked about once more, right before somebody allows it.
	again, err := n.siteNetwork(t.Context(), api.NetworkQuery{Site: a.Domain, Networks: networks(t, "10.0.0.9 3000", "10.0.0.9 3001", "10.0.0.0/8", "10.9.0.0/16", "10.0.0.20", "10.0.0.0/8 9000", "fd00::7 9000")}, quiet)
	want := `[{"Network":{"Network":"10.0.0.5/32","Port":"5432"},"Use":{}},{"Network":{"Network":"10.9.0.0/16"},"Use":{"TargetOf":["named.test"],"OtherSite":true}},` +
		`{"Network":{"Network":"100.64.0.0/10"},"Use":{"TargetOf":["named.test"],"OtherSite":true}},{"Network":{"Network":"10.0.0.9/32","Port":"3000"},"Use":{"TargetOf":["far.test"],"OtherSite":true}},` +
		`{"Network":{"Network":"10.0.0.9/32","Port":"3001"},"Use":{}},{"Network":{"Network":"10.0.0.0/8"},"Use":{"TargetOf":["byname.test","far.test","named.test"],"OtherSite":true}},` +
		`{"Network":{"Network":"10.0.0.20/32"},"Use":{"TargetOf":["named.test"],"OtherSite":true}},{"Network":{"Network":"10.0.0.0/8","Port":"9000"},"Use":{}},` +
		`{"Network":{"Network":"fd00::7/128","Port":"9000"},"Use":{},"Never":"fd00::7 is this server itself. No exception for a network opens it: allow a port of this server instead."}]`
	if text := useOf(t, again.Networks); err != nil || text != want {
		t.Errorf("networks %s, %v, want %s", text, err, want)
	}

	// An open site has the same lists, and an application of its own needs nothing.
	n.note("seen4", 20002, "127.0.0.1", "tcp", 4000, 1)
	n.note("seen4", 20002, "127.0.0.1", "tcp", 4300, 1)
	got = n.ask(domain(t, "app.test"))
	if got.Rules != api.NetworkRulesLoaded || got.Network.Closed || got.Ports == nil {
		t.Errorf("%+v", got)
	}
	same(t, "reached here", n.brief(got.Reached.Here), []string{"here 4000 tcp 1h Allowed", "here 4300 tcp 1h"})
}

// What cannot be found out about the ports takes away all buttons for them, and says why.
func TestWhatIsNotKnownAboutPorts(t *testing.T) {
	for name, damage := range map[string]struct {
		do   func(n notingKernel)
		want string
	}{
		"SSH": {func(n notingKernel) {
			n.ssh = func(sysruntest.Call) (sysrun.Result, error) {
				return sysrun.Result{}, &sysrun.ExitError{Cmd: "sshd", Code: 255}
			}
		}, "at which ports SSH listens"},
		"settings":  {func(n notingKernel) { n.write(specPath(domain(n.t, "b.test")), "{") }, "settings of some site"},
		"programs":  {func(n notingKernel) { n.write("/proc/net/udp", "0: 0100007F:XX 0 07 0 0 0 0 0 0 1\n") }, "which programs listen"},
		"bridges":   {func(n notingKernel) { n.bridges = func() ([]netip.Prefix, error) { return nil, errors.New("no") } }, "addresses of this server"},
		"addresses": {func(n notingKernel) { n.interfaces = func() ([]netip.Addr, error) { return nil, errors.New("no") } }, "addresses of this server"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNotingKernel(t)
			a, b := closedSpec(phpSite(t, "a.test"), nil, nil), phpSite(t, "b.test")
			n.apply(a)
			n.apply(b)
			n.mustEnsure()
			n.listeners(postfix)
			n.note("refused4", 20000, "127.0.0.1", "tcp", 25, 1)
			n.note("refused4", 20000, "10.0.0.5", "tcp", 3000, 1)
			if got := n.ask(a.Domain); len(got.Unknown) != 0 || !got.Refused.Here[0].Offer {
				t.Fatalf("%+v", got)
			}
			damage.do(n)
			got := n.ask(a.Domain)
			if len(got.Unknown) != 1 || !strings.Contains(got.Unknown[0], damage.want) || !strings.HasSuffix(got.Unknown[0], ".") {
				t.Errorf("unknown: %q", got.Unknown)
			}
			if len(got.Refused.Here) != 1 || got.Refused.Here[0].Offer || len(got.Refused.Away) != 1 {
				t.Errorf("%+v", got.Refused)
			}
			if got.Refused.Here[0].Use.ListenersUnknown != (name == "programs") {
				t.Errorf("%+v", got.Refused.Here[0].Use)
			}
		})
	}
}

func TestWhetherASiteHasItsRules(t *testing.T) {
	n := newNotingKernel(t)
	open, closed := phpSite(t, "a.test"), closedSpec(phpSite(t, "b.test"), nil, nil)
	n.apply(open)
	n.apply(closed)
	check := func(what, rules, problem string) {
		t.Helper()
		for _, site := range []ident.Domain{open.Domain, closed.Domain} {
			got := n.ask(site)
			if got.Rules != rules || !strings.Contains(got.Problem, problem) || (got.Problem == "") != (problem == "") {
				t.Errorf("%s, %s: %s %q", what, site, got.Rules, got.Problem)
			}
		}
	}
	n.mustEnsure()
	check("loaded", api.NetworkRulesLoaded, "")
	n.sayNetwork("a problem", true, false)
	check("loaded with a problem", api.NetworkRulesLoaded, "a problem")
	n.sayNetwork("a problem with a file of some closed site", true, true)
	check("the rules are in place", api.NetworkRulesLoaded, "")
	n.sayNetwork("", true, false)

	n.mu.Lock()
	n.elements["open"] = nil
	n.mu.Unlock()
	check("changed", api.NetworkRulesUnknown, "somebody has changed")
	n.silent = "Operation not permitted"
	check("without an answer of the kernel", api.NetworkRulesUnknown, "it is not known whether the rules are there")
	n.silent = ""
	n.flush()
	check("removed", api.NetworkRulesMissing, "somebody has removed")
	if got := n.ask(open.Domain); !got.Since.IsZero() {
		t.Errorf("notes since %s", got.Since)
	}

	n.mustEnsure()
	n.close(open, true) // its record is newer than the rules
	if got := n.ask(open.Domain); got.Rules != api.NetworkRulesUnknown || !strings.Contains(got.Problem, "settings of this site") {
		t.Errorf("a site that was closed right now: %s %q", got.Rules, got.Problem)
	}
	n.networkLock.Lock()
	n.networkTable = ""
	n.networkLock.Unlock()
	check("after a start of the agent", api.NetworkRulesUnknown, "only just started")

	n.networkLock.Lock() // a load that goes on
	defer n.networkLock.Unlock()
	if got := n.ask(closed.Domain); got.Rules != api.NetworkRulesUnknown || !strings.Contains(got.Problem, "right now") {
		t.Errorf("during a load: %s %q", got.Rules, got.Problem)
	}
}

// The page puts them beside what counts in the network. The settings of the panel can be others.
func TestTheSettingsThatTheServerHas(t *testing.T) {
	n := newNotingKernel(t)
	spec := closedSpec(proxySite(t, "app.test", "http://127.0.0.1:4000"), nil, nil)
	spec.Enabled = false
	n.apply(spec)
	n.mustEnsure()
	if got := n.ask(spec.Domain); got.Applied == nil || got.Applied.Fingerprint() != spec.Fingerprint() {
		t.Errorf("%+v, want %+v", got.Applied, spec)
	}
}

// While a site gets other exceptions, the rules have them before its record does, and the other way round when it is opened.
// Neither may be said to be loaded.
func TestExceptionsThatTheRulesDoNotHave(t *testing.T) {
	n := newNotingKernel(t)
	a := closedSpec(proxySite(t, "a.test", "http://127.0.0.1:3100"), ports(t, "3000"), networks(t, "10.0.0.5 5432", "10.9.0.0/16"))
	n.apply(a)
	n.apply(closedSpec(phpSite(t, "other.test"), ports(t, "3001"), nil))
	n.mustEnsure()
	for name, change := range map[string]func(spec *api.SiteSpec){
		"nothing":           func(*api.SiteSpec) {},
		"another port":      func(s *api.SiteSpec) { s.Network.Ports = ports(t, "3000", "3001") },
		"a port less":       func(s *api.SiteSpec) { s.Network.Ports = nil },
		"another network":   func(s *api.SiteSpec) { s.Network.Networks = networks(t, "10.0.0.5 5433", "10.9.0.0/16") },
		"the whole address": func(s *api.SiteSpec) { s.Network.Networks = networks(t, "10.0.0.5", "10.9.0.0/16") },
		"another target":    func(s *api.SiteSpec) { s.Proxy = proxySite(t, "a.test", "http://127.0.0.1:3200").Proxy },
		"open":              func(s *api.SiteSpec) { s.Network = api.NetworkSpec{} },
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

// The settings change while the kernel is asked. What is said belongs together, or it is said that it does not.
func TestSettingsThatChangeDuringALook(t *testing.T) {
	for name, times := range map[string]int{"once": 1, "all the time": 100} {
		t.Run(name, func(t *testing.T) {
			n := newNotingKernel(t)
			spec := closedSpec(phpSite(t, "a.test"), ports(t, "3000"), nil)
			n.mustRequest(spec)
			n.mustEnsure()
			changed := 0
			n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
				res, err := n.Run(ctx, c)
				if c.Path == nftProgram && c.Args[len(c.Args)-1] == "started" && changed < times {
					changed++
					spec.Network.Ports = ports(t, fmt.Sprint(3000+changed))
					n.mustRequest(spec) // which does not ask for this set
				}
				return res, err
			})
			got := n.ask(spec.Domain)
			if !slices.Equal(got.Network.Ports, spec.Network.Ports) || (got.Rules == api.NetworkRulesLoaded) != (times == 1) || (got.Problem == "") != (times == 1) {
				t.Errorf("%v, and the site has %v: %s %q", got.Network.Ports, spec.Network.Ports, got.Rules, got.Problem)
			}
		})
	}
}

func TestANoteThatCannotBeRead(t *testing.T) {
	n := newNotingKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), ports(t, "3001"), nil)
	n.apply(spec)
	n.mustEnsure()
	const good = "20000 . 127.0.0.1 . tcp . 3000 expires 6d"
	for _, element := range []string{
		"20000 . 127.0.0.1 . tcp . 3000", "20000 . 127.0.0.1 . tcp . http expires 1d", "20000 . 127.0.0.1 . tcp . 70000 expires 1d", "20000 . 1.2.3 . tcp . 3000 expires 1d",
		"20000 . 127.0.0.1 . tcp . 3000 expires", "20000 . 127.0.0.1 . tcp . 3000 expires 5x", "20000 . 127.0.0.1 . tcp . 3000 expires 99999999999999999999d",
	} {
		n.noted["refused4"] = []string{element, good}
		got := n.ask(spec.Domain)
		if got.Rules != api.NetworkRulesLoaded || got.Problem != "1 note of the kernel about the site cannot be read and is missing in the lists" || len(got.Refused.Here) != 1 || got.Since.IsZero() {
			t.Errorf("%q: %+v", element, got)
		}
	}
	n.noted["refused4"] = []string{"20001 is another one", good} // whose notes are no matter of this site
	if got := n.ask(spec.Domain); got.Problem != "" || len(got.Refused.Here) != 1 {
		t.Errorf("%+v", got)
	}
	// Another time limit, from rules before these.
	n.noted["refused4"] = []string{"20000 . 127.0.0.1 . tcp . 3000 timeout 30d expires 29d23h59m59s999ms"}
	if got := n.ask(spec.Domain); len(got.Refused.Here) != 1 || !got.Refused.Here[0].First.Equal(n.at0) {
		t.Errorf("%+v", got.Refused)
	}
}

// An empty list says that a site has reached nothing, so it needs a kernel that has said so.
func TestListsThatTheKernelDoesNotGive(t *testing.T) {
	const gone = "Error: No such file or directory"
	for name, c := range map[string]struct {
		set string
		say func(whole string) (sysrun.Result, error)
	}{
		"the table has gone since": {"started", func(string) (sysrun.Result, error) {
			return sysrun.Result{Stderr: gone}, &sysrun.ExitError{Cmd: nftProgram, Code: 1, Stderr: gone}
		}},
		"no sign of when it began": {"started", func(string) (sysrun.Result, error) {
			return sysrun.Result{Stdout: "table inet simple_panel {\n\tset started {\n\t\ttype inet_service\n\t}\n}\n"}, nil
		}},
		"a set that is cut": {"refused4", func(whole string) (sysrun.Result, error) {
			whole, _, _ = strings.Cut(whole, "}")
			return sysrun.Result{Stdout: whole}, nil
		}},
		"something else": {"refused4", func(string) (sysrun.Result, error) { return sysrun.Result{Stdout: "what?\n"}, nil }},
		"an error": {"seen6", func(string) (sysrun.Result, error) {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: nftProgram, Code: 1, Stderr: "Operation not permitted"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNotingKernel(t)
			spec := closedSpec(phpSite(t, "a.test"), ports(t, "3001"), nil)
			n.apply(spec)
			n.mustEnsure()
			n.note("refused4", 20000, "127.0.0.1", "tcp", 3000, 1)
			n.run = sysrunFunc(func(ctx context.Context, cmd sysrun.Cmd) (sysrun.Result, error) {
				res, err := n.Run(ctx, cmd)
				if cmd.Path == nftProgram && cmd.Args[len(cmd.Args)-1] == c.set {
					return c.say(res.Stdout)
				}
				return res, err
			})
			got := n.ask(spec.Domain)
			if got.Rules != api.NetworkRulesUnknown || !strings.Contains(got.Problem, "cannot be read") || !got.Since.IsZero() || len(got.Refused.Here) != 0 || len(got.Ports) != 1 {
				t.Errorf("%+v", got)
			}
		})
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

// Nobody waits for a program that hangs, and it is said which one does. What the others say is there nevertheless.
func TestProgramsThatDoNotAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		hangs            string
		within           time.Duration
		problem, unknown string
	}{
		"nft":  {nftProgram, nftWait + chainsWait, "nft, which knows the rules and what they have noted, does not answer", "send connections to its ports somewhere else"},
		"sshd": {sshd.Program, sshPortsWait, "", "because sshd or systemd does not answer"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newNotingKernel(t)
				spec := closedSpec(phpSite(t, "a.test"), ports(t, "4000"), nil)
				n.apply(spec)
				n.apply(proxySite(t, "app.test", "http://localhost:4000"))
				n.mustEnsure()
				n.run = sysrunFunc(func(ctx context.Context, cmd sysrun.Cmd) (sysrun.Result, error) {
					if cmd.Path == c.hangs {
						<-ctx.Done()
						return sysrun.Result{}, ctx.Err()
					}
					return n.Run(ctx, cmd)
				})
				began := time.Now()
				got := n.ask(spec.Domain)
				if took := time.Since(began); took != c.within {
					t.Errorf("it took %s, want %s", took, c.within)
				}
				if got.Problem != c.problem || (len(got.Unknown) == 1) != (c.unknown != "") || !strings.Contains(strings.Join(got.Unknown, ""), c.unknown) {
					t.Errorf("%q, %q", got.Problem, got.Unknown)
				}
				if len(got.Ports) != 1 || len(got.Ports[0].Use.TargetOf) != 1 {
					t.Errorf("%+v", got.Ports)
				}
			})
		})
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
		spec := closedSpec(phpSite(t, "a.test"), nil, nil)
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
				got, err := n.siteNetwork(t.Context(), api.NetworkQuery{Site: spec.Domain}, quiet)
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

// With all sets full, an answer takes a few times what nft writes, counted as all that is ever allocated for it, so that neither
// the garbage collector nor the race detector matters. networkAnswers of them, see TestManyQuestionsAtOnce, are far from
// MemoryMax of the agent.
func TestTheMemoryForAnAnswer(t *testing.T) {
	const room = 16384
	n := newNotingKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
	n.apply(spec)
	n.mustEnsure()
	if rules := n.read(networkRules); strings.Count(rules, fmt.Sprintf("size %d\n", room)) != 4 {
		t.Error("the sets have another size")
	}
	written, size := map[string]string{}, 0
	for _, set := range []string{"seen4", "seen6", "refused4", "refused6"} {
		address := map[bool]string{true: "192.168.100.100", false: "fd00:1111:2222:3333:4444:5555:6666:7777"}[strings.HasSuffix(set, "4")]
		for i := range room {
			n.note(set, 20000+i/700, address, "tcp", 10000+i%700, 1)
		}
		res, err := n.Run(t.Context(), sysrun.Cmd{Path: nftProgram, Args: []string{"list", "set", "inet", networkTable, set}})
		if err != nil {
			t.Fatal(err)
		}
		written[set] = res.Stdout
		size += len(res.Stdout)
	}
	n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		if whole := written[c.Args[len(c.Args)-1]]; c.Path == nftProgram && whole != "" {
			return sysrun.Result{Stdout: strings.Clone(whole)}, nil
		}
		return n.Run(ctx, c)
	})
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := n.ask(spec.Domain)
	runtime.ReadMemStats(&after)
	if used := int(after.TotalAlloc - before.TotalAlloc); used > 5*size || size < 3<<20 {
		t.Errorf("%d MB for %d MB of notes", used>>20, size>>20)
	}
	if !got.Reached.HereFull && !got.Reached.AwayFull || got.Refused.More != 1400-api.MaxNetworkNotes {
		t.Errorf("%d more, %+v", got.Refused.More, got.Reached.AwayFull)
	}
}

// The numbers are those of the rules.
func TestTheRoomForNotes(t *testing.T) {
	n := newNotingKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
	n.apply(spec)
	n.mustEnsure()
	rules := n.read(networkRules)
	for text, count := range map[string]int{
		fmt.Sprintf("burst %d packets", noteBurst):               3,
		fmt.Sprintf("burst %d packets", helperBurst):             1,
		"rate over 1/hour":                                       4,
		fmt.Sprintf("timeout %dd\n", int(startedFor.Hours()/24)): 1,
	} {
		if got := strings.Count(rules, text); got != count {
			t.Errorf("%q is in the rules %d times, want %d", text, got, count)
		}
	}
	for set, lasting := range map[string]time.Duration{"seen4": api.NetworkReachedFor, "seen6": api.NetworkReachedFor, "refused4": api.NetworkRefusedFor, "refused6": api.NetworkRefusedFor} {
		_, body, _ := strings.Cut(rules, "\tset "+set+" {\n")
		body, _, _ = strings.Cut(body, "}")
		if !strings.Contains(body, fmt.Sprintf("timeout %dd\n", int(lasting.Hours()/24))) {
			t.Errorf("the set %s: %s", set, body)
		}
	}

	full := func() (all [5]bool) {
		got := n.ask(spec.Domain)
		return [5]bool{got.Reached.HereFull, got.Reached.AwayFull, got.Reached.HelpersFull, got.Refused.HereFull, got.Refused.AwayFull}
	}
	expect := func(what string, want [5]bool) {
		t.Helper()
		if got := full(); got != want {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
		clear(n.noted)
	}
	expect("nothing", [5]bool{})
	for port := range 19 {
		n.note("refused4", 20000, "127.0.0.1", "tcp", 3000+port, 5)
		n.note("seen4", 20000, "10.0.0.1", "tcp", 3000+port, 5)
	}
	expect("19 at once", [5]bool{})
	for port := range 20 {
		n.note("refused4", 20000, "127.0.0.1", "tcp", 3000+2000*port, 100) // with those of the kernel's choice
		n.note("seen4", 20000, "10.0.0.1", "tcp", 3000+port, 5)
	}
	expect("20 at once", [5]bool{1: true, 3: true})
	for port := range 15 {
		n.note("refused4", 20000, "10.0.0.1", "udp", 3000+port, 5)
		n.note("refused4", 20000, "224.0.0.1", "udp", 3000+port, 5)
	}
	expect("15 to one device and 15 to many", [5]bool{}) // which the kernel counts apart
	for i := range 40 {
		n.note("refused4", 20000, "10.0.0.1", "tcp", 3000+i, i) // one an hour
		n.note("seen6", 20000, "::1", "tcp", 40000+i, 2*i)
	}
	expect("one an hour", [5]bool{})
	for i := range 5 {
		n.note("seen6", 20000, "::1", "tcp", 40000+i, 1)
	}
	expect("five helpers", [5]bool{2: true})
	n.noted["lost"] = []string{"20001 expires 29d", "200000 expires 29d"}
	expect("no room for another site", [5]bool{})
	n.noted["lost"] = []string{"20001 expires 29d", "20000 expires 29d"}
	expect("no room for it", [5]bool{true, true, true, true, true})
}

// A site can fill its lists for days. The answer stays one that a page can show.
func TestManyNotes(t *testing.T) {
	n := newNotingKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
	n.apply(spec)
	for i := range api.MaxNetworkUses + 1 {
		n.apply(proxySite(t, fmt.Sprintf("p%02d.test", i), "http://127.0.0.1:3000"))
	}
	n.mustEnsure()
	for i := range api.MaxNetworkNotes + 12 {
		n.note("refused4", 20000, "127.0.0.1", "tcp", 3000+i, i)
	}
	var listeners []string
	for i := range api.MaxNetworkUses + 5 {
		listeners = append(listeners, fmt.Sprintf("3001 0 %d program%02d /system.slice/x%02d.service", 10+i, i, i))
	}
	n.listeners(listeners...)
	got := n.ask(spec.Domain)
	if len(got.Refused.Here) != api.MaxNetworkNotes || got.Refused.More != 12 || got.Refused.Here[0].Port.String() != "3000" || got.Refused.Here[api.MaxNetworkNotes-1].Port.String() != "3111" {
		t.Errorf("%d notes and %d more, from %s to %s", len(got.Refused.Here), got.Refused.More, got.Refused.Here[0].Port, got.Refused.Here[len(got.Refused.Here)-1].Port)
	}
	if use := got.Refused.Here[0].Use; len(use.TargetOf) != api.MaxNetworkUses || !use.More {
		t.Errorf("%+v", use)
	}
	if use := got.Refused.Here[1].Use; len(use.Listeners) != api.MaxNetworkUses || !use.More {
		t.Errorf("%+v", use)
	}
	_, err := n.siteNetwork(t.Context(), api.NetworkQuery{Site: spec.Domain, Ports: make([]ident.Port, api.MaxNetworkExceptions+1)}, quiet)
	wantErr(t, err, rpc.CodeInvalid)
	_, err = n.siteNetwork(t.Context(), api.NetworkQuery{Site: spec.Domain, Networks: []api.NetworkAccess{{Network: netip.MustParsePrefix("10.0.0.9/8")}}}, quiet)
	wantErr(t, err, rpc.CodeInvalid)
	_, err = n.siteNetwork(t.Context(), api.NetworkQuery{Site: domain(t, "gone.test")}, quiet)
	wantErr(t, err, rpc.CodeConflict)
}

// Programs that only take packets, and sockets of which nobody knows to whom they belong.
func TestWhoElseListens(t *testing.T) {
	n := newNotingKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
	n.apply(spec)
	n.mustEnsure()
	n.write("/proc/net/udp", "  sl  local_address rem_address   st\n   0: 0100007F:0202 00000000:0000 07 00000000:00000000 00:00000000 00000000  107        0 900 1\n")
	n.write("/proc/net/tcp", "  sl  local_address rem_address   st\n   0: 0100007F:0203 00000000:0000 0A 00000000:00000000 00:00000000 00000000  what        0 901 1\n")
	got := n.ask(spec.Domain, "514", "515")
	if text, want := useOf(t, got.Ports), `[{"Port":"514","Use":{"Listeners":[{}]}},{"Port":"515","Use":{"Listeners":[{}],"OtherSite":true}}]`; text != want {
		t.Errorf("%s, want %s", text, want)
	}
	// The look at all processes did not come to its end.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	uses := n.usesOf(ended, n.whereabouts(), networkAsked{ports: ports(t, "514")})
	if port := uses.port(ports(t, "514")[0], spec.Domain); !port.Use.ListenersUnknown || port.Offer || !strings.Contains(strings.Join(uses.unknown, " "), "which programs listen") {
		t.Errorf("%+v, %q", port, uses.unknown)
	}
}

func TestWhatNoExceptionOpens(t *testing.T) {
	for network, want := range map[string]string{
		"10.0.0.5/32": "", "10.0.0.0/8": "", "fd00::/8": "", "100.64.0.0/10": "", "203.0.113.7/32": "", "2001:db8::1/128": "",
		"224.0.0.251/32": "multicast", "ff02::fb/128": "multicast", "255.255.255.255/32": "broadcast", "169.254.169.254/32": "secrets", "fe80::1/128": "secrets",
		"168.63.129.16/32": "only reaches the name server", "64:ff9b::a83f:8110/128": "NAT64",
		"100.100.100.200/32": "secrets", "fd00:ec2::254/128": "secrets", "64:ff9b::a00:5/128": "NAT64", "2002:a00:5::1/128": "6to4", "0.0.0.9/32": "no address of another device", "240.0.0.1/32": "no address of another device",
	} {
		if got := neverOpened(netip.MustParsePrefix(network)); (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", network, got, want)
		}
	}
}

// Whoever has waited for his turn has all the time for his own answer, or he would read that nft does not answer.
func TestWhoeverIsLateHasHisTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNotingKernel(t)
		spec := closedSpec(phpSite(t, "a.test"), nil, nil)
		n.apply(spec)
		n.mustEnsure()
		n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
			wait := map[string]time.Duration{nftProgram: nftWait / 20, sshd.Program: sshPortsWait * 9 / 10}[c.Path] // nft is asked for one set after the other
			select {
			case <-ctx.Done():
				return sysrun.Result{}, ctx.Err()
			case <-time.After(wait):
			}
			return n.Run(ctx, c)
		})
		for range networkAnswers {
			n.askingNetwork <- struct{}{}
		}
		time.AfterFunc(networkTurn-time.Millisecond, func() { <-n.askingNetwork })
		if got := n.ask(spec.Domain, "3000"); got.Rules != api.NetworkRulesLoaded || got.Problem != "" || len(got.Unknown) != 0 {
			t.Errorf("%s %q %q", got.Rules, got.Problem, got.Unknown)
		}
		n.askingNetwork <- struct{}{}
		began := time.Now()
		_, err := n.siteNetwork(t.Context(), api.NetworkQuery{Site: spec.Domain}, quiet)
		wantErr(t, err, rpc.CodeConflict)
		if took := time.Since(began); took != networkTurn {
			t.Errorf("refused after %s", took)
		}
	})
}

// A slow name server must not make sites seem to be everywhere that only have not been asked about yet.
func TestTargetsOfManySites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNotingKernel(t)
		asked := map[string]int{}
		var mu sync.Mutex
		n.asNginx = func(context.Context, string) ([]netip.Addr, bool) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.10")}, true
		}
		n.lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
			mu.Lock()
			asked[name]++
			mu.Unlock()
			time.Sleep(targetLookup / 2)
			return []netip.Addr{netip.MustParseAddr("10.0.0.10")}, ctx.Err()
		}
		var targets []siteTarget
		for i := range 160 {
			site := domain(t, fmt.Sprintf("p%03d.test", i))
			targets = append(targets, siteTarget{site: site, port: 3000, host: "one.internal"}, siteTarget{site: site, port: 3000, host: fmt.Sprintf("n%d.internal", i/2)})
		}
		began := time.Now()
		n.lookUpTargets(t.Context(), targets)
		if took := time.Since(began); took > noteLookups || len(asked) != 81 {
			t.Errorf("%d names in %s", len(asked), took)
		}
		for name, times := range asked {
			if times != 1 {
				t.Errorf("%s was looked up %d times", name, times)
			}
		}
		for _, target := range targets {
			if !target.known || len(target.addresses) != 1 {
				t.Errorf("%+v", target)
			}
		}
	})
}

// "Nobody" is a finding, and only what has been looked for and not found is one. Whatever is empty that cannot be, fails or
// takes too long, costs the button for a port, and is said.
func TestNobodyIsOnlyWhoWasLookedFor(t *testing.T) {
	const local, far = "127.0.0.1", "10.0.0.9"
	addresses := func(texts ...string) (all []netip.Addr) {
		for _, text := range texts {
			all = append(all, netip.MustParseAddr(text))
		}
		return all
	}
	nginxGets := func(n notingKernel, complete bool, texts ...string) {
		n.asNginx = func(context.Context, string) ([]netip.Addr, bool) { return addresses(texts...), complete }
	}
	remove := func(n notingKernel, path string) {
		if err := os.Remove(n.at(path)); err != nil {
			n.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		do    func(n notingKernel)
		offer bool   // whether a button is left
		far   bool   // whether the application of another site may be at the address
		why   string // in Unknown, or the site that is named
	}{
		"all is known":                {func(notingKernel) {}, true, false, ""},
		"a name leads nowhere":        {func(n notingKernel) { nginxGets(n, true) }, false, true, "b.test"},
		"nobody can look it up":       {func(n notingKernel) { nginxGets(n, false) }, false, true, "b.test"},
		"not all name servers answer": {func(n notingKernel) { nginxGets(n, false, "203.0.113.9") }, false, true, "b.test"},
		"a name that takes too long": {func(n notingKernel) {
			n.asNginx = func(ctx context.Context, _ string) ([]netip.Addr, bool) { <-ctx.Done(); return nil, false }
		}, false, true, "b.test"},
		"only nginx gets this server":   {func(n notingKernel) { nginxGets(n, true, "203.0.113.9", local) }, false, false, "b.test"},
		"only nginx gets the other one": {func(n notingKernel) { nginxGets(n, true, "::ffff:"+far) }, true, true, "b.test"},
		"only others get it": {func(n notingKernel) {
			n.lookup = func(context.Context, string) ([]netip.Addr, error) { return addresses(far), nil }
		}, true, true, "b.test"},
		"others do not answer": {func(n notingKernel) {
			nginxGets(n, true, "203.0.113.9")
			n.lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no") }
		}, true, false, ""},
		"it is in the file for names":           {func(n notingKernel) { n.write("/etc/hosts", "127.0.0.1 localhost\n"+far+"\tx APP.internal # mine\n") }, true, true, "b.test"},
		"the file for names cannot be read":     {func(n notingKernel) { remove(n, "/etc/hosts"); os.Mkdir(n.at("/etc/hosts"), 0o755) }, false, true, "b.test"},
		"this server has no address":            {func(n notingKernel) { n.interfaces = func() ([]netip.Addr, error) { return nil, nil } }, false, false, "addresses of this server"},
		"its addresses are not known":           {func(n notingKernel) { n.interfaces = func() ([]netip.Addr, error) { return nil, errors.New("no") } }, false, false, "addresses of this server"},
		"its bridges are not known":             {func(n notingKernel) { n.bridges = func() ([]netip.Prefix, error) { return nil, errors.New("no") } }, false, false, "addresses of this server"},
		"no list of the sockets for TCP":        {func(n notingKernel) { remove(n, "/proc/net/tcp") }, false, false, "which programs listen"},
		"no list of the sockets for UDP":        {func(n notingKernel) { remove(n, "/proc/net/udp") }, false, false, "which programs listen"},
		"a list of sockets that makes no sense": {func(n notingKernel) { n.write("/proc/net/tcp", "0: 0100007F:XX 0 0A 0 0 0 0 0 0 1\n") }, false, false, "which programs listen"},
		"a site without a record":               {func(n notingKernel) { remove(n, specPath(domain(n.t, "c.test"))) }, false, false, "settings of some site"},
		"a record that cannot be read":          {func(n notingKernel) { n.write(specPath(domain(n.t, "c.test")), "{") }, false, false, "settings of some site"},
		"nft does not say which chains there are": {func(n notingKernel) {
			n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
				if c.Path == nftProgram && c.Args[1] == "chains" {
					return sysrun.Result{}, &sysrun.ExitError{Cmd: nftProgram, Code: 1}
				}
				return n.Run(ctx, c)
			})
		}, false, false, "send connections"},
		"nor the old iptables":         {func(n notingKernel) { n.write("/proc/net/ip_tables_names/x", "") }, false, false, "send connections"},
		"a site that is being changed": {func(n notingKernel) { n.begin(domain(n.t, "c.test")) }, false, false, "being changed right now"},
		"no port of SSH": {func(n notingKernel) {
			n.ssh = func(sysruntest.Call) (sysrun.Result, error) {
				return sysrun.Result{Stdout: "ActiveState=inactive\n"}, nil
			}
		}, false, false, "which ports SSH listens"},
		"sshd says nothing": {func(n notingKernel) {
			n.ssh = func(sysruntest.Call) (sysrun.Result, error) {
				return sysrun.Result{}, &sysrun.ExitError{Cmd: sshd.Program, Code: 255}
			}
		}, false, false, "which ports SSH listens"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNotingKernel(t)
			n.t = t
			n.write("/etc/hosts", "127.0.0.1 localhost\n")
			n.lookup = func(context.Context, string) ([]netip.Addr, error) { return addresses("203.0.113.9"), nil }
			a := closedSpec(phpSite(t, "a.test"), nil, nil)
			n.apply(a)
			n.apply(proxySite(t, "b.test", "http://app.internal:25"))
			n.apply(phpSite(t, "c.test"))
			n.mustEnsure()
			n.listeners(postfix)
			c.do(n)
			got, err := n.siteNetwork(t.Context(), api.NetworkQuery{Site: a.Domain, Ports: ports(t, "25"), Networks: networks(t, far+" 25")}, quiet)
			if err != nil || len(got.Ports) != 1 || len(got.Networks) != 1 {
				t.Fatalf("%+v, %v", got, err)
			}
			if got.Ports[0].Offer != c.offer || got.Networks[0].Use.OtherSite != c.far {
				t.Errorf("a button for the port: %t, another site at the address: %t", got.Ports[0].Offer, got.Networks[0].Use.OtherSite)
			}
			if said := strings.Join(got.Unknown, " ") + useOf(t, got.Ports) + useOf(t, got.Networks); !strings.Contains(said, c.why) || (len(got.Unknown) > 0) != (c.why != "" && c.why != "b.test") {
				t.Errorf("nobody says why: %s", said)
			}
		})
	}
}

// What has to be so for a button. Everything begins as it is on a server with a mail server and nothing else, and each line
// changes one thing.
func TestWhatAButtonMayAllow(t *testing.T) {
	const nat = "table ip %s {\n\tchain %s {\n\t\ttype nat hook %s priority -100; policy accept;\n\t}\n}\n"
	const service = "/system.slice/postfix.service"
	const master = "/usr/lib/postfix/sbin/master"
	at := func(listeners ...string) func(n notingKernel) {
		return func(n notingKernel) { n.listeners(listeners...) }
	}
	chains := func(text string) func(n notingKernel) { return func(n notingKernel) { n.chains = text } }
	bridge := func(n notingKernel) {
		n.bridges = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")}, nil }
	}
	for name, c := range map[string]struct {
		do    func(n notingKernel)
		offer bool
		use   string // some of what the page can say
	}{
		"the mail server":     {func(notingKernel) {}, true, `{"Listeners":[{"Service":"postfix","Program":"master"}]}`},
		"the other one":       {at("25 0 7 /usr/sbin/exim4 /system.slice/exim4.service"), true, `"exim4"`},
		"at one more address": {at(postfix, "0A000005:"+postfix), true, "postfix"},
		"at all addresses":    {at("00000000:" + postfix), true, "postfix"},
		"addresses are translated after the way was chosen": {chains(fmt.Sprintf(nat, "nat", "POSTROUTING", "postrouting") + fmt.Sprintf(nat, "nat", "PREROUTING", "prerouting")), true, ""},

		"nobody listens":                         {at(), false, `"Use":{}`},
		"a bridge":                               {bridge, false, `"Bridge":true`},
		"a bridge, and nobody listens":           {func(n notingKernel) { bridge(n); n.listeners() }, false, `"Bridge":true`},
		"Docker without a bridge of its own":     {chains(fmt.Sprintf(nat, "nat", "OUTPUT", "output")), false, `"Bridge":true`},
		"the owner sends ports elsewhere":        {chains(strings.Replace(fmt.Sprintf(nat, "mine", "away", "output"), "ip", "inet", 1)), false, `"Bridge":true`},
		"the same with the old iptables":         {func(n notingKernel) { n.write("/proc/net/ip_tables_names", "filter\nnat\n") }, false, `"Bridge":true`},
		"the same for IPv6":                      {func(n notingKernel) { n.write("/proc/net/ip6_tables_names", "nat\n") }, false, `"Bridge":true`},
		"the old iptables, but only as a filter": {func(n notingKernel) { n.write("/proc/net/ip_tables_names", "filter\nmangle\n") }, true, ""},
		"addresses for several servers":          {func(n notingKernel) { n.write("/proc/net/ip_vs", "IP Virtual Server\n") }, false, `"Bridge":true`},
		"a site has its application there":       {func(n notingKernel) { n.apply(proxySite(n.t, "b.test", "http://127.0.0.1:25")) }, false, `"TargetOf":["b.test"]`},
		"at another address of this server":      {func(n notingKernel) { n.apply(proxySite(n.t, "b.test", "http://203.0.113.7:25")) }, false, `"TargetOf":["b.test"]`},
		"this site has":                          {func(n notingKernel) { n.apply(proxySite(n.t, "a.test", "http://203.0.113.7:25")) }, false, `"TargetOf":["a.test"]`},
		"another program at another address":     {at(postfix, "0A000005:25 1000 8 node /user.slice"), false, `"node"`},
		"another program for IPv6": {func(n notingKernel) {
			n.write("/proc/net/tcp6", "  sl  local_address rem_address   st\n   0: 00000000000000000000000001000000:0019 0:0 0A 0:0 00:0 0  1000 0 900 1\n")
		}, false, `{}`},
		"another program for UDP": {func(n notingKernel) {
			n.write("/proc/net/udp", "  sl  local_address rem_address   st\n   0: 00000000:0019 0:0 07 0:0 00:0 0  0 0 900 1\n")
		}, false, `{}`},
		"another site next to it":     {at(postfix, "0A000005:25 20001 8 python3 /sp.slice"), false, `"Site":"b.test"`},
		"the site itself":             {at("25 20000 8 python3 /sp.slice"), false, `"Site":"a.test"`},
		"nginx, which can pass it on": {at("25 0 7 /usr/sbin/nginx /system.slice/nginx.service"), false, `"nginx"`},
		"haproxy":                     {at("25 0 7 /usr/sbin/haproxy /system.slice/haproxy.service"), false, `"haproxy"`},
		"a site with the program and the service of it":     {at("25 20001 7 " + master + " " + service), false, `"OtherSite":true`},
		"one that is being created, with the same":          {at("25 20777 7 " + master + " " + service), false, `"OtherSite":true`},
		"this site with the same":                           {at("25 20000 7 " + master + " " + service), false, `"Site":"a.test"`},
		"another user with the same, as from a .forward":    {at("25 1000 7 " + master + " " + service), false, `"postfix"`},
		"a program with the name of it":                     {at("25 0 7 master " + service), false, `"master"`},
		"another program in its service":                    {at("25 0 7 /usr/bin/socat " + service), false, `"socat"`},
		"its program in another service":                    {at("25 0 7 " + master + " /system.slice/relay.service"), false, `"relay"`},
		"one in a container with the network of the server": {at("25 0 7 " + master + " /system.slice/docker-0123.scope"), false, `"master"`},
		"one in a container that is a service":              {at("25 0 7 " + master + " /system.slice/postfix.service/libpod-payload-0123"), false, `"postfix"`},
		"one that the owner has added to it":                {at("25 0 7 " + master + " /system.slice/system-postfix.slice/postfix@relay.service"), false, `"postfix"`},
		"one that somebody has started himself":             {at("25 0 7 " + master + " /user.slice/user-0.slice/session-1.scope"), false, `"master"`},
		"systemd, for a program that does not run yet": {func(n notingKernel) {
			n.listeners(postfix)
			if err := os.RemoveAll(n.at("/proc/7")); err != nil {
				n.t.Fatal(err)
			}
		}, false, `{}`},
		"SSH there as well": {func(n notingKernel) {
			n.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
				if c.Path == systemctl {
					return sysrun.Result{Stdout: "ActiveState=inactive\n"}, nil
				}
				return sysrun.Result{Stdout: "listenaddress 0.0.0.0:25\n"}, nil
			}
		}, false, `"SSH":true`},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNotingKernel(t)
			n.t = t
			a := closedSpec(phpSite(t, "a.test"), nil, nil)
			n.apply(a)
			n.apply(phpSite(t, "b.test"))
			n.mustEnsure()
			n.note("refused4", 20000, "127.0.0.1", "tcp", 25, 1)
			n.listeners(postfix)
			c.do(n)
			got := n.ask(a.Domain, "25")
			if len(got.Unknown) != 0 || len(got.Ports) != 1 || len(got.Refused.Here) != 1 && !strings.Contains(c.use, "a.test\"]") {
				t.Fatalf("%+v", got)
			}
			if got.Ports[0].Offer != c.offer || len(got.Refused.Here) == 1 && got.Refused.Here[0].Offer != c.offer {
				t.Errorf("a button: %t", got.Ports[0].Offer)
			}
			if text := useOf(t, got.Ports); !strings.Contains(text, c.use) {
				t.Errorf("%s, want %s", text, c.use)
			}
		})
	}
	// Whatever else is said about the port: what may be of another site has no button.
	smtp, site, other := ports(t, "25")[0], domain(t, "a.test"), domain(t, "b.test")
	for name, use := range map[string]portUse{"of another site": {sites: []ident.Domain{other}}, "of a site that has no name": {foreign: true}, "of nobody else": {}} {
		use.mail = true
		uses := networkUses{ports: map[ident.Port]*portUse{smtp: &use}}
		if got := uses.port(smtp, site); got.Offer == got.Use.OtherSite || got.Offer != (name == "of nobody else") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// At any other port, the mail server is somebody like everybody.
	n := newNotingKernel(t)
	n.apply(phpSite(t, "a.test"))
	n.mustEnsure()
	n.listeners("465 0 7 "+master+" "+service, "587 0 7 "+master+" "+service, "10025 0 7 "+master+" "+service)
	for i, port := range n.ask(domain(t, "a.test"), "465", "587", "10025").Ports {
		if port.Offer != (i < 2) {
			t.Errorf("port %s: %t", port.Port, port.Offer)
		}
	}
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
		{"127.0.0.1 valid=30s", "app.internal", 2, false},
		{"127.0.0.1:5353", "app.internal", 0, false},
		{"", "app.internal", 0, false},
	} {
		n.write(nginxConf, "    resolver "+c.servers+";\n")
		if found, complete := n.addressesForNginx(t.Context(), c.name); len(found) != c.found || complete != c.complete {
			t.Errorf("%q, %s: %v, %t", c.servers, c.name, found, complete)
		}
	}
	remove := os.Remove(n.at(nginxConf))
	if found, complete := n.addressesForNginx(t.Context(), "app.internal"); remove != nil || len(found) != 0 || complete {
		t.Errorf("without a configuration: %v, %t", found, complete)
	}
}
