package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

func TestLogin(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	cookie, _, err := p.Login(t.Context(), " Admin ", a.password, " "+a.totp.Code(p.time)[:3]+" "+a.totp.Code(p.time)[3:], home, "")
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
		cookie, _, err := p.Login(t.Context(), try[0], try[1], try[2], home, "")
		if err != ErrInvalidCredentials || cookie != nil {
			t.Errorf("%s: %v, %v", name, cookie, err)
		}
	}
	// None of the failures used the code up.
	if _, _, err := p.Login(t.Context(), a.login, a.password, good, home, ""); err != nil {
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
		if _, _, err := p.Login(impatient(t), login, goodPassword, "000000", home, ""); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v, want to wait for a slot", login, err)
		}
	}
}

func TestCodesWorkOnce(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	for name, code := range map[string]string{"TOTP": a.totp.Code(p.time), "recovery": strings.ToLower(a.recovery[3])} {
		if _, _, err := p.Login(t.Context(), a.login, a.password, code, home, ""); err != nil {
			t.Errorf("%s: first use: %v", name, err)
		}
		if _, _, err := p.Login(t.Context(), a.login, a.password, code, home, ""); err != ErrInvalidCredentials {
			t.Errorf("%s: second use: %v", name, err)
		}
	}
	if _, _, err := p.Login(t.Context(), a.login, a.password, a.recovery[4], home, ""); err != nil {
		t.Errorf("another recovery code: %v", err)
	}
}

func TestTheSetupCodeCannotBeUsedToLogIn(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	if _, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time.Add(-totpPeriod)), home, ""); err != ErrInvalidCredentials {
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
				switch _, _, err := p.Login(t.Context(), a.login, a.password, code, home, ""); err {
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
		_, _, err := p.Login(t.Context(), login, "wrong horse battery", "000000", home, "")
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
		_, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home, "")
		return err
	}
	if err := try(a); err != ErrTooManyAttempts {
		t.Errorf("the account: %v", err)
	}
	if err := try(b); err != ErrTooManyAttempts {
		t.Errorf("another account from the same address: %v", err)
	}
	release()
	if _, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), office, ""); err != ErrTooManyAttempts {
		t.Errorf("the account from another address: %v", err)
	}
	p.sleep(pause)
	if err := try(a); err != nil {
		t.Errorf("after the pause: %v", err)
	}
}

// The bound of the limiter's tables relies on this: whatever a login leaves in
// them has cost a hash. With every slot taken no hash can be computed, so
// nothing may stay behind.
func TestCountedLoginFailuresCostAHash(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	broken := p.account("broken")
	db, err := sql.Open("sqlite", p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE users SET password_hash = 'x' WHERE login = 'broken'"); err != nil {
		t.Fatal(err)
	}
	occupyHashSlots(t)
	long := strings.Repeat("p", maxPassword+1)
	good := a.totp.Code(p.time)
	for name, try := range map[string][3]string{
		"wrong password":          {a.login, "wrong horse battery", good},
		"wrong code":              {a.login, a.password, "000000"},
		"malformed code":          {a.login, a.password, "x"},
		"wrong recovery code":     {a.login, a.password, "AAAA-AAAA-AAAA-AAAA"},
		"no code":                 {a.login, a.password, ""},
		"no password":             {a.login, "", good},
		"short password":          {a.login, "x", good},
		"overlong password":       {a.login, long, good},
		"unknown login":           {"nobody", goodPassword, good},
		"unknown login, overlong": {"nobody", long, good},
		"impossible login":        {"no body", goodPassword, good},
		"impossible and overlong": {"no body", long, good},
		"nothing":                 {"", "", ""},
		"malformed hash":          {broken.login, goodPassword, good},
	} {
		_, _, err := p.Login(impatient(t), try[0], try[1], try[2], home, "")
		if len(try[1]) > maxPassword {
			if err != ErrInvalidCredentials {
				t.Errorf("%s: %v", name, err)
			}
		} else if name == "malformed hash" {
			if err == nil || err == ErrInvalidCredentials {
				t.Errorf("%s: %v, want a report of the damage", name, err)
			}
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v, want to wait for a slot", name, err)
		}
		if n, m := len(p.limiter.accounts.entries), len(p.limiter.addrs.entries); n != 0 || m != 0 {
			t.Errorf("%s: %d accounts and %d addresses stay counted without a hash", name, n, m)
			p.limiter = newLimiter(100)
		}
	}
}

func TestOverlongPasswordsDoNotFillTheLimiter(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	p.limiter = newLimiter(20)
	for i := range 100 {
		_, _, err := p.Login(t.Context(), fmt.Sprint("flood", i), strings.Repeat("p", maxPassword+1), "", addr4(i), "")
		if err != ErrInvalidCredentials {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	p.login(a)
}

// A code that is longer than anybody can have is refused like a wrong one wherever one is taken, before the request waits for anything.
func TestOverlongCodesAreNeverChecked(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	p.sleep(totpPeriod)
	code := a.totp.Code(p.time) + strings.Repeat(" ", maxCode) // without its spaces, it would be right
	token := p.setupToken("admin")
	pending, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	p.limiter = newLimiter(20)
	release := occupyHashSlots(t) // whoever waits for one is never answered, until the time below is over
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	defer release()
	for i := range 100 {
		if _, _, err := p.Login(ctx, fmt.Sprint("flood", i), goodPassword, code, addr4(i), ""); err != ErrInvalidCredentials {
			t.Fatalf("sign-in %d: %v", i+1, err)
		}
	}
	if n := len(p.limiter.accounts.entries); n != 0 {
		t.Errorf("%d of them count", n)
	}
	for range maxFailures + 1 {
		if err := p.Reauth(ctx, s, code); err != ErrInvalidCredentials {
			t.Errorf("reauth: %v", err)
		}
	}
	if _, err := p.ChangePassword(ctx, s, a.password, "another horse battery", code); err != ErrInvalidCredentials {
		t.Errorf("a new password: %v", err)
	}
	if _, err := p.BeginPasskeyCreation(ctx, s, here, "Laptop", a.password, code); err != ErrInvalidCredentials {
		t.Errorf("a new passkey: %v", err)
	}
	if _, _, err := p.RedeemSetupToken(ctx, token, "admin", goodPassword, pending.TOTP.Code(p.time)+strings.Repeat(" ", maxCode)); err != ErrSetupCode {
		t.Errorf("a setup link: %v", err)
	}
	if err := p.Reauth(ctx, s, " "+a.recovery[0][:4]+" - "+a.recovery[0][5:]+"\n"); err != nil {
		t.Errorf("a code as people type it: %v", err)
	}
}

func TestUnknownAccountsAreLimitedToo(t *testing.T) {
	p := newPanel(t)
	for i := range 6 {
		want := ErrInvalidCredentials
		if i == 5 {
			want = ErrTooManyAttempts
		}
		if _, _, err := p.Login(t.Context(), "nobody", goodPassword, "000000", addr4(i), ""); err != want {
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
			if _, _, err := p.Login(t.Context(), a.login, "wrong horse battery", "000000", addr4(i), ""); err == ErrInvalidCredentials {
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
		if _, _, err := p.Login(impatient(t), a.login, a.password, "000000", home, ""); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	release()
	if _, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home, ""); err != nil {
		t.Error(err)
	}
}

func TestReauth(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	used := a.totp.Code(p.time)
	reauth := func(code string) error { return p.Reauth(t.Context(), s, code) }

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
	if _, _, err := p.Login(t.Context(), a.login, a.password, code, home, ""); err != ErrInvalidCredentials {
		t.Errorf("the same code for a login: %v", err)
	}
	if err := reauth(a.recovery[0]); err != nil {
		t.Errorf("a recovery code: %v", err)
	}
	if err := reauth(a.recovery[0]); err != ErrInvalidCredentials {
		t.Errorf("a recovery code again: %v", err)
	}
}

// failLogins blocks the account and the address for logins.
func (p *panel) failLogins(login string, addr netip.Addr) {
	p.t.Helper()
	for range maxFailures {
		if _, _, err := p.Login(p.t.Context(), login, "wrong horse battery", "000000", addr, ""); err != ErrInvalidCredentials {
			p.t.Fatal(err)
		}
	}
	if _, _, err := p.Login(p.t.Context(), login, "wrong horse battery", "000000", addr, ""); err != ErrTooManyAttempts {
		p.t.Fatal(err)
	}
}

func TestFailedLoginsDoNotBlockALoggedInUser(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	s, _ := p.login(a)
	p.failLogins(a.login, home)
	p.sleep(totpPeriod)
	if err := p.Reauth(t.Context(), s, a.totp.Code(p.time)); err != nil {
		t.Errorf("reauth: %v", err)
	}
	p.sleep(totpPeriod)
	if _, err := p.ChangePassword(t.Context(), s, a.password, "another horse battery", a.totp.Code(p.time)); err != nil {
		t.Errorf("change of password: %v", err)
	}
	// Neither success opens the login again for whoever is guessing.
	if _, _, err := p.Login(t.Context(), a.login, a.password, "000000", office, ""); err != ErrTooManyAttempts {
		t.Errorf("login: %v", err)
	}
}

func TestSessionAttemptsAreLimitedOnTheirOwn(t *testing.T) {
	p := newPanel(t)
	a, b := p.account("admin"), p.account("second")
	s, _ := p.login(a)
	bystander, _ := p.login(b)
	change := func(current, code string) error {
		_, err := p.ChangePassword(t.Context(), s, current, "another horse battery", code)
		return err
	}
	fail := func() {
		t.Helper()
		for i := range maxFailures { // from different addresses, through both operations
			var err error
			if i%2 == 0 {
				err = p.Reauth(t.Context(), s, "000000")
			} else {
				err = change("wrong horse battery", "000000")
			}
			if err != ErrInvalidCredentials {
				t.Fatalf("failure %d: %v", i+1, err)
			}
		}
	}
	fail()

	p.sleep(totpPeriod)
	code := a.totp.Code(p.time)
	if err := p.Reauth(t.Context(), s, code); err != ErrTooManyAttempts {
		t.Errorf("reauth: %v", err)
	}
	if err := change(a.password, code); err != ErrTooManyAttempts {
		t.Errorf("change of password: %v", err)
	}
	if err := p.Reauth(t.Context(), bystander, b.totp.Code(p.time)); err != nil {
		t.Errorf("another account from the same address: %v", err)
	}
	// Another session of the account has its own, and neither its login nor its success gives this one new attempts.
	own, _ := p.login(a)
	if err := p.Reauth(t.Context(), own, a.recovery[1]); err != nil {
		t.Errorf("reauth in another session: %v", err)
	}
	if err := p.Reauth(t.Context(), s, a.recovery[0]); err != ErrTooManyAttempts {
		t.Errorf("reauth after a login: %v", err)
	}

	p.sleep(pause)
	if err := p.Reauth(t.Context(), s, a.recovery[0]); err != nil {
		t.Errorf("reauth after the pause: %v", err)
	}
	fail() // the success started the count again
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
	if err := p.Reauth(t.Context(), s, code); err != ErrNoSession {
		t.Errorf("got %v", err)
	}
	if _, _, err := p.Login(t.Context(), a.login, a.password, code, home, ""); err != nil {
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
	var renewed *http.Cookie
	change := func(current, next, code string) (err error) {
		renewed, err = p.ChangePassword(t.Context(), s, current, next, code)
		return err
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
	}{"own": {renewed, nil}, "copy of the own": {own, ErrNoSession}, "other": {other, ErrNoSession}, "another user's": {bystander, nil}} {
		if _, err := p.session(test.cookie); err != test.want {
			t.Errorf("%s session: %v, want %v", name, err, test.want)
		}
	}
	if s, _ = p.session(renewed); s == nil {
		t.Fatal("no session")
	}
	if err := change(newPassword, a.password, code); err != ErrInvalidCredentials {
		t.Errorf("the code works twice: %v", err)
	}
	p.sleep(totpPeriod)
	if _, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home, ""); err != ErrInvalidCredentials {
		t.Errorf("the old password: %v", err)
	}
	a.password = newPassword
	p.login(a)
}

func TestChangePasswordEndsTheSetupLinksOfTheAccount(t *testing.T) {
	p := newPanel(t)
	a := p.account("admin")
	p.account("second")
	s, _ := p.login(a)
	p.sleep(totpPeriod)
	own, other, create := p.setupToken("admin"), p.setupToken("second"), p.newAccount("third")
	if _, err := p.ChangePassword(t.Context(), s, a.password, "short", a.totp.Code(p.time)); err != ErrPasswordLength {
		t.Fatal(err)
	}
	if err := p.pendingErr(own); err != nil {
		t.Errorf("a refused change ended the link: %v", err)
	}
	if _, err := p.ChangePassword(t.Context(), s, a.password, "another horse battery", a.totp.Code(p.time)); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		token string
		want  error
	}{"own": {own, ErrSetupToken}, "another account's": {other, nil}, "new account": {create, nil}} {
		if err := p.pendingErr(test.token); err != test.want {
			t.Errorf("%s link: %v, want %v", name, err, test.want)
		}
	}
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
	if _, err := p.ChangePassword(t.Context(), s, a.password, "another horse battery", a.totp.Code(p.time)); err != nil {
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
	pending, err := p.CreateAccountToken(t.Context(), "second")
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
	token := p.newAccount("second")
	pending, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	p.random = brokenReader{}
	if token, err := p.CreateSetupToken(t.Context(), "admin"); err == nil {
		t.Errorf("setup token %q", token)
	}
	if codes, _, err := p.RedeemSetupToken(t.Context(), token, "second", goodPassword, pending.TOTP.Code(p.time)); err == nil {
		t.Errorf("recovery codes %q", codes)
	}
	if cookie, _, err := p.Login(t.Context(), a.login, a.password, a.totp.Code(p.time), home, ""); err == nil {
		t.Errorf("session %v", cookie)
	}
}

// The audit log needs to know whose account an attempt was for.
func TestLoginReturnsTheAccount(t *testing.T) {
	p := newPanel(t)
	a := p.account("kasia")
	try := func(ctx context.Context, login, password, code string) (string, error) {
		_, account, err := p.Login(ctx, login, password, code, home, "")
		return account, err
	}
	const kelvin = "\u212Aasia" // K as the Kelvin sign, which becomes k in lower case
	if account, err := try(t.Context(), kelvin, a.password, a.totp.Code(p.time)); err != nil || account != "kasia" {
		t.Errorf("success: %q, %v", account, err)
	}
	for _, login := range []string{kelvin, " KASIA "} {
		for name, password := range map[string]string{"wrong": "wrong", "overlong": strings.Repeat("p", maxPassword+1)} {
			if account, err := try(t.Context(), login, password, "000000"); err != ErrInvalidCredentials || account != "kasia" {
				t.Errorf("%q, %s password: %q, %v", login, name, account, err)
			}
		}
	}
	for _, login := range []string{"nobody", "correct horse battery", ""} {
		if account, err := try(t.Context(), login, "wrong", "000000"); err != ErrInvalidCredentials || account != "" {
			t.Errorf("unknown login %q: %q, %v", login, account, err)
		}
		p.limiter = newLimiter(maxTracked)
	}

	release := occupyHashSlots(t)
	if account, err := try(impatient(t), "Kasia", "wrong", "000000"); !errors.Is(err, context.DeadlineExceeded) || account != "kasia" {
		t.Errorf("busy: %q, %v", account, err)
	}
	release()
	for range maxFailures {
		try(t.Context(), "kasia", "wrong", "000000")
	}
	if account, err := try(t.Context(), "Kasia", "wrong", "000000"); err != ErrTooManyAttempts || account != "kasia" {
		t.Errorf("blocked: %q, %v", account, err)
	}
}
