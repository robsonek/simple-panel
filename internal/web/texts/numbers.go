package texts

import (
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
// his own. So every mark that some language has for that is another sign in the name, and so is every sign that nobody sees.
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
	words, err := w.language.Plain(q.name)
	if err != nil {
		return err
	}
	name := strings.Map(func(r rune) rune {
		switch {
		case unicode.In(r, unicode.Quotation_Mark, unicode.Pi, unicode.Pf):
			return '\''
		case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp): // such as one that turns the direction of the text
			return unicode.ReplacementChar
		}
		return r
	}, words)
	return w.text(Of("language.quoted", "words", name))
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
		return fmt.Errorf("%s: language.thousands is %q, and can be one of %q", l.Tag, sign, thousands)
	}
	if from := word("thousands_from"); !slices.Contains(thousandsFrom, from) {
		return fmt.Errorf("%s: language.thousands_from is %q, and can be one of %q", l.Tag, from, thousandsFrom)
	}
	if sign := word("decimal"); sign != "." && sign != "," {
		return fmt.Errorf("%s: language.decimal is %q, and can be a point or a comma", l.Tag, sign)
	}
	if word("decimal") == word("thousands") && word("thousands_from") != "never" {
		return fmt.Errorf("%s: language.decimal and language.thousands are the same sign", l.Tag)
	}
	if units := strings.Fields(word("size_units")); len(units) != sizeUnits || len(slices.Compact(slices.Sorted(slices.Values(units)))) != sizeUnits {
		return fmt.Errorf("%s: language.size_units are not %d different words, for a byte and the four larger units", l.Tag, sizeUnits)
	}
	if around := l.entries["language.quoted"].forms[""]; len(around) != 3 || around[1].kind != value {
		return fmt.Errorf("%s: language.quoted has no sign on each side of {words}", l.Tag)
	}
	return nil
}
