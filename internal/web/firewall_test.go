package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// firewallPanel is a panel whose agent knows about the firewall.
type firewallPanel struct {
	*panel
	state    api.FirewallStatus
	stateErr error
}

func newFirewallPanel(t *testing.T) *firewallPanel {
	t.Helper()
	p := &firewallPanel{panel: signedIn(t), state: api.FirewallStatus{
		Installed: true, Active: true, Refuses: true, IPv6: true,
		Fixed: []api.FixedPort{{Port: "22", Proto: "tcp", Purpose: api.SSHPurpose, Open: true}, {Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3", Open: true}},
		Services: []api.Service{
			{Port: "3000", Proto: "tcp", Program: "node"}, {Port: "3306", Proto: "tcp", Program: "mariadbd", Local: true}, {Port: "5000", Proto: "tcp"},
		},
	}}
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if op == api.OpFirewallStatus {
			state := p.state // it is written after this function has ended
			state.Rules, state.Fixed, state.Others = slices.Clone(state.Rules), slices.Clone(state.Fixed), slices.Clone(state.Others)
			return state, p.stateErr
		}
		return nil, nil
	})
	return p
}

// calmFirewall is one about which nothing is to be said: two ports of the list, for everybody and for some.
func calmFirewall(t *testing.T) *firewallPanel {
	t.Helper()
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.finish(store.JobSucceeded, "")
	p.add("port", "9100", "source", "192.0.2.7")
	p.finish(store.JobSucceeded, "")
	p.state.Rules = []api.FirewallRule{portRule("3000", "tcp", ""), portRule("9100", "tcp", "192.0.2.7/32")}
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

// job returns the last request for the agent.
func (p *firewallPanel) job() (request api.FirewallApply) {
	p.t.Helper()
	if err := json.Unmarshal(p.rules().Apply.Payload, &request); err != nil {
		p.t.Fatal(err)
	}
	return request
}

// add fills in the form for a rule, and the page that asks for the code.
func (p *firewallPanel) add(fields ...string) response {
	p.t.Helper()
	return p.confirmed(p.get("/firewall"), "/firewall", fields...)
}

// server changes what the agent says. It answers in another goroutine, and there is nothing else that tells the race detector that
// the last answer is over.
func (p *firewallPanel) server(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// deletion is the way of the button of the first rule in the list.
func (p *firewallPanel) deletion() string {
	return fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID)
}

func portRule(port, proto, from string) api.FirewallRule {
	number, err := ident.ParsePort(port)
	if err != nil {
		panic(err)
	}
	r := api.FirewallRule{Port: number, Proto: proto}
	if from != "" {
		network := netip.MustParsePrefix(from)
		r.From = &network
	}
	return r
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
	if len(list.Rules) != 1 || !list.Rules[0].Same(portRule("3000", "tcp", "")) || list.Rules[0].Note != "Żółw's app" || list.Apply.Title != "Open port 3000/tcp to everybody" {
		t.Errorf("%+v %+v", list, list.Apply)
	}
	p.wantAudit(fmt.Sprintf("admin | firewall.apply | Open port 3000/tcp to everybody | 192.0.2.1 | queued as job %d", list.Apply.ID))
	job := fmt.Sprintf("/jobs/%d", list.Apply.ID)
	if !res.redirectsTo(job) {
		t.Errorf("leads to %s", res.Header.Get("Location"))
	}
	page = p.get("/firewall")
	wantText(t, "while the job waits", page, "The last change of the rules is not on the server yet.", "3000/tcp Not on the server yet", "A change is not on the server yet.")
	if !strings.Contains(page.body, "/firewall/wait?job=") || !strings.Contains(page.body, `href="`+job+`"`) || strings.Contains(page.text(), "Apply the rules again") {
		t.Errorf("while the job waits: %s", page.text())
	}
	// An answer to a form does not load itself again: that would lose what was typed.
	if res := p.change(page, "/firewall", "port", "x"); strings.Contains(res.body, "/firewall/wait") {
		t.Errorf("%s", res.body)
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
	p.state.Rules = p.job().Rules
	wantText(t, "three rules", p.get("/firewall"), "3000/tcp Open Everybody on the internet , node listens Żółw's app", "27015/udp Open Only 192.0.2.0/24 , nothing listens there right now", "it lets in only what is below")
}

func TestFirewallFormErrors(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.finish(store.JobSucceeded, "")
	jobs := p.jobs()
	for _, tt := range []struct {
		fields      []string
		field, want string
	}{
		{[]string{"port", ""}, "port", "Enter a port from 1 to 65535."},
		{[]string{"port", "70000"}, "port", `Invalid port "70000"`},
		{[]string{"port", "22"}, "port", "Port 22/tcp is used by this server itself (SSH). The setup manages it, so it needs no rule here."},
		{[]string{"port", "80"}, "port", "Port 80/tcp is used by this server itself"},
		{[]string{"port", "443"}, "port", "Port 443/tcp is used by this server itself"},
		{[]string{"port", "443", "proto", "udp"}, "port", "Port 443/udp is used by this server itself"},
		{[]string{"port", "3000"}, "port", "There is such a rule already."},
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
		if !isUnfolded(t, res) {
			t.Errorf("%q: the form is folded", tt.fields)
		}
	}
	old := p.get("/firewall")
	if isUnfolded(t, old) {
		t.Error("the form is unfolded, although nobody has sent it")
	}
	p.add("port", "3001")
	jobs++
	res := p.change(old, "/firewall", "port", "3002")
	if res.StatusCode != 409 || res.form("/firewall").Get("port") != "3002" || !isUnfolded(t, res) {
		t.Errorf("an old page: %d", res.StatusCode)
	}
	wantText(t, "an old page", res, "The rules were changed meanwhile, so nothing was done")
	if p.jobs() != jobs {
		t.Errorf("%d jobs, want %d", p.jobs(), jobs)
	}
}

// isUnfolded reports whether the form for a port is to be seen at once.
func isUnfolded(t *testing.T, res response) bool {
	t.Helper()
	for n := range res.nodes() {
		if attr(n, "id") == "open" {
			return has(n, "open")
		}
	}
	t.Fatalf("no form: %s", res.text())
	return false
}

// Without rules for IPv6, nobody gets in that way.
func TestAFirewallWithoutIPv6(t *testing.T) {
	p := newFirewallPanel(t)
	p.state.IPv6 = false
	const none = "The firewall of this server has no rules for IPv6"
	open := func(source string) response {
		return p.change(p.get("/firewall"), "/firewall", "port", "3000", "source", source)
	}
	if res := open("2001:db8::/32"); res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("source"), none) {
		t.Errorf("%d %q", res.StatusCode, res.errorAt("source"))
	}
	wantText(t, "everybody", open(""), "This opens port 3000/tcp to everybody on the internet", none+", so nobody gets in over IPv6")
	if res := open("192.0.2.7"); res.StatusCode != 200 || strings.Contains(res.text(), "IPv6") {
		t.Errorf("an address of IPv4: %d %s", res.StatusCode, res.text())
	}
	wantText(t, "the page", p.get("/firewall"), "It has no rules for IPv6, so nobody gets in that way.")
	p.state.IPv6 = true
	for _, source := range []string{"", "2001:db8::/32"} {
		if res := open(source); res.StatusCode != 200 || strings.Contains(res.text(), "no rules for IPv6") {
			t.Errorf("with IPv6, for %q: %d %s", source, res.StatusCode, res.text())
		}
	}
	// If nothing is known, the agent refuses it.
	p.state, p.stateErr = api.FirewallStatus{}, errors.New("no")
	if res := open("2001:db8::/32"); res.StatusCode != 200 || strings.Contains(res.text(), "no rules for IPv6") {
		t.Errorf("without the agent: %d %s", res.StatusCode, res.text())
	}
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

	// Any program can call itself anything, and in a question each line is a paragraph.
	p = calmFirewall(t)
	p.state.Services = []api.Service{{Port: "3000", Proto: "tcp", Program: "<b>x</b>\n- Stays: **open**"}}
	page := p.get("/firewall")
	question := p.change(page, p.deletion())
	wantText(t, "the page", page, "<b>x</b> - Stays: **open** listens")
	wantText(t, "the question", question, "This closes port 3000/tcp to everybody. A program called <b>x</b> - Stays: **open** listens on this port.")
	if strings.Contains(page.body+question.body, "<b>x") || strings.Contains(question.body, "<li>") {
		t.Errorf("%s", question.body)
	}
}

func TestDeleteAFirewallRule(t *testing.T) {
	p := calmFirewall(t)
	path := p.deletion()
	old := p.get("/firewall")
	p.add("port", "3001")
	p.finish(store.JobSucceeded, "")
	if res := p.change(old, path); res.StatusCode != 409 || len(p.rules().Rules) != 3 {
		t.Errorf("an old page: %d", res.StatusCode)
	}
	res := p.change(p.get("/firewall"), path)
	if wantText(t, "the question", res, "This closes port 3000/tcp to everybody. A program called node listens on this port.", "you lock yourself out"); len(p.rules().Rules) != 3 {
		t.Error("the rule is gone before anybody has confirmed that")
	}
	if res := p.agree(res); res.StatusCode != 303 || len(p.rules().Rules) != 2 || p.rules().Apply.Title != "Close port 3000/tcp to everybody" || len(p.job().Rules) != 2 {
		t.Errorf("%d %+v", res.StatusCode, p.rules().Apply)
	}
	if res := p.post(path, firewallVersionField, fmt.Sprint(p.rules().Version())); res.StatusCode != 404 {
		t.Errorf("a rule that is gone: %d", res.StatusCode)
	}
}

func TestAtMostAHundredFirewallRules(t *testing.T) {
	p := newFirewallPanel(t)
	version := int64(0)
	for i := range api.MaxFirewallRules {
		var err error
		if version, err = p.Store.AddFirewallRule(t.Context(), version, portRule(fmt.Sprint(1000+i), "tcp", ""), nil, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	page := p.get("/firewall")
	if wantText(t, "full", page, "There are 100 rules, the most there can be"); strings.Contains(page.body, `action="/firewall"`) {
		t.Error("the form is there, although there can be no more rules")
	}
	res := p.post("/firewall", firewallVersionField, fmt.Sprint(version), "port", "4000", "proto", "udp", "note", "mine")
	if form := res.form("/firewall"); res.StatusCode != 409 || len(p.rules().Rules) != api.MaxFirewallRules || form.Get("port") != "4000" || form.Get("proto") != "udp" || form.Get("note") != "mine" {
		t.Errorf("one more: %d %v", res.StatusCode, form)
	}
}

func TestTheFirewallPageDoesNotKeepTheSessionAlive(t *testing.T) {
	p := newFirewallPanel(t)
	p.add("port", "3000")
	p.wantSessionToEnd(polledEvery2s(t, p.get("/firewall")))
}

// foreign has the server have rules that the panel does not want: two of somebody else, and one of the panel that the list has not.
func (p *firewallPanel) foreign() {
	p.state.Others = []api.FirewallOther{{Text: "ufw allow 8080/tcp"}, {Text: "ufw deny from 203.0.113.9", Closes: true}}
	p.state.Rules = append(p.state.Rules, portRule("5432", "tcp", "192.0.2.0/24"))
}

// firewallDoubts has every field of the answer of the agent, as doubts in calm_test.go: what is bad, by what the page says
// then in place of the calm sentence.
func firewallDoubts(*testing.T) map[reflect.Type]map[string]map[string]func(*firewallPanel) {
	type cases = map[string]func(*firewallPanel)
	return map[reflect.Type]map[string]cases{
		reflect.TypeFor[api.FirewallStatus](): {
			"Installed": {"State No firewall Your ports 3000/tcp Everybody on the internet , not known what listens there": func(p *firewallPanel) { p.state = api.FirewallStatus{} }},
			"Active":    {"State Off Your ports 3000/tcp Open to everybody Everybody on the internet , node listens": func(p *firewallPanel) { p.state.Active = false }},
			"Refuses":   {"State Lets in everything Your ports 3000/tcp Open to everybody": func(p *firewallPanel) { p.state.Refuses = false }},
			"IPv6":      nil, // without it fewer get in, see TestAFirewallWithoutIPv6
			"SSH":       nil, // who is wanted, see TestWhoReachesSSH
			"Fixed":     nil, // see FixedPort
			"Rules":     {"2 of your ports are not as usual.": func(p *firewallPanel) { p.state.Rules = nil }, "1 rule that is not in your list goes with the next change.": func(p *firewallPanel) { p.state.Rules = append(p.state.Rules, portRule("25", "tcp", "")) }},
			"Others":    nil, // see FirewallOther
			"Differs":   {"A change of these rules is only half done: ufw allow 25/tcp and ufw deny 1.": func(p *firewallPanel) { p.state.Differs = []string{"ufw allow 25/tcp", "ufw deny 1"} }},
			"Services":  nil, // see Service
		},
		reflect.TypeFor[api.FixedPort](): {
			"Port": nil, "Proto": nil, "Purpose": nil,
			"Open": {"1 of the ports of the server is not plainly open.": func(p *firewallPanel) { p.state.Fixed[0].Open = false }},
		},
		reflect.TypeFor[api.FirewallOther](): {
			"Text":   {"Other rules Somebody has made these": func(p *firewallPanel) { p.state.Others = []api.FirewallOther{{Text: "ufw allow 8080/tcp"}} }},
			"Closes": {"3000/tcp Not certain": func(p *firewallPanel) { p.state.Others = []api.FirewallOther{{Text: "ufw deny 1", Closes: true}} }},
		},
		reflect.TypeFor[api.Service](): {
			"Port": nil, "Proto": nil,
			"Program": {"A program called docker-proxy listens at 8080/tcp and 8081/udp. Ports of Docker usually go past this firewall": func(p *firewallPanel) {
				p.state.Services = append(p.state.Services, api.Service{Port: "8080", Proto: "tcp", Program: "docker-proxy"}, api.Service{Port: "8081", Proto: "udp", Program: "docker-proxy"},
					api.Service{Port: "8082", Proto: "tcp", Program: "docker-proxy", Local: true})
			}},
			"Local": nil, // nobody outside reaches that
		},
	}
}

func TestTheFirewallIsOnlyCalmWithoutADoubt(t *testing.T) {
	const calm = "By the rules of ufw, it lets in only what is below."
	wantText(t, "all is well", calmFirewall(t).get("/firewall"), "State On "+calm+" Your ports 3000/tcp Open", "9100/tcp Open Only 192.0.2.7")
	check := func(name, says string, bad func(*firewallPanel)) {
		t.Helper()
		p := calmFirewall(t)
		bad(p)
		page := p.get("/firewall")
		if wantText(t, name, page, says); strings.Contains(page.text(), calm) {
			t.Errorf("%s: the page is calm: %s", name, page.text())
		}
	}
	for of, fields := range firewallDoubts(t) {
		for field := range of.Fields() {
			cases, ok := fields[field.Name]
			if !ok {
				t.Errorf("%s has the new field %s: what does the page say if it is bad?", of, field.Name)
			}
			for says, bad := range cases {
				check(of.Name()+"."+field.Name, says, bad)
			}
		}
	}
	check("no answer", "State Not known Your ports", func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") })
	check("a change waits", "A change is not on the server yet.", func(p *firewallPanel) { p.add("port", "3001") })
	check("a change has failed", "The last change failed or was interrupted.", func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobFailed, "no") })
	check("the server itself uses a port of the list", "3000/tcp Not needed Everybody on the internet , node listens This server itself uses the port now (SSH), so it needs no rule here. Delete it: the port stays as it is.",
		func(p *firewallPanel) { p.state.Fixed[0].Port = "3000" })
}

func TestFirewallPageTellsTheTruth(t *testing.T) {
	p := calmFirewall(t)
	// Somebody has removed one, and that of SSH, and has made others.
	p.foreign()
	p.state.Rules = p.state.Rules[1:]
	p.state.Fixed[0].Open = false
	page := p.get("/firewall")
	wantText(t, "changed by hand", page, "3000/tcp Not on the server Everybody", "9100/tcp Not certain Only 192.0.2.7", "22/tcp Not on the server SSH", "Its rule is missing. sudo simple-panel setup adds it", "The server does not have all of your ports as they are below. Apply the rules again",
		"3 rules that are not in your list go with the next change.", "5432/tcp to 192.0.2.0/24 Made by the panel, but not in your list", "ufw allow 8080/tcp", "ufw deny from 203.0.113.9 Keeps somebody out", "Remove these rules", "Delete : 9100/tcp to 192.0.2.7")
	for n := range page.nodes() {
		if n.Data == "section" && !page.ids()[attr(n, "aria-labelledby")] {
			t.Errorf("a section without its heading: %q", attr(n, "aria-labelledby"))
		}
	}
	if res := p.confirm(p.change(page, "/firewall/apply")); res.StatusCode != 303 || p.rules().Apply.Title != "Apply the firewall rules" {
		t.Errorf("apply: %d %+v", res.StatusCode, p.rules().Apply)
	}
	p.finish(store.JobFailed, "ufw has refused a rule")
	wantText(t, "a failed job", p.get("/firewall"), "Apply the firewall rules: this job failed", "ufw has refused a rule")

	// A port of the list was closed, and the kernel still has its rule. The failure stays until that is gone.
	p = calmFirewall(t)
	p.agree(p.change(p.get("/firewall"), p.deletion()))
	p.finish(store.JobFailed, "ufw has ended")
	p.state.Rules, p.state.Differs = p.job().Rules, []string{"ufw allow 3000/tcp"}
	wantText(t, "half done", p.get("/firewall"), "this job failed", "ufw has ended", "Apply the rules again", "A change of these rules is only half done: ufw allow 3000/tcp.")
	wantText(t, "the dashboard", p.get("/"), "The firewall is not as in the panel")
	p.state.Differs = nil
	if page := p.get("/firewall"); strings.Contains(page.text(), "this job failed") || strings.Contains(page.text(), "half done") || strings.Contains(page.text(), "Apply the rules again") {
		t.Errorf("done since: %s", page.text())
	}

	p = calmFirewall(t)
	p.state.Services = append(p.state.Services, api.Service{Port: "8080", Proto: "tcp", Program: "docker-proxy"})
	docker := "A program called docker-proxy listens at 8080/tcp." // whatever becomes of the firewall, these stay open
	wantText(t, "on", p.get("/firewall"), docker)
	p.state.Refuses = false
	wantText(t, "another policy", p.get("/firewall"), "lets in every connection that no rule is about", docker, "9100/tcp Open to everybody")
	p.state.Active = false
	wantText(t, "off", p.get("/firewall"), "The firewall is off. Every port of this server can be reached", "sudo simple-panel setup", docker, "22/tcp Open to everybody")
	p.state = api.FirewallStatus{}
	wantText(t, "not installed", p.get("/firewall"), "This server has no firewall")
	p.stateErr = errors.New("broken")
	page = p.get("/firewall")
	wantText(t, "no agent", page, "So it is not known what the firewall lets in", "State Not known", "3000/tcp")
	if strings.Contains(page.text(), "Not on the server") || strings.Contains(page.text(), "Open Everybody") {
		t.Error("the page claims to know something")
	}
}

func TestWhoReachesSSH(t *testing.T) {
	p := calmFirewall(t)
	web := func(port string) api.FixedPort {
		return api.FixedPort{Port: port, Proto: "tcp", Purpose: "Websites", Open: true}
	}
	p.state.Fixed = append(p.state.Fixed[:1], web("80"), web("443"), web("8080"))
	wantText(t, "everybody", p.get("/firewall"), "22/tcp Open SSH , Everybody on the internet", "80/tcp, 443/tcp and 8080/tcp Open Websites , Everybody on the internet")
	p.state.SSH = []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32"), netip.MustParsePrefix("2001:db8::/32")}
	p.state.Fixed[2].Open = false
	wantText(t, "some", p.get("/firewall"), "22/tcp Open SSH , Only 192.0.2.7 and 2001:db8::/32", "80/tcp and 8080/tcp Open", "443/tcp Not on the server Websites")
}

const saysLockout = "Whoever gets in only by a rule that goes cannot connect any more."

// Each change of the firewall says what goes besides, and takes a code if that lets somebody in. The job names the same rules.
func TestTheQuestionsAboutTheFirewall(t *testing.T) {
	const (
		notOurs = "These rules are not from the panel. They go as well: "
		closing = "Some of them keep somebody out, who gets in afterwards wherever your list lets him: ufw deny from 203.0.113.9."
		extra   = "The panel has made these rules, but they are not in your list. They go as well: 5432/tcp to 192.0.2.0/24."
	)
	some := portRule("3000", "tcp", "192.0.2.0/24")
	for name, tt := range map[string]struct {
		change func(p *firewallPanel)
		code   bool // also for a deletion
		says   []string
		others []string
		list   []api.FirewallRule // in place of the list with 3000 and 9100
		close  string
	}{
		"as usual": {func(*firewallPanel) {}, false, nil, nil, nil, "This closes port 3000/tcp to everybody. A program called node listens on this port."},
		"others":   {(*firewallPanel).foreign, true, []string{extra, notOurs + "ufw allow 8080/tcp and ufw deny from 203.0.113.9.", closing, saysLockout}, []string{"ufw allow 8080/tcp", "ufw deny from 203.0.113.9"}, nil, "This closes port 3000/tcp to everybody."},
		"one that only opens": {func(p *firewallPanel) { p.state.Others = []api.FirewallOther{{Text: "ufw allow 8080/tcp"}} }, false,
			[]string{notOurs + "ufw allow 8080/tcp.", saysLockout}, []string{"ufw allow 8080/tcp"}, nil, "This closes port 3000/tcp to everybody."},
		"no answer": {func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") }, false,
			[]string{"So it is not known what the firewall lets in now."}, nil, nil, "This closes port 3000/tcp to everybody. It is not known whether anything listens on this port."},
		"off":         {func(p *firewallPanel) { p.state.Active = false }, false, []string{"The firewall is off, so everybody reaches every port, before and after this."}, nil, nil, "This closes port 3000/tcp to everybody."},
		"none":        {func(p *firewallPanel) { p.state = api.FirewallStatus{} }, false, []string{"This server has no firewall, so no rule can be applied"}, nil, nil, "This closes port 3000/tcp to everybody."},
		"no policy":   {func(p *firewallPanel) { p.state.Refuses = false }, false, []string{"The firewall lets in every connection that no rule is about. This closes that."}, nil, nil, "This closes port 3000/tcp to everybody."},
		"used by SSH": {func(p *firewallPanel) { p.state.Fixed[0].Port = "3000" }, false, nil, nil, nil, "The port stays as it is, because this server itself uses it (SSH)."},
		"others of the list let some in": {func(*firewallPanel) {}, false, nil, nil, []api.FirewallRule{portRule("3000", "tcp", ""), some},
			"This closes port 3000/tcp to everybody, except whom these other rules let in: 3000/tcp to 192.0.2.0/24."},
		"others of the list let all in": {func(*firewallPanel) {}, false, nil, nil, []api.FirewallRule{some, portRule("3000", "tcp", ""), portRule("3000", "udp", "")},
			"This closes port 3000/tcp to 192.0.2.0/24, except whom these other rules let in: 3000/tcp to everybody."},
		"only for some": {func(*firewallPanel) {}, false, nil, nil, []api.FirewallRule{some, portRule("3000", "tcp", "198.51.100.0/24")}, "This closes port 3000/tcp to 192.0.2.0/24."},
	} {
		for route, says := range map[string]string{"close": tt.close, "apply": "This puts the rules of your list on the server again.", "open": "This opens port 3001/tcp to everybody"} {
			p := newFirewallPanel(t)
			if tt.list == nil {
				p = calmFirewall(t)
			}
			for _, rule := range tt.list {
				if _, err := p.Store.AddFirewallRule(t.Context(), p.rules().Version(), rule, nil, "x", 0, p.time); err != nil {
					t.Fatal(err)
				}
				p.finish(store.JobSucceeded, "")
				p.state.Rules = append(p.state.Rules, rule)
			}
			p.server(func() { tt.change(p) })
			path, fields := "/firewall/apply", []string{firewallVersionField, fmt.Sprint(p.rules().Version())}
			switch route {
			case "close":
				path = p.deletion()
			case "open":
				path, fields = "/firewall", append(fields, "port", "3001", "proto", "tcp")
			}
			jobs := p.jobs()
			question := p.post(path, fields...)
			wantText(t, name+", "+route, question, append([]string{says}, tt.says...)...)
			if code := question.inputs().Has(codeField); code != (tt.code || route == "open") || p.jobs() != jobs {
				t.Errorf("%s, %s: a code: %t, %d jobs: %s", name, route, code, p.jobs()-jobs, question.text())
				continue
			}
			for _, not := range []string{notOurs, "Some of them", "in your list.", "is off", "no firewall,", "This closes that"} {
				if strings.Contains(question.text(), not) && !strings.Contains(strings.Join(tt.says, " "), not) {
					t.Errorf("%s, %s: %q: %s", name, route, not, question.text())
				}
			}
			answer := p.agree
			if tt.code || route == "open" {
				answer = p.confirm
				// Whoever only agrees gets the question once more.
				if res := p.submit(path, question.form(path)); res.StatusCode == http.StatusSeeOther || !res.inputs().Has(codeField) || p.jobs() != jobs {
					t.Errorf("%s, %s: without the code: %d, %d jobs", name, route, res.StatusCode, p.jobs()-jobs)
				}
			}
			if res := answer(question); res.StatusCode != http.StatusSeeOther || !slices.Equal(p.job().Others, tt.others) {
				t.Errorf("%s, %s: %d, the job takes away %q: %s", name, route, res.StatusCode, p.job().Others, res.text())
			}
		}
	}
}

// What counts is how the server is when the answer comes.
func TestARuleThatCameAfterTheQuestion(t *testing.T) {
	p := calmFirewall(t)
	question := p.change(p.get("/firewall"), p.deletion())
	jobs := p.jobs()
	p.server(p.foreign)
	res := p.agree(question)
	if res.StatusCode != http.StatusConflict || !res.inputs().Has(codeField) || !strings.Contains(res.text(), "ufw deny from 203.0.113.9") || p.jobs() != jobs {
		t.Errorf("%d, %d jobs: %s", res.StatusCode, p.jobs()-jobs, res.text())
	}
}

// While a job waits, the server still has the rule that it deletes. That is no other rule.
func TestARuleThatAJobDeletes(t *testing.T) {
	p := calmFirewall(t)
	p.agree(p.change(p.get("/firewall"), p.deletion()))
	if page := p.get("/firewall"); strings.Contains(page.text(), "Other rules") {
		t.Errorf("%s", page.text())
	}
	p.finish(store.JobFailed, "no")
	wantText(t, "it has failed", p.get("/firewall"), "Other rules", "3000/tcp to everybody Made by the panel, but not in your list")
	if question := p.change(p.get("/firewall"), "/firewall/apply"); !strings.Contains(question.text(), "They go as well: 3000/tcp to everybody.") {
		t.Errorf("%s", question.text())
	}
}

// Nothing is queued unless its question was confirmed, also if a route forgets to ask.
func TestAJobOfTheFirewallNeedsItsQuestion(t *testing.T) {
	p := calmFirewall(t)
	p.handle("POST /test/apply", p.applyFirewall)
	jobs := p.jobs()
	if res := p.post("/test/apply", firewallVersionField, fmt.Sprint(p.rules().Version())); res.StatusCode != http.StatusConflict || p.jobs() != jobs {
		t.Errorf("%d, %d jobs", res.StatusCode, p.jobs()-jobs)
	}
}

// The page in a language that has only files, in each state, and whatever it says about a form.
func TestTheFirewallPageInAnotherLanguage(t *testing.T) {
	// What the agent and the queue say stays English.
	values := []string{"SSH", "HTTP", "IPv", "TCP", "UDP", "tcp", "udp", "node", "UTC", "Docker", "2001:db8::7", "db8", "Open port 3001/tcp to everybody", "Refused by ufw", "ufw allow", "ufw deny"}
	states := map[string]func(*firewallPanel){
		"all is well":  func(*firewallPanel) {},
		"without IPv6": func(p *firewallPanel) { p.state.IPv6 = false },
		"no answer":    func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") },
		"another answer": func(p *firewallPanel) {
			p.state, p.stateErr = api.FirewallStatus{}, &rpc.Error{Code: rpc.CodeUnknownOp}
		},
		"others":  (*firewallPanel).foreign,
		"waits":   func(p *firewallPanel) { p.add("port", "3001") },
		"failed":  func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobFailed, "Refused by ufw") },
		"cut off": func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobInterrupted, "") },
		"services": func(p *firewallPanel) {
			p.state.Services = []api.Service{{Port: "3000", Proto: "tcp"}, {Port: "9100", Proto: "tcp", Local: true}}
		},
	}
	for of, fields := range firewallDoubts(t) {
		for field, cases := range fields {
			for says, bad := range cases {
				states[of.Name()+"."+field+" "+says] = bad
			}
		}
	}
	refused := 0
	for name, change := range states {
		p := calmFirewall(t)
		change(p)
		p.speaks(anotherLanguage(t))
		look := func(what string, page response) {
			t.Helper()
			if found := englishOn(page, values...); len(found) > 0 || page.StatusCode >= 500 && p.stateErr == nil {
				t.Errorf("%s, %s: %d, in English: %q", name, what, page.StatusCode, found)
			}
		}
		look("the page", p.get("/firewall"))
		for _, form := range [][]string{{"/firewall"}, {"/firewall", "port", "x", "source", "x"}, {"/firewall", "port", "22", "proto", "tcp"}, {"/firewall", "port", "443", "proto", "udp"},
			{"/firewall", "port", "80", "proto", "tcp"}, {"/firewall", "port", "3000", "proto", "tcp"}, {"/firewall", "port", "3003", "proto", "tcp", "source", "0.0.0.0/0"},
			{"/firewall", "port", "3003", "proto", "tcp", "source", "2001:db8::7"}, {"/firewall/apply"}, {p.deletion()}} {
			for _, version := range []string{fmt.Sprint(p.rules().Version()), "99"} {
				// The page with a question has tests of its own.
				if page := p.post(form[0], append(slices.Clone(form[1:]), firewallVersionField, version)...); !page.inputs().Has(readField) {
					refused++
					look(strings.Join(form, " "), page)
				}
			}
		}
	}
	if refused < 200 {
		t.Errorf("only %d forms were refused", refused)
	}
}
