package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// NewestJob returns the ID of the job that was added last, or 0.
func (s *Store) NewestJob(ctx context.Context) (int64, error) {
	id, err := newestJob(ctx, s.db)
	if err != nil {
		return 0, fmt.Errorf("find the newest job: %w", err)
	}
	return id, nil
}

func newestJob(ctx context.Context, db queryer) (id int64, err error) {
	err = db.QueryRowContext(ctx, "SELECT coalesce(max(id), 0) FROM jobs").Scan(&id)
	return id, err
}

// ImportSite stores a site that is on the server but not in this database, for example
// because root has restored it from a backup, together with its cron jobs and SSH keys.
// Nothing has to be applied: its job, with this title, counts as done.
//
// seen is what NewestJob returned before the server was asked. If a job was added
// since, it may have deleted the site, and the error is ErrSiteChanged. It is
// *ErrDomainTaken if another site has one of the names.
//
// Cron jobs keep their numbers, unless another site has one of them. Then all of them
// get new ones, and a job is added that tells the server.
func (s *Store) ImportSite(ctx context.Context, record api.SiteRecord, seen int64, title string, now time.Time) (Site, error) {
	var site Site
	err := s.write(ctx, func(tx *sql.Tx) error {
		if newest, err := newestJob(ctx, tx); err != nil {
			return err
		} else if newest != seen {
			return ErrSiteChanged
		}
		if err := checkNames(ctx, tx, 0, record.Spec); err != nil {
			return err
		}
		data, err := json.Marshal(record.Spec)
		if err != nil {
			return err
		}
		job, err := insertJob(ctx, tx, NewJob{Op: api.OpSiteApply, Title: title, Payload: data}, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE jobs SET status = 'succeeded', started_at = ?, finished_at = ? WHERE id = ?", millis(now), millis(now), job); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO sites (domain, spec, last_job_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
			record.Spec.Domain.String(), string(data), job, millis(now), millis(now))
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := insertNames(ctx, tx, id, record.Spec); err != nil {
			return err
		}
		if err := importCronJobs(ctx, tx, id, record, now); err != nil {
			return err
		}
		for _, key := range record.SSHKeys {
			if _, err := tx.ExecContext(ctx, "INSERT INTO ssh_keys (site_id, name, public_key, created_at) VALUES (?, ?, ?, ?)",
				id, key.Name, key.Key.Bare().String(), millis(now)); err != nil {
				return err
			}
		}
		site, err = siteBy(ctx, tx, "sites.id", id)
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("import site %s: %w", record.Spec.Domain, err)
	}
	return site, nil
}

func importCronJobs(ctx context.Context, tx *sql.Tx, siteID int64, record api.SiteRecord, now time.Time) error {
	renumber := false
	for _, job := range record.CronJobs {
		var taken bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM cron_jobs WHERE id = ?)", job.ID).Scan(&taken); err != nil {
			return err
		}
		renumber = renumber || taken
	}
	remove := []int64{}
	for _, job := range record.CronJobs {
		if renumber {
			remove = append(remove, job.ID)
			var err error
			if job.ID, err = nextCronID(ctx, tx, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO cron_jobs (id, site_id, schedule, command, enabled, overlap, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
			job.ID, siteID, job.Schedule.String(), job.Command, job.Enabled, job.Overlap, millis(now)); err != nil {
			return err
		}
	}
	if !renumber {
		return nil
	}
	jobs, err := cronJobs(ctx, tx, siteID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(api.CronApply{Site: record.Spec.Domain, User: record.Spec.User, Jobs: jobs, Remove: remove})
	if err != nil {
		return err
	}
	applying, err := insertJob(ctx, tx, NewJob{Op: api.OpCronApply, Title: "Set up the cron jobs of " + record.Spec.Domain.String(), Payload: payload}, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE sites SET "+cronJobColumn+" = ? WHERE id = ?", applying, siteID)
	return err
}
