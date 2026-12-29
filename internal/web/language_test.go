package web

import (
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

func TestTheLanguageOfABrowser(t *testing.T) {
	all := []string{"en", "de", "he", "id", "nb", "pl", "pt-BR", "sr-Cyrl", "sr-Latn", "zh-Hans", "zh-Hant"}
	for header, want := range map[string]string{
		"":                               "",
		"pl":                             "pl",
		"pl-PL":                          "pl",
		"PL-pl":                          "pl",
		"pl-PL,pl;q=0.9,en;q=0.8":        "pl",
		"en-US,en;q=0.9,pl;q=0.8":        "en",
		"en;q=0.5, pl;q=0.7":             "pl",
		"en;q=0.5,de;q=0.7,pl;q=0.7":     "de",
		"fr-CH, fr;q=0.9, de ; q = 0.":   "",
		"fr,pl;q=0.1":                    "pl",
		"fr":                             "",
		"fr,*;q=0.1":                     "en",
		"*":                              "en",
		"pl;q=0,en;q=0.1":                "en",
		"pl;q=2,de;q=0.1":                "de",
		"pl;q=NaN,de;q=0.1":              "de",
		"pl;q=x,de":                      "de",
		";q=1,,-,de":                     "de",
		"plx,de":                         "de",
		"pt":                             "pt-BR",
		"pt-br":                          "pt-BR",
		"pt-PT,de;q=0.5":                 "pt-BR",
		"zh":                             "zh-Hans",
		"zh-CN,zh;q=0.9":                 "zh-Hans",
		"zh-SG":                          "zh-Hans",
		"zh-TW,zh;q=0.9":                 "zh-Hant",
		"zh-HK":                          "zh-Hant",
		"zh-Hant-HK":                     "zh-Hant",
		"zh-Hans-HK":                     "zh-Hans",
		"sr":                             "sr-Cyrl",
		"sr-RS":                          "sr-Cyrl",
		"sr-Latn-RS":                     "sr-Latn",
		"sr-ME":                          "sr-Latn",
		"no":                             "nb",
		"nn-NO":                          "nb",
		"iw":                             "he",
		"in-ID":                          "id",
		"de-Latn-DE-1996":                "de",
		strings.Repeat("fr,", 60) + "pl": "", // nobody has so many
	} {
		if got := accepted(header, all); got != want {
			t.Errorf("%q: %q, want %q", header, got, want)
		}
	}
	if got := accepted("zh-TW,de;q=0.5", []string{"en", "de", "zh-Hans"}); got != "de" {
		t.Errorf("Traditional Chinese, and there is only the simplified one: %q", got)
	}
	if got := accepted("sr,de;q=0.5", []string{"en", "de", "sr-Latn"}); got != "sr-Latn" {
		t.Errorf("Serbian, and there is only the Latin one: %q", got)
	}
}

// inTwoLanguages is a panel with English and a made-up language, and somebody who is signed in.
func inTwoLanguages(t *testing.T) (p *panel, other *texts.Language) {
	t.Helper()
	p, other = signedIn(t), anotherLanguage(t)
	p.speaks(texts.English(), other)
	return p, other
}

var languageOfPage = regexp.MustCompile(`<html lang="([^"]*)"`)

func (r response) language() string {
	if m := languageOfPage.FindStringSubmatch(r.body); m != nil {
		return m[1]
	}
	return ""
}

func TestThePagesFollowTheBrowser(t *testing.T) {
	p, other := inTwoLanguages(t)
	look := func(what string, res response, want string) {
		t.Helper()
		if got := res.language(); got != want {
			t.Errorf("%s: %q, want %q: %d %.200s", what, got, want, res.StatusCode, res.body)
		}
		if vary := res.Header.Get("Vary"); vary != "Accept-Language, Cookie" {
			t.Errorf("%s: Vary is %q", what, vary)
		}
	}
	wants := []string{"Accept-Language", "pl-TEST, en;q=0.5"}
	look("a page", p.get("/sites", wants...), other.Tag)
	look("without a wish", p.get("/sites"), "en")
	look("for another one", p.get("/sites", "Accept-Language", "xx"), "en")
	look("an address chooses none", p.get("/sites?lang=pl-test&language=pl-test"), "en")
	look("no such page", p.get("/nothing", wants...), other.Tag)
	look("from another site", p.do("POST", "/logout", url.Values{}, append(wants, "Sec-Fetch-Site", "cross-site")...), other.Tag)
	p.cookie = nil
	look("the sign-in", p.get("/login", wants...), other.Tag)
	look("a wrong sign-in", p.do("POST", "/login", url.Values{"login": {"x"}}, wants...), other.Tag)
	look("a dead link", p.get("/setup/x", wants...), other.Tag)
	again := p.get("/sites", append(wants, "Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate")...)
	look("the page that loads once more", again, other.Tag)
	wantText(t, "the page that loads once more", again, "Ｏｎｅ ｍｏｍｅｎｔ")
	if vary := p.get(p.static.url("app.css")).Header.Get("Vary"); vary != "" {
		t.Errorf("a static file is the same in every language, and has Vary: %s", vary)
	}
}

// What a page loads later stays in its language. Only a GET of htmx can say so, and only for a language that is offered.
func TestAPartOfAPageHasItsLanguage(t *testing.T) {
	p, other := inTwoLanguages(t)
	p.handle("GET /test/part", func(w http.ResponseWriter, r *http.Request) error {
		return p.renderBlock(w, r, "sites_list", "alert", map[string]any{"kind": "info", "text": texts.Of("jobs.none")})
	})
	p.handle("POST /test/part", func(w http.ResponseWriter, r *http.Request) error {
		return p.renderBlock(w, r, "sites_list", "alert", map[string]any{"kind": "info", "text": texts.Of("jobs.none")})
	})
	english, err := texts.English().HTML(texts.Of("jobs.none"))
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := other.HTML(texts.Of("jobs.none"))
	if err != nil {
		t.Fatal(err)
	}
	page := p.get("/sites", "Accept-Language", other.Tag)
	if !strings.Contains(page.body, `<body hx-headers='{"Page-Language":"`+other.Tag+`"}'>`) {
		t.Error("the page does not name its language")
	}
	for what, tt := range map[string]struct {
		method string
		want   template.HTML
		header []string
	}{
		"a part":                     {"GET", foreign, []string{"HX-Request", "true", pageLanguage, other.Tag}},
		"of an English page":         {"GET", english, []string{"HX-Request", "true", pageLanguage, "en", "Accept-Language", other.Tag}},
		"of one that is gone":        {"GET", foreign, []string{"HX-Request", "true", pageLanguage, "xx", "Accept-Language", other.Tag}},
		"without htmx":               {"GET", english, []string{pageLanguage, other.Tag}},
		"what is sent has no choice": {"POST", english, []string{"HX-Request", "true", pageLanguage, other.Tag}},
	} {
		if res := p.do(tt.method, "/test/part", nil, tt.header...); !strings.Contains(res.body, string(tt.want)) {
			t.Errorf("%s: %s", what, res.body)
		}
	}
}

// Whoever confirms something has read it in the language in which he confirms it.
func TestAQuestionIsAnsweredInItsLanguage(t *testing.T) {
	p, b := withPasskey(t)
	other := anotherLanguage(t)
	p.speaks(texts.English(), other)
	done := 0
	act := func(w http.ResponseWriter, _ *http.Request) error {
		done++
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	question := prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
		return texts.Verbatim("It goes!"), true, nil
	})
	p.handle("POST /test/delete", act, destructive("Delete the site"), question)
	p.handle("POST /test/close", act, asks("Close the port"), question)
	in := func(tag, path string, form url.Values) response {
		t.Helper()
		return p.do("POST", path, form, "Accept-Language", tag)
	}
	refused := func(what string, res response, want ...string) {
		t.Helper()
		if done != 0 || res.StatusCode != http.StatusConflict || res.language() != other.Tag || !res.inputs().Has(readField) {
			t.Fatalf("%s: %d in %q, done %d times", what, res.StatusCode, res.language(), done)
		}
		wantText(t, what, res, append(want, "It goes!")...)
	}

	_, signed := p.signQuestion(b, in("en", "/test/delete", url.Values{}))
	refused("a passkey", in(other.Tag, "/test/delete", signed), "ａｎｏｔｈｅｒ ｌａｎｇｕａｇｅ")
	form := in("en", "/test/delete", url.Values{}).form("/test/delete")
	if res := p.do("POST", "/test/delete", with(form, confirmPasskeyField, beginPasskey), "Accept-Language", other.Tag); res.body != `{"ask":true}` {
		t.Errorf("the script gets something to sign: %s", res.body)
	}
	form.Set(codeField, p.code())
	again := in(other.Tag, "/test/delete", form)
	refused("a code", again, "Ｙｏｕｒ ｃｏｄｅ ｗａｓ ｎｏｔ ｕｓｅｄ")
	next := again.form("/test/delete")
	next.Set(codeField, form.Get(codeField))
	if res := in(other.Tag, "/test/delete", next); res.StatusCode != http.StatusNoContent || done != 1 {
		t.Errorf("the same code in the new language: %d %s", res.StatusCode, res.text())
	}

	done = 0
	read := in("en", "/test/close", url.Values{}).form("/test/close")
	again = in(other.Tag, "/test/close", read)
	refused("without a code", again)
	if res := in(other.Tag, "/test/close", again.form("/test/close")); res.StatusCode != http.StatusNoContent || done != 1 {
		t.Errorf("without a code, once more: %d %s", res.StatusCode, res.text())
	}
}

func with(form url.Values, name, value string) url.Values {
	other := url.Values{}
	for key, values := range form {
		other[key] = values
	}
	other.Set(name, value)
	return other
}

// A page tells screen readers and translators of pages which of its words are English in every language.
func TestWhatIsEnglishIsMarked(t *testing.T) {
	p, other := inTwoLanguages(t)
	p.createSite("domain", "a.example", "kind", "static")
	p.finish("failed", "nginx says <no>.")
	const marked = `<span lang="en" dir="ltr">nginx says &lt;no&gt;.</span>`
	path := "/jobs/1"
	if page := p.get(path, "Accept-Language", other.Tag); !strings.Contains(page.body, marked) {
		t.Errorf("the message is not marked: %s", page.text())
	}
	if page := p.get(path); strings.Contains(page.body, `<span lang=`) || !strings.Contains(page.text(), "nginx says <no>.") {
		t.Errorf("an English page needs no mark: %s", page.text())
	}
	for path, want := range map[string]string{
		"/docs":    "Ｔｈｅ ｄｏｃｕｍｅｎｔａｔｉｏｎ ｉｓ ｉｎ Ｅｎｇｌｉｓｈ.",
		"/account": `hreflang="en" title="Ｔｈｅ ｄｏｃｕｍｅｎｔａｔｉｏｎ ｉｓ ｉｎ Ｅｎｇｌｉｓｈ"`,
	} {
		if page := p.get(path, "Accept-Language", other.Tag); !strings.Contains(page.body, want) {
			t.Errorf("%s in another language does not say that the documentation is English", path)
		}
		if page := p.get(path).body; strings.Contains(page, "The documentation is in English") {
			t.Errorf("%s in English says so as well", path)
		}
	}
}

// Whatever is wrong with a translation costs neither the panel nor a page.
func TestABrokenLanguageIsEnglish(t *testing.T) {
	p := signedIn(t)
	tries := 0
	choice := texts.Choice{About: texts.About{Tag: "xx"}, Ready: func() (*texts.Language, error) { tries++; return nil, errors.New("p.x is missing") }}
	p.languages = append(p.languages, offer{choice.About, sync.OnceValue(func() *spoken { return makeReady(p.static, choice, p.Log) })})
	for range 2 {
		if page := p.get("/sites", "Accept-Language", "xx"); page.StatusCode != 200 || page.language() != "en" {
			t.Errorf("%d in %q", page.StatusCode, page.language())
		}
	}
	if log := p.log.String(); tries != 1 || strings.Count(log, "p.x is missing") != 1 {
		t.Errorf("%d tries, and the log: %s", tries, log)
	}

	other := anotherLanguage(t)
	p.speaks(texts.English(), other)
	delete(p.languages[1].ready().pages, "sites_list")
	if page := p.get("/sites", "Accept-Language", other.Tag); page.StatusCode != 200 || page.language() != "en" || !strings.Contains(p.log.String(), "a page is in English") {
		t.Errorf("without one page: %d in %q", page.StatusCode, page.language())
	}
	delete(p.languages[0].ready().pages, "sites_list")
	if page := p.get("/sites", "Accept-Language", other.Tag); page.StatusCode != 500 || page.language() != other.Tag {
		t.Errorf("without the English one: %d in %q", page.StatusCode, page.language())
	}
}

// Only what is finished is offered, and what somebody names for a trial.
func TestWhichLanguagesAreOffered(t *testing.T) {
	choices, err := texts.Choices()
	if err != nil {
		t.Fatal(err)
	}
	var log syncBuffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	tags := func(unfinished ...string) (tags []string) {
		for _, o := range offers(loadStatic(), unfinished, logger) {
			tags = append(tags, o.Tag)
		}
		return tags
	}
	var finished, all []string
	for _, c := range choices {
		if all = append(all, c.Tag); c.Finished {
			finished = append(finished, c.Tag)
		}
	}
	if got := strings.Join(tags(), " "); got != strings.Join(finished, " ") || finished[0] != "en" || log.String() != "" {
		t.Errorf("offered are %s, finished %s; the log: %s", got, finished, log.String())
	}
	if got := strings.Join(tags(all...), " "); got != strings.Join(all, " ") {
		t.Errorf("with all that are not finished: %s, want %s", got, all)
	}
	if got := strings.Join(tags("xx"), " "); got != strings.Join(finished, " ") || !strings.Contains(log.String(), "does not have this language") {
		t.Errorf("with one that is not there: %s; the log: %s", got, log.String())
	}
}

// Several people at the same time get their own languages, also if none was used before.
func TestTwoLanguagesAtTheSameTime(t *testing.T) {
	p, other := inTwoLanguages(t)
	var all sync.WaitGroup
	for i := range 12 {
		tag := []string{"en", other.Tag}[i%2]
		path := []string{"/sites", "/jobs", "/account"}[i%3]
		r := httptest.NewRequestWithContext(t.Context(), "GET", path, nil)
		r.Header.Set("Accept-Language", tag)
		r.AddCookie(p.cookie)
		all.Go(func() {
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			if page := (response{body: w.Body.String()}); w.Code != 200 || page.language() != tag {
				t.Errorf("%s in %s: %d in %q", path, tag, w.Code, page.language())
			}
		})
	}
	all.Wait()
}

// accountIn returns what a page of the panel is in for the account that is signed in, whatever the browser wants.
func (p *panel) accountIn(accept string) string {
	return p.get("/account", "Accept-Language", accept).language()
}

func TestTheLanguageOfAnAccount(t *testing.T) {
	p, other := inTwoLanguages(t)
	choose := func(tag string) response { return p.post("/account/language", "language", tag) }
	page := p.get("/account", "Accept-Language", "fr")
	if row := page.rowOf("Language"); row != "As the browser Change" {
		t.Errorf("before anybody has chosen: %q", row)
	}
	var tags []string
	for n := range page.nodes() {
		if n.Data == "option" {
			tags = append(tags, attr(n, "value"))
		}
		if n.Data == "select" && has(n, "required") {
			t.Error("a browser does not send the choice that has no value")
		}
	}
	if !slices.Equal(tags, []string{"", "en", other.Tag}) {
		t.Errorf("to choose from: %q", tags)
	}

	res := choose(other.Tag)
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	said := p.get(res.Header.Get("Location"))
	wantText(t, "after the choice", said, "Ｌａｎｇｕａｇｅ ｃｈａｎｇｅｄ.", other.Name+" (ｎｏｔ ｆｉｎｉｓｈｅｄ)")
	p.wantAudit("admin | account.language | admin | " + clientIP + " | ok")
	if got := p.accountIn("en"); got != other.Tag {
		t.Errorf("the choice counts more than the browser, and the page is in %q", got)
	}
	if got := p.get("/nothing", "Accept-Language", "en").language(); got != other.Tag {
		t.Errorf("an error is in %q", got)
	}

	// It belongs to the account: another one has its own at the same time, and it is there after the next sign-in.
	mine := p.cookie
	totp := p.totp
	p.account("bob")
	p.signIn()
	bobs := p.cookie
	if got := p.accountIn(""); got != "en" {
		t.Errorf("another account has %q", got)
	}
	p.cookie = mine
	if got := p.accountIn("en"); got != other.Tag {
		t.Errorf("the first account has %q", got)
	}
	p.login, p.totp = "admin", totp
	p.signIn()
	if got := p.accountIn("en"); got != other.Tag {
		t.Errorf("after the next sign-in: %q", got)
	}
	p.post("/logout")
	if got := p.get("/login", "Accept-Language", "en").language(); got != "en" {
		t.Errorf("whoever has signed out gets the language of the browser, and not %q", got)
	}

	p.cookie = bobs
	for name, res := range map[string]response{"unknown": choose("xx"), "a kind of it": choose("EN"), "none": p.post("/account/language")} {
		if res.StatusCode != http.StatusUnprocessableEntity || res.errorAt("language") != "The panel does not have this language. Choose another one." {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	choose("en")
	if got := p.accountIn(other.Tag); got != "en" {
		t.Errorf("English for a browser that wants another one: %q", got)
	}
	choose("")
	if got := p.accountIn(other.Tag); got != other.Tag {
		t.Errorf("as the browser: %q", got)
	}
}

// The link of root for lost access takes everything else, but the language stays that of the account.
func TestAResetKeepsTheLanguage(t *testing.T) {
	p, other := inTwoLanguages(t)
	p.post("/account/language", "language", other.Tag)
	token, err := p.Auth.CreateSetupToken(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := p.Auth.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	p.totp = pending.TOTP
	if _, _, err := p.Auth.RedeemSetupToken(t.Context(), token, "admin", goodPassword, p.code()); err != nil {
		t.Fatal(err)
	}
	p.signIn()
	if got := p.accountIn("en"); got != other.Tag {
		t.Errorf("after a reset: %q", got)
	}
}

// A version of the panel can lack a language that somebody has chosen in another one.
func TestAChosenLanguageThatIsGone(t *testing.T) {
	p, other := inTwoLanguages(t)
	p.post("/account/language", "language", other.Tag)
	languages := p.languages
	p.speaks(texts.English())
	page := p.get("/account")
	if page.StatusCode != 200 || page.language() != "en" || page.rowOf("Language") != "" {
		t.Errorf("only English is left: %d in %q, with the row %q", page.StatusCode, page.language(), page.rowOf("Language"))
	}
	p.languages = append(p.languages, offer{texts.About{Tag: "yy", Name: "Y", Finished: true}, languages[1].ready})
	if row := p.get("/account").rowOf("Language"); row != "As the browser Change" {
		t.Errorf("others are left: %q", row)
	}
	p.languages = languages
	if got := p.accountIn("en"); got != other.Tag {
		t.Errorf("it is back: %q", got)
	}
}

// From right to left, but for what is the same everywhere.
func TestALanguageFromRightToLeft(t *testing.T) {
	p := signedIn(t)
	other, err := makeUpLanguage("rtl")
	if err != nil {
		t.Fatal(err)
	}
	p.speaks(texts.English(), other)
	p.createSite("domain", "a.example", "kind", "static")
	p.finish(store.JobSucceeded, "")
	path := sitePath(p.site()) + "/settings"
	page := p.get(path, "Accept-Language", other.Tag)
	if !strings.Contains(page.body, `<html lang="pl-test" dir="rtl">`) {
		t.Errorf("the page: %.200s", page.body)
	}
	if docs := p.get("/docs", "Accept-Language", other.Tag); !strings.Contains(docs.body, "<bdi>"+testVersion+"</bdi>") {
		t.Error("a value has no direction of its own")
	}
	typed := 0
	for n := range page.nodes() {
		if attr(n, "type") == "text" || n.Data == "textarea" {
			if typed++; attr(n, "dir") != "auto" {
				t.Errorf("the field %s has the direction %q", attr(n, "name"), attr(n, "dir"))
			}
		}
	}
	if english := p.get(path); typed == 0 || strings.Contains(english.body, "dir=") && !strings.Contains(english.body, `lang="en" dir="ltr"`) || strings.Contains(english.body, "<bdi>") {
		t.Errorf("%d fields; the English page: %.200s", typed, english.body)
	}
	p.cookie = nil
	if again := p.get("/", "Accept-Language", other.Tag, "Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate"); !strings.Contains(again.body, `<html lang="pl-test" dir="rtl">`) {
		t.Errorf("the page that loads once more: %.200s", again.body)
	}
}
