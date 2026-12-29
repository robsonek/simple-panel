// Command translate is for whoever translates the documentation. "make translated-docs TAG=de" runs it by
// scripts/translated-docs.sh:
//
//	go run ./internal/docs/translate de                      what is missing, wrong and behind
//	go run ./internal/docs/translate -done "php sites" de    notes that these pages, or "all", fit the present English ones
//	go run ./internal/docs/translate -behind de              only the pages that are behind, for the script
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

func main() {
	c := command{out: os.Stdout}
	flag.StringVar(&c.docs, "docs", "docs", "the `directory` with the documentation")
	flag.StringVar(&c.texts, "texts", "internal/web/texts", "the `directory` with the texts of the panel")
	flag.StringVar(&c.done, "done", "", "the `pages` that fit the present English ones")
	flag.BoolVar(&c.behind, "behind", false, "only list the pages that are behind, each with the ID that git has for its earlier English page")
	flag.Parse()
	if flag.NArg() != 1 || flag.Arg(0) == "" {
		fmt.Fprintln(os.Stderr, "usage: make translated-docs TAG=de [DONE=\"php sites\"]")
		os.Exit(2)
	}
	if err := c.run(flag.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type command struct {
	docs, texts, done string
	behind            bool
	out               io.Writer
}

func (c *command) run(tag string) error {
	if texts.Forms(tag) == nil || tag == texts.English().Tag {
		return fmt.Errorf("%q cannot be translated to", tag)
	}
	if _, err := os.Stat(filepath.Join(c.texts, tag)); err != nil {
		return fmt.Errorf("the panel needs this language first, see docs/translating.md: %w", err)
	}
	// What is wrong with the texts is for "make language", but the names in them are needed here.
	language, err := texts.Open(os.DirFS(c.texts), tag)
	if err != nil {
		return fmt.Errorf("first repair what \"make language TAG=%s\" says: %w", tag, err)
	}
	files := os.DirFS(c.docs)
	done, err := c.pages(tag)
	if err != nil {
		return err
	}
	progress, err := docs.Look(files, language, done)
	if err != nil {
		return err
	}
	if c.behind {
		for _, page := range progress.Behind {
			fmt.Fprintln(c.out, page.English, page.File)
		}
		return nil
	}
	c.report(language, progress)
	if len(done) > 0 {
		if slices.ContainsFunc(progress.Wrong, func(m *docs.Mistake) bool { return slices.Contains(done, m.File) }) {
			return errors.New("nothing was noted: something is wrong with a page that is said to be done")
		}
		if err := os.WriteFile(filepath.Join(c.docs, tag, docs.NotesFile), progress.Notes, 0o644); err != nil {
			return err
		}
	}
	if len(progress.Wrong) > 0 {
		return errors.New("something is wrong, see above")
	}
	return nil
}

// pages returns the files that are named with or without ".md", or all that there are.
func (c *command) pages(tag string) (pages []string, err error) {
	names := strings.Fields(c.done)
	if c.done == "all" {
		names = nil
		files, err := filepath.Glob(filepath.Join(c.docs, tag, "*.md"))
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			names = append(names, filepath.Base(file))
		}
	}
	for _, name := range names {
		file := strings.TrimSuffix(name, ".md") + ".md"
		if filepath.Base(file) != file {
			return nil, fmt.Errorf("%s is no name of a page, such as logs.md", name)
		}
		if _, err := os.Stat(filepath.Join(c.docs, tag, file)); err != nil {
			return nil, err
		}
		pages = append(pages, file)
	}
	return pages, nil
}

func (c *command) report(language *texts.Language, p *docs.Progress) {
	for _, wrong := range p.Wrong {
		fmt.Fprintln(c.out, wrong)
	}
	list := func(what string, files []string) {
		if len(files) > 0 {
			fmt.Fprintf(c.out, "%s: %s\n", what, strings.Join(files, ", "))
		}
	}
	behind := make([]string, len(p.Behind))
	for i, page := range p.Behind {
		behind[i] = page.File
	}
	list("Missing, and shown in English", p.Missing)
	list("Behind, because the English page has changed since", behind)
	list("Not noted yet. Read each once more beside the English page, and then add DONE=\"PAGE PAGE\" to the command", p.Unnoted)
	there := p.Pages - len(p.Missing)
	fmt.Fprintf(c.out, "%s (%s) has %d of %d pages, and %d of them fit the present English ones.\n", language.Name, language.Tag, there, p.Pages, there-len(p.Behind)-len(p.Unnoted))
}
