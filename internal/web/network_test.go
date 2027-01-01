package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// networkPanel is a sitesPanel whose agent has one site and says what is wrong with its rules.
type networkPanel struct {
	*panel
	applied  *api.SiteSpec   // nil: the server does not have the site
	silent   bool            // the list of all sites lacks it, for example because it is being changed
	onAsking func(op string) // is called before each answer
	deleting bool            // so nothing about it can be changed
	uploaded api.TLSUploaded // the answer about a certificate
	server   api.ServerStatus
	answer   api.SiteNetwork  // without its Applied
	fails    map[string]error // by operation
	onTarget func()           // is called when somebody asks about a port
	path     string           // of the tab
}

func newNetworkPanel(t *testing.T, fields ...string) *networkPanel {
	t.Helper()
	p := &networkPanel{panel: sitesPanel(t), fails: map[string]error{}}
	p.panel.server.now = func() time.Time { return p.time }
	p.answer = api.SiteNetwork{Rules: api.NetworkRulesLoaded, Since: p.time.Add(-10 * 24 * time.Hour)}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.onAsking != nil {
			p.onAsking(op)
		}
		if err := p.fails[op]; err != nil {
			return nil, err
		}
		name := domain("a.example")
		switch op {
		case api.OpSiteStatus:
			state := p.siteState(req)
			state.Deleting = p.deleting
			return state, nil
		case api.OpServerStatus:
			return p.server, nil
		case api.OpSiteCheck:
			check := api.SiteCheck{Sites: []api.CheckedSite{}}
			if p.applied != nil {
				check.Sites = append(check.Sites, api.CheckedSite{Domain: name})
			}
			return check, nil
		case api.OpSiteList:
			list := api.SiteList{Sites: []api.SiteRecord{}}
			if p.applied != nil && !p.silent {
				list.Sites = append(list.Sites, api.SiteRecord{Spec: *p.applied})
			}
			return list, nil
		case api.OpSiteNetwork:
			var query api.SiteRef
			if err := json.Unmarshal(req, &query); err != nil || query.Domain != name || p.applied == nil {
				return nil, rpc.Failed("there is no such site", err)
			}
			answer := p.answer
			answer.Applied = *p.applied
			return answer, nil
		case api.OpTLSStatus:
			if p.applied == nil {
				return api.TLSState{}, nil
			}
			return api.TLSState{Mode: modeOf(*p.applied)}, nil
		case api.OpSiteCheckTarget:
			if p.onTarget != nil {
				p.onTarget()
			}
			var target api.SiteTarget
			if err := json.Unmarshal(req, &target); err != nil {
				return nil, err
			}
			if target.Target.String() == "http://127.0.0.1:40000" {
				return api.TargetVerdict{Refusal: "port 40000 of this server is one of those that the system also gives to programs"}, nil
			}
			return api.TargetVerdict{}, nil
		case api.OpTLSCheck, api.OpTLSUpload:
			return p.uploaded, nil
		case api.OpSiteHashPassword:
			return api.SitePasswordHash{Hash: siteHash}, nil
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		}
		return nil, nil
	})
	if fields == nil {
		fields = []string{"kind", "static"}
	}
	p.path = sitePath(p.activeSite("a.example", fields...)) + "/network"
	p.set(api.NetworkSpec{})
	return p
}

// get loads a page as a browser does: the tab together with the parts that it asks for.
func (p *networkPanel) get(path string) response {
	p.t.Helper()
	res := p.panel.get(path)
	_, address, waits := strings.Cut(res.body, `hx-get="`+path+`/now`)
	if !waits || !strings.HasSuffix(path, "/network") {
		return res
	}
	address, _, _ = strings.Cut(address, `"`)
	loaded := p.panel.get(path+"/now"+address, "HX-Request", "true")
	if loaded.StatusCode != 200 || strings.Contains(loaded.body, "<html") {
		p.t.Fatalf("%d %s", loaded.StatusCode, loaded.body)
	}
	page, err := html.Parse(strings.NewReader(res.body))
	if err != nil {
		p.t.Fatal(err)
	}
	put := func(id string, nodes []*html.Node) {
		p.t.Helper()
		for n := range page.Descendants() {
			if attr(n, "id") == id {
				for n.FirstChild != nil {
					n.RemoveChild(n.FirstChild)
				}
				for _, node := range nodes {
					n.AppendChild(node)
				}
				return
			}
		}
		p.t.Errorf("the page has no place for %s", id)
	}
	parts, err := html.ParseFragment(strings.NewReader(loaded.body), &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div})
	if err != nil {
		p.t.Fatal(err)
	}
	var now []*html.Node
	for _, part := range parts {
		id, elsewhere := strings.CutPrefix(attr(part, "hx-swap-oob"), "innerHTML:#")
		if !elsewhere {
			now = append(now, part)
			continue
		}
		var children []*html.Node
		for part.FirstChild != nil {
			children = append(children, part.FirstChild)
			part.RemoveChild(part.FirstChild)
		}
		put(id, children)
	}
	put("network-now", now)
	var b strings.Builder
	if err := html.Render(&b, page); err != nil {
		p.t.Fatal(err)
	}
	res.body = b.String()
	for _, problem := range wrongIDs(res) {
		p.t.Error(problem)
	}
	return res
}

// agentHas changes what the agent knows.
func (p *networkPanel) agentHas(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// done ends the job and has the agent apply it.
func (p *networkPanel) done() {
	p.t.Helper()
	p.finish(store.JobSucceeded, "")
	spec, noWider := p.site().Spec, p.noWider()
	p.agentHas(func() {
		if noWider && p.applied != nil { // as the agent does
			spec.Network, _ = spec.Network.Within(p.applied.Network)
		}
		p.applied = &spec
	})
}

// noWider reports whether the last job of the only site opens nothing in its network.
func (p *panel) noWider() bool {
	p.t.Helper()
	var req api.SiteApply
	if job := p.site().Job; job.Op != api.OpSiteApply || json.Unmarshal(job.Payload, &req) != nil {
		p.t.Fatalf("the last job is %s", job.Op)
	}
	return req.NoWiderNetwork
}

// agree answers a question that needs no code.
func (p *panel) agree(question response) response {
	p.t.Helper()
	if !question.inputs().Has(readField) || question.inputs().Has(codeField) {
		p.t.Fatalf("no question without a code: %d %s", question.StatusCode, question.text())
	}
	for n := range question.nodes() {
		if action := attr(n, "action"); n.Data == "form" && action != "/logout" {
			return p.submit(action, question.form(action))
		}
	}
	panic("a question has a form")
}

// set brings the site to this network, in the panel and on the server.
func (p *networkPanel) set(network api.NetworkSpec) {
	p.t.Helper()
	p.requestNetwork(network)
	p.done()
}

// requestNetwork gives the only site this network in the panel, with a job that waits.
func (p *panel) requestNetwork(network api.NetworkSpec) {
	p.t.Helper()
	site := p.site()
	if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Network = network }, "Set", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
}

// request gives the site other settings in the panel, with a job that waits.
func (p *networkPanel) request(change func(*api.SiteSpec)) {
	p.t.Helper()
	site := p.site()
	if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, site.Version(), change, "Set", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
}

func (p *networkPanel) network() string { return networkInShort(p.site().Spec.Network) }

func port(number string) ident.Port {
	port, err := ident.ParsePort(number)
	if err != nil {
		panic(err)
	}
	return port
}

func closedExcept(ports []string, networks ...string) api.NetworkSpec {
	var spec api.NetworkSpec
	for _, number := range ports {
		spec.Ports = append(spec.Ports, port(number))
	}
	for _, text := range networks {
		network, number, has := strings.Cut(text, " ")
		access := api.NetworkAccess{Network: netip.MustParsePrefix(network)}
		if has {
			one := port(number)
			access.Port = &one
		}
		spec.Networks = append(spec.Networks, access)
	}
	return spec
}

// The whole way: exceptions, and one of them taken back. What is not asked for with a code is asked
// for without one, and nothing happens before the answer.
func TestTheNetworkOfASite(t *testing.T) {
	p := newNetworkPanel(t)
	for name, res := range map[string]response{"tab": p.get(p.path), "overview": p.get(sitePath(p.site()) + "/server")} {
		if !strings.Contains(res.body, `class="status status-green"`) {
			t.Errorf("the %s has another colour for a closed network: %s", name, res.body)
		}
	}

	question := func(action string, fields ...string) response {
		t.Helper()
		before, jobs := p.network(), p.jobs()
		res := p.change(p.get(p.path), p.path+action, fields...)
		if !res.isQuestion() || p.network() != before || p.jobs() != jobs {
			t.Fatalf("%s: %d, the site is %s: %s", action, res.StatusCode, p.network(), res.text())
		}
		return res
	}
	step := func(res response, title, want string) {
		t.Helper()
		if site := p.site(); !res.redirectsTo(fmt.Sprintf("/jobs/%d", site.Job.ID)) || site.Job.Title != title || site.Job.Op != api.OpSiteApply || p.network() != want {
			t.Fatalf("%d, job %q, the site is %s: %s", res.StatusCode, site.Job.Title, p.network(), res.text())
		}
		p.wantAudit(fmt.Sprintf("admin | site.apply | %s | %s | queued as job %d", title, clientIP, p.site().Job.ID))
		p.done()
	}

	wantText(t, "closed", p.get(p.path), "Closed This site reaches the internet, its databases and the websites on this server. There are no exceptions. Allow something else")

	res := question("/allow-port", "port", " 25 ")
	wantText(t, "the question", res, "This lets a.example reach port 25 of this server, over TCP and UDP.", "whoever it belongs to", "past its password")
	step(p.confirm(res), "Allow port 25 of this server for a.example", "closed, except for port 25 of this server")

	res = question("/allow-network", "network", "10.0.0.5", "network_port", "5432")
	wantText(t, "the question", res, "This lets a.example reach 10.0.0.5 port 5432, over TCP and UDP.")
	step(p.confirm(res), "Allow 10.0.0.5 port 5432 for a.example", "closed, except for port 25 of this server and 10.0.0.5 port 5432")
	wantText(t, "with exceptions", p.get(p.path), "This site reaches the internet, its databases, the websites on this server, and what you allow here: Port 25 of this server Remove : Port 25 of this server 10.0.0.5 port 5432 Remove : 10.0.0.5 port 5432 Allow something else")
	p.wantRow(p.site(), "Network", "Closed With 2 exceptions.")

	res = question("/allow-network", "network", "10.1.2.3/16")
	wantText(t, "the question", res, "reach everything at 10.1.0.0/16: each port over TCP and UDP, and ping.", "every server and device from 10.1.0.0 to 10.1.255.255", "Containers on this server", "every address of this server itself")
	step(p.confirm(res), "Allow 10.1.0.0/16 for a.example", "closed, except for port 25 of this server, 10.0.0.5 port 5432 and 10.1.0.0/16")

	res = p.post(p.path+"/remove", "version", p.version(), "exception", "10.0.0.5 port 5432")
	wantText(t, "the question", res, "a.example will not reach 10.0.0.5 port 5432 any more, except for what needs no exception.", "Still allowed one by one: port 25 of this server and 10.1.0.0/16.")
	step(p.agree(res), "No longer allow 10.0.0.5 port 5432 for a.example", "closed, except for port 25 of this server and 10.1.0.0/16")

}

// An exception that another one covers opens nothing.
func TestExceptionsThatCoverEachOther(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept(nil, "10.0.0.0/8"))
	if res := p.change(p.get(p.path), p.path+"/allow-network", "network", "10.0.0.5"); res.StatusCode != 422 || res.errorAt("network") != "10.0.0.0/8 is allowed already." {
		t.Errorf("%d %q", res.StatusCode, res.errorAt("network"))
	}
	// One that came first is still there next to it. Without it, the site reaches the same.
	p.set(closedExcept([]string{"25"}, "10.0.0.5/32 5432", "10.0.0.0/24"))
	remove := func(exception string) response {
		return p.change(p.get(p.path), p.path+"/remove", "exception", exception)
	}
	res := remove("10.0.0.5 port 5432")
	wantText(t, "a part", res, "a.example still reaches 10.0.0.5 port 5432, and no connection is cut off: it is part of 10.0.0.0/24, which stays allowed.")
	if text := res.text(); strings.Contains(text, "will not reach") || strings.Contains(text, "Connection refused") {
		t.Errorf("it says that something ends: %s", text)
	}
	for _, exception := range []string{"10.0.0.0/24", "port 25 of this server"} {
		wantText(t, exception, remove(exception), "a.example will not reach "+exception+" any more", "Connection refused")
	}
	for _, tt := range []struct {
		whole, part string
		want        bool
	}{
		{"10.0.0.0/8", "10.0.0.5/32", true}, {"10.0.0.0/8", "10.0.0.0/8 80", true}, {"10.0.0.0/8 80", "10.0.0.0/8", false}, {"10.0.0.0/8 80", "10.0.0.5/32 80", true},
		{"10.0.0.0/8 80", "10.0.0.5/32 81", false}, {"10.0.0.5/32", "10.0.0.0/8", false}, {"10.0.0.0/16", "10.1.0.5/32", false}, {"fc00::/7", "10.0.0.5/32", false},
	} {
		if got := closedExcept(nil, tt.whole).Networks[0].Covers(closedExcept(nil, tt.part).Networks[0]); got != tt.want {
			t.Errorf("%s covers %s: %t", tt.whole, tt.part, got)
		}
	}
	for network, want := range map[string]string{"10.1.0.0/16": "10.1.255.255", "10.0.0.8/29": "10.0.0.15", "fd00::/8": "fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"} {
		if got := lastAddress(netip.MustParsePrefix(network)).String(); got != want {
			t.Errorf("%s ends at %s, want %s", network, got, want)
		}
	}
}

// The label is about the server and never about the settings.
func TestTheTabSaysClosedOnlyIfItIsSo(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *networkPanel)
		want   string // what the tab says first
		differ string
	}{
		"in order":          {func(*networkPanel) {}, "Closed This site reaches", ""},
		"in order, but":     {func(p *networkPanel) { p.answer.Problem = "the unit is <b>gone</b>" }, "Closed The unit is <b>gone</b>. This site reaches", ""},
		"no exception":      {func(p *networkPanel) { p.applied.Network = api.NetworkSpec{} }, "Closed This site reaches the internet, its databases, the websites on this server, and what you allow here: Port 25 of this server not on the server yet Remove", "On the server: closed, without exceptions. In the panel: closed, except for port 25 of this server."},
		"another exception": {func(p *networkPanel) { p.applied.Network = closedExcept([]string{"26"}) }, "Closed This site reaches the internet, its databases, the websites on this server, and what you allow here: Port 25 of this server not on the server yet Remove : Port 25 of this server Port 26 of this server only on the server, not in the panel Allow something", "On the server: closed, except for port 26 of this server."},
		"the rules are missing": {func(p *networkPanel) {
			p.answer.Rules, p.answer.Problem = api.NetworkRulesMissing, "somebody has removed <b>them</b>"
		}, "Open for now The network should be closed, but the rules for that are missing. Until they are back, this site reaches everything. Somebody has removed <b>them</b>.", ""},
		"not certain": {func(p *networkPanel) {
			p.answer.Rules, p.answer.Problem = api.NetworkRulesUnknown, "somebody has changed them"
		}, "Not certain The network should be closed, but it is not certain that it is. Somebody has changed them.", ""},
		"not looked at":         {func(p *networkPanel) { p.answer.Rules = api.NetworkRulesUnknown }, "Not known The network should be closed, but it is not known whether it is.", ""},
		"no answer":             {func(p *networkPanel) { p.fails[api.OpSiteNetwork] = errors.New("hang up") }, "Not known The panel cannot reach its agent, the service that manages this server. So it is not known what this site reaches right now. Exceptions in the panel: Port 25 of this server Remove", ""},
		"an answer without one": {func(p *networkPanel) { p.answer.Rules = "" }, "Not known", ""},
		"an error":              {func(p *networkPanel) { p.fails[api.OpSiteNetwork] = rpc.Failed("the record is damaged", nil) }, "Not known The record is damaged. So it is not known", ""},
		"an older agent": {func(p *networkPanel) {
			p.fails[api.OpSiteNetwork] = &rpc.Error{Code: rpc.CodeUnknownOp, Message: "no such operation"}
		}, "Not known The server agent could not check this", ""},
		"missing": {func(p *networkPanel) { p.applied = nil }, "Not on the server", ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := newNetworkPanel(t)
			p.set(closedExcept([]string{"25"}))
			p.agentHas(func() { tt.change(p) })
			page := p.get(p.path)
			wantText(t, name, page, tt.want)
			label, _, _ := strings.Cut(tt.want, " Th")
			if row := p.overviewRow(p.site(), "Network"); !strings.HasPrefix(row, label) || strings.Contains(row, "brings the server to the settings of the panel") != (tt.differ != "") {
				t.Errorf("the overview says %q", row)
			}
			if strings.Contains(page.text(), "The server has other settings than the panel") != (tt.differ != "") {
				t.Errorf("a difference: %s", page.text())
			}
			wantText(t, name, page, tt.differ)
			if p.answer.Problem != "" {
				wantText(t, name, page, capital(p.answer.Problem)+".")
			}
			if tt.differ != "" { // the button is on the overview
				wantText(t, name, page, "The next change under Settings, PHP, Certificate, Access or Network brings the server to the settings of the panel. To do only that, choose \"Apply the settings again\" on the overview .")
			}
			if row := p.overviewRow(p.site(), "Network"); row == "" || strings.Contains(row, "With 1 exception.") != (strings.HasPrefix(tt.want, "Closed") && name != "no exception") {
				t.Errorf("the overview counts exceptions: %s", row)
			}
		})
	}
}

// A change that waits, or has failed, is not what the server has.
func TestTheNetworkWhileAJobWaitsAndAfterItHasFailed(t *testing.T) {
	p := newNetworkPanel(t)
	p.confirm(p.change(p.get(p.path), p.path+"/allow-port", "port", "25"))
	page := p.get(p.path)
	wantText(t, "waiting", page, "this job has not ended yet", "Closed This site reaches")
	wantText(t, "both", page, "On the server: closed, without exceptions. In the panel: closed, except for port 25 of this server. A job is about to bring the server to the settings of the panel.")
	if len(page.form(p.path+"/allow-port"))+len(page.form(p.path+"/allow-network")) > 0 {
		t.Errorf("a form that can be used: %s", page.text())
	}
	for _, action := range []string{"/allow-port", "/allow-network", "/remove"} {
		jobs := p.jobs()
		res := p.post(p.path+action, "version", p.version(), "port", "77", "network", "10.0.0.7")
		if res.StatusCode != 409 || p.jobs() != jobs || !strings.Contains(res.text(), "has not ended yet, so nothing was done") {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
		if strings.HasPrefix(action, "/allow") && (res.form(p.path+"/allow-port").Get("port") != "77" || res.form(p.path+"/allow-network").Get("network") != "10.0.0.7") {
			t.Errorf("%s: what was typed is gone", action)
		}
	}
	p.finish(store.JobFailed, "the rules cannot be loaded")
	page = p.get(p.path)
	wantText(t, "failed", page, "this job failed", "Try again", "Closed This site reaches", "On the server: closed, without exceptions. In the panel: closed, except for port 25 of this server.")
	if strings.Contains(page.text(), "on the overview") {
		t.Error("it leads to a button that is not there")
	}
}

// Two people, or one with two tabs.
func TestAnOldFormDoesNotChangeTheNetwork(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25"}))
	old := p.get(p.path)
	question := p.change(old, p.path+"/allow-port", "port", "3000")
	remove := p.change(old, p.path+"/remove")
	p.set(closedExcept([]string{"26"}))
	jobs := p.jobs()
	for name, res := range map[string]response{
		"a form": p.change(old, p.path+"/allow-port", "port", "3000"), "a question": p.confirm(question), "a question without a code": p.agree(remove),
		"no version": p.post(p.path + "/remove"),
	} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "changed meanwhile, so nothing was done") || p.jobs() != jobs {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	if res := p.confirm(question); res.form(p.path+"/allow-port").Get("port") != "3000" {
		t.Error("what was typed is gone")
	}
	if p.network() != "closed, except for port 26 of this server" {
		t.Error(p.network())
	}
}

// Whoever sends the form without having read the question, or has read another one, is asked.
func TestAQuestionWithoutACodeIsReadFirst(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25", "26"}))
	jobs := p.jobs()
	first := p.post(p.path+"/remove", "version", p.version(), "exception", "port 25 of this server")
	form := first.form(p.path + "/remove")
	form.Set("exception", "port 26 of this server")
	res := p.submit(p.path+"/remove", form)
	if res.StatusCode != 409 || !strings.Contains(res.text(), "What this does has changed since you have read it") || !strings.Contains(res.text(), "will not reach port 26") || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if strings.Contains(res.text(), "Your code") || strings.Contains(res.text(), "enter a new code") {
		t.Errorf("it asks for a code: %s", res.text())
	}
	if res := p.agree(res); res.StatusCode != 303 || p.network() != "closed, except for port 25 of this server" {
		t.Errorf("%d %s", res.StatusCode, p.network())
	}
}

// What is allowed or removed is one exception, and the others stay as they are, in the same order.
func TestTheOtherExceptionsStay(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25", "26", "27"}, "10.0.0.5/32", "10.0.0.6/32 80", "10.0.0.7/32"))
	for _, step := range []struct{ action, field, value, want string }{
		{"/allow-port", "port", "3000", "port 25 of this server, port 26 of this server, port 27 of this server, port 3000 of this server, 10.0.0.5, 10.0.0.6 port 80 and 10.0.0.7"},
		{"/allow-network", "network", "10.0.0.8", "port 25 of this server, port 26 of this server, port 27 of this server, port 3000 of this server, 10.0.0.5, 10.0.0.6 port 80, 10.0.0.7 and 10.0.0.8"},
		{"/remove", "exception", "port 26 of this server", "port 25 of this server, port 27 of this server, port 3000 of this server, 10.0.0.5, 10.0.0.6 port 80, 10.0.0.7 and 10.0.0.8"},
		{"/remove", "exception", "10.0.0.6 port 80", "port 25 of this server, port 27 of this server, port 3000 of this server, 10.0.0.5, 10.0.0.7 and 10.0.0.8"},
	} {
		question := p.post(p.path+step.action, "version", p.version(), step.field, step.value)
		if step.action == "/remove" {
			p.agree(question)
		} else {
			p.confirm(question)
		}
		p.done()
		if got := p.network(); got != "closed, except for "+step.want {
			t.Errorf("%s %s: %s", step.action, step.value, got)
		}
	}
}

func TestWhatCannotBeAllowed(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25"}, "10.0.0.5/32 5432"))
	jobs := p.jobs()
	for _, tt := range []struct{ action, field, value, at, want string }{
		{"/allow-port", "port", "", "port", "Enter a port from 1 to 65535."},
		{"/allow-port", "port", "0", "port", "Invalid port"},
		{"/allow-port", "port", "<b>", "port", "Invalid port"},
		{"/allow-port", "port", "25", "port", "This port is allowed already."},
		{"/allow-port", "port", "53", "port", "A site reaches this port without an exception."},
		{"/allow-port", "port", "443", "port", "A site reaches this port without an exception."},
		{"/allow-port", "port", "3306", "port", "The databases are at 127.0.0.1: enter that as the host in the settings of the application."},
		{"/allow-port", "port", "40000", "port", "Port 40000 of this server is one of those that the system also gives to programs."},
		{"/allow-network", "network", "", "network", "Enter an address or a network"},
		{"/allow-network", "network", "db.example.com", "network", "Enter an address or a network, such as 10.0.0.5"},
		{"/allow-network", "network", "0.0.0.0/0", "network", "This is every address there is, which cannot be allowed."},
		{"/allow-network", "network", "8.8.8.8", "network", "What is really in the internet, a site reaches without an exception. If this is an address of this server, allow a port of this server instead."},
		{"/allow-network", "network", "64:ff9b::a00:5", "network", "If it is another way to write a private IPv4 address, enter that one."},
		{"/allow-network", "network", "[fd00::1]", "network", "Enter the address without brackets: fd00::1"},
		{"/allow-network", "network", "100.100.100.200", "network", "clouds hand out the secrets of the server"},
		{"/allow-network", "network", "168.63.129.16", "network", "A site only reaches the name server at this address."},
		{"/allow-network", "network", "127.0.0.1", "network", "allow a port of this server instead."},
		{"/allow-network", "network", "169.254.169.254", "network", "clouds hand out the secrets of the server"},
	} {
		res := p.change(p.get(p.path), p.path+tt.action, tt.field, tt.value)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt(tt.at), tt.want) || res.form(p.path+tt.action).Get(tt.field) != tt.value {
			t.Errorf("%q: %d %q", tt.value, res.StatusCode, res.errorAt(tt.at))
		}
	}
	for port, want := range map[string]string{"x": "Invalid port", "99999": "Invalid port", "53": "A site reaches this port without an exception."} {
		res := p.change(p.get(p.path), p.path+"/allow-network", "network", "10.0.0.6", "network_port", port)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt("network_port"), want) {
			t.Errorf("%d %q", res.StatusCode, res.errorAt("network_port"))
		}
	}
	if res := p.change(p.get(p.path), p.path+"/allow-network", "network", "10.0.0.5", "network_port", "5432"); res.errorAt("network") != "10.0.0.5 port 5432 is allowed already." {
		t.Errorf("twice: %q", res.errorAt("network"))
	}
	// As the list shows it in several languages, or a log.
	for _, typed := range []string{"10.0.0.5 port 5432", "Port 5432 auf 10.0.0.5", "10.0.0.5:5432", "10.0.0.5 port 5432 first on 25 Dec 2026, 19:02 UTC"} {
		res := p.change(p.get(p.path), p.path+"/allow-network", "network", typed)
		if form := res.form(p.path + "/allow-network"); res.errorAt("network") != "10.0.0.5 port 5432 is allowed already." || form.Get("network") != "10.0.0.5" || form.Get("network_port") != "5432" {
			t.Errorf("%q: %q, %v", typed, res.errorAt("network"), form)
		}
	}
	refused := func(name, action, want string, fields ...string) {
		t.Helper()
		res := p.post(p.path+action, append([]string{"version", p.version()}, fields...)...)
		if res.StatusCode != 409 || !strings.Contains(res.text(), want) {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	refused("remove what is not there", "/remove", "does not have this exception any more", "exception", "port 1 of this server")
	if p.jobs() != jobs {
		t.Error("something was saved")
	}

	var many []string
	for i := range api.MaxNetworkExceptions {
		many = append(many, fmt.Sprint(1000+i))
	}
	p.set(closedExcept(many))
	page := p.get(p.path)
	wantText(t, "full", page, "There are 20 exceptions, the most there can be.")
	if strings.Contains(page.body, p.path+"/allow-port") {
		t.Error("a full list has a form")
	}
	refused("one more", "/allow-port", "so nothing was added", "port", "3000")
	refused("one more network", "/allow-network", "so nothing was added", "network", "10.0.0.7")
}

func TestTheNetworkOfAMissingSite(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentHas(func() { p.applied = nil })
	page := p.get(p.path)
	wantText(t, "the tab", page, "The server does not have this site any more")
	if len(page.form(p.path+"/allow-port")) > 0 {
		t.Error("the form can be used")
	}
	jobs := p.jobs()
	if res := p.post(p.path+"/allow-port", "version", p.version(), "port", "25"); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

func TestTheNetworkOfAProxySite(t *testing.T) {
	for target, own := range map[string]bool{"http://127.0.0.1:3000": true, "http://localhost:3000": true, "https://[2001:db8::7]:8443": true, "https://app.example.net": false, "http://[64:ff9b::a00:5]:80": false} {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", target)
		page := p.get(p.path)
		application := p.site().Spec.Proxy.String()
		if strings.Contains(page.text(), "the websites on this server and the application behind the site.") != own {
			t.Errorf("%s: it says that it reaches its application: %t: %s", target, !own, page.text())
		}
		wantText(t, target, page, "The application behind the site, at "+application+", is not restricted. This is only about SSH sessions and cron jobs of the site.")
	}
}

// The settings of the panel can be looser than what the server has. Whatever sends them asks for a code then, and says what
// it opens.
func TestNothingOpensANetworkWithoutACode(t *testing.T) {
	const more = "The server refuses the site now what the settings of the panel allow: port 26 of this server. This allows it"
	p := newNetworkPanel(t, "kind", "php")
	stricter := func() { // on the server
		p.set(closedExcept([]string{"25", "26"}))
		p.agentHas(func() { p.applied.Network = closedExcept([]string{"25"}) })
	}
	site := sitePath(p.site())
	forms := map[string][]string{"/apply": {"version", ""}, "/php": nil, "/settings": nil, "/access": nil, "/tls/mode": {"mode", api.TLSSelfSigned}, "/tls/hsts": {"hsts", "on"}}
	send := func(action string) response {
		t.Helper()
		if fields := forms[action]; fields != nil && fields[0] == "version" {
			return p.post(site+action, "version", p.version())
		} else if fields != nil {
			return p.post(site+action, append([]string{"version", p.version()}, fields...)...)
		}
		return p.change(p.get(site+action), site+action)
	}
	for action := range forms {
		stricter()
		jobs := p.jobs()
		question := send(action)
		wantText(t, action, question, more, "enter a new code")
		if p.jobs() != jobs {
			t.Fatalf("%s: opened without a code", action)
		}
		if res := p.confirm(question); res.StatusCode != 303 || p.jobs() != jobs+1 {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
		p.done()

		// Another exception than the server has, and one that it has in another way.
		p.set(closedExcept([]string{"25", "26"}, "10.0.0.5/32 80"))
		p.agentHas(func() { p.applied.Network = closedExcept([]string{"25"}, "10.0.0.0/8") })
		question = send(action)
		wantText(t, action, question, more)
		p.confirm(question)
		p.done()

		// Everything else is as before.
		for name, change := range map[string]func(){
			"the same": func() {}, "looser on the server": func() { p.applied.Network = closedExcept([]string{"25", "26", "27"}, "10.0.0.0/8") },
		} {
			p.agentHas(change)
			if res := send(action); res.StatusCode != 303 {
				t.Errorf("%s, %s: %d %s", action, name, res.StatusCode, res.text())
			}
			p.done()
		}

		// What is not known is not taken for open.
		for name, tt := range map[string]struct {
			network api.NetworkSpec
			fails   error
			want    string // "" for no question
		}{
			"exceptions, no answer": {closedExcept([]string{"25"}, "10.0.0.5/32"), errors.New("hang up"), "So it is not known whether the server refuses the site what the settings of the panel allow: port 25 of this server and 10.0.0.5. If it does, this allows it"},
			"none, and no answer":   {api.NetworkSpec{}, errors.New("hang up"), ""},
			"none, and in no list":  {api.NetworkSpec{}, nil, ""},
		} {
			if tt.want == "" { // the server can also be stricter about who opens the site
				tt.want = "So it is not known who can open the site now. If the server is stricter than the settings of the panel, this opens what they allow."
			}
			p.set(tt.network)
			jobs := p.jobs()
			p.agentHas(func() { p.silent, p.fails[api.OpSiteList] = true, tt.fails })
			res := send(action)
			if tt.want == "" {
				if res.StatusCode != 303 {
					t.Errorf("%s, %s: %d %s", action, name, res.StatusCode, res.text())
				}
			} else {
				wantText(t, action+", "+name, res, tt.want, "enter a new code")
				if p.jobs() != jobs {
					t.Errorf("%s, %s: done without a code", action, name)
				}
				if res := p.confirm(res); res.StatusCode != 303 {
					t.Errorf("%s, %s: %d %s", action, name, res.StatusCode, res.text())
				}
			}
			p.agentHas(func() { p.silent = false; delete(p.fails, api.OpSiteList) })
			p.done()
		}
	}

	// These say themselves what they do, and have a secret, so there is no question that could name it.
	stricter()
	jobs := p.jobs()
	for action, fields := range map[string][]string{"/access/password": {"user", "bob", "password", "long enough"}, "/tls/upload": {"certificate", "x", "key", "x"}} {
		res := p.post(site+action, append([]string{"version", p.version(), codeField, p.code()}, fields...)...)
		if res.StatusCode != 409 || !strings.Contains(res.text(), "Nothing was done") || p.jobs() != jobs {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
	}
	p.agentHas(func() { p.fails[api.OpSiteList] = errors.New("hang up") })
	if res := p.post(site+"/access/password", "version", p.version(), codeField, p.code(), "user", "bob", "password", "long enough"); res.StatusCode != 409 || !strings.Contains(res.text(), "So it is not known whether the server refuses the site what the settings of the panel allow") {
		t.Errorf("a password without an answer: %d %s", res.StatusCode, res.text())
	}
	p.agentHas(func() { delete(p.fails, api.OpSiteList) })
	p.confirm(send("/apply"))
	p.done()
	p.post(site+"/access/password", "version", p.version(), codeField, p.code(), "user", "bob", "password", "long enough")
	if p.site().Spec.Access.BasicAuth != nil {
		p.done()
		p.agentHas(func() { p.applied.Network = closedExcept([]string{"25"}) })
		wantText(t, "the password", p.post(site+"/access/password/delete", "version", p.version()), more)
	} else {
		t.Error("no password")
	}

	// On the tab itself.
	p.set(closedExcept([]string{"25", "26"}))
	p.agentHas(func() { p.applied.Network = closedExcept([]string{"25"}) })
	wantText(t, "allow", p.change(p.get(p.path), p.path+"/allow-port", "port", "27"), "At the same time: The server refuses the site now what the settings of the panel allow: port 26 of this server.")
	wantText(t, "allow", p.change(p.get(p.path), p.path+"/allow-network", "network", "10.0.0.7"), "At the same time: The server refuses the site now")
	remove := func(exception string) response {
		return p.post(p.path+"/remove", "version", p.version(), "exception", exception)
	}
	if res := p.agree(remove("port 26 of this server")); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.done()

	// Several that have never reached the server do not keep each other there.
	p.set(closedExcept([]string{"25", "26", "27"}))
	p.agentHas(func() { p.applied.Network = closedExcept([]string{"25"}) })
	stale := remove("port 27 of this server")
	wantText(t, "remove", stale, "will not reach port 27", "At the same time: The server refuses the site now what the settings of the panel allow: port 26 of this server.", "enter a new code")
	before := p.jobs()
	form := stale.form(p.path + "/remove")
	if res := p.submit(p.path+"/remove", form); res.isQuestion() == (res.StatusCode == 303) || p.jobs() != before {
		t.Errorf("removed without the code: %d %s", res.StatusCode, res.text())
	}
	if res := p.confirm(stale); res.StatusCode != 303 || p.network() != "closed, except for port 25 of this server and port 26 of this server" {
		t.Errorf("%d %s", res.StatusCode, p.network())
	}
	p.finish(store.JobFailed, "nft says no")
	if res := p.agree(remove("port 26 of this server")); res.StatusCode != 303 || p.network() != "closed, except for port 25 of this server" {
		t.Errorf("%d %s", res.StatusCode, p.network())
	}
	p.done()

	// The server gets stricter after a question that needed no code.
	p.set(closedExcept([]string{"25", "26"}))
	question := p.post(p.path+"/remove", "version", p.version(), "exception", "port 26 of this server")
	p.agentHas(func() { p.applied.Network = api.NetworkSpec{} })
	before = p.jobs()
	if res := p.agree(question); res.StatusCode != 409 || !strings.Contains(res.text(), "has changed since you have read it") || !strings.Contains(res.text(), "enter a new code") || p.jobs() != before {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// The target of a proxy is an address that a site reaches, as with an exception.
func TestATargetThatTheServerDoesNotHaveNeedsACode(t *testing.T) {
	const no, ifHere = "no", ", if that is an address of this server"
	for _, tt := range []struct {
		here, there string // targets of the panel and of the server
		allowed     api.NetworkSpec
		asks        string // what the question names besides the target, or no if there is none
	}{
		{"http://127.0.0.1:6379", "http://127.0.0.1:3000", api.NetworkSpec{}, ""},
		{"http://10.0.0.5:80", "http://127.0.0.1:3000", api.NetworkSpec{}, ""},
		{"http://127.0.0.1:3000", "http://127.0.0.1:3000", api.NetworkSpec{}, no},
		{"https://localhost:3000", "http://127.0.0.1:3000", api.NetworkSpec{}, ""}, // ::1 as well
		{"https://127.0.0.1:3000", "http://localhost:3000", api.NetworkSpec{}, no},
		{"http://127.0.0.2:3000", "http://127.0.0.1:3000", api.NetworkSpec{}, ""},
		{"http://[::1]:3000", "http://127.0.0.1:3000", api.NetworkSpec{}, ""},
		{"http://127.0.0.2:3306", "http://127.0.0.1:3000", api.NetworkSpec{}, ""}, // MariaDB is at 127.0.0.1
		{"http://127.0.0.1:3306", "http://127.0.0.1:3000", api.NetworkSpec{}, no},
		{"https://203.0.113.5", "http://127.0.0.1:3000", api.NetworkSpec{}, no},            // the internet, or a website of this server
		{"https://[2001:db8::5]:8443", "http://127.0.0.1:3000", api.NetworkSpec{}, ifHere}, // this server can have it
		{"http://203.0.113.7:6379", "http://127.0.0.1:3000", api.NetworkSpec{}, ifHere},
		{"http://203.0.113.7:6379", "http://203.0.113.7:6379", api.NetworkSpec{}, no},
		{"http://203.0.113.7:6379", "http://203.0.113.8:6379", api.NetworkSpec{}, ifHere},
		{"http://203.0.113.7:6379", "http://127.0.0.1:3000", closedExcept([]string{"6379"}), no},
		{"http://203.0.113.7:53", "http://127.0.0.1:3000", api.NetworkSpec{}, no},
		{"http://10.0.0.5:6379", "http://127.0.0.1:3000", closedExcept([]string{"6379"}), ""}, // it can be elsewhere
		{"http://100.64.0.9:3000", "http://127.0.0.1:3000", api.NetworkSpec{}, ""},
		{"http://10.0.0.5:53", "http://127.0.0.1:3000", api.NetworkSpec{}, no},
		{"http://127.0.0.1:80", "http://127.0.0.1:3000", api.NetworkSpec{}, no}, // every site reaches that
		{"https://app.example.net", "http://127.0.0.1:3000", api.NetworkSpec{}, no},
		{"http://127.0.0.1:6379", "http://127.0.0.1:3000", closedExcept([]string{"6379"}), no},
		{"http://10.0.0.5:80", "http://127.0.0.1:3000", closedExcept(nil, "10.0.0.0/8"), ifHere}, // no network opens this server
		{"http://10.0.0.5:80", "http://127.0.0.1:3000", closedExcept([]string{"80"}, "10.0.0.0/8"), no},
	} {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", tt.here)
		p.set(tt.allowed)
		there, err := ident.ParseProxyTarget(tt.there)
		if err != nil {
			t.Fatal(err)
		}
		p.agentHas(func() { p.applied.Proxy = &there })
		site := sitePath(p.site())
		res := p.post(site+"/apply", "version", p.version())
		// Its visitors get to another application, also if that is no matter of the network.
		if res.isQuestion() != (tt.here != tt.there) || res.isQuestion() && !strings.Contains(res.text(), "are passed on to "+p.site().Spec.Proxy.String()) {
			t.Errorf("%+v: %d %s", tt, res.StatusCode, res.text())
			continue
		}
		if tt.asks == no {
			if strings.Contains(res.text(), "The server refuses the site now") {
				t.Errorf("%+v: it reaches nothing else: %s", tt, res.text())
			}
			continue
		}
		application := "the application behind the site, at " + p.site().Spec.Proxy.String()
		named := "allow: the application behind the site, at " + p.site().Spec.Proxy.String() + tt.asks + "."
		wantText(t, tt.here, res, "The server refuses the site now what the settings of the panel "+named)
		p.agentHas(func() { p.fails[api.OpSiteList] = errors.New("hang up") })
		wantText(t, tt.here, p.post(site+"/apply", "version", p.version()), "So it is not known whether the server refuses the site what the settings of the panel allow: ", application)
		p.agentHas(func() { delete(p.fails, api.OpSiteList) })
		// Its form asks for a code anyway, and names the target.
		wantText(t, tt.here, p.change(p.get(site+"/settings"), site+"/settings", "proxy", "http://127.0.0.1:5000"), "are passed on to http://127.0.0.1:5000", "allow: the application behind the site, at http://127.0.0.1:5000.")
	}
}

// A form that could not be used when it was looked at does nothing, also if it could be a moment later: nobody was told what it
// opens.
func TestAFormThatWasNotAskedAboutDoesNothing(t *testing.T) {
	p := newNetworkPanel(t)
	p.post(sitePath(p.site())+"/apply", "version", p.version())
	r := httptest.NewRequest("POST", "/", nil)
	r = r.WithContext(context.WithValue(r.Context(), visitKey{}, &visit{session: p.session(), spoken: p.languages[0].ready()}))
	r.SetPathValue("id", fmt.Sprint(p.site().ID))
	r.PostForm = url.Values{"version": {p.version()}}
	if description, ok, err := p.prepareSettings(httptest.NewRecorder(), r); description != nil || !ok || err != nil {
		t.Fatal(description, ok, err)
	}
	p.done() // now it could be used
	jobs := p.jobs()
	if _, err := p.updateSite(r, p.site(), nil, texts.Of("titles.site_apply", "site", "a.example")); !errors.Is(err, store.ErrSiteBusy) {
		t.Error(err)
	}
	r.PostForm.Set("version", "1")
	if _, err := p.updateSite(r, p.site(), nil, texts.Of("titles.site_apply", "site", "a.example")); !errors.Is(err, store.ErrSiteChanged) {
		t.Error(err)
	}
	if p.jobs() != jobs {
		t.Error("it was applied")
	}
}

// The same with each of the forms: a deletion that has begun seems to be over by the time the form is carried out.
func TestTheFormsWithoutAQuestionDoNothingUnasked(t *testing.T) {
	for name, fields := range map[string][]string{"/apply": nil, "/php": {}, "/tls/mode": {"mode", api.TLSSelfSigned}, "/tls/hsts": {"hsts", "on"}} {
		p := newNetworkPanel(t, "kind", "php")
		site := sitePath(p.site())
		form := url.Values{}
		if fields != nil && len(fields) == 0 {
			form = p.get(site + name).form(site + name)
		}
		for i := 0; i < len(fields); i += 2 {
			form.Set(fields[i], fields[i+1])
		}
		p.post(site+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
		p.finish(store.JobFailed, "it has begun")
		p.agentHas(func() {
			asked := 0
			p.onAsking = func(op string) {
				if op == api.OpSiteStatus {
					asked++
					p.deleting = asked == 1
				}
			}
		})
		form.Set("version", p.version())
		jobs := p.jobs()
		if res := p.submit(site+name, form); res.StatusCode != 409 || p.jobs() != jobs {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// The server gets stricter between the look and the change.
func TestARemovalLooksOnceMore(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25", "26"}))
	question := p.post(p.path+"/remove", "version", p.version(), "exception", "port 26 of this server")
	p.agentHas(func() {
		asked := 0
		p.onAsking = func(op string) {
			if op == api.OpSiteList {
				if asked++; asked == 4 { // the look asks three times
					p.applied.Network = api.NetworkSpec{}
				}
			}
		}
	})
	jobs := p.jobs()
	if res := p.agree(question); res.StatusCode != 409 || !strings.Contains(res.text(), texts.InEnglish(networkChanged)) || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// Somebody else is a moment earlier, after everything was looked at.
func TestTwoChangesOfANetworkAtTheSameMoment(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{})
	question := p.change(p.get(p.path), p.path+"/allow-port", "port", "25")
	asked := 0
	p.agentHas(func() {
		p.onTarget = func() {
			if asked++; asked == 2 { // the question of the same request was the first
				site := p.site()
				if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), nil, "Another", 0, p.time); err != nil {
					t.Error(err)
				}
			}
		}
	})
	res := p.confirm(question)
	if res.StatusCode != 409 || !strings.Contains(res.text(), texts.InEnglish(networkChanged)) || p.network() != "closed, without exceptions" || p.site().Job.Title != "Another" {
		t.Errorf("%d, %s, %s: %s", res.StatusCode, p.network(), p.site().Job.Title, res.text())
	}
}

// The other forms of a site leave its network alone.
func TestOtherChangesKeepTheNetwork(t *testing.T) {
	p := newNetworkPanel(t, "kind", "php")
	p.set(closedExcept([]string{"25"}))
	want, site := p.network(), sitePath(p.site())
	for _, tab := range []string{"/settings", "/php", "/access"} {
		if res := p.change(p.get(site+tab), site+tab); res.StatusCode != 303 || p.network() != want {
			t.Errorf("%s: %d, the network is %s", tab, res.StatusCode, p.network())
		}
		p.done()
	}
	p.change(p.get(site+"/settings"), site+"/settings", "enabled", "-")
	p.done()
	wantText(t, "disabled", p.get(p.path), "The site is disabled. This still counts for its SSH sessions.", "Closed This site")
}

// Of 168.63.129.16, a site only reaches the name server, although it is an address of the internet.
func TestThePlatformOfAzureIsNoException(t *testing.T) {
	if got := texts.InEnglish(networkMistake("168.63.129.16")); !strings.HasSuffix(got, "A site only reaches the name server at this address.") {
		t.Errorf("%q", got)
	}
	target, err := ident.ParseProxyTarget("http://168.63.129.16:443")
	if err != nil {
		t.Fatal(err)
	}
	if addresses, _ := ownTarget(api.SiteSpec{Proxy: &target}); len(addresses) != 0 {
		t.Errorf("%v: the rules leave this out", addresses)
	}
}

// While the server has something else, the tab says so first, and each part says whose settings it is about.
func TestTheTabWhileTheServerHasOtherSettings(t *testing.T) {
	const old, wanted = "http://127.0.0.1:3000", "http://127.0.0.1:4000"
	const now, restricted = "Closed This site reaches the internet, its databases, the websites on this server and the application behind the site. There are no exceptions.", "The application behind the site, at " + old + ", is not restricted."
	const differs = "On the server: closed, without exceptions; the application behind the site is at " + old + ". In the panel: closed, without exceptions; the application behind the site is at " + wanted + "."
	p := newNetworkPanel(t, "kind", "proxy", "proxy", old)
	p.set(api.NetworkSpec{})
	p.request(func(spec *api.SiteSpec) { spec.Proxy = target(t, wanted) })
	waiting := p.get(p.path)
	wantText(t, "waiting", waiting, now, restricted, differs+" A job is about to bring the server to the settings of the panel.")
	p.wantRow(p.site(), "Network", "A job is about to bring the server to the settings of the panel.")
	p.finish(store.JobFailed, "nginx says no")
	wantText(t, "failed", p.get(p.path), now, differs+" The next change under Settings,")
	p.wantRow(p.site(), "Network", "The next change under Settings,")
	for _, rules := range []string{api.NetworkRulesMissing, api.NetworkRulesUnknown} {
		p.agentHas(func() { p.answer.Rules = rules })
		wantText(t, rules, p.get(p.path), restricted)
	}
	p.agentHas(func() { p.answer.Rules = api.NetworkRulesLoaded })

	// The header says that the site is active, because the panel has it so.
	p.agentHas(func() { p.applied.Enabled = false })
	wantText(t, "disabled", p.get(p.path), "The site is disabled.", "is at "+old+"; disabled. In the panel:", "is at "+wanted+"; enabled.")

}

// A deletion brings no settings.
func TestADeletionBringsNoSettings(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{})
	p.agentHas(func() { p.applied.Network = closedExcept([]string{"25"}) })
	p.post(sitePath(p.site())+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
	if job := p.site().Job; job.Op != api.OpSiteDelete || job.Status != store.JobQueued {
		t.Fatalf("%+v", job)
	}
	page, line := p.get(p.path), p.get(p.path+"/line")
	wantText(t, "both", page, "On the server: closed, except for port 25 of this server. In the panel: closed, without exceptions. Closed This site reaches")
	for _, res := range []response{page, line} {
		for _, no := range []string{"about to", "The next change", "are others"} {
			if strings.Contains(res.text(), no) {
				t.Errorf("it says %q: %s", no, res.text())
			}
		}
	}
}

func target(t *testing.T, address string) *ident.ProxyTarget {
	t.Helper()
	parsed, err := ident.ParseProxyTarget(address)
	if err != nil {
		t.Fatal(err)
	}
	return &parsed
}

// Every question of the tab starts a job that brings all settings of the site.
func TestQuestionsNameWhatElseTheJobChanges(t *testing.T) {
	const all, others = "Changed as well: the server does not have all settings of the panel for this site yet, and this brings them.", "Which ones differ is not said here: it can be the password,"
	const forgotten = "port 26 of this server and 10.0.0.9 port 80."
	const old, sent = "http://127.0.0.1:3000", "http://127.0.0.1:4000"
	php := api.PHPSpec{Version: ident.PHPVersions()[0], Preset: api.PresetGeneral}
	states := map[string]struct {
		change func(p *networkPanel) // of what the server has
		says   []string
		not    string
	}{
		"nothing else": {func(*networkPanel) {}, nil, "Changed as well"},
		"another application": {func(p *networkPanel) { p.applied.Proxy = target(t, old) },
			[]string{all, "Replaced: the application behind the site at " + old + ", which gets the requests at present.", "are passed on to " + sent + "."}, "Forgotten: what the server"},
		"PHP": {func(p *networkPanel) { p.applied.Kind, p.applied.Proxy, p.applied.PHP = api.KindPHP, nil, &php },
			[]string{all, "It becomes Reverse proxy instead of PHP application.", "are passed on to " + sent + "."}, "Replaced:"},
		"disabled":                 {func(p *networkPanel) { p.applied.Enabled = false }, []string{all, "It is enabled: visitors reach it again"}, others},
		"another name":             {func(p *networkPanel) { p.applied.Aliases = []ident.Domain{domain("old.example")} }, []string{all, "No longer its names: old.example. Whoever opens one of them does not get this site any more."}, others},
		"something without a text": {func(p *networkPanel) { p.applied.TLS.Mode = api.TLSSelfSigned }, []string{all, others}, "Replaced:"},
		"more exceptions": {func(p *networkPanel) {
			p.applied.Network = closedExcept([]string{"25", "26"}, "10.0.0.9/32 80")
		}, []string{"Forgotten: what the server still allows, port 2", forgotten}, all},
		"no answer": {func(p *networkPanel) { p.fails[api.OpSiteList] = rpc.Failed("nft is busy", nil) },
			[]string{"Not known: what else this changes. It brings all settings of the site in the panel to the server", "Nft is busy."}, all},
		"no settings in the answer": {func(p *networkPanel) { p.silent = true }, []string{"Not known: what else this changes.", "The agent does not tell what the server has now."}, all},
	}
	forms := map[string][]string{"/allow-port": {"port", "27"}, "/allow-network": {"network", "10.0.0.7"}, "/remove": {"exception", "port 25 of this server"}}
	for form, fields := range forms {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", sent)
		p.set(closedExcept([]string{"25"}))
		was := *p.applied
		for name, state := range states {
			p.agentHas(func() {
				applied := was
				p.applied, p.silent = &applied, false
				delete(p.fails, api.OpSiteList)
				state.change(p)
			})
			res := p.post(p.path+form, append([]string{"version", p.version()}, fields...)...)
			if !res.isQuestion() {
				t.Fatalf("%s, %s: %d %s", form, name, res.StatusCode, res.text())
			}
			wantText(t, form+", "+name, res, state.says...)
			if strings.Contains(res.text(), state.not) {
				t.Errorf("%s, %s: %s", form, name, res.text())
			}
		}
	}
}

// While the first exception waits, or has failed, the server has none, and the tab does not say that there is none.
func TestTheStateOfTheFirstException(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{})
	p.requestNetwork(closedExcept([]string{"25"}))
	const says = "Closed This site reaches the internet, its databases, the websites on this server, and what you allow here: Port 25 of this server not on the server yet Remove"
	for name, page := range map[string]response{"waiting": p.get(p.path), "failed": func() response { p.finish(store.JobFailed, "nft says no"); return p.get(p.path) }()} {
		if wantText(t, name, page, says); strings.Contains(page.text(), "no exceptions. ") {
			t.Errorf("%s: %s", name, page.text())
		}
	}
}

// The forms that allow something are folded, and have come back unfolded with what was typed. Nothing on the page fills them in.
func TestTheFormsThatAllowSomethingAreFolded(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25"}))
	p.agentHas(func() { p.answer.Refused = []api.NetworkNote{noteAt(p.time, "", "3000")} })
	for name, tt := range map[string]struct {
		page response
		open bool
		port string
	}{
		"a page":        {p.get(p.path), false, ""},
		"a mistake":     {p.change(p.get(p.path), p.path+"/allow-port", "port", "x"), true, "x"},
		"nothing typed": {p.change(p.get(p.path), p.path+"/allow-network"), true, ""},
		"an old form":   {p.post(p.path+"/allow-port", "version", "99", "port", "3000"), true, "3000"},
	} {
		found := false
		for n := range tt.page.nodes() {
			if attr(n, "id") == "allow" {
				found = true
				if has(n, "open") != tt.open {
					t.Errorf("%s: unfolded: %t", name, !tt.open)
				}
			}
			if n.Data == "a" && (strings.Contains(attr(n, "href"), "3000") || strings.Contains(attr(n, "href"), "allow") && attr(n, "href") != "#allow") {
				t.Errorf("%s: a link fills in a form: %v", name, n.Attr)
			}
		}
		if got := tt.page.form(p.path + "/allow-port").Get("port"); !found || got != tt.port {
			t.Errorf("%s: %q, want %q", name, got, tt.port)
		}
	}
}

// A question that lacks what it does cannot be confirmed: nothing is asked, and nothing is done.
func TestAQuestionThatCannotBeWrittenIsNotAsked(t *testing.T) {
	p := newNetworkPanel(t)
	done := false
	p.handle("POST /test/question", func(http.ResponseWriter, *http.Request) error { done = true; return nil }, destructive("Do it"),
		prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
			return texts.Lines(texts.Point(texts.Of("sites_network.ask_port_opens")), texts.Point(texts.Of("sites_network.ask_port"))), true, nil // without its values
		}))
	// InEnglish ends a request like this only in tests. In the program it says in place of the line that a text is missing.
	for _, file := range []string{"network.go", "networknotes.go"} {
		if source, err := os.ReadFile(file); err != nil || strings.Contains(string(source), "InEnglish(") {
			t.Errorf("%s writes a part of a question with texts.InEnglish: %v", file, err)
		}
	}
	for _, fields := range [][]string{nil, {codeField, p.code()}} {
		if res := p.post("/test/question", fields...); res.StatusCode != http.StatusInternalServerError || res.shows("confirm") || strings.Contains(res.text(), "What that opens:") || done {
			t.Errorf("%d, done: %t: %s", res.StatusCode, done, res.text())
		}
	}
}

// Programs say it in different words, and the owner looks for those of the page.
func TestThePagesNameWhatIsInTheLog(t *testing.T) {
	const words = `"Connection refused" or "Could not connect to server"`
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25"}))
	wantText(t, "a removal", p.change(p.get(p.path), p.path+"/remove", "exception", "port 25 of this server"), "What needs it gets "+words)
}
