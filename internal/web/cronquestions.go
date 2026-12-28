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
		if n, ok := every(hour, 24); ok {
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
		if d, ok := number(day); ok {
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

// cronSettled reports whether no job of the queue is about to change the cron jobs of a site.
func cronSettled(site store.Site, list store.CronList) bool {
	pending, _ := splitApply(list.Applied)
	return pending == nil && site.Status() != store.SiteWorking
}

// jobInQuestion says in two lines what a job does.
func jobInQuestion(job api.CronJob) string {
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
	return inQuestion(texts.Of("sites_cron.ask_command", "command", shownCommand(job.Command))) + "\n" + inQuestion(says...)
}

// cronBrings says for a question what a change of the jobs brings along from before, a line for each: every change sends all
// jobs, and has the agent write their files. about is the ID of the job that the question is about, or 0, and there how the
// server has that one, or nil if it does not or nobody can tell. known is false if the agent does not answer, and then the
// lines say so, and while another change of the jobs is on its way.
func (s *server) cronBrings(ctx context.Context, site store.Site, list store.CronList, about int64) (lines []string, there *api.CronJobStatus, known bool) {
	if !cronSettled(site, list) {
		return nil, nil, false // what differs now is about to come
	}
	state, err := callAgent[api.CronStatus](ctx, s, api.OpCronStatus, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil {
		return []string{inQuestion(texts.Of("sites_cron.ask_server_unknown", "why", aboutAgent(err)))}, nil, false
	}
	var lacks, differs, stops []string
	for _, job := range list.Jobs {
		at := slices.IndexFunc(state.Jobs, func(there api.CronJobStatus) bool { return there.ID == job.ID })
		if job.ID == about {
			if at >= 0 {
				there = &state.Jobs[at]
			}
			continue
		}
		command := startOf(shownCommand(job.Command))
		switch {
		case at < 0:
			lacks = append(lacks, command)
		case !sameJob(job, state.Jobs[at]):
			differs = append(differs, command)
			if job.Overlap != state.Jobs[at].Overlap {
				stops = append(stops, command)
			}
		}
	}
	if len(lacks) > 0 {
		lines = append(lines, inQuestion(texts.Of("sites_cron.ask_lacks", "commands", lacks)))
	}
	if len(differs) > 0 {
		lines = append(lines, inQuestion(texts.Of("sites_cron.ask_differs", "commands", differs)))
	}
	if len(stops) > 0 {
		lines = append(lines, inQuestion(texts.Of("sites_cron.ask_differs_stops", "commands", stops)))
	}
	if len(state.Drift) > 0 {
		lines = append(lines, inQuestion(texts.Of("sites_cron.ask_drift", "files", state.Drift)))
	}
	return lines, there, true
}

// cronQuestion puts the lines of a question about a job together: what it is about, what happens to its runs, and what comes
// along. before and after are the job in the list, or nil if it is new or goes.
func (s *server) cronQuestion(ctx context.Context, site store.Site, list store.CronList, before, after *api.CronJob, lines ...string) string {
	var about int64
	if before != nil {
		about = before.ID
	}
	brings, there, _ := s.cronBrings(ctx, site, list, about)
	if before != nil && after != nil {
		overlaps := before.Overlap
		if there != nil {
			overlaps = there.Overlap
		}
		if overlaps == after.Overlap {
			lines = append(lines, inQuestion(texts.Of("sites_cron.ask_run_goes_on")))
		} else { // its unit goes, see syncCron in the agent
			lines = append(lines, inQuestion(texts.Of("sites_cron.ask_stops_runs")))
		}
	}
	if !site.Spec.Enabled {
		lines = append(lines, inQuestion(texts.Of("sites_cron.ask_site_disabled")))
	}
	return strings.Join(append(lines, brings...), "\n")
}
