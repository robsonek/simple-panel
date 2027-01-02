package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// path returns a path that a route answers.
func (rt route) path() (method, path string) {
	method, path, _ = strings.Cut(rt.pattern, " ")
	if path == "" {
		method, path = "GET", rt.pattern
	}
	return method, strings.NewReplacer("{id}", "1", "{job}", "1", "{token}", "x", "{$}", "").Replace(path)
}

// New routes are covered without a change to this test. To make one public, add
// it to the list here.
func TestRoutesNeedASession(t *testing.T) {
	p := newPanel(t)
	p.createJob("Secret title")
	public := []string{"GET /login", "POST /login", "POST /login/passkey/begin", "POST /login/passkey", "GET /setup/{token}", "POST /setup/{token}", "GET /static/"}
	for _, rt := range p.routes {
		if rt.public != slices.Contains(public, rt.pattern) {
			t.Errorf("%s: public = %v", rt.pattern, rt.public)
		}
		if rt.public {
			continue
		}
		method, path := rt.path()
		if res := p.do(method, path, url.Values{}); !res.redirectsTo("/login") {
			t.Errorf("%s: %d %q, want a redirect to /login", rt.pattern, res.StatusCode, res.Header.Get("Location"))
		}
	}
	for _, request := range []string{"GET /nothing", "GET /jobs/99", "DELETE /login", "PUT /", "GET /setup"} {
		method, path, _ := strings.Cut(request, " ")
		if res := p.do(method, path, nil); !res.redirectsTo("/login") {
			t.Errorf("%s: %d %q, want a redirect to /login", request, res.StatusCode, res.Header.Get("Location"))
		}
	}

	p.cookie = &http.Cookie{Name: "__Host-simple_panel", Value: "forged"}
	if res := p.get("/"); !res.redirectsTo("/login") {
		t.Errorf("forged session: %d", res.StatusCode)
	}
}

// htmx would follow a redirect and put the login page into the fragment.
func TestFragmentsWithoutASessionReloadThePage(t *testing.T) {
	res := newPanel(t).get("/jobs/1/progress", "HX-Request", "true")
	if res.StatusCode != http.StatusOK || res.Header.Get("HX-Redirect") != "/login" || res.body != "" {
		t.Errorf("%d %v %q", res.StatusCode, res.Header, res.body)
	}
}

func TestARouteIsPrivateByDefault(t *testing.T) {
	p := newPanel(t)
	p.handle("GET /new-screen", func(w http.ResponseWriter, r *http.Request) error {
		t.Error("reached without a session")
		return nil
	})
	if res := p.get("/new-screen"); !res.redirectsTo("/login") {
		t.Errorf("status %d", res.StatusCode)
	}
}

func TestContradictoryRoutesPanic(t *testing.T) {
	p := newPanel(t)
	nothing := func(http.ResponseWriter, *http.Request) error { return nil }
	question := func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
		return texts.Verbatim("Sure?"), true, nil
	}
	for name, register := range map[string]func(){
		"destructive GET":    func() { p.handle("GET /a", nothing, destructive("Delete")) },
		"destructive, any":   func() { p.handle("/b", nothing, destructive("Delete")) },
		"destructive public": func() { p.handle("POST /c", nothing, public, destructive("Delete")) },
		"asks, GET":          func() { p.handle("GET /d", nothing, asks("Close"), prepared(question)) },
		"asks, public":       func() { p.handle("POST /e", nothing, public, asks("Close"), prepared(question)) },
		"asks, in a form": func() {
			again := func(http.ResponseWriter, *http.Request, int, texts.Text) error { return nil }
			p.handle("POST /h", nothing, asks("Close"), prepared(question), inForm(again))
		},
		"asks for nothing": func() { p.handle("POST /f", nothing, asks("Close")) },
		"asks twice":       func() { p.handle("POST /g", nothing, asks("Close"), destructive("Delete"), prepared(question)) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			register()
		}()
	}
}

func TestPostsFromOtherSitesAreRefused(t *testing.T) {
	p := signedIn(t)
	before := len(p.audited())
	posts := 0
	for _, rt := range p.routes {
		method, path := rt.path()
		if method != "POST" {
			continue
		}
		posts++
		for _, header := range [][]string{
			{"Origin", "https://evil.example"},
			{"Origin", "null"},
			{"Sec-Fetch-Site", "cross-site"},
			{"Sec-Fetch-Site", "same-site"},
		} {
			if res := p.do("POST", path, url.Values{}, header...); res.StatusCode != http.StatusForbidden {
				t.Errorf("%s with %v: %d, want 403", rt.pattern, header, res.StatusCode)
			}
		}
	}
	if posts < 4 {
		t.Errorf("only %d POST routes", posts)
	}
	if after := len(p.audited()); after != before {
		t.Errorf("%d refused requests did something", after-before)
	}
	if res := p.do("POST", "/logout", nil, "Origin", "http://example.com"); !res.redirectsTo("/login") {
		t.Errorf("own origin: %d", res.StatusCode)
	}
}

func TestSecurityHeaders(t *testing.T) {
	p := signedIn(t)
	id := p.createJob("Job")
	p.handle("GET /test/panic", func(http.ResponseWriter, *http.Request) error { panic("test") })
	p.handle("GET /test/error", func(http.ResponseWriter, *http.Request) error { return errors.New("test") })
	for request, status := range map[string]int{
		"GET /":                         200,
		"GET /sites":                    200,
		"GET /sites/new":                200,
		"GET /sites/7":                  404,
		fmt.Sprintf("GET /jobs/%d", id): 200,
		"GET /account":                  200,
		"GET /login":                    303,
		"GET /nothing":                  404,
		"GET /setup/x":                  404,
		"POST /setup/x":                 403,
		"GET /static/nothing":           404,
		"GET /test/panic":               500,
		"GET /test/error":               500,
		"POST /logout":                  403,
	} {
		method, path, _ := strings.Cut(request, " ")
		res := p.do(method, path, nil, "Sec-Fetch-Site", "cross-site")
		if res.StatusCode != status {
			t.Errorf("%s: %d, want %d", request, res.StatusCode, status)
		}
		referrer := "same-origin"
		if path == "/setup/x" {
			referrer = "strict-origin"
		}
		checkHeaders(t, request, res, "no-store", referrer)
	}
	res := p.get(p.static.url("app.css"))
	if res.StatusCode != 200 {
		t.Errorf("app.css: %d", res.StatusCode)
	}
	checkHeaders(t, "app.css", res, "public, max-age=31536000, immutable", "same-origin")
}

func checkHeaders(t *testing.T, name string, res response, caching, referrer string) {
	t.Helper()
	for header, want := range map[string]string{
		"Content-Security-Policy": "default-src 'self'; img-src 'self' data:; object-src 'none'; frame-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         referrer,
		"Cache-Control":           caching,
	} {
		if got := res.Header.Values(header); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: %s = %q, want %q", name, header, got, want)
		}
	}
}

func TestErrorsShowNoDetails(t *testing.T) {
	p := signedIn(t)
	p.handle("GET /test/panic", func(http.ResponseWriter, *http.Request) error { panic("detail 1") })
	p.handle("GET /test/error/{token}", func(http.ResponseWriter, *http.Request) error { return errors.New("detail 2") })
	for _, path := range []string{"/test/panic", "/test/error/token-in-the-path"} {
		res := p.get(path)
		if res.StatusCode != 500 || strings.Contains(res.body, "detail 1") || strings.Contains(res.body, "detail 2") {
			t.Errorf("%s: %d %s", path, res.StatusCode, res.text())
		}
	}
	log := p.log.String()
	if !strings.Contains(log, "detail 1") || !strings.Contains(log, "detail 2") {
		t.Errorf("the log lacks the details: %s", log)
	}
	if strings.Contains(log, "token-in-the-path") {
		t.Errorf("the log has a path, which can contain a setup token: %s", log)
	}
}

func TestLargeAndBrokenForms(t *testing.T) {
	p := newPanel(t)
	if res := p.post("/login", "login", strings.Repeat("x", maxBody)); res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("large form: %d, want 413", res.StatusCode)
	}
	// Without a session, a form is small. The largest one that somebody can need still gets to its page.
	link, longest := p.setupLink(""), strings.Repeat("%", 1024)
	for path, fields := range map[string][]string{
		"/login": {"login", strings.Repeat("a", 64), "password", longest, "code", strings.Repeat("%", 64)}, link: {"login", "second", "password", longest, "password2", longest, "code", "000000"}, "/login/passkey": {passkeyField, strings.Repeat("x", 5<<10)},
	} {
		if res := p.post(path, fields...); res.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("the longest form at %s: %d, want 422", path, res.StatusCode)
		}
		if res := p.post(path, append(fields, "more", strings.Repeat("x", strangerBody))...); res.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("more at %s: %d, want 413", path, res.StatusCode)
		}
	}
	r := httptest.NewRequest("POST", "/login", strings.NewReader("login=%zz"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res := p.send(r); res.StatusCode != http.StatusBadRequest {
		t.Errorf("broken form: %d, want 400", res.StatusCode)
	}
}

func TestClientAddress(t *testing.T) {
	tcp := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	unix := &net.UnixAddr{Name: "/run/web.sock", Net: "unix"}
	for name, tt := range map[string]struct {
		local  net.Addr
		remote string
		realIP []string
		want   string // "" for an error
	}{
		"TCP":                      {tcp, "198.51.100.7:4000", nil, "198.51.100.7"},
		"TCP with a forged header": {tcp, "198.51.100.7:4000", []string{"203.0.113.9"}, "198.51.100.7"},
		"TCP, IPv4 over IPv6":      {tcp, "[::ffff:198.51.100.7]:4000", nil, "198.51.100.7"},
		"TCP, zone":                {tcp, "[fe80::1%en0]:4000", nil, "fe80::1"},
		"unknown listener":         {nil, "198.51.100.7:4000", []string{"203.0.113.9"}, "198.51.100.7"},
		"Unix":                     {unix, "@", []string{"203.0.113.9"}, "203.0.113.9"},
		"Unix, IPv6":               {unix, "", []string{"2001:db8::1"}, "2001:db8::1"},
		"Unix, zone":               {unix, "@", []string{"fe80::1%login failed"}, "fe80::1"},
		"Unix without the header":  {unix, "@", nil, ""},
		"Unix, two headers":        {unix, "@", []string{"203.0.113.9", "203.0.113.8"}, ""},
		"Unix, a list":             {unix, "@", []string{"203.0.113.9, 203.0.113.8"}, ""},
		"Unix, garbage":            {unix, "@", []string{"localhost"}, ""},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tt.remote
		if tt.local != nil {
			r = r.WithContext(contextWithLocalAddr(r.Context(), tt.local))
		}
		for _, v := range tt.realIP {
			r.Header.Add("X-Real-IP", v)
		}
		addr, err := clientAddr(r)
		if tt.want == "" {
			if err == nil {
				t.Errorf("%s: %v, want an error", name, addr)
			}
			continue
		}
		if err != nil || addr.String() != tt.want {
			t.Errorf("%s: %v, %v, want %s", name, addr, err, tt.want)
		}
	}
}

// Without the address, all clients would share one limit on failed logins.
func TestAProxyWithoutXRealIPIsAnError(t *testing.T) {
	p := newPanel(t)
	r := httptest.NewRequest("GET", "/login", nil)
	r = r.WithContext(contextWithLocalAddr(r.Context(), &net.UnixAddr{Name: "s", Net: "unix"}))
	if res := p.send(r); res.StatusCode != 500 || !strings.Contains(p.log.String(), "X-Real-IP") {
		t.Errorf("%d, log %q", res.StatusCode, p.log)
	}
}

func TestStaticFiles(t *testing.T) {
	p := newPanel(t)
	for name, kind := range map[string]string{
		"app.css":                      "text/css",
		"app.js":                       "text/javascript",
		"icon.svg":                     "image/svg+xml",
		"vendor/htmx/htmx.min.js":      "text/javascript",
		"vendor/tabler/tabler.min.css": "text/css",
		"vendor/tabler/LICENSE":        "text/plain",
	} {
		res := p.get(p.static.url(name))
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), kind) || res.body == "" {
			t.Errorf("%s: %d %q, %d bytes", name, res.StatusCode, res.Header.Get("Content-Type"), len(res.body))
		}
	}
	if a, b := p.static.url("app.css"), p.static.url("app.js"); strings.Split(a, "/")[2] == strings.Split(b, "/")[2] {
		t.Errorf("%s and %s have the same hash", a, b)
	}
	// An old URL must not be cached for a year with new content.
	for _, path := range []string{"/static/", "/static/app.css", "/static/0123456789abcdef/app.css", "/static/vendor/"} {
		if res := p.get(path); res.StatusCode != 404 || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q", path, res.StatusCode, res.Header.Get("Cache-Control"))
		}
	}
}

func TestMenuListsExistingPages(t *testing.T) {
	p := signedIn(t)
	for _, m := range append(slices.Clone(menu), menuEntry{Path: "/account"}) { // that one is behind the name of the user
		res := p.get(m.Path)
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", m.Path, res.StatusCode)
		}
		current := 0
		for n := range res.nodes() {
			if attr(n, "aria-current") != "" {
				current++
				if attr(n, "href") != m.Path {
					t.Errorf("%s: the current entry is %s", m.Path, attr(n, "href"))
				}
			}
		}
		if current != 1 {
			t.Errorf("%s: %d current entries", m.Path, current)
		}
	}
}

// TestMarkup checks what the content security policy and accessibility need,
// for every page there is.
func TestMarkup(t *testing.T) {
	p := signedIn(t)
	id := p.createJob("Job")
	p.handle("POST /test/delete", func(http.ResponseWriter, *http.Request) error { return nil }, destructive("Delete it"))
	pages := map[string]response{
		"jobs":    p.get("/jobs"),
		"job":     p.get(fmt.Sprintf("/jobs/%d", id)),
		"account": p.get("/account"),
		"confirm": p.post("/test/delete", "a", "1"),
		"error":   p.get("/nothing"),
	}
	p.hasPHP("8.4")
	pages["no sites"] = p.get("/sites")
	pages["new site"] = p.get("/sites/new")
	pages["failed new site"] = p.createSite("domain", "x", "aliases", "x", "php", "", "public_dir", "..")
	pages["new site, bad kind"] = p.createSite("domain", "shop.example.com", "kind", "")
	pages["new site, proxy"] = p.createSite("domain", "a.example", "kind", "proxy", "proxy", "x")
	p.createSite("domain", "a.example")
	site := sitePath(p.site())
	pages["working site"] = p.get(site)
	pages["working site, PHP"] = p.get(site + "/php")
	pages["working site, settings"] = p.get(site + "/settings")
	p.finish(store.JobSucceeded, "") // the one of the job page
	p.finish(store.JobFailed, "message")
	pages["sites"] = p.get("/sites")
	pages["failed site"] = p.get(site)
	pages["PHP"] = p.get("/php")
	pages["failed site, PHP"] = p.post(site+"/php", "version", p.version())
	pages["failed site, settings"] = p.get(site + "/settings")
	pages["not deleted"] = p.post(site+"/delete", "version", p.version())
	pages["job of a site"] = p.get(fmt.Sprintf("/jobs/%d", p.site().Job.ID))
	var firewallOn atomic.Bool
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpFirewallStatus:
			return api.FirewallStatus{Installed: true, Active: firewallOn.Load(), Refuses: true}, nil
		case api.OpDBList:
			return api.DBList{Databases: []api.Database{{Name: dbName("shop"), User: dbName("shop"), ID: "1"}, {Name: dbName("blog"), User: dbName("blog"), ID: "2"}}}, nil
		case api.OpCronStatus:
			return api.CronStatus{Jobs: []api.CronJobStatus{{ID: 1, Schedule: "@daily", Command: "old"}, {ID: 2, Schedule: "@daily", Command: "older"}}}, nil
		case api.OpSSHKeysStatus:
			return api.SSHKeysStatus{Keys: []api.PresentKey{{ID: "a", Name: "one"}, {ID: "b", Name: "two"}}}, nil
		case api.OpDBResetPassword:
			return api.DBSecret{Password: dbPassword}, nil
		}
		return nil, nil
	})
	pages["databases"] = p.get(site + "/databases")
	pages["databases, bad name"] = p.post(site+"/databases", "version", p.version(), "kind", "mariadb", "new_name", "!", "new_user", "!")
	pages["databases, question"] = p.post(site+"/databases/password", "version", p.version(), "name", "shop", "id", "1", "passwords", "0")
	pages["databases, password"] = p.confirm(pages["databases, question"])
	open := func() response {
		return p.post(site+"/databases/direct", "version", p.version(), "name", "shop", "id", "1", "passwords", "0", "addresses", "203.0.113.9")
	}
	pages["direct access, no firewall"] = open()
	firewallOn.Store(true)
	pages["direct access, question"] = open()
	pages["databases, not deleted"] = p.post(site+"/databases/delete", "version", p.version(), "database", "shop 1")
	access := site + "/access"
	pages["access"] = p.get(access)
	pages["access, errors"] = p.change(pages["access"], access, "redirects", "x", "blocked", "x")
	pages["access, warning"] = p.change(pages["access"], access, "blocked", clientIP, "cloudflare_only", "on")
	pages["access, conflict"] = p.post(access, "version", "0", "redirects", "/a /b", "http3", "on", "main_domain_only", "on", "cloudflare_only", "on")
	pages["access, password errors"] = p.change(pages["access"], access+"/password", "user", "!")
	pages["access, no code"] = p.change(pages["access"], access+"/password", "user", "bob", "password", "long enough")
	pages["access, question"] = p.change(pages["access"], access, "redirects", "/a https://elsewhere.example/")
	pages["settings, question"] = p.change(pages["failed site, settings"], site+"/settings", "public_dir", "", "php", "8.4")
	network := site + "/network"
	p.requestNetwork(closedExcept([]string{"26"}))
	p.finish(store.JobSucceeded, "")
	pages["network"] = p.get(network)
	pages["network, question without a code"] = p.change(pages["network"], network+"/remove")
	p.agree(pages["network, question without a code"])
	pages["network, waiting"] = p.get(network)
	p.finish(store.JobSucceeded, "")
	pages["network, one less"] = p.get(network)
	pages["network, errors"] = p.change(pages["network, one less"], network+"/allow-network", "network", "x", "network_port", "x")
	pages["network, question"] = p.change(pages["network, one less"], network+"/allow-port", "port", "25")
	pages["TLS, no code"] = p.change(p.get(site+"/tls"), site+"/tls/upload", "certificate", "CERTIFICATE", "key", "x")
	pages["SSH"] = p.get(site + "/ssh")
	pages["SSH, question"] = p.change(pages["SSH"], site+"/ssh", "public_key", keyOfOla, "key_name", "Ola")
	pages["SSH, another question"] = p.submit(site+"/ssh/unlisted/delete", pages["SSH"].form(site+"/ssh/unlisted/delete"))
	firewall := p.get("/firewall")
	pages["firewall, errors"] = p.change(firewall, "/firewall", "port", "x", "proto", "x", "source", "x", "note", "x\u202e")
	pages["firewall, question"] = p.change(firewall, "/firewall", "port", "3000")
	p.change(pages["firewall, question"], "/firewall", codeField, p.code())
	p.finish(store.JobSucceeded, "")
	pages["firewall"] = p.get("/firewall")
	cron := site + "/cron"
	pages["cron"] = p.get(cron)
	pages["cron, bad job"] = p.change(pages["cron"], cron, "schedule", "x", "command", "")
	pages["cron, question"] = p.change(pages["cron"], cron, "preset", "@daily", "command", "true")
	p.confirm(pages["cron, question"])
	pages["cron, waiting"] = p.get(cron)
	var cronID int64
	for n := range pages["cron, waiting"].nodes() {
		if rest, ok := strings.CutPrefix(attr(n, "action"), cron+"/"); ok && strings.HasSuffix(rest, "/run") {
			fmt.Sscan(strings.TrimSuffix(rest, "/run"), &cronID)
		}
	}
	pages["cron job"] = p.get(fmt.Sprintf("%s/%d", cron, cronID))
	pages["cron job, output"] = p.get(fmt.Sprintf("%s/%d/output", cron, cronID))
	admin := p.cookie
	p.cookie = nil
	pages["login"] = p.get("/login")
	pages["failed login"] = p.post("/login", "login", "admin")
	fresh := newPanel(t)
	link := fresh.setupLink("")
	pages["setup"] = fresh.get(link)
	pages["failed setup"] = fresh.post(link, "login", "!", "password", "a", "password2", "b")
	pages["recovery codes"] = fresh.setup(link, "first")
	p.account("second")
	p.cookie = admin
	pages["reset"] = p.get(p.setupLink("second"))

	for name, res := range pages {
		if strings.Contains(name, "question") && !res.isQuestion() {
			t.Errorf("%s: this is no question: %d %s", name, res.StatusCode, res.text())
		}
		checkDocumentation(t, name, res)
		ids := map[string]bool{}
		for n := range res.nodes() {
			if id := attr(n, "id"); id != "" {
				if ids[id] {
					t.Errorf("%s: the ID %s is used twice", name, id)
				}
				ids[id] = true
			}
		}
		labels := map[string]bool{}
		main, h1 := 0, 0
		for n := range res.nodes() {
			if n.Type != html.ElementNode {
				continue
			}
			for _, a := range n.Attr {
				if a.Key == "style" || strings.HasPrefix(a.Key, "on") || strings.HasPrefix(a.Key, "hx-on") || strings.Contains(a.Val, "ZgotmplZ") {
					t.Errorf("%s: <%s %s=%q>", name, n.Data, a.Key, a.Val)
				}
				if a.Key == "aria-describedby" {
					for id := range strings.FieldsSeq(a.Val) {
						if !ids[id] {
							t.Errorf("%s: aria-describedby names the missing ID %s", name, id)
						}
					}
				}
				if (a.Key == "src" || a.Key == "href") && strings.HasPrefix(a.Val, "/static/") && p.get(a.Val).StatusCode != 200 {
					t.Errorf("%s: %s is missing", name, a.Val)
				}
			}
			switch n.Data {
			case "style":
				t.Errorf("%s: a style element", name)
			case "script":
				if attr(n, "src") == "" || n.FirstChild != nil {
					t.Errorf("%s: an inline script", name)
				}
			case "label":
				labels[attr(n, "for")] = true
			case "main":
				main++
			case "h1":
				h1++
			}
		}
		for n := range res.nodes() {
			hidden := attr(n, "type") == "hidden" || slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == "hidden" })
			if n.Type == html.ElementNode && !hidden && (n.Data == "input" || n.Data == "select" || n.Data == "textarea") &&
				!labels[attr(n, "id")] {
				t.Errorf("%s: the field %q has no label", name, attr(n, "name"))
			}
		}
		if main != 1 || h1 != 1 {
			t.Errorf("%s: %d main, %d h1", name, main, h1)
		}
		if !strings.Contains(res.body, `"includeIndicatorStyles":false`) || !strings.Contains(res.body, `"allowEval":false`) {
			t.Errorf("%s: no htmx configuration", name)
		}
	}
}

func TestDestructiveRoutesNeedAFreshCode(t *testing.T) {
	p := signedIn(t)
	var deleted []url.Values
	p.handle("POST /test/{id}/delete", func(w http.ResponseWriter, r *http.Request) error {
		deleted = append(deleted, r.PostForm)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}, destructive("Delete the site"))
	fields := []string{"name", "<script>a.example", "keep", "files", "keep", "database"}
	want := url.Values{"name": {"<script>a.example"}, "keep": {"files", "database"}}
	send := func(code ...string) response {
		t.Helper()
		if code == nil {
			return p.post("/test/7/delete", fields...)
		}
		return p.post("/test/7/delete", append(slices.Clone(fields), codeField, code[0])...)
	}

	used := p.code()
	if err := p.Auth.Reauth(t.Context(), p.session(), used); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		res    response
		status int
		text   string
	}{
		"no code":    {send(), 200, "Delete the site"},
		"empty code": {send(""), 200, "Delete the site"},
		"wrong code": {send("000000"), 422, "Wrong code"},
		"used code":  {send(used), 422, "Wrong code"},
	} {
		if tt.res.StatusCode != tt.status || !strings.Contains(tt.res.text(), tt.text) {
			t.Errorf("%s: %d %s", name, tt.res.StatusCode, tt.res.text())
		}
		got := tt.res.inputs()
		if code, ok := got[codeField]; !ok || code[0] != "" {
			t.Errorf("%s: code field %q, want an empty one", name, code)
		}
		if fmt.Sprint(got["name"], got["keep"]) != fmt.Sprint(want["name"], want["keep"]) {
			t.Errorf("%s: fields %v, want %v", name, got, want)
		}
		if strings.Contains(tt.res.body, "<script>a.example") {
			t.Errorf("%s: a field is not escaped", name)
		}
		if !strings.Contains(tt.res.body, `action="/test/7/delete"`) {
			t.Errorf("%s: the form has another target", name)
		}
	}
	if len(deleted) != 0 {
		t.Fatalf("done without a valid code: %v", deleted)
	}

	if res := send(p.code()); !res.redirectsTo("/") {
		t.Fatalf("valid code: %d %s", res.StatusCode, res.text())
	}
	if len(deleted) != 1 || deleted[0].Encode() != want.Encode() {
		t.Errorf("the handler got %v, want %v", deleted, want)
	}

	for range 5 {
		send("000000")
	}
	if res := send(p.code()); res.StatusCode != http.StatusTooManyRequests || len(deleted) != 1 {
		t.Errorf("after five failures: %d, deleted %d times", res.StatusCode, len(deleted))
	}
	p.wantAudit("admin | confirm | Delete the site | " + clientIP + " | too many attempts")
}

func TestConfirmationLeadsBack(t *testing.T) {
	p := signedIn(t)
	p.handle("POST /delete", func(http.ResponseWriter, *http.Request) error { return nil }, destructive("Delete"))
	cancel := func(res response) string {
		for n := range res.nodes() {
			if n.Data == "a" && n.FirstChild != nil && n.FirstChild.Data == "Cancel" {
				return attr(n, "href")
			}
		}
		return ""
	}
	for referer, want := range map[string]string{
		"http://example.com/sites/7?tab=2": "/sites/7?tab=2",
		"https://evil.example/x":           "/",
		"http://example.com//evil.example": "/",
		"":                                 "/",
	} {
		res := p.do("POST", "/delete", url.Values{}, "Referer", referer)
		if got := cancel(res); got != want {
			t.Errorf("from %q: cancel leads to %q, want %q", referer, got, want)
		}
	}
	// The second attempt comes from the confirmation page itself.
	form := p.do("POST", "/delete", url.Values{}, "Referer", "http://example.com/sites/7").inputs()
	form.Set(codeField, "000000")
	if got := cancel(p.do("POST", "/delete", form, "Referer", "http://example.com/delete")); got != "/sites/7" {
		t.Errorf("after a wrong code: cancel leads to %q", got)
	}
	form.Set(backField, "//evil.example")
	if got := cancel(p.do("POST", "/delete", form)); got != "/" {
		t.Errorf("a forged way back: cancel leads to %q", got)
	}
}

func TestStartingAJobIsAudited(t *testing.T) {
	p := signedIn(t)
	p.handle("POST /start", func(w http.ResponseWriter, r *http.Request) error {
		return p.startJob(w, r, "site.apply", map[string]string{"domain": "a.example"}, texts.Of("titles.site_create", "site", "a.example"))
	})
	res := p.post("/start")
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs %+v, %v", jobs, err)
	}
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", jobs[0].ID)) || jobs[0].Actor != "admin" || string(jobs[0].Payload) != `{"domain":"a.example"}` {
		t.Errorf("%d %q, job %+v", res.StatusCode, res.Header.Get("Location"), jobs[0])
	}
	p.wantAudit(fmt.Sprintf("admin | site.apply | Create a.example | %s | queued as job %d", clientIP, jobs[0].ID))
}

func TestSecretFieldsAreNotEchoed(t *testing.T) {
	p := signedIn(t)
	var got url.Values
	p.handle("POST /delete", func(w http.ResponseWriter, r *http.Request) error {
		got = r.PostForm
		return nil
	}, destructive("Delete", "db_password", "key"))
	fields := []string{"name", "a.example", "db_password", "secret one", "key", "secret two", "key", "secret three"}
	for name, code := range map[string]string{"no code": "", "wrong code": "000000"} {
		res := p.post("/delete", append(slices.Clone(fields), codeField, code)...)
		if strings.Contains(res.body, "secret") || strings.Contains(res.body, "db_password") || res.inputs().Get("name") != "a.example" {
			t.Errorf("%s: %s", name, res.body)
		}
	}
	p.post("/delete", append(slices.Clone(fields), codeField, p.code())...)
	if got.Get("db_password") != "secret one" || len(got["key"]) != 2 {
		t.Errorf("a confirmed request reaches the handler with %v, want all fields", got)
	}
}

func TestFormsInAnotherFormatAreRefused(t *testing.T) {
	p := signedIn(t)
	called := false
	p.handle("POST /delete", func(http.ResponseWriter, *http.Request) error { called = true; return nil }, destructive("Delete"))
	for contentType, want := range map[string]int{
		"multipart/form-data; boundary=x": 415,
		"application/json":                415,
		"text/plain":                      415,
		"":                                415,
		"application/x-www-form-urlencoded; charset":       415,
		"application/x-www-form-urlencoded":                200,
		"Application/X-WWW-Form-Urlencoded; charset=UTF-8": 200,
	} {
		for _, path := range []string{"/delete", "/login"} {
			r := httptest.NewRequest("POST", path, strings.NewReader("a=1"))
			if contentType != "" {
				r.Header.Set("Content-Type", contentType)
			}
			want := want
			if path == "/login" && want == 200 {
				want = 422
			}
			if res := p.send(r); res.StatusCode != want {
				t.Errorf("%s as %q: %d, want %d", path, contentType, res.StatusCode, want)
			}
		}
	}
	if called {
		t.Error("the handler ran without a code")
	}
	// Without a body there is nothing to lose.
	r := httptest.NewRequest("POST", "/logout", nil)
	if res := p.send(r); !res.redirectsTo("/login") {
		t.Errorf("empty form without a type: %d", res.StatusCode)
	}
}

// Somebody at an unlocked computer has a session and no authenticator. What he could gain with
// that for good needs a code. A new route has to be added here, after an answer to the question
// what it gives to somebody like him.
func TestWhichRoutesNeedACode(t *testing.T) {
	const always, sometimes, never, asked = "always", "sometimes", "never", "never, but it asks"
	want := map[string]string{
		"POST /sites":                             sometimes, // a proxy, or a site that the server has already
		"POST /sites/{id}/settings":               sometimes, // see siteOpens
		"POST /sites/{id}/name":                   sometimes, // a name that the server does not know as one of the site, as in its settings, or the same as apply
		"POST /sites/{id}/name/remove":            asked,     // what goes gives nobody anything, or it is the same as apply
		"POST /sites/{id}/apply":                  sometimes, // if it opens what the server refuses in the network, otherwise only what somebody has confirmed before
		"POST /sites/{id}/recreate":               always,    // an empty one, which pushes the backups of the old one out
		"POST /sites/{id}/delete":                 always,
		"POST /sites/{id}/php":                    sometimes, // the same as apply
		"POST /sites/{id}/tls/issue":              never,
		"POST /sites/{id}/tls/mode":               sometimes, // the same as apply, and for any other certificate, but from a self-signed one to Let's Encrypt
		"POST /sites/{id}/tls/hsts":               sometimes, // the same as apply, and to turn it off
		"POST /sites/{id}/tls/upload":             always,
		"POST /sites/{id}/access":                 sometimes, // see accessOpens
		"POST /sites/{id}/access/password":        always,
		"POST /sites/{id}/access/password/delete": always,
		"POST /sites/{id}/databases":              never, // a new and empty one, which nobody reaches from outside. It asks before it installs the server for it
		"POST /sites/{id}/databases/password":     always,
		"POST /sites/{id}/databases/delete":       always,

		"POST /sites/{id}/databases/direct":          always,
		"POST /sites/{id}/databases/direct/change":   sometimes, // if somebody gets in who does not now, or can do more
		"POST /sites/{id}/databases/direct/password": always,
		"POST /sites/{id}/databases/direct/off":      never,

		"POST /sites/{id}/redis":                  sometimes, // if one that is there can lose jobs by it. A new one is empty, and only the site reaches it
		"POST /sites/{id}/redis/apply":            sometimes, // the same. The rest is only what somebody has confirmed before
		"POST /sites/{id}/redis/{name}":           sometimes, // if jobs and sessions can be lost by it, see redisLoses
		"POST /sites/{id}/redis/{name}/remove":    always,
		"POST /sites/{id}/cron":                   always,
		"POST /sites/{id}/cron/apply":             asked, // only what somebody has confirmed before
		"POST /sites/{id}/cron/{job}":             always,
		"POST /sites/{id}/cron/{job}/enable":      sometimes, // not to disable it
		"POST /sites/{id}/cron/{job}/run":         always,
		"POST /sites/{id}/cron/{job}/stop":        never,
		"POST /sites/{id}/cron/{job}/delete":      always,
		"POST /sites/{id}/programs":               always,
		"POST /sites/{id}/programs/apply":         sometimes, // if it starts what does not run
		"POST /sites/{id}/program/{name}":         sometimes, // if it starts what does not run
		"POST /sites/{id}/program/{name}/restart": sometimes, // if it does not run. Otherwise it only asks, and the site can do that itself
		"POST /sites/{id}/program/{name}/delete":  always,
		"POST /sites/{id}/ssh":                    always,
		"POST /sites/{id}/ssh/apply":              asked, // but a code if it lets in a key that the server lacks
		"POST /sites/{id}/ssh/{key}/delete":       always,
		"POST /sites/{id}/ssh/unlisted/delete":    always,
		"POST /sites/{id}/network/remove":         sometimes, // only takes something away, unless what the server refuses now comes along
		"POST /sites/{id}/network/allow-port":     always,    // the site, and whoever is in it, gets to more
		"POST /sites/{id}/network/allow-network":  always,    // the same
		"POST /sites/{id}/backups/run":            never,     // a copy, which only root can read
		"POST /sites/{id}/backups/restore":        always,
		"POST /backups/run":                       never,
		"POST /backups/restore/{domain}":          always,    // its programs run again, and its SSH keys let people in
		"POST /backups/schedule":                  sometimes, // not for more backups than now
		"POST /server/services/restart":           asked,     // only what cannot lock anybody out, and it comes back
		"POST /server/updates/look":               never,     // installs nothing
		"POST /server/updates/install":            never,     // from the repositories of the server
		"POST /server/updates/mode":               sometimes, // not to have them installed by themselves
		"POST /server/reboot":                     always,
		"POST /server/gate":                       always,
		"POST /server/gate/remove":                always,
		"POST /server/advice/hide":                never, // it stays on the page, below the others
		"POST /server/advice/show":                never,
		"POST /php/install":                       never, // from the repositories of the server
		"POST /php/remove":                        always,
		"POST /php/extensions/add":                always, // every site of the version gets it, and is restarted
		"POST /php/extensions/remove":             always,
		"POST /firewall":                          always,
		"POST /firewall/apply":                    sometimes, // if a rule of somebody else goes that keeps somebody out
		"POST /firewall/port":                     sometimes, // if somebody gets in who does not now
		"POST /firewall/port/delete":              sometimes, // as for "apply"
		"POST /firewall/ssh":                      sometimes, // as for a port
		"POST /account/password":                  never,     // asks for the password and a code itself
		"POST /account/language":                  never,     // the same words in another language
		"POST /account/passkeys":                  never,     // asks for the password and a code itself, and never takes a passkey
		"POST /account/passkeys/new":              never,     // only takes the answer to what the one above has sent after the code
		"POST /account/passkeys/{id}/remove":      always,
		"POST /warnings/hide":                     always,
		"POST /warnings/show":                     never, // brings back what somebody has hidden
		"POST /logout":                            never,
	}
	p := newPanel(t)
	for _, rt := range p.routes {
		if !strings.HasPrefix(rt.pattern, "POST ") || rt.public {
			continue
		}
		needs, known := want[rt.pattern]
		delete(want, rt.pattern)
		fits := false
		switch needs {
		case always:
			fits = rt.destructive != "" // one that asks lets some requests pass without a code
		case sometimes:
			fits = (rt.destructive != "" || rt.asks != "") && rt.prepare != nil // only that can say when
		case asked:
			fits = rt.asks != "" && rt.prepare != nil
		case never:
			fits = rt.destructive == "" && rt.asks == ""
		}
		if !known || !fits {
			t.Errorf("%s: with a code %q, only asks %q, want %q", rt.pattern, rt.destructive, rt.asks, needs)
		}
	}
	for pattern := range want {
		t.Errorf("there is no route %s", pattern)
	}
}

// Whoever does two things one after the other waits for the next code, and wants to know why.
func TestFieldsForACodeSayThatEachWorksOnce(t *testing.T) {
	p := newServerPanel(t)
	site := sitePath(p.activeSite("a.example"))
	for _, page := range []response{p.get(site + "/settings"), p.get(site + "/databases"), p.get(site + "/tls"), p.get(site + "/access"), p.get("/account"), p.post("/server/reboot", "boot", "one")} {
		fields := 0
		for n := range page.nodes() {
			if name := attr(n, "name"); n.Data == "input" && (name == codeField || name == "code") {
				fields++
			}
		}
		if fields > 0 && strings.Count(page.text(), "Each code works once, and a new one comes every 30 seconds.") != fields {
			t.Errorf("%d fields: %s", fields, page.text())
		}
	}
}

// Whoever is told to look into a log cannot free the disk.
func TestAFullDiskIsNamed(t *testing.T) {
	p := newPanel(t)
	var freed bool
	p.handle("GET /test/full", func(http.ResponseWriter, *http.Request) error {
		return fmt.Errorf("start session: %w", &store.FullError{Freed: freed, Err: errors.New("detail")})
	}, public)
	for _, want := range []string{"Free some space over SSH", "try the same once more"} {
		res := p.get("/test/full")
		wantText(t, want, res, "The disk of the server is full", want, "sudo simple-panel backup retention --days 7 --once")
		if res.StatusCode != http.StatusInsufficientStorage || strings.Contains(res.body, "detail") || !strings.Contains(res.body, `href="`+docs.SiteDiskFull+`"`) {
			t.Errorf("%d %s", res.StatusCode, res.body)
		}
		freed = true
	}
	// Whoever is signed in reads about it in the panel.
	p = signedIn(t)
	p.handle("GET /test/full", func(http.ResponseWriter, *http.Request) error { return &store.FullError{Err: errors.New("detail")} })
	if res := p.get("/test/full"); !strings.Contains(res.body, `href="/docs/backups#the-disk-is-full"`) || strings.Contains(res.body, docs.Site) || !p.get("/docs/backups").ids()["the-disk-is-full"] {
		t.Errorf("%d %s", res.StatusCode, res.body)
	}
}
