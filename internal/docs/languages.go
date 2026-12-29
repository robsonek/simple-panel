package docs

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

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
	// Links are those within the documentation that it had. All of them led somewhere then, so one that leads nowhere now is
	// about something that is gone since. Any other one is a mistake of the translation.
	Links string `json:"links,omitempty"` // separated by spaces as well
}

func noteOf(english *Page) note {
	var links []string
	for _, s := range sectionsOf(english) {
		for _, link := range s.links {
			if !strings.Contains(link, "://") {
				links = append(links, link)
			}
		}
	}
	slices.Sort(links)
	return note{gitID(english.source), strings.Join(english.order, " "), strings.Join(slices.Compact(links), " ")}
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
	notes    map[string]note    // by the names of the files
	names    func() *panelNames // only made if a page is compared
}

// readTranslations returns what there is also with an error, which is about the notes.
func readTranslations(files fs.FS, language *texts.Language) (*translations, error) {
	t := &translations{files, language, map[string]note{}, sync.OnceValue(func() *panelNames { return newPanelNames(language) })}
	content, err := fs.ReadFile(files, path.Join(language.Tag, NotesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil // also for English
	}
	if err == nil {
		err = json.Unmarshal(content, &t.notes)
	}
	if err == nil && t.notes == nil {
		err = errors.New("it has null in place of the notes")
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
		is.Anchors, is.Links = now.Anchors, now.Links
	}
	page, err := parse(t.language, english.file, content, strings.Fields(is.Anchors))
	if err != nil {
		return nil, &Mistake{english.file, t.language.Tag, err}
	}
	page.english = english
	page.Behind = is.English != now.English
	page.links = strings.Fields(is.Links)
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
	Gone    []string   // files that were noted and whose English page is not there any more
	Wrong   []*Mistake // what has to be repaired
	Hints   []*Mistake // what may be right, but is worth a look
	Notes   []byte     // what NotesFile has to have, with the pages that are done
}

// Behind is a page whose English one has changed.
type Behind struct {
	File    string
	English string // the ID that git has for the English page that it was made from
	// InEnglish says that readers get the English page, because commands, settings or names of the panel in it are others now.
	InEnglish bool
}

// Look compares the pages of a language with the English ones. files is the directory docs/, and done are files of the language that
// fit the present English ones, as far as whoever has read them knows, or nil if Notes is not wanted.
//
// A page that is behind is only looked at by itself, because it cannot be told from here what it was made from: an English page can
// change, get another name or go without waiting for the translators.
func Look(files fs.FS, language *texts.Language, done []string) (*Progress, error) {
	return look(files, contents, language, done)
}

func look(files fs.FS, contents []chapter, language *texts.Language, done []string) (*Progress, error) {
	p := &Progress{}
	t, err := readTranslations(files, language)
	if err != nil {
		return nil, err // it would be written anew, without what is there
	}
	known := []string{NotesFile}
	notes := map[string]note{}
	for _, c := range contents {
		for _, file := range c.files {
			known = append(known, file)
			english, err := parseEnglish(files, file)
			if err != nil {
				return nil, err
			}
			if slices.Contains(done, file) {
				if made, noted := t.notes[file]; noted && otherOrder(made, english) {
					p.Hints = append(p.Hints, &Mistake{file, language.Tag, errors.New("the headings of the English page are in another order now")})
				}
				t.notes[file] = noteOf(english)
			}
			if made, noted := t.notes[file]; noted {
				if now := noteOf(english); done != nil && made.English == now.English {
					made = now // whatever else a note says follows from that
				}
				t.notes[file], notes[file] = made, made
			}
			p.compare(t, english)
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
		if slices.Contains(known, entry.Name()) {
			continue
		}
		if made, noted := t.notes[entry.Name()]; noted {
			p.Gone, notes[entry.Name()] = append(p.Gone, entry.Name()), made // whoever deletes an English page need not look for this
		} else {
			p.Wrong = append(p.Wrong, &Mistake{entry.Name(), language.Tag, errors.New("the documentation has no English page with this name")})
		}
	}
	p.Notes, err = json.MarshalIndent(notes, "", "  ")
	p.Notes = append(p.Notes, '\n')
	return p, err
}

// compare looks at the translation of a page. One that cannot be read is left to load.
func (p *Progress) compare(t *translations, english *Page) {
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
		p.Behind = append(p.Behind, Behind{english.file, made.English, misleads(t.names(), english, page)})
		return
	case made != noteOf(english):
		p.Wrong = append(p.Wrong, &Mistake{english.file, page.Language, errors.New("its note in " + NotesFile + " has not the anchors and links of the English page, which DONE=all repairs")})
	}
	wrong, hints := differences(english, page)
	wrongNames, hintsOnNames := t.names().differences(english, page)
	for _, one := range slices.Concat(wrong, wrongNames) {
		p.Wrong = append(p.Wrong, &Mistake{english.file, page.Language, errors.New(one)})
	}
	for _, one := range slices.Concat(hints, hintsOnNames) {
		p.Hints = append(p.Hints, &Mistake{english.file, page.Language, errors.New(one)})
	}
}

// add takes the mistakes out of an error of load. It returns the error if it is about something else.
func (p *Progress) add(err error) error {
	all := []error{err}
	if several, ok := err.(interface{ Unwrap() []error }); ok { // load has joined them itself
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
