package auth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
	"github.com/robsonek/simple-panel/internal/store"
)

const panelOrigin = "https://panel.example.com:8443"

var here = PlaceOf("panel.example.com:8443")

// creation is BeginPasskeyCreation with the password of the user and a fresh code.
func (p *panel) creation(s *Session, at Place, name string) ([]byte, error) {
	p.t.Helper()
	p.sleep(totpPeriod)
	a := p.accounts[s.Login]
	return p.BeginPasskeyCreation(p.t.Context(), s, at, name, a.password, a.totp.Code(p.time))
}

// addPasskey gives the user of the session a passkey in the browser.
func (p *panel) addPasskey(s *Session, b *passkeytest.Browser, name string) {
	p.t.Helper()
	asked, err := p.creation(s, here, name)
	if err != nil {
		p.t.Fatal(err)
	}
	answer, err := b.Create(asked)
	if got, err := p.CreatePasskey(p.t.Context(), s, here, passkeytest.Must(p.t, answer, err), home); err != nil || got != name {
		p.t.Fatalf("CreatePasskey: %q, %v", got, err)
	}
}

// withPasskey returns a panel with an account that is signed in and has a passkey in the browser.
func withPasskey(t *testing.T, b *passkeytest.Browser) (*panel, *account, *Session) {
	t.Helper()
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	b.Origin = panelOrigin
	p.addPasskey(s, b, "Laptop")
	return p, a, s
}

func (p *panel) passkeyLogin(b *passkeytest.Browser) (*http.Cookie, error) {
	p.t.Helper()
	asked, err := p.BeginPasskeyLogin(here, home)
	if err != nil {
		p.t.Fatal(err)
	}
	answer, err := b.Get(asked)
	cookie, _, _, err := p.PasskeyLogin(p.t.Context(), here, passkeytest.Must(p.t, answer, err), home)
	return cookie, err
}

func (p *panel) signed(s *Session, b *passkeytest.Browser, request ...string) string {
	p.t.Helper()
	asked, err := p.BeginPasskeyConfirmation(p.t.Context(), s, here, request)
	if err != nil {
		p.t.Fatal(err)
	}
	answer, err := b.Get(asked)
	return passkeytest.Must(p.t, answer, err)
}

func (p *panel) confirmed(s *Session, request []string, answer string) error {
	p.t.Helper()
	name, err := p.ConfirmWithPasskey(p.t.Context(), s, PasskeyAnswer{here, request, answer})
	if (name != "") != (err == nil) {
		p.t.Errorf("ConfirmWithPasskey: %q, %v", name, err)
	}
	return err
}

// logged returns what is logged from now on until the end of the test, of any level.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	log, before := &bytes.Buffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })
	return log
}

func (p *panel) onlyPasskey(s *Session) store.Passkey {
	p.t.Helper()
	list, err := p.Passkeys(p.t.Context(), s)
	if err != nil || len(list) != 1 {
		p.t.Fatalf("%d passkeys, %v", len(list), err)
	}
	return list[0]
}

func TestPasskeysSignInAndConfirm(t *testing.T) {
	for name, b := range map[string]*passkeytest.Browser{
		"ES256": {}, "EdDSA": {Algorithm: passkeytest.EdDSA}, "RS256": {Algorithm: passkeytest.RS256},
		"synced": {Synced: true}, "counts": {Counts: true}, "signs its own statement": {Statement: "packed"},
	} {
		t.Run(name, func(t *testing.T) {
			p, _, s := withPasskey(t, b)
			if got := p.onlyPasskey(s); got.Domain != "panel.example.com" || !got.LastUsedAt.IsZero() || !got.CreatedAt.Equal(p.time) ||
				got.BackupEligible != b.Synced || got.BackedUp != b.Synced || !slices.Equal(got.Transports, []string{"internal", "hybrid"}) {
				t.Errorf("stored: %+v", got)
			}
			p.sleep(50 * time.Minute)
			for range 2 {
				asked, err := p.BeginPasskeyLogin(here, home)
				if err != nil {
					t.Fatal(err)
				}
				answer, err := b.Get(asked)
				cookie, account, passkey, err := p.PasskeyLogin(t.Context(), here, passkeytest.Must(t, answer, err), home)
				if err != nil || account != "admin" || passkey != "Laptop" {
					t.Fatalf("PasskeyLogin: %q, %q, %v", account, passkey, err)
				}
				if s, err := p.session(cookie); err != nil || s.Login != "admin" {
					t.Errorf("the session: %+v, %v", s, err)
				}
			}
			if got := p.onlyPasskey(s); !got.LastUsedAt.Equal(p.time) {
				t.Errorf("last used at %v, want %v", got.LastUsedAt, p.time)
			}
			if err := p.confirmed(s, []string{"delete", "a.example"}, p.signed(s, b, "delete", "a.example")); err != nil {
				t.Errorf("ConfirmWithPasskey: %v", err)
			}
		})
	}
}

// Whatever is wrong with a signature, nobody gets in, nothing is confirmed, and it counts as a failure.
func TestWrongSignaturesAreRefused(t *testing.T) {
	flip := func(field string) func(map[string]any) {
		return func(answer map[string]any) {
			data, _ := base64.RawURLEncoding.DecodeString(answer[field].(string))
			data[len(data)-1] ^= 1
			answer[field] = base64.RawURLEncoding.EncodeToString(data)
		}
	}
	for name, spoil := range map[string]func(*passkeytest.Browser){
		// A site can have a name below the domain of the panel, and a browser lets it ask.
		"a site below the domain":     func(b *passkeytest.Browser) { b.Origin = "https://shop.panel.example.com" },
		"the same with the port":      func(b *passkeytest.Browser) { b.Origin = "https://shop.panel.example.com:8443" },
		"another port of the server":  func(b *passkeytest.Browser) { b.Origin = "https://panel.example.com:9443" },
		"the default port":            func(b *passkeytest.Browser) { b.Origin = "https://panel.example.com" },
		"a site above":                func(b *passkeytest.Browser) { b.Origin, b.Careless = "https://example.com:8443", true },
		"without TLS":                 func(b *passkeytest.Browser) { b.Origin, b.Careless = "http://panel.example.com:8443", true },
		"another site":                func(b *passkeytest.Browser) { b.Origin, b.Careless = "https://evil.example:8443", true },
		"in a frame of another site":  func(b *passkeytest.Browser) { b.CrossOrigin = true },
		"in a frame, with its name":   func(b *passkeytest.Browser) { b.ClientData = func(d map[string]any) { d["topOrigin"] = panelOrigin } },
		"nobody has touched it":       func(b *passkeytest.Browser) { b.Absent = true },
		"nobody was checked":          func(b *passkeytest.Browser) { b.Unverified = true },
		"signed for a new passkey":    func(b *passkeytest.Browser) { b.ClientData = func(d map[string]any) { d["type"] = "webauthn.create" } },
		"another signature":           func(b *passkeytest.Browser) { b.Answer = flip("signature") },
		"other data than were signed": func(b *passkeytest.Browser) { b.Answer = flip("authenticatorData") },
		"the handle of another one":   func(b *passkeytest.Browser) { b.Rename(bytes.Repeat([]byte{7}, 32)) },
		"synced, which it cannot be":  func(b *passkeytest.Browser) { b.Sync(true) },
	} {
		t.Run(name, func(t *testing.T) {
			b := &passkeytest.Browser{}
			p, _, s := withPasskey(t, b)
			good := b.Copy()
			spoil(b)
			for range maxFailures {
				if cookie, err := p.passkeyLogin(b); err != ErrInvalidCredentials || cookie != nil {
					t.Fatalf("PasskeyLogin: %v, %v", cookie, err)
				}
				if err := p.confirmed(s, []string{"x"}, p.signed(s, b, "x")); err != ErrInvalidCredentials {
					t.Fatalf("ConfirmWithPasskey: %v", err)
				}
			}
			if !p.onlyPasskey(s).LastUsedAt.IsZero() {
				t.Error("the passkey counts as used")
			}
			if _, err := p.passkeyLogin(good); err != ErrTooManyAttempts {
				t.Errorf("PasskeyLogin after %d failures: %v", maxFailures, err)
			}
			if err := p.confirmed(s, []string{"x"}, p.signed(s, good, "x")); err != ErrTooManyAttempts {
				t.Errorf("ConfirmWithPasskey after %d failures: %v", maxFailures, err)
			}
			p.sleep(pause)
			if _, err := p.passkeyLogin(good); err != nil {
				t.Errorf("PasskeyLogin after the pause: %v", err)
			}
		})
	}
}

func TestASuccessForgetsTheFailuresBefore(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	for range 3 {
		for _, wrong := range []bool{true, true, true, true, false} {
			b.Absent = wrong
			if _, err := p.passkeyLogin(b); (err != nil) != wrong {
				t.Fatalf("PasskeyLogin, wrong %v: %v", wrong, err)
			}
			if err := p.confirmed(s, nil, p.signed(s, b)); (err != nil) != wrong {
				t.Fatalf("ConfirmWithPasskey, wrong %v: %v", wrong, err)
			}
		}
	}
}

// A signature that has no user handle does not say for whom it is.
func TestASignInHasToNameTheAccount(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	b.Answer = func(answer map[string]any) { delete(answer, "userHandle") }
	if _, err := p.passkeyLogin(b); err != ErrInvalidCredentials {
		t.Errorf("PasskeyLogin: %v", err)
	}
	// With a session, the account is known. Keys that are no passkeys leave it out.
	if err := p.confirmed(s, nil, p.signed(s, b)); err != nil {
		t.Errorf("ConfirmWithPasskey: %v", err)
	}
}

func TestAChallengeWorksOnce(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	asked, err := p.BeginPasskeyLogin(here, home)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := b.Get(asked)
	login := passkeytest.Must(t, answer, err)
	confirmation := p.signed(s, b, "delete")

	const many = 20
	results := make([][2]error, many)
	var wait sync.WaitGroup
	for i := range many {
		wait.Go(func() {
			_, _, _, results[i][0] = p.PasskeyLogin(t.Context(), here, login, home)
			results[i][1] = p.confirmed(s, []string{"delete"}, confirmation)
		})
	}
	wait.Wait()
	for kind, name := range []string{"sign-ins", "confirmations"} {
		good := 0
		for _, r := range results {
			if r[kind] == nil {
				good++
			} else if r[kind] != ErrPasskeyExpired {
				t.Errorf("%s: %v", name, r[kind])
			}
		}
		if good != 1 {
			t.Errorf("%d %s with one signature", good, name)
		}
	}
	// What was sent twice is no attempt to guess.
	if _, err := p.passkeyLogin(b); err != nil {
		t.Errorf("another sign-in: %v", err)
	}
}

func TestAFailureUsesTheChallengeUp(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	answer := p.signed(s, b, "delete a")
	if err := p.confirmed(s, []string{"delete b"}, answer); err != ErrInvalidCredentials {
		t.Errorf("for another request: %v", err)
	}
	if err := p.confirmed(s, []string{"delete a"}, answer); err != ErrPasskeyExpired {
		t.Errorf("for the right one, afterwards: %v", err)
	}
}

func TestAChallengeLivesShortly(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	for range maxFailures + 1 { // none of them counts as a failure
		answer := p.signed(s, b, "delete")
		p.sleep(challengeLife)
		if err := p.confirmed(s, []string{"delete"}, answer); err != ErrPasskeyExpired {
			t.Errorf("after %v: %v", challengeLife, err)
		}
	}
	answer := p.signed(s, b, "delete")
	for _, begin := range []func() ([]byte, error){
		func() ([]byte, error) { return p.BeginPasskeyLogin(here, home) },
		func() ([]byte, error) { return p.BeginPasskeyConfirmation(t.Context(), s, here, nil) },
	} {
		asked, err := begin()
		if err != nil {
			t.Fatal(err)
		}
		b.Timeout = 0
		if _, err := b.Get(asked); err != nil || b.Timeout != challengeLife {
			t.Errorf("the browser waits %v, and the panel %v, %v", b.Timeout, challengeLife, err)
		}
	}
	p.sleep(challengeLife - time.Second)
	if err := p.confirmed(s, []string{"delete"}, answer); err != nil {
		t.Errorf("shortly before: %v", err)
	}
	for late, want := range map[time.Duration]error{creationLife - time.Second: nil, creationLife: ErrPasskeyExpired} {
		fresh := &passkeytest.Browser{Origin: panelOrigin}
		asked, err := p.creation(s, here, "Phone "+late.String())
		if err != nil {
			t.Fatal(err)
		}
		answer, err := fresh.Create(asked)
		if fresh.Timeout != creationLife {
			t.Errorf("the browser waits %v for a new passkey, and the panel %v", fresh.Timeout, creationLife)
		}
		p.sleep(late)
		if _, err := p.CreatePasskey(t.Context(), s, here, passkeytest.Must(t, answer, err), home); err != want {
			t.Errorf("a new passkey after %v: %v, want %v", late, err, want)
		}
	}
}

// A signature is only worth something for what it was asked for, in the session that has asked.
func TestAChallengeIsForOnePurposeAndSession(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, s := withPasskey(t, b)
	other, _ := p.login(a)
	stranger, _ := p.login(p.account("other"))

	asked, err := p.BeginPasskeyLogin(here, home)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := b.Get(asked)
	login := passkeytest.Must(t, answer, err)
	if err := p.confirmed(s, nil, login); err != ErrPasskeyExpired {
		t.Errorf("a sign-in confirms: %v", err)
	}
	confirmation := p.signed(s, b, "delete")
	if _, _, _, err := p.PasskeyLogin(t.Context(), here, confirmation, home); err != ErrPasskeyExpired {
		t.Errorf("a confirmation signs in: %v", err)
	}
	for name, session := range map[string]*Session{"another session of the user": other, "another user": stranger} {
		if err := p.confirmed(session, []string{"delete"}, confirmation); err != ErrPasskeyExpired {
			t.Errorf("%s: %v", name, err)
		}
	}
	// None of that has used them up.
	if err := p.confirmed(s, []string{"delete"}, confirmation); err != nil {
		t.Errorf("the session itself: %v", err)
	}
	if _, _, _, err := p.PasskeyLogin(t.Context(), here, login, home); err != nil {
		t.Errorf("the sign-in itself: %v", err)
	}

	ended := p.signed(s, b, "delete")
	if err := p.Logout(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err := p.confirmed(s, []string{"delete"}, ended); err != ErrNoSession {
		t.Errorf("after the end of the session: %v", err)
	}
}

func TestAConfirmationIsForThisRequest(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	request := []string{"/sites/1/delete", "Delete the site", "a.example", "x=1"}
	for name, other := range map[string][]string{
		"another site":        {"/sites/2/delete", "Delete the site", "a.example", "x=1"},
		"another field":       {"/sites/1/delete", "Delete the site", "a.example", "x=2"},
		"cut in other places": {"/sites/1/delete", "Delete the sitea.example", "", "x=1"},
		"one more":            {"/sites/1/delete", "Delete the site", "a.example", "x=1", ""},
		"one less":            {"/sites/1/delete", "Delete the site", "a.example"},
		"nothing":             nil,
	} {
		if err := p.confirmed(s, other, p.signed(s, b, request...)); err != ErrInvalidCredentials {
			t.Errorf("%s: %v", name, err)
		}
		if err := p.confirmed(s, request, p.signed(s, b, request...)); err != nil {
			t.Errorf("%s, and then the right one: %v", name, err)
		}
	}
}

func TestThePasskeyOfAnotherUserConfirmsNothing(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	thief, _ := p.login(p.account("other"))
	own := &passkeytest.Browser{Origin: panelOrigin}
	p.addPasskey(thief, own, "Laptop")
	asked, err := p.BeginPasskeyConfirmation(t.Context(), s, here, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := own.Get(asked); err == nil {
		t.Error("the panel lets another user's passkey sign")
	}
	// He signs nevertheless, with what a sign-in would have asked him for.
	challenge := strings.Split(strings.Split(string(asked), `"challenge":"`)[1], `"`)[0]
	answer, err := own.Get([]byte(fmt.Sprintf(`{"publicKey": {"challenge": %q, "rpId": "panel.example.com", "userVerification": "required"}}`, challenge)))
	if err := p.confirmed(s, nil, passkeytest.Must(t, answer, err)); err != ErrInvalidCredentials {
		t.Errorf("ConfirmWithPasskey: %v", err)
	}
}

func TestACopyOfAPasskeyThatCountsIsNoticed(t *testing.T) {
	b := &passkeytest.Browser{Counts: true}
	p, _, s := withPasskey(t, b)
	thief := b.Copy()
	for range 2 {
		if _, err := p.passkeyLogin(b); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.passkeyLogin(thief); err != ErrPasskeyCount {
		t.Errorf("PasskeyLogin with the copy: %v", err)
	}
	if at := p.onlyPasskey(s).CopiedAt; !at.Equal(p.time) {
		t.Errorf("the owner does not see it: %v", at)
	}
	thief.Counts = false // it says the number of the last time once more
	if err := p.confirmed(s, nil, p.signed(s, thief)); err != ErrPasskeyCount {
		t.Errorf("ConfirmWithPasskey with the copy: %v", err)
	}
	if _, err := p.passkeyLogin(b); err != nil {
		t.Errorf("PasskeyLogin with the real one: %v", err)
	}
}

func TestPasskeysAreForOneDomain(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	moved := PlaceOf("cp.example.org:8443")
	for _, at := range []struct {
		place           Place
		here, elsewhere bool
	}{{here, true, false}, {moved, false, true}, {PlaceOf("192.0.2.1:8443"), false, true}} {
		h, e, err := p.PasskeysWork(t.Context(), at.place)
		if err != nil || h != at.here || e != at.elsewhere {
			t.Errorf("PasskeysWork at %q: %v, %v, %v", at.place.Domain(), h, e, err)
		}
	}
	if _, err := p.BeginPasskeyConfirmation(t.Context(), s, moved, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("BeginPasskeyConfirmation at another domain: %v", err)
	}
	// Even if a browser signs for the other domain with it.
	asked, err := p.BeginPasskeyLogin(here, home)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := b.Get(asked)
	if _, _, _, err := p.PasskeyLogin(t.Context(), moved, passkeytest.Must(t, answer, err), home); err != ErrInvalidCredentials {
		t.Errorf("PasskeyLogin at another domain: %v", err)
	}
	for _, at := range []Place{{}, PlaceOf("192.0.2.1:8443")} {
		if _, err := p.BeginPasskeyLogin(at, home); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("BeginPasskeyLogin at an address: %v", err)
		}
		if _, err := p.creation(s, at, "Phone"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("BeginPasskeyCreation at an address: %v", err)
		}
		if _, err := p.BeginPasskeyConfirmation(t.Context(), s, at, nil); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("BeginPasskeyConfirmation at an address: %v", err)
		}
	}
}

// At an address there is no origin to compare with, and an empty one must not be right.
func TestNothingIsFinishedAtAnAddress(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	nowhere := func(d map[string]any) { d["origin"] = "" }
	b.ClientData = nowhere
	for name, at := range map[string]Place{"an address": PlaceOf("192.0.2.1:8443"), "nowhere": {}, "no origin": {domain: "panel.example.com"}} {
		asked, err := p.creation(s, here, "Phone")
		if err != nil {
			t.Fatal(err)
		}
		answer, err := (&passkeytest.Browser{Origin: panelOrigin, ClientData: nowhere}).Create(asked)
		if _, err := p.CreatePasskey(t.Context(), s, at, passkeytest.Must(t, answer, err), home); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("CreatePasskey at %s: %v", name, err)
		}
		asked, err = p.BeginPasskeyLogin(here, home)
		if err != nil {
			t.Fatal(err)
		}
		answer, err = b.Get(asked)
		if cookie, _, _, err := p.PasskeyLogin(t.Context(), at, passkeytest.Must(t, answer, err), home); !errors.Is(err, store.ErrNotFound) || cookie != nil {
			t.Errorf("PasskeyLogin at %s: %v", name, err)
		}
		if _, err := p.ConfirmWithPasskey(t.Context(), s, PasskeyAnswer{at, nil, p.signed(s, b)}); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("ConfirmWithPasskey at %s: %v", name, err)
		}
	}
	p.onlyPasskey(s)
}

// What the library compares is what the browser has signed. That the passkey was made for this domain, and
// for whom, only the panel knows.
func TestThePanelComparesWhatItHasStored(t *testing.T) {
	for change, reason := range map[string]string{
		"UPDATE passkeys SET domain = 'cp.example.org'":       "no account has it for this domain",
		"UPDATE users SET passkey_handle = x'00'":             "it belongs to another account",
		"UPDATE users SET passkey_handle = NULL WHERE id = 1": "it belongs to another account",
	} {
		b := &passkeytest.Browser{}
		p, _, _ := withPasskey(t, b)
		db, err := sql.Open("sqlite", "file:"+p.path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(change); err != nil {
			t.Fatal(err)
		}
		log := logged(t)
		if _, err := p.passkeyLogin(b); err != ErrInvalidCredentials || !strings.Contains(log.String(), reason) {
			t.Errorf("%s: %v, %s", change, err, log)
		}
	}
}

func TestPlaceOf(t *testing.T) {
	for host, want := range map[string]Place{
		"panel.example.com:8443": {"panel.example.com", "https://panel.example.com:8443"},
		"Panel.Example.com:8443": {"panel.example.com", "https://panel.example.com:8443"},
		"panel.example.com:443":  {"panel.example.com", "https://panel.example.com"},
		"panel.example.com":      {"panel.example.com", "https://panel.example.com"},
		"192.0.2.1:8443":         {}, "192.0.2.1": {}, "[2001:db8::1]:8443": {}, "2001:db8::1": {}, "[2001:db8::1]": {},
		"localhost:18080": {}, "": {}, ":8443": {}, "panel": {}, "a b.example.com:1": {}, "panel.example.com/x": {},
		"PANEL.example.com.:8443": {"panel.example.com", "https://panel.example.com:8443"},
		"127.1:8443":              {}, "0x7f.1": {}, "2130706433:8443": {}, "1.2.3.4.5": {}, ".": {}, "panel..example.com": {}, "user@panel.example.com": {},
		"[fe80::1%25eth0]:8443": {}, "[::ffff:192.0.2.1]:8443": {}, "panel.example.com:8443:1": {}, "https://panel.example.com": {},
	} {
		if got := PlaceOf(host); got != want {
			t.Errorf("PlaceOf(%q) = %+v, want %+v", host, got, want)
		}
	}
}

func TestCreatingAPasskeyIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		browser passkeytest.Browser
		want    error
		reason  string // in the log; empty if the library has to find it out
	}{
		"a site below the domain":         {passkeytest.Browser{Origin: "https://shop.panel.example.com:8443"}, ErrPasskeyFormat, ""},
		"another port":                    {passkeytest.Browser{Origin: "https://panel.example.com"}, ErrPasskeyFormat, ""},
		"in a frame of another site":      {passkeytest.Browser{Origin: panelOrigin, CrossOrigin: true}, ErrPasskeyFormat, ""},
		"nobody has touched it":           {passkeytest.Browser{Origin: panelOrigin, Absent: true}, ErrPasskeyFormat, ""},
		"nobody was checked":              {passkeytest.Browser{Origin: panelOrigin, Unverified: true}, ErrPasskeyFormat, ""},
		"an algorithm that nobody wanted": {passkeytest.Browser{Origin: panelOrigin, Algorithm: passkeytest.ES384}, ErrPasskeyFormat, ""},
		"a certificate":                   {passkeytest.Browser{Origin: panelOrigin, Statement: "packed with a certificate"}, ErrPasskeyFormat, "it has a certificate of its maker"},
		"another statement":               {passkeytest.Browser{Origin: panelOrigin, Statement: "tpm"}, ErrPasskeyFormat, "it has a statement of its maker"},
		"a statement nobody knows":        {passkeytest.Browser{Origin: panelOrigin, Statement: "mine"}, ErrPasskeyFormat, "it has a statement of its maker"},
		"a signature": {passkeytest.Browser{Origin: panelOrigin, ClientData: func(d map[string]any) { d["type"] = "webauthn.get" }},
			ErrPasskeyFormat, ""},
		"another challenge": {passkeytest.Browser{Origin: panelOrigin, ClientData: func(d map[string]any) { d["challenge"] = strings.Repeat("A", 43) }},
			ErrPasskeyExpired, ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPanel(t)
			s, _ := p.login(p.account("admin"))
			asked, err := p.creation(s, here, "Laptop")
			if err != nil {
				t.Fatal(err)
			}
			answer, err := c.browser.Create(asked)
			wantName := "Laptop" // for the audit log
			if c.want == ErrPasskeyExpired {
				wantName = ""
			}
			log := logged(t)
			if name, err := p.CreatePasskey(t.Context(), s, here, passkeytest.Must(t, answer, err), home); err != c.want || name != wantName {
				t.Errorf("CreatePasskey: %q, %v, want %q, %v", name, err, wantName, c.want)
			}
			// The library would refuse some of them as well, but only after it has read them.
			if !strings.Contains(log.String(), c.reason) {
				t.Errorf("the reason: %s, want %q", log, c.reason)
			}
			if list, err := p.Passkeys(t.Context(), s); err != nil || len(list) != 0 {
				t.Errorf("%d passkeys, %v", len(list), err)
			}
		})
	}
}

// Whoever has only the session, or the session and a passkey, must not get a way in that stays.
func TestAPasskeyNeedsThePasswordAndACode(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, s := withPasskey(t, b)
	begin := func(password, code string) error {
		asked, err := p.BeginPasskeyCreation(t.Context(), s, here, "Phone", password, code)
		if err != nil && asked != nil {
			t.Errorf("a challenge and %v", err)
		}
		return err
	}
	p.sleep(totpPeriod)
	code := a.totp.Code(p.time)
	p.challenges.list = nil
	for i := range maxChallenges {
		p.challenges.add(challenge{owner: fmt.Sprint(i)}, p.time)
	}
	if err := begin(a.password, code); err != ErrPasskeysBusy {
		t.Errorf("with too many challenges: %v", err)
	}
	p.challenges.list = nil // the code is still good, see below
	// This costs no hash, and is no attempt. Six of them would be too many.
	for range maxFailures + 1 {
		if err := begin(strings.Repeat("a", maxPassword+1), code); err != ErrInvalidCredentials {
			t.Errorf("a password that nobody can have: %v", err)
		}
	}
	if err := begin(a.password, code); err != nil {
		t.Errorf("the code after that: %v", err)
	}
	p.sleep(totpPeriod)
	code = a.totp.Code(p.time)
	for name, c := range map[string][2]string{
		"nothing": {"", ""}, "no password": {"", code}, "a wrong password": {"wrong", code}, "no code": {a.password, ""},
		"a passkey in place of the code": {a.password, p.signed(s, b, "add a passkey")},
	} {
		if err := begin(c[0], c[1]); err != ErrInvalidCredentials {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := begin(a.password, code); err != ErrTooManyAttempts {
		t.Errorf("after five failures: %v", err)
	}
	p.sleep(pause)
	for i, want := range []error{nil, ErrInvalidCredentials} { // a code works once
		if err := begin(a.password, a.totp.Code(p.time)); err != want {
			t.Errorf("attempt %d: %v, want %v", i, err, want)
		}
	}
	p.sleep(totpPeriod)
	unused := a.totp.Code(p.time)
	if _, err := p.BeginPasskeyCreation(t.Context(), s, here, "Laptop", a.password, unused); err != ErrPasskeyName {
		t.Errorf("a name that is there: %v", err)
	}
	if err := begin(a.password, unused); err != nil {
		t.Errorf("the code was used up by a wrong name: %v", err)
	}
}

// While the password is checked, others ask for passkeys. The code must not be used up for nothing.
func TestTheLastPlaceIsKeptWhileThePasswordIsChecked(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	begin := func(ctx context.Context, password string) (asked []byte, err error) {
		p.t.Helper()
		release := occupyHashSlots(t)
		done := make(chan struct{})
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			defer close(done)
			asked, err = p.BeginPasskeyCreation(ctx, s, here, "Laptop", password, a.totp.Code(p.time))
		}()
		for checking := false; !checking; { // that counts from the start
			select {
			case <-done:
				t.Fatalf("it has not even begun to check the password: %v", err)
			case <-time.After(time.Millisecond):
			}
			p.confirms.mu.Lock()
			checking = len(p.confirms.accounts.entries) > 0
			p.confirms.mu.Unlock()
		}
		if p.challenges.add(challenge{owner: "somebody else"}, p.time) {
			t.Error("somebody else gets the last place")
		}
		if password == "cancelled" {
			cancel()
			<-done
		}
		release()
		<-done
		p.confirms.reset(a.login)
		return asked, err
	}
	fill := func() {
		p.challenges.list = nil
		for i := range maxChallenges - 1 {
			p.challenges.add(challenge{owner: fmt.Sprint(i)}, p.time)
		}
	}
	p.sleep(totpPeriod)
	fill()
	// Every way out gives the place back.
	for password, want := range map[string]error{"wrong": ErrInvalidCredentials, "cancelled": context.Canceled} {
		if _, err := begin(t.Context(), password); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", password, err, want)
		}
		if n := len(p.challenges.list); n != maxChallenges-1 {
			t.Errorf("%s: %d places are taken, want %d", password, n, maxChallenges-1)
		}
	}
	asked, err := begin(t.Context(), a.password)
	if err != nil || len(p.challenges.list) != maxChallenges {
		t.Fatalf("the last place: %v, %d are taken", err, len(p.challenges.list))
	}
	answer, err := (&passkeytest.Browser{Origin: panelOrigin}).Create(asked)
	if name, err := p.CreatePasskey(t.Context(), s, here, passkeytest.Must(t, answer, err), home); err != nil || name != "Laptop" {
		t.Errorf("CreatePasskey: %q, %v", name, err)
	}
}

func TestReservedPlaces(t *testing.T) {
	var c challenges
	now := time.Unix(1000, 0)
	count := func(want int, when string) {
		t.Helper()
		if len(c.list) != want {
			t.Errorf("%s: %d places are taken, want %d", when, len(c.list), want)
		}
	}
	question := func(id string) challenge {
		next := challenge{purpose: forCreation, owner: "a"}
		next.ceremony.Challenge = id
		return next
	}
	place := c.reserve("a", now)
	if _, ok := c.take("", place.purpose, "a", now); ok {
		t.Error("a place without a challenge can be used")
	}
	c.settle(place, question("first"), now)
	c.release(place) // as on every way out
	count(1, "settled")
	if _, ok := c.take("first", forCreation, "a", now); !ok {
		t.Error("the challenge is gone")
	}
	c.release(c.reserve("a", now))
	count(1, "released")

	// However often the owner asks meanwhile, and however long it takes, the place stays his.
	place = c.reserve("a", now)
	now = now.Add(2 * creationLife)
	for range 2 * maxOwnChallenges {
		if !c.add(challenge{owner: "a"}, now) {
			t.Fatal("he cannot ask again")
		}
	}
	count(maxOwnChallenges, "asked many times")
	for i := 0; c.add(challenge{owner: fmt.Sprint(i)}, now); i++ {
	}
	count(maxChallenges, "full")
	c.settle(place, question("second"), now)
	count(maxChallenges, "settled while it is full")
	if _, ok := c.take("second", forCreation, "a", now); !ok {
		t.Error("the challenge was pushed out")
	}
	// It is full, so one of his own goes for the next. If all of them are only reserved, there is none.
	var places []*challenge
	for range maxOwnChallenges {
		places = append(places, c.reserve("a", now))
	}
	count(maxChallenges, "all of his are reserved")
	if slices.Contains(places, nil) || c.reserve("a", now) != nil {
		t.Errorf("reserved: %v", places)
	}
	for _, place := range places {
		c.release(place)
	}
	count(maxChallenges-maxOwnChallenges, "all released")
}

// Many at once take and give back places in a table that is full.
func TestPlacesAtTheSameTime(t *testing.T) {
	var c challenges
	now := time.Unix(1000, 0)
	for i := range maxChallenges - 2 {
		c.add(challenge{owner: fmt.Sprint(i)}, now)
	}
	var all sync.WaitGroup
	for i := range 50 {
		all.Go(func() {
			for j := range 200 {
				place := c.reserve(fmt.Sprint("new ", i), now)
				if place == nil {
					continue
				}
				if j%50 == i {
					c.settle(place, challenge{owner: place.owner}, now)
				}
				c.release(place)
				c.mu.Lock()
				if n := len(c.list); n > maxChallenges {
					t.Errorf("%d places are taken", n)
				}
				c.mu.Unlock()
			}
		})
	}
	all.Wait()
}

// Whoever has the session, but was not asked for a code, has no challenge. One of another session or for
// something else does not help him.
func TestAPasskeyIsOnlyCreatedAfterItWasAskedFor(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, s := withPasskey(t, b)
	other, _ := p.login(a)
	fresh := &passkeytest.Browser{Origin: panelOrigin}
	asked, err := p.creation(s, here, "Phone")
	if err != nil {
		t.Fatal(err)
	}
	answer, err := fresh.Create(asked)
	made := passkeytest.Must(t, answer, err)
	if _, err := p.CreatePasskey(t.Context(), other, here, made, home); err != ErrPasskeyExpired {
		t.Errorf("in another session: %v", err)
	}
	if _, err := p.CreatePasskey(t.Context(), s, here, made, home); err != nil {
		t.Errorf("in the same: %v", err)
	}
	// The challenge of a confirmation, which needs no code.
	question, err := p.BeginPasskeyConfirmation(t.Context(), s, here, nil)
	if err != nil {
		t.Fatal(err)
	}
	challenge := strings.Split(strings.Split(string(question), `"challenge":"`)[1], `"`)[0]
	forged := &passkeytest.Browser{Origin: panelOrigin, ClientData: func(d map[string]any) { d["challenge"] = challenge }}
	asked, err = p.creation(other, here, "Tablet")
	if err != nil {
		t.Fatal(err)
	}
	answer, err = forged.Create(asked)
	if _, err := p.CreatePasskey(t.Context(), s, here, passkeytest.Must(t, answer, err), home); err != ErrPasskeyExpired {
		t.Errorf("with the challenge of a confirmation: %v", err)
	}
}

func TestNamesOfPasskeys(t *testing.T) {
	for typed, want := range map[string]string{
		"Laptop": "Laptop", "  My   phone ": "My phone", "Żółty klucz": "Żółty klucz", strings.Repeat("ż", maxPasskeyName): strings.Repeat("ż", maxPasskeyName),
		"": "", " \t": "", "a\x00b": "", "a\u202eb": "", "a\xffb": "", strings.Repeat("a", maxPasskeyName+1): "",
	} {
		got, err := PasskeyLabel(typed)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("PasskeyLabel(%q) = %q, %v", typed, got, err)
		}
	}
	p, _, s := withPasskey(t, &passkeytest.Browser{})
	for name, want := range map[string]error{"Laptop": ErrPasskeyName, "Phone": nil, "": ErrPasskeyLabel, " Phone": ErrPasskeyLabel} {
		if err := p.CheckNewPasskey(t.Context(), s, here, name); err != want {
			t.Errorf("CheckNewPasskey(%q): %v, want %v", name, err, want)
		}
		if _, err := p.creation(s, here, name); err != want {
			t.Errorf("BeginPasskeyCreation(%q): %v, want %v", name, err, want)
		}
	}
}

func TestPasskeysAreAudited(t *testing.T) {
	p, _, s := withPasskey(t, &passkeytest.Browser{})
	laptop := p.onlyPasskey(s)
	stranger, _ := p.login(p.account("other"))
	if err := p.RemovePasskey(t.Context(), stranger, laptop, office); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("another user removes it: %v", err)
	}
	for _, want := range []error{nil, store.ErrNotFound} {
		if err := p.RemovePasskey(t.Context(), s, laptop, office); !errors.Is(err, want) {
			t.Errorf("RemovePasskey: %v, want %v", err, want)
		}
	}
	entries, err := p.store.ListAudit(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, strings.Join([]string{e.Actor, e.Action, e.Target, e.Addr, e.Result}, " | "))
	}
	if want := []string{"admin | passkey.remove | Laptop | 192.0.2.2 | ok", "admin | passkey.add | Laptop | 192.0.2.1 | ok"}; !slices.Equal(got, want) {
		t.Errorf("audit log:\n%q, want\n%q", got, want)
	}
}

func TestARemovedPasskeyIsWorthNothing(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	asked, err := p.BeginPasskeyLogin(here, home)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := b.Get(asked)
	login, confirmation := passkeytest.Must(t, answer, err), p.signed(s, b)
	if err := p.RemovePasskey(t.Context(), s, p.onlyPasskey(s), home); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := p.PasskeyLogin(t.Context(), here, login, home); err != ErrInvalidCredentials {
		t.Errorf("PasskeyLogin: %v", err)
	}
	if err := p.confirmed(s, nil, confirmation); err != ErrInvalidCredentials {
		t.Errorf("ConfirmWithPasskey: %v", err)
	}
}

func TestAResetRemovesThePasskeys(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, _ := withPasskey(t, b)
	handle := b.UserHandle()
	token, err := p.CreateSetupToken(t.Context(), a.login)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.passkeyLogin(b); err != nil {
		t.Errorf("before the link was used: %v", err)
	}
	a = p.redeem(token, a.login, goodPassword)
	if _, err := p.passkeyLogin(b); err != ErrInvalidCredentials {
		t.Errorf("after the reset: %v", err)
	}
	s, _ := p.login(a)
	// The new one takes the place of the old one in the authenticator.
	p.addPasskey(s, b, "Laptop")
	if !bytes.Equal(b.UserHandle(), handle) {
		t.Error("the account has another handle after a reset")
	}
	if _, err := p.passkeyLogin(b); err != nil {
		t.Errorf("with a new one: %v", err)
	}
}

func TestADeletedAccountHasNoPasskeys(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, _ := withPasskey(t, b)
	p.account("other")
	if _, _, err := p.DeleteAccount(t.Context(), a.login, "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.passkeyLogin(b); err != ErrInvalidCredentials {
		t.Errorf("PasskeyLogin: %v", err)
	}
	if here, elsewhere, err := p.PasskeysWork(t.Context(), here); err != nil || here || elsewhere {
		t.Errorf("PasskeysWork: %v, %v, %v", here, elsewhere, err)
	}
}

// Whoever sees the handle learns nothing, and the same account has the same one for each passkey.
func TestUserHandles(t *testing.T) {
	first, second, foreign := &passkeytest.Browser{}, &passkeytest.Browser{Origin: panelOrigin}, &passkeytest.Browser{Origin: panelOrigin}
	p, _, s := withPasskey(t, first)
	p.addPasskey(s, second, "Phone")
	stranger, _ := p.login(p.account("other"))
	p.addPasskey(stranger, foreign, "Laptop")
	if h := first.UserHandle(); len(h) != passkeyHandleSize || !bytes.Equal(h, second.UserHandle()) || bytes.Equal(h, foreign.UserHandle()) || bytes.Contains(h, []byte("admin")) {
		t.Errorf("handles %x, %x and %x", h, second.UserHandle(), foreign.UserHandle())
	}
	// It is not made a second time in the same authenticator.
	asked, err := p.creation(s, here, "Again")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Create(asked); err == nil {
		t.Error("the authenticator makes a second passkey for the same account")
	}
}

// Two devices can make the first passkey of an account at the same time, and have the same handle.
func TestTwoFirstPasskeysAtTheSameTime(t *testing.T) {
	p := newPanel(t)
	s, _ := p.login(p.account("admin"))
	var answers []string
	for _, name := range []string{"Laptop", "Phone"} {
		asked, err := p.creation(s, here, name)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := (&passkeytest.Browser{Origin: panelOrigin}).Create(asked)
		answers = append(answers, passkeytest.Must(t, answer, err))
	}
	for i, answer := range answers {
		if _, err := p.CreatePasskey(t.Context(), s, here, answer, home); err != nil {
			t.Errorf("passkey %d: %v", i+1, err)
		}
	}
	if list, err := p.Passkeys(t.Context(), s); err != nil || len(list) != 2 {
		t.Errorf("%d passkeys, %v", len(list), err)
	}
}

// What an attempt has left in the device that did not get to its end gives way to the next one.
func TestAnAttemptThatFailedLeavesNothingBehind(t *testing.T) {
	p := newPanel(t)
	s, _ := p.login(p.account("admin"))
	b := &passkeytest.Browser{Origin: panelOrigin}
	asked, err := p.creation(s, here, "Laptop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Create(asked); err != nil { // and the panel never hears of it
		t.Fatal(err)
	}
	p.addPasskey(s, b, "Laptop")
	if n := b.Passkeys(); n != 1 {
		t.Errorf("the device has %d passkeys for the account", n)
	}
	if _, err := p.passkeyLogin(b); err != nil {
		t.Errorf("PasskeyLogin: %v", err)
	}
}

// A browser sends a form again by itself if the connection has ended before the answer.
func TestAnAnswerThatComesTwiceIsASuccess(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	stranger, _ := p.login(p.account("other"))
	asked, err := p.creation(s, here, "Laptop")
	if err != nil {
		t.Fatal(err)
	}
	answer, err := (&passkeytest.Browser{Origin: panelOrigin}).Create(asked)
	made := passkeytest.Must(t, answer, err)
	var wait sync.WaitGroup
	for range 10 {
		wait.Go(func() {
			if name, err := p.CreatePasskey(t.Context(), s, here, made, home); err != nil || name != "Laptop" {
				t.Errorf("CreatePasskey: %q, %v", name, err)
			}
		})
	}
	wait.Wait()
	laptop := p.onlyPasskey(s)
	if entries, err := p.store.ListAudit(t.Context(), 0, 10); err != nil || len(entries) != 1 {
		t.Errorf("%d entries in the audit log, %v", len(entries), err)
	}
	if _, err := p.CreatePasskey(t.Context(), stranger, here, made, home); err != ErrPasskeyExpired {
		t.Errorf("another user sends it: %v", err)
	}
	if _, err := p.CreatePasskey(t.Context(), s, PlaceOf("cp.example.org"), made, home); err != ErrPasskeyExpired {
		t.Errorf("at another domain: %v", err)
	}
	if err := p.RemovePasskey(t.Context(), s, laptop, home); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreatePasskey(t.Context(), s, here, made, home); err != ErrPasskeyExpired {
		t.Errorf("after it was removed: %v", err)
	}
}

// What could not be looked at is no wrong passkey.
func TestAPasskeyThatCannotBeReadIsNoFailure(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	db, err := sql.Open("sqlite", "file:"+p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rename := func(from, to string) {
		t.Helper()
		if _, err := db.Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
	}
	for range maxFailures + 1 {
		answer := p.signed(s, b)
		rename("passkeys", "gone")
		if err := p.confirmed(s, nil, answer); err == nil || err == ErrInvalidCredentials || err == ErrTooManyAttempts {
			t.Fatalf("without the table: %v", err)
		}
		rename("gone", "passkeys")
	}
	if err := p.confirmed(s, nil, p.signed(s, b)); err != nil {
		t.Errorf("afterwards: %v", err)
	}
}

func TestARemovedPasskeySignsOut(t *testing.T) {
	b := &passkeytest.Browser{}
	p, _, s := withPasskey(t, b)
	cookie, err := p.passkeyLogin(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RemovePasskey(t.Context(), s, p.onlyPasskey(s), home); err != nil {
		t.Fatal(err)
	}
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("whoever has the lost device is still signed in: %v", err)
	}
	if _, err := p.Passkeys(t.Context(), s); err != nil {
		t.Errorf("the session that has removed it: %v", err)
	}
}

// Everybody can send these as often as he likes.
func TestBrokenAnswers(t *testing.T) {
	log := logged(t)
	defer func() {
		if strings.Contains(log.String(), "level=INFO") {
			t.Errorf("the log fills up: %.300s", log)
		}
	}()
	p, _, s := withPasskey(t, &passkeytest.Browser{})
	for _, answer := range []string{"", "null", "{}", "[]", `{"id":"AA","rawId":"AA","type":"public-key","response":{}}`, strings.Repeat("[", 60000),
		`{"id":"AA","rawId":"AA","type":"public-key","response":{"clientDataJSON":"e30","authenticatorData":"AA","signature":"AA","attestationObject":"oA"}}`} {
		if _, _, _, err := p.PasskeyLogin(t.Context(), here, answer, home); err != ErrPasskeyExpired {
			t.Errorf("PasskeyLogin(%.40q): %v", answer, err)
		}
		if err := p.confirmed(s, nil, answer); err != ErrPasskeyExpired {
			t.Errorf("ConfirmWithPasskey(%.40q): %v", answer, err)
		}
		if _, err := p.CreatePasskey(t.Context(), s, here, answer, home); err != ErrPasskeyFormat && err != ErrPasskeyExpired {
			t.Errorf("CreatePasskey(%.40q): %v", answer, err)
		}
	}
}

func TestOpenChallengesAreLimited(t *testing.T) {
	var c challenges
	now := time.Unix(1000, 0)
	made := func(owner string, n int) challenge {
		next := challenge{owner: owner}
		next.ceremony.Challenge = fmt.Sprintf("%s-%d", owner, n)
		return next
	}
	for i := range maxOwnChallenges + 1 {
		if !c.add(made("a", i), now) {
			t.Fatal("refused")
		}
	}
	if _, ok := c.take("a-0", forLogin, "a", now); ok {
		t.Error("the oldest one of the owner is still there")
	}
	if _, ok := c.take("a-1", forLogin, "a", now); !ok {
		t.Error("the second one is gone")
	}
	for i := len(c.list); i < maxChallenges; i++ {
		if !c.add(made(fmt.Sprint("b", i), 0), now) {
			t.Fatalf("number %d was refused", i)
		}
	}
	if c.add(made("new", 0), now) {
		t.Error("one more than there can be")
	}
	if !c.add(made("a", 100), now) || len(c.list) != maxChallenges {
		t.Errorf("an owner who has some gets none in place of his oldest, or there are %d", len(c.list))
	}
	if now = now.Add(challengeLife); !c.add(made("new", 0), now) || len(c.list) != 1 {
		t.Errorf("%d are left after their time", len(c.list))
	}
}

func TestTooManyPeopleSignIn(t *testing.T) {
	p := newPanel(t)
	for i := range maxChallenges {
		if _, err := p.BeginPasskeyLogin(here, netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.BeginPasskeyLogin(here, home); err != ErrPasskeysBusy {
		t.Errorf("one more: %v", err)
	}
}

func TestAPasskeyInPlaceOfTheCodeForANewPassword(t *testing.T) {
	b := &passkeytest.Browser{}
	p, a, s := withPasskey(t, b)
	const next = "another good password"
	change := func(current, next string, request ...string) error {
		_, _, err := p.ChangePasswordWithPasskey(t.Context(), s, current, next, PasskeyAnswer{here, request, p.signed(s, b, "change")})
		return err
	}
	for name, c := range map[string]struct {
		current, next, request string
		want                   error
	}{
		"a wrong password": {"wrong", next, "change", ErrInvalidCredentials},
		"another request":  {goodPassword, next, "delete", ErrInvalidCredentials},
		"a short one":      {goodPassword, "short", "change", ErrPasswordLength},
	} {
		if err := change(c.current, c.next, c.request); err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if !p.onlyPasskey(s).LastUsedAt.IsZero() {
		t.Error("the passkey counts as used")
	}
	cookie, name, err := p.ChangePasswordWithPasskey(t.Context(), s, goodPassword, next, PasskeyAnswer{here, []string{"change"}, p.signed(s, b, "change")})
	if err != nil || name != "Laptop" {
		t.Fatal(name, err)
	}
	if _, err := p.session(cookie); err != nil {
		t.Errorf("the session does not go on: %v", err)
	}
	a.password = next
	p.login(a)
	if _, err := p.passkeyLogin(b); err != nil {
		t.Errorf("the passkey after a new password: %v", err)
	}
}
