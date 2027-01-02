// Package texts has what the pages of the panel say, in files: one for each page and language, such as
// en/sites_list.json. English is the source, and stands in for whatever another language lacks. A
// language is a directory, and needs nothing in the program but its rule for plurals (plurals.go).
//
// A file has names and texts, and the key of a text is the name of the file, a point and its name:
//
//	{
//	  "title": "Sites",
//	  "older": {"one": "{n} older backup", "other": "{n} older backups"},
//	  "hint": "The page [Disk space](disk) shows what **{site}** takes. Run `du -h` there."
//	}
//
// {site} is a value that whoever shows the text gives. ** is around bold text, ` around code, and
// [words](disk) is a link, to where the value disk says. There is no other mark and no HTML, and no
// text begins or ends with a space, because no sentence is put together from pieces. A sign that
// would be a mark, or begin HTML as in "mysql <file", comes in as a value.
//
// A text whose words depend on a number has a form for each category of CLDR that the language has.
// The number is always the value n, and written with a sign for the thousands. A form can do without
// {n} only if all do, or if it is for a single number, as "one" is in English. All other values, links
// and code are the same in each form and in each language. Two numbers in one sentence are two texts with
// a form each, as values of a third one.
//
// Templates show a text with {{text "sites_list.hint" "site" .Domain "disk" "/server/disk"}}. Go code
// hands on Of("sites_list.hint", "site", domain, "disk", "/server/disk"), which has no language, and
// the template writes it with {{say .Hint}}.
package texts

import (
	"bytes"
	"crypto/rand"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

//go:embed */*.json
var files embed.FS

// English is the source of all others, and what the panel says where nobody can choose a language. The tests load it as well,
// so none that is broken is released.
var English = sync.OnceValue(func() *Language {
	english, err := loadEnglish(files)
	if err != nil {
		panic(err)
	}
	return english
})

// About is what a language says about itself.
type About struct {
	Tag       string // for the attribute lang
	Name      string // as it calls itself
	Direction string // for the attribute dir: ltr or rtl
	Finished  bool   // it is offered to everybody, and has every text
}

// Choice is a language of the program. Ready reads its texts, once: with many languages, most are never used.
type Choice struct {
	About
	Ready func() (*Language, error)
}

// Choices returns all languages of the program, also those that are not finished: English first, and the others by their tags.
// The error is about those that are left out because something is wrong with them.
var Choices = sync.OnceValues(func() ([]Choice, error) { return choices(files, English()) })

// ChoicesIn is Choices for other files. The tests make languages with it.
func ChoicesIn(files fs.FS) ([]Choice, error) {
	english, err := loadEnglish(files)
	if err != nil {
		return nil, err
	}
	return choices(files, english)
}

// Text is a text that is not written in any language yet. nil is none, which is false in a template.
type Text interface {
	// String never is the text, but something that no page is sent with: see FindUnwritten.
	String() string
	text()
}

// mark tells a Text that was printed without a language from everything else that a page shows. A visitor
// of a site can write into a log that the panel shows, so nobody may know it: it is another one each time
// that the program starts, and no page with it is ever sent.
var mark = rand.Text()

func unwritten(what string) string { return "[a text without its language " + mark + " " + what + "]" }

// FindUnwritten returns the key of a Text that somebody has printed on a page without a language, or "" if there is
// none. No escaping changes the mark, so it is also found in an address.
func FindUnwritten(page []byte) string {
	_, after, found := bytes.Cut(page, []byte(mark))
	if !found {
		return ""
	}
	if key := key.Find(after[:min(len(after), 100)]); key != nil {
		return string(key)
	}
	return "without a key"
}

// key is that of a text, after a space as it is or in an address.
var key = regexp.MustCompile(`[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*`)

type keyed struct {
	key   string
	pairs []any
}

type verbatim string

type onlyEnglish string

// Of returns the text with a key. The pairs are the names of its values and the values. The key and the
// names are always written out, so that a test can compare them with the files, and it also looks at the
// types of the values. There are
//
//   - strings and whole numbers, also with a type of their own, and what has a String, such as a domain,
//   - a time.Time, which is written with the minute, a Day, and Lately,
//   - another Text, such as a Size or a Percent,
//   - a list of all of these, which becomes "a, b and c".
//
// Everything else is an error, because it would come out as Go writes it: a time.Duration, a fraction,
// true, nil. So is an error: say what is wrong with a text, or show the message with Verbatim if it is
// from the agent and meant for the owner.
//
// A string or a list that is empty leaves its place empty. It can come from outside, and that must not
// cost the page: where it can be empty, choose another text for that. The address of a link is refused if
// it leads nowhere, so it is written out or made of a number or a name that was checked, and never what
// somebody else has chosen.
func Of(key string, pairs ...any) Text { return &keyed{key, pairs} }

// Verbatim is for what no file has, as it is the same in every language: a name, a version, an address.
func Verbatim(words string) Text { return verbatim(words) }

// OnlyEnglish is Verbatim for words that are English in every language, such as those of another program. A page in
// another language tells that to screen readers and to whatever translates pages. For a message of the agent there is FromAgent.
func OnlyEnglish(words string) Text {
	if words == "" {
		return verbatim("") // which is as good as none, see Sentences
	}
	return onlyEnglish(words)
}

// Sentences has texts one after the other, each of them a sentence or more. It is for what only some of the time has to
// be said as well, such as what helps, and never for pieces of a sentence. What is nil or empty is left out.
func Sentences(all ...Text) Text { return join(sentences, all) }

// Lines is Sentences with each text on a line of its own.
func Lines(all ...Text) Text { return join(lines, all) }

// Point is Sentences for one point of a list within Lines, such as the question before a code: "- Stays: its settings." Its
// title is the bold one with which its text in the file begins, and no colon in a value makes one, see title.
func Point(all ...Text) Text { return point{Sentences(all...)} }

type point struct{ of Text }

func (point) String() string { return unwritten("a point of a list") }
func (point) text()          {}

func (p point) write(w *writer) error {
	w.words("- ")
	return w.text(p.of)
}

// Else is a text, or another one if the first cannot be written, such as the title of a job that another version has stored.
func Else(text, other Text) Text { return either{text, other} }

type either struct{ first, second Text }

func (either) String() string { return unwritten("one of two texts") }
func (either) text()          {}

func (e either) write(w *writer) error {
	try := &writer{language: w.language, html: w.html, question: w.question, title: w.title}
	if try.text(e.first) != nil {
		return w.text(e.second)
	}
	w.title = false
	w.WriteString(try.String())
	return nil
}

// List has names, as "a, b and c".
func List(names []string) Text { return item{names} }

// Commas has texts as "a, b, c", for a sentence that goes on with how many others there are. Semicolons is for those that
// have commas.
func Commas(all []Text) Text { return orNothing(join(comma, all)) }

// Semicolons has texts as "a; b".
func Semicolons(all []Text) Text { return orNothing(join(semicolon, all)) }

// orNothing is for a list that is a value: one that is empty, because it can come from outside, leaves its place empty.
func orNothing(list Text) Text {
	if list == nil {
		return verbatim("")
	}
	return list
}

// separator is what stands between several texts. What it looks like is in language.json.
type separator int

const (
	sentences separator = iota
	lines
	comma
	semicolon
)

func join(between separator, all []Text) Text {
	some := make([]Text, 0, len(all))
	for _, one := range all {
		if one != nil && one != verbatim("") {
			some = append(some, one)
		}
	}
	switch len(some) {
	case 0:
		return nil
	case 1:
		return some[0]
	}
	return &joined{between, some}
}

// joined are several texts.
type joined struct {
	between separator
	parts   []Text
}

func (j *joined) String() string { return unwritten("several texts") }
func (j *joined) text()          {}

func (k *keyed) String() string   { return unwritten(k.key) }
func (v verbatim) String() string { return unwritten("words as they are") }
func (k *keyed) text()            {}
func (v verbatim) text()          {}

func (o onlyEnglish) String() string { return unwritten("words in English") }
func (o onlyEnglish) text()          {}

// Day is a value for a text that shows only the date of a time, in UTC. A time.Time is written with
// the minute, and a browser shows it in its own time zone.
type Day time.Time

// Exact is a time.Time with the seconds, which tell two of the same minute apart.
type Exact time.Time

// Lately is a time.Time without the year and the zone, for a list of times of the last days that has to be short because
// a mail has it. The text says that they are in UTC.
type Lately time.Time

// InEnglish writes a text, or a string, for what stays English, such as the status report and the mails,
// and for sentences of the program that are not in the files. One that cannot be written,
// because it has other values than it takes, must not take the rest of a report with it: it says so in
// its place, and the log says why. In a test it panics.
func InEnglish(shown any) string { return inEnglish(English(), shown, testing.Testing()) }

func inEnglish(english *Language, shown any, test bool) string {
	if several, ok := shown.(*joined); ok && several != nil { // one that is missing takes no other with it
		words := make([]string, len(several.parts))
		for i, one := range several.parts {
			words[i] = inEnglish(english, one, test)
		}
		return strings.Join(words, english.between[several.between])
	}
	words, err := english.Plain(shown)
	if err == nil {
		return words
	}
	if test {
		panic(err)
	}
	slog.Error("a text of the panel cannot be written", "error", err)
	what := "A text"
	if k, ok := shown.(*keyed); ok && k != nil {
		what = "The text " + k.key
	}
	return "(" + what + " is missing here. That is a mistake in the panel.)"
}

// Language writes texts.
type Language struct {
	About
	entries                 map[string]*entry
	packed                  *packed // nil if entries has all texts
	lacks                   []string
	notes                   map[string]string // of notesFile
	gone, outdated, unnoted []string
	aside                   map[string]*entry // translations that no page shows, see Words
	between                 map[separator]string
	agent                   agentSentences // those of agent.json in English, the same for all languages
}

// Lacks returns the keys of the texts that are English because the language does not have them.
func (l *Language) Lacks() []string { return l.lacks }

// Percent is how much of the texts is there in the language. It is only 100 if nothing is English.
func (l *Language) Percent() int {
	all := len(l.keys())
	return (all - len(l.lacks) - len(l.outdated) - len(l.unnoted)) * 100 / all
}

// HTML writes a Text, or a string that is the same in every language. Whatever the values are, they
// are escaped and their marks count as nothing. HTML that a template has made passes.
func (l *Language) HTML(shown any) (template.HTML, error) {
	if made, ok := shown.(template.HTML); ok {
		return made, nil
	}
	words, err := l.write(shown, true)
	return template.HTML(words), err
}

// Text is HTML(Of(key, pairs...)), for the templates.
func (l *Language) Text(key string, pairs ...any) (template.HTML, error) {
	return l.HTML(Of(key, pairs...))
}

// Now is the language in which something is being written, for templates that all languages have together.
type Now func() *Language

// HTML is that of the language.
func (now Now) HTML(shown any) (template.HTML, error) { return now().HTML(shown) }

// Text is that of the language.
func (now Now) Text(key string, pairs ...any) (template.HTML, error) {
	return now().Text(key, pairs...)
}

// Plain is HTML without marks and without escaping, for the title of a page and for a mail.
func (l *Language) Plain(shown any) (string, error) { return l.write(shown, false) }

// Comma is what stands between the things of a list, for a template that makes a link of each.
func (l *Language) Comma() string { return l.between[comma] }

// Time writes a time as the pages do.
func (l *Language) Time(t time.Time) (string, error) { return l.date("language.time", t, "15:04") }

// Names returns the names of the values that each text takes, by its key.
func (l *Language) Names() map[string][]string {
	names := map[string][]string{}
	for _, key := range l.keys() {
		names[key] = l.entry(key).names
	}
	return names
}

func (l *Language) write(shown any, html bool) (string, error) {
	w := &writer{language: l, html: html}
	switch shown := shown.(type) {
	case Text:
		err := w.text(shown)
		return w.String(), err
	case string:
		err := w.apart("", shown)
		return w.String(), err
	}
	return "", fmt.Errorf("texts: a %T is no text", shown)
}

func (l *Language) date(key string, t time.Time, clock string) (string, error) {
	t = t.UTC()
	months, err := l.Plain(Of("language.months"))
	if err != nil {
		return "", err
	}
	pairs := []any{"day", t.Day(), "month", strings.Split(months, " ")[t.Month()-1]}
	if key != "language.lately" {
		pairs = append(pairs, "year", t.Year())
	}
	if key != "language.day" {
		pairs = append(pairs, "clock", t.Format(clock))
	}
	return l.Plain(Of(key, pairs...))
}

// writer makes one text.
type writer struct {
	strings.Builder
	language *Language
	html     bool // escaped
	question bool // no value can begin a line, and bold text, code and links are words only, see Question
	title    bool // the next text begins a point, so its title is bold in a question
}

// tag writes a tag of a question.
func (w *writer) tag(tag string) {
	if w.html {
		w.WriteString(tag)
	}
}

// words writes what is no tag, whoever it is from: all of it is text. In a question it is one line.
func (w *writer) words(words string) {
	if words = asText(words); w.question {
		words = inOneLine.Replace(words)
	}
	if w.html {
		words = template.HTMLEscapeString(words)
	}
	w.WriteString(words)
}

func (w *writer) text(t Text) error {
	titled := w.title
	switch t.(type) {
	case *joined, either: // the first of its texts begins the point
	default:
		w.title = false
	}
	switch t := t.(type) {
	case said:
		return w.said(t, titled)
	case verbatim:
		return w.apart("", string(t))
	case onlyEnglish:
		begin, end := w.marks(source)
		w.WriteString(begin)
		w.words(string(t))
		w.WriteString(end)
		return nil
	case commas:
		for i, one := range t {
			if i > 0 {
				w.words(w.language.between[comma])
			}
			if err := w.text(one); err != nil {
				return err
			}
		}
		return nil
	case *joined:
		for i, one := range t.parts {
			if i > 0 {
				w.words(w.language.between[t.between])
			}
			if err := w.text(one); err != nil {
				return err
			}
		}
		return nil
	case item:
		return w.apart("", t.value)
	case maker:
		return t.write(w)
	case *keyed:
		if t != nil {
			return w.keyed(t, titled)
		}
	}
	return fmt.Errorf("texts: a %T is no text", t)
}

func (w *writer) keyed(k *keyed, titled bool) error {
	e, parts, values, err := w.find(k)
	if err != nil {
		return err
	}
	// What a translation lacks is English, with all that is in it.
	defer func(l *Language) { w.language = l }(w.language)
	begin, end := w.marks(e.language.Tag)
	w.language = e.language
	w.WriteString(begin)
	if _, is := title(parts); is && titled {
		w.tag("<strong>")
		err = w.parts(parts[:1], values)
		w.tag("</strong>")
		parts = parts[1:]
	}
	if err = errors.Join(err, w.parts(parts, values)); err != nil {
		return fmt.Errorf("texts: %s: %w", k.key, err)
	}
	w.WriteString(end)
	return nil
}

// find returns the text with a key, in the form for its number.
func (w *writer) find(k *keyed) (e *entry, parts []part, values map[string]any, err error) {
	if e = w.language.entry(k.key); e == nil {
		return nil, nil, nil, fmt.Errorf("texts: there is no text %q", k.key)
	}
	if values, err = e.values(k.pairs); err != nil {
		return nil, nil, nil, fmt.Errorf("texts: %s: %w", k.key, err)
	}
	form := ""
	if e.plural != nil {
		_, size, _ := integer(values["n"]) // values has looked at it
		form = e.plural.of(size)
	}
	parts, ok := e.forms[form]
	if !ok {
		return nil, nil, nil, fmt.Errorf("texts: %s has no form %s", k.key, form)
	}
	return e, parts, values, nil
}

// values returns the values by their names. There have to be exactly those that the text takes.
func (e *entry) values(pairs []any) (map[string]any, error) {
	values := map[string]any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		name, _ := pairs[i].(string)
		values[name] = pairs[i+1]
	}
	for _, name := range e.names {
		if _, ok := values[name]; !ok {
			return nil, fmt.Errorf("it lacks the value %s", name)
		}
	}
	if len(pairs) != 2*len(e.names) {
		return nil, fmt.Errorf("it takes the values %q and got %d", e.names, len(pairs)/2)
	}
	if n, ok := values["n"]; ok {
		if _, _, whole := integer(n); !whole {
			return nil, fmt.Errorf("its value n is a %T and no whole number", n)
		}
	}
	return values, nil
}

func (w *writer) parts(parts []part, values map[string]any) error {
	for _, p := range parts {
		switch p.kind {
		case words:
			w.words(p.text)
			continue
		case value:
			if err := w.apart(p.text, values[p.text]); err != nil {
				return err
			}
			continue
		}
		begin, end := p.kind.tags()
		if p.kind == link {
			target, err := linkTarget(values[p.text])
			if err != nil {
				return fmt.Errorf("the link %s: %w", p.text, err)
			}
			begin = `<a href="` + template.HTMLEscapeString(target) + `">`
		}
		if !w.html || w.question {
			begin, end = "", ""
		}
		w.WriteString(begin)
		if err := w.parts(p.in, values); err != nil {
			return err
		}
		w.WriteString(end)
	}
	return nil
}

// linkTarget lets no address through that a browser would run, or that only looks like one of the panel.
func linkTarget(value any) (string, error) {
	target, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("a %T is no address", value)
	}
	inPanel := strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "//") && !strings.ContainsAny(target, "\\\t\r\n")
	onTheSite := strings.HasPrefix(target, "../") // of the documentation, whose pages are files
	if !inPanel && !onTheSite && !strings.HasPrefix(target, "#") && !strings.HasPrefix(target, "https://") && !strings.HasPrefix(target, "http://") {
		return "", errors.New("this is no address for a link") // which is not for the log
	}
	return target, nil
}

// marks returns what stands around words in English within a text or a page of another language.
func (w *writer) marks(of string) (begin, end string) {
	switch {
	case of != source || w.language.Tag == source:
	case w.html:
		return `<span lang="` + source + `" dir="ltr">`, "</span>"
	case w.question: // so the direction that English has on the page is signed as well
		return englishBegins, apartEnds
	}
	return "", ""
}

// apart is value for one that stands in a sentence. Where that is written from right to left, a domain, a path or an address
// would be torn into pieces, so it has a direction of its own.
func (w *writer) apart(name string, value any) error {
	switch value.(type) {
	case Text, time.Time, Exact, Day, Lately: // which are of the language themselves
		return w.value(name, value)
	}
	begin, end := "", ""
	switch {
	case w.language.Direction != "rtl" || reflect.ValueOf(value).Kind() == reflect.Slice:
	case w.html:
		begin, end = "<bdi>", "</bdi>"
	case w.question: // which is words and no HTML, so these signs do the same: they are signed with it, and no value has one
		begin, end = "\u2068", "\u2069"
	}
	w.WriteString(begin)
	err := w.value(name, value)
	w.WriteString(end)
	return err
}

func (w *writer) value(name string, value any) error {
	switch v := value.(type) {
	case Text:
		return w.text(v)
	case time.Time:
		at, err := w.language.Time(v)
		if w.html {
			w.WriteString(`<time datetime="` + v.UTC().Format(time.RFC3339) + `">` + template.HTMLEscapeString(at) + `</time>`)
		} else {
			w.words(at)
		}
		return err
	case Exact:
		at, err := w.language.date("language.time", time.Time(v), "15:04:05")
		if w.html {
			w.WriteString(`<time datetime="` + time.Time(v).UTC().Format(time.RFC3339) + `" data-seconds>` + template.HTMLEscapeString(at) + `</time>`)
		} else {
			w.words(at)
		}
		return err
	case Day:
		day, err := w.language.date("language.day", time.Time(v), "")
		w.words(day)
		return err
	case Lately:
		at, err := w.language.date("language.lately", time.Time(v), "15:04")
		w.words(at)
		return err
	case error, time.Duration, time.Month, time.Weekday, *time.Time:
		return fmt.Errorf("the value %s is a %T", name, value)
	}
	of := reflect.ValueOf(value)
	if v, ok := value.(fmt.Stringer); ok && name != "n" && (of.Kind() != reflect.Pointer || !of.IsNil()) { // such as a domain
		w.words(v.String())
		return nil
	}
	switch {
	case of.Kind() == reflect.String:
		w.words(of.String())
		return nil
	case of.Kind() == reflect.Slice && of.Type().Elem().Kind() != reflect.Uint8: // which would be bytes
		list := make([]Text, of.Len())
		for i := range list {
			list[i] = item{of.Index(i).Interface()}
		}
		return w.list(list)
	}
	if negative, size, ok := integer(value); ok {
		if name == "n" { // others can be ports, years or the numbers of jobs
			return w.count(negative, size)
		}
		digits := strconv.FormatUint(size, 10)
		if negative {
			digits = "-" + digits
		}
		w.words(digits)
		return nil
	}
	return fmt.Errorf("the value %s is a %T", name, value)
}

func (w *writer) list(list []Text) error {
	switch len(list) {
	case 0:
		return nil
	case 1:
		return w.text(list[0])
	case 2:
		return w.text(Of("language.and", "list", list[0], "last", list[1]))
	}
	return w.text(Of("language.and", "list", commas(list[:len(list)-1]), "last", list[len(list)-1]))
}

// commas is a list without its last element.
type commas []Text

func (commas) String() string { return unwritten("a list") }
func (commas) text()          {}

// item is one of a list.
type item struct{ value any }

func (item) String() string { return unwritten("in a list") }
func (item) text()          {}

// integer returns a whole number without its sign, because plurals do not depend on that.
func integer(value any) (negative bool, size uint64, ok bool) {
	switch v := reflect.ValueOf(value); v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if n := v.Int(); n < 0 {
			return true, -uint64(n), true
		}
		return false, uint64(v.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return false, v.Uint(), true
	}
	return false, 0, false
}
