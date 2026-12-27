package web

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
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
	if res := p.submit("/account/passkeys/new", form); !res.redirectsTo("/account?passkey-added") {
		p.t.Fatalf("the passkey was not added: %d %s", res.StatusCode, res.text())
	}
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
	wantText(t, "account", p.get("/account?passkey-added"), "The passkey was added", "iPhone", "On one device", "Never", "1 passkey.")
	p.cookie = nil
	if page := p.get("/login"); !page.shows("login") || strings.Contains(page.text(), "Passkeys only work") {
		t.Errorf("no button for the sign-in: %s", page.text())
	}
	if res := p.signInWithPasskey(b); !res.redirectsTo("/") || p.cookie == nil {
		t.Fatalf("sign-in: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | login | admin | " + clientIP + " | ok, with the passkey iPhone")
	if page := p.get("/account"); page.StatusCode != http.StatusOK || strings.Contains(page.text(), "Never") {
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
	if res := p.confirm(p.post(id)); !res.redirectsTo("/account?passkey-removed") {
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
	if strings.Contains(p.get("/account").text(), "copy") {
		t.Error("the page speaks of a copy")
	}
	mine := p.cookie
	b.Counts = true
	copied := b.Copy()
	p.signInWithPasskey(b)
	p.signInWithPasskey(copied)
	p.cookie = mine
	wantText(t, "account", p.get("/account"), "There may be a copy", "it signed without counting up")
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
		if page := p.get("/login"); page.shows("login") || !strings.Contains(page.text(), "Passkeys only work at the domain") {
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
	wantText(t, "account", p.get("/account"), "without your password and without a code, until you remove it")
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
		if res := p.post("/account/passkeys/new", passkeyField, answer); !res.redirectsTo("/account?passkey-added") {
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
	p.confirm(question)
	wantText(t, "account", p.get("/account?passkey-removed"), "is signed out", "change your password too")
	p.cookie = lost
	if res := p.get("/account"); !res.redirectsTo("/login") {
		t.Errorf("the lost device is still signed in: %d", res.StatusCode)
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
	wantText(t, "account", res, "No passkey was added: the browser has not sent a passkey that the panel can use. Your device may have kept one")
	p.wantAudit("admin | passkey.add | Key | " + clientIP + " | refused")
}

func TestPasskeysOfOthersAreOutOfReach(t *testing.T) {
	p, _ := withPasskey(t)
	id := attr(slices.Collect(p.get("/account").forms("/remove"))[0], "action")
	p.account("bob")
	p.signIn()
	page := p.get("/account")
	if strings.Contains(page.text(), "iPhone") || !strings.Contains(page.text(), "1 passkey.") {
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

func TestTheScriptAsksForPasskeys(t *testing.T) { runScript(t, "passkey_test.js") }
