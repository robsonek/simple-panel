package docs

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
)

// This file compares a translation with the English page. Everything is compared heading by heading, so that two parts of a page that
// have changed places are found, whose anchors would be wrong.

// section is a heading with what stands below it, up to the next heading of any level.
type section struct {
	title string
	level int
	// blocks are what every translation has at the same place: code, tables and numbered lists.
	blocks []block
	links  []string
	code   []string // within sentences, each only once
	counts map[string]int
}

type block struct {
	what  string
	lines []string // of code
}

const (
	paragraphs = "paragraphs"
	items      = "items of lists"
)

func sectionsOf(page *Page) []*section {
	now := &section{counts: map[string]int{}}
	var all []*section                                                                // the title of a page is its first line
	_ = ast.Walk(page.tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) { // it returns no error
		if !entering {
			return ast.WalkContinue, nil
		}
		add := func(lines []string, what string, values ...any) {
			now.blocks = append(now.blocks, block{fmt.Sprintf(what, values...), lines})
		}
		switch n := n.(type) {
		case *ast.Heading:
			now = &section{title: textOf(n, page.source), level: n.Level, counts: map[string]int{}}
			all = append(all, now)
		case *ast.Paragraph:
			now.counts[paragraphs]++
		case *ast.ListItem:
			now.counts[items]++
		case *ast.FencedCodeBlock:
			add(codeLines(n, page.source), "a block of code %s", n.Language(page.source))
		case *ast.CodeBlock:
			add(codeLines(n, page.source), "a block of code")
		case *ast.List:
			if n.IsOrdered() {
				add(nil, "a list with the numbers %d to %d", n.Start, n.Start+n.ChildCount()-1)
			}
		case *extast.Table:
			add(nil, "a table with %d rows and %d columns", n.ChildCount(), n.FirstChild().ChildCount())
		case *ast.Link:
			now.links = append(now.links, string(n.Destination))
		case *ast.AutoLink:
			now.links = append(now.links, string(n.URL(page.source)))
		case *ast.CodeSpan:
			if code := textOf(n, page.source); !slices.Contains(now.code, code) {
				now.code = append(now.code, code)
			}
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

// differences returns what a translation has otherwise than the English page, but for its words. Hints are what can be right, because
// one language says in two paragraphs what the other one says in one.
func differences(english, page *Page) (wrong, hints []string) {
	want, has := sectionsOf(english), sectionsOf(page)
	for i := range max(len(want), len(has)) {
		switch {
		case i >= len(has):
			return append(wrong, fmt.Sprintf("the heading %q of the English page is missing", want[i].title)), nil
		case i >= len(want):
			return append(wrong, fmt.Sprintf("the English page does not have the heading %q", has[i].title)), nil
		case has[i].level != want[i].level:
			return append(wrong, fmt.Sprintf("the heading %q has %d #, and %q in English %d", has[i].title, has[i].level, want[i].title, want[i].level)), nil
		}
		where := fmt.Sprintf("below %q (%q): ", has[i].title, want[i].title)
		for _, one := range has[i].differs(want[i], string(english.source)) {
			wrong = append(wrong, where+one)
		}
		for _, kind := range []string{paragraphs, items} {
			if a, b := want[i].counts[kind], has[i].counts[kind]; a != b {
				hints = append(hints, fmt.Sprintf("%s%d %s, and in English %d", where, b, kind, a))
			}
		}
	}
	return wrong, hints
}

func (s *section) differs(english *section, whole string) (wrong []string) {
	if one := differentBlock(english.blocks, s.blocks); one != "" {
		wrong = append(wrong, one) // only the first, because the others may follow from it
	}
	for _, link := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(english.links, s.links)))) {
		if want, is := count(english.links, link), count(s.links, link); want != is {
			wrong = append(wrong, fmt.Sprintf("the link to %s is there %d times, and in English %d times", link, is, want))
		}
	}
	for _, code := range english.code {
		if !slices.Contains(s.code, code) {
			wrong = append(wrong, fmt.Sprintf("the code `%s` is missing", code))
		}
	}
	// A sentence can show as code what is none in English, such as a word that stands for a name.
	for _, code := range s.code {
		if strings.ContainsFunc(code, isWord) && !strings.Contains(whole, code) {
			wrong = append(wrong, fmt.Sprintf("the code `%s` is nowhere in the English page", code))
		}
	}
	return wrong
}

func count(all []string, one string) (n int) {
	for _, s := range all {
		if s == one {
			n++
		}
	}
	return n
}

func differentBlock(want, has []block) string {
	for i := range max(len(want), len(has)) {
		switch {
		case i >= len(has):
			return want[i].what + " of the English page is missing"
		case i >= len(want):
			return "there is " + has[i].what + ", which the English page does not have"
		case has[i].what != want[i].what:
			return "there is " + has[i].what + ", and in English it is " + want[i].what
		}
		for line := range max(len(want[i].lines), len(has[i].lines)) {
			if a, b := lineOf(want[i].lines, line), lineOf(has[i].lines, line); a != b {
				return fmt.Sprintf("line %d of a block of code is %s, and in English %s", line+1, b, a)
			}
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

// misleads reports whether a page that is behind tells its reader to run, change or open something that is not in the present English
// page: by its blocks of code, by any code within its sentences, such as a command, a path or a setting, by an address elsewhere, or by
// a name that the panel does not have any more. It is also true if the English page has a new command. A new path or setting there is
// not enough: the warning is for that.
func misleads(names *panelNames, english, page *Page) bool {
	wantLines, wantCode, _ := codeOf(english)
	lines, code, addresses := codeOf(page)
	missing := func(one string) bool { return strings.Contains(one, " ") && !slices.Contains(code, one) }
	unknown := func(one string) bool {
		return strings.ContainsFunc(one, isWord) && !strings.Contains(string(english.source), one)
	}
	return !slices.Equal(wantLines, lines) || slices.ContainsFunc(wantCode, missing) || slices.ContainsFunc(code, unknown) ||
		slices.ContainsFunc(addresses, unknown) || len(names.unknown(english, page)) > 0
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// codeOf returns the lines of all blocks of code, the code within sentences, and the addresses elsewhere.
func codeOf(page *Page) (lines, code, addresses []string) {
	for _, s := range sectionsOf(page) {
		for _, b := range s.blocks {
			lines = append(lines, b.lines...)
		}
		code = append(code, s.code...)
		for _, link := range s.links {
			if strings.Contains(link, "://") {
				addresses = append(addresses, link)
			}
		}
	}
	return lines, code, addresses
}

// otherOrder reports whether headings that the English page had when it was noted have changed places since.
func otherOrder(made note, english *Page) bool {
	before := strings.Fields(made.Anchors)
	both := func(of, in []string) (all []string) {
		for _, anchor := range of {
			if slices.Contains(in, anchor) {
				all = append(all, anchor)
			}
		}
		return all
	}
	return !slices.Equal(both(before, english.order), both(english.order, before))
}
