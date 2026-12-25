package web

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
)

// The cron jobs of a site are in the store of the panel, and every change goes
// to the agent with all of them, as a job of the queue. The agent knows how they
// ran.

const (
	cronVersionField = "cron_version" // see store.Applied.Version

	// auditedCommand is how much of a command an entry of the audit log repeats,
	// in characters.
	auditedCommand = 200

	cronChanged = "The cron jobs of this site were changed meanwhile, so nothing was done. What you typed is still in the form."
)

// cronPresets are the common schedules that a form offers.
var cronPresets = []option{
	{Value: "* * * * *", Label: "Every minute"},
	{Value: "*/5 * * * *", Label: "Every 5 minutes"},
	{Value: "*/15 * * * *", Label: "Every 15 minutes"},
	{Value: "@hourly", Label: "Every hour"},
	{Value: "@daily", Label: "Every day at midnight"},
	{Value: "@weekly", Label: "Every Sunday at midnight"},
	{Value: "@monthly", Label: "On the first day of every month"},
}

// cronJobPreset is a job that sites with some software need. It is only a link that fills the form
// for a new job, which somebody then looks at, changes and confirms like any other.
type cronJobPreset struct {
	Key, Name string
	About     template.HTML // what somebody should know who uses it
	of        string        // api.PHPSpec.Preset
	schedule  string        // one of cronPresets
	overlap   bool
	command   func(publicDir string) string
}

// cronFillField names a cronJobPreset in the address of the Cron tab.
const cronFillField = "fill"

var cronJobPresets = []cronJobPreset{
	{
		Key: "laravel-scheduler", Name: "Laravel scheduler", of: api.PresetLaravel, schedule: "* * * * *", overlap: true,
		About: "The scheduler of Laravel looks every minute for the tasks of the project that are due. A task that must not run twice at the same time says so in the project, with <code>withoutOverlapping()</code>.",
		// It is next to the public directory, for example in current.
		command: func(dir string) string { return "php " + path.Join(path.Dir(dir), "artisan") + " schedule:run" },
	},
	{
		Key: "wordpress-cron", Name: "WordPress cron", of: api.PresetWordPress, schedule: "*/5 * * * *",
		About:   "WordPress does what is due only when somebody opens a page. To have only this job do it, and in time, put the line <code>define('DISABLE_WP_CRON', true);</code> into <code>wp-config.php</code>, above the comment that says to stop editing.",
		command: func(dir string) string { return "php " + path.Join(dir, "wp-cron.php") },
	},
}

func (p cronJobPreset) form(site store.Site) cronForm {
	return cronForm{Filled: p.Name, Preset: p.schedule, Command: p.command(site.Spec.PublicDir.String()), Enabled: true, Overlap: p.overlap}
}

// cronJobPresetsOf returns the presets that a site can use.
func cronJobPresetsOf(site store.Site) (presets []cronJobPreset) {
	for _, p := range cronJobPresets {
		if site.Spec.PHP != nil && site.Spec.PHP.Preset == p.of {
			presets = append(presets, p)
		}
	}
	return presets
}

// describeSchedule says in words when a job runs, or returns "" for a schedule
// that is not one of the common ones.
func describeSchedule(c ident.CronExpr) string {
	f := c.Fields()
	if len(f) != 5 || f[3] != "*" {
		return ""
	}
	number := func(s string) (int, bool) {
		n, err := strconv.Atoi(s)
		return n, err == nil
	}
	// A step is only even if it divides the hour or the day.
	every := func(s string, of int) (int, bool) {
		rest, ok := strings.CutPrefix(s, "*/")
		n, isNumber := number(rest)
		return n, ok && isNumber && n > 1 && of%n == 0
	}
	minute, hour, day, weekday := f[0], f[1], f[2], f[4]
	m, oneMinute := number(minute)
	h, oneHour := number(hour)
	anyDay := day == "*" && weekday == "*"
	switch {
	case anyDay && hour == "*":
		if minute == "*" {
			return "Every minute"
		}
		if n, ok := every(minute, 60); ok {
			return fmt.Sprintf("Every %d minutes", n)
		}
		if oneMinute && m == 0 {
			return "Every hour"
		}
		if oneMinute {
			return fmt.Sprintf("Every hour at minute %d", m)
		}
	case anyDay && oneMinute:
		if n, ok := every(hour, 24); ok {
			return fmt.Sprintf("Every %d hours at minute %d", n, m)
		}
	}
	if !oneMinute || !oneHour {
		return ""
	}
	at := fmt.Sprintf(" at %02d:%02d", h, m)
	switch {
	case anyDay:
		return "Every day" + at
	case day == "*":
		if d, ok := number(weekday); ok {
			return "Every " + time.Weekday(d%7).String() + at
		}
	case weekday == "*":
		if d, ok := number(day); ok {
			return fmt.Sprintf("Every month on day %d%s", d, at)
		}
	}
	return ""
}

// visible makes text that a site or a command chose harmless to read: control
// and formatting characters, which could hide or reorder text, are shown.
func visible(data []byte) string {
	var b strings.Builder
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		data = data[size:]
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r' && len(data) > 0 && data[0] == '\n': // the end of a line of Windows
		case r < 0x20:
			b.WriteRune('\u2400' + r) // a picture of the character
		case r == 0x7f:
			b.WriteRune('\u2421')
		case unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			fmt.Fprintf(&b, "⟨U+%04X⟩", r)
		default:
			b.WriteRune(r) // bytes that are not UTF-8 become U+FFFD
		}
	}
	return b.String()
}

var signalNames = map[int]string{1: "SIGHUP", 2: "SIGINT", 6: "SIGABRT", 9: "SIGKILL", 11: "SIGSEGV", 13: "SIGPIPE", 15: "SIGTERM"}

func duration(d time.Duration) string {
	switch s := int(d.Round(time.Second) / time.Second); {
	case d < time.Second:
		return "less than a second"
	case s < 60:
		return fmt.Sprintf("%d s", s)
	case s < 3600:
		return fmt.Sprintf("%d min %d s", s/60, s%60)
	default:
		return fmt.Sprintf("%d h %d min", s/3600, s/60%60)
	}
}

// cronRun is what is known about the runs of a job, in words.
type cronRun struct {
	Outcome     statusLabel
	Started     string // when the last run began, "" if unknown
	Note        string // about the outcome
	Next        string // when it starts next, "" if it does not
	Problem     string
	Running     bool   // the last run
	Others      string // how many run, if that is not clear from the last one
	Skipped     string // when the job was not started because it had too many runs, "" if it was since
	NotOnServer bool
}

// Stop returns what the button to stop all runs says, or "" if there is nothing to stop.
func (r cronRun) Stop() string {
	switch {
	case r.Others != "":
		return "Stop all"
	case r.Running:
		return "Stop"
	}
	return ""
}

// cronTime writes a time in the time zone of the server.
func cronTime(t time.Time, zone *time.Location) string {
	if t.IsZero() {
		return ""
	}
	return t.In(zone).Format("2 Jan 2006, 15:04 MST")
}

func zoneOf(name string) *time.Location {
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	return time.UTC
}

// describeRun describes the last run of a job that has this command now.
func describeRun(s api.CronJobStatus, command string, zone *time.Location) *cronRun {
	run := &cronRun{Next: cronTime(s.Next, zone), Problem: s.Problem, Running: s.Running}
	last := s.Last
	if last != nil {
		run.Started = cronTime(last.Start, zone)
	}
	switch {
	case s.Runs > 1:
		run.Others = fmt.Sprintf("%d runs", s.Runs)
	case s.Runs == 1 && !s.Running:
		run.Others = "An earlier run"
	}
	if last == nil || s.Skipped.After(last.Start) {
		run.Skipped = cronTime(s.Skipped, zone)
	}
	label := func(text, class string) { run.Outcome = statusLabel{text, class} }
	switch {
	case s.Running && last != nil && last.End.IsZero() && run.Started != "":
		label("Running since "+run.Started, "status-blue")
		run.Started = ""
	case s.Running:
		label("Starting", "status-blue")
		run.Started = ""
	case last == nil:
		label("Not run yet", "status-secondary")
	case last.Error != "":
		label("Could not run", "status-red")
		run.Note = string(visible([]byte(last.Error)))
	case last.End.IsZero():
		label("Ended without a result", "status-orange")
		run.Note = "The server may have restarted, or the job was stopped."
	default:
		took := ""
		if !last.Start.IsZero() && !last.End.Before(last.Start) {
			took = ", took " + duration(last.End.Sub(last.Start))
		}
		switch {
		case last.Signal != 0:
			name, ok := signalNames[last.Signal]
			if !ok {
				name = "signal " + strconv.Itoa(last.Signal)
			}
			label("Killed by "+name+took, "status-red")
			if name == "SIGKILL" {
				run.Note = "This happens when the job takes too much memory, or was stopped."
			}
		case last.ExitCode != 0:
			meaning := map[int]string{126: " (not executable)", 127: " (command not found)"}[last.ExitCode]
			label(fmt.Sprintf("Failed with exit code %d%s%s", last.ExitCode, meaning, took), "status-red")
		default:
			label("Succeeded"+took, "status-green")
		}
	}
	if last != nil && last.Of != "" && last.Of != api.CronCommandID(command) {
		run.Note = strings.TrimSpace(run.Note + " This was the command from before the last change.")
	}
	return run
}

// cronForm is the form for a job.
type cronForm struct {
	Preset, Schedule, Command string
	Enabled, Overlap          bool
	Errors                    map[string]string

	Filled  string // the name of the cronJobPreset that it has, or ""
	Present bool   // it is for a job that is there already
}

// OverlapHint is what the form says about jobs that may overlap.
func (f cronForm) OverlapHint() string {
	hint := fmt.Sprintf("There can be at most %d runs at the same time.", api.MaxCronOverlap)
	if f.Present {
		hint += " If you change this, runs that are going on are stopped."
	}
	return hint
}

// Presets returns the choices of the list of common schedules.
func (f cronForm) Presets() []option {
	options := []option{{Label: "Choose one, or write your own below", Selected: f.Preset == ""}}
	for _, p := range cronPresets {
		p.Selected = p.Value == f.Preset
		options = append(options, p)
	}
	return options
}

func readCronForm(values url.Values) cronForm {
	return cronForm{
		Preset: values.Get("preset"), Schedule: strings.TrimSpace(values.Get("schedule")),
		Command: strings.Trim(values.Get("command"), " "), Enabled: values.Has("enabled"), Overlap: values.Has("overlap"),
	}
}

// fill puts the form into a job. It returns false and says why at the fields if
// it cannot.
func (f *cronForm) fill(job *api.CronJob) bool {
	f.Errors = map[string]string{}
	schedule := f.Preset // a chosen one counts
	if schedule == "" {
		schedule = f.Schedule
	}
	parsed, err := ident.ParseCronExpr(schedule)
	switch {
	case schedule == "":
		f.Errors["schedule"] = "Choose a schedule or write one."
	case err != nil:
		f.Errors["schedule"] = sentence(err)
	}
	switch err := ident.CheckCronCommand(f.Command); {
	case f.Command == "":
		f.Errors["command"] = "Enter a command."
	case err != nil:
		f.Errors["command"] = sentence(err)
	}
	if len(f.Errors) > 0 {
		return false
	}
	job.Schedule, job.Command, job.Enabled, job.Overlap = parsed, f.Command, f.Enabled, f.Overlap
	return true
}

// cronRow is a job of the list.
type cronRow struct {
	api.CronJob
	Shown       string // the command, see visible
	Description string
	Run         *cronRun // nil if the agent has not told
}

func rowOf(job api.CronJob) cronRow {
	return cronRow{CronJob: job, Shown: visible([]byte(job.Command)), Description: describeSchedule(job.Schedule)}
}

// words says what the job does, for a question.
func (r cronRow) words() string {
	schedule := r.Schedule.String()
	if r.Description != "" {
		schedule += " (" + r.Description + ")"
	}
	text := "Command: " + r.Shown + "\nSchedule: " + schedule
	if !r.Enabled {
		text += ". The job is disabled, so it does not start by itself"
	}
	if r.Overlap {
		text += ". It is started even if the previous run is still going"
	}
	return text + "."
}

// unlistedJob returns a job that only the server has.
func unlistedJob(state api.CronJobStatus) api.CronJob {
	job := api.CronJob{ID: state.ID, Command: state.Command, Enabled: state.Enabled, Overlap: state.Overlap}
	job.Schedule, _ = ident.ParseCronExpr(state.Schedule) // the agent has read it as one
	return job
}

// cronTab is the data of the Cron tab and of the page of a job.
type cronTab struct {
	Jobs     []cronRow
	Unlisted []cronRow // that the server has and the list has not
	Job      cronRow   // of the page of a job
	Version  int64
	Form     cronForm
	Full     bool // no more jobs can be added

	Dir  string // where the commands run
	PHP  string // version of php, "" without PHP
	Zone string

	Presets []cronJobPreset // that fill the form for a new job

	Unknown string     // why nothing is known about the runs
	Problem string     // why no job starts by itself
	Locked  string     // why the forms cannot be used
	Pending *store.Job // that applies the jobs and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Reapply bool       // applying the jobs again would help
	Wait    string     // to poll while Pending
}

// cronSiteOf returns the site that the path names and its jobs.
func (s *server) cronSiteOf(r *http.Request) (store.Site, store.CronList, error) {
	site, err := s.siteOf(r)
	if err != nil {
		return site, store.CronList{}, err
	}
	list, err := s.Store.CronJobs(r.Context(), site.ID)
	return site, list, err
}

// cronJobOf returns the job that the path names, which must be one of the site.
func cronJobOf(r *http.Request, list store.CronList) (api.CronJob, error) {
	id, err := strconv.ParseInt(r.PathValue("job"), 10, 64)
	if i := slices.IndexFunc(list.Jobs, func(j api.CronJob) bool { return j.ID == id }); err == nil && i >= 0 {
		return list.Jobs[i], nil
	}
	return api.CronJob{}, &statusError{http.StatusNotFound, "This cron job does not exist. It may have been deleted."}
}

func (s *server) cronData(r *http.Request, site store.Site, list store.CronList, form cronForm) cronTab {
	tab := cronTab{
		Version: list.Version(), Form: form, Full: len(list.Jobs) >= api.MaxCronJobs,
		Dir: path.Join(api.WebDir, site.Spec.Domain.String()), Locked: s.listLock(r, site, "cron jobs"), Presets: cronJobPresetsOf(site),
	}
	if php := site.Spec.PHP; php != nil {
		tab.PHP = php.Version.String()
	}
	for _, job := range list.Jobs {
		tab.Jobs = append(tab.Jobs, rowOf(job))
	}
	return tab
}

func (s *server) renderCron(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.CronList, notice string, form cronForm) error {
	tab := s.cronData(r, site, list, form)
	tab.Pending, tab.Failed = splitApply(list.Applied)
	tab.Reapply = tab.Failed != nil
	if tab.Pending != nil && r.Method == http.MethodGet {
		tab.Wait = fmt.Sprintf("/sites/%d/cron/wait?job=%d", site.ID, tab.Pending.ID)
	}
	state, err := callAgent[api.CronStatus](r.Context(), s, api.OpCronStatus, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil {
		tab.Unknown = agentProblem(err) + " It is therefore not known how the jobs ran."
	} else {
		tab.Zone, tab.Problem = state.Zone, state.Problem
		zone := zoneOf(state.Zone)
		for i := range tab.Jobs {
			j := slices.IndexFunc(state.Jobs, func(s api.CronJobStatus) bool { return s.ID == tab.Jobs[i].ID })
			switch {
			case j >= 0:
				tab.Jobs[i].Run = describeRun(state.Jobs[j], tab.Jobs[i].Command, zone)
			case tab.Pending == nil && site.Status() != store.SiteWorking:
				tab.Jobs[i].Run = &cronRun{Outcome: statusLabel{"Not run yet", "status-secondary"}, NotOnServer: true}
				tab.Reapply = true
			}
		}
		// While something is being applied, a difference is only a matter of time.
		if tab.Pending == nil && site.Status() != store.SiteWorking {
			for _, job := range state.Jobs {
				if !slices.ContainsFunc(list.Jobs, func(j api.CronJob) bool { return j.ID == job.ID }) {
					row := rowOf(unlistedJob(job))
					row.Run = describeRun(job, job.Command, zone)
					tab.Unlisted = append(tab.Unlisted, row)
				}
			}
		}
	}
	return s.renderSite(w, r, status, "sites_cron", site, notice, tab)
}

func (s *server) siteCronPage(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return err
	}
	form := cronForm{Enabled: true}
	for _, preset := range cronJobPresetsOf(site) {
		if preset.Key == r.URL.Query().Get(cronFillField) && len(list.Jobs) < api.MaxCronJobs {
			form = preset.form(site)
		}
	}
	return s.renderCron(w, r, http.StatusOK, site, list, "", form)
}

// cronConflict answers a form that cannot be used now with the current jobs.
// What was typed stays in its form: that of a new job, or that of the edited one
// on its own page.
func (s *server) cronConflict(w http.ResponseWriter, r *http.Request, site store.Site, list store.CronList, notice string) error {
	form := cronForm{Enabled: true}
	if r.PostForm.Has("command") {
		form = readCronForm(r.PostForm)
		if r.PathValue("job") != "" {
			job, err := cronJobOf(r, list)
			if err != nil {
				return err
			}
			return s.renderCronJob(w, r, http.StatusConflict, site, list, job, notice, form)
		}
	}
	return s.renderCron(w, r, http.StatusConflict, site, list, notice, form)
}

// refuseCronForm answers a form that cannot be used now. It returns false if it
// can.
func (s *server) refuseCronForm(w http.ResponseWriter, r *http.Request, site store.Site, list store.CronList) (refused bool, err error) {
	version, err := strconv.ParseInt(r.PostForm.Get(cronVersionField), 10, 64)
	switch {
	case err != nil || version != list.Version():
		return true, s.cronConflict(w, r, site, list, cronChanged)
	case s.listLock(r, site, "cron jobs") != "":
		return true, s.cronConflict(w, r, site, list, "")
	}
	return false, nil
}

// cronQueued finishes a request that was to change the jobs or to start one, with
// what the store or the queue returned. what tells the audit log about it.
func (s *server) cronQueued(w http.ResponseWriter, r *http.Request, op, what string, id int64, err error) error {
	notice := cronChanged
	switch {
	case errors.Is(err, store.ErrTooManyCronJobs):
		notice = fmt.Sprintf("This site has %d jobs, the most it can have, so nothing was added.", api.MaxCronJobs)
	case !errors.Is(err, store.ErrSiteChanged):
		return s.listQueued(w, r, op, what, id, err)
	}
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return err
	}
	return s.cronConflict(w, r, site, list, notice)
}

// auditedJob names a job and the start of its command for the audit log.
func auditedJob(site store.Site, job api.CronJob, did string) string {
	command := job.Command
	if runes := []rune(command); len(runes) > auditedCommand {
		command = string(runes[:auditedCommand]) + "…"
	}
	return fmt.Sprintf("%s job %d%s: %s", site.Spec.Domain, job.ID, did, command)
}

func cronTitle(site store.Site) string {
	return "Change the cron jobs of " + site.Spec.Domain.String()
}

// newCronJob reads the form for a new job. ok is false if it has answered.
func (s *server) newCronJob(w http.ResponseWriter, r *http.Request) (site store.Site, list store.CronList, job api.CronJob, ok bool, err error) {
	if site, list, err = s.cronSiteOf(r); err != nil {
		return
	}
	if refused, err := s.refuseCronForm(w, r, site, list); refused || err != nil {
		return site, list, job, false, err
	}
	form := readCronForm(r.PostForm)
	switch {
	case !form.fill(&job):
		return site, list, job, false, s.renderCron(w, r, http.StatusUnprocessableEntity, site, list, "", form)
	case len(list.Jobs) >= api.MaxCronJobs:
		return site, list, job, false, s.cronQueued(w, r, "", "", 0, store.ErrTooManyCronJobs)
	}
	return site, list, job, true, nil
}

// prepareNewCronJob checks everything about a new job except the code.
func (s *server) prepareNewCronJob(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, job, ok, err := s.newCronJob(w, r)
	if !ok {
		return "", false, err
	}
	return fmt.Sprintf("This adds a cron job to %s. It runs as the user %s, who can change all files of the site and read the passwords in them.\n%s",
		site.Spec.Domain, site.Spec.User, rowOf(job).words()), true, nil
}

// createCronJob runs after prepareNewCronJob and with a valid code.
func (s *server) createCronJob(w http.ResponseWriter, r *http.Request) error {
	site, list, job, ok, err := s.newCronJob(w, r)
	if !ok {
		return err
	}
	job, id, err := s.Store.AddCronJob(r.Context(), site.ID, list.Version(), job, cronTitle(site), visitOf(r).session.UserID, time.Now())
	return s.cronQueued(w, r, api.OpCronApply, auditedJob(site, job, " added"), id, err)
}

func (s *server) applyCronJobs(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseCronForm(w, r, site, list); refused || err != nil {
		return err
	}
	title := "Apply the cron jobs of " + site.Spec.Domain.String()
	id, err := s.Store.ApplyCron(r.Context(), site.ID, list.Version(), title, visitOf(r).session.UserID, time.Now())
	return s.cronQueued(w, r, api.OpCronApply, title, id, err)
}

func (s *server) renderCronJob(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.CronList, job api.CronJob, notice string, form cronForm) error {
	form.Present = true
	tab := s.cronData(r, site, list, form)
	tab.Job = rowOf(job)
	return s.renderSitePage(w, r, status, "sites_cron_job", "sites_cron", site, notice, tab)
}

func (s *server) cronJobPage(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return err
	}
	job, err := cronJobOf(r, list)
	if err != nil {
		return err
	}
	form := cronForm{Schedule: job.Schedule.String(), Command: job.Command, Enabled: job.Enabled, Overlap: job.Overlap}
	return s.renderCronJob(w, r, http.StatusOK, site, list, job, "", form)
}

// cronAction reads what a form about one job needs. ok is false if it has
// answered.
func (s *server) cronAction(w http.ResponseWriter, r *http.Request) (site store.Site, list store.CronList, job api.CronJob, ok bool, err error) {
	if site, list, err = s.cronSiteOf(r); err != nil {
		return
	}
	if job, err = cronJobOf(r, list); err != nil {
		return
	}
	refused, err := s.refuseCronForm(w, r, site, list)
	return site, list, job, !refused && err == nil, err
}

// changedCronJob reads the form for a present job. ok is false if it has answered.
func (s *server) changedCronJob(w http.ResponseWriter, r *http.Request) (site store.Site, list store.CronList, before, job api.CronJob, ok bool, err error) {
	if site, list, before, ok, err = s.cronAction(w, r); !ok {
		return
	}
	job = before
	form := readCronForm(r.PostForm)
	if !form.fill(&job) {
		return site, list, before, job, false, s.renderCronJob(w, r, http.StatusUnprocessableEntity, site, list, before, "", form)
	}
	return site, list, before, job, true, nil
}

// prepareCronChange checks everything about a change except the code.
func (s *server) prepareCronChange(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, before, job, ok, err := s.changedCronJob(w, r)
	if !ok {
		return "", false, err
	}
	description = fmt.Sprintf("This changes a cron job of %s, which runs as the user %s. From then on:\n%s\nUntil now:\n%s",
		site.Spec.Domain, site.Spec.User, rowOf(job).words(), rowOf(before).words())
	if job.Overlap != before.Overlap {
		description += "\nRuns of the job that are going on are stopped."
	}
	return description, true, nil
}

// changeCronJob runs after prepareCronChange and with a valid code.
func (s *server) changeCronJob(w http.ResponseWriter, r *http.Request) error {
	site, list, _, job, ok, err := s.changedCronJob(w, r)
	if !ok {
		return err
	}
	id, err := s.Store.UpdateCronJob(r.Context(), site.ID, list.Version(), job, cronTitle(site), visitOf(r).session.UserID, time.Now())
	return s.cronQueued(w, r, api.OpCronApply, auditedJob(site, job, " changed"), id, err)
}

// prepareEnabling asks for a code if a job is to be enabled, and not if it is to be disabled.
func (s *server) prepareEnabling(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, job, ok, err := s.cronAction(w, r)
	if !ok || r.PostForm.Get("enable") != "on" {
		return "", ok, err
	}
	job.Enabled = true
	return fmt.Sprintf("This enables a cron job of %s, which then runs by itself as the user %s.\n%s", site.Spec.Domain, site.Spec.User, rowOf(job).words()), true, nil
}

// enableCronJob runs after prepareEnabling. It also disables a job.
func (s *server) enableCronJob(w http.ResponseWriter, r *http.Request) error {
	site, list, job, ok, err := s.cronAction(w, r)
	if !ok {
		return err
	}
	job.Enabled = r.PostForm.Get("enable") == "on"
	did := " disabled"
	if job.Enabled {
		did = " enabled"
	}
	id, err := s.Store.UpdateCronJob(r.Context(), site.ID, list.Version(), job, cronTitle(site), visitOf(r).session.UserID, time.Now())
	return s.cronQueued(w, r, api.OpCronApply, auditedJob(site, job, did), id, err)
}

// prepareCronRun checks everything about a start except the code.
func (s *server) prepareCronRun(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, list, job, ok, err := s.cronAction(w, r)
	if !ok {
		return "", false, err
	}
	if !site.Spec.Enabled {
		return "", false, s.renderCron(w, r, http.StatusConflict, site, list, "The site is disabled, so nothing was started.", cronForm{Enabled: true})
	}
	return fmt.Sprintf("This starts a cron job of %s once now, as the user %s. Its schedule stays as it is.\nCommand: %s",
		site.Spec.Domain, site.Spec.User, visible([]byte(job.Command))), true, nil
}

// runCronJob runs after prepareCronRun and with a valid code.
func (s *server) runCronJob(w http.ResponseWriter, r *http.Request) error {
	site, _, job, ok, err := s.cronAction(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Run a cron job of %s now", site.Spec.Domain)
	id, err := s.Queue.Enqueue(r.Context(), api.OpCronRun, api.CronStart{Site: site.Spec.Domain, ID: job.ID, Command: job.Command}, title, visitOf(r).session.UserID)
	return s.cronQueued(w, r, api.OpCronRun, auditedJob(site, job, ""), id, err)
}

// stopCronJob ends the run of a job. The job stays scheduled.
func (s *server) stopCronJob(w http.ResponseWriter, r *http.Request) error {
	site, _, job, ok, err := s.cronAction(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Stop a cron job of %s", site.Spec.Domain)
	id, err := s.Queue.Enqueue(r.Context(), api.OpCronStop, api.CronRef{Site: site.Spec.Domain, ID: job.ID}, title, visitOf(r).session.UserID)
	return s.cronQueued(w, r, api.OpCronStop, auditedJob(site, job, ""), id, err)
}

// jobToDelete returns the job that a form is to delete, which can be one that only the server
// has. ok is false if it has answered.
func (s *server) jobToDelete(w http.ResponseWriter, r *http.Request) (site store.Site, list store.CronList, job api.CronJob, unlisted, ok bool, err error) {
	if site, list, err = s.cronSiteOf(r); err != nil {
		return
	}
	job, missing := cronJobOf(r, list)
	if missing != nil {
		if job, err = s.jobOnServer(r, site); err != nil {
			return
		}
		unlisted = true
	}
	refused, err := s.refuseCronForm(w, r, site, list)
	return site, list, job, unlisted, !refused && err == nil, err
}

// jobOnServer returns the job that the path names, as the server has it.
func (s *server) jobOnServer(r *http.Request, site store.Site) (api.CronJob, error) {
	_, missing := cronJobOf(r, store.CronList{})
	id, err := strconv.ParseInt(r.PathValue("job"), 10, 64)
	if err != nil {
		return api.CronJob{}, missing
	}
	state, err := callAgent[api.CronStatus](r.Context(), s, api.OpCronStatus, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil {
		return api.CronJob{}, &statusError{http.StatusServiceUnavailable, "The panel does not know this cron job, and the server could not be asked about it. Nothing was deleted. Try again in a moment."}
	}
	i := slices.IndexFunc(state.Jobs, func(job api.CronJobStatus) bool { return job.ID == id })
	if i < 0 {
		return api.CronJob{}, missing
	}
	return unlistedJob(state.Jobs[i]), nil
}

// prepareCronDeletion checks everything about a deletion except the code.
func (s *server) prepareCronDeletion(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, job, unlisted, ok, err := s.jobToDelete(w, r)
	if !ok {
		return "", false, err
	}
	what := "This deletes the cron job of " + site.Spec.Domain.String()
	if unlisted {
		what += " that only the server has. The panel cannot bring it back"
	}
	return fmt.Sprintf("%s. If it is running, it is stopped.\n%s", what, rowOf(job).words()), true, nil
}

// deleteCronJob runs after prepareCronDeletion and with a valid code.
func (s *server) deleteCronJob(w http.ResponseWriter, r *http.Request) error {
	site, list, job, unlisted, ok, err := s.jobToDelete(w, r)
	if !ok {
		return err
	}
	var id int64
	if unlisted {
		id, err = s.Store.ApplyCron(r.Context(), site.ID, list.Version(), cronTitle(site), visitOf(r).session.UserID, time.Now(), job.ID)
	} else {
		id, err = s.Store.DeleteCronJob(r.Context(), site.ID, list.Version(), job.ID, cronTitle(site), visitOf(r).session.UserID, time.Now())
	}
	return s.cronQueued(w, r, api.OpCronApply, auditedJob(site, job, " deleted"), id, err)
}

// cronOutputView is the last run of a job, for the "cron-output" block.
type cronOutputView struct {
	Poll      string // where the block is loaded from again, "" once nothing changes
	Run       *cronRun
	Output    string
	Truncated bool
	Unknown   string
}

func (s *server) cronOutputOf(r *http.Request, site store.Site, job api.CronJob) cronOutputView {
	view := cronOutputView{}
	poll := fmt.Sprintf("/sites/%d/cron/%d/output/view", site.ID, job.ID)
	out, err := callAgent[api.CronOutput](r.Context(), s, api.OpCronOutput, api.CronRef{Site: site.Spec.Domain, ID: job.ID})
	if err != nil {
		view.Unknown, view.Poll = agentProblem(err)+" The output could not be read.", poll
		return view
	}
	view.Run = describeRun(out.CronJobStatus, job.Command, zoneOf(out.Zone))
	view.Output = visible(out.Output)
	view.Truncated = out.Last != nil && out.Last.Truncated
	if out.Running {
		view.Poll = poll
	}
	return view
}

func (s *server) cronOutputPage(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return err
	}
	job, err := cronJobOf(r, list)
	if err != nil {
		return err
	}
	return s.renderSitePage(w, r, http.StatusOK, "sites_cron_output", "sites_cron", site, "", struct {
		Job    cronRow
		Output cronOutputView
	}{rowOf(job), s.cronOutputOf(r, site, job)})
}

func (s *server) cronOutputBlock(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return err
	}
	job, err := cronJobOf(r, list)
	if err != nil {
		return err
	}
	return s.renderBlock(w, "sites_cron_output", "cron-output", s.cronOutputOf(r, site, job))
}
