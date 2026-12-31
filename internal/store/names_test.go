package store

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// callIt gives a site another name.
func callIt(t *testing.T, s *Store, site Site, name string, former ...ident.Domain) Site {
	t.Helper()
	site, err := s.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Main, spec.Former = domain(t, name), former }, "Change", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobSucceeded)
	if site, err = s.SiteByID(t.Context(), site.ID); err != nil {
		t.Fatal(err)
	}
	return site
}

// The first name of a site is free for another one that is there, but none can be created with it.
func TestTheFirstNameOfASiteWithAnotherOne(t *testing.T) {
	s := openTemp(t)
	latest := func(site Site) Site {
		t.Helper()
		finish(t, s, JobSucceeded)
		site, err := s.SiteByID(t.Context(), site.ID)
		if err != nil {
			t.Fatal(err)
		}
		return site
	}
	old := latest(createSite(t, s, "shop.example"))
	old = callIt(t, s, old, "old.example", domain(t, "shop.example"))
	wants := func(what string, err error, want ErrDomainTaken) {
		t.Helper()
		var taken *ErrDomainTaken
		if !errors.As(err, &taken) || *taken != want {
			t.Errorf("%s: %v, want %+v", what, err, want)
		}
	}
	first := domain(t, "shop.example")
	wants("a site with an earlier name that still leads to it", s.CheckNames(t.Context(), old.ID+1, api.SiteSpec{Domain: domain(t, "x.example"), Main: first}), ErrDomainTaken{Name: first, Owner: "old.example"})
	callIt(t, s, old, "old.example")
	wants("a new site", s.CheckNames(t.Context(), 0, api.SiteSpec{Domain: first}), ErrDomainTaken{Name: first, Owner: "old.example", First: true})
	_, err := s.CreateSite(t.Context(), api.SiteSpec{Domain: first}, "Create", 0, testTime)
	wants("its creation", err, ErrDomainTaken{Name: first, Owner: "old.example", First: true})

	callIt(t, s, latest(createSite(t, s, "new.example")), "shop.example")
	wants("the present name of a site", s.CheckNames(t.Context(), 0, api.SiteSpec{Domain: domain(t, "third.example"), Main: first}), ErrDomainTaken{Name: first, Owner: "shop.example"})

	sites, err := s.Sites(t.Context())
	var names []string
	for _, site := range sites {
		names = append(names, site.Spec.Name().String())
	}
	if want := []string{"old.example", "shop.example"}; err != nil || !slices.Equal(names, want) {
		t.Errorf("the sites are %q, %v, want %q", names, err, want)
	}
}

// A site gets its names back if the job for another one fails, and only then.
func TestTheNamesOfASiteAfterItsJob(t *testing.T) {
	s := openTemp(t)
	www, first, next := domain(t, "www.shop.example"), domain(t, "shop.example"), domain(t, "new.example")
	site := createSite(t, s, "shop.example")
	finish(t, s, JobSucceeded)
	change := func(change func(*api.SiteSpec)) {
		t.Helper()
		site, _ = s.SiteByID(t.Context(), site.ID)
		if _, err := s.UpdateSite(t.Context(), site.ID, site.Version(), change, "Change", 0, testTime); err != nil {
			t.Fatal(err)
		}
	}
	wants := func(what string, want api.SiteNames, free ...ident.Domain) {
		t.Helper()
		now, err := s.SiteByID(t.Context(), site.ID)
		if err != nil {
			t.Fatal(err)
		}
		if names := now.Spec.AllNames(); names.Main != want.Main || !slices.Equal(names.Aliases, want.Aliases) || !slices.Equal(names.Former, want.Former) {
			t.Errorf("%s: %+v, want %+v", what, names, want)
		}
		for _, name := range free {
			if err := s.CheckNames(t.Context(), 0, api.SiteSpec{Domain: domain(t, "x.example"), Main: name}); err != nil {
				t.Errorf("%s: %s is not free: %v", what, name, err)
			}
		}
		if err := s.CheckNames(t.Context(), 0, api.SiteSpec{Domain: domain(t, "x.example"), Main: now.Spec.Name()}); err == nil {
			t.Errorf("%s: another site can have its name", what)
		}
	}
	rename := func(spec *api.SiteSpec) {
		spec.Main, spec.Aliases, spec.Former = next, nil, []ident.Domain{first, www}
	}
	change(func(spec *api.SiteSpec) { spec.Aliases = []ident.Domain{www} })
	finish(t, s, JobSucceeded)
	before, after := api.SiteNames{Aliases: []ident.Domain{www}}, api.SiteNames{Main: next, Former: []ident.Domain{first, www}}

	change(rename)
	wants("while the job waits", after)
	finish(t, s, JobFailed)
	wants("failed", before, next)
	// Something else that fails keeps what was wished.
	change(func(spec *api.SiteSpec) { spec.Aliases, spec.Enabled = nil, false })
	finish(t, s, JobFailed)
	wants("another change that has failed", api.SiteNames{})
	change(func(spec *api.SiteSpec) { spec.Aliases = []ident.Domain{www} })
	finish(t, s, JobSucceeded)

	for _, end := range []JobStatus{JobFailed, JobSucceeded} {
		change(rename)
		finish(t, s, JobInterrupted)
		wants("cut off", after)
		change(nil)
		finish(t, s, end)
		if end == JobFailed {
			wants("cut off, and then failed", before, next)
		} else {
			wants("cut off, and then succeeded", after)
		}
	}
	// From now on, nobody takes that back.
	change(func(spec *api.SiteSpec) { spec.Enabled = true })
	finish(t, s, JobFailed)
	wants("a later change that has failed", after)
}

// The server has the new name, and only something after that has failed. So the site keeps it, and the job that does the rest still
// knows the old one, for the application.
func TestAJobThatFailsAfterTheSiteHasItsNewName(t *testing.T) {
	s := openTemp(t)
	first, next := domain(t, "shop.example"), domain(t, "new.example")
	site := createSite(t, s, "shop.example")
	unnamed := func(what string, want bool) {
		t.Helper()
		var err error
		if site, err = s.SiteByID(t.Context(), site.ID); err != nil || site.Unnamed() != want {
			t.Errorf("%s: unnamed: %v, want %v, %v", what, site.Unnamed(), want, err)
		}
	}
	finish(t, s, JobInterrupted)
	unnamed("a creation that was cut off", true)
	change := func(change func(*api.SiteSpec)) (req api.SiteApply) {
		t.Helper()
		var err error
		if site, err = s.UpdateSite(t.Context(), site.ID, site.Version(), change, "Change", 0, testTime); err == nil {
			err = json.Unmarshal(site.Job.Payload, &req)
		}
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	inForce := func() {
		t.Helper()
		job, err := claimOldest(s, t.Context(), testTime)
		if err == nil {
			err = s.FailJobInForce(t.Context(), job.ID, "apply it again", testTime)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	change(nil)
	finish(t, s, JobSucceeded)
	unnamed("created", false)
	change(func(spec *api.SiteSpec) { spec.Main, spec.Former = next, []ident.Domain{first} })
	inForce()
	unnamed("in force", true)
	if site.Spec.Name() != next || site.Job.Status != JobFailed || site.Job.Message != "apply it again" {
		t.Errorf("called %s, the job %s %q", site.Spec.Name(), site.Job.Status, site.Job.Message)
	}
	if err := s.CheckNames(t.Context(), 0, api.SiteSpec{Domain: domain(t, "x.example"), Main: next}); err == nil {
		t.Error("another site can have the name")
	}
	for _, end := range []func(){inForce, func() { finish(t, s, JobInterrupted) }, func() { finish(t, s, JobSucceeded) }} {
		if req := change(func(spec *api.SiteSpec) { spec.Enabled = !spec.Enabled }); req.Before == nil || req.Called(*req.Before).Name() != first || req.Name() != next {
			t.Errorf("the next job: %+v, before %+v", req.SiteSpec, req.Before)
		}
		end()
	}
	unnamed("done", false)
	change(func(spec *api.SiteSpec) { spec.Main, spec.Former = domain(t, "third.example"), nil })
	finish(t, s, JobFailed)
	unnamed("taken back", false)
	if site.Spec.Name() != next {
		t.Errorf("after a third name: %s", site.Spec.Name())
	}
}

// While a site is being restored, its present name is kept for it, and nobody creates one with its first name. Otherwise that is free.
func TestTheNamesOfASiteThatIsBeingRestored(t *testing.T) {
	s := openTemp(t)
	first, called := domain(t, "shop.example"), domain(t, "old.example")
	if _, err := s.RestoreUnlisted(t.Context(), api.SiteRestore{Site: first, Place: api.BackupLocal, Snapshot: "x"}, called, "Restore", 0, testTime); err != nil {
		t.Fatal(err)
	}
	for what, tt := range map[string]struct {
		spec  api.SiteSpec
		taken ident.Domain
	}{
		"a new site with its present name": {api.SiteSpec{Domain: called}, called},
		"a new site with its first name":   {api.SiteSpec{Domain: first}, first},
		"its present name as an alias":     {api.SiteSpec{Domain: domain(t, "x.example"), Aliases: []ident.Domain{called}}, called},
		"its first name as an alias":       {api.SiteSpec{Domain: domain(t, "x.example"), Aliases: []ident.Domain{first}}, ident.Domain{}},
	} {
		err := s.CheckNames(t.Context(), 0, tt.spec)
		var taken *ErrDomainTaken
		if tt.taken == (ident.Domain{}) && err != nil || tt.taken != (ident.Domain{}) && (!errors.As(err, &taken) || !taken.Restoring || taken.Name != tt.taken) {
			t.Errorf("%s: %v", what, err)
		}
	}
	var taken *ErrDomainTaken
	if _, err := s.RestoreUnlisted(t.Context(), api.SiteRestore{Site: first, Place: api.BackupLocal, Snapshot: "y"}, first, "Restore", 0, testTime); !errors.As(err, &taken) || !taken.Restoring {
		t.Errorf("the same site from another backup: %v", err)
	}
}
