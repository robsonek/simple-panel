package texts

import (
	"slices"
	"strings"
	"unicode"
)

// plural is the rule of a language for whole numbers: which form of a text a number takes.
type plural struct {
	categories []string // all that CLDR has for the language
	of         func(n uint64) string
}

// The rules that several languages have. The category many or other of some of them is for fractions alone, which no text shows
// yet, but a translation has it, so that a text can be used for one later.
var (
	noForms = plural{[]string{"other"}, func(uint64) string { return "other" }}
	oneOnly = plural{[]string{"one", "other"}, func(n uint64) string {
		if n == 1 {
			return "one"
		}
		return "other"
	}}
	zeroAndOne = plural{[]string{"one", "other"}, func(n uint64) string {
		if n <= 1 {
			return "one"
		}
		return "other"
	}}
	// Those that say "a million of files".
	oneAndMillions = plural{[]string{"one", "many", "other"}, func(n uint64) string {
		if n == 1 {
			return "one"
		}
		return millions(n)
	}}
	zeroOneAndMillions = plural{[]string{"one", "many", "other"}, func(n uint64) string {
		if n <= 1 {
			return "one"
		}
		return millions(n)
	}}
	twoToFour = plural{[]string{"one", "few", "many", "other"}, func(n uint64) string {
		switch {
		case n == 1:
			return "one"
		case n >= 2 && n <= 4:
			return "few"
		}
		return "other"
	}}
	russian = plural{[]string{"one", "few", "many", "other"}, func(n uint64) string { return slavic(n, "many") }}
	serbian = plural{[]string{"one", "few", "other"}, func(n uint64) string { return slavic(n, "other") }}
)

func millions(n uint64) string {
	if n != 0 && n%1_000_000 == 0 {
		return "many"
	}
	return "other"
}

// slavic goes by the last digit: 21 is as 1 and 22 as 2, but 11 to 14 are not.
func slavic(n uint64, rest string) string {
	switch {
	case n%100 >= 11 && n%100 <= 14:
	case n%10 == 1:
		return "one"
	case n%10 >= 2 && n%10 <= 4:
		return "few"
	}
	return rest
}

// plurals has the rules by language, from the CLDR, release 49:
// https://www.unicode.org/cldr/charts/49/supplemental/language_plural_rules.html. A tag such as pt-BR or zh-Hant takes that of pt or
// zh, unless it has one of its own. A language that is added here needs the examples of the same release in the test.
var plurals = map[string]plural{
	"ar": {[]string{"zero", "one", "two", "few", "many", "other"}, func(n uint64) string {
		switch {
		case n == 0:
			return "zero"
		case n == 1:
			return "one"
		case n == 2:
			return "two"
		case n%100 >= 3 && n%100 <= 10:
			return "few"
		case n%100 >= 11:
			return "many"
		}
		return "other"
	}},
	"bg": oneOnly,
	"bs": serbian,
	"cs": twoToFour,
	"da": oneOnly,
	"de": oneOnly,
	"el": oneOnly,
	"en": oneOnly,
	"es": oneAndMillions,
	"fa": zeroAndOne,
	"fi": oneOnly,
	"fr": zeroOneAndMillions,
	"he": {[]string{"one", "two", "other"}, func(n uint64) string {
		switch n {
		case 1:
			return "one"
		case 2:
			return "two"
		}
		return "other"
	}},
	"hu": oneOnly,
	"id": noForms,
	"it": oneAndMillions,
	"ja": noForms,
	"ka": oneOnly,
	"ko": noForms,
	"lt": {[]string{"one", "few", "many", "other"}, func(n uint64) string {
		switch {
		case n%100 >= 11 && n%100 <= 19 || n%10 == 0:
			return "other"
		case n%10 == 1:
			return "one"
		}
		return "few"
	}},
	"nb": oneOnly,
	"nl": oneOnly,
	"pl": {[]string{"one", "few", "many", "other"}, func(n uint64) string {
		if form := slavic(n, "many"); n == 1 || form != "one" {
			return form
		}
		return "many" // 21 is not as 1 here
	}},
	"pt":    zeroOneAndMillions,
	"pt-PT": oneAndMillions,
	"ro": {[]string{"one", "few", "other"}, func(n uint64) string {
		switch {
		case n == 1:
			return "one"
		case n == 0 || n%100 >= 1 && n%100 <= 19:
			return "few"
		}
		return "other"
	}},
	"ru": russian,
	"sk": twoToFour,
	"sr": serbian,
	"sv": oneOnly,
	"th": noForms,
	"tr": oneOnly,
	"uk": russian,
	"vi": zeroAndOne,
	"zh": noForms,
}

// dotted are the languages in which the large i keeps its dot, because they have another letter without one.
var dotted = []string{"az", "tr"}

// upper returns the large letter of a small one.
func (l *Language) upper(letter rune) rune {
	if tag, _, _ := strings.Cut(l.Tag, "-"); slices.Contains(dotted, tag) {
		return unicode.TurkishCase.ToUpper(letter)
	}
	return unicode.ToUpper(letter)
}

func pluralOf(tag string) (plural, bool) {
	for {
		if rule, ok := plurals[tag]; ok {
			return rule, true
		}
		i := strings.LastIndex(tag, "-")
		if i < 0 {
			return plural{}, false
		}
		tag = tag[:i]
	}
}

// Forms returns which forms a text with a number has in a language, or nil if there is no rule for it or if this is no tag.
func Forms(language string) []string {
	rule, ok := pluralOf(language)
	if !ok || !tag.MatchString(language) {
		return nil
	}
	return rule.categories
}

// several reports whether a form is for more than one number, so that it has to say which one it is.
func (p plural) several(category string) bool {
	found := 0
	for n := range uint64(200) {
		if p.of(n) == category {
			found++
		}
		if n > 0 && p.of(n*1_000_000) == category {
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
