package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// siteTabs are the pages of a site, in the order of their tabs. A new tab with the
// name x needs
//
//   - an entry here,
//   - a route "GET /sites/{id}/x", whose handler gets the site from siteOf and ends
//     in renderSite,
//   - templates/sites_x.html, whose content starts with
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
	Path    string
	Label   texts.Text
	Page    string
	OnlyPHP bool // the tab of sites that run PHP
}{
	{"", texts.Of("site_blocks.tab_overview"), "sites_show", false},
	{"/settings", texts.Of("site_blocks.tab_settings"), "sites_settings", false},
	{"/php", texts.Of("site_blocks.tab_php"), "sites_php", true},
	{"/tls", texts.Of("site_blocks.tab_certificate"), "sites_tls", false},
	{"/access", texts.Of("site_blocks.tab_access"), "sites_access", false},
	{"/databases", texts.Of("site_blocks.tab_databases"), "sites_databases", false},
	{"/redis", texts.Of("site_blocks.tab_redis"), "sites_redis", true},
	{"/cron", texts.Of("site_blocks.tab_cron"), "sites_cron", false},
	{"/programs", texts.Of("site_blocks.tab_programs"), "sites_programs", true},
	{"/ssh", texts.Of("site_blocks.tab_ssh"), "sites_ssh", false},
	{"/network", texts.Of("site_blocks.tab_network"), "sites_network", false},
	{"/backups", texts.Of("site_blocks.tab_backups"), "sites_backups", false},
	{"/logs", texts.Of("site_blocks.tab_logs"), "sites_logs", false},
}

// tabPlace is the present tab among those that a site has.
type tabPlace struct {
	Label    texts.Text
	Place, N int
}

// Place returns the tab of the page, counted from 1. For a page that belongs to none it has only their number.
func (v siteView) Place() (at tabPlace) {
	for _, tab := range siteTabs {
		if tab.OnlyPHP && v.Spec.PHP == nil {
			continue
		}
		if at.N++; tab.Page == v.Page {
			at.Label, at.Place = tab.Label, at.N
		}
	}
	return at
}

// siteView is the data of a site's page.
type siteView struct {
	store.Site
	Page string // the current one of siteTabs
	Wait string // see waitURL; empty unless the site is working

	Trouble   *siteTrouble // on the server, nil if none is known
	Unchecked bool         // whether there is any

	// Earlier says that there are backups of a site with this name, if this one is still to be
	// created.
	Earlier texts.Text

	NotTaken texts.Text // see notTaken

	Notice any // about the request, for the top of the page
	Tab    any // for the tab
}

// Deleting reports whether the last job was to delete the site.
func (v siteView) Deleting() bool { return v.Job.Op == api.OpSiteDelete }

// Requested reports whether the settings were asked for, but may not be those of
// the server, because the last job did not succeed.
func (v siteView) Requested() bool { return v.Status() == store.SiteAttention && !v.Restored() }

// Missing reports whether the server lacks the site although it had it.
func (v siteView) Missing() bool { return v.Trouble != nil && v.Trouble.Missing }

func (s *server) renderSite(w http.ResponseWriter, r *http.Request, status int, page string, site store.Site, notice, tab any) error {
	return s.renderSitePage(w, r, status, page, page, site, notice, tab)
}

// renderSitePage is renderSite for a page below a tab, whose template is name and
// whose tab is that of page.
func (s *server) renderSitePage(w http.ResponseWriter, r *http.Request, status int, name, page string, site store.Site, notice, tab any) error {
	view := siteView{Site: site, Page: page, Notice: notice, Tab: tab}
	troubles, err := s.siteTroubles(r.Context(), site)
	view.Trouble, view.Unchecked = troubles[site.ID], err != nil
	if site.Status() == store.SiteAttention && site.Creating() && s.absent(r.Context(), site.Spec.Domain) {
		if last, err := s.backupOfMissing(r.Context(), site.Spec.Domain); err == nil && !last.IsZero() {
			view.Earlier = texts.Of("site_blocks.earlier", "time", last)
		}
	}
	view.NotTaken = notTaken(r.Context(), site)
	if r.Method == http.MethodGet { // to load the answer to a POST again would repeat that
		view.Wait = waitURL(site)
	}
	return s.render(w, r, status, name, texts.Of("site_blocks.title", "page", siteTitle(name, page), "site", site.Spec.Domain), view)
}

// siteTitle tells the pages of a site from each other in the tabs and the history of a browser. page
// is that of the tab, and name the one that is shown.
func siteTitle(name, page string) texts.Text {
	switch name {
	case "sites_cron_job":
		return texts.Of("site_blocks.page_cron_job")
	case "sites_cron_output":
		return texts.Of("site_blocks.page_cron_output")
	case "sites_program":
		return texts.Of("site_blocks.page_program")
	}
	for _, tab := range siteTabs {
		if tab.Page == page {
			return tab.Label
		}
	}
	return texts.Of("site_blocks.page_site")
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
	missing := &statusError{http.StatusNotFound, texts.Of("error.no_site")}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.Site{}, missing
	}
	site, err := s.Store.SiteByID(r.Context(), id)
	if err == nil && (awaitsSettings(site) || notCreated(site)) {
		// Before anything shows or applies those that the panel has.
		s.importSites(r)
		site, err = s.Store.SiteByID(r.Context(), id)
	}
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
func (s *server) siteJob(w http.ResponseWriter, r *http.Request, op string, title texts.Text, site store.Site, err error) error {
	switch {
	case errors.Is(err, store.ErrSiteBusy):
		return siteBusy()
	case errors.Is(err, store.ErrSiteChanged):
		now, err := s.siteOf(r)
		if err != nil {
			return err
		}
		return s.renderOverview(w, r, http.StatusConflict, now, texts.Of("sites_show.site_changed"))
	case err != nil:
		s.audit(r, visitOf(r).session.Login, op, texts.InEnglish(title), "not queued")
		return err
	}
	s.Queue.Wake()
	s.showJob(w, r, op, title, site.Job.ID)
	return nil
}

func siteBusy() error {
	return &statusError{http.StatusConflict, texts.Of("error.site_busy")}
}

func (s *server) sites(w http.ResponseWriter, r *http.Request) error {
	s.importSites(r)
	sites, err := s.Store.Sites(r.Context())
	if err != nil {
		return err
	}
	old := map[string]bool{} // versions at their end of life
	for _, v := range ident.PHPVersions() {
		old[v.String()] = unsupported(v, s.now())
	}
	sizes, sizesErr := s.sizesOf(r, sites)
	if sizesErr != nil && !opened(r) { // what the page has stays, and it asks again
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	troubles, err := s.siteTroubles(r.Context(), sites...)
	return s.render(w, r, http.StatusOK, "sites_list", texts.Of("sites_list.title"), struct {
		Sites       []store.Site
		Sizes       siteSizes
		Wait        string
		Unsupported map[string]bool
		Troubles    map[int64]*siteTrouble
		Unchecked   bool
	}{sites, sizes, waitURL(sites...), old, troubles, err != nil && len(sites) > 0})
}

// siteTrouble is what an owner has to know at once about a site on the server.
type siteTrouble struct {
	statusLabel
	Key         string // one of status.Keys
	Kind        string // of the warning on the first page
	Title, Text texts.Text
	Missing     bool   // the server does not have the site any more
	State       string // of api.CheckedSite, or ""
}

// siteTroubles asks the agent about all sites at once and returns those of these that are not as they
// should be, by their ID. One that a job is about to change is not among them, nor is one whose
// creation has failed: that is said anyway. It asks once per request.
func (s *server) siteTroubles(ctx context.Context, sites ...store.Site) (map[int64]*siteTrouble, error) {
	check, err := s.checkSites(ctx)
	if err != nil {
		return nil, err
	}
	return troublesOf(check, sites)
}

func (s *server) checkSites(ctx context.Context) (api.SiteCheck, error) {
	v, ok := ctx.Value(visitKey{}).(*visit)
	if !ok {
		v = new(visit)
	}
	v.checking.Do(func() { v.checked, v.checkError = callAgent[api.SiteCheck](ctx, s, api.OpSiteCheck, struct{}{}) })
	return v.checked, v.checkError
}

// absent reports whether the server certainly has nothing of a site.
func (s *server) absent(ctx context.Context, domain ident.Domain) bool {
	check, err := s.checkSites(ctx)
	return err == nil && check.Sites != nil && !slices.ContainsFunc(check.Sites, func(site api.CheckedSite) bool { return site.Domain == domain })
}

func troublesOf(check api.SiteCheck, sites []store.Site) (map[int64]*siteTrouble, error) {
	if check.Sites == nil {
		return nil, errors.New("the agent has not checked the sites")
	}
	states := map[ident.Domain]api.CheckedSite{}
	for _, site := range check.Sites {
		states[site.Domain] = site
	}
	troubles := map[int64]*siteTrouble{}
	for _, site := range sites {
		state, there := states[site.Spec.Domain]
		if site.Status() == store.SiteWorking || !there && site.Creating() {
			continue
		}
		name := site.Spec.Domain.String()
		trouble := func(key, kind string, label, title, text texts.Text) {
			class := map[string]string{"danger": "status-red", "warning": "status-orange"}[kind]
			troubles[site.ID] = &siteTrouble{statusLabel{label, class}, key, kind, title, text, !there, state.State}
		}
		switch {
		case !there:
			trouble("site-missing", "danger", texts.Of("common.site_missing"), texts.Of("warnings.site_missing", "site", name), texts.Of("warnings.site_missing_text"))
		case state.State == api.SiteNoFiles:
			trouble("site-damaged", "danger", texts.Of("common.site_no_files"), texts.Of("warnings.site_no_files", "site", name), texts.Of("warnings.site_no_files_text", "path", path.Join(api.WebDir, name)))
		case state.State == api.SiteNoUser:
			trouble("site-damaged", "danger", texts.Of("common.site_no_user"), texts.Of("warnings.site_no_user", "site", name), texts.Of("warnings.site_no_user_text"))
		case state.State == api.SiteIncomplete:
			trouble("site-unfinished", "danger", texts.Of("common.site_not_complete"), texts.Of("warnings.site_incomplete", "site", name), texts.Of("warnings.site_incomplete_text"))
		case state.State == api.SiteCutOff:
			trouble("site-unfinished", "danger", texts.Of("common.site_not_complete"), texts.Of("warnings.site_cut_off", "site", name), texts.Of("warnings.site_cut_off_text"))
		case state.State == api.SiteDeletion:
			trouble("site-unfinished", "danger", texts.Of("common.site_not_deleted"), texts.Of("warnings.site_deletion", "site", name), texts.Of("warnings.site_deletion_text"))
		case state.State == api.SiteRestoring:
			trouble("site-unfinished", "danger", texts.Of("common.site_being_restored"), texts.Of("warnings.site_restoring", "site", name), texts.OnlyEnglish(state.Text))
		case state.State == api.SiteUnknown:
			trouble("site-unknown", "warning", texts.Of("common.site_unknown"), texts.Of("warnings.site_unknown", "site", name), texts.Sentences(texts.Of("warnings.site_unknown_text"), inAgentLog))
		}
	}
	return troubles, nil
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
	form := siteForm{New: true, WWW: true, Kind: defaultKind, PublicDir: defaultPublicDir, LaravelDir: defaultLaravelDir, CannotClose: notClosable(s.serverNow(r.Context()))}
	s.offerPHP(r.Context(), &form)
	return s.renderNewSite(w, r, http.StatusOK, form)
}

func (s *server) renderNewSite(w http.ResponseWriter, r *http.Request, status int, form siteForm) error {
	return s.render(w, r, status, "sites_new", texts.Of("sites_new.title"), form)
}

// newSiteWWW returns the part of the form for a new site that depends on the
// domain.
func (s *server) newSiteWWW(w http.ResponseWriter, r *http.Request) error {
	return s.renderBlock(w, r, "sites_new", "site-www", siteForm{New: true, Domain: r.Form.Get("domain"), WWW: r.Form.Has("www")})
}

// newSite reads the form for a new site. ok is false if it has answered.
func (s *server) newSite(w http.ResponseWriter, r *http.Request) (form siteForm, spec api.SiteSpec, ok bool, err error) {
	form = readSiteForm(r.PostForm)
	server := s.serverNow(r.Context())
	form.New, form.CannotClose = true, notClosable(server)
	s.offerPHP(r.Context(), &form)
	spec = api.SiteSpec{Enabled: true, TLS: api.TLSSpec{Mode: api.TLSLetsEncrypt}}
	if !form.fill(&spec) || !acceptNames(server, &form, spec) || !s.acceptTarget(r.Context(), &form, spec, nil) || !s.acceptTakeover(r.Context(), &form, spec) {
		return form, spec, false, s.renderNewSite(w, r, http.StatusUnprocessableEntity, form)
	}
	// Before somebody uses up a code for it.
	err = s.Store.CheckNames(r.Context(), 0, spec)
	if err == nil && s.restoreGoesOn(r.Context(), spec.Domain) {
		err = &store.ErrDomainTaken{Name: spec.Domain, Restoring: true}
	}
	if form.taken(err, spec) {
		return form, spec, false, s.renderNewSite(w, r, http.StatusUnprocessableEntity, form)
	} else if err != nil {
		return form, spec, false, err
	}
	return form, spec, true, nil
}

// prepareCreation checks everything about a new site except the code. That is needed for a
// proxy, which can lead to what nobody reaches from outside, to take over a site that the
// server has already, and for one whose network the server cannot close.
func (s *server) prepareCreation(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	form, spec, ok, err := s.newSite(w, r)
	if !ok {
		return nil, false, err
	}
	var does []texts.Text
	add := func(sentences ...texts.Text) { does = append(does, texts.Sentences(sentences...)) }
	network, kept := api.NetworkSpec{Closed: form.CannotClose == nil}, false
	state, err := callAgent[api.SiteState](r.Context(), s, api.OpSiteStatus, api.SiteRef{Domain: spec.Domain})
	switch {
	case err != nil:
		visitOf(r).takesOver = true
		add(texts.Of("sites_new.ask_maybe_there", "reason", aboutAgent(err), "site", spec.Domain))
	case state.Exists:
		visitOf(r).takesOver = true
		does = append(does, s.takeover(r.Context(), spec)...)
		if present, err := s.recordOf(r.Context(), store.Site{Spec: spec}); err == nil && present != nil {
			network, kept = present.Network, true
			does = append(does, differences(*present, spec)...)
			does = append(does, s.programsRestart(r.Context(), *present, spec)...)
			opens, _ := s.opensForVisitors(r.Context(), store.Site{Spec: spec}, spec, does, func(*api.SiteSpec) {})
			does = append(does, opens...)
		}
	default:
		if text := s.earlierBackups(r.Context(), spec.Domain); text != nil {
			does = append(does, text)
		}
	}
	if spec.Proxy != nil && !isSaid(does, proxyQuestion(spec)) {
		does = append(does, proxyQuestion(spec))
	}
	note := applicationNote(spec)
	switch takesOver := visitOf(r).takesOver; {
	case kept:
		add(texts.Of("sites_new.ask_network_stays", "network", networkNamed(network)), note)
		if network.Closed && form.CannotClose != nil {
			add(texts.Of("sites_new.ask_not_closable", "why", form.CannotClose))
		}
	case !network.Closed && takesOver:
		add(form.CannotClose, texts.Of("sites_new.ask_open_also", "site", spec.Domain), note)
	case !network.Closed:
		add(form.CannotClose, texts.Of("sites_new.ask_open", "site", spec.Domain), note)
	case takesOver:
		add(texts.Of("sites_new.ask_network_not_known"), note)
	case spec.Proxy != nil:
		add(texts.Of("sites_new.ask_closed"), note)
	}
	visitOf(r).network = &network
	if len(does) == 0 {
		return nil, true, nil
	}
	return texts.Lines(does...), true, nil
}

// earlierBackups says what it means to create a site of which there are only backups, or
// returns nil. Whoever has lost a server may want to have that one back.
func (s *server) earlierBackups(ctx context.Context, domain ident.Domain) texts.Text {
	last, err := s.backupOfMissing(ctx, domain)
	if err != nil {
		return texts.Of("sites_new.ask_maybe_backups", "reason", aboutAgent(err), "site", domain)
	}
	if last.IsZero() {
		return nil
	}
	return texts.Sentences(texts.Of("sites_new.ask_backups", "site", domain, "time", last), texts.Of("sites_new.ask_backups_instead"))
}

// backupOfMissing returns the time of the last backup of a site that is not on the server, or the
// zero time.
func (s *server) backupOfMissing(ctx context.Context, domain ident.Domain) (last time.Time, err error) {
	list, err := s.backupList(ctx, nil)
	if i := slices.IndexFunc(list.Deleted, func(d api.DeletedSite) bool { return d.Domain == domain }); err == nil && i >= 0 {
		last = list.Deleted[i].Last
	}
	return last, err
}

// takeover says what it means to create a site that the server has already.
func (s *server) takeover(ctx context.Context, spec api.SiteSpec) []texts.Text {
	cron, keys, err := s.belongings(ctx, spec.Domain)
	databases, databasesErr := callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: spec.Domain})
	keeps := []texts.Text{texts.Of("sites_new.its_files")}
	if n := len(databases.Databases); n > 0 {
		keeps = append(keeps, texts.Of("sites_new.n_databases", "n", n))
	}
	has := texts.Of("sites_new.ask_keeps", "what", append(keeps, cronAndKeys(cron, keys)...))
	if err != nil || databasesErr != nil {
		has = texts.Of("sites_new.ask_keeps_all")
	}
	sentences := []texts.Text{texts.Of("sites_new.ask_there", "site", spec.Domain), has}
	if redis, err := s.redisStatusOf(ctx, spec.Domain); err != nil || len(redis.Instances) > 0 {
		sentences = append(sentences, texts.Of("sites_new.ask_keeps_redis"))
	}
	if n, err := s.programsOnServer(ctx, spec.Domain); err != nil || n > 0 {
		sentences = append(sentences, texts.Of("sites_new.ask_keeps_programs"))
	}
	return []texts.Text{texts.Sentences(sentences...), texts.Of("sites_new.ask_replaced")}
}

// networkNamed says what a site has, for a question that does not change it.
func networkNamed(network api.NetworkSpec) texts.Text {
	if network.Closed {
		return texts.Of("sites_new.network_closed", "network", networkSettings(network))
	}
	return texts.Of("sites_new.network_open", "network", networkSettings(network))
}

// serverNow asks the agent how the server is, and returns nil without an answer.
func (s *server) serverNow(ctx context.Context) *api.ServerStatus {
	server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	if err != nil {
		return nil
	}
	return &server
}

// notClosable says why the network of a site cannot be closed, or returns nil. If that is not known, it is closed: then the agent
// refuses the site if it cannot do that.
func notClosable(server *api.ServerStatus) texts.Text {
	if server == nil || networkBroken(*server) == "" {
		return nil
	}
	return cannotClose(networkBroken(*server))
}

// belongings returns how many cron jobs and SSH keys a site has on the server, which can be
// more than the panel knows. See redisNamesOf for its Redis, and
// hasPrograms.
func (s *server) belongings(ctx context.Context, domain ident.Domain) (cron, keys int, err error) {
	var jobs api.CronStatus
	var access api.SSHKeysStatus
	var jobsErr, accessErr error
	var both sync.WaitGroup
	both.Go(func() {
		jobs, jobsErr = callAgent[api.CronStatus](ctx, s, api.OpCronStatus, api.SiteRef{Domain: domain})
	})
	both.Go(func() {
		access, accessErr = callAgent[api.SSHKeysStatus](ctx, s, api.OpSSHKeysStatus, api.SiteRef{Domain: domain})
	})
	both.Wait()
	return len(jobs.Jobs), len(access.Keys), errors.Join(jobsErr, accessErr)
}

// counted writes a number of things: "1 cron job" or "2 cron jobs".
func counted(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// proxyQuestion says what a proxy does with the requests for a site.
func proxyQuestion(spec api.SiteSpec) texts.Text {
	sentences := []texts.Text{texts.Of("sites_settings.ask_proxy", "site", spec.Domain, "target", spec.Proxy)}
	if target, err := url.Parse(spec.Proxy.String()); err == nil && target.Hostname() != "localhost" {
		if _, err := netip.ParseAddr(target.Hostname()); err != nil {
			sentences = append(sentences, texts.Of("sites_settings.ask_proxy_name", "name", target.Hostname()))
		}
	}
	if spec.AnyCertificate {
		sentences = append(sentences, texts.Of("sites_settings.ask_proxy_any"))
	}
	return texts.Sentences(sentences...)
}

// createSite runs after prepareCreation.
func (s *server) createSite(w http.ResponseWriter, r *http.Request) error {
	form, spec, ok, err := s.newSite(w, r)
	if !ok {
		return err
	}
	// Only an open network that was asked about: the rules can have come to harm since a moment ago.
	if spec.Network.Closed = true; visitOf(r).network != nil {
		spec.Network = *visitOf(r).network
	}
	title := texts.Of("titles.site_create", "site", spec.Domain)
	create := s.Store.CreateSite
	if visitOf(r).takesOver {
		create = s.Store.TakeOverSite
	}
	site, err := create(r.Context(), spec, titled(title), visitOf(r).session.UserID, time.Now())
	if form.taken(err, spec) {
		return s.renderNewSite(w, r, http.StatusUnprocessableEntity, form)
	}
	return s.siteJob(w, r, api.OpSiteApply, title, site, err)
}

// unlistedSites is a part of the list of sites that is loaded separately: those that only the
// server has and that importSites could not take over.
func (s *server) unlistedSites(w http.ResponseWriter, r *http.Request) error {
	present, err := callAgent[api.SiteList](r.Context(), s, api.OpSiteList, api.SiteListQuery{})
	if err != nil {
		return s.renderBlock(w, r, "sites_list", "unlisted-sites", []string(nil)) // the page works without
	}
	sites, err := s.Store.Sites(r.Context()) // afterwards, because one may just have been created
	if err != nil {
		return err
	}
	domains := present.Unsettled
	for _, record := range present.Sites {
		domains = append(domains, record.Spec.Domain)
	}
	slices.SortFunc(domains, func(x, y ident.Domain) int { return strings.Compare(x.String(), y.String()) })
	var unlisted []string
	for _, domain := range domains {
		if !slices.ContainsFunc(sites, func(site store.Site) bool { return site.Spec.Domain == domain }) {
			unlisted = append(unlisted, domain.String())
		}
	}
	return s.renderBlock(w, r, "sites_list", "unlisted-sites", unlisted)
}

// serverState is how a site looks on the server, for the "server-state" block. Its Redis, its programs and whatever else has
// a tab of its own are not among that, see siteOverview.
type serverState struct {
	statusLabel
	Text     []texts.Text // sentences
	Others   bool         // the server has other settings than the panel
	Drift    []string
	Warnings []string    // see api.SiteState
	Repair   *store.Site // to apply again, nil if that would not help
	ByHand   bool        // Repair replaces what somebody has changed
	Next     *nextSteps  // of a site without files, else nil
	Missing  *missingSite
}

// missingSite is one that the server does not have any more.
type missingSite struct {
	store.Site
	Backups bool // it can be restored
}

// guides are pages of the documentation, by the preset of PHP.
var guides = map[string]guide{
	api.PresetWordPress: {"WordPress", "wordpress.md"},
	api.PresetLaravel:   {"Laravel", "laravel.md"},
}

type guide struct{ Title, Page string }

// guideOf returns the page for a site, or nil.
func guideOf(spec api.SiteSpec) *guide {
	if spec.PHP == nil {
		return nil
	}
	if g, ok := guides[spec.PHP.Preset]; ok {
		return &g
	}
	return nil
}

// nextSteps is what the owner of a site without files does next.
type nextSteps struct {
	store.Site
	Dir       string // for the files, or for the project of Laravel
	Laravel   bool
	Databases bool // it can use some
	Closed    bool // what it uses besides them, somebody has to allow
}

// siteSettled reports whether the last job of a site has succeeded.
func siteSettled(site store.Site) bool {
	return site.Status() == store.SiteActive || site.Status() == store.SiteDisabled
}

func nextStepsOf(site store.Site) *nextSteps {
	next := &nextSteps{Site: site, Dir: path.Join(api.WebDir, site.Spec.Domain.String(), site.Spec.PublicDir.String()), Databases: site.Spec.PHP != nil, Closed: site.Spec.Network.Closed && site.Spec.PHP != nil}
	if next.Laravel = site.Spec.PHP != nil && site.Spec.PHP.Preset == api.PresetLaravel && site.Spec.PublicDir.String() != ""; next.Laravel {
		next.Dir = path.Dir(next.Dir)
	}
	return next
}

// describeState says how a site is on the server, from what the agent has answered. The status report goes by it as well.
func (s *server) describeState(ctx context.Context, site store.Site, state api.SiteState, err error) serverState {
	const red, orange, green, blue, gray = "status-red", "status-orange", "status-green", "status-blue", "status-secondary"
	view := serverState{}
	is := func(label texts.Text, class string, says ...texts.Text) {
		view.statusLabel, view.Text = statusLabel{label, class}, says
	}
	changed, before, settled := texts.Of("sites_show.changed"), texts.Of("sites_show.as_before"), siteSettled(site)
	switch {
	case err != nil:
		is(texts.Of("sites_show.not_known"), gray, aboutAgent(err))
	case state.Busy:
		is(texts.Of("common.site_working"), blue, texts.Of("sites_show.busy"))
	case state.Attention != "":
		is(texts.Of("common.site_attention"), orange, texts.OnlyEnglish(state.Attention))
		view.Repair = &site
	case !state.Exists:
		is(texts.Of("sites_show.missing"), orange, texts.Of("sites_show.not_there"))
		if site.Creating() {
			break // the header says what to do
		}
		// Whatever would apply the settings creates an empty site, see lockReason.
		view.Class, view.Missing = red, &missingSite{Site: site}
		switch last, err := s.backupOfMissing(ctx, site.Spec.Domain); {
		case err != nil:
			view.Text = append(view.Text, texts.Of("sites_show.backups_not_known", "reason", aboutAgent(err)))
		case last.IsZero():
			view.Text = append(view.Text, texts.Of("sites_show.no_backup"))
		default:
			view.Text, view.Missing.Backups = append(view.Text, texts.Of("sites_show.some_backups", "time", last)), true
		}
	case notTaken(ctx, site) != nil:
		is(texts.Of("sites_show.not_taken"), orange, notTaken(ctx, site))
	case awaitsSettings(site):
		is(texts.Of("sites_show.restored"), orange, withoutSettings(ctx, site.Spec.Domain))
	case len(state.Drift) > 0:
		is(changed, orange, texts.Of("sites_show.drift"))
		view.Drift, view.Repair = state.Drift, &site
	// Somebody may have deleted the site on the server and restored an older backup of it.
	case settled && state.Applied != "" && state.Applied != site.Spec.Fingerprint():
		is(changed, orange, texts.Of("sites_show.other_settings"))
		view.Others, view.Repair = true, &site
	case site.Job.Status == store.JobInterrupted:
		// The agent knows only what it applied last, not the present settings.
		is(before, gray, texts.Of("sites_show.maybe_changed"))
	case !settled && site.Job.Op == api.OpSiteApply && state.Applied != "" && state.Applied == site.Spec.Fingerprint():
		is(texts.Of("sites_show.not_complete"), orange, texts.Of("sites_show.end_failed"))
	case !settled:
		is(before, gray, texts.Of("sites_show.unchanged"))
	default:
		is(texts.Of("sites_show.in_order"), green, texts.Of("sites_show.matches"))
	}
	return view
}

type changedFiles struct {
	Domain  ident.Domain
	Files   []string
	Problem texts.Text // why they are not known
}

// changedByHand is a part of the pages whose forms apply a site. It names the files that
// somebody has changed on the server, because each of these forms writes them again.
func (s *server) changedByHand(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	state, err := callAgent[api.SiteState](r.Context(), s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	view := changedFiles{Domain: site.Spec.Domain, Files: state.ByHand}
	if err != nil {
		view.Problem = aboutAgent(err)
	}
	return s.renderBlock(w, r, "sites_show", "changed-by-hand", view)
}

func (s *server) siteSettingsPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderSettings(w, r, http.StatusOK, site, nil, s.settingsOf(r, site))
}

type siteSettings struct {
	Form        siteForm
	Resend      bool       // the form can be sent again although a job runs
	Locked      texts.Text // why the form cannot be used, see lockReason
	OffOnly     bool       // Locked, but the site can still be turned off, and the form has nothing else
	DeleteError texts.Text // about the domain that confirms a deletion, or nil
	Absent      bool       // the server does not have the site, so there is nothing to delete but what the panel has
	OldPHP      texts.Text // the version is at its end of life, or nil
	NamePattern string     // of the domain that confirms a deletion, for the browser
}

func (s *server) settingsOf(r *http.Request, site store.Site) siteSettings {
	form := formOf(site.Spec)
	s.offerPHP(r.Context(), &form)
	return siteSettings{Form: form}
}

// Off says beside the box what it does to turn the site off, because no question does.
func (siteSettings) Off(site store.Site) texts.Text {
	keys := sitePathOf(site) + "/ssh"
	switch {
	case site.Spec.PHP != nil:
		return texts.Of("sites_settings.off", "ssh", keys)
	case site.Spec.Proxy != nil:
		return texts.Of("sites_settings.off_proxy", "ssh", keys)
	}
	return texts.Of("sites_settings.off_static", "ssh", keys)
}

// DeletionOpen reports whether the form for the deletion is unfolded: it comes back, or it is the only one that can be used.
func (s siteSettings) DeletionOpen() bool { return s.DeleteError != nil || s.Locked != nil }

func (s *server) renderSettings(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, settings siteSettings) error {
	var unsure bool
	settings.Locked, unsure = s.lockOf(r.Context(), site)
	settings.OffOnly = unsure && site.Spec.Enabled
	settings.Absent = s.absent(r.Context(), site.Spec.Domain)
	if php := site.Spec.PHP; php != nil && unsupported(php.Version, s.now()) {
		settings.OldPHP = texts.Of("sites_settings.old_php", "version", texts.Of("sites_php.version", "version", php.Version), "day", texts.Day(php.Version.EOL()))
	}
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
	notice := texts.Of("sites_settings.changed")
	if typed != nil {
		settings.Form.noteDifferences(*typed)
		notice = texts.Of("sites_settings.changed_typed")
	}
	return s.renderSettings(w, r, http.StatusConflict, site, notice, settings)
}

// lockReason says why a site can only be deleted, or returns nil. Its deletion may
// have begun and not finished, which only the agent knows. A deletion that was
// refused at its start changes nothing.
func (s *server) lockReason(ctx context.Context, site store.Site) texts.Text {
	reason, _ := s.lockOf(ctx, site)
	return reason
}

// lockOf also reports whether it is only that the agent does not tell whether the deletion has begun.
func (s *server) lockOf(ctx context.Context, site store.Site) (reason texts.Text, unsure bool) {
	if troubles, err := s.siteTroubles(ctx, site); err == nil && troubles[site.ID] != nil && troubles[site.ID].Missing {
		// The agent looks again before it applies anything, see api.SiteApply.
		return texts.Of("site_blocks.locked_missing", "overview", sitePathOf(site)), false
	}
	if reason := notTaken(ctx, site); reason != nil {
		return reason, false
	}
	if awaitsSettings(site) {
		return withoutSettings(ctx, site.Spec.Domain), false
	}
	if site.Status() != store.SiteAttention {
		return nil, false
	}
	deletion := site.Job.Op == api.OpSiteDelete
	state, err := callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	switch {
	case state.Deleting || deletion && state.Busy:
		return texts.Of("site_blocks.locked_deleting"), false
	case err != nil && deletion:
		return texts.Of("site_blocks.locked_not_known", "reason", aboutAgent(err)), true
	}
	return nil, false
}

// changedSite reads the form for the settings of a site. ok is false if it has answered.
func (s *server) changedSite(w http.ResponseWriter, r *http.Request) (site store.Site, form siteForm, spec api.SiteSpec, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	form = readSiteForm(r.PostForm)
	if !r.PostForm.Has("kind") { // see siteSettings.OffOnly
		form = formOf(site.Spec)
		form.Enabled = r.PostForm.Has("enabled")
	}
	switch {
	case versionOf(r) != site.Version():
		return site, form, spec, false, s.renderChangedSettings(w, r, &form)
	case site.Status() == store.SiteWorking:
		s.offerPHP(r.Context(), &form)
		return site, form, spec, false, s.renderSettings(w, r, http.StatusConflict, site, texts.Of("common.site_busy_nothing_saved"), siteSettings{Form: form, Resend: true})
	}
	if spec = site.Spec; form.fill(&spec) && onlyTurnsOff(site.Spec, spec) && !s.deletionBegun(r.Context(), site) {
		visitOf(r).asked = true // about nothing: see onlyTurnsOff
		return site, form, spec, true, nil
	}
	s.offerPHP(r.Context(), &form)
	if s.lockReason(r.Context(), site) != nil {
		return site, form, spec, false, s.renderSettings(w, r, http.StatusConflict, site, nil, siteSettings{Form: form})
	}
	spec = site.Spec
	refused := !form.fill(&spec) || !s.acceptKind(r.Context(), &form, site, spec) || !acceptNames(s.serverNow(r.Context()), &form, spec) || !s.acceptTarget(r.Context(), &form, spec, site.Spec.Proxy)
	if !refused { // before somebody uses up a code for it
		if err = s.Store.CheckNames(r.Context(), site.ID, spec); form.taken(err, spec) {
			refused = true
		} else if err != nil {
			return site, form, spec, false, err
		}
	}
	if refused {
		return site, form, spec, false, s.renderSettings(w, r, http.StatusUnprocessableEntity, site, nil, siteSettings{Form: form})
	}
	return site, form, spec, true, nil
}

// onlyTurnsOff reports whether a form does nothing but turn a site off. That is the emergency switch: it is done at once, without
// a question and whatever the agent answers, or if it does not. What stops then stands beside the box. The job brings all
// settings of the panel, also those with which the server is stricter, except for a wider network, which an SSH session could use
// (updateSite). What opens by that is said, with a code, once the site is enabled (opensWhenEnabled). If the server does not have the site any more, the agent refuses the job.
func onlyTurnsOff(before, after api.SiteSpec) bool {
	was := after
	was.Enabled = true
	return before.Enabled && !after.Enabled && was.Fingerprint() == before.Fingerprint()
}

// deletionBegun reports whether nothing about a site can be changed any more, for certain: it is half deleted, or the panel does
// not have its settings yet.
func (s *server) deletionBegun(ctx context.Context, site store.Site) bool {
	if notTaken(ctx, site) != nil || awaitsSettings(site) {
		return true
	}
	if site.Status() != store.SiteAttention || site.Job.Op != api.OpSiteDelete {
		return false
	}
	state, err := callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	return err == nil && (state.Deleting || state.Busy)
}

// prepareChange checks everything about new settings except the code, and says what they interrupt and open. A code is needed
// for those which show or run other files, lead the requests elsewhere, or bring a site back.
func (s *server) prepareChange(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, _, spec, ok, err := s.changedSite(w, r)
	if !ok {
		return nil, false, err
	}
	if onlyTurnsOff(site.Spec, spec) {
		return nil, true, nil
	}
	does := siteOpens(site.Spec, spec)
	does = append(does, s.opensOnServer(r.Context(), site, spec, does)...)
	visitOf(r).needsCode = len(does) > 0
	rest := s.interrupts(r.Context(), site, spec)
	switch {
	case len(does)+len(rest) == 0:
		return nil, true, nil
	case len(does) > 0 && len(rest) > 0:
		rest = append([]texts.Text{texts.Of("sites_settings.ask_also")}, rest...)
	}
	return texts.Lines(slices.Concat([]texts.Text{texts.Of("sites_settings.ask_change", "site", spec.Domain)}, does, rest)...), true, nil
}

// interrupts says what the job that brings these settings to the server interrupts or takes away there. The server can have others
// than the panel, for example after a job that has failed, so what counts is what it has. What nobody has changed in the form
// stands under a line of its own.
func (s *server) interrupts(ctx context.Context, site store.Site, after api.SiteSpec) []texts.Text {
	from := func(before api.SiteSpec) []texts.Text {
		return append(otherChanges(before, after), s.programsRestart(ctx, before, after)...)
	}
	record, err := s.recordOf(ctx, site)
	switch {
	case record == nil && s.neverThere(ctx, site.Spec.Domain):
		return from(site.Spec)
	case record == nil:
		reason := texts.Of("sites_access.now_not_told")
		if err != nil {
			reason = aboutAgent(err)
		}
		return append(from(site.Spec), texts.Point(texts.Of("sites_settings.rest_not_known", "reason", reason)))
	}
	there := from(*record)
	if record.Fingerprint() == site.Spec.Fingerprint() {
		return there
	}
	form := from(site.Spec)
	more := slices.DeleteFunc(slices.Clone(there), func(line texts.Text) bool { return isSaid(form, line) })
	lines := slices.DeleteFunc(there, func(line texts.Text) bool { return isSaid(more, line) })
	if len(more) > 0 {
		lines = append(append(lines, texts.Of("sites_settings.rest_there")), more...)
	}
	return lines
}

// siteOpens says what a change of settings gives to visitors, or to whoever can put files into
// the site, that they did not have before.
func siteOpens(before, after api.SiteSpec) []texts.Text {
	var does []texts.Text
	add := func(text texts.Text) { does = append(does, text) }
	was, is := kindOf(before), kindOf(after)
	if was != is {
		add(texts.Of("sites_settings.ask_kind", "now", is.Label, "before", was.Label))
	}
	shows := after.Kind != api.KindProxy && (before.Kind == api.KindProxy || before.PublicDir != after.PublicDir)
	if shows {
		add(texts.Of("sites_settings.ask_public", "dir", path.Join(api.WebDir, after.Domain.String(), after.PublicDir.String())))
	}
	if shows || was != is {
		add(texts.Of("sites_settings.ask_files_stay"))
	}
	if after.Proxy != nil && (before.Proxy == nil || *before.Proxy != *after.Proxy || after.AnyCertificate && !before.AnyCertificate) {
		does = append(does, proxyQuestion(after))
	}
	if after.Enabled && !before.Enabled {
		add(texts.Of("sites_settings.ask_enabled"))
	}
	// Another site may have given it up a moment ago, without a code: then its visitors get to
	// this one, with their cookies.
	if added := newNames(before.Aliases, after.Aliases); len(added) > 0 {
		add(texts.Of("sites_settings.ask_names", "names", added))
	}
	return does
}

// programsRestart says which programs of a site restart because it gets another version of PHP. Those that are set apart do not.
func (s *server) programsRestart(ctx context.Context, before, after api.SiteSpec) []texts.Text {
	if before.PHP == nil || after.PHP == nil || before.PHP.Version == after.PHP.Version || !before.Enabled || !after.Enabled {
		return nil
	}
	state, err := callAgent[api.ProgramsStatus](ctx, s, api.OpProgramsStatus, api.SiteRef{Domain: after.Domain})
	if err != nil {
		return []texts.Text{texts.Point(texts.Of("sites_settings.rest_any_programs"))}
	}
	var names []texts.Text
	for _, one := range state.Programs {
		if one.Enabled && !one.Apart {
			names = append(names, texts.Verbatim(one.Name.String()))
		}
	}
	if len(names) == 0 {
		return nil
	}
	return []texts.Text{texts.Point(texts.Of("sites_settings.rest_programs", "programs", names))}
}

// otherChanges says what a change of settings interrupts or takes away, for which nobody needs a code, each as a point of a list.
func otherChanges(before, after api.SiteSpec) (changes []texts.Text) {
	add := func(text texts.Text) { changes = append(changes, texts.Point(text)) }
	if gone := newNames(after.Aliases, before.Aliases); len(gone) > 0 {
		add(texts.Of("sites_settings.rest_names", "names", gone))
	}
	switch goesOn := before.Enabled && after.Enabled; {
	case before.PHP == nil:
	case after.PHP == nil && goesOn:
		add(texts.Of("sites_settings.rest_php_stops"))
	case after.PHP == nil || before.PHP.Version == after.PHP.Version:
	case goesOn:
		add(texts.Of("sites_settings.rest_php", "now", after.PHP.Version, "before", before.PHP.Version))
	default: // nothing of it runs
		add(texts.Of("sites_settings.rest_php_off", "now", after.PHP.Version, "before", before.PHP.Version))
	}
	if before.AnyCertificate && !after.AnyCertificate && after.Proxy != nil && strings.HasPrefix(after.Proxy.String(), "https://") {
		add(texts.Of("sites_settings.rest_certificate"))
	}
	if before.Enabled && !after.Enabled {
		switch {
		case before.PHP != nil:
			add(texts.Of("sites_settings.rest_disabled"))
		case before.Proxy != nil:
			add(texts.Of("sites_settings.rest_disabled_proxy", "target", before.Proxy))
		default:
			add(texts.Of("sites_settings.rest_disabled_static"))
		}
		add(texts.Of("sites_settings.rest_keys_stay"))
	}
	return changes
}

// newNames returns those of after that are not in before.
func newNames(before, after []ident.Domain) []string {
	var names []string
	for _, name := range after {
		if !slices.Contains(before, name) {
			names = append(names, name.String())
		}
	}
	return names
}

// changeSite runs after prepareChange.
func (s *server) changeSite(w http.ResponseWriter, r *http.Request) error {
	site, form, spec, ok, err := s.changedSite(w, r)
	if !ok {
		return err
	}
	title := texts.Of("titles.site_change", "site", spec.Domain)
	changed, err := s.updateSite(r, site, func(spec *api.SiteSpec) { form.fill(spec) }, title)
	if errors.Is(err, store.ErrSiteChanged) {
		return s.renderChangedSettings(w, r, &form)
	}
	if errors.Is(err, store.ErrHasRedis) { // since a moment ago
		form.Errors["kind"] = kindWithRedis()
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, nil, siteSettings{Form: form})
	}
	if errors.Is(err, store.ErrHasPrograms) {
		form.Errors["kind"] = kindWithPrograms()
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, nil, siteSettings{Form: form})
	}
	if form.taken(err, spec) {
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, nil, siteSettings{Form: form})
	}
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}

// applySite brings the server to the settings as they are.
func (s *server) applySite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if versionOf(r) == site.Version() && s.lockReason(r.Context(), site) != nil {
		return s.renderSettings(w, r, http.StatusConflict, site, nil, s.settingsOf(r, site))
	}
	title := texts.Of("titles.site_apply", "site", site.Spec.Domain)
	site, err = s.updateSite(r, site, nil, title)
	return s.siteJob(w, r, api.OpSiteApply, title, site, err)
}

// prepareRecreation checks everything about a new beginning of a site except the code.
func (s *server) prepareRecreation(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, false, err
	}
	if versionOf(r) != site.Version() {
		return nil, false, s.siteJob(w, r, api.OpSiteApply, nil, site, store.ErrSiteChanged)
	}
	if site.Status() == store.SiteWorking {
		return nil, false, siteBusy()
	}
	troubles, err := s.siteTroubles(r.Context(), site)
	if err != nil {
		return nil, false, &statusError{http.StatusServiceUnavailable, texts.Of("sites_settings.maybe_there")}
	}
	if trouble := troubles[site.ID]; trouble == nil || !trouble.Missing {
		return nil, false, s.renderOverview(w, r, http.StatusConflict, site, texts.Of("sites_show.site_is_there"))
	}
	if s.restoreGoesOn(r.Context(), site.Spec.Domain) {
		return nil, false, s.renderOverview(w, r, http.StatusConflict, site, restoreGoesOnNotice)
	}
	listed := []texts.Text{texts.Of("sites_settings.listed_cron"), texts.Of("sites_settings.listed_keys")}
	if redis, err := s.Store.Redis(r.Context(), site.ID); err != nil {
		return nil, false, err
	} else if len(redis.Instances) > 0 {
		listed = append(listed, texts.Verbatim("Redis"))
	}
	if programs, err := s.Store.Programs(r.Context(), site.ID); err != nil {
		return nil, false, err
	} else if len(programs.Programs) > 0 {
		listed = append(listed, texts.Of("sites_settings.listed_programs"))
	}
	network := []texts.Text{texts.Of("sites_settings.ask_recreate_network", "network", networkNamed(site.Spec.Network)), applicationNote(site.Spec)}
	if why := notClosable(s.serverNow(r.Context())); why != nil && site.Spec.Network.Closed {
		network = append(network, texts.Of("sites_settings.ask_not_closable", "why", why))
	}
	return texts.Lines(texts.Of("sites_settings.ask_recreate", "site", site.Spec.Domain, "listed", listed), texts.Sentences(network...), s.earlierBackups(r.Context(), site.Spec.Domain)), true, nil
}

// recreateSite runs after prepareRecreation and with a valid code.
func (s *server) recreateSite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	title := texts.Of("titles.site_recreate", "site", site.Spec.Domain)
	site, err = s.Store.RecreateSite(r.Context(), site.ID, versionOf(r), titled(title), visitOf(r).session.UserID, time.Now())
	return s.siteJob(w, r, api.OpSiteApply, title, site, err)
}

// prepareDeletion checks everything about a deletion except the code, which the page with the question asks for: that has
// everything that is lost, also what has come since the form was loaded.
func (s *server) prepareDeletion(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, false, err
	}
	if versionOf(r) != site.Version() {
		return nil, false, s.renderChangedSettings(w, r, nil)
	}
	if site.Status() == store.SiteWorking {
		return nil, false, siteBusy()
	}
	if s.restoreGoesOn(r.Context(), site.Spec.Domain) {
		return nil, false, s.renderSettings(w, r, http.StatusConflict, site, restoreGoesOnNotice, s.settingsOf(r, site))
	}
	if typed := strings.TrimSpace(r.PostForm.Get("confirm_domain")); !strings.EqualFold(typed, site.Spec.Domain.String()) {
		settings := s.settingsOf(r, site)
		settings.DeleteError = texts.Of("sites_settings.enter_to_delete", "site", site.Spec.Domain)
		return nil, false, s.renderSettings(w, r, http.StatusUnprocessableEntity, site, nil, settings)
	}
	return s.deletionOf(r.Context(), site), true, nil
}

// deletionOf says what the deletion of a site deletes, and what stays.
func (s *server) deletionOf(ctx context.Context, site store.Site) texts.Text {
	if s.absent(ctx, site.Spec.Domain) {
		return texts.Lines(texts.Of("sites_settings.ask_delete_absent", "site", site.Spec.Domain, "what", s.listedHere(ctx, site)), s.backupsLeft(ctx, site.Spec.Domain))
	}
	what := []texts.Text{texts.Of("sites_settings.ask_delete_logs"), texts.Of("sites_settings.ask_delete_user")}
	list, err := callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: site.Spec.Domain})
	var names []texts.Text
	for _, db := range list.Databases {
		names = append(names, texts.Verbatim(db.Name.String()))
	}
	switch {
	case len(names) == 1:
		what = append(what, texts.Of("sites_settings.ask_delete_database", "name", names[0]))
	case len(names) > 1:
		what = append(what, texts.Of("sites_settings.ask_delete_databases", "names", names))
	}
	sentences := []texts.Text{texts.Of("sites_settings.ask_delete", "site", site.Spec.Domain, "dir", path.Join(api.WebDir, site.Spec.Domain.String()), "what", what)}
	if err != nil {
		sentences = append(sentences, texts.Of("sites_settings.ask_delete_unlisted"))
	}
	return texts.Lines(texts.Sentences(sentences...), texts.Sentences(s.alsoDeleted(ctx, site)...), s.afterDeletion(ctx, site))
}

// listedHere names what the panel has of a site that the server does not have.
func (s *server) listedHere(ctx context.Context, site store.Site) []texts.Text {
	cron, cronErr := s.Store.CronJobs(ctx, site.ID)
	keys, keysErr := s.Store.SSHKeys(ctx, site.ID)
	if cronErr != nil || keysErr != nil {
		return []texts.Text{texts.Of("sites_settings.the_lists")}
	}
	all := []texts.Text{texts.Of("sites_settings.n_cron", "n", len(cron.Jobs)), texts.Of("sites_settings.n_keys", "n", len(keys.Keys))}
	if programs, err := s.Store.Programs(ctx, site.ID); err == nil && len(programs.Programs) > 0 {
		all = append(all, texts.Of("sites_settings.n_programs", "n", len(programs.Programs)))
	}
	if redis, err := s.Store.Redis(ctx, site.ID); err == nil && len(redis.Instances) > 0 {
		all = append(all, texts.Of("sites_settings.redis_settings"))
	}
	return all
}

// cronAndKeys counts what there is of both.
func cronAndKeys(cron, keys int) (has []texts.Text) {
	if cron > 0 {
		has = append(has, texts.Of("sites_settings.n_cron", "n", cron))
	}
	if keys > 0 {
		has = append(has, texts.Of("sites_settings.n_keys", "n", keys))
	}
	return has
}

// alsoDeleted names what else goes with a site.
func (s *server) alsoDeleted(ctx context.Context, site store.Site) []texts.Text {
	cron, keys, err := s.belongings(ctx, site.Spec.Domain)
	tls, tlsErr := callAgent[api.TLSState](ctx, s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil || tlsErr != nil {
		return []texts.Text{texts.Of("sites_settings.ask_delete_any")}
	}
	goes := []texts.Text{texts.Of("sites_settings.ask_delete_certificates")}
	if has := cronAndKeys(cron, keys); len(has) > 0 {
		goes[0] = texts.Of("sites_settings.ask_delete_has", "what", has)
	}
	if tls.Uploaded != nil {
		goes = append(goes, texts.Of("sites_settings.ask_delete_uploaded"))
	}
	if redis, err := s.redisNamesOf(ctx, site); err != nil || redis.Unknown && !redis.some() {
		goes = append(goes, texts.Of("sites_settings.ask_delete_any_redis"))
	} else if redis.some() {
		goes = append(goes, texts.Of("sites_settings.ask_delete_redis"))
	}
	if programs, err := s.hasPrograms(ctx, site); err != nil || programs.unknown && !programs.some {
		goes = append(goes, texts.Of("sites_settings.ask_delete_any_programs"))
	} else if programs.some {
		goes = append(goes, texts.Of("sites_settings.ask_delete_programs"))
	}
	return goes
}

// deleteSite runs after prepareDeletion and with a valid code.
func (s *server) deleteSite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	title := texts.Of("titles.site_delete", "site", site.Spec.Domain)
	site, err = s.Store.DeleteSite(r.Context(), site.ID, versionOf(r), titled(title), visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrSiteChanged) {
		return s.renderChangedSettings(w, r, nil)
	}
	return s.siteJob(w, r, api.OpSiteDelete, title, site, err)
}

// acceptKind notes at the field of the form if the site cannot have the kind of spec, because it has
// Redis or programs. If that is not known, the form is accepted: the agent looks again.
func (s *server) acceptKind(ctx context.Context, form *siteForm, site store.Site, spec api.SiteSpec) bool {
	if spec.PHP != nil || site.Spec.PHP == nil {
		return true
	}
	if redis, err := s.redisNamesOf(ctx, site); err == nil && redis.some() {
		form.Errors["kind"] = kindWithRedis()
		return false
	}
	if programs, err := s.hasPrograms(ctx, site); err == nil && programs.some {
		form.Errors["kind"] = kindWithPrograms()
		return false
	}
	return true
}

func kindWithRedis() texts.Text    { return texts.Of("sites_settings.has_redis") }
func kindWithPrograms() texts.Text { return texts.Of("sites_settings.has_programs") }

// acceptTakeover is acceptKind for a site that the panel does not list. The server can have it already, and
// without PHP there would be no tab on which its Redis can be removed, or its programs.
func (s *server) acceptTakeover(ctx context.Context, form *siteForm, spec api.SiteSpec) bool {
	if spec.PHP != nil {
		return true
	}
	if redis, err := s.redisStatusOf(ctx, spec.Domain); err == nil && len(redis.Instances) > 0 {
		form.Errors["kind"] = texts.Of("sites_new.there_with_redis")
		return false
	}
	if n, err := s.programsOnServer(ctx, spec.Domain); err == nil && n > 0 {
		form.Errors["kind"] = texts.Of("sites_new.there_with_programs")
		return false
	}
	return true
}

// acceptNames notes at the field of the form if the site is to have the domain of the panel. Without
// an answer the form is accepted: the agent looks again when it applies the site.
func acceptNames(server *api.ServerStatus, form *siteForm, spec api.SiteSpec) bool {
	if server == nil || server.Panel == (ident.Domain{}) || server.Panel != spec.Domain && !slices.Contains(spec.Aliases, server.Panel) {
		return true
	}
	form.Errors[form.fieldOf(server.Panel, spec)] = texts.Of("site_blocks.name_of_the_panel", "name", server.Panel)
	return false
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
	form.Errors["proxy"] = texts.OnlyEnglish(sentence(errors.New(verdict.Refusal)))
	return false
}

// heard are the answers of the agent to one page of which several parts need the same, so that no part says something else than
// another one because the server has changed between two questions.
type heard struct {
	ctx context.Context // that of the page: a question goes on although the part that has asked first has given up

	mu       sync.Mutex
	all      map[string]func() (json.RawMessage, error)
	answered bool     // at least once, also with an error
	took     []string // how long each question took, see timing
}

type heardKey struct{}

// askingOnce makes callAgent ask each question only once, with the limits of the overview. It is only for a page that changes
// nothing.
func askingOnce(ctx context.Context) (context.Context, *heard) {
	all := &heard{ctx: ctx, all: map[string]func() (json.RawMessage, error){}}
	return context.WithValue(ctx, heardKey{}, all), all
}

// timing has how long each question took, as the header Server-Timing has it: a browser shows that beside the request.
func (h *heard) timing() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.took, ", ")
}

func (h *heard) ask(s *server, op string, req any) (json.RawMessage, error) {
	limit := s.agentTimeout
	if longer, ok := s.overviewLimits[op]; ok {
		limit = longer
	}
	ctx, cancel := context.WithTimeout(h.ctx, limit)
	defer cancel()
	began := time.Now()
	answer, err := rpc.Call[any, json.RawMessage](ctx, s.Agent, op, req, nil)
	var reported *rpc.Error
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answered = h.answered || err == nil || errors.As(err, &reported)
	h.took = append(h.took, fmt.Sprintf("%s;dur=%.1f", op, time.Since(began).Seconds()*1000))
	return answer, err
}

// unheard notes for a part of a page why it has not got all answers.
type unheard struct{ late, failed atomic.Bool }

type unheardKey struct{}

// note is called by several goroutines at once, so it never takes back what another one has found.
func (u *unheard) note(err error) {
	if isLateAnswer(err) {
		u.late.Store(true)
	} else {
		u.failed.Store(true)
	}
}

// onlyLate reports whether all that is missing was only not told in time: nothing has failed.
func (u *unheard) onlyLate() bool { return u.late.Load() && !u.failed.Load() }

// isLateAnswer reports whether the agent was there, and only took longer than a page waits.
func isLateAnswer(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, rpc.ErrNotConnected)
}

func askOnce[Resp any](ctx context.Context, s *server, op string, req any) (resp Resp, err error) {
	known, ok := ctx.Value(heardKey{}).(*heard)
	if !ok {
		return rpc.Call[any, Resp](ctx, s.Agent, op, req, nil)
	}
	question, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	known.mu.Lock()
	ask, ok := known.all[op+" "+string(question)]
	if !ok {
		ask = sync.OnceValues(func() (json.RawMessage, error) { return known.ask(s, op, req) })
		known.all[op+" "+string(question)] = ask
	}
	known.mu.Unlock()
	answer, err := ask()
	if part, ok := ctx.Value(unheardKey{}).(*unheard); ok && err != nil {
		part.note(err)
	}
	if err != nil {
		return resp, err
	}
	err = json.Unmarshal(answer, &resp) // each part gets one of its own, which it can change
	return resp, err
}

// callAgent asks the agent something for a page, which must not wait for long.
func callAgent[Resp any](ctx context.Context, s *server, op string, req any) (Resp, error) {
	return callAgentWithin[Resp](ctx, s, s.agentTimeout, op, req)
}

func callAgentWithin[Resp any](ctx context.Context, s *server, limit time.Duration, op string, req any) (Resp, error) {
	if s.agentRoom != nil {
		select {
		case s.agentRoom <- struct{}{}:
			defer func() { <-s.agentRoom }()
		case <-ctx.Done():
			var none Resp
			return none, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	resp, err := askOnce[Resp](ctx, s, op, req)
	if err != nil {
		s.Log.Warn("no answer from the agent for a page", "op", op, "error", err)
	}
	return resp, err
}

// aboutAgent explains an error of callAgent.
func aboutAgent(err error) texts.Text {
	var reported *rpc.Error
	if errors.As(err, &reported) {
		return texts.Of("common.agent_could_not_check")
	}
	if isLateAnswer(err) {
		return texts.Of("common.agent_late")
	}
	return texts.Of("common.agent_not_reached")
}

// offerPHP fills in the PHP versions that a form offers.
func (s *server) offerPHP(ctx context.Context, form *siteForm) {
	list, err := callAgent[api.PHPList](ctx, s, api.OpPHPList, struct{}{})
	for _, v := range list.Versions {
		form.Versions = append(form.Versions, v.String())
	}
	switch {
	case err != nil:
		form.NoVersions = texts.Of("site_blocks.no_versions_known", "reason", aboutAgent(err))
	case len(form.Versions) == 0:
		form.NoVersions = texts.Of("site_blocks.no_versions")
	}
}
