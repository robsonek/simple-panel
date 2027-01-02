package texts

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Numbers, sizes, shares and quotation marks are written by what language.json says about them, so nothing here knows a
// language. The report, the mails and JSON have their own functions in package status.

// maker is a Text that writes itself.
type maker interface {
	Text
	write(w *writer) error
}

type (
	size struct {
		bytes int64
		bare  bool // without its unit, because the size behind it has the same one
	}
	decimal struct {
		value  float64
		digits int
	}
	count   int64
	percent int64
	quoted  struct{ name Text }
)

// Size writes a number of bytes for people, as "1.2 GB". A negative one is not known.
func Size(bytes int64) Text { return size{bytes: bytes} }

// SizeOf returns a part and the whole of it for one sentence, as "2.9" and "3.9 GB": the part has a unit only if that is
// another one.
func SizeOf(part, whole int64) (some, all Text) {
	_, partUnit := size{bytes: part}.scaled()
	_, wholeUnit := size{bytes: whole}.scaled()
	return size{part, part >= 0 && whole >= 0 && partUnit == wholeUnit}, Size(whole)
}

// Decimal writes a fraction with so many digits behind the sign.
func Decimal(value float64, digits int) Text { return decimal{value, digits} }

// Count writes a whole number with the signs for thousands, for a text whose words do not depend on it. The value n of a text
// is always written in this way.
func Count(n int64) Text { return count(n) }

// Percent writes a share, as "41%".
func Percent(n int) Text { return percent(n) }

// Quoted writes a name in quotation marks. Somebody else can have chosen it, and must not end it there and go on with words of
// his own. So only what is certainly no such mark in any language stays in the name, see plainName.
func Quoted(name string) Text { return quoted{verbatim(name)} }

// QuotedText is Quoted for a name that can be a text, such as what stands for one that is missing.
func QuotedText(name Text) Text { return quoted{name} }

func (size) String() string    { return unwritten("a size") }
func (decimal) String() string { return unwritten("a fraction") }
func (count) String() string   { return unwritten("a number") }
func (percent) String() string { return unwritten("a share") }
func (quoted) String() string  { return unwritten("a name in quotation marks") }

func (size) text()    {}
func (decimal) text() {}
func (count) text()   {}
func (percent) text() {}
func (quoted) text()  {}

// scaled returns the number in the largest unit that leaves at least 1 of it, and which unit that is.
func (s size) scaled() (number float64, unit int) {
	number = float64(s.bytes)
	for ; number >= 1024 && unit < sizeUnits-1; unit++ {
		number /= 1024
	}
	return number, unit
}

// sizeUnits is how many units of size language.size_units has: that for a byte and four larger ones.
const sizeUnits = 5

func (s size) write(w *writer) error {
	if s.bytes < 0 {
		return w.text(Of("language.size_unknown"))
	}
	scaled, unit := s.scaled()
	number := decimal{scaled, 1}
	if unit == 0 {
		number.digits = 0
	}
	if s.bare {
		return number.write(w)
	}
	return w.size(number, unit)
}

// size writes a number of one of the units.
func (w *writer) size(number Text, unit int) error {
	units, err := w.language.Plain(Of("language.size_units"))
	if err != nil {
		return err
	}
	return w.text(Of("language.size", "number", number, "unit", strings.Fields(units)[unit]))
}

func (d decimal) write(w *writer) error {
	sign, err := w.language.Plain(Of("language.decimal"))
	if err != nil {
		return err
	}
	w.words(strings.Replace(strconv.FormatFloat(d.value, 'f', d.digits, 64), ".", sign, 1))
	return nil
}

func (c count) write(w *writer) error {
	negative, size, _ := integer(int64(c))
	return w.count(negative, size)
}

func (p percent) write(w *writer) error {
	return w.text(Of("language.percent", "number", int64(p)))
}

func (q quoted) write(w *writer) error {
	if own, ok := q.name.(*keyed); ok && len(own.pairs) == 0 { // the words of a file are those of the panel
		return w.text(Of("language.quoted", "words", own))
	}
	words, err := w.language.Plain(q.name)
	if err != nil {
		return err
	}
	return w.text(Of("language.quoted", "words", plainName(words)))
}

// inName stands in a quoted name for each sign that is not allowed there. However many of them follow each other, nobody takes
// them for a quotation mark.
const inName = '·'

// mostMarks is how many combining marks a letter can have. No language needs more, and many of them cover what is above and below.
const mostMarks = 4

// plainName returns a name with nothing in it that could be read as the end of a quotation. It knows what is allowed and not what
// is forbidden, because Unicode has more signs that look like such a mark than any list: letters, digits, combining marks on a
// letter, single spaces, and the punctuation of ASCII but for the quotation marks. Some of these would be a mark if they stood
// twice, as ,, is in German or << in French, so they do not.
func plainName(name string) string {
	var plain strings.Builder
	var last rune
	marks := 0 // how many can still follow, none without a letter before
	for _, r := range strings.TrimSpace(name) {
		switch {
		case unicode.IsLetter(r) && !strangeLetter(r):
			marks = mostMarks
		case marks > 0 && unicode.IsMark(r) && !strangeMark(r):
			marks--
		case unicode.IsDigit(r):
			marks = 0
		case r == ' ' && last == ' ':
			continue // many of them would push what follows out of sight
		case r == last && strings.ContainsRune(",<>", r), !strings.ContainsRune(" !#$%&()*+,-./:;<=>?@[\\]^_{|}~", r):
			r, marks = inName, 0
		default:
			marks = 0
		}
		plain.WriteRune(r)
		last = r
	}
	return plain.String()
}

// strangeLetter finds those that Unicode calls letters and that nobody sees, or that look like a quotation mark.
func strangeLetter(r rune) bool {
	switch {
	case unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r): // such as the Hangul fillers, which are blank
		return true
	case unicode.Is(unicode.Lm, r): // most are small signs such as U+02BA, but words of some languages have these
		return !strings.ContainsRune("\u3005\u30fc\uff70\u0e46\u0640", r)
	case unicode.Is(unicode.Canadian_Aboriginal, r), unicode.Is(unicode.Runic, r), unicode.Is(unicode.Lisu, r), unicode.Is(unicode.Miao, r): // strokes
		return true
	}
	// Strokes and points as well: the saltillo, the ligatures of Yiddish, and some of Han and Hangul.
	return slices.Contains([]rune{0xa78b, 0xa78c, 0x05ef, 0x05f0, 0x05f1, 0x05f2, 0x4e36, 0x4e37, 0x119e, 0x11a2, 0x318d}, r)
}

// strangeMark finds the marks that nobody sees, and those that stand beside a letter as a comma or an apostrophe does.
func strangeMark(r rune) bool {
	return unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) || r >= 0x0312 && r <= 0x0315
}

// count writes a whole number with the signs for thousands.
func (w *writer) count(negative bool, size uint64) error {
	digits := strconv.FormatUint(size, 10)
	from, err := w.language.Plain(Of("language.thousands_from"))
	if err != nil {
		return err
	}
	sign, err := w.language.Plain(Of("language.thousands"))
	if err != nil {
		return err
	}
	if least, err := strconv.ParseUint(from, 10, 64); err == nil && size >= least {
		for at := len(digits) - 3; at > 0; at -= 3 {
			digits = digits[:at] + sign + digits[at:]
		}
	}
	if negative {
		digits = "-" + digits
	}
	w.words(digits)
	return nil
}

// isQuotationMark reports whether that is all that stands on one side of a name. No name has one of these marks, see plainName.
func isQuotationMark(side string) bool {
	mark := []rune(strings.Trim(side, "\u00a0\u202f"))
	return len(mark) == 1 && unicode.In(mark[0], unicode.Quotation_Mark, unicode.Pi, unicode.Pf)
}

// thousandsFrom are the numbers from which on a language writes signs between the thousands: some write 1000 without one and
// 10 000 with one, and some never use them.
var thousandsFrom = []string{"1000", "10000", "never"}

// thousands are the signs that are between them in some language: also a space, and a narrow one, at which
// no line ends.
var thousands = []string{",", ".", "'", "’", "\u00a0", "\u202f"}

// checkNumbers looks at what a language says about numbers, sizes and quotation marks. checkOwn has seen that all of it is
// there with its values, and without marks.
func (l *Language) checkNumbers() error {
	word := func(key string) string {
		for _, p := range l.entries["language."+key].forms[""] {
			if p.kind == words {
				return p.text
			}
		}
		return ""
	}
	if sign := word("thousands"); !slices.Contains(thousands, sign) {
		return fmt.Errorf("language.thousands is %q, and can be one of %q", sign, thousands)
	}
	if from := word("thousands_from"); !slices.Contains(thousandsFrom, from) {
		return fmt.Errorf("language.thousands_from is %q, and can be one of %q", from, thousandsFrom)
	}
	if sign := word("decimal"); sign != "." && sign != "," {
		return fmt.Errorf("language.decimal is %q, and can be a point or a comma", sign)
	}
	if word("decimal") == word("thousands") && word("thousands_from") != "never" {
		return errors.New("language.decimal and language.thousands are the same sign")
	}
	if units := strings.Fields(word("size_units")); len(units) != sizeUnits || len(slices.Compact(slices.Sorted(slices.Values(units)))) != sizeUnits {
		return fmt.Errorf("language.size_units are not %d different words, for a byte and the four larger units", sizeUnits)
	}
	around := l.entries["language.quoted"].forms[""]
	if len(around) != 3 || !isQuotationMark(around[0].text) || !isQuotationMark(around[2].text) {
		return errors.New("language.quoted is a quotation mark, {words} and another one, with nothing else but a space at which no line ends")
	}
	return nil
}
