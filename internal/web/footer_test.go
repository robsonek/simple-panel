package web

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/store"
)

// footerOf returns the words at the end of a page and where its links lead.
func footerOf(t *testing.T, page response) (words string, links []string) {
	t.Helper()
	for n := range page.nodes() {
		if n.Data != "footer" {
			continue
		}
		for a := range n.Descendants() {
			if a.Type != html.ElementNode || a.Data != "a" {
				continue
			}
			links = append(links, attr(a, "href"))
			if outside := strings.HasPrefix(attr(a, "href"), "https://"); outside && (attr(a, "target") != "_blank" || attr(a, "rel") != "noopener noreferrer") || !outside && has(a, "target") {
				t.Errorf("the link to %s opens in the wrong way", attr(a, "href"))
			}
		}
		return textOf(n), links
	}
	t.Fatalf("a page has no end: %.300s", page.body)
	return "", nil
}

// Every page has the same end. Before the sign-in nobody learns from it which version this is.
func TestTheEndOfEachPage(t *testing.T) {
	const license, issues, project = "https://github.com/robsonek/simple-panel/blob/main/LICENSE", "https://github.com/robsonek/simple-panel/issues", "https://robsonek.github.io/simple-panel/"
	p := newPanel(t)
	for _, path := range []string{"/login", "/recovery", "/setup/nothing", "/nothing"} {
		page := p.get(path)
		if page.StatusCode == 303 {
			continue
		}
		words, links := footerOf(t, page)
		if !slices.Equal(links, []string{license, project}) || strings.Contains(page.body, testVersion) || strings.Contains(words, "Version") {
			t.Errorf("%s: %q, %q", path, words, links)
		}
	}
	p = signedIn(t)
	for _, path := range []string{"/", "/sites", "/docs", "/account", "/nothing"} {
		words, links := footerOf(t, p.get(path))
		if !slices.Equal(links, []string{license, "/docs", issues, project}) || !strings.HasSuffix(words, "Version "+testVersion) {
			t.Errorf("%s: %q, %q", path, words, links)
		}
	}
	text, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	words, _ := footerOf(t, p.get("/"))
	if year := regexp.MustCompile(`Copyright \(c\) (\S+) `).FindSubmatch(text); year == nil || !strings.HasPrefix(words, "© "+string(year[1])+" simple-panel ") {
		t.Errorf("%q has another year than LICENSE: %q", words, year)
	}
}

// What stays in view must cover nothing, and there is one way to the tabs at each width. No other test sees that.
func TestTheRulesOfTheEndAndOfTheTabs(t *testing.T) {
	style, err := files.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	const wide, phone = "@media screen and (min-width: 768px) and (min-height: 30rem) {", "@media (max-width: 767.98px) {"
	outside, in := "", map[string]string{}
	at := ""
	for line := range strings.Lines(string(style)) {
		switch line = strings.TrimRight(line, "\n"); {
		case strings.HasPrefix(line, "@media"):
			at = line
		case line == "}":
			outside += line
			at = ""
		case at != "":
			in[at] += strings.TrimSpace(line)
		default:
			outside += strings.TrimSpace(line)
		}
	}
	for _, tt := range []struct{ within, rule string }{
		{in[wide], "html {scroll-padding-bottom: 3.5rem;}"},
		{in[wide], ".site-footer {position: sticky;z-index: 5;bottom: 0;}"},
		{outside, ".tabs > details {display: none;}"},
		{in[phone], ".tabs > details {display: block;"},
		{in[phone], ".tabs > details:not([open]) ~ a {display: none;}"},
	} {
		if strings.Count(tt.within, tt.rule) != 1 {
			t.Errorf("app.css does not have %s where it belongs", tt.rule)
		}
	}
	if n := strings.Count(string(style), "scroll-padding-bottom"); n != 1 || strings.Count(string(style), ".site-footer {") != 2 {
		t.Errorf("there are other rules for the end of the page as well")
	}
}

// A page below no tab has the row, and nothing that unfolds it by a name.
func TestAPageWithoutATab(t *testing.T) {
	p := sitesPanel(t)
	site := p.activeSite("a.example")
	p.handle("GET /test/header", func(w http.ResponseWriter, r *http.Request) error {
		return p.renderBlock(w, r, "sites_show", "site-header", siteView{Site: site, Page: "nothing"})
	})
	if res := p.get("/test/header"); res.StatusCode != 200 || !strings.Contains(res.body, `<nav class="tabs"`) || strings.Contains(res.body, "<details>") || !strings.Contains(res.body, sitePath(site)+"/logs") {
		t.Errorf("%d %s", res.StatusCode, res.body)
	}
}

// On a phone the tabs are folded, and what unfolds them says which one this is. Each tab is there once.
func TestThePlaceOfATab(t *testing.T) {
	p := sitesPanel(t)
	for kind, tabs := range map[string]int{"php": len(siteTabs), "static": len(siteTabs) - 3} {
		domain := kind + ".example"
		p.createSite("domain", domain, "kind", kind)
		p.finish(store.JobSucceeded, "")
		sites, err := p.Store.Sites(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		site := sites[slices.IndexFunc(sites, func(s store.Site) bool { return s.Spec.Domain.String() == domain })]
		place := 0
		for _, tab := range siteTabs {
			if tab.OnlyPHP && kind != "php" {
				continue
			}
			place++
			page := p.get(sitePath(site) + tab.Path)
			_, nav, _ := strings.Cut(page.body, `<nav class="tabs"`)
			nav, _, _ = strings.Cut(nav, "</nav>")
			links := strings.Count(nav, "<a ")
			if want := fmt.Sprintf(`<span class="quiet">%d of %d tabs</span></summary></details>`, place, tabs); !strings.Contains(nav, want) || links != tabs {
				t.Errorf("%s%s: %d links, want %q in %s", kind, tab.Path, links, want, nav)
			}
		}
	}
}
