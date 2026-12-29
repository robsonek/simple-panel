package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	// uploadTimeout bounds an upload, which waits for its turn at the agent. The
	// whole request has a minute.
	uploadTimeout = 30 * time.Second

	// uploadCheckTimeout is for the agent to read a certificate, which waits for nobody.
	uploadCheckTimeout = 5 * time.Second

	expiresSoon = 14 * day

	// renewalPatience is how long a renewal can be late without a word.
	renewalPatience = 3 * day

	// checksPause is after how long the agent has not looked at the names, which it does every 15 minutes as long as one is missing.
	checksPause = 2 * time.Hour
)

// tlsMode is a choice for the certificate of a site. title is for the job, before the name of the site.
type tlsMode struct {
	Value       string
	Label, Hint texts.Text
	title       string
}

var tlsModes = []tlsMode{
	{api.TLSLetsEncrypt, texts.Of("sites_tls.lets_encrypt"), texts.Of("sites_tls.lets_encrypt_hint"), "Use Let's Encrypt for "},
	{api.TLSCustom, texts.Of("sites_tls.own"), texts.Of("sites_tls.own_hint"), "Use the uploaded certificate for "},
	{api.TLSSelfSigned, texts.Of("sites_tls.self_signed"), texts.Of("sites_tls.self_signed_hint"), "Use a self-signed certificate for "},
}

// modeName is what a mode is called.
func modeName(mode string) texts.Text {
	if i := slices.IndexFunc(tlsModes, func(m tlsMode) bool { return m.Value == mode }); i >= 0 {
		return tlsModes[i].Label
	}
	return texts.Verbatim(mode) // of an agent that knows more
}

// modeOf returns the mode of a site. An empty one is that of sites from before
// there was a choice.
func modeOf(spec api.SiteSpec) string {
	if spec.TLS.Mode == "" {
		return api.TLSSelfSigned
	}
	return spec.TLS.Mode
}

// tlsSummary is the state of a certificate in one or two sentences.
type tlsSummary struct {
	statusLabel
	Text texts.Text
	Site int64 // for a link to the tab
}

// summarizeTLS says how the certificate of a site is. "Valid" needs that the server has told so, that it covers each of the
// names, is in its time and not about to end, and that nothing is known that speaks against it or its renewal.
func summarizeTLS(state api.TLSState, err error, names []string, now time.Time) tlsSummary {
	summary := func(label texts.Text, class string, text texts.Text) tlsSummary {
		return tlsSummary{statusLabel: statusLabel{label, class}, Text: text}
	}
	const unknown, good, doubt, bad = "status-secondary", "status-green", "status-orange", "status-red"
	cert := state.Certificate
	switch {
	case err != nil:
		return summary(texts.Of("sites_tls.not_known"), unknown, texts.Of("sites_tls.no_answer", "reason", aboutAgent(err)))
	case cert == nil && state.Mode == "":
		return summary(texts.Of("sites_tls.not_known"), unknown, texts.Of("sites_tls.not_there"))
	case state.Foreign:
		return summary(texts.Of("sites_tls.foreign"), doubt, texts.Of("sites_tls.foreign_why"))
	case cert == nil:
		return summary(texts.Of("sites_tls.missing"), bad, texts.Of("sites_tls.unreadable"))
	case cert.Source == api.TLSSelfSigned:
		label := texts.Of("sites_tls.self_signed")
		switch {
		case state.Mode == api.TLSLetsEncrypt && state.Error != "":
			return summary(label, doubt, texts.Of("sites_tls.order_failed_here"))
		case state.Mode == api.TLSLetsEncrypt && slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return n.Problem != "" }):
			return summary(label, doubt, texts.Of("sites_tls.name_in_the_way"))
		case state.Mode == api.TLSLetsEncrypt:
			return summary(label, doubt, texts.Of("sites_tls.waits_for_order"))
		case state.Mode == api.TLSCustom:
			return summary(label, doubt, texts.Of("sites_tls.self_signed_not_own"))
		}
		return summary(label, unknown, texts.Of("sites_tls.self_signed_chosen"))
	case !now.Before(cert.NotAfter):
		return summary(texts.Of("sites_tls.expired"), bad, texts.Of("sites_tls.expired_at", "time", cert.NotAfter))
	case now.Before(cert.NotBefore):
		return summary(texts.Of("sites_tls.too_early"), bad, texts.Of("sites_tls.valid_from", "time", cert.NotBefore))
	}
	left, own, all := cert.NotAfter.Sub(now), cert.Source == api.TLSCustom, coversAll(state, names)
	soon := left < expiresSoon
	// certbot renews once a third of the time is left, and tries twice a day.
	late := soon || left < cert.NotAfter.Sub(cert.NotBefore)/3-renewalPatience
	// A name that is missing is wrong today, and the end only later. Neither hides the other.
	switch incomplete := texts.Of("sites_tls.incomplete"); {
	case !all && own && soon:
		return summary(incomplete, doubt, texts.Of("sites_tls.own_incomplete_ends", "time", cert.NotAfter))
	case !all && own:
		return summary(incomplete, doubt, texts.Of("sites_tls.own_incomplete", "time", cert.NotAfter))
	case !all && late:
		return summary(incomplete, doubt, texts.Of("sites_tls.order_incomplete_late", "time", cert.NotAfter))
	case !all:
		return summary(incomplete, doubt, texts.Of("sites_tls.order_incomplete", "time", cert.NotAfter))
	case soon && own && len(state.Warnings) > 0:
		return summary(texts.Of("sites_tls.expires_soon"), doubt, texts.Of("sites_tls.own_warned_ends", "time", cert.NotAfter))
	case soon && own:
		return summary(texts.Of("sites_tls.expires_soon"), doubt, texts.Of("sites_tls.own_ends", "time", cert.NotAfter))
	case soon:
		return summary(texts.Of("sites_tls.expires_soon"), doubt, texts.Of("sites_tls.not_renewed", "time", cert.NotAfter))
	case own && len(state.Warnings) > 0:
		return summary(texts.Of("sites_tls.with_warning"), doubt, texts.Of("sites_tls.own_warned", "time", cert.NotAfter))
	case own:
		return summary(texts.Of("sites_tls.valid"), good, texts.Of("sites_tls.own_valid", "time", cert.NotAfter))
	case late:
		return summary(texts.Of("sites_tls.overdue"), doubt, texts.Of("sites_tls.not_renewed", "time", cert.NotAfter))
	case state.Error != "" || len(state.Warnings) > 0 || slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return n.Problem != "" }):
		return summary(texts.Of("sites_tls.renewal_in_doubt"), doubt, texts.Of("sites_tls.may_not_renew", "time", cert.NotAfter))
	}
	return summary(texts.Of("sites_tls.valid"), good, texts.Of("sites_tls.order_valid", "time", cert.NotAfter))
}

// coversAll reports whether the certificate is for all names that the server has for the site, and for those of the panel.
func coversAll(state api.TLSState, names []string) bool {
	covered := func(name string) bool {
		return slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return n.Name == name && n.Covered })
	}
	for _, n := range state.Names {
		names = append(slices.Clip(names), n.Name)
	}
	return !slices.ContainsFunc(names, func(name string) bool { return !covered(name) })
}

// namesOfSite returns all names of a site, the domain first.
func namesOfSite(spec api.SiteSpec) []string {
	names := []string{spec.Domain.String()}
	for _, alias := range spec.Aliases {
		names = append(names, alias.String())
	}
	return names
}

// tlsNameRow is a name of the site while not all of them are in order.
type tlsNameRow struct {
	Name string
	statusLabel
	Notes []string // from the agent
}

// nameRows says how each name does with Let's Encrypt, or returns nil if there is nothing to say about any of them.
func nameRows(state api.TLSState) (rows []tlsNameRow) {
	inOrder := true
	for _, n := range state.Names {
		row := tlsNameRow{Name: n.Name}
		switch {
		case n.Covered:
			row.statusLabel = statusLabel{texts.Of("sites_tls.covered"), "status-green"}
		case n.Problem != "":
			row.statusLabel = statusLabel{texts.Of("sites_tls.not_possible"), "status-orange"}
		case state.Checked.IsZero():
			row.statusLabel = statusLabel{texts.Of("sites_tls.not_checked"), "status-secondary"}
		default:
			row.statusLabel = statusLabel{texts.Of("sites_tls.name_missing"), "status-orange"}
		}
		for _, note := range []string{n.Problem, n.Advice, n.Warning} {
			if note != "" {
				row.Notes = append(row.Notes, sentenceEnd(oneLine(note)))
			}
		}
		inOrder = inOrder && n.Covered && len(row.Notes) == 0
		rows = append(rows, row)
	}
	if inOrder {
		return nil
	}
	return rows
}

// tlsTab is the data of the Certificate tab.
type tlsTab struct {
	Summary   tlsSummary
	State     api.TLSState
	Names     []tlsNameRow
	Orders    bool // a name is missing, so the agent goes on ordering
	Stalled   bool // but it has not looked for longer than it should
	Uploaded  bool // a moment ago
	Mode      string
	Chosen    texts.Text // the mode in the settings, and what the server has if that is another one
	Modes     []tlsMode
	Choosing  bool                  // the form for the mode comes back
	Uploading bool                  // the form for an upload comes back
	Present   texts.Text            // what was uploaded before
	Errors    map[string]texts.Text // by field
	Typed     string                // the certificate of an upload that was refused
	CodeError string                // of the code in that form
	Unstored  bool                  // the server uses an uploaded certificate, but the settings do not say so
	Resend    bool                  // the forms can be sent again although a job runs
	Locked    string                // why the forms cannot be used, see lockReason
	Blocked   texts.Text            // why nothing can be uploaded, or nil
}

// InUse reports whether the site really has the uploaded certificate: its nginx file can
// name another one, which somebody has put there by hand.
func (t tlsTab) InUse() bool {
	c, uploaded := t.State.Certificate, t.State.Uploaded
	return !t.State.Foreign && c != nil && uploaded != nil && c.Source == api.TLSCustom && c.Fingerprint == uploaded.Fingerprint
}

// CanOrder reports whether the server gets certificates from Let's Encrypt for
// the site.
func (t tlsTab) CanOrder() bool {
	return t.State.Mode == api.TLSLetsEncrypt && t.State.Certificate != nil
}

func (s *server) renderTLS(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, tab tlsTab) error {
	state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
	// A certificate that somebody has uploaded says what he likes, and so does whoever has refused an order.
	state.Error = oneLine(state.Error)
	if cert := state.Certificate; cert != nil {
		cert.Issuer = oneLine(cert.Issuer)
		for i, name := range cert.Names {
			cert.Names[i] = oneLine(name)
		}
	}
	tab.State, tab.Summary = state, summarizeTLS(state, err, namesOfSite(site.Spec), s.now())
	tab.Names, tab.Modes = nameRows(state), tlsModes
	tab.Orders = slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return !n.Covered })
	pause := checksPause
	if state.Error != "" { // it waits for up to a day then, and says until when only as long as that is ahead
		pause += day
	}
	tab.Stalled = state.Next.IsZero() && !state.Checked.IsZero() && s.now().Sub(state.Checked) > pause
	switch {
	case err != nil:
		// Perhaps nothing may be sent, and nothing could be done with it anyway.
		tab.Blocked = texts.Of("sites_tls.blocked_no_answer", "reason", aboutAgent(err))
	case state.UploadsBlocked != "":
		tab.Blocked = texts.Verbatim(state.UploadsBlocked)
	}
	switch up := state.Uploaded; {
	case up == nil:
		tab.Present = texts.Of("sites_tls.upload_none")
	case !s.now().Before(up.NotAfter):
		tab.Present = texts.Of("sites_tls.upload_expired", "time", up.NotAfter)
	default:
		tab.Present = texts.Of("sites_tls.upload_there", "time", up.NotAfter)
	}
	// After an upload whose outcome was unknown or could not be stored.
	tab.Unstored = err == nil && state.Mode == api.TLSCustom && modeOf(site.Spec) != api.TLSCustom && site.Status() != store.SiteWorking
	if tab.Chosen = modeName(modeOf(site.Spec)); err == nil && !tab.Unstored && state.Mode != "" && state.Mode != modeOf(site.Spec) {
		tab.Chosen = texts.Of("sites_tls.server_differs", "mode", tab.Chosen, "other", modeName(state.Mode))
	}
	switch {
	case tab.Mode != "":
	case tab.Unstored:
		tab.Mode = api.TLSCustom
	default:
		tab.Mode = modeOf(site.Spec)
	}
	tab.Locked = s.lockReason(r.Context(), site)
	return s.renderSite(w, r, status, "sites_tls", site, notice, tab)
}

func (s *server) siteTLSPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderTLS(w, r, http.StatusOK, site, nil, tlsTab{Uploaded: r.Form.Has("uploaded")})
}

// siteTLSSummary is for the overview, which loads it separately, because the agent
// may take its time.
func (s *server) siteTLSSummary(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
	summary := summarizeTLS(state, err, namesOfSite(site.Spec), s.now())
	summary.Site = site.ID
	return s.renderBlock(w, "sites_show", "tls-summary", summary)
}

// orderCertificate has the agent look at the DNS and order a certificate if it can.
// That is no change of the site, so its status does not depend on the job.
func (s *server) orderCertificate(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if site.Status() == store.SiteWorking {
		return siteBusy()
	}
	return s.startJob(w, r, api.OpTLSIssue, api.SiteRef{Domain: site.Spec.Domain}, "Check the certificate of "+site.Spec.Domain.String())
}

// refuseTLSForm answers a form of the tab that cannot be used now. It returns
// false if it can.
func (s *server) refuseTLSForm(w http.ResponseWriter, r *http.Request, site store.Site, tab tlsTab) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderTLS(w, r, http.StatusConflict, site, texts.Of("sites_tls.site_changed"), tlsTab{})
	case site.Status() == store.SiteWorking:
		tab.Resend = true
		return true, s.renderTLS(w, r, http.StatusConflict, site, texts.Of("sites_tls.site_busy"), tab)
	case s.lockReason(r.Context(), site) != "":
		return true, s.renderTLS(w, r, http.StatusConflict, site, nil, tab)
	}
	return false, nil
}

func (s *server) changeTLSMode(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	tab := tlsTab{Mode: r.PostForm.Get("mode"), Choosing: true}
	if refused, err := s.refuseTLSForm(w, r, site, tab); refused || err != nil {
		return err
	}
	refuse := func(reason texts.Text) error {
		tab.Errors = map[string]texts.Text{"mode": reason}
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	i := slices.IndexFunc(tlsModes, func(m tlsMode) bool { return m.Value == tab.Mode })
	if i < 0 {
		return refuse(texts.Of("sites_tls.choose"))
	}
	mode := tlsModes[i]
	name, fingerprint := site.Spec.Domain.String(), ""
	if mode.Value == api.TLSCustom {
		state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
		switch {
		case err != nil:
			return refuse(aboutAgent(err))
		case state.Uploaded == nil:
			return refuse(texts.Of("sites_tls.nothing_uploaded"))
		case !s.now().Before(state.Uploaded.NotAfter):
			return refuse(texts.Of("sites_tls.uploaded_expired"))
		}
		fingerprint = state.Uploaded.Fingerprint
	}
	title, changed, err := s.storeTLSMode(r, site, mode)
	if err == nil && fingerprint != "" {
		s.audit(r, visitOf(r).session.Login, "tls.use", name, "SHA-256 "+fingerprint)
	}
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}

func (s *server) storeTLSMode(r *http.Request, site store.Site, mode tlsMode) (title string, changed store.Site, err error) {
	title = mode.title + site.Spec.Domain.String()
	changed, err = s.updateSettings(r, site, func(spec *api.SiteSpec) { spec.TLS.Mode = mode.Value }, title)
	return title, changed, err
}

// typedCertificate returns the certificate of an upload, to be shown again.
func typedCertificate(r *http.Request) string {
	typed := r.PostForm.Get("certificate")
	// People also paste the key here.
	if strings.Contains(typed, "CERTIFICATE") && !strings.Contains(typed, "PRIVATE") {
		return typed
	}
	return ""
}

// prepareUpload checks everything about an upload except the code, and whether nginx takes the
// certificate, which only the upload itself finds out. The form says what happens.
func (s *server) prepareUpload(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	tab := tlsTab{Uploading: true, Typed: typedCertificate(r), Errors: map[string]texts.Text{}}
	if refused, err := s.refuseTLSForm(w, r, site, tab); refused || err != nil {
		return "", false, err
	}
	if modeOf(site.Spec) != api.TLSCustom && s.networkOpens(r.Context(), site, site.Spec) != "" { // which has the site applied
		return "", false, s.renderTLS(w, r, http.StatusConflict, site, opensNetworkFirst, tab)
	}
	for field, missing := range map[string]texts.Text{"certificate": texts.Of("sites_tls.paste_certificate"), "key": texts.Of("sites_tls.paste_key")} {
		if strings.TrimSpace(r.PostForm.Get(field)) == "" {
			tab.Errors[field] = missing
		}
	}
	if len(tab.Errors) > 0 {
		return "", false, s.renderTLS(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	upload := api.TLSUpload{Domain: site.Spec.Domain, Certificate: r.PostForm.Get("certificate"), Key: r.PostForm.Get("key")}
	res, err := callAgentWithin[api.TLSUploaded](r.Context(), s, uploadCheckTimeout, api.OpTLSCheck, upload)
	var reported *rpc.Error
	refused := func(status int, notice texts.Text) (string, bool, error) {
		s.audit(r, visitOf(r).session.Login, api.OpTLSUpload, site.Spec.Domain.String(), "refused")
		return "", false, s.renderTLS(w, r, status, site, notice, tab)
	}
	switch {
	case errors.As(err, &reported):
		return refused(http.StatusUnprocessableEntity, texts.Of("sites_tls.not_accepted", "reason", sentence(errors.New(reported.Message))))
	case err != nil:
		return "", false, s.renderTLS(w, r, http.StatusServiceUnavailable, site, texts.Of("sites_tls.not_checked_no_answer"), tab)
	case res.Refusal != "":
		tab.Errors = map[string]texts.Text{res.Field: texts.Verbatim(res.Refusal)}
		return refused(http.StatusUnprocessableEntity, nil)
	}
	return "This uploads a certificate for " + site.Spec.Domain.String() + ".", true, nil
}

// askUploadAgain shows the form again if the code is missing or wrong.
func (s *server) askUploadAgain(w http.ResponseWriter, r *http.Request, status int, codeError string) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderTLS(w, r, status, site, nil, tlsTab{
		Uploading: true, Typed: typedCertificate(r), CodeError: codeError, Errors: map[string]texts.Text{"key": texts.Of("sites_tls.paste_key_again")},
	})
}

// uploadCertificate runs after prepareUpload and with a valid code. It gives a certificate and
// its key to the agent, directly: what goes through the job queue is stored. The key is never
// shown, stored or logged here, and has to be entered again after any mistake.
func (s *server) uploadCertificate(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	upload := api.TLSUpload{Domain: site.Spec.Domain, Certificate: r.PostForm.Get("certificate"), Key: r.PostForm.Get("key")}
	r.PostForm.Del("key")
	tab := tlsTab{Uploading: true, Typed: typedCertificate(r)}
	if refused, err := s.refuseTLSForm(w, r, site, tab); refused || err != nil {
		return err
	}
	name, login := site.Spec.Domain.String(), visitOf(r).session.Login
	ctx, cancel := context.WithTimeout(r.Context(), uploadTimeout)
	defer cancel()
	res, err := rpc.Call[api.TLSUpload, api.TLSUploaded](ctx, s.Agent, api.OpTLSUpload, upload, nil)
	var reported *rpc.Error
	switch {
	case errors.As(err, &reported):
		s.audit(r, login, api.OpTLSUpload, name, "refused")
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, texts.Of("sites_tls.kept_the_old_one", "reason", sentence(errors.New(reported.Message))), tab)
	case errors.Is(err, rpc.ErrNotConnected):
		s.Log.Warn("a certificate was not uploaded", "site", name, "error", err)
		s.audit(r, login, api.OpTLSUpload, name, "not sent")
		return s.renderTLS(w, r, http.StatusServiceUnavailable, site, texts.Of("sites_tls.not_sent"), tab)
	case err != nil:
		s.Log.Warn("the outcome of an upload is unknown", "site", name, "error", err)
		s.audit(r, login, api.OpTLSUpload, name, "unknown")
		return s.renderTLS(w, r, http.StatusBadGateway, site, texts.Of("sites_tls.maybe_in_use"), tab)
	case res.Refusal != "":
		s.audit(r, login, api.OpTLSUpload, name, "refused")
		tab.Errors = map[string]texts.Text{res.Field: texts.Verbatim(res.Refusal)}
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	s.audit(r, login, api.OpTLSUpload, name, "ok, SHA-256 "+res.Certificate.Fingerprint)
	if modeOf(site.Spec) == api.TLSCustom {
		http.Redirect(w, r, fmt.Sprintf("/sites/%d/tls?uploaded=1", site.ID), http.StatusSeeOther)
		return nil
	}
	// The server uses it already. The settings have to say so as well, or the next
	// change of the site brings the previous certificate back.
	mode := tlsModes[slices.IndexFunc(tlsModes, func(m tlsMode) bool { return m.Value == api.TLSCustom })]
	title, changed, err := s.storeTLSMode(r, site, mode)
	if err == nil {
		return s.siteJob(w, r, api.OpSiteApply, title, changed, nil)
	}
	s.audit(r, login, api.OpTLSUpload, name, "accepted, but not stored")
	why := texts.Of("sites_tls.accepted_not_stored")
	switch {
	case errors.Is(err, store.ErrSiteChanged):
		why = texts.Of("sites_tls.accepted_changed")
	case errors.Is(err, store.ErrSiteBusy):
		why = texts.Of("sites_tls.accepted_busy")
	default:
		s.Log.Error("the mode of a certificate was not stored", "site", name, "error", err)
	}
	if site, err = s.siteOf(r); err != nil {
		return err
	}
	return s.renderTLS(w, r, http.StatusConflict, site, why, tlsTab{})
}
