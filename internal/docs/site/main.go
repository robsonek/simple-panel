// Command site writes the documentation as static files, for everybody who has no panel yet or
// whose server is gone. "make docs" runs it:
//
//	go run ./internal/docs/site -version 1.2.0 -icon internal/web/static/icon.svg dist/docs
//
// The directory is laid over what the web server of the package repository has. It has the home page,
// index.html, and nothing else outside of docs/. In docs/demo/ is a demo of the panel, see package
// demo.
package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"os"
	"path/filepath"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/docs/demo"
)

const repository = "https://github.com/robsonek/simple-panel"

// marker is the file by which scripts/upload-docs.sh knows a directory that it may replace.
const marker = ".simple-panel-docs"

//go:embed page.html index.html header.html style.css
var files embed.FS

func main() {
	version := flag.String("version", "", "the `version` that the documentation is about; without one, it says that it is about none")
	icon := flag.String("icon", "", "the `file` with the icon")
	language := flag.String("demo-language", "en", "the `tag` of the language of the demo, for whoever looks at a translation")
	flag.Parse()
	if flag.NArg() != 1 || *icon == "" {
		fmt.Fprintln(os.Stderr, "usage: site [-version VERSION] [-demo-language TAG] -icon FILE DIRECTORY")
		os.Exit(2)
	}
	if err := write(flag.Arg(0), *version, *icon, *language); err != nil {
		fmt.Fprintln(os.Stderr, "site:", err)
		os.Exit(1)
	}
}

// view is the data of the pages. The home page has no Page, and no Chapters.
type view struct {
	Chapters   []docs.Chapter
	Page       *docs.Page
	Version    string
	Repository string
	Root       string // the way to the home page, "" or "../"
}

// write makes the directory anew, so that it has no page from before that is gone by now.
func write(dir, version, icon, language string) error {
	all, err := docs.New(docs.SitePage)
	if err != nil {
		return err
	}
	pages, err := template.ParseFS(files, "page.html", "index.html", "header.html")
	if err != nil {
		return err
	}
	var home bytes.Buffer
	if err := pages.ExecuteTemplate(&home, "index.html", view{Version: version, Repository: repository}); err != nil {
		return err
	}
	out := map[string][]byte{"index.html": home.Bytes()}
	for _, chapter := range all.Chapters {
		for _, p := range chapter.Pages {
			var b bytes.Buffer
			if err := pages.ExecuteTemplate(&b, "page.html", view{all.Chapters, p, version, repository, "../"}); err != nil {
				return fmt.Errorf("%s: %w", p.Link, err)
			}
			out["docs/"+p.Link] = b.Bytes()
		}
	}
	if out["docs/style.css"], err = files.ReadFile("style.css"); err != nil {
		return err
	}
	out["docs/"+marker] = []byte("Made by \"make docs\" of simple-panel. scripts/upload-docs.sh replaces a directory with this file, and no other one.\n")
	if out["docs/icon.svg"], err = os.ReadFile(icon); err != nil {
		return err
	}
	demoPages, err := demo.Build(context.Background(), language)
	if err != nil {
		return err
	}
	for name, content := range demoPages {
		out["docs/demo/"+name] = content
	}

	if err := emptied(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "docs", "demo"), 0o755); err != nil {
		return err
	}
	for name, content := range out {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			return err
		}
	}
	return nil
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
