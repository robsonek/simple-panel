package web

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	panelHost   = "panel.example.com:8443"
	panelOrigin = "https://" + panelHost
)

// at makes the browser open the panel at this address from now on.
func (p *panel) at(host string) { p.host = host }

// options returns what a page has for the script about a passkey.
func (r response) options(t *testing.T) []byte {
	t.Helper()
	for n := range r.nodes() {
		if options := attr(n, "data-options"); options != "" {
			return []byte(options)
		}
	}
	t.Fatalf("no question for the browser: %d %s", r.StatusCode, r.text())
	return nil
}

// askForPasskey fills in the form for a new one.
func (p *panel) askForPasskey(name string) response {
	p.t.Helper()
	return p.post("/account/passkeys", "name", name, "current", p.password, "code", p.code())
}

// addPasskey goes through the page Account, as somebody does.
func (p *panel) addPasskey(b *passkeytest.Browser, name string) {
	p.t.Helper()
	page := p.askForPasskey(name)
	answer, err := b.Create(page.options(p.t))
	form := page.form("/account/passkeys/new")
	form.Set(passkeyField, passkeytest.Must(p.t, answer, err))
	res := p.submit("/account/passkeys/new", form)
	if !res.says("/account") {
		p.t.Fatalf("the passkey was not added: %d %s", res.StatusCode, res.text())
	}
	wantText(p.t, "account", p.get(res.Header.Get("Location")), "The passkey was added")
}

// signInWithPasskey does what the script does.
func (p *panel) signInWithPasskey(b *passkeytest.Browser) response {
	p.t.Helper()
	asked := p.post("/login/passkey/begin")
	if asked.StatusCode != http.StatusOK || asked.Header.Get("Content-Type") != "application/json" {
		p.t.Fatalf("no question: %d %s", asked.StatusCode, asked.body)
	}
	answer, err := b.Get([]byte(asked.body))
	return p.post("/login/passkey", passkeyField, passkeytest.Must(p.t, answer, err))
}

// withPasskey returns a panel that is open at its domain by somebody with a passkey.
func withPasskey(t *testing.T) (*panel, *passkeytest.Browser) {
	t.Helper()
	p := signedIn(t)
	p.at(panelHost)
	b := &passkeytest.Browser{Origin: panelOrigin}
	p.addPasskey(b, "iPhone")
	return p, b
}

// shows reports whether a page has the button of a passkey for this.
func (r response) shows(button string) bool {
	for n := range r.nodes() {
		if attr(n, "data-passkey") == button {
			return true
		}
	}
	return false
}

func TestAPasskeySignsIn(t *testing.T) {
	p, b := withPasskey(t)
	p.wantAudit("admin | passkey.add | iPhone | " + clientIP + " | ok")
	wantText(t, "account", p.get("/account"), "iPhone", "On one device", "never used", "1 passkey ,")
	p.cookie = nil
	if page := p.get("/login"); !page.shows("login") || strings.Contains(page.text(), "Passkeys only work") {
		t.Errorf("no button for the sign-in: %s", page.text())
	}
	if res := p.signInWithPasskey(b); !res.redirectsTo("/") || p.cookie == nil {
		t.Fatalf("sign-in: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | login | admin | " + clientIP + " | ok, with the passkey iPhone")
	if page := p.get("/account"); page.StatusCode != http.StatusOK || strings.Contains(page.text(), "never used") || !strings.Contains(page.text(), "last used 23 Dec 2026") {
		t.Errorf("account: %d %s", page.StatusCode, page.text())
	}
	if p.failures.String() != "" {
		t.Errorf("failed logins logged: %q", p.failures)
	}
}

func TestAWrongPasskeyIsAFailedLogin(t *testing.T) {
	p, b := withPasskey(t)
	p.cookie = nil
	b.Origin = "https://shop.panel.example.com:8443"
	for range 5 {
		res := p.signInWithPasskey(b)
		if res.StatusCode != http.StatusUnprocessableEntity || p.cookie != nil || !res.shows("login") {
			t.Fatalf("sign-in: %d %s", res.StatusCode, res.text())
		}
		wantText(t, "failure", res, "does not accept this passkey", "five failures")
		for n := range res.nodes() {
			if has(n, "data-passkey-error") && has(n, "hidden") {
				t.Error("the reason is hidden")
			}
		}
	}
	if got := strings.Count(p.failures.String(), clientIP+" login failed\n"); got != 5 {
		t.Errorf("fail2ban sees %d failures: %q", got, p.failures)
	}
	p.wantAudit("admin | login | admin | " + clientIP + " | invalid credentials")
	b.Origin = panelOrigin
	if res := p.signInWithPasskey(b); res.StatusCode != http.StatusTooManyRequests || !strings.Contains(res.text(), "too many attempts have failed") {
		t.Errorf("a right one after that: %d %s", res.StatusCode, res.text())
	}
	// The two ways in share their limit.
	if res := p.post("/login", "login", p.login, "password", p.password, "code", p.code()); res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("a password after that: %d %s", res.StatusCode, res.text())
	}
}

func TestAnUnknownPasskey(t *testing.T) {
	p, b := withPasskey(t)
	id := attr(slices.Collect(p.get("/account").forms("/remove"))[0], "action")
	if res := p.confirm(p.post(id)); !res.says("/account") {
		t.Fatalf("remove: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | passkey.remove | iPhone | " + clientIP + " | ok")
	if res := p.post(id); res.StatusCode != http.StatusNotFound {
		t.Errorf("remove it again: %d", res.StatusCode)
	}
	p.cookie = nil
	if page := p.get("/login"); page.shows("login") {
		t.Error("the page asks for a passkey, and there is none")
	}
	if res := p.signInWithPasskey(b); res.StatusCode != http.StatusUnprocessableEntity || p.cookie != nil || !strings.Contains(res.text(), "delete it in your password manager") {
		t.Errorf("sign-in: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("(unknown) | login | (unknown) | " + clientIP + " | invalid credentials")
}

// What comes too late says nothing about who has sent it, and must not lock him out.
func TestAnOldAnswerIsNoFailure(t *testing.T) {
	p, b := withPasskey(t)
	p.cookie = nil
	entries := len(p.audited())
	answer, err := b.Get([]byte(p.post("/login/passkey/begin").body))
	p.time = p.time.Add(6 * time.Minute)
	for _, sent := range []string{passkeytest.Must(t, answer, err), "", "{}"} {
		res := p.post("/login/passkey", passkeyField, sent)
		if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(res.text(), "took too long") {
			t.Errorf("%.20q: %d %s", sent, res.StatusCode, res.text())
		}
	}
	if p.failures.String() != "" || len(p.audited()) != entries {
		t.Errorf("recorded: %q, %q", p.failures, p.audited()[entries:])
	}
}

func TestTheOwnerSeesThatThereMayBeACopy(t *testing.T) {
	p, b := withPasskey(t)
	if strings.Contains(p.get("/account").text(), "a copy") {
		t.Error("the page speaks of a copy")
	}
	mine := p.cookie
	b.Counts = true
	copied := b.Copy()
	p.signInWithPasskey(b)
	p.signInWithPasskey(copied)
	p.cookie = mine
	wantText(t, "account", p.get("/account"), "There may be a copy of your passkey \"iPhone\".", "it signed without counting up", "iPhone There may be a copy On one device")
}

func TestAPasskeyThatWasCopied(t *testing.T) {
	p, b := withPasskey(t)
	b.Counts = true
	copied := b.Copy()
	for range 2 {
		if res := p.signInWithPasskey(b); !res.redirectsTo("/") {
			t.Fatalf("sign-in: %d %s", res.StatusCode, res.text())
		}
	}
	p.cookie = nil
	if res := p.signInWithPasskey(copied); p.cookie != nil || !strings.Contains(res.text(), "Somebody may have a copy of it") {
		t.Errorf("the copy: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | login | admin | " + clientIP + " | the passkey has not counted up, there may be a copy")
	if p.failures.String() != clientIP+" login failed\n" {
		t.Errorf("fail2ban sees %q", p.failures)
	}
}

// At an address, or at another domain, nobody is asked for what he cannot have, and nobody is locked out.
func TestPasskeysAtAnotherAddress(t *testing.T) {
	p, _ := withPasskey(t)
	for _, host := range []string{"192.0.2.10:8443", "[2001:db8::1]:8443", "cp.example.org:8443"} {
		p.at(host)
		p.signIn() // with a code
		account := p.get("/account")
		wantText(t, host, account, "iPhone", "Does not work here", "panel.example.com")
		if account.shows("confirm") {
			t.Errorf("%s: the page asks for a passkey in place of a code", host)
		}
		address := !strings.HasPrefix(host, "cp.")
		if canAdd := slices.Collect(account.forms("/account/passkeys")); (len(canAdd) == 0) != address || address != strings.Contains(account.text(), "at its IP address") {
			t.Errorf("%s: %s", host, account.text())
		}
		if address {
			if res := p.post("/account/passkeys", "name", "Laptop"); res.StatusCode != http.StatusConflict {
				t.Errorf("%s: adding one: %d %s", host, res.StatusCode, res.text())
			}
			if res := p.post("/login/passkey/begin"); res.StatusCode != http.StatusNotFound {
				t.Errorf("%s: the question for a passkey: %d", host, res.StatusCode)
			}
		}
		p.cookie = nil
		if page := p.get("/login"); page.shows("login") || !page.sees("Passkeys only work at the domain") {
			t.Errorf("%s: %s", host, page.text())
		}
	}
	fresh := signedIn(t)
	fresh.cookie = nil
	if page := fresh.get("/login"); strings.Contains(strings.ToLower(page.text()), "passkey") {
		t.Errorf("nobody has a passkey: %s", page.text())
	}
}

// A passkey is a way in that stays. Whoever has the session, but not the password and a code, must not get one.
func TestAddingAPasskeyNeedsThePasswordAndACode(t *testing.T) {
	p := signedIn(t)
	p.at(panelHost)
	b := &passkeytest.Browser{Origin: panelOrigin}
	wantText(t, "account", p.get("/account"), "So this takes your password and a code. Another passkey does not replace them.")
	for name, fields := range map[string][]string{
		"nothing": {}, "no password": {"code", p.code()}, "a wrong code": {"current", p.password, "code", "000000"}, "no code": {"current", p.password},
	} {
		res := p.post("/account/passkeys", append(fields, "name", "My phone")...)
		if res.StatusCode != http.StatusUnprocessableEntity || res.shows("create") || !strings.Contains(res.text(), "Wrong password or code") {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
		if got := res.form("/account/passkeys").Get("name"); got != "My phone" {
			t.Errorf("%s: the name is %q", name, got)
		}
	}
	p.wantAudit("admin | passkey.add | admin | " + clientIP + " | invalid credentials")
	p.fillChallenges()
	unused := p.code()
	if res := p.post("/account/passkeys", "name", "My phone", "current", p.password, "code", unused); res.StatusCode != http.StatusServiceUnavailable ||
		!strings.Contains(res.text(), "your code is still good") || res.form("/account/passkeys").Get("name") != "My phone" {
		t.Errorf("with too many challenges: %d %s", res.StatusCode, res.text())
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code after that: %v", err)
	}
	p.time = p.time.Add(5 * time.Minute)
	// The question for a sign-in is one that everybody gets.
	asked := p.post("/login/passkey/begin").body
	challenge := strings.Split(strings.Split(asked, `"challenge":"`)[1], `"`)[0]
	page := p.askForPasskey("  My   phone ")
	forger := &passkeytest.Browser{Origin: panelOrigin, ClientData: func(d map[string]any) { d["challenge"] = challenge }}
	answer, err := forger.Create(page.options(t))
	if res := p.post("/account/passkeys/new", passkeyField, passkeytest.Must(t, answer, err)); res.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("without a question of its own: %d", res.StatusCode)
	}
	answer, err = b.Create(page.options(t))
	thief := p.cookie
	p.signIn()
	if res := p.post("/account/passkeys/new", passkeyField, passkeytest.Must(t, answer, err)); res.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("in another session: %d", res.StatusCode)
	}
	p.cookie = thief
	for i := range 2 { // a browser can send it again by itself
		if res := p.post("/account/passkeys/new", passkeyField, answer); !res.says("/account") {
			t.Errorf("attempt %d: %d %s", i, res.StatusCode, res.text())
		}
	}
	wantText(t, "account", p.get("/account"), "My phone")
}

// fillChallenges asks for passkeys from so many networks that nobody else can.
func (p *panel) fillChallenges() {
	p.t.Helper()
	for i := range 5000 {
		_, err := p.Auth.BeginPasskeyLogin(auth.PlaceOf(panelHost), netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}))
		if errors.Is(err, auth.ErrPasskeysBusy) {
			return
		}
	}
	p.t.Fatal("there is no limit")
}

// The script shows what the page says.
func TestTooManyPasskeysAtTheSignIn(t *testing.T) {
	p, _ := withPasskey(t)
	p.fillChallenges()
	res := p.post("/login/passkey/begin")
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	for n := range res.nodes() {
		if has(n, "data-reason") {
			if !strings.Contains(n.FirstChild.Data, "Too many passkeys are being used at the moment") {
				t.Errorf("the reason is %q", n.FirstChild.Data)
			}
			return
		}
	}
	t.Errorf("no reason for the script: %s", res.body)
}

func TestARemovedPasskeySignsOut(t *testing.T) {
	p, b := withPasskey(t)
	mine := p.cookie
	p.signInWithPasskey(b)
	lost := p.cookie
	p.cookie = mine
	remove := attr(slices.Collect(p.get("/account").forms("/remove"))[0], "action")
	question := p.post(remove)
	wantText(t, "question", question, "all other sessions that were opened with it end")
	wantText(t, "account", p.get(p.confirm(question).Header.Get("Location")), "is signed out", "change your password too")
	p.cookie = lost
	if res := p.get("/account"); !res.redirectsTo("/login") {
		t.Errorf("the lost device is still signed in: %d", res.StatusCode)
	}
}

// A passkey confirms much, but gives no way in that stays: whoever sits at a computer that was left open
// could put one of his own on his phone.
func TestAPasskeyDoesNotAddAPasskey(t *testing.T) {
	p, b := withPasskey(t)
	fields := url.Values{"name": {"Mine"}, "current": {p.password}, "code": {""}}
	if res := p.begin("/account/passkeys", fields); res.StatusCode != http.StatusUnprocessableEntity || strings.Contains(res.body, "challenge") {
		t.Errorf("there is something to sign: %d %s", res.StatusCode, res.text())
	}
	// He signs what another page has asked for, and also names this one.
	for _, other := range []string{"/account/password", "/account/passkeys/1/remove"} {
		form := url.Values{"current": {p.password}, "password": {"another password"}, "password2": {"another password"}}
		if other != "/account/password" {
			form = p.post(other).form(other)
		}
		stolen := p.sign(b, other, form)
		fields.Set(confirmPasskeyField, stolen.Get(confirmPasskeyField))
		if res := p.submit("/account/passkeys", fields); res.StatusCode != http.StatusUnprocessableEntity || res.shows("create") || strings.Contains(res.body, "data-options") {
			t.Errorf("the signature for %s adds a passkey: %d %s", other, res.StatusCode, res.text())
		}
	}
	// Nor does it go on with what is beside it, as everywhere.
	unused := p.code()
	fields.Set("code", unused)
	for _, signed := range []string{askQuestion, beginPasskey, fields.Get(confirmPasskeyField)} {
		fields.Set(confirmPasskeyField, signed)
		if res := p.submit("/account/passkeys", fields); res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(res.text(), "no other passkey. Nothing was done") {
			t.Errorf("%.10s with a code: %d %s", signed, res.StatusCode, res.text())
		}
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code after that: %v", err)
	}
	list, err := p.Auth.Passkeys(t.Context(), p.session())
	if err != nil || len(list) != 1 {
		t.Errorf("%d passkeys, %v", len(list), err)
	}
}

func TestNamesForPasskeys(t *testing.T) {
	p, _ := withPasskey(t)
	for name, want := range map[string]string{"": "must have 1 to 40", strings.Repeat("a", 41): "must have 1 to 40", "a\u202eb": "without control characters", "iPhone": "have a passkey with this name already"} {
		res := p.post("/account/passkeys", "name", name)
		if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(res.errorAt("name"), want) || len(slices.Collect(res.forms("/account/password"))) != 1 {
			t.Errorf("%q: %d %q", name, res.StatusCode, res.errorAt("name"))
		}
	}
}

func TestAPasskeyThatThePanelCannotUse(t *testing.T) {
	p := signedIn(t)
	p.at(panelHost)
	page := p.askForPasskey("Key")
	answer, err := (&passkeytest.Browser{Origin: "https://shop.panel.example.com"}).Create(page.options(t))
	res := p.post("/account/passkeys/new", passkeyField, passkeytest.Must(t, answer, err))
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("%d", res.StatusCode)
	}
	wantText(t, "account", res, "No passkey was added. The browser has not sent a passkey that the panel can use. Your device may have kept one")
	p.wantAudit("admin | passkey.add | Key | " + clientIP + " | refused")
}

func TestPasskeysOfOthersAreOutOfReach(t *testing.T) {
	p, _ := withPasskey(t)
	id := attr(slices.Collect(p.get("/account").forms("/remove"))[0], "action")
	p.account("bob")
	p.signIn()
	page := p.get("/account")
	if strings.Contains(page.text(), "iPhone") || !strings.Contains(page.text(), "1 passkey ,") {
		t.Errorf("account of bob: %s", page.text())
	}
	if res := p.post(id, codeField, p.code()); res.StatusCode != http.StatusNotFound {
		t.Errorf("bob removes the passkey of admin: %d %s", res.StatusCode, res.text())
	}
	accounts, _, err := p.Auth.Accounts(t.Context())
	if err != nil || accounts[0].Passkeys != 1 || accounts[1].Passkeys != 0 {
		t.Errorf("accounts: %+v, %v", accounts, err)
	}
}

// Another site can neither get a question nor send an answer.
func TestPasskeysFromOtherSites(t *testing.T) {
	p, _ := withPasskey(t)
	for _, path := range []string{"/login/passkey/begin", "/login/passkey", "/account/passkeys", "/account/passkeys/new"} {
		if res := p.do("POST", path, url.Values{}, "Sec-Fetch-Site", "same-site"); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
		if res := p.get(path); res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", path, res.StatusCode)
		}
	}
}

// begin asks what the browser has to sign for a form, as the script does.
func (p *panel) begin(action string, form url.Values) response {
	p.t.Helper()
	asking := maps.Clone(form)
	asking.Set(confirmPasskeyField, beginPasskey)
	return p.submit(action, asking)
}

// sign returns a form with the signature of the browser for it.
func (p *panel) sign(b *passkeytest.Browser, action string, form url.Values) url.Values {
	p.t.Helper()
	asked := p.begin(action, form)
	if asked.StatusCode != http.StatusOK || asked.Header.Get("Content-Type") != "application/json" {
		p.t.Fatalf("%s: nothing to sign: %d %s", action, asked.StatusCode, asked.text())
	}
	answer, err := b.Get([]byte(asked.body))
	signed := maps.Clone(form)
	signed.Set(confirmPasskeyField, passkeytest.Must(p.t, answer, err))
	return signed
}

func TestAPasskeyConfirms(t *testing.T) {
	p, b := withPasskey(t)
	var done []url.Values
	question := "It deletes everything."
	p.handle("POST /test/{id}/delete", func(w http.ResponseWriter, r *http.Request) error {
		done = append(done, r.PostForm)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}, destructive("Delete the site"), prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
		return texts.Verbatim(question), true, nil
	}))
	const action = "/test/7/delete?all=yes"
	page := p.post(action, "keep", "files", "keep", "database", "text", "one\r\ntwo")
	if !page.isQuestion() || !page.shows("confirm") {
		t.Fatalf("no question that a passkey can answer: %d %s", page.StatusCode, page.text())
	}
	form := page.form(action)
	refused := func(name string, status int, action string, form url.Values) {
		t.Helper()
		if res := p.submit(action, form); res.StatusCode != status || len(done) != 0 {
			t.Fatalf("%s: %d %s, done %v", name, res.StatusCode, res.text(), done)
		}
	}
	with := func(form url.Values, name string, values ...string) url.Values {
		other := maps.Clone(form)
		if delete(other, name); len(values) > 0 {
			other[name] = values
		}
		return other
	}

	// What is signed is what was asked, and nothing else.
	for name, change := range map[string]func(signed url.Values) (string, url.Values){
		"another site":        func(f url.Values) (string, url.Values) { return "/test/8/delete?all=yes", f },
		"another query":       func(f url.Values) (string, url.Values) { return "/test/7/delete?all=no", f },
		"another value":       func(f url.Values) (string, url.Values) { return action, with(f, "keep", "files", "logs") },
		"another order":       func(f url.Values) (string, url.Values) { return action, with(f, "keep", "database", "files") },
		"one value less":      func(f url.Values) (string, url.Values) { return action, with(f, "keep", "files") },
		"one field less":      func(f url.Values) (string, url.Values) { return action, with(f, "text") },
		"one field more":      func(f url.Values) (string, url.Values) { return action, with(f, "force", "yes") },
		"an empty field more": func(f url.Values) (string, url.Values) { return action, with(f, "force", "") },
	} {
		path, other := change(p.sign(b, action, form))
		refused(name, http.StatusUnprocessableEntity, path, other)
		p.Auth.Reauth(t.Context(), p.session(), p.code()) // five failures in a row would end this test
	}
	p.wantAudit("admin | confirm | Delete the site | " + clientIP + " | invalid credentials")

	// The question has changed since it was read, before and after the signature.
	signed := p.sign(b, action, form)
	question = "It deletes everything, and the backups."
	refused("a new question", http.StatusConflict, action, signed)
	for name, f := range map[string]url.Values{"another question than that": form, "no question": with(form, readField)} {
		if res := p.begin(action, f); res.body != `{"ask":true}` {
			t.Errorf("somebody has read %s, and there is something to sign: %d %s", name, res.StatusCode, res.body)
		}
	}
	refused("the page with the new question", http.StatusConflict, action, with(form, confirmPasskeyField, askQuestion))
	// He lies about what he has read, and signs the former one.
	refused("the former question", http.StatusUnprocessableEntity, action, with(signed, readField, questionID(texts.English(), question)))
	question = "It deletes everything."
	refused("afterwards", http.StatusUnprocessableEntity, action, signed)

	// Another session cannot use it.
	signed = p.sign(b, action, form)
	mine := p.cookie
	p.signIn()
	refused("another session", http.StatusUnprocessableEntity, action, signed)
	p.cookie = mine

	refused("nothing signed", http.StatusUnprocessableEntity, action, with(form, confirmPasskeyField, "{}"))
	form.Set("text", "one\ntwo") // as the script has it
	signed = p.sign(b, action, form)
	signed.Set("text", "one\r\ntwo") // as the browser sends it
	stale := maps.Clone(signed)
	stale.Set(codeField, p.code())
	if res := p.submit(action, stale); !res.redirectsTo("/") || len(done) != 1 {
		t.Fatalf("a new code beside a signature: %d %s", res.StatusCode, res.text())
	}
	done = nil
	if res := p.submit(action, signed); !res.redirectsTo("/") || len(done) != 1 {
		t.Fatalf("the right one: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | confirm | Delete the site | " + clientIP + " | ok, with the passkey iPhone")
	if want := "keep=files&keep=database&text=one%0D%0Atwo"; done[0].Encode() != want {
		t.Errorf("the handler gets %v, want %s", done[0].Encode(), want)
	}
	if res := p.submit(action, signed); res.StatusCode != http.StatusUnprocessableEntity || len(done) != 1 {
		t.Errorf("the same again: %d, done %d times", res.StatusCode, len(done))
	}
}

// The page with the question has what has to be signed, so that the browser is asked right after the click.
func TestAQuestionBringsWhatIsToBeSigned(t *testing.T) {
	p, b := withPasskey(t)
	done := 0
	p.handle("POST /test/delete", func(w http.ResponseWriter, _ *http.Request) error {
		done++
		w.WriteHeader(http.StatusNoContent)
		return nil
	}, destructive("Delete it"), prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
		return texts.Verbatim("It deletes it."), true, nil
	}))
	sign := func(page response) url.Values {
		t.Helper()
		answer, err := b.Get(page.options(t))
		form := page.form("/test/delete")
		form.Set(confirmPasskeyField, passkeytest.Must(t, answer, err))
		return form
	}
	page := p.post("/test/delete", "name", "a", "text", "one\r\ntwo <&\"' ż")
	other := sign(page)
	other.Set("name", "b")
	if res := p.submit("/test/delete", other); res.StatusCode != http.StatusUnprocessableEntity || done != 0 {
		t.Errorf("another form: %d", res.StatusCode)
	} else if res := p.submit("/test/delete", sign(res)); res.StatusCode != http.StatusNoContent || done != 1 {
		t.Errorf("the page after that: %d %s", res.StatusCode, res.text())
	}
	// What a page cannot give back as it was is asked for with the click.
	for _, text := range []string{"a\x00b", "a\xffb"} {
		page := p.post("/test/delete", "text", text)
		for n := range page.nodes() {
			if has(n, "data-options") {
				t.Errorf("%q: the page has something to sign that will not fit", text)
			}
		}
		if res := p.submit("/test/delete", p.sign(b, "/test/delete", page.form("/test/delete"))); res.StatusCode != http.StatusNoContent {
			t.Errorf("%q: %d %s", text, res.StatusCode, res.text())
		}
	}
	p.fillChallenges()
	if page := p.post("/test/delete"); !page.isQuestion() || !page.shows("confirm") || strings.Contains(page.body, "data-options") {
		t.Errorf("with too many challenges: %d %s", page.StatusCode, page.text())
	}
	if res := p.begin("/test/delete", p.post("/test/delete").form("/test/delete")); res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(res.text(), "Too many passkeys are being used") {
		t.Errorf("the click after that: %d %s", res.StatusCode, res.text())
	}
}

func TestWhatIsSigned(t *testing.T) {
	inLanguage := func(language *texts.Language, pattern, address, form string) *http.Request {
		r := httptest.NewRequest("POST", address, nil)
		r = r.WithContext(context.WithValue(r.Context(), visitKey{}, &visit{spoken: &spoken{Language: language}}))
		r.Pattern = pattern
		r.PostForm, _ = url.ParseQuery(form)
		return r
	}
	request := func(pattern, address, form string) *http.Request {
		return inLanguage(texts.English(), pattern, address, form)
	}
	seen := map[string]string{}
	for name, parts := range map[string][]string{
		"another language": signedRequest(inLanguage(anotherLanguage(t), "POST /a", "/a?b=1", "c=1"), "Delete", "It."),
		"the first":        signedRequest(request("POST /a", "/a?b=1", "c=1"), "Delete", "It."),
		"another route":    signedRequest(request("POST /{a}", "/a?b=1", "c=1"), "Delete", "It."),
		"another address":  signedRequest(request("POST /a", "/a?b=2", "c=1"), "Delete", "It."),
		"another form":     signedRequest(request("POST /a", "/a?b=1", "c=2"), "Delete", "It."),
		"another title":    signedRequest(request("POST /a", "/a?b=1", "c=1"), "Keep", "It."),
		"another question": signedRequest(request("POST /a", "/a?b=1", "c=1"), "Delete", "All."),
	} {
		id := fmt.Sprintf("%q", parts)
		if other, ok := seen[id]; ok {
			t.Errorf("%s and %s are the same", name, other)
		}
		seen[id] = name
	}
}

// Several requests with the same signature do it once.
func TestAConfirmationWorksOnce(t *testing.T) {
	p, b := withPasskey(t)
	var done atomic.Int32
	p.handle("POST /test/delete", func(w http.ResponseWriter, _ *http.Request) error {
		done.Add(1)
		w.WriteHeader(http.StatusNoContent)
		return nil
	}, destructive("Delete it"))
	body := p.sign(b, "/test/delete", p.post("/test/delete").form("/test/delete")).Encode()
	var wait sync.WaitGroup
	for range 20 {
		wait.Go(func() {
			r := httptest.NewRequestWithContext(t.Context(), "POST", "/test/delete", strings.NewReader(body))
			r.Host = panelHost
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.AddCookie(p.cookie)
			p.ServeHTTP(httptest.NewRecorder(), r)
		})
	}
	wait.Wait()
	if done.Load() != 1 {
		t.Errorf("done %d times", done.Load())
	}
}

// Whoever has only the session gets no further than without passkeys: he can ask, and nobody signs it.
func TestAskingForAConfirmationDoesNothing(t *testing.T) {
	p, _ := withPasskey(t)
	done := false
	for path, option := range map[string]routeOption{
		"/test/plain": func(*route) {},
		"/test/nothing": prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
			return texts.Verbatim(""), true, nil
		}),
		"/test/form": inForm(func(w http.ResponseWriter, _ *http.Request, status int, _ texts.Text) error {
			w.WriteHeader(status)
			return nil
		}),
	} {
		p.handle("POST "+path, func(http.ResponseWriter, *http.Request) error { done = true; return nil }, destructive("Delete it"), option)
		p.begin(path, url.Values{})
		switch res := p.post(path, confirmPasskeyField, askQuestion); path {
		case "/test/plain":
			if !res.isQuestion() || res.errorAt(codeField) != "" {
				t.Errorf("%s: no question: %d %s", path, res.StatusCode, res.text())
			}
		case "/test/nothing":
			if res.StatusCode != http.StatusConflict || !strings.Contains(res.text(), "needs no confirmation any more") {
				t.Errorf("%s: %d %s", path, res.StatusCode, res.text())
			}
		}
		// Not even with a right code, which is still good afterwards.
		unused := p.code()
		p.post(path, confirmPasskeyField, askQuestion, codeField, unused)
		if done {
			t.Fatalf("%s: a question does it", path)
		}
		if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
			t.Errorf("%s: a question uses the code up: %v", path, err)
		}
	}
	// Not the ones that ask for a code in another way, either.
	if res := p.begin("/account/password", url.Values{"current": {p.password}, "password": {"another password"}, "password2": {"another password"}}); res.StatusCode != http.StatusOK || p.cookie == nil {
		t.Errorf("a new password: %d", res.StatusCode)
	}
	unused := p.code()
	if res := p.post("/account/password", "current", p.password, "password", "another password", "password2", "another password",
		"code", unused, confirmPasskeyField, askQuestion); res.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("a new password with a code beside the question: %d", res.StatusCode)
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code after that: %v", err)
	}
	p.signIn() // with the present one
}

// Each notice has the mark by which the script finds it, also on pages that come later.
func TestNoticesAreMarked(t *testing.T) {
	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, name := range names {
		content, err := files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(content), "\n") {
			if strings.Contains(line, "with .Notice}}") {
				if found++; !strings.Contains(line, `"notice" true`) {
					t.Errorf("%s: %s", name, line)
				}
			}
		}
	}
	if found < 4 {
		t.Errorf("only %d notices: are they written in another way now?", found)
	}
}

// A page that was loaded before a change stays, and the script says what has happened, so the answer has
// to say it in a way that it finds.
func TestAPageThatIsOutOfDateSaysSo(t *testing.T) {
	p := newServerPanel(t)
	site := sitePath(p.activeSite("a.example"))
	p.at(panelHost)
	p.signIn()
	p.addPasskey(&passkeytest.Browser{Origin: panelOrigin}, "Laptop")
	for page, action := range map[string]string{
		"/settings": "/delete", "/databases": "/databases/delete", "/tls": "/tls/upload", "/access": "/access/password",
	} {
		form := url.Values{"version": {"0"}, "confirm_domain": {"a.example"}, "certificate": {"x"}, "key": {"x"}, "user": {"bob"},
			"password": {"long enough"}, "database": {"shop 1"}, "confirm_name": {"shop"}}
		res := p.begin(site+action, form)
		notice := ""
		for n := range res.nodes() {
			if has(n, "data-notice") {
				notice = n.FirstChild.Data
			}
		}
		if res.StatusCode != http.StatusConflict || !strings.HasPrefix(notice, "This site was changed meanwhile, so nothing was ") {
			t.Errorf("the form of %s: %d, the notice %q", page, res.StatusCode, notice)
		}
	}
}

// A form with a secret has no question. Its secret is in what is signed, and nowhere else.
func TestAPasskeyConfirmsAFormWithASecret(t *testing.T) {
	p, b := withPasskey(t)
	var got string
	p.handle("POST /test/secret", func(w http.ResponseWriter, r *http.Request) error {
		got = r.PostForm.Get("password")
		w.WriteHeader(http.StatusNoContent)
		return nil
	}, destructive("Set the password"), prepared(func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
		return texts.Verbatim("Sets the password."), true, nil
	}),
		inForm(func(w http.ResponseWriter, _ *http.Request, status int, message texts.Text) error {
			w.WriteHeader(status)
			_, err := w.Write([]byte(texts.InEnglish(message)))
			return err
		}))
	form := url.Values{"password": {"the secret"}}
	if asked := p.begin("/test/secret", form); strings.Contains(asked.body, "secret") {
		t.Errorf("the question has the secret: %s", asked.body)
	}
	other := p.sign(b, "/test/secret", form)
	other.Set("password", "that of somebody else")
	if res := p.submit("/test/secret", other); res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(res.body, "does not accept this passkey") || got != "" {
		t.Errorf("another secret: %d %s", res.StatusCode, res.body)
	}
	if res := p.submit("/test/secret", p.sign(b, "/test/secret", form)); res.StatusCode != http.StatusNoContent || got != "the secret" {
		t.Errorf("the same: %d %s", res.StatusCode, res.body)
	}
}

func TestAPasskeyThatNobodyHasConfirmsNothing(t *testing.T) {
	p := signedIn(t)
	p.at(panelHost)
	p.handle("POST /test/delete", func(http.ResponseWriter, *http.Request) error { t.Error("done"); return nil }, destructive("Delete it"))
	page := p.post("/test/delete")
	if page.shows("confirm") {
		t.Error("the page asks for a passkey, and there is none")
	}
	if res := p.begin("/test/delete", page.form("/test/delete")); res.StatusCode != http.StatusNotFound {
		t.Errorf("begin: %d", res.StatusCode)
	}
	p, _ = withPasskey(t)
	p.at("192.0.2.1:8443")
	p.signIn()
	if page := p.post("/account/passkeys/1/remove"); !page.isQuestion() || page.shows("confirm") {
		t.Errorf("at an address: %s", page.text())
	}
}

// takesNoPasskey are the forms with a field for a code that must not, or cannot, take a passkey for it.
var takesNoPasskey = []string{
	"/login",            // has a form of its own for that
	"",                  // the setup of an account, which has none yet
	"/account/passkeys", // see TestAPasskeyDoesNotAddAPasskey
}

// Every form that has a field for a code takes a passkey as well. The templates have all forms, also those
// that a page only shows sometimes.
func TestFormsWithACodeTakeAPasskey(t *testing.T) {
	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		t.Fatal(err)
	}
	forms := regexp.MustCompile(`(?s)<form\b.*?</form>`)
	action := regexp.MustCompile(`^<form\b[^>]*? action="([^"]*)"`)
	code := regexp.MustCompile(`template "code-field"|"name" codeField|"name" "code"`)
	found, exempt := 0, 0
	for _, name := range names {
		content, err := files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		inForms := 0
		for _, form := range forms.FindAllString(string(content), -1) {
			to := ""
			if m := action.FindStringSubmatch(form); m != nil {
				to = m[1]
			}
			fields, button := len(code.FindAllString(form, -1)), strings.Contains(form, `{{template "confirm-passkey"`)
			inForms += fields
			switch {
			case fields > 0 && slices.Contains(takesNoPasskey, to):
				if exempt++; button {
					t.Errorf("%s: the form for %q takes a passkey", name, to)
				}
			case (fields > 0) != button:
				t.Errorf("%s: the form for %q has %d fields for a code, and a button for a passkey: %v", name, to, fields, button)
			case button:
				found++
			}
		}
		// The block itself is where all forms have it from.
		if all := len(code.FindAllString(string(content), -1)); all != inForms && name != "templates/blocks.html" {
			t.Errorf("%s: %d fields for a code, and %d of them in a form", name, all, inForms)
		}
	}
	if found < 4 || exempt != len(takesNoPasskey) {
		t.Errorf("%d forms with both and %d without a passkey: are they written in another way now?", found, exempt)
	}
}

// The same on the pages themselves, of which this takes all that can be shown here.
func TestPagesWithACodeOfferAPasskey(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.at(panelHost)
	p.signIn()
	p.addPasskey(&passkeytest.Browser{Origin: panelOrigin}, "Laptop")
	pages, found := 0, 0
	for _, rt := range p.routes {
		if rt.public || rt.automatic || !strings.HasPrefix(rt.pattern, "GET ") {
			continue
		}
		_, path := rt.path()
		page := p.get(strings.Replace(path, "/sites/1", sitePath(site), 1))
		if page.StatusCode != http.StatusOK {
			continue
		}
		pages++
		for form := range page.forms("") {
			code, button := false, false
			for n := range form.Descendants() {
				code = code || n.Data == "input" && (attr(n, "name") == codeField || attr(n, "name") == "code")
				button = button || attr(n, "data-passkey") == "confirm"
			}
			if to := attr(form, "action"); code != button && !(code && slices.Contains(takesNoPasskey, to)) {
				t.Errorf("%s: the form for %s has a field for a code: %v, and a button for a passkey: %v", path, to, code, button)
			}
			if code && button {
				found++
			}
		}
	}
	if pages < 20 || found < 3 {
		t.Errorf("%d pages, %d forms with both", pages, found)
	}
}

func TestANewPasswordWithAPasskey(t *testing.T) {
	p, b := withPasskey(t)
	const next = "another good password"
	form := url.Values{"username": {"admin"}, "current": {"wrong"}, "password": {next}, "password2": {next}, "code": {""}}
	res := p.submit("/account/password", p.sign(b, "/account/password", form))
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(res.text(), "Wrong current password, or the panel does not accept this passkey") {
		t.Errorf("a wrong password: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | password.change | admin | " + clientIP + " | invalid credentials")
	form.Set("current", p.password)
	if res := p.submit("/account/password", p.sign(b, "/account/password", form)); !res.says("/account") {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | password.change | admin | " + clientIP + " | ok, with the passkey iPhone")
	p.password = next
	p.signIn()
	entries := len(p.audited())
	form = url.Values{"current": {next}, "password": {goodPassword}, "password2": {goodPassword}}
	for range 6 { // these are no attempts
		for _, signed := range []string{"", askQuestion} {
			form.Set(confirmPasskeyField, signed)
			if res := p.submit("/account/password", form); res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(res.text(), "Enter a new code") {
				t.Fatalf("without a code: %d %s", res.StatusCode, res.text())
			}
		}
	}
	signed := p.sign(b, "/account/password", form)
	p.time = p.time.Add(6 * time.Minute)
	if res := p.submit("/account/password", signed); res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(res.text(), "took too long") {
		t.Errorf("an old signature: %d %s", res.StatusCode, res.text())
	}
	if now := p.audited(); len(now) != entries {
		t.Errorf("recorded: %q", now[entries:])
	}
	signed.Set("code", p.code())
	if res := p.submit("/account/password", signed); !res.says("/account") {
		t.Errorf("a new code beside an old signature: %d %s", res.StatusCode, res.text())
	}
	if res := p.begin("/account/password", url.Values{"current": {next}, "password": {"a"}, "password2": {"b"}}); res.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("a form with a mistake: %d", res.StatusCode)
	}
}

func TestTheScriptAsksForPasskeys(t *testing.T) { runScript(t, "passkey_test.js") }

// signQuestion answers a question with what the page has brought.
func (p *panel) signQuestion(b *passkeytest.Browser, question response) (action string, form url.Values) {
	p.t.Helper()
	if !question.isQuestion() || !question.shows("confirm") {
		p.t.Fatalf("no question for a passkey: %d %s", question.StatusCode, question.text())
	}
	for n := range question.nodes() {
		if n.Data == "form" && attr(n, "action") != "/logout" {
			action = attr(n, "action")
		}
	}
	answer, err := b.Get(question.options(p.t))
	form = question.form(action)
	form.Set(confirmPasskeyField, passkeytest.Must(p.t, answer, err))
	return action, form
}

// Some questions of the tab Network take a code and some only want to be read, and it can change which.
func TestAPasskeyAtTheTabNetwork(t *testing.T) {
	p := newNetworkPanel(t)
	p.at(panelHost)
	p.signIn()
	b := &passkeytest.Browser{Origin: panelOrigin}
	p.addPasskey(b, "Laptop")
	site := strings.TrimSuffix(p.path, "/network")
	jobs := p.jobs()
	unchanged := func(what string) {
		t.Helper()
		if n := p.jobs(); n != jobs {
			t.Fatalf("%s: there are %d jobs, want %d", what, n, jobs)
		}
	}
	does := func(what string, res response) {
		t.Helper()
		if jobs++; res.StatusCode != http.StatusSeeOther || p.jobs() != jobs {
			t.Fatalf("%s: %d, %d jobs, want %d: %s", what, res.StatusCode, p.jobs(), jobs, res.text())
		}
		p.done()
	}

	// Without a code: the question offers no passkey, there is nothing to sign, and to ask is not to agree.
	onlyRead := func(what string, question response, action string) {
		t.Helper()
		if question.StatusCode != http.StatusOK || question.shows("confirm") || strings.Contains(question.body, "data-options") || question.inputs().Has(codeField) {
			t.Fatalf("%s: a question that takes something: %d %s", what, question.StatusCode, question.text())
		}
		form := question.form(action)
		if res := p.begin(action, form); res.body != `{"ask":true}` {
			t.Errorf("%s: there is something to sign: %d %s", what, res.StatusCode, res.body)
		}
		form.Set(confirmPasskeyField, askQuestion)
		if res := p.submit(action, form); res.StatusCode != http.StatusOK || !res.inputs().Has(readField) {
			t.Errorf("%s: asked for the question: %d %s", what, res.StatusCode, res.text())
		}
		unchanged(what)
		does(what, p.agree(question))
	}
	onlyRead("close", p.change(p.get(p.path), p.path+"/close"), p.path+"/close")

	for _, c := range []struct {
		what, route string
		fields      []string
		spoil, with string // a field that must not become another one
	}{
		{"allow a port", "/allow-port", []string{"port", "25"}, "port", "3306"},
		{"allow another port", "/allow-port", []string{"port", "26"}, "port", "22"},
		{"allow a network", "/allow-network", []string{"network", "10.0.0.5", "network_port", "5432"}, "network", "10.0.0.0/8"},
	} {
		question := p.change(p.get(p.path), p.path+c.route, c.fields...)
		action, form := p.signQuestion(b, question)
		form.Set(c.spoil, c.with)
		if res := p.submit(action, form); res.StatusCode == http.StatusSeeOther {
			t.Errorf("%s: the signature counts for %s %s", c.what, c.spoil, c.with)
		}
		unchanged(c.what)
		action, form = p.signQuestion(b, question)
		does(c.what, p.submit(action, form))
	}
	if got := len(p.site().Spec.Network.Ports) + len(p.site().Spec.Network.Networks); got != 3 {
		t.Errorf("%d exceptions: %+v", got, p.site().Spec.Network)
	}

	// The removal of an exception takes a code only if something is opened along with it. Whoever has read the
	// question without a code has not confirmed that.
	remove := p.path + "/remove"
	first := p.get(p.path).form(remove)
	read := p.submit(remove, first)
	closed := p.site().Spec
	closed.Network.Ports, closed.Network.Networks = nil, nil
	p.agentHas(func() { p.applied = &closed }) // the server refuses what the panel allows
	if res := p.agree(read); res.StatusCode != http.StatusConflict || !res.shows("confirm") || !strings.Contains(res.body, "data-options") {
		t.Errorf("a removal that opens something now: %d %s", res.StatusCode, res.text())
	}
	unchanged("a removal that opens something now")
	action, form := p.signQuestion(b, p.submit(remove, first))
	does("a removal that opens something", p.submit(action, form))

	// Applying the settings again, which opens what the server refuses.
	closed = p.site().Spec
	closed.Network.Ports, closed.Network.Networks = nil, nil
	p.agentHas(func() { p.applied = &closed })
	action, form = p.signQuestion(b, p.post(site+"/apply", "version", p.version()))
	partly := p.site().Spec
	partly.Network.Ports = nil
	p.agentHas(func() { p.applied = &partly }) // so less is opened than he has read
	if res := p.submit(action, form); res.StatusCode != http.StatusConflict || !res.shows("confirm") {
		t.Errorf("a question that was not read: %d %s", res.StatusCode, res.text())
	}
	unchanged("a question that was not read")
	p.agentHas(func() { p.applied = &closed })
	action, form = p.signQuestion(b, p.post(site+"/apply", "version", p.version()))
	does("apply again", p.submit(action, form))

	onlyRead("remove", p.submit(remove, p.get(p.path).form(remove)), remove)

	action, form = p.signQuestion(b, p.change(p.get(p.path), p.path+"/open"))
	does("open", p.submit(action, form))

	// To close the network with ticks takes a code if the server is stricter already. The signature is for the ticks, and
	// for what the question has said about the list.
	closed = p.site().Spec
	closed.Network = api.NetworkSpec{Closed: true}
	p.agentHas(func() { p.applied = &closed })
	ticked := url.Values{"version": {p.version()}, "keep": {"25", "587"}}
	question := p.submit(p.path+"/close", ticked)
	action, form = p.signQuestion(b, question)
	form["keep"] = []string{"25", "465"}
	if res := p.submit(action, form); res.StatusCode == http.StatusSeeOther {
		t.Error("the signature counts for another tick")
	}
	unchanged("other ticks")
	action, form = p.signQuestion(b, question)
	form.Set(reachedField, "en Not known: something else")
	if res := p.submit(action, form); res.StatusCode == http.StatusSeeOther {
		t.Error("the signature counts for another question")
	}
	unchanged("another question")
	action, form = p.signQuestion(b, question)
	does("close with ticks", p.submit(action, form))
	if got := networkInShort(p.site().Spec.Network); got != "closed, except for port 25 of this server and port 587 of this server" {
		t.Error(got)
	}
	action, form = p.signQuestion(b, p.change(p.get(p.path), p.path+"/open"))
	does("open once more", p.submit(action, form))
	if p.site().Spec.Network.Closed {
		t.Error("the network is not open")
	}
	p.wantAudit("admin | site.apply | " + p.site().Job.Title + " | " + clientIP + " | queued as job " + fmt.Sprint(p.site().Job.ID))
	if lines := strings.Join(p.audited(), "\n"); !strings.Contains(lines, "admin | confirm | Let this site reach everything | "+clientIP+" | ok, with the passkey Laptop") ||
		!strings.Contains(lines, "admin | confirm | Remove the exception | "+clientIP+" | ok, with the passkey Laptop") {
		t.Errorf("audit log:\n%s", lines)
	}
}
