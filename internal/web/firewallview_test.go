package web

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// calmFirewall is one about which nothing is to be said: two ports of the list, for everybody and for some.
func calmFirewall(t *testing.T) *firewallPanel {
	t.Helper()
	p := newFirewallPanel(t)
	p.state.IPv6 = true
	p.add("port", "3000")
	p.finish(store.JobSucceeded, "")
	p.add("port", "9100", "source", "192.0.2.7")
	p.finish(store.JobSucceeded, "")
	p.state.Rules = inOrder(serverRule(t, "ufw allow 3000/tcp", true), serverRule(t, "ufw allow from 192.0.2.7 to any port 9100 proto tcp", true))
	return p
}

// firewallDoubts has every field of the answer of the agent, as doubts in calm_test.go: what is bad, by what the page says
// then in place of the calm sentence.
func firewallDoubts(t *testing.T) map[reflect.Type]map[string]map[string]func(*firewallPanel) {
	t.Helper()
	type cases = map[string]func(*firewallPanel)
	fixed := func(change func(*api.FixedPort)) func(*firewallPanel) {
		return func(p *firewallPanel) { p.state.Fixed[0].Open = false; change(&p.state.Fixed[0]) }
	}
	rule := func(change func(*api.FirewallEntry)) func(*firewallPanel) {
		return func(p *firewallPanel) { change(&p.state.Rules[0]) }
	}
	another := func(text string, own bool) func(*firewallPanel) {
		return func(p *firewallPanel) { p.state.Rules = inOrder(append(p.state.Rules, serverRule(t, text, own))...) }
	}
	return map[reflect.Type]map[string]cases{
		reflect.TypeFor[api.FirewallStatus](): {
			"Installed": {"State No firewall Your ports 3000/tcp Open to everybody not known what listens there": func(p *firewallPanel) { p.state = api.FirewallStatus{} }},
			"Active":    {"State Off Your ports 3000/tcp Open to everybody node listens": func(p *firewallPanel) { p.state.Active = false }},
			"Incoming": {
				"State Lets in everything Your ports":                                                      func(p *firewallPanel) { p.state.Incoming = "allow" },
				"State Not certain It is not certain what it does with connections that no rule is about.": func(p *firewallPanel) { p.state.Incoming = "" },
			},
			"IPv6":       nil, // without it fewer get in, see TestWithoutAFirewallNoPortSeemsClosed
			"Fixed":      nil, // see FixedPort
			"Rules":      {"2 of your ports are not as usual.": func(p *firewallPanel) { p.state.Rules = nil }},
			"Services":   nil, // see Service
			"SSH":        nil, // Fixed says what these come to
			"Unfinished": {"The last change failed or was interrupted.": func(p *firewallPanel) { p.state.Unfinished = true }},
		},
		reflect.TypeFor[api.FixedPort](): {
			"Port": nil, "Proto": nil, "Purpose": nil,
			"Open":    {"1 of the ports of the server is not plainly open.": fixed(func(*api.FixedPort) {})},
			"Only":    {"22/tcp Only for IPv6 SSH Run sudo simple-panel setup to open it for all.": fixed(func(f *api.FixedPort) { f.Only = "IPv6" })},
			"Unclear": {"22/tcp Not certain SSH It is not certain whether this rule keeps the port closed: ufw deny in on x": fixed(func(f *api.FixedPort) { f.Open, f.Unclear = true, "ufw deny in on x" })},
			"Limited": {"22/tcp Only for some SSH Only for me. The setup leaves that as it is.": fixed(func(f *api.FixedPort) { f.Limited = "Only for me" })},
			"Closed":  {"22/tcp Closed SSH Because of the rule ufw deny 22 .": fixed(func(f *api.FixedPort) { f.Closed = "ufw deny 22" })},
			"Alone":   {"22/tcp Only for IPv4 SSH The setup leaves this SSH server": fixed(func(f *api.FixedPort) { f.Only, f.Alone = "IPv4", true })},
		},
		reflect.TypeFor[api.FirewallEntry](): {
			"Text": nil,
			"Own": {
				"1 rule that the panel has not made lets somebody in.": another("ufw allow 5432/tcp", false),
				"1 rule of the panel is not in your list .":            another("ufw allow 5432/tcp", true),
			},
			"Setup":   nil, // see FirewallStatus.SSH
			"Left":    {"An old port of SSH is still open.": func(p *firewallPanel) { another("ufw allow 23/tcp", false)(p); p.state.Rules[2].Left = true }},
			"Action":  {"3000/tcp Closed Everybody on the internet": rule(func(e *api.FirewallEntry) { e.Action = "deny" })},
			"Match":   {"ufw allow 6000:6100/tcp Open Everybody on the internet": another("ufw allow 6000:6100/tcp", false)},
			"Unclear": {"ufw allow in on x Not certain The panel cannot tell what exactly this rule lets in.": another("ufw allow in on x", false)},
			"IPv4":    {"3000/tcp Only for IPv6": rule(func(e *api.FirewallEntry) { *e = half(*e, "IPv6") })},
			"IPv6":    {"3000/tcp Only for IPv4": rule(func(e *api.FirewallEntry) { *e = half(*e, "IPv4") })},
			"Only": {"5432/tcp Only for IPv4 Everybody on the internet": func(p *firewallPanel) {
				p.state.Rules = append(p.state.Rules, half(serverRule(t, "ufw allow 5432/tcp", true), "IPv4"))
			}},
			"Rule": {"3000/tcp Not on the server": rule(func(e *api.FirewallEntry) { e.Rule = nil })},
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

	// What only keeps somebody out is no doubt, and is said nevertheless.
	p := calmFirewall(t)
	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw deny 25", false), serverRule(t, "ufw allow out 53", false))
	wantText(t, "rules that open nothing", p.get("/firewall"), calm, "2 rules that let nobody in ufw deny 25 ufw allow out 53")
}

// Nobody may take a port for closed, or for open to some only, if the firewall does not see to that.
func TestWithoutAFirewallNoPortSeemsClosed(t *testing.T) {
	p := calmFirewall(t)
	was := p.state
	p.state.Active = false
	p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny 3000/tcp", false)}, was.Rules...)...)
	p.state.Fixed = []api.FixedPort{{Port: "22", Proto: "tcp", Purpose: "SSH", Closed: "ufw deny 22"}}
	page := p.get("/firewall")
	wantText(t, "off", page, "3000/tcp Open to everybody", "9100/tcp Open to everybody nothing listens there right now The rule is only for 192.0.2.7, but that does not count now.", "22/tcp Open to everybody SSH")
	for _, not := range []string{"Closed", "Only 192.0.2.7", "it refuses"} {
		if strings.Contains(page.text(), not) {
			t.Errorf("off: %q in %s", not, page.text())
		}
	}
	p.state = was
	p.state.Incoming = "allow"
	wantText(t, "everything is let in", p.get("/firewall"), "3000/tcp Open Everybody", "9100/tcp Open to everybody")
	// Here a rule keeps the others out.
	p.state.Rules = inOrder(append(slices.Clone(was.Rules), serverRule(t, "ufw deny 9100/tcp", false))...)
	wantText(t, "the rest is closed", p.get("/firewall"), "9100/tcp Open Only 192.0.2.7")
	p.state.Rules = inOrder(serverRule(t, "ufw deny 3000/tcp", true), was.Rules[1])
	wantText(t, "closed by a rule that was changed", p.get("/firewall"), "3000/tcp Closed")

	p.state = was
	p.add("port", "3002", "source", "2001:db8::7")
	p.finish(store.JobSucceeded, "")
	p.state.IPv6 = false
	page = p.get("/firewall")
	wantText(t, "no rules for IPv6", page, "It has no rules for IPv6, so nobody gets in that way.", "3002/tcp Closed Only 2001:db8::7 , nothing listens there right now The firewall has no rules for IPv6")
	if strings.Contains(page.text(), "Apply the rules again") {
		t.Error("the page offers what does not help")
	}
}

// Whoever closes a port reads before that whether it is closed then, who needs it, and that he can lock himself out.
func TestTheQuestionBeforeAPortIsClosed(t *testing.T) {
	const lockout = "Whoever gets in only by a rule that goes cannot connect any more. Whoever is connected already can go on until that connection ends. If such a rule is your only way to the server, for example over a VPN, you lock yourself out."
	const closes, deletes = "This closes port 3000/tcp to everybody.", "This deletes the rule of the panel that opens port 3000/tcp to everybody."
	range3000 := serverRule(t, "ufw allow 2990:3010/tcp", false)
	for name, tt := range map[string]struct {
		change func(p *firewallPanel)
		wants  []string
	}{
		"as usual": {func(*firewallPanel) {}, []string{closes + " A program called node listens on this port.", lockout}},
		"nobody can tell": {func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") },
			[]string{closes, "So it is not known what the firewall lets in now.", "It is not known whether anything listens", lockout}},
		"off": {func(p *firewallPanel) { p.state.Active = false }, []string{deletes + " The firewall is off, so everybody still reaches the port"}},
		"none": {func(p *firewallPanel) { p.state = api.FirewallStatus{} },
			[]string{deletes + " This server has no firewall, so everybody reaches the port", "It is not known whether anything listens"}},
		"no policy":    {func(p *firewallPanel) { p.state.Incoming = "allow" }, []string{deletes + " The port stays open, because the firewall lets in every connection that no rule is about."}},
		"used by SSH":  {func(p *firewallPanel) { p.state.Fixed[0].Port = "3000" }, []string{deletes + " The port stays as it is, because this server itself uses it (SSH)."}},
		"another rule": {func(p *firewallPanel) { p.state.Rules = append(p.state.Rules, range3000) }, []string{deletes + " The port stays open to those whom this rule is for, because of another rule: ufw allow 2990:3010/tcp."}},
		"a rule closes it": {func(p *firewallPanel) {
			p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny 3000", false)}, append(p.state.Rules, range3000)...)...)
		}, []string{deletes + " Another rule already keeps the port closed to those whom this one is for: ufw deny 3000."}},
		"gone already": {func(p *firewallPanel) { p.state.Rules = p.state.Rules[1:] }, []string{deletes + " The server does not have it now, so the port stays as it is."}},
		"another is gone": {func(p *firewallPanel) { p.state.Rules = p.state.Rules[:1] },
			[]string{closes, lockout, "The server does not have these rules of your list as they should be, and gets them as well: 9100/tcp to 192.0.2.7."}},
	} {
		p := calmFirewall(t)
		page := p.get("/firewall")
		tt.change(p)
		res := p.change(page, fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID))
		wantText(t, name, res, tt.wants...)
		if strings.Contains(res.text(), lockout) != slices.Contains(tt.wants, lockout) || len(p.rules().Rules) != 2 {
			t.Errorf("%s: %s", name, res.text())
		}
		if res := p.answer(res); res.StatusCode != http.StatusSeeOther || len(p.rules().Rules) != 1 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// What comes along from before is in every question, and so is that a rule limits nothing.
func TestTheQuestionsAboutPortsSayWhatElseTheyChange(t *testing.T) {
	p := calmFirewall(t)
	p.agree(p.change(p.get("/firewall"), fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID)))
	p.finish(store.JobFailed, "no")
	p.state.Rules = p.state.Rules[:1] // that of port 9100 is gone
	const opens = "The server does not have these rules of your list as they should be, and gets them as well: 9100/tcp to 192.0.2.7."
	const lockout = "you lock yourself out."
	const mayCome = "If the server lacks rules of your list, they come with it. Whether it lacks any is not known now."
	const closes = "An earlier change was to delete these rules, and this does it as well: 3000/tcp to everybody."
	open := func() response {
		return p.change(p.get("/firewall"), "/firewall", "port", "3001", "source", "192.0.2.8")
	}
	again := func() response { return p.change(p.get("/firewall"), "/firewall/apply") }
	wantText(t, "opening", open(), "This opens port 3001/tcp to 192.0.2.8 and nobody else.", opens, closes, lockout)
	wantText(t, "applying", again(), "This brings the server to the rules of your list again. Other rules stay as they are.", opens, closes, lockout)
	was := p.state
	p.state, p.stateErr = api.FirewallStatus{}, errors.New("no")
	wantText(t, "without an answer", again(), "So it is not known what the firewall lets in now.", mayCome, closes, lockout)
	wantText(t, "opening without an answer", open(), "This opens port 3001/tcp to 192.0.2.8. ", "So it is not known what the firewall lets in now.", mayCome, closes, lockout)
	p.state, p.stateErr = was, nil
	p.state.Rules = inOrder(serverRule(t, "ufw allow from 192.0.2.7 to any port 9100 proto tcp", true))
	wantText(t, "nothing to do", again(), "By the rules of ufw, the server has all of them already.")

	left := serverRule(t, "ufw allow from 192.0.2.8 to any port 3001 proto tcp", false)
	left.Left = true
	p.state.Rules = append(p.state.Rules, left)
	if page := open().text(); strings.Contains(page, "Others get in") {
		t.Errorf("the same rule lets in nobody else: %s", page)
	}
	p.state.Rules = slices.Insert(p.state.Rules, 1, serverRule(t, "ufw allow 3001/tcp", false))
	wantText(t, "open to others", open(), "This opens port 3001/tcp to 192.0.2.8. Others get in there as well, because of another rule: ufw allow 3001/tcp.")
	p.state.Active = false
	wantText(t, "off", open(), "The firewall is off, so everybody reaches every port now, whatever this rule says.")
	p.state.Active, p.state.Incoming = true, "allow"
	wantText(t, "no policy", open(), "so this rule keeps nobody out.")
	// What goes as well keeps no port open.
	p.state = was
	some := serverRule(t, "ufw allow from 192.0.2.7 to any port 3000 proto tcp", true)
	p.state.Rules = inOrder(p.state.Rules[0], some)
	question := p.change(p.get("/firewall"), "/firewall/unlisted/delete", "port", "3000", "proto", "tcp", "source", "192.0.2.7")
	wantText(t, "a rule that is covered", question, "This closes port 3000/tcp to 192.0.2.7.", closes)
	p.state = api.FirewallStatus{}
	wantText(t, "none", open(), "This server has no firewall, so everybody reaches every port now, and the rule cannot be added.", "It is not known whether anything listens")
}

// A form that has come back is unfolded, and any other one is not.
func TestTheFormForAPortComesBackUnfolded(t *testing.T) {
	p := calmFirewall(t)
	unfolded := func(res response) bool {
		for n := range res.nodes() {
			if attr(n, "id") == "open" {
				return has(n, "open")
			}
		}
		t.Fatalf("no form: %s", res.text())
		return false
	}
	page := p.get("/firewall")
	if unfolded(page) || !unfolded(p.change(page, "/firewall", "port", "x")) || !unfolded(p.change(page, "/firewall", "port", "")) {
		t.Error("the form is unfolded when nobody has sent it, or folded when it comes back")
	}
	p.add("port", "3001")
	if res := p.change(page, "/firewall", "note", "mine"); res.StatusCode != http.StatusConflict || !unfolded(res) || res.form("/firewall").Get("note") != "mine" {
		t.Errorf("an old page: %d %s", res.StatusCode, res.text())
	}
}

// Any program can call itself anything, and that is in a question as well, where each line is a paragraph.
func TestTheNameOfAProgramAtAPortIsOneLine(t *testing.T) {
	p := calmFirewall(t)
	p.state.Services = []api.Service{{Port: "3000", Proto: "tcp", Program: "<b>x</b>\n- Stays: **open**"}}
	page := p.get("/firewall")
	question := p.change(page, fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID))
	wantText(t, "the page", page, "<b>x</b> - Stays: **open** listens")
	wantText(t, "the question", question, "This closes port 3000/tcp to everybody. A program called <b>x</b> - Stays: **open** listens on this port.")
	if strings.Contains(page.body+question.body, "<b>x") || strings.Contains(question.body, "<li>") {
		t.Errorf("%s", question.body)
	}
}

// The page in a language that has only files, in each state, and whatever it says about a form.
func TestTheFirewallPageInAnotherLanguage(t *testing.T) {
	// What the agent and the queue say stays English.
	values := []string{"SSH", "HTTP", "IPv", "TCP", "UDP", "tcp", "udp", "node", "UTC", "Docker", "2001:db8::7", "Only for me", "db8",
		"Open port 3001/tcp to everybody", "Refused by ufw", "ufw allow 5432/tcp", "ufw allow in on x"}
	states := map[string]func(*firewallPanel){
		"all is well":  func(*firewallPanel) {},
		"without IPv6": func(p *firewallPanel) { p.state.IPv6 = false },
		"no answer":    func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") },
		"another answer": func(p *firewallPanel) {
			p.state, p.stateErr = api.FirewallStatus{}, &rpc.Error{Code: rpc.CodeUnknownOp}
		},
		"waits":   func(p *firewallPanel) { p.add("port", "3001") },
		"failed":  func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobFailed, "Refused by ufw") },
		"cut off": func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobInterrupted, "") },
		"services": func(p *firewallPanel) {
			p.state.Services = []api.Service{{Port: "3000", Proto: "tcp"}, {Port: "9100", Proto: "tcp", Local: true}}
		},
		"services of others": func(p *firewallPanel) {
			p.state.Services = []api.Service{{Port: "3000", Proto: "tcp", Program: "node", Local: true}}
			p.state.Rules = append(p.state.Rules, serverRule(t, "ufw deny 1", false), serverRule(t, "ufw deny 2", true))
		},
		"closed by others": func(p *firewallPanel) {
			p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny 3000", false), serverRule(t, "ufw deny in on x", false), serverRule(t, "ufw allow 3000/tcp", false)}, p.state.Rules...)...)
		},
		"containers without a policy": func(p *firewallPanel) {
			p.state.Services, p.state.Incoming = []api.Service{{Port: "8080", Proto: "tcp", Program: "docker-proxy"}}, "allow"
		},
		"others are kept out": func(p *firewallPanel) {
			p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny from 192.0.2.7", false), serverRule(t, "ufw allow 1:2/tcp", false), serverRule(t, "ufw allow from 192.0.2.0/24 to any port 3:4 proto tcp", false)}, p.state.Rules...)...)
		},
		"left": func(p *firewallPanel) { p.state.Rules[0].Own, p.state.Rules[0].Left = false, true },
		"full": func(p *firewallPanel) {
			for i := len(p.rules().Rules); i < api.MaxFirewallRules; i++ {
				if _, err := p.Store.AddFirewallRule(t.Context(), p.rules().Version(), *portRule(fmt.Sprint(10000+i), "tcp", ""), nil, "x", 0, p.time); err != nil {
					t.Fatal(err)
				}
				p.finish(store.JobSucceeded, "")
			}
		},
	}
	for of, fields := range firewallDoubts(t) {
		for field, cases := range fields {
			for says, bad := range cases {
				states[of.Name()+"."+field+" "+says] = bad
			}
		}
	}
	// englishOn leaves out code, and a rule can have words beside it there.
	p := calmFirewall(t)
	p.speaks(anotherLanguage(t))
	p.state.Rules = append(p.state.Rules, half(serverRule(t, "ufw allow 25/tcp", false), "IPv4"), half(serverRule(t, "ufw deny 26/tcp", false), "IPv6"))
	wantText(t, "halves", p.get("/firewall"), "ufw allow 25/tcp (ｏｎｌｙ ｆｏｒ IPv4)", "ufw deny 26/tcp (ｏｎｌｙ ｆｏｒ IPv6)")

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
		first := fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID)
		for _, form := range [][]string{{"/firewall"}, {"/firewall", "port", "x", "source", "x"}, {"/firewall", "port", "22", "proto", "tcp"}, {"/firewall", "port", "443", "proto", "udp"}, {"/firewall", "port", "8443", "proto", "tcp"},
			{"/firewall", "port", "80", "proto", "tcp"}, {"/firewall", "port", "3000", "proto", "tcp"}, {"/firewall", "port", "5432", "proto", "tcp"}, {"/firewall", "port", "3003", "proto", "tcp", "source", "0.0.0.0/0"},
			{"/firewall", "port", "3003", "proto", "tcp", "source", "2001:db8::7"}, {"/firewall/apply"}, {first}, {"/firewall/unlisted/delete", "port", "1", "proto", "tcp"}} {
			for _, version := range []string{fmt.Sprint(p.rules().Version()), "99"} {
				// The page with a question has tests of its own.
				if page := p.post(form[0], append(slices.Clone(form[1:]), firewallVersionField, version)...); !page.inputs().Has(readField) {
					refused++
					look(strings.Join(form, " "), page)
				}
			}
		}
	}
	if refused < 300 {
		t.Errorf("only %d forms were refused", refused)
	}
}

// Two things are often true at once. The worst one is the state, and what else keeps the port closed or open is said too.
func TestARuleIsComparedWithTheWorstFirst(t *testing.T) {
	rule := func(text string, own bool) api.FirewallEntry { return serverRule(t, text, own) }
	mine, some := rule("ufw allow 3000/tcp", true), rule("ufw allow from 192.0.2.7 to any port 3000 proto tcp", true)
	doubt, deny := rule("ufw deny in on x", false), rule("ufw deny 3000", false)
	left := rule("ufw allow 3000/tcp", false)
	left.Left = true
	const maybe = "It is not certain whether this rule keeps the port closed: ufw deny in on x"
	const lacking = "The server does not have this rule as it should be."
	for name, tt := range map[string]struct {
		change  func(state *api.FirewallStatus)
		rules   []api.FirewallEntry
		from    string
		want    string
		lacking bool
	}{
		"there":                          {nil, inOrder(mine), "", "Open", false},
		"for some":                       {nil, inOrder(some), "192.0.2.7/32", "Open", false},
		"missing":                        {nil, nil, "", "Not on the server", true},
		"missing, and perhaps closed":    {nil, inOrder(doubt), "", "Not on the server|" + maybe, true},
		"half, and perhaps closed":       {nil, inOrder(doubt, half(mine, "IPv4")), "", "Only for IPv4|" + maybe, true},
		"left, and perhaps closed":       {nil, inOrder(doubt, left), "", "Open for now|SSH has used this port before. Only the rule from that time keeps it open, and the next setup will close it.|" + maybe, true},
		"perhaps closed":                 {nil, inOrder(doubt, mine), "", "Not certain|" + maybe, false},
		"closed by another, and missing": {nil, inOrder(deny), "", "Closed|Kept closed by a rule that the panel has not made: ufw deny 3000", false},
		"changed":                        {nil, inOrder(rule("ufw deny 3000/tcp", true)), "", "Closed|Somebody has changed this rule on the server, so that it closes the port. The next change opens it again.", true},
		"opened by another":              {nil, inOrder(rule("ufw allow 3000/tcp", false)), "", "Open|Opened by a rule that the panel has not made: ufw allow 3000/tcp", false},
		"off":                            {func(s *api.FirewallStatus) { s.Active = false }, inOrder(deny, some), "192.0.2.7/32", "Open to everybody", false},
		"off, and missing":               {func(s *api.FirewallStatus) { s.Active = false }, nil, "", "Open to everybody|" + lacking, true},
		"off, and used by the server": {func(s *api.FirewallStatus) {
			s.Active, s.Fixed = false, []api.FixedPort{{Port: "3000", Proto: "tcp", Purpose: "SSH"}}
		}, inOrder(mine), "", "Open to everybody|This server itself uses the port now (SSH), so it needs no rule here. Delete it: the port stays as it is.", false},
		"used by the server, and closed": {func(s *api.FirewallStatus) {
			s.Fixed = []api.FixedPort{{Port: "3000", Proto: "tcp", Purpose: "SSH", Closed: "ufw deny 3000"}}
		}, inOrder(deny), "", "Not needed|This server itself uses the port now (SSH), so it needs no rule here. Delete it: the port stays as it is.", false},
		"no policy, for some":                  {func(s *api.FirewallStatus) { s.Incoming = "allow" }, inOrder(some), "192.0.2.7/32", "Open to everybody", false},
		"no policy, one other closed":          {func(s *api.FirewallStatus) { s.Incoming = "allow" }, inOrder(some, rule("ufw deny from 192.0.2.8", false)), "192.0.2.7/32", "Open to others as well", false},
		"no policy, one other perhaps closed":  {func(s *api.FirewallStatus) { s.Incoming = "allow" }, inOrder(some, rule("ufw deny in on eth0", false)), "192.0.2.7/32", "Not certain", false},
		"no policy, missing, one other closed": {func(s *api.FirewallStatus) { s.Incoming = "allow" }, inOrder(rule("ufw deny from 192.0.2.8", false)), "192.0.2.7/32", "Open to others as well|" + lacking, true},
		"no policy and no IPv6":                {func(s *api.FirewallStatus) { s.Incoming, s.IPv6 = "allow", false }, inOrder(some), "192.0.2.7/32", "Open to everybody", false},
		"no policy, others closed":             {func(s *api.FirewallStatus) { s.Incoming = "allow" }, inOrder(some, deny), "192.0.2.7/32", "Open", false},
		"no policy, and missing":               {func(s *api.FirewallStatus) { s.Incoming = "allow" }, nil, "", "Open to everybody|" + lacking, true},
		"no policy, but closed":                {func(s *api.FirewallStatus) { s.Incoming = "allow" }, inOrder(deny, mine), "", "Closed|Kept closed by a rule that the panel has not made: ufw deny 3000", false},
		"limited":                              {nil, inOrder(rule("ufw limit 3000/tcp", true)), "", "Limited|Somebody has limited on the server how often one can connect. The next change takes that limit away.", true},
		"others by a range":                    {nil, inOrder(some, rule("ufw allow 2990:3010/tcp", false)), "192.0.2.7/32", "Open|Others get in as well, because of another rule: ufw allow 2990:3010/tcp", false},
		"others perhaps":                       {nil, inOrder(some, rule("ufw allow in on wg0", false)), "192.0.2.7/32", "Open|Others may get in as well, because of another rule: ufw allow in on wg0", false},
		"others of the list":                   {nil, inOrder(some, rule("ufw allow from 192.0.2.8 to any port 3000 proto tcp", true)), "192.0.2.7/32", "Open", false},
		"only this one is out":                 {func(s *api.FirewallStatus) { s.Incoming = "allow" }, inOrder(rule("ufw deny from 192.0.2.7", false), some), "192.0.2.7/32", "Open to others|Kept closed by a rule that the panel has not made: ufw deny from 192.0.2.7", false},
		"halves that differ": {nil, []api.FirewallEntry{half(inOrder(rule("ufw deny 3000/tcp", true))[0], "IPv4"), half(inOrder(mine)[0], "IPv6")}, "",
			"Closed for some|Somebody has changed this rule on the server, so that it closes the port. The next change opens it again.", true},
		"halves the other way round": {nil, []api.FirewallEntry{half(inOrder(mine)[0], "IPv4"), half(inOrder(rule("ufw reject 3000/tcp", true))[0], "IPv6")}, "",
			"Closed for some|Somebody has changed this rule on the server, so that it closes the port. The next change opens it again.", true},
		"one half limited": {nil, []api.FirewallEntry{half(inOrder(mine)[0], "IPv4"), half(inOrder(rule("ufw limit 3000/tcp", true))[0], "IPv6")}, "",
			"Limited|Somebody has limited on the server how often one can connect. The next change takes that limit away.", true},
		"policy not known":                {func(s *api.FirewallStatus) { s.Incoming = "" }, inOrder(mine), "", "Open", false},
		"policy not known, for some":      {func(s *api.FirewallStatus) { s.Incoming = "" }, inOrder(some), "192.0.2.7/32", "Not certain", false},
		"without IPv6":                    {func(s *api.FirewallStatus) { s.IPv6 = false }, nil, "2001:db8::7/128", "Closed|The firewall has no rules for IPv6, so nobody gets in from this address.", false},
		"without IPv6, off":               {func(s *api.FirewallStatus) { s.IPv6, s.Active = false, false }, nil, "2001:db8::7/128", "Open to everybody", false},
		"without IPv6 and without policy": {func(s *api.FirewallStatus) { s.IPv6, s.Incoming = false, "allow" }, nil, "2001:db8::7/128", "Open to others|The firewall has no rules for IPv6, so nobody gets in from this address.", false},
		"no firewall":                     {func(s *api.FirewallStatus) { *s = api.FirewallStatus{} }, nil, "", "Open to everybody", false},
	} {
		state := api.FirewallStatus{Installed: true, Active: true, Incoming: "deny", IPv6: true, Rules: tt.rules}
		if tt.change != nil {
			tt.change(&state)
		}
		is := compareRule(state, *portRule("3000", "tcp", tt.from))
		var got []string
		if label, ok := is.State.Label.(texts.Text); ok {
			got = append(got, inQuestion(label))
		}
		for _, says := range is.Says {
			got = append(got, inQuestion(says))
		}
		if strings.Join(got, "|") != tt.want || is.Lacking != tt.lacking {
			t.Errorf("%s: %q, lacking: %t", name, got, is.Lacking)
		}
	}
}

// Nothing harmless hides what is wrong: each state of the firewall, with each one of the last change, with everything else at once.
func TestWhatIsWrongWithTheFirewallHidesNothingElse(t *testing.T) {
	const calm = "By the rules of ufw, it lets in only what is below."
	policies := map[string]func(p *firewallPanel){
		"State On":                 func(*firewallPanel) {},
		"State Off":                func(p *firewallPanel) { p.state.Active = false },
		"State Lets in everything": func(p *firewallPanel) { p.state.Incoming = "allow" },
		"State Not certain It is not certain what it does with connections that no rule is about.": func(p *firewallPanel) { p.state.Incoming = "" },
		"State No firewall": func(p *firewallPanel) { p.state = api.FirewallStatus{} },
		"State Not known":   func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") },
	}
	bars := map[string]string{ // on top, with what to do
		"State Off":                "The firewall is off. Every port of this server can be reached, whatever the rules below say. This turns it on: sudo simple-panel setup",
		"State Lets in everything": "The firewall lets in every connection that no rule is about. That is so as well at the ports that the rules below open only to some. This opens what the server needs, and has ufw refuse whatever no rule lets in: sudo simple-panel setup",
		"State No firewall":        "This server has no firewall. Every port of it can be reached. This installs and turns on the one that the panel uses: sudo simple-panel setup",
		"State Not known":          "The panel cannot reach its agent, the service that manages this server. So it is not known what the firewall lets in.",
	}
	jobs := map[string]struct {
		status  store.JobStatus
		message string
	}{
		"": {}, "The last change of the rules is not on the server yet. It takes away: 3000/tcp to everybody. Show progress": {store.JobQueued, ""},
		"Close port 3000/tcp to everybody: this job failed. The firewall may still have earlier rules than the ones below. Refused by ufw The next change of the firewall, whatever it is about, also closes: 3000/tcp to everybody. Apply the rules again": {store.JobFailed, "Refused by ufw"},
		"Close port 3000/tcp to everybody: this job was cut off. The firewall may still have earlier rules than the ones below. The next change of the firewall, whatever it is about, also closes: 3000/tcp to everybody. Apply the rules again":           {store.JobInterrupted, ""},
	}
	// Each thing that is wrong with the ports, and what the page says about it in some state at least.
	things := map[string]struct {
		change func(p *firewallPanel)
		says   []string
	}{
		"nothing": {func(*firewallPanel) {}, nil},
		"everything": {func(p *firewallPanel) {
			left := serverRule(t, "ufw allow 23/tcp", false)
			left.Left = true
			p.state.Rules = inOrder(p.state.Rules[0], left, serverRule(t, "ufw allow 5432/tcp", true), serverRule(t, "ufw deny 5433/tcp", true),
				serverRule(t, "ufw allow 6000:6100/tcp", false), serverRule(t, "ufw deny 7000", false))
			p.state.Fixed[0].Open, p.state.Fixed[0].Closed = false, "ufw deny 22"
			p.state.Services = append(p.state.Services, api.Service{Port: "8080", Proto: "tcp", Program: "docker-proxy"})
		}, []string{"9100/tcp", "Not in your list", "5432/tcp Open", "ufw deny 5433/tcp Somebody has changed this rule", "23/tcp Open", "sudo ufw delete allow 23/tcp", "ufw allow 6000:6100/tcp Open", "1 rule that lets nobody in ufw deny 7000"}},
	}
	for policy, setPolicy := range policies {
		for job, end := range jobs {
			for thing, tt := range things {
				name := policy + ", " + job + ", " + thing
				p := calmFirewall(t)
				if end.status != "" {
					p.agree(p.change(p.get("/firewall"), fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID)))
					if end.status != store.JobQueued {
						p.finish(end.status, end.message)
					}
				}
				tt.change(p)
				setPolicy(p)
				known := p.state.Installed
				page := p.get("/firewall")
				wantText(t, name, page, policy, bars[policy], job)
				if known {
					wantText(t, name, page, tt.says...)
				}
				if known && thing == "everything" && policy == "State On" {
					wantText(t, name, page, "By the rules of ufw, it refuses what none of them lets in.", "2 rules of the panel are not in your list .", "1 of the ports of the server is not plainly open.",
						"An old port of SSH is still open.", "1 rule that the panel has not made lets somebody in.", "A program called docker-proxy listens at 8080/tcp.", "22/tcp Closed SSH")
				}
				if says := strings.Contains(page.text(), "1 of your ports is not as usual."); policy == "State On" && says != (thing == "everything" && end.status != store.JobQueued) {
					t.Errorf("%s: a missing rule: %t: %s", name, says, page.text())
				}
				if strings.Contains(page.text(), calm) != (policy == "State On" && job == "" && thing == "nothing") {
					t.Errorf("%s: calm or not: %s", name, page.text())
				}
				// The rule that goes with the job is no surprise.
				if end.status != "" && thing == "nothing" && strings.Contains(page.text(), "Not in your list") {
					t.Errorf("%s: %s", name, page.text())
				}
			}
		}
	}
}

func TestAPortThatIsBeingOpened(t *testing.T) {
	p := calmFirewall(t)
	p.add("port", "3001")
	page := p.get("/firewall")
	wantText(t, "waits", page, "3001/tcp Not on the server yet Everybody on the internet", "3000/tcp Open", "A change is not on the server yet.")
	for _, not := range []string{"Apply the rules again", "as usual"} {
		if strings.Contains(page.text(), not) {
			t.Errorf("%q: %s", not, page.text())
		}
	}
	p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny 3000", false)}, p.state.Rules...)...)
	wantText(t, "another is closed meanwhile", p.get("/firewall"), "3000/tcp Closed", "1 of your ports is not as usual.")
	p.finish(store.JobSucceeded, "")
	wantText(t, "it has not come", p.get("/firewall"), "3001/tcp Not on the server Everybody", "The server does not have all of your ports as they are below. Apply the rules again")
	p.state.Rules, p.state.Fixed = p.state.Rules[1:], nil
	wantText(t, "no ports of the server", p.get("/firewall"), "It is not known which ports the server itself needs.")
}

// If everybody gets in, no rule that nobody has asked this panel for seems to be for some only.
func TestOtherRulesWithoutAPolicy(t *testing.T) {
	p := calmFirewall(t)
	left := serverRule(t, "ufw allow from 192.0.2.7 to any port 23 proto tcp", false)
	left.Left = true
	p.state.Rules = inOrder(append(p.state.Rules, left, serverRule(t, "ufw allow from 192.0.2.7 to any port 24 proto tcp", true), serverRule(t, "ufw allow from 192.0.2.7 to any port 25 proto tcp", false),
		serverRule(t, "ufw allow from 192.0.2.7 to any port 26:27 proto tcp", false))...)
	usual := []string{"23/tcp Open Left over from SSH , Only 192.0.2.7", "24/tcp Open Only 192.0.2.7", "port 25 proto tcp Open Only 192.0.2.7", "port 26:27 proto tcp Open Only 192.0.2.7"}
	wantText(t, "on", p.get("/firewall"), usual...)
	p.state.Incoming = "allow"
	wantText(t, "no policy", p.get("/firewall"), "23/tcp Open to everybody Left over from SSH SSH does", "24/tcp Open to everybody nothing listens there right now The rule is only for 192.0.2.7, but that does not count now.",
		"port 25 proto tcp Open to everybody nothing", "port 26:27 proto tcp Not certain Only 192.0.2.7")
	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw deny from 192.0.2.8", false))
	p.state.Rules = inOrder(p.state.Rules...)
	wantText(t, "one of the others is kept out", p.get("/firewall"), "23/tcp Open to others as well Left over", "24/tcp Open to others as well nothing", "port 25 proto tcp Open to others as well nothing")
	p.state.Rules = inOrder(append(p.state.Rules[:len(p.state.Rules)-1], serverRule(t, "ufw deny 23:25/tcp", false))...)
	wantText(t, "the others are closed out", p.get("/firewall"), usual[:3]...)
}

// The ports of the server if everybody gets in where no rule is: what the agent says about the rules alone would be too calm.
func TestThePortsOfTheServerWithoutAPolicy(t *testing.T) {
	p := calmFirewall(t)
	p.state.Incoming = "allow"
	for want, port := range map[string]api.FixedPort{
		"22/tcp Open SSH , Everybody on the internet": {Open: true},
		"22/tcp Open to everybody SSH No rule opens it to everybody. If the firewall closed what no rule is about, not everybody would get in: sudo simple-panel setup opens it first.": {},
		"22/tcp Open to everybody SSH No rule opens it to everybody.": {Only: "IPv4"},
		"22/tcp Not certain SSH If SSH":                               {Limited: "Only some can reach it"},
		"22/tcp Closed SSH Because of the rule ufw deny 22 .":         {Closed: "ufw deny 22"},
		"22/tcp Only for IPv4 SSH Because of the rule ufw deny 22 .":  {Only: "IPv4", Closed: "ufw deny 22"},
	} {
		port.Port, port.Proto, port.Purpose = "22", "tcp", "SSH"
		p.state.Fixed = []api.FixedPort{port}
		wantText(t, want, p.get("/firewall"), want)
	}
}

// What a button of the page sends is the rule that is beside it.
func TestTheButtonOfARuleSendsAllOfIt(t *testing.T) {
	p := calmFirewall(t)
	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw allow from 192.0.2.0/24 to any port 9001 proto udp", true))
	wantText(t, "the question", p.change(p.get("/firewall"), "/firewall/unlisted/delete"), "This closes port 9001/udp to 192.0.2.0/24.")
}

// A page with an answer to a form is not loaded again by itself: that would lose what was typed.
func TestAnAnswerToAFormForAPortStays(t *testing.T) {
	p := calmFirewall(t)
	p.add("port", "3001")
	page := p.get("/firewall")
	if res := p.change(page, "/firewall", "port", "x"); !strings.Contains(page.body, "/firewall/wait?job=") || strings.Contains(res.body, "/firewall/wait") {
		t.Errorf("%s", res.body)
	}
}

// What is said about rules that the panel leaves alone, or that are left over.
func TestRulesThatThePanelLeavesAlone(t *testing.T) {
	p := calmFirewall(t)
	was := slices.Clone(p.state.Rules)
	left := serverRule(t, "ufw allow 23/tcp", false)
	left.Left = true
	p.state.Rules = inOrder(append(slices.Clone(was), serverRule(t, "ufw deny 23", false), left)...)
	page := p.get("/firewall")
	if wantText(t, "an old port of SSH that is closed", page, "By the rules of ufw, it lets in only what is below.", "23/tcp Closed Left over from SSH"); strings.Contains(page.text(), "old port of SSH is still open") {
		t.Errorf("%s", page.text())
	}
	p.state.Rules = inOrder(append(slices.Clone(was), serverRule(t, "ufw allow in on eth0 to any port 3306 proto tcp", true), serverRule(t, "ufw allow 7000:7010/tcp", true))...)
	wantText(t, "changed, and open", p.get("/firewall"), "ufw allow in on eth0 to any port 3306 proto tcp Not certain The panel cannot tell what exactly this rule lets in. Somebody has changed this rule on the server, so the panel leaves it alone. If nobody needs it, run sudo ufw delete allow in on eth0 to any port 3306 proto tcp",
		"ufw allow 7000:7010/tcp Open Everybody on the internet Somebody has changed this rule")
	p.state.Rules = inOrder(append(slices.Clone(was), serverRule(t, "ufw deny from 192.0.2.7 to any port 25", false), serverRule(t, "ufw allow from 192.0.2.7 to any port 25 proto tcp", false))...)
	p.state.Incoming = "allow"
	wantText(t, "open to all but one", p.get("/firewall"), "ufw allow from 192.0.2.7 to any port 25 proto tcp Open to others")
	p.state.Incoming = "deny"

	// Somebody has changed a rule that a job is to delete. It stays, so it is on the page.
	p.state.Rules = was
	p.agree(p.change(p.get("/firewall"), fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID)))
	p.state.Rules = inOrder(serverRule(t, "ufw deny 3000/tcp", true), was[1])
	page = p.get("/firewall")
	if wantText(t, "a rule that stays", page, "Not in your list", "ufw deny 3000/tcp Somebody has changed this rule on the server, so that it lets nobody in."); strings.Contains(page.text(), "It takes away") {
		t.Errorf("%s", page.text())
	}
}

// What a screen reader says, what is folded, and where the ways lead.
func TestThePartsOfTheFirewallPage(t *testing.T) {
	p := calmFirewall(t)
	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw allow 5432/tcp", true), serverRule(t, "ufw deny 25", false), serverRule(t, "ufw allow 26/tcp", false))
	page := p.get("/firewall")
	labelled := 0
	for n := range page.nodes() {
		switch n.Data {
		case "section":
			if labelled++; !page.ids()[attr(n, "aria-labelledby")] {
				t.Errorf("a section without its heading: %q", attr(n, "aria-labelledby"))
			}
		case "details":
			if attr(n, "class") == "fold" && has(n, "open") {
				t.Error("something is unfolded")
			}
		}
	}
	if labelled != 5 {
		t.Errorf("%d sections", labelled)
	}
	wantText(t, "the buttons", page, "Delete : 3000/tcp to everybody", "Delete : 9100/tcp to 192.0.2.7", "Delete : 5432/tcp to everybody")
	p.add("port", "3001")
	if want := fmt.Sprintf(`<a class="btn" href="/jobs/%d">Show progress</a>`, p.rules().Apply.ID); !strings.Contains(p.get("/firewall").body, want) {
		t.Errorf("no way to the job: %s", want)
	}
	p.finish(store.JobSucceeded, "")
	for i := len(p.rules().Rules); i < api.MaxFirewallRules; i++ {
		if _, err := p.Store.AddFirewallRule(t.Context(), p.rules().Version(), *portRule(fmt.Sprint(10000+i), "tcp", ""), nil, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	res := p.post("/firewall", firewallVersionField, fmt.Sprint(p.rules().Version()), "port", "4000", "proto", "udp", "note", "mine")
	if form := res.form("/firewall"); form.Get("port") != "4000" || form.Get("proto") != "udp" || form.Get("note") != "mine" {
		t.Errorf("what was typed is gone: %v", form)
	}
	if strings.Contains(p.get("/firewall").body, `action="/firewall"`) {
		t.Error("the form is there, although there can be no more rules")
	}
}

// Everybody is whoever it is. If another rule keeps somebody out, the page says that.
func TestThePageSaysEverybodyOnlyIfItIsSo(t *testing.T) {
	p := calmFirewall(t)
	p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny from 203.0.113.0/24", false)}, p.state.Rules...)...)
	page := p.get("/firewall")
	wantText(t, "a network is kept out", page, "By the rules of ufw, it lets in only what is below.", "3000/tcp Open Everybody, except whom another rule keeps out", "9100/tcp Open Only 192.0.2.7 ,",
		"22/tcp Open SSH , Everybody, perhaps except whom another rule keeps out")
	if strings.Contains(page.text(), "Everybody on the internet") {
		t.Errorf("%s", page.text())
	}
	left := serverRule(t, "ufw allow 23/tcp", false)
	left.Left = true
	p.state.Rules = inOrder(append(p.state.Rules, left, serverRule(t, "ufw allow 24/tcp", true), serverRule(t, "ufw allow 25/tcp", false), serverRule(t, "ufw allow from 203.0.0.0/8 to any port 26 proto tcp", false))...)
	wantText(t, "others", p.get("/firewall"), "23/tcp Open Left over from SSH , Everybody, except", "24/tcp Open Everybody, except", "ufw allow 25/tcp Open Everybody, except", "port 26 proto tcp Open Only 203.0.0.0/8, except whom another rule keeps out")
	p.state.Incoming, p.state.Fixed = "allow", []api.FixedPort{{Port: "22", Proto: "tcp", Purpose: "SSH"}}
	page = p.get("/firewall")
	wantText(t, "no policy", page, "9100/tcp Open to others as well", "port 26 proto tcp Open to others as well", "22/tcp Open SSH , Everybody, except whom another rule keeps out No rule opens it to everybody.")
	if strings.Contains(page.text(), "Open to everybody") {
		t.Errorf("%s", page.text())
	}
}

// What is said about one port, or about a part of them, is not said about all.
func TestARowOfSeveralPortsSaysWhatIsSoForEach(t *testing.T) {
	p := calmFirewall(t)
	web := func(port, proto string) api.FixedPort {
		return api.FixedPort{Port: port, Proto: proto, Purpose: "Websites", Open: true}
	}
	p.state.Fixed = []api.FixedPort{web("80", "tcp"), web("443", "tcp"), web("8080", "tcp")}
	wantText(t, "all the same", p.get("/firewall"), "80/tcp, 443/tcp and 8080/tcp Open Websites , Everybody on the internet")
	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw deny from 203.0.113.0/24 to any port 443 proto tcp", false))
	wantText(t, "one is not", p.get("/firewall"), "80/tcp and 8080/tcp Open Websites , Everybody on the internet", "443/tcp Open Websites , Everybody, perhaps except whom another rule keeps out")

	const all, some = "Everybody on the internet", "Everybody, except whom another rule keeps out"
	for rules, want := range map[string]string{
		// The setup has a rule for the ports 80 and 443, and nobody can tell from the answer whether that comes before the others.
		"deny 80:81/tcp|allow 80:81/tcp":                                               "ufw allow 80:81/tcp Not certain " + all + " It is not certain whether this rule keeps the port closed: ufw deny 80:81/tcp",
		"deny 443|allow 443:444/tcp":                                                   "ufw allow 443:444/tcp Open Everybody, perhaps except whom another rule keeps out",
		"deny 80:81/udp|allow 80:81/udp":                                               "ufw allow 80:81/udp Closed",
		"deny 80|allow from 192.0.2.0/24 to any port 80 proto tcp":                     "port 80 proto tcp Not certain Only 192.0.2.0/24",
		"allow 6000:6100/tcp":                                                          "ufw allow 6000:6100/tcp Open Everybody on the internet",
		"deny from 203.0.113.0/24 to any port 6000:6100 proto tcp|allow 6000:6100/tcp": "ufw allow 6000:6100/tcp Open " + some,
		"deny from 203.0.113.0/24 to any port 6050|allow 6000:6100/tcp":                "ufw allow 6000:6100/tcp Open " + some,
		"allow 6000:6100/tcp|deny from 203.0.113.0/24":                                 "ufw allow 6000:6100/tcp Open Everybody on the internet", // too late
		"deny from 203.0.113.0/24 to any port 7000|allow 6000:6100/tcp":                "ufw allow 6000:6100/tcp Open Everybody on the internet",
		"deny 6000:6200/tcp|allow 6000:6100/tcp":                                       "ufw allow 6000:6100/tcp Closed " + all + " Kept closed by a rule that the panel has not made: ufw deny 6000:6200/tcp",
		"deny 6000|allow 6000,6005/tcp":                                                "ufw allow 6000,6005/tcp Open " + some,
		"allow from 192.0.2.9|deny 6000:6200/tcp|allow 6000:6100/tcp":                  "ufw allow 6000:6100/tcp Open " + some,
		"allow 5990:6200/tcp|deny 6000:6200/tcp|allow 6000:6100/tcp":                   "ufw allow 6000:6100/tcp Open Everybody on the internet",
		"allow 5990:6050/tcp|deny 6000:6200/tcp|allow 6000:6100/tcp":                   "ufw allow 6000:6100/tcp Open " + some,
		"deny 6000:6050/tcp|deny 6051:6200/tcp|allow 6000:6100/tcp":                    "ufw allow 6000:6100/tcp Closed " + all + " Kept closed by a rule that the panel has not made: ufw deny 6000:6050/tcp",
		"deny 6000:6100/udp|allow 6000:6100/tcp":                                       "ufw allow 6000:6100/tcp Open Everybody on the internet",
		"allow in on wg0|deny 6000:6100/tcp|allow 6000:6100/tcp":                       "ufw allow 6000:6100/tcp Not certain " + all + " It is not certain whether this rule keeps the port closed: ufw deny 6000:6100/tcp",
		"deny in on wg0|allow 6000:6100/tcp":                                           "ufw allow 6000:6100/tcp Not certain " + all + " It is not certain whether this rule keeps the port closed: ufw deny in on wg0",
		"deny in on wg0 to any port 6000 proto tcp|allow 6000:6100/tcp":                "ufw allow 6000:6100/tcp Open Everybody, perhaps except whom another rule keeps out",
		"deny from 192.0.2.9|allow from 192.0.2.0/24 to any port 6000:6100 proto tcp":  "port 6000:6100 proto tcp Open Only 192.0.2.0/24, except whom another rule keeps out",
		"deny from 203.0.113.0/24|allow 6000":                                          "ufw allow 6000 Open " + some, // for TCP and UDP
	} {
		p := calmFirewall(t)
		p.state.Fixed = []api.FixedPort{web("80", "tcp"), web("443", "tcp")}
		var others []api.FirewallEntry
		for text := range strings.SplitSeq(rules, "|") {
			others = append(others, serverRule(t, "ufw "+text, false))
		}
		p.state.Rules = inOrder(append(others, p.state.Rules...)...)
		wantText(t, rules, p.get("/firewall"), want)
	}
}

// Ports of Docker stay open when the firewall is turned on, so nothing louder hides them.
func TestTheWarningAboutContainersIsAlwaysThere(t *testing.T) {
	const warning = "A program called docker-proxy listens at 8080/tcp. Ports of Docker usually go past this firewall, whatever the rules say."
	for name, change := range map[string]func(p *firewallPanel){
		"on": func(*firewallPanel) {}, "off": func(p *firewallPanel) { p.state.Active = false }, "no policy": func(p *firewallPanel) { p.state.Incoming = "allow" },
		"policy not known": func(p *firewallPanel) { p.state.Incoming = "" },
	} {
		p := calmFirewall(t)
		p.state.Services = append(p.state.Services, api.Service{Port: "8080", Proto: "tcp", Program: "docker-proxy"})
		change(p)
		page := p.get("/firewall")
		if wantText(t, name, page, warning); strings.Count(page.text(), warning) != 1 || strings.Contains(page.text(), "closes the rest") {
			t.Errorf("%s: %s", name, page.text())
		}
	}
}

// One half of a rule, or another rule that only perhaps counts, does not make a port closed.
func TestARuleOfOthersThatIsClosedInPart(t *testing.T) {
	p := calmFirewall(t)
	was := p.state.Rules
	deny := inOrder(serverRule(t, "ufw deny 6000:6100/tcp", false))[0]
	p.state.Rules = inOrder(append([]api.FirewallEntry{half(deny, "IPv4"), serverRule(t, "ufw allow 6000:6100/tcp", false)}, was...)...)
	wantText(t, "closed for IPv4 alone", p.get("/firewall"), "ufw allow 6000:6100/tcp Open Everybody, except whom another rule keeps out")
	p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny in on wg0 from 203.0.113.0/24", false), serverRule(t, "ufw allow 25/tcp", false)}, was...)...)
	wantText(t, "perhaps closed for some", p.get("/firewall"), "ufw allow 25/tcp Open Everybody, perhaps except whom another rule keeps out")
	p.state.Rules, p.state.Incoming = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny in on wg0", false), serverRule(t, "ufw allow from 192.0.2.9 to any port 25 proto tcp", false)}, was...)...), "allow"
	page := p.get("/firewall")
	if wantText(t, "no policy, and perhaps closed", page, "port 25 proto tcp Not certain"); strings.Contains(page.text(), "port 25 proto tcp Closed") {
		t.Errorf("%s", page.text())
	}
}
