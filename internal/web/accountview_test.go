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

// sees reports whether a paragraph with this text can be seen, folded or not.
func (r response) sees(text string) bool {
	for n := range r.nodes() {
		if n.Data != "p" || !strings.Contains(textOf(n), text) {
			continue
		}
		hidden := has(n, "hidden")
		for around := range n.Ancestors() {
			hidden = hidden || has(around, "hidden")
		}
		if !hidden {
			return true
		}
	}
	return false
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
	p := signedIn(t) // whose ten codes are not mixed up with those of bob
	p.account("bob")
	p.signIn()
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
	wantText(t, "none", page, none, "sudo simple-panel user reset bob", "removes your passkeys and signs you out everywhere")
	if row := page.rowOf("Recovery codes"); row != "None left How to get new ones" {
		t.Errorf("none left: %q", row)
	}
	for _, code := range other {
		if strings.Contains(page.body, code) {
			t.Error("the page has a code")
		}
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
	// Those of somebody else are not mixed up with one's own, whoever is first in the list.
	mine = p.cookie
	p.account("bob")
	p.signIn()
	row("None right now")
	p.signIn()
	row("1 more is open. Change your password to end it.")
	p.cookie = mine
	row("None right now")
}

// What somebody can only see or use, and what no other test asks for.
func TestTheAccountHasWhatItsFormsNeed(t *testing.T) {
	p := signedIn(t)
	page := p.get("/account")
	if !page.sees("Everybody in this list can do everything in the panel.") {
		t.Error("nobody sees who can do everything")
	}
	leads := ""
	for n := range page.nodes() {
		if attr(n, "class") == "row-line" && strings.HasPrefix(textOf(n), "Login admin") {
			for form := range n.Descendants() {
				if form.Data == "form" {
					leads += attr(form, "method") + " " + attr(form, "action")
				}
			}
		}
	}
	if leads != "post /logout" {
		t.Errorf("the button to sign out leads to %q", leads)
	}
	// A password manager reads there which entry it has to update.
	var user *html.Node
	for n := range slices.Collect(page.forms("/account/password"))[0].Descendants() {
		if attr(n, "autocomplete") == "username" {
			user = n
		}
	}
	if user == nil || attr(user, "value") != "admin" || !has(user, "hidden") || !has(user, "readonly") {
		t.Errorf("the login in the form for the password: %v", user)
	}
	p.at("192.0.2.1:8443")
	if page := p.get("/account"); !page.sees("you have opened the panel at its IP address") || len(slices.Collect(page.forms("/account/passkeys"))) != 0 {
		t.Errorf("at an address: %s", page.text())
	}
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
		"no code":           {"/account/password", nil, "change-password"},
		"two passwords":     {"/account/password", []string{"password", "a", "password2", "b"}, "change-password"},
		"a wrong password":  {"/account/password", []string{"password", goodPassword, "password2", goodPassword, "code", "000000"}, "change-password"},
		"no name":           {"/account/passkeys", nil, "add-passkey"},
		"no password":       {"/account/passkeys", []string{"name", "Laptop"}, "add-passkey"},
		"a passkey for it":  {"/account/passkeys", []string{confirmPasskeyField, "x"}, "add-passkey"},
		"the name is taken": {"/account/passkeys", []string{"name", "iPhone"}, "add-passkey"},
	} {
		if ids := p.post(tt.path, tt.fields...).open(); !slices.Equal(ids, []string{tt.want}) {
			t.Errorf("%s: unfolded %q, want %s", name, ids, tt.want)
		}
	}
	// What leads there has a place to lead to.
	for _, page := range []response{p.get("/account"), p.told("/account", texts.Of("account.passkey_removed", "password", "#change-password"))} {
		for n := range page.nodes() {
			if to, ok := strings.CutPrefix(attr(n, "href"), "#"); ok && to != "main" && !page.ids()[to] {
				t.Errorf("there is no #%s", to)
			}
		}
	}
	if page := p.told("/account", texts.Of("account.passkey_removed", "password", "#change-password")); !strings.Contains(page.body, `<a href="#change-password">change your password</a>`) {
		t.Error("no way to the password")
	}
}

// What is wrong with the account stands above everything, with what mends it, and is no reason why a form was refused.
func TestWhatIsWrongWithTheAccountIsOnTop(t *testing.T) {
	p, b := withPasskey(t)
	p.addPasskey(&passkeytest.Browser{Origin: panelOrigin}, "Key")
	mine := p.cookie
	b.Counts = true
	copied := b.Copy()
	p.signInWithPasskey(b)
	p.signInWithPasskey(copied)
	p.cookie = mine
	p.useRecoveryCodes(10)
	page := p.get("/account")
	var alerts []*html.Node
	for n := range page.nodes() {
		if n.Data == "div" && strings.HasPrefix(attr(n, "class"), "alert ") {
			alerts = append(alerts, n)
		}
	}
	if len(alerts) == 0 {
		t.Fatal(page.text())
	}
	if role := attr(alerts[0], "role"); role != "alert" || attr(alerts[0], "class") != "alert alert-danger notice" {
		t.Errorf("a copy of a passkey is no danger: %q", role)
	}
	if len(alerts) != 2 || !strings.Contains(textOf(alerts[0]), `your passkey "iPhone"`) || !strings.Contains(textOf(alerts[1]), "no recovery codes left") {
		t.Fatalf("%d alerts: %s", len(alerts), page.text())
	}
	actions := map[string]int{}
	for form := range page.forms("/remove") {
		actions[attr(form, "action")]++
	}
	for form := range alerts[0].Descendants() {
		if form.Data == "form" {
			actions["on top"]++
			if actions[attr(form, "action")] != 2 {
				t.Errorf("the button on top removes %s", attr(form, "action"))
			}
		}
	}
	if len(actions) != 3 || actions["on top"] != 1 {
		t.Errorf("buttons: %v", actions)
	}
	// The script shows all that has this mark if a form was refused.
	reasons := 0
	for n := range p.post("/account/password", "current", "x", "password", goodPassword, "password2", goodPassword, "code", "0").nodes() {
		if has(n, "data-reason") {
			reasons++
		}
	}
	if reasons != 1 {
		t.Errorf("%d reasons for the script", reasons)
	}
}

// Whoever has added a passkey could have chosen a name that goes on with a question of its own.
func TestTheNameOfAPasskeyStaysInItsPlace(t *testing.T) {
	p := signedIn(t)
	p.at(panelHost)
	const name = `x" of nobody. "<b>**y**`
	b := &passkeytest.Browser{Origin: panelOrigin}
	p.addPasskey(b, name)
	mine := p.cookie
	b.Counts = true
	copied := b.Copy()
	p.signInWithPasskey(b)
	p.signInWithPasskey(copied)
	p.cookie = mine
	wantText(t, "the warning", p.get("/account"), `a copy of your passkey "x' of nobody. '<b>**y**".`)
	page := p.get("/account")
	if strings.Contains(page.body, "<b>") || !strings.Contains(page.text(), name) {
		t.Errorf("account: %s", page.text())
	}
	question := p.post(attr(slices.Collect(page.forms("/remove"))[0], "action"))
	if warning := p.askForPasskey(`y" z`); !strings.Contains(warning.text(), `keep the passkey "y' z", and`) {
		t.Errorf("the page that makes one: %s", warning.text())
	}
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
	p.speaks(anotherLanguage(t), texts.English())
	look := func(what string, page response, status int, wants ...string) {
		t.Helper()
		page.body = regexp.MustCompile(`data-options="[^"]*"`).ReplaceAllString(page.body, "") // for the script
		// Times are from the made-up language as well, but for their zone.
		if found := englishOn(page, "admin", "anna", "English", "iPhone", "Laptop", "panel.example.com", "UTC"); len(found) > 0 || page.StatusCode != status {
			t.Errorf("%s: %d, in English: %q", what, page.StatusCode, found)
		}
		wantText(t, what, page, wants...)
	}
	for i, page := range []response{p.get("/account"), p.told("/account", texts.Of("account.changed")), p.told("/account", texts.Of("account.passkey_added")),
		p.told("/account", texts.Of("account.passkey_removed", "password", "#change-password"))} {
		look(fmt.Sprint("note ", i), page, 200, "Ａｃｃｏｕｎｔ", "10 ｌｅｆｔ", "Ｏｎ ｏｎｅ ｄｅｖｉｃｅ", "ｎｅｖｅｒ ｕｓｅｄ")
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
	look("no such language", p.post("/account/language", "language", "xx"), 422, "Ａｓ ｔｈｅ ｂｒｏｗｓｅｒ", "Ｃｈｏｏｓｅ ａｎｏｔｈｅｒ ｏｎｅ")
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
