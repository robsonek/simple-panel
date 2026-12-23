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
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// siteTabs are the pages of a site, in the order of their tabs. A new tab, for
// example for logs, needs
//
//   - an entry here,
//   - a route "GET /sites/{id}/logs", whose handler gets the site from siteOf and
//     ends in renderSite,
//   - templates/sites_logs.html, whose content starts with
//     {{template "site-header" .Data}} and finds its own data in .Data.Tab.
//
// The header shows the name, the tabs, and what became of the last job. What
// changes the site goes through store.UpdateSite and siteJob.
var siteTabs = []struct{ Path, Label, Page string }{
	{"", "Overview", "sites_show"},
	{"/settings", "Settings", "sites_settings"},
}

// siteView is the data of a site's page.
type siteView struct {
	store.Site
	Page string // the current one of siteTabs
	Wait string // see waitURL; empty unless the site is working
	Tab  any    // for the tab
}

// Deleting reports whether the last job was to delete the site.
func (v siteView) Deleting() bool { return v.Job.Op == api.OpSiteDelete }

func (s *server) renderSite(w http.ResponseWriter, r *http.Request, status int, page string, site store.Site, tab any) error {
	return s.render(w, r, status, page, site.Spec.Domain.String(), siteView{site, page, waitURL(site), tab})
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

// siteJob finishes a request that changed a site, with what the store returned:
// it starts the job, records it and leads to its progress. If nothing was
// changed, it returns the error.
func (s *server) siteJob(w http.ResponseWriter, r *http.Request, site store.Site, err error) error {
	if errors.Is(err, store.ErrSiteBusy) {
		return siteBusy()
	}
	if err != nil {
		return err
	}
	s.Queue.Wake()
	s.showJob(w, r, site.Job.Op, site.Job.Title, site.Job.ID)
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
	return s.render(w, r, http.StatusOK, "sites_list", "Sites", struct {
		Sites []store.Site
		Wait  string
	}{sites, waitURL(sites...)})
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
	spec := api.SiteSpec{Enabled: true}
	if !form.fill(&spec) {
		return s.renderNewSite(w, r, http.StatusUnprocessableEntity, form)
	}
	site, err := s.Store.CreateSite(r.Context(), spec, "Create "+spec.Domain.String(), visitOf(r).session.UserID, time.Now())
	if form.taken(err, spec) {
		return s.renderNewSite(w, r, http.StatusUnprocessableEntity, form)
	}
	return s.siteJob(w, r, site, err)
}

func (s *server) sitePage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderSite(w, r, http.StatusOK, "sites_show", site, struct{ Dir, Public, Logs string }{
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
	Repair       int64 // the site to apply again, 0 if that would not help
}

// siteOnServer asks the agent about a site. The overview loads it separately,
// because the agent may take its time.
func (s *server) siteOnServer(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	state, err := callAgent[api.SiteState](r.Context(), s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	view := serverState{Class: "status-orange", Repair: site.ID}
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
		view.Repair = 0 // the header says what to do
	}
	return s.renderBlock(w, "sites_show", "server-state", view)
}

func (s *server) siteSettingsPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderSettings(w, r, http.StatusOK, site, s.settingsOf(r, site))
}

type siteSettings struct {
	Form        siteForm
	DeleteError string // about the domain that confirms a deletion
	Deletion    string // what it does
	NamePattern string // of the domain that confirms a deletion, for the browser
}

func (s *server) settingsOf(r *http.Request, site store.Site) siteSettings {
	form := formOf(site.Spec)
	s.offerPHP(r.Context(), &form)
	return siteSettings{Form: form}
}

func (s *server) renderSettings(w http.ResponseWriter, r *http.Request, status int, site store.Site, settings siteSettings) error {
	settings.Deletion = deletionOf(site)
	settings.NamePattern = `\s*` + regexp.QuoteMeta(site.Spec.Domain.String()) + `\s*`
	return s.renderSite(w, r, status, "sites_settings", site, settings)
}

func (s *server) changeSite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if site.Status() == store.SiteWorking {
		return siteBusy()
	}
	form := readSiteForm(r.PostForm)
	s.offerPHP(r.Context(), &form)
	spec := site.Spec
	if !form.fill(&spec) {
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, siteSettings{Form: form})
	}
	// Filled in again, because somebody may have changed the site meanwhile.
	changed, err := s.Store.UpdateSite(r.Context(), site.ID, func(spec *api.SiteSpec) { form.fill(spec) },
		"Change "+spec.Domain.String(), visitOf(r).session.UserID, time.Now())
	if form.taken(err, spec) {
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, siteSettings{Form: form})
	}
	return s.siteJob(w, r, changed, err)
}

// applySite brings the server to the settings as they are.
func (s *server) applySite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	site, err = s.Store.UpdateSite(r.Context(), site.ID, nil,
		"Apply the settings of "+site.Spec.Domain.String(), visitOf(r).session.UserID, time.Now())
	return s.siteJob(w, r, site, err)
}

func (s *server) describeDeletion(r *http.Request) (string, error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", err
	}
	if site.Status() == store.SiteWorking {
		return "", siteBusy()
	}
	return deletionOf(site), nil
}

func deletionOf(site store.Site) string {
	return fmt.Sprintf("This deletes the site %s with all files in %s, its logs and its system user. It cannot be undone.",
		site.Spec.Domain, path.Join(api.WebDir, site.Spec.Domain.String()))
}

func (s *server) deleteSite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	name := site.Spec.Domain.String()
	if typed := strings.TrimSpace(r.PostForm.Get("confirm_domain")); !strings.EqualFold(typed, name) {
		settings := s.settingsOf(r, site)
		settings.DeleteError = fmt.Sprintf("Enter %s to delete this site. The code has been used up, so wait for a new one.", name)
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, settings)
	}
	site, err = s.Store.DeleteSite(r.Context(), site.ID, "Delete "+name, visitOf(r).session.UserID, time.Now())
	return s.siteJob(w, r, site, err)
}

// callAgent asks the agent something for a page, which must not wait for long.
func callAgent[Resp any](ctx context.Context, s *server, op string, req any) (Resp, error) {
	ctx, cancel := context.WithTimeout(ctx, s.agentTimeout)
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
