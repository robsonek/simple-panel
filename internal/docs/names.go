package docs

import (
	"slices"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"

	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The names of tabs, buttons and fields are bold in the pages, and written as in the panel of the same language. Bold is also how
// a point begins, which has a punctuation mark at its end or after it, what the panel says, which is in quotes, a sentence, and
// words that somebody should notice, which begin with a small letter. A link to another page is none either.

const (
	afterNoName = ".:,;!?…。：，、；！？،؛؟"
	quotes      = "\"„“”«»‚‘’「『"
	// longestName is that of a name in words.
	longestName = 7
)

// boldNames returns the bold texts of a page that look like the name of something in the panel, and boldTexts all of them.
func boldNames(page *Page) (names []string) {
	eachBold(page, func(text, after string) {
		if text != "" && !strings.ContainsRune(afterNoName, lastRune(text)) && !strings.ContainsRune(quotes, firstRune(text)) && !unicode.IsLower(firstRune(text)) &&
			(after == "" || !strings.ContainsRune(":,：，،", firstRune(after))) && len(strings.Fields(text)) <= longestName {
			names = append(names, text)
		}
	})
	return names
}

func boldTexts(page *Page) (all []string) {
	eachBold(page, func(text, _ string) { all = append(all, strings.TrimRight(text, afterNoName)) })
	return all
}

func firstRune(s string) rune { return []rune(s)[0] }

func lastRune(s string) rune { r := []rune(s); return r[len(r)-1] }

// eachBold calls look with each bold text and with what stands after it in the same line.
func eachBold(page *Page, look func(text, after string)) {
	_ = ast.Walk(page.tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) { // it returns no error
		if bold, ok := n.(*ast.Emphasis); ok && entering && bold.Level == 2 {
			if _, isLink := bold.FirstChild().(*ast.Link); isLink && bold.ChildCount() == 1 {
				return ast.WalkContinue, nil
			}
			after := ""
			if next, ok := bold.NextSibling().(*ast.Text); ok {
				after = string(next.Segment.Value(page.source))
			}
			look(textOf(bold, page.source), after)
		}
		return ast.WalkContinue, nil
	})
}

// panelNames compares the bold names of pages with the texts of the panel.
type panelNames struct {
	english map[string][]string // the keys of a text, by its English words
	words   map[string][]string // the texts of the other language, by key
	// Every text of one of the two in one string, to look for a name that is a part of a text.
	allEnglish, all string
}

func newPanelNames(language *texts.Language) *panelNames {
	english := texts.English().Words()
	n := &panelNames{english: map[string][]string{}, words: language.Words()}
	for _, key := range language.Lacks() {
		delete(n.words, key) // the panel shows the English one
	}
	for key, forms := range english {
		for _, words := range forms {
			n.english[words] = append(n.english[words], key)
		}
	}
	n.allEnglish, n.all = inOne(english), inOne(n.words)
	return n
}

func inOne(words map[string][]string) string {
	var b strings.Builder
	for _, forms := range words {
		b.WriteString(strings.Join(forms, "\n") + "\n")
	}
	return b.String()
}

// differences returns what is wrong with the bold names of a translation. Hints are names that the panel does not have, as long as the
// English page has as many: such a page is English as soon as it is behind, see misleads.
func (n *panelNames) differences(english, page *Page) (wrong, hints []string) {
	has, wants := boldTexts(page), boldNames(english)
	others := 0 // bold in English, and nothing of the panel
	for _, name := range slices.Compact(slices.Sorted(slices.Values(wants))) {
		if !strings.Contains(n.allEnglish, name) && !slices.Contains(has, name) {
			others++
		}
		var translated []string
		for _, key := range n.english[name] {
			translated = append(translated, n.words[key]...)
		}
		// The status report and the mails are English in every language, and so is a name that is quoted from there.
		if len(translated) > 0 && !strings.Contains(string(page.source), name) && !slices.ContainsFunc(translated, func(one string) bool { return slices.Contains(has, one) }) {
			slices.Sort(translated)
			wrong = append(wrong, "the English page names **"+name+"** of the panel, which is **"+strings.Join(slices.Compact(translated), "** or **")+"** there, and that is not in bold here")
		}
	}
	for _, name := range n.unknown(english, page) {
		hints = append(hints, "the panel has nothing with the name **"+name+"** in this language; bold text that is no name ends with a punctuation mark")
	}
	if len(hints) > others {
		return append(wrong, hints...), nil
	}
	return wrong, hints
}

// unknown returns the bold names of a translation that the panel does not have in its language, and that are not the same in English.
func (n *panelNames) unknown(english, page *Page) (names []string) {
	wants := boldNames(english)
	for _, name := range slices.Compact(slices.Sorted(slices.Values(boldNames(page)))) {
		same := slices.Contains(wants, name) && !slices.ContainsFunc(n.english[name], func(key string) bool { return n.words[key] != nil })
		if !same && !strings.Contains(n.all, name) {
			names = append(names, name)
		}
	}
	return names
}
