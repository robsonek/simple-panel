//go:build vm

package vm

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSetupAccountRecovery(t *testing.T) {
	freshInstall(t)
	stopDailyApt(t)
	idleDailyApt(t) // setup enables the timers while the test needs stable packages
	outsideNetwork(t)
	_, key := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", key)
	old, other, fresh := newBrowser(clientIP(2)), newBrowser(clientIP(3)), newBrowser(clientIP(4))
	old.gate = withGate(t) // it must not get into a log either
	other.gate, fresh.gate = old.gate, old.gate

	secrets := map[string]string{
		"gate password": strings.TrimPrefix(old.gate, "panel:"),
		"authorization": base64.StdEncoding.EncodeToString([]byte(old.gate)),
	}
	signIn := func(b *browser, link, name, label string) {
		t.Helper()
		password := rand.Text()
		totp, page := b.redeemAccountLink(t, link, name, password)
		codes := regexp.MustCompile(`\b[A-Z2-7]{4}(-[A-Z2-7]{4}){3}\b`).FindAllString(page.body, -1)
		if len(codes) != 10 || page.header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: expected ten recovery codes on a non-cacheable page", label)
		}
		login := b.signInWithPassword(t, name, password, totp)
		checkSessionCookie(t, login, false)
		secrets[label+" password"] = password
		secrets[label+" link"] = strings.TrimPrefix(link, "/setup/")
		secrets[label+" TOTP"] = totp.Text()
		for _, cookie := range (&http.Response{Header: login.header}).Cookies() { // of the session and of the browser
			secrets[label+" cookie "+cookie.Name] = cookie.Value
		}
		for i, code := range codes {
			secrets[fmt.Sprintf("%s recovery code %d", label, i)] = code
		}
	}
	const linkPattern = `^  https://[^/]+(/setup/\S+)$`
	signIn(old, out.link(t), "admin", "initial")
	signIn(other, mustRun(t, "user", "add", "anna").find(t, linkPattern), "anna", "other")
	reset := func() string { return mustRun(t, "user", "reset", "admin").find(t, linkPattern) }
	first := reset()
	if fresh.get(t, first).status != 200 {
		t.Fatal("first reset link did not open")
	}
	second := reset()
	secrets["superseded link"] = strings.TrimPrefix(first, "/setup/")
	checkExpired := func(link string) {
		t.Helper()
		page := fresh.get(t, link)
		if page.status != 404 || !strings.Contains(page.body, "no longer valid") {
			t.Fatalf("expected an expired link page, got %d", page.status)
		}
		for label, secret := range secrets {
			if strings.Contains(page.body, secret) {
				t.Errorf("expired link page contains %s", label)
			}
		}
	}
	checkExpired(first)
	if old.get(t, "/sites").status != 200 {
		t.Fatal("issuing a reset link ended the initial session")
	}
	signIn(fresh, second, "admin", "reset")
	checkExpired(second)
	if r := old.get(t, "/sites"); r.status != 303 || r.header.Get("Location") != "/login" {
		t.Errorf("initial session after reset: got %d, want redirect to login", r.status)
	}
	if fresh.get(t, "/sites").status != 200 || other.get(t, "/sites").status != 200 {
		t.Error("the new session or the other administrator lost access")
	}
	checkRecoveryTraces(t, secrets)
}

// Check the guest after the requests finish. Report the kind of secret only.
func checkRecoveryTraces(t *testing.T, secrets map[string]string) {
	t.Helper()
	check := func(place, data string) {
		for label, secret := range secrets {
			if secret == "" || strings.Contains(data, secret) {
				t.Errorf("failed non-disclosure check for %s in %s", label, place)
			}
		}
	}
	output(t, "/usr/bin/journalctl", "--sync")
	check("journal", output(t, "/usr/bin/journalctl", "--no-pager", "--all", "--output=export"))
	for _, root := range []string{"/var/log", "/tmp", "/var/tmp"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // a directory that has gone since its parent was read
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err == nil {
				check(path, string(data))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
