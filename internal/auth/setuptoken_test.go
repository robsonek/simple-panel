package auth

import (
	"bytes"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

func (p *panel) setupToken(login string) string {
	p.t.Helper()
	token, err := p.CreateSetupToken(p.t.Context(), login)
	if err != nil {
		p.t.Fatal(err)
	}
	return token
}

// newAccount returns a link for a new account beside others.
func (p *panel) newAccount(login string) string {
	p.t.Helper()
	token, err := p.CreateAccountToken(p.t.Context(), login)
	if err != nil {
		p.t.Fatal(err)
	}
	return token
}

func (p *panel) pendingErr(token string) error {
	_, err := p.PendingSetup(p.t.Context(), token)
	return err
}

func TestSetupLinkWorksOnce(t *testing.T) {
	p := newPanel(t)
	token := p.setupToken("")
	a := p.redeem(token, " Admin", goodPassword)
	if len(a.recovery) != 10 {
		t.Errorf("%d recovery codes", len(a.recovery))
	}
	if err := p.pendingErr(token); err != ErrSetupToken {
		t.Errorf("the page after use: %v", err)
	}
	if _, _, err := p.RedeemSetupToken(t.Context(), token, "second", goodPassword, a.totp.Code(p.time)); err != ErrSetupToken {
		t.Errorf("the second use: %v", err)
	}
	a.login = "admin"
	p.login(a)
}

func TestSetupLinkExpires(t *testing.T) {
	p := newPanel(t)
	token := p.setupToken("")
	p.sleep(30*time.Minute - time.Millisecond)
	pending, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatalf("just before the limit: %v", err)
	}
	p.sleep(time.Millisecond)
	if err := p.pendingErr(token); err != ErrSetupToken {
		t.Errorf("the page: %v", err)
	}
	if _, _, err := p.RedeemSetupToken(t.Context(), token, "admin", goodPassword, pending.TOTP.Code(p.time)); err != ErrSetupToken {
		t.Errorf("redeem: %v", err)
	}
}

func TestPendingSetupKeepsItsSecret(t *testing.T) {
	p := newPanel(t)
	token := p.setupToken("")
	first, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.TOTP.Secret) != 20 || !bytes.Equal(first.TOTP.Secret, second.TOTP.Secret) || first.Login != "" {
		t.Errorf("first %+v, second %+v", first, second)
	}
	next, err := p.PendingSetup(t.Context(), p.setupToken(""))
	if err != nil || bytes.Equal(first.TOTP.Secret, next.TOTP.Secret) {
		t.Errorf("another link has the same secret, %v", err)
	}
}

func TestNewSetupLinkReplacesOlderOnesOfItsKind(t *testing.T) {
	p := newPanel(t)
	p.account("admin")
	p.account("second")
	create, admin, second := p.newAccount("third"), p.setupToken("admin"), p.setupToken("second")
	for _, token := range []string{create, admin, second} {
		if err := p.pendingErr(token); err != nil {
			t.Errorf("links of different kinds replace each other: %v", err)
		}
	}
	p.newAccount("third")
	if err := p.pendingErr(create); err != ErrSetupToken {
		t.Errorf("the older link for a new account: %v", err)
	}
	p.setupToken("Admin")
	if err := p.pendingErr(admin); err != ErrSetupToken {
		t.Errorf("the older link for a reset: %v", err)
	}
	if err := p.pendingErr(second); err != nil {
		t.Errorf("the reset link of another account: %v", err)
	}
}

func TestRefusedSetupKeepsTheLink(t *testing.T) {
	p := newPanel(t)
	token := p.setupToken("")
	pending, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	code := pending.TOTP.Code(p.time)
	for _, test := range []struct {
		login, password, code string
		want                  error
	}{
		{"", goodPassword, code, ErrInvalidLogin},
		{"two words", goodPassword, code, ErrInvalidLogin},
		{"-flag", goodPassword, code, ErrInvalidLogin},
		{"Root", goodPassword, code, ErrInvalidLogin}, // the audit log would not tell them apart
		{"panel", goodPassword, code, ErrInvalidLogin},
		{"second", "short", code, ErrPasswordLength},
		{"second", goodPassword, "000000", ErrSetupCode},
		{"second", goodPassword, "", ErrSetupCode},
	} {
		codes, _, err := p.RedeemSetupToken(t.Context(), token, test.login, test.password, test.code)
		if !errors.Is(err, test.want) || codes != nil {
			t.Errorf("%q: %v, want %v", test.login, err, test.want)
		}
	}
	if _, _, err := p.RedeemSetupToken(t.Context(), token, "second", goodPassword, code); err != nil {
		t.Errorf("after the refusals: %v", err)
	}
}

func TestResetLink(t *testing.T) {
	p := newPanel(t)
	old, bystander := p.account("admin"), p.account("second")
	_, oldCookie := p.login(old)
	_, otherCookie := p.login(bystander)
	token := p.setupToken("admin")
	if pending, err := p.PendingSetup(t.Context(), token); err != nil || pending.Login != "admin" {
		t.Fatalf("pending %+v, %v", pending, err)
	}
	if _, err := p.session(oldCookie); err != nil {
		t.Errorf("an unused link ended a session: %v", err)
	}
	// The account is under attack, by guesses at the login and from a stolen
	// session; after the reset its owner must get in and be able to work.
	stolen, err := p.session(oldCookie)
	if err != nil {
		t.Fatal(err)
	}
	for range maxFailures {
		p.Reauth(t.Context(), stolen, "000000")
	}
	for i := range maxFailures {
		p.Login(t.Context(), "admin", "wrong horse battery", "000000", addr4(i), "")
	}

	pending, _ := p.PendingSetup(t.Context(), token)
	if _, _, err := p.RedeemSetupToken(t.Context(), token, "second", goodPassword, pending.TOTP.Code(p.time)); err != ErrInvalidLogin {
		t.Errorf("a reset link works for another login: %v", err)
	}
	a := p.redeem(token, "admin", "another horse battery")

	if _, err := p.session(oldCookie); err != ErrNoSession {
		t.Errorf("the old session: %v", err)
	}
	if _, err := p.session(otherCookie); err != nil {
		t.Errorf("another user's session: %v", err)
	}
	fresh, _ := p.login(a)
	if err := p.Reauth(t.Context(), fresh, a.recovery[0]); err != nil {
		t.Errorf("reauth after the reset: %v", err)
	}
	if bytes.Equal(a.totp.Secret, old.totp.Secret) || slices.Contains(a.recovery, old.recovery[0]) {
		t.Error("the reset kept old secrets")
	}
	p.sleep(totpPeriod)
	for name, try := range map[string][2]string{
		"password": {old.password, a.totp.Code(p.time)},
		"TOTP":     {a.password, old.totp.Code(p.time)},
		"recovery": {a.password, old.recovery[0]},
	} {
		if _, _, err := p.Login(t.Context(), "admin", try[0], try[1], home, ""); err != ErrInvalidCredentials {
			t.Errorf("the old %s: %v", name, err)
		}
	}
	p.login(bystander)
}

func TestResetLinkForAnUnknownLogin(t *testing.T) {
	p := newPanel(t)
	if _, err := p.CreateSetupToken(t.Context(), "nobody"); err != ErrUnknownLogin {
		t.Errorf("got %v", err)
	}
	if _, err := p.CreateSetupToken(t.Context(), " "); err != ErrUnknownLogin {
		t.Errorf("a blank login: %v", err)
	}
}

func TestParallelSetupCreatesOneAccount(t *testing.T) {
	p := newPanel(t)
	token := p.setupToken("")
	pending, err := p.PendingSetup(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for _, login := range []string{"a", "b", "c", "d"} {
		wg.Go(func() {
			switch _, _, err := p.RedeemSetupToken(t.Context(), token, login, goodPassword, pending.TOTP.Code(p.time)); err {
			case nil:
				wins.Add(1)
			case ErrSetupToken:
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Errorf("one link created %d accounts", wins.Load())
	}
}

func TestUnknownSetupTokens(t *testing.T) {
	p := newPanel(t)
	token := p.setupToken("")
	for _, bad := range []string{"", "x", token[1:] + "A", string(tokenHash(token))} {
		if err := p.pendingErr(bad); err != ErrSetupToken {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestRedeemReturnsTheAccount(t *testing.T) {
	p := newPanel(t)
	redeem := func(token, login string, wrongCode bool) (string, error) {
		pending, err := p.PendingSetup(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		code := pending.TOTP.Code(p.time)
		if wrongCode {
			code = ""
		}
		_, account, err := p.RedeemSetupToken(t.Context(), token, login, goodPassword, code)
		return account, err
	}
	token := p.setupToken("")
	if account, err := redeem(token, "kasia", true); err != ErrSetupCode || account != "" {
		t.Errorf("failure without an account: %q, %v", account, err)
	}
	if account, err := redeem(token, "\u212Aasia", false); err != nil || account != "kasia" {
		t.Errorf("new account: %q, %v", account, err)
	}
	token = p.setupToken("kasia")
	if account, err := redeem(token, "other", false); err != ErrInvalidLogin || account != "kasia" {
		t.Errorf("reset with another login: %q, %v", account, err)
	}
	if account, err := redeem(token, "KASIA", true); err != ErrSetupCode || account != "kasia" {
		t.Errorf("reset with a wrong code: %q, %v", account, err)
	}
	if account, err := redeem(token, "KASIA", false); err != nil || account != "kasia" {
		t.Errorf("reset: %q, %v", account, err)
	}
}

// Links for several people work at the same time, each for its own account.
func TestLinksForNamedAccounts(t *testing.T) {
	p := newPanel(t)
	link := func(login string) string {
		t.Helper()
		token, err := p.CreateAccountToken(t.Context(), login)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	replaced, anna, bob := link("anna"), link("Anna"), link("bob")
	if err := p.pendingErr(replaced); err != ErrSetupToken {
		t.Errorf("an older link for the same account: %v", err)
	}
	for token, login := range map[string]string{anna: "anna", bob: "bob"} {
		if pending, err := p.PendingSetup(t.Context(), token); err != nil || pending.Login != login || pending.Reset {
			t.Errorf("%q: %+v, %v", login, pending, err)
		}
	}
	pending, err := p.PendingSetup(t.Context(), anna)
	if err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{"", "bob", "eve"} {
		if _, account, err := p.RedeemSetupToken(t.Context(), anna, login, goodPassword, pending.TOTP.Code(p.time)); err != ErrInvalidLogin || account != "" {
			t.Errorf("the link for another login %q: %q, %v", login, account, err)
		}
	}
	p.redeem(anna, "anna", goodPassword)
	for login, want := range map[string]error{"anna": ErrLoginTaken, "root": ErrInvalidLogin, "Panel": ErrInvalidLogin, "": ErrInvalidLogin} {
		if _, err := p.CreateAccountToken(t.Context(), login); err != want {
			t.Errorf("%q: %v", login, err)
		}
	}
}

func TestDeleteAccount(t *testing.T) {
	p := newPanel(t)
	a := p.redeem(p.setupToken(""), "admin", goodPassword)
	a.login = "admin"
	if _, _, err := p.DeleteAccount(t.Context(), "admin", "root"); err != ErrLastAccount {
		t.Errorf("the last account: %v", err)
	}
	token, err := p.CreateAccountToken(t.Context(), "bob")
	if err != nil {
		t.Fatal(err)
	}
	// A link is no account that could take over.
	if _, _, err := p.DeleteAccount(t.Context(), "admin", "root"); err != ErrLastAccount {
		t.Errorf("the last account beside a link: %v", err)
	}
	p.redeem(token, "bob", goodPassword)
	p.sleep(time.Minute)
	_, cookie := p.login(a)
	if list, _, err := p.Accounts(t.Context()); err != nil || len(list) != 2 || list[0].Sessions != 1 || list[1].Sessions != 0 || !list[0].LastSeen.Equal(p.time) {
		t.Errorf("accounts: %+v, %v", list, err)
	}
	reset := p.setupToken("admin")
	if existed, _, err := p.DeleteAccount(t.Context(), " Admin", "root"); !existed || err != nil {
		t.Fatalf("%v, %v", existed, err)
	}
	if _, err := p.session(cookie); err != ErrNoSession {
		t.Errorf("its session: %v", err)
	}
	if err := p.pendingErr(reset); err != ErrSetupToken {
		t.Errorf("a link for it: %v", err)
	}
	if _, _, err := p.DeleteAccount(t.Context(), "admin", "root"); err != ErrUnknownLogin {
		t.Errorf("again: %v", err)
	}
	// Whoever takes a link back must be sure that it does not work.
	token, err = p.CreateAccountToken(t.Context(), "eve")
	if err != nil {
		t.Fatal(err)
	}
	if existed, _, err := p.DeleteAccount(t.Context(), "eve", "root"); existed || err != nil {
		t.Errorf("a link: %v, %v", existed, err)
	}
	if err := p.pendingErr(token); err != ErrSetupToken {
		t.Errorf("the link: %v", err)
	}
}

// The link that the setup prints makes an account of any name, and no list shows it. It must not
// outlive the first account that root makes in another way.
func TestTheLinkOfTheSetupEndsWithTheFirstAccount(t *testing.T) {
	p := newPanel(t)
	first := p.setupToken("")
	named, err := p.CreateAccountToken(t.Context(), "bob")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.pendingErr(first); err != ErrSetupToken {
		t.Errorf("after \"user add\": %v", err)
	}
	// The setup runs again before anybody has used the other one.
	first = p.setupToken("")
	if err := p.pendingErr(named); err != nil {
		t.Errorf("the link of \"user add\" after the setup: %v", err)
	}
	p.redeem(named, "bob", goodPassword)
	if err := p.pendingErr(first); err != ErrSetupToken {
		t.Errorf("after the first account: %v", err)
	}
}

// The commands look whether there is an account and then make the link. Meanwhile somebody can
// have used another link.
func TestLinksForNewAccountsLookOnceMore(t *testing.T) {
	p := newPanel(t)
	p.redeem(p.setupToken(""), "admin", goodPassword)
	if token, err := p.CreateSetupToken(t.Context(), ""); err != ErrHasAccounts || token != "" {
		t.Errorf("a link for any name beside an account: %v", err)
	}
	now := p.time
	err := p.store.CreateSetupToken(t.Context(), store.SetupToken{TokenHash: []byte("x"), Login: "Admin", TOTPSecret: []byte("x"), ExpiresAt: now.Add(time.Minute)}, now)
	if !errors.Is(err, store.ErrLoginTaken) {
		t.Errorf("a link for an account that is there by now: %v", err)
	}
	if _, links, err := p.Accounts(t.Context()); err != nil || len(links) > 0 {
		t.Errorf("%+v, %v", links, err)
	}
	// The first account takes a name for which there is a link. Nobody can use that any more, so no
	// list may show it.
	p = newPanel(t)
	named := p.newAccount("anna")
	p.redeem(p.setupToken(""), "Anna", goodPassword)
	if _, links, err := p.Accounts(t.Context()); err != nil || len(links) > 0 || p.pendingErr(named) != ErrSetupToken {
		t.Errorf("a link for an account that is there: %+v, %v", links, err)
	}
}
