package store

import (
	"context"
	"database/sql"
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
	Jobs []api.CronJob // the oldest first
	// Going has the IDs of jobs that were to be deleted by a change that has not succeeded yet. The server may still have
	// them, and the next change deletes them, whatever it is about. Only CronJobs sets it.
	Going []int64
	Applied
}

// CronJobs returns the cron jobs of a site, or ErrNotFound if there is no site.
func (s *Store) CronJobs(ctx context.Context, siteID int64) (CronList, error) {
	var list CronList
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		if list.Applied, err = appliedBy(ctx, tx, cronJobColumn, siteID); err != nil {
			return err
		}
		if list.Going, err = pendingRemovals[int64](ctx, tx, cronJobColumn, siteID); err != nil {
			return err
		}
		list.Jobs, err = cronJobs(ctx, tx, siteID)
		return err
	})
	if err != nil {
		return CronList{}, fmt.Errorf("cron jobs of site %d: %w", siteID, err)
	}
	return list, nil
}

// AllCronJobs returns the cron jobs of all sites that have any, by the ID of the site.
func (s *Store) AllCronJobs(ctx context.Context) (map[int64]CronList, error) {
	all := map[int64]CronList{}
	err := s.read(ctx, func(tx *sql.Tx) error {
		sites, err := sitesWithCronJobs(ctx, tx)
		if err != nil {
			return err
		}
		for _, site := range sites {
			var list CronList
			if list.Applied, err = appliedBy(ctx, tx, cronJobColumn, site); err != nil {
				return err
			}
			if list.Jobs, err = cronJobs(ctx, tx, site); err != nil {
				return err
			}
			all[site] = list
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cron jobs of all sites: %w", err)
	}
	return all, nil
}

func sitesWithCronJobs(ctx context.Context, tx *sql.Tx) (sites []int64, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT site_id FROM cron_jobs")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var site int64
		if err := rows.Scan(&site); err != nil {
			return nil, err
		}
		sites = append(sites, site)
	}
	return sites, rows.Err()
}

// AddCronJob stores a new cron job of a site, whose ID it chooses, together with
// the job that applies all of them, and returns both.
//
// The ID is the time in seconds, or the next one if that was used: a new database must not
// give out numbers that jobs on the server have from an earlier one.
//
// version is the Applied.Version that the user saw. If the list has another one
// by now, the error is ErrSiteChanged and nothing happens. The error can also be
// ErrNotFound, ErrSiteBusy while the site is being deleted, and
// ErrTooManyCronJobs.
//
// Like the methods below it does not start the job: see jobs.Queue.Wake.
func (s *Store) AddCronJob(ctx context.Context, siteID, version int64, job api.CronJob, title string, actorID int64, now time.Time) (api.CronJob, int64, error) {
	applying, err := s.changeCron(ctx, siteID, version, nil, title, actorID, now, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM cron_jobs WHERE site_id = ?", siteID).Scan(&n); err != nil {
			return err
		}
		if n >= api.MaxCronJobs {
			return ErrTooManyCronJobs
		}
		id, err := nextCronID(ctx, tx, now)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			"INSERT INTO cron_jobs (id, site_id, schedule, command, enabled, overlap, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
			id, siteID, job.Schedule.String(), job.Command, job.Enabled, job.Overlap, millis(now))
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

// nextCronID returns the ID for a new cron job, see AddCronJob.
func nextCronID(ctx context.Context, tx *sql.Tx, now time.Time) (id int64, err error) {
	err = tx.QueryRowContext(ctx, "SELECT max(?, 1 + coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'cron_jobs'), 0))", now.Unix()).Scan(&id)
	return id, err
}

// UpdateCronJob replaces the cron job of a site that has the ID of job, and
// returns the job that applies the change. See AddCronJob.
func (s *Store) UpdateCronJob(ctx context.Context, siteID, version int64, job api.CronJob, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeCron(ctx, siteID, version, nil, title, actorID, now, func(tx *sql.Tx) error {
		return oneRow(tx.ExecContext(ctx, "UPDATE cron_jobs SET schedule = ?, command = ?, enabled = ?, overlap = ? WHERE id = ? AND site_id = ?",
			job.Schedule.String(), job.Command, job.Enabled, job.Overlap, job.ID, siteID))
	})
}

// DeleteCronJob removes a cron job of a site. See AddCronJob.
func (s *Store) DeleteCronJob(ctx context.Context, siteID, version, id int64, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeCron(ctx, siteID, version, []int64{id}, title, actorID, now, func(tx *sql.Tx) error {
		return oneRow(tx.ExecContext(ctx, "DELETE FROM cron_jobs WHERE id = ? AND site_id = ?", id, siteID))
	})
}

// ApplyCron adds a job that applies the cron jobs as they are. remove are IDs of jobs that
// only the server has and that go. See AddCronJob.
func (s *Store) ApplyCron(ctx context.Context, siteID, version int64, title string, actorID int64, now time.Time, remove ...int64) (int64, error) {
	return s.changeCron(ctx, siteID, version, remove, title, actorID, now, func(*sql.Tx) error { return nil })
}

func (s *Store) changeCron(ctx context.Context, siteID, version int64, remove []int64, title string, actorID int64, now time.Time, change func(*sql.Tx) error) (int64, error) {
	job := NewJob{Op: api.OpCronApply, Title: title, ActorID: actorID}
	applying, err := s.changeList(ctx, cronJobColumn, siteID, version, job, now, change, func(tx *sql.Tx, site Site) (any, error) {
		pending, err := pendingRemovals[int64](ctx, tx, cronJobColumn, siteID)
		if err != nil {
			return nil, err
		}
		jobs, err := cronJobs(ctx, tx, siteID)
		return api.CronApply{Site: site.Spec.Domain, User: site.Spec.User, Jobs: jobs, Remove: append(pending, remove...)}, err
	})
	if err != nil {
		return 0, fmt.Errorf("change the cron jobs of site %d: %w", siteID, err)
	}
	return applying, nil
}

func cronJobs(ctx context.Context, tx *sql.Tx, siteID int64) ([]api.CronJob, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, schedule, command, enabled, overlap FROM cron_jobs WHERE site_id = ? ORDER BY id", siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []api.CronJob
	for rows.Next() {
		var job api.CronJob
		var schedule string
		if err := rows.Scan(&job.ID, &schedule, &job.Command, &job.Enabled, &job.Overlap); err != nil {
			return nil, err
		}
		if job.Schedule, err = ident.ParseCronExpr(schedule); err != nil {
			return nil, fmt.Errorf("cron job %d: %w", job.ID, err)
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}
