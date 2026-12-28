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
	const lockout = "Nobody can connect there any more. Whoever is connected already can go on until that connection ends. If this port is your only way to the server, for example that of a VPN, you lock yourself out."
	const closes, deletes = "This closes port 3000/tcp to everybody.", "This deletes the rule of the panel that opens port 3000/tcp to everybody."
	range3000 := serverRule(t, "ufw allow 2990:3010/tcp", false)
	for name, tt := range map[string]struct {
		change func(p *firewallPanel)
		wants  []string
	}{
		"as usual": {func(*firewallPanel) {}, []string{closes + " node listens on this port.", lockout}},
		"nobody can tell": {func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") },
			[]string{closes, "So it is not known what the firewall lets in now.", "It is not known whether anything listens", lockout}},
		"off": {func(p *firewallPanel) { p.state.Active = false }, []string{deletes + " The firewall is off, so everybody still reaches the port"}},
		"none": {func(p *firewallPanel) { p.state = api.FirewallStatus{} },
			[]string{deletes + " This server has no firewall, so everybody reaches the port", "It is not known whether anything listens"}},
		"no policy":    {func(p *firewallPanel) { p.state.Incoming = "allow" }, []string{deletes + " The port stays open, because the firewall lets in every connection that no rule is about."}},
		"used by SSH":  {func(p *firewallPanel) { p.state.Fixed[0].Port = "3000" }, []string{deletes + " The port stays open, because this server itself uses it (SSH)."}},
		"another rule": {func(p *firewallPanel) { p.state.Rules = append(p.state.Rules, range3000) }, []string{deletes + " The port stays open, at least to some, because of another rule: ufw allow 2990:3010/tcp."}},
		"a rule closes it": {func(p *firewallPanel) {
			p.state.Rules = inOrder(append([]api.FirewallEntry{serverRule(t, "ufw deny 3000", false)}, append(p.state.Rules, range3000)...)...)
		}, []string{closes, lockout}},
		"gone already": {func(p *firewallPanel) { p.state.Rules = p.state.Rules[1:] }, []string{deletes + " The server does not have it now, so the port stays as it is."}},
		"another is gone": {func(p *firewallPanel) { p.state.Rules = p.state.Rules[:1] },
			[]string{closes, lockout, "The server lacks these rules of your list, or a part of them, and gets them as well: 9100/tcp to 192.0.2.7."}},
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
	const opens = "The server lacks these rules of your list, or a part of them, and gets them as well: 9100/tcp to 192.0.2.7."
	const closes = "An earlier change has not succeeded, so this also closes: 3000/tcp to everybody."
	open := func() response {
		return p.change(p.get("/firewall"), "/firewall", "port", "3001", "source", "192.0.2.8")
	}
	again := func() response { return p.change(p.get("/firewall"), "/firewall/apply") }
	wantText(t, "opening", open(), "This opens port 3001/tcp to 192.0.2.8 and nobody else.", opens, closes)
	wantText(t, "applying", again(), "This brings the server to the rules of your list again. Other rules stay as they are.", opens, closes)
	was := p.state
	p.state, p.stateErr = api.FirewallStatus{}, errors.New("no")
	wantText(t, "without an answer", again(), "So it is not known what the firewall lets in now.", closes)
	wantText(t, "opening without an answer", open(), "So it is not known what the firewall lets in now.", closes)
	p.state, p.stateErr = was, nil
	p.state.Rules = inOrder(serverRule(t, "ufw allow from 192.0.2.7 to any port 9100 proto tcp", true))
	wantText(t, "nothing to do", again(), "As far as the panel can tell, the server has all of them already.")

	p.state.Rules = append(p.state.Rules, serverRule(t, "ufw allow 3001/tcp", false))
	wantText(t, "open to others", open(), "But others may reach it already, because of another rule: ufw allow 3001/tcp.")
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
	wantText(t, "the question", question, "This closes port 3000/tcp to everybody. <b>x</b> - Stays: **open** listens on this port.")
	if strings.Contains(page.body+question.body, "<b>x") || strings.Contains(question.body, "<li>") {
		t.Errorf("%s", question.body)
	}
}
