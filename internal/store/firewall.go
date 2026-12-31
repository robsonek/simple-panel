package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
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

// FirewallPort is who reaches a port of the list.
type FirewallPort struct {
	Port  ident.Port
	Proto string
	From  []netip.Prefix // in their shortest form, or everybody if there is none
	Note  string
}

// Name returns, for example, "3000/tcp".
func (p FirewallPort) Name() string { return p.Port.String() + "/" + p.Proto }

// Rules returns one for each address, as the firewall has them.
func (p FirewallPort) Rules() (rules []api.FirewallRule) {
	if len(p.From) == 0 {
		return []api.FirewallRule{{Port: p.Port, Proto: p.Proto, Note: p.Note}}
	}
	for _, network := range p.From {
		rules = append(rules, api.FirewallRule{Port: p.Port, Proto: p.Proto, From: &network, Note: p.Note})
	}
	return rules
}

// FirewallPorts are those that the panel wants to be open, each once, and how they got to the server.
type FirewallPorts struct {
	Ports []FirewallPort
	Applied
}

// Rules returns those of all ports.
func (l FirewallPorts) Rules() (rules []api.FirewallRule) {
	for _, port := range l.Ports {
		rules = append(rules, port.Rules()...)
	}
	return rules
}

// Firewall returns the ports of the panel.
func (s *Store) Firewall(ctx context.Context) (FirewallPorts, error) {
	var list FirewallPorts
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
		list.Ports, err = firewallPorts(ctx, tx)
		return err
	})
	if err != nil {
		return FirewallPorts{}, fmt.Errorf("firewall rules: %w", err)
	}
	return list, nil
}

// ChangePort opens a port, or changes who reaches it, together with the job that applies the whole list, and returns the job.
//
// version is the Applied.Version that the user saw. If the list has another one by
// now, the error is ErrFirewallChanged and nothing happens. The error can also be
// ErrTooManyFirewallRules.
//
// others are the rules of somebody else that the job deletes, see api.FirewallApply.
//
// Like ApplyFirewall it does not start the job: see jobs.Queue.Wake.
func (s *Store) ChangePort(ctx context.Context, version int64, port FirewallPort, others []string, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, api.FirewallApply{Others: others}, title, actorID, now, func(tx *sql.Tx) error {
		if err := api.CheckFirewallNetworks(port.From); err != nil {
			return err
		}
		sources, err := json.Marshal(append([]netip.Prefix{}, port.From...))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO firewall_ports (port, proto, sources, note, created_at) VALUES (CAST(? AS INTEGER), ?, ?, ?, ?) ON CONFLICT DO UPDATE SET sources = excluded.sources, note = excluded.note",
			port.Port.String(), port.Proto, string(sources), port.Note, millis(now))
		return err
	})
}

// ClosePort takes a port out of the list. See ChangePort.
func (s *Store) ClosePort(ctx context.Context, version int64, port FirewallPort, others []string, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeFirewall(ctx, version, api.FirewallApply{Others: others}, title, actorID, now, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM firewall_ports WHERE port = CAST(? AS INTEGER) AND proto = ?", port.Port.String(), port.Proto)
		return err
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
		ports, err := firewallPorts(ctx, tx)
		if err != nil {
			return err
		}
		req.Rules = FirewallPorts{Ports: ports}.Rules()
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

func firewallPorts(ctx context.Context, tx *sql.Tx) (ports []FirewallPort, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT port, proto, sources, note FROM firewall_ports ORDER BY port, proto")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var port FirewallPort
		var number int
		var sources string
		if err := rows.Scan(&number, &port.Proto, &sources, &port.Note); err != nil {
			return nil, err
		}
		port.Port, err = ident.ParsePort(strconv.Itoa(number))
		if err == nil {
			err = json.Unmarshal([]byte(sources), &port.From)
		}
		if err == nil {
			err = api.CheckFirewallNetworks(port.From)
		}
		if err != nil {
			return nil, fmt.Errorf("port %d of the firewall: %w", number, err)
		}
		ports = append(ports, port)
	}
	return ports, rows.Err()
}
