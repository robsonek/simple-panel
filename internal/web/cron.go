package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The cron jobs of a site are in the store of the panel, and every change goes
// to the agent with all of them, as a job of the queue. The agent knows how they
// ran.

const (
	cronVersionField = "cron_version" // see store.Applied.Version

	// auditedCommand is how much of a command an entry of the audit log repeats,
	// in characters.
	auditedCommand = 200
)

var cronChanged = texts.Of("sites_cron.changed_meanwhile")

// cronPresets are the common schedules that a form offers.
var cronPresets = []option{
	{Value: "* * * * *", Label: texts.Of("sites_cron.every_minute")},
	{Value: "*/5 * * * *", Label: texts.Of("sites_cron.every_minutes", "n", 5)},
	{Value: "*/15 * * * *", Label: texts.Of("sites_cron.every_minutes", "n", 15)},
	{Value: "@hourly", Label: texts.Of("sites_cron.every_hour")},
	{Value: "@daily", Label: texts.Of("sites_cron.every_day")},
	{Value: "@weekly", Label: texts.Of("sites_cron.every_week")},
	{Value: "@monthly", Label: texts.Of("sites_cron.every_month")},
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

func signalName(signal int) string {
	if name, ok := signalNames[signal]; ok {
		return name
	}
	return "signal " + strconv.Itoa(signal)
}

// exitCode names the code with which a command has ended, and what bash means with it.
func exitCode(code int) string {
	return fmt.Sprintf("exit code %d%s", code, map[int]string{126: " (not executable)", 127: " (command not found)"}[code])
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

// cronForm is the form for a job.
type cronForm struct {
	Preset, Schedule, Command string
	Enabled, Overlap          bool
	Errors                    map[string]texts.Text

	Filled  *cronJobPreset // that it has, or nil
	Present bool           // it is for a job that is there already
	Came    bool           // somebody has sent it, and it has come back
	Hint    texts.Text     // about the command
}

// Unfolded reports whether somebody has done something with the form for a new job.
func (f cronForm) Unfolded() bool { return f.Came || f.Filled != nil }

// OverlapHint is what the form says about jobs that may overlap.
func (f cronForm) OverlapHint() texts.Text {
	if f.Present {
		return texts.Of("sites_cron.overlap_hint_present", "most", api.MaxCronOverlap)
	}
	return texts.Of("sites_cron.overlap_hint", "most", api.MaxCronOverlap)
}

// Presets returns the choices of the list of common schedules.
func (f cronForm) Presets() []option {
	options := []option{{Label: texts.Of("sites_cron.preset_none"), Selected: f.Preset == ""}}
	for _, p := range cronPresets {
		p.Selected = p.Value == f.Preset
		options = append(options, p)
	}
	return options
}

func readCronForm(values url.Values) cronForm {
	return cronForm{
		Preset: values.Get("preset"), Schedule: strings.TrimSpace(values.Get("schedule")),
		Command: strings.Trim(values.Get("command"), " "), Enabled: values.Has("enabled"), Overlap: values.Has("overlap"), Came: true,
	}
}

// fill puts the form into a job. It returns false and says why at the fields if
// it cannot.
func (f *cronForm) fill(job *api.CronJob) bool {
	f.Errors = map[string]texts.Text{}
	schedule := f.Preset // a chosen one counts
	if schedule == "" {
		schedule = f.Schedule
	}
	parsed, err := ident.ParseCronExpr(schedule)
	switch {
	case schedule == "":
		f.Errors["schedule"] = texts.Of("sites_cron.schedule_missing")
	case err != nil:
		f.Errors["schedule"] = texts.Verbatim(sentence(err))
	}
	switch err := ident.CheckCronCommand(f.Command); {
	case f.Command == "":
		f.Errors["command"] = texts.Of("sites_cron.command_missing")
	case err != nil:
		f.Errors["command"] = texts.Verbatim(sentence(err))
	}
	if len(f.Errors) > 0 {
		return false
	}
	job.Schedule, job.Command, job.Enabled, job.Overlap = parsed, f.Command, f.Enabled, f.Overlap
	return true
}

// unlistedJob returns a job that only the server has.
func unlistedJob(state api.CronJobStatus) api.CronJob {
	job := api.CronJob{ID: state.ID, Command: state.Command, Enabled: state.Enabled, Overlap: state.Overlap}
	job.Schedule, _ = ident.ParseCronExpr(state.Schedule) // the agent has read it as one
	return job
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

func (s *server) renderCron(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.CronList, notice texts.Text, form cronForm) error {
	tab := newCronTab(site, list, form)
	tab.Locked = s.listLock(r, site, "cron jobs")
	if tab.Pending != nil && r.Method == http.MethodGet {
		tab.Wait = fmt.Sprintf("/sites/%d/cron/wait?job=%d", site.ID, tab.Pending.ID)
	}
	tab.ask(r.Context(), s, site)
	return s.renderSite(w, r, status, "sites_cron", site, notice, tab)
}

func (s *server) siteCronPage(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return err
	}
	form := cronForm{Enabled: true}
	for _, preset := range cronJobPresetsOf(site) {
		if preset.Key == r.URL.Query().Get(fillField) {
			form = preset.form(site)
		}
	}
	return s.renderCron(w, r, http.StatusOK, site, list, nil, form)
}

// cronConflict answers a form that cannot be used now with the current jobs.
// What was typed stays in its form: that of a new job, or that of the edited one
// on its own page.
func (s *server) cronConflict(w http.ResponseWriter, r *http.Request, site store.Site, list store.CronList, notice texts.Text) error {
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
		return true, s.cronConflict(w, r, site, list, nil)
	}
	return false, nil
}

// cronQueued finishes a request that was to change the jobs or to start one, with
// what the store or the queue returned. what tells the audit log about it.
func (s *server) cronQueued(w http.ResponseWriter, r *http.Request, op, what string, id int64, err error) error {
	notice := cronChanged
	switch {
	case errors.Is(err, store.ErrTooManyCronJobs):
		notice = texts.Of("sites_cron.too_many", "n", api.MaxCronJobs)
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
	return fmt.Sprintf("%s job %d%s: %s", site.Spec.Domain, job.ID, did, startOf(job.Command))
}

// startOf is what the audit log repeats of a command.
func startOf(command string) string {
	if runes := []rune(command); len(runes) > auditedCommand {
		return string(runes[:auditedCommand]) + "…"
	}
	return command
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
		return site, list, job, false, s.renderCron(w, r, http.StatusUnprocessableEntity, site, list, nil, form)
	case len(list.Jobs) >= api.MaxCronJobs:
		return site, list, job, false, s.cronQueued(w, r, "", "", 0, store.ErrTooManyCronJobs)
	}
	return site, list, job, true, nil
}

// prepareNewCronJob checks everything about a new job except the code.
func (s *server) prepareNewCronJob(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, list, job, ok, err := s.newCronJob(w, r)
	if !ok {
		return "", false, err
	}
	return s.cronQuestion(r.Context(), site, list, nil, &job, inQuestion(texts.Of("sites_cron.ask_add", "site", site.Spec.Domain, "user", site.Spec.User)), jobInQuestion(job)), true, nil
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

// prepareCronApply checks everything about bringing the jobs to the server again.
func (s *server) prepareCronApply(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, list, err := s.cronSiteOf(r)
	if err != nil {
		return "", false, err
	}
	if refused, err := s.refuseCronForm(w, r, site, list); refused || err != nil {
		return "", false, err
	}
	brings := s.cronBrings(r.Context(), site, list, 0)
	if len(brings.Lines) == 0 { // it has answered then
		brings.Lines = []string{inQuestion(texts.Of("sites_cron.ask_apply_nothing"))}
	}
	what := texts.Of("sites_cron.ask_apply")
	if brings.Goes {
		what = texts.Of("sites_cron.ask_apply_goes")
	}
	return strings.Join(slices.Concat([]string{inQuestion(what)}, brings.ofSite(site), brings.Lines), "\n"), true, nil
}

// applyCronJobs runs after prepareCronApply.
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

func (s *server) renderCronJob(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.CronList, job api.CronJob, notice texts.Text, form cronForm) error {
	form.Present = true
	tab := newCronTab(site, list, form)
	tab.Locked = s.listLock(r, site, "cron jobs")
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
	return s.renderCronJob(w, r, http.StatusOK, site, list, job, nil, form)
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
		return site, list, before, job, false, s.renderCronJob(w, r, http.StatusUnprocessableEntity, site, list, before, nil, form)
	}
	return site, list, before, job, true, nil
}

// prepareCronChange checks everything about a change except the code.
func (s *server) prepareCronChange(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, list, before, job, ok, err := s.changedCronJob(w, r)
	if !ok {
		return "", false, err
	}
	return s.cronQuestion(r.Context(), site, list, &before, &job, inQuestion(texts.Of("sites_cron.ask_change", "site", site.Spec.Domain, "user", site.Spec.User)), jobInQuestion(job),
		inQuestion(texts.Of("sites_cron.ask_until_now")), jobInQuestion(before)), true, nil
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
	site, list, job, ok, err := s.cronAction(w, r)
	if !ok || r.PostForm.Get("enable") != "on" {
		return "", ok, err
	}
	before := job
	job.Enabled = true
	return s.cronQuestion(r.Context(), site, list, &before, &job, inQuestion(texts.Of("sites_cron.ask_enable", "site", site.Spec.Domain, "user", site.Spec.User)), jobInQuestion(job)), true, nil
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
		return "", false, s.renderCron(w, r, http.StatusConflict, site, list, texts.Of("sites_cron.not_started_disabled"), cronForm{Enabled: true})
	}
	return inQuestion(texts.Of("sites_cron.ask_run", "site", site.Spec.Domain, "user", site.Spec.User)) + "\n" +
		inQuestion(texts.Of("sites_cron.ask_command", "command", shownCommand(job.Command))), true, nil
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
	site, list, job, unlisted, ok, err := s.jobToDelete(w, r)
	if !ok {
		return "", false, err
	}
	what := texts.Of("sites_cron.ask_delete", "site", site.Spec.Domain)
	if unlisted {
		what = texts.Of("sites_cron.ask_delete_unlisted", "site", site.Spec.Domain)
	}
	return s.cronQuestion(r.Context(), site, list, &job, nil, inQuestion(what), jobInQuestion(job)), true, nil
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
	Unread    bool // the server could not read it, or does not say whether it could
	Unknown   texts.Text
	Ended     string // the page that still shows the job as running, or ""
}

func (s *server) cronOutputOf(r *http.Request, site store.Site, job api.CronJob) cronOutputView {
	view := cronOutputView{}
	poll := fmt.Sprintf("/sites/%d/cron/%d/output/view", site.ID, job.ID)
	if r.Form.Has("running") {
		poll += "?running"
	}
	out, err := callAgent[api.CronOutput](r.Context(), s, api.OpCronOutput, api.CronRef{Site: site.Spec.Domain, ID: job.ID})
	if err != nil {
		view.Unknown, view.Poll = texts.Of("sites_cron_output.not_read", "why", aboutAgent(err)), poll
		return view
	}
	view.Run = describeRun(out.CronJobStatus, job.Command, zoneOf(out.Zone))
	view.Output, view.Unread = visible(out.Output), !out.AllRead
	view.Truncated = out.Last != nil && out.Last.Truncated
	switch {
	case out.Running:
		view.Poll = fmt.Sprintf("/sites/%d/cron/%d/output/view?running", site.ID, job.ID)
	case r.Form.Has("running"):
		view.Ended = fmt.Sprintf("/sites/%d/cron", site.ID)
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
