package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
)

// The ways in, in a language that has only files: each state that somebody can get to without a session.
func TestTheWaysInInAnotherLanguage(t *testing.T) {
	p, b := withPasskey(t)
	other := anotherLanguage(t)
	p.pages = loadPages(p.static, other)
	look := func(what string, page response, status int, wants ...string) {
		t.Helper()
		// Codes and secrets have capital letters and digits alone.
		page.body = recoveryCode.ReplaceAllString(page.body, "")
		values := []string{"somebody", "admin", "UTC"}
		if strings.Contains(page.body, `id="secret"`) {
			values = append(values, groups(secretOf(t, page).Text()))
		}
		if found := englishOn(page, values...); len(found) > 0 || page.StatusCode != status {
			t.Errorf("%s: %d, in English: %q", what, page.StatusCode, found)
		}
		wantText(t, what, page, wants...)
	}
	p.cookie = nil
	look("with a passkey", p.get("/login"), 200, "Ｓｉｇｎ ｉｎ ｗｉｔｈ ａ ｐａｓｓｋｅｙ")
	look("wrong", p.post("/login", "login", "somebody"), 422, "ＳＳＨ ｓｔａｙｓ ｏｐｅｎ.")
	look("an old passkey", p.post("/login/passkey", passkeyField, "{}"), 422)
	b.Origin = "https://shop.panel.example.com:8443"
	look("a wrong passkey", p.signInWithPasskey(b), 422, "ＳＳＨ ｓｔａｙｓ ｏｐｅｎ.")
	b.Origin, b.Counts = panelOrigin, true
	copied := b.Copy()
	p.signInWithPasskey(b)
	p.cookie = nil
	look("a copy", p.signInWithPasskey(copied), 422, "ＳＳＨ ｓｔａｙｓ ｏｐｅｎ.")
	p.at("192.0.2.1:8443")
	look("at an address", p.get("/login"), 200, "ａｎｄ ｎｏｔ ｈｅｒｅ")
	for range 5 {
		p.post("/login", "login", "somebody")
	}
	look("too many", p.post("/login", "login", "somebody"), http.StatusTooManyRequests)

	fresh := newPanel(t)
	fresh.pages = loadPages(fresh.static, other)
	link := fresh.setupLink("")
	look("setup", fresh.get(link), 200, "Ｃｒｅａｔｅ ｙｏｕｒ ａｃｃｏｕｎｔ")
	for what, fields := range map[string][]string{
		"two passwords":    {"password", "x"},
		"a wrong login":    {"login", "!", "password", goodPassword, "password2", goodPassword},
		"a short password": {"login", "admin", "password", "x", "password2", "x"},
		"a wrong code":     {"login", "admin", "password", goodPassword, "password2", goodPassword, "code", "000000"},
	} {
		look(what, fresh.post(link, fields...), 422)
	}
	fresh.authTimeout = time.Nanosecond
	look("a busy server", fresh.post(link, "login", "admin", "password", goodPassword, "password2", goodPassword, "code", fresh.code()), http.StatusServiceUnavailable, "Ｔｈｅ ｓｅｒｖｅｒ ｉｓ ｂｕｓｙ.")
	fresh.authTimeout = time.Minute
	look("the codes", fresh.setup(link, "admin"), 200, "Ｃｏｐｙ ａｌｌ ｃｏｄｅｓ")
	look("a reset", fresh.get(fresh.setupLink("admin")), 200, "Ｒｅｓｅｔ ｙｏｕｒ ａｃｃｏｕｎｔ")
}

// Whoever looks at the ways in learns nothing about who has an account, nor what of an attempt was wrong.
func TestARefusalSaysNothingMore(t *testing.T) {
	p, _ := withPasskey(t)
	answer := func(login, password, code string) string {
		p.cookie = nil
		res := p.post("/login", "login", login, "password", password, "code", code)
		if res.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %d", login, res.StatusCode)
		}
		return strings.ReplaceAll(res.body, `value="`+login+`"`, "")
	}
	want := answer("nobody", "x", "000000")
	for name, got := range map[string]string{
		"a wrong password": answer("admin", "x", p.code()),
		"a wrong code":     answer("admin", p.password, "000000"),
		"no code":          answer("admin", p.password, ""),
	} {
		if got != want {
			t.Errorf("%s has an answer of its own:\n%s\nwant\n%s", name, got, want)
		}
	}
	if !strings.Contains(want, "Wrong login, password or code.") {
		t.Error(want)
	}
}

func TestAResetSaysAllThatItTakes(t *testing.T) {
	p, b := withPasskey(t)
	mine := p.cookie
	link := p.setupLink("admin")
	wantText(t, "reset", p.get(link), "Reset account", "replaces the password, the entry in the authenticator app and the recovery codes of admin , removes its passkeys and signs the account out everywhere")
	for n := range p.get(link).nodes() {
		if attr(n, "name") == "login" && (attr(n, "value") != "admin" || !has(n, "readonly")) {
			t.Error("somebody can change the login of the account that he resets")
		}
	}
	before := p.recovery[0]
	res := p.setup(link, "admin")
	if res.StatusCode != http.StatusOK || strings.Contains(res.text(), before) {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	// And so it is.
	p.cookie = mine
	if res := p.get("/account"); !res.redirectsTo("/login") {
		t.Errorf("a session goes on: %d", res.StatusCode)
	}
	p.cookie = nil
	if page := p.get("/login"); page.shows("login") {
		t.Error("a passkey is left")
	}
	if res := p.signInWithPasskey(b); p.cookie != nil {
		t.Errorf("the passkey signs in: %d", res.StatusCode)
	}
	if res := p.post("/login", "login", "admin", "password", p.password, "code", before); p.cookie != nil {
		t.Errorf("a recovery code from before signs in: %d", res.StatusCode)
	}
}

// No secret is in the file of a text, in an address or in a log, and no page that has one is kept or loaded again.
func TestSecretsStayOnTheirPage(t *testing.T) {
	p := newPanel(t)
	p.at(panelHost)
	link := p.setupLink("")
	form := p.get(link)
	wantText(t, "setup", form, "Create account")
	codes := p.setup(link, "admin")
	// The page shows the secret in groups, and an app has it in one piece.
	secrets := append(recoveryCode.FindAllString(codes.text(), -1), p.totp.Text(), groups(p.totp.Text()), strings.TrimPrefix(link, "/setup/"))
	if len(secrets) != 13 || !strings.Contains(form.text(), groups(p.totp.Text())) {
		t.Fatalf("%d secrets", len(secrets))
	}
	for name, page := range map[string]response{"the form": form, "the codes": codes} {
		if page.Header.Get("Cache-Control") != "no-store" || strings.Contains(page.body, "hx-") || strings.Contains(page.body, "http-equiv") {
			t.Errorf("%s can be kept or loaded again: %v", name, page.Header)
		}
		for n := range page.nodes() {
			for _, a := range n.Attr {
				if a.Key != "src" && slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(a.Val, secret) }) {
					t.Errorf("%s has a secret in %s", name, a.Key)
				}
			}
		}
	}
	b := &passkeytest.Browser{Origin: panelOrigin}
	p.login, p.password = "admin", goodPassword
	for _, secret := range secrets { // people type them into the wrong field
		if res := p.post("/login", "login", secret, "password", "x", "code", "0"); p.cookie != nil {
			t.Fatalf("%d", res.StatusCode)
		}
		p.time = p.time.Add(16 * time.Minute)
	}
	p.signIn()
	p.addPasskey(b, "iPhone")
	later := p.get("/account").body + p.get("/login").body + p.get("/server/audit").body + strings.Join(p.audited(), "\n") + p.log.String() + p.failures.String()
	if p.failures.String() == "" {
		t.Error("no failure is recorded, so nothing was looked at")
	}
	for _, secret := range append(secrets, p.password) {
		if strings.Contains(later, secret) {
			t.Errorf("%q is somewhere else as well", secret)
		}
	}
}
