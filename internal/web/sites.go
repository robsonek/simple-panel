package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	missing := &statusError{http.StatusNotFound, "This site does not exist. It may have been deleted."}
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
func (s *server) siteJob(w http.ResponseWriter, r *http.Request, op, title string, site store.Site, err error) error {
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
	s.importSites(r)
	sites, err := s.Store.Sites(r.Context())
	if err != nil {
		return err
	}
	old := map[string]bool{} // versions without security fixes
	for _, v := range ident.PHPVersions() {
		old[v.String()] = unsupported(v, s.now()) != ""
	}
	troubles, err := s.siteTroubles(r.Context(), sites...)
	return s.render(w, r, http.StatusOK, "sites_list", texts.Of("sites_list.title"), struct {
		Sites       []store.Site
		Sizes       map[int64]texts.Text
		Wait        string
		Unsupported map[string]bool
		Troubles    map[int64]*siteTrouble
		Unchecked   bool
	}{sites, s.sizesOf(r.Context(), sites), waitURL(sites...), old, troubles, err != nil && len(sites) > 0})
}

// siteTrouble is what an owner has to know at once about a site on the server.
type siteTrouble struct {
	statusLabel
	Key               string // one of status.Keys
	Kind, Title, Text string // of the warning on the first page
	Missing           bool   // the server does not have the site any more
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
		trouble := func(key, kind string, label texts.Text, title, text string) {
			class := map[string]string{"danger": "status-red", "warning": "status-orange"}[kind]
			troubles[site.ID] = &siteTrouble{statusLabel{label, class}, key, kind, title, text, !there}
		}
		switch {
		case !there:
			trouble("site-missing", "danger", texts.Of("common.site_missing"), name+" is not on this server any more", "Nobody reaches it here. Somebody may have deleted it on the server. Its page says how to have it back, and can delete it here as well.")
		case state.State == api.SiteNoFiles:
			trouble("site-damaged", "danger", texts.Of("common.site_no_files"), "The files of "+name+" are gone", "The directory "+path.Join(api.WebDir, name)+" is not there any more, so visitors get an error. The page of the site says how to bring it back.")
		case state.State == api.SiteNoUser:
			trouble("site-damaged", "danger", texts.Of("common.site_no_user"), "The system user of "+name+" is gone", "Neither its PHP nor its cron jobs and programs can run without it. Apply the site again: that creates the user again.")
		case state.State == api.SiteIncomplete:
			trouble("site-unfinished", "danger", texts.Of("common.site_not_complete"), name+" was not completely created", "Apply its settings again on its page, or delete it.")
		case state.State == api.SiteCutOff:
			trouble("site-unfinished", "danger", texts.Of("common.site_not_complete"), "The last change of "+name+" is not finished", "Its page says why. To apply its settings again there finishes it.")
		case state.State == api.SiteDeletion:
			trouble("site-unfinished", "danger", texts.Of("common.site_not_deleted"), "The deletion of "+name+" was cut off", "Delete it again on its page to finish that.")
		case state.State == api.SiteRestoring:
			trouble("site-unfinished", "danger", texts.Of("common.site_being_restored"), "A restore of "+name+" was cut off", state.Text)
		case state.State == api.SiteUnknown:
			trouble("site-unknown", "warning", texts.Of("common.site_unknown"), "It is not known how "+name+" is", "A record of it on the server cannot be read. "+inAgentLog)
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
	form := siteForm{New: true, WWW: true, Kind: defaultKind, PublicDir: defaultPublicDir, LaravelDir: defaultLaravelDir, CannotClose: whyNotClosed(s.serverNow(r.Context()))}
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

// newSite reads the form for a new site. ok is false if it has answered.
func (s *server) newSite(w http.ResponseWriter, r *http.Request) (form siteForm, spec api.SiteSpec, ok bool, err error) {
	form = readSiteForm(r.PostForm)
	server := s.serverNow(r.Context())
	form.New, form.CannotClose = true, whyNotClosed(server)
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
func (s *server) prepareCreation(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	form, spec, ok, err := s.newSite(w, r)
	if !ok {
		return "", false, err
	}
	var does []string
	network, kept := api.NetworkSpec{Closed: form.CannotClose == ""}, false
	state, err := callAgent[api.SiteState](r.Context(), s, api.OpSiteStatus, api.SiteRef{Domain: spec.Domain})
	switch {
	case err != nil:
		visitOf(r).takesOver = true
		does = append(does, fmt.Sprintf("%s It is therefore not known whether the server has a site %s already. If it has, this takes it over: its files, databases, cron jobs, programs, SSH keys and Redis stay, and its settings are replaced by those of this form.", agentProblem(err), spec.Domain))
	case state.Exists:
		visitOf(r).takesOver = true
		does = append(does, s.takeover(r.Context(), spec))
		if present, err := s.recordOf(r.Context(), store.Site{Spec: spec}); err == nil && present != nil {
			network, kept = present.Network, true
			does = append(does, differences(*present, spec)...)
			does = append(does, s.opensForVisitors(r.Context(), store.Site{Spec: spec}, spec, does, func(*api.SiteSpec) {})...)
		}
	default:
		if text := s.earlierBackups(r.Context(), spec.Domain); text != "" {
			does = append(does, text)
		}
	}
	if spec.Proxy != nil && !slices.Contains(does, proxyQuestion(spec)) {
		does = append(does, proxyQuestion(spec))
	}
	switch takesOver := visitOf(r).takesOver; {
	case kept:
		does = append(does, "What it reaches in the network stays: "+networkNamed(network)+applicationNote(spec))
		if network.Closed && form.CannotClose != "" {
			does = append(does, form.CannotClose+" Until that is repaired, the site cannot be taken over.")
		}
	case !network.Closed && takesOver:
		does = append(does, form.CannotClose+" So the network of "+spec.Domain.String()+" is open then, also if it was closed: "+opensEverything+applicationNote(spec))
	case !network.Closed:
		does = append(does, form.CannotClose+" So the network of "+spec.Domain.String()+" is open: "+opensEverything+applicationNote(spec))
	case takesOver:
		does = append(does, networkTaken+applicationNote(spec))
	case spec.Proxy != nil:
		does = append(does, "The network of the site is closed."+applicationNote(spec))
	}
	visitOf(r).network = &network
	if len(does) == 0 {
		return "", true, nil
	}
	return strings.Join(does, "\n"), true, nil
}

// earlierBackups says what it means to create a site of which there are only backups, or
// returns "". Whoever has lost a server may want to have that one back.
func (s *server) earlierBackups(ctx context.Context, domain ident.Domain) string {
	last, err := s.backupOfMissing(ctx, domain)
	if err != nil {
		return fmt.Sprintf("%s It is therefore not known whether there are backups of a site %s, for example of a server that was lost. If there are, those of the new site take their place day by day.", agentProblem(err), domain)
	}
	if last.IsZero() {
		return ""
	}
	return fmt.Sprintf("There are backups of a site %s that is not on this server any more, the last one from %s. This creates a new site without its files and databases, and the backups of the new site take the place of the old ones day by day. "+
		"To have the old site back, do not create it here, but restore it on the page Backups.", domain, backupTime(last))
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
func (s *server) takeover(ctx context.Context, spec api.SiteSpec) string {
	cron, keys, err := s.belongings(ctx, spec.Domain)
	databases, databasesErr := callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: spec.Domain})
	has := fmt.Sprintf("It keeps its files, %s, %s and %s.", counted(len(databases.Databases), "database"), counted(cron, "cron job"), counted(keys, "SSH key"))
	if err != nil || databasesErr != nil {
		has = "It keeps its files, databases, cron jobs and SSH keys, which could not be counted right now."
	}
	if redis, err := s.redisStatusOf(ctx, spec.Domain); err != nil || len(redis.Instances) > 0 {
		has += " Any Redis that it has stays as well, and the tab Redis offers to take it over."
	}
	if n, err := s.programsOnServer(ctx, spec.Domain); err != nil || n > 0 {
		has += " Any programs that it has go on running, and the tab Programs offers to take them over."
	}
	return fmt.Sprintf("The server has a site %s already, which the panel does not know, for example because the panel was installed again. This takes it over. %s\n"+
		"Its settings, such as its kind, public directory, PHP version, other names, redirects, password and certificate, are replaced by those of this form, and what the form does not have is reset.", spec.Domain, has)
}

// networkTaken is for a site that is taken over and gets a closed network, because it is not known what it reaches now.
const networkTaken = "It is not known what it reaches in the network now. Its network is closed then: what it needs on this server or in a private network besides its databases and the websites, you allow on its tab Network."

// networkNamed says what a site has, for a question that does not change it.
func networkNamed(network api.NetworkSpec) string {
	text := "its network is " + networkInShort(network)
	if network.Closed {
		return text + "."
	}
	return text + ": " + opensEverything + " You can close it on its tab Network afterwards."
}

// opensEverything is what an open network means, for a question.
const opensEverything = "the site, and whoever breaks into it, reaches everything on this server and in its private networks, also the applications behind other sites, past their passwords."

// serverNow asks the agent how the server is, and returns nil without an answer.
func (s *server) serverNow(ctx context.Context) *api.ServerStatus {
	server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	if err != nil {
		return nil
	}
	return &server
}

// whyNotClosed says why the network of a new site cannot be closed, or returns "". If that is not known, it is closed: then
// the agent refuses the site if it cannot do that.
func whyNotClosed(server *api.ServerStatus) string {
	if reason := notClosable(server); reason != nil {
		return inQuestion(reason)
	}
	return ""
}

// notClosable is whyNotClosed for the pages whose texts are in the files. It returns nil if a network can be closed.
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
func proxyQuestion(spec api.SiteSpec) string {
	text := fmt.Sprintf("All requests for %s, with the passwords and cookies in them, are passed on to %s. If that is inside of this server or its network, visitors get to a program that they may not reach otherwise.", spec.Domain, spec.Proxy)
	if spec.AnyCertificate {
		text += " Its certificate is not checked, so whoever gets in between can read and change everything."
	}
	return text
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
	title := "Create " + spec.Domain.String()
	create := s.Store.CreateSite
	if visitOf(r).takesOver {
		create = s.Store.TakeOverSite
	}
	site, err := create(r.Context(), spec, title, visitOf(r).session.UserID, time.Now())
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
		return s.renderBlock(w, "sites_list", "unlisted-sites", []string(nil)) // the page works without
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
	return s.renderBlock(w, "sites_list", "unlisted-sites", unlisted)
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
		is(texts.Of("common.site_attention"), orange, texts.Verbatim(state.Attention))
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
	return s.renderBlock(w, "sites_show", "changed-by-hand", view)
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
	Resend      bool       // the form can be sent again although a job runs
	Locked      texts.Text // why the form cannot be used, see lockReason
	DeleteError string     // about the domain that confirms a deletion
	Deletion    string     // what it does
	NamePattern string     // of the domain that confirms a deletion, for the browser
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

// lockReason says why a site can only be deleted, or returns nil. Its deletion may
// have begun and not finished, which only the agent knows. A deletion that was
// refused at its start changes nothing.
func (s *server) lockReason(ctx context.Context, site store.Site) texts.Text {
	if troubles, err := s.siteTroubles(ctx, site); err == nil && troubles[site.ID] != nil && troubles[site.ID].Missing {
		// The agent looks again before it applies anything, see api.SiteApply.
		return texts.Of("site_blocks.locked_missing", "overview", sitePathOf(site))
	}
	if reason := notTaken(ctx, site); reason != nil {
		return reason
	}
	if awaitsSettings(site) {
		return withoutSettings(ctx, site.Spec.Domain)
	}
	if site.Status() != store.SiteAttention {
		return nil
	}
	deletion := site.Job.Op == api.OpSiteDelete
	state, err := callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	switch {
	case state.Deleting || deletion && state.Busy:
		return texts.Of("site_blocks.locked_deleting")
	case err != nil && deletion:
		return texts.Of("site_blocks.locked_not_known", "reason", aboutAgent(err))
	}
	return nil
}

// changedSite reads the form for the settings of a site. ok is false if it has answered.
func (s *server) changedSite(w http.ResponseWriter, r *http.Request) (site store.Site, form siteForm, spec api.SiteSpec, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	form = readSiteForm(r.PostForm)
	switch {
	case versionOf(r) != site.Version():
		return site, form, spec, false, s.renderChangedSettings(w, r, &form)
	case site.Status() == store.SiteWorking:
		s.offerPHP(r.Context(), &form)
		return site, form, spec, false, s.renderSettings(w, r, http.StatusConflict, site, busyNotice, siteSettings{Form: form, Resend: true})
	case s.lockReason(r.Context(), site) != nil:
		s.offerPHP(r.Context(), &form)
		return site, form, spec, false, s.renderSettings(w, r, http.StatusConflict, site, "", siteSettings{Form: form})
	}
	s.offerPHP(r.Context(), &form)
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
		return site, form, spec, false, s.renderSettings(w, r, http.StatusUnprocessableEntity, site, "", siteSettings{Form: form})
	}
	return site, form, spec, true, nil
}

// prepareChange checks everything about new settings except the code. That is needed for those
// which show or run other files, lead the requests elsewhere, or bring a site back.
func (s *server) prepareChange(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, spec, ok, err := s.changedSite(w, r)
	if !ok {
		return "", false, err
	}
	does := siteOpens(site.Spec, spec)
	does = append(does, s.opensOnServer(r.Context(), site, spec, does)...)
	if len(does) == 0 {
		return "", true, nil
	}
	return "This changes " + spec.Domain.String() + ":\n" + strings.Join(does, "\n") + alsoChanges(otherChanges(site.Spec, spec)), true, nil
}

// siteOpens says what a change of settings gives to visitors, or to whoever can put files into
// the site, that they did not have before.
func siteOpens(before, after api.SiteSpec) []string {
	var does []string
	if was, is := kindOf(before), kindOf(after); was != is {
		does = append(does, fmt.Sprintf("It becomes %s instead of %s. Other files than before can be shown to visitors or run as programs.", texts.InEnglish(is.Label), texts.InEnglish(was.Label)))
	}
	public := func(spec api.SiteSpec) string {
		return path.Join(api.WebDir, spec.Domain.String(), spec.PublicDir.String())
	}
	if after.Kind != api.KindProxy && (before.Kind == api.KindProxy || before.PublicDir != after.PublicDir) {
		does = append(does, "Everybody can see what is in "+public(after)+", which is the public directory from then on.")
	}
	if after.Proxy != nil && (before.Proxy == nil || *before.Proxy != *after.Proxy || after.AnyCertificate && !before.AnyCertificate) {
		does = append(does, proxyQuestion(after))
	}
	if after.Enabled && !before.Enabled {
		does = append(does, "It is enabled: visitors reach it again, and its programs and enabled cron jobs run again. If it was disabled because somebody had broken in, clean it up first.")
	}
	// Another site may have given it up a moment ago, without a code: then its visitors get to
	// this one, with their cookies.
	if added := newNames(before.Aliases, after.Aliases); len(added) > 0 {
		does = append(does, fmt.Sprintf("It also answers for %s from then on. Whoever opens such a name gets this site, also if it belonged to another one before.", strings.Join(added, ", ")))
	}
	return does
}

// otherChanges says what a change of settings does besides siteOpens.
func otherChanges(before, after api.SiteSpec) string {
	var changes []string
	if gone := newNames(after.Aliases, before.Aliases); len(gone) > 0 {
		changes = append(changes, "it does not answer for "+strings.Join(gone, ", ")+" any more")
	}
	if before.PHP != nil && after.PHP != nil && before.PHP.Version != after.PHP.Version {
		changes = append(changes, fmt.Sprintf("PHP %s instead of %s", after.PHP.Version, before.PHP.Version))
	}
	if before.AnyCertificate && !after.AnyCertificate && after.Proxy != nil && strings.HasPrefix(after.Proxy.String(), "https://") {
		changes = append(changes, "the certificate of the target is checked")
	}
	if before.Enabled && !after.Enabled {
		changes = append(changes, "the site is disabled")
	}
	return strings.Join(changes, "; ")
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
	title := "Change " + spec.Domain.String()
	changed, err := s.updateSite(r, site, func(spec *api.SiteSpec) { form.fill(spec) }, title)
	if errors.Is(err, store.ErrSiteChanged) {
		return s.renderChangedSettings(w, r, &form)
	}
	if errors.Is(err, store.ErrHasRedis) { // since a moment ago
		form.Errors["kind"] = kindWithRedis
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, "", siteSettings{Form: form})
	}
	if errors.Is(err, store.ErrHasPrograms) {
		form.Errors["kind"] = kindWithPrograms
		return s.renderSettings(w, r, http.StatusUnprocessableEntity, site, "", siteSettings{Form: form})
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
	if versionOf(r) == site.Version() && s.lockReason(r.Context(), site) != nil {
		return s.renderSettings(w, r, http.StatusConflict, site, "", s.settingsOf(r, site))
	}
	title := "Apply the settings of " + site.Spec.Domain.String()
	site, err = s.updateSite(r, site, nil, title)
	return s.siteJob(w, r, api.OpSiteApply, title, site, err)
}

// prepareRecreation checks everything about a new beginning of a site except the code.
func (s *server) prepareRecreation(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	if versionOf(r) != site.Version() {
		return "", false, s.siteJob(w, r, api.OpSiteApply, "", site, store.ErrSiteChanged)
	}
	if site.Status() == store.SiteWorking {
		return "", false, siteBusy()
	}
	troubles, err := s.siteTroubles(r.Context(), site)
	if err != nil {
		return "", false, &statusError{http.StatusServiceUnavailable, "It is not known right now whether the server has this site, so nothing was done. Try again in a moment."}
	}
	if trouble := troubles[site.ID]; trouble == nil || !trouble.Missing {
		return "", false, s.renderOverview(w, r, http.StatusConflict, site, texts.Of("sites_show.site_is_there"))
	}
	if s.restoreGoesOn(r.Context(), site.Spec.Domain) {
		return "", false, s.renderOverview(w, r, http.StatusConflict, site, restoreGoesOnNotice)
	}
	listed := []string{"cron jobs", "SSH keys"}
	if redis, err := s.Store.Redis(r.Context(), site.ID); err != nil {
		return "", false, err
	} else if len(redis.Instances) > 0 {
		listed = append(listed, "Redis")
	}
	if programs, err := s.Store.Programs(r.Context(), site.ID); err != nil {
		return "", false, err
	} else if len(programs.Programs) > 0 {
		listed = append(listed, "programs")
	}
	description = fmt.Sprintf("This creates %s anew on the server, with the settings that the panel has and without any files or databases. The %s that the panel still lists come back once you apply them on their tabs.", site.Spec.Domain, enumerate(listed))
	description += "\nIt has the network that the panel has for it: " + networkNamed(site.Spec.Network) + applicationNote(site.Spec)
	if why := whyNotClosed(s.serverNow(r.Context())); why != "" && site.Spec.Network.Closed {
		description += " " + why + " Until that is repaired, the site cannot be created."
	}
	if backups := s.earlierBackups(r.Context(), site.Spec.Domain); backups != "" {
		description += "\n" + backups
	}
	return description, true, nil
}

// recreateSite runs after prepareRecreation and with a valid code.
func (s *server) recreateSite(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	title := "Create " + site.Spec.Domain.String() + " anew"
	site, err = s.Store.RecreateSite(r.Context(), site.ID, versionOf(r), title, visitOf(r).session.UserID, time.Now())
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
	if s.restoreGoesOn(r.Context(), site.Spec.Domain) {
		return "", false, s.renderSettings(w, r, http.StatusConflict, site, texts.InEnglish(restoreGoesOnNotice), s.settingsOf(r, site))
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
	if s.absent(ctx, site.Spec.Domain) {
		listed := "the cron jobs and SSH keys that are listed here"
		cron, cronErr := s.Store.CronJobs(ctx, site.ID)
		keys, keysErr := s.Store.SSHKeys(ctx, site.ID)
		if cronErr == nil && keysErr == nil {
			all := []string{counted(len(cron.Jobs), "cron job"), counted(len(keys.Keys), "SSH key")}
			if programs, err := s.Store.Programs(ctx, site.ID); err == nil && len(programs.Programs) > 0 {
				all = append(all, counted(len(programs.Programs), "program"))
			}
			if redis, err := s.Store.Redis(ctx, site.ID); err == nil && len(redis.Instances) > 0 {
				all = append(all, "the settings of its Redis")
			}
			listed = enumerate(all) + " that are listed here"
		}
		return fmt.Sprintf("The server does not have %s, so this only removes it from the panel, with %s. No backup is made. %s", site.Spec.Domain, listed, s.backupsLeft(ctx, site.Spec.Domain))
	}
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
	text := fmt.Sprintf("This deletes the site %s with all files in %s, %s.", site.Spec.Domain, path.Join(api.WebDir, site.Spec.Domain.String()), what)
	return text + " " + s.alsoDeleted(ctx, site) + " " + s.afterDeletion(ctx, site)
}

// alsoDeleted names what else goes with a site.
func (s *server) alsoDeleted(ctx context.Context, site store.Site) string {
	cron, keys, err := s.belongings(ctx, site.Spec.Domain)
	tls, tlsErr := callAgent[api.TLSState](ctx, s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
	text := fmt.Sprintf("It has %s and %s, which go as well, and so do its certificates.", counted(cron, "cron job"), counted(keys, "SSH key"))
	if err != nil || tlsErr != nil {
		return "Its cron jobs, programs, SSH keys, Redis and certificates go as well, also a certificate that you have uploaded, whose key you cannot get back from the panel."
	}
	if redis, err := s.redisNamesOf(ctx, site); err != nil || redis.Unknown && !redis.some() {
		text += " Any Redis that it has goes with all of its data, which is in no backup."
	} else if redis.some() {
		text += " Its Redis goes with all of its data, which is in no backup."
	}
	const cutOff = " go as well, and what they do not finish within 30 seconds is cut off."
	if programs, err := s.hasPrograms(ctx, site); err != nil || programs.unknown && !programs.some {
		text += " Any programs that it has" + cutOff
	} else if programs.some {
		text += " Its programs" + cutOff
	}
	if tls.Uploaded != nil {
		text += " One of them is the certificate that you have uploaded: you cannot get it or its key back from the panel."
	}
	return text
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

// acceptKind notes at the field of the form if the site cannot have the kind of spec, because it has
// Redis or programs. If that is not known, the form is accepted: the agent looks again.
func (s *server) acceptKind(ctx context.Context, form *siteForm, site store.Site, spec api.SiteSpec) bool {
	if spec.PHP != nil || site.Spec.PHP == nil {
		return true
	}
	if redis, err := s.redisNamesOf(ctx, site); err == nil && redis.some() {
		form.Errors["kind"] = kindWithRedis
		return false
	}
	if programs, err := s.hasPrograms(ctx, site); err == nil && programs.some {
		form.Errors["kind"] = kindWithPrograms
		return false
	}
	return true
}

const (
	kindWithRedis    = "This site has Redis, which only sites with PHP can have. Remove it on the tab Redis first."
	kindWithPrograms = "This site has programs, which only sites with PHP can have. Delete them on the tab Programs first."
)

// acceptTakeover is acceptKind for a site that the panel does not list. The server can have it already, and
// without PHP there would be no tab on which its Redis can be removed, or its programs.
func (s *server) acceptTakeover(ctx context.Context, form *siteForm, spec api.SiteSpec) bool {
	if spec.PHP != nil {
		return true
	}
	const refusal = "The server has this site already, with %s, which only sites with PHP can have. Choose one with PHP. You can remove %s then and change the kind."
	if redis, err := s.redisStatusOf(ctx, spec.Domain); err == nil && len(redis.Instances) > 0 {
		form.Errors["kind"] = fmt.Sprintf(refusal, "Redis", "the Redis")
		return false
	}
	if n, err := s.programsOnServer(ctx, spec.Domain); err == nil && n > 0 {
		form.Errors["kind"] = fmt.Sprintf(refusal, "programs that run all the time", "them")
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
	form.Errors[form.fieldOf(server.Panel, spec)] = server.Panel.String() + " is the domain of the panel, so no site can have it. To free it, give the panel another one. Run on the server: sudo simple-panel domain NAME"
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
	form.Errors["proxy"] = sentence(errors.New(verdict.Refusal))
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

// agentProblem explains an error of callAgent, for a page that has not moved into the files yet.
func agentProblem(err error) string { return texts.InEnglish(aboutAgent(err)) }

// aboutAgent is agentProblem for the pages whose texts are in the files.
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
		form.NoVersions = agentProblem(err) + " The installed PHP versions are therefore not known."
	case len(form.Versions) == 0:
		form.NoVersions = "No PHP version is installed on this server."
	}
}
