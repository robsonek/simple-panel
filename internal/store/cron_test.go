package store

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func cronJob(t *testing.T, command string) api.CronJob {
	t.Helper()
	schedule, err := ident.ParseCronExpr("@daily")
	if err != nil {
		t.Fatal(err)
	}
	return api.CronJob{Schedule: schedule, Command: command, Enabled: true}
}

func cronList(t *testing.T, s *Store, site int64) CronList {
	t.Helper()
	list, err := s.CronJobs(t.Context(), site)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// applied returns the request of the oldest waiting job, which must be one to
// apply cron jobs, and ends it.
func applied(t *testing.T, s *Store) api.CronApply {
	t.Helper()
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil {
		t.Fatal(err)
	}
	var req api.CronApply
	if err := json.Unmarshal(job.Payload, &req); err != nil || job.Op != api.OpCronApply {
		t.Fatalf("job %+v: %v", job, err)
	}
	if err := s.FinishJob(t.Context(), job.ID, JobSucceeded, "", testTime); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestCronJobsAreStoredWithTheJobThatAppliesThem(t *testing.T) {
	s := openTemp(t)
	a, b := createSite(t, s, "a.example"), createSite(t, s, "b.example")
	finish(t, s, JobSucceeded)
	finish(t, s, JobSucceeded)
	if list := cronList(t, s, a.ID); len(list.Jobs) != 0 || list.Apply != nil || list.Version() != 0 {
		t.Errorf("a new site: %+v", list)
	}

	add := func(command string, version int64) (api.CronJob, int64) {
		t.Helper()
		job, id, err := s.AddCronJob(t.Context(), a.ID, version, cronJob(t, command), "Add", 0, testTime)
		if err != nil {
			t.Fatal(err)
		}
		return job, id
	}
	one, first := add("one", 0)
	list := cronList(t, s, a.ID)
	if one.ID == 0 || !slices.Equal(list.Jobs, []api.CronJob{one}) || list.Version() != first || list.Apply.Status != JobQueued {
		t.Errorf("added %+v, list %+v", one, list)
	}
	// A further change while that job waits: the later job has all of them.
	two, second := add("two", first)
	req := applied(t, s)
	if req.Site != a.Spec.Domain || req.User != a.Spec.User || !slices.Equal(req.Jobs, []api.CronJob{one}) {
		t.Errorf("request %+v", req)
	}
	if req = applied(t, s); !slices.Equal(req.Jobs, []api.CronJob{one, two}) {
		t.Errorf("request %+v", req)
	}

	// An old form changes nothing.
	for _, version := range []int64{0, first} {
		if _, _, err := s.AddCronJob(t.Context(), a.ID, version, cronJob(t, "x"), "Add", 0, testTime); !errors.Is(err, ErrSiteChanged) {
			t.Errorf("version %d: %v", version, err)
		}
	}
	changed := one
	changed.Command, changed.Enabled, changed.Overlap = "changed", false, true
	job, err := s.UpdateCronJob(t.Context(), a.ID, second, changed, "Change", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	// A job of another site cannot be named.
	if _, err := s.UpdateCronJob(t.Context(), b.ID, 0, changed, "Change", 0, testTime); !errors.Is(err, ErrNotFound) {
		t.Errorf("update through another site: %v", err)
	}
	if _, err := s.DeleteCronJob(t.Context(), b.ID, 0, one.ID, "Delete", 0, testTime); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete through another site: %v", err)
	}
	applied(t, s)
	if job, err = s.DeleteCronJob(t.Context(), a.ID, job, two.ID, "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req = applied(t, s); !slices.Equal(req.Jobs, []api.CronJob{changed}) {
		t.Errorf("request %+v", req)
	}
	// The last one: the request says that there is none.
	if job, err = s.DeleteCronJob(t.Context(), a.ID, job, one.ID, "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req = applied(t, s); len(req.Jobs) != 0 {
		t.Errorf("request %+v", req)
	}
	if _, err := s.ApplyCron(t.Context(), a.ID, job, "Apply", 0, testTime); err != nil {
		t.Fatal(err)
	}
	applied(t, s)
	// An ID never comes back.
	three, version := add("three", cronList(t, s, a.ID).Version())
	if three.ID <= two.ID {
		t.Errorf("ID %d after %d", three.ID, two.ID)
	}

	overlaps := cronJob(t, "four")
	overlaps.Overlap = true
	if four, _, err := s.AddCronJob(t.Context(), a.ID, version, overlaps, "Add", 0, testTime); err != nil || !four.Overlap || !slices.Equal(cronList(t, s, a.ID).Jobs, []api.CronJob{three, four}) {
		t.Errorf("a job that overlaps: %+v, %v", four, err)
	}
}

func TestCronJobsOfASite(t *testing.T) {
	s := openTemp(t)
	a := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	version := int64(0)
	for range api.MaxCronJobs {
		_, id, err := s.AddCronJob(t.Context(), a.ID, version, cronJob(t, "true"), "Add", 0, testTime)
		if err != nil {
			t.Fatal(err)
		}
		version = id
	}
	jobs := s.count(t, "jobs")
	if _, _, err := s.AddCronJob(t.Context(), a.ID, version, cronJob(t, "true"), "Add", 0, testTime); !errors.Is(err, ErrTooManyCronJobs) {
		t.Errorf("one too many: %v", err)
	}
	if s.count(t, "jobs") != jobs || s.count(t, "cron_jobs") != api.MaxCronJobs {
		t.Error("a refused change left something")
	}

	// Not while the site is being deleted.
	site, err := s.DeleteSite(t.Context(), a.ID, a.Version(), "Delete", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyCron(t.Context(), a.ID, version, "Apply", 0, testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("during the deletion: %v", err)
	}
	// Its jobs go with it.
	for range api.MaxCronJobs {
		finish(t, s, JobSucceeded)
	}
	finish(t, s, JobSucceeded)
	if _, err := s.SiteByID(t.Context(), site.ID); !errors.Is(err, ErrNotFound) || s.count(t, "cron_jobs") != 0 {
		t.Errorf("after the deletion: %v, %d jobs", err, s.count(t, "cron_jobs"))
	}
	if _, err := s.CronJobs(t.Context(), site.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("jobs of a site that is gone: %v", err)
	}
}

// What was to be deleted and may still be on the server goes with the next change.
func TestAFailedDeletionIsRepeatedWithTheNextChange(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	one, version, err := s.AddCronJob(t.Context(), site.ID, 0, cronJob(t, "one"), "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if req := applied(t, s); req.Remove == nil {
		t.Error("the first request does not say what goes")
	}
	remove := func() []int64 {
		t.Helper()
		var req api.CronApply
		if err := json.Unmarshal(cronList(t, s, site.ID).Apply.Payload, &req); err != nil {
			t.Fatal(err)
		}
		return req.Remove
	}
	if version, err = s.DeleteCronJob(t.Context(), site.ID, version, one.ID, "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobFailed)
	if got := remove(); !slices.Equal(got, []int64{one.ID}) {
		t.Errorf("the deletion removes %v", got)
	}
	if version, err = s.ApplyCron(t.Context(), site.ID, version, "Apply", 0, testTime, 7); err != nil {
		t.Fatal(err)
	}
	if got := remove(); !slices.Equal(got, []int64{one.ID, 7}) {
		t.Errorf("the next change removes %v", got)
	}
	finish(t, s, JobSucceeded)
	if _, _, err = s.AddCronJob(t.Context(), site.ID, version, cronJob(t, "two"), "Add", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if got := remove(); len(got) > 0 || got == nil { // the agent refuses a request that does not say
		t.Errorf("after a success, %v is removed again", got)
	}
}

// The server can have jobs from an earlier database, which has begun at 1 as well.
func TestCronJobsNeverGetTheNumberOfAnEarlierDatabase(t *testing.T) {
	first := int64(0)
	for i, at := range []time.Time{testTime, testTime.Add(time.Hour)} {
		s := openTemp(t)
		site := createSite(t, s, "a.example")
		version, last := int64(0), int64(0)
		for range 3 {
			job, id, err := s.AddCronJob(t.Context(), site.ID, version, cronJob(t, "true"), "Add", 0, at)
			if err != nil {
				t.Fatal(err)
			}
			if job.ID <= last || job.ID <= first {
				t.Errorf("database %d: ID %d after %d and %d", i, job.ID, last, first)
			}
			version, last = id, job.ID
		}
		// A clock that was set back.
		if job, _, err := s.AddCronJob(t.Context(), site.ID, version, cronJob(t, "true"), "Add", 0, at.Add(-9000*time.Hour)); err != nil || job.ID != last+1 {
			t.Errorf("database %d: ID %d after %d, %v", i, job.ID, last, err)
		}
		first = last + 1
	}
}
