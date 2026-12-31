package web

import (
	"context"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// A site keeps the name with which it was created, api.SiteSpec.Domain, on the server for good: the agent is asked about that one, and
// answers with it. Everything that a person reads says what the site is called now. So whatever comes from the agent with the name of a
// site goes through called before it is shown, and is compared before that. TestTheFirstNameOfASiteIsNotShown finds what does not.

// called returns what people call a site that the agent has named.
func (h *health) called(domain ident.Domain) ident.Domain {
	if site := h.site(domain); site != nil {
		return site.Spec.Name()
	}
	if h.Check != nil {
		for _, site := range h.Check.Sites { // one that the panel does not list
			if site.Domain == domain && site.Name != (ident.Domain{}) {
				return site.Name
			}
		}
	}
	return domain
}

// calledRef is a service with the name of its site for people. It is only for a title: the agent knows the other one.
func (h *health) calledRef(ref api.ServiceRef) api.ServiceRef {
	if ref.Site != nil {
		ref.Site = new(h.called(*ref.Site))
	}
	return ref
}

func (s *server) calledRef(ctx context.Context, ref api.ServiceRef) api.ServiceRef {
	if ref.Site != nil {
		ref.Site = &s.calledSites(ctx, []ident.Domain{*ref.Site})[0]
	}
	return ref
}

// calledSites returns what people call these sites of an answer of the agent, for a page that knows none.
func (s *server) calledSites(ctx context.Context, domains []ident.Domain) []ident.Domain {
	if len(domains) == 0 {
		return domains
	}
	h := new(health)
	var err error
	if h.Sites, err = s.Store.Sites(ctx); err != nil {
		s.Log.Error("cannot read how sites are called", "error", err)
	}
	return h.calledAll(domains)
}

func (h *health) calledAll(domains []ident.Domain) []ident.Domain {
	all := make([]ident.Domain, len(domains))
	for i, domain := range domains {
		all[i] = h.called(domain)
	}
	return all
}

// calledThen is what a site was called when a backup of it was made. One from before it got another name does not say it.
func calledThen(snap api.BackupSnapshot, domain ident.Domain) string {
	if snap.Name != "" {
		return snap.Name
	}
	return domain.String()
}

// calledLast is what a site was called that is not on the server any more. newest are its last backups.
func calledLast(newest []api.BackupSnapshot, domain ident.Domain) string {
	name, last := domain.String(), time.Time{}
	for _, snap := range newest {
		if snap.Time.After(last) {
			name, last = calledThen(snap, domain), snap.Time
		}
	}
	return name
}

// calledSpec has just the names of a site that nobody lists, to see whether it can have them.
func calledSpec(domain, name ident.Domain) api.SiteSpec {
	spec := api.SiteSpec{Domain: domain}
	if name != domain {
		spec.Main = name
	}
	return spec
}
