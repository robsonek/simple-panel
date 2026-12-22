package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/rpc/rpctest"
	"github.com/robsonek/simple-panel/internal/store"
)

// syncBuffer is a log that may be read while it is written.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type fixture struct {
	*Queue
	t   *testing.T
	log *syncBuffer
}

func newQueue(t *testing.T, h rpctest.Handler) *fixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fixture{New(db, rpc.NewClient(rpctest.Start(t, h))), t, &syncBuffer{}}
	f.Queue.log = slog.New(slog.NewTextHandler(f.log, nil))
	f.pause = time.Millisecond
	return f
}

// start runs the queue until the test ends or stop is called, which waits for
// Run to return.
func (f *fixture) start() (stop func()) {
	ctx, cancel := context.WithCancel(f.t.Context())
	done := make(chan struct{})
	go func() {
		f.Run(ctx)
		close(done)
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			f.t.Error("Run does not stop")
		}
	}
	f.t.Cleanup(stop)
	return stop
}

func (f *fixture) enqueue(op string, payload any) int64 {
	f.t.Helper()
	id, err := f.Enqueue(f.t.Context(), op, payload, "Title of "+op, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) job(id int64) (store.Job, []string) {
	f.t.Helper()
	job, log, err := f.store.JobWithLog(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	var lines []string
	for _, l := range log {
		lines = append(lines, l.Text)
	}
	return job, lines
}

// wait waits for a status of a job.
func (f *fixture) wait(id int64, want store.JobStatus) store.Job {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		job, _ := f.job(id)
		if job.Status == want {
			return job
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("job %d is %s, want %s", id, job.Status, want)
		}
	}
}

func TestJobsRunOneAtATimeInOrder(t *testing.T) {
	var running atomic.Int32
	var mu sync.Mutex
	var order []string
	q := newQueue(t, func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		if running.Add(1) > 1 {
			t.Error("two jobs run at once")
		}
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		order = append(order, op+string(req))
		mu.Unlock()
		running.Add(-1)
		return struct{}{}, nil
	})
	q.enqueue("a", map[string]int{"n": 1})
	q.enqueue("b", nil)
	q.start()
	last := q.enqueue("c", []string{"x"})
	q.wait(last, store.JobSucceeded)

	// An idle queue wakes up for a new job.
	q.wait(q.enqueue("d", 4), store.JobSucceeded)
	if want := []string{`a{"n":1}`, "bnull", `c["x"]`, "d4"}; !slices.Equal(order, want) {
		t.Errorf("ran %q, want %q", order, want)
	}
}

func TestLogGrowsWhileTheJobRuns(t *testing.T) {
	step := make(chan struct{})
	q := newQueue(t, func(_ string, _ json.RawMessage, p rpc.Progress) (any, error) {
		p("one")
		<-step
		p("two")
		return nil, nil
	})
	q.start()
	id := q.enqueue("slow", nil)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		job, log := q.job(id)
		if slices.Equal(log, []string{"one"}) {
			if job.Status != store.JobRunning {
				t.Errorf("status %s, want running", job.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log %q, want the first line", log)
		}
	}
	close(step)
	q.wait(id, store.JobSucceeded)
	if _, log := q.job(id); !slices.Equal(log, []string{"one", "two"}) {
		t.Errorf("log %q", log)
	}
}

func TestAnAgentErrorBecomesTheMessage(t *testing.T) {
	q := newQueue(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == "bad" {
			return nil, rpc.Conflict("a.example is an alias of b.example")
		}
		return nil, nil
	})
	q.start()
	id := q.enqueue("bad", nil)
	job := q.wait(id, store.JobFailed)
	if job.Message != "a.example is an alias of b.example" {
		t.Errorf("message %q", job.Message)
	}
	q.wait(q.enqueue("good", nil), store.JobSucceeded)
	for _, want := range []string{fmt.Sprintf("job=%d", id), "op=bad", "conflict"} {
		if !strings.Contains(q.log.String(), want) {
			t.Errorf("log %q does not contain %q", q.log, want)
		}
	}
}

func TestATransportFailureInterruptsTheJob(t *testing.T) {
	q := newQueue(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == "dies" {
			return nil, errors.New("hang up")
		}
		return nil, nil
	})
	q.start()
	id := q.enqueue("dies", nil)
	next := q.enqueue("next", nil)
	job := q.wait(id, store.JobInterrupted)
	q.wait(next, store.JobSucceeded)
	const detail = "closed the connection"
	if strings.Contains(job.Message, detail) {
		t.Errorf("the user sees %q", job.Message)
	}
	if !strings.Contains(q.log.String(), detail) {
		t.Errorf("log %q does not contain %q", q.log, detail)
	}
}

func TestShutdownLeavesTheJobForRecover(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	q := newQueue(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == "slow" {
			started <- struct{}{}
			<-release
		}
		return nil, nil
	})
	stop := q.start()
	id := q.enqueue("slow", nil)
	next := q.enqueue("next", nil)
	<-started
	stop()
	if job, _ := q.job(id); job.Status != store.JobRunning {
		t.Errorf("after the shutdown the job is %s, want running", job.Status)
	}

	if err := q.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if job, _ := q.job(id); job.Status != store.JobInterrupted || job.FinishedAt.IsZero() {
		t.Errorf("recovered %+v, want interrupted", job)
	}
	if job, _ := q.job(next); job.Status != store.JobQueued {
		t.Errorf("the waiting job is %s, want queued", job.Status)
	}
	q.start()
	q.wait(next, store.JobSucceeded)
}

func TestEnqueueRefusesWhatIsNotJSON(t *testing.T) {
	q := newQueue(t, nil)
	if _, err := q.Enqueue(t.Context(), "op", make(chan int), "Title", 0); err == nil {
		t.Error("no error")
	}
	if jobs, err := q.store.RecentJobs(t.Context(), 1); err != nil || len(jobs) != 0 {
		t.Errorf("jobs %+v, %v", jobs, err)
	}
}
