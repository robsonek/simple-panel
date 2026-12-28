package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrLastAccount means that nobody could sign in any more.
var ErrLastAccount = errors.New("this is the last account, without which nobody could use the panel")

// Account is what the list of accounts shows of a User.
type Account struct {
	Login     string
	CreatedAt time.Time
	Sessions  int
	LastSeen  time.Time // in one of the sessions, zero if there is none
	Passkeys  int
}

// Invitation is a link for a new account that nobody has used yet.
type Invitation struct {
	Login     string
	ExpiresAt time.Time
}

// Accounts returns all accounts and the pending links for new ones. Sessions that were created
// at or before startLimit, or last seen at or before seenLimit, have ended.
func (s *Store) Accounts(ctx context.Context, now, startLimit, seenLimit time.Time) ([]Account, []Invitation, error) {
	var accounts []Account
	err := s.eachRow(ctx, func(rows *sql.Rows) error {
		var a Account
		var created int64
		var seen sql.NullInt64
		if err := rows.Scan(&a.Login, &created, &a.Sessions, &seen, &a.Passkeys); err != nil {
			return err
		}
		a.CreatedAt = fromMillis(created)
		if seen.Valid {
			a.LastSeen = fromMillis(seen.Int64)
		}
		accounts = append(accounts, a)
		return nil
	}, `SELECT login, users.created_at, count(token_hash), max(last_seen_at),
			(SELECT count(*) FROM passkeys WHERE passkeys.user_id = users.id)
		FROM users LEFT JOIN sessions ON user_id = users.id AND sessions.created_at > ? AND last_seen_at > ?
		GROUP BY users.id ORDER BY login`, millis(startLimit), millis(seenLimit))
	if err != nil {
		return nil, nil, fmt.Errorf("list accounts: %w", err)
	}
	var invitations []Invitation
	err = s.eachRow(ctx, func(rows *sql.Rows) error {
		var i Invitation
		var expires int64
		if err := rows.Scan(&i.Login, &expires); err != nil {
			return err
		}
		i.ExpiresAt = fromMillis(expires)
		invitations = append(invitations, i)
		return nil
	}, "SELECT login, expires_at FROM setup_tokens WHERE login IS NOT NULL AND expires_at > ? ORDER BY login", millis(now))
	if err != nil {
		return nil, nil, fmt.Errorf("list links for accounts: %w", err)
	}
	return accounts, invitations, nil
}

func (s *Store) eachRow(ctx context.Context, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// DeleteUser deletes an account with its sessions and links, and links for a new account with
// this login. In the same step it adds the entry to the audit log. waiting are the jobs that the
// account has asked for and that have not ended: they are done nevertheless. The error is
// ErrNotFound if there is neither an account nor a link, and ErrLastAccount.
func (s *Store) DeleteUser(ctx context.Context, login string, entry AuditEntry) (existed bool, waiting int, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE login = ?", login)
		if err != nil {
			return err
		}
		links, err := res.RowsAffected()
		if err != nil {
			return err
		}
		var id int64
		err = tx.QueryRowContext(ctx, "SELECT id, login FROM users WHERE login = ?", login).Scan(&id, &entry.Target)
		switch {
		case errors.Is(err, sql.ErrNoRows) && links == 0:
			return ErrNotFound
		case errors.Is(err, sql.ErrNoRows):
			return appendAudit(ctx, tx, entry)
		case err != nil:
			return err
		}
		existed = true
		var others bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE id <> ?)", id).Scan(&others); err != nil {
			return err
		}
		if !others {
			return ErrLastAccount
		}
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE actor_id = ? AND status IN (?, ?)", id, JobQueued, JobRunning).Scan(&waiting); err != nil {
			return err
		}
		for _, statement := range []string{
			"UPDATE jobs SET deleted_actor = (SELECT login FROM users WHERE id = actor_id) WHERE actor_id = ?",
			"DELETE FROM users WHERE id = ?", // and what refers to it
		} {
			if _, err := tx.ExecContext(ctx, statement, id); err != nil {
				return err
			}
		}
		return appendAudit(ctx, tx, entry)
	})
	if err != nil {
		return existed, 0, fmt.Errorf("delete account: %w", err)
	}
	return existed, waiting, nil
}
