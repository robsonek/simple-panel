package texts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	source  = "en"
	ownFile = "language.json"
)

// entry is one text of a language.
type entry struct {
	language *Language         // in which it is
	forms    map[string][]part // by category, or only one with the name ""
	plural   *plural           // nil if it does not depend on a number
	names    []string          // of the values that it takes
	hash     string            // see notesFile
	raw      map[string]string // the forms as the file has them, until they are packed. English has none
}

// own are the texts that this package needs itself, and their values.
var own = map[string][]string{
	"language.months":         nil, // twelve words, as they stand in a date, or the numbers 1 to 12
	"language.day":            {"day", "month", "year"},
	"language.time":           {"clock", "day", "month", "year"},
	"language.lately":         {"clock", "day", "month"},
	"language.and":            {"last", "list"},
	"language.thousands":      nil, // the sign between them
	"language.thousands_from": nil, // the least number that has it, see thousandsFrom
	"language.decimal":        nil, // the sign before a fraction
	"language.size":           {"number", "unit"},
	"language.size_units":     nil, // for a byte and the four larger ones
	"language.size_unknown":   nil, // in place of a size
	"language.percent":        {"number"},
	"language.quoted":         {"words"},        // a name in quotation marks
	"language.name":           nil,              // as it calls itself
	"language.direction":      nil,              // "ltr", or "rtl" if it is written from right to left
	"language.finished":       nil,              // "yes" if the panel offers it to everybody, or "no"
	"language.comma":          {"list", "next"}, // between the others of a list
	"language.semicolon":      {"list", "next"},
	"language.sentences":      {"next", "sentence"}, // between two sentences
}

// Own reports whether this package uses a text itself.
func Own(key string) bool {
	_, ok := own[key]
	return ok
}

// checkOwn looks at the texts that this package needs. They change dates and numbers on every page, so
// what cannot be a date or a number is refused, and so is every mark: they are written into other texts.
func (l *Language) checkOwn() error {
	var wrong []error
	for key := range l.entries {
		if isOwn(key) && !Own(key) {
			wrong = append(wrong, fmt.Errorf("%s: nothing uses %s", l.Tag, key))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(own)) {
		if err := l.entries[key].isOwn(own[key]); err != nil {
			wrong = append(wrong, fmt.Errorf("%s: %s %w", l.Tag, key, err))
		}
	}
	if len(wrong) > 0 {
		return errors.Join(wrong...) // the rest takes for granted that all of this is there
	}
	for _, check := range []func() error{l.checkMonths, l.checkTime, l.checkSeparators, l.checkNumbers, l.checkAbout} {
		if err := check(); err != nil {
			wrong = append(wrong, fmt.Errorf("%s: %w", l.Tag, err))
		}
	}
	if len(wrong) > 0 {
		return errors.Join(wrong...)
	}
	return l.writeOwn()
}

// isOwn looks at a text that this package needs with these values.
func (e *entry) isOwn(names []string) error {
	if e == nil {
		return errors.New("is missing")
	}
	if e.plural != nil {
		return errors.New("cannot have forms for a number")
	}
	var once []string
	for _, p := range e.forms[""] {
		switch p.kind {
		case words:
		case value:
			once = append(once, p.text)
		default:
			return errors.New("cannot have bold text, code or a link")
		}
	}
	if slices.Sort(once); !slices.Equal(once, names) {
		return fmt.Errorf("needs each of the values %q once", names)
	}
	return nil
}

func (l *Language) checkMonths() error {
	all := l.own("months")
	if all == numbers {
		return nil
	}
	months := strings.Split(all, " ") // as app.js does
	for _, month := range months {
		if month == "" || strings.ContainsFunc(month, func(r rune) bool { return unicode.IsDigit(r) || unicode.IsSpace(r) }) {
			months = nil
		}
	}
	if len(months) != 12 || len(slices.Compact(slices.Sorted(slices.Values(months)))) != 12 {
		return fmt.Errorf("language.months are not twelve different words without digits and with one usual space between them, and not %s", numbers)
	}
	return nil
}

func (l *Language) checkTime() error {
	if !slices.ContainsFunc(l.entries["language.time"].forms[""], func(p part) bool { return strings.Contains(p.text, "UTC") }) {
		return errors.New("language.time does not say UTC, in place of which a browser writes its own time zone")
	}
	return nil
}

func (l *Language) checkSeparators() error {
	for between, name := range map[separator]string{comma: "comma", semicolon: "semicolon", sentences: "sentences"} {
		parts := l.entries["language."+name].forms[""]
		if first, last := parts[0], parts[len(parts)-1]; len(parts) > 3 || first.kind != value || first.text == "next" || last.kind != value {
			return fmt.Errorf("language.%s is what stands between two values, with {next} at the end", name)
		}
		if len(parts) == 3 {
			l.between[between] = parts[1].text
		}
	}
	return nil
}

func (l *Language) checkAbout() error {
	l.Name, l.Direction = l.own("name"), l.own("direction")
	if l.Direction != "ltr" && l.Direction != "rtl" {
		return fmt.Errorf("language.direction is %q, and can be ltr or rtl", l.Direction)
	}
	finished := l.own("finished")
	if finished != "yes" && finished != "no" {
		return fmt.Errorf("language.finished is %q, and can be yes or no", finished)
	}
	l.Finished = finished == "yes"
	return nil
}

// own returns a text of language.json that has no values, once checkOwn has looked at it.
func (l *Language) own(name string) string { return l.entries["language."+name].forms[""][0].text }

// writeOwn writes each text that this package needs once, as the pages do, so that one that cannot be written is
// found at the start and not on a page.
func (l *Language) writeOwn() error {
	samples := []any{[]string{"a", "b"}, []string{"a", "b", "c"}, Size(-1), Size(1), Size(3 << 30), Decimal(0.5, 2), Percent(41), Quoted("a")}
	for month := time.January; month <= time.December; month++ {
		at := time.Date(2026, month, 1, 15, 4, 0, 0, time.UTC)
		samples = append(samples, at, Day(at), Lately(at))
	}
	for _, html := range []bool{false, true} {
		w := &writer{language: l, html: html}
		if err := w.value("n", 1240518); err != nil {
			return fmt.Errorf("%s: %w", l.Tag, err)
		}
		for _, sample := range samples {
			if err := w.value("", sample); err != nil {
				return fmt.Errorf("%s: %w", l.Tag, err)
			}
		}
	}
	return nil
}

// numbers are the months of a language that writes them with their number.
const numbers = "1 2 3 4 5 6 7 8 9 10 11 12"

// Load reads all languages, by their tags. Its error names what is wrong in English, or if that is right, in
// all other languages: for each text the first thing that is wrong with it. That is a text that cannot be
// read, or one of another language that has other values, links or code than the English one, or that
// English does not have. What another language lacks is English there, but for language.json.
func Load(files fs.FS) (map[string]*Language, error) {
	english, err := loadEnglish(files)
	if err != nil {
		return nil, err
	}
	languages := map[string]*Language{source: english}
	tags, err := otherTags(files)
	if err != nil {
		return nil, err
	}
	var wrong []error
	for _, tag := range tags {
		l, err := loadOther(files, tag, english)
		wrong = append(wrong, err)
		if l != nil {
			languages[tag] = l
		}
	}
	return languages, errors.Join(wrong...)
}

// Open reads English and another language, for whoever translates. The error names everything that is wrong with it, and the language is
// nil if it cannot be read at all. What it lacks is no error.
func Open(files fs.FS, tag string) (*Language, error) {
	english, err := loadEnglish(files)
	if err != nil {
		return nil, err
	}
	return loadOther(files, tag, english)
}

func otherTags(files fs.FS) (tags []string, err error) {
	dirs, err := fs.ReadDir(files, ".")
	for _, dir := range dirs {
		if dir.Name() != source {
			tags = append(tags, dir.Name())
		}
	}
	return tags, err
}

func loadEnglish(files fs.FS) (*Language, error) {
	english, err := loadLanguage(files, source, "")
	if err == nil {
		err = errors.Join(english.checkOwn(), english.readAgent())
	}
	if err != nil {
		return nil, err
	}
	return english, nil
}

// loadOther returns a language although something is wrong with it, or nil if it cannot be read at all.
func loadOther(files fs.FS, tag string, english *Language) (*Language, error) {
	l, err := loadLanguage(files, tag, "")
	if l == nil {
		return nil, err
	}
	l.agent = english.agent
	return l, errors.Join(err, l.checkOwn(), l.follow(english))
}

// choices is Choices for these files.
func choices(files fs.FS, english *Language) ([]Choice, error) {
	all := []Choice{{english.About, func() (*Language, error) { return english, nil }}}
	tags, err := otherTags(files)
	wrong := []error{err}
	at := sync.OnceValue(english.places)
	for _, tag := range tags {
		// Only what it says about itself. All of it would take as long as English for each of them, whether somebody uses it or not.
		l, err := loadLanguage(files, tag, ownFile)
		if err == nil {
			err = l.checkOwn()
		}
		if err != nil {
			wrong = append(wrong, err)
			continue
		}
		all = append(all, Choice{l.About, sync.OnceValues(func() (*Language, error) {
			return readPacked(func() (*Language, error) { return loadOther(files, tag, english) }, english, at)
		})})
	}
	return all, errors.Join(wrong...)
}

// follow compares a language with the English one, and takes from that what is missing, what was made from another English text, and
// what says nothing about that.
func (l *Language) follow(english *Language) error {
	var wrong []error
	present := map[string]bool{} // the hashes of all English texts
	for _, e := range english.entries {
		present[e.hash] = true
	}
	for _, key := range slices.Sorted(maps.Keys(l.entries)) {
		is, want := l.entries[key], english.entries[key]
		if want == nil {
			if delete(l.entries, key); !isOwn(key) { // about which checkOwn says something
				l.gone = append(l.gone, key)
				if present[l.notes[key]] { // under another key, so only that has changed
					l.aside[key] = is
				}
			}
			continue
		}
		note := l.notes[key]
		if !isOwn(key) && note != "" && note != want.hash {
			l.aside[key] = is
			l.entries[key], l.outdated = want, append(l.outdated, key) // so it need not fit, and somebody has to look at it
			continue
		}
		if err := is.fits(want); err != nil {
			wrong = append(wrong, fmt.Errorf("%s: %s %w", l.Tag, key, err))
		}
		is.names = want.names
		if !isOwn(key) && note == "" {
			l.aside[key] = is
			l.entries[key], l.unnoted = want, append(l.unnoted, key)
		}
	}
	for key, e := range english.entries {
		if l.entries[key] == nil {
			l.entries[key] = e // which stays English in all: plurals, months, and other texts in it
			l.lacks = append(l.lacks, key)
		}
	}
	slices.Sort(l.lacks)
	return errors.Join(wrong...)
}

// title returns the words of the title with which a text begins, which is bold and ends with a colon: "**Stays:** its settings."
// Some languages have a colon of their own.
func title(text []part) (string, bool) {
	if len(text) == 0 || text[0].kind != bold {
		return "", false
	}
	words := shape(text[0].in)
	return words, strings.HasSuffix(words, ":") || strings.HasSuffix(words, "\uff1a")
}

// titledAs refuses a translation that lacks the title of the English text. A question shows its points by their titles, and finds
// the end of one by its colon, so no title has another one within.
func (e *entry) titledAs(english *entry) error {
	for _, form := range english.forms {
		if _, is := title(form); !is {
			return nil
		}
	}
	for _, form := range e.forms {
		found, is := title(form)
		if !is {
			return errors.New("lacks the title with which the English text begins: bold, with a colon at its end")
		}
		if after := form[1:]; strings.HasSuffix(found, ":") && len(after) > 0 && (after[0].kind != words || !strings.HasPrefix(after[0].text, " ")) {
			return fmt.Errorf("has no space behind the title %q", found)
		}
		if strings.ContainsAny(strings.TrimRight(found, ":\uff1a"), ":\uff1a") {
			return fmt.Errorf("has the title %q with a colon within", found)
		}
	}
	return nil
}

// fits says what a translation has that the English text has not, or the other way round.
func (e *entry) fits(english *entry) error {
	has, wants := e.content(), english.content()
	if english.plural != nil && !slices.Contains(wants, "{n}") {
		// A form can be for several numbers where the English one is for 1 alone, so it may say which it is.
		has = slices.DeleteFunc(has, func(s string) bool { return s == "{n}" })
	}
	if !slices.Equal(has, wants) {
		return fmt.Errorf("has %q, and the English text %q", has, wants)
	}
	if e.plural != nil && !slices.Contains(english.names, "n") {
		return errors.New("has forms for a number, and the English text gets none")
	}
	if err := e.titledAs(english); err != nil {
		return err
	}
	return nil
}

var (
	name = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	tag  = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
	// markup is what somebody wrote who took a text for HTML. It would be shown as it stands.
	markup = regexp.MustCompile(`<[A-Za-z/!]|&#?[A-Za-z0-9]+;`)
)

// loadLanguage reads a language, or only one of its files. It returns what can be read together with an error about the rest, or nil.
func loadLanguage(files fs.FS, dir, only string) (*Language, error) {
	if usual := UsualTag(dir); usual != dir {
		return nil, fmt.Errorf("%s: the tag for this is %s, by which a browser finds it", dir, usual)
	}
	rule, ok := pluralOf(dir)
	if !tag.MatchString(dir) || !ok {
		return nil, fmt.Errorf("%s: this is no language with a rule in plurals.go", dir)
	}
	l := &Language{About: About{Tag: dir}, entries: map[string]*entry{}, aside: map[string]*entry{}, between: map[separator]string{lines: "\n"}}
	list, err := fs.ReadDir(files, dir)
	if err != nil {
		return nil, err
	}
	var wrong []error
	if only == "" && dir != source {
		if l.notes, err = readNotes(files, dir); err != nil {
			wrong = append(wrong, err)
		}
	}
	for _, file := range list {
		if file.Name() == notesFile && dir != source || strings.HasPrefix(file.Name(), ".") {
			continue // the second is of an editor or the system, or what an interrupted "make language" has left
		}
		if only != "" && file.Name() != only {
			continue
		}
		path := dir + "/" + file.Name()
		page, isJSON := strings.CutSuffix(file.Name(), ".json")
		if !isJSON || !name.MatchString(page) {
			wrong = append(wrong, fmt.Errorf("%s: a file of texts has a name such as sites_list.json", path))
			continue
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return nil, err
		}
		texts, err := readFile(data)
		if err != nil {
			wrong = append(wrong, fmt.Errorf("%s: %w", path, err))
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(texts)) {
			e, err := newEntry(texts[key], rule)
			if err == nil && !name.MatchString(key) {
				err = errors.New("a name has only a to z, 0 to 9 and _")
			}
			if err != nil {
				wrong = append(wrong, fmt.Errorf("%s: %s: %w", path, key, err))
				continue
			}
			e.language, e.hash = l, hashOf(texts[key])
			if dir != source {
				e.raw = texts[key]
			}
			l.entries[page+"."+key] = e
		}
	}
	return l, errors.Join(wrong...)
}

// readFile returns the forms of each text by its name. A name that is there twice is an error, which
// json.Unmarshal would not see.
func readFile(data []byte) (map[string]map[string]string, error) {
	in := json.NewDecoder(bytes.NewReader(data))
	texts := map[string]map[string]string{}
	err := readObject(in, func(name string, value json.Token) error {
		if texts[name] != nil {
			return fmt.Errorf("%s is there twice", name)
		}
		forms := map[string]string{}
		texts[name] = forms
		if words, ok := value.(string); ok {
			forms[""] = words
			return nil
		}
		if value != json.Delim('{') {
			return fmt.Errorf("%s is no text", name)
		}
		return readMembers(in, func(category string, value json.Token) error {
			words, ok := value.(string)
			if _, twice := forms[category]; !ok || twice || category == "" {
				return fmt.Errorf("%s: the form %q is no text, or there twice", name, category)
			}
			forms[category] = words
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if _, err := in.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is something after the texts")
	}
	return texts, nil
}

func readObject(in *json.Decoder, member func(name string, value json.Token) error) error {
	if begin, err := in.Token(); err != nil {
		return err
	} else if begin != json.Delim('{') {
		return errors.New("this is no object")
	}
	return readMembers(in, member)
}

// readMembers reads what follows after the { of an object, up to its end.
func readMembers(in *json.Decoder, member func(name string, value json.Token) error) error {
	for in.More() {
		name, err := in.Token()
		if err != nil {
			return err
		}
		value, err := in.Token()
		if err != nil {
			return err
		}
		if err := member(fmt.Sprint(name), value); err != nil {
			return err
		}
	}
	_, err := in.Token()
	return err
}

// hidden reports whether words have a sign that nobody sees. Two of these are a part of how some languages are written, such as
// Persian, but only within a word. A value, code or bold text can be a part of that word.
func hidden(words string) bool {
	letter := func(r rune) bool { return unicode.In(r, unicode.L, unicode.M) }
	runes := []rune(words)
	for i, r := range runes {
		joins := false
		if (r == '\u200c' || r == '\u200d') && i > 0 && i < len(runes)-1 {
			before, after := runes[i-1], runes[i+1]
			joins = letter(before) && (letter(after) || strings.ContainsRune("{`*[", after)) || letter(after) && strings.ContainsRune("}`*)", before)
		}
		if !joins && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return true
		}
	}
	return false
}

func newEntry(forms map[string]string, rule plural) (*entry, error) {
	e := &entry{forms: map[string][]part{}}
	for _, category := range slices.Sorted(maps.Keys(forms)) {
		words := forms[category]
		switch {
		case words == "":
			return nil, errors.New("it is empty")
		case strings.Trim(words, " \t\r\n") != words:
			return nil, errors.New("it begins or ends with a space, so it is a piece of a sentence")
		case markup.MatchString(words):
			return nil, fmt.Errorf("%q is HTML, and a sign that is meant comes in as a value", markup.FindString(words))
		case strings.Contains(words, "  "):
			return nil, errors.New("it has two spaces, one after the other")
		case hidden(words):
			return nil, errors.New("it has a sign that nobody sees, or that turns the direction of the text")
		}
		parts, err := parse(words)
		if err != nil {
			return nil, err
		}
		e.forms[category] = parts
	}
	if parts, single := e.forms[""]; single && slices.Contains(content(parts), "{n}") {
		return nil, errors.New("it shows the number {n}, so it needs a form for each category")
	} else if !single {
		if wrong := rule.lacks(e.forms); wrong != "" {
			return nil, errors.New(wrong)
		}
		e.plural = &rule
		e.names = append(e.names, "n")
	}
	var first []string
	for i, category := range slices.Sorted(maps.Keys(e.forms)) {
		has := slices.DeleteFunc(content(e.forms[category]), func(s string) bool { return s == "{n}" })
		if i == 0 {
			first = has
		} else if !slices.Equal(first, has) {
			return nil, fmt.Errorf("its forms have different values, links or code: %q and %q", first, has)
		}
		e.names = namesIn(e.forms[category], e.names)
	}
	slices.Sort(e.names)
	return e, nil
}

// content returns what the text has that no language changes.
func (e *entry) content() []string {
	var all []string
	for _, parts := range e.forms {
		all = append(all, content(parts)...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}
