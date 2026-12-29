package web

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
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
		"sr-Cyrl-ME":                     "sr-Cyrl",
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
	// A language that is refused, or wanted less, is not one of all others, also if it is the fallback.
	for header, want := range map[string]string{
		"en;q=0,*;q=0.9,pl;q=0.5":    "pl",
		"en;q=0,*":                   "pl",
		"*,en;q=0":                   "pl",
		"en-US;q=0,*":                "pl",
		"en;q=0.1,*;q=0.9,pl;q=0.5":  "pl",
		"en;q=0.1,*;q=0.9":           "pl",
		"pl-PL;q=0.1,en;q=0,*;q=0.9": "pl",
		"pl;q=0,*":                   "en",
		"pl;q=0,en;q=0,*":            "",
		"en;q=0":                     "",
		"en;q=0,en-GB,pl;q=0.5":      "pl",
		"en-GB;q=0,en":               "en",
		"*;q=0,pl;q=0.5":             "pl",
		"*;q=0":                      "",
	} {
		if got := accepted(header, []string{"en", "pl"}); got != want {
			t.Errorf("%q, with English and Polish: %q, want %q", header, got, want)
		}
	}
	for _, refused := range []string{"pt", "pt-BR"} {
		if got := accepted("en;q=0,"+refused+";q=0,*", []string{"en", "pt-BR", "de"}); got != "de" {
			t.Errorf("without %s: %q", refused, got)
		}
	}
	if got := accepted("en;q=0,zh;q=0,*", []string{"en", "zh-Hant"}); got != "" {
		t.Errorf("no Chinese, in no script: %q", got)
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
	const otherLanguage, changed = "ａｎｏｔｈｅｒ ｌａｎｇｕａｇｅ", "ｈａｓ ｃｈａｎｇｅｄ"
	for id, want := range map[string]string{questionID(texts.English(), "It went."): otherLanguage, questionID(other, "It went."): changed, "xx-1": changed, "1": changed} {
		refused(id, in(other.Tag, "/test/delete", url.Values{readField: {id}}), want)
	}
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
	const mark = `<span lang="en" dir="ltr">`
	p, other := inTwoLanguages(t)
	p.createSite("domain", "a.example", "kind", "static")
	p.finish(store.JobFailed, "nginx says <no>.")
	p.handle("GET /test/error", func(http.ResponseWriter, *http.Request) error {
		return &statusError{http.StatusConflict, texts.OnlyEnglish("Words of the program.")}
	})
	old := fmt.Sprintf("/jobs/%d", p.createJob("Paint the site"))
	restoring := newBackupPanel(t)
	restoring.speaks(texts.English(), other)
	restoring.lose()
	restoring.confirm(restoring.panel.change(restoring.get(missingPath), missingPath))
	restoring.finish(store.JobFailed, "the agent says no")
	for what, tt := range map[string]struct {
		p            *panel
		method, path string
		other        []string // on the page in another language
	}{
		"a job":             {p, "GET", "/jobs/1", []string{`<p class="message">` + mark + `nginx says &lt;no&gt;.</span></p>`}},
		"a job from before": {p, "GET", old, []string{"<h1>" + mark + "Paint the site</span>"}},
		"the list of jobs":  {p, "GET", "/jobs", []string{`<a href="` + old + `">` + mark, `<a href="/jobs/1">Ｃｒｅａｔｅ a.example</a>`}},
		"an error":          {p, "GET", "/test/error", []string{mark + "Words of the program.</span>"}},
		"a failed restore":  {restoring.panel, "GET", missingPath, []string{`<p class="message mb-0">` + mark + `the agent says no</span></p>`}},
		"the audit log":     {p, "GET", "/server/audit", []string{`<td lang="en"><code>login</code></td>`, `<td lang="en">ok</td>`}},
	} {
		page := tt.p.do(tt.method, tt.path, nil, "Accept-Language", other.Tag)
		for _, want := range tt.other {
			if page.language() != other.Tag || !strings.Contains(page.body, want) {
				t.Errorf("%s, in %q: there is no %s: %s", what, page.language(), want, page.text())
			}
		}
		if page := tt.p.do(tt.method, tt.path, nil); page.language() != "en" || strings.Contains(page.body, "<span lang=") {
			t.Errorf("%s: an English page needs no mark: %s", what, page.text())
		}
	}
}

// Whatever is wrong with a translation costs neither the panel nor a page.
func TestABrokenLanguageIsEnglish(t *testing.T) {
	p := signedIn(t)
	tries := 0
	choice := texts.Choice{About: texts.About{Tag: "xx"}, Ready: func() (*texts.Language, error) { tries++; return nil, errors.New("p.x is missing") }}
	p.languages = append(p.languages, offer{choice.About, sync.OnceValue(func() *spoken { return makeReady(choice, p.Log) })})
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
	without := maps.Clone(p.languages[1].ready().pages)
	delete(without, "sites_list")
	p.languages[1].ready().pages = without
	for range 2 {
		if page := p.get("/sites", "Accept-Language", other.Tag); page.StatusCode != 200 || page.language() != "en" || strings.Count(p.log.String(), "a page is in English") != 1 {
			t.Errorf("without one page: %d in %q, and the log: %s", page.StatusCode, page.language(), p.log.String())
		}
	}
	delete(p.languages[0].ready().pages, "sites_list")
	if page := p.get("/sites", "Accept-Language", other.Tag); page.StatusCode != 500 || page.language() != other.Tag {
		t.Errorf("without the English one: %d in %q", page.StatusCode, page.language())
	}
}

// Only what is finished is offered. There is one way to a language that is not: its tag in the environment of the service.
func TestWhichLanguagesAreOffered(t *testing.T) {
	made := map[string]int{}
	choices := []texts.Choice{{About: texts.English().About, Ready: func() (*texts.Language, error) { return texts.English(), nil }}}
	for _, about := range []texts.About{{Tag: "de", Finished: true}, {Tag: "xx"}, {Tag: "yy"}} {
		choices = append(choices, texts.Choice{About: about, Ready: func() (*texts.Language, error) {
			made[about.Tag]++
			return anotherLanguage(t), nil
		}})
	}
	for _, tt := range []struct {
		unfinished []string
		want, log  string
	}{
		{nil, "en de", ""},
		{[]string{"yy"}, "en de yy", ""},
		{[]string{"en", "de"}, "en de", ""},
		{[]string{"zz", "xx"}, "en de xx", "tag=zz"},
	} {
		var log syncBuffer
		var tags []string
		for _, o := range offers(choices, tt.unfinished, slog.New(slog.NewTextHandler(&log, nil))) {
			tags = append(tags, o.Tag)
		}
		if got := strings.Join(tags, " "); got != tt.want || (log.String() == "") != (tt.log == "") || !strings.Contains(log.String(), tt.log) {
			t.Errorf("with %q: %s, want %s; the log: %s", tt.unfinished, got, tt.want, log.String())
		}
	}
	if len(made) != 0 {
		t.Errorf("nobody has used one yet, and these are made: %v", made)
	}

	p := signedIn(t)
	p.languages = offers(choices, nil, p.Log)
	for range 2 {
		for _, wish := range [][]string{{"Accept-Language", "xx"}, {"HX-Request", "true", pageLanguage, "xx"}} {
			if page := p.get("/sites", wish...); page.language() != "en" {
				t.Errorf("%q gives one that is not finished", wish)
			}
		}
		if page := p.get("/sites", "Accept-Language", "de"); page.language() != "pl-test" { // which the choice above returns
			t.Errorf("the finished one: %q", page.language())
		}
	}
	if made["de"] != 1 || len(made) != 1 {
		t.Errorf("made are %v, want one of them once", made)
	}
}

// A language takes memory, so nobody makes one with a request that does not show it.
func TestALanguageIsMadeForAPageThatShowsIt(t *testing.T) {
	p, other := inTwoLanguages(t)
	made := 0
	whole := p.languages[1].ready
	p.languages[1].ready = func() *spoken { made++; return whole() }
	mine := p.cookie
	p.cookie = nil
	p.get(p.static.url("app.css"), "Accept-Language", other.Tag)
	if page := p.get("/login", "HX-Request", "true", pageLanguage, other.Tag); page.language() != "en" {
		t.Errorf("only the browser counts before the sign-in, and the page is in %q", page.language())
	}
	if made != 0 {
		t.Errorf("made %d times", made)
	}
	p.cookie = mine
	if page := p.get("/static/nothing", "Accept-Language", other.Tag); page.StatusCode != 404 || page.language() != other.Tag || made != 1 {
		t.Errorf("the error of a static file: %d in %q, made %d times", page.StatusCode, page.language(), made)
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
	p.wantAudit("admin | account.language | admin: pl-test | " + clientIP + " | ok")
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
	p.wantAudit("bob | account.language | bob: as the browser | " + clientIP + " | ok")
	if got := p.accountIn(other.Tag); got != other.Tag {
		t.Errorf("as the browser: %q", got)
	}
}

// Whoever has a session and no code must not keep the owner from confirming anything by changing the language again and again.
func TestTheLanguageDoesNotChangeAllTheTime(t *testing.T) {
	p, other := inTwoLanguages(t)
	third, err := makeUpLanguage("rtl")
	if err != nil {
		t.Fatal(err)
	}
	third.Tag = "xx"
	p.speaks(texts.English(), other, third)
	p.now = func() time.Time { return p.time }
	choose := func(tag string) int { return p.post("/account/language", "language", tag).StatusCode }
	for i := range maxLanguageChanges + 1 { // the same again is no change
		if status := choose(""); status != http.StatusSeeOther {
			t.Fatalf("%d: %d", i, status)
		}
	}
	tags, first := []string{"xx", "en", other.Tag}, p.time
	for i := range maxLanguageChanges {
		if status := choose(tags[i%3]); status != http.StatusSeeOther {
			t.Fatalf("change %d: %d", i, status)
		}
		p.time = p.time.Add(time.Second)
	}
	before := len(p.audited())
	for range 3 {
		res := p.post("/account/language", "language", "xx")
		if res.StatusCode != http.StatusTooManyRequests || res.language() != other.Tag || !strings.Contains(res.errorAt("language"), "ｃｈｏｏｓｅ Ｅｎｇｌｉｓｈ") {
			t.Errorf("one more: %d in %q: %s", res.StatusCode, res.language(), res.errorAt("language"))
		}
	}
	if got := len(p.audited()); got != before {
		t.Errorf("%d entries in the audit log for what was not done", got-before)
	}
	// Whoever cannot read the language that he has got gets out of it.
	for _, tag := range []string{"en", "", "en", ""} {
		if status := choose(tag); status != http.StatusSeeOther {
			t.Errorf("back to %q: %d", tag, status)
		}
	}
	if status := choose(other.Tag); status != http.StatusTooManyRequests {
		t.Errorf("into another one after that: %d", status)
	}
	mine := p.cookie
	p.account("bob")
	p.signIn()
	if status := choose(other.Tag); status != http.StatusSeeOther {
		t.Errorf("another account: %d", status)
	}
	p.cookie, p.time = mine, first.Add(languageChangePeriod+5*time.Second) // the ways back count as well
	if status := choose(other.Tag); status != http.StatusSeeOther {
		t.Errorf("ten minutes after the first ones: %d", status)
	}
}

// Requests at the same time do not get past the limit, and neither does a script that only goes back and forth between the ways out.
func TestTheLimitOfTheLanguage(t *testing.T) {
	var c languageChanges
	now := time.Now()
	take := func(tag string, times int) int {
		var all sync.WaitGroup
		var ok atomic.Int64
		for range times {
			all.Go(func() {
				if _, is := c.begin(1, tag, now); is {
					ok.Add(1)
				}
			})
		}
		all.Wait()
		return int(ok.Load())
	}
	if got := take("pl", 2*maxLanguageChanges); got != maxLanguageChanges {
		t.Errorf("%d changes, want %d", got, maxLanguageChanges)
	}
	if got := take("en", maxLanguageReturns) + take("", maxLanguageReturns); got != maxLanguageReturns-maxLanguageChanges {
		t.Errorf("%d ways back, want %d", got, maxLanguageReturns-maxLanguageChanges)
	}
}

// Only what was stored counts.
func TestAChangeOfTheLanguageThatFails(t *testing.T) {
	p, other := inTwoLanguages(t)
	p.now = func() time.Time { return p.time }
	send := func(ctx context.Context, tag string) int {
		r := httptest.NewRequestWithContext(ctx, "POST", "/account/language", strings.NewReader(url.Values{"language": {tag}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(p.cookie)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code
	}
	session := p.session()
	broken, err := store.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	broken.Close()
	usual := p.Auth
	for range 3 {
		// The session is known, and then nothing can be stored.
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/account/language", nil)
		r.PostForm = url.Values{"language": {other.Tag}}
		r = r.WithContext(context.WithValue(r.Context(), visitKey{}, &visit{session: session, spoken: p.languages[0].ready()}))
		p.Auth = auth.NewWeak(broken, p.now, rand.Reader)
		if err := p.changeLanguage(httptest.NewRecorder(), r); err == nil {
			t.Fatal("it was stored in a database that is closed")
		}
	}
	p.Auth = usual
	if left := len(p.languageChanges.times[session.UserID]); left != 0 {
		t.Errorf("%d changes count that were not stored", left)
	}

	codes := make([]int, 20)
	var all sync.WaitGroup
	for i := range codes {
		all.Go(func() { codes[i] = send(t.Context(), other.Tag) })
	}
	all.Wait()
	stored := 0
	for _, entry := range p.audited() {
		if strings.Contains(entry, "account.language") {
			stored++
		}
	}
	if stored < 1 || stored > len(codes) || len(p.languageChanges.times[session.UserID]) != stored {
		t.Errorf("%d were stored at the same time, and %d count: %v", stored, len(p.languageChanges.times[session.UserID]), codes)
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
	if got := p.accountIn("yy, en;q=0.5"); got != other.Tag { // which the one with this tag returns
		t.Errorf("the browser wants one that is there: %q", got)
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
