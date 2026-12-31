package web

import (
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sync"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the tab Access says about who can open a site now, and what its questions say about who can afterwards. The first is
// about the settings that the agent has applied last, and the forms follow those of the panel.

// accessNow is who can open a site as the server has it.
type accessNow struct {
	statusLabel
	Text    texts.Text
	Unknown bool // nobody can say it, or the server does not have the site
	Off     bool // the site is

	Password    bool         // visitors have to enter one
	Application string       // where the application behind a site with a password is, or ""
	Blocked     int          // addresses and ranges
	You         string       // the address of the user, if that is one of them
	Other       []texts.Text // the settings that the panel has in another way
	Waits       bool         // a job is about to bring the server to the settings of the panel
	Doubts      []texts.Text // why this may not be so
	Warnings    []texts.Text // what is wrong although it is so
	Unsure      []texts.Text // what may be wrong, because it could not be looked at
}

// accessOf asks the agent who can open a site. onOverview is whether that page asks, to which the tab leads for the differences.
func (s *server) accessOf(r *http.Request, site store.Site, onOverview bool) accessNow {
	ctx, ref := r.Context(), api.SiteRef{Domain: site.Spec.Domain}
	var state api.SiteState
	var record *api.SiteSpec
	var tls api.TLSState
	var stateErr, recordErr, tlsErr error
	var all sync.WaitGroup
	all.Go(func() { state, stateErr = callAgent[api.SiteState](ctx, s, api.OpSiteStatus, ref) })
	all.Go(func() { record, recordErr = s.recordOf(ctx, site) })
	all.Go(func() { tls, tlsErr = callAgent[api.TLSState](ctx, s, api.OpTLSStatus, ref) })
	all.Wait()

	var now accessNow
	if stateErr == nil { // also if nothing else is known, or the reason for that would be missing
		now.Doubts = accessDoubts(site, state, onOverview)
	}
	unknown := statusLabel{texts.Of("sites_access.not_known"), "status-secondary"}
	switch {
	case stateErr != nil:
		now.Unknown = true
		now.statusLabel, now.Text = unknown, texts.Of("sites_access.now_no_answer", "reason", aboutAgent(stateErr))
		return now
	case !state.Exists && !state.Busy:
		now.Unknown = true
		now.statusLabel, now.Text = statusLabel{texts.Of("sites_access.not_there"), "status-secondary"}, texts.Of("common.site_not_there")
		return now
	case recordErr != nil:
		now.Unknown = true
		now.statusLabel, now.Text = unknown, texts.Of("sites_access.now_no_answer", "reason", aboutAgent(recordErr))
		return now
	case record == nil:
		now.Unknown = true
		now.statusLabel, now.Text = unknown, texts.Of("sites_access.now_not_told")
		return now
	}
	if record.Enabled && record.Access.BasicAuth != nil {
		if tlsErr != nil {
			now.Unsure = append(now.Unsure, texts.Of("sites_access.http_not_known"))
		} else if passwordOverHTTP(tls, *record) {
			now.Warnings = append(now.Warnings, texts.Of("sites_access.http"))
		}
	}
	now.Other = accessDifferences(*record, site.Spec)
	now.Waits = site.Status() == store.SiteWorking && site.Job.Op == api.OpSiteApply
	now.describe(*record, visitOf(r).addr)
	return now
}

// passwordOverHTTP reports whether the server asks for the password at some name over http. A name that is only sent on to the
// domain is asked there, and one that the site had before always is.
func passwordOverHTTP(tls api.TLSState, spec api.SiteSpec) bool {
	tls.Names = slices.DeleteFunc(slices.Clone(tls.Names), func(name api.TLSName) bool {
		return slices.ContainsFunc(spec.Former, func(former ident.Domain) bool { return former.String() == name.Name })
	})
	if spec.Access.MainDomainOnly && len(tls.Names) > 0 {
		tls.Names = tls.Names[:1]
	}
	return !tls.Redirect || !allCovered(tls)
}

func sitePathOf(site store.Site) string { return fmt.Sprintf("/sites/%d", site.ID) }

// describe says what these settings do, for certain only without a doubt.
func (n *accessNow) describe(spec api.SiteSpec, address netip.Addr) {
	access, certain := spec.Access, len(n.Doubts) == 0
	n.Blocked = len(access.BlockedIPs)
	if slices.ContainsFunc(access.BlockedIPs, func(network netip.Prefix) bool { return network.Contains(address) }) {
		n.You = address.String()
	}
	switch {
	case !spec.Enabled:
		n.Off = true
		n.statusLabel, n.Text = statusLabel{texts.Of("sites_access.disabled"), "status-secondary"}, texts.Of("sites_access.now_disabled")
	case access.BasicAuth != nil:
		n.statusLabel, n.Text = statusLabel{texts.Of("sites_access.protected"), "status-green"}, texts.Of("sites_access.now_password", "user", access.BasicAuth.User)
		if access.CloudflareOnly {
			n.Text = texts.Of("sites_access.now_password_cloudflare", "user", access.BasicAuth.User)
		}
		if len(n.Warnings)+len(n.Unsure) > 0 {
			n.Class = "status-orange"
		}
		if n.Password = true; spec.Proxy != nil {
			n.Application = spec.Proxy.String()
		}
	case access.CloudflareOnly:
		n.statusLabel, n.Text = statusLabel{texts.Of("sites_access.only_cloudflare"), "status-blue"}, texts.Of("sites_access.now_cloudflare")
	default:
		n.statusLabel, n.Text = statusLabel{texts.Of("sites_access.public"), "status-blue"}, texts.Of("sites_access.now_public")
	}
	if !certain {
		n.statusLabel = statusLabel{texts.Of("sites_access.not_certain"), "status-orange"}
	}
}

// accessDoubts returns every reason why the settings of the record may not be what counts.
func accessDoubts(site store.Site, state api.SiteState, onOverview bool) (doubts []texts.Text) {
	if state.Busy || site.Status() == store.SiteWorking {
		doubts = append(doubts, texts.Of("sites_access.doubt_working"))
	}
	if state.Deleting {
		doubts = append(doubts, texts.Of("sites_access.doubt_deleting"))
	}
	if reason := sentenceEnd(capital(oneLine(state.Attention))); reason != "" {
		doubts = append(doubts, texts.Of("sites_access.doubt_attention", "reason", reason))
	}
	switch {
	case len(state.Drift) == 0:
	case onOverview:
		doubts = append(doubts, texts.Of("sites_access.doubt_drift_above"))
	default:
		doubts = append(doubts, texts.Of("sites_access.doubt_drift", "overview", sitePathOf(site)))
	}
	return doubts
}

// accessDifferences names the settings of this tab that the server has in another way than the panel.
func accessDifferences(now, panel api.SiteSpec) (names []texts.Text) {
	was, is := now.Access, panel.Access
	differ := func(differs bool, name texts.Text) {
		if differs {
			names = append(names, name)
		}
	}
	differ(now.Enabled != panel.Enabled, texts.Of("sites_access.name_enabled"))
	differ((was.BasicAuth == nil) != (is.BasicAuth == nil) || was.BasicAuth != nil && *was.BasicAuth != *is.BasicAuth, texts.Of("sites_access.name_password"))
	differ(!slices.Equal(was.BlockedIPs, is.BlockedIPs), texts.Of("sites_access.name_blocked"))
	differ(was.CloudflareOnly != is.CloudflareOnly, texts.Of("sites_access.name_cloudflare"))
	differ(!slices.Equal(was.Redirects, is.Redirects), texts.Of("sites_access.name_redirects"))
	differ(was.MainDomainOnly != is.MainDomainOnly, texts.Of("sites_access.name_other_names"))
	differ(was.HTTP3 != is.HTTP3, texts.Of("sites_access.name_http3"))
	return names
}

// siteAccessNow is a part of the tab that is loaded separately, because the agent may take its time.
func (s *server) siteAccessNow(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderBlock(w, r, "sites_access", "access-now", s.accessOf(r, site, false))
}

func plain(entries []string) []texts.Text { return atMost(asTheyAre(entries)) }

// accessOpens says what a change lets in or leads away that was kept before, one per line.
//
// Every redirect that is new counts, also one within the site: it can lead to a file that a
// visitor has uploaded, or to an alias, whose DNS may lead to any server.
func accessOpens(domain ident.Domain, before, after api.AccessSpec) (opens []texts.Text) {
	add := func(text texts.Text) { opens = append(opens, text) }
	switch was, is := before.BasicAuth, after.BasicAuth; {
	case was != nil && is == nil:
		add(texts.Of("sites_access.opens_password", "user", was.User))
	case was != nil && *was != *is:
		add(texts.Of("sites_access.opens_other_password", "user", is.User))
	}
	if before.CloudflareOnly && !after.CloudflareOnly {
		add(texts.Of("sites_access.opens_cloudflare"))
	}
	free := unblocked(before, after)
	partly := func(network netip.Prefix) bool { return slices.ContainsFunc(after.BlockedIPs, network.Overlaps) }
	if whole := slices.DeleteFunc(slices.Clone(free), partly); len(whole) > 0 {
		add(texts.Of("sites_access.opens_blocked", "addresses", plain(blockedNames(whole))))
	}
	if free = slices.DeleteFunc(free, func(network netip.Prefix) bool { return !partly(network) }); len(free) > 0 {
		add(texts.Of("sites_access.opens_blocked_partly", "addresses", plain(blockedNames(free))))
	}
	for _, r := range after.Redirects {
		switch {
		case slices.Contains(before.Redirects, r):
		case r.LeadsElsewhere(domain):
			add(texts.Of("sites_access.opens_redirect_elsewhere", "from", r.From, "to", r.To, "code", r.Code, "domain", domain))
		default:
			add(texts.Of("sites_access.opens_redirect", "from", r.From, "to", r.To, "code", r.Code))
		}
	}
	return opens
}

// unblocked returns the networks that a change does not block as a whole any more.
func unblocked(before, after api.AccessSpec) []netip.Prefix {
	return slices.DeleteFunc(slices.Clone(before.BlockedIPs), func(network netip.Prefix) bool {
		return slices.ContainsFunc(after.BlockedIPs, func(n netip.Prefix) bool { return n.Bits() <= network.Bits() && n.Contains(network.Addr()) })
	})
}

// accessRest says what else a change of the main form does, for which nobody needs a code, each as a point of a list.
func accessRest(before, after api.AccessSpec) (rest []texts.Text) {
	add := func(text texts.Text) { rest = append(rest, texts.Point(text)) }
	if gone := missingIn(before.Redirects, after.Redirects); len(gone) > 0 {
		add(texts.Of("sites_access.rest_redirects_removed", "redirects", atMost(redirectTexts(gone))))
	}
	if before.MainDomainOnly != after.MainDomainOnly {
		if after.MainDomainOnly {
			add(texts.Of("sites_access.rest_main_on"))
		} else {
			add(texts.Of("sites_access.rest_main_off"))
		}
	}
	if before.HTTP3 != after.HTTP3 {
		if after.HTTP3 {
			add(texts.Of("sites_access.rest_http3_on"))
		} else {
			add(texts.Of("sites_access.rest_http3_off"))
		}
	}
	if !before.CloudflareOnly && after.CloudflareOnly {
		add(texts.Of("sites_access.rest_cloudflare"))
	}
	var added, still []string
	for _, network := range after.BlockedIPs {
		switch {
		case slices.Contains(before.BlockedIPs, network):
		case slices.ContainsFunc(before.BlockedIPs, func(n netip.Prefix) bool { return n.Bits() <= network.Bits() && n.Contains(network.Addr()) }):
			still = append(still, networkName(network))
		default:
			added = append(added, networkName(network))
		}
	}
	if len(added) > 0 {
		add(texts.Of("sites_access.rest_blocked", "addresses", plain(added)))
	}
	if len(still) > 0 {
		add(texts.Of("sites_access.rest_still_blocked", "addresses", plain(still)))
	}
	return rest
}
