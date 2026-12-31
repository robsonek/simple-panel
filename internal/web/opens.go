package web

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// Each job that changes a site brings all of its settings to the server and writes its files again, whatever its form is about.
// The server can be stricter than the panel, for example after a restore there, or because somebody has closed something by
// hand. So there is one rule for all forms: ask opensOnServer, say what it answers and take a code for that, and store the
// settings with updateSite, which does nothing for a form that has not asked. Only the switch that turns a site off asks
// nothing, see onlyTurnsOff.

// opensOnServer says what a job opens that brings these settings of a site to the server, which still keeps it closed, besides
// the lines that already say so. What is not known counts as stricter.
func (s *server) opensOnServer(ctx context.Context, site store.Site, after api.SiteSpec, already []texts.Text) []texts.Text {
	lines, enabled := s.opensForVisitors(ctx, site, after, already, func(*api.SiteSpec) {})
	return append(lines, s.networkOpens(ctx, site, after, enabled)...)
}

// opensBesidesPassword is opensOnServer for a form about the password of a site, which says itself what becomes of that.
func (s *server) opensBesidesPassword(ctx context.Context, site store.Site, after api.SiteSpec) []texts.Text {
	lines, enabled := s.opensForVisitors(ctx, site, after, nil, func(there *api.SiteSpec) { there.Access.BasicAuth = after.Access.BasicAuth })
	return append(lines, s.networkOpens(ctx, site, after, enabled)...)
}

// networkOpens has what opensInNetwork says as one line, or none. A form after which a site is
// off opens nothing there, see updateSite, and what the server refuses it is said once it is enabled. Only what is about the
// network, or about all settings, brings it to a site that is off as well.
func (s *server) networkOpens(ctx context.Context, site store.Site, after api.SiteSpec, enabled bool) []texts.Text {
	if !after.Enabled && !ctx.Value(visitKey{}).(*visit).bringsNetwork {
		return nil
	}
	if opens := s.opensInNetwork(ctx, site, after); len(opens) > 0 {
		return []texts.Text{texts.Sentences(opens...)}
	}
	if names := exceptionNames(after.Network); enabled && len(names) > 0 {
		return []texts.Text{texts.Of("sites_access.then_network", "exceptions", names)}
	}
	return nil
}

// opensForVisitors is opensOnServer without the network. known changes what the server has to what the form says about that
// already. enabled is whether the site is off now, in the panel or on the server, and is not any more then.
func (s *server) opensForVisitors(ctx context.Context, site store.Site, after api.SiteSpec, already []texts.Text, known func(there *api.SiteSpec)) (lines []texts.Text, enabled bool) {
	ctx.Value(visitKey{}).(*visit).asked = true
	if site.New() { // the agent refuses it if the server has the site with other settings, see api.SiteApply
		return nil, false
	}
	if !after.Enabled { // visitors get an error then, whatever else counts, and whoever turns a site off is in a hurry
		return nil, false
	}
	add := func(text texts.Text) { lines = append(lines, text) }
	record, err := s.recordOf(ctx, site)
	switch {
	case record == nil && s.neverThere(ctx, site.Spec.Domain): // its creation has failed
		return nil, false
	case record == nil:
		reason := texts.Of("sites_access.now_not_told")
		if err != nil {
			reason = aboutAgent(err)
		}
		add(texts.Of("sites_access.opens_not_known", "reason", reason))
		if !site.Spec.Enabled {
			lines = append(lines, opensWhenEnabled(after, already)...)
		}
		return lines, !site.Spec.Enabled
	}
	known(record)
	for _, line := range append(siteOpens(*record, after), accessOpens(site.Spec.Domain, record.Access, after.Access)...) {
		if !isSaid(already, line) {
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		lines = append([]texts.Text{texts.Of("sites_access.opens_there")}, lines...)
	}
	if !record.Enabled {
		lines = append(lines, opensWhenEnabled(after, slices.Concat(already, lines))...)
	}
	return lines, !record.Enabled || !site.Spec.Enabled
}

// opensWhenEnabled says what a site is once it is enabled, and who can open it. Nobody was asked about that while it was turned
// off, and what the server had before is forgotten: so this says all of it, and not only what has changed. What it reaches in
// the network says networkOpens.
func opensWhenEnabled(after api.SiteSpec, already []texts.Text) (lines []texts.Text) {
	add := func(text texts.Text) { lines = append(lines, text) }
	if kind := kindOf(after).Label; after.Proxy == nil {
		add(texts.Of("sites_access.then_is", "kind", kind, "dir", path.Join(api.WebDir, after.Domain.String(), after.PublicDir.String())))
	} else if question := proxyQuestion(after); !isSaid(already, question) {
		lines = append(lines, question)
	}
	add(texts.Of("sites_access.then_names", "names", namesOfSite(after)))
	access := after.Access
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
	if len(access.Redirects) > 0 {
		add(texts.Of("sites_access.then_redirects", "redirects", atMost(redirectTexts(access.Redirects))))
	}
	return lines
}

// updateSite is store.UpdateSite for the version of a site that the form of this request was made from. If nobody has asked what
// the settings open, because the form could not be used when it was looked at, or because it forgets to, nothing is changed. A
// site that is off then gets no wider network on the server, unless the question has said that.
func (s *server) updateSite(r *http.Request, site store.Site, change func(*api.SiteSpec), title texts.Text) (store.Site, error) {
	if !visitOf(r).asked {
		if versionOf(r) != site.Version() {
			return store.Site{}, store.ErrSiteChanged
		}
		return store.Site{}, store.ErrSiteBusy
	}
	update := s.Store.UpdateSiteNoWider
	if visitOf(r).bringsNetwork {
		update = s.Store.UpdateSite
	}
	return update(r.Context(), site.ID, versionOf(r), change, titled(title), visitOf(r).session.UserID, time.Now())
}

// prepareApply is prepareSettings for the button that brings all settings to the server: also the network of a site that is off,
// or the difference would stay whatever the owner does. After a job that has failed, it does what that was to do.
func (s *server) prepareApply(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, false, err
	}
	visitOf(r).bringsNetwork = !failedNoWider(site)
	return s.prepareSettings(w, r)
}

// failedNoWider reports whether the last job of a site was to turn it off without a wider network, and has not succeeded.
func failedNoWider(site store.Site) bool {
	var req api.SiteApply
	return site.Status() == store.SiteAttention && site.Job.Op == api.OpSiteApply && json.Unmarshal(site.Job.Payload, &req) == nil && req.NoWiderNetwork
}

// prepareSettings is for a form that sends all settings of a site, and that needs no code for its own sake.
func (s *server) prepareSettings(_ http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	return s.askAboutSettings(r, func(*api.TLSSpec) {})
}

// askAboutSettings is prepareSettings for a form that changes the certificate as change does. If that ends HSTS, it takes a code.
func (s *server) askAboutSettings(r *http.Request, change func(*api.TLSSpec)) (description texts.Text, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, false, err
	}
	if versionOf(r) != site.Version() || site.Status() == store.SiteWorking || s.lockReason(r.Context(), site) != nil {
		return nil, true, nil // the form does nothing then, and says why
	}
	after := site.Spec
	change(&after.TLS)
	var lines []texts.Text
	if endsHSTS(site.Spec.TLS, after.TLS) {
		lines = append(lines, texts.Of("sites_tls.ask_hsts_ends", "site", site.Spec.Domain))
	}
	if opens := s.opensOnServer(r.Context(), site, after, nil); len(opens) > 0 {
		lines = slices.Concat(lines, []texts.Text{texts.Of("sites_settings.ask_apply", "site", site.Spec.Domain)}, opens)
	}
	if len(lines) == 0 {
		return nil, true, nil
	}
	return texts.Lines(lines...), true, nil
}

// unread reports whether a form that says itself what it does has to say more first, because its job opens something else as
// well. It comes back with that then, and never leads to another form: what that does may be just what nobody wants.
func unread(r *http.Request, opens []texts.Text, description texts.Text) bool {
	id := readID(r, description)
	return len(opens) > 0 && (id == "" || r.PostForm.Get(readField) != id)
}
