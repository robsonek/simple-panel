package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

var (
	// ErrFirewallChanged means that a change was made from an earlier version of the
	// rules than the present one.
	ErrFirewallChanged = errors.New("the firewall rules were changed meanwhile")

	// ErrTooManyFirewallRules means that there are api.MaxFirewallRules rules.
	ErrTooManyFirewallRules = errors.New("there are as many firewall rules as there can be")
)

// FirewallRules are those that the panel wants the firewall to have, by port, and how they got to the server.
type FirewallRules struct {
	Rules []api.FirewallRule
	Applied
}

// Firewall returns the rules of the panel.
func (s *Store) Firewall(ctx context.Context) (FirewallRules, error) {
	var list FirewallRules
	err := s.read(ctx, func(tx *sql.Tx) error {
		last, err := lastFirewallJob(ctx, tx)
		if err != nil {
			return err
		}
		if last != 0 {
			job, err := jobByID(ctx, tx, last)
			if err != nil {
				return err
			}
			list.Apply = &job
		}
		list.Rules, err = firewallRules(ctx, tx)
		return err
	})
	if err != nil {
		return FirewallRules{}, fmt.Errorf("firewall rules: %w", err)
	}
	return list, nil
}

// ChangePort replaces all rules for a port by others, or deletes them if there is none, together with the job that applies the whole list,
// and returns the job.
//
// version is the Applied.Version that the user saw. If the list has another one by
// now, the error is ErrFirewallChanged and nothing happens. The error can also be
// ErrTooManyFirewallRules.
//
// others are the rules of somebody else that the job deletes, see api.FirewallApply.
//
// Like ApplyFirewall it does not start the job: see jobs.Queue.Wake.
func (s *Store) ChangePort(ctx context.Context, version int64, port ident.Port, proto string, by []api.FirewallRule, others []string, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, api.FirewallApply{Others: others}, title, actorID, now, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM firewall_rules WHERE port = CAST(? AS INTEGER) AND proto = ?", port.String(), proto); err != nil {
			return err
		}
		for _, rule := range by {
			source := ""
			if rule.From != nil {
				source = rule.From.String()
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO firewall_rules (port, proto, source, note, created_at) VALUES (CAST(? AS INTEGER), ?, ?, ?, ?)",
				port.String(), proto, source, rule.Note, millis(now)); err != nil {
				return err
			}
		}
		return nil
	})
}

// ApplyFirewall adds a job that applies the rules as they are, and changes who reaches SSH if that is not nil. See ChangePort.
func (s *Store) ApplyFirewall(ctx context.Context, version int64, ssh *api.FirewallSSH, others []string, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, api.FirewallApply{SSH: ssh, Others: others}, title, actorID, now, func(*sql.Tx) error { return nil })
}

func (s *Store) changeFirewall(ctx context.Context, version int64, req api.FirewallApply, title Title, actorID int64, now time.Time, change func(*sql.Tx) error) (int64, error) {
	var applying int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		last, err := lastFirewallJob(ctx, tx)
		if err != nil {
			return err
		}
		if last != version {
			return ErrFirewallChanged
		}
		if err := change(tx); err != nil {
			return err
		}
		if req.Rules, err = firewallRules(ctx, tx); err != nil {
			return err
		}
		if len(req.Rules) > api.MaxFirewallRules {
			return ErrTooManyFirewallRules
		}
		req.Others = append([]string{}, req.Others...) // it must not be missing
		payload, err := json.Marshal(req)
		if err != nil {
			return err
		}
		applying, err = insertJob(ctx, tx, newJob(api.OpFirewallApply, title, payload, actorID), now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("change the firewall rules: %w", err)
	}
	return applying, nil
}

// lastFirewallJob returns the ID of the last job that applied the rules, or 0.
func lastFirewallJob(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM jobs WHERE op = ?", api.OpFirewallApply).Scan(&id)
	return id, err
}

func firewallRules(ctx context.Context, tx *sql.Tx) (rules []api.FirewallRule, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT port, proto, source, note FROM firewall_rules ORDER BY port, proto, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rule api.FirewallRule
		var port int
		var source string
		if err := rows.Scan(&port, &rule.Proto, &source, &rule.Note); err != nil {
			return nil, err
		}
		if rule.Port, err = ident.ParsePort(strconv.Itoa(port)); err != nil {
			return nil, fmt.Errorf("firewall rule for port %d: %w", port, err)
		}
		if source != "" {
			network, err := ident.ParseNetwork(source)
			if err != nil {
				return nil, fmt.Errorf("firewall rule for port %d: %w", port, err)
			}
			rule.From = &network
		}
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}
