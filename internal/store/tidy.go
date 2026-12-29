package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// Every change adds a job with its whole request, and every sign-in and change an entry of
// the audit log. Without limits they would only ever grow. A log goes with its job.
const (
	day = 24 * time.Hour

	jobAge  = 180 * day
	minJobs = 200 // the newest ones stay, however old they are
	maxJobs = 10000

	auditAge = 2 * 366 * day
	// Up to maxAudit entries stay for auditAge. If there are more, the oldest go before that,
	// but none within a year.
	minAuditAge = 366 * day
	maxAudit    = 200000

	// tidyBatch is how many rows go in one transaction, which others have to wait for.
	tidyBatch = 500
	tidyEvery = day
)

// neededJobs selects the jobs that stay because something refers to them: how the last change of
// a site and of its lists went, that of the firewall, and the deletion of a database that has failed
// as long as it matters. Every column that refers to jobs has to be in here, except that of their logs.
const neededJobs = `SELECT last_job_id FROM sites
	UNION SELECT cron_job_id FROM sites WHERE cron_job_id IS NOT NULL
	UNION SELECT ssh_job_id FROM sites WHERE ssh_job_id IS NOT NULL
	UNION SELECT redis_job_id FROM sites WHERE redis_job_id IS NOT NULL
	UNION SELECT program_job_id FROM sites WHERE program_job_id IS NOT NULL
	UNION SELECT max(id) FROM jobs WHERE op = '` + api.OpFirewallApply + `' HAVING max(id) IS NOT NULL
	UNION ` + failedDeletions

// KeepTidy deletes old jobs and entries of the audit log now and then, until ctx ends, and
// keeps the reserve for a full disk.
func (s *Store) KeepTidy(ctx context.Context, log *slog.Logger) {
	for {
		jobs, entries, err := s.Tidy(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			log.Error("old jobs or entries of the audit log were not deleted", "error", err)
		}
		if jobs+entries > 0 {
			log.Info("deleted what is old", "jobs", jobs, "audit entries", entries)
		}
		for range tidyEvery / reserveEvery {
			if err := s.keepReserve(); err != nil {
				log.Error("the panel has no reserve for a full disk", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(reserveEvery):
			}
		}
	}
}

// Tidy deletes jobs that have ended and entries of the audit log that are past their limits,
// and returns how many of each.
func (s *Store) Tidy(ctx context.Context, now time.Time) (jobs, entries int64, err error) {
	// If the clock of the server is ahead, nothing must go for that reason.
	jobsNow, err := s.latest(ctx, "SELECT created_at FROM jobs ORDER BY id DESC LIMIT 1", now)
	if err != nil {
		return 0, 0, fmt.Errorf("delete old jobs: %w", err)
	}
	jobs, err = s.deleteBatches(ctx, `DELETE FROM jobs WHERE id IN (
		SELECT id FROM jobs
		WHERE status IN ('succeeded', 'failed', 'interrupted') AND id NOT IN (`+neededJobs+`)
			AND id <= (SELECT id FROM jobs ORDER BY id DESC LIMIT 1 OFFSET ?)
			AND (finished_at < ? OR id <= (SELECT id FROM jobs ORDER BY id DESC LIMIT 1 OFFSET ?))
		ORDER BY id LIMIT ?)`,
		minJobs, millis(jobsNow.Add(-jobAge)), maxJobs, tidyBatch)
	if err != nil {
		return jobs, 0, fmt.Errorf("delete old jobs: %w", err)
	}
	auditNow, err := s.latest(ctx, "SELECT at FROM audit ORDER BY id DESC LIMIT 1", now)
	if err != nil {
		return jobs, 0, fmt.Errorf("delete old entries of the audit log: %w", err)
	}
	entries, err = s.deleteBatches(ctx, `DELETE FROM audit WHERE id IN (
		SELECT id FROM audit
		WHERE at < ? AND (at < ? OR id <= (SELECT id FROM audit ORDER BY id DESC LIMIT 1 OFFSET ?))
		ORDER BY id LIMIT ?)`,
		millis(auditNow.Add(-minAuditAge)), millis(auditNow.Add(-auditAge)), maxAudit, tidyBatch)
	if err != nil {
		return jobs, entries, fmt.Errorf("delete old entries of the audit log: %w", err)
	}
	return jobs, entries, nil
}

// latest returns the time that a query finds, if that is before now, and otherwise now.
func (s *Store) latest(ctx context.Context, query string, now time.Time) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, query).Scan(&at)
	if err == sql.ErrNoRows {
		return now, nil
	}
	if last := fromMillis(at); err == nil && last.Before(now) {
		return last, nil
	}
	return now, err
}

// deleteBatches runs a statement until it deletes nothing any more.
func (s *Store) deleteBatches(ctx context.Context, statement string, args ...any) (deleted int64, err error) {
	for {
		var n int64
		err := s.write(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, statement, args...)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
		if err != nil || n == 0 {
			return deleted, err
		}
		deleted += n
	}
}
