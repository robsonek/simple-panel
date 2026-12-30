package web

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// newSitePanel is a panel for which a test says how the rules are, and what the server has of the site b.example.
type newSitePanel struct {
	*panel
	server    api.ServerStatus
	serverErr error
	state     api.SiteState
	stateErr  error
	record    *api.SiteSpec
	onServer  func() // is called when somebody asks about the rules, and can change what they are

	saying sync.Mutex // for all of these: a question of the page before can still wait for its answer
}

// now changes what the agent says from now on.
func (p *newSitePanel) now(change func()) {
	p.saying.Lock()
	defer p.saying.Unlock()
	change()
}

func newSites(t *testing.T) *newSitePanel {
	t.Helper()
	p := &newSitePanel{panel: sitesPanel(t)}
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		switch op {
		case api.OpServerStatus, api.OpSiteStatus, api.OpSiteList:
			p.saying.Lock()
			defer p.saying.Unlock()
		}
		switch op {
		case api.OpServerStatus:
			if p.onServer != nil {
				p.onServer()
			}
			return p.server, p.serverErr
		case api.OpSiteStatus:
			return p.state, p.stateErr
		case api.OpSiteList:
			list := api.SiteList{Sites: []api.SiteRecord{}}
			if p.record != nil {
				list.Sites = append(list.Sites, api.SiteRecord{Spec: *p.record})
			}
			return list, nil
		}
		return before(op, req, progress)
	})
	return p
}

const opensNew = "So a new site is open: it reaches everything on this server"

func TestTheFormForANewSiteSaysWhatItReaches(t *testing.T) {
	const closed = "Its network is closed: it reaches the internet, its databases and the websites on this server"
	p := newSites(t)
	for name, tt := range map[string]struct {
		server api.ServerStatus
		err    error
		open   bool
	}{
		"in order":                 {},
		"nobody has looked":        {server: api.ServerStatus{NetworkUnknown: true}},
		"no answer":                {err: errors.New("hang up")},
		"another does not start":   {server: api.ServerStatus{NetworkProblem: "these do not start: a.example", NetworkInPlace: true, NetworkIdle: "other.example"}},
		"something is not known":   {server: api.ServerStatus{NetworkProblem: "it cannot be told whether closed sites need the rules", NetworkInPlace: true}},
		"the rules cannot be made": {server: api.ServerStatus{NetworkProblem: "the kernel has no nf_tables"}, open: true},
	} {
		p.now(func() { p.server, p.serverErr = tt.server, tt.err })
		// Also after a mistake in the form.
		for _, page := range []response{p.get("/sites/new"), p.createSite("domain", "!")} {
			if text := page.text(); strings.Contains(text, closed) == tt.open || strings.Contains(text, opensNew) != tt.open {
				t.Errorf("%s: %s", name, text)
			}
			if tt.open != strings.Contains(page.text(), "wait a moment after a repair and load this page again") {
				t.Errorf("%s: whoever has just repaired it: %s", name, page.text())
			}
			if tt.open { // before anything can be typed
				if text := page.text(); strings.Index(text, "the kernel has no nf_tables") > strings.Index(text, "Names Domain") {
					t.Errorf("%s comes late: %s", name, text)
				}
			}
		}
	}
}

// Without rules a site can only be open, and never without a code that somebody has given for that.
func TestANewSiteIsOnlyOpenWithACode(t *testing.T) {
	broken := api.ServerStatus{NetworkProblem: "the kernel has no nf_tables"}
	p := newSites(t)
	p.now(func() { p.server = broken })
	question := p.createSite("domain", "b.example", "kind", "static")
	wantText(t, "the question", question, "the kernel has no nf_tables. To find out more", "So the network of b.example is open: the site, and whoever breaks into it, reaches everything", "past their passwords")
	if !question.inputs().Has(codeField) || p.jobs() != 0 {
		t.Fatalf("no code is asked for: %s", question.text())
	}
	if res := p.confirm(question); res.StatusCode != 303 || p.site().Spec.Network.Closed {
		t.Errorf("%d, %+v", res.StatusCode, p.site().Spec.Network)
	}

	// The rules are repaired before the code is given: it says nothing any more, and the site is closed.
	p = newSites(t)
	p.now(func() { p.server = broken })
	question = p.createSite("domain", "b.example", "kind", "static")
	p.now(func() { p.server = api.ServerStatus{} })
	if res := p.confirm(question); res.StatusCode != 303 || !p.site().Spec.Network.Closed {
		t.Errorf("repaired meanwhile: %d, %+v", res.StatusCode, p.site().Spec.Network)
	}

	// They break after the look of the question, within the same request.
	for asked := range 5 {
		p = newSites(t)
		n := 0
		form := p.get("/sites/new").form("/sites")
		p.now(func() {
			p.onServer = func() {
				if n++; n > asked {
					p.server = broken
				}
			}
		})
		form.Set("domain", "b.example")
		form.Set("kind", "static")
		if res := p.submit("/sites", form); !res.isQuestion() && !p.site().Spec.Network.Closed {
			t.Errorf("broken after %d answers: %d, and the site is open without a code", asked, res.StatusCode)
		}
	}
}

// A site that the server has keeps what it reaches, and the question says so.
func TestATakeoverKeepsTheNetwork(t *testing.T) {
	const unknown, opens = "It is not known what it reaches in the network now. Its network is closed then", "at present: no nft. To find out more, run on the server: sudo systemctl status simple-panel-network. So the network of b.example is open then, also if it was closed: the site, and whoever breaks into it, reaches everything"
	exists, broken := api.SiteState{Exists: true}, api.ServerStatus{NetworkProblem: "no nft"}
	record := func(network api.NetworkSpec) *api.SiteSpec {
		return &api.SiteSpec{Domain: domain("b.example"), User: ident.DeriveSiteUser(domain("b.example")), Network: network}
	}
	for name, tt := range map[string]struct {
		state  api.SiteState
		err    error
		record *api.SiteSpec
		server api.ServerStatus
		says   string
		want   string
	}{
		"open":                      {exists, nil, record(api.NetworkSpec{}), api.ServerStatus{}, "What it reaches in the network stays: its network is open, so the site, and whoever breaks into it, reaches everything on this server and in its private networks, also the applications behind other sites, past their passwords. You can close it on its tab Network afterwards.", "open"},
		"closed":                    {exists, nil, record(closedExcept([]string{"25"})), api.ServerStatus{}, "its network is closed, except for port 25 of this server.", "closed, except for port 25 of this server"},
		"closed, without the rules": {exists, nil, record(closedExcept([]string{"25"})), broken, "at present: no nft. To find out more, run on the server: sudo systemctl status simple-panel-network. Until that is repaired, the site cannot be taken over.", "closed, except for port 25 of this server"},
		"cut off":                   {exists, nil, nil, api.ServerStatus{}, unknown, "closed, without exceptions"},
		"cut off, without rules":    {exists, nil, nil, broken, opens, "open"},
		"no answer":                 {api.SiteState{}, errors.New("hang up"), nil, api.ServerStatus{}, unknown, "closed, without exceptions"},
		"no answer, without rules":  {api.SiteState{}, errors.New("hang up"), nil, broken, opens, "open"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSites(t)
			p.now(func() { p.state, p.stateErr, p.record, p.server = tt.state, tt.err, tt.record, tt.server })
			question := p.createSite("domain", "b.example", "kind", "static")
			wantText(t, name, question, tt.says)
			if res := p.confirm(question); res.StatusCode != 303 || networkInShort(p.site().Spec.Network) != tt.want {
				t.Errorf("%d, the network is %s, want %s", res.StatusCode, networkInShort(p.site().Spec.Network), tt.want)
			}
		})
	}
}

func TestQuestionsAboutSitesNameTheNetwork(t *testing.T) {
	p := newSites(t)
	proxy := p.createSite("domain", "b.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	wantText(t, "a proxy", proxy, "The network of the site is closed. That is about the SSH sessions and cron jobs of the site. The application behind the site, at http://127.0.0.1:3000, is no part of the site")

	// The same for each way of taking one over, and for a new beginning.
	const note = "The application behind the site, at http://127.0.0.1:3000, is no part of the site"
	taken := func() string {
		return p.createSite("domain", "c.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000").text()
	}
	p.now(func() { p.state = api.SiteState{Exists: true} })
	if got := taken(); !strings.Contains(got, "It is not known what it reaches in the network now.") || !strings.Contains(got, note) {
		t.Errorf("not known: %s", got)
	}
	p.now(func() {
		p.record = &api.SiteSpec{Domain: domain("c.example"), User: ident.DeriveSiteUser(domain("c.example")), Network: closedExcept([]string{"25"})}
	})
	if got := taken(); !strings.Contains(got, "What it reaches in the network stays") || !strings.Contains(got, note) {
		t.Errorf("it stays: %s", got)
	}
	p.now(func() { p.record.Kind, p.record.Proxy = api.KindProxy, target(t, "http://127.0.0.1:4000") })
	if got := taken(); !strings.Contains(got, "Replaced: the application behind the site at http://127.0.0.1:4000") || strings.Count(got, "are passed on to http://127.0.0.1:3000") != 1 {
		t.Errorf("another application: %s", got)
	}
	p.now(func() { p.record, p.server.NetworkProblem = nil, "no nft" })
	if got := taken(); !strings.Contains(got, "is open then, also if it was closed") || !strings.Contains(got, note) {
		t.Errorf("open: %s", got)
	}
	p.now(func() { p.state, p.server.NetworkProblem = api.SiteState{}, "" })

	// A site that is created anew has what the panel has for it.
	p.createSite("domain", "b.example", "kind", "static")
	p.finish(store.JobSucceeded, "")
	p.hasNoSites()
	recreate := func() string {
		return p.post(sitePath(p.site())+"/recreate", "version", p.version()).text()
	}
	if got := recreate(); !strings.Contains(got, "It has the network that the panel has for it: its network is closed, without exceptions.") || strings.Contains(got, "cannot be created") {
		t.Errorf("anew: %s", got)
	}
	p.now(func() { p.server.NetworkProblem = "no nft" })
	if got := recreate(); !strings.Contains(got, "at present: no nft.") || !strings.Contains(got, "Until that is repaired, the site cannot be created.") {
		t.Errorf("anew without rules: %s", got)
	}
	// An open one can be created nevertheless, and the question says what that is.
	p.requestNetwork(api.NetworkSpec{})
	p.finish(store.JobSucceeded, "")
	if got := recreate(); strings.Contains(got, "cannot be created") || !strings.Contains(got, "its network is open, so the site, and whoever breaks into it, reaches everything") || !strings.Contains(got, "You can close it on its tab Network afterwards.") {
		t.Errorf("anew and open: %s", got)
	}
}

// A creation that the agent has refused, because it can close nothing, can go on with an open network.
func TestAFailedCreationCanBeOpened(t *testing.T) {
	p := newSites(t)
	p.createSite("domain", "b.example", "kind", "static")
	p.finish(store.JobFailed, "the network of the site cannot be closed")
	p.hasNoSites()
	tab := sitePath(p.site()) + "/network"
	question := p.change(p.get(tab), tab+"/open")
	wantText(t, "the question", question, "This opens the network of b.example.")
	if res := p.confirm(question); res.StatusCode != 303 || p.site().Spec.Network.Closed || !p.site().New() {
		t.Errorf("%d, %+v, new: %t", res.StatusCode, p.site().Spec.Network, p.site().New())
	}
}

// The question about an open site takes a passkey in place of a code, and only for the site that it names.
func TestANewSiteIsOpenWithAPasskey(t *testing.T) {
	p := newSites(t)
	p.at(panelHost)
	p.signIn()
	b := &passkeytest.Browser{Origin: panelOrigin}
	p.addPasskey(b, "Laptop")
	p.now(func() { p.server.NetworkProblem = "the kernel has no nf_tables" })
	question := p.createSite("domain", "b.example", "kind", "static")
	action, form := p.signQuestion(b, question)
	form.Set("domain", "c.example")
	if res := p.submit(action, form); res.StatusCode == 303 || p.jobs() != 0 {
		t.Errorf("the signature counts for another site: %d", res.StatusCode)
	}
	action, form = p.signQuestion(b, question)
	if res := p.submit(action, form); res.StatusCode != 303 || p.site().Spec.Network.Closed {
		t.Errorf("%d, %+v", res.StatusCode, p.site().Spec.Network)
	}
}

func TestAProxySiteThatIsCreatedAnew(t *testing.T) {
	p := newSites(t)
	p.confirm(p.createSite("domain", "b.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000"))
	p.finish(store.JobSucceeded, "")
	p.hasNoSites()
	wantText(t, "anew", p.post(sitePath(p.site())+"/recreate", "version", p.version()), "its network is closed, without exceptions. That is about the SSH sessions and cron jobs of the site. The application behind the site")
}

// On a server that can close nothing, nobody is sent to a form that cannot be used.
func TestAFailedOpenCreationWithoutRules(t *testing.T) {
	p := newSites(t)
	p.now(func() { p.server.NetworkProblem = "no nft" })
	p.confirm(p.createSite("domain", "b.example", "kind", "static"))
	p.finish(store.JobFailed, "nginx rejected it")
	p.hasNoSites()
	again := func() string {
		return p.post(sitePath(p.site())+"/apply", "version", p.version()).text()
	}
	if got := again(); !strings.Contains(got, "this creates it with an open network") || strings.Contains(got, "Close the network") {
		t.Errorf("without rules: %s", got)
	}
	p.now(func() { p.server.NetworkProblem = "" })
	if got := again(); !strings.Contains(got, `choose "Close the network" on its tab Network first`) {
		t.Errorf("with rules: %s", got)
	}
}

func TestNothingWithACapitalIsNothing(t *testing.T) {
	for text, want := range map[string]string{"": "", "a b": "A b", "\u00e9t\u00e9": "\u00c9t\u00e9", "1": "1"} {
		if got := capital(text); got != want {
			t.Errorf("%q becomes %q, want %q", text, got, want)
		}
	}
}
