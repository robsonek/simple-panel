//go:build vm

package vm

import (
	"crypto/tls"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
)

// Keep the same browser session while certbot replaces the certificate.
// Each request opens a new connection through the firewall and nginx.
func TestSetupTLSPanelSession(t *testing.T) {
	freshInstall(t)
	stopDailyApt(t)
	outsideNetwork(t)
	roots := internet(t)
	points(t, "panel.test", publicIP)
	_, key := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--domain", "panel.test", "--admin-key", key)
	stopDailyApt(t)

	b := newBrowser(clientIP(2))
	b.base = "https://panel.test"
	// Most VM tests use a self-signed certificate. Here the client must
	// verify both the name and the chain before sending any credentials.
	b.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	if r := b.get(t, "/sites"); r.status != 303 || r.header.Get("Location") != "/login" {
		t.Fatalf("expected the panel to ask for a login, got %d", r.status)
	}
	link := out.link(t)
	setup := b.get(t, link)
	if setup.status != 200 || setup.header.Get("Cache-Control") != "no-store" || setup.header.Get("Referrer-Policy") != "strict-origin" {
		t.Fatal("the setup page or its cache and referrer policies did not reach the browser")
	}
	login := b.signIn(t, "admin", b.createAccount(t, link, "admin"))
	checkSessionCookie(t, login, false)
	checkPage := func() {
		t.Helper()
		r := b.get(t, "/sites")
		if r.status != 200 || r.header.Get("Cache-Control") != "no-store" ||
			!strings.Contains(r.header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("expected a private, unframeable page after login, got %d", r.status)
		}
	}
	checkPage()
	// The browser is to come back only over https, and only to the domain: the address is the way in without this certificate.
	for base, want := range map[string]string{b.base: "max-age=2592000", "https://" + serverIP: ""} {
		v := newBrowser(clientIP(2))
		v.base = base
		if r := v.get(t, "/login"); r.status != 200 || strings.Join(r.header.Values("Strict-Transport-Security"), "|") != want {
			t.Errorf("%s: %d, %q", base, r.status, r.header.Values("Strict-Transport-Security"))
		}
	}
	old := served(t, "panel.test", "443")
	output(t, "/usr/bin/certbot", "renew", "--cert-name", "sp-panel.test", "--force-renewal", "--no-random-sleep-on-renew")
	within(t, 30*time.Second, "nginx serves the new certificate", func() bool {
		return !served(t, "panel.test", "443").Equal(old)
	})
	checkPage()
	if r := b.post(t, "/logout", url.Values{}, "Origin", "https://panel.test:8443"); r.status != 403 {
		t.Errorf("logout from a different port: got %d, want 403", r.status)
	}
	checkPage()
	checkPasskey(t, b)
	logout := b.post(t, "/logout", url.Values{}, "Origin", b.base)
	if logout.status != 303 || logout.header.Get("Location") != "/login" {
		t.Fatalf("logout from the panel: got %d, want a redirect to login", logout.status)
	}
	checkSessionCookie(t, logout, true)
	if r := b.get(t, "/sites"); r.status != 303 || r.header.Get("Location") != "/login" {
		t.Errorf("after logout: got %d, want a redirect to login", r.status)
	}
}

// checkPasskey adds a passkey and signs in with it. nginx has to pass on the name and the port at which the
// browser has opened the panel, or no signature would be right.
func checkPasskey(t *testing.T, b *browser) {
	t.Helper()
	device := &passkeytest.Browser{Origin: b.base}
	page := b.post(t, "/account/passkeys", url.Values{"name": {"Phone"}, "current": {accountPassword}, "code": {b.freshCode(t)}})
	m := regexp.MustCompile(`data-options="([^"]+)"`).FindStringSubmatch(page.body)
	if m == nil {
		t.Fatalf("the page asks the browser for no passkey: %d", page.status)
	}
	made, err := device.Create([]byte(html.UnescapeString(m[1])))
	if a := b.post(t, "/account/passkeys/new", url.Values{"passkey": {passkeytest.Must(t, made, err)}}); a.status != 303 {
		t.Fatalf("the passkey was not added: %d %s", a.status, a.body)
	}
	other := newBrowser(clientIP(3))
	other.base, other.Transport = b.base, b.Transport
	signed, err := device.Get([]byte(other.post(t, "/login/passkey/begin", url.Values{}).body))
	login := other.post(t, "/login/passkey", url.Values{"passkey": {passkeytest.Must(t, signed, err)}})
	if login.status != 303 || login.header.Get("Location") != "/" {
		t.Fatalf("sign-in with the passkey: %d %s", login.status, login.body)
	}
	checkSessionCookie(t, login, false)
	if a := other.get(t, "/account"); a.status != 200 || !strings.Contains(a.body, "Phone") {
		t.Errorf("the account after the sign-in: %d", a.status)
	}

	// It confirms as well, here that it is removed.
	m = regexp.MustCompile(`action="(/account/passkeys/\d+/remove)"`).FindStringSubmatch(other.get(t, "/account").body)
	if m == nil {
		t.Fatal("the passkey cannot be removed")
	}
	form := url.Values{}
	for _, field := range hiddenField.FindAllStringSubmatch(other.post(t, m[1], url.Values{}).body, -1) {
		form.Set(html.UnescapeString(field[1]), html.UnescapeString(field[2]))
	}
	form.Set("confirm_passkey", "begin")
	signed, err = device.Get([]byte(other.post(t, m[1], form).body))
	form.Set("confirm_passkey", passkeytest.Must(t, signed, err))
	if a := other.post(t, m[1], form); a.status != 303 || !strings.HasPrefix(a.header.Get("Location"), "/account?said=") {
		t.Errorf("a removal that the passkey confirms: %d %s", a.status, a.body)
	}
}

func checkSessionCookie(t *testing.T, r answer, expired bool) {
	t.Helper()
	cookies := (&http.Response{Header: r.header}).Cookies()
	// Whoever signs in also gets the mark by which the browser is known. It stays when he signs out.
	want := 2
	if expired {
		want = 1
	}
	if len(cookies) != want {
		t.Fatalf("got %d cookies, want %d", len(cookies), want)
	}
	if !expired {
		if k := cookies[1]; k.Name != "__Host-known" || k.Path != "/" || k.Domain != "" || !k.Secure || !k.HttpOnly || k.SameSite != http.SameSiteStrictMode || k.MaxAge <= 0 {
			t.Errorf("incorrect mark of the browser through nginx: %s", k.Name)
		}
	}
	c := cookies[0]
	if c.Name != "__Host-simple_panel" || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly ||
		c.SameSite != http.SameSiteStrictMode || (c.MaxAge < 0) != expired || (c.Value == "") != expired {
		t.Errorf("incorrect session cookie through nginx (expired=%t)", expired)
	}
}
