package docs

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"

	source "github.com/robsonek/simple-panel/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// A language is a directory in docs/ with pages of the same names as the English ones, and with a file that notes for each of them
// from which English page it was made. "make translated-docs" writes that file, and nobody else. A page that a language does not
// have is shown in English.
//
// The anchors are the English ones in every language, so a link leads to the same place in all of them: the first heading has
// the first anchor of the English page, and so on. As they are those that the page had when it was translated, an English page can get
// another heading without waiting for the translators.

// NotesFile is in the directory of each language.
const NotesFile = "translated.json"

// note says from which English page a translation was made.
type note struct {
	// English is the ID that git has for that file, so git can show what has changed since: git diff ID docs/backups.md
	English string `json:"english"`
	Anchors string `json:"anchors"` // of its headings, separated by spaces, which no anchor has
}

func noteOf(english *Page) note {
	return note{gitID(english.source), strings.Join(english.order, " ")}
}

// gitID returns the ID of a file with this content, as "git hash-object" does.
func gitID(content []byte) string {
	id := sha1.Sum(append(fmt.Appendf(nil, "blob %d\x00", len(content)), content...))
	return hex.EncodeToString(id[:])
}

// Mistake is what is wrong with a page of a language, or with its notes.
type Mistake struct {
	File, Language string
	Err            error
}

func (m *Mistake) Error() string { return m.Language + "/" + m.File + ": " + m.Err.Error() }
func (m *Mistake) Unwrap() error { return m.Err }

// translations are the pages of a language.
type translations struct {
	files    fs.FS
	language *texts.Language
	notes    map[string]note // by the names of the files
}

// readTranslations returns what there is also with an error, which is about the notes.
func readTranslations(files fs.FS, language *texts.Language) (*translations, error) {
	t := &translations{files, language, map[string]note{}}
	content, err := fs.ReadFile(files, path.Join(language.Tag, NotesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil // also for English
	}
	if err == nil {
		err = json.Unmarshal(content, &t.notes)
	}
	if err != nil {
		t.notes = map[string]note{}
		return t, &Mistake{NotesFile, language.Tag, err}
	}
	return t, nil
}

// parse returns the translation of a page, or nil if there is none.
func (t *translations) parse(english *Page) (*Page, error) {
	if t.language.Tag == texts.English().Tag {
		return nil, nil
	}
	content, err := fs.ReadFile(t.files, path.Join(t.language.Tag, english.file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := noteOf(english)
	is, noted := t.notes[english.file]
	if !noted {
		is.Anchors = now.Anchors
	}
	page, err := parse(t.language, english.file, content, strings.Fields(is.Anchors))
	if err != nil {
		return nil, &Mistake{english.file, t.language.Tag, err}
	}
	page.english = english
	page.Behind = is.English != now.English
	for _, anchor := range english.order {
		if !page.anchors[anchor] {
			page.Added = append(page.Added, anchor)
			page.anchors[anchor] = true
		}
	}
	return page, nil
}

// Languages returns the tags of the languages that the program has pages in, besides English.
func Languages() ([]string, error) { return languages(source.Files) }

func languages(files fs.FS) (tags []string, err error) {
	pages, err := fs.Glob(files, "*/*.md")
	for _, page := range pages {
		tags = append(tags, path.Dir(page))
	}
	return slices.Compact(slices.Sorted(slices.Values(tags))), err
}

// Progress is how far the pages of a language are.
type Progress struct {
	Pages   int        // that there are in English
	Missing []string   // files that the language does not have
	Unnoted []string   // files of which nobody has noted from which English page they were made
	Behind  []Behind   // those whose English page has changed since
	Wrong   []*Mistake // what has to be repaired
	Notes   []byte     // what NotesFile has to have, with the pages that are done
}

// Behind is a page whose English one has changed.
type Behind struct {
	File    string
	English string // the ID that git has for the English page that it was made from
}

// Look compares the pages of a language with the English ones. files is the directory docs/, and done are files of the language that
// fit the present English ones, as far as whoever has read them knows.
//
// A page that is behind is only looked at by itself, because it cannot be told from here what it was made from: an English page can
// change without waiting for the translators.
func Look(files fs.FS, language *texts.Language, done []string) (*Progress, error) {
	return look(files, contents, language, done)
}

func look(files fs.FS, contents []chapter, language *texts.Language, done []string) (*Progress, error) {
	p := &Progress{}
	t, err := readTranslations(files, language)
	if err != nil {
		return nil, err // it would be written anew, without what is there
	}
	names := newPanelNames(language)
	known := []string{NotesFile}
	notes := map[string]note{} // without those of pages that are gone
	for _, c := range contents {
		for _, file := range c.files {
			known = append(known, file)
			english, err := parseEnglish(files, file)
			if err != nil {
				return nil, err
			}
			if slices.Contains(done, file) {
				t.notes[file] = noteOf(english)
			}
			if made, noted := t.notes[file]; noted {
				notes[file] = made
			}
			p.compare(t, names, english)
		}
	}
	// This also follows the links, and finds what no page can have.
	_, err = t.load(contents, func(name string) string { return name })
	if err := p.add(err); err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(files, language.Tag)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if !slices.Contains(known, entry.Name()) {
			p.Wrong = append(p.Wrong, &Mistake{entry.Name(), language.Tag, errors.New("the documentation has no English page with this name")})
		}
	}
	p.Notes, err = json.MarshalIndent(notes, "", "  ")
	p.Notes = append(p.Notes, '\n')
	return p, err
}

// compare looks at the translation of a page. One that cannot be read is left to load.
func (p *Progress) compare(t *translations, names *panelNames, english *Page) {
	p.Pages++
	page, err := t.parse(english)
	if err != nil {
		return
	}
	if page == nil {
		p.Missing = append(p.Missing, english.file)
		return
	}
	made, noted := t.notes[english.file]
	switch {
	case !noted:
		p.Unnoted = append(p.Unnoted, english.file)
	case page.Behind:
		p.Behind = append(p.Behind, Behind{english.file, made.English})
		return
	case made != noteOf(english):
		p.Wrong = append(p.Wrong, &Mistake{english.file, page.Language, errors.New("the anchors in " + NotesFile + " are not those of the English page")})
	}
	for _, wrong := range slices.Concat(differences(english, page), names.differences(english, page)) {
		p.Wrong = append(p.Wrong, &Mistake{english.file, page.Language, errors.New(wrong)})
	}
}

// add takes the mistakes out of an error of load. It returns the error if it is about something else.
func (p *Progress) add(err error) error {
	all := []error{err}
	if several, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint // load has joined them itself
		all = several.Unwrap()
	}
	for _, one := range all {
		var mistake *Mistake
		if one != nil && !errors.As(one, &mistake) {
			return err
		} else if one != nil {
			p.Wrong = append(p.Wrong, mistake)
		}
	}
	return nil
}

// block is a part of a page that every translation has at the same place.
type block struct {
	what  string
	lines []string // of code
}

// blocks are the headings, code blocks, tables and numbered lists of a page in their order.
func blocks(page *Page) (all []block) {
	_ = ast.Walk(page.tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) { // it returns no error
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Heading:
			all = append(all, block{what: fmt.Sprintf("a heading with %d #", n.Level)})
		case *ast.FencedCodeBlock:
			all = append(all, block{what: "a block of code " + string(n.Language(page.source)), lines: codeLines(n, page.source)})
		case *ast.CodeBlock:
			all = append(all, block{what: "a block of code", lines: codeLines(n, page.source)})
		case *ast.List:
			if n.IsOrdered() {
				all = append(all, block{what: fmt.Sprintf("a list with the numbers %d to %d", n.Start, n.Start+n.ChildCount()-1)})
			}
		case *extast.Table:
			all = append(all, block{what: fmt.Sprintf("a table with %d rows and %d columns", n.ChildCount(), n.FirstChild().ChildCount())})
		}
		return ast.WalkContinue, nil
	})
	return all
}

// comment is one in a line of code: after // or # and a space, which may stand after a command, and after ; at the beginning.
var comment = regexp.MustCompile(`((?:^|\s)(?:#|//)|^\s*;)\s.*$`)

// codeLines returns the lines of a block without the words of their comments.
func codeLines(n ast.Node, content []byte) (lines []string) {
	for i := range n.Lines().Len() {
		at := n.Lines().At(i)
		lines = append(lines, comment.ReplaceAllString(strings.TrimRight(string(at.Value(content)), "\n"), "$1 …"))
	}
	return lines
}

// differences returns what a translation has otherwise than the English page, but for its words.
func differences(english, page *Page) (all []string) {
	if wrong := differentBlock(english, page); wrong != "" {
		all = append(all, wrong) // only the first, because the others may follow from it
	}
	wants, has := linksOf(english), linksOf(page)
	for _, link := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(wants, has)))) {
		if want, is := count(wants, link), count(has, link); want != is {
			all = append(all, fmt.Sprintf("the link to %s is there %d times, and in English %d times", link, is, want))
		}
	}
	// A sentence can say code once more, or not, and show as code what is none in English, such as a word that stands for a name.
	wants, has = codeOf(english), codeOf(page)
	for _, code := range wants {
		if !slices.Contains(has, code) {
			all = append(all, fmt.Sprintf("the code `%s` is missing", code))
		}
	}
	for _, code := range has {
		if strings.ContainsFunc(code, unicode.IsLetter) && !strings.Contains(string(english.source), code) {
			all = append(all, fmt.Sprintf("the code `%s` is nowhere in the English page", code))
		}
	}
	return all
}

func count(all []string, one string) (n int) {
	for _, s := range all {
		if s == one {
			n++
		}
	}
	return n
}

func differentBlock(english, page *Page) string {
	want, has := blocks(english), blocks(page)
	where := "at the beginning"
	titles := titlesOf(page)
	for i := range max(len(want), len(has)) {
		switch {
		case i >= len(has):
			return fmt.Sprintf("%s: %s of the English page is missing", where, want[i].what)
		case i >= len(want):
			return fmt.Sprintf("%s: there is %s, which the English page does not have", where, has[i].what)
		case has[i].what != want[i].what:
			return fmt.Sprintf("%s: there is %s, and in English it is %s", where, has[i].what, want[i].what)
		}
		for line := range max(len(want[i].lines), len(has[i].lines)) {
			if a, b := lineOf(want[i].lines, line), lineOf(has[i].lines, line); a != b {
				return fmt.Sprintf("%s: line %d of a block of code is %s, and in English %s", where, line+1, b, a)
			}
		}
		if strings.HasPrefix(has[i].what, "a heading") {
			where, titles = fmt.Sprintf("below %q", titles[0]), titles[1:]
		}
	}
	return ""
}

func lineOf(lines []string, i int) string {
	if i < len(lines) {
		return fmt.Sprintf("%q", lines[i])
	}
	return "not there"
}

func titlesOf(page *Page) (titles []string) {
	for n := range headings(page.tree) {
		titles = append(titles, textOf(n, page.source))
	}
	return titles
}

func linksOf(page *Page) (all []string) {
	_ = ast.Walk(page.tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) { // it returns no error
		switch n := n.(type) {
		case *ast.Link:
			if entering {
				all = append(all, string(n.Destination))
			}
		case *ast.AutoLink:
			if entering {
				all = append(all, string(n.URL(page.source)))
			}
		}
		return ast.WalkContinue, nil
	})
	return all
}

// codeOf returns what a page has as code within its sentences, each only once.
func codeOf(page *Page) (all []string) {
	_ = ast.Walk(page.tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) { // it returns no error
		if code, ok := n.(*ast.CodeSpan); ok && entering {
			all = append(all, textOf(code, page.source))
		}
		return ast.WalkContinue, nil
	})
	slices.Sort(all)
	return slices.Compact(all)
}
