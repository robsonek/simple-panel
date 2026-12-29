package texts

import (
	"maps"
	"slices"
	"strings"
	"sync"
)

// packed has the texts of a language as its files have them, and takes one apart each time that a page shows it. Taken apart, all of
// them need seven times the memory, for each language that somebody has ever used, and no page shows more than a few hundred.
//
// The texts of language.json are not in here: they stay in Language.entries, because each date and each number needs them.
type packed struct {
	language *Language
	english  *Language           // which has whatever the language lacks, and the names of the values
	at       map[string]int      // where the text with a key is in begin, the same map for all languages
	begin    []uint32            // where each text begins in all, and at the end where the last one ends
	all      string              // a text that depends on a number has ends before each of its forms, in the order of their categories
	aside    map[string][]string // the words of Language.aside, for Words. A finished language has none
}

// ends is a sign that no text has, see hidden.
const ends = "\x00"

// places returns a place for each English text, for packed.
func (l *Language) places() map[string]int {
	at := make(map[string]int, len(l.entries))
	for i, key := range slices.Sorted(maps.Keys(l.entries)) {
		at[key] = i
	}
	return at
}

// pack puts all texts of a language that follows the English one into a string. raw are the forms of each as its file has them.
func (l *Language) pack(english *Language, at map[string]int) {
	keys := make([]string, len(at))
	for key, i := range at {
		keys[i] = key
	}
	p := &packed{language: l, english: english, at: at, begin: make([]uint32, 0, len(at)+1)}
	var all strings.Builder
	kept := map[string]*entry{}
	for _, key := range keys {
		p.begin = append(p.begin, uint32(all.Len()))
		switch e := l.entries[key]; {
		case e.language != l: // English
		case isOwn(key):
			kept[key] = e
		case e.plural == nil:
			all.WriteString(e.raw[""])
		default:
			for _, category := range e.plural.categories {
				all.WriteString(ends + e.raw[category])
			}
		}
	}
	p.begin, p.all = append(p.begin, uint32(all.Len())), strings.Clone(all.String())
	if len(l.aside) > 0 {
		p.aside = make(map[string][]string, len(l.aside))
	}
	for key, e := range l.aside {
		p.aside[key] = e.words()
	}
	l.entries, l.packed, l.notes, l.aside = kept, p, nil, nil
}

func (p *packed) entry(key string) *entry {
	i, ok := p.at[key]
	if !ok {
		return nil
	}
	raw, usual := p.all[p.begin[i]:p.begin[i+1]], p.english.entries[key]
	if raw == "" {
		return usual
	}
	e := &entry{language: p.language, names: usual.names}
	forms, depends := strings.CutPrefix(raw, ends)
	categories := []string{""}
	if depends {
		rule, _ := pluralOf(p.language.Tag)
		e.plural, categories = &rule, rule.categories
	}
	e.forms = make(map[string][]part, len(categories))
	for _, category := range categories {
		var form string
		form, forms, _ = strings.Cut(forms, ends)
		parts, err := parse(form)
		if err != nil {
			return nil // which cannot be: it was taken apart before it came in here
		}
		e.forms[category] = parts
	}
	return e
}

// entry returns the text with a key, or nil if there is none.
func (l *Language) entry(key string) *entry {
	if e := l.entries[key]; e != nil || l.packed == nil {
		return e
	}
	return l.packed.entry(key)
}

// keys returns those of all texts.
func (l *Language) keys() []string {
	if l.packed != nil {
		return slices.Collect(maps.Keys(l.packed.at))
	}
	return slices.Collect(maps.Keys(l.entries))
}

// reading is held while a language is read. That takes some megabytes for a moment, and not for thirty languages at once.
var reading sync.Mutex

// readPacked reads a language for the panel.
func readPacked(load func() (*Language, error), english *Language, at func() map[string]int) (*Language, error) {
	reading.Lock()
	defer reading.Unlock()
	l, err := load()
	if err != nil {
		return nil, err
	}
	l.pack(english, at())
	return l, nil
}
