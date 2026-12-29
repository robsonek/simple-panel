package docs

import (
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	source "github.com/robsonek/simple-panel/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func inPanel(name string) string { return "/docs/" + name }

// New fails if a link between the pages leads to a page or heading that does not exist, and if
// there is HTML or an image.
func TestThePagesAreRight(t *testing.T) {
	d, err := New(inPanel)
	if err != nil {
		t.Fatal(err)
	}
	for _, chapter := range d.Chapters {
		for _, page := range chapter.Pages {
			if d.Page(page.Name) != page || page.Title == "" || page.Link != "/docs/"+page.Name {
				t.Errorf("%q: %q %q", page.Name, page.Title, page.Link)
			}
			if strings.Contains(string(page.HTML), "<!--") || strings.Contains(string(page.HTML), "style=") {
				t.Errorf("%s: a comment, or a style, which the panel does not allow", page.Name)
			}
		}
	}
	if d.Page("releasing") != nil || d.Page("README") != nil || d.Page("docs") != nil {
		t.Error("there is a page that should not be there")
	}
}

// forDevelopers are the files in docs/ that belong neither into the panel nor to the site.
var forDevelopers = []string{"releasing.md", "translating.md"}

func TestEveryPageIsInTheNavigation(t *testing.T) {
	var listed []string
	for _, chapter := range contents {
		listed = append(listed, chapter.files...)
	}
	slices.Sort(listed)
	if len(slices.Compact(slices.Clone(listed))) != len(listed) {
		t.Errorf("a page is there twice: %v", listed)
	}
	embedded, err := fs.Glob(source.Files, "*.md")
	if err != nil || !slices.Equal(embedded, listed) {
		t.Errorf("the program has %v, %v, and the navigation %v", embedded, err, listed)
	}
	files, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if name := filepath.Base(file); slices.Contains(listed, name) == slices.Contains(forDevelopers, name) {
			t.Errorf("%s has to be either in the navigation or in forDevelopers", name)
		}
	}
}

// What the repository has besides the pages is read at GitHub only, and its links have to be right too.
func TestLinksOfTheRepositoryLeadSomewhere(t *testing.T) {
	d, err := New(func(name string) string { return name })
	if err != nil {
		t.Fatal(err)
	}
	// The headings of the files that have no page.
	anchors := map[string]map[string]bool{}
	for _, name := range forDevelopers {
		page, err := parseEnglish(os.DirFS("../../docs"), name)
		if err != nil {
			t.Fatal(err)
		}
		anchors[name] = page.anchors
	}
	link := regexp.MustCompile(`(?:\]\(|\bsrc(?:set)?=")([^)\s"]+)[)"]`) // or a picture of the README, which has one for each theme
	for _, file := range []string{"../../README.md", "../../CONTRIBUTING.md", "../../SECURITY.md", "../../docs/releasing.md", "../../docs/translating.md"} {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		withoutCode := regexp.MustCompile("`[^`\n]+`").ReplaceAllString(string(content), "") // in which a link is an example
		for _, match := range link.FindAllStringSubmatch(withoutCode, -1) {
			address := match[1]
			switch {
			case strings.HasPrefix(address, "https://"):
			default:
				if strings.HasPrefix(address, "#") {
					address = filepath.Base(file) + address
				}
				path, anchor, _ := strings.Cut(address, "#")
				path = filepath.Join(filepath.Dir(file), path)
				if _, err := os.Stat(path); err != nil {
					t.Errorf("%s: %v", file, err)
				}
				if name, ok := strings.CutPrefix(path, "../../docs/"); ok && anchor != "" {
					if anchors[name] != nil {
						if !anchors[name][anchor] {
							t.Errorf("%s: %s has no heading for #%s", file, name, anchor)
						}
						continue
					}
					if _, err := d.Address(name + "#" + anchor); err != nil {
						t.Errorf("%s: %v", file, err)
					}
				}
			}
		}
	}
}

// The site has other addresses than the panel, which are written out in the program and its files.
func TestAddressesOfTheSiteAreRight(t *testing.T) {
	d, err := New(func(name string) string { return Site + SitePage(name) })
	if err != nil {
		t.Fatal(err)
	}
	there := map[string]bool{Site: true, Site + "demo/index.html": true} // the demo is made by package site, whose test looks for it
	for _, page := range d.files {
		there[page.Link] = true
		for anchor := range page.anchors {
			there[page.Link+"#"+anchor] = true
		}
	}
	if !there[SiteDiskFull] {
		t.Errorf("there is no %s", SiteDiskFull)
	}
	address := regexp.MustCompile(regexp.QuoteMeta(Site) + `[A-Za-z0-9_.#/-]*`)
	for _, file := range []string{"../../README.md", "../../CONTRIBUTING.md", "../../SECURITY.md", "../../.github/ISSUE_TEMPLATE/config.yml", "../../packaging/simple-panel-backup.service", "../../packaging/simple-panel-notify.service"} {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		found := address.FindAllString(string(content), -1)
		if len(found) == 0 {
			t.Errorf("%s does not lead to the documentation", file)
		}
		for _, a := range found {
			if !there[a] {
				t.Errorf("%s: there is no %s", file, a)
			}
		}
	}
}

func TestMistakesAreFound(t *testing.T) {
	for name, page := range map[string]struct{ content, want string }{
		"no page":          {"# A\n\n[b](b.md)", "b.md"},
		"no heading":       {"# A\n\n[b](a.md#b)", "a.md#b"},
		"no heading here":  {"# A\n\n[b](#b)", "#b"},
		"outside":          {"# A\n\n[b](../README.md)", "../README.md"},
		"not encrypted":    {"# A\n\n[b](http://example.com)", "example.com"},
		"for developers":   {"# A\n\n[b](releasing.md)", "releasing.md"},
		"HTML in a line":   {"# A\n\nEnter <domain>", "HTML"},
		"a block of HTML":  {"# A\n\n<div>\nx\n</div>", "HTML"},
		"an image":         {"# A\n\n![a](a.png)", "image"},
		"no title":         {"## A", "title"},
		"text comes first": {"b\n\n# A", "title"},
		"two titles":       {"# A\n\n# B", "title"},
	} {
		_, err := load(fstest.MapFS{"a.md": {Data: []byte(page.content)}}, []chapter{{texts.Verbatim("C"), []string{"a.md"}}}, texts.English(), inPanel)
		if err == nil || !strings.Contains(err.Error(), page.want) || !strings.Contains(err.Error(), "a.md") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The golden file has everything that the pages use.
func TestRendering(t *testing.T) {
	content, err := os.ReadFile("testdata/page.md")
	if err != nil {
		t.Fatal(err)
	}
	d, err := load(fstest.MapFS{"page.md": {Data: content}, overview: {Data: []byte("# Overview")}}, []chapter{{texts.Verbatim("C"), []string{overview, "page.md"}}}, texts.English(), inPanel)
	if err != nil {
		t.Fatal(err)
	}
	page := d.Page("page")
	if want := []Section{{"a-table--more", "A table & more"}, {"the-same", "The same"}, {"the-same-1", "The same"}, {"what-etcphp-84-has", "What /etc/php 8.4 has"}}; page.Title != "The title" || !slices.Equal(page.Sections, want) {
		t.Errorf("%q %v", page.Title, page.Sections)
	}
	const golden = "testdata/page.html"
	if *update {
		if err := os.WriteFile(golden, []byte(page.HTML), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil || string(want) != string(page.HTML) {
		t.Errorf("%v, got\n%s", err, page.HTML)
	}
}

// emphasis is bold text that looks like the name of something in the panel, but is none.
var emphasis = []string{"right after the first start", "Older ones are then deleted for good", "Do not run sudo simple-panel setup afterwards", "A deployment that has failed"}

// The names of tabs, buttons and fields are bold in the pages, and one that is not in the panel any
// more is found here. Bold is also how a point begins, which has a punctuation mark at its end or
// after it, what the panel says, which is in quotes, and a few sentences.
func TestBoldNamesAreThoseOfThePanel(t *testing.T) {
	var panel strings.Builder
	marks := strings.NewReplacer("**", "", "`", "")
	for _, pattern := range []string{"../web/templates/*.html", "../web/*.go", "../web/texts/en/*.json"} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatal(pattern, err)
		}
		for _, file := range files {
			content, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(file, ".json") {
				var texts map[string]any // a string, or its forms by category
				if err := json.Unmarshal(content, &texts); err != nil {
					t.Fatalf("%s: %v", file, err)
				}
				for _, text := range texts {
					fmt.Fprintln(&panel, marks.Replace(fmt.Sprint(text)))
				}
			} else if !strings.HasSuffix(file, "_test.go") {
				panel.WriteString(html.UnescapeString(string(content)))
			}
		}
	}
	d, err := New(inPanel)
	if err != nil {
		t.Fatal(err)
	}
	names := 0
	bold := regexp.MustCompile(`(?s)<strong>(.*?)</strong>(.?)`)
	tag := regexp.MustCompile(`<[^>]*>`)
	for file, page := range d.files {
		for _, match := range bold.FindAllStringSubmatch(string(page.HTML), -1) {
			name := html.UnescapeString(tag.ReplaceAllString(match[1], ""))
			if strings.ContainsAny(name[len(name)-1:], ".:,") || strings.Contains(":,", match[2]) || name[0] == '"' || len(strings.Fields(name)) > 7 || slices.Contains(emphasis, name) {
				continue
			}
			names++
			if !strings.Contains(panel.String(), name) {
				t.Errorf("%s: the panel has nothing with the name %q", file, name)
			}
		}
	}
	if names < 50 {
		t.Errorf("only %d names were found", names)
	}
}
