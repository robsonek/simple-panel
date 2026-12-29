package web

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the questions before a change of the cron jobs say.

// scheduleWords says when a job runs, or returns nil for a schedule that is not one of the common ones.
func scheduleWords(c ident.CronExpr) texts.Text {
	f := c.Fields()
	if len(f) != 5 || f[3] != "*" {
		return nil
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
			return texts.Of("sites_cron.every_minute")
		}
		if n, ok := every(minute, 60); ok {
			return texts.Of("sites_cron.every_minutes", "n", n)
		}
		if oneMinute && m == 0 {
			return texts.Of("sites_cron.every_hour")
		}
		if oneMinute {
			return texts.Of("sites_cron.every_hour_at", "minute", m)
		}
	case anyDay && oneMinute:
		if n, ok := every(hour, 24); ok && m == 0 {
			return texts.Of("sites_cron.every_hours", "n", n)
		} else if ok {
			return texts.Of("sites_cron.every_hours_at", "n", n, "minute", m)
		}
	}
	if !oneMinute || !oneHour {
		return nil
	}
	at := time.Date(2000, 1, 1, h, m, 0, 0, time.UTC).Format("15:04")
	switch {
	case anyDay:
		return texts.Of("sites_cron.every_day_at", "at", at)
	case day == "*":
		if d, ok := number(weekday); ok {
			return weekdayWords(d%7, at)
		}
	case weekday == "*":
		if d, ok := number(day); ok && d > 28 {
			return texts.Of("sites_cron.every_long_month_at", "day", d, "at", at)
		} else if ok {
			return texts.Of("sites_cron.every_month_at", "day", d, "at", at)
		}
	}
	return nil
}

func weekdayWords(day int, at string) texts.Text {
	return []texts.Text{
		texts.Of("sites_cron.every_sunday_at", "at", at),
		texts.Of("sites_cron.every_monday_at", "at", at),
		texts.Of("sites_cron.every_tuesday_at", "at", at),
		texts.Of("sites_cron.every_wednesday_at", "at", at),
		texts.Of("sites_cron.every_thursday_at", "at", at),
		texts.Of("sites_cron.every_friday_at", "at", at),
		texts.Of("sites_cron.every_saturday_at", "at", at),
	}[day]
}

// shownCommand is a command as one line, which it is for the panel. One that only the server has can be anything.
func shownCommand(command string) string {
	return strings.NewReplacer("\n", "\u240a", "\t", " ").Replace(visible([]byte(command)))
}

// sameJob reports whether the server has a job as the panel wants it.
func sameJob(job api.CronJob, there api.CronJobStatus) bool {
	return job.Schedule.String() == there.Schedule && job.Command == there.Command && job.Enabled == there.Enabled && job.Overlap == there.Overlap
}

// jobInQuestion says in two lines what a job does.
func jobInQuestion(job api.CronJob) texts.Text {
	schedule := texts.Of("sites_cron.ask_schedule", "schedule", job.Schedule)
	if words := scheduleWords(job.Schedule); words != nil {
		schedule = texts.Of("sites_cron.ask_schedule_words", "schedule", job.Schedule, "words", words)
	}
	says := []texts.Text{schedule}
	if !job.Enabled {
		says = append(says, texts.Of("sites_cron.ask_disabled"))
	}
	if job.Overlap {
		says = append(says, texts.Of("sites_cron.ask_overlap"))
	}
	return texts.Lines(texts.Of("sites_cron.ask_command", "command", shownCommand(job.Command)), texts.Sentences(says...))
}

// cronBrings has what a change of the jobs brings along from before: every change sends all jobs, and has the agent write their
// files. The agent is always asked, also while another job of the queue is about to change something: nobody can tell what is
// there once this one begins, so that is one more thing to say.
type cronBrings struct {
	Waits bool // another change of the jobs is on its way
	Known bool // the agent has answered
	State api.CronStatus
	Lines []texts.Text
	Goes  bool // jobs that are not in the list are deleted, or may be
}

func (b cronBrings) job(id int64) *api.CronJobStatus {
	if i := slices.IndexFunc(b.State.Jobs, func(there api.CronJobStatus) bool { return there.ID == id }); i >= 0 {
		return &b.State.Jobs[i]
	}
	return nil
}

// cronBrings asks the agent. about is the ID of the job that the question is about, of which it says nothing, or 0.
func (s *server) cronBrings(ctx context.Context, site store.Site, list store.CronList, about int64) cronBrings {
	var b cronBrings
	add := func(text texts.Text) { b.Lines = append(b.Lines, text) }
	if pending, _ := splitApply(list.Applied); pending != nil {
		b.Waits = true
		add(texts.Of("sites_cron.ask_waits"))
	}
	if site.Status() == store.SiteWorking {
		add(texts.Of("sites_cron.ask_site_waits", "title", jobTitle(site.Job.NewJob)))
	}
	var err error
	if b.State, err = callAgent[api.CronStatus](ctx, s, api.OpCronStatus, api.SiteRef{Domain: site.Spec.Domain}); err != nil {
		add(texts.Of("sites_cron.ask_server_unknown", "why", aboutAgent(err)))
		if b.Goes = slices.ContainsFunc(list.Going, func(id int64) bool { return id != about }); b.Goes {
			add(texts.Of("sites_cron.ask_goes_unknown"))
		}
		return b
	}
	b.Known = true
	var lacks, differs, stops, goes []string
	for _, id := range list.Going {
		if there := b.job(id); there != nil && id != about {
			goes, b.Goes = append(goes, startOf(shownCommand(there.Command))), true
		}
	}
	for _, job := range list.Jobs {
		if job.ID == about {
			continue
		}
		command, there := startOf(shownCommand(job.Command)), b.job(job.ID)
		switch {
		case there == nil:
			lacks = append(lacks, command)
		case !sameJob(job, *there):
			differs = append(differs, command)
			if job.Overlap != there.Overlap {
				stops = append(stops, command)
			}
		}
	}
	if len(goes) > 0 {
		add(texts.Of("sites_cron.ask_goes", "commands", goes))
	}
	if len(lacks) > 0 {
		add(texts.Of("sites_cron.ask_lacks", "commands", lacks))
	}
	if len(differs) > 0 {
		add(texts.Of("sites_cron.ask_differs", "commands", differs))
	}
	if len(stops) > 0 {
		add(texts.Of("sites_cron.ask_differs_stops", "commands", stops))
	}
	if len(b.State.Drift) > 0 {
		add(texts.Of("sites_cron.ask_drift", "files", b.State.Drift))
	}
	return b
}

// cronQuestion puts the lines of a question about a job together: what it is about, what happens to its runs, and what comes
// along. before and after are the job in the list, or nil if it is new or goes.
func (s *server) cronQuestion(ctx context.Context, site store.Site, list store.CronList, before, after *api.CronJob, lines ...texts.Text) texts.Text {
	var about int64
	if before != nil {
		about = before.ID
	}
	brings := s.cronBrings(ctx, site, list, about)
	if before != nil && after != nil {
		overlaps := before.Overlap
		if there := brings.job(about); there != nil {
			overlaps = there.Overlap
		}
		stops := overlaps != after.Overlap
		if brings.Waits { // that one brings the job to what the list has, and this one takes it from there
			stops = stops || before.Overlap != after.Overlap
		}
		if !brings.Known && !stops {
			lines = append(lines, texts.Of("sites_cron.ask_runs_unknown"))
		} else if !stops {
			lines = append(lines, texts.Of("sites_cron.ask_run_goes_on"))
		} else { // its unit goes, see syncCron in the agent
			lines = append(lines, texts.Of("sites_cron.ask_stops_runs"))
		}
	}
	lines = append(lines, brings.ofSite(site)...)
	return texts.Lines(append(lines, brings.Lines...)...)
}

// ofSite says what it means for the jobs that the site is disabled in the panel or on the server, or returns nothing.
func (b cronBrings) ofSite(site store.Site) []texts.Text {
	there := b.State.SiteEnabled
	switch {
	case there != nil && *there && !site.Spec.Enabled:
		return []texts.Text{texts.Of("sites_cron.ask_site_still_enabled")}
	case there != nil && !*there && site.Spec.Enabled:
		return []texts.Text{texts.Of("sites_cron.ask_site_still_disabled")}
	case !site.Spec.Enabled:
		return []texts.Text{texts.Of("sites_cron.ask_site_disabled")}
	}
	return nil
}
