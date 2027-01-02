package texts

import (
	"cmp"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The agent speaks English: for its log, for root, for the report and for mails. agent.json has its sentences as it says them, with
// names for the values. FromAgent finds the one that a message is, and writes its translation. What is not found is shown in the
// words of the agent, as OnlyEnglish does, and so is all of it on an English page.
//
// A message has to be a sentence from its first to its last sign. So no part of it can get lost, and words that somebody else has
// chosen stay a value of the sentence that the agent has said. If several fit, the one with the most words of its own is meant.

// agentFile begins the key of each of these sentences.
const agentFile = "agent."

// mostFromAgent is how long a message can be that is looked for. Those of the agent are shorter, and a site can have chosen a part.
const mostFromAgent = 4000

// mostSentences is how many sentences a message can have, and mostWithin how many messages can be in each other.
const (
	mostSentences = 20
	mostWithin    = 4
)

// FromAgent is a message of the agent: one sentence of agent.json, or several with a space between them or each on a line of its own, as
// the agent puts some together. If one of them is not found, all of it is English: nobody would see which part of the message that was.
//
// A page that shows a message as a sentence makes its first letter large and a full stop at its end, and the translation gets both as
// well. Without them it has neither, because it stands within a sentence or in a list.
func FromAgent(message string) Text {
	if message == "" {
		return verbatim("") // as OnlyEnglish
	}
	return fromAgent{words: message}
}

type fromAgent struct {
	words  string
	within int  // how many other messages it is in
	begins bool // it is a whole sentence
	first  bool // it is at the beginning of one, so the page would have made its first letter large
}

func (fromAgent) String() string { return unwritten("words of the agent") }
func (fromAgent) text()          {}

func (a fromAgent) write(w *writer) error {
	try := &writer{language: w.language, html: w.html, question: w.question}
	for i, one := range w.language.hears(a) {
		if one.line {
			try.words("\n")
		} else if i > 0 {
			try.words(w.language.between[sentences])
		}
		if try.heard(one) != nil {
			try.Reset()
			break
		}
	}
	if try.Len() == 0 {
		return w.text(onlyEnglish(a.words))
	}
	w.WriteString(try.String())
	return nil
}

// sentence is one of agent.json, in one of its forms and without the full stop at its end.
type sentence struct {
	key, form string
	parts     []part
	fixed     int  // how many letters of it are no value
	small     bool // it begins with a small letter
}

// heard is a sentence that the agent has said.
type heard struct {
	*sentence
	pairs       []any
	line        bool // it begins another line
	large, stop bool // it has a large letter at its beginning, a full stop at its end
}

// agentSentences are all of them by their first word, and by "" those that begin with a value or with only a part of a word. In each
// list, those with the most words of their own come first.
type agentSentences map[string][]*sentence

// of returns the sentences that a message can be, as its first word is one of theirs or a value, in the order of the lists.
func (all agentSentences) of(message string) iter.Seq[*sentence] {
	first, _, _ := strings.Cut(message, " ")
	return func(yield func(*sentence) bool) {
		some, others := all[first], all[""]
		for len(some)+len(others) > 0 {
			from := &some
			if len(some) == 0 || len(others) > 0 && moreWords(others[0], some[0]) < 0 {
				from = &others
			}
			if !yield((*from)[0]) {
				return
			}
			*from = (*from)[1:]
		}
	}
}

// moreWords sorts the sentence with more words of its own before the other one.
func moreWords(a, b *sentence) int {
	return cmp.Or(b.fixed-a.fixed, strings.Compare(a.key, b.key), strings.Compare(a.form, b.form))
}

// readAgent takes the English sentences of the agent apart.
func (l *Language) readAgent() error {
	l.agent = agentSentences{}
	var wrong []error
	for key, e := range l.entries {
		if !strings.HasPrefix(key, agentFile) {
			continue
		}
		for form, parts := range e.forms {
			s, err := newSentence(parts)
			if err != nil {
				wrong = append(wrong, fmt.Errorf("%s: %s %w", l.Tag, key, err))
				continue
			}
			s.key, s.form = key, form
			first := ""
			if s.parts[0].kind == words {
				if word, _, whole := strings.Cut(s.parts[0].text, " "); whole || len(s.parts) == 1 {
					first = word
				}
			}
			l.agent[first] = append(l.agent[first], s)
		}
	}
	for _, some := range l.agent {
		slices.SortFunc(some, moreWords)
	}
	return errors.Join(wrong...)
}

func newSentence(parts []part) (*sentence, error) {
	s := &sentence{parts: endAs(parts, false)}
	for i, p := range s.parts {
		switch {
		case p.kind != words && p.kind != value:
			return nil, errors.New("is a message of the agent, which has no bold text, code or link")
		case p.kind == value && i > 0 && s.parts[i-1].kind == value:
			return nil, errors.New("has two values with nothing between them, so nobody can tell where the first one ends")
		case p.kind == words:
			s.fixed += len(p.text)
		}
	}
	if s.fixed == 0 {
		return nil, errors.New("has no words of its own, so it would be any message")
	}
	if s.parts[0].kind == words {
		s.parts[0].text, s.small = withFirst(s.parts[0].text, unicode.ToLower)
	}
	return s, nil
}

// withFirst changes the first letter of words. same is false if it was another one before.
func withFirst(words string, change func(rune) rune) (changed string, same bool) {
	first, size := utf8.DecodeRuneInString(words)
	if size == 0 {
		return words, true
	}
	changed = string(change(first)) + words[size:]
	return changed, changed == words
}

// endAs returns a copy of a text with a full stop at its end, or without one.
func endAs(parts []part, stop bool) []part {
	parts = slices.Clone(parts)
	if last := &parts[len(parts)-1]; last.kind == words {
		if last.text = strings.TrimSuffix(last.text, "."); last.text == "" {
			parts = parts[:len(parts)-1]
		}
	}
	if stop {
		parts = append(parts, part{kind: words, text: "."})
	}
	return parts
}

// hears returns the sentences of a message, or nil if it is none that the language has. What follows a sentence that ends with a cause
// belongs to that cause and stays English with it: nobody can tell where the words of another program end, and a site can have chosen them.
// Only where each line of a message is known for itself is it taken apart at the lines first: then the agent has made them.
func (l *Language) hears(a fromAgent) (all []heard) {
	if l.Tag == source || len(a.words) > mostFromAgent || a.within > mostWithin {
		return nil
	}
	if strings.Contains(a.words, "\n") {
		for line := range strings.SplitSeq(a.words, "\n") {
			found := l.hearsLine(fromAgent{line, a.within, a.begins || len(all) > 0, a.first && len(all) == 0})
			if found == nil {
				all = nil
				break
			}
			found[0].line = len(all) > 0
			all = append(all, found...)
		}
	}
	if all == nil {
		all = l.hearsLine(a)
	}
	return all
}

// hearsLine returns the sentences of one line, or of a message whose cause has several.
func (l *Language) hearsLine(a fromAgent) (all []heard) {
	if one, ok := l.hear(a); ok {
		return []heard{one}
	}
	if strings.Count(a.words, ". ") > mostSentences {
		return nil
	}
next:
	for rest := a.words; rest != ""; {
		for end := len(rest); end > 0; end = strings.LastIndex(rest[:end-1], ". ") + 1 { // the longest one first
			if one, ok := l.hear(fromAgent{rest[:end], a.within, a.begins || len(all) > 0, a.first && len(all) == 0}); ok {
				all, rest = append(all, one), strings.TrimPrefix(rest[end:], " ")
				continue next
			}
		}
		return nil
	}
	return all
}

// hear returns the sentence that a message is.
func (l *Language) hear(a fromAgent) (heard, bool) {
	message, stop := strings.CutSuffix(a.words, ".")
	small, isSmall := withFirst(message, unicode.ToLower)
	for s := range l.agent.of(small) {
		said := message
		if s.parts[0].kind == words {
			said = small
		}
		pairs, ok := s.fit(said, a.within)
		if !ok {
			continue
		}
		if e := l.entry(s.key); e == nil || e.language != l { // which is not translated
			return heard{}, false
		}
		large := s.small && (a.first || !isSmall)
		if !s.small { // it begins with a value or with a name such as PHP, and a translation perhaps with an article: a full stop has to tell
			large = stop || a.begins || a.first
			if s.parts[0].kind == value {
				if first, ok := pairs[1].(fromAgent); ok {
					first.first = large
					pairs[1] = first
				}
			}
		}
		return heard{sentence: s, pairs: pairs, large: large, stop: stop}, true
	}
	return heard{}, false
}

// fit returns the values if the message is this sentence. Each value ends where the next words of the sentence begin for the
// first time, and the last ones are at the end.
func (s *sentence) fit(rest string, within int) (pairs []any, ok bool) {
	first, last := s.parts[0], s.parts[len(s.parts)-1]
	if first.kind == words && !strings.HasPrefix(rest, first.text) || last.kind == words && !strings.HasSuffix(rest, last.text) { // most of them
		return nil, false
	}
	var found map[string]string
	take := func(name, text string, edge bool) bool {
		if before, twice := found[name]; twice {
			return before == text
		}
		if edge && !strings.HasPrefix(name, "reason") && name != "instance" && hasPlainWord(text) {
			return false
		}
		if found == nil {
			found = map[string]string{}
		}
		found[name] = text
		value, ok := agentValue(name, text, within)
		pairs = append(pairs, name, value)
		return ok
	}
	open, edge := "", false // the value that has begun, and whether it is the first thing in the sentence
	for i, p := range s.parts {
		if p.kind == value {
			open, edge = p.text, i == 0
			continue
		}
		at := strings.Index(rest, p.text)
		if i == len(s.parts)-1 {
			at = len(rest) - len(p.text)
		}
		if at < 0 || rest[at:at+len(p.text)] != p.text || (open == "") != (at == 0) || open != "" && !take(open, rest[:at], edge) {
			return nil, false
		}
		open, rest = "", rest[at+len(p.text):]
	}
	if open != "" && (rest == "" || !take(open, rest, true)) || open == "" && rest != "" {
		return nil, false
	}
	if n, depends := found["n"]; depends {
		rule, _ := pluralOf(source)
		size, _ := strconv.ParseUint(n, 10, 64)
		return pairs, rule.of(size) == s.form
	}
	return pairs, true
}

// agentValue makes a value of what stands in its place in a message. Its name, up to the first _, says what it is:
//
//   - reason is why something is as it is, mostly in the words of a program or of an error, so it can be anything. It is English, or
//     again a message of the agent.
//   - n is a whole number.
//   - time, size and span are as the agent writes them: "2 Jan 2027, 15:04 UTC", "1.5 GB" and "5 minutes". The first two are shown like
//     every other one of the page, and a span is again a message of the agent.
//   - command is one to copy. It begins with sudo and ends with its sentence.
//   - packages can have their versions: "nginx 1.31.0-1, curl 8.20.0-1".
//   - thing is something that can be installed, such as Redis. If it has more than one word, it is again a message of the agent.
//   - site is a domain, and server is MariaDB or PostgreSQL.
//
// All others are names, paths, addresses and the like, or several of them with commas. They have no other spaces, so words of
// a sentence that nobody knows are never taken for one, and no usual word is at an edge of a sentence, see hasPlainWord. What can have spaces stands in quotation marks as %q makes them, and keeps
// these: it can be a line to copy, and no sign in it ends them.
func agentValue(name, text string, within int) (value any, ok bool) {
	kind, _, _ := strings.Cut(name, "_")
	again := fromAgent{words: text, within: within + 1}
	switch {
	case kind == "reason":
		return again, true
	case name == "n":
		n, err := strconv.ParseUint(text, 10, 32)
		return n, err == nil && strconv.FormatUint(n, 10) == text
	case kind == "time":
		at, err := time.Parse(agentTime, text)
		return at, err == nil
	case kind == "size":
		return parseAgentSize(text)
	case kind == "span":
		return again, agentSpan.MatchString(text)
	case kind == "command":
		return text, strings.HasPrefix(text, "sudo ") && !strings.ContainsAny(text, "()") && !strings.Contains(text, ". ") && isOneLine(text)
	case kind == "packages" && agentPackages.MatchString(text):
		return text, true
	case kind == "thing" && strings.Contains(text, " "): // the bracket is the reference of a failure
		return again, isOneLine(text) && !strings.Contains(text, ". ") && !strings.Contains(text, ": ") && !strings.Contains(text, "(")
	case kind == "site" && !strings.Contains(text, "."), kind == "server" && text != "MariaDB" && text != "PostgreSQL":
		return nil, false
	case strings.HasPrefix(text, `"`):
		_, err := strconv.Unquote(text)
		return text, err == nil
	}
	return text, isOneLine(text) && !strings.Contains(strings.ReplaceAll(text, ", ", ","), " ")
}

var (
	agentSpan     = regexp.MustCompile(`^[0-9]+ (minutes?|hours?|days?)$`)
	agentPackages = regexp.MustCompile(`^[a-z0-9][a-z0-9+.:-]*( [0-9][^ ,]*)?(, [a-z0-9][a-z0-9+.:-]*( [0-9][^ ,]*)?)*$`)
	agentSizes    = []string{"B", "KB", "MB", "GB", "TB"}
)

// isOneLine reports whether words have no other space than the usual one, and no sign that nobody sees.
func isOneLine(words string) bool {
	return !strings.ContainsFunc(words, func(r rune) bool { return !unicode.IsGraphic(r) || r != ' ' && unicode.IsSpace(r) })
}

// agentSize is a size that the agent has written, in the same unit and with the same digits.
type agentSize struct {
	number float64
	unit   int
}

func (agentSize) String() string { return unwritten("a size of the agent") }
func (agentSize) text()          {}

func (s agentSize) write(w *writer) error { return w.size(Decimal(s.number, 1), s.unit) }

func parseAgentSize(text string) (Text, bool) {
	number, unit, _ := strings.Cut(text, " ")
	value, err := strconv.ParseFloat(number, 64)
	at := slices.Index(agentSizes, unit)
	return agentSize{value, at}, err == nil && at >= 0 && strconv.FormatFloat(value, 'f', 1, 64) == number
}

// hasPlainWord reports whether one of several names could be a usual word, such as "Nothing" in "Nothing was changed". Within a sentence
// its words on both sides tell a name, but at the beginning or the end nothing does, and the translation would say the opposite: that
// something called Nothing has changed. Paths, units, domains, addresses and versions have other signs than letters and hyphens, and
// MariaDB has a large letter within it. An instance of Redis is not asked for that: its name stands at an end only in "Redis cache", which
// says the same in every language.
func hasPlainWord(names string) bool {
	return slices.ContainsFunc(strings.Split(names, ", "), func(name string) bool {
		name = strings.Trim(name, `.,;:!?'"()`)
		if slices.Contains(plainNames, name) {
			return false
		}
		for i, r := range name {
			if i > 0 && unicode.IsUpper(r) || !unicode.IsLetter(r) && !strings.ContainsRune("-'’", r) {
				return false
			}
		}
		return true
	})
}

// plainNames are names of programs that the agent says and that are no usual word.
var plainNames = []string{"Redis", "nginx", "cron", "certbot"}

// agentTime is how the agent writes a time.
const agentTime = "2 Jan 2006, 15:04 UTC"

// heard writes the translation of a sentence.
func (w *writer) heard(h heard) error {
	_, parts, values, err := w.find(&keyed{h.key, h.pairs})
	if err != nil {
		return err
	}
	if parts = endAs(parts, h.stop); h.large && parts[0].kind == words {
		parts[0].text, _ = withFirst(parts[0].text, w.language.upper)
	}
	return w.parts(parts, values)
}
