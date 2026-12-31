// Package jobs runs the operations of the agent in turn, see plan, and keeps their
// progress and outcome in the database.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// Queue is the job queue. Enqueue may be called concurrently; Run must be
// called once.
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
func (q *Queue) Enqueue(ctx context.Context, op string, payload any, title store.Title, actor int64) (jobID int64, err error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("enqueue %s: %w", op, err)
	}
	jobID, err = q.store.CreateTitledJob(ctx, op, title, data, actor, time.Now())
	if err != nil {
		return 0, err
	}
	q.Wake()
	return jobID, nil
}

// EnqueueOnce is Enqueue, unless the same job waits or runs. Then it returns that one, and added is false.
func (q *Queue) EnqueueOnce(ctx context.Context, op string, payload any, title store.Title, actor int64) (jobID int64, added bool, err error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, false, fmt.Errorf("enqueue %s: %w", op, err)
	}
	jobID, added, err = q.store.CreateTitledJobOnce(ctx, op, title, data, actor, time.Now())
	if err != nil {
		return 0, false, err
	}
	if added {
		q.Wake()
	}
	return jobID, added, nil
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

// maxLosses is how often in a row the agent may end within quickLoss of the start of a job that
// goes on, before the job counts as the reason. See resume.
const maxLosses = 3

// quickLoss: a job that has run for longer has not ended the agent by its start.
const quickLoss = 30 * time.Second

// ended is a job that no longer runs. agent is set if the agent has to be reachable again
// before anything else makes sense.
type ended struct {
	id    int64
	agent error
}

// Run runs jobs until ctx ends. It then returns without waiting for the agent
// and leaves the jobs it was running to Recover, at the next start.
//
// While the agent cannot be reached, the jobs wait in the queue.
func (q *Queue) Run(ctx context.Context) {
	var calls sync.WaitGroup
	defer calls.Wait() // which end with ctx
	active := map[int64]bool{}
	ends := make(chan ended)
	recovered := false
	for ctx.Err() == nil {
		var err error
		if !recovered {
			err = q.Recover(ctx)
			recovered = err == nil
		}
		if err == nil {
			err = q.startJobs(ctx, active, func(job store.Job) {
				active[job.ID] = true
				calls.Go(func() {
					end := ended{job.ID, q.run(ctx, job)}
					select {
					case ends <- end:
					case <-ctx.Done():
					}
				})
			})
		}
		var again <-chan time.Time
		if err != nil && ctx.Err() == nil {
			q.log.Error("job queue", "error", err)
			again = time.After(q.pause)
		}
		select {
		case <-ctx.Done():
		case <-again:
		case <-q.wake:
		case end := <-ends:
			delete(active, end.id)
			if end.agent != nil {
				q.untilAgent(ctx, end.agent)
			}
		}
	}
}

// startJobs starts every waiting job that can run now. active are those that it has started
// before and that have not ended.
func (q *Queue) startJobs(ctx context.Context, active map[int64]bool, start func(store.Job)) error {
	unfinished, err := q.store.UnfinishedJobs(ctx)
	if err != nil {
		return err
	}
	for _, job := range unfinished {
		if job.Status != store.JobRunning || active[job.ID] {
			continue
		}
		// Its outcome could not be stored.
		if slices.Contains(api.GoingOn, job.Op) {
			err = q.store.ResumeJob(ctx, job.ID)
		} else {
			err = q.store.FinishJob(ctx, job.ID, store.JobInterrupted, "", time.Now())
		}
		if err != nil {
			return err
		}
	}
	if unfinished, err = q.store.UnfinishedJobs(ctx); err != nil {
		return err
	}
	ready, _ := plan(unfinished)
	for _, job := range ready {
		if active[job.ID] {
			continue // it is in the queue again, and the end of its last call is on its way
		}
		if job, err = q.store.StartJob(ctx, job.ID, time.Now()); err != nil {
			return err
		}
		start(job)
	}
	return nil
}

// WaitOf says what a job waits for. ok is false if it does not wait, or only for the queue to
// look at it.
func (q *Queue) WaitOf(ctx context.Context, jobID int64) (wait Wait, ok bool, err error) {
	unfinished, err := q.store.UnfinishedJobs(ctx)
	if err != nil {
		return Wait{}, false, err
	}
	_, waits := plan(unfinished)
	wait, ok = waits[jobID]
	return wait, ok, nil
}

// run runs a job and stores its outcome. The error is not nil if the agent has to be reachable
// again first.
func (q *Queue) run(ctx context.Context, job store.Job) error {
	// One that goes on says everything again that it has said.
	known, goesOn := 0, slices.Contains(api.GoingOn, job.Op)
	if goesOn {
		_, log, err := q.store.JobWithLog(ctx, job.ID)
		if err != nil {
			q.log.Warn("the progress of a job may be there twice", "job", job.ID, "error", err)
		}
		known = len(log)
	}
	began := time.Now()
	_, err := rpc.Call[json.RawMessage, json.RawMessage](ctx, q.agent, job.Op, job.Payload, func(msg string) {
		if known > 0 {
			known--
			return
		}
		if err := q.store.AppendJobLog(ctx, job.ID, time.Now(), msg); err != nil {
			q.log.Warn("progress of a job is lost", "job", job.ID, "error", err)
		}
	})
	var reported *rpc.Error
	switch {
	case err == nil:
		q.keep(ctx, job.ID, func(ctx context.Context) error {
			return q.store.FinishJob(ctx, job.ID, store.JobSucceeded, "", time.Now())
		})
	case errors.Is(err, rpc.ErrNotConnected):
		// Nothing was sent. The job must not look interrupted if the panel is stopping.
		q.keep(ctx, job.ID, func(ctx context.Context) error { return q.store.RequeueJob(ctx, job.ID) })
		return err
	case goesOn && errors.As(err, &reported) && (reported.Code == rpc.CodeGoesOn || reported.Code == rpc.CodeNotStarted):
		q.keep(ctx, job.ID, func(ctx context.Context) error { return q.store.ResumeJob(ctx, job.ID) })
		return err
	case errors.As(err, &reported):
		q.log.Warn("job failed", "job", job.ID, "op", job.Op, "error", reported)
		message := reported.Message
		if reported.Code == rpc.CodeInvalid && strings.HasPrefix(message, "unknown field ") {
			message = "The agent, which manages the server, is still that of an earlier version and does not know all of this yet, so nothing was changed. That is so for a moment during an update of the panel. Try it again. If it stays like that, run on the server: sudo systemctl restart simple-panel-agent"
		}
		q.keep(ctx, job.ID, func(ctx context.Context) error {
			if reported.Code == rpc.CodeInForce {
				return q.store.FailJobInForce(ctx, job.ID, message, time.Now())
			}
			return q.store.FinishJob(ctx, job.ID, store.JobFailed, message, time.Now())
		})
	case ctx.Err() != nil: // see Recover
	default:
		q.log.Error("the outcome of a job is not known", "job", job.ID, "op", job.Op, "error", err)
		if goesOn {
			q.resume(ctx, job, time.Since(began) < quickLoss, err)
		} else {
			q.keep(ctx, job.ID, func(ctx context.Context) error {
				return q.store.FinishJob(ctx, job.ID, store.JobInterrupted, "", time.Now())
			})
		}
		return err
	}
	return nil //nolint:nilerr // the agent has answered, or the panel stops
}

// resume asks for a job again that goes on without the agent. If the agent has ended each time
// right after it was asked, it would do that for ever, and no other job would get its turn.
func (q *Queue) resume(ctx context.Context, job store.Job, quick bool, reason error) {
	q.keep(ctx, job.ID, func(ctx context.Context) error {
		losses, err := q.store.LoseJob(ctx, job.ID, quick)
		if err != nil {
			return err
		}
		if losses < maxLosses {
			return q.store.ResumeJob(ctx, job.ID)
		}
		return q.store.FinishJob(ctx, job.ID, store.JobInterrupted, // it can go on without the agent
			fmt.Sprintf("The agent has ended %d times in a row right after it was asked for this, so the panel does not ask again. It is not known what has become of it; look at the page Server. Why it ends is in its log: sudo journalctl -u simple-panel-agent. The last error: %v", losses, reason), time.Now())
	})
}

// keep stores what has become of a job, also if the panel is stopping. If that does not work
// even after some attempts, startJobs finds the job later.
func (q *Queue) keep(ctx context.Context, jobID int64, change func(context.Context) error) {
	pause := q.pause
	for attempt := 1; ; attempt++ {
		err := change(context.WithoutCancel(ctx))
		if err == nil {
			return
		}
		q.log.Error("what has become of a job is not stored", "job", jobID, "error", err)
		if attempt == 5 {
			return
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
		pause = min(2*pause, q.maxPause)
	}
}

// untilAgent returns once the agent accepts connections, or ctx ends. The job that needs it must
// be in the queue already, for whoever sees WaitingForAgent.
func (q *Queue) untilAgent(ctx context.Context, reason error) {
	q.waiting.Store(true)
	defer q.waiting.Store(false)
	q.log.Warn("jobs wait for the agent", "error", reason)
	for pause := q.pause; ; pause = min(2*pause, q.maxPause) {
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
		if q.agent.Ping(ctx) == nil {
			q.log.Info("the agent can be reached again")
			return
		}
	}
}
