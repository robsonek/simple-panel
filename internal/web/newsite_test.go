package web

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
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

func TestTheFormForANewSiteSaysWhatItReaches(t *testing.T) {
	p := newSites(t)
	for name, tt := range map[string]struct {
		server  api.ServerStatus
		err     error
		refuses bool
	}{
		"in order":                 {},
		"nobody has looked":        {server: api.ServerStatus{NetworkUnknown: true}},
		"no answer":                {err: errors.New("hang up")},
		"another does not start":   {server: api.ServerStatus{NetworkProblem: "these do not start: a.example", NetworkInPlace: true, NetworkIdle: "other.example"}},
		"something is not known":   {server: api.ServerStatus{NetworkProblem: "it cannot be told whether all sites wait for the rules", NetworkInPlace: true}},
		"the rules cannot be made": {server: api.ServerStatus{NetworkProblem: "the kernel has no nf_tables"}, refuses: true},
	} {
		p.now(func() { p.server, p.serverErr = tt.server, tt.err })
		// Also after a mistake in the form.
		for _, page := range []response{p.get("/sites/new"), p.createSite("domain", "!")} {
			text := page.text()
			wantText(t, name, page, "Its network is closed: it reaches the internet, its databases and the websites on this server")
			if refuses := strings.Contains(text, "the kernel has no nf_tables. To find out more, run on the server: sudo systemctl status simple-panel-network. Until that is repaired, the site cannot be created."); refuses != tt.refuses {
				t.Errorf("%s: %s", name, text)
			}
			if tt.refuses && strings.Index(text, "the kernel has no nf_tables") > strings.Index(text, "Names Domain") { // before anything can be typed
				t.Errorf("%s comes late: %s", name, text)
			}
		}
		if res := p.createSite("domain", name[:2]+"x.example", "kind", "static"); (res.StatusCode == 409) != tt.refuses {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// A site that the server has keeps what it reaches, and the question says so.
func TestATakeoverKeepsTheNetwork(t *testing.T) {
	const unknown = "It is not known what it reaches in the network now. Its network is closed then"
	exists := api.SiteState{Exists: true}
	record := &api.SiteSpec{Domain: domain("b.example"), User: ident.DeriveSiteUser(domain("b.example")), Network: closedExcept([]string{"25"})}
	for name, tt := range map[string]struct {
		state  api.SiteState
		err    error
		record *api.SiteSpec
		says   string
		want   string
	}{
		"exceptions": {exists, nil, record, "its network is closed, except for port 25 of this server.", "closed, except for port 25 of this server"},
		"cut off":    {exists, nil, nil, unknown, "closed, without exceptions"},
		"no answer":  {api.SiteState{}, errors.New("hang up"), nil, unknown, "closed, without exceptions"},
	} {
		p := newSites(t)
		p.now(func() { p.state, p.stateErr, p.record = tt.state, tt.err, tt.record })
		question := p.createSite("domain", "b.example", "kind", "static")
		wantText(t, name, question, tt.says)
		if res := p.confirm(question); res.StatusCode != 303 || networkInShort(p.site().Spec.Network) != tt.want {
			t.Errorf("%s: %d, the network is %s, want %s", name, res.StatusCode, networkInShort(p.site().Spec.Network), tt.want)
		}
	}
}

func TestQuestionsAboutSitesNameTheNetwork(t *testing.T) {
	p := newSites(t)
	proxy := p.createSite("domain", "b.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	wantText(t, "a proxy", proxy, "That is about the SSH sessions and cron jobs of the site. The application behind the site, at http://127.0.0.1:3000, is no part of the site")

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
	p.now(func() { p.server.NetworkProblem = "no nft" })
	if got := taken(); !strings.Contains(got, "Until that is repaired, the site cannot be created.") {
		t.Errorf("without rules: %s", got)
	}
	p.now(func() { p.record, p.state, p.server.NetworkProblem = nil, api.SiteState{}, "" })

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
}

func TestAProxySiteThatIsCreatedAnew(t *testing.T) {
	p := newSites(t)
	p.confirm(p.createSite("domain", "b.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000"))
	p.finish(store.JobSucceeded, "")
	p.hasNoSites()
	wantText(t, "anew", p.post(sitePath(p.site())+"/recreate", "version", p.version()), "its network is closed, without exceptions. That is about the SSH sessions and cron jobs of the site. The application behind the site")
}

func TestNothingWithACapitalIsNothing(t *testing.T) {
	for text, want := range map[string]string{"": "", "a b": "A b", "\u00e9t\u00e9": "\u00c9t\u00e9", "1": "1"} {
		if got := capital(text); got != want {
			t.Errorf("%q becomes %q, want %q", text, got, want)
		}
	}
}
