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
	"slices"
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
	applied             *api.SiteSpec   // nil: the server does not have the site
	silent              bool            // the list of all sites lacks it, for example because it is being changed
	onAsking            func(op string) // is called before each answer
	deleting            bool            // so nothing about it can be changed
	byHand              []string        // files that somebody has changed
	uploaded            api.TLSUploaded // the answer about a certificate
	server              api.ServerStatus
	answer              api.SiteNetwork           // without its Network, and without the Ports
	uses                map[string]api.NetworkUse // by port
	silentAboutSettings bool                      // as an agent that does not know them there
	taken               map[string]bool           // the ports of a mail server at which there is somebody else as well
	fails               map[string]error          // by operation
	onTarget            func()                    // is called when somebody asks about a port
	path                string                    // of the tab
}

func newNetworkPanel(t *testing.T, fields ...string) *networkPanel {
	t.Helper()
	p := &networkPanel{panel: sitesPanel(t), fails: map[string]error{}, uses: map[string]api.NetworkUse{}, taken: map[string]bool{}}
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
			state.Deleting, state.ByHand = p.deleting, p.byHand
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
			var query api.NetworkQuery
			if err := json.Unmarshal(req, &query); err != nil || query.Site != name || p.applied == nil {
				return nil, rpc.Failed("there is no such site", err)
			}
			answer := p.answer
			if answer.Network = p.applied.Network; !p.silentAboutSettings {
				answer.Applied = new(*p.applied)
			}
			for _, port := range slices.Concat(answer.Network.Ports, query.Ports) {
				answer.Ports = append(answer.Ports, api.NetworkPort{Port: port, Use: p.uses[port.String()], Offer: ofMail(port.String()) && !p.taken[port.String()]})
			}
			for _, access := range slices.Concat(answer.Network.Networks, query.Networks) {
				answer.Networks = append(answer.Networks, api.NetworkPlace{Network: access, Use: p.uses[access.Text()]})
			}
			return answer, nil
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
	p.set(api.NetworkSpec{}) // as from before new ones were closed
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

// wants gives the site this network in the panel and on the server, for a caller that holds the lock of the agent.
func (p *networkPanel) wants(network api.NetworkSpec) {
	p.t.Helper()
	p.requestNetwork(network)
	p.finish(store.JobSucceeded, "")
	spec := p.site().Spec
	p.applied = &spec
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
	spec := api.NetworkSpec{Closed: true}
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

// The whole way: closed, two exceptions, one of them taken back, and open again. What is not asked for with a code is asked
// for without one, and nothing happens before the answer.
func TestTheNetworkOfASite(t *testing.T) {
	p := newNetworkPanel(t)
	other := p.path[:strings.LastIndex(p.path, "/")]
	page := p.get(p.path)
	for name, res := range map[string]response{"tab": page, "overview": p.get(other + "/server")} {
		if !strings.Contains(res.body, `class="status status-orange"`) {
			t.Errorf("the %s has another colour for an open network: %s", name, res.body)
		}
	}
	wantText(t, "open", page, "Open This site reaches everything on this server and in its private networks. So does whoever breaks into it.", "The site keeps the internet, its databases and the websites on this server. The panel has noted nothing else that the site has used since", "What else can stop working?", "a mail server on this server")
	if strings.Contains(page.text(), "Allow something else") {
		t.Error("an open site is offered exceptions")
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

	res := question("/close")
	wantText(t, "the question", res, "This closes the network of a.example.", "Refused from then on:", "a mail server, SSH, the panel, containers", "Try it afterwards:", "Reached lately and refused from then on: nothing that the panel has noted.")
	step(p.agree(res), "Close the network of a.example", "closed, without exceptions")
	wantText(t, "closed", p.get(p.path), "Closed This site reaches the internet, its databases and the websites on this server. There are no exceptions. Allow something else")

	res = question("/allow-port", "port", " 25 ")
	wantText(t, "the question", res, "This lets a.example reach port 25 of this server, over TCP and UDP.", "whoever it belongs to", "past its password")
	step(p.confirm(res), "Allow port 25 of this server for a.example", "closed, except for port 25 of this server")

	res = question("/allow-network", "network", "10.0.0.5", "network_port", "5432")
	wantText(t, "the question", res, "This lets a.example reach 10.0.0.5 port 5432, over TCP and UDP.", "this server itself")
	step(p.confirm(res), "Allow 10.0.0.5 port 5432 for a.example", "closed, except for port 25 of this server and 10.0.0.5 port 5432")
	wantText(t, "with exceptions", p.get(p.path), "This site reaches the internet, its databases, the websites on this server, and what you allow here: Port 25 of this server Nobody seen there today Remove : Port 25 of this server 10.0.0.5 port 5432 Not known who is there Remove : 10.0.0.5 port 5432 Allow something else")
	p.wantRow(p.site(), "Network", "Closed With 2 exceptions.")

	res = question("/allow-network", "network", "10.1.2.3/16")
	wantText(t, "the question", res, "reach everything at 10.1.0.0/16: each port over TCP and UDP, and ping.", "every server and device from 10.1.0.0 to 10.1.255.255")
	step(p.confirm(res), "Allow 10.1.0.0/16 for a.example", "closed, except for port 25 of this server, 10.0.0.5 port 5432 and 10.1.0.0/16")

	res = p.post(p.path+"/remove", "version", p.version(), "exception", "10.0.0.5 port 5432")
	wantText(t, "the question", res, "a.example will not reach 10.0.0.5 port 5432 any more.", "Still allowed one by one: port 25 of this server and 10.1.0.0/16.")
	step(p.agree(res), "No longer allow 10.0.0.5 port 5432 for a.example", "closed, except for port 25 of this server and 10.1.0.0/16")

	res = question("/open")
	wantText(t, "the question", res, "This opens the network of a.example.", "Forgotten: what you have allowed one by one, port 25 of this server and 10.1.0.0/16.")
	step(p.confirm(res), "Open the network of a.example", "open")
	p.wantRow(p.site(), "Network", "Open")
}

// An exception that another one covers opens nothing, and its removal takes nothing away.
func TestExceptionsThatCoverEachOther(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept(nil, "10.0.0.0/8"))
	wantText(t, "allow", p.change(p.get(p.path), p.path+"/allow-network", "network", "10.0.0.5"), "Changes nothing yet: 10.0.0.0/8 is allowed already and includes it.")
	p.set(closedExcept(nil, "10.0.0.0/8", "10.0.0.5/32 5432"))
	res := p.post(p.path+"/remove", "version", p.version(), "exception", "10.0.0.5 port 5432")
	wantText(t, "remove", res, "That changes nothing now: the site goes on reaching all of it, because 10.0.0.0/8 is allowed as well.")
	if strings.Contains(res.text(), "will not reach") || strings.Contains(res.text(), "Ends:") {
		t.Errorf("it says that something ends: %s", res.text())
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
		"in order":           {func(*networkPanel) {}, "Closed This site reaches", ""},
		"in order, but":      {func(p *networkPanel) { p.answer.Problem = "the unit is <b>gone</b>" }, "Closed The unit is <b>gone</b>. This site reaches", ""},
		"open on the server": {func(p *networkPanel) { p.applied.Network = api.NetworkSpec{} }, "Open This site reaches everything", "On the server: open. In the panel: closed, except for port 25 of this server."},
		"another exception":  {func(p *networkPanel) { p.applied.Network = closedExcept([]string{"26"}) }, "Closed This site reaches the internet, its databases, the websites on this server, and also port 26 of this server. Exceptions: Port 25 of this server Nobody seen there today , not on the server yet Remove : Port 25 of this server Port 26 of this server Nobody seen there today , only on the server, not in the panel Allow something", "On the server: closed, except for port 26 of this server."},
		"the rules are missing": {func(p *networkPanel) {
			p.answer.Rules, p.answer.Problem = api.NetworkRulesMissing, "somebody has removed <b>them</b>"
		}, "Open for now The network should be closed, but the rules for that are missing. Until they are back, this site reaches everything. Somebody has removed <b>them</b>.", ""},
		"not certain": {func(p *networkPanel) {
			p.answer.Rules, p.answer.Problem = api.NetworkRulesUnknown, "somebody has changed them"
		}, "Not certain The network should be closed, but it is not certain that it is. Somebody has changed them.", ""},
		"not looked at":         {func(p *networkPanel) { p.answer.Rules = api.NetworkRulesUnknown }, "Not known The network should be closed, but it is not known whether it is.", ""},
		"no answer":             {func(p *networkPanel) { p.fails[api.OpSiteNetwork] = errors.New("hang up") }, "Not known The panel cannot reach its agent, the service that manages this server. So it is not known what this site reaches right now. Exceptions in the panel: Port 25 of this server Not known who listens there Remove", ""},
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
			if row := p.overviewRow(p.site(), "Network"); row == "" || strings.Contains(row, "exception") != strings.HasPrefix(tt.want, "Closed") {
				t.Errorf("the overview counts exceptions: %s", row)
			}
		})
	}
}

// A change that waits, or has failed, is not what the server has.
func TestTheNetworkWhileAJobWaitsAndAfterItHasFailed(t *testing.T) {
	p := newNetworkPanel(t)
	p.agree(p.change(p.get(p.path), p.path+"/close"))
	page := p.get(p.path)
	wantText(t, "waiting", page, "this job has not ended yet", "Open This site reaches everything")
	wantText(t, "both", page, "On the server: open. In the panel: closed, without exceptions. A job is about to bring the server to the settings of the panel.")
	if len(page.form(p.path+"/open"))+len(page.form(p.path+"/allow-port"))+len(page.form(p.path+"/allow-network")) > 0 {
		t.Errorf("a form that can be used: %s", page.text())
	}
	for _, action := range []string{"/close", "/open", "/allow-port", "/allow-network", "/remove"} {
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
	wantText(t, "failed", page, "this job failed", "Try again", "Open This site reaches everything", "On the server: open. In the panel: closed, without exceptions.")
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
		"a form": p.change(old, p.path+"/allow-port", "port", "3000"), "a question": p.confirm(question), "a question without a code": p.agree(remove), "opening": p.change(old, p.path+"/open"),
		"no version": p.post(p.path + "/close"),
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
		{"/allow-port", "port", "53", "port", "needs none."},
		{"/allow-port", "port", "40000", "port", "Port 40000 of this server is one of those that the system also gives to programs."},
		{"/allow-network", "network", "", "network", "Enter an address or a network"},
		{"/allow-network", "network", "db.example.com", "network", "Invalid address"},
		{"/allow-network", "network", "0.0.0.0/0", "network", "This is every address there is."},
		{"/allow-network", "network", "8.8.8.8", "network", "What is really in the internet, a site reaches without an exception. If this is an address of this server, allow a port of this server instead."},
		{"/allow-network", "network", "64:ff9b::a00:5", "network", "If it is another way to write a private IPv4 address, enter that one."},
		{"/allow-network", "network", "10.0.0.5:5432", "network", "Enter only the address here, 10.0.0.5, and the port 5432 in the next field."},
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
	for port, want := range map[string]string{"x": "Invalid port", "99999": "Invalid port", "53": "without an exception, so this needs none."} {
		res := p.change(p.get(p.path), p.path+"/allow-network", "network", "10.0.0.6", "network_port", port)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt("network_port"), want) {
			t.Errorf("%d %q", res.StatusCode, res.errorAt("network_port"))
		}
	}
	if res := p.change(p.get(p.path), p.path+"/allow-network", "network", "10.0.0.5", "network_port", "5432"); res.errorAt("network") != "10.0.0.5 port 5432 is allowed already." {
		t.Errorf("twice: %q", res.errorAt("network"))
	}
	refused := func(name, action, want string, fields ...string) {
		t.Helper()
		res := p.post(p.path+action, append([]string{"version", p.version()}, fields...)...)
		if res.StatusCode != 409 || !strings.Contains(res.text(), want) {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	refused("close twice", "/close", "close its network already, so nothing was done")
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

	p.set(api.NetworkSpec{})
	refused("open twice", "/open", "reaches everything already, so nothing was done")
	refused("an exception of an open site", "/allow-port", "needs no exception", "port", "3000")
	refused("an exception of an open site", "/allow-network", "needs no exception", "network", "10.0.0.7")
}

// On a server without the rules, closing could only fail and leave the site with a job that did.
func TestAServerThatCannotCloseSaysSoFirst(t *testing.T) {
	p := newNetworkPanel(t)
	old := p.get(p.path)
	p.agentHas(func() { p.server.NetworkProblem = "the kernel has no nf_tables" })
	page := p.get(p.path)
	wantText(t, "the tab", page, "This server cannot close the network of a site at present: the kernel has no nf_tables.")
	if len(page.form(p.path+"/close")) > 0 {
		t.Error("the form can be used")
	}
	// That a closed site does not start is no reason.
	p.agentHas(func() { p.server.NetworkInPlace, p.server.NetworkIdle = true, "other.example" })
	if res := p.change(p.get(p.path), p.path+"/close"); res.StatusCode != 200 || !strings.Contains(res.text(), "This closes the network of a.example.") {
		t.Errorf("with the rules in place: %d %s", res.StatusCode, res.text())
	}
	p.agentHas(func() { p.server.NetworkInPlace, p.server.NetworkIdle = false, "" })
	jobs := p.jobs()
	if res := p.change(old, p.path+"/close"); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

func TestTheNetworkOfAMissingSite(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentHas(func() { p.applied = nil })
	page := p.get(p.path)
	wantText(t, "the tab", page, "The server does not have this site any more")
	if len(page.form(p.path+"/close")) > 0 {
		t.Error("the form can be used")
	}
	jobs := p.jobs()
	if res := p.post(p.path+"/close", "version", p.version()); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

func TestTheNetworkOfAProxySite(t *testing.T) {
	for target, own := range map[string]bool{"http://127.0.0.1:3000": true, "http://localhost:3000": true, "https://[2001:db8::7]:8443": true, "https://app.example.net": false, "http://[64:ff9b::a00:5]:80": false} {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", target)
		waiting := p.panel.get(p.path).text() // before the list is there
		if strings.Contains(waiting, "The site keeps the internet, its databases, the websites on this server and the application behind the site.") != own {
			t.Errorf("%s: while the form loads, it says that the site keeps its application: %t: %s", target, !own, waiting)
		}
		question := p.change(p.get(p.path), p.path+"/close")
		p.agree(question)
		p.done()
		page := p.get(p.path)
		application := p.site().Spec.Proxy.String()
		if strings.Contains(question.text(), "the application behind the site at "+target) != own || strings.Contains(page.text(), "the websites on this server and the application behind the site.") != own {
			t.Errorf("%s: it says that it reaches its application: %t: %s\n%s", target, !own, question.text(), page.text())
		}
		wantText(t, target, question, "Not restricted: the application behind the site, at "+application+". It is no part of the site, and nothing here restricts it.")
		wantText(t, target, page, "The application behind the site, at "+application+", is not restricted. This is only about SSH sessions and cron jobs of the site.")
		if n := strings.Count(page.text(), "is not restricted."); n != 1 {
			t.Errorf("%s: it is said %d times: %s", target, n, page.text())
		}
	}
}

// open says that the panel wants a site open, and what the server has.
func (p *networkPanel) openedElsewhere(server api.NetworkSpec) {
	p.set(api.NetworkSpec{})
	p.agentHas(func() { p.applied.Network = server })
}

// Its rules come after its record. As long as nobody has seen them, a site can still be closed.
func TestAnOpeningThatHasFailedIsNotOpenYet(t *testing.T) {
	p := newNetworkPanel(t)
	without := func(rules, problem string) {
		p.agentHas(func() { p.answer.Rules, p.answer.Problem = rules, problem })
	}
	without(api.NetworkRulesUnknown, "nft says no")
	wantText(t, "a server without rules", p.get(p.path), "Open This site reaches everything")
	site := sitePath(p.site())
	p.post(site+"/apply", "version", p.version())
	p.finish(store.JobFailed, "PHP does not start")
	wantText(t, "nothing about its network has failed", p.get(p.path), "Open This site reaches everything")
	without(api.NetworkRulesLoaded, "")
	p.set(api.NetworkSpec{Closed: true})
	p.confirm(p.change(p.get(p.path), p.path+"/open"))
	p.finish(store.JobFailed, "it may still be closed")
	p.agentHas(func() { p.applied.Network = api.NetworkSpec{}; p.server.NetworkProblem = "nft says no" })
	without(api.NetworkRulesUnknown, "the rules do not have the settings of this site yet")
	wantText(t, "the rules are the old ones", p.get(p.path), "Not certain The network should be open, but it may still be closed. The rules do not have the settings of this site yet.")
	if row := p.overviewRow(p.site(), "Network"); !strings.HasPrefix(row, "Not certain") {
		t.Error(row)
	}
	p.post(site+"/apply", "version", p.version())
	p.finish(store.JobFailed, "PHP does not start")
	wantText(t, "another job has failed since", p.get(p.path), "Not certain")
	p.agentHas(func() { p.server = api.ServerStatus{} })
	p.set(api.NetworkSpec{})
	for name, want := range map[string]string{"a.example": "Not certain", "b.example, a.example": "Not certain", "b.example, xa.example": "Open", "a.example.org": "Open"} {
		p.agentHas(func() {
			p.server = api.ServerStatus{NetworkClosed: true, NetworkProblem: "nft says no. These open sites may still be refused what a closed one is refused: " + name}
		})
		if row := p.overviewRow(p.site(), "Network"); !strings.HasPrefix(row, want) {
			t.Errorf("the agent names %s: %s", name, row)
		}
	}
	without(api.NetworkRulesLoaded, "")
	wantText(t, "repaired", p.get(p.path), "Open This site reaches everything")
	without(api.NetworkRulesMissing, "")
	wantText(t, "nothing refuses anything", p.get(p.path), "Open This site reaches everything")
}

// What a question says about an exception is what changes, and not what was asked for.
func TestWhatASiteReachesWithoutAnException(t *testing.T) {
	const nothing, ends = "That changes nothing now: the site goes on reaching ", "Ends: each connection there"
	for _, tt := range []struct{ proxy, exception, remove, allow string }{
		{"", "3306", "except for what needs no exception. Goes on without an exception: its own databases, over TCP at 127.0.0.1. Ends:", "Not needed for: its own databases, over TCP at 127.0.0.1. The site reaches that without an exception. What is new: the other addresses of this server at this port, and UDP."},
		{"", "53", nothing + "name servers.", ""},
		{"", "443", "Goes on without an exception: the websites on this server, over TCP.", "Not needed for: the websites on this server, over TCP. The site reaches that without an exception. What is new: UDP at this port, which HTTP/3 uses."},
		{"", "80", "Goes on without an exception: the websites on this server, over TCP.", "What is new: UDP at this port."},
		{"", "3000", ends, ""},
		{"http://127.0.0.1:3000", "3000", "Goes on without an exception: the application behind the site, over TCP at http://127.0.0.1:3000.", "Not needed for: the application behind the site, over TCP at http://127.0.0.1:3000. The site reaches that without an exception. What is new: the other addresses of this server at this port, and UDP."},
		{"http://127.0.0.1:3000", "3001", ends, ""},
		{"http://10.0.0.5:8080", "10.0.0.5/32 8080", "Goes on without an exception: the application behind the site, over TCP at http://10.0.0.5:8080.", "What is new: UDP at this port."},
		{"http://10.0.0.5:8080", "8080", ends, ""},
		{"", "10.0.0.5/32 53", nothing + "name servers.", ""},
		{"", "10.0.0.0/8", "Goes on without an exception: name servers at port 53.", "Not needed for: name servers at port 53. The site reaches that without an exception. What is new: everything else there."},
		{"http://10.0.0.5:8080", "10.0.0.0/8 8080", "the application behind the site, over TCP at http://10.0.0.5:8080.", "What is new: UDP at this port, and the other addresses in this network."},
		{"", "100.64.0.0/10", "", "Stays closed as well: 100.100.100.200, because clouds hand out the secrets of a server there."},
	} {
		fields := []string{"kind", "static"}
		if tt.proxy != "" {
			fields = []string{"kind", "proxy", "proxy", tt.proxy}
		}
		p := newNetworkPanel(t, fields...)
		var spec api.NetworkSpec
		action, what := "/allow-port", []string{"port", tt.exception}
		if strings.Contains(tt.exception, "/") {
			spec = closedExcept(nil, tt.exception)
			access := spec.Networks[0]
			if action, what = "/allow-network", []string{"network", access.Network.String()}; access.Port != nil {
				what = append(what, "network_port", access.Port.String())
			}
		} else {
			spec = closedExcept([]string{tt.exception})
		}
		p.set(api.NetworkSpec{Closed: true})
		question := p.change(p.get(p.path), p.path+action, what...)
		wantText(t, tt.exception, question, tt.allow)
		if tt.allow == "" && strings.Contains(question.text(), "Not needed for") {
			t.Errorf("%s: %s", tt.exception, question.text())
		}
		if action == "/allow-network" && question.isQuestion() {
			wantText(t, tt.exception, question, "Containers on this server: ")
		}
		p.set(spec)
		removal := p.change(p.get(p.path), p.path+"/remove")
		wantText(t, tt.exception, removal, tt.remove)
		if strings.Contains(removal.text(), nothing) == strings.Contains(removal.text(), "will not reach") {
			t.Errorf("%s: %s", tt.exception, removal.text())
		}
	}
}

// The settings of the panel can be looser than what the server has. Whatever sends them asks for a code then, and says what
// it opens.
func TestNothingOpensANetworkWithoutACode(t *testing.T) {
	const closedNow = "On the server, the network of the site is closed, except for port 25 of this server. This opens it"
	p := newNetworkPanel(t, "kind", "php")
	site := sitePath(p.site())
	forms := map[string][]string{"/apply": {"version", ""}, "/php": nil, "/settings": nil, "/access": nil, "/tls/mode": {"mode", api.TLSSelfSigned}}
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
		p.openedElsewhere(closedExcept([]string{"25"}))
		jobs := p.jobs()
		question := send(action)
		wantText(t, action, question, closedNow, "enter a new code")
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
		wantText(t, action, question, "The server refuses the site now what the settings of the panel allow: port 26 of this server. This allows it")
		p.confirm(question)
		p.done()

		// Everything else is as before.
		for name, change := range map[string]func(){
			"the same": func() {}, "looser on the server": func() { p.applied.Network = api.NetworkSpec{} },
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
			"open, no answer":        {api.NetworkSpec{}, errors.New("hang up"), "The panel cannot reach its agent, the service that manages this server. So it is not known whether the network of the site is closed on the server. If it is, this opens it"},
			"open, in no list":       {api.NetworkSpec{}, nil, "The agent cannot tell at present what the server has for this site. So it is not known whether the network of the site is closed on the server."},
			"exceptions, no answer":  {closedExcept([]string{"25"}, "10.0.0.5/32"), errors.New("hang up"), "So it is not known whether the server refuses the site what the settings of the panel allow: port 25 of this server and 10.0.0.5. If it does, this allows it"},
			"closed, and no answer":  {api.NetworkSpec{Closed: true}, errors.New("hang up"), ""},
			"closed, and in no list": {api.NetworkSpec{Closed: true}, nil, ""},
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
	p.openedElsewhere(api.NetworkSpec{Closed: true})
	jobs := p.jobs()
	for action, fields := range map[string][]string{"/access/password": {"user", "bob", "password", "long enough"}, "/tls/upload": {"certificate", "x", "key", "x"}} {
		res := p.post(site+action, append([]string{"version", p.version(), codeField, p.code()}, fields...)...)
		if res.StatusCode != 409 || !strings.Contains(res.text(), "Nothing was done") || p.jobs() != jobs {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
	}
	p.agentHas(func() { p.fails[api.OpSiteList] = errors.New("hang up") })
	if res := p.post(site+"/access/password", "version", p.version(), codeField, p.code(), "user", "bob", "password", "long enough"); res.StatusCode != 409 || !strings.Contains(res.text(), "So it is not known whether the network of the site is closed on the server") {
		t.Errorf("a password without an answer: %d %s", res.StatusCode, res.text())
	}
	p.agentHas(func() { delete(p.fails, api.OpSiteList) })
	p.confirm(send("/apply"))
	p.done()
	p.post(site+"/access/password", "version", p.version(), codeField, p.code(), "user", "bob", "password", "long enough")
	if p.site().Spec.Access.BasicAuth != nil {
		p.done()
		p.agentHas(func() { p.applied.Network = closedExcept([]string{"25"}) })
		wantText(t, "the password", p.post(site+"/access/password/delete", "version", p.version()), closedNow)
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
	p.agentHas(func() { p.applied.Network = api.NetworkSpec{Closed: true} })
	before = p.jobs()
	if res := p.agree(question); res.StatusCode != 409 || !strings.Contains(res.text(), "has changed since you have read it") || !strings.Contains(res.text(), "enter a new code") || p.jobs() != before {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}

	p.openedElsewhere(closedExcept([]string{"25"}))
	wantText(t, "close", p.change(p.get(p.path), p.path+"/close"), "Forgotten: what the server still allows, port 25 of this server.")
	if res := p.post(p.path+"/close", "version", p.version(), "keep", "587"); !res.isQuestion() || !strings.Contains(res.text(), "At the same time: The server refuses the site now what the settings of the panel allow: port 587 of this server.") || !strings.Contains(res.text(), "enter a new code") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// The target of a proxy is an address that a closed site reaches, as with an exception.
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
		{"http://127.0.0.1:80", "http://127.0.0.1:3000", api.NetworkSpec{}, no}, // every closed site reaches that
		{"https://app.example.net", "http://127.0.0.1:3000", api.NetworkSpec{}, no},
		{"http://127.0.0.1:6379", "http://127.0.0.1:3000", closedExcept([]string{"6379"}), no},
		{"http://10.0.0.5:80", "http://127.0.0.1:3000", closedExcept(nil, "10.0.0.0/8"), ifHere}, // no network opens this server
		{"http://10.0.0.5:80", "http://127.0.0.1:3000", closedExcept([]string{"80"}, "10.0.0.0/8"), no},
	} {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", tt.here)
		network := tt.allowed
		network.Closed = true
		p.set(network)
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

		p.set(api.NetworkSpec{})
		p.agentHas(func() { p.applied.Network, p.applied.Proxy = api.NetworkSpec{Closed: true}, &there })
		question := p.change(p.get(p.path), p.path+"/close")
		wantText(t, tt.here, question, "This closes the network", "At the same time:", application, "enter a new code")
		if res := p.confirm(question); res.StatusCode != 303 || !p.site().Spec.Network.Closed {
			t.Errorf("%d %s", res.StatusCode, res.text())
		}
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
	for name, fields := range map[string][]string{"/apply": nil, "/php": {}, "/tls/mode": {"mode", api.TLSSelfSigned}} {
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
			p.applied.Network = api.NetworkSpec{Closed: true}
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
				if asked++; asked == 2 {
					p.applied.Network = api.NetworkSpec{Closed: true}
				}
			}
		}
	})
	jobs := p.jobs()
	if res := p.agree(question); res.StatusCode != 409 || !strings.Contains(res.text(), texts.InEnglish(networkChanged)) || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// A creation that has failed can be tried again without a code if its network is closed. An open one takes a code, also from
// before there was a choice: nobody has read then that the site is open.
func TestACreationThatIsTriedAgain(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "a.example", "kind", "static")
	p.finish(store.JobFailed, "nginx rejected it")
	site := sitePath(p.site())
	states := map[string]string{ // what the server has of it, and what the question says about an open one
		"gone": "The server does not have this site yet, and this creates it with an open network", api.SiteIncomplete: "The server does not have this site yet",
		api.SiteUnknown: "The agent cannot tell at present", api.SiteCutOff: "The agent cannot tell at present",
	}
	for _, open := range []bool{false, true} {
		if open {
			p.requestNetwork(api.NetworkSpec{})
			p.finish(store.JobFailed, "nginx rejected it")
		}
		for state, says := range states {
			p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
				switch op {
				case api.OpSiteCheck:
					if state == "gone" {
						return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
					}
					return api.SiteCheck{Sites: []api.CheckedSite{{Domain: domain("a.example"), State: state}}}, nil
				case api.OpSiteList:
					return api.SiteList{Sites: []api.SiteRecord{}, Unsettled: []ident.Domain{domain("a.example")}}, nil
				}
				return nil, nil
			})
			for _, form := range []string{"/apply", "/settings"} {
				if form == "/settings" && state != "gone" {
					continue // the agent says too little for this page
				}
				res := p.change(p.get(map[string]string{"/apply": site, "/settings": site + "/settings"}[form]), site+form)
				if res.isQuestion() != open || open && !strings.Contains(res.text(), says) {
					t.Errorf("%s, %s, open %t: %d %s", state, form, open, res.StatusCode, res.text())
				}
				if !open {
					p.finish(store.JobFailed, "nginx rejected it")
				}
			}
		}
	}
	// To close it first takes no code, and then neither does the rest.
	p.hasNoSites()
	if res := p.agree(p.change(p.get(site+"/network"), site+"/network/close")); res.StatusCode != 303 || !p.site().Spec.Network.Closed {
		t.Errorf("closing it: %d %s", res.StatusCode, res.text())
	}
}

// What somebody has entered is never gone without a word, also if there is no form for it any more.
func TestWhatWasEnteredIsShownWithoutAForm(t *testing.T) {
	var many []string
	for i := range api.MaxNetworkExceptions {
		many = append(many, fmt.Sprint(1000+i))
	}
	for name, now := range map[string]api.NetworkSpec{"opened": {}, "full": closedExcept(many)} {
		p := newNetworkPanel(t)
		p.set(api.NetworkSpec{Closed: true})
		old := p.get(p.path)
		question := p.change(old, p.path+"/allow-port", "port", "3000")
		p.set(now)
		for what, res := range map[string]response{
			"You have entered: port 3000 of this server. It was not saved":   p.confirm(question),
			"You have entered: 10.0.0.5, only port 80. It was not saved":     p.change(old, p.path+"/allow-network", "network", "10.0.0.5", "network_port", "80"),
			"You have entered: 10.0.0.5 <b>x. It was not saved":              p.post(p.path+"/allow-network", "version", p.version(), "network", "10.0.0.5\n <b>x"),
			"You have entered: only port 80, without an address.":            p.post(p.path+"/allow-network", "version", p.version(), "network_port", "80"),
			"You have entered: port " + strings.Repeat("9", 100) + " ... of": p.post(p.path+"/allow-port", "version", p.version(), "port", strings.Repeat("9", 5000)),
		} {
			wantText(t, name, res, what)
			if res.StatusCode != 409 || strings.Contains(res.body, "<b>x") {
				t.Errorf("%s, %s: %d", name, what, res.StatusCode)
			}
		}
		if page := p.get(p.path); strings.Contains(page.text(), "You have entered") {
			t.Errorf("%s: nobody has entered anything", name)
		}
	}
	// Where there is a form, it has what was entered, and nothing is said twice.
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{Closed: true})
	if res := p.post(p.path+"/allow-port", "version", "99", "port", "3000"); res.form(p.path+"/allow-port").Get("port") != "3000" || strings.Contains(res.text(), "You have entered") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// Somebody else is a moment earlier, after everything was looked at.
func TestTwoChangesOfANetworkAtTheSameMoment(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{Closed: true})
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

// Of 168.63.129.16, a closed site only reaches the name server, although it is an address of the internet.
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
	p.set(api.NetworkSpec{Closed: true})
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

	// An open network: what is allowed too is so by the settings that the closing sends.
	p.agentHas(func() {
		p.applied.Network, p.applied.Enabled = api.NetworkSpec{}, true
		ours := noteAt(p.time, "", "3000", api.NetworkUse{})
		ours.Allowed = true
		p.answer.Reached.Here = []api.NetworkNote{ours, noteAt(p.time, "", "4000", api.NetworkUse{})}
	})
	p.request(func(spec *api.SiteSpec) { spec.Network = api.NetworkSpec{} })
	p.finish(store.JobFailed, "nginx says no")
	page := p.get(p.path)
	wantText(t, "open", page, "This site reaches everything", "The site keeps the internet, its databases, the websites on this server and the application behind the site. Since 13 Dec 2026, 10:01 UTC , the site has also used this, which stops: The list also has what an intruder tries. What the site needs, you can allow later. Port 3000 of this server Nobody seen there today Port 4000 of this server Nobody seen there today Of this, a closed network allows only the application behind the site, at "+wanted+" over TCP.", "The application behind the site, at "+wanted+", is not restricted.")
	wantText(t, "closing", p.change(page, p.path+"/close"), "name servers, and the application behind the site at "+wanted+".", "Reached lately and refused from then on: port 3000 of this server. Of port 4000 of this server, a closed network allows only", "Replaced: the application behind the site at "+old+",")

	// While the network is about to be opened, nothing advises to close it first.
	p.agentHas(func() {
		p.applied.Network.Closed = true
		p.answer.Refused.Here = []api.NetworkNote{noteAt(p.time, "", "5000", api.NetworkUse{})}
	})
	p.request(func(*api.SiteSpec) {})
	page = p.get(p.path)
	wantText(t, "an opening waits", page, "While its network was open, the site has also used this: The list also has what an intruder tries. What the site needs, you can allow later. Port", "Refused lately", "Port 5000 of this server Nobody seen there today , first on")
	if strings.Contains(page.text(), "which stops") || strings.Contains(page.text(), "allow above") {
		t.Errorf("an opening waits: %s", page.text())
	}
}

// The agent makes one note of all addresses of this server, and the rules open the application at just one of them.
func TestThePortOfTheApplicationAtOtherAddresses(t *testing.T) {
	const there = "http://127.0.0.1:3000"
	const inShort = "Of this, a closed network allows only the application behind the site, at " + there + " over TCP."
	const only = "a closed network allows only the application behind the site at " + there + ", over TCP. What was reached at another address of this server, or over UDP, is refused, and the notes do not tell these apart."
	p := newNetworkPanel(t, "kind", "proxy", "proxy", there)
	reached := func(allowed bool, protocols ...string) {
		note := noteAt(p.time, "", "3000", api.NetworkUse{})
		note.Allowed, note.Protocols = allowed, protocols
		p.agentHas(func() { p.answer.Reached.Here = []api.NetworkNote{note} })
	}
	for name, tt := range map[string]struct {
		allowed             bool
		protocols           []string
		tab, question, none string
	}{
		"only there":           {true, []string{"tcp"}, "The panel has noted nothing else that the site has used", "refused from then on: nothing that the panel has noted.", "allows only"},
		"also elsewhere":       {false, []string{"tcp"}, inShort, "refused from then on: nothing of which that is certain. Of port 3000 of this server, " + only, "noted nothing else"},
		"also over UDP":        {false, []string{"tcp", "udp"}, inShort, "Of port 3000 of this server, " + only, "noted nothing else"},
		"only over UDP":        {false, []string{"udp"}, "Port 3000 of this server Nobody seen there today , only over UDP", "refused from then on: port 3000 of this server.", "allows only"},
		"an address elsewhere": {false, []string{"tcp"}, "10.0.0.7 port 3000", "refused from then on: 10.0.0.7 port 3000.", "allows only"},
	} {
		reached(tt.allowed, tt.protocols...)
		if name == "an address elsewhere" {
			p.agentHas(func() {
				p.answer.Reached.Here, p.answer.Reached.Away = nil, []api.NetworkNote{noteAt(p.time, "10.0.0.7", "3000", api.NetworkUse{})}
			})
		}
		page, question := p.get(p.path), p.post(p.path+"/close", "version", p.version())
		wantText(t, name, page, tt.tab)
		wantText(t, name, question, tt.question)
		if strings.Contains(page.text(), tt.none) || strings.Contains(question.text(), tt.none) {
			t.Errorf("%s: %s\n%s", name, page.text(), question.text())
		}
		p.agentHas(func() { p.answer.Reached = api.NetworkNotes{} })
	}
	// What a closed site was refused there.
	p.set(api.NetworkSpec{Closed: true})
	p.agentHas(func() { p.answer.Refused.Here = []api.NetworkNote{noteAt(p.time, "", "3000", api.NetworkUse{})} })
	wantText(t, "refused", p.get(p.path), "Nobody seen there today , first on 23 Dec 2026, 10:01 UTC "+inShort)
}

// The number of the port alone says nothing about the server at which the application is.
func TestAnApplicationIsOnlyCertainlyHereAtALoopbackAddress(t *testing.T) {
	const part, unless = "a closed network allows only the application behind the site at ", "a closed network allows nothing, unless "
	const shortPart, shortUnless = "Of this, a closed network allows only the application behind the site, at ", "A closed network allows nothing of this, unless "
	const port3000 = "Reached lately and refused from then on: port 3000 of this server."
	for _, tt := range []struct {
		target   string
		says     string // of port 3000 of this server
		lost     bool
		withPort string // what an exception for this port does not add, see withoutPort
	}{
		{"http://127.0.0.1:3000", part + "http://127.0.0.1:3000, over TCP.", false, "the application behind the site, over TCP at http://127.0.0.1:3000"},
		{"http://[::1]:3000", part + "http://[::1]:3000, over TCP.", false, "the application behind the site, over TCP at http://[::1]:3000"},
		{"http://localhost:3000", part + "http://localhost:3000, over TCP.", false, "the application behind the site, over TCP at http://localhost:3000"},
		{"http://0.0.0.0:3000", part + "http://0.0.0.0:3000, over TCP.", false, "the application behind the site, over TCP at http://0.0.0.0:3000"},
		{"http://10.0.0.5:3000", unless + "10.0.0.5 is this server itself: then it allows the application behind the site there, over TCP.", true, ""}, // in a private network, its own or not
		{"http://203.0.113.7:3000", unless + "203.0.113.7 is this server itself: then", true, ""},
		{"http://app.example.net:3000", "", true, ""}, // no rule is made for a name
		{"http://127.0.0.1:4000", "", true, ""},
	} {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", tt.target)
		p.agentHas(func() { p.answer.Reached.Here = []api.NetworkNote{noteAt(p.time, "", "3000", api.NetworkUse{})} })
		page, question := p.get(p.path).text(), p.post(p.path+"/close", "version", p.version()).text()
		if strings.Contains(question, port3000) != tt.lost {
			t.Errorf("%s: it is lost: %t. %s", tt.target, !tt.lost, question)
		}
		if !strings.Contains(question, tt.says) || tt.says == "" && (strings.Contains(question, part) || strings.Contains(question, unless)) {
			t.Errorf("%s: it does not say %q: %s", tt.target, tt.says, question)
		}
		if strings.Contains(page, shortPart+tt.target+" over TCP.") != strings.HasPrefix(tt.says, part) || strings.Contains(page, shortUnless) != strings.HasPrefix(tt.says, unless) {
			t.Errorf("%s: %s", tt.target, page)
		}

		// The agent knows its addresses.
		p.agentHas(func() { p.answer.Reached.Here[0].Allowed = true })
		if page := p.get(p.path).text(); strings.Contains(page, "Port 3000") || strings.Contains(page, shortUnless) {
			t.Errorf("%s, allowed: %s", tt.target, page)
		}
		if stays, _ := withoutPort(p.site().Spec, port("3000")); (stays == nil) != (tt.withPort == "") || stays != nil && texts.InEnglish(stays) != tt.withPort {
			t.Errorf("%s: without an exception stays %v, want %q", tt.target, stays, tt.withPort)
		}
	}
}

// A deletion brings no settings.
func TestADeletionBringsNoSettings(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{Closed: true})
	p.agentHas(func() { p.applied.Network = api.NetworkSpec{} })
	p.post(sitePath(p.site())+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
	if job := p.site().Job; job.Op != api.OpSiteDelete || job.Status != store.JobQueued {
		t.Fatalf("%+v", job)
	}
	page, line := p.get(p.path), p.get(p.path+"/line")
	wantText(t, "both", page, "On the server: open. In the panel: closed, without exceptions. Open This site reaches everything")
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
		"no answer": {func(p *networkPanel) { p.fails[api.OpSiteNetwork] = rpc.Failed("nft is busy", nil) },
			[]string{"Not known: what else this changes. It brings all settings of the site in the panel to the server", "Nft is busy."}, all},
		"no settings in the answer": {func(p *networkPanel) { p.silentAboutSettings = true }, []string{"Not known: what else this changes.", "The agent does not tell what the server has now."}, all},
	}
	forms := map[string][]string{"/close": nil, "/open": nil, "/allow-port": {"port", "27"}, "/allow-network": {"network", "10.0.0.7"}, "/remove": {"exception", "port 25 of this server"}}
	for form, fields := range forms {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", sent)
		if form != "/close" {
			p.set(closedExcept([]string{"25"}))
		}
		was := *p.applied
		for name, state := range states {
			p.agentHas(func() {
				applied := was
				p.applied, p.silentAboutSettings = &applied, false
				delete(p.fails, api.OpSiteNetwork)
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

	// The network itself can be open still, after a closing that has failed.
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25"}))
	p.agentHas(func() { p.applied.Network = api.NetworkSpec{} })
	wantText(t, "still open", p.post(p.path+"/remove", "version", p.version(), "exception", "port 25 of this server"), "Closed as well: the network of the site, which is still open on the server.")
}

// While the first exception waits, or has failed, the server has none, and the tab does not say that there is none at all.
func TestTheStateOfTheFirstException(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{Closed: true})
	p.requestNetwork(closedExcept([]string{"25"}))
	const says = "Closed This site reaches the internet, its databases and the websites on this server. The server does not have these exceptions yet: Port 25 of this server Nobody seen there today , not on the server yet Remove"
	for name, page := range map[string]response{"waiting": p.get(p.path), "failed": func() response { p.finish(store.JobFailed, "nft says no"); return p.get(p.path) }()} {
		if wantText(t, name, page, says); strings.Contains(page.text(), "no exceptions. ") {
			t.Errorf("%s: %s", name, page.text())
		}
	}
	proxy := newNetworkPanel(t, "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	proxy.set(api.NetworkSpec{Closed: true})
	proxy.requestNetwork(closedExcept([]string{"25"}))
	wantText(t, "a proxy site", proxy.get(proxy.path), "Closed This site reaches the internet, its databases, the websites on this server and the application behind the site. The server does not have these exceptions yet: Port 25")
	p.openedElsewhere(api.NetworkSpec{Closed: true})
	wantText(t, "open in the panel", p.get(p.path), "the websites on this server. There are no exceptions. Close the network")
}

// The forms that allow something are folded, and have come back unfolded with what was typed. Nothing on the page fills them in.
func TestTheFormsThatAllowSomethingAreFolded(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"25"}))
	p.agentHas(func() { p.answer.Refused.Here = []api.NetworkNote{noteAt(p.time, "", "3000", api.NetworkUse{})} })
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
			return texts.Lines(texts.Point(texts.Of("sites_network.ask_open_here")), texts.Point(texts.Of("sites_network.ask_port"))), true, nil // without its values
		}))
	// InEnglish ends a request like this only in tests. In the program it says in place of the line that a text is missing.
	for _, file := range []string{"network.go", "networknotes.go"} {
		if source, err := os.ReadFile(file); err != nil || strings.Contains(string(source), "InEnglish(") {
			t.Errorf("%s writes a part of a question with texts.InEnglish: %v", file, err)
		}
	}
	for _, fields := range [][]string{nil, {codeField, p.code()}} {
		if res := p.post("/test/question", fields...); res.StatusCode != http.StatusInternalServerError || res.shows("confirm") || strings.Contains(res.text(), "On this server:") || done {
			t.Errorf("%d, done: %t: %s", res.StatusCode, done, res.text())
		}
	}
}

// Programs say it in different words, and the owner looks for those of the page.
func TestThePagesNameWhatIsInTheLog(t *testing.T) {
	const words = `"Connection refused" or "Could not connect to server"`
	p := newNetworkPanel(t)
	wantText(t, "the closing", p.change(p.get(p.path), p.path+"/close"), "its log most likely has "+words)
	p.set(api.NetworkSpec{Closed: true})
	p.set(closedExcept([]string{"25"}))
	wantText(t, "a removal", p.change(p.get(p.path), p.path+"/remove", "exception", "port 25 of this server"), "What needs it gets "+words)
}
