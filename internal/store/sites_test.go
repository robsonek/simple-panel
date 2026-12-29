package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func domain(t *testing.T, name string) ident.Domain {
	t.Helper()
	d, err := ident.ParseDomain(name)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// staticSite is a spec with these names, the first of which is the domain.
func staticSite(t *testing.T, names ...string) api.SiteSpec {
	t.Helper()
	d := domain(t, names[0])
	spec := api.SiteSpec{Domain: d, User: ident.DeriveSiteUser(d), Kind: api.KindStatic, Enabled: true}
	for _, name := range names[1:] {
		spec.Aliases = append(spec.Aliases, domain(t, name))
	}
	return spec
}

func createSite(t *testing.T, s *Store, names ...string) Site {
	t.Helper()
	site, err := s.CreateSite(t.Context(), staticSite(t, names...), Title("Create "+names[0]), 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	return site
}

// version returns the present version of a site.
func version(t *testing.T, s *Store, id int64) int64 {
	t.Helper()
	site, err := s.SiteByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return site.Version()
}

// finish runs the oldest waiting job to an end.
func finish(t *testing.T, s *Store, status JobStatus) {
	t.Helper()
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(t.Context(), job.ID, status, "message", testTime); err != nil {
		t.Fatal(err)
	}
}

func (s *Store) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreateSiteAddsItsJob(t *testing.T) {
	s := openTemp(t)
	spec := staticSite(t, "a.example", "www.a.example")
	site, err := s.CreateSite(t.Context(), spec, "Create a.example", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.SiteByID(t.Context(), site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, site) || !reflect.DeepEqual(site.Spec, spec) || site.Status() != SiteWorking {
		t.Errorf("created %+v, stored %+v", site, stored)
	}
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil {
		t.Fatal(err)
	}
	var payload api.SiteSpec
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if job.ID != site.Job.ID || job.Op != api.OpSiteApply || job.Title != "Create a.example" || !reflect.DeepEqual(payload, spec) {
		t.Errorf("job %+v", job)
	}
}

func TestNamesBelongToOneSite(t *testing.T) {
	s := openTemp(t)
	createSite(t, s, "a.example", "www.a.example")
	b := createSite(t, s, "b.example", "www.b.example")
	finish(t, s, JobSucceeded)
	finish(t, s, JobSucceeded)

	taken := func(err error, name string) {
		t.Helper()
		var got *ErrDomainTaken
		if !errors.As(err, &got) || got.Name != domain(t, name) || got.Owner != "a.example" {
			t.Errorf("error %v, want that %s is taken", err, name)
		}
	}
	for _, name := range []string{"A.Example", "WWW.a.example"} {
		_, err := s.CreateSite(t.Context(), staticSite(t, name), "", 0, testTime)
		taken(err, name)
		_, err = s.CreateSite(t.Context(), staticSite(t, "c.example", name), "", 0, testTime)
		taken(err, name)
		_, err = s.UpdateSite(t.Context(), b.ID, version(t, s, b.ID), func(spec *api.SiteSpec) {
			spec.Aliases = append(spec.Aliases, domain(t, name))
		}, "", 0, testTime)
		taken(err, name)
	}
	if n := s.count(t, "sites"); n != 2 {
		t.Errorf("%d sites, want 2", n)
	}
	if n := s.count(t, "jobs"); n != 2 {
		t.Errorf("%d jobs, want no more than the first two", n)
	}
	if after, err := s.SiteByID(t.Context(), b.ID); err != nil || len(after.Spec.Aliases) != 1 || after.Status() != SiteActive {
		t.Errorf("after the refusals: %+v, %v", after, err)
	}
	if n := s.count(t, "site_names"); n != 4 {
		t.Errorf("%d names, want 4", n)
	}
}

func TestUpdateSite(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example", "old.example", "kept.example")
	finish(t, s, JobSucceeded)
	updated, err := s.UpdateSite(t.Context(), site.ID, version(t, s, site.ID), func(spec *api.SiteSpec) {
		spec.Aliases = []ident.Domain{domain(t, "kept.example"), domain(t, "new.example")}
		spec.Enabled = false
	}, "Change a.example", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Job.ID == site.Job.ID || updated.Job.Title != "Change a.example" || updated.Spec.Enabled || updated.Status() != SiteWorking {
		t.Errorf("updated %+v", updated)
	}
	var payload api.SiteSpec
	if err := json.Unmarshal(updated.Job.Payload, &payload); err != nil || !reflect.DeepEqual(payload, updated.Spec) {
		t.Errorf("payload %s, %v", updated.Job.Payload, err)
	}
	if _, err := s.UpdateSite(t.Context(), 99, 0, nil, "", 0, testTime); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown site: %v", err)
	}
}

func TestWhetherASiteWasAppliedAfterATime(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	createSite(t, s, "b.example")
	finish(t, s, JobFailed)
	if _, err := s.UpdateSite(t.Context(), site.ID, version(t, s, site.ID), nil, "x", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobFailed) // which does not take back what has succeeded before
	s.mustExec(t, "UPDATE jobs SET finished_at = ?", millis(testTime))
	for _, tt := range []struct {
		site  string
		after time.Duration
		want  bool
	}{{"a.example", -time.Second, true}, {"a.example", 0, false}, {"b.example", -time.Second, false}, {"c.example", -time.Second, false}} {
		if got, err := s.SiteAppliedAfter(t.Context(), domain(t, tt.site), testTime.Add(tt.after)); err != nil || got != tt.want {
			t.Errorf("%s, %s: %t, %v", tt.site, tt.after, got, err)
		}
	}
}

// Until a change has succeeded, the server may still answer for the names that it is
// to take away from the site.
func TestAGivenNameIsReservedUntilTheChangeHasSucceeded(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example", "old.example")
	finish(t, s, JobSucceeded)
	names := func(names ...string) func(*api.SiteSpec) {
		return func(spec *api.SiteSpec) {
			spec.Aliases = staticSite(t, append([]string{"a.example"}, names...)...).Aliases
		}
	}
	update := func(change func(*api.SiteSpec)) {
		t.Helper()
		if _, err := s.UpdateSite(t.Context(), site.ID, version(t, s, site.ID), change, "", 0, testTime); err != nil {
			t.Fatal(err)
		}
	}
	taken := func(when, name string, given bool) {
		t.Helper()
		_, err := s.CreateSite(t.Context(), staticSite(t, name), "", 0, testTime)
		var got *ErrDomainTaken
		if !errors.As(err, &got) || got.Owner != "a.example" || got.Given != given {
			t.Errorf("%s: %s: error %v", when, name, err)
		}
	}

	update(names("new.example"))
	taken("while the job waits", "old.example", true)
	taken("while the job waits", "new.example", false)
	finish(t, s, JobFailed)
	taken("after a failure", "old.example", true)
	update(names("newer.example"))
	if _, err := claimOldest(s, t.Context(), testTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InterruptRunningJobs(t.Context(), testTime); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old.example", "new.example"} {
		taken("after an interruption", name, true)
	}
	update(names("old.example")) // back to what the server has
	finish(t, s, JobSucceeded)
	taken("after going back", "old.example", false)
	createSite(t, s, "new.example")
	finish(t, s, JobSucceeded)

	update(names())
	finish(t, s, JobSucceeded)
	createSite(t, s, "old.example")
}

// The agent and the name of the account go by the domain.
func TestTheDomainOfASiteIsFixed(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	_, err := s.UpdateSite(t.Context(), site.ID, version(t, s, site.ID), func(spec *api.SiteSpec) { spec.Domain = domain(t, "b.example") }, "", 0, testTime)
	if err == nil {
		t.Error("the domain can be changed")
	}
}

func TestApplyAgainUsesTheStoredSpec(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	finish(t, s, JobFailed)
	again, err := s.UpdateSite(t.Context(), site.ID, version(t, s, site.ID), nil, "Apply a.example", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if again.Job.ID == site.Job.ID || string(again.Job.Payload) != string(site.Job.Payload) {
		t.Errorf("job %+v", again.Job)
	}
}

func TestSiteStatus(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	want := func(step string, status SiteStatus) {
		t.Helper()
		got, err := s.SiteByID(t.Context(), site.ID)
		if err != nil || got.Status() != status {
			t.Errorf("%s: %q, %v, want %q", step, got.Status(), err, status)
		}
	}
	apply := func(enabled bool) {
		t.Helper()
		if _, err := s.UpdateSite(t.Context(), site.ID, version(t, s, site.ID), func(spec *api.SiteSpec) { spec.Enabled = enabled }, "", 0, testTime); err != nil {
			t.Fatal(err)
		}
	}
	want("queued", SiteWorking)
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil {
		t.Fatal(err)
	}
	want("running", SiteWorking)
	if err := s.FinishJob(t.Context(), job.ID, JobFailed, "", testTime); err != nil {
		t.Fatal(err)
	}
	want("failed", SiteAttention)
	apply(true)
	finish(t, s, JobInterrupted)
	want("interrupted", SiteAttention)
	apply(true)
	finish(t, s, JobSucceeded)
	want("succeeded", SiteActive)
	apply(false)
	finish(t, s, JobSucceeded)
	want("disabled", SiteDisabled)
}

func TestASiteWithAnUnfinishedJobIsNotChanged(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	refused := func(when string) {
		t.Helper()
		if _, err := s.UpdateSite(t.Context(), site.ID, version(t, s, site.ID), nil, "", 0, testTime); !errors.Is(err, ErrSiteBusy) {
			t.Errorf("%s: update: %v", when, err)
		}
		if _, err := s.DeleteSite(t.Context(), site.ID, version(t, s, site.ID), "", 0, testTime); !errors.Is(err, ErrSiteBusy) {
			t.Errorf("%s: delete: %v", when, err)
		}
	}
	refused("queued")
	if _, err := claimOldest(s, t.Context(), testTime); err != nil {
		t.Fatal(err)
	}
	refused("running")
	if n := s.count(t, "jobs"); n != 1 {
		t.Errorf("%d jobs", n)
	}
}

func TestDeleteSite(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example", "www.a.example")
	other := createSite(t, s, "b.example")
	finish(t, s, JobSucceeded)
	finish(t, s, JobSucceeded)

	deleting, err := s.DeleteSite(t.Context(), site.ID, version(t, s, site.ID), "Delete a.example", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if deleting.Job.Op != api.OpSiteDelete || string(deleting.Job.Payload) != `{"Domain":"a.example"}` || deleting.Status() != SiteWorking {
		t.Errorf("deleting %+v", deleting)
	}
	finish(t, s, JobFailed)
	if got, err := s.SiteByID(t.Context(), site.ID); err != nil || got.Status() != SiteAttention {
		t.Errorf("after a failed deletion: %+v, %v", got, err)
	}

	if _, err := s.DeleteSite(t.Context(), site.ID, version(t, s, site.ID), "", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobSucceeded)
	if _, err := s.SiteByID(t.Context(), site.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("after the deletion: %v", err)
	}
	sites, err := s.Sites(t.Context())
	if err != nil || len(sites) != 1 || sites[0].ID != other.ID {
		t.Errorf("sites %+v, %v", sites, err)
	}
	createSite(t, s, "www.a.example") // the names are free
}

// FinishJob forgets the site in the same transaction. Should a site have been
// left behind all the same, the start of the panel repairs that.
func TestInterruptRunningJobsForgetsDeletedSites(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	deleting, err := s.DeleteSite(t.Context(), site.ID, version(t, s, site.ID), "", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	s.mustExec(t, "UPDATE jobs SET status = 'succeeded' WHERE id = ?", deleting.Job.ID)
	if _, err := s.InterruptRunningJobs(t.Context(), testTime); err != nil {
		t.Fatal(err)
	}
	if n := s.count(t, "sites") + s.count(t, "site_names"); n != 0 {
		t.Errorf("%d rows are left", n)
	}
}

func TestSitesAreSortedByDomain(t *testing.T) {
	s := openTemp(t)
	for _, name := range []string{"b.example", "c.example", "a.example"} {
		createSite(t, s, name)
	}
	sites, err := s.Sites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names string
	for _, site := range sites {
		names += site.Spec.Domain.String() + " "
	}
	if names != "a.example b.example c.example " {
		t.Errorf("sites %s", names)
	}
}

// Two administrators have the settings open. The second one to save must not undo
// what the first one did without having seen it.
func TestAnOldVersionIsRefused(t *testing.T) {
	s := openTemp(t)
	seen := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	first, err := s.UpdateSite(t.Context(), seen.ID, seen.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"while the change runs", "afterwards"} {
		_, err := s.UpdateSite(t.Context(), seen.ID, seen.Version(), func(*api.SiteSpec) { t.Error("change is called") }, "", 0, testTime)
		if !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: update: %v", step, err)
		}
		if _, err := s.UpdateSite(t.Context(), seen.ID, seen.Version(), nil, "", 0, testTime); !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: apply again: %v", step, err)
		}
		if _, err := s.DeleteSite(t.Context(), seen.ID, seen.Version(), "", 0, testTime); !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: delete: %v", step, err)
		}
		if step == "while the change runs" {
			finish(t, s, JobSucceeded)
		}
	}
	if now, err := s.SiteByID(t.Context(), seen.ID); err != nil || now.Spec.Enabled || now.Job.ID != first.Job.ID {
		t.Errorf("site %+v, %v", now, err)
	}
}

// Only the agent decides that a site which is off does not reach its application, and the next request ends it.
func TestThePanelNeverTakesTheApplicationAway(t *testing.T) {
	s := openTemp(t)
	spec := staticSite(t, "a.example")
	spec.Network = api.NetworkSpec{Closed: true, NoTarget: true}
	imported, err := s.ImportSite(t.Context(), api.SiteRecord{Spec: spec}, 0, "x", testTime)
	if err != nil || imported.Spec.Network.NoTarget || !imported.Spec.Network.Closed {
		t.Errorf("imported: %+v, %v", imported.Spec.Network, err)
	}
	spec.Domain, spec.User = domain(t, "b.example"), ident.DeriveSiteUser(domain(t, "b.example"))
	taken, err := s.TakeOverSite(t.Context(), spec, "x", 0, testTime)
	if err != nil || taken.Spec.Network.NoTarget || strings.Contains(string(taken.Job.Payload), "NoTarget") {
		t.Errorf("taken over: %+v, %s, %v", taken.Spec.Network, taken.Job.Payload, err)
	}
}
