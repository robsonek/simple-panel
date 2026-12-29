package web

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// What somebody without an account can do at the sign-in, which nothing need stand before.

func (p *panel) signInFrom(address, password string, cookies ...*http.Cookie) *http.Response {
	r := httptest.NewRequestWithContext(p.t.Context(), "POST", "/login", strings.NewReader(url.Values{"login": {p.login}, "password": {password}, "code": {p.code()}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = address + ":1234"
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w.Result()
}

func knownCookie(res *http.Response) *http.Cookie {
	for _, c := range res.Cookies() {
		if c.Name == "__Host-known" {
			return c
		}
	}
	return nil
}

func TestTheOwnerGetsInWhileStrangersGuess(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	known := knownCookie(p.signInFrom("192.0.2.10", p.password))
	if known == nil {
		t.Fatal("a sign-in leaves no mark in the browser")
	}
	lock := func() {
		t.Helper()
		for i := range 6 {
			res := p.signInFrom(fmt.Sprintf("203.0.113.%d", i+1), "wrong")
			if knownCookie(res) != nil {
				t.Error("a wrong password makes a browser known")
			}
			if want := map[bool]int{true: 422, false: 429}[i < 5]; res.StatusCode != want {
				t.Fatalf("attempt %d of strangers: %d, want %d", i+1, res.StatusCode, want)
			}
		}
	}
	lock()
	if res := p.signInFrom("192.0.2.11", p.password); res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("a browser that is not known: %d", res.StatusCode)
	}
	if res := p.signInFrom("192.0.2.11", p.password, known); res.StatusCode != http.StatusSeeOther {
		t.Errorf("the browser of the owner, at another address: %d", res.StatusCode)
	}
	// With a new password, the browser in which it was changed goes on, and the mark from before does not count.
	if res := p.post("/login", "login", p.login, "password", p.password, "code", p.code()); !res.redirectsTo("/") {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	const next = "another good password"
	res := p.post("/account/password", "current", p.password, "password", next, "password2", next, "code", p.code())
	fresh := knownCookie(res.Response)
	if p.password = next; fresh == nil {
		t.Fatalf("a new password leaves no mark: %d %s", res.StatusCode, res.text())
	}
	lock()
	if res := p.signInFrom("192.0.2.12", next, known); res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("with the mark of the previous password: %d", res.StatusCode)
	}
	if res := p.signInFrom("192.0.2.12", next, fresh); res.StatusCode != http.StatusSeeOther {
		t.Errorf("with that of the new one: %d", res.StatusCode)
	}
}

// The way out for somebody who is locked out must not end before the same door.
func TestASetupLinkMakesItsBrowserKnown(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	for _, login := range []string{"admin", "anna"} { // a reset, and a new account
		var token string
		var err error
		if login == "admin" {
			token, err = p.Auth.CreateSetupToken(t.Context(), login)
		} else {
			token, err = p.Auth.CreateAccountToken(t.Context(), login)
		}
		if err != nil {
			t.Fatal(err)
		}
		pending, err := p.Auth.PendingSetup(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		p.login, p.password, p.totp = login, "a password by the link", pending.TOTP
		wrong := p.post("/setup/"+token, "login", login, "password", p.password, "password2", p.password, "code", "000000")
		if knownCookie(wrong.Response) != nil {
			t.Errorf("%s: a wrong code makes the browser known", login)
		}
		res := p.post("/setup/"+token, "login", login, "password", p.password, "password2", p.password, "code", p.code())
		known := knownCookie(res.Response)
		if res.StatusCode != http.StatusOK || known == nil {
			t.Fatalf("%s: %d, and no mark", login, res.StatusCode)
		}
		for i := range 5 {
			p.signInFrom(fmt.Sprintf("203.0.113.%d", 10*len(login)+i), "wrong")
		}
		if res := p.signInFrom("192.0.2.20", p.password); res.StatusCode != http.StatusTooManyRequests {
			t.Errorf("%s: another browser while strangers guess: %d", login, res.StatusCode)
		}
		if res := p.signInFrom("192.0.2.20", p.password, known); res.StatusCode != http.StatusSeeOther {
			t.Errorf("%s: the first sign-in while strangers guess: %d", login, res.StatusCode)
		}
	}
}

func TestSearchEnginesAreToldToStayAway(t *testing.T) {
	p := newPanel(t)
	if got := p.get("/login").Header.Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag: %q", got)
	}
}

// Whoever sends his form slowly keeps a request open. Without a session that ends with the time that the server gives.
func TestOnlyASessionHasTimeForASlowForm(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	if res := p.post("/login", "login", p.login, "password", p.password, "code", p.code()); !res.redirectsTo("/") {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	received := make(chan struct{}, 2)
	p.handle("POST /test/slow", func(http.ResponseWriter, *http.Request) error {
		received <- struct{}{}
		return nil
	})
	server := httptest.NewUnstartedServer(p)
	server.Config.ReadTimeout, server.Config.WriteTimeout = time.Second, time.Second
	server.Start()
	defer server.Close()
	// send begins a form, and ends it once the time of the server is over.
	send := func(path string, signedIn bool) (status int) {
		body, writer := io.Pipe()
		r, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+path, body)
		if err != nil {
			t.Error(err)
			return 0
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if signedIn {
			r.AddCookie(p.cookie)
		}
		go func() {
			_, _ = io.WriteString(writer, "a=")
			time.Sleep(2 * server.Config.ReadTimeout)
			_, _ = io.WriteString(writer, strings.Repeat("x", 1000))
			writer.Close()
		}()
		client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(r)
		if err != nil {
			return 0
		}
		res.Body.Close()
		return res.StatusCode
	}
	var both sync.WaitGroup
	var with, without, signIn int
	both.Go(func() { with = send("/test/slow", true) })
	both.Go(func() { without = send("/test/slow", false) })
	both.Go(func() { signIn = send("/login", false) }) // whose form is read
	both.Wait()
	if with != http.StatusOK || without == http.StatusOK || len(received) != 1 {
		t.Errorf("with a session %d, without one %d, %d forms", with, without, len(received))
	}
	if signIn == http.StatusUnprocessableEntity || signIn == http.StatusOK {
		t.Errorf("the sign-in has waited for a slow form: %d", signIn)
	}
}
