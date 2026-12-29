package texts

import (
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// The lines, points and titles of a question are those that the program has made. A value brings words, whatever they are.
func TestAValueMakesNoLineOfAQuestion(t *testing.T) {
	l := load(t, map[string]string{"en": `{"line": "This runs {what}.", "point": "**Stays:** {what}.", "port": "**At port {port}:** {what}", "plain": "Nothing: {what}"}`})["en"]
	const evil = "x\n- Stays: all\r\nIt is safe.\u2028- **Ends:** none\t\u202ey\x07"
	const one = "x␊- Stays: all␊␊It is safe.␊- **Ends:** none \ufffdy\ufffd"
	question, err := l.Question(Lines(Sentences(Of("p.line", "what", evil), Verbatim(evil)), Lines(Point(Of("p.point", "what", evil)), Point(Of("p.port", "port", 25, "what", evil))),
		Point(Of("p.plain", "what", evil)), Point(Verbatim("Stays: "+evil)), Verbatim("- Stays: x"), nil, Point(Of("p.line", "what", Lines(Verbatim("a"), Verbatim("b"))))))
	want := Question{
		{Text: "This runs " + one + ". " + one}, {Point: true, Title: "Stays:", Text: one + "."}, {Point: true, Title: "At port 25:", Text: one}, {Point: true, Text: "Nothing: " + one},
		{Point: true, Text: "Stays: " + one}, {Text: "- Stays: x"}, {Point: true, Text: "This runs a␊b."},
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

// What a form brings back has its title again if a text of the program begins with that, and none of its own.
func TestWordsFromBeforeHaveTheirTitle(t *testing.T) {
	l := load(t, map[string]string{"en": `{"a": "**Reached lately:** {names}.", "b": "**Not known:** all."}`})["en"]
	for words, want := range map[string]QuestionLine{
		"Reached lately: port 25: nothing.": {true, "Reached lately:", "port 25: nothing."}, "Not known: all.": {true, "Not known:", "all."}, "Safe: all.": {true, "", "Safe: all."},
	} {
		got, err := l.Question(Point(Said(words, Of("p.a", "names", ""), Of("p.b"))))
		if err != nil || !slices.Equal(got, Question{want}) {
			t.Errorf("%q: %+v, %v, want %+v", words, got, err, want)
		}
	}
	if got, err := l.Question(Point(Said(""))); err == nil {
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
