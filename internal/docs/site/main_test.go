package main

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

const icon = "../../web/static/icon.svg"

func built(t *testing.T, dir, version string) map[string]string {
	t.Helper()
	if err := write(dir, version, icon, "en"); err != nil {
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
	files := built(t, filepath.Join(t.TempDir(), "site"), "98.76.54")
	for _, name := range []string{"index.html", "docs/index.html", "docs/installation.html", "docs/recovery.html", "docs/style.css", "docs/icon.svg", "docs/.simple-panel-docs", "docs/demo/index.html", "docs/demo/app.css"} {
		if files[name] == "" {
			t.Errorf("there is no %s", name)
		}
	}
	for name, content := range files {
		inDemo := strings.HasPrefix(name, "docs/demo/") // package demo has more tests of it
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
	if err := write(dir, "1.0.0", icon, "en"); err == nil || !strings.Contains(err.Error(), "pool") {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "docs", "index.html")); err != nil {
		t.Error(err)
	}
}
