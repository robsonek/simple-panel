package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// A site has lists, of its cron jobs, its SSH keys, its instances of Redis and its
// programs, that are changed apart from its settings and from each other. Every change goes
// to the agent with the whole list, by a job whose ID is in a column of the site.
const (
	cronJobColumn    = "cron_job_id"
	sshJobColumn     = "ssh_job_id"
	redisJobColumn   = "redis_job_id"
	programJobColumn = "program_job_id"
)

// Applied tells how a list of a site got to the server.
type Applied struct {
	Apply *Job // the last job that applied the list, nil if there was none
}

// Version identifies the state of the list that a page shows, as Site.Version
// does that of a site. A change names the version it was made from.
func (a Applied) Version() int64 {
	if a.Apply == nil {
		return 0
	}
	return a.Apply.ID
}

// appliedBy returns the last job that applied a list of a site.
func appliedBy(ctx context.Context, tx *sql.Tx, column string, siteID int64) (Applied, error) {
	last, err := lastListJob(ctx, tx, column, siteID)
	if err != nil || last == 0 {
		return Applied{}, err
	}
	job, err := jobByID(ctx, tx, last)
	return Applied{&job}, err
}

// lastListJob returns the ID of the last job that applied a list of a site, or 0.
func lastListJob(ctx context.Context, tx *sql.Tx, column string, siteID int64) (int64, error) {
	var id sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT "+column+" FROM sites WHERE id = ?", siteID).Scan(&id)
	return id.Int64, notFound(err)
}

// changeList changes a list of a site and adds the job that applies it, whose
// request is what request returns after the change. It returns the ID of the job.
func (s *Store) changeList(ctx context.Context, column string, siteID, version int64, job NewJob, now time.Time,
	change func(*sql.Tx) error, request func(*sql.Tx, Site) (any, error)) (int64, error) {
	var applying int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		last, err := lastListJob(ctx, tx, column, siteID)
		if err != nil {
			return err
		}
		if last != version {
			return ErrSiteChanged
		}
		site, err := siteBy(ctx, tx, "sites.id", siteID)
		if err != nil {
			return err
		}
		if site.Job.Op == api.OpSiteDelete && site.Status() == SiteWorking {
			return ErrSiteBusy
		}
		if site.Restored() { // the list is from before that
			return ErrSiteChanged
		}
		if err := change(tx); err != nil {
			return err
		}
		req, err := request(tx, site)
		if err != nil {
			return err
		}
		if job.Payload, err = json.Marshal(req); err != nil {
			return err
		}
		if applying, err = insertJob(ctx, tx, job, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE sites SET "+column+" = ? WHERE id = ?", applying, siteID)
		return err
	})
	return applying, err
}

// pendingRemovals returns what the last job that applied a list of a site was to remove, if it
// has not succeeded: the server may still have it, and nobody has to ask for that again. entries
// are in the field Remove of its request.
//
// The result is never nil: the agent refuses a request that does not say what goes.
func pendingRemovals[T any](ctx context.Context, tx *sql.Tx, column string, siteID int64) ([]T, error) {
	last, err := appliedBy(ctx, tx, column, siteID)
	if err != nil || last.Apply == nil || last.Apply.Status == JobSucceeded {
		return []T{}, err
	}
	var request struct{ Remove []T }
	if err := json.Unmarshal(last.Apply.Payload, &request); err != nil {
		return nil, fmt.Errorf("job %d: %w", last.Apply.ID, err)
	}
	return append([]T{}, request.Remove...), nil
}

// oneRow refuses a statement that changed nothing.
func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrNotFound, err)
	}
	return nil
}
