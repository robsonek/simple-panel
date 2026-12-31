package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// JobStatus is the state of a job. A job starts as queued and ends as
// succeeded, failed or interrupted.
type JobStatus string

const (
	JobQueued      JobStatus = "queued"
	JobRunning     JobStatus = "running"
	JobSucceeded   JobStatus = "succeeded"
	JobFailed      JobStatus = "failed"
	JobInterrupted JobStatus = "interrupted"
)

// Title is what a new job is called. An untyped string is an English title and nothing else.
type Title string

// NewTitle returns a title with its text for other languages, see NewJob.TitleText.
func NewTitle(english, text string) Title { return Title(english + "\x00" + text) }

func (t Title) split() (english, text string) {
	english, text, _ = strings.Cut(string(t), "\x00")
	return english, text
}

// newJob describes a job with this title.
func newJob(op string, title Title, payload []byte, actorID int64) NewJob {
	english, text := title.split()
	return NewJob{Op: op, Title: english, TitleText: text, Payload: payload, ActorID: actorID}
}

// NewJob describes a job to create.
type NewJob struct {
	Op        string          // the agent operation
	Title     string          // in English, as the audit log has it
	TitleText string          // the title as JSON for the pages, which write it in their language, or "" if it is only there in English
	Payload   json.RawMessage // the request of the operation; it is stored, so no secrets; nil becomes null
	ActorID   int64           // the user who asked for it, 0 for the panel itself
}

// Job is a job in the queue or in the history.
type Job struct {
	ID int64
	NewJob
	Actor      string // the login of ActorID, empty for the panel itself
	Status     JobStatus
	Message    string // for the user, set when the job ends
	CreatedAt  time.Time
	StartedAt  time.Time // zero until it starts
	FinishedAt time.Time // zero until it ends
}

// LogLine is one line of a job's progress.
type LogLine struct {
	At   time.Time
	Text string
}

// CreateTitledJob is CreateJob for an operation with its request and a title.
func (s *Store) CreateTitledJob(ctx context.Context, op string, title Title, payload []byte, actorID int64, now time.Time) (int64, error) {
	return s.CreateJob(ctx, newJob(op, title, payload, actorID), now)
}

// CreateJob adds a job to the end of the queue and returns its ID.
func (s *Store) CreateJob(ctx context.Context, j NewJob, now time.Time) (int64, error) {
	id, err := insertJob(ctx, s.db, j, now)
	if err = orFull(err, s.path); err != nil {
		return 0, fmt.Errorf("create job: %w", err)
	}
	return id, nil
}

// CreateTitledJobOnce is CreateTitledJob, unless a job with the same operation and request waits or runs. Then it returns that one.
// Both are one step, so of several at the same moment only one adds a job.
func (s *Store) CreateTitledJobOnce(ctx context.Context, op string, title Title, payload []byte, actorID int64, now time.Time) (id int64, created bool, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		id, created = 0, false
		err := tx.QueryRowContext(ctx, "SELECT id FROM jobs WHERE status IN ('queued', 'running') AND op = ? AND payload = ? ORDER BY id LIMIT 1", op, string(payload)).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		id, err = insertJob(ctx, tx, newJob(op, title, payload, actorID), now)
		created = err == nil
		return err
	})
	if err != nil {
		return 0, false, fmt.Errorf("create job: %w", err)
	}
	return id, created, nil
}

func insertJob(ctx context.Context, db interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, j NewJob, now time.Time) (int64, error) {
	payload := string(j.Payload)
	if payload == "" {
		payload = "null"
	}
	res, err := db.ExecContext(ctx,
		"INSERT INTO jobs (op, title, title_text, payload, actor_id, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		j.Op, j.Title, j.TitleText, payload, nullID(j.ActorID), millis(now))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// StartJob marks a waiting job as running and returns it.
func (s *Store) StartJob(ctx context.Context, jobID int64, now time.Time) (Job, error) {
	var job Job
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			// One that goes on has started before.
			"UPDATE jobs SET status = 'running', started_at = coalesce(started_at, ?) WHERE id = ? AND status = 'queued'", millis(now), jobID)
		if err := requireRow(res, err, ErrNotFound); err != nil {
			return err
		}
		job, err = jobByID(ctx, tx, jobID)
		return err
	})
	if err != nil {
		return Job{}, fmt.Errorf("start job %d: %w", jobID, err)
	}
	return job, nil
}

// UnfinishedJobs returns the jobs that wait or run, the oldest first.
func (s *Store) UnfinishedJobs(ctx context.Context) ([]Job, error) {
	jobs, err := s.queryJobs(ctx, selectJob+" WHERE status IN ('queued', 'running') ORDER BY jobs.id")
	if err != nil {
		return nil, fmt.Errorf("list unfinished jobs: %w", err)
	}
	return jobs, nil
}

// LoseJob counts how often in a row the agent has ended soon after it was asked for a running
// job. If it was not soon, the count begins again.
func (s *Store) LoseJob(ctx context.Context, jobID int64, soon bool) (losses int, err error) {
	err = s.db.QueryRowContext(ctx, "UPDATE jobs SET losses = CASE WHEN ? THEN losses + 1 ELSE 0 END WHERE id = ? AND status = 'running' RETURNING losses", soon, jobID).Scan(&losses)
	if err = orFull(err, s.path); err != nil {
		return 0, fmt.Errorf("count the losses of job %d: %w", jobID, notFound(err))
	}
	return losses, nil
}

// AppendJobLog adds lines to the log of a job.
func (s *Store) AppendJobLog(ctx context.Context, jobID int64, now time.Time, lines ...string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		for _, line := range lines {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO job_log (job_id, at, text) VALUES (?, ?, ?)", jobID, millis(now), line); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("append to the log of job %d: %w", jobID, err)
	}
	return nil
}

// FinishJob ends a running job. The status must be a final one. If the job has
// deleted a site, the panel forgets that site. If it has applied one, the names that
// the site gave up are available again. If one has failed that was to give a site another name, the site is called as before again.
func (s *Store) FinishJob(ctx context.Context, jobID int64, status JobStatus, message string, now time.Time) error {
	switch status {
	case JobSucceeded, JobFailed, JobInterrupted:
	default:
		return fmt.Errorf("finish job %d: %q is not a final status", jobID, status)
	}
	return s.endJob(ctx, jobID, status, message, now, status == JobFailed)
}

// FailJobInForce is FinishJob for one that has failed although the server has the name that it gives a site. The site keeps that here
// as well, and to apply the settings again does the rest.
func (s *Store) FailJobInForce(ctx context.Context, jobID int64, message string, now time.Time) error {
	return s.endJob(ctx, jobID, JobFailed, message, now, false)
}

func (s *Store) endJob(ctx context.Context, jobID int64, status JobStatus, message string, now time.Time, takeBack bool) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"UPDATE jobs SET status = ?, message = ?, finished_at = ? WHERE id = ? AND status = 'running'",
			string(status), message, millis(now), jobID)
		if err := requireRow(res, err, errors.New("it is not running")); err != nil {
			return err
		}
		if err := auditOutcome(ctx, tx, now, status, "id = ?", jobID); err != nil {
			return err
		}
		var names error
		switch {
		case status == JobSucceeded:
			names = releaseNames(ctx, tx, jobID)
		case takeBack:
			names = takeNamesBack(ctx, tx, jobID)
		}
		if names != nil {
			return names
		}
		return forgetDeletedSites(ctx, tx)
	})
	if err != nil {
		return fmt.Errorf("finish job %d: %w", jobID, err)
	}
	return nil
}

// auditOutcome records in the audit log how running jobs end. They are deleted long before
// their entries, which would then say what was asked for and not what became of it. where
// selects the jobs.
func auditOutcome(ctx context.Context, tx *sql.Tx, now time.Time, status JobStatus, where string, args ...any) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO audit (at, actor, action, target, addr, result)
		SELECT ?, coalesce((SELECT login FROM users WHERE users.id = actor_id), nullif(deleted_actor, ''), 'panel'), op, title, '', 'job ' || id || ' ' || ?
		FROM jobs WHERE `+where+" ORDER BY id", append([]any{millis(now), string(status)}, args...)...)
	return err
}

// ResumeJob puts a running job back into the queue that goes on without the panel, to ask what
// has become of it. It keeps its place, its log and the time of its start.
func (s *Store) ResumeJob(ctx context.Context, jobID int64) error {
	res, err := s.exec(ctx, "UPDATE jobs SET status = 'queued' WHERE id = ? AND status = 'running'", jobID)
	if err := requireRow(res, err, errors.New("it is not running")); err != nil {
		return fmt.Errorf("resume job %d: %w", jobID, err)
	}
	return nil
}

// RequeueJob puts a running job that has not done anything yet back into the
// queue, where it keeps its place.
func (s *Store) RequeueJob(ctx context.Context, jobID int64) error {
	res, err := s.exec(ctx,
		"UPDATE jobs SET status = 'queued', started_at = NULL WHERE id = ? AND status = 'running'", jobID)
	if err := requireRow(res, err, errors.New("it is not running")); err != nil {
		return fmt.Errorf("requeue job %d: %w", jobID, err)
	}
	return nil
}

// InterruptRunningJobs marks the jobs that were running when the panel stopped
// as interrupted, and returns how many there were. Those of the operations in goingOn are
// queued again, see ResumeJob. It also forgets the sites that a finished job has deleted,
// should FinishJob not have done so.
func (s *Store) InterruptRunningJobs(ctx context.Context, now time.Time, goingOn ...string) (int64, error) {
	list, err := json.Marshal(append([]string{}, goingOn...))
	if err != nil {
		return 0, err
	}
	var n int64
	err = s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"UPDATE jobs SET status = 'queued' WHERE status = 'running' AND op IN (SELECT value FROM json_each(?))", string(list)); err != nil {
			return err
		}
		if err := auditOutcome(ctx, tx, now, JobInterrupted, "status = 'running'"); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			"UPDATE jobs SET status = 'interrupted', finished_at = ? WHERE status = 'running'", millis(now))
		if err != nil {
			return err
		}
		if n, err = res.RowsAffected(); err != nil {
			return err
		}
		return forgetDeletedSites(ctx, tx)
	})
	if err != nil {
		return 0, fmt.Errorf("interrupt running jobs: %w", err)
	}
	return n, nil
}

// JobWithLog returns a job and its log so far, or ErrNotFound.
func (s *Store) JobWithLog(ctx context.Context, jobID int64) (Job, []LogLine, error) {
	var job Job
	var log []LogLine
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		if job, err = jobByID(ctx, tx, jobID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT at, text FROM job_log WHERE job_id = ? ORDER BY id", jobID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var at int64
			var line LogLine
			if err := rows.Scan(&at, &line.Text); err != nil {
				return err
			}
			line.At = fromMillis(at)
			log = append(log, line)
		}
		return rows.Err()
	})
	if err != nil {
		return Job{}, nil, fmt.Errorf("read job %d: %w", jobID, err)
	}
	return job, log, nil
}

// KnownJobs returns those of the IDs whose jobs are not deleted yet.
func (s *Store) KnownJobs(ctx context.Context, ids []int64) (map[int64]bool, error) {
	list, err := json.Marshal(append([]int64{}, ids...))
	if err != nil {
		return nil, err
	}
	jobs, err := s.queryJobs(ctx, selectJob+" WHERE jobs.id IN (SELECT value FROM json_each(?))", string(list))
	if err != nil {
		return nil, fmt.Errorf("look for jobs: %w", err)
	}
	known := map[int64]bool{}
	for _, job := range jobs {
		known[job.ID] = true
	}
	return known, nil
}

// PendingJobs returns the jobs of these operations that wait or run, the oldest
// first.
func (s *Store) PendingJobs(ctx context.Context, ops ...string) ([]Job, error) {
	list, err := json.Marshal(ops)
	if err != nil {
		return nil, err
	}
	jobs, err := s.queryJobs(ctx, selectJob+" WHERE status IN ('queued', 'running') AND op IN (SELECT value FROM json_each(?)) ORDER BY jobs.id", string(list))
	if err != nil {
		return nil, fmt.Errorf("list pending jobs: %w", err)
	}
	return jobs, nil
}

// LastSiteJob returns the last job of an operation whose request has the field Site with this
// domain, or ErrNotFound. That is for a site which the panel does not list.
func (s *Store) LastSiteJob(ctx context.Context, op string, domain ident.Domain) (Job, error) {
	jobs, err := s.queryJobs(ctx, selectJob+" WHERE op = ? AND json_extract(payload, '$.Site') = ? ORDER BY jobs.id DESC LIMIT 1", op, domain.String())
	if err != nil {
		return Job{}, fmt.Errorf("find the last job %s of %s: %w", op, domain, err)
	}
	if len(jobs) == 0 {
		return Job{}, ErrNotFound
	}
	return jobs[0], nil
}

// SiteJobs returns up to limit jobs that have applied the settings of a site, or are to, the newest first.
func (s *Store) SiteJobs(ctx context.Context, domain ident.Domain, limit int) ([]Job, error) {
	jobs, err := s.queryJobs(ctx, selectJob+" WHERE op = ? AND json_extract(payload, '$.Domain') = ? ORDER BY jobs.id DESC LIMIT ?", api.OpSiteApply, domain.String(), limit)
	if err != nil {
		return nil, fmt.Errorf("list the jobs of %s: %w", domain, err)
	}
	return jobs, nil
}

// SiteAppliedAfter reports whether a job that applies the settings of a site has succeeded after this time.
func (s *Store) SiteAppliedAfter(ctx context.Context, domain ident.Domain, at time.Time) (applied bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM jobs WHERE op = ? AND status = 'succeeded' AND finished_at > ? AND json_extract(payload, '$.Domain') = ?)",
		api.OpSiteApply, millis(at), domain.String()).Scan(&applied)
	if err != nil {
		return false, fmt.Errorf("find the jobs of %s that have succeeded: %w", domain, err)
	}
	return applied, nil
}

// RecentJobs returns up to limit jobs, the newest first.
func (s *Store) RecentJobs(ctx context.Context, limit int) ([]Job, error) {
	jobs, err := s.queryJobs(ctx, selectJob+" ORDER BY jobs.id DESC LIMIT ?", limit)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	return jobs, nil
}

// queryJobs returns the jobs that a query starting with selectJob finds.
func (s *Store) queryJobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func jobByID(ctx context.Context, tx *sql.Tx, id int64) (Job, error) {
	job, err := scanJob(tx.QueryRowContext(ctx, selectJob+" WHERE jobs.id = ?", id))
	return job, notFound(err)
}

const jobColumns = "jobs.id, op, title, title_text, payload, actor_id, coalesce(users.login, deleted_actor), status, message, jobs.created_at, started_at, finished_at"

// selectJob selects what scanJob reads.
const selectJob = "SELECT " + jobColumns + " FROM jobs LEFT JOIN users ON users.id = actor_id"

// scanner is a *sql.Row or *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

// scanJob reads jobColumns, and into more the columns after them.
func scanJob(row scanner, more ...any) (Job, error) {
	var job Job
	var payload string
	var actor, started, finished sql.NullInt64
	var created int64
	err := row.Scan(append([]any{&job.ID, &job.Op, &job.Title, &job.TitleText, &payload, &actor, &job.Actor,
		&job.Status, &job.Message, &created, &started, &finished}, more...)...)
	if err != nil {
		return Job{}, err
	}
	job.Payload = json.RawMessage(payload)
	job.ActorID = actor.Int64
	job.CreatedAt = fromMillis(created)
	if started.Valid {
		job.StartedAt = fromMillis(started.Int64)
	}
	if finished.Valid {
		job.FinishedAt = fromMillis(finished.Int64)
	}
	return job, nil
}
