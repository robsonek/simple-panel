package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// soonMonths is how long before the end of security support a version is warned
// about.
const soonMonths = 3

const day = 24 * time.Hour

// unsupported reports whether PHP itself no longer supports a version. Its package can still get security fixes, which whoever makes
// it carries over from newer versions.
func unsupported(v ident.PHPVersion, now time.Time) bool {
	return !now.Before(v.EOL().Add(day)) // EOL is the last day with support
}

// refusedPHP is an answer to a form of the page PHP that cannot be done.
func refusedPHP(status int, why texts.Text) error {
	return &statusError{status, why} // the page of the error writes it in its language
}

// versionToChange returns the version that the form of the PHP page names, and
// refuses it while a job changes that one.
func (s *server) versionToChange(r *http.Request) (ident.PHPVersion, error) {
	version, err := ident.ParsePHPVersion(r.PostForm.Get("php"))
	if err != nil {
		return version, refusedPHP(http.StatusBadRequest, texts.Of("php.unknown_version"))
	}
	pending, err := s.pendingPHP(r)
	if err != nil {
		return version, err
	}
	if slices.ContainsFunc(pending, func(j phpJob) bool { return j.Version == version.String() }) {
		return version, refusedPHP(http.StatusConflict, texts.Of("php.job_first", "version", version))
	}
	return version, nil
}

func (s *server) installPHP(w http.ResponseWriter, r *http.Request) error {
	version, err := s.versionToChange(r)
	if err != nil {
		return err
	}
	title := texts.Of("titles.php_install", "version", version)
	if r.PostForm.Get("repair") != "" {
		title = texts.Of("titles.php_repair", "version", version)
	}
	return s.startJob(w, r, api.OpPHPInstall, api.PHPRef{Version: version}, title)
}

// prepareRemoval checks everything about a removal except the code. The agent
// checks again, against what the sites really use.
func (s *server) prepareRemoval(_ http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	version, err := s.versionToChange(r)
	if err != nil {
		return nil, false, err
	}
	using, err := s.sitesByPHP(r)
	if err != nil {
		return nil, false, err
	}
	if sites := using[version.String()]; len(sites) > 0 {
		return nil, false, refusedPHP(http.StatusConflict, texts.Of("php.used_by", "version", version, "sites", domainsOf(sites)))
	}
	return texts.Of("php.removes", "version", version), true, nil
}

// removePHP runs after prepareRemoval and with a valid code.
func (s *server) removePHP(w http.ResponseWriter, r *http.Request) error {
	version, err := s.versionToChange(r)
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpPHPRemove, api.PHPRef{Version: version}, texts.Of("titles.php_remove", "version", version))
}

// aboutExtension says what each of ident.PHPExtensions is for, as a sentence without "It".
var aboutExtension = map[string]texts.Text{
	"apcu":    texts.Of("php.apcu"),
	"gmp":     texts.Of("php.gmp"),
	"imagick": texts.Of("php.imagick"),
	"ldap":    texts.Of("php.ldap"),
	"mongodb": texts.Of("php.mongodb"),
	"pgsql":   texts.Of("php.pgsql"),
	"soap":    texts.Of("php.soap"),
}

// riskyExtension is the one whose question says more, because it reads the files that visitors upload.
const riskyExtension = "imagick"

// aboutPDF says what the server does with PDF files once it has riskyExtension.
func aboutPDF(list api.PHPList) texts.Text {
	switch {
	case !list.GhostscriptKnown:
		return texts.Of("php.pdf_unknown")
	case list.Ghostscript:
		return texts.Of("php.reads_pdf")
	}
	return texts.Of("php.no_pdf")
}

// extensionToChange returns the extension that the form of the PHP page names, and refuses it while
// a job changes its version.
func (s *server) extensionToChange(r *http.Request) (ref api.PHPExtensionRef, err error) {
	if ref.Extension, err = ident.ParsePHPExtension(r.PostForm.Get("extension")); err != nil {
		return ref, refusedPHP(http.StatusBadRequest, texts.Of("php.unknown_extension"))
	}
	ref.Version, err = s.versionToChange(r)
	return ref, err
}

// aboutChange returns the extension that a question is about, and all sites that have it with their version.
func (s *server) aboutChange(r *http.Request) (ref api.PHPExtensionRef, sites []string, err error) {
	if ref, err = s.extensionToChange(r); err != nil {
		return ref, nil, err
	}
	using, err := s.sitesByPHP(r)
	return ref, domainsOf(using[ref.Version.String()]), err
}

// whatItIs is the line of a question that says what an extension is for.
func whatItIs(extension ident.PHPExtension) texts.Text {
	return texts.Point(texts.Of("php.extension_is", "name", extension, "for", aboutExtension[extension.String()]))
}

// prepareExtension checks everything about a new extension except the code.
func (s *server) prepareExtension(_ http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	ref, sites, err := s.aboutChange(r)
	if err != nil {
		return nil, false, err
	}
	lines := []texts.Text{texts.Of("php.adds", "name", ref.Extension, "version", ref.Version), whatItIs(ref.Extension)}
	if len(sites) == 0 {
		lines = append(lines, texts.Of("php.none_gets_it", "version", ref.Version))
	} else {
		lines = append(lines, texts.Of("php.all_get_it", "sites", sites), texts.Of("php.restarts"))
	}
	if ref.Extension.String() == riskyExtension {
		list, err := callAgent[api.PHPList](r.Context(), s, api.OpPHPList, struct{}{})
		if err != nil {
			return nil, false, refusedPHP(http.StatusServiceUnavailable, texts.Of("php.nothing_changed", "reason", aboutAgent(err)))
		}
		lines = append(lines, texts.Sentences(texts.Of("php.imagick_risk"), aboutPDF(list)))
	}
	return texts.Lines(append(lines, texts.Of("php.maybe_update"))...), true, nil
}

// addExtension runs after prepareExtension and with a valid code.
func (s *server) addExtension(w http.ResponseWriter, r *http.Request) error {
	ref, err := s.extensionToChange(r)
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpPHPExtensionAdd, ref, texts.Of("titles.extension_add", "name", ref.Extension, "version", ref.Version))
}

func (s *server) prepareExtensionRemoval(_ http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	ref, sites, err := s.aboutChange(r)
	if err != nil {
		return nil, false, err
	}
	lines := []texts.Text{texts.Of("php.takes", "name", ref.Extension, "version", ref.Version), whatItIs(ref.Extension)}
	if len(sites) == 0 {
		lines = append(lines, texts.Of("php.none_loses_it", "version", ref.Version))
	} else {
		lines = append(lines, texts.Of("php.all_lose_it", "sites", sites), texts.Of("php.restarts"))
	}
	return texts.Lines(lines...), true, nil
}

// removeExtension runs after prepareExtensionRemoval and with a valid code.
func (s *server) removeExtension(w http.ResponseWriter, r *http.Request) error {
	ref, err := s.extensionToChange(r)
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpPHPExtensionRemove, ref, texts.Of("titles.extension_remove", "name", ref.Extension, "version", ref.Version))
}

// phpLimit is a setting of PHP that the tab of a site changes.
type phpLimit struct {
	name    string
	label   texts.Text
	hint    func(least, most int) texts.Text
	allowed api.Range
	value   func(*api.PHPSpec) *int
}

var phpLimits = []phpLimit{
	{"memory_mb", texts.Of("sites_php.memory_mb"), func(least, most int) texts.Text {
		return texts.Of("sites_php.memory_mb_hint", "min", least, "max", most)
	}, api.MemoryMBRange, func(p *api.PHPSpec) *int { return &p.MemoryMB }},
	{"upload_mb", texts.Of("sites_php.upload_mb"), func(least, most int) texts.Text {
		return texts.Of("sites_php.upload_mb_hint", "min", least, "max", most)
	}, api.UploadMBRange, func(p *api.PHPSpec) *int { return &p.UploadMB }},
	{"max_exec", texts.Of("sites_php.max_exec"), func(least, most int) texts.Text {
		return texts.Of("sites_php.max_exec_hint", "min", least, "max", most)
	}, api.MaxExecSecRange, func(p *api.PHPSpec) *int { return &p.MaxExecSec }},
	{"input_vars", texts.Of("sites_php.input_vars"), func(least, most int) texts.Text {
		return texts.Of("sites_php.input_vars_hint", "min", least, "max", most)
	}, api.MaxInputVarsRange, func(p *api.PHPSpec) *int { return &p.MaxInputVars }},
	{"max_children", texts.Of("sites_php.max_children"), func(least, most int) texts.Text {
		return texts.Of("sites_php.max_children_hint", "min", least, "max", most)
	}, api.MaxChildrenRange, func(p *api.PHPSpec) *int { return &p.MaxChildren }},
}

type limitField struct {
	Name, Value        string
	Label, Hint, Error texts.Text
}

// phpSettings is the data of the PHP tab of a site.
type phpSettings struct {
	Version ident.PHPVersion
	Support tabState
	Now     []tabState // what is known about it on the server, the worst first
	Fields  []limitField
	Memory  texts.Text // a warning about the memory of the server, or nil
	Accept  string     // asks to confirm these limits in spite of Memory
	Resend  bool       // the form can be sent again although a job runs
	Locked  texts.Text // why the form cannot be used, see lockReason
}

// tabState is something that is known about a thing on a tab: a word with its color, or none, and what it means.
type tabState struct {
	statusLabel
	Text texts.Text
}

// phpSupport says until when PHP supports a version. It has a label if that is over or ends soon.
func phpSupport(v ident.PHPVersion, now time.Time) tabState {
	eol := v.EOL()
	switch {
	case !now.Before(eol.Add(day)): // EOL is the last day with support
		return tabState{statusLabel{texts.Of("sites_php.ended"), "status-red"}, texts.Of("sites_php.ended_why", "day", texts.Day(eol))}
	case !now.AddDate(0, soonMonths, 0).Before(eol):
		return tabState{statusLabel{texts.Of("sites_php.ends_soon"), "status-orange"}, texts.Of("sites_php.ends_soon_why", "day", texts.Day(eol))}
	}
	return tabState{Text: texts.Of("sites_php.support_until", "day", texts.Day(eol))}
}

// phpFacts is what the panel and the server know about PHP of a site.
type phpFacts struct {
	Site    store.Site
	Record  *api.SiteSpec // what the server has applied last, nil if it does not say
	Absent  bool          // the server does not have the site
	Locked  bool          // nothing can be applied now
	Above   bool          // the overview asks, which has the state of the site and the button above
	State   *api.SiteState
	Service string // the state of its PHP, one of those of api.ServiceState, or "" if it is in no list
	Errors  []error
}

func (s *server) phpFactsOf(ctx context.Context, site store.Site, locked bool) phpFacts {
	domain, facts := site.Spec.Domain, phpFacts{Site: site, Locked: locked}
	var services api.ServiceList
	var state api.SiteState
	var recordErr, servicesErr, stateErr error
	var all sync.WaitGroup
	all.Go(func() {
		if facts.Record, recordErr = s.recordOf(ctx, site); recordErr == nil && facts.Record == nil {
			facts.Absent = s.absent(ctx, domain)
		}
	})
	all.Go(func() { services, servicesErr = callAgent[api.ServiceList](ctx, s, api.OpServiceList, struct{}{}) })
	all.Go(func() {
		state, stateErr = callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: domain})
	})
	all.Wait()
	for _, err := range []error{recordErr, servicesErr, stateErr} {
		if err != nil {
			facts.Errors = append(facts.Errors, err)
		}
	}
	for _, service := range services.Services {
		if service.Name == api.ServicePHP && service.Site != nil && *service.Site == domain {
			facts.Service = service.State
		}
	}
	if stateErr == nil {
		facts.State = &state
	}
	return facts
}

// phpStates returns why it is not certain that PHP of a site runs with the version and the limits that the panel shows: all
// that is known, what is worst first, so that nothing that is also true hides it. "In force" is what is left without any.
func phpStates(facts phpFacts) (states []tabState) {
	const bad, doubt, waits, quiet = "status-red", "status-orange", "status-blue", "status-secondary"
	add := func(is bool, label texts.Text, class string, text texts.Text) {
		if is {
			states = append(states, tabState{statusLabel{label, class}, text})
		}
	}
	site, record, overview := facts.Site, facts.Record, fmt.Sprintf("/sites/%d", facts.Site.ID)
	working, applies := site.Status() == store.SiteWorking, site.Job.Op == api.OpSiteApply
	running := working && site.Job.Status == store.JobRunning // PHP stops and starts then, and nothing stays as it is
	enabled := record == nil && site.Spec.Enabled || record != nil && record.Enabled && record.PHP != nil
	uncertain := texts.Of("sites_php.not_certain")

	created := facts.Absent && working && site.Creating() // the server cannot have it yet
	add(facts.Absent && !created, texts.Of("sites_php.not_there"), bad, texts.Of("common.site_not_there"))
	down := facts.Service != "" && facts.Service != api.ServiceRuns && facts.Service != api.ServiceStarting
	add(down && enabled && !running, texts.Of("sites_php.down"), bad, texts.Of("sites_php.now_down", "server", "/server#services-title"))
	if record != nil && record.PHP == nil {
		text := texts.Of("sites_php.now_without", "overview", overview)
		if working || facts.Locked || facts.Above {
			text = texts.Of("sites_php.now_without_yet")
		}
		add(true, texts.Of("sites_php.without"), doubt, text)
	} else if record != nil {
		others := otherPHP(*record.PHP, *site.Spec.PHP)
		text := texts.Of("sites_php.now_other", "settings", others, "overview", overview)
		if working || facts.Locked || facts.Above {
			text = texts.Of("sites_php.now_other_locked", "settings", others)
		}
		add(len(others) > 0, texts.Of("sites_php.other"), doubt, text)
	}
	add(site.Status() == store.SiteAttention, uncertain, doubt, texts.Of("sites_php.now_failed"))
	state := facts.State
	odd := state != nil && (!state.Exists || state.Busy || state.Deleting || state.Attention != "" || len(state.Drift) > 0 || len(state.ByHand) > 0)
	unlisted := record == nil && len(facts.Errors) == 0 // the agent leaves out what it is working on, and what it cannot read
	changed := texts.Of("sites_php.now_changed", "overview", overview)
	if facts.Above {
		changed = texts.Of("sites_php.now_changed_above")
	}
	add(!facts.Absent && !running && (odd || unlisted), uncertain, doubt, changed)
	if len(facts.Errors) > 0 {
		add(true, texts.Of("sites_php.not_known"), quiet, texts.Of("sites_php.now_no_answer", "reason", aboutAgent(facts.Errors[0])))
	}
	started := facts.Service == api.ServiceRuns || down
	add(len(facts.Errors) == 0 && record != nil && enabled && !started && !running, uncertain, doubt, texts.Of("sites_php.now_not_running"))
	add(working && !applies, uncertain, doubt, texts.Of("sites_php.now_job"))
	add(record != nil && !record.Enabled, texts.Of("sites_php.off"), quiet, texts.Of("sites_php.now_off"))
	add(working && applies, texts.Of("sites_php.waits"), waits, texts.Of("sites_php.now_waits"))
	if len(states) == 0 {
		add(true, texts.Of("sites_php.in_force"), "status-green", texts.Of("sites_php.now_in_force"))
	}
	return states
}

// otherPHP names what the server has of the version and the limits, where the panel has something else.
func otherPHP(there, here api.PHPSpec) (others []texts.Text) {
	if there.Version != here.Version {
		others = append(others, texts.Of("sites_php.version", "version", there.Version))
	}
	for _, l := range phpLimits {
		if value := *l.value(&there); value != *l.value(&here) {
			others = append(others, texts.Of("sites_php.setting", "name", l.label, "value", value))
		}
	}
	return others
}

// phpFields are the fields with the values of the site.
func phpFields(spec api.PHPSpec) []limitField {
	fields := make([]limitField, len(phpLimits))
	for i, l := range phpLimits {
		fields[i] = limitField{Name: l.name, Label: l.label, Value: strconv.Itoa(*l.value(&spec)), Hint: l.hint(l.allowed.Min, l.allowed.Max)}
	}
	return fields
}

// readPHPFields fills in what the user entered. It returns the limits, and false
// if a field is wrong.
func readPHPFields(fields []limitField, form url.Values) (limits api.PHPSpec, ok bool) {
	ok = true
	for i, l := range phpLimits {
		fields[i].Value = form.Get(l.name)
		n, err := strconv.Atoi(strings.TrimSpace(fields[i].Value))
		if err != nil || !l.allowed.Contains(n) {
			fields[i].Error = texts.Of("sites_php.wrong_number", "min", l.allowed.Min, "max", l.allowed.Max)
			ok = false
		}
		*l.value(&limits) = n
	}
	return limits, ok
}

// siteMemory is the part of the memory, in percent, that a site may use at most. It is
// MemoryMax in the units of a site.
const siteMemory = 75

// memoryWarning warns if all the processes of a site together may use more
// memory than a site can have, or says that this cannot be checked. It is no
// error: they rarely all need that much.
func (s *server) memoryWarning(r *http.Request, php api.PHPSpec) (warning texts.Text, exceeds bool) {
	server, err := callAgent[api.ServerStatus](r.Context(), s, api.OpServerStatus, struct{}{})
	if err != nil || server.MemoryMB == 0 {
		return texts.Of("sites_php.memory_unknown"), false
	}
	need, most := php.MemoryMB*php.MaxChildren, server.MemoryMB*siteMemory/100
	if need <= most {
		return nil, false
	}
	return texts.Of("sites_php.too_large", "n", php.MaxChildren, "size", php.MemoryMB, "need", need, "most", most, "percent", texts.Percent(siteMemory)), true
}

// phpSite returns the site that the path names, if it runs PHP.
func (s *server) phpSite(r *http.Request) (store.Site, error) {
	site, err := s.siteOf(r)
	if err == nil && site.Spec.PHP == nil {
		err = noPHP()
	}
	return site, err
}

func noPHP() error { return &statusError{http.StatusNotFound, texts.Of("error.no_php")} }

// phpSettingsOf are the settings of the tab with the values of the site.
func phpSettingsOf(site store.Site) phpSettings {
	return phpSettings{Version: site.Spec.PHP.Version, Fields: phpFields(*site.Spec.PHP)}
}

// typedPHP are the settings of the tab with what the user typed.
func typedPHP(site store.Site, form url.Values) phpSettings {
	settings := phpSettingsOf(site)
	for i := range settings.Fields {
		settings.Fields[i].Value = form.Get(settings.Fields[i].Name)
	}
	return settings
}

func (s *server) renderPHPTab(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, settings phpSettings) error {
	settings.Locked = s.lockReason(r.Context(), site)
	settings.Support, settings.Now = phpSupport(settings.Version, s.now()), phpStates(s.phpFactsOf(r.Context(), site, settings.Locked != nil))
	return s.renderSite(w, r, status, "sites_php", site, notice, settings)
}

func (s *server) sitePHPPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.phpSite(r)
	if err != nil {
		return err
	}
	settings := phpSettingsOf(site)
	settings.Memory, _ = s.memoryWarning(r, *site.Spec.PHP)
	return s.renderPHPTab(w, r, http.StatusOK, site, nil, settings)
}

// renderChangedPHP answers a form that was made from an earlier version of the
// site: with the current limits and, where they differ, what the user had.
func (s *server) renderChangedPHP(w http.ResponseWriter, r *http.Request) error {
	site, err := s.phpSite(r)
	if err != nil {
		return err
	}
	settings := phpSettingsOf(site)
	settings.Memory, _ = s.memoryWarning(r, *site.Spec.PHP)
	for i, f := range settings.Fields {
		if had := strings.TrimSpace(r.PostForm.Get(f.Name)); had != f.Value {
			if settings.Fields[i].Error = texts.Of("sites_php.you_had", "value", had); had == "" {
				settings.Fields[i].Error = texts.Of("sites_php.you_had_none")
			}
		}
	}
	return s.renderPHPTab(w, r, http.StatusConflict, site, texts.Of("sites_php.site_changed"), settings)
}

func (s *server) changePHP(w http.ResponseWriter, r *http.Request) error {
	site, err := s.phpSite(r)
	if err != nil {
		return err
	}
	switch {
	case versionOf(r) != site.Version():
		return s.renderChangedPHP(w, r)
	case site.Status() == store.SiteWorking:
		settings := typedPHP(site, r.PostForm)
		settings.Resend = true
		return s.renderPHPTab(w, r, http.StatusConflict, site, texts.Of("common.site_busy_nothing_saved"), settings)
	case s.lockReason(r.Context(), site) != nil:
		return s.renderPHPTab(w, r, http.StatusConflict, site, nil, typedPHP(site, r.PostForm))
	}
	settings := phpSettingsOf(site)
	limits, ok := readPHPFields(settings.Fields, r.PostForm)
	exceeds := false
	// Also for a form with a mistake elsewhere.
	if api.MemoryMBRange.Contains(limits.MemoryMB) && api.MaxChildrenRange.Contains(limits.MaxChildren) {
		settings.Memory, exceeds = s.memoryWarning(r, limits)
	}
	if !ok {
		return s.renderPHPTab(w, r, http.StatusUnprocessableEntity, site, nil, settings)
	}
	// Asked once: the form that asks has the values that it asks about.
	if asked := fmt.Sprintf("%dx%d", limits.MemoryMB, limits.MaxChildren); exceeds && r.PostForm.Get("accept_memory") != asked {
		settings.Accept = asked
		return s.renderPHPTab(w, r, http.StatusOK, site, texts.Of("sites_php.asks_first"), settings)
	}
	title := texts.Of("titles.php_limits", "site", site.Spec.Domain)
	changed, err := s.updateSite(r, site, func(spec *api.SiteSpec) {
		for _, l := range phpLimits {
			*l.value(spec.PHP) = *l.value(&limits)
		}
	}, title)
	if errors.Is(err, store.ErrSiteChanged) {
		return s.renderChangedPHP(w, r)
	}
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}
