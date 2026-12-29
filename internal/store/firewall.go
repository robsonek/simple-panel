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

	// Closing are rules that go with the next change, because the last one was to delete them and
	// has not succeeded. While that waits or runs, there are none.
	Closing []api.FirewallRule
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
		if list.Rules, err = firewallRules(ctx, tx); err != nil || list.Apply == nil || list.Apply.Status == JobQueued || list.Apply.Status == JobRunning {
			return err
		}
		list.Closing, err = pendingClosings(ctx, tx, last, list.Rules)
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
// kept are the rules that the job must not add or rid of a limit, see api.FirewallApply.
//
// Like the methods below it does not start the job: see jobs.Queue.Wake.
func (s *Store) AddFirewallRule(ctx context.Context, version int64, rule api.FirewallRule, kept []api.FirewallRule, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, kept, title, actorID, now, func(tx *sql.Tx) ([]api.FirewallRule, error) {
		rules, err := firewallRules(ctx, tx)
		if err != nil {
			return nil, err
		}
		for _, present := range rules {
			if present.Same(rule) {
				return nil, ErrFirewallRuleExists
			}
		}
		if len(rules) >= api.MaxFirewallRules {
			return nil, ErrTooManyFirewallRules
		}
		source := ""
		if rule.From != nil {
			source = rule.From.String()
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO firewall_rules (port, proto, source, note, created_at) VALUES (CAST(? AS INTEGER), ?, ?, ?, ?)",
			rule.Port.String(), rule.Proto, source, rule.Note, millis(now))
		return nil, err
	})
}

// DeleteFirewallRule removes a rule, or returns ErrNotFound. See AddFirewallRule.
func (s *Store) DeleteFirewallRule(ctx context.Context, version, id int64, kept []api.FirewallRule, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, kept, title, actorID, now, func(tx *sql.Tx) ([]api.FirewallRule, error) {
		rules, err := firewallRules(ctx, tx)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(rules, func(rule FirewallRule) bool { return rule.ID == id })
		if i < 0 {
			return nil, ErrNotFound
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM firewall_rules WHERE id = ?", id)
		return []api.FirewallRule{rules[i].FirewallRule}, err
	})
}

// ApplyFirewall adds a job that applies the rules as they are, and deletes others that the
// panel has made if they are in remove. See AddFirewallRule.
func (s *Store) ApplyFirewall(ctx context.Context, version int64, remove, kept []api.FirewallRule, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, kept, title, actorID, now, func(*sql.Tx) ([]api.FirewallRule, error) { return remove, nil })
}

func (s *Store) changeFirewall(ctx context.Context, version int64, kept []api.FirewallRule, title string, actorID int64, now time.Time, change func(*sql.Tx) (remove []api.FirewallRule, err error)) (int64, error) {
	var applying int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		last, err := lastFirewallJob(ctx, tx)
		if err != nil {
			return err
		}
		if last != version {
			return ErrFirewallChanged
		}
		remove, err := change(tx)
		if err != nil {
			return err
		}
		rules, err := firewallRules(ctx, tx)
		if err != nil {
			return err
		}
		pending, err := pendingClosings(ctx, tx, last, rules)
		if err != nil {
			return err
		}
		req := api.FirewallApply{Remove: append([]api.FirewallRule{}, remove...), Kept: kept}
		for _, rule := range pending {
			if !slices.ContainsFunc(remove, rule.Same) {
				req.Remove = append(req.Remove, rule)
			}
		}
		for _, rule := range rules {
			req.Rules = append(req.Rules, rule.FirewallRule)
		}
		payload, err := json.Marshal(req)
		if err != nil {
			return err
		}
		applying, err = insertJob(ctx, tx, NewJob{Op: api.OpFirewallApply, Title: title, Payload: payload, ActorID: actorID}, now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("change the firewall rules: %w", err)
	}
	return applying, nil
}

// pendingClosings returns what the last job was to remove, if it has not succeeded, see
// pendingRemovals. The rules are out of the list since, but the ports can still be open.
//
// One that is among rules, the present list, is not: somebody has opened the port again since.
func pendingClosings(ctx context.Context, tx *sql.Tx, last int64, rules []FirewallRule) ([]api.FirewallRule, error) {
	if last == 0 {
		return nil, nil
	}
	job, err := jobByID(ctx, tx, last)
	if err != nil || job.Status == JobSucceeded {
		return nil, err
	}
	var req struct{ Remove []api.FirewallRule }
	if err := json.Unmarshal(job.Payload, &req); err != nil {
		return nil, fmt.Errorf("job %d: %w", last, err)
	}
	return slices.DeleteFunc(req.Remove, func(rule api.FirewallRule) bool {
		return slices.ContainsFunc(rules, func(r FirewallRule) bool { return r.Same(rule) })
	}), nil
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
