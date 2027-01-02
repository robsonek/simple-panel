package texts

import (
	"encoding/json"
	"html/template"
	"log/slog"
	"math/rand/v2"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"unicode"
)

const ownTexts = `{"name": "English", "direction": "ltr", "finished": "yes", "months": "Jan Feb Mar Apr May Jun Jul Aug Sep Oct Nov Dec", "day": "{day} {month} {year}", "time": "{day} {month} {year}, {clock} UTC", "lately": "{day} {month}, {clock}", "and": "{list} and {last}", "comma": "{list}, {next}", "semicolon": "{list}; {next}", "sentences": "{sentence} {next}", "thousands": ",", "thousands_from": "1000", "decimal": ".", "size": "{number} {unit}", "size_units": "B KB MB GB TB", "size_unknown": "Unknown", "percent": "{number}%", "quoted": "\"{words}\""}`

const polishTexts = `{"name": "Polski", "direction": "ltr", "finished": "no", "months": "sty lut mar kwi maj cze lip sie wrz paź lis gru", "day": "{day} {month} {year}", "time": "{day} {month} {year}, {clock} UTC", "lately": "{day} {month}, {clock}", "and": "{list} i {last}", "comma": "{list}, {next}", "semicolon": "{list}; {next}", "sentences": "{sentence} {next}", "thousands": "\u00a0", "thousands_from": "10000", "decimal": ",", "size": "{number}\u00a0{unit}", "size_units": "B KB MB GB TB", "size_unknown": "Nieznany", "percent": "{number}%", "quoted": "„{words}”"}`

// with makes the files of languages, each with the page p.
func with(pages map[string]string) fstest.MapFS {
	files := fstest.MapFS{"en/language.json": {Data: []byte(ownTexts)}}
	if pages["pl"] != "" {
		files["pl/language.json"] = &fstest.MapFile{Data: []byte(polishTexts)}
	}
	for tag, page := range pages {
		files[tag+"/p.json"] = &fstest.MapFile{Data: []byte(page)}
	}
	for tag := range pages {
		note(files, tag)
	}
	return files
}

// note says that a language was translated from the present English texts, if nothing is wrong with it.
func note(files fstest.MapFS, tag string) {
	if tag == source {
		return
	}
	if notes, err := Translated(files, tag, func(string, bool) bool { return true }); err == nil {
		files[tag+"/"+notesFile] = &fstest.MapFile{Data: notes}
	}
}

func load(t *testing.T, pages map[string]string) map[string]*Language {
	t.Helper()
	languages, err := Load(with(pages))
	if err != nil {
		t.Fatal(err)
	}
	return languages
}

// program has all languages of the program, for tests that change nothing in them: to read them takes long with the race detector.
var program = sync.OnceValues(func() (map[string]*Language, error) { return Load(files) })

func TestTheFilesOfTheProgram(t *testing.T) {
	if _, err := program(); err != nil {
		t.Error(err)
	}
}

func TestPlurals(t *testing.T) {
	languages := load(t, map[string]string{
		"en": `{"backups": {"one": "{n} backup", "other": "{n} backups"}}`,
		"pl": `{"backups": {"one": "{n} kopia", "few": "{n} kopie", "many": "{n} kopii", "other": "{n} kopii (ułamek)"}}`,
	})
	for tag, wants := range map[string]map[any]string{
		"en": {0: "0 backups", 1: "1 backup", 2: "2 backups", 5: "5 backups", 12: "12 backups", 21: "21 backups", 22: "22 backups", 25: "25 backups", -1: "-1 backup", uint8(1): "1 backup", int64(1240518): "1,240,518 backups"},
		"pl": {0: "0 kopii", 1: "1 kopia", 2: "2 kopie", 4: "4 kopie", 5: "5 kopii", 12: "12 kopii", 14: "14 kopii", 21: "21 kopii", 22: "22 kopie", 25: "25 kopii", 101: "101 kopii", 102: "102 kopie", 112: "112 kopii", uint64(1000): "1000 kopii", 9999: "9999 kopii", -10000: "-10\u00a0000 kopii", 1240518: "1\u00a0240\u00a0518 kopii"},
	} {
		for n, want := range wants {
			if got, err := languages[tag].Plain(Of("p.backups", "n", n)); got != want || err != nil {
				t.Errorf("%s, %v: %q %v, want %q", tag, n, got, err, want)
			}
		}
	}
	if got, err := languages["en"].Plain(Of("p.backups", "n", "1")); err == nil {
		t.Errorf("a number that is no number: %q", got)
	}
}

// siteKind is a string with a type of its own, as api.SiteKind.
type siteKind string

func TestMarksAndValues(t *testing.T) {
	l := load(t, map[string]string{"en": `{
		"marks": "The page [Disk **{what}**](page) of **{site}** says: run ` + "`du -h {dir} | grep '[*]' **`" + `, 2 * 3 & more.",
		"words": "{what}",
		"at": "Since {at}, first on {day}."
	}`})["en"]
	at := time.Date(2026, 12, 3, 1, 5, 0, 0, time.FixedZone("", 7200))
	addr := netip.MustParseAddr("::1")
	evil := `<b>"x"</b> **y** [z](page) {site}`
	for name, tt := range map[string]struct {
		text        any
		html, plain string
	}{
		"marks": {Of("p.marks", "site", "a.example", "page", "/a?b=1&c", "dir", "/var", "what", "space"),
			`The page <a href="/a?b=1&amp;c">Disk <strong>space</strong></a> of <strong>a.example</strong> says: run <code>du -h /var | grep &#39;[*]&#39; **</code>, 2 * 3 &amp; more.`,
			`The page Disk space of a.example says: run du -h /var | grep '[*]' **, 2 * 3 & more.`},
		"a value is never a mark or HTML": {Of("p.words", "what", evil), `&lt;b&gt;&#34;x&#34;&lt;/b&gt; **y** [z](page) {site}`, evil},
		"nor in a text of its own":        {Verbatim(evil), `&lt;b&gt;&#34;x&#34;&lt;/b&gt; **y** [z](page) {site}`, evil},
		"nor is a string":                 {"<i>", "&lt;i&gt;", "<i>"},
		"nor one in a list":               {Of("p.words", "what", []string{"<a>", "b", "c"}), "&lt;a&gt;, b and c", "<a>, b and c"},
		"two":                             {Of("p.words", "what", []Text{Of("p.words", "what", 8443), Verbatim("b")}), "8443 and b", "8443 and b"},
		"one":                             {Of("p.words", "what", []string{"a"}), "a", "a"},
		"other types":                     {Of("p.words", "what", []any{siteKind("proxy"), uint16(8443), Day(at), netip.MustParseAddr("::1"), Verbatim("x")}), "proxy, 8443, 2 Dec 2026, ::1 and x", "proxy, 8443, 2 Dec 2026, ::1 and x"},
		"a list of a type":                {Of("p.words", "what", []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("::2")}), "::1 and ::2", "::1 and ::2"},
		"a pointer":                       {Of("p.words", "what", &addr), "::1", "::1"},
		"an empty string from outside":    {Of("p.marks", "site", "", "page", "/", "dir", "", "what", ""), "The page <a href=\"/\">Disk <strong></strong></a> of <strong></strong> says: run <code>du -h  | grep &#39;[*]&#39; **</code>, 2 * 3 &amp; more.", "The page Disk  of  says: run du -h  | grep '[*]' **, 2 * 3 & more."},
		"a list with nothing in it":       {Of("p.words", "what", []string{}), "", ""},
		"what has a String":               {Of("p.words", "what", netip.MustParseAddr("::1")), "::1", "::1"},
		"a time": {Of("p.at", "at", at, "day", Day(at)),
			`Since <time datetime="2026-12-02T23:05:00Z">2 Dec 2026, 23:05 UTC</time>, first on 2 Dec 2026.`, "Since 2 Dec 2026, 23:05 UTC, first on 2 Dec 2026."},
	} {
		html, err := l.HTML(tt.text)
		if string(html) != tt.html || err != nil {
			t.Errorf("%s: %s, %v", name, html, err)
		}
		if plain, err := l.Plain(tt.text); plain != tt.plain || err != nil {
			t.Errorf("%s: %s, %v", name, plain, err)
		}
	}
}

// In an attribute no tag can be, and html/template takes them out.
func TestTextsInAnAttribute(t *testing.T) {
	l := load(t, map[string]string{"en": `{"a": "[**{what}**](to) & ` + "`x`" + `"}`})["en"]
	page := template.Must(template.New("").Funcs(template.FuncMap{"text": l.Text, "plain": l.Plain}).Parse(
		`<title>{{plain .}}</title><p title="{{text "p.a" "what" "\"><script>" "to" "/"}}">`))
	var b strings.Builder
	if err := page.Execute(&b, Of("p.a", "what", "</title>", "to", "/")); err != nil {
		t.Fatal(err)
	}
	if want := `<title>&lt;/title&gt; &amp; x</title><p title="&#34;&gt;&lt;script&gt; &amp; x">`; b.String() != want {
		t.Errorf("%s\nwant\n%s", b.String(), want)
	}
}

func TestAWrongUseIsAnError(t *testing.T) {
	l := load(t, map[string]string{"en": `{"link": "[Page](to)", "value": "Of {site}", "none": "None"}`})["en"]
	for name, shown := range map[string]any{
		"no such text":             Of("p.nothing"),
		"a value lacks":            Of("p.value"),
		"another value":            Of("p.value", "sites", "a"),
		"one too many":             Of("p.none", "site", "a"),
		"half a pair":              Of("p.value", "site"),
		"one of them twice":        Of("p.value", "site", "a", "site", "b"),
		"a value is nil":           Of("p.value", "site", nil),
		"a value of a kind":        Of("p.value", "site", struct{}{}),
		"a duration":               Of("p.value", "site", time.Hour),
		"a month":                  Of("p.value", "site", time.May),
		"a day of the week":        Of("p.value", "site", time.Monday),
		"a time that is a pointer": Of("p.value", "site", new(time.Time)),
		"a pointer to nothing":     Of("p.value", "site", (*netip.Addr)(nil)),
		"an error":                 Of("p.value", "site", failure("secret")),
		"a fraction":               Of("p.value", "site", 1.5),
		"bytes":                    Of("p.value", "site", []byte("x")),
		"nil in a list":            Of("p.value", "site", []any{"a", nil}),
		"a text that is nil":       (*keyed)(nil),
		"the same as a value":      Of("p.value", "site", (*keyed)(nil)),
		"in a value":               Of("p.value", "site", Of("p.nothing")),
		"a script":                 Of("p.link", "to", "javascript:alert(1)"),
		"another server":           Of("p.link", "to", "//elsewhere.example"),
		"and in disguise":          Of("p.link", "to", `/\elsewhere.example`),
		"with a tab":               Of("p.link", "to", "/\t/elsewhere.example"),
		"no address":               Of("p.link", "to", 1),
		"nothing":                  nil,
		"a number":                 1,
	} {
		got, err := l.HTML(shown)
		if err == nil {
			t.Errorf("%s: %q", name, got)
		} else if strings.Contains(err.Error(), "elsewhere") || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error has the value: %v", name, err)
		}
	}
}

// failure is an error that would pass for a string.
type failure string

func (f failure) Error() string { return string(f) }

func TestAMissingFormIsAnError(t *testing.T) {
	l := load(t, map[string]string{"en": `{"a": {"one": "a site", "other": "sites"}}`})["en"]
	delete(l.entries["p.a"].forms, "other") // which Load lets nobody do
	if got, err := l.Plain(Of("p.a", "n", 2)); err == nil {
		t.Errorf("an empty place: %q", got)
	}
}

func TestAnUnwrittenTextIsFound(t *testing.T) {
	page := template.Must(template.New("").Parse(`<p title={{.}}>{{.}}</p><a href="/x?q={{.}}">{{.}}</a><script>x = {{.}}</script>`))
	for want, shown := range map[string]Text{"p.none": Of("p.none"), "without a key": Verbatim("secret")} {
		var all strings.Builder
		if err := page.Execute(&all, shown); err != nil {
			t.Fatal(err)
		}
		for part := range strings.SplitSeq(all.String(), "<") {
			if strings.Contains(part, "language") && FindUnwritten([]byte(part)) != want {
				t.Errorf("not found, want %q: %s", want, part)
			}
		}
		if got := FindUnwritten([]byte(all.String())); got != want || strings.Contains(all.String(), "secret") {
			t.Errorf("found %q, want %q: %s", got, want, all.String())
		}
		// What somebody can know who has the source.
		if known := strings.ReplaceAll(shown.String(), mark, "ABCDEFGHIJKLMNOPQRSTUVWXYZ"); FindUnwritten([]byte(known)) != "" {
			t.Errorf("anybody can write %s", known)
		}
	}
	if len(mark) < 20 {
		t.Errorf("the mark %s can be guessed", mark)
	}
}

// The status report and the mails have a hundred other things to say.
func TestInEnglishTakesNothingElseAway(t *testing.T) {
	l := load(t, map[string]string{"en": `{"value": "Of {site}"}`})["en"]
	var log strings.Builder
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	for want, shown := range map[string]any{
		"The text p.value is missing": Of("p.value", "sites", "secret"),
		"The text p.x is missing":     Of("p.x"),
		"A text is missing":           (*keyed)(nil),
		"A text is missing here":      nil,
	} {
		log.Reset()
		if got := inEnglish(l, shown, false); !strings.Contains(got, want) || !strings.Contains(log.String(), "cannot be written") || strings.Contains(got+log.String(), "secret") {
			t.Errorf("%q, want %q, and in the log: %s", got, want, log.String())
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: a test does not find it", want)
				}
			}()
			InEnglish(shown)
		}()
	}
	if got := InEnglish("as it is"); got != "as it is" {
		t.Error(got)
	}
}

func TestSeveralTexts(t *testing.T) {
	l := load(t, map[string]string{"en": `{"a": "One {x}.", "b": "**Two.**"}`})["en"]
	a, b := Of("p.a", "x", "<i>"), Of("p.b")
	for want, text := range map[string]Text{
		"One <i>. Two.":       Sentences(a, b),
		"One <i>.\nTwo.":      Lines(a, nil, Verbatim(""), b),
		"One <i>.\nTwo. Two.": Lines(a, Sentences(b, b)),
		"One <i>., Two.":      Commas([]Text{a, b}),
		"One <i>.; Two.":      Semicolons([]Text{a, b}),
		"Two.":                Sentences(nil, b),
		"x, y and z":          List([]string{"x", "y", "z"}),
	} {
		if got, err := l.Plain(text); got != want || err != nil || inEnglish(l, text, false) != want {
			t.Errorf("%q, %v, want %q", got, err, want)
		}
	}
	if got, err := l.HTML(Lines(a, b)); got != "One &lt;i&gt;.\n<strong>Two.</strong>" || err != nil {
		t.Errorf("%s, %v", got, err)
	}
	for _, empty := range []Text{Commas(nil), Commas([]Text{Verbatim("")}), Semicolons(nil), List(nil), List([]string{""})} {
		if got, err := l.Plain(Of("p.a", "x", empty)); got != "One ." || err != nil {
			t.Errorf("an empty list in a text: %q, %v", got, err)
		}
	}
	for _, none := range []Text{Sentences(), Lines(nil, Verbatim(""))} {
		if none != nil {
			t.Errorf("%#v is there", none)
		}
	}
	for want, text := range map[string]Text{"Two.": Else(Of("p.gone"), b), "One 1.": Else(Of("p.a", "x", 1), b)} {
		if got, err := l.Plain(text); got != want || err != nil {
			t.Errorf("%q, %v, want %q", got, err, want)
		}
	}
	if got, err := l.HTML(Else(Of("p.a", "x", Of("p.gone")), Verbatim("<i>"))); got != "&lt;i&gt;" || err != nil {
		t.Errorf("%q, %v", got, err)
	}
	// One that cannot be written is no reason to say nothing.
	broken := Lines(a, Sentences(b, Of("p.c")), b)
	if _, err := l.Plain(broken); err == nil {
		t.Error("a page shows it")
	}
	if got := inEnglish(l, broken, false); !strings.HasPrefix(got, "One <i>.\nTwo. (The text p.c is missing here.") || !strings.HasSuffix(got, ")\nTwo.") {
		t.Errorf("%q", got)
	}
	if FindUnwritten([]byte(broken.String())) == "" {
		t.Error("nobody finds it on a page")
	}
}

func TestLately(t *testing.T) {
	l := load(t, map[string]string{"en": `{"a": "{x}"}`})["en"]
	at := time.Date(2026, 12, 23, 7, 1, 0, 0, time.UTC)
	if got, err := l.HTML(Of("p.a", "x", Lately(at))); got != "23 Dec, 07:01" || err != nil {
		t.Errorf("%s, %v", got, err)
	}
}

func TestBrokenFiles(t *testing.T) {
	for want, page := range map[string]string{
		"is empty":                  `{"a": ""}`,
		"ends with a space":         `{"a": "piece "}`,
		`"<b" is HTML`:              `{"a": "a <b>piece</b>"}`,
		`"&nbsp;" is HTML`:          `{"a": "a&nbsp;piece"}`,
		"a is there twice":          `{"a": "1", "a": "2"}`,
		"a is no text":              `{"a": 1}`,
		"a name has only":           `{"A b": "x"}`,
		"after the texts":           `{} {}`,
		"unexpected end":            `{"a": "1"`,
		"no object":                 `["a"]`,
		"a ** is missing":           `{"a": "x **y"}`,
		"a ] is missing":            `{"a": "x [y"}`,
		"a ` is missing":            "{\"a\": \"x `y\"}",
		"nothing before **":         `{"a": "x ****"}`,
		`"}" has no beginning`:      `{"a": "x}"}`,
		`"]" has no beginning`:      `{"a": "x]"}`,
		`after "" there is no`:      `{"a": "[x]"}`,
		`after "(" there is no`:     `{"a": "[x](/address)"}`,
		`after "{" there is no`:     `{"a": "{ x }"}`,
		"a link in a link":          `{"a": "[x [y](z)](z)"}`,
		"which is always a number":  `{"a": "[x](n)"}`,
		"which is always a number ": `{"a": {"one": "[{n} x](n)", "other": "[{n} x](n)"}}`,
		"lacks the form other":      `{"a": {"one": "x"}}`,
		"has no form few":           `{"a": {"one": "x", "few": "x", "other": "x"}}`,
		"does not show {n}":         `{"a": {"one": "{n} x", "other": "x"}}`,
		"a form for each category":  `{"a": "{n} files"}`,
		"nobody sees":               "{\"a\": \"x\u200by\"}",
		"turns the direction":       `{"a": "x\u202ey"}`,
		"a sign that":               `{"a": "x\ny"}`,
		"a sign that ":              "{\"a\": \"x \u200cy\"}",
		"a sign that  ":             "{\"a\": \"x\u200c\"}",
		"a sign that   ":            "{\"a\": \"x\u200d\u200dy\"}",
		"a sign that    ":           "{\"a\": \"{x}\u200c{y}\"}",
		"a sign that     ":          "{\"a\": \"{x}\u200c, y\"}",
		"it has two spaces":         `{"a": "x  y"}`,
		"have different values":     `{"a": {"one": "{x}", "other": "{y}"}}`,
		`the form "one" is no`:      `{"a": {"one": 1}}`,
		`or there twice`:            `{"a": {"one": "1", "one": "2", "other": "3"}}`,
	} {
		if _, err := Load(with(map[string]string{"en": page})); err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) {
			t.Errorf("%s: %v, want %q", page, err, want)
		}
	}
	files := with(nil)
	files["en/notes.txt"] = &fstest.MapFile{}
	if _, err := Load(files); err == nil {
		t.Error("a file with another name was passed over")
	}
}

func TestTheTextsForDatesAndNumbers(t *testing.T) {
	for want, change := range map[string][2]string{
		"":                                                    {"Jan", "Jan"},
		"twelve different words":                              {" Dec", ""},
		"twelve different words ":                             {"Dec", "Jan"},
		"words without digits":                                {"Dec", "12"},
		`thousands is "0"`:                                    {`"thousands": ","`, `"thousands": "0"`},
		"nothing uses language.weeks":                         {`"thousands": ","`, `"thousands": ",", "weeks": "x"`},
		"language.thousands is missing":                       {`, "thousands": ","`, ""},
		"language.months are not twelve":                      {`"Jan `, `"1 `},
		"and with one usual space":                            {"Jan Feb", "Jan\u00a0Feb"},
		"language.time does not say UTC":                      {`{clock} UTC`, `{clock}`},
		"language.comma is what":                              {`"{list}, {next}"`, `"{next}, {list}"`},
		"language.semicolon is what":                          {`"{list}; {next}"`, `"{list}; {next}."`},
		"language.sentences is what":                          {`"{sentence} {next}"`, `"– {sentence}{next}"`},
		"language.name is missing":                            {`"name": "English", `, ""},
		`language.direction is "left"`:                        {`"ltr"`, `"left"`},
		`language.finished is "soon"`:                         {`"yes"`, `"soon"`},
		"language.day needs each":                             {`"day": "{day} `, `"day": "{day} {day} `},
		"language.and cannot have bold text":                  {`{list} and {last}`, `{list} and **{last}**`},
		"language.and needs each":                             {`{list} and {last}`, `{list} and {list}`},
		"language.day cannot have bold text, code or a link":  {`"day": "{day} `, `"day": "[day](day) `},
		"language.day cannot have bold text, code or a link ": {`"day": "{day} `, "\"day\": \"`{day}` "},
		"language.time cannot have bold text, code or a link": {`{year}, {clock} UTC`, `[{year}](clock) UTC`},
		"language.time cannot have bold text":                 {`{clock} UTC`, `{clock} **UTC**`},
		"language.and cannot have bold text, code or a link":  {`{list} and {last}`, `[{list} and {last}](last)`},
		"language.thousands cannot have bold text":            {`"thousands": ","`, `"thousands": "**,**"`},
		`language.thousands_from is "5000"`:                   {`"1000"`, `"5000"`},
		`language.decimal is ";"`:                             {`"decimal": "."`, `"decimal": ";"`},
		"are the same sign":                                   {`"decimal": "."`, `"decimal": ","`},
		"language.size needs each":                            {`"{number} {unit}"`, `"{number} GB"`},
		"language.size_units are not 5 different words":       {`B KB MB GB TB`, `B KB MB GB`},
		"language.size_units are not 5 different words ":      {`B KB MB GB TB`, `B KB MB GB GB`},
		"language.percent needs each":                         {`"{number}%"`, `"%"`},
		"language.quoted is a quotation mark":                 {`"\"{words}\""`, `"\"{words}"`},
		"language.quoted is a quotation mark ":                {`"\"{words}\""`, `"the name {words} here"`},
		"language.quoted is a quotation mark  ":               {`"\"{words}\""`, `"({words})"`},
		"language.quoted is a quotation mark   ":              {`"\"{words}\""`, `",,{words}”"`},
		"language.quoted needs each":                          {`"\"{words}\""`, `"x"`},
		"language.months cannot have bold text":               {`Dec"`, `**Dec**"`},
	} {
		changed := strings.Replace(ownTexts, change[0], change[1], 1)
		for _, tag := range []string{"en", "pl"} {
			files := with(nil)
			files[tag+"/language.json"] = &fstest.MapFile{Data: []byte(changed)}
			_, err := Load(files)
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), tag+": ") || !strings.Contains(err.Error(), strings.TrimSpace(want))) {
				t.Errorf("%s: %s: %v", tag, changed, err)
			}
		}
	}
}

func TestTheOwnTextsHaveNoForms(t *testing.T) {
	for key := range own {
		for tag, content := range map[string]string{"en": ownTexts, "pl": polishTexts} {
			page := map[string]any{}
			if err := json.Unmarshal([]byte(content), &page); err != nil {
				t.Fatal(err)
			}
			forms, name := map[string]any{}, strings.TrimPrefix(key, "language.")
			for _, category := range plurals[tag].categories {
				forms[category] = page[name]
			}
			page[name] = forms
			changed, err := json.Marshal(page)
			if err != nil {
				t.Fatal(err)
			}
			files := with(map[string]string{"en": `{}`})
			files[tag+"/language.json"] = &fstest.MapFile{Data: changed}
			if _, err := Load(files); err == nil || !strings.Contains(err.Error(), tag+": "+key+" cannot have forms") {
				t.Errorf("%s: %s: %v", tag, key, err)
			}
		}
	}
}

// The rules are for what is known to go wrong. What else cannot be written is found by writing it.
func TestTheOwnTextsAreWrittenOnce(t *testing.T) {
	for key := range own {
		if slices.Contains([]string{"language.name", "language.direction", "language.finished", "language.comma", "language.semicolon", "language.sentences"}, key) {
			continue // no page writes them as a text
		}
		l := load(t, map[string]string{"en": `{}`})["en"]
		l.entries[key].names = append(slices.Clone(l.entries[key].names), "x") // which nobody gives it
		if err := l.checkOwn(); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: %v", key, err)
		}
	}
}

// What somebody reads as a number is written as his language does it, and only the files say how that is.
func TestNumbersOfALanguage(t *testing.T) {
	const page = `{"a": "{x}", "none": "it's nameless"}`
	files := with(map[string]string{"en": page, "pl": page})
	languages, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	files["pl/language.json"].Data = []byte(strings.NewReplacer(`"10000"`, `"never"`, `{number}\u00a0{unit}`, `{number}\u202f{unit}`, "B KB MB GB TB", "o Ko Mo Go To", "{number}%", `{number}\u00a0%`, "„{words}”", `«\u00a0{words}\u00a0»`).Replace(polishTexts))
	other, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	some, all := SizeOf(29<<30/10, 39<<30/10)
	little, much := SizeOf(5<<20, 39<<30/10)
	unknown, whole := SizeOf(-1, 5)
	known, unsaid := SizeOf(5, -1)
	for name, tt := range map[string]struct {
		text                   Text
		english, polish, never string
	}{
		"bytes":                 {Size(1000), "1000 B", "1000\u00a0B", "1000\u202fo"},
		"a size":                {Size(5<<30 + 1<<29), "5.5 GB", "5,5\u00a0GB", "5,5\u202fGo"},
		"a large one":           {Size(2 << 50), "2048.0 TB", "2048,0\u00a0TB", "2048,0\u202fTo"},
		"none":                  {Size(-1), "Unknown", "Nieznany", "Nieznany"},
		"a part":                {both(some, all), "2.9 and 3.9 GB", "2,9 i 3,9\u00a0GB", "2,9 i 3,9\u202fGo"},
		"with another unit":     {both(little, much), "5.0 MB and 3.9 GB", "5,0\u00a0MB i 3,9\u00a0GB", "5,0\u202fMo i 3,9\u202fGo"},
		"of what nobody knows":  {both(known, unsaid), "5 B and Unknown", "5\u00a0B i Nieznany", "5\u202fo i Nieznany"},
		"that nobody knows":     {both(unknown, whole), "Unknown and 5 B", "Nieznany i 5\u00a0B", "Nieznany i 5\u202fo"},
		"a fraction":            {Decimal(0.421, 2), "0.42", "0,42", "0,42"},
		"a share":               {Percent(41), "41%", "41%", "41\u00a0%"},
		"a number":              {Count(-12345), "-12,345", "-12\u00a0345", "-12345"},
		"a small one":           {Count(1234), "1,234", "1234", "1234"},
		"a name":                {Quoted(`a" (b) “c„`), `"a· (b) ·c·"`, "„a· (b) ·c·”", "«\u00a0a· (b) ·c·\u00a0»"},
		"a text in their place": {QuotedText(Of("p.none")), `"it's nameless"`, "„it's nameless”", "«\u00a0it's nameless\u00a0»"},
	} {
		for language, want := range map[*Language]string{languages["en"]: tt.english, languages["pl"]: tt.polish, other["pl"]: tt.never} {
			for _, shown := range []Text{tt.text, Of("p.a", "x", tt.text)} {
				if got, err := language.Plain(shown); got != want || err != nil {
					t.Errorf("%s: %q, %v, want %q", name, got, err, want)
				}
			}
		}
		if FindUnwritten([]byte(tt.text.String())) == "" {
			t.Errorf("%s: nobody finds it on a page", name)
		}
	}
	if got, err := languages["en"].HTML(Quoted("<b>")); got != "&#34;&lt;b&gt;&#34;" || err != nil {
		t.Errorf("%s, %v", got, err)
	}
	if got, err := languages["en"].Plain(QuotedText(nil)); err == nil {
		t.Errorf("no name at all: %q", got)
	}
}

// marksOfLanguages are the quotation marks of the languages that the panel can have, and what looks like them.
const marksOfLanguages = "\"“”„‟«»‹›「」『』＂〝〞〟'‘’‚‛＇" + "`´¨˝′″‴‵‶‷ʹʺʻʼʽˈˊˋˮ˵˶ˮ՚՛׳״ײ❛❜❝❞❮❯〃Ꞌꞌᐥᑊꓹﾞ゛᾿῾，､、‥⹂⁾\u115f\u1160\u3164\uffa0\u034f\ufe0f\u200b\u202e\u2068\u00ad\u0315\u0313\u3000\u00a0\u2028\n\t"

// What a site or somebody else has chosen as the name of a key stands in a question before a code, with a fingerprint next to it.
func TestNoNameEndsItsQuotation(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	random := rand.New(rand.NewPCG(seed, 0))
	signs := append([]rune(marksOfLanguages), []rune(",,,,<<>>''  ab1é(:)SHA256")...)
	for range 5000 {
		name := make([]rune, 1+random.IntN(12))
		for i := range name {
			name[i] = signs[random.IntN(len(signs))]
		}
		plain := plainName(string(name))
		if strings.ContainsAny(plain, marksOfLanguages) {
			t.Fatalf("seed %d: %q has a mark: %q", seed, string(name), plain)
		}
		for _, twice := range []string{",,", "<<", ">>", "  "} {
			if strings.Contains(plain, twice) {
				t.Fatalf("seed %d: %q has %q: %q", seed, string(name), twice, plain)
			}
		}
	}
	// Whatever Unicode has, only letters, digits, their marks and ASCII stay.
	for r := rune(0x80); r <= unicode.MaxRune; r++ {
		plain := plainName("a" + string(r))
		if stays := plain == "a"+string(r); stays && !unicode.In(r, unicode.L, unicode.M, unicode.Nd) && r != inName ||
			stays && unicode.In(r, unicode.Quotation_Mark, unicode.Pi, unicode.Pf, unicode.Z, unicode.C, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			t.Fatalf("U+%04X stays in a name: %q", r, plain)
		}
	}
	for name, want := range map[string]string{
		"Ola Nowak, laptop (2026)": "Ola Nowak, laptop (2026)", "żółć@host-1": "żółć@host-1", "Ősz, e\u0301te\u0301": "Ősz, e\u0301te\u0301", "おおの サーバー 佐々木": "おおの サーバー 佐々木", "สมชาย": "สมชาย",
		"ключ ноутбука": "ключ ноутбука", "المفتاح": "المفتاح", "מפתח": "מפתח", "Ola's key": "Ola·s key", "a – b": "a · b", " x  y ": "x y", "a\u0301\u0301\u0301\u0301\u0301\u0301": "a\u0301\u0301\u0301\u0301··", "\u0301": "·", "": "",
	} {
		if got := plainName(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}

// both is a list of two, as sizes stand in one.
func both(a, b Text) Text { return item{[]Text{a, b}} }

func TestTranslations(t *testing.T) {
	const english = `{"a": "Run ` + "`ls {dir}`" + ` on [the page](page).", "b": "Only here", "c": {"one": "a site", "other": "sites"}, "d": {"one": "{n} file", "other": "{n} files"}, "e": {"one": "{n} site has {what} since {at}", "other": "{n} sites have {what} since {at}"}, "f": "Of {what}", "g": "[here](to) {what}", "h": {"one": "{n} of {what}", "other": "{n} of {what}"}, "t": "**Stays:** its settings.", "u": {"one": "**{n}:** x", "other": "**{n}:** x"}}`
	at := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	languages := load(t, map[string]string{"en": english, "pl": `{"a": "[Strona](page): ` + "`ls {dir}`" + `", "c": "witryny", "d": {"one": "{n} plik", "few": "{n} pliki", "many": "{n} plików", "other": "{n} pliku"}}`})
	for text, want := range map[Text]string{
		Of("p.a", "dir", "/", "page", "/x"): "Strona: ls /",
		Of("p.b"):                           "Only here",
		Of("p.c", "n", 1):                   "witryny",
		Of("p.d", "n", 3):                   "3 pliki",
		// Nothing in a sentence that is still English is Polish.
		Of("p.e", "n", 3, "what", Of("p.c", "n", 1), "at", at):              "3 sites have a site since 3 Dec 2026, 00:00 UTC",
		Of("p.e", "n", 1, "what", []string{"a", "b"}, "at", Day(at)):        "1 site has a and b since 3 Dec 2026",
		Of("p.e", "n", 1240, "what", []Text{Of("p.b"), Of("p.b")}, "at", 1): "1,240 sites have Only here and Only here since 1",
		// And what is English in a Polish one is English.
		Of("p.a", "dir", Of("p.f", "what", at), "page", "/"):   "Strona: ls Of 3 Dec 2026, 00:00 UTC",
		Of("p.a", "dir", []any{1, Of("p.b"), at}, "page", "/"): "Strona: ls 1, Only here i 3 gru 2026, 00:00 UTC",
	} {
		if got, err := languages["pl"].Plain(text); got != want || err != nil {
			t.Errorf("%q %v, want %q", got, err, want)
		}
	}
	for page, want := range map[string]string{
		`{"t": "Zostaje: ustawienia."}`:       "p.t lacks the title",
		`{"t": "**Zostaje** wszystko."}`:      "p.t lacks the title",
		`{"t": "Tu **Zostaje:** wszystko."}`:  "p.t lacks the title",
		`{"t": "**Zostaje:**wszystko: tu."}`:  "no space behind the title",
		`{"t": "**Zostaje: tu:** wszystko."}`: "with a colon within",
		`{"u": {"one": "**{n}:** x", "few": "**{n}:** x", "many": "{n}: x", "other": "**{n}:** x"}}`: "p.u lacks the title",
		`{"b": "{x}"}`: "p.b has",
		`{"a": "Run ` + "`dir {dir}`" + ` on [x](page)."}`:                                                           "p.a has",
		`{"a": "Run ` + "`ls {dir}`" + ` on the page."}`:                                                             "p.a has",
		`{"b": {"one": "x", "few": "x", "many": "x", "other": "x"}}`:                                                 "the English text gets none",
		`{"d": {"one": "plik", "few": "pliki", "many": "plików", "other": "pliku"}}`:                                 "p.d has",
		`{"d": {"one": "{n} plik", "other": "{n} pliku"}}`:                                                           "lacks the form few",
		`{"g": "[tutaj](what) {to}"}`:                                                                                "p.g has",
		`{"g": "{what} {to}"}`:                                                                                       "p.g has",
		`{"f": "[tutaj](what)"}`:                                                                                     "p.f has",
		`{"h": {"one": "[{n} x](what)", "few": "{n} x", "many": "{n} x", "other": "{n} x"}}`:                         "different values, links or code",
		`{"h": {"one": "{n} [x](what)", "few": "{n} [x](what)", "many": "{n} [x](what)", "other": "{n} [x](what)"}}`: "p.h has",
		`{"b": "<i>Tylko</i>"}`:                                                                                      "is HTML",
	} {
		if _, err := Load(with(map[string]string{"en": english, "pl": page})); err == nil || !strings.Contains(err.Error(), "pl") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", page, err, want)
		}
	}
	for _, page := range []string{`{"t": "**Zostaje:** ustawienia."}`, `{"t": "**Zostaje\u00a0:** ustawienia."}`, "{\"t\": \"**\u4fdd\u7559\uff1a**x\"}"} {
		if _, err := Load(with(map[string]string{"en": english, "pl": page})); err != nil {
			t.Errorf("%s: %v", page, err)
		}
	}
	if _, err := Load(with(map[string]string{"en": english, "xx": `{}`})); err == nil || !strings.Contains(err.Error(), "plurals.go") {
		t.Errorf("a language without a rule: %v", err)
	}
}

func TestWhatIsEnglishInEveryLanguage(t *testing.T) {
	languages := load(t, map[string]string{"en": `{"a": "Of {what}"}`, "pl": `{"a": "O {what}"}`})
	for tag, want := range map[string]string{"en": "Of a &lt;b&gt;", "pl": `O <span lang="en" dir="ltr">a &lt;b&gt;</span>`} {
		if got, err := languages[tag].HTML(Of("p.a", "what", OnlyEnglish("a <b>"))); string(got) != want || err != nil {
			t.Errorf("%s: %s, %v, want %s", tag, got, err, want)
		}
	}
	if got, err := languages["pl"].Plain(OnlyEnglish("a <b>")); got != "a <b>" || err != nil {
		t.Errorf("without tags: %s, %v", got, err)
	}
	if Sentences(OnlyEnglish("")) != nil {
		t.Error("nothing is something")
	}
	if FindUnwritten([]byte(OnlyEnglish("x").String())) == "" {
		t.Error("without {{say}} nobody finds it")
	}
}

// What is wrong with a language is known when somebody wants it, and what it says about itself before that.
func TestChoices(t *testing.T) {
	files := with(map[string]string{"en": `{"a": "One", "b": "Two", "c": "Three"}`, "pl": `{"a": "Raz"}`})
	files["xx/language.json"] = files["pl/language.json"] // which has no rule for plurals
	english, err := loadEnglish(files)
	if err != nil {
		t.Fatal(err)
	}
	all, err := choices(files, english)
	if len(all) != 2 || all[0].Tag != "en" || err == nil || !strings.Contains(err.Error(), "xx") {
		t.Fatalf("%v, %v", all, err)
	}
	if want := (About{Tag: "pl", Name: "Polski", Direction: "ltr"}); all[1].About != want || !all[0].Finished {
		t.Errorf("%+v, want %+v", all[1].About, want)
	}
	files["pl/p.json"] = &fstest.MapFile{Data: []byte(`{"a": "Raz", "b": "Dwa"}`)} // nobody has read it yet
	note(files, "pl")
	polish, err := all[1].Ready()
	if err != nil {
		t.Fatal(err)
	}
	if lacks := polish.Lacks(); !slices.Equal(lacks, []string{"p.c"}) || polish.Percent() < 80 || polish.Percent() > 99 || english.Percent() != 100 || len(english.Lacks()) != 0 {
		t.Errorf("it lacks %q and has %d percent, and English %d", lacks, polish.Percent(), english.Percent())
	}
	files["pl/p.json"] = &fstest.MapFile{Data: []byte(`{"a": "{x}"}`)}
	if again, err := all[1].Ready(); again != polish || err != nil {
		t.Errorf("it was read twice: %v", err)
	}
	if all, err = choices(files, english); len(all) != 2 || err == nil {
		t.Fatalf("%v, %v", all, err)
	}
	if _, err := all[1].Ready(); err == nil || !strings.Contains(err.Error(), "p.a has") {
		t.Errorf("a broken one: %v", err)
	}
}

// Whoever chooses a finished language has no English on his pages, and reads nothing that was true before.
func TestAFinishedLanguageHasEveryText(t *testing.T) {
	languages, err := program()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range languages {
		if wrong := unfinished(l); l.Finished && wrong != "" {
			t.Errorf("%s says that it is finished: %s. See: make language TAG=%[1]s", l.Tag, wrong)
		}
	}

	pages := map[string]string{"en": `{"a": "It goes.", "b": {"one": "{n} file", "other": "{n} files"}}`,
		"pl": `{"a": "Znika.", "b": {"one": "{n} plik", "few": "{n} pliki", "many": "{n} plików", "other": "{n} pliku"}}`}
	for want, change := range map[string]func(files fstest.MapFS){
		"": func(fstest.MapFS) {},
		"these are missing: p.c": func(files fstest.MapFS) {
			files["en/p.json"].Data = []byte(strings.Replace(pages["en"], "{", `{"c": "New", `, 1))
		},
		"these are behind: p.a": func(files fstest.MapFS) {
			files["en/p.json"].Data = []byte(strings.Replace(pages["en"], "goes", "goes for ever", 1))
		},
		"these are behind: p.b": func(files fstest.MapFS) {
			files["en/p.json"].Data = []byte(strings.Replace(pages["en"], "{n} files", "{n} backups", 1))
		},
		"these are not noted: p.a p.b": func(files fstest.MapFS) { delete(files, "pl/"+notesFile) },
		"these are missing: agent.b": func(files fstest.MapFS) {
			files["en/agent.json"] = &fstest.MapFile{Data: []byte(`{"a": "it goes", "b": "it stays"}`)}
			files["pl/agent.json"] = &fstest.MapFile{Data: []byte(`{"a": "znika"}`)}
			note(files, "pl")
		},
		"English has none of these: p.a, these are missing: p.x": func(files fstest.MapFS) {
			files["en/p.json"].Data = []byte(strings.Replace(pages["en"], `"a"`, `"x"`, 1))
		},
	} {
		files := with(pages)
		files["pl/"+ownFile].Data = []byte(strings.Replace(polishTexts, `"no"`, `"yes"`, 1))
		change(files)
		languages, err := Load(files)
		if err != nil {
			t.Fatal(err)
		}
		if got := unfinished(languages["pl"]); got != want || !languages["pl"].Finished {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// unfinished says what a language must not have if it is finished, or "". Without any sentence of the agent, its pages have all of them
// in English, as the agent says them. But whoever reads one in his language counts on the others.
func unfinished(l *Language) string {
	ofAgent := func(key string) bool { return strings.HasPrefix(key, agentFile) }
	lacks := l.Lacks()
	if none := slices.DeleteFunc(slices.Clone(l.keys()), func(key string) bool { return !ofAgent(key) || l.entry(key).language != l }); len(none) == 0 {
		lacks = slices.DeleteFunc(slices.Clone(lacks), ofAgent)
	}
	var wrong []string
	for _, one := range []struct {
		what string
		keys []string
	}{{"English has none of these: ", l.Gone()}, {"these are missing: ", lacks}, {"these are behind: ", l.Outdated()}, {"these are not noted: ", l.Unnoted()}} {
		if len(one.keys) > 0 {
			wrong = append(wrong, one.what+strings.Join(one.keys, " "))
		}
	}
	return strings.Join(wrong, ", ")
}

// notes.json says to whoever translates where a text stands and what its values are, where nobody can see that from the text.
func TestTheNotesForTranslators(t *testing.T) {
	content, err := os.ReadFile("notes.json")
	if err != nil {
		t.Fatal(err)
	}
	notes, err := readFile(content)
	if err != nil || len(notes) < 100 {
		t.Fatalf("%d notes, %v", len(notes), err)
	}
	texts := English().entries
	named := regexp.MustCompile(`\b[a-z_]+\.[a-z][a-z0-9_]*`)
	for key, note := range notes {
		words := note[""]
		if texts[key] == nil {
			t.Errorf("there is a note about %s, and no such text", key)
		}
		if len(note) != 1 || !strings.HasSuffix(words, ".") {
			t.Errorf("%s: %q is no sentence", key, words)
		}
		for _, other := range named.FindAllString(words, -1) {
			if file, name, _ := strings.Cut(other, "."); texts[other] == nil && name != "json" && file != "nginx" {
				t.Errorf("%s: the note names the text %s, which is not there", key, other)
			}
		}
		for _, value := range regexp.MustCompile(`^\{(\w+)\}`).FindAllStringSubmatch(words, -1) {
			if e := texts[key]; e != nil && !slices.Contains(e.names, value[1]) {
				t.Errorf("%s: the note begins with a value that the text does not have: %s", key, value[1])
			}
		}
	}
}

// Some languages have no space between sentences, no word before the last of a list, and the year first.
func TestALanguageThatIsWrittenInAnotherWay(t *testing.T) {
	files := with(map[string]string{"en": `{"a": "Of {what}.", "b": "Run ` + "`ls {what}`" + `."}`})
	files["ja/language.json"] = &fstest.MapFile{Data: []byte(`{"name": "日本語", "direction": "ltr", "finished": "no", "months": "1 2 3 4 5 6 7 8 9 10 11 12", "day": "{year}年{month}月{day}日", "time": "{year}年{month}月{day}日 {clock} UTC", "lately": "{month}月{day}日 {clock}", "and": "{list}、{last}", "comma": "{list}、{next}", "semicolon": "{list}；{next}", "sentences": "{sentence}{next}", "thousands": ",", "thousands_from": "1000", "decimal": ".", "size": "{number} {unit}", "size_units": "B KB MB GB TB", "size_unknown": "?", "percent": "{number}%", "quoted": "「{words}」"}`)}
	files["ja/p.json"] = &fstest.MapFile{Data: []byte(`{"a": "{what}の。"}`)}
	files["he/language.json"] = &fstest.MapFile{Data: []byte(strings.NewReplacer("ltr", "rtl", "Polski", "עברית").Replace(polishTexts))}
	files["he/p.json"] = &fstest.MapFile{Data: []byte(`{"a": "של {what}."}`)}
	note(files, "ja")
	note(files, "he")
	languages, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 3, 1, 5, 0, 0, time.UTC)
	of := func(what any) Text { return Of("p.a", "what", what) }
	for _, tt := range []struct {
		tag  string
		text Text
		want string
	}{
		{"ja", Sentences(of(Day(at)), of(at)), `2026年12月3日の。<time datetime="2026-12-03T01:05:00Z">2026年12月3日 01:05 UTC</time>の。`},
		{"ja", of([]string{"a", "b", "c"}), "a、b、cの。"},
		{"ja", Lines(Commas([]Text{Verbatim("a"), Verbatim("b")}), Semicolons([]Text{Verbatim("a"), Verbatim("b")})), "a、b\na；b"},
		{"ja", Of("p.b", "what", []string{"a", "b", "c"}), `<span lang="en" dir="ltr">Run <code>ls a, b and c</code>.</span>`}, // English as a whole
		{"he", of("/var/www"), "של <bdi>/var/www</bdi>."},
		{"he", of([]string{"a.example", "b.example"}), "של <bdi>a.example</bdi> i <bdi>b.example</bdi>."},
		{"he", of(Verbatim("192.0.2.1:80")), "של <bdi>192.0.2.1:80</bdi>."},
		{"he", Verbatim("/var"), "<bdi>/var</bdi>"},
		{"he", of(of(Lately(at))), "של של 3 gru, 01:05.."},
	} {
		if got, err := languages[tt.tag].HTML(tt.text); string(got) != tt.want || err != nil {
			t.Errorf("%s: %s, %v, want %s", tt.tag, got, err, tt.want)
		}
	}
	asked, err := languages["he"].Question(Lines(of("/var/www"), Point(of([]string{"a.example", "b"})), Verbatim("x\u2069 y")))
	if want := "של \u2068/var/www\u2069.\n- של \u2068a.example\u2069 i \u2068b\u2069.\n\u2068x\ufffd y\u2069"; asked.String() != want || err != nil {
		t.Errorf("a question: %q, %v, want %q", asked.String(), err, want)
	}
	if got, err := languages["he"].HTML("/var/www"); got != "<bdi>/var/www</bdi>" || err != nil {
		t.Errorf("a string: %s, %v", got, err)
	}
	if got, err := languages["he"].Plain(of("/var/www")); got != "של /var/www." || err != nil {
		t.Errorf("without tags: %s, %v", got, err)
	}
}

func TestWordsAreWhatSomebodyReads(t *testing.T) {
	words := load(t, map[string]string{
		"en": "{\"a\": \"Open **the {page}** and [run `du -h {dir}`](jobs).\", \"b\": {\"one\": \"{n} site\", \"other\": \"{n} sites\"}}",
	})["en"].Words()
	for key, want := range map[string][]string{"p.a": {"Open the {page} and run du -h {dir}."}, "p.b": {"{n} site", "{n} sites"}, "p.c": nil} {
		if !slices.Equal(words[key], want) {
			t.Errorf("%s: %q, want %q", key, words[key], want)
		}
	}
}

// What is stored can be written in any language later, and is the same text.
func TestStoredTexts(t *testing.T) {
	const page = `{"a": "{x} at {at}", "b": {"one": "{n} of {x}", "other": "{n} of {x}"}}`
	languages := load(t, map[string]string{"en": page, "pl": `{"a": "{at}: {x}", "b": {"one": "{n} z {x}", "few": "{n} z {x}", "many": "{n} z {x}", "other": "{n} z {x}"}}`})
	at := time.Date(2026, 12, 3, 1, 5, 0, 0, time.FixedZone("", 7200))
	for name, text := range map[string]Text{
		"strings and times": Of("p.a", "x", `<b> "x"`, "at", at),
		"numbers":           Of("p.b", "n", uint16(12345), "x", -7),
		"what has a String": Of("p.a", "x", netip.MustParseAddr("::1"), "at", siteKind("proxy")),
		"lists":             Of("p.a", "x", []string{"a", "b", "c"}, "at", []Text{Of("p.b", "n", 1, "x", "y"), Verbatim("z")}),
		"texts":             Of("p.a", "x", Of("p.a", "x", 1, "at", 2), "at", Verbatim("")),
	} {
		stored, err := Marshal(text)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		back, err := Unmarshal(stored)
		if err != nil {
			t.Errorf("%s: %s: %v", name, stored, err)
			continue
		}
		for tag, l := range languages {
			want, err := l.HTML(text)
			if got, wrong := l.HTML(back); got != want || err != nil || wrong != nil {
				t.Errorf("%s, %s: %q %v, want %q %v", name, tag, got, wrong, want, err)
			}
		}
	}
	for name, text := range map[string]Text{
		"nothing": nil, "words": Verbatim("x"), "several": Sentences(Of("p.a"), Of("p.a")), "a size": Of("p.a", "x", Size(1), "at", 1), "an error": Of("p.a", "x", failure("secret"), "at", 1),
		"a duration": Of("p.a", "x", time.Hour, "at", 1), "a fraction": Of("p.a", "x", 1.5, "at", 1), "a day": Of("p.a", "x", Day(at), "at", 1), "nil in a list": Of("p.a", "x", []any{nil}, "at", 1),
	} {
		if stored, err := Marshal(text); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s is stored as %s, %v", name, stored, err)
		}
	}
	for _, stored := range []string{"", "x", `"x"`, "1", "[]", "{}", `{"key":"p"}`, `{"key":"p.a","values":{"x":1.5}}`, `{"key":"p.a","values":{"x":null}}`, `{"key":"p.a","values":{"at":true}}`, `{"time":"2026-12-03T01:05:00Z"}`} {
		if text, err := Unmarshal(stored); err == nil {
			t.Errorf("%s is the text %#v", stored, text)
		}
	}
}

// In Ukrainian, the form for 1 is that for 21 as well, so it can say the number also where English has no need to.
func TestATranslationMayShowTheNumber(t *testing.T) {
	const english = `{"a": {"one": "A site of {who}", "other": "Sites of {who}"}, "b": "Sites"}`
	files := with(map[string]string{"en": english})
	files["uk/language.json"] = &fstest.MapFile{Data: []byte(strings.Replace(polishTexts, "Polski", "Українська", 1))}
	look := func(page string) (*Language, error) {
		files["uk/p.json"] = &fstest.MapFile{Data: []byte(page)}
		delete(files, "uk/"+notesFile)
		note(files, "uk")
		return Open(files, "uk")
	}
	uk, err := look(`{"a": {"one": "{n} сайт {who}", "few": "{n} сайти {who}", "many": "{n} сайтів {who}", "other": "{n} сайту {who}"}}`)
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{1: "1 сайт x", 21: "21 сайт x", 22: "22 сайти x", 25: "25 сайтів x"} {
		if got, err := uk.Plain(Of("p.a", "n", n, "who", "x")); got != want || err != nil {
			t.Errorf("%d: %q, %v, want %q", n, got, err, want)
		}
	}
	for page, want := range map[string]string{
		`{"a": {"one": "сайт {who}", "few": "{n} сайти {who}", "many": "{n} сайтів {who}", "other": "{n} сайту {who}"}}`: "the form one is for several numbers",
		`{"a": {"one": "{n} сайт", "few": "{n} сайти", "many": "{n} сайтів", "other": "{n} сайту"}}`:                     "p.a has",
		`{"b": {"one": "{n} сайт", "few": "{n} сайти", "many": "{n} сайтів", "other": "{n} сайту"}}`:                     "p.b has",
		`{"b": {"one": "сайт", "few": "сайти", "many": "сайтів", "other": "сайту"}}`:                                     "the English text gets none",
	} {
		if _, err := look(page); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", page, err, want)
		}
	}
}
