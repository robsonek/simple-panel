package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// A site gets another name with a form of its own, because that goes by the DNS and by Let's Encrypt: nothing is changed as long as the
// new name does not lead here, and the agent only gives it to the site once there is a certificate for it. If the job fails, the store
// takes the names back.

// nameForm is the form for that on the tab Settings.
type nameForm struct {
	Name       string
	NoRedirect bool // for the visitors of the present name

	Error  texts.Text
	Hint   texts.Text // what to do about it
	Record *dnsRecord // the one that is missing
}

// dnsRecord is one that somebody has to create. Zone is the domain whose DNS that is.
type dnsRecord struct {
	Type, Name, Address, Zone string
}

// withName returns a site with another name. With redirect, the present one leads to it from then on, also with www. in front of it if
// that is a name of the site. www is the same of the new one, if the site is to have it instead.
func withName(spec api.SiteSpec, name ident.Domain, redirect bool) (after api.SiteSpec, www *ident.Domain) {
	old := []ident.Domain{spec.Name()}
	if before, ok := wwwOf(spec.Name()); ok && before != name && slices.Contains(spec.Aliases, before) {
		old = append(old, before)
		if now, ok := wwwOf(name); ok && !slices.Contains(spec.Aliases, now) {
			www = &now
		}
	}
	after = spec
	if after.Main = name; name == spec.Domain {
		after.Main = ident.Domain{}
	}
	after.Aliases, after.Former = without(spec.Aliases, append(old, name)...), without(spec.Former, name)
	if redirect {
		after.Former = append(after.Former, old...)
	}
	return after, www
}

func without(names []ident.Domain, gone ...ident.Domain) []ident.Domain {
	return slices.DeleteFunc(slices.Clone(names), func(one ident.Domain) bool { return slices.Contains(gone, one) })
}

// renaming is what the form does. The question and the job are about the same one, because the DNS can say something else a moment later.
type renaming struct {
	site   store.Site
	spec   api.SiteSpec  // with the new names
	unsure bool          // whether the name leads here
	noWWW  *ident.Domain // which the site does not get in place of that of the old name
}

// ordersFirst reports whether the agent gives a site with these settings another name only once there is a certificate for it. Without
// that, nobody looks again where the name leads.
func ordersFirst(spec api.SiteSpec) bool { return spec.Enabled && spec.TLS.Mode == api.TLSLetsEncrypt }

// renamedSite reads the form, or returns nil if it has answered.
func (s *server) renamedSite(w http.ResponseWriter, r *http.Request) (*renaming, error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, err
	}
	form := nameForm{Name: strings.TrimSpace(r.PostForm.Get("name")), NoRedirect: !r.PostForm.Has("redirect")}
	if refused, err := s.refuseNameForm(w, r, site, form); refused || err != nil {
		return nil, err
	}
	refuse := func(why texts.Text) (*renaming, error) {
		form.Error = why
		return nil, s.renderNameForm(w, r, http.StatusUnprocessableEntity, site, nil, form)
	}
	name, err := ident.ParseDomain(form.Name)
	switch {
	case err != nil:
		return refuse(ruleText(err))
	case name == site.Spec.Name():
		return refuse(texts.Of("sites_settings.name_same"))
	}
	spec, www := withName(site.Spec, name, !form.NoRedirect)
	if www != nil {
		with := spec
		with.Aliases, with.Former = append(slices.Clip(spec.Aliases), *www), without(spec.Former, *www)
		if getsIn(s.verdictOn(r.Context(), site, *www), spec) && s.Store.CheckNames(r.Context(), site.ID, with) == nil {
			spec, www = with, nil
		}
	}
	if len(spec.Aliases)+len(spec.Former) > api.MaxAliases {
		return refuse(texts.Of("site_blocks.too_many_names", "n", api.MaxAliases))
	}
	if err := (api.AccessSpec{Redirects: spec.Access.Redirects}).Check(spec.Names()); err != nil {
		redirect := spec.Access.Redirects[err.Index]
		return refuse(texts.Of("site_blocks.redirect_in_the_way", "from", redirect.From, "to", redirect.To, "reason", ruleText(err.Reason)))
	}
	taken := siteForm{Errors: map[string]texts.Text{}}
	if !acceptNames(s.serverNow(r.Context()), &taken, spec) {
		return refuse(taken.Errors["domain"])
	}
	if err := s.Store.CheckNames(r.Context(), site.ID, spec); taken.taken(err, spec) {
		return refuse(taken.Errors["domain"])
	} else if err != nil {
		return nil, err
	}
	verdict := s.verdictOn(r.Context(), site, name)
	if form.judge(name, verdict, spec); form.Error != nil {
		return refuse(form.Error)
	}
	return &renaming{site, spec, verdict.State == api.NameUnknown, www}, nil
}

// verdictOn asks the agent where a name leads. Without an answer nobody knows, and the job finds out.
func (s *server) verdictOn(ctx context.Context, site store.Site, name ident.Domain) api.NameVerdict {
	verdict, err := callAgent[api.NameVerdict](ctx, s, api.OpSiteCheckName, api.SiteName{Site: site.Spec.Domain, Name: name})
	if err != nil {
		return api.NameVerdict{State: api.NameUnknown}
	}
	return verdict
}

// getsIn reports whether visitors get to a site with these settings by a name with this verdict.
func getsIn(verdict api.NameVerdict, spec api.SiteSpec) bool {
	return verdict.State == api.NameCloudflare || verdict.State == api.NameHere && !spec.Access.CloudflareOnly
}

// judge says why the site cannot have the name now, and what to do about it.
func (f *nameForm) judge(name ident.Domain, verdict api.NameVerdict, spec api.SiteSpec) {
	zone := name.String()
	if registrable, err := publicsuffix.EffectiveTLDPlusOne(zone); err == nil {
		zone = registrable
	}
	switch verdict.State {
	case api.NameTaken:
		if verdict.Owner == "" {
			f.Error = texts.Of("site_blocks.name_of_the_panel", "name", name)
			return
		}
		f.Error = texts.Of("site_blocks.name_cannot_be_had", "why", texts.Of("site_blocks.name_taken", "name", name, "site", verdict.Owner))
	case api.NameNowhere:
		f.Error = texts.Of("sites_settings.name_nowhere", "name", name)
		f.Record = recordFor(name, zone, verdict.Server)
	case api.NameElsewhere:
		addresses := make([]string, len(verdict.Addresses))
		for i, address := range verdict.Addresses {
			addresses[i] = address.String()
		}
		f.Error = texts.Of("sites_settings.name_elsewhere", "name", name, "addresses", plain(addresses))
		f.Record = recordFor(name, zone, verdict.Server)
	case api.NameNoCloudflare:
		f.Error = texts.Of("sites_settings.name_no_cloudflare", "name", name)
		f.Hint = texts.Of("sites_tls.no_cloudflare_note")
		if before := strings.TrimSuffix(name.String(), "."+zone); strings.Contains(before, ".") {
			f.Hint = texts.Of("sites_settings.name_try", "domain", zone, "proposal", strings.ReplaceAll(before, ".", "-")+"."+zone)
		}
	case api.NameHere:
		if !getsIn(verdict, spec) {
			f.Error = texts.Of("sites_settings.name_only_cloudflare", "name", name)
		}
	case api.NameUnknown:
		if !ordersFirst(spec) || spec.Access.CloudflareOnly { // an order does not tell whether it leads through Cloudflare
			f.Error = texts.Of("sites_settings.name_not_known", "name", name)
		}
	}
}

// recordFor returns the record that leads a name to the server, or nil if the address of that is not known.
func recordFor(name ident.Domain, zone string, server []netip.Addr) *dnsRecord {
	if len(server) == 0 {
		return nil
	}
	record := &dnsRecord{"A", name.String(), server[0].String(), zone}
	if server[0].Is6() {
		record.Type = "AAAA"
	}
	return record
}

// prepareName says what another name means for a site.
func (s *server) prepareName(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	change, err := s.renamedSite(w, r)
	if change == nil {
		return nil, false, err
	}
	visitOf(r).naming = change
	site, spec, name := change.site, change.spec, change.spec.Name()
	lines := []texts.Text{texts.Of("sites_settings.ask_name", "site", site.Spec.Name(), "name", name)}
	point := func(text texts.Text) { lines = append(lines, texts.Point(text)) }
	circle := knowsAddress(spec) && onlyWWW(site.Spec.Name(), name)
	if !circle && ordersFirst(spec) {
		point(texts.Of("sites_settings.ask_name_runs"))
	}
	if change.unsure {
		point(texts.Of("sites_settings.ask_name_unknown", "name", name))
	}
	if leads := newNames(site.Spec.Former, spec.Former); len(leads) > 0 {
		point(texts.Of("sites_settings.ask_name_leads", "names", leads, "name", name))
	} else {
		point(texts.Of("sites_settings.ask_name_gone", "names", newNames(spec.Names(), site.Spec.Names())))
	}
	if also := newNames(site.Spec.Aliases, spec.Aliases); len(also) > 0 {
		point(texts.Of("sites_settings.ask_name_www", "names", also))
	} else if change.noWWW != nil {
		point(texts.Of("sites_settings.ask_name_no_www", "name", change.noWWW))
	}
	point(texts.Of("sites_settings.ask_name_stays", "dir", path.Join(api.WebDir, spec.Domain.String())))
	switch {
	case circle:
		point(texts.Of("sites_settings.ask_name_wordpress_www"))
	case knowsAddress(spec):
		point(texts.Of("sites_settings.ask_name_wordpress"))
	}
	return s.askedAboutNames(r, site, spec, lines, append([]ident.Domain{name}, without(spec.Aliases, site.Spec.Names()...)...)), true, nil
}

// askedAboutNames adds to a question about names which redirects lead to one that goes, and what else the job opens. The lines say that
// the site gets those of said. Each of them that the server does not know as its own needs a code, as in the form for the other names:
// another site may have given it up a moment ago.
func (s *server) askedAboutNames(r *http.Request, site store.Site, after api.SiteSpec, lines []texts.Text, said []ident.Domain) texts.Text {
	if lost := leadingTo(after.Access.Redirects, newNames(after.Names(), site.Spec.Names())); len(lost) > 0 {
		lines = append(lines, texts.Point(texts.Of("sites_settings.ask_name_redirects", "paths", lost)))
	}
	fresh := newNames(site.Spec.Names(), said)
	opens, enabled := s.opensForVisitors(r.Context(), site, after, nil, func(there *api.SiteSpec) {
		fresh = append(fresh, newNames(there.Names(), said)...)
		there.Aliases = slices.Concat(there.Aliases, said)
	})
	opens = append(opens, s.networkOpens(r.Context(), site, after, enabled)...)
	visitOf(r).needsCode = len(fresh)+len(opens) > 0
	return texts.Lines(append(lines, opens...)...)
}

// leadingTo returns the paths of the redirects that lead to one of these names.
func leadingTo(redirects []api.Redirect, names []string) (paths []string) {
	for _, one := range redirects {
		if to, err := url.Parse(one.To); err == nil && slices.Contains(names, strings.ToLower(to.Hostname())) {
			paths = append(paths, one.From)
		}
	}
	return paths
}

// changeName runs after prepareName.
func (s *server) changeName(w http.ResponseWriter, r *http.Request) error {
	change := visitOf(r).naming
	return s.storeNames(w, r, change.site, change.spec, texts.Of("titles.site_name", "site", change.site.Spec.Name(), "name", change.spec.Name()))
}

func (s *server) storeNames(w http.ResponseWriter, r *http.Request, site store.Site, spec api.SiteSpec, title texts.Text) error {
	changed, err := s.updateSite(r, site, func(stored *api.SiteSpec) { *stored = stored.Called(spec.AllNames()) }, title)
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}

// withoutFormer reads the button beside an earlier name. ok is false if it has answered.
func (s *server) withoutFormer(w http.ResponseWriter, r *http.Request) (site store.Site, spec api.SiteSpec, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	if refused, err := s.refuseNameForm(w, r, site, nameForm{}); refused || err != nil {
		return site, spec, false, err
	}
	spec = site.Spec
	spec.Former = slices.DeleteFunc(slices.Clone(spec.Former), func(name ident.Domain) bool { return name.String() == r.PostForm.Get("former") })
	if len(spec.Former) == len(site.Spec.Former) {
		return site, spec, false, s.renderNameForm(w, r, http.StatusConflict, site, texts.Of("common.site_changed_meanwhile"), nameForm{})
	}
	return site, spec, true, nil
}

func (s *server) prepareFormer(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, spec, ok, err := s.withoutFormer(w, r)
	if !ok {
		return nil, false, err
	}
	gone := newNames(spec.Former, site.Spec.Former)
	return s.askedAboutNames(r, site, spec, []texts.Text{texts.Point(texts.Of("sites_settings.ask_name_gone", "names", gone))}, nil), true, nil
}

// removeFormer runs after prepareFormer.
func (s *server) removeFormer(w http.ResponseWriter, r *http.Request) error {
	site, spec, ok, err := s.withoutFormer(w, r)
	if !ok {
		return err
	}
	return s.storeNames(w, r, site, spec, texts.Of("titles.site_former", "name", r.PostForm.Get("former"), "site", site.Spec.Name()))
}

// refuseNameForm answers a form about names that cannot be used now. It returns false if it can.
func (s *server) refuseNameForm(w http.ResponseWriter, r *http.Request, site store.Site, form nameForm) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderNameForm(w, r, http.StatusConflict, site, texts.Of("common.site_changed_meanwhile"), form)
	case site.Status() == store.SiteWorking:
		return true, s.renderNameForm(w, r, http.StatusConflict, site, texts.Of("common.site_busy_nothing_saved"), form)
	case site.Unnamed() || s.lockReason(r.Context(), site) != nil: // which the page says
		return true, s.renderNameForm(w, r, http.StatusConflict, site, nil, form)
	}
	return false, nil
}

func (s *server) renderNameForm(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, form nameForm) error {
	settings := s.settingsOf(r, site)
	settings.Naming = form
	return s.renderSettings(w, r, status, site, notice, settings)
}

// knowsAddress reports whether the application has its address in its database, for which the panel shows the commands.
func knowsAddress(spec api.SiteSpec) bool {
	return spec.PHP != nil && spec.PHP.Preset == api.PresetWordPress
}

// onlyWWW reports whether one of two names is the other one with www. in front of it. WordPress leads from each of them to the one that it
// knows, and from no other name, so it goes round in a circle with the redirect of the server until it knows the new one.
func onlyWWW(x, y ident.Domain) bool {
	return "www."+x.String() == y.String() || "www."+y.String() == x.String()
}

// nameStep is what is left to do once a site has another name.
type nameStep struct {
	Commands string // for WordPress, or ""
	SSH      string // the tab with the login
}

// stepAfter returns it for a job that has ended, or nil. One that has failed can have given the site its name all the same, and then
// the site has kept it. path is that of the site.
func (s *server) stepAfter(ctx context.Context, job store.Job, path string) (*nameStep, error) {
	var req api.SiteApply
	if job.Op != api.OpSiteApply || path == "" {
		return nil, nil
	}
	if err := json.Unmarshal(job.Payload, &req); err != nil {
		return nil, fmt.Errorf("job %d: %w", job.ID, err)
	}
	site, err := s.siteNamed(ctx, req.Domain)
	if err != nil || site == nil || site.Spec.Name() != req.Name() { // or the application would get a name from before
		return nil, err
	}
	if job.Status != store.JobSucceeded && (job.Status != store.JobFailed || site.Job.ID != job.ID || !site.Unnamed()) {
		return nil, nil
	}
	return nameStepOf(req, path+"/ssh"), nil
}

// nameStepOf returns it for a request, or nil.
func nameStepOf(req api.SiteApply, tab string) *nameStep {
	if req.Before == nil || req.Kind == api.KindStatic {
		return nil
	}
	step := &nameStep{SSH: tab}
	if knowsAddress(req.SiteSpec) {
		step.Commands = commandsForWordPress(req)
	}
	return step
}

// commandsForWordPress has it say its present name wherever it knows another one: with or without www. in front, or one from before if
// nobody has run the commands then. They leave alone what only begins with such a name, such as shop.com with shop.co, or the new name
// when somebody runs them again. The last one is for a cache in Redis, which has the address as well.
func commandsForWordPress(req api.SiteApply) string {
	dir := req.PublicDir.String()
	if dir == "" {
		dir = "."
	}
	wp, now := "\nphp wp-cli.phar --path="+dir+" ", req.Name().String()
	commands := "curl -sSfLO https://raw.githubusercontent.com/wp-cli/builds/gh-pages/phar/wp-cli.phar"
	before := req.Called(*req.Before)
	var done []ident.Domain
	for _, name := range slices.Concat(before.Names(), req.Former) {
		if name == req.Name() || name != before.Name() && slices.Contains(req.Aliases, name) || slices.Contains(done, name) {
			continue
		}
		done = append(done, name)
		commands += wp + "search-replace '//" + regexp.QuoteMeta(name.String()) + `(?![\w-]|\.\w)' '//` + now + "' --regex --all-tables-with-prefix --skip-columns=guid"
	}
	return commands + wp + "cache flush"
}
