package texts

import (
	"maps"
	"slices"
	"strings"
)

// Words returns each text as somebody reads it, without its marks and with {name} where a value comes in: one for each of its
// forms. It is for comparing the documentation with the panel. A translation that is not shown at the moment, because it is behind, not
// noted, or of an English text that has another key now, counts as well: whoever changes an English text need not wait for the
// documentation of any language. The last kind has its old key here.
func (l *Language) Words() map[string][]string {
	all := map[string][]string{}
	for _, key := range l.keys() {
		all[key] = l.entry(key).words()
	}
	for key, e := range l.aside {
		all[key] = e.words()
	}
	if l.packed != nil {
		maps.Copy(all, l.packed.aside)
	}
	return all
}

func (e *entry) words() (all []string) {
	for _, form := range slices.Sorted(maps.Keys(e.forms)) {
		var b strings.Builder
		read(&b, e.forms[form])
		all = append(all, b.String())
	}
	return all
}

func read(b *strings.Builder, parts []part) {
	for _, p := range parts {
		switch {
		case p.kind == value:
			b.WriteString("{" + p.text + "}")
		case len(p.in) > 0:
			read(b, p.in)
		case p.kind != link: // of which the text is the name of its address
			b.WriteString(p.text)
		}
	}
}
