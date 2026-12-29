package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The page PHP: the versions of the server with their sites and extensions, and those that can be installed.

// phpJob is a job about PHP that has not ended.
type phpJob struct {
	store.Job
	Version   string
	Extension string // that it adds or removes, or ""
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
		var ref struct {
			Version   ident.PHPVersion // all of them have it
			Extension *ident.PHPExtension
		}
		if err := json.Unmarshal(job.Payload, &ref); err != nil {
			return nil, fmt.Errorf("job %d: %w", job.ID, err)
		}
		pending[i] = phpJob{Job: job, Version: ref.Version.String()}
		if ref.Extension != nil {
			pending[i].Extension = ref.Extension.String()
		}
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

func domainsOf(sites []store.Site) []string {
	names := make([]string, len(sites))
	for i, site := range sites {
		names[i] = site.Spec.Domain.String()
	}
	return names
}

// mostSites is how many sites the page names at once. The others are in the row of their version, which unfolds.
const mostSites = 5

func someSites(names []string) texts.Text {
	if more := len(names) - mostSites; more > 0 {
		return texts.Of("advice.and_more", "names", texts.Commas(asTheyAre(names[:mostSites])), "n", more)
	}
	return texts.Commas(asTheyAre(names))
}

// phpRow is a version on the page.
type phpRow struct {
	Version  string
	Labels   []statusLabel // what is not as usual, the worst first
	Support  texts.Text    // nil if a label says it
	Package  texts.Text    // the version of its package and from which day that is, or nil
	Sites    []store.Site
	Replace  bool       // these need another version
	Bar      texts.Text // why it stands on top as well, with a button there, or nil
	Broken   bool       // that button repairs it, or it installs it
	Outdated []string   // sites that do not use all of its extensions yet

	Present  []phpExtension // that the panel can remove, or is adding right now, what needs somebody first
	Always   []string       // extensions that come with each version
	ByOthers []string       // that somebody has installed on the server
	Missing  []phpExtension // that the panel can add
	Fixed    bool           // none of this can be changed now
	Unknown  bool           // it is not known which it has

	Install, Remove bool // there is a button for it in the row
}

// phpExtension is one of ident.PHPExtensions.
type phpExtension struct {
	Name  string
	For   texts.Text
	Risk  texts.Text // what is dangerous about it on every server, or nil
	Note  texts.Text // the same on this one
	There bool
	State statusLabel // of one that is present
}

// Careful reports whether one that is there is dangerous on this server.
func (r phpRow) Careful() bool {
	return slices.ContainsFunc(r.Present, func(e phpExtension) bool { return e.There && e.Note != nil })
}

// Many reports whether the sites are folded.
func (r phpRow) Many() bool { return len(r.Sites) > mostSites }

// mostExtensions is how many of those that were added the line names that unfolds the list.
const mostExtensions = 3

// Summary is that line: how many there are, which of them were added, and how many each version has.
func (r phpRow) Summary() texts.Text {
	var added []texts.Text
	for _, e := range r.Present {
		if e.There {
			added = append(added, texts.Verbatim(e.Name))
		}
	}
	for _, name := range r.ByOthers {
		added = append(added, texts.Verbatim(name))
	}
	all, always := len(added)+len(r.Always), len(r.Always)
	if len(added) == 0 {
		return texts.Of("php.only_always", "n", always)
	}
	if more := len(added) - mostExtensions; more > 0 {
		added = append(added[:mostExtensions], texts.Of("php.more_added", "n", more))
	}
	if always > 0 {
		added = append(added, texts.Of("php.always_there", "n", always))
	}
	return texts.Of("php.extensions", "n", all, "names", added)
}

type phpPage struct {
	Installed, Available []phpRow     // the newest first
	Old                  []phpRow     // more that are available, at their end of life, and that nobody uses
	Bars                 []phpRow     // of these all that somebody has to repair or install
	Unknown              texts.Text   // why it is not known what is installed, or nil
	Unsure               []texts.Text // what else is not known
	Jobs                 []phpJob
	Wait                 string // see waitForPHP
}

// phpRowOf decides everything that the page says about a version.
func phpRowOf(v ident.PHPVersion, list api.PHPList, sites []store.Site, job *phpJob, now time.Time) phpRow {
	const bad, doubt, busy = "status-red", "status-orange", "status-blue"
	row := phpRow{Version: v.String(), Sites: sites, Support: texts.Of("sites_php.support_until", "day", texts.Day(v.EOL())), Package: aboutPackage(list.Packages[v.String()])}
	add := func(is bool, label texts.Text, class string) {
		if is {
			row.Labels = append(row.Labels, statusLabel{label, class})
		}
	}
	there, broken := slices.Contains(list.Versions, v), slices.Contains(list.Broken, v)
	if job == nil { // which can be what repairs it
		names := someSites(domainsOf(sites))
		switch {
		case broken && len(sites) > 0:
			row.Bar = texts.Of("php.broken_used", "version", v, "n", len(sites), "sites", names)
		case broken:
			row.Bar = texts.Of("php.broken", "version", v)
		case !there && len(sites) > 0:
			row.Bar = texts.Of("php.lacking", "version", v, "n", len(sites), "sites", names)
		}
		add(broken, texts.Of("php.not_complete"), bad)
		add(!there && !broken && len(sites) > 0, texts.Of("php.not_installed"), bad)
		row.Broken, row.Outdated = broken, list.Outdated[row.Version]
		row.Install, row.Remove = !there && row.Bar == nil, there && len(sites) == 0
	}
	switch eol := v.EOL(); {
	case !now.Before(eol.Add(day)): // EOL is the last day with support
		ended := texts.Of("php.life_ended", "day", texts.Day(eol))
		row.Support, row.Replace = ended, len(sites) > 0
		class := doubt
		if len(sites) > 0 {
			class = bad
		}
		if there || len(sites) > 0 {
			add(true, ended, class)
			row.Support = nil
		}
	case !now.AddDate(0, soonMonths, 0).Before(eol):
		row.Replace = len(sites) > 0
		add(true, texts.Of("sites_php.ends_soon"), doubt)
	}
	if job != nil {
		add(true, doingPHP(*job), busy)
	}
	if !there {
		return row
	}
	has := list.Extensions[row.Version]
	row.Unknown, row.Fixed = has == nil, job != nil || broken
	for _, one := range ident.PHPExtensions() {
		name := one.String()
		extension := phpExtension{Name: name, For: aboutExtension[name], There: slices.Contains(has, name)}
		if name == riskyExtension {
			extension.Risk = texts.Of("php.holes")
			if list.Ghostscript || !list.GhostscriptKnown {
				extension.Note = aboutPDF(list)
			}
		}
		switch {
		case job != nil && job.Extension == name:
			extension.State = statusLabel{doingExtension(*job), busy}
		case extension.There:
			extension.State = statusLabel{texts.Of("php.is_there"), "status-green"}
		default:
			row.Missing = append(row.Missing, extension)
			continue
		}
		row.Present = append(row.Present, extension)
	}
	needs := func(e phpExtension) int { // the worst first
		switch {
		case e.There && e.Note != nil:
			return 0
		case job != nil && job.Extension == e.Name:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(row.Present, func(x, y phpExtension) int { return needs(x) - needs(y) })
	for _, name := range has {
		if ident.ComesWithPHP(name) {
			row.Always = append(row.Always, name)
		} else if _, err := ident.ParsePHPExtension(name); err != nil {
			row.ByOthers = append(row.ByOthers, name)
		}
	}
	return row
}

// aboutPackage says how new a package is, as far as that is known.
func aboutPackage(p api.PHPPackage) texts.Text {
	switch {
	case p.Version == "":
		return nil
	case p.Built.IsZero():
		return texts.Verbatim(p.Version)
	}
	return texts.Of("php.package", "version", p.Version, "day", texts.Day(p.Built))
}

// Carried reports whether there are packages of the old versions, in which security fixes come from newer ones.
func (p phpPage) Carried() bool {
	return slices.ContainsFunc(p.Old, func(row phpRow) bool { return row.Package != nil })
}

// doingExtension says what a job does with the extension that it is about.
func doingExtension(job phpJob) texts.Text {
	switch {
	case job.Status == store.JobQueued && job.Op == api.OpPHPExtensionRemove:
		return texts.Of("php.waits_to_go")
	case job.Status == store.JobQueued:
		return texts.Of("php.waits_to_come")
	case job.Op == api.OpPHPExtensionRemove:
		return texts.Of("php.removing")
	}
	return texts.Of("php.installing")
}

// doingPHP says what a job does with a version that has not ended.
func doingPHP(job phpJob) texts.Text {
	switch {
	case job.Status == store.JobQueued:
		return texts.Of("php.job_waits")
	case job.Op == api.OpPHPInstall:
		return texts.Of("php.installing")
	case job.Op == api.OpPHPRemove:
		return texts.Of("php.removing")
	}
	return texts.Of("php.changing_extensions")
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
	if len(page.Jobs) > 0 {
		page.Wait = "/php/wait?" + url.Values{"job": seenPHP(page.Jobs)}.Encode()
	}

	list, err := callAgent[api.PHPList](r.Context(), s, api.OpPHPList, struct{}{})
	if err != nil {
		page.Unknown = texts.Of("php.versions_unknown", "reason", aboutAgent(err))
		return s.render(w, r, http.StatusOK, "php", texts.Of("php.title"), page)
	}
	switch { // see listPHP of the agent
	case list.Extensions == nil:
		page.Unsure = append(page.Unsure, texts.Of("php.packages_unknown"))
	case list.Outdated == nil:
		page.Unsure = append(page.Unsure, texts.Of("php.outdated_unknown"))
	}
	for _, v := range slices.Backward(ident.PHPVersions()) {
		var job *phpJob
		if i := slices.IndexFunc(page.Jobs, func(j phpJob) bool { return j.Version == v.String() }); i >= 0 {
			job = &page.Jobs[i]
		}
		row := phpRowOf(v, list, using[v.String()], job, s.now())
		switch {
		case slices.Contains(list.Versions, v):
			page.Installed = append(page.Installed, row)
		case len(row.Labels) == 0 && !s.now().Before(v.EOL().Add(day)):
			page.Old = append(page.Old, row)
		default:
			page.Available = append(page.Available, row)
		}
		if row.Bar != nil {
			page.Bars = append(page.Bars, row)
		}
	}
	danger := func(row phpRow) int { return min(len(row.Sites), 1) }
	slices.SortStableFunc(page.Bars, func(x, y phpRow) int { return danger(y) - danger(x) })
	return s.render(w, r, http.StatusOK, "php", texts.Of("php.title"), page)
}

// seenPHP is what a page knows of these jobs: their numbers and whether they have begun.
func seenPHP(pending []phpJob) []string {
	seen := make([]string, len(pending))
	for i, job := range pending {
		seen[i] = fmt.Sprintf("%d-%s", job.ID, job.Status)
	}
	return seen
}

// waitForPHP has the PHP page loaded again once one of its jobs has begun or ended.
func (s *server) waitForPHP(w http.ResponseWriter, r *http.Request) error {
	pending, err := s.pendingPHP(r)
	if err != nil {
		return err
	}
	present := seenPHP(pending)
	for _, seen := range r.Form["job"] {
		if !slices.Contains(present, seen) {
			w.Header().Set("HX-Refresh", "true")
			return nil
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
