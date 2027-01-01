package texts

import (
	"errors"
	"html/template"
	"strings"
	"unicode"
)

// Question is what somebody confirms, in the words that he reads. The lines and the points of it are those that Lines and Point
// have made: a value can bring any words into one of them, and never another line, point or title.
type Question []QuestionLine

// QuestionLine is a paragraph, or a point of a list. It is written once as words and once for the page, by the same writer: what
// is shown has these words and no other ones, between tags.
type QuestionLine struct {
	Point bool
	Words string
	Shown template.HTML // escaped, with the title of a point in bold, and marks for what is English on a page of another language and for times
}

// String is the whole question, for what is hashed and signed.
func (q Question) String() string {
	lines := make([]string, len(q))
	for i, line := range q {
		lines[i] = line.Words
		if line.Point {
			lines[i] = "- " + line.Words
		}
	}
	return strings.Join(lines, "\n")
}

// Question writes a question. nil is none.
func (l *Language) Question(t Text) (Question, error) {
	if t == nil {
		return nil, nil
	}
	var all Question
	if several, ok := t.(*joined); ok && several.between == lines {
		for _, one := range several.parts {
			part, err := l.Question(one)
			if err != nil {
				return nil, err
			}
			all = append(all, part...)
		}
		return all, nil
	}
	p, isPoint := t.(point)
	if isPoint {
		t = p.of
	}
	words, shown := &writer{language: l, question: true}, &writer{language: l, question: true, html: true, title: isPoint}
	if err := errors.Join(words.text(t), shown.text(t)); err != nil || words.Len() == 0 {
		return nil, err
	}
	return Question{{isPoint, words.String(), template.HTML(shown.String())}}, nil
}

// Note writes what a question says for a field of its form, from which Said has it again.
func (l *Language) Note(t Text) (string, error) {
	w := &writer{language: l, question: true}
	err := w.text(t)
	return w.String(), err
}

// Nobody sees these signs. They are in the words of a question where the page has a tag: valueBegins for the <bdi> around a value in
// a language that is written from right to left, englishBegins for the mark of what is English on a page of another language, and
// apartEnds at the end of both. So it is signed as well what belongs to a value, and in which direction one reads. No value has one
// of them, see asText.
const (
	valueBegins   = "\u2068"
	englishBegins = "\u2066"
	apartEnds     = "\u2069"

	// NoteMarks are all of them.
	NoteMarks = valueBegins + englishBegins + apartEnds
)

// Said has the words of a Note that a question of this language has had already. If they begin with the title of one of these
// texts, that is their title again.
func Said(note string, like ...Text) Text { return said{note, like} }

type said struct {
	note string
	like []Text
}

func (said) String() string { return unwritten("words from before") }
func (said) text()          {}

// said writes them. The note comes from a form, so all of it is words, and a mark only decides what is around them.
func (w *writer) said(s said, title bool) error {
	if s.note == "" { // a question that lacks what it has said is not asked
		return errors.New("texts: there are no words from before")
	}
	for rest := s.note; rest != ""; title = false {
		words, mark := rest, ""
		if i := strings.IndexAny(rest, valueBegins+englishBegins); i == 0 {
			mark = rest[:len(valueBegins)]
			words, rest, _ = strings.Cut(rest[len(mark):], apartEnds)
		} else if i > 0 {
			words, rest = rest[:i], rest[i:]
		} else {
			rest = ""
		}
		if mark == valueBegins {
			if err := w.apart("", words); err != nil {
				return err
			}
			continue
		}
		begin, end := "", ""
		if mark == englishBegins {
			begin, end = w.marks(source)
		}
		w.WriteString(begin)
		if title {
			bold, err := w.titleAmong(s.like, words)
			if err != nil {
				return err
			}
			if bold != "" {
				w.tag("<strong>")
				w.words(bold)
				w.tag("</strong>")
			}
			words = words[len(bold):]
		}
		w.words(words)
		w.WriteString(end)
	}
	return nil
}

// titleAmong returns the title of one of these texts with which words begin, or "".
func (w *writer) titleAmong(all []Text, words string) (string, error) {
	for _, one := range all {
		k, ok := one.(*keyed)
		if !ok {
			continue
		}
		try := &writer{language: w.language, question: true}
		e, parts, values, err := try.find(k)
		if err != nil {
			return "", err
		}
		if _, is := title(parts); !is {
			continue
		}
		try.language = e.language
		if err := try.parts(parts[:1], values); err != nil {
			return "", err
		}
		if strings.HasPrefix(words, try.String()) {
			return try.String(), nil
		}
	}
	return "", nil
}

// inOneLine shows in a question where a value has begun another line.
var inOneLine = strings.NewReplacer("\n", "␊", "\t", " ")

// asText makes whatever begins another line one ordinary line end, and takes out the other control signs and those that turn
// the direction: a site or somebody else can have chosen the words.
func asText(words string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r' || r == '\v' || r == '\f' || r == 0x85 || r == 0x2028 || r == 0x2029:
			return '\n'
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			return unicode.ReplacementChar
		}
		return r
	}, strings.ReplaceAll(words, "\r\n", "\n"))
}
