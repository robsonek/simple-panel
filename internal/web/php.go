package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// supportOf says until when a version gets security fixes, and warns in words
// if that is over or ends soon.
func supportOf(v ident.PHPVersion, now time.Time) (support, warning string) {
	eol := v.EOL()
	date := eol.Format("2 Jan 2006")
	switch {
	case !now.Before(eol.Add(day)): // EOL is the last day with fixes
		return "Ended on " + date, "It gets no security fixes any more."
	case !now.AddDate(0, soonMonths, 0).Before(eol):
		return "Ends on " + date + ", in less than three months", "After that day it gets no security fixes."
	}
	return "Until " + date, ""
}

// unsupported is the warning at a site whose version gets no security fixes any
// more, or "".
func unsupported(v ident.PHPVersion, now time.Time) string {
	if now.Before(v.EOL().Add(day)) {
		return ""
	}
	return fmt.Sprintf("PHP %s has had no security fixes since %s.", v, v.EOL().Format("2 Jan 2006"))
}

// phpJob is a job about PHP that has not ended.
type phpJob struct {
	store.Job
	Version string
}

// phpOps are the operations that the page PHP starts.
var phpOps = []string{api.OpPHPInstall, api.OpPHPRemove, api.OpPHPExtensionAdd, api.OpPHPExtensionRemove}

// pendingPHP returns the jobs that change what is installed of a version and have not ended.
func (s *server) pendingPHP(r *http.Request) ([]phpJob, error) {
	jobs, err := s.Store.PendingJobs(r.Context(), phpOps...)
	if err != nil {
		return nil, err
	}
	pending := make([]phpJob, len(jobs))
	for i, job := range jobs {
		var ref api.PHPRef // all of them have it
		if err := json.Unmarshal(job.Payload, &ref); err != nil {
			return nil, fmt.Errorf("job %d: %w", job.ID, err)
		}
		pending[i] = phpJob{job, ref.Version.String()}
	}
	return pending, nil
}

// sitesByPHP returns the sites by the version that they are to use.
func (s *server) sitesByPHP(r *http.Request) (map[string][]store.Site, error) {
	sites, err := s.Store.Sites(r.Context())
	if err != nil {
		return nil, err
	}
	using := map[string][]store.Site{}
	for _, site := range sites {
		if site.Spec.PHP != nil {
			v := site.Spec.PHP.Version.String()
			using[v] = append(using[v], site)
		}
	}
	return using, nil
}

type phpRow struct {
	Version          string
	Support, Warning string
	Sites            []store.Site
	Job              *phpJob // that changes it
	Broken           bool    // packages are missing or half done
	Extensions       []string
	Add, Remove      []string // extensions that the panel can add or remove now
	Outdated         []string // sites that do not use all of them yet
}

type phpPage struct {
	Installed, Available []phpRow // the newest first
	Unknown              string   // why it is not known what is installed
	About                map[string]extensionText
	Jobs                 []phpJob
	Wait                 string // see waitForPHP
}

func (s *server) phpPage(w http.ResponseWriter, r *http.Request) error {
	using, err := s.sitesByPHP(r)
	if err != nil {
		return err
	}
	var page phpPage
	if page.Jobs, err = s.pendingPHP(r); err != nil {
		return err
	}
	jobs := url.Values{}
	for _, job := range page.Jobs {
		jobs.Add("job", strconv.FormatInt(job.ID, 10))
	}
	if len(jobs) > 0 {
		page.Wait = "/php/wait?" + jobs.Encode()
	}

	list, err := callAgent[api.PHPList](r.Context(), s, api.OpPHPList, struct{}{})
	if err != nil {
		page.Unknown = agentProblem(err) + " The installed PHP versions are therefore not known."
	} else {
		page.About = aboutExtensions(list)
		now := s.now()
		for _, v := range slices.Backward(ident.PHPVersions()) {
			row := phpRow{Version: v.String(), Sites: using[v.String()], Broken: slices.Contains(list.Broken, v), Extensions: list.Extensions[v.String()]}
			row.Support, row.Warning = supportOf(v, now)
			if i := slices.IndexFunc(page.Jobs, func(j phpJob) bool { return j.Version == row.Version }); i >= 0 {
				row.Job = &page.Jobs[i]
			}
			if row.Job == nil { // a job restarts them itself
				row.Outdated = list.Outdated[row.Version]
			}
			if row.Job == nil && !row.Broken && row.Extensions != nil {
				for _, extension := range ident.PHPExtensions() {
					if name := extension.String(); slices.Contains(row.Extensions, name) {
						row.Remove = append(row.Remove, name)
					} else {
						row.Add = append(row.Add, name)
					}
				}
			}
			if slices.Contains(list.Versions, v) {
				page.Installed = append(page.Installed, row)
			} else {
				page.Available = append(page.Available, row)
			}
		}
	}
	return s.render(w, r, http.StatusOK, "php", "PHP", page)
}

// waitForPHP has the PHP page loaded again once one of its jobs has ended.
func (s *server) waitForPHP(w http.ResponseWriter, r *http.Request) error {
	pending, err := s.pendingPHP(r)
	if err != nil {
		return err
	}
	for _, id := range r.Form["job"] {
		if !slices.ContainsFunc(pending, func(j phpJob) bool { return strconv.FormatInt(j.ID, 10) == id }) {
			w.Header().Set("HX-Refresh", "true")
			return nil
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// versionToChange returns the version that the form of the PHP page names, and
// refuses it while a job changes that one.
func (s *server) versionToChange(r *http.Request) (ident.PHPVersion, error) {
	version, err := ident.ParsePHPVersion(r.PostForm.Get("php"))
	if err != nil {
		return version, &statusError{http.StatusBadRequest, "The panel does not know this PHP version."}
	}
	pending, err := s.pendingPHP(r)
	if err != nil {
		return version, err
	}
	if slices.ContainsFunc(pending, func(j phpJob) bool { return j.Version == version.String() }) {
		return version, &statusError{http.StatusConflict, fmt.Sprintf("The last job about PHP %s has not ended yet.", version)}
	}
	return version, nil
}

func (s *server) installPHP(w http.ResponseWriter, r *http.Request) error {
	version, err := s.versionToChange(r)
	if err != nil {
		return err
	}
	title := "Install PHP "
	if r.PostForm.Get("repair") != "" {
		title = "Repair PHP "
	}
	return s.startJob(w, r, api.OpPHPInstall, api.PHPRef{Version: version}, title+version.String())
}

// prepareRemoval checks everything about a removal except the code. The agent
// checks again, against what the sites really use.
func (s *server) prepareRemoval(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	version, err := s.versionToChange(r)
	if err != nil {
		return "", false, err
	}
	using, err := s.sitesByPHP(r)
	if err != nil {
		return "", false, err
	}
	if sites := using[version.String()]; len(sites) > 0 {
		names := make([]string, len(sites))
		for i, site := range sites {
			names[i] = site.Spec.Domain.String()
		}
		return "", false, &statusError{http.StatusConflict,
			fmt.Sprintf("PHP %s is used by %s. Choose another version for them first.", version, strings.Join(names, ", "))}
	}
	return fmt.Sprintf("This removes PHP %s from the server. Its configuration in /etc/php/%s stays, and no site is changed. Packages that need this version go as well, such as extensions or programs that somebody has installed besides the panel.", version, version), true, nil
}

// removePHP runs after prepareRemoval and with a valid code.
func (s *server) removePHP(w http.ResponseWriter, r *http.Request) error {
	version, err := s.versionToChange(r)
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpPHPRemove, api.PHPRef{Version: version}, "Remove PHP "+version.String())
}

// extensionText says what an extension does, as a sentence without "It", and what else somebody has to know who adds it.
type extensionText struct{ For, Note string }

// aboutExtension has all of ident.PHPExtensions.
var aboutExtension = map[string]extensionText{
	"apcu":    {"Keeps data that a site needs again and again in the memory of the server. No site sees that of another.", ""},
	"gmp":     {"Calculates with very large whole numbers, for example for encryption.", ""},
	"imagick": {"Edits images with ImageMagick. WordPress recommends it, but does the same with GD, which is always there.", "ImageMagick reads hundreds of formats, and security holes are found in it again and again. A site that accepts uploads gives them to it, so add it only if a site needs it."},
	"ldap":    {"Asks a directory of users, such as Active Directory or OpenLDAP.", ""},
	"mongodb": {"Connects to a MongoDB server, which the panel does not install.", ""},
	"pgsql":   {"Connects to a PostgreSQL server, also through PDO. The panel does not install one.", ""},
	"soap":    {"Talks to web services that use SOAP, as those of some shops, carriers and authorities do.", ""},
}

// aboutExtensions is aboutExtension with what depends on the server.
func aboutExtensions(list api.PHPList) map[string]extensionText {
	about := maps.Clone(aboutExtension)
	imagick := about["imagick"]
	if list.Ghostscript {
		imagick.Note += " Ghostscript is installed on this server, and ImageMagick runs it for the PDF files that visitors upload. That is one more program with a history of holes. If nothing else needs it, remove it on the server: sudo apt remove ghostscript"
	} else {
		imagick.Note += " It cannot read PDF files here, because that would take Ghostscript, one more program with a history of holes."
	}
	about["imagick"] = imagick
	return about
}

// extensionToChange returns the extension that the form of the PHP page names, and refuses it while
// a job changes its version.
func (s *server) extensionToChange(r *http.Request) (ref api.PHPExtensionRef, err error) {
	if ref.Extension, err = ident.ParsePHPExtension(r.PostForm.Get("extension")); err != nil {
		return ref, &statusError{http.StatusBadRequest, "The panel does not know this extension of PHP."}
	}
	ref.Version, err = s.versionToChange(r)
	return ref, err
}

// extensionQuestion is what both questions about an extension have in common.
func (s *server) extensionQuestion(r *http.Request, does, sites, none string) (string, error) {
	ref, err := s.extensionToChange(r)
	if err != nil {
		return "", err
	}
	using, err := s.sitesByPHP(r)
	if err != nil {
		return "", err
	}
	about := aboutExtension[ref.Extension.String()]
	text := fmt.Sprintf(does, ref.Extension, ref.Version) + " It " + strings.ToLower(about.For[:1]) + about.For[1:]
	names := make([]string, len(using[ref.Version.String()]))
	for i, site := range using[ref.Version.String()] {
		names[i] = site.Spec.Domain.String()
	}
	if len(names) == 0 {
		return text + "\n" + fmt.Sprintf("No site uses PHP %s right now. %s", ref.Version, none), nil
	}
	return text + "\n" + sites + ": " + strings.Join(names, ", ") + ".\n" +
		"Their PHP is restarted one after the other, each only if it would start again. What a site is answering at that moment has up to 10 seconds to end. Programs of these sites may first finish what they are doing.", nil
}

// prepareExtension checks everything about a new extension except the code.
func (s *server) prepareExtension(_ http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	description, err = s.extensionQuestion(r, "This adds the extension %s to PHP %s.",
		"All sites with this version get it, also in their cron jobs, programs and SSH sessions", "Those that use it later have the extension from the start.")
	if err != nil {
		return "", false, err
	}
	if name := r.PostForm.Get("extension"); aboutExtension[name].Note != "" {
		list, err := callAgent[api.PHPList](r.Context(), s, api.OpPHPList, struct{}{})
		if err != nil {
			return "", false, &statusError{http.StatusServiceUnavailable, agentProblem(err) + " So nothing was changed."}
		}
		description += "\n" + aboutExtensions(list)[name].Note
	}
	return description + "\nIf an update of this version is waiting, it may be installed as well.", true, nil
}

// addExtension runs after prepareExtension and with a valid code.
func (s *server) addExtension(w http.ResponseWriter, r *http.Request) error {
	ref, err := s.extensionToChange(r)
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpPHPExtensionAdd, ref, fmt.Sprintf("Add the extension %s to PHP %s", ref.Extension, ref.Version))
}

func (s *server) prepareExtensionRemoval(_ http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	description, err = s.extensionQuestion(r, "This removes the extension %s from PHP %s.",
		"All sites with this version lose it, and pages, cron jobs and programs that need it show errors from then on", "Its settings stay.")
	return description, err == nil, err
}

// removeExtension runs after prepareExtensionRemoval and with a valid code.
func (s *server) removeExtension(w http.ResponseWriter, r *http.Request) error {
	ref, err := s.extensionToChange(r)
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpPHPExtensionRemove, ref, fmt.Sprintf("Remove the extension %s from PHP %s", ref.Extension, ref.Version))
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

// phpSupport says until when a version gets security fixes. It has a label if that is over or ends soon.
func phpSupport(v ident.PHPVersion, now time.Time) tabState {
	eol := v.EOL()
	switch {
	case !now.Before(eol.Add(day)): // EOL is the last day with fixes
		return tabState{statusLabel{texts.Of("sites_php.ended"), "status-red"}, texts.Of("sites_php.ended_why", "day", texts.Day(eol))}
	case !now.AddDate(0, soonMonths, 0).Before(eol):
		return tabState{statusLabel{texts.Of("sites_php.ends_soon"), "status-orange"}, texts.Of("sites_php.ends_soon_why", "day", texts.Day(eol))}
	}
	return tabState{Text: texts.Of("sites_php.fixes_until", "day", texts.Day(eol))}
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
	return texts.Of("sites_php.too_large", "n", php.MaxChildren, "size", php.MemoryMB, "need", need, "most", most, "percent", siteMemory), true
}

// phpSite returns the site that the path names, if it runs PHP.
func (s *server) phpSite(r *http.Request) (store.Site, error) {
	site, err := s.siteOf(r)
	if err == nil && site.Spec.PHP == nil {
		err = noPHP()
	}
	return site, err
}

func noPHP() error { return &statusError{http.StatusNotFound, "This site does not run PHP."} }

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
	title := "Change the PHP limits of " + site.Spec.Domain.String()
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
