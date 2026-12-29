// Command translate is for whoever translates the documentation. "make translated-docs TAG=de" runs it by
// scripts/translated-docs.sh:
//
//	go run ./internal/docs/translate de                      what is missing, wrong and behind
//	go run ./internal/docs/translate -done "php sites" de    notes that these pages, or "all" that are not noted yet, fit the present English ones
//	go run ./internal/docs/translate -behind de              only the pages that are behind, for the script
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/sysrun"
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
	if usual := texts.UsualTag(tag); usual != tag && texts.Forms(usual) != nil {
		return fmt.Errorf("%q is not how a browser asks for this language: take TAG=%s", tag, usual)
	}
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
	done, err := c.pages(files, language)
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
	if done != nil {
		if slices.ContainsFunc(progress.Wrong, func(m *docs.Mistake) bool { return slices.Contains(done, m.File) }) {
			return errors.New("nothing was noted, because this has to be right first, see above")
		}
		if err := writeNotes(filepath.Join(c.docs, tag), progress.Notes); err != nil {
			return err
		}
	}
	if len(progress.Wrong) > 0 {
		return errors.New("something is wrong, see above")
	}
	return nil
}

// writeNotes replaces the notes of a language as a whole. Nobody can write them again if a full disk or Ctrl-C leaves half of them.
func writeNotes(dir string, notes []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return sysrun.WriteIn(root, docs.NotesFile, notes, 0o644, -1, -1)
}

// pages returns the files that are named with or without ".md". "all" are only those that nobody has noted yet: whoever notes a page
// again whose English one has changed has to name it, or this would hide each change that nobody has looked at.
func (c *command) pages(files fs.FS, language *texts.Language) (pages []string, err error) {
	if c.done == "" {
		return nil, nil
	}
	pages = []string{}
	if c.done == "all" {
		before, err := docs.Look(files, language, nil)
		if err != nil {
			return nil, err
		}
		return append(pages, before.Unnoted...), nil
	}
	for name := range strings.FieldsSeq(c.done) {
		file := strings.TrimSuffix(name, ".md") + ".md"
		if filepath.Base(file) != file {
			return nil, fmt.Errorf("%s is no name of a page, such as logs.md", name)
		}
		if _, err := os.Stat(filepath.Join(c.docs, language.Tag, file)); err != nil {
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
	if len(p.Hints) > 0 {
		fmt.Fprintln(c.out, "This can be right, but look at it once more:")
		for _, hint := range p.Hints {
			fmt.Fprintln(c.out, "  "+hint.Error())
		}
	}
	list := func(what string, files []string) {
		if len(files) > 0 {
			fmt.Fprintf(c.out, "%s: %s\n", what, strings.Join(files, ", "))
		}
	}
	var behind, inEnglish []string
	for _, page := range p.Behind {
		behind = append(behind, page.File)
		if page.InEnglish {
			inEnglish = append(inEnglish, page.File)
		}
	}
	list("These pages are missing", p.Missing)
	list("These have changed in English since you translated them", behind)
	list("Of these, readers get the English page, because commands, settings or names of the panel in it are others now", inEnglish)
	list("These are not noted yet", p.Unnoted)
	list("The English pages of these are gone or have another name, see docs/translating.md", p.Gone)
	there := p.Pages - len(p.Missing)
	fmt.Fprintf(c.out, "%s (%s) has %d of %d pages, and %d of them fit the present English ones.\n", language.Name, language.Tag, there, p.Pages, there-len(p.Behind)-len(p.Unnoted))
	name := func(file string) string { return strings.TrimSuffix(file, ".md") }
	if len(behind) > 0 {
		fmt.Fprintf(c.out, "Compare what has changed with your page, change it, and note it by its name: make translated-docs TAG=%s DONE=\"%s\"\n", language.Tag, name(behind[0]))
	}
	if len(p.Unnoted) > 0 {
		fmt.Fprintf(c.out, "Note what you have translated: make translated-docs TAG=%s DONE=\"%s\", or DONE=all for all that is not noted yet.\n", language.Tag, name(p.Unnoted[0]))
	}
}
