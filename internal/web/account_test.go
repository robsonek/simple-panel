package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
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

// Somebody has a copy of a session, and enters wrong codes again and again. Its owner ends it with a new password all the same.
func TestACopiedSessionDoesNotKeepItsOwnerFromEndingIt(t *testing.T) {
	p := newServerPanel(t)
	copied := p.cookie
	p.signIn()
	own := p.cookie
	wrong := func() {
		t.Helper()
		p.cookie = copied
		var res response
		for range 6 {
			res = p.post("/server/reboot", "boot", "one", codeField, "000000")
		}
		if res.StatusCode != http.StatusTooManyRequests {
			t.Errorf("the sixth wrong code: %d", res.StatusCode)
		}
		p.cookie = own
	}
	for range 3 {
		wrong()
		p.time = p.time.Add(15*time.Minute + time.Second)
		p.get("/")
	}
	wrong()
	if res := p.confirm(p.post("/server/reboot", "boot", "one")); res.StatusCode != http.StatusSeeOther {
		t.Errorf("the owner confirms something: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobFailed, "")
	p.cookie = copied
	if res := p.post("/server/reboot", "boot", "one", codeField, p.code()); res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("the code of the owner gives the copy new attempts: %d", res.StatusCode)
	}
	p.cookie = own
	if res := p.post("/account/password", "current", p.password, "password", "another good password", "password2", "another good password", "code", p.code()); res.StatusCode != http.StatusSeeOther {
		t.Errorf("a new password: %d %s", res.StatusCode, res.text())
	}
	p.cookie = copied
	if res := p.get("/"); !res.redirectsTo("/login") {
		t.Errorf("the copy still works: %d", res.StatusCode)
	}
}

func TestAllAccountsAreListed(t *testing.T) {
	p := signedIn(t)
	if _, err := p.Auth.CreateAccountToken(t.Context(), "anna"); err != nil {
		t.Fatal(err)
	}
	page := p.get("/account")
	wantText(t, "accounts", page, "admin", "(you)", "Signed in", "anna", "Not created yet", "Only root can add", "sudo simple-panel user add LOGIN")
	p.account("bob")
	page = p.get("/account")
	if admin, bob := page.rowOf("admin (you)"), page.rowOf("bob"); !strings.HasPrefix(admin, "Signed in, last seen 23 Dec 2026") || !strings.HasPrefix(bob, "Not signed in , created 23 Dec 2026") {
		t.Errorf("admin: %q, bob: %q", admin, bob)
	}
	if strings.Contains(page.body, "/setup/") {
		t.Error("the page tells the link")
	}
	// Also beside a mistake.
	if res := p.post("/account/password", "current", "x", "password", "a", "password2", "b"); !strings.Contains(res.text(), "All accounts of this panel") || !strings.Contains(res.text(), "anna") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

func TestADeletedAccountIsOutAtOnce(t *testing.T) {
	p := signedIn(t)
	job, err := p.Queue.Enqueue(t.Context(), "x", struct{}{}, "Something", 1)
	if err != nil {
		t.Fatal(err)
	}
	cookie := p.cookie
	p.account("bob")
	if _, waiting, err := p.Auth.DeleteAccount(t.Context(), "admin", "root"); err != nil || waiting > 1 {
		t.Fatal(err)
	}
	p.cookie = cookie
	if res := p.get("/account"); res.StatusCode != 303 {
		t.Errorf("the session goes on: %d", res.StatusCode)
	}
	p.signIn()
	// The history does not say that the panel has done it.
	wantText(t, "job", p.get(fmt.Sprintf("/jobs/%d", job)), "Started by", "admin")
}
