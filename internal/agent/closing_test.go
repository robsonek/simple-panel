package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

func ports(t *testing.T, texts ...string) (ports []ident.Port) {
	t.Helper()
	for _, text := range texts {
		port, err := ident.ParsePort(text)
		if err != nil {
			t.Fatal(err)
		}
		ports = append(ports, port)
	}
	return ports
}

// networks reads exceptions such as "10.0.0.0/8" and "10.0.0.5 5432".
func networks(t *testing.T, texts ...string) (networks []api.NetworkAccess) {
	t.Helper()
	for _, text := range texts {
		network, port, found := strings.Cut(text, " ")
		prefix, err := ident.ParseNetwork(network)
		if err != nil {
			t.Fatal(err)
		}
		access := api.NetworkAccess{Network: prefix}
		if found {
			access.Port = &ports(t, port)[0]
		}
		networks = append(networks, access)
	}
	return networks
}

func allowing(spec api.SiteSpec, ports []ident.Port, networks []api.NetworkAccess) api.SiteSpec {
	spec.Network = api.NetworkSpec{Ports: ports, Networks: networks}
	return spec
}

func (n *netKernel) request(spec api.SiteSpec) (said []string, err error) {
	n.t.Helper()
	_, err = n.applyRequested(n.t.Context(), api.SiteApply{SiteSpec: spec}, func(m string) { said = append(said, m) })
	return said, err
}

func (n *netKernel) mustRequest(spec api.SiteSpec) []string {
	n.t.Helper()
	said, err := n.request(spec)
	if err != nil {
		n.t.Fatal(err)
	}
	return said
}

// What an exception covers that another one has as well is left out: nft refuses the whole file otherwise.
func TestTheExceptionsOfSites(t *testing.T) {
	n := newNetKernel(t)
	a := allowing(phpSite(t, "a.test"), ports(t, "3000", "25"), networks(t,
		"10.0.0.0/8 5432", "10.0.0.5 5432", "10.0.0.5 6379", "192.168.1.0/24", "192.168.1.7", "192.168.1.7 22", "192.168.0.0/16 22", "fd00:1::/64", "fd00:1::5 80", "fd00:2::1 5432", "100.64.0.9"))
	b := proxySite(t, "b.test", "http://localhost:3100")
	c := allowing(proxySite(t, "c.test", "http://10.0.0.9:8080"), nil, networks(t, "10.0.0.9 8080"))
	d := proxySite(t, "d.test", "http://app.example.com:8080")
	e := proxySite(t, "e.test", "http://[fd00:3::1]:8080")
	for _, spec := range []api.SiteSpec{a, b, c, d, e} {
		n.mustRequest(spec)
	}
	golden(t, "network-exceptions.nft", []byte(n.read(networkRules)))
}

func TestWhereAProxySiteReachesItsTarget(t *testing.T) {
	for target, want := range map[string]string{
		"http://localhost:3000":              "127.0.0.1 ::1",
		"http://127.0.0.1:3000":              "127.0.0.1",
		"http://[::1]:3000":                  "::1",
		"http://0.0.0.0:3000":                "127.0.0.1 ::1",
		"http://[::]:3000":                   "127.0.0.1 ::1",
		"http://[::ffff:10.0.0.5]:3000":      "10.0.0.5",
		"https://10.0.0.5:3000":              "10.0.0.5",
		"http://app.example.com:3000":        "",
		"http://[64:ff9b::a9fe:a9fe]:3000":   "", // the secrets of a cloud, by NAT64
		"http://[2002:a9fe:a9fe::1]:3000":    "",
		"http://168.63.129.16:80":            "",
		"http://[64:ff9b::a83f:8110]:80":     "",
		"http://100.100.100.200:80":          "", // the secrets of clouds, from before they were refused
		"http://[::ffff:100.100.100.200]:80": "",
		"http://[fd20:ce::254]:80":           "",
		"http://[2001:db8::1]:3000":          "2001:db8::1",
		"http://203.0.113.7:3000":            "203.0.113.7",
		"http://[64:ff9b::203.0.113.7]:300":  "64:ff9b::cb00:7107",
	} {
		addresses, port, err := reachableTarget(proxySite(t, "a.test", target))
		var got []string
		for _, address := range addresses {
			got = append(got, address.String())
		}
		if err != nil || strings.Join(got, " ") != want || want != "" && port.String() == "" {
			t.Errorf("%s: %q, port %s, %v", target, got, port, err)
		}
	}
}

// A new site is closed before anything of it runs, and depends on the rules only once they are there. Its exceptions change in
// the same way.
func TestASiteIsClosedBeforeItRuns(t *testing.T) {
	n := newNetKernel(t)
	spec := allowing(phpSite(t, "a.test"), ports(t, "3000"), nil)
	bound, started := false, false
	n.before = func(line string) {
		switch {
		case strings.Contains(line, "daemon-reload") && n.dropIns(spec) > 0 && !bound:
			bound = true
			if n.reach(20000) != "closed 3000" {
				t.Error("the site depends on rules that are not there yet")
			}
		case strings.Contains(line, "restart") && strings.Contains(line, "sp-fpm"):
			started = true
			if !bound {
				t.Error("PHP starts before the site is closed")
			}
		}
	}
	n.mustRequest(spec)
	n.before = nil
	if !bound || !started || n.dropIns(spec) != 3 || n.reach(20000) != "closed 3000" {
		t.Errorf("bound: %t, started: %t, %d drop-ins, %s", bound, started, n.dropIns(spec), n.reach(20000))
	}
	other := allowing(spec, ports(t, "3001"), nil)
	if said := n.mustRequest(other); !slices.Contains(said, "Changing what the site reaches in the network") {
		t.Errorf("%q", said)
	}
	if n.reach(20000) != "closed 3001" {
		t.Errorf("it is %s", n.reach(20000))
	}
	// Applied again, it says nothing about the network.
	if said := n.mustRequest(other); slices.ContainsFunc(said, func(m string) bool { return strings.Contains(m, "network") }) {
		t.Errorf("%q", said)
	}
}

// Whatever fails, the rules are those of the record of the site afterwards.
func TestAChangeThatFailsLeavesTheSiteAsItWas(t *testing.T) {
	for name, fail := range map[string]func(n *netKernel){
		"nft refuses the rules": func(n *netKernel) { n.refuse = "no" },
		"nginx refuses":         func(n *netKernel) { n.fail["nginx -t"] = "no" },
		"the unit does not start": func(n *netKernel) {
			n.running[networkUnit] = false
			n.fail["start "+networkUnit] = "no"
		},
	} {
		n := newNetKernel(t)
		before := allowing(phpSite(t, "a.test"), ports(t, "3000"), nil)
		n.mustRequest(before)
		after := allowing(before, ports(t, "3000", "3001"), nil)
		after.Aliases = []ident.Domain{domain(t, "alias.test")} // for which nginx has to be tested
		fail(n)
		if _, err := n.request(after); err == nil {
			t.Fatalf("%s: it has worked", name)
		} else if _, ok := errors.AsType[*rpc.Error](err); !ok {
			t.Errorf("%s: nobody gets to read why: %v", name, err)
		}
		clear(n.fail)
		n.refuse = ""
		if n.reach(20000) != "closed 3000" || n.dropIns(before) != 3 {
			t.Errorf("%s: it is %s, with %d drop-ins", name, n.reach(20000), n.dropIns(before))
		}
		if record, err := n.loadSpec(specPath(before.Domain)); err != nil || record.Fingerprint() != before.Fingerprint() {
			t.Errorf("%s: the record has changed: %v", name, err)
		}
	}
}

// A site that could not be created is no site, and nobody else would find its files.
func TestANewSiteThatFails(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.fail["nginx -t"] = "no"
	if _, err := n.request(spec); err == nil {
		t.Fatal("it has worked")
	}
	if left, err := filepath.Glob(n.at(unitDir) + "/*.d/simple-panel-network.conf"); err != nil || len(left) > 0 {
		t.Errorf("%v, %v", left, err)
	}
	clear(n.fail)
	delete(n.running, networkUnit) // as on a server without a site before
	n.reset()
	n.run = n
	n.mustRequest(spec)
	if n.dropIns(spec) != 3 {
		t.Errorf("%d drop-ins", n.dropIns(spec))
	}
	if all := strings.Join(n.lines(), "\n"); !strings.Contains(all, "start "+networkUnit) || strings.Contains(all, "--no-block start") {
		t.Errorf("systemd was asked to start what the site does not have yet: %s", all)
	}
	if err := n.delete(spec); err != nil {
		t.Fatal(err)
	}
	n.mustEnsure()
	if left, err := filepath.Glob(n.at(unitDir) + "/*.d/simple-panel-network.conf"); err != nil || len(left) > 0 || strings.Contains(n.read(networkRules), "20000 . ") {
		t.Errorf("after the deletion: %v, %v", left, err)
	}
}

// On a server that takes no rules any more, only what a site reaches stays as it is.
func TestASiteOnAServerWithoutRules(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	changed := spec
	changed.PHP = new(*spec.PHP)
	changed.PHP.MemoryMB++
	if said := n.mustRequest(changed); !slices.ContainsFunc(said, func(m string) bool { return strings.Contains(m, "could not be checked") }) || n.dropIns(spec) != 3 {
		t.Errorf("%q, %d drop-ins", said, n.dropIns(spec))
	}
	// One that is off stays off without the rules.
	n.refuse, n.broken = "", ""
	off := changed
	off.Enabled = false
	n.mustRequest(off)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	n.networkContent = "" // and the agent has started since
	if _, err := n.request(changed); err == nil || !strings.Contains(err.Error(), "the site was not changed") {
		t.Errorf("a site was turned on without its rules: %v", err)
	}
	if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record.Enabled || n.running[fpmUnit(spec.User.String())+".service"] {
		t.Errorf("%+v, %v", record, err)
	}
	renamed := off // nothing of it starts, so it can get other settings
	renamed.Aliases = []ident.Domain{domain(t, "alias.test")}
	n.mustRequest(renamed)
	n.refuse, n.broken = "", ""
	n.mustRequest(changed)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	if _, err := n.request(allowing(changed, ports(t, "3000"), nil)); err == nil || !strings.Contains(err.Error(), "Operation not supported") {
		t.Errorf("an exception that is not there: %v", err)
	}
}

func TestExceptionsAtPortsOfTheKernel(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	if _, err := n.request(allowing(spec, ports(t, "40000"), nil)); err == nil || !strings.Contains(err.Error(), "32768 to 60999") {
		t.Errorf("%v", err)
	}
	// One that the site has already stays when the range of the server changes.
	closed := allowing(spec, ports(t, "3000"), nil)
	n.mustRequest(closed)
	n.write(portRange, "1024 65535\n")
	closed.Aliases = []ident.Domain{domain(t, "alias.test")}
	n.mustRequest(closed)
	closed.Network.Ports = ports(t, "3000", "3001")
	if _, err := n.request(closed); err == nil {
		t.Error("a new one was allowed")
	}
}

// The page of a site shows a file that is missing or changed, and applying the site writes it again.
func TestTheFilesOfASite(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	if err := n.renewNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state := n.status(spec); len(state.Drift) > 0 || len(state.Warnings) > 0 {
		t.Errorf("%q, %q", state.Drift, state.Warnings)
	}
	path := networkDropIns(spec.User.String(), 20000)[0].path
	n.write(path, "[Unit]\n")
	if err := os.Remove(n.at(networkDropIns(spec.User.String(), 20000)[1].path)); err != nil {
		t.Fatal(err)
	}
	n.mustEnsure() // nobody has asked for that, so it stays
	if state := n.status(spec); len(state.Drift) != 2 || !slices.Contains(state.ByHand, path) {
		t.Errorf("%q, by hand %q", state.Drift, state.ByHand)
	}
	n.mustRequest(spec)
	if state := n.status(spec); len(state.Drift) > 0 {
		t.Errorf("%q", state.Drift)
	}
	n.networkIdle = []string{"b.test"} // which is no matter of this site
	if state := n.status(spec); len(state.Warnings) != 0 {
		t.Errorf("%q", state.Warnings)
	}
	for want, set := range map[string]func(){
		"still does not start":       func() { n.networkIdle = []string{"b.test", "a.test"} },
		"cannot be loaded again: no": func() { n.networkAway = "no" },
		"is not known yet":           func() { n.networkLooked = false },
	} {
		n.networkIdle, n.networkAway, n.networkLooked = nil, "", true
		set()
		// The user of the site does not get to read it.
		if state := n.status(spec); len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], want) || !slices.Contains(state.OfServer, state.Warnings[0]) {
			t.Errorf("%q, want %q, of the server: %q", state.Warnings, want, state.OfServer)
		}
	}
	n.networkProblem = "the rules are missing"
	if state := n.status(spec); len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "the rules are missing") {
		t.Errorf("%q", state.Warnings)
	}
}

// Also with a port that this server would not let a new site have, and with a word about each: on another server, something
// else may be there.
func TestASiteThatIsBroughtBackKeepsItsExceptions(t *testing.T) {
	s, _, _ := backupServer(t)
	n := &netKernel{server: s}
	n.run = n
	n.write(nftProgram, "")
	n.write(portRange, "60000\t60999\n")
	spec := allowing(phpSite(t, "a.test"), ports(t, "40000"), networks(t, "10.0.0.5 5432"))
	n.mustRequest(spec)
	s.backUp(t)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	n.mustEnsure()
	n.write(portRange, "32768\t60999\n")
	var said []string
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, func(m string) { said = append(said, m) }); err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(said, "\n"); !strings.Contains(all, "port 40000 of this server; 10.0.0.5 port 5432") {
		t.Errorf("nobody says what it reaches: %s", all)
	}
	record, err := s.loadSpec(specPath(spec.Domain))
	if err != nil || record.Fingerprint() != spec.Fingerprint() {
		t.Errorf("%+v, %v", record, err)
	}
	if table, _ := n.loaded(); n.dropIns(spec) != 3 || !strings.Contains(table, ". 40000 }") || !strings.Contains(table, ". 10.0.0.5/32 . 5432 }") {
		t.Errorf("%d drop-ins, %s", n.dropIns(spec), table)
	}
}

// A change whose caller has gone is taken back nevertheless.
func TestAChangeThatIsCancelled(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n.run = sysrunFunc(func(of context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		if c.Path == nginxProgram && slices.Contains(c.Args, "-t") && n.reach(20000) == "closed 3000" {
			cancel()
		}
		if err := of.Err(); err != nil {
			return sysrun.Result{}, err
		}
		return n.Run(of, c)
	})
	closed := allowing(spec, ports(t, "3000"), nil)
	closed.Aliases = []ident.Domain{domain(t, "alias.test")}
	if _, err := n.applySite(overwriting(ctx, quiet), closed, quiet); err == nil || ctx.Err() == nil {
		t.Fatalf("%v, %v", err, ctx.Err())
	}
	if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record.Network.Ports != nil || n.reach(20000) != "closed" || n.dropIns(spec) != 3 {
		t.Errorf("%+v %v, %s, %d drop-ins", record, err, n.reach(20000), n.dropIns(spec))
	}
}

// The rules have where the application of a site listens.
func TestANewTargetNeedsTheRules(t *testing.T) {
	n := newNetKernel(t)
	proxy := func(target string) api.SiteSpec {
		return proxySite(t, "a.test", target)
	}
	n.mustRequest(proxy("http://127.0.0.1:3000"))
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	if _, err := n.request(proxy("http://127.0.0.1:3001")); err == nil || !strings.Contains(err.Error(), "Operation not supported") {
		t.Errorf("%v", err)
	}
	if said := n.mustRequest(proxy("https://127.0.0.1:3000")); slices.ContainsFunc(said, func(m string) bool { return strings.Contains(m, "Changing what") }) {
		t.Errorf("the address is the same: %q", said)
	}
}

// What was not changed needs no word about setting it back.
func TestNothingToSetBack(t *testing.T) {
	for name, prepare := range map[string]func(n *netKernel){
		"no nft": func(n *netKernel) {
			if err := os.Remove(n.at(nftProgram)); err != nil {
				t.Fatal(err)
			}
		},
		"no rules at all": func(n *netKernel) { n.refuse, n.broken = "Operation not supported", "Operation not supported" },
		"the load alone":  func(n *netKernel) { n.broken = "Operation not supported" },
	} {
		t.Run(name, func(t *testing.T) {
			n := newNetKernel(t)
			n.t = t
			spec := phpSite(t, "a.test")
			n.apply(spec)
			n.mustEnsure()
			prepare(n)
			_, err := n.request(allowing(spec, ports(t, "3000"), nil))
			if err == nil || strings.Contains(err.Error(), "set back") || !strings.Contains(err.Error(), "the site was not changed") {
				t.Errorf("%v", err)
			}
		})
	}
}

// Whoever has taken over the panel asks for whatever he wants. Nothing is written, and nft is not asked.
func TestTheAgentChecksTheExceptions(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	many := make([]string, api.MaxNetworkExceptions+1)
	for i := range many {
		many[i] = fmt.Sprint(3000 + i)
	}
	for name, asked := range map[string]api.SiteSpec{
		"this server itself": allowing(spec, nil, []api.NetworkAccess{{Network: netip.MustParsePrefix("127.0.0.0/8")}}),
		"everything":         allowing(spec, nil, []api.NetworkAccess{{Network: netip.MustParsePrefix("0.0.0.0/0")}}),
		"secrets of a cloud": allowing(spec, nil, []api.NetworkAccess{{Network: netip.MustParsePrefix("100.100.100.200/32")}}),
		"too many":           allowing(spec, ports(t, many...), nil),
	} {
		n.reset()
		n.run = n
		_, loads := n.loaded()
		_, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: asked}, quiet)
		wantErr(t, err, rpc.CodeInvalid)
		if _, now := n.loaded(); now != loads || len(n.lines()) > 0 || n.reach(20000) != "closed" {
			t.Errorf("%s: something was done: %q", name, n.lines())
		}
	}
}

// Whoever turns a site off is not asked about its network. SSH sessions go on, so nothing of it may open.
func TestASiteThatIsTurnedOffGetsNoWiderNetwork(t *testing.T) {
	const kept = "Not opened in the network: "
	for name, tt := range map[string]struct {
		there, asked func(api.SiteSpec) api.SiteSpec
		want         string // see reach
		says         string // what is not opened, or ""
	}{
		"a port more": {func(s api.SiteSpec) api.SiteSpec { return allowing(s, ports(t, "25"), nil) },
			func(s api.SiteSpec) api.SiteSpec { return allowing(s, ports(t, "25", "3000"), nil) }, "closed 25", "port 3000 of this server"},
		"a network more": {func(s api.SiteSpec) api.SiteSpec { return allowing(s, nil, nil) },
			func(s api.SiteSpec) api.SiteSpec {
				return allowing(s, nil, networks(t, "10.0.0.0/8", "10.1.0.5 5432"))
			}, "closed", "10.0.0.0/8, 10.1.0.5 port 5432"},
		"a larger network": {func(s api.SiteSpec) api.SiteSpec { return allowing(s, nil, networks(t, "10.0.0.5 5432")) },
			func(s api.SiteSpec) api.SiteSpec { return allowing(s, nil, networks(t, "10.0.0.0/8")) }, "closed", "10.0.0.0/8"},
		"a port less": {func(s api.SiteSpec) api.SiteSpec { return allowing(s, ports(t, "25", "3000"), nil) },
			func(s api.SiteSpec) api.SiteSpec { return allowing(s, ports(t, "25"), nil) }, "closed 25", ""},
		"no exceptions": {func(s api.SiteSpec) api.SiteSpec { return s }, func(s api.SiteSpec) api.SiteSpec { return s }, "closed", ""},
	} {
		n := newNetKernel(t)
		n.mustRequest(phpSite(t, "other.test"))
		spec := phpSite(t, "a.test")
		n.mustRequest(tt.there(spec))
		n.mustEnsure()
		request := func(asked api.SiteSpec, noWider bool) (said []string) {
			t.Helper()
			if _, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: asked, Existing: true, NoWiderNetwork: noWider}, func(m string) { said = append(said, m) }); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return said
		}
		off := tt.asked(spec)
		off.Enabled = false
		off.PHP = new(*spec.PHP)
		off.PHP.MemoryMB++
		for range 2 { // the panel sends a request again after a restart
			said := strings.Join(request(off, true), "|")
			if strings.Contains(said, kept+tt.says+". ") != (tt.says != "") || tt.says == "" && strings.Contains(said, kept) {
				t.Errorf("%s: it says %s", name, said)
			}
			record, err := n.loadSpec(specPath(spec.Domain))
			if err != nil || record.Enabled || record.PHP.MemoryMB != off.PHP.MemoryMB {
				t.Errorf("%s: the rest is not there: %+v, %v", name, record, err)
			} else if reachOf(record) != tt.want || len(record.Network.Networks) > 0 {
				t.Errorf("%s: the record says %s, and %s", name, reachOf(record), record.Network.Texts())
			} else if same := record.Fingerprint() == off.Fingerprint(); same != (tt.says == "") {
				t.Errorf("%s: the panel sees no difference: %t", name, same)
			}
			n.mustEnsure() // as after a start of the agent
			if got := n.reach(20001); got != tt.want {
				t.Errorf("%s: the site is %s", name, got)
			}
		}
		// Of an earlier panel, or with a code: all of it counts.
		request(off, false)
		if got, want := n.reach(20001), reachOf(&off); got != want {
			t.Errorf("%s, without the field: %s, want %s", name, got, want)
		}
	}
}

// What a site had cannot be told then, so nothing opens.
func TestNothingOpensWithARecordThatCannotBeRead(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(allowing(spec, nil, nil))
	n.mustEnsure()
	n.write(specPath(spec.Domain), "{")
	off := spec
	off.Enabled = false
	if _, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: off, Existing: true, NoWiderNetwork: true}, quiet); err == nil {
		t.Error("it was applied")
	}
	if n.reach(20000) != "closed" || n.read(specPath(spec.Domain)) != "{" {
		t.Errorf("the site is %s", n.reach(20000))
	}
}

// Nothing could be written, so nothing has changed, and the owner reads why.
func TestAChangeWithAFullDisk(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	n.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
		if strings.Contains(path, "/fpm/") {
			return &fs.PathError{Op: "write", Path: path, Err: syscall.ENOSPC}
		}
		return sysrun.WriteFile(path, data, mode, uid, gid)
	}
	closed := allowing(spec, ports(t, "3000"), nil)
	closed.PHP = new(*spec.PHP)
	closed.PHP.MemoryMB++
	const full = "failed: the disk of the server is full, so the site was not changed"
	if _, err := n.request(closed); err == nil || err.Error() != full {
		t.Errorf("%v", err)
	}
	if n.reach(20000) != "closed" || n.dropIns(spec) != 3 {
		t.Errorf("it is %s, with %d drop-ins", n.reach(20000), n.dropIns(spec))
	}
}

// On a server that can load no rules, a new site is not there at all afterwards, and its owner reads why.
func TestANewSiteThatCannotBeClosed(t *testing.T) {
	n := newNetKernel(t)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	spec := phpSite(t, "a.test")
	_, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: spec, New: true}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "the site was not created") || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("%v", err)
	}
	if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record != nil || n.dropIns(spec) != 0 {
		t.Errorf("something is left: %+v, %v, %d drop-ins", record, err, n.dropIns(spec))
	}
}

// What cannot be found out about the files of a site says nothing about the rules, so others can still be made.
func TestAFileOfASiteThatCannotBeRead(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	if err := n.renewNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	path := n.at(networkDropIns(spec.User.String(), 20000)[0].path)
	if err := errors.Join(os.Remove(path), os.Symlink(path, path)); err != nil { // reading it is an error, and it is not missing
		t.Fatal(err)
	}
	if err := n.reportNetwork(); err == nil {
		t.Fatal("the file can be read")
	}
	inPlace := func(when string) {
		t.Helper()
		if s := n.machine(); s.NetworkProblem == "" || !s.NetworkInPlace || s.NetworkIdle != "" {
			t.Errorf("%s: %+v", when, s)
		}
	}
	inPlace("after a look")
	// Another one is made nevertheless, and so it stays after the next renewal. The one with the file is not.
	other := phpSite(t, "b.test")
	n.mustRequest(allowing(other, nil, nil))
	if n.reach(20001) != "closed" || n.dropIns(other) != 3 {
		t.Errorf("b.test is %s, with %d files", n.reach(20001), n.dropIns(other))
	}
	if err := n.renewNetwork(t.Context()); err == nil {
		t.Error("nobody tries it again")
	}
	inPlace("after a renewal")
	if state := n.status(allowing(other, nil, nil)); !slices.ContainsFunc(state.Warnings, func(text string) bool {
		return strings.Contains(text, "If that is about this site, it could start without them after a restart of the server.") && slices.Contains(state.OfServer, text)
	}) {
		t.Errorf("%q, of the server %q", state.Warnings, state.OfServer)
	}
	if _, err := n.request(allowing(spec, ports(t, "25"), nil)); err == nil {
		t.Error("a change of the site itself says nothing")
	}
	n.networkAway = "nft says no" // that is worse
	if s := n.machine(); s.NetworkInPlace || !strings.Contains(s.NetworkProblem, "nft says no") {
		t.Errorf("%+v", s)
	}
	n.networkAway = ""
	n.write(specPath(spec.Domain), "{")
	if err := n.reportNetwork(); err == nil {
		t.Fatal("the record can be read")
	}
	if s := n.machine(); s.NetworkInPlace {
		t.Errorf("without a record, no rules can be made: %+v", s)
	}
}
