package texts

import (
	"slices"
	"strings"
)

// plural is the rule of a language for whole numbers: which form of a text a number takes.
type plural struct {
	categories []string // all that CLDR has for the language
	of         func(n uint64) string
}

// plurals has the rules by language, from https://www.unicode.org/cldr/charts/latest/supplemental/language_plural_rules.html.
// A tag such as pt-BR takes that of pt.
var plurals = map[string]plural{
	"en": {[]string{"one", "other"}, func(n uint64) string {
		if n == 1 {
			return "one"
		}
		return "other"
	}},
	"pl": {[]string{"one", "few", "many", "other"}, func(n uint64) string { // "other" is for fractions
		switch {
		case n == 1:
			return "one"
		case n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14):
			return "few"
		}
		return "many"
	}},
}

func pluralOf(tag string) (plural, bool) {
	language, _, _ := strings.Cut(tag, "-")
	rule, ok := plurals[language]
	return rule, ok
}

// several reports whether a form is for more than one number, so that it has to say which one it is.
func (p plural) several(category string) bool {
	found := 0
	for n := range uint64(200) {
		if p.of(n) == category {
			found++
		}
	}
	return found > 1
}

// lacks says what is wrong with the forms of a text, or "".
func (p plural) lacks(forms map[string][]part) string {
	for _, category := range p.categories {
		if forms[category] == nil {
			return "it lacks the form " + category
		}
	}
	for category := range forms {
		if !slices.Contains(p.categories, category) {
			return "this language has no form " + category
		}
	}
	shown := false
	for _, parts := range forms {
		shown = shown || slices.Contains(content(parts), "{n}")
	}
	for category, parts := range forms {
		if shown && p.several(category) && !slices.Contains(content(parts), "{n}") {
			return "the form " + category + " is for several numbers and does not show {n}"
		}
	}
	return ""
}
