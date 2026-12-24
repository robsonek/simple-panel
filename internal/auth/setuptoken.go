package auth

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

const setupLife = 30 * time.Minute

var (
	// ErrSetupToken means that a setup link is unknown, used, replaced by a
	// newer one or expired.
	ErrSetupToken = errors.New("this link is no longer valid")

	// ErrSetupCode means that the first code does not match the new secret.
	ErrSetupCode = errors.New("the code does not match; check the clock of your device")

	// ErrInvalidLogin means that an account cannot have the login.
	ErrInvalidLogin = errors.New("the login must have 1 to 64 letters, digits or . _ @ + - and start with a letter or digit. It cannot be root or panel, which are others in the audit log")

	// ErrLoginTaken means that another account has the login.
	ErrLoginTaken = store.ErrLoginTaken

	// ErrHasAccounts means that a link for any login is no longer possible.
	ErrHasAccounts = store.ErrHasAccounts

	// ErrUnknownLogin means that there is no account to reset.
	ErrUnknownLogin = errors.New("there is no account with this login")
)

// PendingSetup is what the page behind a setup link shows.
type PendingSetup struct {
	Login     string // of the account, empty if whoever creates it chooses the login
	Reset     bool   // the account exists
	TOTP      TOTP   // the secret of the account once the link is used
	ExpiresAt time.Time
}

// CreateSetupToken returns the secret part of a link that is valid for 30
// minutes and works once. With an empty login the link creates the first account, or the error is
// ErrHasAccounts.
// Otherwise it replaces the password, the TOTP secret and the recovery codes of
// that account and ends its sessions; until then the account is unchanged. An
// older link of the same kind stops working.
func (s *Service) CreateSetupToken(ctx context.Context, login string) (string, error) {
	var userID int64
	if login != "" {
		u, err := s.store.UserByLogin(ctx, normalizeLogin(login))
		if errors.Is(err, store.ErrNotFound) {
			return "", ErrUnknownLogin
		}
		if err != nil {
			return "", err
		}
		userID = u.ID
	}
	return s.createToken(ctx, userID, "")
}

// CreateAccountToken is CreateSetupToken for a new account with this login. Links for other
// accounts go on working.
func (s *Service) CreateAccountToken(ctx context.Context, login string) (string, error) {
	login = normalizeLogin(login)
	if login == "" || reservedLogin(login) {
		return "", ErrInvalidLogin
	}
	if _, err := s.store.UserByLogin(ctx, login); err == nil {
		return "", ErrLoginTaken
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	return s.createToken(ctx, 0, login)
}

func (s *Service) createToken(ctx context.Context, userID int64, login string) (string, error) {
	token, err := newToken(s.random)
	if err != nil {
		return "", err
	}
	secret := make([]byte, totpSecretSize)
	if _, err := io.ReadFull(s.random, secret); err != nil {
		return "", err
	}
	now := s.now()
	err = s.store.CreateSetupToken(ctx, store.SetupToken{
		TokenHash: tokenHash(token), UserID: userID, Login: login, TOTPSecret: secret, ExpiresAt: now.Add(setupLife),
	}, now)
	for _, known := range []error{ErrLoginTaken, ErrHasAccounts} {
		if errors.Is(err, known) {
			return "", known
		}
	}
	if err != nil {
		return "", err
	}
	return token, nil
}

// PendingSetup returns what a setup link is for, or ErrSetupToken. The TOTP
// secret stays the same for as long as the link is valid.
func (s *Service) PendingSetup(ctx context.Context, token string) (PendingSetup, error) {
	t, err := s.setupToken(ctx, token)
	if err != nil {
		return PendingSetup{}, err
	}
	return PendingSetup{Login: t.Login, Reset: t.UserID != 0, TOTP: TOTP{t.TOTPSecret}, ExpiresAt: t.ExpiresAt}, nil
}

func (s *Service) setupToken(ctx context.Context, token string) (store.SetupToken, error) {
	t, err := s.store.SetupTokenByHash(ctx, tokenHash(token), s.now())
	if errors.Is(err, store.ErrNotFound) {
		return store.SetupToken{}, ErrSetupToken
	}
	return t, err
}

// RedeemSetupToken uses a setup link and returns the recovery codes, which
// cannot be shown again. The code proves that the user's device has the TOTP
// secret; it does not work for a login afterwards. If the link is for a certain
// account, login must be that. After ErrInvalidLogin, ErrLoginTaken, ErrPasswordLength
// or ErrSetupCode the link still works.
//
// The account is the login as it is stored, for the audit log: that of the new
// account, or of the one to reset, also if there is an error. It is empty if the
// link was to create an account and did not.
func (s *Service) RedeemSetupToken(ctx context.Context, token, login, password, code string) (recovery []string, account string, err error) {
	t, err := s.setupToken(ctx, token)
	if err != nil {
		return nil, "", err
	}
	login = normalizeLogin(login)
	recovery, err = s.redeem(ctx, t, login, password, code)
	if err != nil {
		if t.UserID == 0 {
			t.Login = ""
		}
		return nil, t.Login, err
	}
	return recovery, login, nil
}

// reservedLogin: the audit log means somebody else by these.
func reservedLogin(login string) bool { return login == "root" || login == "panel" }

func (s *Service) redeem(ctx context.Context, t store.SetupToken, login, password, code string) ([]string, error) {
	// An account from before can have one of these and goes on.
	reserved := t.UserID == 0 && reservedLogin(login)
	if login == "" || reserved || (t.UserID != 0 || t.Login != "") && login != t.Login {
		return nil, ErrInvalidLogin
	}
	step, ok := TOTP{t.TOTPSecret}.Verify(normalizeCode(code), s.now(), 0)
	if !ok {
		return nil, ErrSetupCode
	}
	hash, err := hashPassword(ctx, s.random, s.params, password)
	if err != nil {
		return nil, err
	}
	codes, hashes, err := newRecoveryCodes(s.random)
	if err != nil {
		return nil, err
	}
	err = s.store.RedeemSetupToken(ctx, t, store.Credentials{
		Login: login, PasswordHash: hash, TOTPLastStep: step, RecoveryHashes: hashes,
	}, s.now())
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrSetupToken
	}
	if errors.Is(err, store.ErrLoginTaken) {
		return nil, ErrLoginTaken
	}
	if err != nil {
		return nil, err
	}
	// Whoever locked the account by guessing must not lock out its owner.
	s.limiter.resetAccount(login)
	s.confirms.reset(login)
	return codes, nil
}
