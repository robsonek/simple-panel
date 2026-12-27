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
	// ErrPasskeyName means that the account has a passkey with this name for the same domain.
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
	CopiedAt       time.Time // when there was a sign of a copy for the last time, zero if there was none
}

// PasskeyUse is a signature that was found valid, see Code.
type PasskeyUse struct {
	ID        int64 // of the Passkey
	SignCount uint32
	BackedUp  bool
	At        time.Time
}

const passkeyColumns = `passkeys.id, name, domain, credential_id, public_key, sign_count, backup_eligible, backed_up,
	transports, passkeys.created_at, last_used_at, copied_at`

// scan reads the passkeyColumns after first.
func (p *Passkey) scan(scan func(...any) error, first ...any) error {
	var transports string
	var created int64
	var used, copied sql.NullInt64
	err := scan(append(first, &p.ID, &p.Name, &p.Domain, &p.CredentialID, &p.PublicKey, &p.SignCount, &p.BackupEligible, &p.BackedUp,
		&transports, &created, &used, &copied)...)
	if err != nil {
		return err
	}
	p.Transports, p.CreatedAt = strings.Fields(transports), fromMillis(created)
	if used.Valid {
		p.LastUsedAt = fromMillis(used.Int64)
	}
	if copied.Valid {
		p.CopiedAt = fromMillis(copied.Int64)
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

// PasskeyHandle returns what the authenticators know an account by, or nil if nobody has asked
// for a passkey yet. The error is ErrNotFound if there is no such account.
func (s *Store) PasskeyHandle(ctx context.Context, userID int64) ([]byte, error) {
	var handle []byte
	err := s.db.QueryRowContext(ctx, "SELECT passkey_handle FROM users WHERE id = ?", userID).Scan(&handle)
	if err != nil {
		return nil, fmt.Errorf("read the handle for passkeys: %w", notFound(err))
	}
	return handle, nil
}

// MakePasskeyHandle returns what the authenticators know an account by. If there is nothing yet, it
// is next from now on. An authenticator keeps one passkey for each handle, so what is left of an
// attempt that did not get to its end gives way to the next one. The error is ErrNotFound if there
// is no such account.
func (s *Store) MakePasskeyHandle(ctx context.Context, userID int64, next []byte) ([]byte, error) {
	var handle []byte
	err := s.write(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "UPDATE users SET passkey_handle = coalesce(passkey_handle, ?) WHERE id = ? RETURNING passkey_handle",
			next, userID).Scan(&handle)
	})
	if err != nil {
		return nil, fmt.Errorf("make the handle for passkeys: %w", notFound(err))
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
// the session that asks for it. The error is ErrStale if that has ended or the account has
// another handle, and can be ErrPasskeyName, ErrTooManyPasskeys and ErrPasskeyKnown.
func (s *Store) AddPasskey(ctx context.Context, userID int64, session, handle []byte, p Passkey, entry AuditEntry) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		var valid bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users JOIN sessions ON user_id = users.id
			WHERE users.id = ? AND passkey_handle = ? AND token_hash = ?)`, userID, handle, session).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return ErrStale
		}
		if err := passkeyFits(ctx, tx, userID, p.Domain, p.Name); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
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

// CheckNewPasskey says whether an account can have another passkey with this name for a domain. The
// errors are ErrPasskeyName and ErrTooManyPasskeys.
func (s *Store) CheckNewPasskey(ctx context.Context, userID int64, domain, name string) error {
	err := s.read(ctx, func(tx *sql.Tx) error { return passkeyFits(ctx, tx, userID, domain, name) })
	if err != nil {
		return fmt.Errorf("check passkey: %w", err)
	}
	return nil
}

func passkeyFits(ctx context.Context, tx *sql.Tx, userID int64, domain, name string) error {
	var all, same int
	err := tx.QueryRowContext(ctx, "SELECT count(*), count(CASE WHEN domain = ? AND name = ? THEN 1 END) FROM passkeys WHERE user_id = ?", domain, name, userID).Scan(&all, &same)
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

// RemovePasskey removes a passkey of an account, and in the same step ends the sessions that were
// opened with it and adds the entry to the audit log. The session with the hash keep goes on: that is
// the one that asks for it. The error is ErrNotFound if the account has no such passkey.
func (s *Store) RemovePasskey(ctx context.Context, userID, id int64, keep []byte, entry AuditEntry) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ? AND passkey_id = ? AND token_hash <> ?", userID, id, keep); err != nil {
			return err
		}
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

// MarkPasskeyCopied remembers that a passkey has signed without counting up. Whoever has tried it may be
// the one with the copy, so the owner has to see it as well. It is no error if the passkey is gone.
func (s *Store) MarkPasskeyCopied(ctx context.Context, id int64, at time.Time) error {
	if _, err := s.exec(ctx, "UPDATE passkeys SET copied_at = ? WHERE id = ?", millis(at), id); err != nil {
		return fmt.Errorf("mark passkey: %w", err)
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
