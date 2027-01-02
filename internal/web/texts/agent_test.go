package texts

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode"
)

const (
	ofAgent = `{
  "missing": "{what} is missing",
  "missing_users": "{what} is missing for the user {user}",
  "certain": "It is not certain, because {reason}. Look again.",
  "broken": "the rules are broken: {reason}",
  "gone": "somebody has removed the rules. They come back",
  "apply": "Apply it again.",
  "link": "{path} is a link. Put {path} on a disk",
  "line": "{file} has the line {line}",
  "more": {"one": "There are {n} more names.", "other": "There are {n} more names."},
  "last": "the last one is of {time}, from {names}"
}`
	polishOfAgent = `{
  "missing": "brakuje {what}",
  "missing_users": "użytkownik {user} nie ma {what}",
  "certain": "Nie ma pewności, bo {reason}. Sprawdź ponownie.",
  "broken": "{reason}: to psuje reguły",
  "gone": "ktoś usunął reguły. Wrócą",
  "apply": "Zastosuj ponownie.",
  "link": "{path} to dowiązanie. Umieść {path} na dysku",
  "line": "w pliku {file} jest wiersz {line}",
  "more": {"one": "Jest {n} nazwa.", "few": "Są {n} nazwy.", "many": "Jest {n} nazw.", "other": "Jest {n} nazwy."},
  "last": "ostatnia jest z {time}, od {names}"
}`
)

func agentLanguages(t *testing.T, english, polish string) map[string]*Language {
	t.Helper()
	files := with(map[string]string{"en": `{"why": "No: {reason}"}`, "pl": `{"why": "Nie: {reason}"}`})
	files["en/agent.json"] = &fstest.MapFile{Data: []byte(english)}
	if polish != "" {
		files["pl/agent.json"] = &fstest.MapFile{Data: []byte(polish)}
		note(files, "pl")
	}
	languages, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	return languages
}

func TestWhatTheAgentSaysIsTranslated(t *testing.T) {
	languages := agentLanguages(t, ofAgent, polishOfAgent)
	for message, want := range map[string]string{
		"/etc/x is missing":  "brakuje /etc/x",
		"/etc/x is missing.": "Brakuje /etc/x.",
		// What a page has made of it.
		"The rules are broken: no.":                       "[no]: to psuje reguły.",
		"Somebody has removed the rules. They come back.": "Ktoś usunął reguły. Wrócą.",
		"/x is missing for the user sp_a":                 "użytkownik sp_a nie ma /x", // and not "/x is missing ..."
		"/a, /b is missing":                               "brakuje /a, /b",
		// One in another, and words of a program in that.
		"It is not certain, because the rules are broken: bad {n} <b>. Look again.": "Nie ma pewności, bo [bad {n} <b>]: to psuje reguły. Sprawdź ponownie.",
		"It is not certain, because /x is missing. Look again.":                     "Nie ma pewności, bo brakuje /x. Sprawdź ponownie.",
		// Several.
		"It is not certain, because Apply it again. /x is missing. Look again.": "Nie ma pewności, bo Zastosuj ponownie. Brakuje /x. Sprawdź ponownie.",
		"/x is missing. Apply it again.":                                        "Brakuje /x. Zastosuj ponownie.",
		"Somebody has removed the rules. They come back. Apply it again.":       "Ktoś usunął reguły. Wrócą. Zastosuj ponownie.",
		"There are 3 more names.":                                               "Są 3 nazwy.",
		"There are 1 more names.":                                               "Jest 1 nazwa.",
		"/a is a link. Put /a on a disk":                                        "/a to dowiązanie. Umieść /a na dysku",
		`/a has the line "x \"y\" z"`:                                           `w pliku /a jest wiersz "x \"y\" z"`,
		"the last one is of 2 Jan 2027, 15:04 UTC, from a.example, b.example":   "ostatnia jest z 2 sty 2027, 15:04 UTC, od a.example, b.example",
	} {
		got, err := languages["pl"].HTML(FromAgent(message))
		shown := strings.NewReplacer(`<span lang="en" dir="ltr">`, "[", "</span>", "]", `<time datetime="2027-01-02T15:04:00Z">`, "", "</time>", "", "&lt;", "<", "&gt;", ">", "&#34;", `"`).Replace(string(got))
		if shown != want || err != nil {
			t.Errorf("%s: %s, %v, want %s", message, shown, err, want)
		}
		if got, err := languages["en"].Plain(FromAgent(message)); got != message || err != nil {
			t.Errorf("in English: %s, %v, want %s", got, err, message)
		}
		if got := inEnglish(languages["en"], FromAgent(message), true); got != message {
			t.Errorf("in the report: %s, want %s", got, message)
		}
	}
}

// Whatever is not for certain a sentence of the agent stays as it is, all of it, and says that it is English.
func TestWhatNobodyKnowsStaysEnglish(t *testing.T) {
	languages := agentLanguages(t, ofAgent, polishOfAgent)
	for _, message := range []string{
		"x", ".", "is missing", " is missing", "/x is missing now", "now: /x is missing", "the file /x is missing", "/x\nis missing", "/x is missing\n/y is missing",
		"It is not certain, because . Look again.", "It is not certain, because x. Look again. Or not.",
		"/x is missing. Nobody knows this. Apply it again.", "/x is missing.Apply it again.", "/x is missing. ",
		"/a is a link. Put /b on a disk", `/a has the line "x" or "y"`, `/a has the line x y`,
		"There are 03 more names.", "There are many more names.", "the last one is of today, from a", "the last one is of 2 Jan 2027, 15:04 UTC, from a and b",
		"\u202e is missing", "the rules are broken", "THE rules are broken: x", "/x is missing. " + strings.Repeat("Apply it again. ", mostSentences) + "Apply it again.",
		"the rules are broken: " + strings.Repeat("x", mostFromAgent),
	} {
		got, err := languages["pl"].HTML(FromAgent(message))
		want, _ := languages["pl"].HTML(OnlyEnglish(message))
		if got != want || err != nil || !strings.HasPrefix(string(got), `<span lang="en"`) {
			t.Errorf("%.100q: %.200s, %v", message, got, err)
		}
	}
	deep := "x"
	for range mostWithin + 3 {
		deep = "the rules are broken: " + deep
	}
	if got, err := languages["pl"].Plain(FromAgent(deep)); strings.Count(got, "psuje") != mostWithin+1 || !strings.HasPrefix(got, "the rules are broken: the rules") || err != nil {
		t.Errorf("one in another in another: %s, %v", got, err)
	}
	if FromAgent("") != Text(verbatim("")) || Sentences(FromAgent("")) != nil {
		t.Error("nothing is something")
	}
	if FindUnwritten([]byte(FromAgent("x").String())) == "" {
		t.Error("without {{say}} nobody finds it")
	}
}

// A word is no name only because it stands where one could be: the translation would say the opposite.
func TestAPlainWordIsNoName(t *testing.T) {
	languages, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	polish := languages["pl"]
	for _, message := range []string{
		"Nothing was changed.", "nothing was changed", "It is missing.", "it is missing", "It does not run.", "Nobody is missing", "(nothing) was changed", "This was changed: x",
		"They is missing or cannot be used", "/x, nothing was changed", "one-half is missing", "It has no DNS record.", "dpkg has not finished it", "dpkg has not finished curl, nothing", "the data of PostgreSQL are missing in it",
		"Something would not start again: no", "The site is not on the server yet. Nothing was changed.", "Nothing was changed. Apply the keys again.",
	} {
		if got, err := polish.HTML(FromAgent(message)); !strings.HasPrefix(string(got), `<span lang="en"`) || strings.Count(string(got), "<") != 2 || err != nil {
			t.Errorf("%s: %s, %v", message, got, err)
		}
	}
	// Within a sentence as well.
	if got, err := polish.Plain(FromAgent("It is not certain what this site reaches in the network, because nothing was changed. Until that is repaired, the site may not start after a restart of the server.")); !strings.Contains(got, "bo nothing was changed.") || err != nil {
		t.Errorf("%s, %v", got, err)
	}
	for message, want := range map[string]string{
		"/etc/x was changed": "zmieniono /etc/x", "sp-x.service is not running": "sp-x.service nie działa", "fs.protected_hardlinks is missing": "brakuje fs.protected_hardlinks",
		"Redis would not start again: no": "Redis: ponowne uruchomienie by się nie udało: no", "MariaDB would not start again: no": "MariaDB: ponowne uruchomienie by się nie udało: no",
		"dpkg has not finished nginx, php8.4-fpm": "dpkg nie skończył: nginx, php8.4-fpm", "a.example has no DNS record": "nazwa a.example nie ma rekordu DNS",
	} {
		if got, err := polish.Plain(FromAgent(message)); got != want || err != nil {
			t.Errorf("%s: %s, %v, want %s", message, got, err, want)
		}
	}
}

// A language has none of these sentences at first, and one whose English words have changed counts as missing.
func TestALanguageWithoutTheSentencesOfTheAgent(t *testing.T) {
	const message = "It is not certain, because /x is missing. Look again."
	without := agentLanguages(t, ofAgent, "")["pl"]
	some := agentLanguages(t, ofAgent, `{"certain": "Nie ma pewności, bo {reason}. Sprawdź ponownie."}`)["pl"]
	for l, want := range map[*Language]string{
		without: `<span lang="en" dir="ltr">` + message + `</span>`,
		some:    `Nie ma pewności, bo <span lang="en" dir="ltr">/x is missing</span>. Sprawdź ponownie.`,
	} {
		if got, err := l.HTML(FromAgent(message)); string(got) != want || err != nil {
			t.Errorf("%s, %v, want %s", got, err, want)
		}
	}
	if got, err := some.HTML(FromAgent("/x is missing. It is not certain, because x. Look again.")); strings.Contains(string(got), "pewności") || err != nil {
		t.Errorf("one of two is translated: %s, %v", got, err)
	}
	if words, err := without.Plain(Of("p.why", "reason", FromAgent(message))); words != "Nie: "+message || err != nil {
		t.Errorf("within another text: %s, %v", words, err)
	}
}

func TestSentencesOfTheAgentThatNobodyCanFind(t *testing.T) {
	for file, want := range map[string]string{
		`{"a": "**{x}** is missing"}`:   "no bold text",
		`{"a": "run {x}{y} now"}`:       "nothing between them",
		`{"a": "{x}"}`:                  "no words of its own",
		`{"a": "{x}."}`:                 "no words of its own",
		`{"a": "see [this](x) for it"}`: "no bold text",
	} {
		files := with(map[string]string{"en": `{"b": "B"}`})
		files["en/agent.json"] = &fstest.MapFile{Data: []byte(file)}
		if _, err := Load(files); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "agent.a") {
			t.Errorf("%s: %v, want %q", file, err, want)
		}
	}
}

// The words that somebody confirms are the same each time, and those that a page shows are the ones that are signed.
func TestAQuestionWithWordsOfTheAgent(t *testing.T) {
	polish := agentLanguages(t, ofAgent, polishOfAgent)["pl"]
	asks := func() Text {
		return Lines(Of("p.why", "reason", FromAgent("The rules are broken: <b>\n- x.")), FromAgent("/x is missing. Apply it again."))
	}
	question, err := polish.Question(asks())
	again, _ := polish.Question(asks())
	if err != nil || len(question) != 2 || question.String() != again.String() {
		t.Fatalf("%q, %v, and again %q", question, err, again)
	}
	if want := "Nie: " + englishBegins + "<b>␊- x" + apartEnds + ": to psuje reguły.\nBrakuje /x. Zastosuj ponownie."; question.String() != want {
		t.Errorf("%q, want %q", question.String(), want)
	}
	note, err := polish.Note(FromAgent("The rules are broken: <b>."))
	said, _ := polish.Question(Said(note))
	before, _ := polish.Question(FromAgent("The rules are broken: <b>."))
	if err != nil || len(said) != 1 || said[0] != before[0] {
		t.Errorf("as the field of a form it is %q, %v, and was %q", said, err, before)
	}
	if shown := string(question[0].Shown); !strings.Contains(shown, `<span lang="en" dir="ltr">&lt;b&gt;`) {
		t.Errorf("%s", shown)
	}
}

// Each sentence of the program is found as itself. With words in it that could be another sentence, as a site could bring them into an
// error, it can be found as that one with the first one in it. But what is shown always has each word of the message, in the same order.
func TestNothingOfAMessageIsLost(t *testing.T) {
	english, err := loadEnglish(files)
	if err != nil {
		t.Fatal(err)
	}
	// This language has the English words as its own, so what it writes is the message.
	other := &Language{About: About{Tag: "pl", Direction: "ltr"}, entries: map[string]*entry{}, agent: english.agent, between: english.between}
	for key, e := range english.entries {
		own := *e
		own.language = other
		if e.plural != nil {
			rule, _ := pluralOf("pl")
			own.plural = &rule
			own.forms = map[string][]part{"one": e.forms["one"], "few": e.forms["other"], "many": e.forms["other"], "other": e.forms["other"]}
		}
		other.entries[key] = &own
	}
	fill := func(s *sentence, reason string) string {
		var b strings.Builder
		for _, p := range s.parts {
			switch {
			case p.kind == words:
				b.WriteString(p.text)
			case p.text == "reason":
				b.WriteString(reason)
			case p.text == "n":
				b.WriteString(map[string]string{"one": "1", "other": "7"}[s.form])
			case p.text == "time" || strings.HasPrefix(p.text, "time_"):
				b.WriteString("2 Jan 2027, 15:04 UTC")
			default:
				b.WriteString("/x/" + p.text)
			}
		}
		message := b.String()
		if s.small || s.parts[0].kind == value {
			return message
		}
		message, _ = withFirst(message, unicode.ToUpper)
		return message
	}
	if len(english.agent) < 150 {
		t.Fatalf("there are only %d", len(english.agent))
	}
	reasons := []string{"open() failed: no. Nobody knows", `"a"; b: c`, "two\nlines", "x."}
	plain := len(reasons)
	for _, s := range english.agent {
		reasons = append(reasons, fill(s, "x"))
	}
	for _, s := range english.agent {
		hasReason := slices.ContainsFunc(s.parts, func(p part) bool { return p.kind == value && p.text == "reason" })
		for i, reason := range reasons {
			for j, end := range []string{"", ".", ". Apply the keys again."} {
				if j > 0 && i >= plain {
					break
				}
				message := fill(s, reason) + end
				if got, err := other.Plain(FromAgent(message)); got != message || err != nil {
					t.Errorf("%s, %v, and the agent has said %s", got, err, message)
				}
				if said := other.hears(fromAgent{words: message}); i < plain && (len(said) == 0 || said[0].key != s.key || said[0].form != s.form) {
					t.Errorf("%s is not found: %s", s.key, message)
				}
			}
			if !hasReason {
				break // they are all the same
			}
		}
	}
}
