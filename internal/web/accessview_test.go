package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// accessServer is an accessPanel whose agent has settings of its own.
type accessServer struct {
	*accessPanel
	state   api.SiteState
	applied *api.SiteSpec // nil if it does not tell
	tls     api.TLSState
	gone    bool             // the server does not have the site
	fails   map[string]error // operations that fail
}

func newAccessServer(t *testing.T, access api.AccessSpec, fields ...string) *accessServer {
	t.Helper()
	p := &accessServer{accessPanel: &accessPanel{panel: sitesPanel(t)}, state: api.SiteState{Exists: true}, tls: api.TLSState{Redirect: true}, fails: map[string]error{}}
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if err := p.fails[op]; err != nil {
			return nil, err
		}
		switch op {
		case api.OpSiteStatus:
			return p.state, nil
		case api.OpSiteList:
			list := api.SiteList{Sites: []api.SiteRecord{}}
			if p.applied != nil {
				list.Sites = append(list.Sites, api.SiteRecord{Spec: *p.applied})
			}
			return list, nil
		case api.OpSiteCheck:
			check := api.SiteCheck{Sites: []api.CheckedSite{}}
			if !p.gone {
				check.Sites = append(check.Sites, api.CheckedSite{Domain: domain("a.example")})
			}
			return check, nil
		case api.OpTLSStatus:
			return p.tls, nil
		case api.OpSiteCloudflare:
			return p.names, nil
		case api.OpSiteHashPassword:
			return api.SitePasswordHash{Hash: siteHash}, nil
		}
		return nil, nil
	})
	if fields == nil {
		fields = []string{"kind", "static"}
	}
	p.path = sitePath(p.activeSite("a.example", fields...)) + "/access"
	p.store(func(spec *api.SiteSpec) { spec.Access = access })
	spec := p.site().Spec
	p.agentHas(func() { p.applied = &spec })
	return p
}

// store changes the settings of the panel alone.
func (p *accessServer) store(change func(spec *api.SiteSpec)) {
	p.t.Helper()
	site := p.site()
	if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, site.Version(), change, "Robot", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
}

// agentHas changes what the agent says. An answer that nobody waits for any more can still be under way.
func (p *accessServer) agentHas(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func (p *accessServer) onServer(change func(access *api.AccessSpec)) {
	p.agentHas(func() { change(&p.applied.Access) })
}

func withPassword(user string) api.AccessSpec {
	return api.AccessSpec{BasicAuth: &api.BasicAuth{User: user, Hash: siteHash}}
}

func blocking(networks ...string) (blocked []netip.Prefix) {
	for _, network := range networks {
		blocked = append(blocked, netip.MustParsePrefix(network))
	}
	return blocked
}

func TestWhoCanOpenASite(t *testing.T) {
	const goesOn = "These go on without the password: the redirects, the checks of Let's Encrypt, and what directives of your own for nginx open."
	for name, tt := range map[string]struct {
		access api.AccessSpec
		fields []string
		change func(p *accessServer)
		wants  []string
		not    string
	}{
		"everybody": {wants: []string{"Open to everybody Everybody on the internet can open this site, unless directives of your own for nginx keep somebody out."}, not: "without the password"},
		"a password": {access: withPassword("bob"), wants: []string{"Asks for a password Visitors have to enter the user name bob and the password. " + goesOn},
			not: "does not ask for the password"},
		"an application": {access: withPassword("bob"), fields: []string{"kind", "proxy", "proxy", "http://127.0.0.1:3000"},
			wants: []string{goesOn, "The application behind the site, at http://127.0.0.1:3000, does not ask for the password. Whoever reaches it there directly gets in without it."}},
		"Cloudflare":     {access: api.AccessSpec{CloudflareOnly: true}, wants: []string{"Only through Cloudflare Everybody can open this site, but only through Cloudflare, and unless directives of your own for nginx keep somebody out."}},
		"some addresses": {access: api.AccessSpec{BlockedIPs: blocking("198.51.100.0/24")}, wants: []string{"Open to everybody", "1 address or range is blocked."}, not: "among them"},
		"your address":   {access: api.AccessSpec{BlockedIPs: blocking("198.51.100.0/24", "192.0.2.0/24")}, wants: []string{"2 addresses and ranges are blocked. Yours, " + clientIP + ", is among them."}},
		"disabled": {access: withPassword("bob"), change: func(p *accessServer) {
			p.store(func(spec *api.SiteSpec) { spec.Enabled = false })
			p.applied.Enabled = false
		},
			wants: []string{"Disabled The site is disabled, so visitors only see an error."}, not: "Visitors have to enter"},
		"over http":          {access: withPassword("bob"), change: func(p *accessServer) { p.tls.Redirect = false }, wants: []string{"Asks for a password", "can be read by others on the way"}},
		"over http, unknown": {access: withPassword("bob"), change: func(p *accessServer) { p.fails[api.OpTLSStatus] = errors.New("no") }, wants: []string{"Asks for a password", "It could not be checked whether the password only goes over https"}},
	} {
		p := newAccessServer(t, tt.access, tt.fields...)
		if tt.change != nil {
			p.agentHas(func() { tt.change(p) })
		}
		now := p.get(p.path + "/now")
		wantText(t, name, now, tt.wants...)
		if tt.not != "" && strings.Contains(now.text(), tt.not) {
			t.Errorf("%s: %s", name, now.text())
		}
		if strings.Contains(now.body, "$6$") || strings.Contains(now.body, "alert") != strings.HasPrefix(name, "over http") {
			t.Errorf("%s: %s", name, now.body)
		}
		// Green only without any remark.
		class := map[string]string{"a password": "status-green", "over http": "status-orange", "over http, unknown": "status-orange", "Cloudflare": "status-blue", "everybody": "status-blue"}[name]
		if class != "" && !strings.Contains(now.body, `class="status `+class+`"`) {
			t.Errorf("%s: want %s: %s", name, class, now.body)
		}
		// Without JavaScript, the tab has the same at once.
		wantText(t, name+", at once", p.get(p.path+"?now=1"), tt.wants...)
	}
}

// A site only has a calm label if the server has these settings and nothing speaks against them.
func TestThePasswordOfASiteIsNotCertainWithADoubt(t *testing.T) {
	state := func(change func(s *api.SiteState)) func(*accessServer) {
		return func(p *accessServer) { change(&p.state) }
	}
	type doubt struct {
		happens     func(p *accessServer)
		label, says string
	}
	const uncertain, unknown = "Not certain", "Not known"
	fields := map[string]doubt{
		"Exists":    {state(func(s *api.SiteState) { s.Exists = false }), "Not on the server", "The server does not have this site."},
		"Busy":      {state(func(s *api.SiteState) { s.Busy = true }), uncertain, "A job of this site has not ended yet, so this is not certain"},
		"Deleting":  {state(func(s *api.SiteState) { s.Deleting = true }), uncertain, "The deletion of this site was begun"},
		"Drift":     {state(func(s *api.SiteState) { s.Drift = []string{"x was changed"} }), uncertain, "the site on the server is no longer as the panel left it. The overview says what is different."},
		"OfServer":  {}, // they are among Drift and Warnings
		"ByHand":    {state(func(s *api.SiteState) { s.ByHand = []string{"/etc/nginx/x.conf"} }), uncertain, "Somebody has changed files of this site on the server by hand"},
		"Applied":   {}, // the record itself is compared, see TestTheServerHasOtherAccessSettings
		"Attention": {state(func(s *api.SiteState) { s.Attention = "the last change was interrupted" }), uncertain, "something of the site is not complete. The last change was interrupted."},
		"Empty":     {}, // about files
		"Warnings":  {}, // although the site works, and the overview has them
	}
	of := reflect.TypeFor[api.SiteState]()
	for field := range of.Fields() {
		if _, ok := fields[field.Name]; !ok {
			t.Errorf("%s has the new field %s: can the password of a site not count although nobody says so?", of, field.Name)
		}
	}
	fields["no answer"] = doubt{func(p *accessServer) { p.fails[api.OpSiteStatus] = errors.New("no") }, unknown, "So it is not known who can open this site right now."}
	fields["no record"] = doubt{func(p *accessServer) { p.applied = nil }, unknown, "The agent does not tell at present what the server has for this site."}
	fields["no list"] = doubt{func(p *accessServer) { p.fails[api.OpSiteList] = rpc.Failed("no", nil) }, unknown, "So it is not known who can open this site right now."}
	fields["a job waits"] = doubt{func(p *accessServer) { p.requestNetwork(api.NetworkSpec{Closed: true}) }, uncertain, "A job of this site has not ended yet"}
	for name, one := range fields {
		if one.happens == nil {
			continue
		}
		for calm, access := range map[string]api.AccessSpec{"Asks for a password": withPassword("bob"), "Only through Cloudflare": {CloudflareOnly: true}} {
			p := newAccessServer(t, access)
			if now := p.get(p.path + "/now").text(); !strings.HasPrefix(now, calm) {
				t.Fatalf("%s: %s", calm, now)
			}
			p.agentHas(func() { one.happens(p) })
			now := p.get(p.path + "/now")
			wantText(t, name, now, one.label, one.says)
			if strings.Contains(now.text(), calm) {
				t.Errorf("%s: calm: %s", name, now.text())
			}
		}
	}
}

// The panel has a password, and the server has not, as after a restore there.
func TestTheServerHasOtherAccessSettings(t *testing.T) {
	p := newAccessServer(t, withPassword("bob"))
	p.onServer(func(access *api.AccessSpec) { access.BasicAuth = nil })
	const differs = "The server has other settings than the panel, and those of the server count. Different: the password. Below are those of the panel. Save and apply brings them to the server."
	wantText(t, "a password", p.get(p.path+"/now"), differs, "Open to everybody")
	other := domain("b.example")
	all := api.AccessSpec{MainDomainOnly: true, HTTP3: true, CloudflareOnly: true, BlockedIPs: blocking("192.0.2.0/24"), Redirects: []api.Redirect{{From: "/a", To: "/b", Code: 301}}, BasicAuth: &api.BasicAuth{User: "eve", Hash: siteHash}}
	names := map[string]string{"MainDomainOnly": "where the other names lead", "HTTP3": "HTTP/3", "CloudflareOnly": "Cloudflare", "BlockedIPs": "the blocked addresses", "Redirects": "the redirects", "BasicAuth": "the password"}
	for field := range reflect.TypeFor[api.AccessSpec]().Fields() {
		var access api.AccessSpec
		reflect.ValueOf(&access).Elem().FieldByIndex(field.Index).Set(reflect.ValueOf(all).FieldByIndex(field.Index))
		for _, pair := range [][2]api.SiteSpec{{{Domain: other, Access: access}, {Domain: other}}, {{Domain: other}, {Domain: other, Access: access}}} {
			if got := inEnglish(accessDifferences(pair[0], pair[1])); names[field.Name] == "" || got != names[field.Name] {
				t.Errorf("%s: %q", field.Name, got)
			}
		}
		if got := accessDifferences(api.SiteSpec{Access: access}, api.SiteSpec{Access: access}); len(got) > 0 {
			t.Errorf("%s is the same: %q", field.Name, inEnglish(got))
		}
	}
	p.requestNetwork(api.NetworkSpec{Closed: true})
	wantText(t, "a job waits", p.get(p.path+"/now"), "A job is about to bring the server to the settings of the panel, which are below.")
}

// The job of a form brings all settings of the panel. If the server is stricter, somebody has to be asked, also for a form that
// needs no code for its own sake.
func TestAFormOpensNothingThatTheServerKeepsClosed(t *testing.T) {
	const there = "The server has other settings than the panel now, and this brings those of the panel as well:"
	for name, tt := range map[string]struct {
		change func(access *api.AccessSpec)
		says   string
	}{
		"a password":         {func(access *api.AccessSpec) { access.BasicAuth = &api.BasicAuth{User: "eve", Hash: siteHash} }, "Nobody is asked for a password any more. Now visitors have to enter one, with the user name eve."},
		"only Cloudflare":    {func(access *api.AccessSpec) { access.CloudflareOnly = true }, "Everybody can reach the site directly, past Cloudflare"},
		"a blocked address":  {func(access *api.AccessSpec) { access.BlockedIPs = blocking("198.51.100.0/24") }, "These are no longer blocked: 198.51.100.0/24."},
		"without a redirect": {func(access *api.AccessSpec) { access.Redirects = nil }, "Whoever opens /a is sent to /b (301)."},
	} {
		p := newAccessServer(t, api.AccessSpec{Redirects: []api.Redirect{{From: "/a", To: "/b", Code: 301}}})
		if res := p.save(p.get(p.path), "http3", "on"); res.StatusCode != 303 {
			t.Fatalf("%s: the server has the same: %d %s", name, res.StatusCode, res.text())
		}
		p.finish(store.JobSucceeded, "")
		p.onServer(tt.change)
		page, jobs := p.get(p.path), p.jobs()
		res := p.save(page, "http3", "-")
		wantText(t, name, res, there+" "+tt.says, "The form also changes: HTTP/3: off.")
		if !res.isQuestion() || p.jobs() != jobs {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
		// This form says itself what it does, and has to say more first. A password there is what it changes itself.
		res = p.change(page, p.path+"/password", "user", "bob", "password", sitePassword, codeField, p.code())
		if refused := name != "a password"; (res.StatusCode == 409) != refused || (p.jobs() == jobs) != refused {
			t.Errorf("%s, a new password: %d %s", name, res.StatusCode, res.text())
		} else if refused {
			wantText(t, name, res, "Nothing was done yet, because this also opens something else", there+" "+tt.says, "If you want that as well, fill in what is empty again, with a new code.")
		}
	}

	p := newAccessServer(t, withPassword("bob"))
	p.onServer(func(access *api.AccessSpec) { access.CloudflareOnly = true })
	wantText(t, "a removal", p.change(p.get(p.path), p.path+"/password/delete"), "This removes the password of a.example", there, "past Cloudflare")
	p.onServer(func(access *api.AccessSpec) {
		access.CloudflareOnly, access.BasicAuth = false, &api.BasicAuth{User: "eve", Hash: siteHash}
	})
	wantText(t, "another password", p.save(p.get(p.path), "http3", "on"), "Another user name or password than now lets visitors in, with the user name bob.")
	p.agentHas(func() { p.fails[api.OpSiteList] = errors.New("hang up") })
	wantText(t, "not known", p.save(p.get(p.path), "http3", "on"), "So it is not known who can open the site now. If the server is stricter than the settings of the panel, this opens what they allow.")
	p.agentHas(func() { delete(p.fails, api.OpSiteList); p.applied = nil })
	if !p.save(p.get(p.path), "http3", "on").isQuestion() {
		t.Error("the agent does not tell, and nobody is asked")
	}
	disabled := p.site().Spec
	disabled.Enabled = false
	p.agentHas(func() { p.applied = &disabled })
	wantText(t, "disabled there", p.save(p.get(p.path), "http3", "on"), there+" It is enabled: visitors reach it again, and its programs and enabled cron jobs run again.")
	p.agentHas(func() { p.applied, p.gone = nil, true })
	if p.save(p.get(p.path), "http3", "on").isQuestion() {
		t.Error("the server never had the site, and somebody is asked")
	}
}

func TestTheFoldsOfTheTabAccess(t *testing.T) {
	p := newAccessServer(t, api.AccessSpec{BlockedIPs: blocking("198.51.100.0/24"), Redirects: []api.Redirect{{From: "/a", To: "/b", Code: 301}, {From: "/c", To: "/d", Code: 301}}})
	folds := func(page response) (open []string) {
		for n := range page.nodes() {
			if n.Data == "details" && has(n, "open") {
				for summary := range n.ChildNodes() {
					if summary.Data == "summary" {
						open = append(open, strings.TrimSpace(summary.FirstChild.Data))
					}
				}
			}
		}
		return open
	}
	page := p.get(p.path)
	wantText(t, "what is inside", page, "1 address or range", "2 single paths")
	if open := folds(page); len(open) > 0 {
		t.Errorf("open: %q", open)
	}
	password := p.path + "/password"
	for name, tt := range map[string]struct {
		send func() response
		want string
	}{
		"an address":        {func() response { return p.save(page, "blocked", "x") }, "1 address or range"},
		"your address":      {func() response { return p.save(page, "blocked", clientIP) }, "1 address or range"},
		"a redirect":        {func() response { return p.save(page, "redirects", "x") }, "2 single paths"},
		"an old form":       {func() response { return p.save(page, "redirects", "/a /b", "version", "99") }, "2 single paths"},
		"another box":       {func() response { return p.save(page, "http3", "on", "version", "99", "redirects", "/a /b\r\n/c /d") }, ""},
		"no user":           {func() response { return p.change(page, password, "password", sitePassword) }, "Ask for a password"},
		"no code":           {func() response { return p.change(page, password, "user", "bob", "password", sitePassword) }, "Ask for a password"},
		"an old form again": {func() response { return p.change(page, password, "user", "bob", "version", "99") }, "Ask for a password"},
	} {
		if open := strings.Join(folds(tt.send()), "|"); open != tt.want {
			t.Errorf("%s: open %q, want %q", name, open, tt.want)
		}
	}
}

// The tab in a language that has only files, in every state that has words of its own, and what it says about each form.
func TestTheTabAccessInAnotherLanguage(t *testing.T) {
	full := api.AccessSpec{MainDomainOnly: true, HTTP3: true, CloudflareOnly: true, BlockedIPs: blocking("192.0.2.0/24", "198.51.100.0/24"),
		Redirects: []api.Redirect{{From: "/a", To: "/b", Code: 301}}, BasicAuth: &api.BasicAuth{User: "robot", Hash: siteHash}}
	refused := 0
	for name, tt := range map[string]struct {
		access api.AccessSpec
		change func(p *accessServer)
	}{
		"nothing":     {api.AccessSpec{}, func(*accessServer) {}},
		"everything":  {full, func(p *accessServer) { p.tls.Redirect = false }},
		"a password":  {withPassword("robot"), func(p *accessServer) { p.fails[api.OpTLSStatus] = errors.New("no") }},
		"Cloudflare":  {api.AccessSpec{CloudflareOnly: true}, func(p *accessServer) { p.state.Deleting = true }},
		"disabled":    {full, func(p *accessServer) { p.applied.Enabled = false }},
		"differs":     {full, func(p *accessServer) { p.applied.Access = api.AccessSpec{} }},
		"stricter":    {api.AccessSpec{}, func(p *accessServer) { p.applied.Access = full }},
		"changed":     {full, func(p *accessServer) { p.state.Drift = []string{"robot"} }},
		"attention":   {full, func(p *accessServer) { p.state.Attention = "robot" }},
		"not there":   {full, func(p *accessServer) { p.state.Exists = false }},
		"not told":    {full, func(p *accessServer) { p.applied = nil }},
		"no answer":   {full, func(p *accessServer) { p.fails[api.OpSiteStatus] = errors.New("no") }},
		"no list":     {full, func(p *accessServer) { p.fails[api.OpSiteList] = rpc.Failed("no", nil) }},
		"no hash":     {api.AccessSpec{}, func(p *accessServer) { p.fails[api.OpSiteHashPassword] = errors.New("no") }},
		"a job waits": {full, func(p *accessServer) { p.requestNetwork(api.NetworkSpec{Closed: true}); p.applied.Access.HTTP3 = false }},
		"no names":    {full, func(p *accessServer) { p.fails[api.OpSiteCloudflare] = errors.New("no") }},
		"elsewhere": {full, func(p *accessServer) {
			one := netip.MustParseAddr("203.0.113.6")
			p.names = api.CloudflareNames{Unknown: []string{"robot"}, Elsewhere: []api.NameAddresses{{Name: "robot"}, {Name: "robot", Addresses: []netip.Addr{one}}, {Name: "robot", Addresses: []netip.Addr{one, one}}}}
		}},
	} {
		p := newAccessServer(t, tt.access, "kind", "proxy", "proxy", "http://127.0.0.1:3000")
		p.agentHas(func() { tt.change(p) })
		p.speaks(anotherLanguage(t))
		pages := []response{p.get(p.path), p.get(p.path + "?now=1"), p.get(p.path + "/now"), p.get(p.path + "/cloudflare")}
		for i, page := range pages {
			if page.StatusCode != 200 {
				t.Errorf("%s %d: %d", name, i, page.StatusCode)
			}
		}
		for _, form := range [][]string{{""}, {"", "blocked", "0.0.0.0/0"}, {"", "blocked", clientIP}, {"", "blocked", "192.0.2.0/23"}, {"", "redirects", "/x"}, {"", "cloudflare_only", "on"},
			{"/password"}, {"/password", "user", "robot", "password", ""}, {"/password", "user", "robot", "password", sitePassword}, {"/password", "user", "robot", "password", sitePassword, codeField, ""},
			{"/password/delete"}} {
			for _, version := range []string{p.version(), "99"} {
				fields := append(slices.Clone(form[1:]), "version", version)
				if name == "no hash" && slices.Contains(form, codeField) && version != "99" {
					fields = append(fields, codeField, p.code())
				}
				res := p.post(p.path+form[0], fields...)
				if res.StatusCode != 303 && !res.isQuestion() && res.errorAt(codeField) == "" { // the pages of questions and what they say about codes have tests of their own
					refused++
					pages = append(pages, res)
				}
			}
		}
		for _, page := range pages {
			content := page.body
			// What a form opens is a question, and those have tests of their own.
			if before, after, ok := strings.Cut(content, "<div class=\"alert alert-warning\" role=\"status\" data-question>"); ok {
				_, after, _ = strings.Cut(after, "</div>")
				content = before + after
			}
			// What the rules for an address, a redirect and a name say is the same everywhere in the panel, and English.
			if found := englishOn(response{body: content}, "Change the access settings of a.example", "Set", "www.a.example", "a.example", "robot", "Robot", "http", "HTTP", "Cloudflare"); content == "" || len(found) > 0 {
				if !slices.ContainsFunc(found, func(text string) bool { return strings.Contains(text, "user name must have") }) || len(found) > 1 {
					t.Errorf("%s, in English: %q", name, found)
				}
			}
		}
	}
	if refused < 150 {
		t.Errorf("only %d forms were refused", refused)
	}
}

// What the questions say about a list is as short as before, and says what is left out.
func TestLongListsInQuestionsAboutAccess(t *testing.T) {
	var before api.AccessSpec
	for i := range 30 {
		before.BlockedIPs = append(before.BlockedIPs, netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}), 32))
	}
	opens := accessOpens(ident.Domain{}, before, api.AccessSpec{})
	if len(opens) != 1 || !strings.Contains(inQuestion(opens[0]), "198.51.100.19 and 10 more.") || strings.Contains(inQuestion(opens[0]), "198.51.100.20") {
		t.Errorf("%q", wordsOf(opens))
	}
}

// Often more than one thing is wrong. Each is said whatever else is true, and no label is calm then.
func TestWhoCanOpenASiteWithSeveralTroubles(t *testing.T) {
	p := newAccessServer(t, withPassword("bob"))
	whole := *p.applied
	calm := []string{"Asks for a password", "Open to everybody", "Only through Cloudflare", "Disabled The site"}
	bad := []struct {
		happens func()
		says    string
	}{
		{func() { p.state.Attention = "robot" }, "something of the site is not complete. Robot."},
		{func() { p.state.Deleting = true }, "The deletion of this site was begun"},
		{func() { p.state.ByHand = []string{"/etc/x.conf"}; p.state.Drift = []string{"/etc/x.conf was changed"} }, "Somebody has changed files of this site on the server by hand"},
		{func() { p.state.Busy = true }, "A job of this site has not ended yet"},
	}
	records := map[string]struct {
		change func(spec *api.SiteSpec) *api.SiteSpec
		says   string
	}{
		"the same": {func(spec *api.SiteSpec) *api.SiteSpec { return spec }, "Visitors have to enter the user name bob"},
		"public":   {func(spec *api.SiteSpec) *api.SiteSpec { spec.Access = api.AccessSpec{}; return spec }, "Different: the password."},
		"disabled": {func(spec *api.SiteSpec) *api.SiteSpec { spec.Enabled = false; return spec }, "Different: whether the site is enabled."},
		"Cloudflare": {func(spec *api.SiteSpec) *api.SiteSpec {
			spec.Access = api.AccessSpec{CloudflareOnly: true}
			return spec
		}, "Different: the password and Cloudflare."},
		"not known":    {func(*api.SiteSpec) *api.SiteSpec { return nil }, "The agent does not tell at present"},
		"not reported": {nil, "So it is not known who can open this site right now."},
	}
	for name, record := range records {
		for which := range 1 << len(bad) {
			for _, redirect := range []bool{true, false} {
				wants := []string{record.says}
				p.agentHas(func() {
					p.state, p.fails, p.tls.Redirect = api.SiteState{Exists: true}, map[string]error{}, redirect
					if spec := whole; record.change == nil {
						p.fails[api.OpSiteList] = errors.New("hang up")
					} else {
						p.applied = record.change(&spec)
					}
					for i, one := range bad {
						if which>>i&1 == 1 {
							one.happens()
							wants = append(wants, one.says)
						}
					}
				})
				if !redirect && name == "the same" {
					wants = append(wants, "can be read by others on the way")
				}
				now := p.get(p.path + "/now")
				wantText(t, fmt.Sprint(name, which), now, wants...)
				is := slices.ContainsFunc(calm, func(word string) bool { return strings.Contains(now.text(), word) })
				if want := which == 0 && p.applied != nil && len(p.fails) == 0; is != want {
					t.Errorf("%s %d: calm: %t: %s", name, which, is, now.text())
				}
			}
		}
	}
	// It may be gone, and something of it left.
	p.agentHas(func() { p.state, p.fails = api.SiteState{Deleting: true, Attention: "robot"}, map[string]error{} })
	wantText(t, "half deleted", p.get(p.path+"/now"), "Not on the server", "The deletion of this site was begun", "Robot.")
}

// What the tab says of itself: what a new password does, from where you come, and that nothing can be sent now.
func TestTheFormsOfTheTabAccess(t *testing.T) {
	const only, nobody = "a.example only accepts this user name and, if you enter one, this password. Whoever still uses what you change here is kept out.", "nobody opens a.example without this user name and password, but the redirects go on without them."
	for _, tt := range []struct {
		access    api.AccessSpec
		says, not string
	}{{api.AccessSpec{}, nobody, only}, {withPassword("bob"), only, nobody}} {
		p := newAccessServer(t, tt.access)
		page := p.get(p.path)
		wantText(t, "the tab", page, tt.says, "You are using "+clientIP+" now.")
		if strings.Contains(page.text(), tt.not) {
			t.Errorf("%q is there: %s", tt.not, page.text())
		}
		disabled := func(name string, page response) {
			t.Helper()
			if all := strings.Count(page.body, "<fieldset"); all < 2 || strings.Count(page.body, " disabled>") != all {
				t.Errorf("%s: something can be sent: %s", name, page.body)
			}
		}
		if !strings.Contains(page.body, `/access/cloudflare"`) {
			t.Error("nobody asks where the names lead")
		}
		p.requestNetwork(api.NetworkSpec{Closed: true})
		disabled("a job runs", p.get(p.path))
		if strings.Contains(p.get(p.path).body, `/access/cloudflare"`) { // the page is loaded again anyway
			t.Error("a question while a job runs")
		}
		p.finish(store.JobSucceeded, "")
		if strings.Contains(p.get(p.path).body, " disabled>") {
			t.Error("nothing can be sent")
		}
		p.agentHas(func() { p.gone, p.applied = true, nil }) // so whatever is saved would create an empty site
		locked := p.get(p.path)
		disabled("the server lost the site", locked)
		if reason := p.lockReason(t.Context(), p.site()); reason == nil || !strings.Contains(locked.text(), texts.InEnglish(reason)) {
			t.Errorf("no reason %q: %s", reason, locked.text())
		}
	}
	p := newAccessServer(t, api.AccessSpec{})
	wantText(t, "Cloudflare", p.save(p.get(p.path), "cloudflare_only", "on", "redirects", "/a /b"), "The form also changes: Only through Cloudflare: on.")
	// What the form itself opens is said once, although the server has it closed as well.
	p = newAccessServer(t, api.AccessSpec{CloudflareOnly: true})
	if res := p.save(p.get(p.path), "cloudflare_only", "-"); strings.Count(res.text(), "past Cloudflare") != 1 || strings.Contains(res.text(), "other settings than the panel") {
		t.Errorf("twice: %s", res.text())
	}
}

// Whoever wants a password must not have to open the site first: the server still has one, and more, that the panel does not know.
func TestAPasswordNeverOpensTheSiteFirst(t *testing.T) {
	p := newAccessServer(t, api.AccessSpec{})
	path := p.path + "/password"
	p.onServer(func(access *api.AccessSpec) {
		access.CloudflareOnly, access.BasicAuth = true, &api.BasicAuth{User: "eve", Hash: siteHash}
	})
	jobs := p.jobs()
	unused := p.code()
	first := p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, codeField, unused)
	if first.StatusCode != 409 || first.form(path).Get("user") != "bob" || first.form(path).Get(readField) == "" || strings.Contains(first.body, sitePassword) {
		t.Fatalf("%d %s", first.StatusCode, first.text())
	}
	wantText(t, "what else it opens", first, "Everybody can reach the site directly, past Cloudflare and the rules there.")
	if strings.Contains(first.text(), "Nobody is asked for a password") || strings.Contains(first.text(), "Save and apply at the end") {
		t.Errorf("it opens the site: %s", first.text())
	}
	// The script asks before it has a page to show, and then sends the form for that page.
	if res := p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, confirmPasskeyField, beginPasskey); res.body != `{"ask":true}` {
		t.Errorf("a passkey: %d %s", res.StatusCode, res.body)
	}
	if res := p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, confirmPasskeyField, askQuestion); res.StatusCode != 409 || res.form(path).Get(readField) != first.form(path).Get(readField) {
		t.Errorf("the page for a passkey: %d", res.StatusCode)
	}
	// Without a code it says that once more.
	again := p.change(first, path, "password", sitePassword)
	if again.StatusCode != 422 || again.form(path).Get(readField) != first.form(path).Get(readField) {
		t.Errorf("without a code: %d %s", again.StatusCode, again.text())
	}
	// Another thing meanwhile, and none.
	p.onServer(func(access *api.AccessSpec) { access.BlockedIPs = blocking("198.51.100.0/24") })
	if res := p.change(first, path, "password", sitePassword, codeField, unused); res.StatusCode != 409 || !strings.Contains(res.text(), "no longer blocked: 198.51.100.0/24") {
		t.Errorf("another one: %d %s", res.StatusCode, res.text())
	}
	p.onServer(func(access *api.AccessSpec) { access.BlockedIPs, access.CloudflareOnly = nil, false })
	if res := p.change(first, path, "password", sitePassword, codeField, unused); res.StatusCode != 409 || res.form(path).Has(readField) {
		t.Errorf("nothing any more: %d %s", res.StatusCode, res.text())
	}
	p.onServer(func(access *api.AccessSpec) { access.CloudflareOnly = true })
	if p.jobs() != jobs {
		t.Fatal("a job without a confirmation")
	}
	if res := p.change(first, path, "password", sitePassword, codeField, unused); res.StatusCode != 303 || p.jobs() != jobs+1 || p.access().BasicAuth == nil || p.access().BasicAuth.User != "bob" {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	// Changed by hand counts as well, and what cannot be found out.
	for name, change := range map[string]func(){
		"Somebody has changed files of this site on the server by hand, and this writes them again: /etc/x.conf. If he has closed something there, this opens it.": func() { p.state.ByHand = []string{"/etc/x.conf"} },
		"It is not known whether somebody has changed files of this site on the server by hand.":                                                                   func() { p.fails[api.OpSiteStatus] = errors.New("no") },
	} {
		p.agentHas(func() {
			p.state, p.fails = api.SiteState{Exists: true}, map[string]error{}
			spec := p.site().Spec
			p.applied = &spec
			change()
		})
		wantText(t, name, p.save(p.get(p.path), "http3", "on"), name, "enter a new code")
		if res := p.change(p.get(p.path), path, "user", "eve", codeField, p.code()); res.StatusCode != 409 || !strings.Contains(res.text(), name) {
			t.Errorf("%s: a password: %d", name, res.StatusCode)
		}
	}
}

// What the page says of the password on the server, when it is removed or its site is asked about.
func TestWordsAboutAPasswordThatDoesNotCount(t *testing.T) {
	p := newAccessServer(t, withPassword("bob"))
	remove := func() response { return p.change(p.get(p.path), p.path+"/password/delete") }
	const now = "which visitors have to enter with the user name bob now"
	wantText(t, "it counts", remove(), now)
	p.onServer(func(access *api.AccessSpec) { access.BasicAuth = nil })
	wantText(t, "it does not", remove(), "This removes the password of a.example with the user name bob. Everybody on the internet can open the site then")
	if strings.Contains(remove().text(), now) {
		t.Error("the server has none")
	}
	p.onServer(func(access *api.AccessSpec) { access.BasicAuth = &api.BasicAuth{User: "eve", Hash: siteHash} })
	if strings.Contains(remove().text(), now) {
		t.Error("the server has another one")
	}
	p.agentHas(func() { p.applied.Access, p.applied.Enabled = withPassword("bob"), false })
	if strings.Contains(remove().text(), now) {
		t.Error("nobody is asked for it while the site is disabled")
	}
	wantText(t, "the tab", p.get(p.path), "In the panel, the user name is bob .")
}

func TestBlockedAddressesThatStayBlocked(t *testing.T) {
	p := newAccessServer(t, api.AccessSpec{BlockedIPs: blocking("198.51.100.0/24")})
	res := p.save(p.get(p.path), "blocked", "198.51.100.0/25 203.0.113.0/24")
	wantText(t, "a part", res, "These are only blocked in part from then on: 198.51.100.0/24.", "Blocked as well: 203.0.113.0/24. Still blocked: 198.51.100.0/25.")
}

// Three conditions of the part on top.
func TestWhoCanOpenASiteThatAJobWorksOn(t *testing.T) {
	p := newAccessServer(t, withPassword("bob"))
	p.agentHas(func() { p.state = api.SiteState{Busy: true} }) // it is being created
	if now := p.get(p.path + "/now"); strings.Contains(now.text(), "Not on the server") {
		t.Errorf("busy: %s", now.text())
	}
	const about = "A job is about to bring the server to the settings of the panel"
	p.agentHas(func() { p.state, p.applied.Access.BasicAuth = api.SiteState{Exists: true}, nil })
	p.requestNetwork(api.NetworkSpec{Closed: true})
	wantText(t, "a change", p.get(p.path+"/now"), about)
	p.finish(store.JobSucceeded, "")
	if _, err := p.Store.DeleteSite(t.Context(), p.site().ID, p.site().Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	if now := p.get(p.path + "/now"); strings.Contains(now.text(), about) {
		t.Errorf("a deletion: %s", now.text())
	}
	off := newAccessServer(t, withPassword("bob"))
	off.agentHas(func() { off.applied.Enabled, off.tls.Redirect = false, false })
	if now := off.get(off.path + "/now"); strings.Contains(now.text(), "over http") {
		t.Errorf("a disabled site shows nothing: %s", now.text())
	}
	// Two reasons, of which one is about other files.
	off.agentHas(func() {
		off.state.ByHand, off.state.Drift = []string{"/etc/x.conf"}, []string{"/etc/x.conf was changed", "/etc/y is missing"}
	})
	wantText(t, "two", off.get(off.path+"/now"), "/etc/x.conf", "the site on the server is no longer as the panel left it")
	off.agentHas(func() { off.state.Drift = off.state.Drift[:1] })
	if now := off.get(off.path + "/now"); strings.Contains(now.text(), "no longer as the panel left it") {
		t.Errorf("the same twice: %s", now.text())
	}
}

// A disabled site shows nothing to anybody. So whatever is saved for it opens nothing, whatever the server has.
func TestNothingOpensADisabledSite(t *testing.T) {
	for name, change := range map[string]func(p *accessServer){
		"another password": func(p *accessServer) { p.applied.Access.BasicAuth = &api.BasicAuth{User: "eve", Hash: siteHash} },
		"by hand":          func(p *accessServer) { p.state.ByHand = []string{"/etc/x.conf"} },
		"not known":        func(p *accessServer) { p.fails[api.OpSiteList] = errors.New("hang up") },
		"nothing at all": func(p *accessServer) {
			p.fails[api.OpSiteList], p.fails[api.OpSiteStatus] = errors.New("no"), errors.New("no")
		},
	} {
		p := newAccessServer(t, withPassword("bob"))
		p.store(func(spec *api.SiteSpec) { spec.Enabled = false })
		p.agentHas(func() { p.applied.Enabled = false; change(p) })
		if res := p.save(p.get(p.path), "http3", "on"); res.StatusCode != 303 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

func TestWhoOpensASiteOnceItIsEnabled(t *testing.T) {
	full := withPassword("bob")
	full.CloudflareOnly, full.BlockedIPs, full.Redirects = true, blocking("198.51.100.0/24"), []api.Redirect{{From: "/a", To: "/b", Code: 301}}
	for want, access := range map[string]api.AccessSpec{
		"Everybody on the internet can open the site then. Nobody is asked for a password.|No address is blocked.":                                                                       {},
		"Everybody who comes through Cloudflare can open the site then. Nobody is asked for a password.|No address is blocked.":                                                          {CloudflareOnly: true},
		"Whoever knows the password for the user name bob can open the site then, directly and not only through Cloudflare.|No address is blocked.":                                      withPassword("bob"),
		"Whoever knows the password for the user name bob and comes through Cloudflare can open the site then.|Blocked are only 198.51.100.0/24.|Redirects count again: /a to /b (301).": full,
	} {
		after := api.SiteSpec{Domain: domain("a.example"), Kind: api.KindStatic, Access: access}
		want = "What it is then: Static files. Its visitors see what is in /var/www/a.example.|Its names then: a.example.|" + want
		if got := strings.Join(wordsOf(opensWhenEnabled(after, nil)), "|"); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
