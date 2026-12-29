package web

import (
	"context"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the tab Cron shows of the jobs: what the panel wants, what the server has, and how the jobs ran.

// serverTime writes a time in the time zone of the server, in which the schedules are.
func serverTime(t time.Time, zone *time.Location) texts.Text {
	t = t.In(zone)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC) // a Day is written in UTC
	return texts.Of("sites_cron.time", "day", texts.Day(day), "clock", t.Format("15:04"), "zone", t.Format("MST"))
}

func tookWords(d time.Duration) texts.Text {
	switch s := int(d.Round(time.Second) / time.Second); {
	case d < time.Second:
		return texts.Of("sites_cron.took_less")
	case s < 60:
		return texts.Of("sites_cron.took_seconds", "s", s)
	case s < 3600:
		return texts.Of("sites_cron.took_minutes", "m", s/60, "s", s%60)
	default:
		return texts.Of("sites_cron.took_hours", "h", s/3600, "m", s/60%60)
	}
}

// cronNote is a line about a job.
type cronNote struct {
	Text texts.Text
	Warn bool // it needs somebody
}

// cronRun is what is known about the runs of a job. The site can write the records of them.
type cronRun struct {
	Outcome statusLabel // its class is what the status report goes by, see cronResults
	Words   texts.Text  // the label of Outcome
	When    texts.Text  // the last run was, or nil if that is not known or part of Outcome
	Notes   []cronNote  // about the outcome
	Now     []cronNote  // about other runs, and the unit
	Result  string      // of the last run, for the status report
	Running bool        // the last run
	Several bool        // others go on, whether the last one does or not
}

// describeRun describes the last run of a job that has this command now.
func describeRun(s api.CronJobStatus, command string, zone *time.Location) *cronRun {
	run := &cronRun{Running: s.Running, Several: s.Runs > 1 || s.Runs == 1 && !s.Running}
	last, missed := s.Last, !s.Missed.IsZero()
	switch {
	case s.Runs > 1:
		run.Now = append(run.Now, cronNote{Text: texts.Of("sites_cron.n_runs", "n", s.Runs)})
	case run.Several:
		run.Now = append(run.Now, cronNote{Text: texts.Of("sites_cron.earlier_run")})
	}
	if !s.Skipped.IsZero() && (last == nil || s.Skipped.After(last.Start)) {
		run.Now = append(run.Now, cronNote{texts.Of("sites_cron.left_out", "time", serverTime(s.Skipped, zone), "most", api.MaxCronOverlap), true})
	}
	if s.Problem != "" {
		run.Now = append(run.Now, cronNote{texts.OnlyEnglish(sentenceEnd(capital(oneLine(s.Problem)))), true})
	}
	label := func(text texts.Text, class string) {
		run.Words, run.Outcome, run.Result = text, statusLabel{text, class}, cronResults[class]
	}
	note := func(text texts.Text) { run.Notes = append(run.Notes, cronNote{Text: text}) }
	if last != nil && !s.Running {
		run.When = whenRan(*last, zone)
	}
	switch {
	case s.Running && last != nil && last.End.IsZero() && !last.Start.IsZero():
		label(texts.Of("sites_cron.running_since", "time", serverTime(last.Start, zone)), "status-blue")
	case s.Running:
		label(texts.Of("sites_cron.starting"), "status-blue")
		if last != nil { // of the run before, and nothing else would say how that has ended
			s.Running = false
			note(texts.Of("sites_cron.run_before", "outcome", describeRun(s, command, zone).Words))
		}
	case last == nil && missed:
		missed = false
		label(texts.Of("sites_cron.missed", "time", serverTime(s.Missed, zone)), "status-orange")
		run.Result = status.CronNever
	case last == nil: // also if the record cannot be read, or the site has deleted it
		label(texts.Of("sites_cron.no_run"), "status-secondary")
	case last.Error == api.CronNoSense:
		label(texts.Of("sites_cron.not_readable"), "status-red")
	case last.Error != "":
		label(texts.Of("sites_cron.could_not_run"), "status-red")
		note(texts.Of("sites_cron.reason", "reason", oneLine(visible([]byte(last.Error)))))
	case last.End.IsZero():
		label(texts.Of("sites_cron.no_result"), "status-orange")
		note(texts.Of("sites_cron.why_no_result"))
	case last.Signal != 0:
		label(texts.Of("sites_cron.killed", "signal", signalWords(last.Signal)), "status-red")
		if signalNames[last.Signal] == "SIGKILL" {
			note(texts.Of("sites_cron.why_killed"))
		}
	case last.ExitCode == 126:
		label(texts.Of("sites_cron.failed_126"), "status-red")
	case last.ExitCode == 127:
		label(texts.Of("sites_cron.failed_127"), "status-red")
	case last.ExitCode != 0:
		label(texts.Of("sites_cron.failed", "code", last.ExitCode), "status-red")
	case s.Problem != "":
		label(texts.Of("sites_cron.not_certain"), "status-orange")
		note(texts.Of("sites_cron.why_not_certain"))
	case missed:
		missed = false
		label(texts.Of("sites_cron.missed", "time", serverTime(s.Missed, zone)), "status-orange")
		note(texts.Of("sites_cron.last_recorded", "when", run.When))
		run.Result, run.When = status.CronSucceeded, nil
	case s.Looked && s.Before.IsZero():
		label(texts.Of("sites_cron.succeeded"), "status-green")
	case s.Looked:
		label(texts.Of("sites_cron.succeeded"), "status-secondary")
		note(texts.Of("sites_cron.due_before", "time", serverTime(s.Before, zone)))
		run.Result = status.CronSucceeded
	default:
		label(texts.Of("sites_cron.succeeded"), "status-secondary")
		note(texts.Of("sites_cron.not_looked"))
		run.Result = status.CronSucceeded
	}
	if missed {
		run.Now = append(run.Now, cronNote{texts.Of("sites_cron.missed_since", "time", serverTime(s.Missed, zone)), true})
	}
	if last != nil && last.Of != "" && last.Of != api.CronCommandID(command) {
		note(texts.Of("sites_cron.command_before"))
	}
	return run
}

// whenRan says when a run was and how long it took, as far as its record has that.
func whenRan(run api.CronRun, zone *time.Location) texts.Text {
	switch {
	case !run.Start.IsZero() && !run.End.Before(run.Start): // an End of zero is before each start
		return texts.Of("sites_cron.ran", "time", serverTime(run.Start, zone), "took", tookWords(run.End.Sub(run.Start)))
	case !run.Start.IsZero():
		return serverTime(run.Start, zone)
	case !run.End.IsZero():
		return texts.Of("sites_cron.ran_until", "time", serverTime(run.End, zone))
	}
	return nil
}

func signalWords(signal int) texts.Text {
	if name, ok := signalNames[signal]; ok {
		return texts.Verbatim(name)
	}
	return texts.Of("sites_cron.signal", "signal", signal)
}

// inReport is the outcome with what is to be said about it, for the status report.
func (r *cronRun) inReport() (outcome, notes string) {
	var says []string
	for _, note := range r.Notes {
		says = append(says, texts.InEnglish(note.Text))
	}
	return texts.InEnglish(r.Words), strings.Join(says, " ")
}

// cronRow is a job of the list.
type cronRow struct {
	api.CronJob
	Shown string     // the command, see shownCommand
	Words texts.Text // when it runs, or nil if only the schedule itself says that
	Off   bool       // it is disabled, on the server as well as far as that is known
	Next  texts.Text // when it starts, or why that is not known or never
	Run   *cronRun   // nil if nobody can tell
	Notes []cronNote
}

func rowOf(job api.CronJob) cronRow {
	return cronRow{CronJob: job, Shown: shownCommand(job.Command), Words: scheduleWords(job.Schedule)}
}

// StopsAll reports whether Stop ends more than the last run.
func (r cronRow) StopsAll() bool { return r.Run != nil && r.Run.Several }

// Stops reports whether there is something to stop.
func (r cronRow) Stops() bool { return r.StopsAll() || r.Run != nil && r.Run.Running }

// howThere says how the server has a job that is not as the panel wants it.
func howThere(there api.CronJobStatus) texts.Text {
	row := rowOf(unlistedJob(there))
	schedule := row.Words
	if schedule == nil {
		schedule = texts.Verbatim(oneLine(there.Schedule))
	}
	switch {
	case !there.Enabled && there.Overlap:
		return texts.Of("sites_cron.how_disabled_overlap", "schedule", schedule)
	case !there.Enabled:
		return texts.Of("sites_cron.how_disabled", "schedule", schedule)
	case there.Overlap:
		return texts.Of("sites_cron.how_overlap", "schedule", schedule)
	}
	return schedule
}

// cronTab is the data of the Cron tab and of the page of a job.
type cronTab struct {
	Jobs     []cronRow
	Unlisted []cronRow // that the server has and the list has not
	Job      cronRow   // of the page of a job
	Version  int64
	Form     cronForm
	Full     bool // no more jobs can be added

	Presets []cronJobPreset // that fill the form for a new job, and are not in the list

	Known   bool       // the agent has answered
	Unknown texts.Text // why nothing is known about the runs
	Zone    string
	Problem string     // why no job starts by itself
	There   bool       // the server has the site, so the page Server can help with Problem
	Drift   []string   // what is not as the panel has left it, and applying the jobs again repairs
	Shared  []string   // the same for what others need as well
	Lacking bool       // the server has not all jobs as they are in the list
	Locked  texts.Text // why the forms cannot be used
	Pending *store.Job // that applies the jobs and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Wait    string     // to poll while Pending

	Off      texts.Text // why the jobs of the site do not run, or may, as far as it is disabled anywhere
	Rests    bool       // it is disabled on the server for certain, and nothing of it runs
	None     bool       // neither the panel nor the server has a job
	settled  bool       // no change of the jobs waits, so a difference is one
	done     bool       // the last job about the site has succeeded, so an old answer without SiteEnabled is as the panel has it
	enabled  bool       // the site is, in the panel
	OffThere bool       // it is disabled on the server
	differs  bool       // files of the jobs do, also if that is only a matter of time
}

// Reapply reports whether applying the jobs again would help.
func (t cronTab) Reapply() bool { return t.Failed != nil || t.Lacking || len(t.Drift) > 0 }

// MaxJobs is for the texts about a full list.
func (t cronTab) MaxJobs() int { return api.MaxCronJobs }

// learn takes in what the agent says. Without it, nothing about a job is said to be well.
func (t *cronTab) learn(state api.CronStatus) {
	t.Known, t.Zone, t.Problem = true, state.Zone, state.Problem
	t.Drift, t.Shared, t.differs = state.Drift, state.Shared, len(state.Drift)+len(state.Shared) > 0
	t.None = t.settled && !t.differs && len(state.Jobs)+len(t.Jobs) == 0
	goesOn := slices.ContainsFunc(state.Jobs, func(there api.CronJobStatus) bool { return there.Running || there.Runs > 0 })
	t.rests(state.SiteEnabled, t.differs || goesOn)
	zone := zoneOf(state.Zone)
	for i := range t.Jobs {
		row := &t.Jobs[i]
		at := slices.IndexFunc(state.Jobs, func(s api.CronJobStatus) bool { return s.ID == row.ID })
		if at < 0 {
			t.Lacking = t.Lacking || t.settled
			continue
		}
		there := state.Jobs[at]
		row.Run = describeRun(there, row.Command, zone)
		if !sameJob(row.CronJob, there) {
			t.Lacking = t.Lacking || t.settled
			if t.settled {
				row.Notes = append(row.Notes, cronNote{texts.Of("sites_cron.server_has", "how", howThere(there), "command", shownCommand(there.Command)), true})
			} else {
				row.Notes = append(row.Notes, cronNote{Text: texts.Of("sites_cron.server_has_yet", "how", howThere(there), "command", shownCommand(there.Command))})
			}
		}
		t.starts(row, &there, zone)
	}
	if !t.settled {
		return
	}
	for _, there := range state.Jobs {
		if !slices.ContainsFunc(t.Jobs, func(row cronRow) bool { return row.ID == there.ID }) {
			row := rowOf(unlistedJob(there))
			row.Run = describeRun(there, there.Command, zone)
			t.starts(&row, &there, zone)
			t.Unlisted = append(t.Unlisted, row)
		}
	}
}

// rests says what it means for the jobs that the site is disabled in the panel or on the server. there is whether the server has
// it enabled, or nil if that is not known, and goesOn that something of the jobs may run nevertheless.
func (t *cronTab) rests(there *bool, goesOn bool) {
	t.OffThere = there != nil && !*there
	t.Rests = (t.OffThere || there == nil && !t.enabled && t.done) && !goesOn
	switch {
	case !t.enabled && t.Rests:
		t.Off = texts.Of("sites_cron.site_disabled")
	case !t.enabled && there != nil && *there:
		t.Off = texts.Of("sites_cron.site_still_enabled")
	case !t.enabled:
		t.Off = texts.Of("sites_cron.site_maybe_disabled")
	case t.OffThere:
		t.Off = texts.Of("sites_cron.site_still_disabled")
	}
}

// starts says when a job starts next. A time is only there if nothing speaks against it. there is nil if the server
// does not have the job, or if that is not known.
func (t *cronTab) starts(row *cronRow, there *api.CronJobStatus, zone *time.Location) {
	row.Off = !row.Enabled && (there != nil && !there.Enabled || there == nil && t.Failed == nil)
	switch {
	case !t.Known:
		row.Next = texts.Of("sites_cron.next_unknown")
	case t.Rests:
		row.Next = texts.Of("sites_cron.next_site_disabled")
	case t.Known && there == nil && t.settled:
		row.Next = texts.Of("sites_cron.next_not_there")
	case t.Known && there == nil:
		row.Next = texts.Of("sites_cron.next_not_there_yet")
	case row.Off && !t.differs:
		row.Next = texts.Of("sites_cron.next_disabled")
	case t.Problem != "":
		row.Next = texts.Of("sites_cron.next_never_now")
	case !sameJob(row.CronJob, *there) || t.differs:
		row.Next = texts.Of("sites_cron.next_uncertain")
	case t.OffThere:
		row.Next = texts.Of("sites_cron.next_site_disabled")
	case there.Next.IsZero():
		row.Next = texts.Of("sites_cron.next_unknown")
	case there.Running && !there.Overlap:
		row.Next = texts.Of("sites_cron.next_unless", "time", serverTime(there.Next, zone))
	default:
		row.Next = texts.Of("sites_cron.next", "time", serverTime(there.Next, zone))
	}
}

// newCronTab is what the tab and the page of a job have without the agent.
func newCronTab(site store.Site, list store.CronList, form cronForm) cronTab {
	form.Hint = commandHint(site.Spec)
	tab := cronTab{Version: list.Version(), Form: form, Full: len(list.Jobs) >= api.MaxCronJobs, enabled: site.Spec.Enabled, done: siteSettled(site), There: siteSettled(site)}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	tab.settled = tab.Pending == nil
	if !site.Spec.Enabled {
		tab.rests(nil, false)
	}
	for _, job := range list.Jobs {
		tab.Jobs = append(tab.Jobs, rowOf(job))
	}
	for _, preset := range cronJobPresetsOf(site) {
		command := preset.command(site.Spec.PublicDir.String())
		if !slices.ContainsFunc(list.Jobs, func(job api.CronJob) bool { return job.Command == command }) {
			tab.Presets = append(tab.Presets, preset)
		}
	}
	return tab
}

// ask has the agent complete a tab.
func (t *cronTab) ask(ctx context.Context, s *server, site store.Site) {
	state, err := callAgent[api.CronStatus](ctx, s, api.OpCronStatus, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil {
		t.Unknown = texts.Of("sites_cron.runs_unknown", "why", aboutAgent(err))
	} else {
		t.learn(state)
	}
	for i := range t.Jobs {
		if t.Jobs[i].Next == nil {
			t.starts(&t.Jobs[i], nil, nil)
		}
	}
}

func commandHint(spec api.SiteSpec) texts.Text {
	dir := path.Join(api.WebDir, spec.Domain.String())
	if spec.PHP != nil {
		return texts.Of("sites_cron.command_hint_php", "user", spec.User, "dir", dir, "version", spec.PHP.Version)
	}
	return texts.Of("sites_cron.command_hint", "user", spec.User, "dir", dir)
}
