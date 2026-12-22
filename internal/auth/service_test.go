package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/robsonek/simple-panel/internal/store"
)

func TestLogin(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	cookie, err := p.Login(t.Context(), " Admin ", a.password, " "+a.totp.Code(p.time)[:3]+" "+a.totp.Code(p.time)[3:], home)
	if err != nil {
		t.Fatal(err)
	}
	s, err := p.session(cookie)
	if err != nil || s.Login != "admin" || s.UserID == 0 {
		t.Fatalf("session %+v, %v", s, err)
	}
}

func TestLoginFailuresLookTheSame(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	good := a.totp.Code(p.time)
	for name, try := range map[string][3]string{
		"unknown login":       {"nobody", a.password, good},
		"impossible login":    {"no body'; --", a.password, good},
		"empty":               {"", "", ""},
		"wrong password":      {a.login, "wrong horse battery", good},
		"overlong password":   {a.login, strings.Repeat("p", 2000), good},
		"wrong code":          {a.login, a.password, "000000"},
		"no code":             {a.login, a.password, ""},
		"wrong recovery":      {a.login, a.password, "AAAA-AAAA-AAAA-AAAA"},
		"nobody's recovery":   {"nobody", a.password, a.recovery[0]},
		"everything is wrong": {"nobody", "wrong horse battery", "000000"},
	} {
		p.limiter = newLimiter(100)
		cookie, err := p.Login(t.Context(), try[0], try[1], try[2], home)
		if err != ErrInvalidCredentials || cookie != nil {
			t.Errorf("%s: %v, %v", name, cookie, err)
		}
	}
	// None of the failures used the code up.
	if _, err := p.Login(t.Context(), a.login, a.password, good, home); err != nil {
		t.Errorf("the right credentials after the failures: %v", err)
	}
}

// An unknown account must cost the same password computation as a known one.
// With every slot taken, only an attempt that computes a hash has to wait.
func TestUnknownAccountCostsAHash(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	params, _, _, ok := parseHash(p.dummy.PasswordHash)
	if !ok || params != p.params {
		t.Errorf("the dummy hash has the parameters %+v, want %+v", params, p.params)
	}
	occupyHashSlots(t)
	for _, login := range []string{"admin", "nobody", "impossible login"} {
		if _, err := p.Login(impatient(t), login, goodPassword, "000000", home); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v, want to wait for a slot", login, err)
		}
	}
}

func TestCodesWorkOnce(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	for name, code := range map[string]string{"TOTP": a.totp.Code(p.time), "recovery": strings.ToLower(a.recovery[3])} {
		if _, err := p.Login(t.Context(), a.login, a.password, code, home); err != nil {
			t.Errorf("%s: first use: %v", name, err)
		}
		if _, err := p.Login(t.Context(), a.login, a.password, code, home); err != ErrInvalidCredentials {
			t.Errorf("%s: second use: %v", name, err)
		}
	}
	if _, err := p.Login(t.Context(), a.login, a.password, a.recovery[4], home); err != nil {
		t.Errorf("another recovery code: %v", err)
	}
}

func TestTheSetupCodeCannotBeUsedToLogIn(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	if _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time.Add(-totpPeriod)), home); err != ErrInvalidCredentials {
		t.Errorf("got %v", err)
	}
}

func TestParallelLoginsShareACodeOnce(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	for name, code := range map[string]string{"TOTP": a.totp.Code(p.time), "recovery": a.recovery[0]} {
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range maxFailures {
			wg.Go(func() {
				switch _, err := p.Login(t.Context(), a.login, a.password, code, home); err {
				case nil:
					wins.Add(1)
				case ErrInvalidCredentials:
				default:
					t.Errorf("%s: %v", name, err)
				}
			})
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Errorf("%s: %d logins with one code", name, wins.Load())
		}
		p.limiter = newLimiter(100)
	}
}

// The worst case of the test above, without relying on the scheduler: every
// attempt has found the code valid before the first one uses it up.
func TestACodeCheckedTwiceIsUsedOnce(t *testing.T) {
	p := newPanel(t)
	for name, use := range map[string]func(store.User, store.Code) error{
		"login":  func(u store.User, c store.Code) error { _, err := p.startSession(t.Context(), u, c); return err },
		"reauth": func(u store.User, c store.Code) error { return invalidIfStale(p.store.UseCode(t.Context(), u, c)) },
	} {
		a := p.account(name)
		u, err := p.store.UserByLogin(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		for _, code := range []string{a.totp.Code(p.time), a.recovery[0]} {
			c, ok, err := p.matchCode(t.Context(), u, code)
			if !ok || err != nil {
				t.Fatal(ok, err)
			}
			if err := use(u, c); err != nil {
				t.Errorf("%s with %s: first use: %v", name, code, err)
			}
			if err := use(u, c); err != ErrInvalidCredentials {
				t.Errorf("%s with %s: second use: %v", name, code, err)
			}
		}
	}
}

func TestLoginLimit(t *testing.T) {
	p := newPanel(t)
	a, b := p.account("admin"), p.account("second")
	fail := func(login string) error {
		_, err := p.Login(t.Context(), login, "wrong horse battery", "000000", home)
		return err
	}
	for range 4 {
		fail(a.login)
	}
	p.login(a) // clears both counters
	for i := range 5 {
		if err := fail(a.login); err != ErrInvalidCredentials {
			t.Fatalf("failure %d: %v", i+1, err)
		}
	}

	// The limit comes before the hash: with no slot free, nothing waits.
	release := occupyHashSlots(t)
	try := func(a *account) error {
		_, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home)
		return err
	}
	if err := try(a); err != ErrTooManyAttempts {
		t.Errorf("the account: %v", err)
	}
	if err := try(b); err != ErrTooManyAttempts {
		t.Errorf("another account from the same address: %v", err)
	}
	release()
	if _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), office); err != ErrTooManyAttempts {
		t.Errorf("the account from another address: %v", err)
	}
	p.sleep(pause)
	if err := try(a); err != nil {
		t.Errorf("after the pause: %v", err)
	}
}

func TestUnknownAccountsAreLimitedToo(t *testing.T) {
	p := newPanel(t)
	for i := range 6 {
		want := ErrInvalidCredentials
		if i == 5 {
			want = ErrTooManyAttempts
		}
		if _, err := p.Login(t.Context(), "nobody", goodPassword, "000000", addr4(i)); err != want {
			t.Errorf("attempt %d: %v, want %v", i+1, err, want)
		}
	}
}

// Attempts that arrive together must not all pass the check before the first
// failure is counted.
func TestParallelFailuresAreLimited(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	var checked atomic.Int32
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			if _, err := p.Login(t.Context(), a.login, "wrong horse battery", "000000", addr4(i)); err == ErrInvalidCredentials {
				checked.Add(1)
			}
		})
	}
	wg.Wait()
	if checked.Load() != maxFailures {
		t.Errorf("%d passwords were checked, want %d", checked.Load(), maxFailures)
	}
}

func TestAttemptsThatNeverRanAreNotCounted(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	release := occupyHashSlots(t)
	for range 2 * maxFailures {
		if _, err := p.Login(impatient(t), a.login, a.password, "000000", home); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	release()
	if _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home); err != nil {
		t.Error(err)
	}
}

func TestReauth(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	used := a.totp.Code(p.time)
	reauth := func(code string) error { return p.Reauth(t.Context(), s, code, home) }

	if err := reauth(used); err != ErrInvalidCredentials {
		t.Errorf("the code of the login: %v", err)
	}
	p.sleep(totpPeriod)
	code := a.totp.Code(p.time)
	if err := reauth(code); err != nil {
		t.Errorf("a fresh code: %v", err)
	}
	if err := reauth(code); err != ErrInvalidCredentials {
		t.Errorf("the same code for a second operation: %v", err)
	}
	if _, err := p.Login(t.Context(), a.login, a.password, code, home); err != ErrInvalidCredentials {
		t.Errorf("the same code for a login: %v", err)
	}
	if err := reauth(a.recovery[0]); err != nil {
		t.Errorf("a recovery code: %v", err)
	}
	if err := reauth(a.recovery[0]); err != ErrInvalidCredentials {
		t.Errorf("a recovery code again: %v", err)
	}
}

func TestReauthSharesTheLimiter(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	p.sleep(totpPeriod)
	for i := range maxFailures {
		if err := p.Reauth(t.Context(), s, "000000", addr4(i)); err != ErrInvalidCredentials {
			t.Fatal(err)
		}
	}
	if err := p.Reauth(t.Context(), s, a.totp.Code(p.time), home); err != ErrTooManyAttempts {
		t.Errorf("reauth: %v", err)
	}
	if _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home); err != ErrTooManyAttempts {
		t.Errorf("login: %v", err)
	}
}

func TestReauthNeedsALiveSession(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	if err := p.Logout(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	p.sleep(totpPeriod)
	code := a.totp.Code(p.time)
	if err := p.Reauth(t.Context(), s, code, home); err != ErrNoSession {
		t.Errorf("got %v", err)
	}
	if _, err := p.Login(t.Context(), a.login, a.password, code, home); err != nil {
		t.Errorf("the refused reauth used the code up: %v", err)
	}
}

func TestChangePassword(t *testing.T) {
	const newPassword = "another horse battery"
	p := newPanel(t)
	a, b := p.account("admin"), p.account("second")
	_, bystander := p.login(b)
	_, other := p.login(a)
	s, own := p.login(a)
	p.sleep(totpPeriod)
	code := a.totp.Code(p.time)
	change := func(current, next, code string) error {
		return p.ChangePassword(t.Context(), s, current, next, code, home)
	}

	if err := change("wrong horse battery", newPassword, code); err != ErrInvalidCredentials {
		t.Errorf("wrong password: %v", err)
	}
	if err := change(a.password, newPassword, "000000"); err != ErrInvalidCredentials {
		t.Errorf("wrong code: %v", err)
	}
	if err := change(a.password, "short", code); err != ErrPasswordLength {
		t.Errorf("short password: %v", err)
	}
	if _, err := p.session(other); err != nil {
		t.Fatalf("a refused change ended a session: %v", err)
	}
	if err := change(a.password, newPassword, code); err != nil {
		t.Fatal(err)
	}

	for name, test := range map[string]struct {
		cookie *http.Cookie
		want   error
	}{"own": {own, nil}, "other": {other, ErrNoSession}, "another user's": {bystander, nil}} {
		if _, err := p.session(test.cookie); err != test.want {
			t.Errorf("%s session: %v, want %v", name, err, test.want)
		}
	}
	if err := change(newPassword, a.password, code); err != ErrInvalidCredentials {
		t.Errorf("the code works twice: %v", err)
	}
	p.sleep(totpPeriod)
	if _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home); err != ErrInvalidCredentials {
		t.Errorf("the old password: %v", err)
	}
	a.password = newPassword
	p.login(a)
}

// A login that checked the old password must not get a session after the
// password has changed.
func TestCredentialsAreCheckedAgainWhenTheSessionStarts(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	p.sleep(totpPeriod)
	stale, err := p.store.UserByLogin(t.Context(), a.login)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ChangePassword(t.Context(), s, a.password, "another horse battery", a.totp.Code(p.time), home); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{a.totp.Code(p.time.Add(totpPeriod)), a.recovery[0]} {
		c, ok, err := p.matchCode(t.Context(), stale, code)
		if !ok || err != nil {
			t.Fatal(ok, err)
		}
		if _, err := p.startSession(t.Context(), stale, c); err != ErrInvalidCredentials {
			t.Errorf("got %v", err)
		}
	}
}

func TestSecretsAreStoredHashed(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	_, cookie := p.login(a)
	pending, err := p.CreateSetupToken(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for name, secret := range map[string]string{
		"session": cookie.Value, "setup token": pending, "password": a.password,
		"recovery code": a.recovery[0], "bare recovery code": normalizeCode(a.recovery[0]),
	} {
		if p.stored([]byte(secret)) {
			t.Errorf("the database contains the %s", name)
		}
	}
	recovery, _ := recoveryHash(normalizeCode(a.recovery[0]))
	for name, hash := range map[string][]byte{
		"session": tokenHash(cookie.Value), "setup token": tokenHash(pending), "recovery code": recovery,
	} {
		if !p.stored(hash) {
			t.Errorf("the database does not contain the hash of the %s", name)
		}
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("no randomness") }

func TestNothingIsIssuedWithoutRandomness(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	token := p.setupToken("")
	pending, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	p.random = brokenReader{}
	if token, err := p.CreateSetupToken(t.Context(), ""); err == nil {
		t.Errorf("setup token %q", token)
	}
	if codes, err := p.RedeemSetupToken(t.Context(), token, "second", goodPassword, pending.TOTP.Code(p.time)); err == nil {
		t.Errorf("recovery codes %q", codes)
	}
	if cookie, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home); err == nil {
		t.Errorf("session %v", cookie)
	}
}
