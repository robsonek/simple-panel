package web

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// Each job that changes a site brings all of its settings to the server and writes its files again, whatever its form is about.
// The server can be stricter than the panel, for example after a restore there, or because somebody has closed something by
// hand. So there is one rule for all forms: ask opensOnServer, say what it answers and take a code for that, and store the
// settings with updateSite, which does nothing for a form that has not asked.

// opensOnServer says what a job opens that brings these settings of a site to the server, which still keeps it closed, besides
// the lines that already say so. What is not known counts as stricter.
func (s *server) opensOnServer(ctx context.Context, site store.Site, after api.SiteSpec, already []string) []string {
	lines := s.opensForVisitors(ctx, site, after, already, func(*api.SiteSpec) {})
	return append(lines, s.networkOpens(ctx, site, after)...)
}

// opensBesidesPassword is opensOnServer for a form about the password of a site, which says itself what becomes of that.
func (s *server) opensBesidesPassword(ctx context.Context, site store.Site, after api.SiteSpec) []string {
	lines := s.opensForVisitors(ctx, site, after, nil, func(there *api.SiteSpec) { there.Access.BasicAuth = after.Access.BasicAuth })
	return append(lines, s.networkOpens(ctx, site, after)...)
}

// networkOpens has what opensInNetwork says as one line, or none.
func (s *server) networkOpens(ctx context.Context, site store.Site, after api.SiteSpec) []string {
	opens := s.opensInNetwork(ctx, site, after)
	if len(opens) == 0 {
		return nil
	}
	return []string{inQuestion(opens...)}
}

// opensForVisitors is opensOnServer without the network. known changes what the server has to what the form says about that
// already.
func (s *server) opensForVisitors(ctx context.Context, site store.Site, after api.SiteSpec, already []string, known func(there *api.SiteSpec)) (lines []string) {
	ctx.Value(visitKey{}).(*visit).asked = true
	if site.New() { // the agent refuses it if the server has the site with other settings, see api.SiteApply
		return nil
	}
	if !after.Enabled { // visitors get an error then, whatever else counts, and whoever turns a site off is in a hurry
		return nil
	}
	add := func(text texts.Text) { lines = append(lines, inQuestion(text)) }
	record, err := s.recordOf(ctx, site)
	switch {
	case record == nil && s.neverThere(ctx, site.Spec.Domain): // its creation has failed
		return nil
	case record == nil:
		reason := texts.Of("sites_access.now_not_told")
		if err != nil {
			reason = aboutAgent(err)
		}
		add(texts.Of("sites_access.opens_not_known", "reason", reason))
		if !site.Spec.Enabled {
			lines = append(lines, opensWhenEnabled(after.Access)...)
		}
		return lines
	}
	known(record)
	for _, line := range append(siteOpens(*record, after), accessOpens(site.Spec.Domain, record.Access, after.Access)...) {
		if !slices.Contains(already, line) {
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		lines = append([]string{inQuestion(texts.Of("sites_access.opens_there"))}, lines...)
	}
	if !record.Enabled {
		lines = append(lines, opensWhenEnabled(after.Access)...)
	}
	state, err := callAgentWithin[api.SiteState](ctx, s, 4*s.agentTimeout, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	switch {
	case err != nil:
		add(texts.Of("sites_access.opens_by_hand_not_known"))
	case len(state.ByHand) > 0:
		add(texts.Of("sites_access.opens_by_hand", "files", plain(state.ByHand)))
	}
	return lines
}

// opensWhenEnabled says who can open a site once it is enabled. Nobody was asked about that while it was turned off, and what
// the server had before is forgotten: so this says all of it, and not only what has changed.
func opensWhenEnabled(access api.AccessSpec) (lines []string) {
	add := func(text texts.Text) { lines = append(lines, inQuestion(text)) }
	switch auth := access.BasicAuth; {
	case auth == nil && access.CloudflareOnly:
		add(texts.Of("sites_access.then_cloudflare"))
	case auth == nil:
		add(texts.Of("sites_access.then_everybody"))
	case access.CloudflareOnly:
		add(texts.Of("sites_access.then_password_cloudflare", "user", auth.User))
	default:
		add(texts.Of("sites_access.then_password", "user", auth.User))
	}
	if names := blockedNames(access.BlockedIPs); len(names) > 0 {
		add(texts.Of("sites_access.then_blocked", "addresses", plain(names)))
	} else {
		add(texts.Of("sites_access.then_none_blocked"))
	}
	if names := redirectNames(access); len(names) > 0 {
		add(texts.Of("sites_access.then_redirects", "redirects", plain(names)))
	}
	return lines
}

// updateSite is store.UpdateSite for the version of a site that the form of this request was made from. If nobody has asked what
// the settings open, because the form could not be used when it was looked at, or because it forgets to, nothing is changed.
func (s *server) updateSite(r *http.Request, site store.Site, change func(*api.SiteSpec), title string) (store.Site, error) {
	if !visitOf(r).asked {
		if versionOf(r) != site.Version() {
			return store.Site{}, store.ErrSiteChanged
		}
		return store.Site{}, store.ErrSiteBusy
	}
	return s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), change, title, visitOf(r).session.UserID, time.Now())
}

// prepareSettings is for a form that sends all settings of a site, and that needs no code for its own sake.
func (s *server) prepareSettings(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	if versionOf(r) != site.Version() || site.Status() == store.SiteWorking || s.lockReason(r.Context(), site) != nil {
		return "", true, nil // the form does nothing then, and says why
	}
	opens := s.opensOnServer(r.Context(), site, site.Spec, nil)
	if len(opens) == 0 {
		return "", true, nil
	}
	return "This brings the server to all settings of " + site.Spec.Domain.String() + " in the panel, also those of its network.\n" + strings.Join(opens, "\n"), true, nil
}

// unread reports whether a form that says itself what it does has to say more first, because its job opens something else as
// well. It comes back with that then, and never leads to another form: what that does may be just what nobody wants.
func unread(r *http.Request, opens []string, description string) bool {
	return len(opens) > 0 && r.PostForm.Get(readField) != questionID(description)
}
