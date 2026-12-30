package web

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// sendsNothing are the routes about one site that do not bring its settings to the server, and why.
var sendsNothing = map[string]string{
	"/recreate": "the server has nothing of the site, which it looks at first", "/delete": "nothing of it is left",
	"/tls/issue": "a certificate", "/databases": "a database", "/databases/password": "a database", "/databases/delete": "a database",
	"/databases/direct": "a database", "/databases/direct/change": "a database", "/databases/direct/password": "a database", "/databases/direct/off": "a database",
	"/redis": "Redis", "/redis/apply": "Redis", "/redis/{name}": "Redis", "/redis/{name}/remove": "Redis",
	"/cron": "cron jobs", "/cron/apply": "cron jobs", "/cron/{job}": "cron jobs", "/cron/{job}/enable": "cron jobs", "/cron/{job}/run": "cron jobs",
	"/cron/{job}/stop": "cron jobs", "/cron/{job}/delete": "cron jobs",
	"/programs": "programs", "/programs/apply": "programs", "/program/{name}": "programs", "/program/{name}/restart": "programs", "/program/{name}/delete": "programs",
	"/ssh": "SSH keys", "/ssh/apply": "SSH keys", "/ssh/{key}/delete": "SSH keys", "/ssh/unlisted/delete": "SSH keys",
	"/backups/run": "a backup", "/backups/restore": "files and databases, and no settings",
}

// Whatever brings the settings of a site to the server says what it opens there and takes a code, whatever its form is about.
func TestNoFormOpensWhatTheServerKeepsClosed(t *testing.T) {
	// What each form sends, and whether it asks in a form of its own.
	forms := map[string]struct {
		fields []string
		itself bool
	}{
		"/apply": {}, "/php": {}, "/settings": {}, "/access": {}, "/tls/mode": {fields: []string{"mode", api.TLSSelfSigned}},
		"/access/password": {[]string{"user", "bob", "password", sitePassword}, true}, "/access/password/delete": {},
		"/tls/upload":            {[]string{"certificate", "x", "key", "x"}, true},
		"/network/close":         {},
		"/network/open":          {},
		"/network/allow-port":    {fields: []string{"port", "9999"}},
		"/network/allow-network": {fields: []string{"network", "10.0.0.5"}},
		"/network/remove":        {fields: []string{"exception", "port 25 of this server"}},
	}
	closed := closedExcept([]string{"25"})
	newPanel := func(action string) *networkPanel {
		p := newNetworkPanel(t, "kind", "php")
		if action != "/network/close" { // each of them has something to do
			p.set(closed)
		}
		if action == "/access/password/delete" {
			if _, err := p.Store.UpdateSite(t.Context(), p.site().ID, p.site().Version(), func(spec *api.SiteSpec) { spec.Access = withPassword("bob") }, "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.done()
		}
		return p
	}
	send := func(p *networkPanel, action string) response {
		site := sitePath(p.site())
		if action == "/php" || action == "/settings" || action == "/access" { // with all that they have
			return p.change(p.panel.get(site+action), site+action)
		}
		fields := append([]string{"version", p.version()}, forms[action].fields...)
		if forms[action].itself {
			fields = append(fields, codeField, p.code())
		}
		return p.post(site+action, fields...)
	}
	for _, rt := range newPanel("").routes {
		action, ok := strings.CutPrefix(rt.pattern, "POST /sites/{id}")
		if _, sends := forms[action]; ok && !sends && sendsNothing[action] == "" {
			t.Errorf("%s is new: does it bring the settings of the site to the server? Then it belongs into this test, and needs opensOnServer and updateSite", rt.pattern)
		}
	}
	strict := map[string]struct {
		change func(p *networkPanel)
		says   string
	}{
		"a password":      {func(p *networkPanel) { p.applied.Access = withPassword("eve") }, "with the user name eve"},
		"only Cloudflare": {func(p *networkPanel) { p.applied.Access.CloudflareOnly = true }, "Everybody can reach the site directly, past Cloudflare"},
		"disabled":        {func(p *networkPanel) { p.applied.Enabled = false }, "It is enabled: visitors reach it again"},
		"by hand":         {func(p *networkPanel) { p.byHand = []string{"/etc/x.conf"} }, "and this writes them again: /etc/x.conf. If something was closed there by hand, this opens it."},
		"not known":       {func(p *networkPanel) { p.fails[api.OpSiteList] = errors.New("hang up") }, "So it is not known who can open the site now."},
		"files not known": {func(p *networkPanel) { p.fails[api.OpSiteStatus] = errors.New("hang up") }, "It is not known whether somebody has changed files of this site"},
	}
	for name, tt := range strict {
		for action, form := range forms {
			p := newPanel(action)
			p.agentHas(func() { tt.change(p) })
			jobs := p.jobs()
			page := send(p, action)
			if name == "a password" && action == "/access/password" { // it takes the place of the other one, as the form says
				continue
			}
			if p.jobs() != jobs || page.StatusCode == 303 {
				t.Errorf("%s, %s: done without a word: %d", name, action, page.StatusCode)
				continue
			}
			if name == "a password" && action == "/access/password/delete" { // which is about that anyway
				continue
			}
			wantText(t, name+", "+action, page, tt.says)
			if asks := page.inputs().Has(codeField) || form.itself; !asks || page.isQuestion() == form.itself {
				t.Errorf("%s, %s: no question with a code: %d %s", name, action, page.StatusCode, page.text())
			}
		}
	}
	// Whoever turns the site off is in a hurry, and nobody sees anything of it afterwards: that asks nothing.
	for name, tt := range strict {
		p := newPanel("/network/close")
		p.set(api.NetworkSpec{Closed: true})
		p.agentHas(func() { tt.change(p) })
		settings := sitePath(p.site()) + "/settings"
		if res := p.panel.change(p.panel.get(settings), settings, "enabled", "-"); res.StatusCode != 303 || p.site().Spec.Enabled {
			t.Errorf("%s: to disable it: %d %s", name, res.StatusCode, res.text())
		}
	}
	// If nothing is closed there, none of them says so.
	for action := range forms {
		if page := send(newPanel(action), action); strings.Contains(page.text(), "this opens") || strings.Contains(page.text(), "other settings than the panel now") {
			t.Errorf("%s: %s", action, page.text())
		}
	}
}

// Whatever forgets to ask does nothing at all, so it cannot be released like that.
func TestSettingsThatNobodyHasAskedAboutAreNotStored(t *testing.T) {
	p := newNetworkPanel(t)
	r := httptest.NewRequestWithContext(context.WithValue(t.Context(), visitKey{}, &visit{session: p.session(), spoken: p.languages[0].ready()}), "POST", "/", nil)
	r.PostForm = url.Values{"version": {p.version()}}
	jobs := p.jobs()
	if _, err := p.updateSite(r, p.site(), nil, texts.Of("titles.site_apply", "site", "a.example")); !errors.Is(err, store.ErrSiteBusy) || p.jobs() != jobs {
		t.Errorf("not asked: %v", err)
	}
	p.opensOnServer(r.Context(), p.site(), p.site().Spec, nil)
	if _, err := p.updateSite(r, p.site(), nil, texts.Of("titles.site_apply", "site", "a.example")); err != nil || p.jobs() != jobs+1 {
		t.Errorf("asked: %v", err)
	}
}

// senders are the functions of the panel that make a job which brings settings of a site to the server, and why they may.
var senders = map[string]string{
	"server.updateSite":      "the only one for a form, see opens.go",
	"server.createSite":      "prepareCreation asks opensForVisitors about a site that the server has already",
	"server.recreateSite":    "the server has nothing of the site, which prepareRecreation looks at",
	"server.restoreSite":     "the server has nothing of the site, and its question is about the settings of the backup",
	"server.restoreUnlisted": "the same for a site that the panel does not list",
	"server.takeOverSites":   "it takes the settings of the server",
}

func TestWhoSendsTheSettingsOfASite(t *testing.T) {
	// The methods of the store that make such a job, themselves or through another function of it.
	functions := functionsOf(t, "../store")
	jobs := map[string]bool{}
	for _, f := range functions {
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok && nameOf(lit.Type) == "NewJob" && mentions(lit, "OpSiteApply", "OpSiteRestore") {
				jobs[f.Name.Name] = true
			}
			if call, ok := n.(*ast.CallExpr); ok && nameOf(call.Fun) == "newJob" && mentions(call, "OpSiteApply", "OpSiteRestore") {
				jobs[f.Name.Name] = true
			}
			return true
		})
	}
	for range functions { // until nothing is added: each round goes one call further
		for _, f := range functions {
			ast.Inspect(f, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && jobs[nameOf(call.Fun)] {
					jobs[f.Name.Name] = true
				}
				return true
			})
		}
	}
	for _, known := range []string{"UpdateSite", "CreateSite", "TakeOverSite", "RecreateSite", "RestoreSite", "ImportSite", "ReplaceSite"} {
		if !jobs[known] {
			t.Errorf("%s is not found", known)
		}
	}
	if jobs["DeleteSite"] || jobs["AddSSHKey"] {
		t.Error("too much is found")
	}
	found := map[string]bool{}
	for _, f := range functionsOf(t, ".") {
		if sendsSettings(f, jobs) {
			found[fullName(f)] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(found)) {
		if senders[name] == "" {
			t.Errorf("%s brings settings of a site to the server. A form has to ask opensOnServer and to store them with updateSite", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(senders)) {
		if !found[name] {
			t.Errorf("%s sends no settings any more", name)
		}
	}
}

// sendsSettings reports whether a function of the panel makes such a job, with one of these methods of the store or past them.
func sendsSettings(f *ast.FuncDecl, jobs map[string]bool) (sends bool) {
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			sends = sends || nameOf(n.X) == "Store" && ast.IsExported(n.Sel.Name) && jobs[n.Sel.Name]
		case *ast.CallExpr:
			sends = sends || slices.Contains([]string{"startJob", "startJobOnce", "CreateJob"}, nameOf(n.Fun)) && mentions(n, "OpSiteApply", "OpSiteRestore")
		}
		return !sends
	})
	return sends
}

// Several types have a method with the same name, and each of them counts.
func TestASenderIsFoundWhateverItsName(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", `package web
func (f *siteForm) fill() { f.s.Store.UpdateSite(nil) }
func (f *accessForm) fill() {}
func past(s *server) { s.startJob(nil, api.OpSiteApply) }
func fine(s *server) { s.startJob(nil, api.OpTLSIssue) }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, decl := range file.Decls {
		if f := decl.(*ast.FuncDecl); sendsSettings(f, map[string]bool{"UpdateSite": true}) {
			found = append(found, fullName(f))
		}
	}
	if !slices.Equal(found, []string{"siteForm.fill", "past"}) {
		t.Errorf("%q", found)
	}
}

// mentions reports whether one of these names is somewhere in a part of the code.
func mentions(in ast.Node, any ...string) (found bool) {
	ast.Inspect(in, func(n ast.Node) bool {
		if n != nil {
			found = found || slices.Contains(any, nameOf(n))
		}
		return !found
	})
	return found
}

// fullName is the name of a function with the type that it belongs to.
func fullName(f *ast.FuncDecl) string {
	if f.Recv == nil {
		return f.Name.Name
	}
	of := f.Recv.List[0].Type
	if star, ok := of.(*ast.StarExpr); ok {
		of = star.X
	}
	return nameOf(of) + "." + f.Name.Name
}

func functionsOf(t *testing.T, dir string) (all []*ast.FuncDecl) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, content, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			if f, ok := decl.(*ast.FuncDecl); ok && f.Body != nil {
				all = append(all, f)
			}
		}
	}
	return all
}

// nameOf is the last part of a name, or "".
func nameOf(n ast.Node) string {
	switch n := n.(type) {
	case *ast.Ident:
		return n.Name
	case *ast.SelectorExpr:
		return n.Sel.Name
	}
	return ""
}

// The form for a certificate says itself what it does, and what else: also if the code is wrong. If the site has an uploaded one
// already, no settings are applied.
func TestAnUploadSaysWhatElseItOpens(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentHas(func() { p.applied.Access = withPassword("eve") })
	action := sitePath(p.site()) + "/tls/upload"
	const opens = "Nobody is asked for a password any more"
	first := p.post(action, "version", p.version(), "certificate", "CERTIFICATE", "key", "x", codeField, p.code())
	read := first.inputs().Get(readField)
	if first.StatusCode != 409 || read == "" || !strings.Contains(first.text(), opens) {
		t.Fatalf("%d %s", first.StatusCode, first.text())
	}
	if res := p.post(action, "version", p.version(), "certificate", "CERTIFICATE", "key", "x", confirmPasskeyField, beginPasskey); res.body != `{"ask":true}` {
		t.Errorf("a passkey: %d %s", res.StatusCode, res.body)
	}
	wrong := p.post(action, "version", p.version(), "certificate", "CERTIFICATE", "key", "x", readField, read, codeField, "123456")
	if wrong.StatusCode != 422 || wrong.inputs().Get(readField) != read || !strings.Contains(wrong.text(), opens) {
		t.Errorf("a wrong code: %d %s", wrong.StatusCode, wrong.text())
	}
	jobs := p.jobs()
	if res := p.post(action, "version", p.version(), "certificate", "CERTIFICATE", "key", "x", readField, read, codeField, p.code()); res.StatusCode != 303 || p.jobs() != jobs+1 {
		t.Errorf("read: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	if mode := p.site().Spec.TLS.Mode; mode != api.TLSCustom {
		t.Fatal(mode)
	}
	if res := p.post(action, "version", p.version(), "certificate", "CERTIFICATE", "key", "x"); strings.Contains(res.text(), opens) || res.inputs().Has(readField) {
		t.Errorf("another one: %s", res.text())
	}
}

// A site that the panel does not know gets the settings of the form for a new one.
func TestTakingASiteOverSaysWhatThatOpens(t *testing.T) {
	p := sitesPanel(t)
	there := api.SiteSpec{Domain: domain("old.example"), User: ident.DeriveSiteUser(domain("old.example")), Kind: api.KindStatic, Access: withPassword("eve"), Network: api.NetworkSpec{Closed: true}}
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpSiteStatus:
			return api.SiteState{Exists: true}, nil
		case api.OpSiteList:
			return api.SiteList{Sites: []api.SiteRecord{{Spec: there}}, Unsettled: []ident.Domain{there.Domain}}, nil
		}
		return nil, nil
	})
	res := p.post("/sites", "domain", "old.example", "kind", "static")
	wantText(t, "the question", res, "The server has a site old.example already", "Nobody is asked for a password any more. Until now, visitors had to enter one, with the user name eve.", "enter a new code")
}

// What the server had is forgotten once the site is off. So whoever enables it reads all that it opens, however it came to that.
func TestAStricterServerIsNotForgottenWhenTheSiteWasDisabled(t *testing.T) {
	p := newNetworkPanel(t, "kind", "php")
	p.set(api.NetworkSpec{Closed: true})
	p.agentHas(func() {
		p.applied.Access = withPassword("eve")
		p.applied.Access.BlockedIPs = blocking("198.51.100.0/24")
	})
	settings := sitePath(p.site()) + "/settings"
	if res := p.panel.change(p.panel.get(settings), settings, "enabled", "-"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode, res.text())
	}
	p.done()
	if p.applied.Access.BasicAuth != nil || p.applied.Enabled {
		t.Fatal("this test needs a job that brings all settings")
	}
	const says = "Everybody on the internet can open the site then. Nobody is asked for a password. No address is blocked."
	enable := func() response { return p.change(p.panel.get(settings), settings, "enabled", "on") }
	question := enable()
	wantText(t, "to enable it", question, "It is enabled: visitors reach it again", says, "enter a new code")
	if strings.Contains(question.text(), "other settings than the panel") {
		t.Errorf("both have the same: %s", question.text())
	}
	p.agentHas(func() { p.fails[api.OpSiteList] = errors.New("hang up") })
	wantText(t, "without an answer", enable(), "So it is not known who can open the site now.", says)
	p.agentHas(func() { delete(p.fails, api.OpSiteList) })
	if res := p.confirm(enable()); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.done()
	// Only the server has it off.
	p.agentHas(func() { p.applied.Enabled = false })
	wantText(t, "applied again", p.post(sitePath(p.site())+"/apply", "version", p.version()), "It is enabled: visitors reach it again", says)
}

// Whoever has read what else such a form opens does not have to read it again because of a mistake somewhere else.
func TestAFormThatComesBackIsStillRead(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentHas(func() { p.applied.Access.CloudflareOnly = true })
	site := sitePath(p.site())
	const opens = "Everybody can reach the site directly, past Cloudflare"
	for action, tt := range map[string]struct {
		right  []string
		wrongs map[string][]string // what is another one than in right
		fails  map[string]func()   // of the agent
	}{
		"/tls/upload": {[]string{"certificate", "CERTIFICATE", "key", "x"}, map[string][]string{"no key": {"key", ""}, "no certificate": {"certificate", ""}}, map[string]func(){
			"refused": func() { p.uploaded = api.TLSUploaded{Field: "key", Refusal: "no"} }, "an error": func() { p.fails[api.OpTLSCheck] = rpc.Conflict("no") }, "no answer": func() { p.fails[api.OpTLSCheck] = errors.New("no") },
			"refused at the upload": func() { p.fails[api.OpTLSUpload] = rpc.Conflict("no") }, "no answer to the upload": func() { p.fails[api.OpTLSUpload] = errors.New("no") },
		}},
		"/access/password": {[]string{"user", "bob", "password", sitePassword}, map[string][]string{"no user": {"user", ""}, "no password": {"password", ""}},
			map[string]func(){"no hash": func() { p.fails[api.OpSiteHashPassword] = errors.New("no") }}},
	} {
		send := func(fields ...string) response {
			return p.post(site+action, slices.Concat([]string{"version", p.version()}, fields, tt.right)...) // the first of a name counts
		}
		read := send(codeField, p.code()).inputs().Get(readField)
		if read == "" {
			t.Fatalf("%s: this test needs a form that opens something else", action)
		}
		still := func(name string, res response) {
			t.Helper()
			if res.StatusCode < 400 || res.inputs().Get(readField) != read || !strings.Contains(res.text(), opens) || strings.Contains(res.text(), "Nothing was done yet") {
				t.Errorf("%s, %s: %d %s", action, name, res.StatusCode, res.text())
			}
		}
		for name, wrong := range tt.wrongs {
			still(name, send(slices.Concat(wrong, []string{readField, read, codeField, p.code()})...))
		}
		for name, fail := range tt.fails {
			p.agentHas(fail)
			still(name, send(readField, read, codeField, p.code()))
			p.agentHas(func() { p.uploaded = api.TLSUploaded{}; clear(p.fails) })
		}
		// And then it goes on.
		jobs := p.jobs()
		if res := send(readField, read, codeField, p.code()); res.StatusCode != 303 || p.jobs() != jobs+1 {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
		p.finish(store.JobSucceeded, "")
	}
}
