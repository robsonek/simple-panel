package web

import (
	"bytes"
	"encoding/base64"
	"image/png"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

var recoveryCode = regexp.MustCompile(`\b[A-Z2-7]{4}(-[A-Z2-7]{4}){3}\b`)

func TestSetupCreatesAnAccount(t *testing.T) {
	p := newPanel(t)
	link := p.setupLink("")
	page := p.get(link)
	checkHeaders(t, "setup form", page, "no-store", "strict-origin")
	if page.StatusCode != 200 {
		t.Fatalf("%d %s", page.StatusCode, page.text())
	}
	images := 0
	for n := range page.nodes() {
		if data, ok := strings.CutPrefix(attr(n, "src"), "data:image/png;base64,"); ok {
			images++
			raw, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				t.Fatal(err)
			}
			if img, err := png.Decode(bytes.NewReader(raw)); err != nil || img.Bounds().Dx() < 100 {
				t.Errorf("QR code: %v", err)
			}
			if attr(n, "alt") == "" {
				t.Error("the QR code has no alternative text")
			}
		}
	}
	if images != 1 {
		t.Errorf("%d QR codes", images)
	}

	res := p.setup(link, "Admin")
	checkHeaders(t, "recovery codes", res, "no-store", "strict-origin")
	if res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	codes := recoveryCode.FindAllString(res.text(), -1)
	if len(codes) != 10 || !strings.Contains(res.text(), "cannot be used again") {
		t.Errorf("codes %q on %s", codes, res.text())
	}
	p.wantAudit("admin | account.create | admin | " + clientIP + " | ok")

	// The link works once, and the codes are not shown again.
	for name, again := range map[string]response{"GET": p.get(link), "POST": p.post(link)} {
		if again.StatusCode != http.StatusNotFound || !strings.Contains(again.text(), "no longer valid") || recoveryCode.MatchString(again.text()) {
			t.Errorf("%s again: %d %s", name, again.StatusCode, again.text())
		}
	}
	if res := p.post("/login", "login", "admin", "password", goodPassword, "code", codes[0]); !res.redirectsTo("/") {
		t.Errorf("login with a recovery code: %d", res.StatusCode)
	}
	all := strings.Join(p.audited(), "\n") + p.log.String() + p.failures.String()
	for _, secret := range []string{goodPassword, codes[0], codes[1], strings.TrimPrefix(link, "/setup/"), p.totp.Text()} {
		if strings.Contains(all, secret) {
			t.Errorf("%q is in a log", secret)
		}
	}
}

func TestSetupResetsAnAccount(t *testing.T) {
	p := signedIn(t)
	link := p.setupLink("admin")
	page := p.get(link)
	checkHeaders(t, "reset form", page, "no-store", "strict-origin")
	if page.StatusCode != 200 || page.inputs().Get("login") != "admin" || !strings.Contains(page.text(), "Reset") {
		t.Errorf("%d %s", page.StatusCode, page.text())
	}
	if res := p.setup(link, "admin"); res.StatusCode != 200 || len(recoveryCode.FindAllString(res.text(), -1)) != 10 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | account.reset | admin | " + clientIP + " | ok")
	if res := p.get("/"); !res.redirectsTo("/login") {
		t.Errorf("an old session survived the reset: %d", res.StatusCode)
	}
}

func TestSetupReportsErrorsNextToTheField(t *testing.T) {
	p := newPanel(t)
	link := p.setupLink("")
	p.totp = secretOf(t, p.get(link))
	const typed = "typed password"
	for name, tt := range map[string]struct {
		login, password, repeat, code string
		field                         string
	}{
		"login":        {"-x", typed, typed, p.code(), "login"},
		"short":        {"new", "short", "short", p.code(), "password"},
		"repeat":       {"new", typed, "typed passwort", p.code(), "password2"},
		"wrong code":   {"new", typed, typed, "000000", "code"},
		"missing code": {"new", typed, typed, "", "code"},
	} {
		if tt.code != "000000" && tt.code != "" {
			tt.code = p.code()
		}
		res := p.post(link, "login", tt.login, "password", tt.password, "password2", tt.repeat, "code", tt.code)
		if res.StatusCode != 422 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
		invalid := ""
		for n := range res.nodes() {
			if attr(n, "aria-invalid") == "true" {
				invalid += attr(n, "name")
			}
		}
		if invalid != tt.field {
			t.Errorf("%s: the error is at %q, want %q", name, invalid, tt.field)
		}
		if got := res.inputs(); got.Get("login") != tt.login || strings.Contains(res.body, typed) {
			t.Errorf("%s: fields %v", name, got)
		}
	}
	if res := p.setup(link, "new"); res.StatusCode != 200 {
		t.Errorf("the link does not work after the errors: %d %s", res.StatusCode, res.text())
	}
}

func TestExpiredSetupLink(t *testing.T) {
	p := newPanel(t)
	link := p.setupLink("")
	p.time = p.time.Add(30 * time.Minute)
	if res := p.get(link); res.StatusCode != http.StatusNotFound {
		t.Errorf("%d", res.StatusCode)
	}
}

func TestSetupAuditNamesTheAccount(t *testing.T) {
	p := newPanel(t)
	if res := p.setup(p.setupLink(""), "\u212Aasia"); res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.wantAudit("kasia | account.create | kasia | " + clientIP + " | ok")

	link := p.setupLink("kasia")
	p.post(link, "login", "\u212Aasia", "password", goodPassword, "password2", goodPassword, "code", "000000")
	p.wantAudit("kasia | account.reset | kasia | " + clientIP + " | wrong code")
	if res := p.setup(link, "\u212Aasia"); res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.wantAudit("kasia | account.reset | kasia | " + clientIP + " | ok")

	// Nobody has an account yet, and what was typed may be a password.
	p = newPanel(t)
	p.post(p.setupLink(""), "login", "typed", "password", goodPassword, "password2", goodPassword, "code", "000000")
	p.wantAudit("(unknown) | account.create | (unknown) | " + clientIP + " | wrong code")
}

// Anybody can send such requests, so they must not fill the database.
func TestInvalidSetupLinksAreLoggedAndNotAudited(t *testing.T) {
	p := newPanel(t)
	expired := p.setupLink("")
	p.time = p.time.Add(time.Hour)
	for _, link := range []string{"/setup/made-up", expired} {
		before := p.log.String()
		if res := p.post(link, "login", "admin"); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", link, res.StatusCode)
		}
		line := strings.TrimPrefix(p.log.String(), before)
		if strings.Count(line, "\n") != 1 || !strings.Contains(line, clientIP) || strings.Contains(line, strings.TrimPrefix(link, "/setup/")) {
			t.Errorf("%s: logged %q, want one line with the address and without the token", link, line)
		}
	}
	if got := p.audited(); len(got) != 0 {
		t.Errorf("audited %q", got)
	}
}
