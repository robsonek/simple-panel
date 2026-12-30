package store

import (
	"context"
	"database/sql"
	"fmt"
)

// HiddenProblem is one name of a warning that somebody has hidden on the dashboard.
type HiddenProblem struct{ Key, Site, Name string }

// HideProblems hides problems at a level: "danger" also hides them once they are a warning, and not the other way round.
func (s *Store) HideProblems(ctx context.Context, level string, problems ...HiddenProblem) error {
	return s.changeHidden(ctx, problems, "INSERT INTO hidden_problems (key, site, name, level) VALUES (?1, ?2, ?3, ?4) ON CONFLICT DO UPDATE SET level = excluded.level", level)
}

// ShowProblems ends that. It is not an error if nobody has hidden them.
func (s *Store) ShowProblems(ctx context.Context, problems ...HiddenProblem) error {
	return s.changeHidden(ctx, problems, "DELETE FROM hidden_problems WHERE key = ?1 AND site = ?2 AND name = ?3")
}

func (s *Store) changeHidden(ctx context.Context, problems []HiddenProblem, query string, level ...any) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		for _, p := range problems {
			if _, err := tx.ExecContext(ctx, query, append([]any{p.Key, p.Site, p.Name}, level...)...); err != nil {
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

// HiddenProblems returns the level at which each is hidden.
func (s *Store) HiddenProblems(ctx context.Context) (map[HiddenProblem]string, error) {
	hidden := map[HiddenProblem]string{}
	err := s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT key, site, name, level FROM hidden_problems")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p HiddenProblem
			var level string
			if err := rows.Scan(&p.Key, &p.Site, &p.Name, &level); err != nil {
				return err
			}
			hidden[p] = level
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("load what is hidden on the dashboard: %w", err)
	}
	return hidden, nil
}
