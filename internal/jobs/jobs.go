// Package jobs runs the operations of the agent one after another and keeps
// their progress and outcome in the database.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// Queue is the job queue. Enqueue may be called concurrently; Run must be
// called once, which makes jobs run one at a time.
type Queue struct {
	store   *store.Store
	agent   *rpc.Client
	log     *slog.Logger
	wake    chan struct{} // holds an element when there may be a new job
	waiting atomic.Bool   // for the agent

	// pause is the time before the next attempt after something other than a job
	// failed. While the agent cannot be reached it doubles, up to maxPause.
	pause, maxPause time.Duration
}

// New returns a queue that logs to the default logger.
func New(db *store.Store, agent *rpc.Client) *Queue {
	return &Queue{
		store: db, agent: agent, log: slog.Default(),
		wake: make(chan struct{}, 1), pause: time.Second, maxPause: 10 * time.Second,
	}
}

// Enqueue adds a job that will call the agent operation op with payload as its
// request. The title is for users. The actor is the ID of the user who asked
// for the job, or 0 for the panel itself.
//
// Nothing secret may go through the queue: payload, title and progress are
// stored and stay in the history. An operation that takes or returns a secret
// must call the agent directly.
func (q *Queue) Enqueue(ctx context.Context, op string, payload any, title string, actor int64) (jobID int64, err error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("enqueue %s: %w", op, err)
	}
	jobID, err = q.store.CreateJob(ctx, store.NewJob{Op: op, Title: title, Payload: data, ActorID: actor}, time.Now())
	if err != nil {
		return 0, err
	}
	q.Wake()
	return jobID, nil
}

// Wake makes the queue look for a job that was added without Enqueue, because it
// had to be stored together with something else. See store.CreateSite.
func (q *Queue) Wake() {
	select {
	case q.wake <- struct{}{}:
	default: // the queue is going to look anyway
	}
}

// Recover marks jobs that were cut off as interrupted. What the agent did for
// them is unknown, except for api.GoingOn: those are asked for again, which
// returns their outcome. It must not be called while a job runs.
func (q *Queue) Recover(ctx context.Context) error {
	n, err := q.store.InterruptRunningJobs(ctx, time.Now(), api.GoingOn...)
	if n > 0 {
		q.log.Warn("jobs were interrupted", "count", n)
	}
	return err
}

// WaitingForAgent reports whether jobs stay queued because the agent cannot be
// reached.
func (q *Queue) WaitingForAgent() bool { return q.waiting.Load() }

// Run runs jobs until ctx ends. It then returns without waiting for the agent
// and leaves the job it was running to Recover, at the next start.
//
// While the agent cannot be reached, the jobs wait in the queue.
func (q *Queue) Run(ctx context.Context) {
	for ctx.Err() == nil {
		// No job runs at this point, so one that is marked as running was cut
		// off, for example because the agent died.
		err := q.Recover(ctx)
		for err == nil {
			err = q.next(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		q.log.Error("job queue", "error", err)
		select {
		case <-time.After(q.pause):
		case <-ctx.Done():
		}
	}
}

// next runs the oldest waiting job, or waits for a new one. An error means that
// the outcome of a job is unknown or could not be stored, or that the database
// does not work.
func (q *Queue) next(ctx context.Context) error {
	job, err := q.store.ClaimJob(ctx, time.Now())
	if errors.Is(err, store.ErrNotFound) {
		select {
		case <-q.wake:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}

	// One that goes on says everything again that it has said.
	known, goesOn := 0, slices.Contains(api.GoingOn, job.Op)
	if goesOn {
		_, log, err := q.store.JobWithLog(ctx, job.ID)
		if err != nil {
			return err
		}
		known = len(log)
	}
	_, err = rpc.Call[json.RawMessage, json.RawMessage](ctx, q.agent, job.Op, job.Payload, func(msg string) {
		if known > 0 {
			known--
			return
		}
		if err := q.store.AppendJobLog(ctx, job.ID, time.Now(), msg); err != nil {
			q.log.Warn("progress of a job is lost", "job", job.ID, "error", err)
		}
	})
	if errors.Is(err, rpc.ErrNotConnected) {
		return q.waitForAgent(ctx, job.ID, err)
	}
	status, message := store.JobSucceeded, ""
	var reported *rpc.Error
	switch {
	case goesOn && errors.As(err, &reported) && (reported.Code == rpc.CodeGoesOn || reported.Code == rpc.CodeNotStarted):
		return q.resume(ctx, job.ID, reported)
	case errors.As(err, &reported):
		status, message = store.JobFailed, reported.Message
		q.log.Warn("job failed", "job", job.ID, "op", job.Op, "error", reported)
	case err != nil:
		return fmt.Errorf("job %d: %w", job.ID, err)
	}
	// The outcome is known, so it is stored even if the panel is stopping.
	return q.store.FinishJob(context.WithoutCancel(ctx), job.ID, status, message, time.Now())
}

// resume puts a job that goes on without the agent back into the queue and returns once the
// agent accepts connections, or with an error if ctx ends first.
func (q *Queue) resume(ctx context.Context, jobID int64, reason error) error {
	if err := q.store.ResumeJob(context.WithoutCancel(ctx), jobID); err != nil {
		return err
	}
	return q.untilAgent(ctx, reason)
}

// waitForAgent puts a job that was never sent back into the queue and returns
// once the agent accepts connections, or with an error if ctx ends first.
func (q *Queue) waitForAgent(ctx context.Context, jobID int64, reason error) error {
	// It must not look interrupted if the panel is stopping.
	if err := q.store.RequeueJob(context.WithoutCancel(ctx), jobID); err != nil {
		return err
	}
	return q.untilAgent(ctx, reason)
}

// untilAgent returns once the agent accepts connections. The job that needs it must be in the
// queue already, for whoever sees WaitingForAgent.
func (q *Queue) untilAgent(ctx context.Context, reason error) error {
	q.waiting.Store(true)
	defer q.waiting.Store(false)
	q.log.Warn("jobs wait for the agent", "error", reason)
	for pause := q.pause; ; pause = min(2*pause, q.maxPause) {
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		}
		if q.agent.Ping(ctx) == nil {
			q.log.Info("the agent can be reached again")
			return nil
		}
	}
}
