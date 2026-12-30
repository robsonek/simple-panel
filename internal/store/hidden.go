package store

import (
	"context"
	"database/sql"
	"fmt"
)

// HiddenProblem is one name of a warning at one level, which somebody has hidden on the dashboard.
type HiddenProblem struct{ Key, Site, Name, Level string }

// HideProblems hides problems, also those that are hidden already.
func (s *Store) HideProblems(ctx context.Context, problems ...HiddenProblem) error {
	return s.changeHidden(ctx, "INSERT OR IGNORE INTO hidden_problems (key, site, name, level) VALUES (?, ?, ?, ?)", problems)
}

// ShowProblems ends that. It is not an error if nobody has hidden them.
func (s *Store) ShowProblems(ctx context.Context, problems ...HiddenProblem) error {
	return s.changeHidden(ctx, "DELETE FROM hidden_problems WHERE key = ? AND site = ? AND name = ? AND level = ?", problems)
}

func (s *Store) changeHidden(ctx context.Context, query string, problems []HiddenProblem) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		for _, p := range problems {
			if _, err := tx.ExecContext(ctx, query, p.Key, p.Site, p.Name, p.Level); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("change what is hidden on the dashboard: %w", err)
	}
	return nil
}

// HiddenProblems returns all of them.
func (s *Store) HiddenProblems(ctx context.Context) (map[HiddenProblem]bool, error) {
	hidden := map[HiddenProblem]bool{}
	err := s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT key, site, name, level FROM hidden_problems")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p HiddenProblem
			if err := rows.Scan(&p.Key, &p.Site, &p.Name, &p.Level); err != nil {
				return err
			}
			hidden[p] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("load what is hidden on the dashboard: %w", err)
	}
	return hidden, nil
}
