// Package auth decides who may use the panel: passwords, one-time codes,
// sessions, limits on failed attempts, and the links that create or reset an
// account.
package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

var (
	// ErrInvalidCredentials is the only answer to a failed attempt. It does not
	// tell which part was wrong, or whether the account exists.
	ErrInvalidCredentials = errors.New("invalid login, password or code")

	// ErrTooManyAttempts means that the attempt was not even checked.
	ErrTooManyAttempts = errors.New("too many failed attempts, try again in 15 minutes")
)

// Service is the login of the panel. It is safe for concurrent use.
type Service struct {
	store  *store.Store
	now    func() time.Time
	random io.Reader
	params argonParams

	limiter  *limiter        // of logins
	browsers *sessionLimiter // of logins from browsers that are known, see KnownBrowser
	confirms *sessionLimiter // of Reauth, ConfirmWithPasskey, ChangePassword and BeginPasskeyCreation

	questions  *questions // for passkeys at the sign-in, see BeginPasskeyLogin
	challenges challenges // for those of a session
	creating   sync.Mutex // held while a passkey is stored

	// dummy is checked in place of an account that does not exist, which makes
	// the attempt take as long as any other. Nothing matches its password.
	dummy store.User
}

// New returns a service that keeps its accounts in db. Outside of tests, now is
// time.Now and random is crypto/rand.Reader.
func New(db *store.Store, now func() time.Time, random io.Reader) *Service {
	return newService(db, now, random, productionParams)
}

// NewWeak is New with password hashes that take no time to compute, nor to
// guess. It is for the tests of other packages only.
func NewWeak(db *store.Store, now func() time.Time, random io.Reader) *Service {
	return newService(db, now, random, argonParams{memory: 8, time: 1, threads: 1})
}

func newService(db *store.Store, now func() time.Time, random io.Reader, params argonParams) *Service {
	return &Service{
		store: db, now: now, random: random, params: params,
		limiter: newLimiter(maxTracked), browsers: newSessionLimiter(), confirms: newSessionLimiter(),
		questions: newQuestions(),
		dummy: store.User{
			PasswordHash: formatHash(params, make([]byte, saltSize), make([]byte, keySize)),
			TOTPSecret:   make([]byte, totpSecretSize),
		},
	}
}

// FillChallenges leaves no room for another question for a passkey of a session. It is for the tests of
// other packages only.
func (s *Service) FillChallenges() {
	for i := 0; s.challenges.add(challenge{owner: "somebody " + strconv.Itoa(i)}, s.now()); i++ {
	}
}

var loginPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._@+-]{0,63}$`)

// normalizeLogin returns the stored form of a login, or "" if no account can
// have it.
func normalizeLogin(typed string) string {
	login := strings.ToLower(strings.TrimSpace(typed))
	if !loginPattern.MatchString(login) {
		return ""
	}
	return login
}

// Login checks a login, a password and a code, which is a TOTP code or a
// recovery code, for a request from addr. It uses the code up and returns the
// cookie of a new session. The error is ErrInvalidCredentials,
// ErrTooManyAttempts, or the reason why nothing could be checked.
//
// The account is the login as it is stored, also if there is an error, and
// empty if no such account exists or it could not be looked up. It is for the
// audit log only: an answer that depends on it tells who has an account.
//
// mark is the KnownMark of the browser. If it is one for this account, the browser has attempts of its
// own, and is not refused because of those that others have used up.
func (s *Service) Login(ctx context.Context, login, password, code string, addr netip.Addr, mark string) (cookie *http.Cookie, account string, err error) {
	login = normalizeLogin(login)
	u, err := s.store.UserByLogin(ctx, login)
	if errors.Is(err, store.ErrNotFound) {
		u = s.dummy
	} else if err != nil {
		return nil, "", err
	}
	cookie, err = s.logIn(ctx, u, login, password, code, addr, mark)
	return cookie, u.Login, err // the dummy has no login
}

func (s *Service) logIn(ctx context.Context, u store.User, login, password, code string, addr netip.Addr, mark string) (*http.Cookie, error) {
	// It would be refused without computing a hash, for any account alike, and
	// the size of the limiter relies on every counted failure costing one.
	if TooLong(password, code) {
		return nil, ErrInvalidCredentials
	}
	browser := s.knownBrowser(u, mark)
	known := browser != "" && s.browsers.take(browser, s.now())
	if !known && !s.limiter.take(login, addr, s.now()) {
		return nil, ErrTooManyAttempts
	}
	check := s.check
	if !known {
		check = s.checkStranger
	}
	refund := func() {
		if known {
			s.browsers.refund(browser)
		} else {
			s.limiter.refund(login, addr)
		}
	}
	c, ok, err := check(ctx, u, &password, code)
	if err != nil {
		refund()
		return nil, err
	}
	if !ok {
		return nil, ErrInvalidCredentials
	}
	cookie, err := s.startSession(ctx, u, c)
	if err != nil {
		if !errors.Is(err, ErrInvalidCredentials) { // the password and the code were right
			refund()
		}
		return nil, err
	}
	s.browsers.reset(browser)
	s.limiter.reset(login, addr)
	return cookie, nil
}

// Reauth checks a code, as in Login, for one destructive operation. It uses the
// code up, so the next operation needs another one.
//
// Failures of Reauth, ConfirmWithPasskey, ChangePassword and
// BeginPasskeyCreation count together, for the session and whatever the address.
// They block no other session of the account: somebody with a copy of one could
// otherwise keep its owner from ending it with a new password. He gets no more
// guesses by that, because a session of his own takes the password and a code.
// Failed logins count separately, and neither blocks the other.
func (s *Service) Reauth(ctx context.Context, session *Session, code string) error {
	live, err := s.liveSession(ctx, session.tokenHash)
	if err != nil {
		return err
	}
	c, err := s.confirm(ctx, live, nil, code)
	if err != nil {
		return err
	}
	if err := s.store.UseCode(ctx, live.User, c); err != nil {
		return invalidIfStale(err)
	}
	s.confirms.reset(sessionOwner(live.TokenHash))
	return nil
}

// ChangePassword sets a new password for the user of the session, ends the
// user's other sessions and invalidates a pending link that resets the account.
// The session goes on with another token, whose cookie it returns: somebody may
// have a copy of the present one.
// It requires the current password and a code, is limited like Reauth, and
// returns ErrPasswordLength for the new password.
func (s *Service) ChangePassword(ctx context.Context, session *Session, current, next, code string) (*http.Cookie, error) {
	return s.changePassword(ctx, session, current, next, func(live store.Session) (store.Code, error) {
		return s.confirm(ctx, live, &current, code)
	})
}

// ChangePasswordWithPasskey is ChangePassword with a passkey in place of the code, and has the errors of
// ConfirmWithPasskey in addition. It returns the name of the passkey as well.
func (s *Service) ChangePasswordWithPasskey(ctx context.Context, session *Session, current, next string, a PasskeyAnswer) (cookie *http.Cookie, name string, err error) {
	cookie, err = s.changePassword(ctx, session, current, next, func(live store.Session) (c store.Code, err error) {
		c, name, err = s.confirmPasskey(ctx, live, &current, a)
		return c, err
	})
	return cookie, name, err
}

func (s *Service) changePassword(ctx context.Context, session *Session, current, next string, confirm func(store.Session) (store.Code, error)) (*http.Cookie, error) {
	live, err := s.liveSession(ctx, session.tokenHash)
	if err != nil {
		return nil, err
	}
	if len(next) < MinPassword || len(next) > maxPassword {
		return nil, ErrPasswordLength
	}
	if len(current) > maxPassword {
		return nil, ErrInvalidCredentials
	}
	c, err := confirm(live)
	if err != nil {
		return nil, err
	}
	hash, err := hashPassword(ctx, s.random, s.params, next)
	if err != nil {
		return nil, err
	}
	token, err := newToken(s.random)
	if err != nil {
		return nil, err
	}
	if err := s.store.ChangePassword(ctx, live.User, c, hash, session.tokenHash, tokenHash(token)); err != nil {
		return nil, invalidIfStale(err)
	}
	s.confirms.reset(sessionOwner(live.TokenHash))
	return sessionCookie(token), nil
}

// confirm is check for a user who is logged in, with the limit that applies to
// one. The caller resets the limit once the code is used up.
func (s *Service) confirm(ctx context.Context, live store.Session, password *string, code string) (store.Code, error) {
	if TooLong("", code) { // whoever has a password looks at that first
		return store.Code{}, ErrInvalidCredentials
	}
	owner := sessionOwner(live.TokenHash)
	if !s.confirms.take(owner, s.now()) {
		return store.Code{}, ErrTooManyAttempts
	}
	c, ok, err := s.check(ctx, live.User, password, code)
	if err != nil {
		s.confirms.refund(owner)
		return store.Code{}, err
	}
	if !ok {
		return store.Code{}, ErrInvalidCredentials
	}
	return c, nil
}

// check verifies a code and, unless it is nil, a password. A valid code is
// returned and not used up yet. An error means that nothing was found out, so
// the attempt must not count.
func (s *Service) check(ctx context.Context, u store.User, password *string, code string) (store.Code, bool, error) {
	// Both parts are always checked, so the time does not tell them apart. The
	// password comes last: once its hash is computed there is no error any more,
	// and the computation always counts.
	c, codeOK, err := s.matchCode(ctx, u, code)
	if err != nil {
		return store.Code{}, false, err
	}
	passwordOK := true
	if password != nil {
		if passwordOK, err = verifyPassword(ctx, u.PasswordHash, *password); err != nil {
			return store.Code{}, false, err
		}
	}
	return c, codeOK && passwordOK && u.ID != 0, nil
}

// strangers has room for one check of a password at a time, so that those who are signed in or known
// always find one of the hashSlots, however many others try.
var strangers = make(chan struct{}, 1)

// checkStranger is check for somebody of whom nothing is known.
func (s *Service) checkStranger(ctx context.Context, u store.User, password *string, code string) (store.Code, bool, error) {
	select {
	case strangers <- struct{}{}:
	case <-ctx.Done():
		return store.Code{}, false, ctx.Err()
	}
	defer func() { <-strangers }()
	return s.check(ctx, u, password, code)
}

// matchCode finds out what a typed code is and whether it is valid for u.
func (s *Service) matchCode(ctx context.Context, u store.User, typed string) (store.Code, bool, error) {
	code := normalizeCode(typed)
	if hash, ok := recoveryHash(code); ok {
		ok, err := s.store.HasRecoveryCode(ctx, u.ID, hash)
		return store.Code{RecoveryHash: hash}, ok, err
	}
	step, ok := TOTP{u.TOTPSecret}.Verify(code, s.now(), u.TOTPLastStep)
	return store.Code{TOTPStep: step}, ok, nil
}

// invalidIfStale hides that credentials were valid a moment ago.
func invalidIfStale(err error) error {
	if errors.Is(err, store.ErrStale) {
		return ErrInvalidCredentials
	}
	return err
}
