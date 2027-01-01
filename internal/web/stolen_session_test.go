package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// Somebody with a copy of the owner's cookie must never be able to keep the owner from
// ending him. Failed reauthentications count for the session that sends them, not for the
// account, so a thief who hammers wrong codes on the stolen session blocks neither the
// owner's live session nor a fresh one: the owner can always set a new password, which
// ends the stolen session. Run with -race, this also watches the shared limiter.
func TestAStolenSessionCannotBlockTheOwner(t *testing.T) {
	p := newServerPanel(t)
	stolen := p.cookie
	p.signIn() // the owner goes on with a session of his own
	own, code := p.cookie, p.code()

	post := func(cookie *http.Cookie, fields ...string) int {
		form := url.Values{}
		for i := 0; i+1 < len(fields); i += 2 {
			form.Add(fields[i], fields[i+1])
		}
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/account/password", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code
	}

	var wg sync.WaitGroup
	for range 8 { // the thief, from many goroutines at once, on the stolen session
		wg.Go(func() {
			for range 10 {
				post(stolen, "current", "not the password", "password", "another good password", "password2", "another good password", "code", "000000")
			}
		})
	}
	// While that runs, the owner sets a new password on his own session. It must not be refused with 429.
	got := post(own, "current", p.password, "password", "a brand new password", "password2", "a brand new password", "code", code)
	wg.Wait()
	if got == http.StatusTooManyRequests {
		t.Errorf("the owner was blocked (429) by the thief's failures on another session")
	} else if got != http.StatusSeeOther {
		t.Errorf("the owner could not change his password: %d", got)
	}
	// The new password has ended the stolen session: a request on it no longer reaches a page.
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/server", nil)
	r.AddCookie(stolen)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code == http.StatusOK {
		t.Errorf("the stolen session still opened a page after the owner changed his password")
	}
}

// The same guard on the passkey path: a thief's wrong codes on the stolen session do not
// keep the owner from confirming with a passkey on his own session.
func TestAStolenSessionCannotBlockAPasskey(t *testing.T) {
	p, browser := withPasskey(t)
	stolen := p.cookie
	p.signIn()
	own := p.cookie
	const remove = "/account/passkeys/1/remove"
	p.cookie = stolen
	for range 5 {
		if res := p.post(remove, codeField, "000000"); res.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("a wrong code: %d %s", res.StatusCode, res.text())
		}
	}
	p.cookie = own
	action, form := p.signQuestion(browser, p.post(remove))
	if res := p.submit(action, form); res.StatusCode != http.StatusSeeOther {
		t.Errorf("a right signature is refused after the thief's guesses: %d %s", res.StatusCode, res.text())
	}
}
