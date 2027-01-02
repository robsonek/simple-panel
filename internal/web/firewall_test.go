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
			{Port: "3000", Proto: "tcp", Program: "node"}, {Port: "6379", Proto: "tcp", Program: "redis-server", Local: true}, {Port: "5000", Proto: "tcp"},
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
	p.add("port", "9100", "who", "some", "source", "192.0.2.7")
	p.finish(store.JobSucceeded, "")
	p.state.Rules = []api.FirewallRule{portRule("3000", "tcp", ""), portRule("9100", "tcp", "192.0.2.7/32")}
	return p
}

func (p *firewallPanel) rules() store.FirewallPorts {
	p.t.Helper()
	list, err := p.Store.Firewall(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

// finish ends the job. If it has succeeded, the server has its rules.
func (p *firewallPanel) finish(status store.JobStatus, message string) {
	p.t.Helper()
	p.panel.finish(status, message)
	if status == store.JobSucceeded {
		rules := p.job().Rules
		p.server(func() { p.state.Rules = rules })
	}
}

// job returns the last request for the agent.
func (p *firewallPanel) job() (request api.FirewallApply) {
	p.t.Helper()
	if err := json.Unmarshal(p.rules().Apply.Payload, &request); err != nil {
		p.t.Fatal(err)
	}
	return request
}

// add fills in the form for a port, for everybody if it does not say for whom, and the page that asks for the code.
func (p *firewallPanel) add(fields ...string) response {
	p.t.Helper()
	return p.confirmed(p.get("/firewall"), "/firewall", append([]string{"who", "all"}, fields...)...)
}

// row returns the fields of the form of a port of the list.
func (p *firewallPanel) row(port, proto string, fields ...string) []string {
	return append([]string{firewallVersionField, fmt.Sprint(p.rules().Version()), "port", port, "proto", proto}, fields...)
}

// server changes what the agent says. It answers in another goroutine, and there is nothing else that tells the race detector that
// the last answer is over.
func (p *firewallPanel) server(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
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

	res := p.change(page, "/firewall", "who", "all", "port", " 3000 ", "note", "Żółw's app")
	if res.StatusCode != 200 || len(p.rules().Rules()) > 0 {
		t.Fatalf("without a code: %d", res.StatusCode)
	}
	wantText(t, "the question", res, "This opens port 3000/tcp to everybody on the internet", "node listens on this port", "Authentication code")
	if res := p.change(res, "/firewall", codeField, "000000"); res.StatusCode != 422 || len(p.rules().Rules()) > 0 {
		t.Errorf("a wrong code: %d", res.StatusCode)
	}
	if res = p.change(res, "/firewall", codeField, p.code()); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	list := p.rules()
	if len(list.Rules()) != 1 || !list.Rules()[0].Same(portRule("3000", "tcp", "")) || list.Rules()[0].Note != "Żółw's app" || list.Apply.Title != "Open port 3000/tcp to everybody" {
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

	res = p.add("port", "27015", "proto", "udp", "who", "some", "source", "192.0.2.9/24")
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
		{[]string{"port", "3306"}, "port", "The panel opens port 3306 when you turn on direct access"},
		{[]string{"port", "3000"}, "port", "This port is in your list already."},
		{[]string{"port", "3001", "who", "some", "source", "192.0.2.7 x"}, "source", `Invalid address "x"`},
		{[]string{"port", "3001", "who", "some", "source", "0.0.0.0/0"}, "source", "This covers every address of IPv4 or of IPv6."},
		{[]string{"port", "3001", "who", "some", "source", "0.0.0.0/1 128.0.0.0/1"}, "source", "This covers every address of IPv4 or of IPv6."},
		{[]string{"port", "3001", "who", "some", "source", " "}, "source", "Enter an address, or let everybody in."},
		{[]string{"port", "3001", "who", "-", "source", "192.0.2.7"}, "source", "Enter an address, or let everybody in."},
		{[]string{"port", "3001", "note", strings.Repeat("x", 101)}, "note", "Invalid note"},
		{[]string{"port", "3001", "proto", "icmp"}, "proto", "Choose TCP or UDP."},
	} {
		res := p.change(p.get("/firewall"), "/firewall", append(append([]string{"who", "all"}, tt.fields...), codeField, "000000")...)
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
	res := p.change(old, "/firewall", "who", "all", "port", "3002")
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
		return p.change(p.get("/firewall"), "/firewall", "port", "3000", "who", map[bool]string{true: "all", false: "some"}[source == ""], "source", source)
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
		"6379": "redis-server listens on this port, but only for programs on this server",
		"5000": "A program listens on this port",
		"4000": "Nothing listens on this port",
	} {
		wantText(t, port, p.change(p.get("/firewall"), "/firewall", "who", "all", "port", port), want)
	}
	wantText(t, "UDP", p.change(p.get("/firewall"), "/firewall", "who", "all", "port", "3000", "proto", "udp"), "Nothing listens on this port")
	p.stateErr = errors.New("no")
	wantText(t, "without the agent", p.change(p.get("/firewall"), "/firewall", "who", "all", "port", "3000"), "It is not known whether anything listens on this port")

	// Any program can call itself anything, and in a question each line is a paragraph.
	p = calmFirewall(t)
	p.state.Services = []api.Service{{Port: "3000", Proto: "tcp", Program: "<b>x</b>\n- Stays: **open**"}}
	page := p.get("/firewall")
	question := p.post("/firewall/port/delete", p.row("3000", "tcp")...)
	wantText(t, "the page", page, "<b>x</b> - Stays: **open** listens")
	wantText(t, "the question", question, "This closes port 3000/tcp to everybody. A program called <b>x</b> - Stays: **open** listens on this port.")
	if strings.Contains(page.body+question.body, "<b>x") || strings.Contains(question.body, "<li>") {
		t.Errorf("%s", question.body)
	}
}

func TestDeleteAPort(t *testing.T) {
	const path = "/firewall/port/delete"
	p := calmFirewall(t)
	old := p.row("3000", "tcp")
	p.add("port", "3001")
	p.finish(store.JobSucceeded, "")
	if res := p.post(path, old...); res.StatusCode != 409 || len(p.rules().Rules()) != 3 {
		t.Errorf("an old page: %d", res.StatusCode)
	}
	res := p.post(path, p.row("3000", "tcp")...)
	if wantText(t, "the question", res, "Close the port This closes port 3000/tcp to everybody. A program called node listens on this port.", "you lock yourself out"); len(p.rules().Rules()) != 3 {
		t.Error("the rule is gone before anybody has confirmed that")
	}
	if res := p.agree(res); res.StatusCode != 303 || len(p.rules().Rules()) != 2 || p.rules().Apply.Title != "Close port 3000/tcp to everybody" || len(p.job().Rules) != 2 || p.job().SSH != nil {
		t.Errorf("%d %+v", res.StatusCode, p.rules().Apply)
	}
	for _, path := range []string{path, "/firewall/port"} {
		if res := p.post(path, p.row("3000", "tcp", "who", "all")...); res.StatusCode != 404 {
			t.Errorf("a port that is gone: %d", res.StatusCode)
		}
	}
}

// Whoever changes who reaches a port reads who does afterwards, and it takes a code only if somebody is new.
func TestChangeWhoReachesAPort(t *testing.T) {
	const lockout = "you lock yourself out"
	list := []api.FirewallRule{portRule("9100", "tcp", "192.0.2.0/24"), portRule("9100", "tcp", "2001:db8::/64")}
	for name, tt := range map[string]struct {
		fields []string
		code   bool
		says   []string // the last one is the title of the job
		rules  int
	}{
		"the same":      {[]string{"who", "some", "source", "192.0.2.0/24\n2001:db8::/64"}, false, []string{"After this, port 9100/tcp is open to 192.0.2.0/24 and 2001:db8::/64 and nobody else.", "Let only 192.0.2.0/24 and 2001:db8::/64 reach port 9100/tcp"}, 2},
		"fewer":         {[]string{"who", "some", "source", "192.0.2.7, 192.0.2.8"}, false, []string{"After this, port 9100/tcp is open to 192.0.2.7 and 192.0.2.8 and nobody else. No more access: 192.0.2.0/24 and 2001:db8::/64.", lockout, "Let only 192.0.2.7 and 192.0.2.8 reach port 9100/tcp"}, 2},
		"others":        {[]string{"who", "some", "source", "192.0.2.7 198.51.100.7"}, true, []string{"is open to 192.0.2.7 and 198.51.100.7 and nobody else. New access: 198.51.100.7.", lockout, "Let only 192.0.2.7 and 198.51.100.7 reach port 9100/tcp"}, 2},
		"a wider range": {[]string{"who", "some", "source", "192.0.0.0/16 2001:db8::/64"}, true, []string{"New access: 192.0.0.0/16.", "Let only 192.0.0.0/16 and 2001:db8::/64 reach port 9100/tcp"}, 2},
		"many":          {[]string{"who", "some", "source", "192.0.2.9 192.0.2.1 192.0.2.3 192.0.2.7 192.0.2.5"}, false, []string{"192.0.2.1, 192.0.2.3, 192.0.2.5, 192.0.2.7 and 192.0.2.9 and nobody else.", lockout, "Let only 192.0.2.1, 192.0.2.3, 192.0.2.5 and 2 more reach port 9100/tcp"}, 5},
		"two halves":    {[]string{"who", "some", "source", "192.0.2.0/25 192.0.2.128/25 2001:db8::/65 2001:db8::8000:0:0:0/65"}, false, []string{"is open to 192.0.2.0/24 and 2001:db8::/64 and nobody else.", "Let only 192.0.2.0/24 and 2001:db8::/64 reach port 9100/tcp"}, 2},
		"everybody":     {[]string{"who", "all", "source", "192.0.2.7"}, true, []string{"After this, port 9100/tcp is open to everybody on the internet. Open ports are found within minutes", "Let everybody reach port 9100/tcp"}, 1},
	} {
		p := newFirewallPanel(t)
		if _, err := p.Store.ChangePort(t.Context(), 0, store.FirewallPort{Port: list[0].Port, Proto: "tcp", From: []netip.Prefix{*list[0].From, *list[1].From}}, nil, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
		p.state.Rules = list
		question := p.post("/firewall/port", p.row("9100", "tcp", append(tt.fields, "note", "Office")...)...)
		says, title := tt.says[:len(tt.says)-1], tt.says[len(tt.says)-1]
		wantText(t, name, question, append([]string{"Change who reaches the port"}, says...)...)
		if question.inputs().Has(codeField) != tt.code || strings.Contains(question.text(), lockout) != slices.Contains(says, lockout) || strings.Contains(question.text(), "New access: ") && !tt.code || (name == "everybody" || name == "two halves") && strings.Contains(question.text(), "No more access: ") {
			t.Errorf("%s: %s", name, question.text())
			continue
		}
		answer := p.agree
		if tt.code {
			answer = p.confirm
		}
		if res := answer(question); res.StatusCode != http.StatusSeeOther || string(p.rules().Apply.Title) != title || len(p.job().Rules) != tt.rules || p.job().Rules[0].Note != "Office" || p.job().SSH != nil {
			t.Errorf("%s: %d, %+v", name, res.StatusCode, p.rules().Apply)
		}
	}
}

// Somebody has closed a port with ufw. Whatever opens it again takes a code, also if the list stays as it is. To close it takes none.
func TestAPortThatTheServerLacks(t *testing.T) {
	const again = "They open again as well"
	for name, tt := range map[string]struct {
		path string
		code bool
		says bool // that others open as well
		row  []string
	}{
		"the same list": {"/firewall/port", true, false, []string{"9100", "who", "some", "source", "192.0.2.7"}},
		"a note":        {"/firewall/port", true, false, []string{"9100", "who", "some", "source", "192.0.2.7", "note", "x"}},
		"it is closed":  {"/firewall/port/delete", false, false, []string{"9100"}},
		"another port":  {"/firewall/port", true, true, []string{"3000", "who", "all"}},
		"SSH":           {"/firewall/ssh", true, true, []string{"9100", "who", "some", "source", clientIP}},
	} {
		p := calmFirewall(t)
		p.state.Rules = p.state.Rules[:1]
		question := p.post(tt.path, p.row(tt.row[0], "tcp", tt.row[1:]...)...)
		if question.StatusCode != 200 || question.inputs().Has(codeField) != tt.code || strings.Contains(question.text(), again) != tt.says {
			t.Errorf("%s: %d %s", name, question.StatusCode, question.text())
		}
	}
	// While a change waits, the server has nothing of it yet.
	p := calmFirewall(t)
	p.add("port", "3001")
	if question := p.post("/firewall/port/delete", p.row("3000", "tcp")...); !question.inputs().Has(codeField) || strings.Contains(question.text(), again) {
		t.Errorf("a change waits: %s", question.text())
	}
}

// An address too many is said in the language of the page.
func TestTooManyAddresses(t *testing.T) {
	var many []string
	for i := range api.MaxFirewallRules + 1 {
		many = append(many, fmt.Sprintf("192.0.2.%d", 2*i%256), fmt.Sprintf("198.51.100.%d", 2*i%256))
	}
	p := calmFirewall(t)
	jobs := p.jobs()
	for _, path := range []string{"/firewall", "/firewall/port", "/firewall/ssh"} {
		res := p.post(path, p.row(map[string]string{"/firewall": "4000"}[path]+map[bool]string{true: "9100"}[path != "/firewall"], "tcp", "who", "some", "source", strings.Join(many, " "))...)
		if field := map[string]string{"/firewall": "source", "/firewall/port": "source-9100-tcp", "/firewall/ssh": "source-ssh"}[path]; res.StatusCode < 400 || p.jobs() != jobs || !strings.HasPrefix(res.errorAt(field), "A port can be open to at most 100 addresses and networks.") {
			t.Errorf("%s: %d %q", path, res.StatusCode, res.errorAt(field))
		}
	}
}

// Only what is still on the page is said to be there.
func TestAFormFromBeforeAnotherChange(t *testing.T) {
	const kept = "What you typed is still in the form."
	p := calmFirewall(t)
	old := p.row("9100", "tcp", "who", "some", "source", "198.51.100.7")
	p.add("port", "3001")
	p.finish(store.JobSucceeded, "")
	if res := p.post("/firewall/port", old...); res.StatusCode != http.StatusConflict || !strings.Contains(res.text(), "so nothing was done. "+kept) || res.form("/firewall/port").Get(firewallVersionField) == "" {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.agree(p.post("/firewall/port/delete", p.row("9100", "tcp")...))
	p.finish(store.JobSucceeded, "")
	if res := p.post("/firewall/port", old...); res.StatusCode != http.StatusConflict || !strings.Contains(res.text(), "so nothing was done.") || strings.Contains(res.text(), kept) {
		t.Errorf("a port that is gone: %d %s", res.StatusCode, res.text())
	}
}

// Who reaches SSH is only on the server. The question names what the owner does not see: another address of his, and his sites.
func TestChangeWhoReachesSSH(t *testing.T) {
	const (
		only = "After this, only these addresses reach SSH and SFTP at port 22: "
		you  = "You are using 192.0.2.1 now, which is not in the list."
		no4  = "The list has no IPv4 address, so nobody reaches SSH over IPv4."
		keys = "These sites have SSH keys: a.example. Whoever uses one from another address, such as GitHub Actions, does not get in any more."
		stay = "Whoever is logged in stays until that connection ends. If your address changes, open the panel and change this list."
	)
	prefixes := func(texts ...string) (all []netip.Prefix) {
		for _, text := range texts {
			all = append(all, netip.MustParsePrefix(text))
		}
		return all
	}
	for name, tt := range map[string]struct {
		now    []netip.Prefix
		fields []string
		code   bool
		says   []string
		title  string
	}{
		"himself":   {nil, []string{"who", "some", "source", "192.0.2.1"}, false, []string{only + "192.0.2.1.", keys, stay}, "Let only 192.0.2.1 reach SSH"},
		"others":    {nil, []string{"who", "some", "source", "198.51.100.0/24"}, false, []string{only, you, keys, stay}, "Let only 198.51.100.0/24 reach SSH"},
		"IPv6":      {nil, []string{"who", "some", "source", "2001:db8::/64"}, false, []string{only, you, no4, keys, stay}, "Let only 2001:db8::/64 reach SSH"},
		"one more":  {prefixes("192.0.2.1/32"), []string{"who", "some", "source", "192.0.2.1 192.0.2.9"}, true, []string{only, "New access: 192.0.2.9.", stay}, "Let only 192.0.2.1 and 192.0.2.9 reach SSH"},
		"one less":  {prefixes("192.0.2.1/32", "192.0.2.9/32"), []string{"who", "some", "source", "192.0.2.1"}, false, []string{only, "No more access: 192.0.2.9.", keys, stay}, "Let only 192.0.2.1 reach SSH"},
		"another":   {prefixes("192.0.2.1/32", "192.0.2.9/32"), []string{"who", "some", "source", "192.0.2.1 203.0.113.0/24"}, true, []string{only, "New access: 203.0.113.0/24. No more access: 192.0.2.9.", keys, stay}, "Let only 192.0.2.1 and 203.0.113.0/24 reach SSH"},
		"everybody": {prefixes("192.0.2.1/32"), []string{"who", "all"}, true, []string{"After this, everybody on the internet reaches SSH and SFTP at port 22. Strangers try passwords there."}, "Let everybody reach SSH"},
	} {
		p := calmFirewall(t)
		site := p.activeSite("a.example", "kind", "static")
		if _, err := p.Store.AddSSHKey(t.Context(), site.ID, 0, numberedKey(t, 0), "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.state.SSH = tt.now
		question := p.change(p.get("/firewall"), "/firewall/ssh", tt.fields...)
		wantText(t, name, question, append([]string{"Change who reaches SSH"}, tt.says...)...)
		for _, not := range []string{you, no4, keys, stay, "New:", "No longer:"} {
			if strings.Contains(question.text(), not) && !strings.Contains(strings.Join(tt.says, " "), not) {
				t.Errorf("%s: %q: %s", name, not, question.text())
			}
		}
		if question.inputs().Has(codeField) != tt.code {
			t.Errorf("%s: a code: %t", name, !tt.code)
			continue
		}
		answer := p.agree
		if tt.code {
			answer = p.confirm
		}
		if res := answer(question); res.StatusCode != http.StatusSeeOther || string(p.rules().Apply.Title) != tt.title || p.job().SSH == nil || p.job().SSH.From == nil || len(p.job().Rules) != 2 {
			t.Errorf("%s: %d, %+v", name, res.StatusCode, p.rules().Apply)
		}
	}

	p := calmFirewall(t)
	p.state.Fixed = append([]api.FixedPort{{Port: "2222", Proto: "tcp", Purpose: api.SSHPurpose, Open: true}}, p.state.Fixed...)
	wantText(t, "two ports", p.change(p.get("/firewall"), "/firewall/ssh", "who", "all"), "SSH and SFTP at port 2222 and 22.")
	res := p.change(p.get("/firewall"), "/firewall/ssh", "who", "some", "source", "x")
	if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("source-ssh"), `Invalid address "x"`) || res.form("/firewall/ssh").Get("source") != "x" || res.form("/firewall").Get("source") == "x" {
		t.Errorf("%d, %s", res.StatusCode, res.text())
	}
	// Beside rules of somebody else, whoever is connected is named once.
	p.foreign()
	if text := p.change(p.get("/firewall"), "/firewall/ssh", "who", "some", "source", "192.0.2.1").text(); strings.Contains(text, "Whoever is logged in stays") || !strings.Contains(text, "Whoever is connected already can go on") || !strings.Contains(text, "If your address changes") {
		t.Errorf("%s", text)
	}
	p.state.Others, p.state.Rules = nil, p.state.Rules[:2]
	// The agent has refused a change, or has finished it after it was cut off.
	p.agree(p.change(p.get("/firewall"), "/firewall/ssh", "who", "some", "source", "192.0.2.1"))
	// Until that is done, the server has what was so before. An earlier page still has the form.
	waiting := p.get("/firewall")
	if strings.Contains(waiting.body, `action="/firewall/ssh"`) {
		t.Error("a form with what was so before")
	}
	version := waiting.form("/firewall").Get(firewallVersionField)
	for _, fields := range [][]string{{"who", "all"}, {"who", "some", "source", "192.0.2.1 203.0.113.66"}} {
		job := p.rules().Apply.ID
		if res := p.post("/firewall/ssh", append(fields, firewallVersionField, version)...); res.StatusCode != http.StatusConflict || p.rules().Apply.ID != job || !strings.Contains(res.text(), "The last change of the rules is not on the server yet. So nothing was changed.") {
			t.Errorf("%q while a change waits: %d %s", fields, res.StatusCode, res.text())
		}
	}
	p.finish(store.JobFailed, "no")
	wantText(t, "refused", p.get("/firewall"), "Let only 192.0.2.1 reach SSH: this job failed.")
	p.state.SSH = []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
	if page := p.get("/firewall"); strings.Contains(page.text(), "this job failed") {
		t.Errorf("finished since: %s", page.text())
	}
	page := p.get("/firewall")
	p.state, p.stateErr = api.FirewallStatus{}, errors.New("no")
	if res := p.change(page, "/firewall/ssh", "who", "all"); res.StatusCode != 503 || !strings.Contains(res.text(), "So nothing was changed.") {
		t.Errorf("without the agent: %d %s", res.StatusCode, res.text())
	}
}

// Each form has what is so now. Where everybody gets in, the address of the user is a proposal.
func TestTheFormsForWhoGetsIn(t *testing.T) {
	p := calmFirewall(t)
	p.state.SSH = []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("2001:db8::/64")}
	page := p.get("/firewall")
	if form := page.form("/firewall/ssh"); form.Get("who") != "some" || form.Get("source") != "192.0.2.1\n2001:db8::/64" || form.Has("note") {
		t.Errorf("SSH: %v", form)
	}
	if form := page.form("/firewall"); form.Get("who") != "some" || form.Get("source") != "192.0.2.1" || form.Get("port") != "" {
		t.Errorf("a new port: %v", form)
	}
	if strings.Count(page.text(), "You are using 192.0.2.1 now.") != 4 {
		t.Errorf("%s", page.text())
	}
	res := p.post("/firewall/port", p.row("9100", "tcp", "who", "some", "source", "x", "note", "mine")...)
	open := 0
	for n := range res.nodes() {
		if n.Data == "details" && has(n, "open") {
			open++
		}
	}
	if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("source-9100-tcp"), `Invalid address "x"`) || open != 1 {
		t.Errorf("%d, %d forms are unfolded: %s", res.StatusCode, open, res.text())
	}
}

func TestAtMostAHundredFirewallRules(t *testing.T) {
	p := newFirewallPanel(t)
	version := int64(0)
	for i := range api.MaxFirewallRules {
		rule := portRule(fmt.Sprint(1000+i), "tcp", "")
		var err error
		if version, err = p.Store.ChangePort(t.Context(), version, store.FirewallPort{Port: rule.Port, Proto: "tcp"}, nil, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	page := p.get("/firewall")
	if wantText(t, "full", page, "There are 100 rules, the most there can be"); strings.Contains(page.body, `action="/firewall"`) {
		t.Error("the form is there, although there can be no more rules")
	}
	res := p.post("/firewall", firewallVersionField, fmt.Sprint(version), "port", "4000", "proto", "udp", "who", "all", "note", "mine")
	if form := res.form("/firewall"); res.StatusCode != 409 || len(p.rules().Rules()) != api.MaxFirewallRules || form.Get("port") != "4000" || form.Get("proto") != "udp" || form.Get("note") != "mine" {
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
			"IPv6":      nil,                                        // without it fewer get in, see TestAFirewallWithoutIPv6
			"SSH":       nil,                                        // who is wanted, see TestWhoReachesSSH
			"Databases": nil, "DatabaseSites": nil, "Postgres": nil, // the same, see TestTheRowOfTheDatabases
			"PostgresPorts": nil, // see TestAPortOfADatabase
			"Fixed":         nil, // see FixedPort
			"Rules":         {"2 of your ports are not as usual.": func(p *firewallPanel) { p.state.Rules = nil }, "1 rule that is not in your list goes with the next change.": func(p *firewallPanel) { p.state.Rules = append(p.state.Rules, portRule("25", "tcp", "")) }},
			"Others":        nil, // see FirewallOther
			"Unsure":        {"9100/tcp Not certain Only 192.0.2.7": func(p *firewallPanel) { p.state.Unsure = []string{"9100/tcp"} }, "22/tcp Not certain SSH": func(p *firewallPanel) { p.state.Unsure = []string{"22/tcp"} }},
			"Differs":       {"A change of these rules is only half done: ufw allow 25/tcp and ufw deny 1.": func(p *firewallPanel) { p.state.Differs = []string{"ufw allow 25/tcp", "ufw deny 1"} }},
			"Services":      nil, // see Service
		},
		reflect.TypeFor[api.FixedPort](): {
			"Port": nil, "Proto": nil, "Purpose": nil,
			"Open": {"1 of the ports of the server is not plainly open.": func(p *firewallPanel) { p.state.Fixed[0].Open = false }},
		},
		reflect.TypeFor[api.FirewallOther](): {
			"Text":   {"Other rules Somebody has made these": func(p *firewallPanel) { p.state.Others = []api.FirewallOther{{Text: "ufw allow 8080/tcp"}} }},
			"Closes": {"ufw deny 1 Keeps somebody out": func(p *firewallPanel) { p.state.Others = []api.FirewallOther{{Text: "ufw deny 1", Closes: true}} }},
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
	wantText(t, "changed by hand", page, "3000/tcp Not on the server Everybody", "9100/tcp Open Only 192.0.2.7", "22/tcp Not on the server SSH", "Its rule is missing. sudo simple-panel setup adds it", "The server does not have all of your ports as they are below. Apply the rules again",
		"3 rules that are not in your list go with the next change.", "5432/tcp to 192.0.2.0/24 Made by the panel, but not in your list", "ufw allow 8080/tcp", "ufw deny from 203.0.113.9 Keeps somebody out", "Remove these rules", "Change : 9100/tcp", "Change : 22/tcp")
	for n := range page.nodes() {
		if n.Data == "section" && !page.ids()[attr(n, "aria-labelledby")] {
			t.Errorf("a section without its heading: %q", attr(n, "aria-labelledby"))
		}
	}
	if !strings.Contains(page.text(), "1 of your ports is not as usual. 1 of the ports of the server is not plainly open. 3 rules") {
		t.Errorf("%s", page.text())
	}
	if res := p.confirm(p.change(page, "/firewall/apply")); res.StatusCode != 303 || p.rules().Apply.Title != "Apply the firewall rules" {
		t.Errorf("apply: %d %+v", res.StatusCode, p.rules().Apply)
	}
	p.finish(store.JobFailed, "ufw has refused a rule")
	wantText(t, "a failed job", p.get("/firewall"), "Apply the firewall rules: this job failed", "ufw has refused a rule")

	// A port of the list was closed, and the kernel still has its rule. The failure stays until that is gone.
	p = calmFirewall(t)
	p.agree(p.post("/firewall/port/delete", p.row("3000", "tcp")...))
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
	wantText(t, "some", p.get("/firewall"), "22/tcp Open SSH , Only 192.0.2.7 and 2001:db8::/32", "80/tcp, 443/tcp and 8080/tcp Not on the server Websites")
}

// databases has databases of these sites open to two addresses.
func (p *firewallPanel) databases(names ...string) (sites []store.Site) {
	p.t.Helper()
	for _, name := range names {
		sites = append(sites, p.activeSite(name, "kind", "static"))
		p.state.DatabaseSites = append(p.state.DatabaseSites, sites[len(sites)-1].Spec.Domain)
	}
	p.state.Databases = []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32"), netip.MustParsePrefix("2001:db8::/32")}
	p.state.Fixed = append(p.state.Fixed, api.FixedPort{Port: api.MariaDBPort, Proto: "tcp", Purpose: api.DatabasesPurpose, Open: true})
	return sites
}

// The port of MariaDB is only opened and closed on the tabs of the sites, so its row leads there.
func TestTheRowOfTheDatabases(t *testing.T) {
	p := calmFirewall(t)
	if page := p.get("/firewall"); strings.Contains(page.text(), "3306") {
		t.Errorf("no database is open: %s", page.text())
	}
	p.activeSite("other.example", "kind", "static")
	sites := p.databases("blog.example", "shop.example")
	page := p.get("/firewall")
	wantText(t, "open", page, "it lets in only what is below", "3306/tcp Open MariaDB , Only 192.0.2.7 and 2001:db8::/32 Change it on the tab Databases of: blog.example , shop.example")
	for _, site := range sites {
		if !strings.Contains(page.body, `<a href="`+sitePath(site)+`/databases">`+site.Spec.Domain.String()+`</a>`) {
			t.Errorf("no link to %s", site.Spec.Domain)
		}
	}
	if strings.Contains(page.text(), "Change : 3306/tcp") || strings.Contains(page.text(), "other.example") {
		t.Errorf("%s", page.text())
	}
	// The page says the same as the tab.
	const noIPv6 = "The firewall of this server has no rules for IPv6, so nobody gets in from an IPv6 address. Enter an IPv4 address instead."
	p.state.IPv6 = false
	wantText(t, "without rules for IPv6", p.get("/firewall"), "3306/tcp Open MariaDB , Only 192.0.2.7 and 2001:db8::/32 "+noIPv6)
	p.state.Databases = p.state.Databases[1:]
	wantText(t, "only IPv6", p.get("/firewall"), "3306/tcp Closed MariaDB , Only 2001:db8::/32 "+noIPv6, "1 of the ports of the server is not plainly open.")
	wantText(t, "as a word for a port, and not for a connection", p.get("/firewall", "Accept-Language", "es"), "3306/tcp Cerrado ")
	p.state.IPv6 = true
	p.state.Fixed[len(p.state.Fixed)-1].Open = false
	page = p.get("/firewall")
	wantText(t, "without its rule", page, "3306/tcp Not on the server MariaDB", "1 of the ports of the server is not plainly open.")
	if strings.Contains(page.text(), "sudo simple-panel setup") { // the agent does it
		t.Errorf("%s", page.text())
	}
}

// Each PostgreSQL has a row with its own addresses, and no port of one can be in the list, whether it is open or not.
func TestTheRowsOfPostgres(t *testing.T) {
	p := calmFirewall(t)
	sites := p.databases("blog.example", "shop.example", "other.example")
	p.state.DatabaseSites = p.state.DatabaseSites[:1]
	for i, port := range []string{"20001", "20002"} {
		p.state.Fixed = append(p.state.Fixed, api.FixedPort{Port: port, Proto: "tcp", Purpose: api.DatabasesPurpose, Open: true})
		p.state.Postgres = append(p.state.Postgres, api.OpenPostgres{Port: port, Site: sites[i].Spec.Domain, From: networks(fmt.Sprintf("198.51.100.%d", i))})
	}
	p.state.PostgresPorts = []string{"20001", "20002", "20003"}
	page := p.get("/firewall")
	wantText(t, "open", page, "3306/tcp Open MariaDB , Only 192.0.2.7 and 2001:db8::/32 Change it on the tab Databases of: blog.example 20001/tcp Open PostgreSQL , Only 198.51.100.0 Change it on the tab Databases of: blog.example "+
		"20002/tcp Open PostgreSQL , Only 198.51.100.1 Change it on the tab Databases of: shop.example")
	if strings.Contains(page.text(), "other.example") {
		t.Errorf("%s", page.text())
	}
	for _, port := range []string{"3306", "20002", "20003"} {
		res := p.change(p.get("/firewall"), "/firewall", "who", "all", "port", port, codeField, "000000")
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("port"), "The panel opens port "+port+" when you turn on direct access") {
			t.Errorf("port %s: %d %s", port, res.StatusCode, res.errorAt("port"))
		}
	}
}

const saysLockout = "Whoever gets in only by a rule that goes cannot connect any more."

// Each change of the firewall says what goes besides, and takes a code if that lets somebody in. The job names the same rules.
func TestTheQuestionsAboutTheFirewall(t *testing.T) {
	const (
		notOurs = "These rules are not from the panel. They go as well: "
		closing = "These keep somebody out: ufw deny from 203.0.113.9. Without them they get in wherever your list lets them."
		extra   = "The panel has made these rules, but they are not in your list. They go as well: 5432/tcp to 192.0.2.0/24."
	)
	for name, tt := range map[string]struct {
		change func(p *firewallPanel)
		code   bool // also for a deletion
		says   []string
		others []string
		close  string
	}{
		"as usual": {func(*firewallPanel) {}, false, nil, nil, "This closes port 3000/tcp to everybody. A program called node listens on this port."},
		"others":   {(*firewallPanel).foreign, true, []string{extra, notOurs + "ufw allow 8080/tcp and ufw deny from 203.0.113.9.", closing, saysLockout}, []string{"ufw allow 8080/tcp", "ufw deny from 203.0.113.9"}, "This closes port 3000/tcp to everybody."},
		"one that only opens": {func(p *firewallPanel) { p.state.Others = []api.FirewallOther{{Text: "ufw allow 8080/tcp"}} }, false,
			[]string{notOurs + "ufw allow 8080/tcp.", saysLockout}, []string{"ufw allow 8080/tcp"}, "This closes port 3000/tcp to everybody."},
		"no answer": {func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") }, true,
			[]string{"So it is not known what the firewall lets in now."}, nil, "This closes port 3000/tcp to everybody. It is not known whether anything listens on this port."},
		"another port is gone": {func(p *firewallPanel) { p.state.Rules = p.state.Rules[:1] }, true, []string{"These ports are in your list, but missing on the server. They open again as well: 9100/tcp to 192.0.2.7."}, nil, "This closes port 3000/tcp to everybody."},
		"SSH is gone":          {func(p *firewallPanel) { p.state.Fixed[0].Open = false }, true, nil, nil, "This closes port 3000/tcp to everybody."},
		"off":                  {func(p *firewallPanel) { p.state.Active = false }, false, []string{"The firewall is off, so everybody reaches every port, before and after this."}, nil, "This closes port 3000/tcp to everybody."},
		"none":                 {func(p *firewallPanel) { p.state = api.FirewallStatus{} }, true, []string{"This server has no firewall, so no rule can be applied"}, nil, "This closes port 3000/tcp to everybody."},
		"no policy":            {func(p *firewallPanel) { p.state.Refuses = false }, false, []string{"The firewall lets in every connection that no rule is about. After this change it does not."}, nil, "This closes port 3000/tcp to everybody."},
		"used by SSH":          {func(p *firewallPanel) { p.state.Fixed[0].Port = "3000" }, false, nil, nil, "The port stays as it is, because this server itself uses it (SSH)."},
	} {
		for route, says := range map[string]string{"close": tt.close, "apply": "This puts the rules of your list on the server again.", "open": "This opens port 3001/tcp to everybody"} {
			p := calmFirewall(t)
			p.server(func() { tt.change(p) })
			path, fields := "/firewall/apply", []string{firewallVersionField, fmt.Sprint(p.rules().Version())}
			switch route {
			case "close":
				path, fields = "/firewall/port/delete", p.row("3000", "tcp")
			case "open":
				path, fields = "/firewall", p.row("3001", "tcp", "who", "all")
			}
			jobs := p.jobs()
			question := p.post(path, fields...)
			wantText(t, name+", "+route, question, append([]string{says}, tt.says...)...)
			if code := question.inputs().Has(codeField); code != (tt.code || route == "open") || p.jobs() != jobs {
				t.Errorf("%s, %s: a code: %t, %d jobs: %s", name, route, code, p.jobs()-jobs, question.text())
				continue
			}
			for _, not := range []string{notOurs, "keep somebody out", "in your list.", "is off", "no firewall,", "After this change it does not"} {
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
	question := p.post("/firewall/port/delete", p.row("3000", "tcp")...)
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
	p.agree(p.post("/firewall/port/delete", p.row("3000", "tcp")...))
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
	p.handle("POST /test/apply", p.changeFirewall)
	jobs := p.jobs()
	if res := p.post("/test/apply", firewallVersionField, fmt.Sprint(p.rules().Version())); res.StatusCode != http.StatusConflict || p.jobs() != jobs {
		t.Errorf("%d, %d jobs", res.StatusCode, p.jobs()-jobs)
	}
}

// The page in a language that has only files, in each state, and whatever it says about a form.
func TestTheFirewallPageInAnotherLanguage(t *testing.T) {
	// What the agent and the queue say stays English.
	values := []string{"SSH", "HTTP", "IPv", "TCP", "UDP", "tcp", "udp", "node", "UTC", "Docker", "2001:db8::7", "db8", "Open port 3001/tcp to everybody", "Refused by ufw", "ufw allow", "ufw deny", "blog.example", "shop.example"}
	states := map[string]func(*firewallPanel){
		"all is well":  func(*firewallPanel) {},
		"without IPv6": func(p *firewallPanel) { p.state.IPv6 = false },
		"no answer":    func(p *firewallPanel) { p.state, p.stateErr = api.FirewallStatus{}, errors.New("no") },
		"another answer": func(p *firewallPanel) {
			p.state, p.stateErr = api.FirewallStatus{}, &rpc.Error{Code: rpc.CodeUnknownOp}
		},
		"others":    (*firewallPanel).foreign,
		"databases": func(p *firewallPanel) { p.databases("blog.example", "shop.example") },
		"waits":     func(p *firewallPanel) { p.add("port", "3001") },
		"failed":    func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobFailed, "Refused by ufw") },
		"cut off":   func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobInterrupted, "") },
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
			{"/firewall", "port", "3003", "proto", "tcp", "source", "2001:db8::7"}, {"/firewall/apply"}, {"/firewall/port/delete", "port", "3000", "proto", "tcp"},
			{"/firewall/port", "port", "3000", "proto", "tcp", "source", "x"}, {"/firewall/ssh", "who", "some"}, {"/firewall/ssh", "who", "some", "source", "0.0.0.0/0"}} {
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
