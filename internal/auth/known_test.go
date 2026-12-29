package auth

import (
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
	"github.com/robsonek/simple-panel/internal/store"
)

// mark signs in with a browser and returns what it is known by.
func (p *panel) mark(a *account) string {
	p.t.Helper()
	p.login(a)
	cookie, err := p.KnownBrowser(p.t.Context(), a.login)
	if err != nil {
		p.t.Fatal(err)
	}
	if !cookie.Secure || !cookie.HttpOnly || !strings.HasPrefix(cookie.Name, "__Host-") {
		p.t.Errorf("the cookie: %v", cookie)
	}
	r := httptest.NewRequestWithContext(p.t.Context(), "GET", "/", nil)
	if KnownMark(r) != "" {
		p.t.Error("a request without the cookie has a mark")
	}
	r.AddCookie(cookie)
	return KnownMark(r)
}

// lockOut has strangers use up all attempts for a login.
func (p *panel) lockOut(login string) {
	p.t.Helper()
	for i := range maxFailures {
		if _, _, err := p.Login(p.t.Context(), login, "wrong horse battery", "000000", addr4(i)); err != ErrInvalidCredentials {
			p.t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
}

func TestStrangersDoNotLockOutAKnownBrowser(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	mark := p.mark(a)
	p.sleep(totpPeriod)
	p.lockOut(a.login)
	for i := range maxFailures {
		p.limiter.take("somebody else "+string(rune('a'+i)), home, p.time) // and an office that has done the same
	}
	try := func(password, mark string) error {
		_, _, err := p.LoginKnown(t.Context(), a.login, password, a.totp.Code(p.time), home, mark)
		return err
	}
	if err := try(a.password, ""); err != ErrTooManyAttempts {
		t.Fatalf("a browser that is not known: %v", err)
	}
	for i := range maxFailures {
		if err := try("wrong horse battery", mark); err != ErrInvalidCredentials {
			t.Errorf("the known one, wrong password %d: %v", i+1, err)
		}
	}
	if err := try(a.password, mark); err != ErrTooManyAttempts {
		t.Errorf("after its own five: %v", err)
	}
	p.sleep(pause)
	p.lockOut(a.login)
	if err := try(a.password, mark); err != nil {
		t.Errorf("the right password from the known one: %v", err)
	}
}

// Nothing but the password and the code signs in, and a mark is only worth something for its account, for a time.
func TestWhatAMarkIsWorth(t *testing.T) {
	p := newPanel(t)
	a, other := p.account("admin"), p.account("other")
	mark := p.mark(a)
	raw, err := base64.RawURLEncoding.DecodeString(mark)
	if err != nil {
		t.Fatal(err)
	}
	user := func(a *account) store.User {
		u, err := p.store.UserByLogin(t.Context(), a.login)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	if p.knownBrowser(user(a), mark) == "" {
		t.Fatal("the browser is not known")
	}
	changed := func(i int) string {
		b := append([]byte{}, raw...)
		b[i] ^= 1
		return base64.RawURLEncoding.EncodeToString(b)
	}
	said := raw[:knownNonce+8]
	for name, wrong := range map[string]string{
		"nothing": "", "no base64": "!" + mark[1:], "cut off": mark[:20], "longer": mark + "AAAA",
		"another nonce": changed(0), "another time": changed(knownNonce), "another sum": changed(len(raw) - 1),
		"signed with the dummy": base64.RawURLEncoding.EncodeToString(append(append([]byte{}, said...), knownSum(p.dummy, said)...)),
	} {
		if p.knownBrowser(user(a), wrong) != "" {
			t.Errorf("%s: known", name)
		}
	}
	if p.knownBrowser(user(other), mark) != "" {
		t.Error("the mark counts for another account")
	}
	// Everybody can sign for an account that does not exist, because its hash is in the source code.
	if p.knownBrowser(p.dummy, base64.RawURLEncoding.EncodeToString(append(append([]byte{}, said...), knownSum(p.dummy, said)...))) != "" {
		t.Error("nobody is known")
	}
	if _, _, err := p.LoginKnown(t.Context(), a.login, "", "", home, mark); err != ErrInvalidCredentials {
		t.Errorf("with the mark alone: %v", err)
	}

	before := user(a)
	s, _ := p.login(a)
	p.sleep(totpPeriod)
	if _, err := p.ChangePassword(t.Context(), s, a.password, "another good password", a.totp.Code(p.time)); err != nil {
		t.Fatal(err)
	}
	if p.knownBrowser(user(a), mark) != "" {
		t.Error("the mark goes on with a new password")
	}
	p.sleep(knownLife)
	if p.knownBrowser(before, mark) != "" {
		t.Error("the mark never ends")
	}
}

// Whoever knows a login can keep others from its password, but not from its passkey.
func TestWrongPasswordsDoNotLockAPasskey(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, _ := withPasskey(t, b)
	p.lockOut(a.login)
	if _, err := p.passkeyLogin(b); err != nil {
		t.Error(err)
	}
}

// Strangers who ask for all passkeys that there can be keep nobody from confirming something.
func TestStrangersDoNotTakeTheQuestionsOfASession(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	for i := range maxChallenges {
		if _, err := p.BeginPasskeyLogin(here, addr4(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.confirmed(s, []string{"delete"}, p.signed(s, b, "delete")); err != nil {
		t.Error(err)
	}
}

// However many strangers guess, somebody who is known or signed in finds room for his password.
func TestStrangersLeaveRoomForAHash(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	mark := p.mark(a)
	p.sleep(totpPeriod)
	strangers <- struct{}{} // one is at it
	defer func() { <-strangers }()
	if _, _, err := p.Login(impatient(t), a.login, a.password, a.totp.Code(p.time), office); err == nil || errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("a second stranger: %v, want that he waits", err)
	}
	if n := len(p.limiter.accounts.entries); n != 0 {
		t.Errorf("%d accounts stay counted for somebody who has only waited", n)
	}
	began := time.Now()
	if _, _, err := p.LoginKnown(t.Context(), a.login, a.password, a.totp.Code(p.time), office, mark); err != nil {
		t.Errorf("the known browser after %s: %v", time.Since(began), err)
	}
}
