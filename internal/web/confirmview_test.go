package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The audit log, the signature of a passkey and Destroys go by the English name of an action, which is the title in English.
func TestEveryActionHasItsTitle(t *testing.T) {
	used := map[string]bool{}
	for _, rt := range newPanel(t).routes {
		for _, name := range append([]string{rt.destructive + rt.asks}, rt.mayAsk...) {
			if name == "" {
				continue
			}
			used[name] = true
			if title, ok := actionTexts[name]; !ok || texts.InEnglish(title) != name {
				t.Errorf("%s: %q has no title, or another one", rt.pattern, name)
			}
		}
	}
	for name := range actionTexts {
		if !used[name] {
			t.Errorf("no route has the action %q", name)
		}
	}
}

// What a code or a passkey confirms is what somebody has read, letter by letter, and its name stays English in the audit log.
func TestAQuestionInAnotherLanguage(t *testing.T) {
	p, b := withPasskey(t)
	p.speaks(anotherLanguage(t))
	const said = "Deletes \"a\" & <b>all</b>:  two  spaces, plus **stars**."
	question, done := said, 0
	p.handle("POST /test/delete", func(w http.ResponseWriter, _ *http.Request) error {
		done++
		w.WriteHeader(http.StatusNoContent)
		return nil
	}, destructive("Delete the site"), prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
		return texts.Verbatim(question), true, nil
	}))
	shown := func(page response) string {
		for n := range page.nodes() {
			if attr(n, "class") == "question" {
				return n.FirstChild.Data
			}
		}
		return ""
	}
	look := func(what string, page response, status int, wants ...string) {
		t.Helper()
		english := strings.NewReplacer(html.EscapeString(said), "", html.EscapeString(question), "")
		page.body = english.Replace(strings.Replace(page.body, "data-options", "x", 1))
		if found := englishOn(page); len(found) > 0 || page.StatusCode != status {
			t.Errorf("%s: %d, in English: %q", what, page.StatusCode, found)
		}
		wantText(t, what, page, wants...)
	}
	page := p.post("/test/delete")
	if got := shown(page); got != said || page.inputs().Get(readField) != questionID(anotherLanguage(t), said) {
		t.Errorf("shown is %q with the ID %s, want %q", got, page.inputs().Get(readField), said)
	}
	if !strings.Contains(page.body, `class="btn btn-danger"`) {
		t.Error("the button does not say that something is lost")
	}
	look("question", page, 200, "Ｄｅｌｅｔｅ ｔｈｅ ｓｉｔｅ", "Ｃａｎｃｅｌ", "Ｃｏｎｆｉｒｍ ｗｉｔｈ ａ ｐａｓｓｋｅｙ")
	form := page.form("/test/delete")
	form.Set(codeField, "000000")
	look("a wrong code", p.submit("/test/delete", form), 422)
	p.wantAudit("admin | confirm | Delete the site | " + clientIP + " | invalid credentials")
	form.Set(codeField, "")
	form.Set(confirmPasskeyField, "{}")
	look("an old passkey", p.submit("/test/delete", form), 422)
	action, signed := p.signQuestion(b, page)
	question = "Something else."
	look("another question", p.submit(action, signed), 409)
	signed.Set(codeField, p.code())
	look("another question, with a code", p.submit(action, signed), 409)
	question = said
	if done != 0 {
		t.Fatal("something was done")
	}
	action, signed = p.signQuestion(b, p.post("/test/delete"))
	if res := p.submit(action, signed); res.StatusCode != http.StatusNoContent || done != 1 {
		t.Errorf("the right one: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | confirm | Delete the site | " + clientIP + " | ok, with the passkey iPhone")
	question = ""
	look("nothing to confirm", p.post("/test/delete", confirmPasskeyField, askQuestion), 409)
}

// Every error that the panel shows by itself, and the frame around it.
func TestErrorsInAnotherLanguage(t *testing.T) {
	p := signedIn(t)
	p.speaks(anotherLanguage(t))
	full := &store.FullError{Err: errors.New("x")}
	p.handle("GET /test/full", func(http.ResponseWriter, *http.Request) error { return full })
	p.handle("GET /test/broken", func(http.ResponseWriter, *http.Request) error { return errors.New("x") })
	titles := map[int]string{}
	look := func(what string, page response, status int) {
		t.Helper()
		if found := englishOn(page); len(found) > 0 || page.StatusCode != status {
			t.Errorf("%s: %d, in English: %q", what, page.StatusCode, found)
		}
		for n := range page.nodes() {
			if n.Data == "h1" {
				titles[status] = n.FirstChild.Data
			}
		}
		// The frame as well, but for what a site or the owner has named.
		page.body = strings.Split(page.body, `<main`)[0]
		if found := englishOn(page, "admin", "width=device-width, initial-scale=1", "MariaDB"); len(found) > 0 {
			t.Errorf("%s, the frame in English: %q", what, found)
		}
	}
	look("no page", p.get("/nothing"), 404)
	look("another site", p.do("POST", "/logout", nil, "Sec-Fetch-Site", "cross-site"), 403)
	look("a large form", p.post("/account/password", "current", strings.Repeat("x", maxBody)), 413)
	form := func(format, body string) response {
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/account/password", strings.NewReader(body))
		r.Header.Set("Content-Type", format)
		return p.send(r)
	}
	look("a broken form", form("application/x-www-form-urlencoded", "a=%zz"), 400)
	look("a form of another kind", form("text/plain", "a=b"), 415)
	look("broken", p.get("/test/broken"), 500)
	look("full", p.get("/test/full"), 507)
	full.Freed = true
	look("full, with the reserve", p.get("/test/full"), 507)
	if len(titles) < 5 {
		t.Errorf("titles: %v", titles)
	}
	for status, want := range map[int]string{400: "This was not accepted", 403: "This was refused", 404: "Not found", 409: "This was not done", 413: "This was not accepted",
		415: "This was not accepted", 418: "This did not work", 422: "This was not accepted", 500: "Something went wrong", 503: "Not possible right now", 507: "The disk is full"} {
		if title := texts.InEnglish(errorTitle(status)); title != want {
			t.Errorf("%d: %q, want %q", status, title, want)
		}
	}
	// Whatever status an error has, its title is in words.
	for status := 400; status < 600; status++ {
		if title := texts.InEnglish(errorTitle(status)); http.StatusText(status) != "" && (title == "" || strings.Contains(title, fmt.Sprint(status))) {
			t.Errorf("%d: %q", status, title)
		}
	}
}

// smallWords are in every English sentence, and in no name, address or command of the tests.
var smallWords = regexp.MustCompile(`\b([Tt]he|[Tt]his|[Ii]ts?|is|are|was|of|and|from|with|not|which|has|have)\b`)

// A question on a page has the same marks as any other text: around what is English, and around a value where the language is
// written from right to left. Its words are still those that are signed, which every page of a test is asked for (notAsSigned).
func TestAQuestionOnAPageHasItsMarks(t *testing.T) {
	rtl, err := makeUpLanguage("rtl")
	if err != nil {
		t.Fatal(err)
	}
	const agent, evil, escaped = `It goes! </p><b onclick="x">&amp;.`, `<b onclick="x">&amp;</b>`, "&lt;b onclick=&#34;x&#34;&gt;&amp;amp;&lt;/b&gt;"
	const inEnglish = `<span lang="en" dir="ltr">It goes! &lt;/p&gt;&lt;b onclick=&#34;x&#34;&gt;&amp;amp;.</span>`
	for _, language := range []*texts.Language{texts.English(), anotherLanguage(t), rtl} {
		p := newNetworkPanel(t)
		p.speaks(language)
		p.handle("POST /test", func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}, asks("Remove the exception"), prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
			return texts.Lines(texts.Of("sites_network.ask_remove", "site", evil, "exception", "x"), texts.Point(texts.Of("sites_network.ask_also_not_known", "reason", texts.OnlyEnglish(agent)))), true, nil
		}))
		value, english := escaped, language.Tag != "en"
		if language.Direction == "rtl" {
			value = "<bdi>" + escaped + "</bdi>"
		}
		look := func(what string, page response) {
			t.Helper()
			if !page.isQuestion() || strings.Contains(page.body, "<b onclick") || strings.Contains(page.body, inEnglish) != english || !strings.Contains(page.text(), agent) {
				t.Errorf("%s %s, %s: %s", language.Tag, language.Direction, what, page.body)
			}
		}
		page := p.post("/test")
		look("any question", page)
		if !strings.Contains(page.body, value) {
			t.Errorf("%s: the value is not %q: %s", language.Direction, value, page.body)
		}
		if res := p.confirm(page); res.StatusCode != http.StatusNoContent {
			t.Errorf("%s: %d", language.Direction, res.StatusCode)
		}
		// What the form of a question brings back has them again.
		lost := newBackupPanel(t)
		lost.activeSite(missingName)
		lost.lose()
		lost.speaks(language)
		lost.change(func() { lost.networkFails = rpc.Failed(agent, nil) })
		first := lost.panel.change(lost.get(sitePath(lost.site())+"/backups"), missingPath)
		look("the agent does not answer", first)
		form := first.form(missingPath)
		lost.change(func() { lost.networkFails = nil })
		form.Del(readField)
		again := lost.submit(missingPath, form)
		look("it comes back", again)
		if a, b := askedOnPage(first), askedOnPage(again); b == "" || a != b {
			t.Errorf("%s: %q was %q", language.Direction, b, a)
		}
	}
}

func askedOnPage(res response) string {
	for n := range res.nodes() {
		if n.Data == "body" {
			return strings.Join(askedOn(n), "\n")
		}
	}
	return ""
}

// A form that says itself what it does shows what else that opens, with the words that are signed as well.
func TestWhatAFormAlsoOpensIsShownAsItIsSigned(t *testing.T) {
	rtl, err := makeUpLanguage("rtl")
	if err != nil {
		t.Fatal(err)
	}
	for _, language := range []*texts.Language{texts.English(), anotherLanguage(t), rtl} {
		p := newAccessServer(t, api.AccessSpec{})
		p.speaks(language)
		p.onServer(func(access *api.AccessSpec) {
			access.CloudflareOnly, access.BlockedIPs = true, blocking("198.51.100.0/24")
		})
		p.agentHas(func() { p.applied.Access.BasicAuth = &api.BasicAuth{User: "<b>x</b>", Hash: siteHash} })
		page := p.change(p.get(p.path), p.path+"/password", "user", "bob", "password", sitePassword, codeField, p.code())
		itself, err := language.Question(texts.Of("sites_access.ask_password", "site", "a.example"))
		if err != nil {
			t.Fatal(err)
		}
		shown := askedOnPage(page)
		if read := page.form(p.path + "/password").Get(readField); strings.Count(shown, "\n") < 1 || read != questionID(language, itself.String()+"\n"+shown) {
			t.Errorf("%s %s: %d, what is read is another thing than %q", language.Tag, language.Direction, page.StatusCode, shown)
		}
	}
}

// englishAsked returns what is English in a question that a test sees in the made-up language, also one that a form asks itself. Each
// such page goes through this, whichever test has loaded it: the states of all pages are gone through there.
func englishAsked(res response) string {
	if !strings.Contains(res.body, `lang="pl-test"`) {
		return ""
	}
	for n := range res.nodes() {
		if attr(n, "class") != "question" && !has(n, "data-question") {
			continue
		}
		text := textOf(n)
		for _, agent := range fromTheAgent {
			text = strings.ReplaceAll(text, agent, "")
		}
		if smallWords.MatchString(text) {
			return text
		}
	}
	return ""
}

// fromTheAgent is what the agent of the tests says, which is English in every language.
var fromTheAgent = []string{"It goes!", "The kernel has no nf_tables", "sp-x was changed.", "ufw deny from"}
