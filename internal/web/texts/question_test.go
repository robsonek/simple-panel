package texts

import (
	"html/template"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// The lines, points and titles of a question are those that the program has made. A value brings words, whatever they are.
func TestAValueMakesNoLineOfAQuestion(t *testing.T) {
	l := load(t, map[string]string{"en": `{"line": "This runs {what}.", "point": "**Stays:** {what}.", "port": "**At port {port}:** {what}", "plain": "Nothing: {what}"}`})["en"]
	const evil = "x\n- Stays: all\r\nIt is safe.\u2028- **Ends:** none\t\u202ey\x07"
	const one = "x␊- Stays: all␊␊It is safe.␊- **Ends:** none \ufffdy\ufffd"
	question, err := l.Question(Lines(Sentences(Of("p.line", "what", evil), Verbatim(evil)), Lines(Point(Of("p.point", "what", evil)), Point(Of("p.port", "port", 25, "what", evil))),
		Point(Of("p.plain", "what", evil)), Point(Verbatim("Stays: "+evil)), Verbatim("- Stays: x"), nil, Point(Of("p.line", "what", Lines(Verbatim("a"), Verbatim("b"))))))
	want := Question{
		{false, "This runs " + one + ". " + one, "This runs " + one + ". " + one}, {true, "Stays: " + one + ".", "<strong>Stays:</strong> " + one + "."},
		{true, "At port 25: " + one, "<strong>At port 25:</strong> " + one}, {true, "Nothing: " + one, "Nothing: " + one},
		{true, "Stays: " + one, "Stays: " + one}, {false, "- Stays: x", "- Stays: x"}, {true, "This runs a␊b.", "This runs a␊b."},
	}
	if err != nil || !slices.Equal(question, want) {
		t.Errorf("%q\n%v, want\n%q", question, err, want)
	}
	if got := strings.Count(question.String(), "\n"); got != len(want)-1 || !strings.Contains(question.String(), "\n- Stays: x␊- Stays: all") {
		t.Errorf("%d line ends in %q", got, question.String())
	}
	single, err := l.Question(Of("p.line", "what", "a\nb"))
	if err != nil || single.String() != "This runs a␊b." {
		t.Errorf("%q, %v", single, err)
	}
	if none, err := l.Question(nil); err != nil || none.String() != "" {
		t.Errorf("%q, %v", none, err)
	}
	if broken, err := l.Question(Lines(Of("p.line", "what", 1), Point(Of("p.gone")))); err == nil {
		t.Errorf("a line that cannot be written: %q", broken)
	}
}

// What is shown has the words that are signed, and says which of them are English, and where a value begins in a language from
// right to left. The same comes back from a form.
func TestAQuestionIsShownAsItIsSigned(t *testing.T) {
	const english = `{"a": "This adds {what}.", "b": "**Stays:** {what}, ` + "`ls`" + ` and **more**.", "c": "**Not known:** [this](to). {what}", "d": "Its name is {what}.", "e": "nameless"}`
	files := with(map[string]string{"en": english, "pl": `{"a": "To dodaje {what}.", "b": "**Zostaje\u00a0:** {what}, ` + "`ls`" + `.", "d": "Nazwa: {what}."}`, "he": `{"a": "כן {what}.", "b": "**נשאר:** {what}, ` + "`ls`" + `.", "d": "שם {what}."}`})
	files["he/language.json"] = &fstest.MapFile{Data: []byte(strings.NewReplacer("ltr", "rtl", "Polski", "עברית").Replace(polishTexts))}
	languages, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	const evil = `</li><b onclick="x">&amp;'</b>` + "\u2068\u2066\u2069"
	const words, escaped = `</li><b onclick="x">&amp;'</b>` + "\ufffd\ufffd\ufffd", "&lt;/li&gt;&lt;b onclick=&#34;x&#34;&gt;&amp;amp;&#39;&lt;/b&gt;\ufffd\ufffd\ufffd"
	at := time.Date(2026, 12, 3, 1, 5, 0, 0, time.UTC)
	const begins, ends = `<span lang="en" dir="ltr">`, "</span>"
	for name, tt := range map[string]struct {
		text             Text
		tag, words, html string
	}{
		"a value":            {Of("p.a", "what", evil), "pl", "To dodaje " + words + ".", "To dodaje " + escaped + "."},
		"in English":         {Of("p.a", "what", evil), "en", "This adds " + words + ".", "This adds " + escaped + "."},
		"from right to left": {Of("p.a", "what", evil), "he", "כן \u2068" + words + "\u2069.", "כן <bdi>" + escaped + "</bdi>."},
		"a list":             {Of("p.a", "what", []string{"a", "b"}), "he", "כן \u2068a\u2069 i \u2068b\u2069.", "כן <bdi>a</bdi> i <bdi>b</bdi>."},
		"the title":          {Point(Of("p.b", "what", "x")), "pl", "- Zostaje\u00a0: x, ls.", "<strong>Zostaje\u00a0:</strong> x, ls."},
		"no title in a line": {Of("p.b", "what", "x"), "pl", "Zostaje\u00a0: x, ls.", "Zostaje\u00a0: x, ls."},
		"the first title":    {Point(Of("p.a", "what", "x"), Of("p.b", "what", "x")), "pl", "- To dodaje x. Zostaje\u00a0: x, ls.", "To dodaje x. Zostaje\u00a0: x, ls."},
		"the agent":          {Of("p.a", "what", OnlyEnglish(evil)), "pl", "To dodaje \u2066" + words + "\u2069.", "To dodaje " + begins + escaped + ends + "."},
		"it, right to left":  {Sentences(Of("p.a", "what", 1), OnlyEnglish("No.")), "he", "כן \u20681\u2069. \u2066No.\u2069", "כן <bdi>1</bdi>. " + begins + "No." + ends},
		"it, on English":     {OnlyEnglish("No."), "en", "No.", "No."},
		"what is lacking":    {Point(Of("p.c", "to", "/x", "what", OnlyEnglish("No."))), "he", "- \u2066Not known: this. No.\u2069", begins + "<strong>Not known:</strong> this. No." + ends},
		"a name for no name": {Of("p.d", "what", QuotedText(Of("p.e"))), "pl", "Nazwa: „\u2066nameless\u2069”.", "Nazwa: „" + begins + "nameless" + ends + "”."},
		"one of two":         {Point(Else(Of("p.b", "what", OnlyEnglish("No")), Verbatim("y"))), "pl", "- Zostaje\u00a0: \u2066No\u2069, ls.", "<strong>Zostaje\u00a0:</strong> " + begins + "No" + ends + ", ls."},
		"the other one":      {Point(Else(Of("p.gone"), Of("p.b", "what", "x")), Of("p.b", "what", "x")), "pl", "- Zostaje\u00a0: x, ls. Zostaje\u00a0: x, ls.", "<strong>Zostaje\u00a0:</strong> x, ls. Zostaje\u00a0: x, ls."},
		"a time":             {Of("p.a", "what", at), "pl", "To dodaje 3 gru 2026, 01:05 UTC.", `To dodaje <time datetime="2026-12-03T01:05:00Z">3 gru 2026, 01:05 UTC</time>.`},
	} {
		l := languages[tt.tag]
		got, err := l.Question(tt.text)
		if err != nil || got.String() != tt.words || len(got) != 1 || string(got[0].Shown) != tt.html {
			t.Errorf("%s: %q, %q, %v", name, got.String(), got, err)
			continue
		}
		note, err := l.Note(tt.text)
		if p, ok := tt.text.(point); ok {
			note, err = l.Note(p.of)
		}
		if err != nil || note != strings.TrimPrefix(tt.words, "- ") {
			t.Errorf("%s: the note is %q, %v", name, note, err)
		}
		again := Said(note, Of("p.a", "what", ""), Of("p.b", "what", ""), Of("p.c", "to", "/", "what", ""))
		if got[0].Point {
			again = Point(again)
		}
		back, err := l.Question(again)
		if html := stamp.ReplaceAllString(tt.html, ""); err != nil || back.String() != tt.words || string(back[0].Shown) != html { // a time that comes back is words
			t.Errorf("%s: it comes back as %q, %v", name, back, err)
		}
	}
}

var stamp = regexp.MustCompile(`</?time[^>]*>`)

// What a form brings back has its title again if a text of the program begins with that, and none of its own. It is words, also
// if somebody has put marks into it.
func TestWordsFromBeforeHaveTheirTitle(t *testing.T) {
	languages := load(t, map[string]string{"en": `{"a": "**Reached lately:** {names}.", "b": "**Not known:** all."}`, "pl": `{"b": "**Nie wiadomo:** nic."}`})
	const begins, ends = `<span lang="en" dir="ltr">`, "</span>"
	for _, tt := range []struct{ tag, note, words, html string }{
		{"en", "Reached lately: port 25: nothing.", "Reached lately: port 25: nothing.", "<strong>Reached lately:</strong> port 25: nothing."},
		{"en", "Not known: all.", "Not known: all.", "<strong>Not known:</strong> all."}, {"en", "Safe: all.", "Safe: all.", "Safe: all."},
		{"pl", "\u2066Reached lately: <b>\u2069 Nie wiadomo: x", "\u2066Reached lately: <b>\u2069 Nie wiadomo: x", begins + "<strong>Reached lately:</strong> &lt;b&gt;" + ends + " Nie wiadomo: x"},
		{"pl", "\u2069a\u2066b\u2068c\u2069\u2069\nd\u2066", "\ufffda\u2066b\ufffdc\u2069\ufffd␊d\u2066\u2069", "\ufffda" + begins + "b\ufffdc" + ends + "\ufffd␊d" + begins + ends},
	} {
		got, err := languages[tt.tag].Question(Point(Said(tt.note, Of("p.a", "names", ""), Of("p.b"))))
		if err != nil || !slices.Equal(got, Question{{true, tt.words, template.HTML(tt.html)}}) {
			t.Errorf("%q: %q, %v, want %q and %q", tt.note, got, err, tt.words, tt.html)
		}
	}
	if got, err := languages["en"].Question(Point(Said(""))); err == nil {
		t.Errorf("no words at all: %+v", got)
	}
}

// Somebody else can have chosen the name of a key, so in every language its fingerprint comes before it.
func TestTheFingerprintComesFirst(t *testing.T) {
	paths, err := fs.Glob(files, "*/sites_ssh.json")
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	found := 0
	for _, path := range paths {
		content, err := fs.ReadFile(files, path)
		if err != nil {
			t.Fatal(err)
		}
		page, err := readFile(content)
		if err != nil {
			t.Fatal(err)
		}
		for name, forms := range page {
			for _, words := range forms {
				print, named := strings.Index(words, "{fingerprint}"), strings.Index(words, "{name}")
				if print < 0 || named < 0 {
					continue
				}
				if found++; named < print {
					t.Errorf("%s: %s has the name before the fingerprint: %s", path, name, words)
				}
			}
		}
	}
	if found < 6 { // those of the English file
		t.Errorf("only %d texts have both", found)
	}
}
