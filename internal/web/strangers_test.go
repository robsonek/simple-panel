package web

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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

// The log has the lines that fail2ban reads. A flood of others must not push them out.
func TestWrongSetupLinksDoNotFillTheLog(t *testing.T) {
	p := newPanel(t)
	const tries = 3 * allRefusals
	for i := range tries {
		if res := p.post(fmt.Sprintf("/setup/made-up-%d", i)); res.StatusCode != http.StatusNotFound {
			t.Fatalf("%d", res.StatusCode)
		}
	}
	if n := strings.Count(p.log.String(), "invalid setup link"); n != sameRefusals {
		t.Errorf("%d lines for one address, want %d", n, sameRefusals)
	}
	p.wrongLinks.finish()
	if log := p.log.String(); !strings.Contains(log, fmt.Sprintf("refused, %d more times", tries-sameRefusals)) || strings.Contains(log, "made-up") {
		t.Errorf("the sum: %.600s", log)
	}
}

func TestSearchEnginesAreToldToStayAway(t *testing.T) {
	p := newPanel(t)
	if got := p.get("/login").Header.Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag: %q", got)
	}
}

func TestFormsWithoutASessionAreSmall(t *testing.T) {
	p := newPanel(t)
	for _, rt := range p.routes {
		if rt.public && rt.maxBody > maxPublicBody {
			t.Errorf("%s takes %d bytes from everybody", rt.pattern, rt.maxBody)
		}
	}
}

// Whoever sends his form slowly keeps a request open. Without a session that ends with the time that the server gives.
func TestOnlyASessionHasTimeForALargeForm(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	if res := p.post("/login", "login", p.login, "password", p.password, "code", p.code()); !res.redirectsTo("/") {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	received := make(chan error, 1)
	read := func(_ http.ResponseWriter, r *http.Request) error {
		received <- nil
		return nil
	}
	p.handle("POST /test/large", read, largeForm(2*maxBody))
	server := httptest.NewUnstartedServer(p)
	server.Config.ReadTimeout = 300 * time.Millisecond
	server.Start()
	defer server.Close()
	// send begins a form, and ends it once the time of the server is over.
	send := func(signedIn bool) int {
		t.Helper()
		body, writer := io.Pipe()
		r, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/test/large", body)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if signedIn {
			r.AddCookie(p.cookie)
		}
		go func() {
			_, _ = io.WriteString(writer, "a=")
			time.Sleep(3 * server.Config.ReadTimeout)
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
	if status := send(true); status != http.StatusOK || len(received) != 1 {
		t.Errorf("with a session: %d, %d forms", status, len(received))
	}
	if status := send(false); status == http.StatusOK || len(received) != 1 {
		t.Errorf("without a session: %d, %d forms", status, len(received))
	}
}
