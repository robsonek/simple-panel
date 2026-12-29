package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrLoginTaken means that another account has the login.
	ErrLoginTaken = errors.New("this login is already taken")

	// ErrStale means that the credentials that were checked are no longer
	// valid: the code has been used, or the account has changed, since.
	ErrStale = errors.New("the credentials are no longer valid")
)

// User is an account. Every account is a full administrator.
type User struct {
	ID           int64
	Login        string
	PasswordHash string
	TOTPSecret   []byte
	TOTPLastStep int64  // codes up to this time step are used up
	Language     string // the tag that SetLanguage has stored, or "" for that of the browser
}

// Code is a one-time code that was found valid: a recovery code if its hash is
// set, and the TOTP code of a time step otherwise. Or it is the signature of a passkey, which
// stands for one.
type Code struct {
	TOTPStep     int64
	RecoveryHash []byte
	Passkey      *PasskeyUse // nil if it is a code
}

// Session is a login of a user.
type Session struct {
	TokenHash  []byte
	User       User
	CreatedAt  time.Time
	LastSeenAt time.Time
}

// SetupToken is a pending link that creates an account, or resets the one it
// belongs to.
type SetupToken struct {
	TokenHash  []byte
	UserID     int64  // 0 for a new account
	Login      string // that of the account; empty if whoever makes a new one chooses it
	TOTPSecret []byte
	ExpiresAt  time.Time
}

// Credentials are what RedeemSetupToken gives an account.
type Credentials struct {
	Login          string // for a new account
	PasswordHash   string
	TOTPLastStep   int64
	RecoveryHashes [][]byte
}

const userColumns = "users.id, login, password_hash, totp_secret, totp_last_step, language"

func (u *User) fields() []any {
	return []any{&u.ID, &u.Login, &u.PasswordHash, &u.TOTPSecret, &u.TOTPLastStep, &u.Language}
}

// UserByLogin returns the account with the login, or ErrNotFound.
func (s *Store) UserByLogin(ctx context.Context, login string) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE login = ?", login).Scan(u.fields()...)
	if err != nil {
		return User{}, fmt.Errorf("read user: %w", notFound(err))
	}
	return u, nil
}

// SetLanguage stores the language in which an account has the panel, "" for that of the browser. The error is ErrNotFound if the
// account is gone.
func (s *Store) SetLanguage(ctx context.Context, userID int64, tag string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE users SET language = ? WHERE id = ?", tag, userID)
		return requireRow(res, err, ErrNotFound)
	})
	if err != nil {
		return fmt.Errorf("store the language of an account: %w", err)
	}
	return nil
}

// HasUsers reports whether there is any account.
func (s *Store) HasUsers(ctx context.Context) (bool, error) {
	var has bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users)").Scan(&has)
	return has, err
}

// HasRecoveryCode reports whether the user has an unused recovery code with
// the hash.
func (s *Store) HasRecoveryCode(ctx context.Context, userID int64, hash []byte) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM recovery_codes WHERE user_id = ? AND code_hash = ?", userID, hash).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("read recovery code: %w", err)
	}
	return n > 0, nil
}

// RecoveryCodes returns how many unused recovery codes the user has.
func (s *Store) RecoveryCodes(ctx context.Context, userID int64) (n int, err error) {
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM recovery_codes WHERE user_id = ?", userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count recovery codes: %w", err)
	}
	return n, nil
}

// UseCode uses up a code of the user. It returns ErrStale if that already
// happened, if the passkey is gone or has not counted up, or if the password or
// the TOTP secret is no longer the one in u.
func (s *Store) UseCode(ctx context.Context, u User, c Code) error {
	err := s.write(ctx, func(tx *sql.Tx) error { return useCode(ctx, tx, u, c) })
	if err != nil {
		return fmt.Errorf("use code: %w", err)
	}
	return nil
}

func useCode(ctx context.Context, tx *sql.Tx, u User, c Code) error {
	var lastStep int64
	err := tx.QueryRowContext(ctx,
		"SELECT totp_last_step FROM users WHERE id = ? AND password_hash = ? AND totp_secret = ?",
		u.ID, u.PasswordHash, u.TOTPSecret).Scan(&lastStep)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	if err != nil {
		return err
	}
	if c.Passkey != nil {
		return usePasskey(ctx, tx, u.ID, *c.Passkey)
	}
	if c.RecoveryHash == nil {
		if c.TOTPStep <= lastStep {
			return ErrStale
		}
		_, err := tx.ExecContext(ctx, "UPDATE users SET totp_last_step = ? WHERE id = ?", c.TOTPStep, u.ID)
		return err
	}
	res, err := tx.ExecContext(ctx,
		"DELETE FROM recovery_codes WHERE user_id = ? AND code_hash = ?", u.ID, c.RecoveryHash)
	return requireRow(res, err, ErrStale)
}

// requireRow returns missing if a statement succeeded without changing a row.
func requireRow(res sql.Result, err, missing error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return missing
	}
	return nil
}

// StartSession uses up the code, like UseCode, and creates a session for the
// user in the same step. It also removes expired sessions: those created at or
// before startLimit, or last seen at or before seenLimit.
func (s *Store) StartSession(ctx context.Context, u User, c Code, tokenHash []byte, now, startLimit, seenLimit time.Time) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := useCode(ctx, tx, u, c); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE created_at <= ? OR last_seen_at <= ?",
			millis(startLimit), millis(seenLimit)); err != nil {
			return err
		}
		var passkey sql.NullInt64
		if c.Passkey != nil {
			passkey = nullID(c.Passkey.ID)
		}
		_, err := tx.ExecContext(ctx,
			"INSERT INTO sessions (token_hash, user_id, created_at, last_seen_at, passkey_id) VALUES (?, ?, ?, ?, ?)",
			tokenHash, u.ID, millis(now), millis(now), passkey)
		return err
	})
	if err != nil {
		return fmt.Errorf("start session: %w", err)
	}
	return nil
}

// SessionByHash returns a session and its user, or ErrNotFound. Whether the
// session has expired is for the caller to decide.
func (s *Store) SessionByHash(ctx context.Context, tokenHash []byte) (Session, error) {
	session := Session{TokenHash: tokenHash}
	var created, seen int64
	err := s.db.QueryRowContext(ctx, `
		SELECT sessions.created_at, last_seen_at, `+userColumns+`
		FROM sessions JOIN users ON users.id = user_id WHERE token_hash = ?`, tokenHash).
		Scan(append([]any{&created, &seen}, session.User.fields()...)...)
	if err != nil {
		return Session{}, fmt.Errorf("read session: %w", notFound(err))
	}
	session.CreatedAt, session.LastSeenAt = fromMillis(created), fromMillis(seen)
	return session, nil
}

// TouchSession records that a session was seen.
func (s *Store) TouchSession(ctx context.Context, tokenHash []byte, now time.Time) error {
	_, err := s.exec(ctx,
		"UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?", millis(now), tokenHash)
	if err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	return nil
}

// DeleteSession ends a session. Ending one that does not exist is no error.
func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	if _, err := s.exec(ctx, "DELETE FROM sessions WHERE token_hash = ?", tokenHash); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// ChangePassword uses up the code, like UseCode, and in the same step sets the
// password, ends the user's sessions other than the one with the hash of the token
// session, which gets the hash next instead, and removes the setup tokens of the
// account. If that session has ended meanwhile, the error is ErrStale.
func (s *Store) ChangePassword(ctx context.Context, u User, c Code, passwordHash string, session, next []byte) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := useCode(ctx, tx, u, c); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE users SET password_hash = ? WHERE id = ?", passwordHash, u.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?", u.ID, session); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE sessions SET token_hash = ? WHERE token_hash = ?", next, session)
		if err := requireRow(res, err, ErrStale); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE user_id = ?", u.ID)
		return err
	})
	if err != nil {
		return fmt.Errorf("change password: %w", err)
	}
	return nil
}

// ErrHasAccounts means that a link for a new account has to name it.
var ErrHasAccounts = errors.New("there is an account already")

// CreateSetupToken stores a token and removes the older ones of its kind: for
// a new account with the same login or with none yet, or for a reset of the same
// account. A link that names a new account also ends the one with no login yet: that is for the
// first account of a panel, and whoever has seen it could make an account of any name. Expired
// ones go too. For a reset, the login of t does not matter.
//
// The error is ErrLoginTaken if there is an account with the login of a new one, and
// ErrHasAccounts if a link without a login is no longer for the first account.
func (s *Store) CreateSetupToken(ctx context.Context, t SetupToken, now time.Time) error {
	newLogin := sql.NullString{String: t.Login, Valid: t.UserID == 0 && t.Login != ""}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if t.UserID == 0 {
			var taken bool
			err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE ? IS NULL OR login = ?)", newLogin, newLogin).Scan(&taken)
			switch {
			case err != nil:
				return err
			case taken && newLogin.Valid:
				return ErrLoginTaken
			case taken:
				return ErrHasAccounts
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE user_id IS ? AND login IS ? OR expires_at <= ?",
			nullID(t.UserID), newLogin, millis(now)); err != nil {
			return err
		}
		if newLogin.Valid {
			if err := endFirstLink(ctx, tx); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx,
			"INSERT INTO setup_tokens (token_hash, user_id, login, totp_secret, expires_at) VALUES (?, ?, ?, ?, ?)",
			t.TokenHash, nullID(t.UserID), newLogin, t.TOTPSecret, millis(t.ExpiresAt))
		return err
	})
	if err != nil {
		return fmt.Errorf("create setup token: %w", err)
	}
	return nil
}

// SetupTokenByHash returns a token that has not expired, or ErrNotFound.
func (s *Store) SetupTokenByHash(ctx context.Context, tokenHash []byte, now time.Time) (SetupToken, error) {
	t := SetupToken{TokenHash: tokenHash}
	var userID sql.NullInt64
	var login sql.NullString
	var expires int64
	err := s.db.QueryRowContext(ctx, `
		SELECT user_id, coalesce(users.login, setup_tokens.login), setup_tokens.totp_secret, expires_at
		FROM setup_tokens LEFT JOIN users ON users.id = user_id
		WHERE token_hash = ? AND expires_at > ?`, tokenHash, millis(now)).
		Scan(&userID, &login, &t.TOTPSecret, &expires)
	if err != nil {
		return SetupToken{}, fmt.Errorf("read setup token: %w", notFound(err))
	}
	t.UserID, t.Login, t.ExpiresAt = userID.Int64, login.String, fromMillis(expires)
	return t, nil
}

// RedeemSetupToken uses up a token returned by SetupTokenByHash. In the same
// step it creates the account, or replaces all credentials of the existing one
// and ends its sessions. It returns ErrNotFound if the token has been used,
// replaced or has expired since, and ErrLoginTaken; both change nothing.
func (s *Store) RedeemSetupToken(ctx context.Context, t SetupToken, c Credentials, now time.Time) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"DELETE FROM setup_tokens WHERE token_hash = ? AND expires_at > ?", t.TokenHash, millis(now))
		if err := requireRow(res, err, ErrNotFound); err != nil {
			return err
		}
		userID := t.UserID
		if userID == 0 {
			if err := endFirstLink(ctx, tx); err != nil { // of another setup, for example
				return err
			}
			// Neither does one of "user add" for the same name.
			if _, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE login = ?", c.Login); err != nil {
				return err
			}
			userID, err = insertUser(ctx, tx, t, c, now)
		} else {
			err = resetUser(ctx, tx, t, c)
		}
		if err != nil {
			return err
		}
		for _, hash := range c.RecoveryHashes {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO recovery_codes (user_id, code_hash) VALUES (?, ?)", userID, hash); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("redeem setup token: %w", err)
	}
	return nil
}

// endFirstLink deletes a link for a new account that names none.
func endFirstLink(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE user_id IS NULL AND login IS NULL")
	return err
}

func insertUser(ctx context.Context, tx *sql.Tx, t SetupToken, c Credentials, now time.Time) (int64, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO users (login, password_hash, totp_secret, totp_last_step, created_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (login) DO NOTHING`,
		c.Login, c.PasswordHash, t.TOTPSecret, c.TOTPLastStep, millis(now))
	if err := requireRow(res, err, ErrLoginTaken); err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func resetUser(ctx context.Context, tx *sql.Tx, t SetupToken, c Credentials) error {
	if _, err := tx.ExecContext(ctx,
		"UPDATE users SET password_hash = ?, totp_secret = ?, totp_last_step = ? WHERE id = ?",
		c.PasswordHash, t.TOTPSecret, c.TOTPLastStep, t.UserID); err != nil {
		return err
	}
	// The handle for passkeys stays, so that a new one takes the place of the old one where the
	// owner keeps them.
	for _, table := range []string{"recovery_codes", "passkeys", "sessions"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE user_id = ?", t.UserID); err != nil {
			return err
		}
	}
	return nil
}
