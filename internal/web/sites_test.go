package web

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

func domain(name string) ident.Domain {
	d, err := ident.ParseDomain(name)
	if err != nil {
		panic(err)
	}
	return d
}

func version(name string) ident.PHPVersion {
	v, err := ident.ParsePHPVersion(name)
	if err != nil {
		panic(err)
	}
	return v
}

// hasPHP makes the agent report these versions, and every site as healthy.
func (p *panel) hasPHP(versions ...string) {
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpPHPList:
			list := api.PHPList{}
			for _, v := range versions {
				list.Versions = append(list.Versions, version(v))
			}
			return list, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		}
		return nil, nil
	})
}

// sitesPanel is a panel with PHP on its server.
func sitesPanel(t *testing.T) *panel {
	t.Helper()
	p := signedIn(t)
	p.hasPHP("8.3", "8.4", "8.5")
	return p
}

// createSite fills in the form for a new site and returns the answer.
func (p *panel) createSite(fields ...string) response {
	p.t.Helper()
	form := p.get("/sites/new").form("/sites")
	for pair := range slices.Chunk(fields, 2) {
		form.Set(pair[0], pair[1])
	}
	return p.submit("/sites", form)
}

// site returns the only site.
func (p *panel) site() store.Site {
	p.t.Helper()
	sites, err := p.Store.Sites(p.t.Context())
	if err != nil || len(sites) != 1 {
		p.t.Fatalf("sites %+v, %v, want one", sites, err)
	}
	return sites[0]
}

// jobs returns the number of jobs.
func (p *panel) jobs() int {
	p.t.Helper()
	jobs, err := p.Store.RecentJobs(p.t.Context(), 1000)
	if err != nil {
		p.t.Fatal(err)
	}
	return len(jobs)
}

// finish ends the oldest waiting job.
func (p *panel) finish(status store.JobStatus, message string) {
	p.t.Helper()
	job, err := p.startOldest()
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.Store.FinishJob(p.t.Context(), job.ID, status, message, p.time); err != nil {
		p.t.Fatal(err)
	}
}

// activeSite creates a site with a www. alias and returns it.
func (p *panel) activeSite(name string, fields ...string) store.Site {
	p.t.Helper()
	res := p.createSite(append([]string{"domain", name}, fields...)...)
	if res.isQuestion() {
		res = p.confirm(res)
	}
	if res.StatusCode != 303 {
		p.t.Fatalf("create %s: %d %s", name, res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	sites, err := p.Store.Sites(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	i := slices.IndexFunc(sites, func(s store.Site) bool { return s.Spec.Domain == domain(name) })
	return sites[i]
}

// version returns the version of the only site as a form has it.
func (p *panel) version() string { return fmt.Sprint(p.site().Version()) }

func sitePath(site store.Site) string { return fmt.Sprintf("/sites/%d", site.ID) }

func wantText(t *testing.T, name string, res response, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(res.text(), w) {
			t.Errorf("%s: %q lacks %q", name, res.text(), w)
		}
	}
}

func TestSitesList(t *testing.T) {
	p := sitesPanel(t)
	empty := p.get("/sites")
	wantText(t, "empty", empty, "No sites yet")
	if n := strings.Count(empty.body, `href="/sites/new"`); n != 1 {
		t.Errorf("the empty list offers %d ways to add a site, want 1", n)
	}

	site := p.activeSite("a.example", "kind", "wordpress", "php", "8.5")
	p.activeSite("b.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	list := p.get("/sites")
	wantText(t, "list", list, "a.example WordPress PHP 8.5 Disk: not known Active", "b.example Reverse proxy", "Add site")
	if !strings.Contains(list.body, `href="`+sitePath(site)+`"`) {
		t.Errorf("no link to the site: %s", list.body)
	}
	if polled(list) != "" {
		t.Error("the list polls although nothing is going on")
	}
}

func TestNewSiteDefaults(t *testing.T) {
	p := sitesPanel(t)
	page := p.get("/sites/new")
	want := url.Values{
		"domain": {""}, "www": {"on"}, "aliases": {""}, "kind": {"php"}, "php": {"8.5"},
		"public_dir": {"public"}, "laravel_dir": {"current/public"}, "proxy": {""},
	}
	if got := page.form("/sites"); !reflect.DeepEqual(got, want) {
		t.Errorf("form %v, want %v", got, want)
	}
	wantText(t, "form", page, "self-signed certificate", "does not install")

	// Such as a server that was set up by version 0.1.0. Only what is installed is offered.
	for want, versions := range map[string][]string{"8.4": {"8.4"}, "8.3": {"8.2", "8.3"}, "8.5": {"8.4", "8.5", "8.6"}} {
		p.hasPHP(versions...)
		if got := p.get("/sites/new").form("/sites").Get("php"); got != want {
			t.Errorf("with %q the default is %s, want %s", versions, got, want)
		}
	}
}

func TestTheProxyFormSaysWhatAnApplicationNeeds(t *testing.T) {
	p := signedIn(t)
	page := p.get("/sites/new")
	if wantText(t, "the form", page, "has to run as a service of its own, at a port below 32768."); !strings.Contains(page.body, `href="/docs/sites#a-reverse-proxy"`) {
		t.Error("no link to what it needs")
	}
	p = sitesPanel(t)
	wantText(t, "a name", p.createSite("domain", "a.example", "kind", "proxy", "proxy", "https://app.internal:8443", "any_certificate", "on"), "Whoever controls the DNS of app.internal can have it lead to other addresses, also inside of this server and its network.", "Its certificate is not checked")
	for _, target := range []string{"http://127.0.0.1:3000", "http://[::1]:3000", "http://localhost:3000"} {
		if page := p.createSite("domain", "a.example", "kind", "proxy", "proxy", target); !page.isQuestion() || strings.Contains(page.text(), "Whoever controls the DNS") {
			t.Errorf("%s: %s", target, page.text())
		}
	}
}

func TestCreateASiteOfEachKind(t *testing.T) {
	proxy, err := ident.ParseProxyTarget("http://127.0.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	php := func(v, preset string) *api.PHPSpec {
		return &api.PHPSpec{
			Version: version(v), Preset: preset,
			MemoryMB: 256, UploadMB: 64, MaxExecSec: 60, MaxInputVars: 3000, MaxChildren: 5,
		}
	}
	for name, tt := range map[string]struct {
		fields []string
		kind   api.SiteKind
		dir    string
		php    *api.PHPSpec
		proxy  *ident.ProxyTarget
	}{
		"php":       {[]string{"php", "8.3", "public_dir", ""}, api.KindPHP, "", php("8.3", "general"), nil},
		"wordpress": {nil, api.KindPHP, "public", php("8.5", "wordpress"), nil},
		"laravel":   {nil, api.KindPHP, "current/public", php("8.5", "laravel"), nil},
		"static":    {[]string{"public_dir", "dist"}, api.KindStatic, "dist", nil, nil},
		"proxy":     {[]string{"proxy", "http://127.0.0.1:3000"}, api.KindProxy, "", nil, &proxy},
	} {
		t.Run(name, func(t *testing.T) {
			p := sitesPanel(t)
			res := p.createSite(append([]string{"domain", " A.Example. ", "kind", name}, tt.fields...)...)
			if res.isQuestion() != (name == "proxy") {
				t.Fatalf("a question: %v\n%s", res.isQuestion(), res.text())
			}
			if res.isQuestion() {
				wantText(t, "the question", res, "All requests for a.example", "are passed on to http://127.0.0.1:3000")
				res = p.confirm(res)
			}
			site := p.site()
			if !res.redirectsTo(fmt.Sprintf("/jobs/%d", site.Job.ID)) {
				t.Fatalf("%d %q %s", res.StatusCode, res.Header.Get("Location"), res.text())
			}
			dir, err := ident.ParsePublicDir(tt.dir)
			if err != nil {
				t.Fatal(err)
			}
			want := api.SiteSpec{
				Domain: domain("a.example"), User: ident.DeriveSiteUser(domain("a.example")), Kind: tt.kind,
				Aliases: []ident.Domain{domain("www.a.example")}, PublicDir: dir, Enabled: true, PHP: tt.php, Proxy: tt.proxy,
				TLS: api.TLSSpec{Mode: api.TLSLetsEncrypt}, Network: api.NetworkSpec{Closed: true},
			}
			if !reflect.DeepEqual(site.Spec, want) {
				t.Errorf("spec %+v\nwant %+v", site.Spec, want)
			}
			if site.Job.Op != api.OpSiteApply || site.Job.Actor != "admin" || site.Job.Title != "Create a.example" {
				t.Errorf("job %+v", site.Job)
			}
			p.wantAudit(fmt.Sprintf("admin | site.apply | Create a.example | %s | queued as job %d", clientIP, site.Job.ID))
		})
	}
}

// The queue sleeps while there is nothing to do.
func TestANewSiteWakesTheQueue(t *testing.T) {
	p := sitesPanel(t)
	go p.Queue.Run(t.Context())
	first := p.createSite("domain", "a.example")
	for _, path := range []string{first.Header.Get("Location"), p.createSite("domain", "b.example").Header.Get("Location")} {
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(p.get(path).text(), "Succeeded"); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s does not end: %s", path, p.get(path).text())
			}
		}
	}
}

func TestWWWIsProposedForRegistrableDomains(t *testing.T) {
	for name, want := range map[string]string{
		"example.com":      "www.example.com",
		"Example.co.uk":    "www.example.co.uk",
		"a.test":           "www.a.test",
		"żółw.pl":          "www.xn--w-uga1v8h.pl",
		"shop.example.com": "",
		"www.example.com":  "",
		"example":          "",
		"":                 "",
	} {
		p := sitesPanel(t)
		res := p.get("/sites/new/www?www=on&domain=" + url.QueryEscape(name))
		if res.StatusCode != 200 || strings.Contains(res.body, "<html") {
			t.Fatalf("%q: %d %s", name, res.StatusCode, res.body)
		}
		_, err := ident.ParseDomain(name)
		label := "Also answer for " + want
		if want == "" && err != nil {
			label = "Also answer for the www. name" // no proposal until the domain is complete
		} else if want == "" {
			label = "" // nor a checkbox
		}
		checkbox := strings.Contains(res.body, `type="checkbox"`)
		if checkbox != (label != "") || !strings.HasPrefix(res.text(), label) || want == "" && strings.Contains(res.text(), "for www.") {
			t.Errorf("%q: %q with a checkbox: %v, want %q", name, res.body, checkbox, label)
		}
		if name == "" || name == "example" {
			continue // the form is not accepted
		}
		if res := p.createSite("domain", name); res.StatusCode != 303 {
			t.Fatalf("%q: %d %s", name, res.StatusCode, res.text())
		}
		var got string
		for _, alias := range p.site().Spec.Aliases {
			got += alias.String()
		}
		if got != want {
			t.Errorf("%q: alias %q, want %q", name, got, want)
		}
	}
}

// The domain cannot be changed later, so one that the agent refuses must not be saved. An
// alias can be longer, because no file is named after it.
func TestTheLongestDomain(t *testing.T) {
	name := func(n int) string { // a name of that length
		return strings.Repeat("a23456789.", 30)[:n-4] + "b.pl"
	}
	longest, longer := name(api.MaxSiteDomain), name(api.MaxSiteDomain+1)
	if len(longest) != api.MaxSiteDomain || len(longer) != api.MaxSiteDomain+1 {
		t.Fatal(len(longest), len(longer))
	}
	p := signedIn(t)
	create := func(domain, aliases string) response {
		t.Helper()
		return p.change(p.get("/sites/new"), "/sites", "domain", domain, "aliases", aliases, "kind", "static")
	}
	res := create(longer, "")
	if want := fmt.Sprintf("The domain of a site can have at most %d characters", api.MaxSiteDomain); res.StatusCode != 422 || !strings.Contains(res.errorAt("domain"), want) {
		t.Errorf("%d %q", res.StatusCode, res.errorAt("domain"))
	}
	if res.form("/sites").Get("domain") != longer {
		t.Error("the form does not have what was typed")
	}
	if p.jobs() > 0 {
		t.Error("the site was saved")
	}
	if res := create(longest, name(253)); res.StatusCode != 303 {
		t.Fatalf("%d %q %q", res.StatusCode, res.errorAt("domain"), res.errorAt("aliases"))
	}
	if spec := p.site().Spec; spec.Domain.String() != longest || len(spec.Aliases) != 1 {
		t.Errorf("%+v", spec)
	}
}

// The longest name that gets a www. name.
func TestTheLongestWWWName(t *testing.T) {
	domain := strings.Repeat("a", 63) + ".pl"
	if alias, ok := (&siteForm{Domain: domain}).proposedAlias(); !ok || alias.String() != "www."+domain {
		t.Errorf("%v %v", alias, ok)
	}
}

func TestWWWCanBeDeclined(t *testing.T) {
	p := sitesPanel(t)
	form := p.get("/sites/new").form("/sites")
	form.Del("www")
	form.Set("domain", "example.com")
	if res := p.submit("/sites", form); res.StatusCode != 303 || len(p.site().Spec.Aliases) != 0 {
		t.Errorf("%d, aliases %v", res.StatusCode, p.site().Spec.Aliases)
	}
	// The choice survives a change of the domain, also by way of a subdomain.
	if res := p.get("/sites/new/www?domain=example.com"); strings.Contains(res.body, " checked") {
		t.Errorf("it comes back: %s", res.body)
	}
	sub := p.get("/sites/new/www?www=on&domain=shop.example.com")
	if sub.inputs().Get("www") != "on" {
		t.Errorf("the choice is lost: %s", sub.body)
	}
}

func TestAliases(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "example.com", "aliases", "www.example.com, Example.ORG.\r\n  shop.example.com example.com\n")
	want := []ident.Domain{domain("www.example.com"), domain("example.org"), domain("shop.example.com")}
	if got := p.site().Spec.Aliases; !slices.Equal(got, want) {
		t.Errorf("aliases %v, want %v", got, want)
	}
	many := make([]string, 60)
	for i := range many {
		many[i] = fmt.Sprintf("a%d.example", i)
	}
	if res := p.createSite("domain", "b.example", "aliases", strings.Join(many, " ")); !strings.Contains(res.errorAt("aliases"), "at most 50") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// Otherwise the site is stored, its job fails, and somebody has to delete it again.
func TestTheDomainOfThePanelIsNoSite(t *testing.T) {
	p := newServerPanel(t)
	p.status.Panel = domain("a.example")
	jobs := p.jobs()
	const reason = "is the domain of the panel"
	for field, fields := range map[string][]string{
		"domain":  {"domain", "A.example"},
		"aliases": {"domain", "b.example", "aliases", "c.example a.example"},
	} {
		if res := p.createSite(fields...); res.StatusCode != 422 || !strings.Contains(res.errorAt(field), "a.example "+reason) {
			t.Errorf("%s: %d %s", field, res.StatusCode, res.text())
		}
	}
	p.status.Panel = domain("www.b.example")
	if res := p.createSite("domain", "b.example"); res.StatusCode != 422 || !strings.Contains(res.errorAt("www"), reason) {
		t.Errorf("proposed alias: %d %s", res.StatusCode, res.text())
	}
	if p.jobs() != jobs {
		t.Error("a refused site left a job")
	}
	site := p.activeSite("c.example")
	if res := p.panel.change(p.get(sitePath(site)+"/settings"), sitePath(site)+"/settings", "aliases", "www.b.example"); res.StatusCode != 422 || !strings.Contains(res.errorAt("aliases"), reason) {
		t.Errorf("settings: %d %s", res.StatusCode, res.text())
	}
	p.silent[api.OpServerStatus] = true // the agent looks again when it applies the site
	if res := p.createSite("domain", "www.b.example"); res.StatusCode != 303 {
		t.Errorf("without an answer: %d %s", res.StatusCode, res.text())
	}
}

func TestTakenNamesAreAnErrorAtTheirField(t *testing.T) {
	p := sitesPanel(t)
	p.activeSite("a.example")
	jobs, audited := p.jobs(), len(p.audited())
	for name, tt := range map[string]struct{ domain, aliases, field, taken string }{
		"domain":             {"A.EXAMPLE", "", "domain", "a.example"},
		"domain is an alias": {"WWW.a.example", "", "domain", "www.a.example"},
		"alias is a domain":  {"b.example", "a.Example", "aliases", "a.example"},
		"alias is an alias":  {"b.example", "c.example Www.A.example", "aliases", "www.a.example"},
	} {
		res := p.createSite("domain", tt.domain, "aliases", tt.aliases, "kind", "static", "public_dir", "dist")
		if got, want := res.errorAt(tt.field), tt.taken+" already belongs to the site a.example."; res.StatusCode != 422 || got != want {
			t.Errorf("%s: %d %q, want %q", name, res.StatusCode, got, want)
		}
		if form := res.form("/sites"); form.Get("domain") != tt.domain || form.Get("aliases") != tt.aliases || form.Get("kind") != "static" || form.Get("public_dir") != "dist" {
			t.Errorf("%s: the form forgot something: %v", name, form)
		}
	}
	// The alias that the form adds by itself. Its field is the checkbox.
	p.activeSite("sub.other.example", "aliases", "www.d.example")
	jobs++
	audited++
	if res := p.createSite("domain", "d.example"); !strings.Contains(res.errorAt("www"), "www.d.example already belongs to the site sub.other.example") {
		t.Errorf("proposed alias: %d %s", res.StatusCode, res.text())
	}
	if p.jobs() != jobs || len(p.audited()) != audited {
		t.Errorf("a refused site left something: %d jobs, audit %q", p.jobs(), p.audited())
	}
}

func TestFieldErrorsKeepTheOtherFields(t *testing.T) {
	p := sitesPanel(t)
	for name, tt := range map[string]struct {
		field, message string
		fields         []string
	}{
		"no domain":  {"domain", "a domain name is required", []string{"domain", ""}},
		"URL":        {"domain", "without http://", []string{"domain", "https://a.example"}},
		"alias":      {"aliases", "bad_name", []string{"aliases", "ok.example bad_name.example"}},
		"directory":  {"public_dir", "..", []string{"public_dir", "../etc"}},
		"of panel":   {"public_dir", "belongs to the panel", []string{"public_dir", ".sp/tmp"}},
		"laravel":    {"laravel_dir", "..", []string{"kind", "laravel", "laravel_dir", "../etc"}},
		"proxy":      {"proxy", "http://", []string{"kind", "proxy", "proxy", "127.0.0.1"}},
		"no version": {"php", "Choose a PHP version", []string{"php", ""}},
		"version":    {"php", "8.2 is not installed", []string{"php", "8.2"}},
		"kind":       {"kind", "Choose", []string{"kind", "ruby"}},
	} {
		sent := p.get("/sites/new").form("/sites")
		sent.Del("www")
		for k, v := range map[string]string{"domain": "a.example", "aliases": "x.example", "public_dir": "web", "laravel_dir": "app", "proxy": "http://127.0.0.1:1"} {
			sent.Set(k, v)
		}
		for pair := range slices.Chunk(tt.fields, 2) {
			sent.Set(pair[0], pair[1])
		}
		res := p.submit("/sites", sent)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt(tt.field), tt.message) {
			t.Errorf("%s: %d %q, want %q", name, res.StatusCode, res.errorAt(tt.field), tt.message)
		}
		got := res.form("/sites")
		if tt.field == "php" || tt.field == "kind" { // cannot keep what is not on offer
			sent.Del(tt.field)
			got.Del(tt.field)
		}
		if !reflect.DeepEqual(got, sent) {
			t.Errorf("%s: the form is now %v, was %v", name, got, sent)
		}
	}
	// What does not apply is not checked either. Without JavaScript it is sent.
	if res := p.createSite("domain", "a.example", "kind", "static", "proxy", "nonsense", "php", "1.0", "laravel_dir", ".."); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if res := p.createSite("domain", "https://b.example", "kind", "proxy", "proxy", "x"); res.errorAt("domain") == "" || res.errorAt("proxy") == "" {
		t.Errorf("not all errors at once: %s", res.text())
	}
}

func TestOverview(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example", "php", "8.5", "public_dir", "web")
	page := p.get(sitePath(site))
	wantText(t, "overview", page, "Active", "PHP application, PHP 8.5", site.Spec.User.String(), "/var/www/a.example",
		"/var/www/a.example/web", "/var/log/simple-panel/sites/a.example")
	for _, link := range []string{"https://a.example", "https://www.a.example", "http://a.example", "http://www.a.example"} {
		if !strings.Contains(page.body, `href="`+link+`"`) {
			t.Errorf("no link to %s", link)
		}
	}
	proxy := p.activeSite("b.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	wantText(t, "proxy", p.get(sitePath(proxy)), "http://127.0.0.1:3000")

	for _, path := range []string{"/sites/99", "/sites/x", "/sites/99/settings", "/sites/99/server"} {
		if res := p.get(path); res.StatusCode != 404 || !strings.Contains(res.text(), "This site does not exist") {
			t.Errorf("%s: %d %s", path, res.StatusCode, res.text())
		}
	}
}

func TestTabs(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	for _, tab := range siteTabs {
		res := p.get(sitePath(site) + tab.Path)
		// In the tabs and the history of a browser, only the title tells one page from another.
		if !strings.Contains(res.body, "<title>"+texts.InEnglish(tab.Label)+" · a.example · simple-panel</title>") {
			t.Errorf("%s has another title: %s", tab.Label, res.body[:min(600, len(res.body))])
		}
		var current []string
		for n := range res.nodes() {
			if n.Data == "a" && attr(n, "aria-current") == "page" && strings.HasPrefix(attr(n, "href"), "/sites/") {
				current = append(current, attr(n, "href"))
			}
		}
		if res.StatusCode != 200 || !slices.Equal(current, []string{sitePath(site) + tab.Path}) {
			t.Errorf("%s: %d, current %q", tab.Label, res.StatusCode, current)
		}
		for _, other := range siteTabs {
			if !strings.Contains(res.body, `href="`+sitePath(site)+other.Path+`"`) {
				t.Errorf("%s has no link to %s", tab.Label, other.Label)
			}
		}
	}
}

func TestStateOnTheServer(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	const again = "Apply the settings again"
	for name, tt := range map[string]struct {
		state  any
		err    error
		want   string
		repair bool
	}{
		"in order": {api.SiteState{Exists: true}, nil, "matches the settings", false},
		"the same": {api.SiteState{Exists: true, Applied: site.Spec.Fingerprint()}, nil, "matches the settings", false},
		"another":  {api.SiteState{Exists: true, Applied: "x"}, nil, "So the settings that the panel shows are not in force, also those under PHP, Certificate, Access and Network.", true},
		"busy":     {api.SiteState{Exists: true, Busy: true}, nil, "is being changed", false},
		"missing":  {api.SiteState{}, nil, "does not exist on the server", false},
		"drift":    {api.SiteState{Exists: true, Drift: []string{"/etc/<b> was changed"}}, nil, "/etc/<b> was changed", true},
		"attention": {api.SiteState{Exists: true, Attention: "The last change was interrupted."}, nil,
			"The last change was interrupted.", true},
		"error": {nil, rpc.Failed("cannot read a secret file", nil), "could not check", false},
		"dies":  {nil, fmt.Errorf("hang up"), "cannot reach its agent", false},
	} {
		p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
			if op == api.OpBackupList { // of a site that is missing
				return api.BackupList{}, nil
			}
			if op == api.OpProgramsStatus { // the server can have some that the panel does not list
				return api.ProgramsStatus{}, nil
			}
			if op != api.OpSiteStatus {
				return nil, nil // the rows ask something else
			}
			if string(req) != `{"Domain":"a.example"}` {
				t.Errorf("%s: %s", name, req)
			}
			return tt.state, tt.err
		})
		res := p.get(sitePath(site)+"/server", "HX-Request", "true")
		if res.StatusCode != 200 || strings.Contains(res.body, "<html") || strings.Contains(res.body, "secret") {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.body)
		}
		wantText(t, name, res, tt.want)
		if strings.Contains(res.text(), "is lost") {
			t.Errorf("%s: warns of a loss that there is not: %s", name, res.text())
		}
		if got := strings.Contains(res.text(), again); got != tt.repair {
			t.Errorf("%s: offers to repair: %v", name, got)
		}
	}
}

// A new site answers with an error of nginx, which does not say what is missing.
func TestASiteWithoutFilesSaysWhatToDoNext(t *testing.T) {
	p := sitesPanel(t)
	state := api.SiteState{Exists: true, Empty: true}
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpPHPList {
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		}
		return state, nil
	})
	site, static := p.activeSite("a.example"), p.activeSite("b.example", "kind", "static")
	page := p.get(sitePath(site) + "/server")
	wantText(t, "PHP", page, "no files yet", "Add your SSH key", "/var/www/a.example/public", "create a database", "such as a mail server at 127.0.0.1 , PostgreSQL or a Redis of your own, allow that . Until then it gets \"Connection refused\" or \"Could not connect to server\" there.")
	if !strings.Contains(page.body, `href="`+sitePath(site)+`/network"`) {
		t.Errorf("no way to its network: %s", page.body)
	}
	if !strings.Contains(page.body, `href="`+sitePath(site)+`/ssh"`) || !strings.Contains(page.body, `href="`+sitePath(site)+`/databases"`) {
		t.Errorf("no way there: %s", page.body)
	}
	if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Network = api.NetworkSpec{} }, "Open it", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	if page := p.get(sitePath(site) + "/server"); !strings.Contains(page.text(), "no files yet") || strings.Contains(page.text(), "allow that") {
		t.Errorf("an open site needs nothing to be allowed: %s", page.text())
	}
	if page := p.get(sitePath(static) + "/server"); !strings.Contains(page.text(), "no files yet") || strings.Contains(page.text(), "database") || strings.Contains(page.text(), "mail server") {
		t.Errorf("static files: %s", page.text())
	}
	wantText(t, "Laravel", p.get(sitePath(p.activeSite("c.example", "kind", "laravel"))+"/server"), "Put the project into /var/www/c.example/current , so that artisan", "Laravel step by step")
	state.Empty = false
	// The page SSH leads there for as long as the site exists.
	for kind, link := range map[string]string{"wordpress": `href="/docs/wordpress"`, "laravel": `href="/docs/laravel"`, "php": "", "static": ""} {
		page := p.get(sitePath(p.activeSite(kind+".example", "kind", kind)) + "/ssh")
		if got := strings.Contains(page.body, link) && link != ""; got != (link != "") || link == "" && strings.Contains(page.body, "step by step") {
			t.Errorf("%s: a link to the documentation: %v", kind, got)
		}
		if got := strings.Contains(page.body, `href="/docs/deployment"`); got != (kind != "static") {
			t.Errorf("%s: a link to the page about deployments: %v", kind, got)
		}
	}
	state.Empty = true
	state.Attention = "The last change was interrupted."
	if page := p.get(sitePath(site) + "/server"); strings.Contains(page.text(), "no files yet") {
		t.Errorf("there is something else to do first: %s", page.text())
	}
	state = api.SiteState{Exists: true}
	if page := p.get(sitePath(site) + "/server"); strings.Contains(page.text(), "no files yet") {
		t.Errorf("it has files: %s", page.text())
	}
}

// Whoever has changed a file by hand has to know that the button takes that back, and where it
// would stay.
func TestTheButtonSaysThatItReplacesWhatWasChanged(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) {
		return api.SiteState{Exists: true, Drift: []string{"/etc/x.conf was changed"}, ByHand: []string{"/etc/x.conf"}}, nil
	})
	wantText(t, "overview", p.get(sitePath(site)+"/server"), "Apply the settings again", "changed by hand is lost", "/etc/nginx/simple-panel.d/a.example/*.conf")
	wantText(t, "forms", p.get(sitePath(site)+"/changed-by-hand"), "/etc/nginx/simple-panel.d/a.example/*.conf")
}

func TestFormsNameWhatTheyReplace(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/changed-by-hand"
	for _, tab := range []string{"settings", "php", "tls", "access", "network"} {
		asks := path
		if tab == "access" { // which says it with what else is there, see TestThePasswordOfASiteIsNotCertainWithADoubt
			asks = sitePath(site) + "/access/now"
		}
		if page := p.get(sitePath(site) + "/" + tab); !strings.Contains(page.body, `hx-get="`+asks+`"`) {
			t.Errorf("%s does not ask", tab)
		}
	}
	state := api.SiteState{Exists: true}
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("no", nil) })
	wantText(t, "not known", p.get(path, "HX-Request", "true"), "not known whether somebody has changed files")
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return state, nil })
	if res := p.get(path, "HX-Request", "true"); res.StatusCode != 200 || res.text() != "" {
		t.Errorf("nothing was changed: %d %s", res.StatusCode, res.text())
	}
	state.ByHand = []string{"/etc/x/<b>.conf"}
	wantText(t, "changed", p.get(path, "HX-Request", "true"), "these changes are lost", "/etc/x/<b>.conf")
}

// The agent compares the server with what it applied last, which is not what the
// panel has stored after a failed change.
func TestStateOnTheServerAfterAFailure(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	p.post(sitePath(site)+"/apply", "version", p.version())
	p.finish(store.JobFailed, "message")
	res := p.get(sitePath(site) + "/server")
	wantText(t, "healthy", res, "before the job that failed")
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) {
		return api.SiteState{Exists: true, Applied: p.site().Spec.Fingerprint()}, nil
	})
	wantText(t, "only the end failed", p.get(sitePath(site)+"/server"), "The server has the settings that the panel shows, but the job has failed")
	p.hasPHP("8.3", "8.4", "8.5")
	if strings.Contains(res.text(), "matches the settings") {
		t.Errorf("the server is said to have the new settings: %s", res.text())
	}
	// It may have been complete when the panel lost sight of it.
	p.post(sitePath(site)+"/apply", "version", p.version())
	p.finish(store.JobInterrupted, "")
	wantText(t, "interrupted", p.get(sitePath(site)+"/server"), "may or may not")
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) {
		return api.SiteState{Exists: true, Drift: []string{"x is missing"}}, nil
	})
	if res := p.get(sitePath(site) + "/server"); strings.Contains(res.text(), "Apply the settings again") {
		t.Errorf("a second button for the same: %s", res.text())
	}
	// A deletion changes no settings, so they are the same before and after it.
	p.post(sitePath(site)+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
	p.finish(store.JobFailed, "message")
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) {
		return api.SiteState{Exists: true, Applied: p.site().Spec.Fingerprint()}, nil
	})
	wantText(t, "a deletion that failed", p.get(sitePath(site)+"/server"), "before the job that failed")
}

// All other tests give the agent another time.
func TestHowLongAPageWaits(t *testing.T) {
	s := newServer(newPanel(t).Deps)
	if wait := s.agentTimeout; wait < time.Second || wait > 5*time.Second {
		t.Errorf("a page waits for %s: the agent needs a moment, and nobody waits for long", wait)
	}
	for op, wait := range s.overviewLimits {
		if wait <= s.agentTimeout || wait > 10*time.Second {
			t.Errorf("the overview waits for %s for %s", op, wait)
		}
	}
}

func TestPagesLoadWithoutTheAgent(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example", "php", "8.5")
	p.agentTimeout = 50 * time.Millisecond
	hang := make(chan struct{})
	defer close(hang)
	for name, h := range map[string]func(string, json.RawMessage, rpc.Progress) (any, error){
		"hangs": func(string, json.RawMessage, rpc.Progress) (any, error) { <-hang; return nil, nil },
		"dies":  func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, fmt.Errorf("hang up") },
	} {
		p.setAgent(h)
		start := time.Now()
		wantText(t, name, p.get("/sites"), "a.example")
		wantText(t, name, p.get(sitePath(site)), "Active", "PHP application, PHP 8.5")
		says := map[string]string{"hangs": "The server agent did not answer in time.", "dies": "The panel cannot reach its agent"}[name]
		wantText(t, name, p.get(sitePath(site)+"/server"), says)

		form := p.get("/sites/new")
		wantText(t, name, form, says)
		settings := p.get(sitePath(site) + "/settings")
		wantText(t, name, settings, says)
		if got := settings.form(sitePath(site) + "/settings").Get("php"); got != "8.5" {
			t.Errorf("%s: the settings lose the version: %q", name, got)
		}
		if res := p.createSite("domain", name+"-php.example"); !strings.Contains(res.errorAt("php"), "Choose a PHP version") {
			t.Errorf("%s: PHP site without a version: %d %s", name, res.StatusCode, res.text())
		}
		question := p.createSite("domain", name+".example", "kind", "static")
		wantText(t, name, question, "not known whether the server has a site "+name+".example already")
		if res := p.confirm(question); res.StatusCode != 303 {
			t.Errorf("%s: static site: %d %s", name, res.StatusCode, res.text())
		}
		// The form was loaded when the agent still answered.
		if res := p.confirm(p.createSite("domain", name+"-old.example", "php", "8.4")); res.StatusCode != 303 {
			t.Errorf("%s: known version: %d %s", name, res.StatusCode, res.text())
		}
		if d := time.Since(start); d > 30*time.Second { // nothing ends the wait of the agent before the test does
			t.Errorf("%s: took %v", name, d)
		}
	}
	p.agentTimeout = time.Minute
	p.hasPHP()
	wantText(t, "no PHP", p.get("/sites/new"), "No PHP version is installed")
}

func TestSettings(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example", "php", "8.4", "aliases", "old.example")
	// Another tab will change the limits. The settings must keep them.
	if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(s *api.SiteSpec) { s.PHP.MemoryMB = 512 }, "", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")

	path := sitePath(site) + "/settings"
	form := p.get(path).form(path)
	want := url.Values{
		"aliases": {"www.a.example\nold.example"}, "kind": {"php"}, "php": {"8.4"}, "public_dir": {"public"},
		"laravel_dir": {"current/public"}, "proxy": {""}, "enabled": {"on"}, "version": {p.version()},
	}
	if !reflect.DeepEqual(form, want) {
		t.Errorf("form %v, want %v", form, want)
	}
	form.Set("aliases", "new.example")
	form.Set("php", "8.5")
	form.Set("public_dir", "web")
	form.Del("enabled")
	res := p.submit(path, form)
	wantText(t, "the question", res, "This changes a.example: Everybody can see what is in /var/www/a.example/web")
	res = p.confirm(res)
	site = p.site()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", site.Job.ID)) {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if s := site.Spec; len(s.Aliases) != 1 || s.Aliases[0] != domain("new.example") || s.PHP.Version != version("8.5") ||
		s.PHP.MemoryMB != 512 || s.PublicDir.String() != "web" || s.Enabled {
		t.Errorf("spec %+v %+v", s, s.PHP)
	}
	p.wantAudit(fmt.Sprintf("admin | site.apply | Change a.example | %s | queued as job %d", clientIP, site.Job.ID))
	p.finish(store.JobSucceeded, "")
	wantText(t, "disabled", p.get(sitePath(site)), "Disabled")
}

func TestTheKindCanChange(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/settings"
	change := func(fields ...string) api.SiteSpec {
		t.Helper()
		form := p.get(path).form(path)
		for pair := range slices.Chunk(fields, 2) {
			form.Set(pair[0], pair[1])
		}
		if res := p.confirm(p.submit(path, form)); res.StatusCode != 303 {
			t.Fatalf("%v: %d %s", fields, res.StatusCode, res.text())
		}
		p.finish(store.JobSucceeded, "")
		return p.site().Spec
	}
	if s := change("kind", "proxy", "proxy", "http://127.0.0.1:3000"); s.Kind != api.KindProxy || s.PHP != nil || s.Proxy == nil {
		t.Errorf("proxy: %+v", s)
	}
	if s := change("kind", "laravel"); s.Kind != api.KindPHP || s.Proxy != nil || s.PHP == nil || s.PHP.Preset != api.PresetLaravel ||
		s.PHP.MemoryMB != 256 || s.PublicDir.String() != "current/public" {
		t.Errorf("laravel: %+v %+v", s, s.PHP)
	}
	if got := p.get(path).form(path); got.Get("kind") != "laravel" || got.Get("laravel_dir") != "current/public" || got.Get("public_dir") != "public" {
		t.Errorf("form of the Laravel site: %v", got)
	}
}

func TestSettingsErrors(t *testing.T) {
	p := sitesPanel(t)
	p.activeSite("a.example")
	site := p.activeSite("b.example")
	path := sitePath(site) + "/settings"
	jobs := p.jobs()
	for aliases, want := range map[string]string{
		"A.example": "a.example already belongs to the site a.example.",
		"https://x": "without http://",
	} {
		form := p.get(path).form(path)
		form.Set("aliases", aliases)
		form.Set("public_dir", "web")
		res := p.submit(path, form)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt("aliases"), want) {
			t.Errorf("%s: %d %q", aliases, res.StatusCode, res.errorAt("aliases"))
		}
		if got := res.form(path); !reflect.DeepEqual(got, form) {
			t.Errorf("%s: form %v, want %v", aliases, got, form)
		}
	}
	if p.jobs() != jobs {
		t.Error("a refused change started a job")
	}
}

func TestAFailedJobNeedsAttention(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "a.example", "php", "8.4")
	p.finish(store.JobFailed, "nginx rejected <it>")
	site := p.site()
	wantText(t, "list", p.get("/sites"), "Needs attention")
	for _, tab := range siteTabs {
		page := p.get(sitePath(site) + tab.Path)
		wantText(t, texts.InEnglish(tab.Label), page, "Needs attention", "nginx rejected <it>", "Try again")
		if !strings.Contains(page.body, fmt.Sprintf(`href="/jobs/%d"`, site.Job.ID)) {
			t.Errorf("%s: no link to the job", tab.Label)
		}
	}
	// It can be corrected, or repeated as it is stored.
	path := sitePath(site) + "/settings"
	form := p.get(path).form(path)
	form.Set("php", "8.5")
	p.hasNoSites()
	p.agree(p.submit(path, form))
	p.finish(store.JobFailed, "again")

	res := p.submit(sitePath(site)+"/apply", p.get(sitePath(site)).form(sitePath(site)+"/apply"))
	retried := p.site()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", retried.Job.ID)) || retried.Job.Op != api.OpSiteApply {
		t.Fatalf("%d %+v", res.StatusCode, retried.Job)
	}
	var sent api.SiteSpec
	if err := json.Unmarshal(retried.Job.Payload, &sent); err != nil || sent.PHP.Version != version("8.5") {
		t.Errorf("retried %s", retried.Job.Payload)
	}
	p.wantAudit(fmt.Sprintf("admin | site.apply | Apply the settings of a.example | %s | queued as job %d", clientIP, retried.Job.ID))
	p.finish(store.JobSucceeded, "")
	p.hasPHP("8.3", "8.4", "8.5")
	if page := p.get(sitePath(site)); strings.Contains(page.text(), "Try again") || !strings.Contains(page.text(), "Active") {
		t.Errorf("after the success: %s", page.text())
	}
}

func TestAnInterruptedJobNeedsAttention(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "a.example")
	p.finish(store.JobInterrupted, "")
	wantText(t, "overview", p.get(sitePath(p.site())), "Needs attention", "was cut off", "Try again")
}

func TestAWorkingSiteIsReadOnly(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "a.example")
	site := p.site()
	path := sitePath(site)
	jobs := p.jobs()
	wantText(t, "overview", p.get(path), "Working", "Create a.example")
	settings := p.get(path + "/settings")
	wantText(t, "settings", settings, "cannot be changed until")
	if fields := settings.form(path + "/settings"); len(fields) != 0 {
		t.Errorf("the settings can be edited: %v", fields)
	}
	if fields := settings.form(path + "/delete"); len(fields) != 0 {
		t.Errorf("the site can be deleted: %v", fields)
	}
	for _, res := range []response{
		p.post(path+"/settings", "version", p.version(), "kind", "static"),
		p.post(path+"/apply", "version", p.version()),
		p.post(path+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code()),
	} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "has not ended yet") {
			t.Errorf("%d %s", res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("a job was added")
	}
}

// Every page that asks for something again and again while a job runs.
func TestWaitingDoesNotKeepTheSessionAlive(t *testing.T) {
	for _, page := range []string{"/sites", "/sites/1", "/php"} {
		p := sitesPanel(t)
		p.createSite("domain", "a.example")
		if res := p.post("/php/install", "php", "8.2"); res.StatusCode != 303 {
			t.Fatalf("%d %s", res.StatusCode, res.text())
		}
		waits := false
		for n := range p.get(page).nodes() {
			if strings.HasPrefix(attr(n, "hx-trigger"), "every ") {
				waits = true
				p.wantSessionToEnd(attr(n, "hx-get"))
			}
		}
		if !waits {
			t.Errorf("%s does not wait", page)
		}
	}
}

func TestPagesReloadWhenAJobEnds(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "a.example")
	p.createSite("domain", "b.example")
	sites, err := p.Store.Sites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waits := func(page response) string {
		for n := range page.nodes() {
			if attr(n, "hx-trigger") == "every 2s" {
				return attr(n, "hx-get")
			}
		}
		return ""
	}
	urls := []string{waits(p.get("/sites")), waits(p.get(sitePath(sites[0])))}
	reloads := func() (n int) {
		for _, url := range urls {
			res := p.get(url, "HX-Request", "true")
			switch {
			case res.StatusCode == 204:
			case res.StatusCode == 200 && res.Header.Get("HX-Refresh") == "true":
				n++
			default:
				t.Errorf("%q: %d %v", url, res.StatusCode, res.Header)
			}
		}
		return n
	}
	if n := reloads(); n != 0 {
		t.Errorf("%d of the pages reload while the jobs wait", n)
	}
	p.finish(store.JobSucceeded, "")
	if n := reloads(); n != 2 {
		t.Errorf("%d of the pages reload after the end, want both", n)
	}
	if waits(p.get(sitePath(sites[0]))) != "" {
		t.Error("the page goes on waiting")
	}
	if waits(p.get("/sites")) == "" {
		t.Error("the list does not wait for the other site")
	}
}

func TestDeleteASite(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/delete"
	page := p.get(sitePath(site) + "/settings")
	wantText(t, "settings", page, "This deletes the site with everything in it, after a last backup. The next page says all that is lost")
	if form := page.form(path); !form.Has("confirm_domain") || form.Has(codeField) {
		t.Errorf("form %v", form)
	}
	// The browser refuses a wrong name, which would otherwise use up the code.
	if !strings.Contains(page.body, `pattern="\s*a\.example\s*"`) {
		t.Errorf("the browser does not check the name: %s", page.body)
	}
	jobs := p.jobs()

	unused := p.code()
	for _, tt := range []struct {
		domain, code string
		status       int
		want         string
	}{
		{"a.example", "", 200, "enter a new code"},
		{"a.example", "000000", 422, "Wrong code"},
		{"", unused, 422, "Enter a.example to delete"},
		{"b.example", unused, 422, "Enter a.example to delete"},
		{"b.example", "", 422, "Enter a.example to delete"}, // nor is it asked for
	} {
		res := p.post(path, "version", p.version(), "confirm_domain", tt.domain, codeField, tt.code)
		if res.StatusCode != tt.status || !strings.Contains(res.text(), tt.want) {
			t.Errorf("%q, %q: %d %s", tt.domain, tt.code, res.StatusCode, res.text())
		}
		if res.isQuestion() || res.errorAt(codeField) != "" {
			wantText(t, "the question", res, "This deletes the site a.example with all files in /var/www/a.example, its logs and its system user.", "There are no backups on this server yet")
		} else if strings.Contains(res.body, `id="delete">`) {
			t.Errorf("%q: the form is folded: %s", tt.domain, res.body)
		}
	}
	if res := p.post("/sites/99/delete", codeField, unused); res.StatusCode != 404 {
		t.Errorf("unknown site: %d", res.StatusCode)
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
	if p.jobs() != jobs {
		t.Fatal("deleted without a confirmation")
	}

	res := p.post(path, "version", p.version(), "confirm_domain", " A.example ", codeField, p.code())
	deleting := p.site()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", deleting.Job.ID)) || deleting.Job.Op != api.OpSiteDelete {
		t.Fatalf("%d %+v", res.StatusCode, deleting.Job)
	}
	p.wantAudit(fmt.Sprintf("admin | site.delete | Delete a.example | %s | queued as job %d", clientIP, deleting.Job.ID))

	// Another attempt goes the same way, not to site.apply.
	p.finish(store.JobFailed, "/var/www/a.example is a mount point")
	failed := p.get(sitePath(site))
	wantText(t, "failed", failed, "Needs attention", "is a mount point", "Delete again")
	if strings.Contains(failed.text(), "Try again") {
		t.Error("a failed deletion offers to apply the site")
	}
	p.post(path, "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
	p.finish(store.JobSucceeded, "")
	if res := p.get(sitePath(site)); res.StatusCode != 404 {
		t.Errorf("the site is still there: %d", res.StatusCode)
	}
	wantText(t, "list", p.get("/sites"), "No sites yet")
}

func TestJobPagesLeadToTheSite(t *testing.T) {
	p := sitesPanel(t)
	job := p.createSite("domain", "a.example").Header.Get("Location")
	site := p.site()
	link := func(res response, href string) bool { return strings.Contains(res.body, `href="`+href+`"`) }
	if link(p.get(job), sitePath(site)) {
		t.Error("the page of a waiting job leads away")
	}
	p.finish(store.JobSucceeded, "")
	for _, path := range []string{job, job + "/progress"} {
		if res := p.get(path); !link(res, sitePath(site)) {
			t.Errorf("%s does not lead to the site: %s", path, res.text())
		}
	}
	job = p.post(sitePath(site)+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code()).Header.Get("Location")
	p.finish(store.JobSucceeded, "")
	if res := p.get(job + "/progress"); !link(res, "/sites") {
		t.Errorf("after the deletion: %s", res.text())
	}
}

// change fills in the settings form of a page and sends it.
func (p *panel) change(page response, path string, fields ...string) response {
	p.t.Helper()
	form := page.form(path)
	for pair := range slices.Chunk(fields, 2) {
		if form.Set(pair[0], pair[1]); pair[1] == "-" {
			form.Del(pair[0])
		}
	}
	return p.submit(path, form)
}

func TestAnOldFormDoesNotUndoAChange(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example", "php", "8.4")
	path := sitePath(site) + "/settings"
	a, b := p.get(path), p.get(path)
	if res := p.confirmed(a, path, "enabled", "-", "php", "8.5", "aliases", "new.example"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	want := p.site().Spec

	for _, step := range []string{"during the change", "after it"} {
		jobs, audited := p.jobs(), len(p.audited())
		res := p.change(b, path, "public_dir", "web")
		if res.StatusCode != 409 {
			t.Errorf("%s: %d", step, res.StatusCode)
		}
		wantText(t, step, res, "This site was changed meanwhile", "new.example")
		if got := p.site().Spec; !reflect.DeepEqual(got, want) || p.jobs() != jobs || len(p.audited()) != audited {
			t.Errorf("%s: spec %+v %+v", step, got, got.PHP)
		}
		// What the form had is still there, next to what it is now.
		for field, had := range map[string]string{
			"public_dir": "web", "php": "8.4", "aliases": "www.a.example", "enabled": "enabled",
		} {
			if !strings.Contains(res.errorAt(field), had) {
				t.Errorf("%s: %s: %q lacks %q", step, field, res.errorAt(field), had)
			}
		}
		if res.errorAt("kind") != "" {
			t.Errorf("%s: a note at a field that is the same: %s", step, res.errorAt("kind"))
		}
		// To load it again would send the form again.
		if strings.Contains(res.body, "/sites/wait") {
			t.Errorf("%s: the answer reloads itself", step)
		}
		if step == "after it" { // the new form works
			if got := res.form(path); got.Get("php") != "8.5" || got.Get("public_dir") != "public" || got.Has("enabled") {
				t.Errorf("the form has %v, want the current settings", got)
			}
			if res := p.confirmed(res, path, "public_dir", "web"); res.StatusCode != 303 {
				t.Errorf("the second attempt: %d", res.StatusCode)
			}
			if s := p.site().Spec; s.Enabled || s.PublicDir.String() != "web" || s.PHP.Version != version("8.5") {
				t.Errorf("spec %+v", s)
			}
			break
		}
		p.finish(store.JobSucceeded, "")
	}
}

// What the page only shows for another kind of site must not hold a note.
func TestNotesAboutAnotherKindAreVisible(t *testing.T) {
	p := sitesPanel(t)
	p.confirm(p.createSite("domain", "a.example", "kind", "proxy", "proxy", "https://10.0.0.7:8443", "any_certificate", "on"))
	p.finish(store.JobSucceeded, "")
	path := sitePath(p.site()) + "/settings"
	old := p.get(path)
	if res := p.confirmed(old, path, "kind", "static", "public_dir", "web"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")

	res := p.change(old, path, "proxy", "https://10.0.0.8:8443")
	if res.StatusCode != 409 {
		t.Errorf("%d", res.StatusCode)
	}
	wantText(t, "an old form", res, "Your form had: Reverse proxy", "Forward requests to: https://10.0.0.8:8443", "Accept any certificate: yes")
	for n := range res.nodes() {
		if kinds := attr(n, "data-kinds"); kinds != "" && !slices.Contains(strings.Fields(kinds), "static") {
			for d := range n.Descendants() {
				if strings.HasSuffix(attr(d, "id"), "-error") || strings.Contains(d.Data, "10.0.0.8") {
					t.Errorf("the hidden part for %s has a note: %s", kinds, d.Data)
				}
			}
		}
	}
	// Two kinds of PHP share their fields, and those of a proxy are compared as well.
	form := siteForm{Kind: "wordpress", PHP: "8.4", PublicDir: "public"}
	form.noteDifferences(siteForm{Kind: "laravel", PHP: "8.5", LaravelDir: "current/public"})
	if texts.InEnglish(form.Errors["php"]) != "Your form had: 8.5" || len(form.Hidden) != 1 || texts.InEnglish(form.Hidden[0]) != "Public directory of Laravel: current/public" {
		t.Errorf("%+v", form)
	}
	form = siteForm{Kind: "proxy", Proxy: "https://a.example:443"}
	form.noteDifferences(siteForm{Kind: "proxy", Proxy: "https://a.example:443", AnyCertificate: true})
	if len(form.Errors) != 1 || texts.InEnglish(form.Errors["any_certificate"]) != "Your form had this turned on." || form.Hidden != nil {
		t.Errorf("%+v", form)
	}
}

// The parts of the form and kindFields must agree.
func TestKindFieldsAreThoseOfTheForm(t *testing.T) {
	p := sitesPanel(t)
	got := map[string][]string{}
	for n := range p.get("/sites/new").nodes() {
		for kind := range strings.FieldsSeq(attr(n, "data-kinds")) {
			for d := range n.Descendants() {
				within := d.Parent // the innermost part is the one that counts
				for attr(within, "data-kinds") == "" {
					within = within.Parent
				}
				if name := attr(d, "name"); name != "" && within == n {
					got[kind] = append(got[kind], name)
				}
			}
		}
	}
	if !reflect.DeepEqual(got, kindFields) {
		t.Errorf("the form has %v, want %v", got, kindFields)
	}
}

func TestAnyCertificate(t *testing.T) {
	p := sitesPanel(t)
	p.confirm(p.createSite("domain", "a.example", "kind", "proxy", "proxy", "https://10.0.0.7:8443"))
	path := sitePath(p.site())
	if p.site().Spec.AnyCertificate {
		t.Error("on by default")
	}
	p.finish(store.JobSucceeded, "")
	for _, step := range []struct {
		change []string
		want   bool
	}{
		{[]string{"any_certificate", "on"}, true},
		{[]string{"aliases", "b.example"}, true}, // the form keeps it
		{[]string{"proxy", "http://10.0.0.7:8080"}, false},
	} {
		res := p.change(p.get(path+"/settings"), path+"/settings", step.change...)
		res = p.confirm(res)
		if res.StatusCode != 303 {
			t.Fatalf("%v: %d %s", step.change, res.StatusCode, res.text())
		}
		if got := p.site().Spec.AnyCertificate; got != step.want {
			t.Errorf("%v: %v", step.change, got)
		}
		p.finish(store.JobSucceeded, "")
		if got := strings.Contains(p.get(path).text(), "with any certificate"); got != step.want {
			t.Errorf("%v: the overview says it: %v", step.change, got)
		}
	}
}

func TestAFormWithoutAVersionIsRefused(t *testing.T) {
	p := sitesPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/settings"
	for _, version := range []string{"-", "x", "0"} {
		if res := p.change(p.get(path), path, "version", version); res.StatusCode != 409 {
			t.Errorf("%q: %d", version, res.StatusCode)
		}
	}
}

func TestAnOldPageDoesNotRepeatOrDelete(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "a.example", "php", "8.4")
	p.finish(store.JobFailed, "message")
	p.hasNoSites()
	path := sitePath(p.site())
	old, settings := p.get(path), p.get(path+"/settings")
	p.agree(p.change(settings, path+"/settings", "php", "8.5"))
	p.finish(store.JobSucceeded, "")
	jobs := p.jobs()

	res := p.change(old, path+"/apply")
	if res.StatusCode != 409 {
		t.Errorf("apply: %d", res.StatusCode)
	}
	wantText(t, "apply", res, "This site was changed meanwhile", "PHP application, PHP 8.5")

	code := p.code()
	for _, c := range []string{"", code} {
		res := p.change(settings, path+"/delete", "confirm_domain", "a.example", codeField, c)
		if res.StatusCode != 409 {
			t.Errorf("delete with the code %q: %d", c, res.StatusCode)
		}
		wantText(t, "delete", res, "This site was changed meanwhile")
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), code); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
	if p.jobs() != jobs {
		t.Error("a job was added")
	}
}

func TestRequestedSettingsAreNotShownAsFacts(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example", "php", "8.4")
	path := sitePath(site)
	const note = "The server may still use earlier ones"
	if res := p.get(path); strings.Contains(res.text(), "equested") || strings.Contains(p.get("/sites").text(), "equested") {
		t.Errorf("an active site: %s", res.text())
	}
	p.agree(p.change(p.get(path+"/settings"), path+"/settings", "php", "8.5"))
	for _, status := range []store.JobStatus{store.JobFailed, store.JobInterrupted} {
		p.finish(status, "message")
		wantText(t, string(status), p.get(path), "These settings were requested.", note)
		wantText(t, "list", p.get("/sites"), "PHP application (requested) PHP 8.5 (requested) Disk: not known Needs attention")
		p.change(p.get(path), path+"/apply")
	}
	p.finish(store.JobSucceeded, "")
	if res := p.get(path); strings.Contains(res.text(), "equested") {
		t.Errorf("after the success: %s", res.text())
	}
}

func TestSettingsAfterAFailedDeletion(t *testing.T) {
	for name, tt := range map[string]struct {
		state  any
		err    error
		status store.JobStatus
		locked string // why, "" if the settings can be changed
	}{
		"refused":         {api.SiteState{Exists: true}, nil, store.JobFailed, ""},
		"begun":           {api.SiteState{Exists: true, Deleting: true, Attention: "x"}, nil, store.JobFailed, "has begun"},
		"cut off, begun":  {api.SiteState{Deleting: true, Attention: "x"}, nil, store.JobInterrupted, "has begun"},
		"cut off, unread": {api.SiteState{Exists: true}, nil, store.JobInterrupted, ""},
		"still running":   {api.SiteState{Exists: true, Busy: true}, nil, store.JobInterrupted, "has begun"},
		"no agent":        {nil, fmt.Errorf("hang up"), store.JobFailed, "not known"},
	} {
		t.Run(name, func(t *testing.T) {
			p := sitesPanel(t)
			path := sitePath(p.activeSite("a.example"))
			before := p.get(path + "/settings")
			p.post(path+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
			p.finish(tt.status, "message")
			p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
				if op == api.OpPHPList {
					return api.PHPList{Versions: []ident.PHPVersion{ident.DefaultPHP()}}, nil
				}
				if op == api.OpSiteList && tt.err == nil {
					return nil, nil // see siteList
				}
				return tt.state, tt.err
			})
			page := p.get(path + "/settings")
			wantText(t, "header", page, "Delete again")
			if fields := page.form(path + "/delete"); !fields.Has("confirm_domain") {
				t.Error("it cannot be deleted again")
			}
			if editable := page.form(path + "/settings").Has("aliases"); editable != (tt.locked == "") {
				t.Errorf("editable: %v", editable)
			}
			jobs := p.jobs()
			form := before.form(path + "/settings")
			form.Set("version", p.version())
			if tt.locked == "" {
				if res := p.submit(path+"/settings", form); res.StatusCode != 303 {
					t.Errorf("settings: %d %s", res.StatusCode, res.text())
				}
				return
			}
			wantText(t, "page", page, tt.locked)
			for _, res := range []response{
				p.submit(path+"/settings", form),
				p.post(path+"/apply", "version", p.version()),
			} {
				if res.StatusCode != 409 || !strings.Contains(res.text(), tt.locked) {
					t.Errorf("%d %s", res.StatusCode, res.text())
				}
			}
			if p.jobs() != jobs {
				t.Error("a job was added")
			}
			if res := p.post(path+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code()); res.StatusCode != 303 {
				t.Errorf("delete again: %d", res.StatusCode)
			}
		})
	}
}

// A failed site can be repeated while the agent is away: the job waits.
func TestAFailedSiteCanBeRepeatedWithoutTheAgent(t *testing.T) {
	p := sitesPanel(t)
	p.createSite("domain", "a.example")
	p.finish(store.JobFailed, "message")
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, fmt.Errorf("hang up") })
	path := sitePath(p.site())
	if res := p.change(p.get(path), path+"/apply"); res.StatusCode != 303 { // its network is closed, so this opens nothing
		t.Errorf("closed: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobFailed, "message")
	p.requestNetwork(api.NetworkSpec{})
	p.finish(store.JobFailed, "message")
	// Nobody can say that the server has nothing of it, so it takes a code.
	if res := p.confirm(p.change(p.get(path), path+"/apply")); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

func TestAChangeThatIsNotStoredIsAudited(t *testing.T) {
	p := sitesPanel(t)
	path := sitePath(p.activeSite("a.example"))
	db, err := sql.Open("sqlite", p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER full BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'disk full'); END"); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		request func() response
		entry   string
	}{
		{func() response { return p.createSite("domain", "b.example") }, "site.apply | Create b.example"},
		{func() response { return p.change(p.get(path+"/settings"), path+"/settings") }, "site.apply | Change a.example"},
		{func() response { return p.post(path+"/apply", "version", p.version()) }, "site.apply | Apply the settings of a.example"},
		{func() response {
			return p.post(path+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
		}, "site.delete | Delete a.example"},
	} {
		if res := tt.request(); res.StatusCode != 500 || strings.Contains(res.body, "disk full") {
			t.Errorf("%s: %d", tt.entry, res.StatusCode)
		}
		p.wantAudit("admin | " + tt.entry + " | " + clientIP + " | not queued")
	}
}

// The agent knows which ports of the server the kernel gives to anybody.
func TestTargetsThatTheServerRefuses(t *testing.T) {
	const reason = "port 40000 of this server is taken by anybody"
	p := signedIn(t)
	silent := false
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		if op != api.OpSiteCheckTarget {
			return nil, nil
		}
		if silent {
			return nil, rpc.Failed("x", nil)
		}
		if strings.Contains(string(req), "40000") {
			return api.TargetVerdict{Refusal: reason}, nil
		}
		return api.TargetVerdict{}, nil
	})
	res := p.createSite("domain", "a.example", "kind", "proxy", "proxy", "http://127.0.0.1:40000")
	if res.StatusCode != 422 || res.errorAt("proxy") != "Port 40000 of this server is taken by anybody." || res.form("/sites").Get("proxy") != "http://127.0.0.1:40000" {
		t.Errorf("new site: %d %q", res.StatusCode, res.errorAt("proxy"))
	}
	silent = true
	if res := p.createSite("domain", "a.example", "kind", "proxy", "proxy", "http://127.0.0.1:40000"); p.confirm(res).StatusCode != 303 {
		t.Fatalf("without an answer: %d %s", res.StatusCode, res.text())
	}
	silent = false
	p.finish(store.JobSucceeded, "")

	// It has the target now, whoever has accepted it, and can change everything else.
	path := sitePath(p.site()) + "/settings"
	if res := p.change(p.get(path), path, "aliases", "www.a.example"); res.StatusCode != 303 {
		t.Errorf("another setting: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	if res := p.change(p.get(path), path, "proxy", "https://127.0.0.1:40000"); res.StatusCode != 422 || res.errorAt("proxy") == "" {
		t.Errorf("another target: %d %s", res.StatusCode, res.text())
	}
}

// What the owner has to change himself is said although the site works.
func TestOverviewShowsWarnings(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpSiteStatus {
			return api.SiteState{Exists: true, Warnings: []string{"One <thing>.", "Another."}}, nil
		}
		return nil, nil
	})
	block := p.get(sitePath(site) + "/server")
	wantText(t, "server", block, "One <thing>.", "Another.")
	if strings.Contains(block.body, "/apply") {
		t.Error("applying the site again would not help")
	}
}

// After a new installation the server has sites that the panel does not know.
func TestCreatingASiteThatTheServerHas(t *testing.T) {
	p := signedIn(t)
	broken := false
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpSiteStatus:
			return api.SiteState{Exists: strings.Contains(string(req), "old.example")}, nil
		case api.OpSiteList:
			return api.SiteList{Unsettled: []ident.Domain{domain("new.example"), domain("old.example")}}, nil
		case api.OpDBList:
			return api.DBList{Databases: []api.Database{{Name: dbName("shop"), User: dbName("shop"), ID: "1"}}}, nil
		case api.OpCronStatus:
			return api.CronStatus{Jobs: []api.CronJobStatus{{ID: 1}, {ID: 2}}}, nil
		case api.OpSSHKeysStatus:
			if broken {
				return nil, rpc.Failed("x", nil)
			}
			return api.SSHKeysStatus{Keys: []api.PresentKey{{ID: "a"}}}, nil
		}
		return nil, nil
	})
	if res := p.createSite("domain", "new.example", "kind", "static"); res.StatusCode != 303 {
		t.Fatalf("a new site: %d %s", res.StatusCode, res.text())
	}
	if list := p.get("/sites"); !strings.Contains(list.body, `hx-get="/sites/unlisted"`) {
		t.Error("the list does not load the sites of the server")
	}
	block := p.get("/sites/unlisted")
	wantText(t, "the block", block, "The server also has a site that the panel does not know", "old.example")
	if strings.Contains(block.body, "new.example") || strings.Contains(block.body, "<html") {
		t.Errorf("the block: %s", block.body)
	}

	res := p.createSite("domain", "old.example", "kind", "static", "aliases", "www2.old.example")
	wantText(t, "the question", res, "The server has a site old.example already", "It keeps its files, 1 database, 2 cron jobs and 1 SSH key.", "are replaced by those of this form")
	broken = true
	// What was counted is not known any more, so the question is another one.
	unused := p.code()
	form := res.form("/sites")
	form.Set(codeField, unused)
	again := p.submit("/sites", form)
	wantText(t, "another question", again, "has changed since you have read it", "could not be counted")
	form = again.form("/sites")
	form.Set(codeField, unused)
	if res := p.submit("/sites", form); res.StatusCode != 303 {
		t.Errorf("with a code: %d %s", res.StatusCode, res.text())
	}
	if got := p.get("/sites/unlisted").text(); got != "" {
		t.Errorf("all are known now, but: %s", got)
	}
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("x", nil) })
	if res := p.get("/sites/unlisted"); res.StatusCode != 200 || res.text() != "" {
		t.Errorf("without an answer: %d %s", res.StatusCode, res.text())
	}
}

// Some settings give visitors, or whoever has got into the site, more than they had.
func TestWhichSettingsNeedACode(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example", "kind", "laravel", "php", "8.4")
	path := sitePath(site) + "/settings"
	for _, tt := range []struct {
		fields []string
		want   string // in the question
		free   bool   // it needs no code
	}{
		{[]string{"aliases", "b.example"}, "It also answers for b.example from then on.", false},
		{[]string{"aliases", ""}, "No longer its names: b.example.", true},
		{[]string{"php", "8.5"}, "PHP 8.5 instead of 8.4: PHP of the site restarts.", true},
		{[]string{"enabled", "-", "php", "8.4"}, "SSH goes on: its keys still let people in", true},
		{[]string{"enabled", "on"}, "It is enabled", false},
		{[]string{"kind", "php", "public_dir", "current/public"}, "It becomes PHP application instead of Laravel.", false},
		{[]string{"public_dir", ""}, "Everybody can see what is in /var/www/a.example, which", false},
		{[]string{"kind", "proxy", "proxy", "https://10.0.0.7:8443"}, "are passed on to https://10.0.0.7:8443", false},
		{[]string{"any_certificate", "on"}, "Its certificate is not checked", false},
		{[]string{"any_certificate", "-"}, "The certificate of the target is checked: if it is not valid, visitors get an error.", true},
		{[]string{"proxy", "https://10.0.0.8:8443"}, "are passed on to https://10.0.0.8:8443", false},
		{[]string{"kind", "static", "public_dir", "web"}, "Everybody can see what is in /var/www/a.example/web", false},
	} {
		before, jobs := p.site().Spec, p.jobs()
		res := p.change(p.get(path), path, tt.fields...)
		if !res.isQuestion() || res.inputs().Has(codeField) == tt.free {
			t.Fatalf("%q: a question: %v\n%d %s", tt.fields, res.isQuestion(), res.StatusCode, res.text())
		}
		wantText(t, tt.want, res, "This changes a.example:", tt.want)
		if !reflect.DeepEqual(p.site().Spec, before) || p.jobs() != jobs {
			t.Errorf("%q: changed without a word", tt.fields)
		}
		if tt.free {
			res = p.agree(res)
		} else {
			res = p.confirm(res)
		}
		if res.StatusCode != 303 || reflect.DeepEqual(p.site().Spec, before) {
			t.Fatalf("%q: %d %s", tt.fields, res.StatusCode, res.text())
		}
		p.finish(store.JobSucceeded, "")
	}
	// What is wrong with the form is said before anybody needs a code.
	settings := p.get(path)
	other := p.activeSite("c.example").Spec.Domain.String()
	unused := p.code()
	form := settings.form(path)
	form.Set("kind", "php")
	form.Set("aliases", other)
	form.Set(codeField, unused)
	if res := p.submit(path, form); res.StatusCode != 422 || !strings.Contains(res.errorAt("aliases"), "already belongs") {
		t.Errorf("a name of another site: %d %q", res.StatusCode, res.errorAt("aliases"))
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
}

// Two steps without a code must not lead to what one step asks about.
func TestNoWayAroundTheQuestionsAboutSettings(t *testing.T) {
	p := sitesPanel(t)
	a, b := p.activeSite("a.example", "kind", "laravel"), p.activeSite("b.example", "kind", "static")
	settings := func(site store.Site) string { return sitePath(site) + "/settings" }
	free := func(site store.Site, fields ...string) {
		t.Helper()
		res := p.change(p.get(settings(site)), settings(site), fields...)
		if res.isQuestion() {
			res = p.agree(res)
		}
		if res.StatusCode != 303 {
			t.Fatalf("%q: %d %s", fields, res.StatusCode, res.text())
		}
		p.finish(store.JobSucceeded, "")
	}
	asks := func(site store.Site, want string, fields ...string) {
		t.Helper()
		res := p.change(p.get(settings(site)), settings(site), fields...)
		if !res.isQuestion() || !res.inputs().Has(codeField) {
			t.Fatalf("%q: %d %s", fields, res.StatusCode, res.text())
		}
		wantText(t, want, res, want)
	}
	// A name moves to a site that somebody has got into: its visitors and their cookies too.
	free(a, "aliases", "")
	asks(b, "It also answers for www.a.example from then on.", "aliases", "www.a.example\nwww.b.example")

	// While the site is disabled, every step asks as well, and so does the way back.
	free(a, "enabled", "-")
	asks(a, "It becomes PHP application instead of Laravel.", "kind", "php", "public_dir", "current/public")
	asks(a, "Everybody can see what is in /var/www/a.example/storage", "laravel_dir", "storage")
	asks(a, "are passed on to http://127.0.0.1:3000", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	asks(a, "It is enabled", "enabled", "on")

	// Twice: neither the way over another kind nor that back is free.
	if res := p.confirmed(p.get(settings(a)), settings(a), "kind", "static", "public_dir", "current/public"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	asks(a, "It becomes PHP application instead of Static files.", "kind", "php", "public_dir", "current/public")
	asks(a, "It becomes Laravel instead of Static files.", "kind", "laravel", "laravel_dir", "current/public")

	// A harmless new site asks for the same as any other one afterwards.
	c := p.activeSite("c.example", "kind", "static")
	asks(c, "are passed on to http://127.0.0.1:3000", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	asks(c, "Everybody can see what is in /var/www/c.example,", "public_dir", "")
}

// The job does everything that is in the form.
func TestTheQuestionNamesTheOtherChangesToo(t *testing.T) {
	p := sitesPanel(t)
	path := sitePath(p.activeSite("a.example", "php", "8.4")) + "/settings"
	res := p.change(p.get(path), path, "public_dir", "web", "aliases", "", "php", "8.5", "enabled", "-")
	wantText(t, "the question", res, "Everybody can see what is in /var/www/a.example/web", "No file of the site is moved or deleted for this. The form also changes: No longer its names: www.a.example.", "PHP: 8.5 instead of 8.4.", "Disabled: every request is answered with status 503.", "SSH goes on:")
	kind := p.change(p.get(path), path, "kind", "static")
	wantText(t, "another kind alone", kind, "It becomes Static files instead of PHP application.", "No file of the site is moved or deleted for this.")
	if strings.Contains(kind.text(), "Everybody can see") {
		t.Errorf("the public directory is the same: %s", kind.text())
	}
	if res := p.change(p.get(path), path, "public_dir", "web"); strings.Contains(res.text(), "also changes") {
		t.Errorf("nothing else is changed: %s", res.text())
	}
}
