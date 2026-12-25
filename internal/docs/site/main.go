// Command site writes the documentation as static files, for everybody who has no panel yet or
// whose server is gone. "make docs" runs it:
//
//	go run ./internal/docs/site -version 1.2.0 -icon internal/web/static/icon.svg dist/docs
//
// The directory is laid over what the web server of the package repository has. It has index.html,
// which leads to docs/, and nothing else outside of docs/. In docs/demo/ is a demo of the panel, see
// package demo.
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

//go:embed page.html index.html style.css
var files embed.FS

func main() {
	version := flag.String("version", "", "the `version` that the documentation is about; without one, it says that it is about none")
	icon := flag.String("icon", "", "the `file` with the icon")
	flag.Parse()
	if flag.NArg() != 1 || *icon == "" {
		fmt.Fprintln(os.Stderr, "usage: site [-version VERSION] -icon FILE DIRECTORY")
		os.Exit(2)
	}
	if err := write(flag.Arg(0), *version, *icon); err != nil {
		fmt.Fprintln(os.Stderr, "site:", err)
		os.Exit(1)
	}
}

// view is the data of page.html.
type view struct {
	Chapters   []docs.Chapter
	Page       *docs.Page
	Version    string
	Repository string
}

// write makes the directory anew, so that it has no page from before that is gone by now.
func write(dir, version, icon string) error {
	all, err := docs.New(docs.SitePage)
	if err != nil {
		return err
	}
	page, err := template.ParseFS(files, "page.html")
	if err != nil {
		return err
	}
	out := map[string][]byte{}
	for _, chapter := range all.Chapters {
		for _, p := range chapter.Pages {
			var b bytes.Buffer
			if err := page.Execute(&b, view{all.Chapters, p, version, repository}); err != nil {
				return fmt.Errorf("%s: %w", p.Link, err)
			}
			out["docs/"+p.Link] = b.Bytes()
		}
	}
	for name, file := range map[string]string{"index.html": "index.html", "docs/style.css": "style.css"} {
		if out[name], err = files.ReadFile(file); err != nil {
			return err
		}
	}
	out["docs/"+marker] = []byte("Made by \"make docs\" of simple-panel. scripts/upload-docs.sh replaces a directory with this file, and no other one.\n")
	if out["docs/icon.svg"], err = os.ReadFile(icon); err != nil {
		return err
	}
	pages, err := demo.Build(context.Background())
	if err != nil {
		return err
	}
	for name, content := range pages {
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
