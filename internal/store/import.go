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

// SetUpCron begins the title of the job that this package adds itself, before the name of the site.
const SetUpCron = "Set up the cron jobs of "

// ImportSite stores a site that is on the server but not in this database, for example
// because root has restored it from a backup, together with its cron jobs, SSH keys,
// instances of Redis and programs.
// Nothing has to be applied: its job, with this title, counts as done.
//
// seen is what NewestJob returned before the server was asked. If a job was added
// since, it may have deleted the site, and the error is ErrSiteChanged. It is
// *ErrDomainTaken if another site has one of the names.
//
// Cron jobs keep their numbers, unless another site has one of them. Then all of them
// get new ones, and a job is added that tells the server.
func (s *Store) ImportSite(ctx context.Context, record api.SiteRecord, seen int64, title Title, now time.Time) (Site, error) {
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
		spec, job, err := insertDone(ctx, tx, record.Spec, title, now)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO sites (domain, spec, last_job_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
			record.Spec.Domain.String(), spec, job, millis(now), millis(now))
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := importRest(ctx, tx, id, record, now); err != nil {
			return err
		}
		site, err = siteBy(ctx, tx, "sites.id", id)
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("import site %s: %w", record.Spec.Domain, err)
	}
	return site, nil
}

// ReplaceSite stores what the server has for a site that the panel lists with other settings which
// it must not apply: because the site was restored, see Site.Restored, or because it was to be
// created and was there already, see Site.New. The settings, cron jobs, SSH keys,
// instances of Redis and programs that the panel had go. As with ImportSite, nothing has to be applied.
//
// version is the Site.Version for which the server was asked. The error is ErrSiteChanged if the
// site has another one by now or is none of these, and ErrSiteBusy if its job has not ended. It is
// *ErrDomainTaken if another site has one of the names.
func (s *Store) ReplaceSite(ctx context.Context, id, version int64, record api.SiteRecord, title Title, now time.Time) (Site, error) {
	var site Site
	err := s.write(ctx, func(tx *sql.Tx) (err error) {
		if site, err = idleSite(ctx, tx, id, version); err != nil {
			return err
		}
		if !site.Restored() && !site.New() || site.Spec.Domain != record.Spec.Domain {
			return ErrSiteChanged
		}
		if err := checkNames(ctx, tx, id, record.Spec); err != nil {
			return err
		}
		spec, job, err := insertDone(ctx, tx, record.Spec, title, now)
		if err != nil {
			return err
		}
		// How the lists were applied before says nothing about those that are there now.
		if _, err := tx.ExecContext(ctx, "UPDATE sites SET spec = ?, last_job_id = ?, "+cronJobColumn+" = NULL, "+sshJobColumn+" = NULL, "+redisJobColumn+" = NULL, "+programJobColumn+" = NULL, updated_at = ? WHERE id = ?",
			spec, job, millis(now), id); err != nil {
			return err
		}
		for _, table := range []string{"site_names", "cron_jobs", "ssh_keys", "redis_instances", "programs"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE site_id = ?", id); err != nil {
				return err
			}
		}
		if err := importRest(ctx, tx, id, record, now); err != nil {
			return err
		}
		site, err = siteBy(ctx, tx, "sites.id", id)
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("take over the settings of site %s: %w", record.Spec.Domain, err)
	}
	return site, nil
}

// SiteIsCreated notes that the server has a site, with the settings that the panel has for it, whose
// creation did not come to a known end. From then on, its changes are those of a site that is there.
// How the job went stays, and so do the cron jobs, SSH keys, instances of Redis and programs here, which the
// server may not have yet. For version and the errors see ReplaceSite.
func (s *Store) SiteIsCreated(ctx context.Context, id, version int64) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		site, err := idleSite(ctx, tx, id, version)
		if err != nil {
			return err
		}
		if !site.New() {
			return ErrSiteChanged
		}
		// The job is where a site has its request from, see Site.Creating.
		payload, err := json.Marshal(api.SiteApply{SiteSpec: site.Spec, Existing: true})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE jobs SET payload = ? WHERE id = ?", string(payload), site.Job.ID)
		return err
	})
	if err != nil {
		return fmt.Errorf("note that site %d is there: %w", id, err)
	}
	return nil
}

// insertDone adds a job that counts as done, because the server has this spec already. It
// returns the spec as it is stored, and the ID of the job. That a site which was turned off does not reach its application is
// for the agent alone: here, nobody could end it, and so it is a difference that enabling the site ends, with a question.
func insertDone(ctx context.Context, tx *sql.Tx, spec api.SiteSpec, title Title, now time.Time) (stored string, job int64, err error) {
	spec.Network.NoTarget = false
	data, err := json.Marshal(spec)
	if err != nil {
		return "", 0, err
	}
	if job, err = insertJob(ctx, tx, newJob(api.OpSiteApply, title, data, 0), now); err != nil {
		return "", 0, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE jobs SET status = 'succeeded', started_at = ?, finished_at = ? WHERE id = ?", millis(now), millis(now), job)
	return string(data), job, err
}

// importRest stores the names, cron jobs, SSH keys, instances of Redis and programs of a site that has none
// of them.
func importRest(ctx context.Context, tx *sql.Tx, id int64, record api.SiteRecord, now time.Time) error {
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
	if err := importRedis(ctx, tx, id, record.Redis); err != nil {
		return err
	}
	return importPrograms(ctx, tx, id, record.Programs)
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
	applying, err := insertJob(ctx, tx, NewJob{Op: api.OpCronApply, Title: SetUpCron + record.Spec.Domain.String(), Payload: payload}, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE sites SET "+cronJobColumn+" = ? WHERE id = ?", applying, siteID)
	return err
}
