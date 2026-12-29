package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// serverRule is a rule as ufw prints it, as the agent reports it.
func serverRule(t *testing.T, text string, own bool) api.FirewallEntry {
	t.Helper()
	entry := firewalltest.Parse(t, text, nil).All[0].FirewallEntry
	entry.Own = own
	return entry
}

// inOrder gives rules their places.
func inOrder(rules ...api.FirewallEntry) []api.FirewallEntry {
	for i := range rules {
		if rules[i].IPv4 > 0 {
			rules[i].IPv4 = i + 1
		}
		if rules[i].IPv6 > 0 {
			rules[i].IPv6 = i + 1
		}
	}
	return rules
}

// half is what is left of a rule if the part for one kind of address was deleted.
func half(rule api.FirewallEntry, kind string) api.FirewallEntry {
	if rule.Only = kind; kind == "IPv4" {
		rule.IPv6 = 0
	} else {
		rule.IPv4 = 0
	}
	return rule
}

// firewallPanel is a panel whose agent knows about the firewall.
type firewallPanel struct {
	*panel
	state    api.FirewallStatus
	stateErr error
}

func newFirewallPanel(t *testing.T) *firewallPanel {
	t.Helper()
	p := &firewallPanel{panel: signedIn(t), state: api.FirewallStatus{
		Installed: true, Active: true, Incoming: "deny",
		Fixed: []api.FixedPort{{Port: "22", Proto: "tcp", Purpose: "SSH", Open: true}, {Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3", Open: true}},
		Services: []api.Service{
			{Port: "3000", Proto: "tcp", Program: "node"}, {Port: "3306", Proto: "tcp", Program: "mariadbd", Local: true}, {Port: "5000", Proto: "tcp"},
		},
	}}
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if op == api.OpFirewallStatus {
			state := p.state // it is written after this function has ended
			state.Rules, state.Fixed = slices.Clone(state.Rules), slices.Clone(state.Fixed)
			return state, p.stateErr
		}
		return nil, nil
	})
	return p
}

func (p *firewallPanel) rules() store.FirewallRules {
	p.t.Helper()
	list, err := p.Store.Firewall(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

// add fills in the form for a rule, and the page that asks for the code.
func (p *firewallPanel) add(fields ...string) response {
	p.t.Helper()
	res := p.change(p.get("/firewall"), "/firewall", fields...)
	if res.StatusCode != 200 {
		p.t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	return p.change(res, "/firewall", codeField, p.code())
}

func portRule(port, proto, from string) *api.FirewallRule {
	number, err := ident.ParsePort(port)
	if err != nil {
		panic(err)
	}
	r := api.FirewallRule{Port: number, Proto: proto}
	if from != "" {
		network := netip.MustParsePrefix(from)
		r.From = &network
	}
	return &r
}

func TestOpenAPort(t *testing.T) {
	p := newFirewallPanel(t)
	page := p.get("/firewall")
	wantText(t, "the page", page, "Firewall", "22/tcp", "SSH", "443/udp", "There are no ports in your list.")

	res := p.change(page, "/firewall", "port", " 3000 ", "note", "Żółw's app")
	if res.StatusCode != 200 || len(p.rules().Rules) > 0 {
		t.Fatalf("without a code: %d", res.StatusCode)
	}
	wantText(t, "the question", res, "This opens port 3000/tcp to everybody on the internet", "node listens on this port", "Authentication code")
	if res := p.change(res, "/firewall", codeField, "000000"); res.StatusCode != 422 || len(p.rules().Rules) > 0 {
		t.Errorf("a wrong code: %d", res.StatusCode)
	}
	if res = p.change(res, "/firewall", codeField, p.code()); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	list := p.rules()
	if len(list.Rules) != 1 || !list.Rules[0].Same(*portRule("3000", "tcp", "")) || list.Rules[0].Note != "Żółw's app" || list.Apply.Title != "Open port 3000/tcp to everybody" {
		t.Errorf("%+v %+v", list, list.Apply)
	}
	p.wantAudit(fmt.Sprintf("admin | firewall.apply | Open port 3000/tcp to everybody | 192.0.2.1 | queued as job %d", list.Apply.ID))
	job := fmt.Sprintf("/jobs/%d", list.Apply.ID)
	if !res.redirectsTo(job) {
		t.Errorf("leads to %s", res.Header.Get("Location"))
	}
	page = p.get("/firewall")
	wantText(t, "while the job waits", page, "The last change of the rules is not on the server yet.")
	if !strings.Contains(page.body, "/firewall/wait?job=") {
		t.Error("the page does not reload itself")
	}
	p.finish(store.JobSucceeded, "")
	if !strings.Contains(p.get(job).body, `href="/firewall"`) {
		t.Error("the job does not lead back")
	}

	res = p.add("port", "27015", "proto", "udp", "source", "192.0.2.9/24")
	if res.StatusCode != 303 || p.rules().Apply.Title != "Open port 27015/udp to 192.0.2.0/24" {
		t.Errorf("%d %+v", res.StatusCode, p.rules().Apply)
	}
	p.finish(store.JobSucceeded, "")
	// With the other protocol this is another port than the one of SSH.
	if res = p.add("port", "22", "proto", "udp"); res.StatusCode != 303 {
		t.Errorf("22/udp: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	p.state.Rules = []api.FirewallEntry{
		serverRule(t, "ufw allow 22/udp", true),
		serverRule(t, "ufw allow 3000/tcp", true),
		serverRule(t, "ufw allow from 192.0.2.0/24 to any port 27015 proto udp", true),
		serverRule(t, "ufw deny 25", false),
	}
	page = p.get("/firewall")
	wantText(t, "two rules", page, "3000/tcp", "Żółw's app", "Open Everybody on the internet , node listens", "Open Only 192.0.2.0/24 , nothing listens there right now", "1 rule that lets nobody in ufw deny 25")
	if strings.Contains(page.text(), "Not on the server") || strings.Contains(page.text(), "Apply the rules again") {
		t.Errorf("something seems to be missing: %s", page.text())
	}
}

func TestFirewallFormErrors(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.finish(store.JobSucceeded, "")
	p.state.Rules = inOrder(serverRule(t, "ufw deny 3005/tcp", false), serverRule(t, "ufw deny 3006:3010/tcp", false))
	jobs := p.jobs()
	for _, tt := range []struct {
		fields      []string
		field, want string
	}{
		{[]string{"port", ""}, "port", "Enter a port from 1 to 65535."},
		{[]string{"port", "70000"}, "port", `Invalid port "70000"`},
		{[]string{"port", "22"}, "port", "Port 22/tcp is used by this server itself (SSH). The setup manages it, so it needs no rule here."},
		{[]string{"port", "443"}, "port", "Port 443/tcp is used by this server itself"},
		{[]string{"port", "8443"}, "port", "Port 8443/tcp is used by this server itself"},
		{[]string{"port", "443", "proto", "udp"}, "port", "Port 443/udp is used by this server itself"},
		{[]string{"port", "3000"}, "port", "There is such a rule already."},
		{[]string{"port", "3005"}, "port", "The firewall has a rule about this already, which the panel has not made and leaves alone: ufw deny 3005/tcp"},
		{[]string{"port", "3006"}, "port", "The firewall has a rule about this already, which the panel has not made and leaves alone: ufw deny 3006:3010/tcp"},
		{[]string{"port", "3001", "source", "x"}, "source", `Invalid address "x"`},
		{[]string{"port", "3001", "source", "0.0.0.0/0"}, "source", "Leave this empty to let everybody in."},
		{[]string{"port", "3001", "note", strings.Repeat("x", 101)}, "note", "Invalid note"},
		{[]string{"port", "3001", "proto", "icmp"}, "proto", "Choose TCP or UDP."},
	} {
		res := p.change(p.get("/firewall"), "/firewall", append(tt.fields, codeField, "000000")...)
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt(tt.field), tt.want) {
			t.Errorf("%q: %d %q, want %q", tt.fields, res.StatusCode, res.errorAt(tt.field), tt.want)
		}
		if tt.field != "proto" && !slices.Contains(tt.fields, "proto") && res.form("/firewall").Get(tt.field) != tt.fields[len(tt.fields)-1] {
			t.Errorf("%q: the form has %q", tt.fields, res.form("/firewall"))
		}
	}
	old := p.get("/firewall")
	p.add("port", "3001")
	jobs++
	res := p.change(old, "/firewall", "port", "3002")
	if res.StatusCode != 409 || res.form("/firewall").Get("port") != "3002" {
		t.Errorf("an old page: %d", res.StatusCode)
	}
	wantText(t, "an old page", res, "The rules were changed meanwhile, so nothing was done")
	if p.jobs() != jobs {
		t.Errorf("%d jobs, want %d", p.jobs(), jobs)
	}
}

// Without rules for IPv6, nobody gets in that way.
func TestAFirewallWithoutIPv6(t *testing.T) {
	p := newFirewallPanel(t)
	const none = "The firewall of this server has no rules for IPv6"
	res := p.change(p.get("/firewall"), "/firewall", "port", "3000", "source", "2001:db8::/32")
	if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("source"), none) {
		t.Errorf("%d %q", res.StatusCode, res.errorAt("source"))
	}
	wantText(t, "everybody", p.change(p.get("/firewall"), "/firewall", "port", "3000"), "This opens port 3000/tcp to everybody on the internet", none+", so nobody gets in over IPv6")
	res = p.change(p.get("/firewall"), "/firewall", "port", "3000", "source", "192.0.2.7")
	if res.StatusCode != 200 || strings.Contains(res.text(), "IPv6") {
		t.Errorf("an address of IPv4: %d %s", res.StatusCode, res.text())
	}
	p.state.IPv6 = true
	for _, source := range []string{"", "2001:db8::/32"} {
		if res := p.change(p.get("/firewall"), "/firewall", "port", "3000", "source", source); res.StatusCode != 200 || strings.Contains(res.text(), "no rules for IPv6") {
			t.Errorf("with IPv6, for %q: %d %s", source, res.StatusCode, res.text())
		}
	}
	// If nothing is known, the agent refuses it.
	p.state, p.stateErr = api.FirewallStatus{}, errors.New("no")
	if res := p.change(p.get("/firewall"), "/firewall", "port", "3000", "source", "2001:db8::/32"); res.StatusCode != 200 || strings.Contains(res.text(), "no rules for IPv6") {
		t.Errorf("without the agent: %d %s", res.StatusCode, res.text())
	}
}

// SSH has moved, and the setup has not closed its old port yet.
func TestAnOldPortOfSSH(t *testing.T) {
	p := newFirewallPanel(t)
	p.state.IPv6 = true
	p.state.Fixed[0].Port = "2222"
	left := serverRule(t, "ufw allow 22/tcp", false)
	left.Left = true
	p.state.Rules = inOrder(left)
	page := p.get("/firewall")
	wantText(t, "the page", page, "22/tcp Open Left over from SSH , Everybody on the internet SSH does not use this port any more. To close it, run sudo ufw delete allow 22/tcp")
	if strings.Contains(page.text(), "Somebody made these") {
		t.Error("the rule is shown as that of somebody else")
	}
	wantText(t, "the question", p.change(page, "/firewall", "port", "22"), "SSH has used this port before, and it is still open")
	if res := p.add("port", "22", "note", "Git"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	page = p.get("/firewall")
	wantText(t, "not taken over", page, "22/tcp Open for now", "the next setup will close it", "Apply the rules again")
	if strings.Contains(page.text(), "Opened by a rule that the panel has not made") {
		t.Error("the rule is shown as that of somebody else")
	}
	p.state.Rules = inOrder(serverRule(t, "ufw allow 22/tcp", true))
	page = p.get("/firewall")
	wantText(t, "taken over", page, "22/tcp Open")
	if strings.Contains(page.text(), "Left over") || strings.Contains(page.text(), "Apply the rules again") {
		t.Error(page.text())
	}

	some := serverRule(t, "ufw allow from 192.0.2.0/24 to any port 23 proto tcp", false)
	some.Left = true
	p.state.Rules = inOrder(some)
	wantText(t, "for some", p.get("/firewall"), "23/tcp Open Left over from SSH , Only 192.0.2.0/24")
}

func TestDescriptionsOfPorts(t *testing.T) {
	p := newFirewallPanel(t)
	for port, want := range map[string]string{
		"3306": "mariadbd listens on this port, but only for programs on this server",
		"5000": "A program listens on this port",
		"4000": "Nothing listens on this port",
	} {
		wantText(t, port, p.change(p.get("/firewall"), "/firewall", "port", port), want)
	}
	wantText(t, "UDP", p.change(p.get("/firewall"), "/firewall", "port", "3000", "proto", "udp"), "Nothing listens on this port")
	p.stateErr = errors.New("no")
	wantText(t, "without the agent", p.change(p.get("/firewall"), "/firewall", "port", "3000"), "It is not known whether anything listens on this port")
}

func TestDeleteAFirewallRule(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.finish(store.JobSucceeded, "")
	p.state.Rules = inOrder(serverRule(t, "ufw allow 3000/tcp", true), serverRule(t, "ufw allow 3001/tcp", true))
	path := fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID)
	old := p.get("/firewall")
	p.add("port", "3001")
	p.finish(store.JobSucceeded, "")
	if res := p.change(old, path); res.StatusCode != 409 || len(p.rules().Rules) != 2 {
		t.Errorf("an old page: %d", res.StatusCode)
	}
	res := p.change(p.get("/firewall"), path)
	if wantText(t, "the question", res, "This closes port 3000/tcp to everybody. A program called node listens on this port."); len(p.rules().Rules) != 2 {
		t.Error("the rule is gone before anybody has confirmed that")
	}
	if res := p.agree(res); res.StatusCode != 303 || len(p.rules().Rules) != 1 || p.rules().Apply.Title != "Close port 3000/tcp to everybody" {
		t.Errorf("%d %+v", res.StatusCode, p.rules().Apply)
	}
	if res := p.post(path, firewallVersionField, fmt.Sprint(p.rules().Version())); res.StatusCode != 404 {
		t.Errorf("a rule that is gone: %d", res.StatusCode)
	}
}

func TestFirewallPageTellsTheTruth(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.add("port", "3001")
	p.finish(store.JobSucceeded, "")
	p.finish(store.JobSucceeded, "")

	// Somebody has removed one, and opened the other one himself.
	p.state.Rules = []api.FirewallEntry{
		serverRule(t, "ufw allow 3001/tcp", false),
		serverRule(t, "ufw allow 3009/tcp", true),
	}
	p.state.Fixed[0].Open = false
	page := p.get("/firewall")
	wantText(t, "changed by hand", page, "3000/tcp Not on the server", "3001/tcp Open", "Opened by a rule that the panel has not made: ufw allow 3001/tcp", "3009/tcp Open", "22/tcp Not open to everybody", "Apply the rules again")
	if res := p.confirm(p.change(page, "/firewall/apply")); res.StatusCode != 303 || p.rules().Apply.Title != "Apply the firewall rules" {
		t.Errorf("apply: %d %+v", res.StatusCode, p.rules().Apply)
	}
	p.finish(store.JobFailed, "ufw has refused a rule")
	wantText(t, "a failed job", p.get("/firewall"), "Apply the firewall rules: this job failed", "ufw has refused a rule")

	p.state.Incoming = "allow"
	wantText(t, "another policy", p.get("/firewall"), "lets in every connection that no rule is about")
	p.state.Active = false
	wantText(t, "off", p.get("/firewall"), "The firewall is off. Every port of this server can be reached", "sudo simple-panel setup")
	p.state = api.FirewallStatus{}
	wantText(t, "not installed", p.get("/firewall"), "This server has no firewall")
	p.stateErr = errors.New("broken")
	page = p.get("/firewall")
	wantText(t, "no agent", page, "So it is not known what the firewall lets in", "State Not known", "3000/tcp")
	if strings.Contains(page.text(), "Not on the server") {
		t.Error("the page claims to know something")
	}
}

func TestAtMostAHundredFirewallRules(t *testing.T) {
	p := newFirewallPanel(t)
	version := int64(0)
	for i := range api.MaxFirewallRules {
		var err error
		if version, err = p.Store.AddFirewallRule(t.Context(), version, *portRule(fmt.Sprint(1000+i), "tcp", ""), nil, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	page := p.get("/firewall")
	wantText(t, "full", page, "There are 100 rules, the most there can be")
	res := p.post("/firewall", firewallVersionField, fmt.Sprint(version), "port", "4000", "proto", "tcp")
	if res.StatusCode != 409 || len(p.rules().Rules) != api.MaxFirewallRules {
		t.Errorf("one more: %d", res.StatusCode)
	}
}

// The first rule that fits counts, so an allow behind a deny opens nothing.
func TestPortsThatOtherRulesClose(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3005")
	p.finish(store.JobSucceeded, "")
	own := serverRule(t, "ufw allow 3005/tcp", true)
	p.state.Rules = inOrder(serverRule(t, "ufw deny 3005", false), own)
	page := p.get("/firewall")
	wantText(t, "behind a deny", page, "3005/tcp Closed", "Kept closed by a rule that the panel has not made: ufw deny 3005")
	if strings.Contains(page.text(), "Apply the rules again") {
		t.Error("the page offers what does not help")
	}
	p.state.Rules = inOrder(serverRule(t, "ufw deny 3005", false))
	wantText(t, "refused", p.get("/firewall"), "3005/tcp Closed", "ufw deny 3005")
	p.state.Rules = inOrder(own, serverRule(t, "ufw deny 3005", false))
	wantText(t, "before a deny", p.get("/firewall"), "3005/tcp Open")

	p.state.Rules = inOrder(serverRule(t, "ufw deny in on eth0", false), own)
	wantText(t, "a rule that says too much", p.get("/firewall"), "3005/tcp Not certain", "It is not certain whether this rule keeps the port closed: ufw deny in on eth0")
	wantText(t, "the question", p.change(p.get("/firewall"), "/firewall", "port", "3000"), "It is not certain whether another rule keeps the port closed: ufw deny in on eth0")
	// IPv6 has an order of its own.
	p.state.IPv6 = true
	p.add("port", "3006", "source", "2001:db8::7")
	p.finish(store.JobSucceeded, "")
	p.state.Rules = inOrder(serverRule(t, "ufw deny 3006", false), serverRule(t, "ufw allow from 2001:db8::7 to any port 3006 proto tcp", true))
	wantText(t, "IPv6", p.get("/firewall"), "3006/tcp Closed", "ufw deny 3006")
	// Half of a rule was deleted by its number.
	for _, kind := range []string{"IPv4", "IPv6"} {
		p.state.Rules = inOrder(half(own, kind))
		wantText(t, "half a rule", p.get("/firewall"), "3005/tcp Only for "+kind, "Apply the rules again")
	}
	p.state.Rules = inOrder(half(own, "IPv4"), half(serverRule(t, "ufw deny 3005/tcp", false), "IPv6"))
	wantText(t, "the owner has closed the other half", p.get("/firewall"), "3005/tcp Closed", "ufw deny 3005/tcp", "ufw deny 3005/tcp (only for IPv6)")
	p.state.Rules = inOrder(half(own, "IPv4"), half(serverRule(t, "ufw allow 3005/tcp", false), "IPv6"))
	wantText(t, "the owner has opened the other half", p.get("/firewall"), "3005/tcp Open", "ufw allow 3005/tcp (only for IPv6)")
	p.state.Fixed[0].Open, p.state.Fixed[0].Only = false, "IPv4"
	wantText(t, "half a port of the server", p.get("/firewall"), "22/tcp Only for IPv4 SSH")
	wantText(t, "half a port of the server", p.get("/firewall"), "Run sudo simple-panel setup to open it for all")
	const advice = "simple-panel setup to open it"
	p.state.Fixed[0].Closed = "ufw deny 22/tcp"
	page = p.get("/firewall")
	wantText(t, "a rule closes the other half", page, "22/tcp Only for IPv4 SSH Because of the rule ufw deny 22/tcp . The setup leaves that as it is")
	if strings.Contains(page.text(), advice) {
		t.Error("the page asks for the setup, which leaves the rule")
	}
	p.state.Fixed[0].Closed, p.state.Fixed[0].Alone = "", true
	page = p.get("/firewall")
	wantText(t, "an SSH server that the setup leaves alone", page, "22/tcp Only for IPv4 SSH The setup leaves this SSH server and its port as they are")
	if strings.Contains(page.text(), advice) {
		t.Error("the page asks for the setup, which leaves SSH alone")
	}
	p.state.Fixed[0].Alone = false
	p.state.Fixed[0].Only, p.state.Fixed[0].Limited = "", "Only some addresses can reach SSH at port 22"
	wantText(t, "a limited port of the server", p.get("/firewall"), "22/tcp Only for some SSH Only some addresses can reach SSH at port 22. The setup leaves that as it is")
	p.state.Fixed[0].Limited, p.state.Fixed[0].Closed = "", "ufw deny 22"
	wantText(t, "a closed port of the server", p.get("/firewall"), "22/tcp Closed SSH Because of the rule ufw deny 22")
	p.state.Fixed[0].Open, p.state.Fixed[0].Closed = true, ""

	p.state.Fixed[0].Unclear = "ufw deny in on eth0"
	wantText(t, "a port of the server", p.get("/firewall"), "22/tcp Not certain SSH")
}

func TestTheFirewallPageDoesNotKeepTheSessionAlive(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.wantSessionToEnd(polledEvery2s(t, p.get("/firewall")))
}

// The panel was installed again, so the server has rules of it that it does not know.
func TestRulesThatAreNotInTheListAreDeletedOneByOne(t *testing.T) {
	p := newFirewallPanel(t)
	p.state.Rules = inOrder(serverRule(t, "ufw allow 5432/tcp", true), serverRule(t, "ufw allow from 192.0.2.0/24 to any port 9000 proto tcp", true))
	page := p.get("/firewall")
	wantText(t, "firewall", page, "Not in your list", "5432/tcp Open Everybody on the internet", "9000/tcp Open Only 192.0.2.0/24")
	if strings.Contains(page.body, "Apply the rules again") {
		t.Error("the page offers to apply the rules, which would not change these")
	}
	form := page.form("/firewall/unlisted/delete")
	if res := p.post("/firewall/unlisted/delete", "firewall_version", form.Get("firewall_version"), "port", "1234", "proto", "tcp"); res.StatusCode != 409 {
		t.Errorf("another rule: %d", res.StatusCode)
	}
	if res := p.post("/firewall/unlisted/delete", "firewall_version", form.Get("firewall_version"), "port", "9000", "proto", "tcp", "source", "192.0.2.0/24"); !strings.Contains(res.text(), "This closes port 9000/tcp to 192.0.2.0/24.") || p.agree(res).StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	// It is in Kept as well: if somebody limits it before the job begins, it only goes if that lets nobody in more freely.
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil || len(jobs) != 1 || string(jobs[0].Payload) != `{"Rules":null,"Remove":[{"Port":"9000","Proto":"tcp","From":"192.0.2.0/24","Note":""}],"Kept":[{"Port":"9000","Proto":"tcp","From":"192.0.2.0/24","Note":""}]}` || jobs[0].Title != "Close port 9000/tcp to 192.0.2.0/24" {
		t.Errorf("%+v, %v", jobs, err)
	}
}

// A rule of the panel that somebody has made close a port opens nothing.
func TestAnUnlistedRuleThatClosesIsLeftAlone(t *testing.T) {
	p := newFirewallPanel(t)
	p.state.Rules = inOrder(serverRule(t, "ufw deny 5432/tcp", true))
	page := p.get("/firewall")
	if wantText(t, "firewall", page, "ufw deny 5432/tcp", "Somebody has changed this rule"); strings.Contains(page.text(), "Everybody on the internet , nothing") || strings.Contains(page.body, "/firewall/unlisted/delete") {
		t.Errorf("%s", page.text())
	}
	if res := p.post("/firewall/unlisted/delete", "firewall_version", fmt.Sprint(p.rules().Version()), "port", "5432", "proto", "tcp"); res.StatusCode != 409 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// Somebody has asked to close a port, and that has failed. The next change does it, whatever it is
// about, so the page must not say that the rule stays until somebody decides.
func TestThePageSaysWhichPortsTheNextChangeCloses(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.finish(store.JobSucceeded, "")
	p.state.Rules = inOrder(serverRule(t, "ufw allow 3000/tcp", true), serverRule(t, "ufw allow 9000/tcp", true))
	rule := p.rules().Rules[0]
	p.agree(p.change(p.get("/firewall"), fmt.Sprintf("/firewall/%d/delete", rule.ID)))
	p.finish(store.JobFailed, "no")
	page := p.get("/firewall")
	wantText(t, "firewall", page, "Not in your list", "9000/tcp", "The next change of the firewall, whatever it is about, also closes: 3000/tcp to everybody")
	if strings.Count(page.body, `action="/firewall/unlisted/delete"`) != 1 {
		t.Errorf("%s", page.text())
	}
}
