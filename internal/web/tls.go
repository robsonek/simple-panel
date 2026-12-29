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
)

// tlsMode is a choice for the certificate of a site.
type tlsMode struct{ Value, Label, Hint, title string }

var tlsModes = []tlsMode{
	{api.TLSLetsEncrypt, "Let's Encrypt", "Free and trusted by all browsers. The panel orders and renews it by itself, for all names whose DNS leads to this server.", "Use Let's Encrypt for "},
	{api.TLSCustom, "Your own certificate", "One that you upload below, and again before it expires.", "Use the uploaded certificate for "},
	{api.TLSSelfSigned, "Self-signed", "Encrypted as well, but browsers warn about it. For tests, or behind a proxy that does not mind.", "Use a self-signed certificate for "},
}

// modeOf returns the mode of a site. An empty one is that of sites from before
// there was a choice.
func modeOf(spec api.SiteSpec) string {
	if spec.TLS.Mode == "" {
		return api.TLSSelfSigned
	}
	return spec.TLS.Mode
}

// tlsSummary is the state of a certificate in one sentence.
type tlsSummary struct {
	Label, Class string // as for the status of a job
	Text         string
	Site         int64 // for a link to the tab
}

func summarizeTLS(state api.TLSState, err error, now time.Time) tlsSummary {
	cert := state.Certificate
	switch {
	case err != nil:
		return tlsSummary{Label: "Unknown", Class: "status-secondary", Text: agentProblem(err) + " The state of the certificate is therefore not known."}
	case cert == nil:
		return tlsSummary{Label: "Unknown", Class: "status-secondary", Text: "The site does not exist on the server, so it has no certificate."}
	case cert.Source == api.TLSSelfSigned && state.Mode == api.TLSLetsEncrypt:
		return tlsSummary{Label: "Self-signed", Class: "status-orange", Text: "No certificate from Let's Encrypt yet, so browsers warn about https. The site works over http meanwhile."}
	case cert.Source == api.TLSSelfSigned:
		return tlsSummary{Label: "Self-signed", Class: "status-secondary", Text: "The site has a self-signed certificate, so browsers warn about https."}
	case !now.Before(cert.NotAfter):
		return tlsSummary{Label: "Expired", Class: "status-red", Text: "The certificate expired on " + cert.NotAfter.UTC().Format("2 Jan 2006, 15:04 UTC") + ", so browsers warn about https."}
	}
	complete := true
	for _, name := range state.Names {
		complete = complete && name.Covered
	}
	own := cert.Source == api.TLSCustom
	switch {
	case cert.NotAfter.Sub(now) < expiresSoon:
		text := "The certificate expires on " + cert.NotAfter.UTC().Format("2 Jan 2006, 15:04 UTC")
		if own {
			return tlsSummary{Label: "Expires soon", Class: "status-orange", Text: text + ". Upload a new one before that."}
		}
		return tlsSummary{Label: "Expires soon", Class: "status-orange", Text: text + " and was not renewed yet, although it should have been."}
	case own:
		return tlsSummary{Label: "Your certificate", Class: "status-green", Text: "The site has the certificate that you uploaded. It expires on " + cert.NotAfter.UTC().Format("2 Jan 2006, 15:04 UTC") + ", and nobody renews it but you."}
	case !complete:
		return tlsSummary{Label: "Incomplete", Class: "status-orange", Text: "The certificate from Let's Encrypt does not cover all names of the site yet."}
	}
	return tlsSummary{Label: "Trusted", Class: "status-green", Text: "The certificate from Let's Encrypt covers all names of the site and is renewed by itself."}
}

// tlsTab is the data of the Certificate tab.
type tlsTab struct {
	Summary   tlsSummary
	State     api.TLSState
	Uploaded  bool // a moment ago
	Mode      string
	Modes     []tlsMode
	Errors    map[string]string // by field
	Typed     string            // the certificate of an upload that was refused
	CodeError string            // of the code in that form
	Unstored  bool              // the server uses an uploaded certificate, but the settings do not say so
	Resend    bool              // the forms can be sent again although a job runs
	Locked    string            // why the forms cannot be used, see lockReason
	Blocked   string            // why nothing can be uploaded
	Opens     []string          // what the job of an upload also opens
	Read      string            // says that this was read, see questionID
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

func (s *server) renderTLS(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string, tab tlsTab) error {
	state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
	tab.State, tab.Summary = state, summarizeTLS(state, err, s.now())
	tab.Modes = tlsModes
	tab.Blocked = state.UploadsBlocked
	if err != nil {
		// Perhaps nothing may be sent, and nothing could be done with it anyway.
		tab.Blocked = agentProblem(err) + " Nothing can be uploaded until it answers."
	}
	// After an upload whose outcome was unknown or could not be stored.
	tab.Unstored = err == nil && state.Mode == api.TLSCustom && modeOf(site.Spec) != api.TLSCustom && site.Status() != store.SiteWorking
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
	return s.renderTLS(w, r, http.StatusOK, site, "", tlsTab{Uploaded: r.Form.Has("uploaded")})
}

// siteTLSSummary is for the overview, which loads it separately, because the agent
// may take its time.
func (s *server) siteTLSSummary(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
	summary := summarizeTLS(state, err, s.now())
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
		return true, s.renderTLS(w, r, http.StatusConflict, site, "This site was changed meanwhile, so nothing was done. This is its current state.", tlsTab{})
	case site.Status() == store.SiteWorking:
		tab.Resend = true
		return true, s.renderTLS(w, r, http.StatusConflict, site, busyNotice, tab)
	case s.lockReason(r.Context(), site) != "":
		return true, s.renderTLS(w, r, http.StatusConflict, site, "", tab)
	}
	return false, nil
}

func (s *server) changeTLSMode(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	tab := tlsTab{Mode: r.PostForm.Get("mode")}
	if refused, err := s.refuseTLSForm(w, r, site, tab); refused || err != nil {
		return err
	}
	refuse := func(reason string) error {
		tab.Errors = map[string]string{"mode": reason}
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, "", tab)
	}
	i := slices.IndexFunc(tlsModes, func(m tlsMode) bool { return m.Value == tab.Mode })
	if i < 0 {
		return refuse("Choose what the site is to use.")
	}
	mode := tlsModes[i]
	name, fingerprint := site.Spec.Domain.String(), ""
	if mode.Value == api.TLSCustom {
		state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
		switch {
		case err != nil:
			return refuse(agentProblem(err))
		case state.Uploaded == nil:
			return refuse("There is no certificate of yours on the server. Upload one below. The site uses it then.")
		case !s.now().Before(state.Uploaded.NotAfter):
			return refuse("Your certificate on the server has expired, so browsers would refuse the site. Upload a new one below.")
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
func (s *server) prepareUpload(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	tab := tlsTab{Typed: typedCertificate(r), Errors: map[string]string{}}
	if refused, err := s.refuseTLSForm(w, r, site, tab); refused || err != nil {
		return "", false, err
	}
	opens, description := s.uploadOpens(r.Context(), site)
	if unread(r, opens, description) {
		if r.PostForm.Get(confirmPasskeyField) == beginPasskey { // the script sends the form then
			askBrowser(w, []byte(`{"ask":true}`))
			return "", false, nil
		}
		tab.Opens, tab.Read = opens, questionID(description)
		return "", false, s.renderTLS(w, r, http.StatusConflict, site, texts.InEnglish(texts.Of("common.also_opens")), tab)
	}
	for field, missing := range map[string]string{"certificate": "Paste the certificate.", "key": "Paste the private key."} {
		if strings.TrimSpace(r.PostForm.Get(field)) == "" {
			tab.Errors[field] = missing
		}
	}
	if len(tab.Errors) > 0 {
		return "", false, s.renderTLS(w, r, http.StatusUnprocessableEntity, site, "", tab)
	}
	upload := api.TLSUpload{Domain: site.Spec.Domain, Certificate: r.PostForm.Get("certificate"), Key: r.PostForm.Get("key")}
	res, err := callAgentWithin[api.TLSUploaded](r.Context(), s, uploadCheckTimeout, api.OpTLSCheck, upload)
	var reported *rpc.Error
	refused := func(status int, notice string) (string, bool, error) {
		s.audit(r, visitOf(r).session.Login, api.OpTLSUpload, site.Spec.Domain.String(), "refused")
		return "", false, s.renderTLS(w, r, status, site, notice, tab)
	}
	switch {
	case errors.As(err, &reported):
		return refused(http.StatusUnprocessableEntity, "The certificate was not accepted, and nothing was changed. Your code was not used. "+sentence(errors.New(reported.Message)))
	case err != nil:
		return "", false, s.renderTLS(w, r, http.StatusServiceUnavailable, site, "The server agent did not answer, so the certificate could not be checked and nothing was changed. Your code was not used. Try again in a moment.", tab)
	case res.Refusal != "":
		tab.Errors = map[string]string{res.Field: res.Refusal}
		return refused(http.StatusUnprocessableEntity, "")
	}
	return description, true, nil
}

// uploadOpens says what else an upload opens, and with what the form says that this was read. Unless the site uses an uploaded
// certificate already, its settings are applied.
func (s *server) uploadOpens(ctx context.Context, site store.Site) (opens []string, description string) {
	if modeOf(site.Spec) != api.TLSCustom {
		opens = s.opensOnServer(ctx, site, site.Spec, nil)
	}
	return opens, strings.Join(append([]string{"This uploads a certificate for " + site.Spec.Domain.String() + "."}, opens...), "\n")
}

// askUploadAgain shows the form again if the code is missing or wrong.
func (s *server) askUploadAgain(w http.ResponseWriter, r *http.Request, status int, codeError string) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	tab := tlsTab{Typed: typedCertificate(r), CodeError: codeError, Errors: map[string]string{"key": "Paste the private key again."}}
	if opens, description := s.uploadOpens(r.Context(), site); len(opens) > 0 {
		tab.Opens, tab.Read = opens, questionID(description)
	}
	return s.renderTLS(w, r, status, site, "", tab)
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
	tab := tlsTab{Typed: typedCertificate(r)}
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
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, "The certificate was not accepted, and the site has the one from before. "+sentence(errors.New(reported.Message)), tab)
	case errors.Is(err, rpc.ErrNotConnected):
		s.Log.Warn("a certificate was not uploaded", "site", name, "error", err)
		s.audit(r, login, api.OpTLSUpload, name, "not sent")
		return s.renderTLS(w, r, http.StatusServiceUnavailable, site, "The panel cannot reach its agent, so nothing was changed. Try again in a moment.", tab)
	case err != nil:
		s.Log.Warn("the outcome of an upload is unknown", "site", name, "error", err)
		s.audit(r, login, api.OpTLSUpload, name, "unknown")
		return s.renderTLS(w, r, http.StatusBadGateway, site, "The server agent did not answer in time, so it is not known yet whether the site uses the uploaded certificate. Load this page again in a minute: it shows the one in use.", tab)
	case res.Refusal != "":
		s.audit(r, login, api.OpTLSUpload, name, "refused")
		tab.Errors = map[string]string{res.Field: res.Refusal}
		return s.renderTLS(w, r, http.StatusUnprocessableEntity, site, "", tab)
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
	why := "the panel could not store that the site is to use it. The reason is in its log on the server."
	switch {
	case errors.Is(err, store.ErrSiteChanged):
		why = "the site was changed meanwhile, so the panel has not stored that the site is to use it."
	case errors.Is(err, store.ErrSiteBusy):
		why = "another change of the site has not ended, so the panel has not stored that the site is to use it. That change may bring the previous certificate back."
	default:
		s.Log.Error("the mode of a certificate was not stored", "site", name, "error", err)
	}
	if site, err = s.siteOf(r); err != nil {
		return err
	}
	return s.renderTLS(w, r, http.StatusConflict, site, "The certificate was accepted, but "+why+" Below is what the server uses now.", tlsTab{})
}
