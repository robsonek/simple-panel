package docs

import (
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/robsonek/simple-panel/internal/web/texts"
)

// polish is a language with some texts of the panel.
func polish(t *testing.T) *texts.Language {
	t.Helper()
	files := fstest.MapFS{"pl/docs.json": {Data: []byte(`{"link_to": "Link do: {heading}", "chapter_sites": "Witryny"}`)},
		"pl/common.json": {Data: []byte(`{"cancel": "Anuluj", "continue": "Dalej"}`)}}
	if err := fs.WalkDir(os.DirFS("../web/texts/en"), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile("../web/texts/en/" + name)
		files["en/"+name] = &fstest.MapFile{Data: content}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	files["pl/language.json"] = files["en/language.json"]
	notes, err := texts.Translated(files, "pl", func(key string, _ bool) bool { return key != "common.cancel" }) // which counts all the same
	if err != nil {
		t.Fatal(err)
	}
	// One English text has got another key since, which nobody has done here.
	files["pl/translated.json"] = &fstest.MapFile{Data: []byte(strings.Replace(string(notes), "common.continue", "common.go_on", 1))}
	files["pl/common.json"].Data = []byte(strings.Replace(string(files["pl/common.json"].Data), "continue", "go_on", 1))
	l, err := texts.Open(files, "pl")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

var twoPages = []chapter{{texts.Of("docs.chapter_sites"), []string{"a.md", "b.md"}}}

// noted adds the notes for the pages of a language, as they are after somebody has translated all of them.
func noted(t *testing.T, files fstest.MapFS) {
	t.Helper()
	p, err := look(files, twoPages, polish(t), []string{"a.md", "b.md"})
	if err != nil || len(p.Wrong) > 0 {
		t.Fatal(err, p.Wrong)
	}
	files["pl/"+NotesFile] = &fstest.MapFile{Data: p.Notes}
}

func inPolish(t *testing.T, files fs.FS) (*Docs, error) {
	t.Helper()
	return load(files, twoPages, polish(t), inPanel)
}

func TestATranslatedPageHasTheEnglishAnchors(t *testing.T) {
	files := fstest.MapFS{
		"a.md":    {Data: []byte("# A\n\n## What it is\n\nSee [b](b.md#more) and [here](#the-end).\n\n## The end")},
		"b.md":    {Data: []byte("# B\n\n## More")},
		"pl/a.md": {Data: []byte("# Ą\n\n## Co to jest\n\nZobacz [tutaj](#the-end) i [b](b.md#more).\n\n## Koniec")},
	}
	noted(t, files)
	d, err := inPolish(t, files)
	if err != nil {
		t.Fatal(err)
	}
	a, b := d.Page("a"), d.Page("b")
	if a.Title != "Ą" || a.Language != "pl" || a.Behind || len(a.Added) > 0 || !slices.Equal(a.Sections, []Section{{"what-it-is", "Co to jest"}, {"the-end", "Koniec"}}) {
		t.Errorf("%+v", a)
	}
	for _, want := range []string{`<h2 id="the-end">Koniec <a class="anchor" href="#the-end" aria-label="Link do: Koniec">`, `href="/docs/a#the-end"`, `href="/docs/b#more"`} {
		if !strings.Contains(string(a.HTML), want) {
			t.Errorf("no %s in %s", want, a.HTML)
		}
	}
	if b.Title != "B" || b.Language != "en" || b.Direction != "ltr" || !strings.Contains(string(b.HTML), `aria-label="Link to: More"`) {
		t.Errorf("the page that is not translated: %+v", b)
	}
	if d.Chapters[0].Title != "Witryny" {
		t.Errorf("the chapter is %q", d.Chapters[0].Title)
	}
	if english, err := load(files, twoPages, texts.English(), inPanel); err != nil || english.Page("a").Title != "A" || english.Chapters[0].Title != "Sites" {
		t.Error(err)
	}
}

// An English page can change at once, also its headings, and no link to a translation leads to a wrong or a missing place then.
func TestATranslationThatIsBehind(t *testing.T) {
	files := fstest.MapFS{
		"a.md":    {Data: []byte("# A\n\n## Old\n\nSee [b](b.md#gone).\n\n## The end")},
		"b.md":    {Data: []byte("# B\n\n## Gone\n\n[a](a.md#the-end)")},
		"pl/a.md": {Data: []byte("# Ą\n\n## Stare\n\nZobacz [b](b.md#gone).\n\n## Koniec")},
		"pl/b.md": {Data: []byte("# Be\n\n## Nie ma\n\n[a](a.md#the-end)")},
	}
	noted(t, files)
	before := files["a.md"].Data
	files["a.md"] = &fstest.MapFile{Data: []byte("# A\n\n## New\n\n## Old\n\n## The end")}
	files["b.md"] = &fstest.MapFile{Data: []byte("# B\n\n## Here\n\n[a](a.md#new)")}
	files["pl/b.md"] = &fstest.MapFile{Data: []byte("# Be\n\n## Tutaj\n\n[a](a.md#new)")}
	p, err := look(files, twoPages, polish(t), []string{"b.md"})
	if err != nil || len(p.Wrong) > 0 || !slices.Equal(p.Behind, []Behind{{"a.md", gitID(before), false}}) || p.Pages != 2 || len(p.Missing)+len(p.Unnoted) > 0 {
		t.Fatalf("%v, %+v", err, p)
	}
	files["pl/"+NotesFile] = &fstest.MapFile{Data: p.Notes}
	d, err := inPolish(t, files)
	if err != nil {
		t.Fatal(err)
	}
	a, b := d.Page("a"), d.Page("b")
	if !a.Behind || !slices.Equal(a.Added, []string{"new"}) || !slices.Equal(a.Sections, []Section{{"old", "Stare"}, {"the-end", "Koniec"}}) {
		t.Errorf("%+v", a)
	}
	if !strings.Contains(string(a.HTML), `href="/docs/b"`) { // the heading is gone, the page is not
		t.Errorf("%s", a.HTML)
	}
	if b.Behind || !strings.Contains(string(b.HTML), `href="/docs/a#new"`) {
		t.Errorf("%+v", b)
	}
	if address, err := d.Address("a.md#new"); err != nil || address != "/docs/a#new" {
		t.Errorf("%s, %v", address, err)
	}
}

// Nobody has to change a translation because an English page goes or gets another name.
func TestAnEnglishPageThatIsGone(t *testing.T) {
	files := fstest.MapFS{
		"a.md":    {Data: []byte("# A\n\nSee [the **page**](b.md#b), [it](b.md).")},
		"b.md":    {Data: []byte("# B")},
		"pl/a.md": {Data: []byte("# Ą\n\nZobacz [tę **stronę**](b.md#b) i [ją](b.md).")},
		"pl/b.md": {Data: []byte("# Be")},
	}
	noted(t, files)
	delete(files, "b.md")
	files["a.md"] = &fstest.MapFile{Data: []byte("# A")}
	left := []chapter{{texts.Of("docs.chapter_sites"), []string{"a.md"}}}
	p, err := look(files, left, polish(t), nil)
	if err != nil || len(p.Wrong) > 0 || len(p.Behind) != 1 || !slices.Equal(p.Gone, []string{"b.md"}) {
		t.Errorf("%v, %+v", err, p)
	}
	d, err := load(files, left, polish(t), inPanel)
	if err != nil {
		t.Fatal(err)
	}
	if a := d.Page("a"); !a.Behind || a.Language != "pl" || !strings.Contains(string(a.HTML), "Zobacz tę <strong>stronę</strong> i ją.") {
		t.Errorf("%+v", a)
	}
}

// Whoever follows a translation runs what the English page says now, or reads that page.
func TestCommandsThatHaveChangedAreNeverShown(t *testing.T) {
	const english, polishPage = "# A\n\nChoose **Cancel** in **Zebra**. Run `ufw allow 22`, see [it](https://example.com/x) in `/etc`.\n\n```sh\nls -l # all\n```\n", "# Ą\n\nWybierz **Anuluj** w **Zebra**. Uruchom `ufw allow 22`, zobacz [to](https://example.com/x) w `/etc`.\n\n```sh\nls -l # wszystko\n```\n"
	for name, tt := range map[string]struct {
		change, to  string
		translation bool // and not the English page
		inEnglish   bool // is the change in the page that is changed: the English one, or the other
	}{
		"another sentence":            {"See", "Look at", true, true},
		"one more setting":            {"See", "In `/usr`, see", true, true},
		"one more name":               {"See", "Choose **Sign in** and see", true, true},
		"another setting":             {"`/etc`", "`/usr`", false, true},
		"a name that is gone":         {"**Zebra**", "**Yak**", false, true},
		"a name that never was":       {"**Anuluj**", "**Anulować**", false, false},
		"another comment":             {"# all", "# all of them", true, true},
		"another command in a block":  {"ls -l", "ls -la", false, true},
		"one more command in a block": {"ls -l", "cd /\nls -l", false, true},
		"no block any more":           {"```sh\nls -l # all\n```\n", "", false, true},
		"another command":             {"ufw allow 22", "ufw allow 23", false, true},
		"one command more":            {"Run", "Run `ufw status verbose` and", false, true},
		"a command that is wrong":     {"ls -l", "rm -r /", false, false},
		"one more that is wrong":      {"Uruchom", "Uruchom `rm -r /` i", false, false},
		"an address that is wrong":    {"example.com", "example.net", false, false},
	} {
		files := fstest.MapFS{"a.md": {Data: []byte(english)}, "b.md": {Data: []byte("# B")}, "pl/a.md": {Data: []byte(polishPage)}}
		noted(t, files)
		change := func(file, from, to string) {
			before := string(files[file].Data)
			after := strings.ReplaceAll(before, from, to)
			files[file] = &fstest.MapFile{Data: []byte(after)}
		}
		change("a.md", "\n\nChoose", "\n\nThis is new. See\n\nChoose") // it is behind in any case
		if tt.inEnglish {
			change("a.md", tt.change, tt.to)
		} else {
			change("pl/a.md", tt.change, tt.to)
		}
		d, err := inPolish(t, files)
		if err != nil {
			t.Fatal(err)
		}
		if a := d.Page("a"); (a.Language == "pl") != tt.translation || a.Behind != tt.translation {
			t.Errorf("%s: in %s, behind: %t", name, a.Language, a.Behind)
		}
		if p, err := look(files, twoPages, polish(t), nil); err != nil || len(p.Behind) != 1 || p.Behind[0].InEnglish == tt.translation || len(p.Wrong) > 0 {
			t.Errorf("%s: %v, %+v", name, err, p)
		}
	}
}

// In a page that is behind, a link that was right when it was made can lead nowhere now. Any other one that leads nowhere is a mistake.
func TestALinkThatNeverWasRightIsAMistake(t *testing.T) {
	for to, want := range map[string]string{
		"b.md#gone":     `<a href="/docs/b">`, // the heading is gone since
		"gone.md":       "Zobacz x.",          // the page is gone since
		"gone.md#gone":  "Zobacz x.",
		"#old":          `<a href="/docs/a">`,
		"b.md":          `<a href="/docs/b">`,
		"b.md#here":     `<a href="/docs/b#here">`, // it is new
		"bb.md":         "",
		"gone.md#other": "",
		"b.md#gon":      "",
		"#od":           "",
		"../b.md":       "",
	} {
		files := fstest.MapFS{
			"a.md":    {Data: []byte("# A\n\n## Old\n\n[a](b.md#gone) [b](gone.md) [c](gone.md#gone) [d](#old)")},
			"b.md":    {Data: []byte("# B\n\n## Gone")},
			"gone.md": {Data: []byte("# G\n\n## Gone")},
			"pl/a.md": {Data: []byte("# Ą\n\n## Stare\n\n[a](b.md#gone) [b](gone.md) [c](gone.md#gone) [d](#old)")},
		}
		three := []chapter{{texts.Of("docs.chapter_sites"), []string{"a.md", "b.md", "gone.md"}}}
		p, err := look(files, three, polish(t), []string{"a.md"})
		if err != nil || len(p.Wrong) > 0 {
			t.Fatal(err, p.Wrong)
		}
		files["pl/"+NotesFile] = &fstest.MapFile{Data: p.Notes}
		delete(files, "gone.md")
		files["a.md"] = &fstest.MapFile{Data: []byte("# A\n\n## New\n\n[b](b.md)")}
		files["b.md"] = &fstest.MapFile{Data: []byte("# B\n\n## Here")}
		files["pl/a.md"] = &fstest.MapFile{Data: []byte("# Ą\n\n## Stare\n\nZobacz [x](" + to + ").")}
		d, err := inPolish(t, files)
		p, wrong := look(files, twoPages, polish(t), nil)
		if wrong != nil {
			t.Fatal(wrong)
		}
		if to == "#old" { // which the translation still has
			want = `<a href="/docs/a#old">`
		}
		a := d.Page("a")
		if want != "" && (err != nil || len(p.Wrong) > 0 || a.Language != "pl" || !strings.Contains(string(a.HTML), want)) {
			t.Errorf("%s: %v, %v, %s", to, err, p.Wrong, a.HTML)
		}
		if want == "" && (err == nil || a.Language != "en" || !strings.Contains(inOneLine(p.Wrong), "pl/a.md: the") && !strings.Contains(inOneLine(p.Wrong), "pl/a.md: there is no page for the link to")) {
			t.Errorf("%s: %v, %v, in %s", to, err, p.Wrong, a.Language)
		}
	}
}

// A translation that cannot be shown takes the anchors with it that only it still had, also for pages before it, and for one that then
// cannot be shown either.
func TestNoLinkKeepsAnAnchorThatIsGone(t *testing.T) {
	names := []string{"a.md", "b.md", "c.md"}
	three := []chapter{{texts.Of("docs.chapter_sites"), names}}
	files := fstest.MapFS{
		"a.md":    {Data: []byte("# A\n\n[c](c.md#old)")},
		"b.md":    {Data: []byte("# B\n\n## Old")},
		"c.md":    {Data: []byte("# C\n\n## Old")},
		"pl/a.md": {Data: []byte("# Ą\n\n[c](c.md#old)")},
		"pl/b.md": {Data: []byte("# Be\n\n## Stare")},
		"pl/c.md": {Data: []byte("# Ce\n\n## Stare")},
	}
	p, err := look(files, three, polish(t), names)
	if err != nil || len(p.Wrong) > 0 {
		t.Fatal(err, p.Wrong)
	}
	files["pl/"+NotesFile] = &fstest.MapFile{Data: p.Notes}
	files["a.md"] = &fstest.MapFile{Data: []byte("# A\n\nNew.")}
	files["b.md"] = &fstest.MapFile{Data: []byte("# B\n\n## New")}
	files["c.md"] = &fstest.MapFile{Data: []byte("# C\n\n## New")}
	files["pl/b.md"] = &fstest.MapFile{Data: []byte("# Be\n\n## Stare\n\n[c](c.md#old)")} // which it did not have
	page := func(name string) *Page {
		t.Helper()
		d, err := load(files, three, polish(t), inPanel)
		if (err == nil) != (files["pl/c.md"].Data[2] == 'C') {
			t.Fatal(err)
		}
		return d.Page(name)
	}
	if a, b := page("a"), page("b"); !strings.Contains(string(a.HTML), `"/docs/c#old"`) || !strings.Contains(string(b.HTML), `"/docs/c#old"`) {
		t.Errorf("as long as the translation has the heading: %s, %s", a.HTML, b.HTML)
	}
	files["pl/c.md"] = &fstest.MapFile{Data: []byte("# <b>Ce\n\n## Stare")}
	if a, b, c := page("a"), page("b"), page("c"); c.Language != "en" || a.Language != "pl" || !strings.Contains(string(a.HTML), `"/docs/c"`) || b.Language != "en" {
		t.Errorf("a link to a heading that is gone: %s, %s in %s, %s", a.HTML, b.HTML, b.Language, c.HTML)
	}
}

// What cannot be told from a command counts as a part of it.
func TestOnlyCertainCommentsAreLeftOut(t *testing.T) {
	for name, tt := range map[string]struct {
		language, one, other string
		same                 bool
	}{
		"alone":                         {"sh", "# old\nls", "# new\nls", true},
		"after a command":               {"sh", "ls  # old", "ls  # new", true},
		"with an apostrophe":            {"sh", "# it's\nls 'a' # b", "# its\nls 'a' # c", true},
		"behind quotation marks":        {"sh", `ls "a" 'b' # old`, `ls "a" 'b' # new`, true},
		"another command":               {"sh", "ls # x", "rm # x", false},
		"within quotation marks":        {"sh", `grep " # old" config`, `grep " # new" config`, false},
		"within single ones":            {"sh", "grep ' # old' config", "grep ' # new' config", false},
		"one kind within the other":     {"sh", `echo "it's # old"`, `echo "it's # new"`, false},
		"an escaped mark":               {"sh", `echo "a\" # old"`, `echo "a\" # new"`, false},
		"in the second line of a word":  {"sh", "echo 'a\n# old\n'", "echo 'a\n# new\n'", false},
		"in a here-document":            {"sh", "cat <<E\n# old\nE", "cat <<E\n# new\nE", false},
		"in a command within a word":    {"sh", `echo "$(echo "a # old")"`, `echo "$(echo "a # new")"`, false},
		"after a backslash":             {"sh", "echo \\\n# old", "echo \\\n# new", false},
		"an address":                    {"sh", "curl http://a // old", "curl http://a // new", false},
		"without a space":               {"sh", "ls #old", "ls #new", false},
		"which program":                 {"sh", "#!/bin/sh", "#!/bin/ksh", false},
		"PHP":                           {"php", "// old\n$a = 1; # old\nuse A\\B;\n// old", "// new\n$a = 1; # new\nuse A\\B;\n// new", true},
		"PHP, within quotation marks":   {"php", "$a = 'it\\'s // old';", "$a = 'it\\'s // new';", false},
		"PHP, below a block of comment": {"php", "/* it's */ $a = 'x // old';", "/* it's */ $a = 'x // new';", false},
		"ini":                           {"ini", "; old\na = b", "; new\na = b", true},
		"ini, after a value":            {"ini", "a = b ; old", "a = b ; new", false},
		"nginx":                         {"nginx", "return 301; # old", "return 301; # new", true},
		"text":                          {"text", "a # old", "a # new", false},
		"no language":                   {"", "# old", "# new", false},
	} {
		page := func(code string) *Page {
			p, err := parse(texts.English(), "a.md", []byte("# A\n\n```"+tt.language+"\n"+code+"\n```\n"), nil)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		wrong, _ := differences(page(tt.one), page(tt.other))
		if (len(wrong) == 0) != tt.same {
			t.Errorf("%s: %q and %q: %q", name, tt.one, tt.other, wrong)
		}
	}
}

func TestATranslationWithAMistakeIsShownInEnglish(t *testing.T) {
	for name, tt := range map[string]struct{ page, want string }{
		"another heading": {"# Ą\n\n## B\n\n## C", "pl/a.md: it has 3 headings, and the English page that it was made from 2"},
		"no title":        {"Ą", "title"},
		"HTML":            {"# Ą\n\n## B\n\n<b>c</b>", "pl/a.md: there is HTML"},
		"no such page":    {"# Ą\n\n## B\n\n[c](c.md)", "c.md"},
		"no such heading": {"# Ą\n\n## B\n\n[b](b.md#c)", "b.md#c"},
	} {
		files := fstest.MapFS{"a.md": {Data: []byte("# A\n\n## B")}, "b.md": {Data: []byte("# B\n\n[a](a.md#b)")}, "pl/a.md": {Data: []byte("# Ą\n\n## B")}}
		noted(t, files)
		files["pl/a.md"] = &fstest.MapFile{Data: []byte(tt.page)}
		d, err := inPolish(t, files)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
		if a := d.Page("a"); a.Language != "en" || a.Behind || a.Link != "/docs/a" || !strings.Contains(string(a.HTML), `<h1 id="a">A</h1>`) {
			t.Errorf("%s: %+v", name, a)
		}
		if p, err := look(files, twoPages, polish(t), nil); err != nil || !slices.ContainsFunc(p.Wrong, func(m *Mistake) bool { return strings.Contains(m.Error(), tt.want) }) {
			t.Errorf("%s: %v %v", name, err, p.Wrong)
		}
	}
	files := fstest.MapFS{"a.md": {Data: []byte("# A")}, "b.md": {Data: []byte("# B")}, "pl/a.md": {Data: []byte("# Ą")}, "pl/" + NotesFile: {Data: []byte("x")}}
	if d, err := inPolish(t, files); err == nil || d.Page("a").Title != "Ą" || !d.Page("a").Behind {
		t.Errorf("notes that cannot be read: %v", err)
	}
	for _, notes := range []string{"x", "null", "[]"} {
		files["pl/"+NotesFile] = &fstest.MapFile{Data: []byte(notes)}
		if _, err := look(files, twoPages, polish(t), []string{"a.md"}); err == nil {
			t.Errorf("notes that cannot be read would be written anew: %s", notes)
		}
	}
}

func TestATranslationIsComparedWithTheEnglishPage(t *testing.T) {
	const english = "# A\n\nChoose **Cancel** and run `nginx -t` on **Zebra** or [b](b.md).\n\n```sh\n# first this\nls -l # and look\n```\n\n1. One\n2. Two\n\n| a | b |\n|---|---|\n| c | d |\n"
	const right = "# Ą\n\nWybierz **Anuluj** i uruchom `nginx -t`, `ls`, a potem `nginx -t` na **Zebrze** albo [b](b.md). **Uwaga.** **Ważne**: **„x”**, **małe**, **[b i więcej](b.md)**\n\n```sh\n# najpierw to\nls -l # i zobacz\n```\n\n1. Raz\n2. Dwa\n\n| a | b |\n|---|---|\n| c | d |\n"
	for change, want := range map[string]string{
		"":                                      "the link to b.md is there 2 times, and in English 1 times",
		", **[b i więcej](b.md)**=>":            "",
		"**Anuluj**=>**Anuluj** i **Dalej**":    "",
		"**Anuluj**=>Anuluj":                    "names **Cancel** of the panel, which is **Anuluj** there",
		"**Anuluj**=>**Cancel**":                "nothing with the name **Cancel**",
		"**małe**=>**Duże**":                    "nothing with the name **Duże**",
		"`nginx -t`=>nginx -t":                  "the code `nginx -t` is missing",
		"`ls`=>`lsblk`":                         "the code `lsblk` is nowhere in the English page",
		"ls -l=>ls":                             `line 2 of a block of code is "ls #`,
		"\n2. Dwa=>":                            "below \"Ą\" (\"A\"): there is a list with the numbers 1 to 1, and in English it is a list with the numbers 1 to 2",
		"| c | d |\n=>":                         "a table with 1 rows",
		"```sh=>```":                            "a block of code , and in English it is a block of code sh",
		"\n| a | b |\n|---|---|\n| c | d |\n=>": "a table with 2 rows and 2 columns of the English page is missing",
		"| c | d |=>| c | d |\n\n1. x":          "which the English page does not have",
	} {
		page := strings.Replace(right, ", **[b i więcej](b.md)**", "", 1)
		if change == "" {
			page = right
		}
		old, now, _ := strings.Cut(change, "=>")
		if page = strings.ReplaceAll(page, old, now); change == "" {
			page = right
		}
		files := fstest.MapFS{"a.md": {Data: []byte(english)}, "b.md": {Data: []byte("# B")}, "pl/a.md": {Data: []byte(page)}}
		p, err := look(files, twoPages, polish(t), []string{"a.md"})
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case want == "" && (len(p.Wrong) > 0 || !strings.Contains(inOneLine(p.Hints), "nothing with the name **Zebrze**")):
			t.Errorf("%q: %v, and as a hint %v", change, p.Wrong, p.Hints)
		case want != "" && !slices.ContainsFunc(p.Wrong, func(m *Mistake) bool { return m.File == "a.md" && strings.Contains(m.Error(), want) }):
			t.Errorf("%q: %v, want %q", change, p.Wrong, want)
		}
	}
}

func TestPartsThatHaveChangedPlacesAreFound(t *testing.T) {
	const english = "# A\n\n## One\n\nRun `ls`.\n\nMore.\n\n## Two\n\n- a\n- b\n"
	for page, want := range map[string]struct{ wrong, hint string }{
		"# Ą\n\n## Raz\n\nUruchom `ls`.\n\nWięcej.\n\n## Dwa\n\n- a\n- b\n":  {"", ""},
		"# Ą\n\n## Dwa\n\n- a\n- b\n\n## Raz\n\nUruchom `ls`.\n\nWięcej.\n":  {"below \"Dwa\" (\"One\"): the code `ls` is missing", "below \"Raz\" (\"Two\"): 0 items of lists, and in English 2"},
		"# Ą\n\n## Raz\n\nUruchom `ls`.\n\n## Dwa\n\n- a\n- b\n":             {"", "below \"Raz\" (\"One\"): 1 paragraphs, and in English 2"},
		"# Ą\n\n## Raz\n\nUruchom `ls`.\n\nWięcej.\n\n### Dwa\n\n- a\n- b\n": {"the heading \"Dwa\" has 3 #, and \"Two\" in English 2", ""},
	} {
		files := fstest.MapFS{"a.md": {Data: []byte(english)}, "b.md": {Data: []byte("# B")}, "pl/a.md": {Data: []byte(page)}}
		p, err := look(files, twoPages, polish(t), []string{"a.md"})
		if err != nil {
			t.Fatal(err)
		}
		if got := inOneLine(p.Wrong); !strings.Contains(got, want.wrong) || (got == "") != (want.wrong == "") {
			t.Errorf("%q, want %q", got, want.wrong)
		}
		if got := inOneLine(p.Hints); !strings.Contains(got, want.hint) || (got == "") != (want.hint == "") {
			t.Errorf("the hint is %q, want %q", got, want.hint)
		}
	}
	// The English page has another order since, and whoever notes the page as it was would exchange its anchors.
	files := fstest.MapFS{"a.md": {Data: []byte("# A\n\n## One\n\n## Two")}, "b.md": {Data: []byte("# B")}, "pl/a.md": {Data: []byte("# Ą\n\n## Raz\n\n## Dwa")}}
	noted(t, files)
	files["a.md"] = &fstest.MapFile{Data: []byte("# A\n\n## Two\n\n## One")}
	if p, err := look(files, twoPages, polish(t), []string{"a.md"}); err != nil || !strings.Contains(inOneLine(p.Hints), "in another order now") {
		t.Errorf("%v, %+v", err, p)
	}
}

func inOneLine(mistakes []*Mistake) string {
	var all []string
	for _, m := range mistakes {
		all = append(all, m.Error())
	}
	return strings.Join(all, "; ")
}

// Pages that nobody has embedded are in no program, and nothing else says so: the line for them in docs/files.go comes with the first
// language.
func TestEveryTranslationIsInTheProgram(t *testing.T) {
	for _, pattern := range []string{"*/*.md", "*/" + NotesFile} {
		there, err := fs.Glob(os.DirFS("../../docs"), pattern)
		if err != nil {
			t.Fatal(err)
		}
		if embedded, err := fs.Glob(Files, pattern); err != nil || !slices.Equal(embedded, there) {
			t.Errorf("docs/files.go embeds %d of %d files %s, %v", len(embedded), len(there), pattern, err)
		}
	}
}

func TestWhatALanguageHas(t *testing.T) {
	files := fstest.MapFS{"a.md": {Data: []byte("# A")}, "b.md": {Data: []byte("# B")}, "images/x.png": {}}
	if tags, err := Languages(files); err != nil || len(tags) > 0 {
		t.Errorf("%v, %v", tags, err)
	}
	p, err := look(files, twoPages, polish(t), nil) // no directory at all
	if err != nil || !slices.Equal(p.Missing, []string{"a.md", "b.md"}) || len(p.Wrong) > 0 {
		t.Errorf("%+v, %v", p, err)
	}
	files["pl/gone.md"] = &fstest.MapFile{Data: []byte("# G")}
	files["pl/b.md"], files["pl/releasing.md"] = &fstest.MapFile{Data: []byte("# Be")}, &fstest.MapFile{Data: []byte("# X")}
	files["pl/"+NotesFile] = &fstest.MapFile{Data: []byte(`{"gone.md": {"english": "x", "anchors": "gone"}, "long-gone.md": {"english": "x", "anchors": "x"}}`)}
	if tags, err := Languages(files); err != nil || !slices.Equal(tags, []string{"pl"}) {
		t.Errorf("%v, %v", tags, err)
	}
	p, err = look(files, twoPages, polish(t), nil)
	if err != nil || !slices.Equal(p.Missing, []string{"a.md"}) || !slices.Equal(p.Unnoted, []string{"b.md"}) || !slices.Equal(p.Gone, []string{"gone.md"}) || !strings.Contains(string(p.Notes), `"gone.md"`) || strings.Contains(string(p.Notes), "long") ||
		len(p.Wrong) != 1 || !strings.Contains(p.Wrong[0].Error(), "pl/releasing.md: the documentation has no English page") {
		t.Errorf("%+v, %v", p, err)
	}
	if page, err := inPolish(t, files); err != nil || !page.Page("b").Behind {
		t.Errorf("nobody has noted what the page was made from, and it does not say so: %v", err)
	}
}

// git itself says which ID a file has.
func TestTheIDIsThatOfGit(t *testing.T) {
	if got := gitID([]byte("hello\n")); got != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Error(got)
	}
}

// The pages of each language that the program has. One that is behind is no mistake: whoever changes an English page need not wait for
// the translators.
func TestTheTranslationsAreRight(t *testing.T) {
	tags, err := Languages(Files)
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range tags {
		language, err := texts.Open(os.DirFS("../web/texts"), tag)
		if err != nil {
			t.Errorf("docs/%s: the panel does not have this language: %v", tag, err)
			continue
		}
		p, err := Look(Files, language, nil)
		if err != nil {
			t.Errorf("%s: %v", tag, err)
			continue
		}
		for _, wrong := range p.Wrong {
			t.Error(wrong)
		}
		if len(p.Unnoted) > 0 {
			t.Errorf("%s: run make translated-docs TAG=%s DONE=\"PAGES\" for %q", tag, tag, p.Unnoted)
		}
		if notes := map[string]note{}; json.Unmarshal(p.Notes, &notes) != nil || len(notes) != p.Pages-len(p.Missing)+len(p.Gone) {
			t.Errorf("%s: %s does not fit the pages that are there", tag, NotesFile)
		}
	}
}

// The panel keeps what is English once for all languages, and the rest compressed.
func TestPagesTakeLittleRoom(t *testing.T) {
	link := func(name string) string { return "/docs/" + name }
	english, err := New(link)
	if err != nil {
		t.Fatal(err)
	}
	languages, err := Languages(Files)
	if err != nil || len(languages) == 0 {
		t.Fatal(languages, err)
	}
	choices, err := texts.Choices()
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range choices[1:] {
		language, err := choice.Ready()
		if err != nil {
			t.Fatal(err)
		}
		whole, err := In(Files, language, link)
		if err != nil {
			t.Fatal(err)
		}
		packed, err := In(Files, language, link)
		if err != nil {
			t.Fatal(err)
		}
		packed.ShareWith(english)
		if err := errors.Join(packed.Pack(), packed.Pack()); err != nil {
			t.Fatal(err)
		}
		for i, chapter := range packed.Chapters {
			for j, page := range chapter.Pages {
				want := whole.Chapters[i].Pages[j]
				if html, err := page.Text(); html != want.HTML || err != nil || packed.Page(page.Name) != page || page.Title != want.Title || page.Link != want.Link || page.Language != want.Language {
					t.Errorf("%s in %s is another page: %v", page.Link, choice.Tag, err)
				}
				if isEnglish := page.Language == "en"; isEnglish != (page == english.Page(page.Name)) || isEnglish == (page.HTML == "") {
					t.Errorf("%s in %s: shared %v, and %d bytes of HTML", page.Link, choice.Tag, page == english.Page(page.Name), len(page.HTML))
				}
			}
		}
	}
}

// Only what is the very same page in both is had once.
func TestPagesThatAreNotShared(t *testing.T) {
	docsOf := func(page Page) (*Docs, *Page) {
		page.Name, page.file, page.Link = "a", "a.md", "/docs/a"
		return &Docs{Chapters: []Chapter{{Pages: []*Page{&page}}}, files: map[string]*Page{"a.md": &page}}, &page
	}
	english, shared := docsOf(Page{HTML: "x", Language: "en"})
	for name, tt := range map[string]struct {
		page Page
		want bool
	}{
		"the same":            {Page{HTML: "x", Language: "en"}, true},
		"a translation":       {Page{HTML: "x", Language: "pl"}, false},
		"other links":         {Page{HTML: "y", Language: "en"}, false},
		"anchors for a while": {Page{HTML: "x", Language: "en", Added: []string{"new"}}, false},
	} {
		d, own := docsOf(tt.page)
		d.ShareWith(english)
		want := own
		if tt.want {
			want = shared
		}
		if d.Page("a") != d.Chapters[0].Pages[0] || d.Chapters[0].Pages[0] != want {
			t.Errorf("%s: shared %v", name, d.Chapters[0].Pages[0] == shared)
		}
	}
}

func TestADamagedPageIsAnError(t *testing.T) {
	page := &Page{HTML: "<p>" + template.HTML(strings.Repeat("x y z ", 100)) + "</p>", Language: "pl"}
	if err := (&Docs{files: map[string]*Page{"a.md": page}}).Pack(); err != nil {
		t.Fatal(err)
	}
	page.packed = page.packed[:len(page.packed)-3]
	if html, err := page.Text(); err == nil {
		t.Errorf("half a page: %s", html)
	}
}
