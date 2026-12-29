package web

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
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

// Whoever closes a port reads before that whether it is closed then, who needs it, and that he can lock himself out.
func TestTheQuestionBeforeAPortIsClosed(t *testing.T) {
	const lockout = "Whoever gets in only by a rule that goes cannot connect any more. Whoever is connected already can go on until that connection ends. If that is your only way to the server, for example over a VPN, you lock yourself out."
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
		"another rule": {func(p *firewallPanel) { p.state.Rules = append(p.state.Rules, range3000) }, []string{deletes + " The port stays open to them, because of another rule: ufw allow 2990:3010/tcp."}},
		"a rule closes it": {func(p *firewallPanel) {
			p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny 3000", false)}, append(p.state.Rules, range3000)...)...)
		}, []string{deletes + " Another rule keeps the port closed to them already: ufw deny 3000."}},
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
		if res := p.agree(res); res.StatusCode != http.StatusSeeOther || len(p.rules().Rules) != 1 {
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
	const mayCome = "Rules of your list that the server lacks come with it. Which ones is not known now."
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

	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw allow 3001/tcp", false))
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

// Any program can call itself anything, and that is in a question as well, where each line is a paragraph.
func TestTheNameOfAProgramAtAPortIsOneLine(t *testing.T) {
	p := calmFirewall(t)
	p.state.Services = []api.Service{{Port: "3000", Proto: "tcp", Program: "<b>x</b>\n- Stays: **open**"}}
	page := p.get("/firewall")
	question := p.change(page, fmt.Sprintf("/firewall/%d/delete", p.rules().Rules[0].ID))
	wantText(t, "the question", question, "This closes port 3000/tcp to everybody. A program called <b>x</b> - Stays: **open** listens on this port.")
	if strings.Contains(page.body+question.body, "<b>x") || strings.Contains(question.body, "<li>") {
		t.Errorf("%s", question.body)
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
