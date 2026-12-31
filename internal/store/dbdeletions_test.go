package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// A failed deletion stays for as long as it matters, on the tab as well as in the database of the panel.
func TestAFailedDeletionStaysUntilItIsRepaired(t *testing.T) {
	const drop, later = 0, 1 // hours after testTime
	at := func(hours int) time.Time { return testTime.Add(time.Duration(hours) * time.Hour) }
	type fixture struct {
		*Store
		site Site
	}
	domain := func(s string) ident.Domain {
		d, err := ident.ParseDomain(s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	job := func(s fixture, op, payload string, status JobStatus, hours int) int64 {
		t.Helper()
		id, err := s.CreateJob(t.Context(), NewJob{Op: op, Title: op, Payload: []byte(payload)}, at(hours))
		if err == nil && status != JobQueued {
			if _, err = s.StartJob(t.Context(), id, at(hours)); err == nil && status != JobRunning {
				err = s.FinishJob(t.Context(), id, status, "", at(hours))
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	deletion := func(s fixture, site, name, id string, status JobStatus, hours int) int64 {
		t.Helper()
		return job(s, api.OpDBDrop, fmt.Sprintf(`{"Site":%q,"Name":%q,"ID":%q}`, site, name, id), status, hours)
	}
	audit := func(s fixture, action, target, result string, hours int) {
		t.Helper()
		if err := s.AppendAudit(t.Context(), AuditEntry{At: at(hours), Actor: "admin", Action: action, Target: target, Result: result}); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		then  func(s fixture)
		stays bool
	}{
		"nothing since":  {func(fixture) {}, true},
		"a new password": {func(s fixture) { audit(s, api.OpDBResetPassword, "a.example shop", "ok", later) }, false},
		"a new password under another name": {func(s fixture) {
			callIt(t, s.Store, s.site, "called.example")
			audit(s, api.OpDBResetPassword, "called.example shop", "ok", later)
		}, false},
		"a new password, and then a third name": {func(s fixture) {
			site := callIt(t, s.Store, s.site, "called.example")
			audit(s, api.OpDBResetPassword, "called.example shop", "ok", later)
			callIt(t, s.Store, site, "third.example")
		}, false},
		"one that failed":                      {func(s fixture) { audit(s, api.OpDBResetPassword, "a.example shop", "failed", later) }, true},
		"one from before":                      {func(s fixture) { audit(s, api.OpDBResetPassword, "a.example shop", "ok", drop-1) }, true},
		"one of another database":              {func(s fixture) { audit(s, api.OpDBResetPassword, "a.example shop_2", "ok", later) }, true},
		"the name is that of another site now": {func(s fixture) { audit(s, api.OpDBResetPassword, "b.example shop", "ok", later) }, false}, // so the database is gone
		"created again":                        {func(s fixture) { audit(s, api.OpDBCreate, "a.example shop", "ok", later) }, false},
		"something else in the log":            {func(s fixture) { audit(s, api.OpDBDrop, "a.example shop", "ok", later) }, true},
		"deleted after all":                    {func(s fixture) { deletion(s, "a.example", "shop", "first", JobSucceeded, later) }, false},
		"deleted with another ID":              {func(s fixture) { deletion(s, "a.example", "shop", "x", JobSucceeded, later) }, false},
		"another one with this name":           {func(s fixture) { deletion(s, "a.example", "shop", "x", JobFailed, later) }, true},
		"another one with this ID":             {func(s fixture) { deletion(s, "a.example", "blog", "first", JobSucceeded, later) }, true},
		"the same names, another site":         {func(s fixture) { deletion(s, "b.example", "shop", "first", JobSucceeded, later) }, true},
		"failed once more":                     {func(s fixture) { deletion(s, "a.example", "shop", "first", JobInterrupted, later) }, false}, // that one stays
		"the site was deleted":                 {func(s fixture) { job(s, api.OpSiteDelete, `{"Domain":"a.example"}`, JobSucceeded, later) }, false},
		"the site was not deleted":             {func(s fixture) { job(s, api.OpSiteDelete, `{"Domain":"a.example"}`, JobFailed, later) }, true},
		"another site was deleted":             {func(s fixture) { job(s, api.OpSiteDelete, `{"Domain":"b.example"}`, JobSucceeded, later) }, true},
		"the panel has no site of that":        {func(s fixture) { s.mustExec(t, "UPDATE sites SET domain = 'c.example'") }, false},
	} {
		s := fixture{Store: openTemp(t)}
		var err error
		if s.site, err = s.CreateSite(t.Context(), staticSite(t, "a.example"), "Create", 0, testTime); err != nil {
			t.Fatal(err)
		}
		if _, err := s.StartJob(t.Context(), s.site.Job.ID, testTime); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishJob(t.Context(), s.site.Job.ID, JobSucceeded, "", testTime); err != nil {
			t.Fatal(err)
		}
		failed := deletion(s, "a.example", "shop", "first", JobFailed, drop)
		tt.then(s)
		listed := func() bool {
			t.Helper()
			jobs, err := s.DatabaseDeletions(t.Context(), domain("a.example"))
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(jobs, func(j Job) bool { return j.ID == failed })
		}
		if listed() != tt.stays {
			t.Errorf("%s: listed %v, want %v", name, !tt.stays, tt.stays)
		}
		s.manyJobs(t, minJobs+10, at(24*200))
		s.tidy(t, at(24*200))
		if _, _, err := s.JobWithLog(t.Context(), failed); (err == nil) != tt.stays {
			t.Errorf("%s: after 200 days it is there: %v, want %v", name, err == nil, tt.stays)
		}
		if listed() != tt.stays {
			t.Errorf("%s: after 200 days listed %v, want %v", name, !tt.stays, tt.stays)
		}
	}
}

func TestDeletionsThatWaitAreListed(t *testing.T) {
	s := openTemp(t)
	if _, err := s.CreateSite(t.Context(), staticSite(t, "a.example"), "Create", 0, testTime); err != nil {
		t.Fatal(err)
	}
	var want []int64
	for _, site := range []string{"a.example", "b.example", "a.example"} {
		id, err := s.CreateJob(t.Context(), NewJob{Op: api.OpDBDrop, Title: "x", Payload: fmt.Appendf(nil, `{"Site":%q,"Name":"shop","ID":"first"}`, site)}, testTime)
		if err != nil {
			t.Fatal(err)
		}
		if site == "a.example" {
			want = append([]int64{id}, want...)
		}
	}
	site, err := ident.ParseDomain("a.example")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := s.DatabaseDeletions(t.Context(), site)
	var got []int64
	for _, job := range jobs {
		got = append(got, job.ID)
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("%v, %v, want %v", got, err, want)
	}
}

// planOf is how SQLite is going to answer a query.
func (s *Store) planOf(t *testing.T, query string, args ...any) (plan string) {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}

// Without these indexes, the page of one site took seconds with some failed deletions and a long audit log. SQLite only takes
// one if the query has the condition of the index, word for word.
func TestTheDeletionsAreFoundByIndexes(t *testing.T) {
	s := openTemp(t)
	// All of that one, because the site can have had any name then. It has nothing but new databases and passwords.
	const inAudit = "SCAN audit USING INDEX database_repairs"
	for first, plan := range map[string]string{
		"SEARCH jobs USING INDEX database_deletions": s.planOf(t, deletionsOfSite, "a.example"),
		"SEARCH jobs USING INDEX jobs_by_status":     s.planOf(t, failedDeletions),
	} {
		for _, want := range []string{first, "SEARCH later USING INDEX database_deletions", "SEARCH gone USING INDEX site_deletions", inAudit} {
			if !strings.Contains(plan, want) {
				t.Errorf("no %q in\n%s", want, plan)
			}
		}
		if strings.Contains(strings.ReplaceAll(plan, inAudit, ""), "SCAN") {
			t.Errorf("something is read from beginning to end:\n%s", plan)
		}
	}
}
