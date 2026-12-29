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

func closedSpec(spec api.SiteSpec, ports []ident.Port, networks []api.NetworkAccess) api.SiteSpec {
	spec.Network = api.NetworkSpec{Closed: true, Ports: ports, Networks: networks}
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
	a := closedSpec(phpSite(t, "a.test"), ports(t, "3000", "25"), networks(t,
		"10.0.0.0/8 5432", "10.0.0.5 5432", "10.0.0.5 6379", "192.168.1.0/24", "192.168.1.7", "192.168.1.7 22", "192.168.0.0/16 22", "fd00:1::/64", "fd00:1::5 80", "fd00:2::1 5432", "100.64.0.9"))
	b := closedSpec(proxySite(t, "b.test", "http://localhost:3100"), nil, nil)
	c := closedSpec(proxySite(t, "c.test", "http://10.0.0.9:8080"), nil, networks(t, "10.0.0.9 8080"))
	d := closedSpec(proxySite(t, "d.test", "http://app.example.com:8080"), nil, nil)
	e := closedSpec(proxySite(t, "e.test", "http://[fd00:3::1]:8080"), nil, nil)
	f := proxySite(t, "f.test", "http://127.0.0.1:3200") // open
	for _, spec := range []api.SiteSpec{a, b, c, d, e, f} {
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

// A site is closed before anything of it runs with its new settings, and depends on the rules only once they are there. It is
// opened the other way round.
func TestASiteIsClosedAndOpened(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	n.reset()
	n.run = n
	closed := closedSpec(spec, ports(t, "3000"), nil)
	loads, bound, started := 0, false, false
	n.before = func(line string) {
		switch {
		case strings.Contains(line, "daemon-reload") && n.dropIns(spec) > 0 && !bound:
			bound = true
			table, now := n.loaded()
			if !strings.Contains(table, "20000 . 20000") || now == loads {
				t.Error("the site depends on rules that are not there yet")
			}
		case strings.Contains(line, "restart") && strings.Contains(line, "sp-fpm"):
			started = true
			if !bound {
				t.Error("PHP starts before the site is closed")
			}
		}
	}
	_, loads = n.loaded()
	closed.PHP = new(*spec.PHP)
	closed.PHP.MemoryMB++
	if said := n.mustRequest(closed); !slices.Contains(said, "Closing the network of the site") {
		t.Errorf("%q", said)
	}
	n.before = nil
	if table, _ := n.loaded(); !bound || n.dropIns(spec) != 3 || !strings.Contains(table, "ports { 20000 . 3000 }") {
		t.Errorf("bound: %t, started: %t, %d drop-ins, %s", bound, started, n.dropIns(spec), table)
	}
	if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record.Fingerprint() != closed.Fingerprint() {
		t.Errorf("the record is another one: %v", err)
	}

	other := closed
	other.Network.Ports = ports(t, "3001")
	if said := n.mustRequest(other); !slices.Contains(said, "Changing what the site reaches in the network") {
		t.Errorf("%q", said)
	}
	if table, _ := n.loaded(); strings.Contains(table, "20000 . 3000 }") || !strings.Contains(table, "20000 . 3001 }") {
		t.Errorf("the exceptions are not the new ones: %s", table)
	}
	// Applied again, it says nothing about the network.
	if said := n.mustRequest(other); slices.ContainsFunc(said, func(m string) bool { return strings.Contains(m, "network") }) {
		t.Errorf("%q", said)
	}

	if said := n.mustRequest(spec); !slices.Contains(said, "Opening the network of the site") {
		t.Errorf("%q", said)
	}
	if table, _ := n.loaded(); n.dropIns(spec) != 0 || strings.Contains(table, "reject") || !strings.Contains(table, "open { 20000 }") {
		t.Errorf("%d drop-ins, %s", n.dropIns(spec), table)
	}
}

// Whatever fails, the rules are those of the record of the site afterwards.
func TestAClosingThatFailsLeavesTheSiteAsItWas(t *testing.T) {
	open := func(n *netKernel, spec api.SiteSpec) string {
		if table, _ := n.loaded(); n.dropIns(spec) != 0 || strings.Contains(table, "reject") {
			return "it is closed"
		}
		return ""
	}
	closed := func(n *netKernel, spec api.SiteSpec) string {
		if table, _ := n.loaded(); n.dropIns(spec) != 3 || !strings.Contains(table, "ports { 20000 . 3000 }") || strings.Contains(table, "3001") {
			return "it is not closed as before"
		}
		return ""
	}
	for name, c := range map[string]struct {
		from, to func(api.SiteSpec) api.SiteSpec
		fail     func(n *netKernel)
		left     func(*netKernel, api.SiteSpec) string
	}{
		"nft refuses the rules": {nil, func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, nil, nil) }, func(n *netKernel) { n.refuse = "no" }, open},
		"nginx refuses":         {nil, func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, nil, nil) }, func(n *netKernel) { n.fail["nginx -t"] = "no" }, open},
		"the unit does not start": {nil, func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, nil, nil) }, func(n *netKernel) {
			n.running[networkUnit] = false
			n.fail["start "+networkUnit] = "no"
		}, open},
		"another exception": {func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "3000"), nil) },
			func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "3000", "3001"), nil) }, func(n *netKernel) { n.fail["nginx -t"] = "no" }, closed},
		"an opening": {func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "3000"), nil) },
			func(s api.SiteSpec) api.SiteSpec { return s }, func(n *netKernel) { n.fail["nginx -t"] = "no" }, closed},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNetKernel(t)
			n.t = t
			spec := phpSite(t, "a.test")
			before := spec
			if c.from != nil {
				before = c.from(spec)
			}
			n.mustRequest(before)
			n.mustEnsure()
			after := c.to(spec)
			after.Aliases = []ident.Domain{domain(t, "alias.test")} // for which nginx has to be tested
			c.fail(n)
			if _, err := n.request(after); err == nil {
				t.Fatal("it has worked")
			} else if _, ok := errors.AsType[*rpc.Error](err); !ok {
				t.Errorf("nobody gets to read why: %v", err)
			}
			clear(n.fail)
			n.refuse = ""
			if wrong := c.left(n, spec); wrong != "" {
				table, _ := n.loaded()
				t.Errorf("%s: %d drop-ins, %s", wrong, n.dropIns(spec), table)
			}
			if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record.Fingerprint() != before.Fingerprint() {
				t.Errorf("the record has changed: %v", err)
			}
		})
	}
}

// A site that could not be created is no site, and nobody else would find its files.
func TestANewClosedSiteThatFails(t *testing.T) {
	n := newNetKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
	n.fail["nginx -t"] = "no"
	if _, err := n.request(spec); err == nil {
		t.Fatal("it has worked")
	}
	if left, err := filepath.Glob(n.at(unitDir) + "/*.d/simple-panel-network.conf"); err != nil || len(left) > 0 {
		t.Errorf("%v, %v", left, err)
	}
	clear(n.fail)
	delete(n.running, networkUnit) // as on a server on which no site was closed before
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

// On a server that takes no rules any more, a closed site can at least be opened, and its other settings can be changed.
func TestAClosedSiteOnAServerWithoutRules(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	closed := closedSpec(spec, nil, nil)
	n.mustRequest(closed)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	changed := closed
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
	if _, err := n.request(changed); err == nil || !strings.Contains(err.Error(), "so it was not changed") {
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
	other := changed
	other.Network.Ports = ports(t, "3000")
	if _, err := n.request(other); err == nil || !strings.Contains(err.Error(), "Operation not supported") {
		t.Errorf("an exception that is not there: %v", err)
	}
	if _, err := n.request(spec); err == nil || n.dropIns(spec) != 0 {
		t.Errorf("%v, %d drop-ins", err, n.dropIns(spec))
	}
	if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record.Network.Closed {
		t.Errorf("%+v, %v", record, err)
	}
}

func TestExceptionsAtPortsOfTheKernel(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	if _, err := n.request(closedSpec(spec, ports(t, "40000"), nil)); err == nil || !strings.Contains(err.Error(), "32768 to 60999") {
		t.Errorf("%v", err)
	}
	// One that the site has already stays when the range of the server changes.
	closed := closedSpec(spec, ports(t, "3000"), nil)
	n.mustRequest(closed)
	n.write(portRange, "1024 65535\n")
	closed.Aliases = []ident.Domain{domain(t, "alias.test")}
	n.mustRequest(closed)
	closed.Network.Ports = ports(t, "3000", "3001")
	if _, err := n.request(closed); err == nil {
		t.Error("a new one was allowed")
	}
}

// The page of a closed site shows a file that is missing or changed, and applying the site writes it again.
func TestTheFilesOfAClosedSite(t *testing.T) {
	n := newNetKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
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
	spec := closedSpec(phpSite(t, "a.test"), ports(t, "40000"), networks(t, "10.0.0.5 5432"))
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

// Whatever is wrong with the rules, everything else of a site that is opened gets its new settings, and what is wrong with
// another site is not its matter.
func TestTheRestOfASiteThatCannotBeOpened(t *testing.T) {
	n := newNetKernel(t)
	n.write("/etc/cron.d/.placeholder", "")
	n.running["cron.service"] = true
	if err := os.Symlink("/usr/share/zoneinfo/UTC", n.at("/etc/localtime")); err != nil {
		t.Fatal(err)
	}
	spec := phpSite(t, "a.test")
	closed := closedSpec(spec, nil, nil)
	n.mustRequest(closed)
	if err := n.applyCron(closed, cronJob(t, 1, "* * * * *", "true", true)); err != nil {
		t.Fatal(err)
	}
	n.mustSetPrograms(closed, []string{"queue 1 php queue.php"})
	table := cronTablePath(spec.User.String())
	if there, err := n.exists(table); err != nil || !there || !n.running[unitOfProgram(spec, "queue")] {
		t.Fatalf("%t %v, %v", there, err, n.running)
	}
	off := spec
	off.Enabled = false
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	_, err := n.request(off)
	if err == nil || !strings.Contains(err.Error(), "may still be closed") {
		t.Errorf("%v", err)
	}
	if there, err := n.exists(table); err != nil || there || n.running[unitOfProgram(spec, "queue")] || n.dropIns(spec) != 0 {
		t.Errorf("the site is off, and the jobs are there: %t %v, the program runs: %t, %d drop-ins", there, err, n.running[unitOfProgram(spec, "queue")], n.dropIns(spec))
	}
	n.refuse, n.broken = "", ""
	n.mustRequest(closed)

	// Another closed site, about which systemd says nothing.
	other := closedSpec(phpSite(t, "other.test"), nil, nil)
	n.mustRequest(other)
	n.fail["InactiveExitTimestampMonotonic"] = "no answer"
	if _, err := n.request(spec); err != nil {
		t.Errorf("the site is open, and this is about another one: %v", err)
	}
	if n.reach(20000) != "open" {
		t.Error("it is closed")
	}

	// A new one next to it is there, with all that it needs, and without the rules at worst.
	clear(n.fail)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	fresh := phpSite(t, "fresh.test")
	fresh.TLS.Mode = api.TLSLetsEncrypt
	n.reset()
	n.run = n
	said, err := n.request(fresh)
	if err == nil || !strings.Contains(err.Error(), "may still be closed") || !strings.Contains(strings.Join(said, "\n"), "Let's Encrypt") {
		t.Errorf("%q, %v", said, err)
	}
}

// A closing whose caller has gone is taken back nevertheless.
func TestAClosingThatIsCancelled(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n.run = sysrunFunc(func(of context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		if c.Path == nginxProgram && slices.Contains(c.Args, "-t") && n.reach(20000) != "open" {
			cancel()
		}
		if err := of.Err(); err != nil {
			return sysrun.Result{}, err
		}
		return n.Run(of, c)
	})
	closed := closedSpec(spec, nil, nil)
	closed.Aliases = []ident.Domain{domain(t, "alias.test")}
	if _, err := n.applySite(overwriting(ctx, quiet), closed, quiet); err == nil || ctx.Err() == nil {
		t.Fatalf("%v, %v", err, ctx.Err())
	}
	if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record.Network.Closed || n.reach(20000) != "open" || n.dropIns(spec) != 0 {
		t.Errorf("%+v %v, %s, %d drop-ins", record, err, n.reach(20000), n.dropIns(spec))
	}
}

// The rules have where the application of a closed site listens.
func TestANewTargetNeedsTheRules(t *testing.T) {
	n := newNetKernel(t)
	proxy := func(target string) api.SiteSpec {
		return closedSpec(proxySite(t, "a.test", target), nil, nil)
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

// Files that bind a site which is open come from a change that was cut off.
func TestLeftoversOfACutOffChange(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	closed := closedSpec(spec, nil, nil)
	n.mustRequest(closed)
	n.close(spec, false) // the agent ended right after the record
	n.mustRequest(spec)
	if n.dropIns(spec) != 0 {
		t.Errorf("%d drop-ins of an open site", n.dropIns(spec))
	}
	n.mustRequest(closed)
	n.close(spec, false)
	for _, f := range networkDropIns(spec.User.String(), 20000) { // and between a file and what is known about it
		if err := os.Remove(n.at(f.path)); err != nil {
			t.Fatal(err)
		}
	}
	n.mustRequest(closed)
	if state := n.status(closed); n.dropIns(spec) != 3 || len(state.Drift) > 0 {
		t.Errorf("%d drop-ins, %q", n.dropIns(spec), state.Drift)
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
			_, err := n.request(closedSpec(spec, nil, nil))
			if err == nil || strings.Contains(err.Error(), "set back") || !strings.Contains(err.Error(), "cannot be closed") {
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
	opened := spec
	opened.Network.Ports = ports(t, "3000")
	for name, asked := range map[string]api.SiteSpec{
		"this server itself":      closedSpec(spec, nil, []api.NetworkAccess{{Network: netip.MustParsePrefix("127.0.0.0/8")}}),
		"everything":              closedSpec(spec, nil, []api.NetworkAccess{{Network: netip.MustParsePrefix("0.0.0.0/0")}}),
		"secrets of a cloud":      closedSpec(spec, nil, []api.NetworkAccess{{Network: netip.MustParsePrefix("100.100.100.200/32")}}),
		"exceptions without need": opened,
		"too many":                closedSpec(spec, ports(t, many...), nil),
	} {
		n.reset()
		n.run = n
		_, loads := n.loaded()
		_, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: asked}, quiet)
		wantErr(t, err, rpc.CodeInvalid)
		if _, now := n.loaded(); now != loads || len(n.lines()) > 0 || n.dropIns(spec) != 0 {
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
		"open": {func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "25"), nil) }, func(s api.SiteSpec) api.SiteSpec { return s }, "closed 25", "everything"},
		"a port more": {func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "25"), nil) },
			func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "25", "3000"), nil) }, "closed 25", "port 3000 of this server"},
		"a network more": {func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, nil, nil) },
			func(s api.SiteSpec) api.SiteSpec {
				return closedSpec(s, nil, networks(t, "10.0.0.0/8", "10.1.0.5 5432"))
			}, "closed", "10.0.0.0/8, 10.1.0.5 port 5432"},
		"a larger network": {func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, nil, networks(t, "10.0.0.5 5432")) },
			func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, nil, networks(t, "10.0.0.0/8")) }, "closed", "10.0.0.0/8"},
		"a port less": {func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "25", "3000"), nil) },
			func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, ports(t, "25"), nil) }, "closed 25", ""},
		"closed":    {func(s api.SiteSpec) api.SiteSpec { return s }, func(s api.SiteSpec) api.SiteSpec { return closedSpec(s, nil, nil) }, "closed", ""},
		"both open": {func(s api.SiteSpec) api.SiteSpec { return s }, func(s api.SiteSpec) api.SiteSpec { return s }, "open", ""},
	} {
		n := newNetKernel(t)
		n.mustRequest(closedSpec(phpSite(t, "other.test"), nil, nil)) // so that there always are rules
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
	n.mustRequest(closedSpec(spec, nil, nil))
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

// What has not started while a site was open, has not waited for the rules.
func TestAClosingIsNoWaiting(t *testing.T) {
	n := newNetKernel(t)
	spec, other := phpSite(t, "a.test"), closedSpec(phpSite(t, "other.test"), nil, nil)
	n.mustRequest(spec)
	n.mustRequest(other)
	n.neverStarted(spec)
	n.neverStarted(other)
	n.states[networkUnit] = "failed failed"
	n.mustRequest(closedSpec(spec, nil, nil))
	static := staticSite(t, "static.test")
	n.mustRequest(static)
	n.states[networkUnit] = "failed failed"
	n.mustRequest(closedSpec(static, nil, nil))
	if waited := n.machine().NetworkWaited; waited != "other.test" {
		t.Errorf("%q have waited", waited)
	}
}

// Nothing could be written, so nothing has changed, and the owner reads why.
func TestAClosingWithAFullDisk(t *testing.T) {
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
	closed := closedSpec(spec, nil, nil)
	closed.PHP = new(*spec.PHP)
	closed.PHP.MemoryMB++
	const full = "failed: the disk of the server is full, so the site was not changed"
	if _, err := n.request(closed); err == nil || err.Error() != full {
		t.Errorf("%v", err)
	}
	if n.reach(20000) != "open" || n.dropIns(spec) != 0 {
		t.Errorf("it is %s, with %d drop-ins", n.reach(20000), n.dropIns(spec))
	}
}

// The rules cannot be made any more, and those that are loaded refuse the site what it is to reach. That is trouble, although
// no site is to be closed.
func TestAnOpenSiteThatTheRulesStillClose(t *testing.T) {
	n := newNetKernel(t)
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	n.mustRequest(closedSpec(spec, nil, nil))
	n.mustRequest(other)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	if _, err := n.request(spec); err == nil {
		t.Fatal("it was opened")
	}
	fresh := phpSite(t, "fresh.test") // which the rules do not know at all
	if _, err := n.request(fresh); err == nil {
		t.Fatal("the rules know the new site")
	}
	expect := func(when string, closed ...api.SiteSpec) {
		t.Helper()
		if err := n.renewNetwork(t.Context()); err == nil {
			t.Fatalf("%s: the rules were made", when)
		}
		var names []string
		for _, site := range closed {
			names = append(names, site.Domain.String())
		}
		status, text := n.machine(), "refused: "+strings.Join(names, ", ")
		if status.NetworkProblem == "" || status.NetworkClosed != (len(closed) > 0) || strings.HasSuffix(status.NetworkProblem, text) != (len(closed) > 0) {
			t.Errorf("%s: %t %q, want %q", when, status.NetworkClosed, status.NetworkProblem, text)
		}
		for _, site := range []api.SiteSpec{spec, other, fresh} {
			warnings := n.status(site).Warnings
			if slices.Contains(names, site.Domain.String()) {
				if len(warnings) != 1 || !strings.Contains(warnings[0], "may still be refused") || !strings.Contains(warnings[0], "not supported") {
					t.Errorf("%s, %s: %q", when, site.Domain, warnings)
				}
			} else if len(warnings) != 0 {
				t.Errorf("%s, %s: %q", when, site.Domain, warnings)
			}
		}
	}
	expect("afterwards", spec, fresh)
	n.silent = "nothing at all"
	expect("the kernel does not say what it has", spec, fresh)
	n.networkGiven, n.networkContent, n.networkTable = "", "", ""
	expect("another agent, which has loaded nothing itself", spec, fresh)
	n.silent = ""
	n.flush()
	expect("after a start of the server, which has loaded no rules")
	n.refuse, n.broken = "", ""
	if err := n.renewNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status := n.machine(); status.NetworkClosed || status.NetworkProblem != "" || len(n.status(spec).Warnings) != 0 {
		t.Errorf("later: %+v, %q", status, n.status(spec).Warnings)
	}
}

// Something of the rules waits for systemd to read it, and systemd does not. An open site has nothing to do with that.
func TestAnOpenSiteDoesNotWaitForTheUnitsOfTheRules(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	reloads := 0
	n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		if c.Path == systemctl && slices.Contains(c.Args, "daemon-reload") {
			reloads++
			return sysrun.Result{}, &sysrun.ExitError{Cmd: systemctl, Code: 1, Stderr: "Transport endpoint is not connected"}
		}
		return n.Run(ctx, c)
	})
	if err := n.mark(networkMarker, markApply); err != nil {
		t.Fatal(err)
	}
	spec.Aliases = []ident.Domain{domain(t, "alias.test")}
	n.mustRequest(spec)
	if reloads != 0 {
		t.Errorf("%d reloads", reloads)
	}
	// With files from a change that was cut off, it has.
	for _, f := range networkDropIns(spec.User.String(), 20000) {
		n.write(f.path, "[Unit]\n")
	}
	spec.Aliases = nil
	if _, err := n.request(spec); err == nil {
		t.Error("it has worked")
	} else if reported, ok := errors.AsType[*rpc.Error](err); !ok || !strings.Contains(reported.Message, "Transport endpoint") {
		t.Errorf("nobody reads why: %v", err)
	}
}

// If the unit of the rules is down, the site could not start as long as it depends on it.
func TestAnOpeningWhileTheUnitIsDown(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(closedSpec(spec, nil, nil))
	for state, want := range map[string]int{"active exited": 3, "failed failed": 0} {
		n.mustRequest(closedSpec(spec, nil, nil))
		n.states[networkUnit] = state
		left := -1
		n.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
			if c.Path == nginxProgram && left < 0 {
				left = n.dropIns(spec)
			}
			return n.Run(ctx, c)
		})
		spec.Aliases = []ident.Domain{domain(t, "alias.test")}
		n.mustRequest(spec)
		n.run = n
		if left != want || n.dropIns(spec) != 0 {
			t.Errorf("%s: %d files while the site is changed, want %d, and %d afterwards", state, left, want, n.dropIns(spec))
		}
	}
}

// nft has taken the rules, and nobody has seen them in the kernel. So it is not said that the site is open.
func TestAnOpeningThatNobodyHasSeen(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(closedSpec(spec, nil, nil))
	n.silent = "Operation not permitted"
	if _, err := n.request(spec); err == nil || !strings.Contains(err.Error(), "may still be closed") {
		t.Errorf("%v", err)
	}
	n.silent = ""
	n.mustEnsure()
	if as, seen, err := n.networkAsRecorded(spec, 20000); err != nil || !as || !seen {
		t.Errorf("%t, %t, %v", as, seen, err)
	}
	n.networkGiven = "rules of which nobody knows whether nft has loaded them"
	if as, _, err := n.networkAsRecorded(spec, 20000); err != nil || as {
		t.Errorf("%t, %v", as, err)
	}
}

// A site that is brought back open next to a closed one is there, also if the rules cannot be made for it.
func TestASiteThatIsBroughtBackWithoutTheRules(t *testing.T) {
	s, _, _ := backupServer(t)
	n := &netKernel{server: s}
	n.run = n
	n.write(nftProgram, "")
	n.write(portRange, "32768\t60999\n")
	n.mustRequest(closedSpec(phpSite(t, "other.test"), nil, nil))
	spec := phpSite(t, "a.test")
	s.backUp(t)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	var said []string
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, func(m string) { said = append(said, m) }); err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(said, "\n"); !strings.Contains(all, "Warning: ") || !strings.Contains(all, "may still be closed") {
		t.Errorf("nobody says that it may be closed: %s", all)
	}
	if record, err := s.loadSpec(specPath(spec.Domain)); err != nil || record == nil {
		t.Errorf("%v, %v", record, err)
	}
}

// A new site is closed, so on a server that can load no rules it is not there at all afterwards, and its owner reads what else
// he can do. It can be created open then.
func TestANewSiteThatCannotBeClosed(t *testing.T) {
	n := newNetKernel(t)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	spec := phpSite(t, "a.test")
	create := func(spec api.SiteSpec) error {
		_, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: spec, New: true}, func(string) {})
		return err
	}
	err := create(closedSpec(spec, nil, nil))
	if err == nil || !strings.Contains(err.Error(), "the site was not created") || !strings.Contains(err.Error(), "Let this site reach everything") || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("%v", err)
	}
	if record, err := n.loadSpec(specPath(spec.Domain)); err != nil || record != nil || n.dropIns(spec) != 0 {
		t.Errorf("something is left: %+v, %v, %d drop-ins", record, err, n.dropIns(spec))
	}
	if err := create(spec); err != nil {
		t.Errorf("open: %v", err)
	}
}

// The message about a new site is only for one that the panel creates: the settings of one that is there stay as they were.
func TestASiteThatIsThereIsNotCalledNew(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.refuse, n.broken = "Operation not supported", "Operation not supported"
	if _, err := n.request(closedSpec(spec, nil, nil)); err == nil || strings.Contains(err.Error(), "was not created") {
		t.Errorf("%v", err)
	}
	// Also with the word that it is new, if a creation of it was cut off after its record.
	n.write(markerPath(spec.Domain.String()), markApply)
	if _, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: closedSpec(spec, nil, nil), New: true}, func(string) {}); err == nil || strings.Contains(err.Error(), "was not created") {
		t.Errorf("%v", err)
	}
}

// What cannot be found out about the files of a closed site says nothing about the rules, so others can still be closed.
func TestAFileOfAClosedSiteThatCannotBeRead(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.apply(spec)
	n.close(spec, true)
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
		if s := n.machine(); s.NetworkProblem == "" || !s.NetworkInPlace || s.NetworkIdle != "" || !s.NetworkClosed {
			t.Errorf("%s: %+v", when, s)
		}
	}
	inPlace("after a look")
	// Another one is closed nevertheless, and so it stays after the next renewal. The one with the file is not.
	other := phpSite(t, "b.test")
	n.mustRequest(closedSpec(other, nil, nil))
	if n.reach(20001) != "closed" || n.dropIns(other) != 3 {
		t.Errorf("b.test is %s, with %d files", n.reach(20001), n.dropIns(other))
	}
	if err := n.renewNetwork(t.Context()); err == nil {
		t.Error("nobody tries it again")
	}
	inPlace("after a renewal")
	if state := n.status(closedSpec(other, nil, nil)); !slices.ContainsFunc(state.Warnings, func(text string) bool {
		return strings.Contains(text, "If that is about this site, it could start without them after a restart of the server.") && slices.Contains(state.OfServer, text)
	}) {
		t.Errorf("%q, of the server %q", state.Warnings, state.OfServer)
	}
	if _, err := n.request(closedSpec(spec, ports(t, "25"), nil)); err == nil {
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
