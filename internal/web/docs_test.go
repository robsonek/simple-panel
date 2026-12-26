package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// Before the sign-in nobody may learn which version this is, and so for which holes to look. See
// TestMarkup, which looks at every page.
func checkDocumentation(t *testing.T, name string, res response) {
	t.Helper()
	const link = `<a href="/docs"`
	signedIn := strings.Contains(res.body, `action="/logout"`)
	if strings.Contains(res.body, link) != signedIn {
		t.Errorf("%s: signed in: %t, and the link to the documentation is not as it should be: %s", name, signedIn, res.body)
	}
	if !signedIn && strings.Contains(res.body, testVersion) {
		t.Errorf("%s: tells the version without a session: %s", name, res.body)
	}
}

func TestOnlyWhoIsSignedInSeesTheVersion(t *testing.T) {
	p := signedIn(t)
	for _, path := range []string{"/", "/server", "/nothing"} {
		checkDocumentation(t, path, p.get(path))
	}
	p.cookie = nil
	for _, path := range []string{"/login", "/", "/server", "/nothing", "/setup/x", "/docs", "/docs/backups"} {
		res := p.get(path)
		checkDocumentation(t, path+" signed out", res)
		for name, values := range res.Header {
			if strings.Contains(strings.Join(values, " "), testVersion) {
				t.Errorf("%s: the header %s tells the version", path, name)
			}
		}
		checkDocumentation(t, path+" from elsewhere", p.get(path, "Sec-Fetch-Site", "none", "Sec-Fetch-Mode", "navigate"))
	}
}

// ids returns the anchors of a page.
func (r response) ids() map[string]bool {
	ids := map[string]bool{}
	for n := range r.nodes() {
		if id := attr(n, "id"); id != "" {
			ids[id] = true
		}
	}
	return ids
}

// Every link in the documentation of the panel leads to a page that is there, and to its heading.
func TestThePagesOfTheDocumentation(t *testing.T) {
	p := signedIn(t)
	pages := map[string]response{}
	open := func(path string) response {
		if _, ok := pages[path]; !ok {
			pages[path] = p.get(path)
		}
		return pages[path]
	}
	for _, chapter := range documentation().Chapters {
		for _, page := range chapter.Pages {
			res := open(page.Link)
			if res.StatusCode != http.StatusOK || !strings.Contains(res.body, "<title>"+html.EscapeString(page.Title)+" ") {
				t.Fatalf("%s: %d %s", page.Link, res.StatusCode, res.body)
			}
			if got := res.Header.Get("Content-Security-Policy"); got != contentSecurityPolicy {
				t.Errorf("%s: %s", page.Link, got)
			}
			if !strings.Contains(res.body, "For simple-panel "+testVersion) {
				t.Errorf("%s: does not say for which version it is", page.Link)
			}
			current := 0
			for n := range res.nodes() {
				if n.Data == "script" && !strings.HasPrefix(attr(n, "src"), "/static/") || n.Data == "style" || has(n, "style") {
					t.Errorf("%s: <%s>, which the panel does not allow", page.Link, n.Data)
				}
				if attr(n, "aria-current") == "page" {
					current++
				}
				target, anchor, inPage := strings.Cut(attr(n, "href"), "#")
				if n.Data != "a" || target != "/docs" && !strings.HasPrefix(target, "/docs/") {
					continue // wrongIDs has looked at links within the page
				}
				if there := open(target); there.StatusCode != http.StatusOK || inPage && !there.ids()[anchor] {
					t.Errorf("%s: the link to %s leads to nothing", page.Link, attr(n, "href"))
				}
			}
			if current != 2 { // of the main menu, and of the documentation
				t.Errorf("%s: %d current pages in the navigation", page.Link, current)
			}
		}
	}
	for _, path := range []string{"/docs/", "/docs/README", "/docs/nothing", "/docs/backups.md", "/docs/releasing", "/docs/backups/x"} {
		if res := p.get(path); res.StatusCode != http.StatusNotFound || !strings.Contains(res.body, "This page does not exist.") {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	p.cookie = nil
	for _, path := range []string{"/docs", "/docs/backups", "/docs/nothing"} {
		if res := p.get(path); !res.redirectsTo("/login") {
			t.Errorf("%s without a session: %d", path, res.StatusCode)
		}
	}
}

// withoutHelp are the pages that lead to no place in the documentation, and why.
var withoutHelp = map[string]string{
	"sites_programs": "docs/programs.md is still to be written", "sites_program": "docs/programs.md is still to be written",
	"docs": "it is the documentation", "error": "it says what is wrong",
	"login": "it needs no session", "setup": "it needs no session", "recovery": "it needs no session",
}

func TestEveryPageOfThePanelHasHelp(t *testing.T) {
	p := newPanel(t)
	for name := range p.pages {
		place, ok := help[name]
		if ok == (withoutHelp[name] != "") {
			t.Errorf("the page %s has to be in either help or withoutHelp", name)
		}
		if _, err := documentation().Address(place); ok && err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name := range help {
		if p.pages[name] == nil {
			t.Errorf("there is no page %s", name)
		}
	}
}

func TestHelpIsOnThePages(t *testing.T) {
	p := signedIn(t)
	p.hasPHP("8.4")
	p.createSite("domain", "a.example")
	site := sitePath(p.site())
	for path, want := range map[string]string{
		"/": "/docs/server#the-dashboard", "/account": "/docs/access#your-account", "/backups": "/docs/backups",
		site: "/docs/sites#the-overview-of-a-site", site + "/cron": "/docs/cron", site + "/databases": "/docs/databases",
		"/docs": "", "/nothing": "",
	} {
		var links []string
		for n := range p.get(path).nodes() {
			if n.Data == "a" && slices.Contains(strings.Fields(attr(n, "class")), "header-help") {
				links = append(links, attr(n, "href"))
				if attr(n, "target") != "_blank" || attr(n, "rel") != "noopener" {
					t.Errorf("%s: help takes the place of the page, and of what is typed there", path)
				}
			}
		}
		if got := strings.Join(links, " "); got != want {
			t.Errorf("%s: help at %q, want %q", path, got, want)
		}
	}
}
