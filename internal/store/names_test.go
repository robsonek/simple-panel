package store

import (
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
