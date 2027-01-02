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
	"github.com/robsonek/simple-panel/internal/ident"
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
	title       func(site ident.Domain) texts.Text // of the job
}

var tlsModes = []tlsMode{
	{api.TLSLetsEncrypt, texts.Of("sites_tls.lets_encrypt"), texts.Of("sites_tls.lets_encrypt_hint"), func(site ident.Domain) texts.Text { return texts.Of("titles.tls_lets_encrypt", "site", site) }},
	{api.TLSCustom, texts.Of("sites_tls.own"), texts.Of("sites_tls.own_hint"), func(site ident.Domain) texts.Text { return texts.Of("titles.tls_uploaded", "site", site) }},
	{api.TLSSelfSigned, texts.Of("sites_tls.self_signed"), texts.Of("sites_tls.self_signed_hint"), func(site ident.Domain) texts.Text { return texts.Of("titles.tls_self_signed", "site", site) }},
}

// modeName is what a mode is called.
func modeName(mode string) texts.Text {
	if i := slices.IndexFunc(tlsModes, func(m tlsMode) bool { return m.Value == mode }); i >= 0 {
		return tlsModes[i].Label
	}
	return texts.Verbatim(mode) // of an agent that knows more
}

// modeOf returns the mode of a site, see api.TLSSpec.
func modeOf(spec api.SiteSpec) string {
	if spec.TLS.Mode == "" {
		return api.TLSSelfSigned
	}
	return spec.TLS.Mode
}

// tlsStates returns everything that is known to be wrong with the certificate of a site or with its renewal, what is worst
// first, so that nothing that is also true hides it. The tab and the overview say it with these words. "Valid" is what is
// left if there is nothing: the server has told so, each of the names is covered, those of the server and those that the
// panel has, and the time is right. The last one can have no label: it says until when a certificate is valid nevertheless.
func tlsStates(state api.TLSState, err error, names []string, now time.Time) (states []tabState) {
	const quiet, good, doubt, bad = "status-secondary", "status-green", "status-orange", "status-red"
	add := func(is bool, label texts.Text, class string, text texts.Text) {
		if is {
			states = append(states, tabState{statusLabel{label, class}, text})
		}
	}
	cert, ordered := state.Certificate, state.Mode == api.TLSLetsEncrypt
	switch {
	case err != nil:
		add(true, texts.Of("sites_tls.not_known"), quiet, texts.Of("sites_tls.no_answer", "reason", aboutAgent(err)))
		return states
	case cert == nil && len(state.Names) == 0: // the server has at least one name of each of its sites
		add(true, texts.Of("sites_tls.not_known"), quiet, texts.Of("sites_tls.not_there"))
		return states
	}
	failed := ordered && state.Error != ""
	inTheWay := ordered && slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return n.Problem != "" })
	addOrders := func() {
		var lacks []texts.Text
		for _, n := range state.Names {
			if ordered && n.NoCloudflare {
				lacks = append(lacks, texts.Verbatim(n.Name))
			}
		}
		add(len(lacks) > 0, texts.Of("sites_tls.no_cloudflare"), doubt, texts.Of("sites_tls.no_cloudflare_for", "names", atMost(lacks)))
		add(failed, texts.Of("sites_tls.failed"), doubt, texts.Of("sites_tls.order_has_failed"))
		add(inTheWay, texts.Of("sites_tls.in_the_way"), doubt, texts.Of("sites_tls.name_in_the_way"))
	}
	if cert == nil {
		add(true, texts.Of("sites_tls.missing"), bad, texts.Of("sites_tls.unreadable"))
		addOrders()
		return states
	}
	if cert.Source == api.TLSSelfSigned {
		label := texts.Of("sites_tls.self_signed")
		add(ordered, label, doubt, texts.Of("sites_tls.waits_for_order"))
		add(state.Mode == api.TLSCustom, label, doubt, texts.Of("sites_tls.self_signed_not_own"))
		add(!ordered && state.Mode != api.TLSCustom, label, quiet, texts.Of("sites_tls.self_signed_chosen"))
		addOrders()
		return states
	}

	own, over, early, left := cert.Source == api.TLSCustom, !now.Before(cert.NotAfter), now.Before(cert.NotBefore), cert.NotAfter.Sub(now)
	missing := uncoveredNames(state, names)
	add(over, texts.Of("sites_tls.expired"), bad, texts.Of("sites_tls.expired_at", "time", cert.NotAfter))
	add(early, texts.Of("sites_tls.too_early"), bad, texts.Of("sites_tls.valid_from", "time", cert.NotBefore))
	for _, warning := range state.Warnings {
		// Its first one is about names, which the next state says, also of those that only the panel has.
		if len(missing) == 0 || !strings.HasPrefix(warning, "The certificate is not for ") {
			add(true, texts.Of("sites_tls.warned"), doubt, texts.FromAgent(sentenceEnd(oneLine(warning))))
		}
	}
	add(len(missing) > 0, texts.Of("sites_tls.incomplete"), doubt, texts.Of("sites_tls.not_for", "names", atMost(missing)))
	// certbot renews once a third of the time is left, and tries twice a day.
	soon, late := left < expiresSoon, left < cert.NotAfter.Sub(cert.NotBefore)/3-renewalPatience
	add(!over && soon && own, texts.Of("sites_tls.expires_soon"), doubt, texts.Of("sites_tls.own_ends", "time", cert.NotAfter))
	add(!over && soon && !own, texts.Of("sites_tls.expires_soon"), doubt, texts.Of("sites_tls.not_renewed", "time", cert.NotAfter))
	add(!over && !soon && late && !own, texts.Of("sites_tls.overdue"), doubt, texts.Of("sites_tls.not_renewed", "time", cert.NotAfter))
	addOrders()
	switch {
	case len(states) == 0 && own:
		add(true, texts.Of("sites_tls.valid"), good, texts.Of("sites_tls.own_valid", "time", cert.NotAfter))
	case len(states) == 0:
		add(true, texts.Of("sites_tls.valid"), good, texts.Of("sites_tls.order_valid", "time", cert.NotAfter))
	case over || soon: // that has the time already
	case own:
		add(true, nil, "", texts.Of("sites_tls.own_until", "time", cert.NotAfter))
	case !late:
		add(true, nil, "", texts.Of("sites_tls.order_until", "time", cert.NotAfter))
	}
	return states
}

// uncoveredNames returns the names for which the certificate is not, of those that the server has for the site and of those
// of the panel.
func uncoveredNames(state api.TLSState, names []string) (missing []texts.Text) {
	covered := func(name string) bool {
		return slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return n.Name == name && n.Covered })
	}
	for _, n := range state.Names {
		if !slices.Contains(names, n.Name) {
			names = append(slices.Clip(names), n.Name)
		}
	}
	for _, name := range names {
		if !covered(name) {
			missing = append(missing, texts.Verbatim(name))
		}
	}
	return missing
}

// namesOfSite returns all names of a site, the domain first.
func namesOfSite(spec api.SiteSpec) []string {
	var names []string
	for _, name := range spec.Names() {
		names = append(names, name.String())
	}
	return names
}

// tlsNameRow is a name of the site while not all of them are in order.
type tlsNameRow struct {
	Name   string
	Rename bool // it is what the site is called, and something is wrong with it
	statusLabel
	Notes []texts.Text
}

// nameRows says how each name does with Let's Encrypt, or returns nil if there is nothing to say about any of them. names
// are those of the panel, of which the server can lack some until a job has succeeded.
func nameRows(state api.TLSState, names []string) (rows []tlsNameRow) {
	inOrder := true
	for _, n := range state.Names {
		row := tlsNameRow{Name: n.Name}
		notes := []string{n.Problem, n.Advice, n.Warning}
		switch {
		case n.NoCloudflare: // which its warning says as well
			row.statusLabel, notes = statusLabel{texts.Of("sites_tls.no_cloudflare"), "status-orange"}, notes[:2]
			row.Notes = append(row.Notes, texts.Of("sites_tls.no_cloudflare_note"))
		case n.Covered:
			row.statusLabel = statusLabel{texts.Of("sites_tls.covered"), "status-green"}
		case n.Problem != "":
			row.statusLabel = statusLabel{texts.Of("sites_tls.not_possible"), "status-orange"}
		case state.Checked.IsZero():
			row.statusLabel = statusLabel{texts.Of("sites_tls.not_checked"), "status-secondary"}
		default:
			row.statusLabel = statusLabel{texts.Of("sites_tls.name_missing"), "status-orange"}
		}
		for _, note := range notes {
			if note != "" {
				row.Notes = append(row.Notes, texts.FromAgent(sentenceEnd(oneLine(note))))
			}
		}
		row.Rename = n.Name == names[0] && (n.Problem != "" || n.NoCloudflare)
		inOrder = inOrder && n.Covered && len(row.Notes) == 0
		rows = append(rows, row)
	}
	for _, name := range names {
		if !slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return n.Name == name }) {
			inOrder = false
			rows = append(rows, tlsNameRow{Name: name, statusLabel: statusLabel{texts.Of("sites_tls.only_here"), "status-orange"}})
		}
	}
	if inOrder {
		return nil
	}
	return rows
}

// tlsTab is the data of the Certificate tab.
type tlsTab struct {
	Now       []tabState // about the certificate, the worst first
	State     api.TLSState
	Names     []tlsNameRow
	Orders    bool       // a name is missing, so the agent goes on ordering
	Stalled   bool       // but it has not looked for longer than it should
	Done      texts.Text // a moment ago, if the site uses the certificate, see wasDone
	Mode      string
	Chosen    texts.Text // the mode in the settings, and what the server has if that is another one
	Modes     []tlsMode
	Choosing  bool                  // the form for the mode comes back
	HSTS      bool                  // the box for it, see api.TLSSpec
	Idle      bool                  // it is on, but browsers are not told now, because http does not lead to https
	Switching bool                  // the form for it comes back
	Uploading bool                  // the form for an upload comes back
	Present   texts.Text            // what was uploaded before, nil if that is not known
	Errors    map[string]texts.Text // by field
	Typed     string                // the certificate of an upload that was refused
	CodeError texts.Text            // of the code in that form
	Unstored  bool                  // the server uses an uploaded certificate, but the settings do not say so
	Resend    bool                  // the forms can be sent again although a job runs
	Locked    texts.Text            // why the forms cannot be used, see lockReason
	Blocked   texts.Text            // why nothing can be uploaded, or nil
	Opens     []texts.Text          // what the job of an upload also opens
	Read      string                // says that this was read, see questionID
}

// InUse reports whether the site has the uploaded certificate.
func (t tlsTab) InUse() bool {
	c, uploaded := t.State.Certificate, t.State.Uploaded
	return c != nil && uploaded != nil && c.Source == api.TLSCustom && c.Fingerprint == uploaded.Fingerprint
}

// Partly reports whether http leads to https only at some names, those in the certificate.
func (t tlsTab) Partly() bool {
	return t.State.Redirect && !allCovered(t.State)
}

// allCovered reports whether the certificate is for every name that the server has for the site.
func allCovered(state api.TLSState) bool {
	return len(state.Names) > 0 && !slices.ContainsFunc(state.Names, func(n api.TLSName) bool { return !n.Covered })
}

// CanOrder reports whether the server gets certificates from Let's Encrypt for
// the site, also if the present one is missing.
func (t tlsTab) CanOrder() bool { return t.State.Mode == api.TLSLetsEncrypt }

func (s *server) renderTLS(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, tab tlsTab) error {
	s.askTLS(r.Context(), site, &tab)
	switch {
	case tab.Mode != "":
	case tab.Unstored:
		tab.Mode = api.TLSCustom
	default:
		tab.Mode = modeOf(site.Spec)
	}
	if !tab.Switching {
		tab.HSTS = site.Spec.TLS.HSTS
	}
	tab.Modes, tab.Locked = tlsModes, s.lockReason(r.Context(), site)
	if !tab.InUse() {
		tab.Done = nil // or it is not known, and the page says it once it is
	}
	if err := s.renderSite(w, r, status, "sites_tls", site, notice, tab); err != nil {
		return err
	}
	if tab.Done != nil {
		s.wasSaid(w, r)
	}
	return nil
}

// askTLS has the agent say how the certificate is, for the tab and for the overview.
func (s *server) askTLS(ctx context.Context, site store.Site, tab *tlsTab) {
	state, err := callAgent[api.TLSState](ctx, s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
	// A certificate that somebody has uploaded says what he likes, and so does whoever has refused an order.
	state.Error = oneLine(state.Error)
	if cert := state.Certificate; cert != nil {
		cert.Issuer = oneLine(cert.Issuer)
		for i, name := range cert.Names {
			cert.Names[i] = oneLine(name)
		}
	}
	tab.Idle = err == nil && site.Spec.TLS.HSTS && !state.Redirect && site.Status() != store.SiteWorking
	names := namesOfSite(site.Spec)
	tab.State, tab.Now = state, tlsStates(state, err, names, s.now())
	tab.Names = nameRows(state, names)
	tab.Orders = !allCovered(state)
	pause := checksPause
	if state.Error != "" { // it waits for up to a day then, and says until when only as long as that is ahead
		pause += day
	}
	// It only looks while a name is missing or something was wrong with one at the last look, so after a change of the site it can have been long ago.
	changing := site.Status() == store.SiteWorking || s.now().Sub(site.Job.FinishedAt) < checksPause
	tab.Stalled = !changing && state.Next.IsZero() && !state.Checked.IsZero() && s.now().Sub(state.Checked) > pause
	switch {
	case err != nil:
		// Perhaps nothing may be sent, and nothing could be done with it anyway.
		tab.Blocked = texts.Of("sites_tls.blocked_no_answer", "reason", aboutAgent(err))
	case state.UploadsBlocked != "":
		tab.Blocked = texts.FromAgent(state.UploadsBlocked)
	}
	switch up := state.Uploaded; {
	case err != nil: // then nobody knows
	case up == nil:
		tab.Present = texts.Of("sites_tls.upload_none")
	case !s.now().Before(up.NotAfter):
		tab.Present = texts.Of("sites_tls.upload_expired", "time", up.NotAfter)
	default:
		tab.Present = texts.Of("sites_tls.upload_there", "time", up.NotAfter)
	}
	// After an upload whose outcome was unknown or could not be stored.
	tab.Unstored = err == nil && state.Mode == api.TLSCustom && modeOf(site.Spec) != api.TLSCustom && site.Status() != store.SiteWorking
	if tab.Chosen = modeName(modeOf(site.Spec)); err == nil && state.Mode != "" && state.Mode != modeOf(site.Spec) {
		tab.Chosen = texts.Of("sites_tls.server_differs", "mode", tab.Chosen, "other", modeName(state.Mode))
	}
}

func (s *server) siteTLSPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	note, giveBack := s.wasDone(r)
	defer giveBack()
	return s.renderTLS(w, r, http.StatusOK, site, nil, tlsTab{Done: note})
}

// orderCertificate has the agent look at the DNS and order a certificate if it can.
// That is no change of the site, so its status does not depend on the job. A second
// click, for example in another tab, leads to the job of the first one, because each
// order that fails counts at Let's Encrypt.
func (s *server) orderCertificate(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if site.Status() == store.SiteWorking {
		return siteBusy()
	}
	return s.startJobOnce(w, r, api.OpTLSIssue, api.SiteRef{Domain: site.Spec.Domain}, texts.Of("titles.tls_check", "site", site.Spec.Name()))
}

// refuseTLSForm answers a form of the tab that cannot be used now. It returns
// false if it can.
func (s *server) refuseTLSForm(w http.ResponseWriter, r *http.Request, site store.Site, tab tlsTab) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderTLS(w, r, http.StatusConflict, site, texts.Of("common.site_changed_meanwhile"), tlsTab{})
	case site.Status() == store.SiteWorking:
		tab.Resend = true
		return true, s.renderTLS(w, r, http.StatusConflict, site, texts.Of("common.site_busy_nothing_saved"), tab)
	case s.lockReason(r.Context(), site) != nil:
		return true, s.renderTLS(w, r, http.StatusConflict, site, nil, tab)
	}
	return false, nil
}

// chosenMode reads the form for another certificate. fingerprint is that of an uploaded one. ok is false if it has answered.
func (s *server) chosenMode(w http.ResponseWriter, r *http.Request) (site store.Site, mode tlsMode, fingerprint string, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	tab := tlsTab{Mode: r.PostForm.Get("mode"), Choosing: true}
	if refused, err := s.refuseTLSForm(w, r, site, tab); refused || err != nil {
		return site, mode, "", false, err
	}
	refuse := func(reason texts.Text) (store.Site, tlsMode, string, bool, error) {
		tab.Errors = map[string]texts.Text{"mode": reason}
		return site, mode, "", false, s.renderTLS(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	i := slices.IndexFunc(tlsModes, func(m tlsMode) bool { return m.Value == tab.Mode })
	if i < 0 {
		return refuse(texts.Of("sites_tls.choose"))
	}
	if mode = tlsModes[i]; mode.Value == api.TLSCustom {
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
	return site, mode, fingerprint, true, nil
}

// prepareTLSMode asks before a site gets another certificate, and takes a code for that: with a self-signed one, which it also has
// until Let's Encrypt has given one, http does not lead to https, and the key of an uploaded one can be lost. Only from a self-signed
// one to Let's Encrypt nothing gets worse. What the server has counts and not the panel, which does not hear of an upload whose answer
// was lost. If the agent does not say it, it takes a code as well.
func (s *server) prepareTLSMode(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	_, mode, _, ok, err := s.chosenMode(w, r)
	if !ok {
		return nil, false, err
	}
	return s.askAboutSettings(r, func(site store.Site) texts.Text {
		var now string
		if state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain}); err == nil {
			now = state.Mode
		}
		switch {
		case mode.Value == now || mode.Value == api.TLSLetsEncrypt && now == api.TLSSelfSigned:
			return nil
		case mode.Value == api.TLSLetsEncrypt:
			return texts.Of("sites_tls.ask_lets_encrypt", "site", site.Spec.Name())
		case mode.Value == api.TLSCustom:
			return texts.Of("sites_tls.ask_uploaded", "site", site.Spec.Name())
		}
		return texts.Of("sites_tls.ask_self_signed", "site", site.Spec.Name())
	})
}

// changeTLSMode runs after prepareTLSMode.
func (s *server) changeTLSMode(w http.ResponseWriter, r *http.Request) error {
	site, mode, fingerprint, ok, err := s.chosenMode(w, r)
	if !ok {
		return err
	}
	title, changed, err := s.storeTLSMode(r, site, mode)
	if err == nil && fingerprint != "" {
		s.audit(r, visitOf(r).session.Login, "tls.use", site.Spec.Name().String(), "SHA-256 "+fingerprint)
	}
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}

// prepareHSTS takes a code to turn it off.
func (s *server) prepareHSTS(_ http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	return s.askAboutSettings(r, func(site store.Site) texts.Text {
		if !site.Spec.TLS.HSTS || r.PostForm.Has("hsts") {
			return nil
		}
		return texts.Of("sites_tls.ask_hsts_ends", "site", site.Spec.Name())
	})
}

// changeHSTS turns on or off that browsers open the site only over https.
func (s *server) changeHSTS(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	on := r.PostForm.Has("hsts")
	if refused, err := s.refuseTLSForm(w, r, site, tlsTab{HSTS: on, Switching: true}); refused || err != nil {
		return err
	}
	title := texts.Of("titles.tls_hsts_off", "site", site.Spec.Name())
	if on {
		title = texts.Of("titles.tls_hsts_on", "site", site.Spec.Name())
	}
	changed, err := s.updateSite(r, site, func(spec *api.SiteSpec) { spec.TLS.HSTS = on }, title)
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}

func (s *server) storeTLSMode(r *http.Request, site store.Site, mode tlsMode) (title texts.Text, changed store.Site, err error) {
	title = mode.title(site.Spec.Name())
	changed, err = s.updateSite(r, site, func(spec *api.SiteSpec) { spec.TLS.Mode = mode.Value }, title)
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
func (s *server) prepareUpload(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, false, err
	}
	tab := tlsTab{Uploading: true, Typed: typedCertificate(r), Errors: map[string]texts.Text{}}
	if refused, err := s.refuseTLSForm(w, r, site, tab); refused || err != nil {
		return nil, false, err
	}
	opens, description := s.uploadOpens(r.Context(), site)
	tab.say(r, opens, description) // also if the form comes back for another reason
	if unread(r, opens, description) {
		if r.PostForm.Get(confirmPasskeyField) == beginPasskey { // the script sends the form then
			askBrowser(w, []byte(`{"ask":true}`))
			return nil, false, nil
		}
		return nil, false, s.renderTLS(w, r, http.StatusConflict, site, texts.Of("common.also_opens"), tab)
	}
	for field, missing := range map[string]texts.Text{"certificate": texts.Of("sites_tls.paste_certificate"), "key": texts.Of("sites_tls.paste_key")} {
		if strings.TrimSpace(r.PostForm.Get(field)) == "" {
			tab.Errors[field] = missing
		}
	}
	if len(tab.Errors) > 0 {
		return nil, false, s.renderTLS(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	upload := api.TLSUpload{Domain: site.Spec.Domain, Certificate: r.PostForm.Get("certificate"), Key: r.PostForm.Get("key")}
	res, err := callAgentWithin[api.TLSUploaded](r.Context(), s, uploadCheckTimeout, api.OpTLSCheck, upload)
	var reported *rpc.Error
	refused := func(status int, notice texts.Text) (texts.Text, bool, error) {
		s.audit(r, visitOf(r).session.Login, api.OpTLSUpload, site.Spec.Name().String(), "refused")
		return nil, false, s.renderTLS(w, r, status, site, notice, tab)
	}
	switch {
	case errors.As(err, &reported):
		return refused(http.StatusUnprocessableEntity, texts.Of("sites_tls.not_accepted", "reason", texts.FromAgent(sentence(errors.New(reported.Message)))))
	case err != nil:
		return nil, false, s.renderTLS(w, r, http.StatusServiceUnavailable, site, texts.Of("sites_tls.not_checked_no_answer"), tab)
	case res.Refusal != "":
		tab.Errors = map[string]texts.Text{res.Field: texts.FromAgent(res.Refusal)}
		return refused(http.StatusUnprocessableEntity, nil)
	}
	return description, true, nil
}

// uploadOpens says what else an upload opens, and with what the form says that this was read. Unless the site uses an uploaded
// certificate already, its settings are applied.
func (s *server) uploadOpens(ctx context.Context, site store.Site) (opens []texts.Text, description texts.Text) {
	if modeOf(site.Spec) != api.TLSCustom {
		opens = s.opensOnServer(ctx, site, site.Spec, nil)
	}
	return opens, texts.Lines(append([]texts.Text{texts.Of("sites_tls.ask_upload", "site", site.Spec.Name())}, opens...)...)
}

// say has the form for an upload show what else it opens, and send that this was read, each time that it comes back.
func (tab *tlsTab) say(r *http.Request, opens []texts.Text, description texts.Text) {
	if len(opens) > 0 {
		tab.Opens, tab.Read = opens, readID(r, description)
	}
}

// askUploadAgain shows the form again if the code is missing or wrong.
func (s *server) askUploadAgain(w http.ResponseWriter, r *http.Request, status int, codeError texts.Text) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	tab := tlsTab{
		Uploading: true, Typed: typedCertificate(r), CodeError: codeError, Errors: map[string]texts.Text{"key": texts.Of("sites_tls.paste_key_again")},
	}
	opens, description := s.uploadOpens(r.Context(), site)
	tab.say(r, opens, description)
	return s.renderTLS(w, r, status, site, nil, tab)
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
	name, login := site.Spec.Name().String(), visitOf(r).session.Login
	ctx, cancel := context.WithTimeout(r.Context(), uploadTimeout)
	defer cancel()
	res, err := rpc.Call[api.TLSUpload, api.TLSUploaded](ctx, s.Agent, api.OpTLSUpload, upload, nil)
	if err != nil || res.Refusal != "" { // the form comes back
		opens, description := s.uploadOpens(r.Context(), site)
		tab.say(r, opens, description)
	}
	var reported *rpc.Error
	switch {
	case errors.As(err, &reported):
		s.audit(r, login, api.OpTLSUpload, name, "refused")
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, texts.Of("sites_tls.kept_the_old_one", "reason", texts.FromAgent(sentence(errors.New(reported.Message)))), tab)
	case errors.Is(err, rpc.ErrNotConnected):
		s.Log.Warn("a certificate was not uploaded", "site", name, "error", err)
		s.audit(r, login, api.OpTLSUpload, name, "not sent")
		return s.renderTLS(w, r, http.StatusServiceUnavailable, site, texts.Of("common.nothing_sent"), tab)
	case err != nil:
		s.Log.Warn("the outcome of an upload is unknown", "site", name, "error", err)
		s.audit(r, login, api.OpTLSUpload, name, "unknown")
		return s.renderTLS(w, r, http.StatusBadGateway, site, texts.Of("sites_tls.maybe_in_use"), tab)
	case res.Refusal != "":
		s.audit(r, login, api.OpTLSUpload, name, "refused")
		tab.Errors = map[string]texts.Text{res.Field: texts.FromAgent(res.Refusal)}
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	s.audit(r, login, api.OpTLSUpload, name, "ok, SHA-256 "+res.Certificate.Fingerprint)
	if modeOf(site.Spec) == api.TLSCustom {
		s.sayOnce(w, r, visitOf(r).session.ID(), fmt.Sprintf("/sites/%d/tls", site.ID), texts.Of("sites_tls.new_in_use"))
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
