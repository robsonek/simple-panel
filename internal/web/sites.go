package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// siteTabs are the pages of a site, in the order of their tabs. A new tab, for
// example for backups, needs
//
//   - an entry here,
//   - a route "GET /sites/{id}/backups", whose handler gets the site from siteOf
//     and ends in renderSite,
//   - templates/sites_backups.html, whose content starts with
//     {{template "site-header" .Data}} and finds its own data in .Data.Tab.
//
// The header shows the name, the tabs, and what became of the last job.
//
// Several administrators can have the same site open, so every form that changes
// or repeats something says which version of the site it was made from:
//
//   - the form contains {{template "site-version" .Data}},
//   - the handler passes versionOf(r) to store.UpdateSite, whose callback changes
//     only what the form is about,
//   - what the store returns goes to siteJob. For store.ErrSiteChanged that shows
//     the overview with a notice. A form with much to type should show itself again
//     instead, with the current values, as changeSite does.
//
// While lockReason has a reason, the site can only be deleted.
var siteTabs = []struct {
	Path, Label, Page string
	OnlyPHP           bool // the tab of sites that run PHP
}{
	{"", "Overview", "sites_show", false},
	{"/settings", "Settings", "sites_settings", false},
	{"/php", "PHP", "sites_php", true},
	{"/tls", "Certificate", "sites_tls", false},
	{"/access", "Access", "sites_access", false},
	{"/databases", "Databases", "sites_databases", false},
	{"/cron", "Cron", "sites_cron", false},
	{"/ssh", "SSH", "sites_ssh", false},
	{"/logs", "Logs", "sites_logs", false},
}

// siteView is the data of a site's page.
type siteView struct {
	store.Site
	Page string // the current one of siteTabs
	Wait string // see waitURL; empty unless the site is working

	Unsupported string // a warning about the PHP version of the site

	Notice string // about the request, for the top of the page
	Tab    any    // for the tab
}

// Deleting reports whether the last job was to delete the site.
func (v siteView) Deleting() bool { return v.Job.Op == api.OpSiteDelete }

// Requested reports whether the settings were asked for, but may not be those of
// the server, because the last job did not succeed.
func (v siteView) Requested() bool { return v.Status() == store.SiteAttention }

func (s *server) renderSite(w http.ResponseWriter, r *http.Request, status int, page string, site store.Site, notice string, tab any) error {
	return s.renderSitePage(w, r, status, page, page, site, notice, tab)
}

// renderSitePage is renderSite for a page below a tab, whose template is name and
// whose tab is that of page.
func (s *server) renderSitePage(w http.ResponseWriter, r *http.Request, status int, name, page string, site store.Site, notice string, tab any) error {
	view := siteView{Site: site, Page: page, Notice: notice, Tab: tab}
	if site.Spec.PHP != nil {
		view.Unsupported = unsupported(site.Spec.PHP.Version, s.now())
	}
	if r.Method == http.MethodGet { // to load the answer to a POST again would repeat that
		view.Wait = waitURL(site)
	}
	return s.render(w, r, status, name, site.Spec.Domain.String(), view)
}

// versionOf returns the version of the site that the form of a request was made
// from. No site has the version 0.
func versionOf(r *http.Request) int64 {
	version, err := strconv.ParseInt(r.PostForm.Get("version"), 10, 64)
	if err != nil {
		return 0
	}
	return version
}

// siteOf returns the site that the path names.
func (s *server) siteOf(r *http.Request) (store.Site, error) {
	missing := &statusError{http.StatusNotFound, "This site does not exist. It may have been deleted."}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.Site{}, missing
	}
	site, err := s.Store.SiteByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return store.Site{}, missing
	}
	return site, err
}

// siteNamed returns the site with this domain, or nil if there is none.
func (s *server) siteNamed(ctx context.Context, domain ident.Domain) (*store.Site, error) {
	sites, err := s.Store.Sites(ctx)
	if err != nil {
		return nil, err
	}
	for _, site := range sites {
		if site.Spec.Domain == domain {
			return &site, nil
		}
	}
	return nil, nil // deleted since
}

// siteJob finishes a request that was to change a site with this job, with what
// the store returned: it starts the job, records it and leads to its progress, or
// answers the error.
func (s *server) siteJob(w http.ResponseWriter, r *http.Request, op, title string, site store.Site, err error) error {
	switch {
	case errors.Is(err, store.ErrSiteBusy):
		return siteBusy()
	case errors.Is(err, store.ErrSiteChanged):
		now, err := s.siteOf(r)
		if err != nil {
			return err
		}
		return s.renderOverview(w, r, http.StatusConflict, now,
			"This site was changed meanwhile, so nothing was done. Look at it as it is now before you try again.")
	case err != nil:
		s.audit(r, visitOf(r).session.Login, op, title, "not queued")
		return err
	}
	s.Queue.Wake()
	s.showJob(w, r, op, title, site.Job.ID)
	return nil
}

func siteBusy() error {
	return &statusError{http.StatusConflict, sentence(store.ErrSiteBusy)}
}

func (s *server) sites(w http.ResponseWriter, r *http.Request) error {
	sites, err := s.Store.Sites(r.Context())
	if err != nil {
		return err
	}
	old := map[string]bool{} // versions without security fixes
	for _, v := range ident.PHPVersions() {
		old[v.String()] = unsupported(v, s.now()) != ""
	}
	return s.render(w, r, http.StatusOK, "sites_list", "Sites", struct {
		Sites       []store.Site
		Wait        string
		Unsupported map[string]bool
	}{sites, waitURL(sites...), old})
}

// waitURL returns what a page polls to be loaded again once one of these sites
// is no longer working, or "" if none is.
func waitURL(sites ...store.Site) string {
	jobs := url.Values{}
	for _, site := range sites {
		if site.Status() == store.SiteWorking {
			jobs.Add("job", strconv.FormatInt(site.Job.ID, 10))
		}
	}
	if len(jobs) == 0 {
		return ""
	}
	return "/sites/wait?" + jobs.Encode()
}

func (s *server) waitForSites(w http.ResponseWriter, r *http.Request) error {
	sites, err := s.Store.Sites(r.Context())
	if err != nil {
		return err
	}
	for _, job := range r.Form["job"] {
		if !slices.ContainsFunc(sites, func(site store.Site) bool {
			return site.Status() == store.SiteWorking && strconv.FormatInt(site.Job.ID, 10) == job
		}) {
			w.Header().Set("HX-Refresh", "true")
			return nil
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) newSitePage(w http.ResponseWriter, r *http.Request) error {
	form := siteForm{New: true, WWW: true, Kind: defaultKind, PublicDir: defaultPublicDir, LaravelDir: defaultLaravelDir}
	s.offerPHP(r.Context(), &form)
	return s.renderNewSite(w, r, http.StatusOK, form)
}

func (s *server) renderNewSite(w http.ResponseWriter, r *http.Request, status int, form siteForm) error {
	return s.render(w, r, status, "sites_new", "Add a site", form)
}

// newSiteWWW returns the part of the form for a new site that depends on the
// domain.
func (s *server) newSiteWWW(w http.ResponseWriter, r *http.Request) error {
	return s.renderBlock(w, "sites_new", "site-www", siteForm{New: true, Domain: r.Form.Get("domain"), WWW: r.Form.Has("www")})
}

func (s *server) createSite(w http.ResponseWriter, r *http.Request) error {
	form := readSiteForm(r.PostForm)
	form.New = true
	s.offerPHP(r.Context(), &form)
	spec := api.SiteSpec{Enabled: true, TLS: api.TLSSpec{Mode: api.TLSLetsEncrypt}}
	if !form.fill(&spec) || !s.acceptTarget(r.Context(), &form, spec, nil) {
		return s.renderNewSite(w, r, http.StatusUnprocessableEntity, form)
	}
	title := "Create " + spec.Domain.String()
	site, err := s.Store.CreateSite(r.Context(), spec, title, visitOf(r).session.UserID, time.Now())
	if form.taken(err, spec) {
		return s.renderNewSite(w, r, http.StatusUnprocessableEntity, form)
	}
	return s.siteJob(w, r, api.OpSiteApply, title, site, err)
}

func (s *server) sitePage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderOverview(w, r, http.StatusOK, site, "")
}

func (s *server) renderOverview(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string) error {
	return s.renderSite(w, r, status, "sites_show", site, notice, struct{ Dir, Public, Logs string }{
		Dir:    path.Join(api.WebDir, site.Spec.Domain.String()),
		Public: path.Join(api.WebDir, site.Spec.Domain.String(), site.Spec.PublicDir.String()),
		Logs:   path.Join(api.SiteLogDir, site.Spec.Domain.String()),
	})
}

// serverState is how a site looks on the server, for the "server-state" block.
type serverState struct {
	Label, Class string // as for the status of a job
	Text         string
	Drift        []string
	Warnings     []string    // see api.SiteState
	Repair       *store.Site // to apply again, nil if that would not help
}

// siteOnServer asks the agent about a site. The overview loads it separately,
// because the agent may take its time.
func (s *server) siteOnServer(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	state, err := callAgent[api.SiteState](r.Context(), s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	view := serverState{Class: "status-orange", Repair: &site}
	settled := site.Status() == store.SiteActive || site.Status() == store.SiteDisabled
	switch {
	case err != nil:
		view = serverState{Label: "Unknown", Class: "status-secondary", Text: agentProblem(err)}
	case state.Busy:
		view = serverState{Label: "Working", Class: "status-blue", Text: "The site is being changed right now."}
	case state.Attention != "":
		view.Label, view.Text = "Needs attention", state.Attention
	case !state.Exists:
		view.Label, view.Text = "Missing", "The site does not exist on the server."
	case len(state.Drift) > 0:
		view.Label, view.Text, view.Drift = "Changed", "This is no longer as the panel left it:", state.Drift
	case site.Job.Status == store.JobInterrupted:
		// The agent knows only what it applied last, not the present settings.
		view = serverState{Label: "In order", Class: "status-green", Text: "The site is complete. It may or may not have the changes of the job that was cut off."}
	case !settled:
		view = serverState{Label: "In order", Class: "status-green", Text: "The site still is as it was before the job that failed."}
	default:
		view = serverState{Label: "In order", Class: "status-green", Text: "The server matches the settings."}
	}
	if !settled {
		view.Repair = nil // the header says what to do
	}
	if view.Warnings = state.Warnings; len(view.Warnings) > 0 && view.Class == "status-green" {
		view.Label, view.Class = view.Label+", with a warning", "status-orange"
	}
	return s.renderBlock(w, "sites_show", "server-state", view)
}

func (s *server) siteSettingsPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderSettings(w, r, http.StatusOK, site, "", s.settingsOf(r, site))
}

// busyNotice answers a form that was sent while a job of the site runs.
const busyNotice = "A job of this site has not ended yet, so nothing was saved. Send the form again once it has."

type siteSettings struct {
	Form        siteForm
	Resend      bool   // the form can be sent again although a job runs
	Locked      string // why the form cannot be used, see lockReason
	DeleteError string // about the domain that confirms a deletion
	Deletion    string // what it does
	NamePattern string // of the domain that confirms a deletion, for the browser
}

func (s *server) settingsOf(r *http.Request, site store.Site) siteSettings {
	form := formOf(site.Spec)
	s.offerPHP(r.Context(), &form)
	return siteSettings{Form: form}
}

func (s *server) renderSettings(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string, settings siteSettings) error {
	settings.Locked = s.lockReason(r.Context(), site)
	settings.Deletion = s.deletionOf(r.Context(), site)
	settings.NamePattern = `\s*` + regexp.QuoteMeta(site.Spec.Domain.String()) + `\s*`
	return s.renderSite(w, r, status, "sites_settings", site, notice, settings)
}

// renderChangedSettings answers a form that was made from an earlier version of
// the site: with the current settings and, where they differ, what the user had in
// the form. typed is nil if the request was not about the settings.
func (s *server) renderChangedSettings(w http.ResponseWriter, r *http.Request, typed *siteForm) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	settings := s.settingsOf(r, site)
	notice := "This site was changed meanwhile, so nothing was done. These are its current settings."
	if typed != nil {
		settings.Form.noteDifferences(*typed)
		notice = "This site was changed meanwhile, so nothing was saved. These are its current settings, with a note where your form had something else."
	}
	return s.renderSettings(w, r, http.StatusConflict, site, notice, settings)
}

// lockReason says why a site can only be deleted, or returns "". Its deletion may
// have begun and not finished, which only the agent knows. A deletion that was
// refused at its start changes nothing.
func (s *server) lockReason(ctx context.Context, site store.Site) string {
	if site.Status() != store.SiteAttention {
		return ""
	}
	deletion := site.Job.Op == api.OpSiteDelete
	state, err := callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	switch {
	case state.Deleting || deletion && state.Busy:
		return "The deletion of this site has begun, so its settings cannot be changed any more. Delete it again to finish that."
	case err != nil && deletion:
		return agentProblem(err) + " It is not known whether the deletion has begun, so the settings cannot be changed now."
	}
	return ""
}

func (s *server) changeSite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	form := readSiteForm(r.PostForm)
	switch {
	case versionOf(r) != site.Version():
		return s.renderChangedSettings(w, r, &form)
	case site.Status() == store.SiteWorking:
		s.offerPHP(r.Context(), &form)
		return s.renderSettings(w, r, http.StatusConflict, site, busyNotice, siteSettings{Form: form, Resend: true})
	case s.lockReason(r.Context(), site) != "":
		s.offerPHP(r.Context(), &form)
		return s.renderSettings(w, r, http.StatusConflict, site, "", siteSettings{Form: form})
	}
	s.offerPHP(r.Context(), &form)
	spec := site.Spec
	if !form.fill(&spec) || !s.acceptTarget(r.Context(), &form, spec, site.Spec.Proxy) {
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, "", siteSettings{Form: form})
	}
	title := "Change " + spec.Domain.String()
	changed, err := s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), func(spec *api.SiteSpec) { form.fill(spec) },
		title, visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrSiteChanged) {
		return s.renderChangedSettings(w, r, &form)
	}
	if form.taken(err, spec) {
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, "", siteSettings{Form: form})
	}
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}

// applySite brings the server to the settings as they are.
func (s *server) applySite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if versionOf(r) == site.Version() && s.lockReason(r.Context(), site) != "" {
		return s.renderSettings(w, r, http.StatusConflict, site, "", s.settingsOf(r, site))
	}
	title := "Apply the settings of " + site.Spec.Domain.String()
	site, err = s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), nil, title, visitOf(r).session.UserID, time.Now())
	return s.siteJob(w, r, api.OpSiteApply, title, site, err)
}

// deletionField has what somebody has read about a deletion before he confirms it.
const deletionField = "deletes"

// prepareDeletion checks everything about a deletion except the code.
func (s *server) prepareDeletion(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	if versionOf(r) != site.Version() {
		return "", false, s.renderChangedSettings(w, r, nil)
	}
	if site.Status() == store.SiteWorking {
		return "", false, siteBusy()
	}
	name := site.Spec.Domain.String()
	if typed := strings.TrimSpace(r.PostForm.Get("confirm_domain")); !strings.EqualFold(typed, name) {
		settings := s.settingsOf(r, site)
		settings.DeleteError = fmt.Sprintf("Enter %s to delete this site.", name)
		return "", false, s.renderSettings(w, r, http.StatusUnprocessableEntity, site, "", settings)
	}
	// A new database changes no version of the site, but nobody has read its name yet.
	description = s.deletionOf(r.Context(), site)
	if r.PostForm.Has(deletionField) && r.PostForm.Get(deletionField) != description {
		settings := s.settingsOf(r, site)
		settings.DeleteError = "What this deletes has changed since you have read it. Read it again, and then confirm it."
		return "", false, s.renderSettings(w, r, http.StatusConflict, site, "", settings)
	}
	r.PostForm.Set(deletionField, description)
	return description, true, nil
}

// deletionOf says what the deletion of a site deletes.
func (s *server) deletionOf(ctx context.Context, site store.Site) string {
	what := "its logs and its system user"
	list, err := callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: site.Spec.Domain})
	var names []string
	for _, db := range list.Databases {
		names = append(names, db.Name.String())
	}
	switch last := len(names) - 1; {
	case err != nil:
		what += ". Any databases it has are deleted too, but they cannot be listed right now"
	case last == 0:
		what = "its logs, its system user and its database " + names[0] + " with its user"
	case last > 0:
		what = "its logs, its system user and its databases " + strings.Join(names[:last], ", ") + " and " + names[last] + " with their users"
	}
	return fmt.Sprintf("This deletes the site %s with all files in %s, %s. It cannot be undone.",
		site.Spec.Domain, path.Join(api.WebDir, site.Spec.Domain.String()), what)
}

// deleteSite runs after prepareDeletion and with a valid code.
func (s *server) deleteSite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	title := "Delete " + site.Spec.Domain.String()
	site, err = s.Store.DeleteSite(r.Context(), site.ID, versionOf(r), title, visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrSiteChanged) {
		return s.renderChangedSettings(w, r, nil)
	}
	return s.siteJob(w, r, api.OpSiteDelete, title, site, err)
}

// acceptTarget asks the agent whether a site can have the target of its spec, and notes at the
// field of the form why not. present is the one that the site has, which can stay. Without an
// answer the form is accepted: the agent looks again when it applies the site.
func (s *server) acceptTarget(ctx context.Context, form *siteForm, spec api.SiteSpec, present *ident.ProxyTarget) bool {
	if spec.Proxy == nil || present != nil && *present == *spec.Proxy {
		return true
	}
	verdict, err := callAgent[api.TargetVerdict](ctx, s, api.OpSiteCheckTarget, api.SiteTarget{Target: *spec.Proxy})
	if err != nil || verdict.Refusal == "" {
		return true
	}
	form.Errors["proxy"] = sentence(errors.New(verdict.Refusal))
	return false
}

// callAgent asks the agent something for a page, which must not wait for long.
func callAgent[Resp any](ctx context.Context, s *server, op string, req any) (Resp, error) {
	return callAgentWithin[Resp](ctx, s, s.agentTimeout, op, req)
}

func callAgentWithin[Resp any](ctx context.Context, s *server, limit time.Duration, op string, req any) (Resp, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	resp, err := rpc.Call[any, Resp](ctx, s.Agent, op, req, nil)
	if err != nil {
		s.Log.Warn("no answer from the agent for a page", "op", op, "error", err)
	}
	return resp, err
}

// agentProblem explains an error of callAgent.
func agentProblem(err error) string {
	var reported *rpc.Error
	if errors.As(err, &reported) {
		return "The server agent could not check this. The reason is in the log of the panel."
	}
	return "The panel cannot reach its agent, the service that manages this server."
}

// offerPHP fills in the PHP versions that a form offers.
func (s *server) offerPHP(ctx context.Context, form *siteForm) {
	list, err := callAgent[api.PHPList](ctx, s, api.OpPHPList, struct{}{})
	for _, v := range list.Versions {
		form.Versions = append(form.Versions, v.String())
	}
	switch {
	case err != nil:
		form.NoVersions = agentProblem(err) + " The installed PHP versions are therefore not known."
	case len(form.Versions) == 0:
		form.NoVersions = "No PHP version is installed on this server."
	}
}
