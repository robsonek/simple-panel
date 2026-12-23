package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// ErrTooManyCronJobs means that a site has api.MaxCronJobs jobs already.
var ErrTooManyCronJobs = errors.New("the site has as many cron jobs as it can have")

// CronList is what the panel wants the cron jobs of a site to be.
type CronList struct {
	Jobs  []api.CronJob // the oldest first
	Apply *Job          // the last job that applied them, nil if there was none
}

// Version identifies the state of the list that a page shows, as Site.Version
// does that of a site. A change names the version it was made from.
func (l CronList) Version() int64 {
	if l.Apply == nil {
		return 0
	}
	return l.Apply.ID
}

// CronJobs returns the cron jobs of a site, or ErrNotFound if there is no site.
func (s *Store) CronJobs(ctx context.Context, siteID int64) (CronList, error) {
	var list CronList
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		last, err := lastCronJob(ctx, tx, siteID)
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
		list.Jobs, err = cronJobs(ctx, tx, siteID)
		return err
	})
	if err != nil {
		return CronList{}, fmt.Errorf("cron jobs of site %d: %w", siteID, err)
	}
	return list, nil
}

// AddCronJob stores a new cron job of a site, whose ID it chooses, together with
// the job that applies all of them, and returns both.
//
// version is the CronList.Version that the user saw. If the list has another one
// by now, the error is ErrSiteChanged and nothing happens. The error can also be
// ErrNotFound, ErrSiteBusy while the site is being deleted, and
// ErrTooManyCronJobs.
//
// Like the methods below it does not start the job: see jobs.Queue.Wake.
func (s *Store) AddCronJob(ctx context.Context, siteID, version int64, job api.CronJob, title string, actorID int64, now time.Time) (api.CronJob, int64, error) {
	applying, err := s.changeCron(ctx, siteID, version, title, actorID, now, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM cron_jobs WHERE site_id = ?", siteID).Scan(&n); err != nil {
			return err
		}
		if n >= api.MaxCronJobs {
			return ErrTooManyCronJobs
		}
		res, err := tx.ExecContext(ctx,
			"INSERT INTO cron_jobs (site_id, schedule, command, enabled, created_at) VALUES (?, ?, ?, ?, ?)",
			siteID, job.Schedule.String(), job.Command, job.Enabled, millis(now))
		if err != nil {
			return err
		}
		job.ID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return api.CronJob{}, 0, err
	}
	return job, applying, nil
}

// UpdateCronJob replaces the cron job of a site that has the ID of job, and
// returns the job that applies the change. See AddCronJob.
func (s *Store) UpdateCronJob(ctx context.Context, siteID, version int64, job api.CronJob, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeCron(ctx, siteID, version, title, actorID, now, func(tx *sql.Tx) error {
		return oneRow(tx.ExecContext(ctx, "UPDATE cron_jobs SET schedule = ?, command = ?, enabled = ? WHERE id = ? AND site_id = ?",
			job.Schedule.String(), job.Command, job.Enabled, job.ID, siteID))
	})
}

// DeleteCronJob removes a cron job of a site. See AddCronJob.
func (s *Store) DeleteCronJob(ctx context.Context, siteID, version, id int64, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeCron(ctx, siteID, version, title, actorID, now, func(tx *sql.Tx) error {
		return oneRow(tx.ExecContext(ctx, "DELETE FROM cron_jobs WHERE id = ? AND site_id = ?", id, siteID))
	})
}

// ApplyCron adds a job that applies the cron jobs as they are. See AddCronJob.
func (s *Store) ApplyCron(ctx context.Context, siteID, version int64, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeCron(ctx, siteID, version, title, actorID, now, func(*sql.Tx) error { return nil })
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

func (s *Store) changeCron(ctx context.Context, siteID, version int64, title string, actorID int64, now time.Time, change func(*sql.Tx) error) (int64, error) {
	var applying int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		last, err := lastCronJob(ctx, tx, siteID)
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
		if err := change(tx); err != nil {
			return err
		}
		jobs, err := cronJobs(ctx, tx, siteID)
		if err != nil {
			return err
		}
		data, err := json.Marshal(api.CronApply{Site: site.Spec.Domain, User: site.Spec.User, Jobs: jobs})
		if err != nil {
			return err
		}
		applying, err = insertJob(ctx, tx, NewJob{Op: api.OpCronApply, Title: title, Payload: data, ActorID: actorID}, now)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE sites SET cron_job_id = ? WHERE id = ?", applying, siteID)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("change the cron jobs of site %d: %w", siteID, err)
	}
	return applying, nil
}

// lastCronJob returns the ID of the last job that applied the cron jobs of a
// site, or 0.
func lastCronJob(ctx context.Context, tx *sql.Tx, siteID int64) (int64, error) {
	var id sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT cron_job_id FROM sites WHERE id = ?", siteID).Scan(&id)
	return id.Int64, notFound(err)
}

func cronJobs(ctx context.Context, tx *sql.Tx, siteID int64) ([]api.CronJob, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, schedule, command, enabled FROM cron_jobs WHERE site_id = ? ORDER BY id", siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []api.CronJob
	for rows.Next() {
		var job api.CronJob
		var schedule string
		if err := rows.Scan(&job.ID, &schedule, &job.Command, &job.Enabled); err != nil {
			return nil, err
		}
		if job.Schedule, err = ident.ParseCronExpr(schedule); err != nil {
			return nil, fmt.Errorf("cron job %d: %w", job.ID, err)
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}
