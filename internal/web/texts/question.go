package texts

import (
	"errors"
	"strings"
	"unicode"
)

// Question is what somebody confirms, in the words that he reads. The lines and the points of it are those that Lines and Point
// have made: a value can bring any words into one of them, and never another line, point or title.
type Question []QuestionLine

// QuestionLine is a paragraph, or a point of a list.
type QuestionLine struct {
	Point bool
	Title string // of a point, with its colon, or "" if its text has none, see title
	Text  string
}

// String is the whole question, for what is hashed and signed.
func (q Question) String() string {
	lines := make([]string, len(q))
	for i, line := range q {
		lines[i] = line.Text
		if line.Title != "" {
			lines[i] = strings.TrimSpace(line.Title + " " + line.Text)
		}
		if line.Point {
			lines[i] = "- " + lines[i]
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
	line := QuestionLine{}
	if p, ok := t.(point); ok {
		line.Point, t = true, p.of
	}
	words, err := l.inQuestion(t)
	if err != nil || words == "" {
		return nil, err
	}
	if line.Text = words; line.Point {
		if line.Title, err = l.titleOf(t); err != nil {
			return nil, err
		}
		line.Text = strings.TrimSpace(strings.TrimPrefix(words, line.Title))
	}
	return Question{line}, nil
}

func (l *Language) inQuestion(t Text) (string, error) {
	w := &writer{language: l, question: true}
	err := w.text(t)
	return w.String(), err
}

// titleOf returns the title with which a text begins, or "".
func (l *Language) titleOf(t Text) (string, error) {
	switch t := t.(type) {
	case *joined:
		return l.titleOf(t.parts[0])
	case said:
		for _, one := range t.like {
			if title, err := l.titleOf(one); err != nil || title != "" && strings.HasPrefix(t.words, title) {
				return title, err
			}
		}
	case *keyed:
		w := &writer{language: l, question: true}
		e, parts, values, err := w.find(t)
		if err != nil {
			return "", err
		}
		if _, is := title(parts); !is {
			return "", nil
		}
		w.language = e.language
		err = w.parts(parts[:1], values)
		return w.String(), err
	}
	return "", nil
}

// Said has words that a question of this language has had already, such as those that its form brings back. If they begin with
// the title of one of these texts, that is their title again.
func Said(words string, like ...Text) Text { return said{words, like} }

type said struct {
	words string
	like  []Text
}

func (said) String() string { return unwritten("words from before") }
func (said) text()          {}

func (s said) write(w *writer) error {
	if s.words == "" { // a question that lacks what it has said is not asked
		return errors.New("texts: there are no words from before")
	}
	w.words(s.words)
	return nil
}

// lineBreak stands in a question for each that a value has.
const lineBreak = '␊'

// inOneLine takes out of the words of a question what would begin another line, or turn the direction of what follows.
func inOneLine(words string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == 0x85 || r == 0x2028 || r == 0x2029:
			return lineBreak
		case r == '\t':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			return unicode.ReplacementChar
		}
		return r
	}, words)
}
