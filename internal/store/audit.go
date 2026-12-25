package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"
)

// AuditEntry records who did what, to what, from where and with what result.
// It must not contain secrets.
type AuditEntry struct {
	ID     int64 // assigned by AppendAudit
	At     time.Time
	Actor  string // a login, or for example "root" for a command on the server
	Action string
	Target string
	Addr   string
	Result string
}

// AppendAudit adds an entry to the audit log. Nothing edits one, and it stays for a year at
// least, see Tidy.
func (s *Store) AppendAudit(ctx context.Context, e AuditEntry) error {
	return orFull(appendAudit(ctx, s.db, e), s.path)
}

func appendAudit(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, e AuditEntry) error {
	_, err := db.ExecContext(ctx,
		"INSERT INTO audit (at, actor, action, target, addr, result) VALUES (?, ?, ?, ?, ?, ?)",
		millis(e.At), e.Actor, e.Action, e.Target, e.Addr, e.Result)
	if err != nil {
		return fmt.Errorf("append to the audit log: %w", err)
	}
	return nil
}

// SearchAudit is ListAudit for the entries that have every word of text somewhere, whatever its
// case.
func (s *Store) SearchAudit(ctx context.Context, text string, before int64, limit int) ([]AuditEntry, error) {
	if before == 0 {
		before = math.MaxInt64
	}
	where, args := "id < ?", []any{before}
	for word := range strings.FieldsSeq(text) {
		where += ` AND actor || ' ' || action || ' ' || target || ' ' || addr || ' ' || result LIKE ? ESCAPE '\'`
		args = append(args, "%"+likeSigns.Replace(word)+"%")
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, at, actor, action, target, addr, result FROM audit WHERE "+where+" ORDER BY id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list the audit log: %w", err)
	}
	defer rows.Close()
	var entries []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.Actor, &e.Action, &e.Target, &e.Addr, &e.Result); err != nil {
			return nil, fmt.Errorf("list the audit log: %w", err)
		}
		e.At = fromMillis(at)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the audit log: %w", err)
	}
	return entries, nil
}

var likeSigns = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

// ListAudit returns up to limit entries, the newest first. For the next page,
// pass the ID of the last entry as before; 0 starts at the newest.
func (s *Store) ListAudit(ctx context.Context, before int64, limit int) ([]AuditEntry, error) {
	return s.SearchAudit(ctx, "", before, limit)
}
