package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

var (
	// ErrTooManySSHKeys means that a site has api.MaxSSHKeys keys already.
	ErrTooManySSHKeys = errors.New("the site has as many SSH keys as it can have")

	// ErrSSHKeyExists means that the site has this key already, maybe with another
	// name.
	ErrSSHKeyExists = errors.New("the site has this SSH key already")
)

// SSHKey is a key that the panel wants to let in to a site.
type SSHKey struct {
	ID int64
	api.SSHKey
	AddedAt time.Time
}

// SSHKeyList is what the panel wants the SSH keys of a site to be.
type SSHKeyList struct {
	Keys []SSHKey // the oldest first
	Applied
}

// SitesWithSSHKeys returns what the sites are called that have at least one key.
func (s *Store) SitesWithSSHKeys(ctx context.Context) (sites []ident.Domain, err error) {
	rows, err := s.db.QueryContext(ctx, "SELECT coalesce(json_extract(spec, '$.Main'), domain) AS name FROM sites WHERE id IN (SELECT site_id FROM ssh_keys) ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("sites with SSH keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("sites with SSH keys: %w", err)
		}
		site, err := ident.ParseDomain(name)
		if err != nil {
			return nil, fmt.Errorf("sites with SSH keys: %w", err)
		}
		sites = append(sites, site)
	}
	return sites, rows.Err()
}

// SSHKeys returns the SSH keys of a site, or ErrNotFound if there is no site.
func (s *Store) SSHKeys(ctx context.Context, siteID int64) (SSHKeyList, error) {
	var list SSHKeyList
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		if list.Applied, err = appliedBy(ctx, tx, sshJobColumn, siteID); err != nil {
			return err
		}
		list.Keys, err = sshKeys(ctx, tx, siteID)
		return err
	})
	if err != nil {
		return SSHKeyList{}, fmt.Errorf("SSH keys of site %d: %w", siteID, err)
	}
	return list, nil
}

// AddSSHKey stores a key of a site, without its comment, together with the job
// that applies all of them, and returns the job.
//
// version is the Applied.Version that the user saw. If the list has another one by
// now, the error is ErrSiteChanged and nothing happens. The error can also be
// ErrNotFound, ErrSiteBusy while the site is being deleted, ErrTooManySSHKeys and
// ErrSSHKeyExists.
//
// Like the methods below it does not start the job: see jobs.Queue.Wake.
func (s *Store) AddSSHKey(ctx context.Context, siteID, version int64, key api.SSHKey, title Title, actorID int64, now time.Time) (int64, error) {
	return s.changeSSHKeys(ctx, siteID, version, nil, title, actorID, now, func(tx *sql.Tx) error {
		keys, err := sshKeys(ctx, tx, siteID)
		if err != nil {
			return err
		}
		for _, present := range keys {
			if present.Key == key.Key.Bare() {
				return ErrSSHKeyExists
			}
		}
		if len(keys) >= api.MaxSSHKeys {
			return ErrTooManySSHKeys
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO ssh_keys (site_id, name, public_key, created_at) VALUES (?, ?, ?, ?)",
			siteID, key.Name, key.Key.Bare().String(), millis(now))
		return err
	})
}

// DeleteSSHKey removes a key of a site. See AddSSHKey.
func (s *Store) DeleteSSHKey(ctx context.Context, siteID, version, id int64, title Title, actorID int64, now time.Time) (int64, error) {
	var remove []string
	return s.changeSSHKeys(ctx, siteID, version, &remove, title, actorID, now, func(tx *sql.Tx) error {
		keys, err := sshKeys(ctx, tx, siteID)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if key.ID == id {
				remove = append(remove, key.Key.Fingerprint())
			}
		}
		return oneRow(tx.ExecContext(ctx, "DELETE FROM ssh_keys WHERE id = ? AND site_id = ?", id, siteID))
	})
}

// ApplySSHKeys adds a job that applies the keys as they are. remove are the api.PresentKey.ID
// of keys that only the server has and that go. See AddSSHKey.
func (s *Store) ApplySSHKeys(ctx context.Context, siteID, version int64, title Title, actorID int64, now time.Time, remove ...string) (int64, error) {
	return s.changeSSHKeys(ctx, siteID, version, &remove, title, actorID, now, func(*sql.Tx) error { return nil })
}

// changeSSHKeys changes the keys and adds the job for that. remove is read after change.
func (s *Store) changeSSHKeys(ctx context.Context, siteID, version int64, remove *[]string, title Title, actorID int64, now time.Time, change func(*sql.Tx) error) (int64, error) {
	job := newJob(api.OpSSHKeysApply, title, nil, actorID)
	applying, err := s.changeList(ctx, sshJobColumn, siteID, version, job, now, change, func(tx *sql.Tx, site Site) (any, error) {
		req := api.SSHKeysApply{Site: site.Spec.Domain, User: site.Spec.User}
		pending, err := pendingRemovals[string](ctx, tx, sshJobColumn, siteID)
		if err != nil {
			return nil, err
		}
		if remove != nil {
			pending = append(pending, *remove...)
		}
		keys, err := sshKeys(ctx, tx, siteID)
		for _, key := range keys {
			req.Keys = append(req.Keys, key.SSHKey)
		}
		// Somebody can have added a key again after its deletion has failed.
		req.Remove = slices.DeleteFunc(pending, func(id string) bool {
			return slices.ContainsFunc(keys, func(key SSHKey) bool { return key.Key.Fingerprint() == id })
		})
		return req, err
	})
	if err != nil {
		return 0, fmt.Errorf("change the SSH keys of site %d: %w", siteID, err)
	}
	return applying, nil
}

func sshKeys(ctx context.Context, tx *sql.Tx, siteID int64) ([]SSHKey, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, name, public_key, created_at FROM ssh_keys WHERE site_id = ? ORDER BY id", siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []SSHKey
	for rows.Next() {
		var key SSHKey
		var public string
		var added int64
		if err := rows.Scan(&key.ID, &key.Name, &public, &added); err != nil {
			return nil, err
		}
		if key.Key, err = ident.ParseSSHKey(public); err != nil {
			return nil, fmt.Errorf("SSH key %d: %w", key.ID, err)
		}
		key.AddedAt = fromMillis(added)
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
