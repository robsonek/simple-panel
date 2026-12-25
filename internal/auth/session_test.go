package auth

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSessionCookie(t *testing.T) {
	p := newPanel(t)
	_, cookie := p.login(p.account("admin"))
	for name, c := range map[string]*http.Cookie{"login": cookie, "logout": ExpiredCookie()} {
		if c.Name != "__Host-simple_panel" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode ||
			c.Path != "/" || c.Domain != "" {
			t.Errorf("%s: %s", name, c)
		}
		if err := c.Valid(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(cookie.Value) != 43 { // 32 bytes in base64
		t.Errorf("token %q", cookie.Value)
	}
	if ExpiredCookie().MaxAge >= 0 {
		t.Error("the logout cookie does not expire")
	}
}

func TestRequestsWithoutASession(t *testing.T) {
	p := newPanel(t)
	_, cookie := p.login(p.account("admin"))
	if _, err := p.SessionFromRequest(httptest.NewRequest("GET", "/", nil)); err != ErrNoSession {
		t.Errorf("no cookie: %v", err)
	}
	for _, value := range []string{"", "x", cookie.Value[1:] + "A", string(tokenHash(cookie.Value))} {
		if _, err := p.session(&http.Cookie{Name: cookie.Name, Value: value}); err != ErrNoSession {
			t.Errorf("%q: %v", value, err)
		}
	}
}

func TestIdleSessionExpires(t *testing.T) {
	p := newPanel(t)
	_, cookie := p.login(p.account("admin"))
	p.sleep(time.Hour - time.Millisecond)
	if _, err := p.session(cookie); err != nil {
		t.Fatalf("just before the limit: %v", err)
	}
	p.sleep(time.Hour)
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("at the limit: %v", err)
	}
	p.time = p.time.Add(-time.Hour)
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("an expired session came back: %v", err)
	}
}

func TestBusySessionExpiresAfterTwelveHours(t *testing.T) {
	p := newPanel(t)
	_, cookie := p.login(p.account("admin"))
	end := p.time.Add(12 * time.Hour)
	for ; p.time.Before(end); p.sleep(30 * time.Minute) {
		if _, err := p.session(cookie); err != nil {
			t.Fatalf("%v before the end: %v", end.Sub(p.time), err)
		}
	}
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("at the limit: %v", err)
	}
}

func TestLastSeenIsWrittenOnceAMinute(t *testing.T) {
	p := newPanel(t)
	_, cookie := p.login(p.account("admin"))
	begin := p.time
	lastSeen := func() time.Duration {
		s, err := p.store.SessionByHash(t.Context(), tokenHash(cookie.Value))
		if err != nil {
			t.Fatal(err)
		}
		return s.LastSeenAt.Sub(begin)
	}
	for _, step := range []struct{ sleep, want time.Duration }{
		{59 * time.Second, 0}, {time.Second, time.Minute}, {30 * time.Second, time.Minute}, {time.Minute, 150 * time.Second},
	} {
		p.sleep(step.sleep)
		if _, err := p.session(cookie); err != nil {
			t.Fatal(err)
		}
		if got := lastSeen(); got != step.want {
			t.Errorf("after %v: last seen at %v, want %v", p.time.Sub(begin), got, step.want)
		}
	}
}

// The disk may be full, and the pages that only read are needed then.
func TestASessionLivesOnIfNothingCanBeStored(t *testing.T) {
	p := newPanel(t)
	_, cookie := p.login(p.account("admin"))
	db, err := sql.Open("sqlite", p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER full BEFORE UPDATE ON sessions BEGIN SELECT RAISE(ABORT, 'full'); END"); err != nil {
		t.Fatal(err)
	}
	p.sleep(30 * time.Minute)
	if _, err := p.session(cookie); err != nil {
		t.Errorf("within the hour: %v", err)
	}
	p.sleep(30 * time.Minute)
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("an hour after the last time that was stored: %v", err)
	}
}

func TestPeekingDoesNotKeepASessionAlive(t *testing.T) {
	p := newPanel(t)
	_, cookie := p.login(p.account("admin"))
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(cookie)
	for range 59 {
		p.sleep(time.Minute)
		if s, err := p.PeekSession(r); err != nil || s.Login != "admin" {
			t.Fatalf("session %+v, %v", s, err)
		}
	}
	p.sleep(time.Minute)
	if _, err := p.PeekSession(r); err != ErrNoSession {
		t.Errorf("after an hour: %v", err)
	}
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("the session came back: %v", err)
	}
}

func TestLogout(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, cookie := p.login(a)
	_, other := p.login(a)
	if err := p.Logout(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("after logout: %v", err)
	}
	if _, err := p.session(other); err != nil {
		t.Errorf("the other session: %v", err)
	}
}

func TestLoginRemovesExpiredSessions(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	_, old := p.login(a)
	p.sleep(2 * time.Hour)
	p.login(a)
	if _, err := p.store.SessionByHash(t.Context(), tokenHash(old.Value)); err == nil {
		t.Error("the expired session is still stored")
	}
}
