package web

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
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
			if current != 1 { // of the documentation, which is not in the main menu
				t.Errorf("%s: %d current pages in the navigation", page.Link, current)
			}
		}
	}
	for _, path := range []string{"/docs/", "/docs/README", "/docs/nothing", "/docs/backups.md", "/docs/releasing", "/docs/backups/x", "/docs/en/nothing", "/docs/pl", "/docs/pl/logs"} {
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

// readsIn gives the panel a made-up language that has the pages of the documentation in files, besides the English ones.
func (p *panel) readsIn(files map[string]string) *texts.Language {
	p.t.Helper()
	other := anotherLanguage(p.t)
	all := fstest.MapFS{}
	pages, err := fs.Glob(docs.Files, "*.md")
	if err != nil {
		p.t.Fatal(err)
	}
	for _, page := range pages {
		content, err := fs.ReadFile(docs.Files, page)
		if err != nil {
			p.t.Fatal(err)
		}
		all[page] = &fstest.MapFile{Data: content}
	}
	for name, content := range files {
		all[other.Tag+"/"+name] = &fstest.MapFile{Data: []byte(content)}
	}
	p.speaks(texts.English(), other)
	p.languages[1].ready().manual = sync.OnceValue(func() *docs.Docs { return translatedDocs(all, other, p.Log) })
	return other
}

func TestTheDocumentationIsInTheLanguageOfTheVisit(t *testing.T) {
	p := signedIn(t)
	made := map[string]map[string]string{}
	if progress, err := docs.Look(docs.Files, anotherLanguage(t), []string{"logs.md", "cron.md", "php.md"}); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(progress.Notes, &made); err != nil || len(made) != 3 {
		t.Fatal(err, made)
	}
	translated := func(file string) string { // with its headings alone
		title := "#"
		var b strings.Builder
		for range strings.Fields(made[file]["anchors"]) {
			fmt.Fprintf(&b, "%s Ｌｏｇｓ\n\n[ｓｓｈ](ssh.md) [ｃｒｏｎ](cron.md)\n\n", title)
			title = "##"
		}
		return b.String()
	}
	page, err := fs.ReadFile(docs.Files, "cron.md")
	if err != nil {
		t.Fatal(err)
	}
	// One has the English commands and no names of the panel, and the other one has no commands.
	logs, cron := translated("logs.md"), strings.NewReplacer("# Cron jobs", "# Ｃｒｏｎ", "**", "").Replace(string(page))
	made["php.md"]["english"] = "x"
	made["cron.md"]["english"], made["cron.md"]["anchors"] = "x", strings.Replace(made["cron.md"]["anchors"], " writing-a-schedule", " as-it-was", 1)
	notes, err := json.Marshal(made)
	if err != nil {
		t.Fatal(err)
	}
	other := p.readsIn(map[string]string{"logs.md": logs, "cron.md": cron, "php.md": translated("php.md"), docs.NotesFile: string(notes)})
	const (
		missing = "Ｔｈｅｒｅ ｉｓ ｎｏ ｕｐ-ｔｏ-ｄａｔｅ ｔｒａｎｓｌａｔｉｏｎ"
		behind  = "ｓｔｅｐｓ ｃａｎ ｂｅ ｍｉｓｓｉｎｇ ｏｒ ｗｒｏｎｇ ｈｅｒｅ"
		english = "Ｔｈｅｓｅ ａｒｅ ｔｈｅ Ｅｎｇｌｉｓｈ ｐａｇｅｓ"
		marked  = `<article class="card" lang="en" dir="ltr">`
		other1  = `<li lang="en" dir="ltr"><a href="/docs/ssh">SSH`
	)
	for path, tt := range map[string]struct{ has, hasNot []string }{
		"/docs/logs":     {[]string{"<title>Ｌｏｇｓ ", `<article class="card">`, `href="/docs/en/logs"`, `href="/docs/cron"`, `<li><a href="/docs/cron">Ｃｒｏｎ`, other1, ">Ｓｉｔｅｓ</h2>"}, []string{missing, behind, english, marked}},
		"/docs/cron":     {[]string{behind, `<span id="writing-a-schedule"></span>`, `docs-behind`, `href="/docs/en/cron"`}, []string{missing, english, marked}},
		"/docs/ssh":      {[]string{missing, marked, "<title>SSH", ">Ｓｉｔｅｓ</h2>", `href="/docs/sites`}, []string{behind, english, "/docs/en"}},
		"/docs/php":      {[]string{missing, marked, "<title>PHP"}, []string{behind, english, "/docs/en"}},
		"/docs/en/logs":  {[]string{english, marked, `href="/docs/logs"`, `href="/docs/en/cron"`, ">Sites</h2>"}, []string{missing, behind, `<a href="/docs/cron`}},
		"/docs/en/cron":  {[]string{english, marked, `id="writing-a-schedule"`}, []string{missing, behind}},
		"/docs/en/ssh":   {[]string{english, marked, `href="/docs/ssh"`, `href="/docs/en/logs"`, ">Sites</h2>"}, []string{missing, behind, `<a href="/docs/logs`}},
		"/docs/en":       {[]string{english, marked, `lead-text">`, `<a href="/docs">`}, []string{missing}},
		"/docs/en/x":     {nil, nil},
		"/docs/en/en":    {nil, nil},
		"/docs/en/ssh/x": {nil, nil},
	} {
		res := p.get(path, "Accept-Language", other.Tag)
		if (res.StatusCode == http.StatusOK) != (tt.has != nil) || res.language() != other.Tag {
			t.Errorf("%s: %d in %q", path, res.StatusCode, res.language())
			continue
		}
		for _, want := range tt.has {
			if !strings.Contains(res.body, want) {
				t.Errorf("%s has no %s", path, want)
			}
		}
		for _, no := range tt.hasNot {
			if strings.Contains(res.body, no) {
				t.Errorf("%s has %s", path, no)
			}
		}
	}
	// In English nothing has changed, and its second address has the same page.
	for _, path := range []string{"/docs/logs", "/docs/en/logs"} {
		if res := p.get(path); !strings.Contains(res.body, "<title>Logs ") || strings.Contains(res.body, "lang=\"en\" dir") || strings.Contains(res.body, "/docs/en") || strings.Contains(res.body, "lead-text") {
			t.Errorf("%s in English: %s", path, res.body)
		}
	}
	p.cookie = nil
	if res := p.get("/docs/en/logs"); !res.redirectsTo("/login") {
		t.Errorf("without a session: %d", res.StatusCode)
	}
}

// Help and most links lead into the middle of a page, where a warning at its top alone is out of view.
func TestTheWarningOfAnOldTranslationStaysInView(t *testing.T) {
	style, err := files.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	rule := regexp.MustCompile(`(?s)\n\.docs-behind \{(.*?)\n\}`).FindSubmatch(style)
	if rule == nil {
		t.Fatal("app.css has no rule for the warning")
	}
	for _, want := range []string{"position: sticky;", "\ttop: 0;", "scroll-margin-top:"} {
		if !strings.Contains(string(rule[1]), want) {
			t.Errorf("the warning has no %q, so it scrolls out of view or covers the heading that a link leads to", want)
		}
	}
}

// An unfinished language can lack the title of a chapter, and a screen reader has to know that it reads English then.
func TestAnEnglishChapterIsMarked(t *testing.T) {
	files := fstest.MapFS{"pl/docs.json": {Data: []byte(`{"chapter_sites": "Witryny"}`)}}
	paths, err := filepath.Glob("texts/en/*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files["en/"+filepath.Base(path)] = &fstest.MapFile{Data: content}
	}
	files["pl/language.json"] = files["en/language.json"]
	notes, err := texts.Translated(files, "pl", func(string, bool) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	files["pl/translated.json"] = &fstest.MapFile{Data: notes}
	language, err := texts.Open(files, "pl")
	if err != nil {
		t.Fatal(err)
	}
	p := signedIn(t)
	p.speaks(texts.English(), language)
	const marked = `<h2><span lang="en" dir="ltr">Backups</span></h2>`
	if page := p.get("/docs", "Accept-Language", "pl").body; !strings.Contains(page, "<h2>Witryny</h2>") || !strings.Contains(page, marked) {
		t.Errorf("the chapters: %s", page)
	}
	if page := p.get("/docs").body; !strings.Contains(page, "<h2>Backups</h2>") {
		t.Errorf("the chapters in English: %s", page)
	}
}

// A page of a translation that cannot be used is English, and the log says why.
func TestABrokenPageOfTheDocumentation(t *testing.T) {
	p := signedIn(t)
	var log strings.Builder
	p.Log = slog.New(slog.NewTextHandler(&log, nil))
	other := p.readsIn(map[string]string{"logs.md": "# Ｌｏｇｓ\n\n<b>"})
	if res := p.get("/docs/logs", "Accept-Language", other.Tag); res.StatusCode != http.StatusOK || !strings.Contains(res.body, "<title>Logs ") || !strings.Contains(log.String(), "logs.md: ") {
		t.Errorf("%d, %s", res.StatusCode, log.String())
	}
}

// withoutHelp are the pages that lead to no place in the documentation, and why.
var withoutHelp = map[string]string{
	"docs": "it is the documentation", "error": "it says what is wrong",
	"login": "it needs no session", "setup": "it needs no session", "recovery": "it needs no session",
}

func TestEveryPageOfThePanelHasHelp(t *testing.T) {
	p := newPanel(t)
	for name := range p.languages[0].ready().pages {
		place, ok := help[name]
		if ok == (withoutHelp[name] != "") {
			t.Errorf("the page %s has to be in either help or withoutHelp", name)
		}
		if _, err := documentation().Address(place); ok && err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name := range help {
		if p.languages[0].ready().pages[name] == nil {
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
