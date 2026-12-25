package store

import (
	"context"
	"database/sql"
	"fmt"
)

// HideAdvice remembers that somebody does not want to see the advice about key as long as it is in
// this state.
func (s *Store) HideAdvice(ctx context.Context, key, state string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO hidden_advice (key, state) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET state = excluded.state", key, state)
		return err
	})
	if err != nil {
		return fmt.Errorf("hide the advice about %s: %w", key, err)
	}
	return nil
}

// ShowAdvice ends that. It is not an error if nobody has hidden it.
func (s *Store) ShowAdvice(ctx context.Context, key string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM hidden_advice WHERE key = ?", key)
		return err
	})
	if err != nil {
		return fmt.Errorf("show the advice about %s: %w", key, err)
	}
	return nil
}

// HiddenAdvice returns the states in which advice is hidden, by what it is about.
func (s *Store) HiddenAdvice(ctx context.Context) (map[string]string, error) {
	hidden := map[string]string{}
	err := s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT key, state FROM hidden_advice")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key, state string
			if err := rows.Scan(&key, &state); err != nil {
				return err
			}
			hidden[key] = state
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("load the hidden advice: %w", err)
	}
	return hidden, nil
}
