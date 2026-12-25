package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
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

// pendingPHP returns the jobs that install or remove a version and have not ended.
func (s *server) pendingPHP(r *http.Request) ([]phpJob, error) {
	jobs, err := s.Store.PendingJobs(r.Context(), api.OpPHPInstall, api.OpPHPRemove)
	if err != nil {
		return nil, err
	}
	pending := make([]phpJob, len(jobs))
	for i, job := range jobs {
		var ref api.PHPRef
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
	Job              *phpJob // that installs or removes it
	Broken           bool    // packages are missing or half done
	Extensions       []string
}

type phpPage struct {
	Installed, Available []phpRow // the newest first
	Unknown              string   // why it is not known what is installed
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
		now := s.now()
		for _, v := range slices.Backward(ident.PHPVersions()) {
			row := phpRow{Version: v.String(), Sites: using[v.String()], Broken: slices.Contains(list.Broken, v), Extensions: list.Extensions[v.String()]}
			row.Support, row.Warning = supportOf(v, now)
			if i := slices.IndexFunc(page.Jobs, func(j phpJob) bool { return j.Version == row.Version }); i >= 0 {
				row.Job = &page.Jobs[i]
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

// phpLimit is a setting of PHP that the tab of a site changes.
type phpLimit struct {
	name, label, what string
	allowed           api.Range
	value             func(*api.PHPSpec) *int
}

var phpLimits = []phpLimit{
	{"memory_mb", "Memory limit (MB)", "The most memory that one request may use.",
		api.MemoryMBRange, func(p *api.PHPSpec) *int { return &p.MemoryMB }},
	{"upload_mb", "Largest upload (MB)", "The largest file that a visitor can upload.",
		api.UploadMBRange, func(p *api.PHPSpec) *int { return &p.UploadMB }},
	{"max_exec", "Execution time (seconds)", "How long a script may run before PHP stops it.",
		api.MaxExecSecRange, func(p *api.PHPSpec) *int { return &p.MaxExecSec }},
	{"input_vars", "Input variables", "The most form fields that PHP reads from one request.",
		api.MaxInputVarsRange, func(p *api.PHPSpec) *int { return &p.MaxInputVars }},
	{"max_children", "Processes", "How many requests PHP handles at the same time, while others wait.",
		api.MaxChildrenRange, func(p *api.PHPSpec) *int { return &p.MaxChildren }},
}

type limitField struct{ Name, Label, Hint, Value, Error string }

// phpSettings is the data of the PHP tab of a site.
type phpSettings struct {
	Version string
	Fields  []limitField
	Memory  string // a warning about the memory of the server
	Accept  string // asks to confirm these limits in spite of Memory
	Resend  bool   // the form can be sent again although a job runs
	Locked  string // why the form cannot be used, see lockReason
}

// phpFields are the fields with the values of the site.
func phpFields(spec api.PHPSpec) []limitField {
	fields := make([]limitField, len(phpLimits))
	for i, l := range phpLimits {
		fields[i] = limitField{
			Name: l.name, Label: l.label, Value: strconv.Itoa(*l.value(&spec)),
			Hint: fmt.Sprintf("%s From %d to %d.", l.what, l.allowed.Min, l.allowed.Max),
		}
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
			fields[i].Error = fmt.Sprintf("Enter a whole number from %d to %d.", l.allowed.Min, l.allowed.Max)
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
func (s *server) memoryWarning(r *http.Request, php api.PHPSpec) (warning string, exceeds bool) {
	server, err := callAgent[api.ServerStatus](r.Context(), s, api.OpServerStatus, struct{}{})
	if err != nil || server.MemoryMB == 0 {
		return "The memory of this server could not be checked, so it is not known whether these limits fit.", false
	}
	need, most := php.MemoryMB*php.MaxChildren, server.MemoryMB*siteMemory/100
	if need <= most {
		return "", false
	}
	if php.MaxChildren == 1 {
		return fmt.Sprintf("One process of %d MB can use more than the %d MB that a site can have (%d%% of the memory of this server). If it does, requests fail.", php.MemoryMB, most, siteMemory), true
	}
	return fmt.Sprintf("%d processes of %d MB each can use %d MB, more than the %d MB that a site can have (%d%% of the memory of this server). If they do, requests fail.",
		php.MaxChildren, php.MemoryMB, need, most, siteMemory), true
}

// phpSite returns the site that the path names, if it runs PHP.
func (s *server) phpSite(r *http.Request) (store.Site, error) {
	site, err := s.siteOf(r)
	if err == nil && site.Spec.PHP == nil {
		err = &statusError{http.StatusNotFound, "This site does not run PHP."}
	}
	return site, err
}

// phpSettingsOf are the settings of the tab with the values of the site.
func phpSettingsOf(site store.Site) phpSettings {
	return phpSettings{Version: site.Spec.PHP.Version.String(), Fields: phpFields(*site.Spec.PHP)}
}

// typedPHP are the settings of the tab with what the user typed.
func typedPHP(site store.Site, form url.Values) phpSettings {
	settings := phpSettingsOf(site)
	for i := range settings.Fields {
		settings.Fields[i].Value = form.Get(settings.Fields[i].Name)
	}
	return settings
}

func (s *server) renderPHPTab(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string, settings phpSettings) error {
	settings.Locked = s.lockReason(r.Context(), site)
	return s.renderSite(w, r, status, "sites_php", site, notice, settings)
}

func (s *server) sitePHPPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.phpSite(r)
	if err != nil {
		return err
	}
	settings := phpSettingsOf(site)
	settings.Memory, _ = s.memoryWarning(r, *site.Spec.PHP)
	return s.renderPHPTab(w, r, http.StatusOK, site, "", settings)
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
			settings.Fields[i].Error = "Your form had: " + had
		}
	}
	return s.renderPHPTab(w, r, http.StatusConflict, site,
		"This site was changed meanwhile, so nothing was saved. These are its current limits, with a note where your form had something else.", settings)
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
		return s.renderPHPTab(w, r, http.StatusConflict, site, busyNotice, settings)
	case s.lockReason(r.Context(), site) != "":
		return s.renderPHPTab(w, r, http.StatusConflict, site, "", typedPHP(site, r.PostForm))
	}
	settings := phpSettingsOf(site)
	limits, ok := readPHPFields(settings.Fields, r.PostForm)
	exceeds := false
	// Also for a form with a mistake elsewhere.
	if api.MemoryMBRange.Contains(limits.MemoryMB) && api.MaxChildrenRange.Contains(limits.MaxChildren) {
		settings.Memory, exceeds = s.memoryWarning(r, limits)
	}
	if !ok {
		return s.renderPHPTab(w, r, http.StatusUnprocessableEntity, site, "", settings)
	}
	// Asked once: the form that asks has the values that it asks about.
	if asked := fmt.Sprintf("%dx%d", limits.MemoryMB, limits.MaxChildren); exceeds && r.PostForm.Get("accept_memory") != asked {
		settings.Accept = asked
		return s.renderPHPTab(w, r, http.StatusOK, site, "Nothing was saved yet. Read the warning below, then change the limits or save them as they are.", settings)
	}
	title := "Change the PHP limits of " + site.Spec.Domain.String()
	changed, err := s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), func(spec *api.SiteSpec) {
		for _, l := range phpLimits {
			*l.value(spec.PHP) = *l.value(&limits)
		}
	}, title, visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrSiteChanged) {
		return s.renderChangedPHP(w, r)
	}
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}
