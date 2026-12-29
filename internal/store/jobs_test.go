package store

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func createJob(t *testing.T, s *Store, op string) int64 {
	t.Helper()
	id, err := s.CreateJob(t.Context(), NewJob{Op: op, Title: "Title of " + op, Payload: []byte(`{"a":1}`)}, testTime)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestJobLifecycle(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	s.mustExec(t, "INSERT INTO users (id, login, password_hash, totp_secret, totp_last_step, created_at) VALUES (7, 'admin', 'h', x'00', 0, 0)")
	id, err := s.CreateJob(ctx, NewJob{Op: "site.apply", Title: "Add a.example", Payload: []byte(`{"a":1}`), ActorID: 7}, testTime)
	if err != nil {
		t.Fatal(err)
	}
	second := createJob(t, s, "second")

	job, err := claimOldest(s, ctx, testTime.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if job.ID != id || job.Op != "site.apply" || job.Title != "Add a.example" || string(job.Payload) != `{"a":1}` ||
		job.ActorID != 7 || job.Status != JobRunning || !job.CreatedAt.Equal(testTime) ||
		!job.StartedAt.Equal(testTime.Add(time.Second)) || !job.FinishedAt.IsZero() {
		t.Errorf("claimed %+v", job)
	}

	if err := s.AppendJobLog(ctx, id, testTime, "one", "two"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendJobLog(ctx, id, testTime.Add(time.Minute), "three"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, id, JobFailed, "nginx refused", testTime.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	job, log, err := s.JobWithLog(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != JobFailed || job.Message != "nginx refused" || !job.FinishedAt.Equal(testTime.Add(time.Hour)) {
		t.Errorf("finished %+v", job)
	}
	var lines []string
	for _, l := range log {
		lines = append(lines, l.Text)
	}
	if !slices.Equal(lines, []string{"one", "two", "three"}) || !log[2].At.Equal(testTime.Add(time.Minute)) {
		t.Errorf("log %+v", log)
	}

	if job, err := claimOldest(s, ctx, testTime); err != nil || job.ID != second || job.ActorID != 0 {
		t.Errorf("second claim: %+v, %v", job, err)
	}
	if _, err := claimOldest(s, ctx, testTime); !errors.Is(err, ErrNotFound) {
		t.Errorf("claim from an empty queue: %v", err)
	}
}

func TestFinishJobNeedsARunningJobAndAFinalStatus(t *testing.T) {
	s := openTemp(t)
	id := createJob(t, s, "op")
	if err := s.FinishJob(t.Context(), id, JobSucceeded, "", testTime); err == nil {
		t.Error("finished a queued job")
	}
	if _, err := claimOldest(s, t.Context(), testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(t.Context(), id, JobQueued, "", testTime); err == nil {
		t.Error("finished a job as queued")
	}
	if err := s.FinishJob(t.Context(), id, JobSucceeded, "", testTime); err != nil {
		t.Error(err)
	}
	if err := s.FinishJob(t.Context(), id, JobFailed, "", testTime); err == nil {
		t.Error("finished a job twice")
	}
}

func TestInterruptRunningJobs(t *testing.T) {
	s := openTemp(t)
	running, queued := createJob(t, s, "running"), createJob(t, s, "queued")
	if _, err := claimOldest(s, t.Context(), testTime); err != nil {
		t.Fatal(err)
	}
	if n, err := s.InterruptRunningJobs(t.Context(), testTime.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("interrupted %d jobs, %v", n, err)
	}
	for id, want := range map[int64]JobStatus{running: JobInterrupted, queued: JobQueued} {
		job, _, err := s.JobWithLog(t.Context(), id)
		if err != nil || job.Status != want || job.FinishedAt.IsZero() != (want == JobQueued) {
			t.Errorf("job %d: %+v, %v", id, job, err)
		}
	}
}

// The entry about a request does not say what became of it, and the job is deleted long before.
func TestTheAuditLogHasTheOutcomeOfJobs(t *testing.T) {
	s := openTemp(t)
	s.mustExec(t, "INSERT INTO users (id, login, password_hash, totp_secret, totp_last_step, created_at) VALUES (7, 'admin', 'h', x'00', 0, 0)")
	for _, actor := range []int64{7, 0, 7} {
		if _, err := s.CreateJob(t.Context(), NewJob{Op: "op", Title: "Do it", ActorID: actor}, testTime); err != nil {
			t.Fatal(err)
		}
	}
	s.mustExec(t, "UPDATE jobs SET status = 'running'")
	if err := s.FinishJob(t.Context(), 1, JobFailed, "a detail that stays with the job", testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(t.Context(), 2, JobSucceeded, "", testTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InterruptRunningJobs(t.Context(), testTime); err != nil {
		t.Fatal(err)
	}
	entries, err := s.ListAudit(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range slices.Backward(entries) {
		got = append(got, strings.Join([]string{e.Actor, e.Action, e.Target, e.Addr, e.Result}, "|"))
	}
	if want := []string{"admin|op|Do it||job 1 failed", "panel|op|Do it||job 2 succeeded", "admin|op|Do it||job 3 interrupted"}; !slices.Equal(got, want) {
		t.Errorf("audit log %q, want %q", got, want)
	}
}

func TestAJobThatGoesOnKeepsItsStartAndItsLog(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	first, second := createJob(t, s, "first"), createJob(t, s, "second")
	again := func(step string, resume func() error) {
		t.Helper()
		if err := resume(); err != nil {
			t.Fatal(err)
		}
		job, log, err := s.JobWithLog(ctx, first)
		if err != nil || job.Status != JobQueued || !job.StartedAt.Equal(testTime) || len(log) != 1 {
			t.Errorf("%s: %+v, %v, %v", step, job, log, err)
		}
		if job, err := claimOldest(s, ctx, testTime.Add(time.Hour)); err != nil || job.ID != first || !job.StartedAt.Equal(testTime) {
			t.Errorf("%s: claimed %+v, %v", step, job, err)
		}
	}
	if _, err := claimOldest(s, ctx, testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendJobLog(ctx, first, testTime, "a line"); err != nil {
		t.Fatal(err)
	}
	again("the agent has stopped", func() error { return s.ResumeJob(ctx, first) })
	again("the panel has stopped", func() error {
		n, err := s.InterruptRunningJobs(ctx, testTime, "another", "first")
		if n != 0 {
			t.Errorf("%d interrupted", n)
		}
		return err
	})
	if err := s.ResumeJob(ctx, second); err == nil {
		t.Error("a job that does not run was resumed")
	}
	if entries, err := s.ListAudit(ctx, 0, 10); err != nil || len(entries) > 0 {
		t.Errorf("nothing has ended, but the audit log has %+v, %v", entries, err)
	}
}

func TestUnknownJob(t *testing.T) {
	s := openTemp(t)
	if _, _, err := s.JobWithLog(t.Context(), 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("read: %v", err)
	}
	if err := s.AppendJobLog(t.Context(), 1, testTime, "x"); err == nil {
		t.Error("logged to a job that does not exist")
	}
}

func TestJobWithoutAPayload(t *testing.T) {
	s := openTemp(t)
	id, err := s.CreateJob(t.Context(), NewJob{Op: "op", Title: "No request"}, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if job, _, err := s.JobWithLog(t.Context(), id); err != nil || string(job.Payload) != "null" {
		t.Errorf("payload %q, %v", job.Payload, err)
	}
}

func TestRecentJobs(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	if jobs, err := s.RecentJobs(ctx, 10); err != nil || len(jobs) != 0 {
		t.Errorf("no jobs: %+v, %v", jobs, err)
	}
	s.mustExec(t, "INSERT INTO users (id, login, password_hash, totp_secret, totp_last_step, created_at) VALUES (7, 'admin', 'h', x'00', 0, 0)")
	first := createJob(t, s, "first")
	second := createJob(t, s, "second")
	third, err := s.CreateJob(ctx, NewJob{Op: "third", Title: "Add a.example", ActorID: 7}, testTime)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := s.RecentJobs(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].ID != third || jobs[1].ID != second {
		t.Fatalf("jobs %+v, want %d and %d but not %d", jobs, third, second, first)
	}
	if jobs[0].Actor != "admin" || jobs[1].Actor != "" || jobs[0].Title != "Add a.example" || jobs[0].Status != JobQueued {
		t.Errorf("jobs %+v", jobs)
	}
	if job, _, err := s.JobWithLog(ctx, third); err != nil || job.Actor != "admin" {
		t.Errorf("job %+v, %v, want the login of the actor", job, err)
	}
}

func TestRequeuedJobKeepsItsPlace(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	first := createJob(t, s, "first")
	second := createJob(t, s, "second")
	if err := s.RequeueJob(ctx, first); err == nil {
		t.Error("a job that does not run was requeued")
	}
	if _, err := claimOldest(s, ctx, testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.RequeueJob(ctx, first); err != nil {
		t.Fatal(err)
	}
	if job, _, err := s.JobWithLog(ctx, first); err != nil || job.Status != JobQueued || !job.StartedAt.IsZero() {
		t.Errorf("requeued %+v, %v", job, err)
	}
	for _, want := range []int64{first, second} {
		if job, err := claimOldest(s, ctx, testTime); err != nil || job.ID != want {
			t.Errorf("claimed %d, %v, want %d", job.ID, err, want)
		}
	}
}

func TestPendingJobs(t *testing.T) {
	s := openTemp(t)
	now := time.Now()
	for _, op := range []string{"other", "a", "b", "a"} {
		if _, err := s.CreateJob(t.Context(), NewJob{Op: op, Title: op}, now); err != nil {
			t.Fatal(err)
		}
	}
	claim := func() {
		t.Helper()
		if _, err := claimOldest(s, t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() (ids []int64) {
		t.Helper()
		jobs, err := s.PendingJobs(t.Context(), "a", "b")
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			ids = append(ids, job.ID)
		}
		return ids
	}
	claim()
	if err := s.FinishJob(t.Context(), 1, JobSucceeded, "", now); err != nil {
		t.Fatal(err)
	}
	claim() // a waiting and a running job count
	if got := pending(); !slices.Equal(got, []int64{2, 3, 4}) {
		t.Errorf("%v", got)
	}
	if err := s.FinishJob(t.Context(), 2, JobFailed, "", now); err != nil {
		t.Fatal(err)
	}
	if got := pending(); !slices.Equal(got, []int64{3, 4}) {
		t.Errorf("%v", got)
	}
}

// The text of a title goes with its job wherever that is read, and the audit log has the English one.
func TestTheTitleOfAJobHasAText(t *testing.T) {
	s := openTemp(t)
	const text = `{"key":"titles.x"}`
	id, err := s.CreateTitledJob(t.Context(), "op", NewTitle("Do x", text), nil, 0, time.UnixMilli(1000))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.CreateTitledJob(t.Context(), "op", "Do y", nil, 0, time.UnixMilli(1000))
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64][2]string{id: {"Do x", text}, plain: {"Do y", ""}} {
		if job, _, err := s.JobWithLog(t.Context(), id); err != nil || job.Title != want[0] || job.TitleText != want[1] {
			t.Errorf("%+v, %v, want %q", job, err, want)
		}
	}
	site, err := s.CreateSite(t.Context(), staticSite(t, "a.example"), NewTitle("Create a.example", text), 0, time.UnixMilli(1000))
	if err != nil || site.Job.Title != "Create a.example" || site.Job.TitleText != text {
		t.Errorf("%+v, %v", site.Job, err)
	}
}

// Of several at the same moment only one adds the job, and once it has ended there can be another one.
func TestAJobThatIsAddedOnce(t *testing.T) {
	s := openTemp(t)
	add := func(payload string) (int64, bool) {
		id, created, err := s.CreateTitledJobOnce(t.Context(), "x", Title("x"), []byte(payload), 0, testTime)
		if err != nil {
			t.Error(err)
		}
		return id, created
	}
	var added atomic.Int32
	var all sync.WaitGroup
	for range 16 {
		all.Go(func() {
			if _, created := add(`{"a":1}`); created {
				added.Add(1)
			}
		})
	}
	all.Wait()
	if n := added.Load(); n != 1 {
		t.Errorf("%d were added", n)
	}
	first, created := add(`{"a":1}`)
	if other, ok := add(`{"a":2}`); created || !ok || other == first {
		t.Errorf("%d and %d, %t", first, other, ok)
	}
	if _, err := s.StartJob(t.Context(), first, testTime); err != nil {
		t.Fatal(err)
	}
	if id, created := add(`{"a":1}`); created || id != first {
		t.Errorf("while it runs: %d, %t", id, created)
	}
	if err := s.FinishJob(t.Context(), first, JobSucceeded, "", testTime); err != nil {
		t.Fatal(err)
	}
	if id, created := add(`{"a":1}`); !created || id == first {
		t.Errorf("after its end: %d, %t", id, created)
	}
}
