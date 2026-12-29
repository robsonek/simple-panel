package main

import (
	"bytes"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const icon = "../../web/static/icon.svg"

func built(t *testing.T, dir, version string) map[string]string {
	t.Helper()
	all, err := languages(docs.Files, nil)
	if err != nil {
		t.Fatal(err)
	}
	return builtIn(t, dir, version, all)
}

// inTwoLanguages has some pages in one that is written from right to left: one that is translated, and one that is behind.
func inTwoLanguages(t *testing.T) []language {
	t.Helper()
	files := fstest.MapFS{}
	add := func(from fs.FS, to string) {
		t.Helper()
		if err := fs.WalkDir(from, ".", func(name string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.Contains(name, "/") {
				return err
			}
			content, err := fs.ReadFile(from, name)
			files[to+name] = &fstest.MapFile{Data: content}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	add(os.DirFS("../../web/texts/en"), "en/")
	files["he/language.json"] = &fstest.MapFile{Data: bytes.Replace(bytes.Replace(files["en/language.json"].Data, []byte(`"ltr"`), []byte(`"rtl"`), 1), []byte("English"), []byte("Ivrit"), 1)}
	files["he/docs.json"] = &fstest.MapFile{Data: []byte(`{"chapter_sites": "Atarim", "site_home": "Bayit"}`)}
	l, err := texts.Open(files, "he")
	if err != nil {
		t.Fatal(err)
	}
	add(docs.Files, "")
	files["he/logs.md"] = &fstest.MapFile{Data: bytes.Replace(files["logs.md"].Data, []byte("# Logs"), []byte("# Yomanim"), 1)}
	files["he/cron.md"] = files["cron.md"]
	progress, err := docs.Look(files, l, []string{"logs.md", "cron.md"})
	if err != nil {
		t.Fatal(err)
	}
	files["he/"+docs.NotesFile] = &fstest.MapFile{Data: progress.Notes}
	files["cron.md"] = &fstest.MapFile{Data: append(slices.Clone(files["cron.md"].Data), "\n## More\n"...)}
	pages, err := docs.In(files, l, docs.SitePage)
	if err != nil {
		t.Fatal(err)
	}
	all, err := languages(docs.Files, nil)
	if err != nil {
		t.Fatal(err)
	}
	return append(all[:1:1], language{l, pages, "he/", texts.English()}) // only a language of the program has a demo
}

func builtIn(t *testing.T, dir, version string, all []language) map[string]string {
	t.Helper()
	if err := write(dir, version, icon, all); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	if err := fs.WalkDir(os.DirFS(dir), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			var content []byte
			content, err = os.ReadFile(filepath.Join(dir, name))
			files[name] = string(content)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func nodes(t *testing.T, page string) (all []*html.Node, ids map[string]bool) {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	ids = map[string]bool{}
	for n := range doc.Descendants() {
		all = append(all, n)
		if id := attr(n, "id"); id != "" {
			if ids[id] {
				t.Errorf("the ID %q is there twice", id)
			}
			ids[id] = true
		}
	}
	return all, ids
}

func attribute(n *html.Node, name string) (value string, ok bool) {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val, true
		}
	}
	return "", false
}

func attr(n *html.Node, name string) string {
	value, _ := attribute(n, name)
	return value
}

// The site works from any address, also from files, and loads nothing from elsewhere.
func TestTheSiteIsComplete(t *testing.T) {
	check := func(t *testing.T, files map[string]string) { complete(t, files) }
	t.Run("in English", func(t *testing.T) { check(t, built(t, filepath.Join(t.TempDir(), "site"), "98.76.54")) })
	t.Run("in two languages", func(t *testing.T) {
		files := builtIn(t, filepath.Join(t.TempDir(), "site"), "98.76.54", inTwoLanguages(t))
		check(t, files)
		for _, name := range []string{"docs/he/index.html", "docs/he/installation.html", "docs/he/demo/index.html"} {
			if files[name] == "" {
				t.Errorf("there is no %s", name)
			}
		}
	})
}

func complete(t *testing.T, files map[string]string) {
	t.Helper()
	for _, name := range []string{"index.html", "docs/index.html", "docs/installation.html", "docs/recovery.html", "docs/style.css", "docs/icon.svg", "docs/.simple-panel-docs", "docs/demo/index.html", "docs/demo/app.css"} {
		if files[name] == "" {
			t.Errorf("there is no %s", name)
		}
	}
	for name, content := range files {
		inDemo := strings.Contains(name, "/demo/") // package demo has more tests of it
		if name != "index.html" && !strings.HasPrefix(name, "docs/") {
			t.Errorf("%s is outside of docs/, where the packages are", name)
		}
		if strings.HasSuffix(name, ".css") && !inDemo && (strings.Contains(content, "url(") || strings.Contains(content, "@import")) {
			t.Errorf("%s loads something", name)
		}
		if !strings.HasSuffix(name, ".html") {
			continue
		}
		if name != "index.html" && !inDemo && (!strings.Contains(content, "about simple-panel 98.76.54.") || !strings.Contains(content, `href="`+repository+`"`)) {
			t.Errorf("%s: no version, or no way to the source code", name)
		}
		all, _ := nodes(t, content)
		for _, n := range all {
			if n.Data == "iframe" && name == "index.html" {
				if _, inert := attribute(n, "inert"); !inert || attr(n, "src") != "docs/demo/index.html" {
					t.Errorf("%s: a frame that is not the picture of the panel: %v", name, n.Attr)
				}
				continue // it is there, as the links to it show
			}
			if slices.Contains([]string{"script", "iframe", "style", "object", "embed", "form"}, n.Data) && n.Type == html.ElementNode && !inDemo {
				t.Errorf("%s has <%s>", name, n.Data)
			}
			if rel := attr(n, "rel"); rel == "alternate" || rel == "canonical" { // which loads nothing
				if there, ok := strings.CutPrefix(attr(n, "href"), docs.Site); !ok || files["docs/"+there] == "" {
					t.Errorf("%s: there is no %s", name, attr(n, "href"))
				}
				continue
			}
			address := attr(n, "href")
			if n.Data != "a" {
				if address += attr(n, "src"); address == "" {
					continue
				}
				if strings.Contains(address, ":") || strings.HasPrefix(address, "/") {
					t.Errorf("%s: <%s> loads %s", name, n.Data, address)
				}
			}
			if strings.HasPrefix(address, "https://") {
				continue
			}
			target, anchor, inPage := strings.Cut(address, "#")
			there := name
			if target != "" {
				there = path.Join(path.Dir(name), target)
				if strings.HasSuffix(target, "/") {
					there = path.Join(there, "index.html")
				}
			}
			if files[there] == "" {
				t.Errorf("%s: there is no %s", name, address)
			} else if inPage {
				if _, ids := nodes(t, files[there]); !ids[anchor] {
					t.Errorf("%s: %s leads to no heading", name, address)
				}
			}
		}
	}
	for _, want := range []string{`href="docs/index.html"`, `href="docs/demo/index.html"`, `href="docs/installation.html"`, "/install.sh | sudo bash", "simple-panel 98.76.54,"} {
		if !strings.Contains(files["index.html"], want) {
			t.Errorf("the home page has no %s", want)
		}
	}
}

func TestTheSiteInAnotherLanguage(t *testing.T) {
	files := builtIn(t, filepath.Join(t.TempDir(), "site"), "1.0.0", inTwoLanguages(t))
	alternate := func(tag, address string) string {
		return `<link rel="alternate" hreflang="` + tag + `" href="` + docs.Site + address + `">`
	}
	everywhere := []string{alternate("en", "logs.html"), alternate("x-default", "logs.html"), alternate("he", "he/logs.html")}
	const behind = `role="note"><span id="more"></span>This translation may be out of date`
	for name, tt := range map[string]struct{ has, hasNot []string }{
		"docs/logs.html":          {append(everywhere, `<html lang="en">`, `<a href="../docs/he/logs.html" hreflang="he" lang="he">Ivrit</a>`), []string{"canonical", `class="about`, "Atarim"}},
		"docs/he/logs.html":       {append(everywhere, `<html lang="he" dir="rtl">`, "<title>Yomanim ", ">Bayit</a>", ">Atarim</h2>", `<a href="../../docs/logs.html" hreflang="en" lang="en">English</a>`, `<a href="../../docs/logs.html">Read this page in English`, `<li lang="en" dir="ltr"><a href="ssh.html">`, `href="../../docs/he/demo/index.html"`), []string{"canonical", "not translated", behind}},
		"docs/he/cron.html":       {[]string{behind, `<a href="../../docs/cron.html">the English page</a>`}, []string{"not translated"}},
		"docs/he/ssh.html":        {[]string{`<link rel="canonical" href="` + docs.Site + `ssh.html">`, "not translated yet", `<div lang="en" dir="ltr">`}, []string{"alternate", behind, "Read this page in English"}},
		"docs/ssh.html":           {nil, []string{"canonical", "alternate", "not translated"}},
		"index.html":              {[]string{`<a href="docs/he/index.html" hreflang="he" lang="he">Ivrit</a>`}, nil},
		"docs/he/demo/index.html": {[]string{`<a class="brand" href="../../../index.html"`}, nil},
	} {
		for _, want := range tt.has {
			if !strings.Contains(files[name], want) {
				t.Errorf("%s has no %s", name, want)
			}
		}
		for _, no := range tt.hasNot {
			if strings.Contains(files[name], no) {
				t.Errorf("%s has %s", name, no)
			}
		}
	}
	// The English addresses are the same, and with one language nobody is offered another one.
	english := built(t, filepath.Join(t.TempDir(), "site"), "1.0.0")
	for name, content := range english {
		if files[name] == "" {
			t.Errorf("%s is gone with a second language", name)
		}
		if strings.HasSuffix(name, ".html") && !strings.Contains(name, "/demo/") && strings.Contains(content, `class="languages"`) != (len(published(t)) > 1) {
			t.Errorf("%s: the choice of a language", name)
		}
	}
}

func published(t *testing.T) []language {
	t.Helper()
	all, err := languages(docs.Files, nil)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// What is published has only languages that are finished, and nobody gets an English site in place of a language with a wrong tag.
func TestWhichLanguagesTheSiteHas(t *testing.T) {
	if _, err := languages(docs.Files, []string{"xx"}); err == nil || !strings.Contains(err.Error(), `"xx"`) {
		t.Errorf("a language that is not there: %v", err)
	}
	if _, err := languages(docs.Files, []string{"en"}); err == nil {
		t.Error("English is no translation")
	}
	choices, err := texts.Choices()
	if err != nil {
		t.Fatal(err)
	}
	have, err := docs.Languages(docs.Files)
	if err != nil {
		t.Fatal(err)
	}
	has := func(all []language, tag string) bool {
		return slices.ContainsFunc(all, func(l language) bool { return l.Tag == tag })
	}
	for _, c := range choices[1:] {
		if got, want := has(published(t), c.Tag), c.Finished && slices.Contains(have, c.Tag); got != want {
			t.Errorf("%s: on the site: %t, want %t", c.Tag, got, want)
		}
		if all, err := languages(docs.Files, []string{c.Tag}); err != nil || !has(all, c.Tag) {
			t.Errorf("%s is not there for whoever looks at it: %v", c.Tag, err)
		}
	}
}

// The menu is on every page, and says where one is.
func TestTheMenuOfTheSite(t *testing.T) {
	files := built(t, filepath.Join(t.TempDir(), "site"), "1.0.0")
	for name, want := range map[string]string{"index.html": "page Home", "docs/index.html": "page Documentation", "docs/cron.html": "true Documentation"} {
		all, ids := nodes(t, files[name])
		var current []string
		for _, n := range all {
			if n.Data == "a" && n.Parent.Data == "nav" && attr(n, "aria-current") != "" {
				current = append(current, attr(n, "aria-current")+" "+n.FirstChild.Data)
			}
			if opens := attr(n, "popovertarget"); opens != "" && !ids[opens] {
				t.Errorf("%s: the button of the menu opens nothing", name)
			}
		}
		if got := strings.Join(current, ", "); got != want {
			t.Errorf("%s: the menu says %q, want %q", name, got, want)
		}
	}
}

func TestAnUnpublishedVersionIsNamedAsThat(t *testing.T) {
	if page := built(t, t.TempDir(), "")["docs/index.html"]; !strings.Contains(page, "not published yet") {
		t.Error(page)
	}
}

func TestPagesFromBeforeGoButNothingElse(t *testing.T) {
	dir := t.TempDir()
	first := built(t, dir, "1.0.0")
	old := filepath.Join(dir, "docs", "old.html")
	if err := os.WriteFile(old, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if again := built(t, dir, "1.0.0"); len(again) != len(first) {
		t.Errorf("%d files, and %d before", len(again), len(first))
	}
	// The directory of the package repository, given by mistake.
	if err := os.Mkdir(filepath.Join(dir, "pool"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := write(dir, "1.0.0", icon, inTwoLanguages(t)); err == nil || !strings.Contains(err.Error(), "pool") {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "docs", "index.html")); err != nil {
		t.Error(err)
	}
}
