// Command site writes the documentation as static files, for everybody who has no panel yet or
// whose server is gone. "make docs" runs it:
//
//	go run ./internal/docs/site -version 1.2.0 -icon internal/web/static/icon.svg dist/docs
//
// The directory is laid over what the web server of the package repository has. It has the home page,
// index.html, and nothing else outside of docs/. In docs/demo/ is a demo of the panel, see package
// demo. Another language has the same below docs/, for example docs/pl/index.html and docs/pl/demo/, and the English addresses
// never change.
package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/docs/demo"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const repository = "https://github.com/robsonek/simple-panel"

// marker is the file by which scripts/upload-docs.sh knows a directory that it may replace.
const marker = ".simple-panel-docs"

//go:embed page.html index.html header.html style.css
var files embed.FS

func main() {
	version := flag.String("version", "", "the `version` that the documentation is about; without one, it says that it is about none")
	icon := flag.String("icon", "", "the `file` with the icon")
	unfinished := flag.String("unfinished", "", "the `tags` of languages that are added although they are not finished, for whoever looks at a translation")
	flag.Parse()
	if flag.NArg() != 1 || *icon == "" {
		fmt.Fprintln(os.Stderr, "usage: site [-version VERSION] [-unfinished \"TAG TAG\"] -icon FILE DIRECTORY")
		os.Exit(2)
	}
	choices, err := texts.Choices()
	var all []language
	if err == nil {
		all, err = languages(docs.Files, choices, strings.Fields(*unfinished))
	}
	if err == nil {
		err = write(flag.Arg(0), *version, *icon, all)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "site:", err)
		os.Exit(1)
	}
}

// language is one that the site has, with its pages.
type language struct {
	*texts.Language
	pages *docs.Docs
	dir   string // below docs/: "" or "pl/"
	demo  *texts.Language
}

// languages returns English and those of the choices that are finished and have pages of the documentation, and also what unfinished
// names. English is the first of the choices.
func languages(files fs.FS, choices []texts.Choice, unfinished []string) ([]language, error) {
	english, err := docs.New(docs.SitePage)
	if err != nil {
		return nil, err
	}
	all := []language{{texts.English(), english, "", texts.English()}}
	for _, tag := range unfinished {
		if !slices.ContainsFunc(choices[1:], func(c texts.Choice) bool { return c.Tag == tag }) {
			return nil, fmt.Errorf("the panel has no language %q to add", tag)
		}
	}
	have, err := docs.Languages(files)
	if err != nil {
		return nil, err
	}
	for _, c := range choices[1:] {
		trial := slices.Contains(unfinished, c.Tag)
		if !trial && !(c.Finished && slices.Contains(have, c.Tag)) {
			continue
		}
		l, err := c.Ready()
		if err != nil {
			return nil, err
		}
		pages, err := docs.In(files, l, docs.SitePage)
		if pages == nil || err != nil && !trial {
			return nil, err
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "These pages are in English, because something is wrong with them:\n%v\n", err)
		}
		all = append(all, language{l, pages, l.Tag + "/", l})
	}
	return all, nil
}

// view is the data of the pages. The home page has no Page, and no Chapters.
type view struct {
	Language   *texts.Language
	Chapters   []docs.Chapter
	Page       *docs.Page
	Version    string
	Repository string
	Root       string // the way to the home page, "" or "../"
	Docs       string // the way to the documentation in the language of the page
	Assets     string // the way to the style, "" or "../"
	English    string // the way to the English page of a translated one
	Others     []other
	// For search engines: the addresses of this page in all languages that have it, with the English one first, and that of the
	// English page if this one only shows it once more. Only here are addresses whole, as they have to be.
	Everywhere []other
	Original   string
}

// other is a page in another language.
type other struct{ Tag, Name, Link string }

// write makes the directory anew, so that it has no page from before that is gone by now.
func write(dir, version, icon string, all []language) error {
	out := map[string][]byte{}
	for _, l := range all {
		pages, err := template.New("").Funcs(template.FuncMap{"text": l.Text}).ParseFS(files, "page.html", "index.html", "header.html")
		if err != nil {
			return err
		}
		if l.dir == "" { // the home page is only in English
			var home bytes.Buffer
			if err := pages.ExecuteTemplate(&home, "index.html", view{Language: l.Language, Version: version, Repository: repository, Docs: "docs/", Others: others(all, l, "docs/", "")}); err != nil {
				return err
			}
			out["index.html"] = home.Bytes()
		}
		for _, chapter := range l.pages.Chapters {
			for _, p := range chapter.Pages {
				var b bytes.Buffer
				if err := pages.ExecuteTemplate(&b, "page.html", viewOf(all, l, p, version)); err != nil {
					return fmt.Errorf("%s%s: %w", l.dir, p.Link, err)
				}
				out["docs/"+l.dir+p.Link] = b.Bytes()
			}
		}
		demoPages, err := demo.Build(context.Background(), l.demo, "../"+up(l)+"index.html")
		if err != nil {
			return err
		}
		for name, content := range demoPages {
			out["docs/"+l.dir+"demo/"+name] = content
		}
	}
	var err error
	if out["docs/style.css"], err = files.ReadFile("style.css"); err != nil {
		return err
	}
	out["docs/"+marker] = []byte("Made by \"make docs\" of simple-panel. scripts/upload-docs.sh replaces a directory with this file, and no other one.\n")
	if out["docs/icon.svg"], err = os.ReadFile(icon); err != nil {
		return err
	}

	if err := emptied(dir); err != nil {
		return err
	}
	for name, content := range out {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, content, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// up is the way from the pages of a language to the home page.
func up(l language) string {
	if l.dir == "" {
		return "../"
	}
	return "../../"
}

func viewOf(all []language, l language, p *docs.Page, version string) view {
	root := up(l)
	v := view{Language: l.Language, Chapters: l.pages.Chapters, Page: p, Version: version, Repository: repository, Root: root, Docs: root + "docs/" + l.dir, Assets: strings.TrimPrefix(root, "../"),
		Others: others(all, l, root+"docs/", p.Link)}
	switch {
	case p.Language != texts.English().Tag:
		v.English = root + "docs/" + p.Link
	case l.dir != "":
		v.Original = docs.Site + p.Link
	}
	for _, one := range all {
		if there := one.pages.Page(p.Name); there.Language == one.Tag {
			v.Everywhere = append(v.Everywhere, other{one.Tag, one.Name, docs.Site + one.dir + p.Link})
		}
	}
	if len(v.Everywhere) == 1 || v.Original != "" {
		v.Everywhere = nil
	}
	return v
}

// others are the same page in the other languages, or their overview for the home page.
func others(all []language, now language, to, page string) (list []other) {
	if page == "" {
		page = docs.SitePage("")
	}
	for _, one := range all {
		if one.Tag != now.Tag {
			list = append(list, other{one.Tag, one.Name, to + one.dir + page})
		}
	}
	return list
}

// emptied removes what an earlier run has written, and refuses any other directory, such as that
// of the package repository.
func emptied(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if name := entry.Name(); name != "docs" && name != "index.html" {
			return fmt.Errorf("%s is not a directory of this program: it has %s", dir, name)
		}
	}
	return errors.Join(os.RemoveAll(filepath.Join(dir, "docs")), os.RemoveAll(filepath.Join(dir, "index.html")))
}
