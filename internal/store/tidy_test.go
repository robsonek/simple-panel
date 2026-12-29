package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

func (s *Store) number(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// manyJobs adds n finished jobs with a line of log each, and returns the ID of the last one.
func (s *Store) manyJobs(t *testing.T, n int, at time.Time) (last int64) {
	t.Helper()
	s.mustExec(t, fmt.Sprintf(`WITH RECURSIVE c (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < %d)
		INSERT INTO jobs (op, title, payload, status, created_at, started_at, finished_at) SELECT 'old', 'Old', '{}', 'succeeded', %d, %[2]d, %[2]d FROM c`, n, millis(at)))
	s.mustExec(t, "INSERT INTO job_log (job_id, at, text) SELECT id, created_at, 'line' FROM jobs WHERE id NOT IN (SELECT job_id FROM job_log)")
	return int64(s.number(t, "SELECT max(id) FROM jobs"))
}

func (s *Store) tidy(t *testing.T, now time.Time) (jobs, entries int64) {
	t.Helper()
	jobs, entries, err := s.Tidy(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return jobs, entries
}

func TestOldJobsGoWithTheirLogs(t *testing.T) {
	s := openTemp(t)
	if jobs, entries := s.tidy(t, testTime); jobs+entries != 0 {
		t.Errorf("deleted %d and %d of nothing", jobs, entries)
	}
	s.manyJobs(t, 1300, testTime)
	recent := testTime.Add(100 * day)
	s.manyJobs(t, 300, recent)
	if jobs, _ := s.tidy(t, testTime.Add(179*day)); jobs != 0 {
		t.Errorf("deleted %d jobs too early", jobs)
	}
	s.manyJobs(t, 1, testTime.Add(181*day)) // a server at work, whose clock can be believed
	if jobs, _ := s.tidy(t, testTime.Add(181*day)); jobs != 1300 {
		t.Errorf("deleted %d jobs, want 1300", jobs)
	}
	if jobs, lines := s.number(t, "SELECT count(*) FROM jobs"), s.number(t, "SELECT count(*) FROM job_log"); jobs != 301 || lines != 301 {
		t.Errorf("%d jobs and %d lines are left", jobs, lines)
	}
	// Nothing much has happened since: the last ones stay to be looked at.
	last := s.manyJobs(t, 1, testTime.Add(2000*day))
	if jobs, _ := s.tidy(t, testTime.Add(2000*day)); jobs != 302-minJobs {
		t.Errorf("deleted %d jobs, want %d", jobs, 302-minJobs)
	}
	if id := createJob(t, s, "next"); id != last+1 {
		t.Errorf("the next job has the ID %d, want %d", id, last+1)
	}
}

func TestTooManyJobs(t *testing.T) {
	s := openTemp(t)
	first := s.manyJobs(t, 1, testTime)
	s.manyJobs(t, maxJobs+700, testTime)
	if jobs, _ := s.tidy(t, testTime.Add(time.Hour)); jobs != 701 {
		t.Errorf("deleted %d jobs, want 701", jobs)
	}
	if n := s.number(t, "SELECT count(*) FROM jobs WHERE id = ?", first); n != 0 {
		t.Error("the oldest one is still there")
	}
}

// Whatever a page or the queue still needs stays, however old it is.
func TestNeededJobsStay(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	var needed []int64
	finish := func(id int64) {
		t.Helper()
		if job, err := claimOldest(s, ctx, testTime); err != nil || job.ID != id {
			t.Fatalf("claimed %+v, %v, want %d", job, err, id)
		}
		if err := s.FinishJob(ctx, id, JobFailed, "x", testTime); err != nil {
			t.Fatal(err)
		}
	}
	old, err := s.ApplyFirewall(ctx, 0, nil, nil, "Firewall", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(old) // not the last one, so nobody needs it
	firewall, err := s.ApplyFirewall(ctx, old, nil, nil, "Firewall", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(firewall)
	site, err := s.CreateSite(ctx, staticSite(t, "a.example"), "Create", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(site.Job.ID)
	cron, err := s.ApplyCron(ctx, site.ID, 0, "Cron", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(cron)
	keys, err := s.ApplySSHKeys(ctx, site.ID, 0, "Keys", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(keys)
	redis, err := s.ApplyRedis(ctx, site.ID, 0, "Redis", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(redis)
	programs, err := s.ApplyPrograms(ctx, site.ID, 0, "Programs", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(programs)
	running := createJob(t, s, "running")
	if job, err := claimOldest(s, ctx, testTime); err != nil || job.ID != running {
		t.Fatal(job, err)
	}
	queued := createJob(t, s, "queued")
	needed = append(needed, firewall, site.Job.ID, cron, keys, redis, programs, running, queued)
	s.manyJobs(t, maxJobs+100, testTime.Add(400*day))
	s.tidy(t, testTime.Add(400*day))
	for _, id := range needed {
		if _, _, err := s.JobWithLog(ctx, id); err != nil {
			t.Errorf("job %d: %v", id, err)
		}
	}
	if _, _, err := s.JobWithLog(ctx, old); err == nil {
		t.Error("a job that nobody needs is still there")
	}
	if list, err := s.CronJobs(ctx, site.ID); err != nil || list.Version() != cron {
		t.Errorf("cron jobs %+v, %v", list, err)
	}
	if list, err := s.Firewall(ctx); err != nil || list.Version() != firewall {
		t.Errorf("firewall %+v, %v", list, err)
	}
}

// A new table that refers to jobs would keep them from being deleted, or lose what it needs.
func TestEveryReferenceToAJobIsKnown(t *testing.T) {
	s := openTemp(t)
	rows, err := s.db.Query(`SELECT m.name || '.' || f."from" FROM sqlite_schema m, pragma_foreign_key_list(m.name) f WHERE m.type = 'table' AND f."table" = 'jobs' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"job_log.job_id", "sites.cron_job_id", "sites.last_job_id", "sites.program_job_id", "sites.redis_job_id", "sites.ssh_job_id"}; !slices.Equal(got, want) {
		t.Errorf("columns that refer to jobs: %q, want %q; add it to neededJobs", got, want)
	}
	for _, name := range got {
		if column := strings.TrimPrefix(name, "sites."); column != name && !strings.Contains(neededJobs, column) {
			t.Errorf("neededJobs lacks %s", column)
		}
	}
	if !strings.Contains(neededJobs, api.OpFirewallApply) {
		t.Error("neededJobs lacks the firewall")
	}
}

func (s *Store) manyEntries(t *testing.T, n int, at time.Time) {
	t.Helper()
	s.mustExec(t, fmt.Sprintf(`WITH RECURSIVE c (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < %d)
		INSERT INTO audit (at, actor, action, target, addr, result) SELECT %d, 'a', 'b', 'c', '', 'ok' FROM c`, n, millis(at)))
}

func TestTheAuditLogKeepsAYear(t *testing.T) {
	s := openTemp(t)
	s.manyEntries(t, 700, testTime)
	s.manyEntries(t, maxAudit+50, testTime.Add(300*day))
	at := testTime.Add(365 * day)
	s.manyEntries(t, 1, at)
	if _, entries := s.tidy(t, at); entries != 0 {
		t.Errorf("deleted %d entries within a year", entries)
	}
	at = testTime.Add(367 * day)
	s.manyEntries(t, 1, at)
	if _, entries := s.tidy(t, at); entries != 700 {
		t.Errorf("deleted %d entries because there are too many, want 700", entries)
	}

	// Without so many, an entry stays longer, but not for ever.
	s = openTemp(t)
	s.manyEntries(t, 700, testTime)
	at = testTime.Add(700 * day)
	s.manyEntries(t, 1, at)
	if _, entries := s.tidy(t, at); entries != 0 {
		t.Errorf("deleted %d entries after 700 days", entries)
	}
	at = testTime.Add(733 * day)
	s.manyEntries(t, 1, at)
	if _, entries := s.tidy(t, at); entries != 700 {
		t.Errorf("deleted %d entries after two years, want 700", entries)
	}
}

// At the start of a server its clock can be years ahead.
func TestAWrongClockDeletesNothing(t *testing.T) {
	s := openTemp(t)
	s.manyJobs(t, 500, testTime)
	s.manyEntries(t, 500, testTime)
	if jobs, entries := s.tidy(t, testTime.Add(9000*day)); jobs+entries != 0 {
		t.Errorf("deleted %d jobs and %d entries", jobs, entries)
	}
}
