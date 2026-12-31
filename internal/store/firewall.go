package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

var (
	// ErrFirewallChanged means that a change was made from an earlier version of the
	// rules than the present one.
	ErrFirewallChanged = errors.New("the firewall rules were changed meanwhile")

	// ErrFirewallRuleExists means that there is a rule for the same connections.
	ErrFirewallRuleExists = errors.New("there is such a firewall rule already")

	// ErrTooManyFirewallRules means that there are api.MaxFirewallRules rules.
	ErrTooManyFirewallRules = errors.New("there are as many firewall rules as there can be")
)

// FirewallRule is a rule that the panel wants the firewall to have.
type FirewallRule struct {
	ID int64
	api.FirewallRule
	AddedAt time.Time
}

// FirewallRules are all of them, the oldest first, and how they got to the server.
type FirewallRules struct {
	Rules []FirewallRule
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

// AddFirewallRule stores a rule together with the job that applies all of them, and
// returns the job.
//
// version is the Applied.Version that the user saw. If the list has another one by
// now, the error is ErrFirewallChanged and nothing happens. The error can also be
// ErrFirewallRuleExists and ErrTooManyFirewallRules.
//
// others are the rules of somebody else that the job deletes, see api.FirewallApply.
//
// Like the methods below it does not start the job: see jobs.Queue.Wake.
func (s *Store) AddFirewallRule(ctx context.Context, version int64, rule api.FirewallRule, others []string, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, others, title, actorID, now, func(tx *sql.Tx) error {
		rules, err := firewallRules(ctx, tx)
		if err != nil {
			return err
		}
		for _, present := range rules {
			if present.Same(rule) {
				return ErrFirewallRuleExists
			}
		}
		if len(rules) >= api.MaxFirewallRules {
			return ErrTooManyFirewallRules
		}
		source := ""
		if rule.From != nil {
			source = rule.From.String()
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO firewall_rules (port, proto, source, note, created_at) VALUES (CAST(? AS INTEGER), ?, ?, ?, ?)",
			rule.Port.String(), rule.Proto, source, rule.Note, millis(now))
		return err
	})
}

// DeleteFirewallRule removes a rule, or returns ErrNotFound. See AddFirewallRule.
func (s *Store) DeleteFirewallRule(ctx context.Context, version, id int64, others []string, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, others, title, actorID, now, func(tx *sql.Tx) error {
		rules, err := firewallRules(ctx, tx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rules, func(rule FirewallRule) bool { return rule.ID == id })
		if i < 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM firewall_rules WHERE id = ?", id)
		return err
	})
}

// ApplyFirewall adds a job that applies the rules as they are. See AddFirewallRule.
func (s *Store) ApplyFirewall(ctx context.Context, version int64, others []string, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, others, title, actorID, now, func(*sql.Tx) error { return nil })
}

func (s *Store) changeFirewall(ctx context.Context, version int64, others []string, title Title, actorID int64, now time.Time, change func(*sql.Tx) error) (int64, error) {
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
		rules, err := firewallRules(ctx, tx)
		if err != nil {
			return err
		}
		req := api.FirewallApply{Others: append([]string{}, others...)} // it must not be missing
		for _, rule := range rules {
			req.Rules = append(req.Rules, rule.FirewallRule)
		}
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

func firewallRules(ctx context.Context, tx *sql.Tx) ([]FirewallRule, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, port, proto, source, note, created_at FROM firewall_rules ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []FirewallRule
	for rows.Next() {
		var rule FirewallRule
		var port int
		var source string
		var added int64
		if err := rows.Scan(&rule.ID, &port, &rule.Proto, &source, &rule.Note, &added); err != nil {
			return nil, err
		}
		if rule.Port, err = ident.ParsePort(strconv.Itoa(port)); err != nil {
			return nil, fmt.Errorf("firewall rule %d: %w", rule.ID, err)
		}
		if source != "" {
			network, err := ident.ParseNetwork(source)
			if err != nil {
				return nil, fmt.Errorf("firewall rule %d: %w", rule.ID, err)
			}
			rule.From = &network
		}
		rule.AddedAt = fromMillis(added)
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}
