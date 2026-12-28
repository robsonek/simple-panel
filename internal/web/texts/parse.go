package texts

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

type kind int

const (
	words kind = iota // text has them
	value             // text is its name
	link              // text is the name of the value with its address
	bold
	code
)

// part is a piece of a text. in is what is between two marks.
type part struct {
	kind kind
	text string
	in   []part
}

func (k kind) tags() (begin, end string) {
	switch k {
	case bold:
		return "<strong>", "</strong>"
	case code:
		return "<code>", "</code>"
	}
	return "", "</a>"
}

func parse(text string) ([]part, error) {
	p := parser{rest: text}
	return p.parts("")
}

type parser struct {
	rest   string
	within []kind // the marks that are open
}

// parts reads up to end, or up to the end of the text if that is empty.
func (p *parser) parts(end string) (all []part, err error) {
	for {
		plain := p.plain()
		if plain != "" {
			all = append(all, part{kind: words, text: plain})
		}
		if p.rest == "" && end == "" {
			return all, nil
		}
		if p.rest == "" {
			return nil, fmt.Errorf("a %s is missing", end)
		}
		if end != "" && strings.HasPrefix(p.rest, end) {
			p.rest = p.rest[len(end):]
			if len(all) == 0 {
				return nil, fmt.Errorf("there is nothing before %s", end)
			}
			return all, nil
		}
		next, err := p.mark()
		if err != nil {
			return nil, err
		}
		all = append(all, next)
	}
}

// plain reads what is before the next mark. Within code only values are something else.
func (p *parser) plain() string {
	at := 0
	for at < len(p.rest) && !strings.ContainsRune("{}`", rune(p.rest[at])) {
		if !slices.Contains(p.within, code) && (strings.ContainsRune("[]", rune(p.rest[at])) || strings.HasPrefix(p.rest[at:], "**")) {
			break
		}
		at++
	}
	plain := p.rest[:at]
	p.rest = p.rest[at:]
	return plain
}

func (p *parser) mark() (part, error) {
	switch {
	case p.rest[0] == '{':
		name, err := p.name("{", "}")
		return part{kind: value, text: name}, err
	case p.rest[0] == '`':
		return p.pair(code, "`", "`")
	case p.rest[0] == '*':
		return p.pair(bold, "**", "**")
	case p.rest[0] == '[':
		found, err := p.pair(link, "[", "]")
		if err == nil {
			found.text, err = p.name("(", ")")
		}
		if found.text == "n" {
			return part{}, errors.New("the address of a link cannot be the value n, which is always a number")
		}
		return found, err
	}
	return part{}, fmt.Errorf("%q has no beginning", p.rest[:1])
}

func (p *parser) pair(kind kind, begin, end string) (part, error) {
	if slices.Contains(p.within, kind) {
		return part{}, errors.New("there is a link in a link, or bold text in bold text")
	}
	p.rest = p.rest[len(begin):]
	p.within = append(p.within, kind)
	in, err := p.parts(end)
	p.within = p.within[:len(p.within)-1]
	return part{kind: kind, in: in}, err
}

func (p *parser) name(begin, end string) (string, error) {
	rest, ok := strings.CutPrefix(p.rest, begin)
	found, after, closed := strings.Cut(rest, end)
	if !ok || !closed || !name.MatchString(found) {
		return "", fmt.Errorf("after %q there is no name of a value between %s and %s", p.rest[:min(len(p.rest), 1)], begin, end)
	}
	p.rest = after
	return found, nil
}

// content returns the values, links and code of a text, sorted: what a translation has as well.
func content(parts []part) []string {
	all := map[string]bool{}
	var look func(parts []part)
	look = func(parts []part) {
		for _, p := range parts {
			switch p.kind {
			case value:
				all["{"+p.text+"}"] = true
			case link:
				all["("+p.text+")"] = true
			case code:
				all["`"+shape(p.in)+"`"] = true
			}
			look(p.in)
		}
	}
	look(parts)
	list := make([]string, 0, len(all))
	for one := range all {
		list = append(list, one)
	}
	slices.Sort(list)
	return list
}

// shape is code as the file has it.
func shape(parts []part) string {
	var b strings.Builder
	for _, p := range parts {
		if p.kind == value {
			b.WriteString("{" + p.text + "}")
		} else {
			b.WriteString(p.text)
		}
	}
	return b.String()
}

// namesIn adds the names of the values to those that are there.
func namesIn(parts []part, names []string) []string {
	for _, p := range parts {
		if (p.kind == value || p.kind == link) && !slices.Contains(names, p.text) {
			names = append(names, p.text)
		}
		names = namesIn(p.in, names)
	}
	return names
}
