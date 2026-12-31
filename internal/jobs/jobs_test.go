package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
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
	return newQueueAt(t, rpctest.Start(t, h))
}

// newQueueAt returns a queue whose agent is, or will be, at socket.
func newQueueAt(t *testing.T, socket string) *fixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fixture{New(db, rpc.NewClient(socket)), t, &syncBuffer{}}
	f.Queue.log = slog.New(slog.NewTextHandler(f.log, nil))
	f.pause, f.maxPause = time.Millisecond, 4*time.Millisecond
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
	id, err := f.Enqueue(f.t.Context(), op, payload, store.Title("Title of "+op), 0)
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

// What the agent says is in force stays the wish of the panel. Without that, a site is called as before again.
func TestAJobThatHasFailedWithItsNameInForce(t *testing.T) {
	answer := error(nil)
	q := newQueue(t, func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, answer })
	q.start()
	domain := func(name string) ident.Domain {
		d, err := ident.ParseDomain(name)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	first := domain("old.example")
	site, err := q.store.CreateSite(t.Context(), api.SiteSpec{Domain: first, User: ident.DeriveSiteUser(first), Kind: api.KindStatic, Enabled: true}, "Create", 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	q.Wake()
	q.wait(site.Job.ID, store.JobSucceeded)
	for _, inForce := range []bool{false, true} {
		const name = "new.example"
		answer = &rpc.Error{Code: map[bool]string{true: rpc.CodeInForce, false: rpc.CodeConflict}[inForce], Message: "apply it again"}
		before := site.Spec.Name().String()
		if site, err = q.store.UpdateSite(t.Context(), site.ID, site.Job.ID, func(spec *api.SiteSpec) { spec.Main = domain(name) }, "Name", 0, time.Now()); err != nil {
			t.Fatal(err)
		}
		q.Wake()
		if job := q.wait(site.Job.ID, store.JobFailed); job.Message != "apply it again" {
			t.Errorf("message %q", job.Message)
		}
		if site, err = q.store.SiteByID(t.Context(), site.ID); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]string{true: name, false: before}[inForce]; site.Spec.Name().String() != want {
			t.Errorf("in force: %v, called %s, want %s", inForce, site.Spec.Name(), want)
		}
	}
}

// During an update, a newer panel can ask an agent from before for something that it has never heard of.
func TestAnOlderAgentIsNamed(t *testing.T) {
	answer := rpc.Invalid(`unknown field "Network"`)
	q := newQueue(t, func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, answer })
	q.start()
	if job := q.wait(q.enqueue(api.OpSiteApply, nil), store.JobFailed); !strings.Contains(job.Message, "still that of an earlier version") || strings.Contains(job.Message, "unknown field") {
		t.Errorf("message %q", job.Message)
	}
	answer = rpc.Conflict("unknown field in the configuration of nginx") // which is something else
	if job := q.wait(q.enqueue(api.OpSiteApply, nil), store.JobFailed); job.Message != answer.Message {
		t.Errorf("message %q", job.Message)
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

// A site and its job are written in one transaction, so not with Enqueue.
func TestWakeStartsAJobFromTheStore(t *testing.T) {
	q := newQueue(t, func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, nil })
	q.start()
	q.wait(q.enqueue("first", nil), store.JobSucceeded) // now it sleeps
	id, err := q.store.CreateJob(t.Context(), store.NewJob{Op: "second"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	q.Wake()
	q.wait(id, store.JobSucceeded)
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

// agentSocket returns where an agent can be started and stopped.
func agentSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sp-jobs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

func startAgent(t *testing.T, socket string, h rpctest.Handler) (stop func()) {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	go rpctest.Serve(ln, h)
	t.Cleanup(func() { ln.Close() })
	return func() { ln.Close() }
}

// waitForWaiting waits until the queue has noticed that there is no agent.
func (f *fixture) waitForWaiting() {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !f.WaitingForAgent(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatal("the queue does not wait for the agent")
		}
	}
}

func TestJobsWaitForAnAgentThatComesUpLate(t *testing.T) {
	socket := agentSocket(t)
	q := newQueueAt(t, socket)
	var ids []int64
	for _, op := range []string{"a", "b", "c", "d"} {
		ids = append(ids, q.enqueue(op, nil))
	}
	q.start()
	q.waitForWaiting()
	time.Sleep(50 * time.Millisecond) // for many attempts
	for _, id := range ids {
		if job, log := q.job(id); job.Status != store.JobQueued || !job.StartedAt.IsZero() || len(log) != 0 {
			t.Errorf("without an agent: job %+v with the log %q", job, log)
		}
	}
	if n := strings.Count(q.log.String(), "\n"); n != 1 {
		t.Errorf("%d log lines while waiting, want 1:\n%s", n, q.log)
	}

	var mu sync.Mutex
	var order []string
	startAgent(t, socket, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if q.WaitingForAgent() {
			t.Error("still waiting while a job runs")
		}
		mu.Lock()
		defer mu.Unlock()
		order = append(order, op)
		return nil, nil
	})
	for _, id := range ids {
		q.wait(id, store.JobSucceeded)
	}
	if want := []string{"a", "b", "c", "d"}; !slices.Equal(order, want) {
		t.Errorf("ran %q, want %q", order, want)
	}
}

func TestAnAgentRestartBetweenJobsLosesNothing(t *testing.T) {
	socket := agentSocket(t)
	ok := func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, nil }
	q := newQueueAt(t, socket)
	stopAgent := startAgent(t, socket, ok)
	q.start()
	q.wait(q.enqueue("before", nil), store.JobSucceeded)
	stopAgent()
	during := q.enqueue("during", nil)
	q.waitForWaiting()
	startAgent(t, socket, ok)
	q.wait(during, store.JobSucceeded)
	q.wait(q.enqueue("after", nil), store.JobSucceeded)
}

// The packages of an update restart the agent and the panel, and a restart of the server ends
// both. The job must end with the truth and not as "interrupted".
func TestAJobThatGoesOnEndsWithItsOutcome(t *testing.T) {
	// What an agent answers before and after it was restarted.
	for name, first := range map[string]error{
		"the agent says that it stops":   &rpc.Error{Code: rpc.CodeGoesOn, Message: "the agent stops"},
		"the agent was about to stop":    &rpc.Error{Code: rpc.CodeNotStarted, Message: "the agent is shutting down"},
		"the connection ends without it": errors.New("hang up"),
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			q := newQueue(t, func(op string, _ json.RawMessage, p rpc.Progress) (any, error) {
				if op != api.OpUpdatesInstall {
					return nil, nil
				}
				p("one")
				if calls.Add(1) == 1 {
					return nil, first
				}
				p("two")
				return nil, rpc.Failed("nginx is not installed", nil)
			})
			q.start()
			id := q.enqueue(api.OpUpdatesInstall, nil)
			next := q.enqueue("next", nil)
			job := q.wait(id, store.JobFailed)
			if _, log := q.job(id); !slices.Equal(log, []string{"one", "two"}) || !strings.Contains(job.Message, "nginx is not installed") {
				t.Errorf("%+v, log %q", job, log)
			}
			q.wait(next, store.JobSucceeded)
		})
	}
}

// The other jobs are not asked for again: nobody knows how far they have got.
func TestOnlySomeJobsGoOn(t *testing.T) {
	var calls atomic.Int32
	q := newQueue(t, func(string, json.RawMessage, rpc.Progress) (any, error) {
		calls.Add(1)
		return nil, &rpc.Error{Code: rpc.CodeNotStarted, Message: "the agent is shutting down"}
	})
	q.start()
	q.wait(q.enqueue(api.OpSiteDelete, nil), store.JobFailed)
	if n := calls.Load(); n != 1 {
		t.Errorf("asked %d times", n)
	}
}

func TestThePanelStopsWhileAJobGoesOn(t *testing.T) {
	asked := make(chan struct{}, 2)
	release := make(chan struct{})
	q := newQueue(t, func(_ string, _ json.RawMessage, p rpc.Progress) (any, error) {
		p("one")
		asked <- struct{}{}
		<-release
		return nil, nil
	})
	stop := q.start()
	id := q.enqueue(api.OpServerReboot, nil)
	<-asked
	stop()
	if err := q.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if job, _ := q.job(id); job.Status != store.JobQueued || job.StartedAt.IsZero() {
		t.Errorf("recovered %+v, want queued", job)
	}
	q.start()
	<-asked
	close(release)
	q.wait(id, store.JobSucceeded)
	if _, log := q.job(id); !slices.Equal(log, []string{"one"}) {
		t.Errorf("log %q", log)
	}
}

func TestShutdownWhileWaitingForTheAgent(t *testing.T) {
	q := newQueueAt(t, agentSocket(t))
	q.pause, q.maxPause = time.Hour, time.Hour
	id := q.enqueue("a", nil)
	stop := q.start()
	q.waitForWaiting()
	start := time.Now()
	stop()
	if d := time.Since(start); d > time.Second {
		t.Errorf("stopping took %v", d)
	}
	if err := q.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if job, _ := q.job(id); job.Status != store.JobQueued {
		t.Errorf("the job is %s, want queued", job.Status)
	}
}

// The attempts are 1, 3, 7, 15, 25 and 35 seconds after the first failure.
func TestPausesGrow(t *testing.T) {
	socket := agentSocket(t)
	synctest.Test(t, func(t *testing.T) {
		q := newQueueAt(t, socket)
		production := New(nil, nil)
		q.pause, q.maxPause = production.pause, production.maxPause
		q.enqueue("a", nil)
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var reached time.Duration
		q.Queue.log = slog.New(slog.NewTextHandler(writerFunc(func(line []byte) (int, error) {
			if strings.Contains(string(line), "reached again") {
				reached = time.Since(start)
				cancel()
			}
			return len(line), nil
		}), nil))
		time.AfterFunc(26*time.Second, func() {
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Error(err)
				cancel()
				return
			}
			t.Cleanup(func() { ln.Close() })
		})
		q.Run(ctx)
		if reached != 35*time.Second {
			t.Errorf("reached after %v, want 35s", reached)
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
