package web

import (
	"net/http"
	"strings"
	"testing"
)

func TestChangePassword(t *testing.T) {
	p := signedIn(t)
	const next = "another horse battery"
	entry := func(result string) string { return "admin | password.change | admin | " + clientIP + " | " + result }

	res := p.post("/account/password", "current", "wrong", "password", next, "password2", next, "code", p.code())
	if res.StatusCode != 422 || !strings.Contains(res.text(), "Wrong current password or code") {
		t.Errorf("wrong password: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit(entry("invalid credentials"))
	for name, fields := range map[string][]string{
		"password2": {"password", next, "password2", "different"},
		"password":  {"password", "short", "password2", "short"},
	} {
		res := p.post("/account/password", append(fields, "current", goodPassword, "code", p.code())...)
		found := false
		for n := range res.nodes() {
			found = found || attr(n, "aria-invalid") == "true" && attr(n, "name") == name
		}
		if res.StatusCode != 422 || !found {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}

	copied := p.cookie
	res = p.post("/account/password", "current", goodPassword, "password", next, "password2", next, "code", p.code())
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.wantAudit(entry("ok"))
	if res := p.get(res.Header.Get("Location")); res.StatusCode != 200 || !strings.Contains(res.text(), "Password changed") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if all := strings.Join(p.audited(), "\n") + p.log.String(); strings.Contains(all, next) || strings.Contains(all, goodPassword) {
		t.Errorf("a password is in a log: %s", all)
	}
	p.cookie = copied
	if res := p.get("/account"); !res.redirectsTo("/login") {
		t.Errorf("a copy of the cookie still works: %d", res.StatusCode)
	}
	p.cookie = nil
	if res := p.post("/login", "login", "admin", "password", next, "code", p.code()); !res.redirectsTo("/") {
		t.Errorf("login with the new password: %d", res.StatusCode)
	}
}

func TestChangePasswordIsLimited(t *testing.T) {
	p := signedIn(t)
	var res response
	for range 6 {
		res = p.post("/account/password", "current", "wrong", "password", goodPassword, "password2", goodPassword, "code", "000000")
	}
	if res.StatusCode != http.StatusTooManyRequests || !strings.Contains(res.text(), "15 minutes") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | password.change | admin | " + clientIP + " | too many attempts")
}
