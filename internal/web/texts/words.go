package texts

import (
	"maps"
	"slices"
	"strings"
)

// Words returns each text as somebody reads it, without its marks and with {name} where a value comes in: one for each of its
// forms. It is for comparing the documentation with the panel. A translation that is not shown at the moment, because it is behind or
// not noted, counts as well: the documentation has to wait for nobody who changes an English text.
func (l *Language) Words() map[string][]string {
	all := make(map[string][]string, len(l.entries))
	for key, e := range l.entries {
		if own := l.aside[key]; own != nil {
			e = own
		}
		for _, form := range slices.Sorted(maps.Keys(e.forms)) {
			var b strings.Builder
			read(&b, e.forms[form])
			all[key] = append(all[key], b.String())
		}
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
