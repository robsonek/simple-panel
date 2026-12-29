package auth

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"slices"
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
		if _, _, err := p.Login(p.t.Context(), login, "wrong horse battery", "000000", addr4(i), ""); err != ErrInvalidCredentials {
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
		_, _, err := p.Login(t.Context(), a.login, password, a.totp.Code(p.time), home, mark)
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
	if _, _, err := p.Login(t.Context(), a.login, "", "", home, mark); err != ErrInvalidCredentials {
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

// Strangers can ask for as many questions as they like: none is kept, so nobody is refused because of them.
func TestQuestionsOfStrangersAreInNobodysWay(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	for range 2 * maxChallenges {
		if _, err := p.BeginPasskeyLogin(here); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.passkeyLogin(b); err != nil {
		t.Errorf("the sign-in: %v", err)
	}
	if err := p.confirmed(s, []string{"delete"}, p.signed(s, b, "delete")); err != nil {
		t.Errorf("a confirmation: %v", err)
	}
	if n := len(p.questions.answered); n != 1 {
		t.Errorf("%d questions are remembered, want that of the sign-in", n)
	}
	b.Rename(bytes.Repeat([]byte{7}, 32)) // the signature is worth nothing
	for range 50 {
		if _, err := p.passkeyLogin(b); err != ErrInvalidCredentials {
			t.Fatal(err)
		}
	}
	if n := len(p.questions.answered); n != 1 {
		t.Errorf("%d questions are remembered after answers that are worth nothing", n)
	}
}

func TestAQuestionCountsOnceAndForATime(t *testing.T) {
	q := newQuestions()
	id := base64.RawURLEncoding.EncodeToString(q.ask(start))
	if _, ok := q.take(id, start.Add(challengeLife)); ok {
		t.Error("it counts after its time")
	}
	if _, ok := q.take(id, start.Add(challengeLife-time.Second)); !ok {
		t.Error("it does not count until its end")
	}
	if _, ok := q.take(id, start); ok {
		t.Error("it counts twice")
	}
	q.giveBack(id)
	if _, ok := q.take(id, start); !ok {
		t.Error("it is gone after an answer that was worth nothing")
	}
	raw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, questionNonce, questionNonce + 7, len(raw) - 1} {
		wrong := slices.Clone(raw)
		wrong[i] ^= 1
		if _, ok := q.take(base64.RawURLEncoding.EncodeToString(wrong), start); ok {
			t.Errorf("another byte %d counts", i)
		}
	}
	other := newQuestions()
	for name, wrong := range map[string]string{"nothing": "", "no base64": "!" + id[1:], "cut off": id[:20], "longer": id + "AAAA"} {
		if _, ok := q.take(wrong, start); ok {
			t.Errorf("%s counts", name)
		}
	}
	if _, ok := other.take(id, start); ok {
		t.Error("it counts after a restart")
	}
	later := base64.RawURLEncoding.EncodeToString(q.ask(start.Add(time.Hour)))
	if _, ok := q.take(later, start.Add(time.Hour)); !ok || len(q.answered) != 1 {
		t.Errorf("%d are remembered after their time", len(q.answered))
	}
}

// The password and the code were right, or the passkey was, and the server could not store the session. That is no failure.
func TestAnErrorOfTheServerIsNoFailure(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, _ := withPasskey(t, b)
	mark := p.mark(a)
	db, err := sql.Open("sqlite", "file:"+p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER full BEFORE INSERT ON sessions BEGIN SELECT RAISE(ABORT, 'no room'); END"); err != nil {
		t.Fatal(err)
	}
	try := func(mark string) error {
		p.sleep(totpPeriod)
		_, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home, mark)
		return err
	}
	for range 2 * maxFailures {
		for _, mark := range []string{mark, ""} {
			if err := try(mark); err == nil || errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrTooManyAttempts) {
				t.Fatalf("known %v: %v", mark != "", err)
			}
		}
		if _, err := p.passkeyLogin(b); err == nil || errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrTooManyAttempts) {
			t.Fatalf("the passkey: %v", err)
		}
	}
	if len(p.limiter.accounts.entries)+len(p.limiter.addrs.entries)+len(p.browsers.accounts.entries) != 0 {
		t.Error("something stays counted")
	}
	if _, err := db.Exec("DROP TRIGGER full"); err != nil {
		t.Fatal(err)
	}
	for _, mark := range []string{mark, ""} {
		if err := try(mark); err != nil {
			t.Errorf("known %v, once there is room: %v", mark != "", err)
		}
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
	if _, _, err := p.Login(impatient(t), a.login, a.password, a.totp.Code(p.time), office, ""); err == nil || errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("a second stranger: %v, want that he waits", err)
	}
	if n := len(p.limiter.accounts.entries); n != 0 {
		t.Errorf("%d accounts stay counted for somebody who has only waited", n)
	}
	if _, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), office, mark); err != nil {
		t.Errorf("the known browser: %v", err)
	}
	// Whoever is cut off while he waits has not tried anything, also in a known browser.
	occupyHashSlots(t)
	p.sleep(totpPeriod)
	for range 2 * maxFailures {
		if _, _, err := p.Login(impatient(t), a.login, a.password, a.totp.Code(p.time), office, mark); err == nil || errors.Is(err, ErrTooManyAttempts) {
			t.Fatalf("the known browser on a busy server: %v", err)
		}
	}
	if n := len(p.browsers.accounts.entries); n != 0 {
		t.Errorf("%d browsers stay counted for waiting", n)
	}
}
