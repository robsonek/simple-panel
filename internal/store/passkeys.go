package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// maxPasskeys is how many an account can have. The browser gets the IDs of all of them.
const maxPasskeys = 20

var (
	// ErrPasskeyName means that the account has a passkey with this name.
	ErrPasskeyName = errors.New("you have a passkey with this name already")

	// ErrTooManyPasskeys means that the account can have no other one.
	ErrTooManyPasskeys = fmt.Errorf("an account can have at most %d passkeys", maxPasskeys)

	// ErrPasskeyKnown means that some account has this very passkey.
	ErrPasskeyKnown = errors.New("this passkey is in the panel already")
)

// Passkey is a credential of WebAuthn with which a user signs in or confirms something.
type Passkey struct {
	ID             int64
	Name           string
	Domain         string // of the panel when it was made
	CredentialID   []byte
	PublicKey      []byte // as COSE has it
	SignCount      uint32 // 0 if it does not count
	BackupEligible bool   // it can be on several devices
	BackedUp       bool
	Transports     []string
	CreatedAt      time.Time
	LastUsedAt     time.Time // zero if it never was
}

// PasskeyUse is a signature that was found valid, see Code.
type PasskeyUse struct {
	ID        int64 // of the Passkey
	SignCount uint32
	BackedUp  bool
	At        time.Time
}

const passkeyColumns = `passkeys.id, name, domain, credential_id, public_key, sign_count, backup_eligible, backed_up,
	transports, passkeys.created_at, last_used_at`

// scan reads the passkeyColumns after first.
func (p *Passkey) scan(scan func(...any) error, first ...any) error {
	var transports string
	var created int64
	var used sql.NullInt64
	err := scan(append(first, &p.ID, &p.Name, &p.Domain, &p.CredentialID, &p.PublicKey, &p.SignCount, &p.BackupEligible, &p.BackedUp,
		&transports, &created, &used)...)
	if err != nil {
		return err
	}
	p.Transports, p.CreatedAt = strings.Fields(transports), fromMillis(created)
	if used.Valid {
		p.LastUsedAt = fromMillis(used.Int64)
	}
	return nil
}

// Passkeys returns those of an account, in the order in which they were added.
func (s *Store) Passkeys(ctx context.Context, userID int64) ([]Passkey, error) {
	var list []Passkey
	err := s.eachRow(ctx, func(rows *sql.Rows) error {
		var p Passkey
		if err := p.scan(rows.Scan); err != nil {
			return err
		}
		list = append(list, p)
		return nil
	}, "SELECT "+passkeyColumns+" FROM passkeys WHERE user_id = ? ORDER BY id", userID)
	if err != nil {
		return nil, fmt.Errorf("list passkeys: %w", err)
	}
	return list, nil
}

// PasskeyDomains returns the domains for which any account has a passkey.
func (s *Store) PasskeyDomains(ctx context.Context) ([]string, error) {
	var domains []string
	err := s.eachRow(ctx, func(rows *sql.Rows) error {
		var domain string
		if err := rows.Scan(&domain); err != nil {
			return err
		}
		domains = append(domains, domain)
		return nil
	}, "SELECT DISTINCT domain FROM passkeys ORDER BY domain")
	if err != nil {
		return nil, fmt.Errorf("list the domains of passkeys: %w", err)
	}
	return domains, nil
}

// PasskeyHandle returns what the authenticators know an account by, or nil if it never had a
// passkey. The error is ErrNotFound if there is no such account.
func (s *Store) PasskeyHandle(ctx context.Context, userID int64) ([]byte, error) {
	var handle []byte
	err := s.db.QueryRowContext(ctx, "SELECT passkey_handle FROM users WHERE id = ?", userID).Scan(&handle)
	if err != nil {
		return nil, fmt.Errorf("read the handle for passkeys: %w", notFound(err))
	}
	return handle, nil
}

// PasskeyByCredential returns a passkey with its account and the handle of that, or ErrNotFound.
func (s *Store) PasskeyByCredential(ctx context.Context, credentialID []byte) (u User, handle []byte, p Passkey, err error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+userColumns+", passkey_handle, "+passkeyColumns+`
		FROM passkeys JOIN users ON users.id = user_id WHERE credential_id = ?`, credentialID)
	if err := p.scan(row.Scan, append(u.fields(), &handle)...); err != nil {
		return User{}, nil, Passkey{}, fmt.Errorf("read passkey: %w", notFound(err))
	}
	return u, handle, p, nil
}

// AddPasskey gives an account another passkey, which was made for this handle, and in the same step
// adds the entry to the audit log: it is a way in that stays. session is the hash of the token of
// the session that asks for it. The error is ErrStale if that has ended or the account has got
// another handle meanwhile, and can be ErrPasskeyName, ErrTooManyPasskeys and ErrPasskeyKnown.
func (s *Store) AddPasskey(ctx context.Context, userID int64, session, handle []byte, p Passkey, entry AuditEntry) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET passkey_handle = ?1
			WHERE id = ?2 AND coalesce(passkey_handle, ?1) = ?1
				AND EXISTS (SELECT 1 FROM sessions WHERE token_hash = ?3 AND user_id = users.id)`, handle, userID, session)
		if err := requireRow(res, err, ErrStale); err != nil {
			return err
		}
		if err := passkeyFits(ctx, tx, userID, p.Name); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `
			INSERT INTO passkeys (user_id, name, domain, credential_id, public_key, sign_count, backup_eligible, backed_up, transports, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (credential_id) DO NOTHING`,
			userID, p.Name, p.Domain, p.CredentialID, p.PublicKey, p.SignCount, p.BackupEligible, p.BackedUp,
			strings.Join(p.Transports, " "), millis(p.CreatedAt))
		if err := requireRow(res, err, ErrPasskeyKnown); err != nil {
			return err
		}
		return appendAudit(ctx, tx, entry)
	})
	if err != nil {
		return fmt.Errorf("add passkey: %w", err)
	}
	return nil
}

// CheckNewPasskey says whether an account can have another passkey with this name. The errors are
// ErrPasskeyName and ErrTooManyPasskeys.
func (s *Store) CheckNewPasskey(ctx context.Context, userID int64, name string) error {
	err := s.read(ctx, func(tx *sql.Tx) error { return passkeyFits(ctx, tx, userID, name) })
	if err != nil {
		return fmt.Errorf("check passkey: %w", err)
	}
	return nil
}

func passkeyFits(ctx context.Context, tx *sql.Tx, userID int64, name string) error {
	var all, same int
	err := tx.QueryRowContext(ctx, "SELECT count(*), count(CASE WHEN name = ? THEN 1 END) FROM passkeys WHERE user_id = ?", name, userID).Scan(&all, &same)
	switch {
	case err != nil:
		return err
	case same > 0:
		return ErrPasskeyName
	case all >= maxPasskeys:
		return ErrTooManyPasskeys
	}
	return nil
}

// RemovePasskey removes a passkey of an account, and in the same step adds the entry to the audit
// log. The error is ErrNotFound if the account has no such passkey.
func (s *Store) RemovePasskey(ctx context.Context, userID, id int64, entry AuditEntry) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM passkeys WHERE id = ? AND user_id = ?", id, userID)
		if err := requireRow(res, err, ErrNotFound); err != nil {
			return err
		}
		return appendAudit(ctx, tx, entry)
	})
	if err != nil {
		return fmt.Errorf("remove passkey: %w", err)
	}
	return nil
}

// usePasskey records a signature. It returns ErrStale if the passkey is gone, or if one that counts
// has not counted up since the last signature.
func usePasskey(ctx context.Context, tx *sql.Tx, userID int64, use PasskeyUse) error {
	res, err := tx.ExecContext(ctx, `UPDATE passkeys SET sign_count = ?1, backed_up = ?2, last_used_at = ?3
		WHERE id = ?4 AND user_id = ?5 AND (sign_count < ?1 OR sign_count = 0 AND ?1 = 0)`,
		use.SignCount, use.BackedUp, millis(use.At), use.ID, userID)
	return requireRow(res, err, ErrStale)
}
