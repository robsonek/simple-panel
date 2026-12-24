package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

func TestLoginAndSignOut(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	if res := p.get("/login"); res.StatusCode != 200 || !strings.Contains(res.text(), "Sign in") {
		t.Errorf("login page: %d", res.StatusCode)
	}
	if res := p.post("/login", "login", "Admin", "password", p.password, "code", p.code()); !res.redirectsTo("/") {
		t.Fatalf("login: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | login | admin | " + clientIP + " | ok")
	if res := p.get("/sites"); res.StatusCode != 200 || !strings.Contains(res.text(), "admin") {
		t.Errorf("home: %d %s", res.StatusCode, res.text())
	}
	if res := p.get("/login"); !res.redirectsTo("/") {
		t.Errorf("login page with a session: %d", res.StatusCode)
	}

	stolen := p.cookie
	if res := p.post("/logout"); !res.redirectsTo("/login") || p.cookie != nil {
		t.Errorf("sign out: %d, cookie %v", res.StatusCode, p.cookie)
	}
	p.wantAudit("admin | logout | admin | " + clientIP + " | ok")
	p.cookie = stolen
	if res := p.get("/"); !res.redirectsTo("/login") {
		t.Errorf("the session works after signing out: %d", res.StatusCode)
	}
	if p.failures.String() != "" {
		t.Errorf("failed logins logged: %q", p.failures)
	}
}

func TestFailedLogin(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	const secret = "my-secret-password"
	for name, tt := range map[string]struct {
		login, actor string
	}{
		"wrong password": {" ADMIN ", "admin"},
		// People type their password into the wrong field.
		"unknown account": {secret, "(unknown)"},
		"hostile login":   {"x\n203.0.113.9 login failed", "(unknown)"},
	} {
		before := p.failures.String()
		res := p.post("/login", "login", tt.login, "password", secret, "code", p.code())
		if res.StatusCode != 422 || !strings.Contains(res.text(), "Wrong login, password or code") || p.cookie != nil {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
		wantText(t, name, res, "After five failures", "for an hour", "SSH stays open")
		if got := res.inputs(); got.Get("login") != strings.ReplaceAll(tt.login, "\n", "") && got.Get("login") != tt.login || got.Get("password") != "" || got.Get("code") != "" {
			t.Errorf("%s: fields %v", name, got)
		}
		p.wantAudit(fmt.Sprintf("%s | login | %[1]s | %s | invalid credentials", tt.actor, clientIP))
		if got := strings.TrimPrefix(p.failures.String(), before); got != clientIP+" login failed\n" {
			t.Errorf("%s: logged %q", name, got)
		}
	}
	if all := strings.Join(p.audited(), "\n") + p.log.String() + p.failures.String(); strings.Contains(all, secret) {
		t.Errorf("the password is in a log: %s", all)
	}
}

func TestTooManyLogins(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	for range 5 {
		p.post("/login", "login", "admin", "password", "wrong", "code", "000000")
	}
	res := p.post("/login", "login", "admin", "password", p.password, "code", p.code())
	if res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	wantText(t, "too many", res, "was not checked", "15 minutes", "within an hour")
	p.wantAudit("admin | login | admin | " + clientIP + " | too many attempts")
	// The sixth was not checked, so it says nothing about who sent it.
	if n := strings.Count(p.failures.String(), "\n"); n != 5 {
		t.Errorf("%d failures logged, want 5", n)
	}
}

// Anybody can be refused without end, which must not fill the database.
func TestRepeatedRefusalsShareAnEntry(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	tooLong := strings.Repeat("x", 2000) // is refused without counting as an attempt
	from := func(addr, login, password, code string) {
		r := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"login": {login}, "password": {password}, "code": {code}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = addr + ":1234"
		p.send(r)
	}
	for range 50 {
		from("203.0.113.1", "admin", tooLong, "000000")
	}
	first := "admin | login | admin | 203.0.113.1 | invalid credentials"
	if got := p.audited(); len(got) != sameRefusals || got[len(got)-1] != first {
		t.Fatalf("%d entries: %q", len(got), got)
	}
	// Whoever gets in then is seen after the sum.
	if res := p.post("/login", "login", "admin", "password", p.password, "code", p.code()); !res.redirectsTo("/") {
		t.Fatalf("%d", res.StatusCode)
	}
	got := p.audited()
	if want := []string{first + ", 40 more times", "admin | login | admin | " + clientIP + " | ok"}; !slices.Equal(got[len(got)-2:], want) {
		t.Errorf("entries %q", got)
	}

	// From many addresses, as somebody with a network of IPv6 has them.
	for i := range 2 * allRefusals {
		from(fmt.Sprintf("[2001:db8::%x]", i+1), "admin", tooLong, "000000")
	}
	if got := p.audited(); len(got) > allRefusals+5 {
		t.Errorf("%d entries", len(got))
	}
	p.refusals.finish()
	got = p.audited()
	if last := got[len(got)-1]; !regexp.MustCompile(`^\(unknown\) \| other refusals \| \(unknown\) \|  \| 1[0-9][0-9] more$`).MatchString(last) {
		t.Errorf("the last entry is %q", last)
	}
	// The next hour begins anew.
	from("203.0.113.1", "admin", tooLong, "000000")
	p.wantAudit(first)
}

func TestRefusalsEndTheirPeriodByThemselves(t *testing.T) {
	entries := make(chan store.AuditEntry, 100)
	r := &refusals{period: 20 * time.Millisecond, write: func(e store.AuditEntry) { entries <- e }}
	for range sameRefusals + 3 {
		r.add(store.AuditEntry{At: time.Now(), Action: "login", Result: resultInvalid})
	}
	for range sameRefusals {
		if e := <-entries; e.Result != resultInvalid {
			t.Errorf("entry %+v", e)
		}
	}
	if e := <-entries; e.Result != resultInvalid+", 3 more times" || e.At.IsZero() {
		t.Errorf("sum %+v", e)
	}
}

func TestLoginGivesUpWhenTheServerIsBusy(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	if p.authTimeout != 10*time.Second {
		t.Errorf("timeout %v", p.authTimeout)
	}
	p.authTimeout = time.Nanosecond
	res := p.post("/login", "login", "admin", "password", p.password, "code", p.code())
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(res.text(), "busy") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.wantAudit("(unknown) | login | (unknown) | " + clientIP + " | not checked, server busy")
	if p.failures.String() != "" {
		t.Errorf("counted as a failed login: %q", p.failures)
	}
}

// fail2ban matches this line, so a change here needs one in its filter.
func TestLoginFailedFormat(t *testing.T) {
	line := regexp.MustCompile(`^(\S+) login failed$`)
	for _, addr := range []string{"203.0.113.9", "2001:db8::1"} {
		got := fmt.Sprintf(LoginFailedFormat, netip.MustParseAddr(addr))
		if m := line.FindStringSubmatch(got); m == nil || m[1] != addr {
			t.Errorf("line %q", got)
		}
	}

	p := newPanel(t)
	r := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"login": {"admin"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = "[2001:db8::7]:1234"
	p.send(r)
	if got := p.failures.String(); got != "2001:db8::7 login failed\n" {
		t.Errorf("logged %q", got)
	}
}

// writerFunc is an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The client must not be able to keep the account out of the audit log.
func TestLoginAuditNamesTheAccount(t *testing.T) {
	t.Run("the client leaves", func(t *testing.T) {
		p := newPanel(t)
		p.account("admin")
		ctx, cancel := context.WithCancel(t.Context())
		// The line for fail2ban comes right after the check of the password.
		p.failedLogins.SetOutput(writerFunc(func(b []byte) (int, error) { cancel(); return len(b), nil }))
		form := url.Values{"login": {"admin"}, "password": {"wrong"}, "code": {"000000"}}
		r := httptest.NewRequestWithContext(ctx, "POST", "/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		p.send(r)
		if ctx.Err() == nil {
			t.Fatal("the request was not cancelled")
		}
		p.wantAudit("admin | login | admin | " + clientIP + " | invalid credentials")
	})
	t.Run("another spelling", func(t *testing.T) {
		p := newPanel(t)
		p.account("kasia")
		const kelvin = "\u212Aasia" // K as the Kelvin sign, which becomes k in lower case
		p.post("/login", "login", kelvin, "password", "wrong", "code", "000000")
		p.wantAudit("kasia | login | kasia | " + clientIP + " | invalid credentials")
		if res := p.post("/login", "login", kelvin, "password", p.password, "code", p.code()); !res.redirectsTo("/") {
			t.Errorf("%d", res.StatusCode)
		}
		p.wantAudit("kasia | login | kasia | " + clientIP + " | ok")
	})
}

func TestLoginAnswerDoesNotTellWhetherTheAccountExists(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	// Each login has an address of its own, because the limit counts those too.
	answer := func(login, addr string) string {
		form := url.Values{"login": {login}, "password": {"wrong"}, "code": {"000000"}}
		r := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = addr
		res := p.send(r)
		return fmt.Sprint(res.StatusCode, res.Header, strings.ReplaceAll(res.body, `value="`+login+`"`, ""))
	}
	// The sixth attempt is refused without a check.
	for i := range 6 {
		if known, unknown := answer("admin", "192.0.2.1:1"), answer("other", "192.0.2.2:1"); known != unknown {
			t.Fatalf("attempt %d: the answers differ:\n%s\n%s", i+1, known, unknown)
		}
	}
}
