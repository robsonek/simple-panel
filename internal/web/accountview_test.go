package web

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// useRecoveryCodes uses up so many of them, as somebody does who has lost the app.
func (p *panel) useRecoveryCodes(n int) {
	p.t.Helper()
	for range n {
		if err := p.Auth.Reauth(p.t.Context(), p.session(), p.recovery[0]); err != nil {
			p.t.Fatal(err)
		}
		p.recovery = p.recovery[1:]
	}
}

// rowOf returns what a page says beside a name in its rows.
func (r response) rowOf(name string) string {
	for n := range r.nodes() {
		if attr(n, "class") == "row-line" {
			if row := textOf(n); strings.HasPrefix(row, name) {
				return strings.TrimSpace(strings.TrimPrefix(row, name))
			}
		}
	}
	return ""
}

func textOf(n *html.Node) string {
	var words strings.Builder
	for one := range n.Descendants() {
		if one.Type == html.TextNode {
			words.WriteString(one.Data + " ")
		}
	}
	return strings.Join(strings.Fields(words.String()), " ")
}

// open returns the parts of a page that are unfolded, by the ID of the part or of what is around it.
func (r response) open() (ids []string) {
	for n := range r.nodes() {
		if n.Data == "details" && has(n, "open") {
			ids = append(ids, attr(n, "id")+attr(n.Parent, "id"))
		}
	}
	return ids
}

func TestTheAccountSaysHowManyRecoveryCodesAreLeft(t *testing.T) {
	p := signedIn(t)
	other := p.recovery
	const none = "You have no recovery codes left."
	for _, step := range []struct {
		uses int
		row  string
	}{
		{0, "10 left , each works once"}, {6, "4 left , each works once"}, {1, "Only 3 left How to get new ones"}, {2, "Only 1 left How to get new ones"},
	} {
		p.useRecoveryCodes(step.uses)
		page := p.get("/account")
		if row := page.rowOf("Recovery codes"); !strings.HasPrefix(row, step.row) || strings.Contains(page.text(), none) {
			t.Errorf("%d left: %q", len(p.recovery), row)
		}
	}
	p.useRecoveryCodes(1)
	page := p.get("/account")
	wantText(t, "none", page, none, "sudo simple-panel user reset admin", "removes your passkeys")
	if row := page.rowOf("Recovery codes"); row != "None left How to get new ones" {
		t.Errorf("none left: %q", row)
	}
	for _, code := range other {
		if strings.Contains(page.body, code) {
			t.Error("the page has a code")
		}
	}
	// Those of somebody else are not mixed up with one's own.
	p.account("bob")
	p.signIn()
	if page := p.get("/account"); !strings.HasPrefix(page.rowOf("Recovery codes"), "10 left") || strings.Contains(page.text(), none) {
		t.Errorf("bob: %s", page.text())
	}
}

func TestTheAccountSaysWhichSessionsAreOpen(t *testing.T) {
	p := signedIn(t)
	row := func(want string) {
		t.Helper()
		if got := p.get("/account").rowOf("Other sessions"); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	row("None right now")
	mine := p.cookie
	p.signIn()
	p.cookie = mine
	row("1 more is open. Change your password to end it.")
	p.signIn()
	row("2 more are open. Change your password to end them.")
	// Each session ends after an hour without anybody, and this one goes on.
	for range 3 {
		p.time = p.time.Add(25 * time.Minute)
		p.get("/")
	}
	row("None right now")
	p.account("bob")
	p.signIn()
	row("None right now")
}

func TestTheFormsOfTheAccountUnfoldWhenTheyComeBack(t *testing.T) {
	p, _ := withPasskey(t)
	if ids := p.get("/account").open(); len(ids) != 0 {
		t.Errorf("unfolded: %q", ids)
	}
	for name, tt := range map[string]struct {
		path   string
		fields []string
		want   string
	}{
		"no code":             {"/account/password", nil, "change-password"},
		"two passwords":       {"/account/password", []string{"password", "a", "password2", "b"}, "change-password"},
		"a wrong password":    {"/account/password", []string{"password", goodPassword, "password2", goodPassword, "code", "000000"}, "change-password"},
		"no name":             {"/account/passkeys", nil, "add-passkey"},
		"no password":         {"/account/passkeys", []string{"name", "Laptop"}, "add-passkey"},
		"a passkey for it":    {"/account/passkeys", []string{confirmPasskeyField, "x"}, "add-passkey"},
		"the name is a taken": {"/account/passkeys", []string{"name", "iPhone"}, "add-passkey"},
	} {
		if ids := p.post(tt.path, tt.fields...).open(); !slices.Equal(ids, []string{tt.want}) {
			t.Errorf("%s: unfolded %q, want %s", name, ids, tt.want)
		}
	}
	// What leads there has a place to lead to.
	for _, page := range []response{p.get("/account"), p.get("/account?passkey-removed")} {
		for n := range page.nodes() {
			if to, ok := strings.CutPrefix(attr(n, "href"), "#"); ok && to != "main" && !page.ids()[to] {
				t.Errorf("there is no #%s", to)
			}
		}
	}
	if page := p.get("/account?passkey-removed"); !strings.Contains(page.body, `<a href="#change-password">change your password</a>`) {
		t.Error("no way to the password")
	}
}

// Whoever has added a passkey could have chosen a name that goes on with a question of its own.
func TestTheNameOfAPasskeyStaysInItsPlace(t *testing.T) {
	p := signedIn(t)
	p.at(panelHost)
	const name = `x" of nobody. "<b>**y**`
	p.addPasskey(&passkeytest.Browser{Origin: panelOrigin}, name)
	page := p.get("/account")
	if strings.Contains(page.body, "<b>") || !strings.Contains(page.text(), name) {
		t.Errorf("account: %s", page.text())
	}
	question := p.post(attr(slices.Collect(page.forms("/remove"))[0], "action"))
	if want := `This removes the passkey "x' of nobody. '<b>**y**" of your account, which was added on 23 Dec 2026, 10:0`; !strings.Contains(question.text(), want) || strings.Contains(question.body, "<b>") {
		t.Errorf("question: %s", question.text())
	}
}

// Both pages in a language that has only files: each state, and what each form says.
func TestTheAccountInAnotherLanguage(t *testing.T) {
	p, b := withPasskey(t)
	mine := p.cookie
	p.signIn()
	p.cookie = mine
	if _, err := p.Auth.CreateAccountToken(t.Context(), "anna"); err != nil {
		t.Fatal(err)
	}
	p.pages = loadPages(p.static, anotherLanguage(t))
	look := func(what string, page response, status int, wants ...string) {
		t.Helper()
		page.body = regexp.MustCompile(`data-options="[^"]*"`).ReplaceAllString(page.body, "") // for the script
		// Times are from the made-up language as well, but for their zone.
		if found := englishOn(page, "admin", "anna", "iPhone", "Laptop", "panel.example.com", "UTC"); len(found) > 0 || page.StatusCode != status {
			t.Errorf("%s: %d, in English: %q", what, page.StatusCode, found)
		}
		wantText(t, what, page, wants...)
	}
	for _, query := range []string{"", "?changed", "?passkey-added", "?passkey-removed"} {
		look(query, p.get("/account"+query), 200, "Ａｃｃｏｕｎｔ", "10 ｌｅｆｔ", "Ｏｎ ｏｎｅ ｄｅｖｉｃｅ", "ｎｅｖｅｒ ｕｓｅｄ")
	}
	next := []string{"current", "x", "password", goodPassword, "password2", goodPassword}
	look("no code", p.post("/account/password", next...), 422)
	look("a wrong password", p.post("/account/password", append(next, "code", "0")...), 422)
	look("a wrong passkey", p.post("/account/password", append(next, confirmPasskeyField, "{}")...), 422)
	look("a short password", p.post("/account/password", "password", "a", "password2", "a", "code", "0"), 422)
	look("two passwords", p.post("/account/password", "password", "a"), 422)
	look("no name", p.post("/account/passkeys"), 422)
	look("a name twice", p.post("/account/passkeys", "name", "iPhone"), 422)
	look("no password", p.post("/account/passkeys", "name", "Laptop"), 422)
	look("a passkey for a passkey", p.post("/account/passkeys", "name", "Laptop", confirmPasskeyField, "x"), 422)
	look("an old answer", p.post("/account/passkeys/new", passkeyField, "{}"), 422)
	look("the page that makes one", p.askForPasskey("Laptop"), 200)
	p.fillChallenges()
	look("too many", p.askForPasskey("Laptop"), 503)
	p.time = p.time.Add(5 * time.Minute)

	b.Counts = true
	copied := b.Copy()
	p.signInWithPasskey(b)
	p.signInWithPasskey(copied)
	p.useRecoveryCodes(7)
	p.cookie = mine
	look("a copy", p.get("/account"), 200, "Ｔｈｅｒｅ ｍａｙ ｂｅ ａ ｃｏｐｙ", "Ｏｎｌｙ 3 ｌｅｆｔ")
	p.useRecoveryCodes(3)
	look("no code left", p.get("/account"), 200, "Ｎｏｎｅ ｌｅｆｔ")
	for range 5 {
		p.post("/account/password", append(next, "code", "0")...)
	}
	look("too many failures", p.post("/account/password", append(next, "code", "0")...), http.StatusTooManyRequests)
	look("too many failures with a passkey", p.askForPasskey("Laptop"), http.StatusTooManyRequests)
	p.authTimeout = time.Nanosecond
	look("a busy server", p.askForPasskey("Laptop"), http.StatusServiceUnavailable)
	p.at("192.0.2.1:8443")
	p.cookie = mine
	look("at an address", p.get("/account"), 200, "Ｄｏｅｓ ｎｏｔ ｗｏｒｋ ｈｅｒｅ")
}

// The pages say an error of package auth in the words that root reads, unless somebody changes only one of the two.
func TestErrorsOfTheSignInHaveTheirTexts(t *testing.T) {
	for _, known := range authTexts {
		if got, want := texts.InEnglish(known.text), sentence(known.err); got != want {
			t.Errorf("%q, and package auth says %q", got, want)
		}
		if aboutAuth(fmt.Errorf("around it: %w", known.err)) != known.text {
			t.Errorf("%v has another text", known.err)
		}
	}
	if got := texts.InEnglish(aboutAuth(errors.New("something else"))); got != "Something else." {
		t.Error(got)
	}
}
