package texts

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode"
	"unicode/utf8"
)

const (
	ofAgent = `{
  "missing": "{what} is missing",
  "missing_users": "{what} is missing for the user {user}",
  "certain": "It is not certain, because {reason}. Look again.",
  "broken": "the rules are broken: {reason}",
  "gone": "somebody has removed the rules. They come back",
  "apply": "Apply it again.",
  "php": "PHP {version} is not installed",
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
  "php": "brak PHP {version}",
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
		// A name begins it in English alone.
		"PHP 8.4 is not installed.": "Brak PHP 8.4.", "PHP 8.4 is not installed": "brak PHP 8.4", "/x is missing. PHP 8.4 is not installed": "Brakuje /x. Brak PHP 8.4",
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
		"x", ".", "is missing", " is missing", "/x is missing now", "now: /x is missing", "the file /x is missing", "/x\nis missing", "/x is missing\n/y is there", "/x is missing\n\n/y is missing",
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

// What a value is called says what it can be. These are refusals and failures in the files of the program.
func TestValuesOfTheAgent(t *testing.T) {
	languages, err := program()
	if err != nil {
		t.Fatal(err)
	}
	polish := languages["pl"]
	for message, want := range map[string]string{
		// The reference to the log of the agent is at the end of each failure.
		"cannot set up Redis, save it again (reference QWERTZUI)": "nie można skonfigurować Redisa, zapisz go ponownie (oznaczenie w logu: QWERTZUI)",
		"Nobody knows this (reference QWERTZUI).":                 "[Nobody knows this] (oznaczenie w logu: QWERTZUI).",
		"the log cannot be read (reference QWERTZUI).":            "Nie da się odczytać logu (oznaczenie w logu: QWERTZUI).",
		"the disk with /var has only 1.5 GB free and this needs about 20.0 GB; 2.0 GB have to stay free for the sites and databases. Make room or use a larger disk":           "na dysku z /var jest tylko 1,5\u00a0GB wolnego miejsca, a potrzeba około 20,0\u00a0GB; 2,0\u00a0GB musi zostać wolne dla witryn i baz danych. Zwolnij miejsce albo użyj większego dysku",
		"the backup got no further for 5 minutes and was given up. Something in the files may keep it waiting, such as a pipe in the place of a file, or the line is too slow": "tworzenie kopii zapasowej nie posunęło się przez 5 minut i zostało przerwane. Może je wstrzymywać coś w plikach, na przykład potok w miejscu pliku, albo łącze jest za wolne",
		// Each on a line of its own.
		"the site was not deleted, because its last backup failed: no\nIf its data can go, root can delete it without one: sudo simple-panel site delete a.example --without-backup (reference QWERTZUI)":                                                          "witryna nie została usunięta, bo nie udało się utworzyć jej ostatniej kopii zapasowej: [no]\nJeśli jej dane mogą zniknąć, root może ją usunąć bez kopii: sudo simple-panel site delete a.example --without-backup (oznaczenie w logu: QWERTZUI)",
		"PHP 8.4 has the extension gd now, but some sites still run as before. Restart their PHP on the page Server:\n- a.example: PHP-FPM rejected the configuration: bad\n- b.example, c.example and 3 more: not restarted, because a.example did not come back": "PHP 8.4 ma teraz rozszerzenie gd, ale jeszcze nie każda witryna działa w ten sposób. Uruchom ponownie ich PHP na stronie Serwer:\n- a.example: PHP-FPM odrzuca konfigurację: [bad]\n- b.example, c.example i jeszcze 3: nie uruchomiono ponownie, bo PHP witryny a.example nie uruchomiło się z powrotem",
		// What a cause can be, and where apt has given none.
		"the SSH server has no file with its PID (stat /run/sshd.pid: no such file or directory), so nobody can tell which configuration it has read. Remove PidFile from its configuration, and run \"sudo simple-panel setup\", which looks at what else its files change. If it has nothing against it, restart it while you keep a session open": "serwer SSH nie ma pliku ze swoim PID ([stat /run/sshd.pid: no such file or directory]), więc nie wiadomo, którą konfigurację wczytał. Usuń PidFile z jego konfiguracji i wykonaj „sudo simple-panel setup”, które sprawdza, co jeszcze zmieniają jego pliki. Jeśli nie ma zastrzeżeń, uruchom serwer SSH ponownie, zostawiając jedną sesję otwartą",
		"the site was not changed, because the rules for what it reaches in the network could not be made: MariaDB refused it: ERROR 1227 (42000)":                                                                                                                                                                                                   "witryna nie została zmieniona, bo nie udało się utworzyć jej reguł sieciowych: MariaDB odmówiła: [ERROR 1227 (42000)]",
		"cannot install PHP 8.4": "nie można zainstalować (PHP 8.4)", "cannot install PHP 8.4 (reference QWERTZUI)": "nie można zainstalować (PHP 8.4) (oznaczenie w logu: QWERTZUI)",
		"cannot repair PHP 8.4 (reference QWERTZUI)": "nie można naprawić (PHP 8.4) (oznaczenie w logu: QWERTZUI)",
		"cannot remove PHP 8.4 (reference QWERTZUI)": "nie można usunąć PHP 8.4 (oznaczenie w logu: QWERTZUI)",
		"Redis cache does not start: bad":            "Redis cache się nie uruchamia: [bad]",
		// What follows a script that hangs.
		"The installation has said nothing for 30 minutes. It goes on, but nothing else waits for it any more. This is running: /x/postinst configure, which waits for: systemctl restart x. The page Server shows what becomes of it. As long as it is at work, a restart of the server or of the agent waits for it for up to 15 minutes": "Instalacja nie odzywa się już 30 minut. Trwa dalej, ale nic innego już na to nie czeka. Działa teraz: [/x/postinst configure], co czeka na: [systemctl restart x]. Strona Serwer pokazuje, co się z tym dzieje. Dopóki to trwa, ponowne uruchomienie serwera albo agenta czeka na to do 15 minut",
		// What can be installed, and packages with their versions.
		"the extension gd for PHP 8.4 was not installed, because apt also needs this for it: libgd3 2.3.3-13, php8.4-common 8.4.29-1+0~20. Install the updates on the page Server first, or finish there what was cut off, and then try this again": "rozszerzenie gd dla PHP 8.4: instalacja się nie odbyła, bo apt potrzebuje do tego jeszcze: libgd3 2.3.3-13, php8.4-common 8.4.29-1+0~20. Najpierw zainstaluj aktualizacje na stronie Serwer albo dokończ tam to, co zostało przerwane, a potem spróbuj ponownie",
		"PHP 8.4 was not installed completely, because MariaDB is needed right now: a backup is running. Its packages would restart it, so try again once that has ended":                                                                           "PHP 8.4: instalacja nie została dokończona, bo MariaDB jest teraz potrzebna: trwa tworzenie kopii zapasowej. Jej pakiety uruchomiłyby ją ponownie, więc spróbuj, gdy to się skończy",
		"the server was not restarted, because packages are being installed or removed. Try again once that has ended. If you want to restart the whole server nevertheless, run on the server: sudo systemctl reboot":                                            "serwer nie został uruchomiony ponownie, bo trwa instalowanie albo usuwanie pakietów. Spróbuj ponownie, gdy to się skończy. Jeśli mimo to chcesz ponownie uruchomić cały serwer, wykonaj na serwerze: sudo systemctl reboot",
	} {
		got, err := polish.HTML(FromAgent(message))
		if shown := strings.NewReplacer(`<span lang="en" dir="ltr">`, "[", "</span>", "]").Replace(string(got)); shown != want || err != nil {
			t.Errorf("%s:\n%s, %v, want\n%s", message, shown, err, want)
		}
	}
	for _, message := range []string{
		"cron was not restarted, because nobody wants it", // no database server
		"nobody was created in the meantime", "the disk with /var has only much free; 2.0 GB have to stay free for the sites and databases. Make room or use a larger disk",
		"the backup got no further for ever and was given up. Something in the files may keep it waiting, such as a pipe in the place of a file, or the line is too slow",
		"Jeśli", "If its data can go, root can delete it without one: ask somebody", "apt would also remove what you need", "the log cannot be read\n\nthe log cannot be read",
	} {
		if got, err := polish.HTML(FromAgent(message)); !strings.HasPrefix(string(got), `<span lang="en"`) || strings.Count(string(got), "<") != 2 || err != nil {
			t.Errorf("%s: %s, %v", message, got, err)
		}
	}
}

// A word is no name only because it stands where one could be: the translation would say the opposite.
func TestAPlainWordIsNoName(t *testing.T) {
	languages, err := program()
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

// The large letter that a page wants is that of the language.
func TestTheLargeLetterOfALanguage(t *testing.T) {
	languages, err := program()
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	for _, l := range languages {
		said[l.Tag], err = l.Plain(FromAgent("The request is too long."))
		if first, _ := utf8.DecodeRuneInString(said[l.Tag]); err != nil || !unicode.IsUpper(first) {
			t.Errorf("%s: %s, %v", l.Tag, said[l.Tag], err)
		}
	}
	if !strings.HasPrefix(said["tr"], "İstek ") || said["pl"] == said["en"] {
		t.Errorf("%q", said)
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
	t.Parallel() // it takes long with the race detector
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
	samples := map[string]string{"time": "2 Jan 2027, 15:04 UTC", "size": "1.5 GB", "span": "5 minutes", "command": "sudo x --y z", "packages": "x 1.2-3, y1", "thing": "the extension x for PHP 8.4", "site": "x.example", "server": "PostgreSQL"}
	fill := func(s *sentence, reason string) string {
		var b strings.Builder
		for _, p := range s.parts {
			switch kind, _, _ := strings.Cut(p.text, "_"); {
			case p.kind == words:
				b.WriteString(p.text)
			case kind == "reason":
				b.WriteString(reason)
			case samples[kind] != "":
				b.WriteString(samples[kind])
			case p.text == "n":
				b.WriteString(map[string]string{"one": "1", "other": "7"}[s.form])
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
	all := slices.Concat(slices.Collect(maps.Values(english.agent))...)
	if len(all) < 150 {
		t.Fatalf("there are only %d", len(all))
	}
	reasons := []string{"open() failed: no. Nobody knows", `"a"; b: c`, "two\nlines", "x."}
	plain := len(reasons)
	for _, s := range all {
		reasons = append(reasons, fill(s, "x"))
	}
	for k, s := range all {
		hasReason := slices.ContainsFunc(s.parts, func(p part) bool { return p.kind == value && strings.HasPrefix(p.text, "reason") })
		for i, reason := range reasons {
			if i >= plain && (i+k)%16 != 0 { // each sentence is in some of the others, and has some in it
				continue
			}
			for j, end := range []string{"", ".", ". Apply the keys again."} {
				if j > 0 && i >= plain {
					break
				}
				message := fill(s, reason) + end
				if got, err := other.Plain(FromAgent(message)); !strings.EqualFold(got, message) || err != nil { // the page can want a large letter
					t.Errorf("%s, %v, and the agent has said %s", got, err, message)
				}
				if said := other.hears(fromAgent{words: message}); i < plain && j < 2 && (len(said) == 0 || said[0].key != s.key || said[0].form != s.form) {
					t.Errorf("%s is not found: %s", s.key, message)
				}
			}
			if !hasReason {
				break // they are all the same
			}
		}
	}
}
