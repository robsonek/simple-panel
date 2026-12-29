package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	calmCronNext = "Every day at 02:30 , next 24 Dec 2026, 02:30 CET Succ"
	calmCronRun  = "Succeeded 23 Dec 2026, 10:00 CET, took 5 s Run now"
)

// cronDoubts has every field of the answer of the agent, as doubts in calm_test.go: what is bad, by what the page says then.
// Those of the first list take the time of the next start away, and those of the second one the green word.
func cronDoubts() (next, run map[reflect.Type]map[string]map[string]func(*cronPanel)) {
	type cases = map[string]func(*cronPanel)
	of := func(change func(*api.CronStatus)) func(*cronPanel) {
		return func(p *cronPanel) { change(&p.cronState) }
	}
	job := func(change func(*api.CronJobStatus)) func(*cronPanel) {
		return func(p *cronPanel) { change(&p.cronState.Jobs[0]) }
	}
	last := func(change func(*api.CronRun)) func(*cronPanel) {
		return func(p *cronPanel) { change(p.cronState.Jobs[0].Last) }
	}
	const lacking = "Some cron jobs are not on the server as the panel lists them. Apply the cron jobs again"
	const another = "next time not certain Succeeded 23 Dec 2026, 10:00 CET, took 5 s Warning: The server has another version of this job. Schedule: "
	next = map[reflect.Type]map[string]cases{
		reflect.TypeFor[api.CronStatus](): {
			"Problem": {"The cron daemon is not running. The page Server says what to do. Cron jobs": of(func(s *api.CronStatus) { s.Problem = "The cron daemon is not running." }),
				"does not start by itself now": of(func(s *api.CronStatus) { s.Problem = "x" })},
			"SiteEnabled": {"The site is still disabled on the server, so no job starts by itself. Cron jobs": of(func(s *api.CronStatus) { s.SiteEnabled = new(false); s.Jobs[0].Next = time.Time{} }),
				"Every day at 02:30 , not while the site is disabled": of(func(s *api.CronStatus) { s.SiteEnabled = new(false) })},
			"Zone": {"next time not known": of(func(s *api.CronStatus) { s.Zone, s.Jobs[0].Next = "", time.Time{} }),
				"time zone of the server, which could not be determined": of(func(s *api.CronStatus) { s.Zone = "" })},
			"Jobs": {lacking: of(func(s *api.CronStatus) { s.Jobs = nil }),
				"Every day at 02:30 , not on the server Run now": of(func(s *api.CronStatus) { s.Jobs = nil })},
			"Drift": {"Each change of a job writes it again. /etc/cron.d/sp-x was changed Apply the cron jobs again": of(func(s *api.CronStatus) { s.Drift = []string{"/etc/cron.d/sp-x was changed"} }),
				"next time not certain": of(func(s *api.CronStatus) { s.Drift = []string{"x"} })},
			"Shared": {"so they may not run. The overview of the site can put it right. /etc/simple-panel/cron/run is missing": of(func(s *api.CronStatus) { s.Shared = []string{"/etc/simple-panel/cron/run is missing"} }),
				"next time not certain": of(func(s *api.CronStatus) { s.Shared = []string{"x"} })},
		},
		reflect.TypeFor[api.CronJobStatus](): {
			"ID":       {"Only on the server": job(func(s *api.CronJobStatus) { s.ID++ })},
			"Running":  {"unless it still runs then": job(func(s *api.CronJobStatus) { s.Running, s.Runs, s.Last.End = true, 1, time.Time{} })},
			"Next":     {"next time not known": job(func(s *api.CronJobStatus) { s.Next = time.Time{} })},
			"Schedule": {lacking: job(func(s *api.CronJobStatus) { s.Schedule = "@hourly" }), another + "Every hour. Command: work": job(func(s *api.CronJobStatus) { s.Schedule = "@hourly" }), another + "1 2 3 4 5. Command: work": job(func(s *api.CronJobStatus) { s.Schedule = "1 2 3 4 5" })},
			"Command":  {another + "Every day at 02:30. Command: rm <x>": job(func(s *api.CronJobStatus) { s.Command = "rm <x>" })},
			"Enabled":  {another + "Every day at 02:30, disabled. Command: work": job(func(s *api.CronJobStatus) { s.Enabled = false })},
			"Overlap":  {another + "Every day at 02:30, also while the previous run is still going. Command: work": job(func(s *api.CronJobStatus) { s.Overlap = true })},
			"Runs":     nil, "Last": nil, "Skipped": nil, "Problem": nil, "Missed": nil, "Before": nil, "Looked": nil, // see below
		},
		reflect.TypeFor[api.CronRun](): {"Start": nil, "End": nil, "ExitCode": nil, "Signal": nil, "Truncated": nil, "Error": nil, "Of": nil},
	}
	run = map[reflect.Type]map[string]cases{
		reflect.TypeFor[api.CronStatus](): {"Problem": nil, "SiteEnabled": nil, "Zone": nil, "Jobs": nil, "Drift": nil, "Shared": nil}, // see above
		reflect.TypeFor[api.CronJobStatus](): {
			"Running": {"Running since 23 Dec 2026, 10:00 CET Stop": job(func(s *api.CronJobStatus) { s.Running, s.Runs, s.Last.End = true, 1, time.Time{} }),
				"Starting The run before: Succeeded. Stop": job(func(s *api.CronJobStatus) { s.Running, s.Runs = true, 1 })},
			"Runs": {"An earlier run is still going. Stop all": job(func(s *api.CronJobStatus) { s.Runs = 1 })},
			"Last": {"No run recorded Run now": job(func(s *api.CronJobStatus) { s.Last = nil })},
			"Missed": {"Due at 23 Dec 2026, 11:00 CET, no run recorded The last run that is recorded has succeeded: 23 Dec 2026, 10:00 CET, took 5 s. Run now": job(func(s *api.CronJobStatus) { s.Missed = s.Last.Start.Add(time.Hour) }),
				"Due at 23 Dec 2026, 11:00 CET, no run recorded Run now":                                                                                job(func(s *api.CronJobStatus) { s.Missed, s.Last = s.Last.Start.Add(time.Hour), nil }),
				"Failed with exit code 3 23 Dec 2026, 10:00 CET, took 5 s Warning: It was due again at 23 Dec 2026, 11:00 CET, and no run is recorded.": job(func(s *api.CronJobStatus) { s.Missed, s.Last.ExitCode = s.Last.Start.Add(time.Hour), 3 })},
			"Before":  {"Succeeded 23 Dec 2026, 10:00 CET, took 5 s It was due again at 23 Dec 2026, 11:00 CET, and no run is recorded. Cron was started or": job(func(s *api.CronJobStatus) { s.Before = s.Last.Start.Add(time.Hour) })},
			"Looked":  {"took 5 s It could not be found out whether it should have run again since then. Run now": job(func(s *api.CronJobStatus) { s.Looked = false })},
			"Skipped": {"Warning: The start at 23 Dec 2026, 11:00 CET was left out": job(func(s *api.CronJobStatus) { s.Skipped = s.Last.Start.Add(time.Hour) })},
			"Problem": {"Not certain 23 Dec 2026, 10:00 CET, took 5 s The last run that is recorded has succeeded, but a later one may not have run. Warning: The service of the job failed. Run now": job(func(s *api.CronJobStatus) { s.Problem = "the service of the job failed" })},
			"ID":      nil, "Next": nil, "Schedule": nil, "Command": nil, "Enabled": nil, "Overlap": nil,
		},
		reflect.TypeFor[api.CronRun](): {
			"Start":    {"Succeeded ended 23 Dec 2026, 10:00 CET Run now": last(func(r *api.CronRun) { r.Start = time.Time{} })},
			"End":      {"Ended without a result 23 Dec 2026, 10:00 CET The server may have restarted, or somebody has stopped the job.": last(func(r *api.CronRun) { r.End = time.Time{} })},
			"ExitCode": {"Failed with exit code 3 23 Dec": last(func(r *api.CronRun) { r.ExitCode = 3 }), "Failed with exit code 126 (not executable) 23 Dec": last(func(r *api.CronRun) { r.ExitCode = 126 })},
			"Signal": {"Killed by SIGKILL 23 Dec 2026, 10:00 CET, took 5 s It took too much memory, or somebody has stopped it.": last(func(r *api.CronRun) { r.Signal = 9 }),
				"Killed by signal 40 23 Dec": last(func(r *api.CronRun) { r.Signal = 40 })},
			"Error": {"Result not readable 23 Dec": last(func(r *api.CronRun) { r.Error = api.CronNoSense }),
				"Could not run 23 Dec 2026, 10:00 CET, took 5 s The record says: <b>no</b> - Stays: **x** Run now": last(func(r *api.CronRun) { r.Error = "<b>no</b>\n- Stays: **x**" })},
			"Truncated": nil, // only the output says that
			"Of":        {"took 5 s That was the command from before the last change. Run now": last(func(r *api.CronRun) { r.Of = "x" })},
		},
	}
	return next, run
}

func TestACronJobIsOnlyCalmWithoutADoubt(t *testing.T) {
	p, path := calmCron(t)
	wantText(t, "all is well", p.get(path), "Cron jobs Times are in the time zone of the server, Europe/Warsaw . work "+calmCronNext, calmCronRun)
	next, run := cronDoubts()
	for calm, doubts := range map[string]map[reflect.Type]map[string]map[string]func(*cronPanel){calmCronNext: next, calmCronRun: run} {
		for of, fields := range doubts {
			for field := range of.Fields() {
				cases, ok := fields[field.Name]
				if !ok {
					t.Errorf("%s has the new field %s: what does the page say if it is bad?", of, field.Name)
				}
				for says, bad := range cases {
					p, path := calmCron(t)
					bad(p)
					page := p.get(path)
					if says == "time zone of the server, which could not be determined" {
						wantText(t, says, page, says)
						continue // the times say their zone themselves
					}
					_, list, _ := strings.Cut(page.text(), "Cron jobs ")
					if list, _, _ = strings.Cut(list, "Only on the server"); strings.Contains(list, calm) || !strings.Contains(page.text(), says) {
						t.Errorf("%s.%s, %q: %s", of, field.Name, says, page.text())
					}
				}
			}
		}
	}
}

// What only the panel knows takes the calm words away as well.
func TestACronJobIsNotCalmWhileTheServerHasSomethingElse(t *testing.T) {
	for says, change := range map[string]func(p *cronPanel, path string){
		"So it is not known how the jobs run. Cron jobs work Every day at 02:30 , next time not known Run now": func(p *cronPanel, _ string) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
		},
		"The site is disabled, so its jobs do not run.": func(p *cronPanel, _ string) {
			settings := sitePath(p.site()) + "/settings"
			p.change(p.get(settings), settings, "enabled", "-")
			p.finish(store.JobSucceeded, "")
			p.cronState.Jobs[0].Next = time.Time{}
		},
		"Every day at 02:30 , not while the site is disabled": func(p *cronPanel, _ string) {
			settings := sitePath(p.site()) + "/settings"
			p.change(p.get(settings), settings, "enabled", "-")
			p.finish(store.JobSucceeded, "")
			p.cronState.Jobs[0].Next = time.Time{}
		},
		"The site is disabled in the panel, but the server may still run its jobs. The panel cannot reach": func(p *cronPanel, _ string) {
			settings := sitePath(p.site()) + "/settings"
			p.change(p.get(settings), settings, "enabled", "-")
			p.finish(store.JobFailed, "no")
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
		},
		"Disabled Every day at 02:30 , does not start by itself": func(p *cronPanel, path string) {
			action := fmt.Sprintf("%s/%d/enable", path, p.cronState.Jobs[0].ID)
			p.submit(action, p.get(path).form(action))
			p.finish(store.JobSucceeded, "")
			p.cronState.Jobs[0].Enabled = false
		},
		// The server still starts it.
		"work Every day at 02:30 , next time not certain Succeeded 23 Dec 2026, 10:00 CET, took 5 s The server still has the earlier version of this job. Schedule: Every day at 02:30. Command: work": func(p *cronPanel, path string) {
			action := fmt.Sprintf("%s/%d/enable", path, p.cronState.Jobs[0].ID)
			p.submit(action, p.get(path).form(action))
		},
		"The last change of the cron jobs is not on the server yet. Show progress": func(p *cronPanel, path string) {
			p.confirmed(p.get(path), fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID), "command", "other")
		},
	} {
		p, path := calmCron(t)
		if strings.HasPrefix(says, "The last change") {
			job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
			p.confirmed(p.get(job), job, "command", "other")
		} else {
			change(p, path)
		}
		page := p.get(path)
		if wantText(t, says, page, says); strings.Contains(page.text(), calmCronNext) {
			t.Errorf("%s: the page is calm: %s", says, page.text())
		}
	}
	// The server has the site still enabled, whatever the panel says.
	still, tab := calmCron(t)
	settings := sitePath(still.site()) + "/settings"
	still.change(still.get(settings), settings, "enabled", "-")
	still.finish(store.JobFailed, "no")
	still.cronState.SiteEnabled = new(true)
	wantText(t, "still enabled there", still.get(tab), "but not on the server, which still runs its jobs.", calmCronNext)
	// While a change waits, files that differ are named, but nothing can be applied.
	p, path := calmCron(t)
	p.confirmed(p.get(path), path, "schedule", "@daily", "command", "new")
	p.cronState.Drift, p.cronState.Shared = []string{"x is missing"}, []string{"y is missing"}
	page := p.get(path)
	wantText(t, "waiting", page, "new Every day at 00:00 , not on the server yet Run now", "work Every day at 02:30 , next time not certain")
	wantText(t, "waiting", page, "x is missing", "y is missing")
	if strings.Contains(page.text(), calmCronNext) || strings.Contains(page.text(), "Apply the cron jobs again") {
		t.Errorf("waiting: %s", page.text())
	}
}

// Several things can be true at once. The worst one wins, and nothing harmless hides it.
func TestTheWorstAboutACronJobIsNotHidden(t *testing.T) {
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	job := api.CronJob{ID: 1, Schedule: must(ident.ParseCronExpr("30 2 * * *")), Command: "work", Enabled: true}
	english := func(notes ...[]cronNote) (all string) {
		for _, note := range slices.Concat(notes...) {
			all += texts.InEnglish(note.Text) + " "
		}
		return all
	}
	yes := []bool{false, true}
	seen := map[string]int{}
	for name, last := range map[string]*api.CronRun{
		"Succeeded": {Start: at, End: at}, "Failed with exit code 3": {Start: at, End: at, ExitCode: 3}, "Ended without a result": {Start: at}, "Could not run": {Start: at, End: at, Error: "no"}, "No run recorded": nil,
	} {
		for _, running := range yes {
			for _, problem := range []string{"", "The service failed."} {
				for _, daemon := range []string{"", "cron does not run."} {
					for n := range 8 {
						// timeless: the zone is not known, or the clocks change on that day.
						timeless, due := n%2 == 1, []string{"", "missed", "not known", "before"}[n/2]
						for _, differs := range yes {
							for _, settled := range yes {
								for _, site := range []string{"on", "off", "still on", "still off", "on, not told", "off, not told", "off, failed, not told"} {
									for _, another := range yes {
										what := fmt.Sprint(name, due, timeless, running, problem, daemon, differs, settled, site, another)
										there := api.CronJobStatus{ID: 1, Schedule: "30 2 * * *", Command: "work", Enabled: true, Last: last, Problem: problem, Running: running, Looked: due != "not known"}
										if due == "missed" {
											there.Missed = at.Add(time.Hour)
										} else if due == "before" {
											there.Before = at.Add(time.Hour)
										}
										if running {
											there.Runs = 1
										}
										offThere, wanted := site == "off" || site == "still off", strings.HasPrefix(site, "on") || site == "still off"
										if daemon == "" && !offThere && !timeless {
											there.Next = at.Add(24 * time.Hour)
										}
										if another {
											there.Command = "other"
										}
										state := api.CronStatus{Zone: "UTC", Problem: daemon, Jobs: []api.CronJobStatus{there}}
										if !strings.Contains(site, "not told") {
											state.SiteEnabled = new(!offThere)
										}
										if differs {
											state.Drift = []string{"x"}
										}
										tab := cronTab{Jobs: []cronRow{rowOf(job)}, settled: settled, enabled: wanted, done: site != "off, failed, not told"}
										tab.learn(state)
										row := tab.Jobs[0]
										outcome, next, notes := texts.InEnglish(row.Run.Outcome.Label), texts.InEnglish(row.Next), english(row.Run.Notes, row.Run.Now, row.Notes)
										if green := name == "Succeeded" && !running && problem == "" && due == ""; (row.Run.Outcome.Class == "status-green") != green {
											t.Errorf("%s: %s", what, outcome)
										}
										going := running && last != nil && last.End.IsZero()
										if last != nil && !going && name != "Succeeded" && !strings.Contains(outcome+notes, name) {
											t.Errorf("%s: %s, %s", what, outcome, notes)
										}
										if timed := daemon == "" && !differs && !tab.Rests && !offThere && !another && !timeless; strings.HasPrefix(next, "next 24 Dec") != timed {
											t.Errorf("%s: %s", what, next)
										}
										if rests := (offThere || site == "off, not told") && !running && !differs; tab.Rests != rests {
											t.Errorf("%s: the site is said to rest: %v", what, tab.Rests)
										}
										if offThere && !another && !differs && daemon == "" && next != "not while the site is disabled" {
											t.Errorf("%s: %s", what, next)
										}
										if (tab.Off == nil) != strings.HasPrefix(site, "on") {
											t.Errorf("%s: %v", what, tab.Off)
										}
										if tab.Reapply() != (differs || settled && another) || strings.Contains(notes, "Command: other") != another || strings.Contains(notes, problem) != true {
											t.Errorf("%s: %v, %s", what, tab.Reapply(), notes)
										}
										seen[next]++
										told := strings.Contains(outcome+notes, "no run recorded") || strings.Contains(notes, "no run is recorded")
										if quiet := due == "before" || name == "Ended without a result"; !quiet && told != (due == "missed") {
											t.Errorf("%s: %s, %s", what, outcome, notes)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if len(seen) < 5 {
		t.Errorf("only %v", seen)
	}
}

// "None" needs a list that says so, and "Disabled" an answer or a change that has succeeded.
func TestNoCronJobsNeedsAListThatSaysSo(t *testing.T) {
	const none = "This site has no cron jobs."
	empty := func() (*cronPanel, string) {
		p := newCronPanel(t)
		_, path := p.open("a.example")
		return p, path
	}
	p, path := empty()
	wantText(t, "none", p.get(path), none)
	for name, change := range map[string]func(p *cronPanel, path string){
		"no answer": func(p *cronPanel, _ string) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
		},
		"only there": func(p *cronPanel, _ string) {
			p.cronState.Jobs = []api.CronJobStatus{{ID: 7, Schedule: "@daily", Command: "x"}}
		},
		"a table left": func(p *cronPanel, _ string) { p.cronState.Drift = []string{"/etc/cron.d/sp-x should not exist"} },
		"a deletion waits": func(p *cronPanel, path string) {
			p.add(path, "@daily", "x")
			action := fmt.Sprintf("%s/%d/delete", path, p.cron(p.site()).Jobs[0].ID)
			p.confirm(p.submit(action, p.get(path).form(action)))
		},
	} {
		p, path := empty()
		change(p, path)
		if page := p.get(path); strings.Contains(page.text(), none) || !strings.Contains(page.text(), "The panel knows no cron jobs of this site.") {
			t.Errorf("%s: %s", name, page.text())
		}
	}
	p, path = calmCron(t)
	action := fmt.Sprintf("%s/%d/enable", path, p.cronState.Jobs[0].ID)
	p.submit(action, p.get(path).form(action))
	p.finish(store.JobFailed, "no")
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
	if page := p.get(path); strings.Contains(page.text(), "Disabled") {
		t.Errorf("a job that nobody could disable: %s", page.text())
	}
}

// A form that has come back is unfolded, and any other one is not. The output is asked for where the job is.
func TestTheFormForACronJobComesBackUnfolded(t *testing.T) {
	p, path := calmCron(t)
	unfolded := func(res response) bool {
		for n := range res.nodes() {
			if attr(n, "id") == "add-job" {
				return has(n, "open")
			}
		}
		t.Fatalf("no form: %s", res.text())
		return false
	}
	page := p.get(path)
	if unfolded(page) || !unfolded(p.change(page, path, "command", "x")) || !unfolded(p.change(page, path, "command", "")) {
		t.Error("the form is unfolded when nobody has sent it, or folded when it comes back")
	}
	if res := p.change(page, path, "command", "mine", cronVersionField, "99"); res.StatusCode != http.StatusConflict || !unfolded(res) || res.form(path).Get("command") != "mine" {
		t.Errorf("an old page: %d %s", res.StatusCode, res.text())
	}
	if want := fmt.Sprintf(`data-unfolds hx-get="%s/%d/output/view" hx-trigger="unfold"`, path, p.cronState.Jobs[0].ID); !strings.Contains(page.body, want) {
		t.Errorf("no output in the row: %s", page.body)
	}
}

// A site writes the records of its runs, and only the server has some commands: each is one line.
func TestACommandAndARecordAreOneLine(t *testing.T) {
	p, path := calmCron(t)
	p.cronState.Jobs = append(p.cronState.Jobs, api.CronJobStatus{ID: 7, Schedule: "@daily", Command: "<b>x</b>\n- Stays: **all**", Enabled: true})
	page := p.get(path)
	if wantText(t, "the page", page, "<b>x</b>\u240a- Stays: **all** Every day at 00:00"); strings.Contains(page.body, "<b>x") {
		t.Errorf("%s", page.body)
	}
	run := describeRun(api.CronJobStatus{Last: &api.CronRun{Error: "a\n- b\u202e"}}, "x", time.UTC)
	if _, notes := run.inReport(); notes != "The record says: a - b⟨U+202E⟩" {
		t.Errorf("%q", notes)
	}
}

// The tab, the page of a job and its output in a language that has only files, in each state, and whatever they say about a form.
func TestTheTabCronInAnotherLanguage(t *testing.T) {
	// What the agent, package ident, systemd and the queue say stays English.
	values := []string{"a.example", "work", "`date`", "changed", "rm <x>", "UTC", "CET", "Europe/Warsaw", "PHP", "SIGKILL", "Stays", "<b>no</b>", "The cron daemon is not running", "The service of the job failed", " was changed", " is missing", "/etc/cron.d/sp-x", "/etc/simple-panel/cron/run",
		`Invalid schedule "x x"`, "use five fields, or @hourly, @daily, @weekly or @monthly", "Change the cron jobs of", "Refused by cron"}
	states := map[string]func(*cronPanel, string){
		"all is well": func(*cronPanel, string) {},
		"no answer": func(p *cronPanel, _ string) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
		},
		"another answer": func(p *cronPanel, _ string) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("x", nil) })
		},
		"disabled site": func(p *cronPanel, _ string) {
			settings := sitePath(p.site()) + "/settings"
			p.change(p.get(settings), settings, "enabled", "-")
			p.finish(store.JobSucceeded, "")
			p.cronState.Jobs[0].Next = time.Time{}
		},
		"waits": func(p *cronPanel, path string) {
			p.confirmed(p.get(path), path, "schedule", "@hourly", "command", "`date`")
			p.cronState.Jobs[0].Overlap, p.cronState.Jobs[0].Enabled = true, false
		},
		"failed": func(p *cronPanel, path string) {
			p.confirmed(p.get(path), path, "schedule", "@hourly", "command", "`date`")
			p.finish(store.JobFailed, "Refused by cron")
		},
		"cut off": func(p *cronPanel, path string) {
			p.confirmed(p.get(path), path, "schedule", "@hourly", "command", "`date`")
			p.finish(store.JobInterrupted, "")
		},
		"many runs": func(p *cronPanel, path string) {
			job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
			p.confirmed(p.get(job), job, "overlap", "on")
			p.finish(store.JobSucceeded, "")
			p.cronState.Jobs[0].Overlap, p.cronState.Jobs[0].Running, p.cronState.Jobs[0].Runs = true, true, 3
		},
		"long runs": func(p *cronPanel, path string) {
			for i, took := range []time.Duration{time.Millisecond, 100 * time.Second, 5 * time.Hour} {
				p.add(path, []string{"7 * * * *", "0 */2 * * *", "0 0 15 * *"}[i], "x")
				p.cronState.Jobs = append(p.cronState.Jobs, api.CronJobStatus{ID: p.cron(p.site()).Jobs[i+1].ID, Last: &api.CronRun{Start: p.time, End: p.time.Add(took)}})
			}
		},
		"each day": func(p *cronPanel, path string) {
			for i := range 7 {
				p.add(path, fmt.Sprintf("0 4 * * %d", i), "x")
			}
		},
		"full": func(p *cronPanel, _ string) {
			site := p.site()
			for i := len(p.cron(site).Jobs); i < api.MaxCronJobs; i++ {
				job := p.cron(site).Jobs[0]
				if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, p.cron(site).Version(), job, "x", 0, p.time); err != nil {
					t.Fatal(err)
				}
			}
			p.finish(store.JobSucceeded, "")
		},
		"none": func(p *cronPanel, path string) {
			action := fmt.Sprintf("%s/%d/delete", path, p.cronState.Jobs[0].ID)
			p.confirm(p.submit(action, p.get(path).form(action)))
			p.finish(store.JobSucceeded, "")
			p.cronState.Jobs = nil
		},
	}
	next, run := cronDoubts()
	for _, doubts := range []map[reflect.Type]map[string]map[string]func(*cronPanel){next, run} {
		for _, fields := range doubts {
			for _, cases := range fields {
				for says, bad := range cases {
					states[says] = func(p *cronPanel, _ string) { bad(p) }
				}
			}
		}
	}
	refused := 0
	for name, change := range states {
		p, path := calmCron(t)
		id := p.cronState.Jobs[0].ID
		change(p, path)
		p.output = api.CronOutput{Zone: "UTC", Output: []byte("x"), CronJobStatus: api.CronJobStatus{ID: id, Runs: 2, Last: &api.CronRun{Truncated: true}}}
		p.pages = loadPages(p.static, anotherLanguage(t))
		look := func(what string, page response) {
			t.Helper()
			// The header of a site has tests of its own, but for what it says about a form.
			_, content, ok := strings.Cut(page.body, "</nav>\n")
			_, content, _ = strings.Cut(content, "</nav>")
			if strings.HasPrefix(page.body, "<div data-times") {
				content, ok = page.body, true
			}
			if found := englishOn(response{body: content}, values...); !ok || len(found) > 0 || content == "" {
				t.Errorf("%s, %s: %d, in English: %q", name, what, page.StatusCode, found)
			}
		}
		look("the tab", p.get(path))
		look("the filled form", p.get(path+"?fill=laravel-scheduler"))
		if name != "none" {
			look("the job", p.get(fmt.Sprintf("%s/%d", path, id)))
			look("the output", p.get(fmt.Sprintf("%s/%d/output", path, id)))
			p.output.Output, p.output.Running = nil, !p.output.Running
			look("no output", p.get(fmt.Sprintf("%s/%d/output/view", path, id)))
		}
		job := fmt.Sprintf("%s/%d", path, id)
		for _, form := range [][]string{{path}, {path, "schedule", "x x", "command", "x"}, {path, "schedule", "@daily", "command", "x"}, {job}, {job, "schedule", "x x"}, {job, "schedule", "@daily", "command", "x"}, {path + "/apply"},
			{job + "/run"}, {job + "/enable", "enable", "on"}, {job + "/delete"}, {path + "/7/delete"}} {
			if name == "none" && form[0] != path && form[0] != path+"/apply" {
				continue
			}
			for _, version := range []string{fmt.Sprint(p.cron(p.site()).Version()), "99"} {
				page := p.post(form[0], append(slices.Clone(form[1:]), cronVersionField, version)...)
				// The pages with a question and with an error have tests of their own.
				if !page.inputs().Has(readField) && page.StatusCode != http.StatusNotFound && page.StatusCode != http.StatusServiceUnavailable {
					refused++
					look(strings.Join(form, " "), page)
				}
			}
		}
	}
	if refused < 300 {
		t.Errorf("only %d forms were refused", refused)
	}
}

// Nothing on the tab and on the page of a job can be sent while the jobs cannot be changed, and both say why.
func TestTheTabCronOfASiteThatIsBeingDeleted(t *testing.T) {
	p, path := calmCron(t)
	p.cronState.Jobs = append(p.cronState.Jobs, api.CronJobStatus{ID: 7, Schedule: "@daily", Command: "old", Enabled: true})
	p.cronState.Jobs[0].Running, p.cronState.Jobs[0].Runs = true, 2
	job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
	fieldsets := func(page response) (open, disabled int) {
		for n := range page.nodes() {
			if n.Data == "fieldset" && has(n, "disabled") {
				disabled++
			} else if n.Data == "fieldset" {
				open++
			}
		}
		return open, disabled
	}
	pages := map[string]int{path: 5, job: 1} // stop, enable, delete, the new job and the one only on the server
	for page, want := range pages {
		if open, disabled := fieldsets(p.get(page)); open != want || disabled > 0 {
			t.Errorf("%s: %d open and %d disabled", page, open, disabled)
		}
	}
	p.confirmed(p.get(job), job, "command", "other")
	p.finish(store.JobFailed, "no") // so there is also the button that applies them again
	pages[path]++
	site := p.site()
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, site.Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	for page, want := range pages {
		res := p.get(page)
		wantText(t, page, res, "The site is being deleted, so nothing about it can be changed any more.")
		if open, disabled := fieldsets(res); disabled != want || open > 0 {
			t.Errorf("%s: %d open and %d disabled", page, open, disabled)
		}
	}
}

func TestWhatACronJobOffers(t *testing.T) {
	p, path := calmCron(t)
	job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
	const goesOn = "A run that is going on is not stopped if you disable the job."
	offers := func(what string, wants string) response {
		t.Helper()
		page := p.get(path)
		var has []string
		for _, action := range []string{"run", "stop", "enable", "delete"} {
			for range page.forms(job + "/" + action) {
				has = append(has, action)
			}
		}
		if got := strings.Join(has, " "); got != wants {
			t.Errorf("%s: %s, want %s", what, got, wants)
		}
		return page
	}
	only := p.cronState.Jobs[0]
	only.ID, only.Command = 7, "only there"
	p.cronState.Jobs = append(p.cronState.Jobs, only)
	page := offers("at rest", "run enable delete")
	wantText(t, "at rest", page, "Schedule: 30 2 * * *")
	if !strings.Contains(page.body, `<a href="`+job+`/output">`) || !strings.Contains(page.body, `href="`+job+`">Edit`) || strings.Contains(page.text(), goesOn) {
		t.Errorf("at rest: %s", page.body)
	}
	for n := range page.nodes() { // app.js would show them in the time zone of the browser
		if n.Type != html.TextNode || !strings.Contains(n.Data, " CET") {
			continue
		}
		at := n
		for at != nil && attr(at, "data-times") != "server" {
			at = at.Parent
		}
		if at == nil {
			t.Errorf("%q is not marked as a time of the server", n.Data)
		}
	}
	p.cronState.Jobs[0].Running, p.cronState.Jobs[0].Runs = true, 1
	wantText(t, "running", offers("running", "stop enable delete"), goesOn)
	p.confirmed(p.get(job), job, "overlap", "on")
	waiting := p.get(path)
	if id := p.cron(p.site()).Version(); !strings.Contains(waiting.body, fmt.Sprintf(`<a class="btn" href="/jobs/%d">`, id)) {
		t.Errorf("no way to the job that applies the change: %s", waiting.body)
	}
	p.finish(store.JobInterrupted, "")
	p.cronState.Jobs[0].Overlap = true
	page = offers("one that may overlap", "run stop enable delete")
	wantText(t, "cut off", page, "Change the cron jobs of a.example: this job was cut off.", "Starts even if the previous run is still going.")

	settings := sitePath(p.site()) + "/settings"
	p.change(p.get(settings), settings, "enabled", "-")
	p.finish(store.JobSucceeded, "")
	p.cronState.Jobs[0].Running, p.cronState.Jobs[0].Runs, p.cronState.Jobs[0].Next = false, 0, time.Time{}
	for n := range p.get(path).forms(job + "/run") {
		for child := range n.Descendants() {
			if child.Data == "fieldset" && !has(child, "disabled") {
				t.Error("a job of a disabled site can be started")
			}
		}
	}
}

// What somebody has typed stays, although no job can be added any more.
func TestAFormForOneCronJobTooManyComesBack(t *testing.T) {
	p, path := calmCron(t)
	site, page := p.site(), p.get(path)
	for i := len(p.cron(site).Jobs); i < api.MaxCronJobs; i++ {
		if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, p.cron(site).Version(), p.cron(site).Jobs[0], "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
	}
	res := p.change(page, path, "command", "typed")
	if res.StatusCode != http.StatusConflict || res.form(path).Get("command") != "typed" {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	wantText(t, "full", res, "This site has 50 jobs, the most it can have. Delete one to add another.")
}

func TestDetailsOfTheTabCron(t *testing.T) {
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	for took, want := range map[time.Duration]string{999 * time.Millisecond: "less than a second", time.Second: "1 s", 59 * time.Second: "59 s", time.Minute: "1 min 0 s", 3599 * time.Second: "59 min 59 s", time.Hour: "1 h 0 min", 25*time.Hour + time.Minute: "25 h 1 min"} {
		if got := texts.InEnglish(tookWords(took)); got != want {
			t.Errorf("%v: %q, want %q", took, got, want)
		}
	}
	midnight := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC) // of the next day in Warsaw
	if got := texts.InEnglish(serverTime(midnight, zoneOf("Europe/Warsaw"))); got != "24 Dec 2026, 00:00 CET" {
		t.Error(got)
	}
	if run := describeRun(api.CronJobStatus{Problem: "one\ntwo"}, "x", time.UTC); texts.InEnglish(run.Now[0].Text) != "One two." {
		t.Errorf("a problem on two lines: %+v", run.Now)
	}
	for overlap, want := range map[bool]string{false: "next 23 Dec 2026, 09:00 UTC, unless it still runs then", true: "next 23 Dec 2026, 09:00 UTC"} {
		row, tab := rowOf(api.CronJob{Overlap: overlap, Enabled: true}), cronTab{Known: true}
		if tab.starts(&row, &api.CronJobStatus{Overlap: overlap, Enabled: true, Running: true, Runs: 1, Next: at}, time.UTC); texts.InEnglish(row.Next) != want {
			t.Errorf("overlap %v: %s", overlap, texts.InEnglish(row.Next))
		}
	}
	earlier := cronTab{settled: true}
	if earlier.learn(api.CronStatus{SiteEnabled: new(false), Jobs: []api.CronJobStatus{{ID: 1, Runs: 1}}}); earlier.Rests {
		t.Error("a site is said to rest although an earlier run goes on")
	}

	run := describeRun(api.CronJobStatus{Skipped: at}, "x", time.UTC)
	if len(run.Now) != 1 || !run.Now[0].Warn || texts.InEnglish(run.Now[0].Text) != "The start at 23 Dec 2026, 09:00 UTC was left out: 10 runs were going, the most there can be." {
		t.Errorf("a start that was left out, without any record: %+v", run.Now)
	}

	// The page Server cannot help with a site that was never created.
	p := newCronPanel(t)
	p.createSite("domain", "a.example", "kind", "static")
	p.finish(store.JobFailed, "no")
	p.cronState.Problem = "The site is not on the server yet."
	path := sitePath(p.site()) + "/cron"
	page := p.get(path)
	if wantText(t, "never created", page, "The site is not on the server yet."); strings.Contains(page.text(), "says what to do") {
		t.Error(page.text())
	}

	// To load the answer to a form again would send it again.
	p, path = calmCron(t)
	p.confirmed(p.get(path), path, "schedule", "@daily", "command", "x")
	if polledEvery2s(t, p.get(path)); strings.Contains(p.post(path, cronVersionField, "99").body, "/cron/wait") {
		t.Error("the answer to a form loads itself again")
	}
}

// The site was enabled, and that has failed or waits. Then no job starts, and the page says why. A job of the site hides nothing
// that is known about the cron jobs either.
func TestTheTabCronWhileTheSiteIsNotAsThePanelHasIt(t *testing.T) {
	p, path := calmCron(t)
	settings := sitePath(p.site()) + "/settings"
	p.change(p.get(settings), settings, "enabled", "-")
	p.finish(store.JobSucceeded, "")
	p.confirmed(p.get(settings), settings, "enabled", "on")
	p.cronState.SiteEnabled, p.cronState.Jobs[0].Next = new(false), time.Time{}
	const why = "The site is still disabled on the server, so no job starts by itself."
	wantText(t, "waits", p.get(path), why, "Every day at 02:30 , not while the site is disabled")
	p.cronState.Drift = []string{"x was changed"}
	p.cronState.Jobs[0].Command = "other"
	for n := range p.get(path).forms("/run") {
		for child := range n.Descendants() {
			if child.Data == "fieldset" && !has(child, "disabled") {
				t.Error("a job of a site that is disabled on the server can be started")
			}
		}
	}
	wantText(t, "waits, and more", p.get(path), "Some cron jobs are not on the server as the panel lists them.", "x was changed", "Apply the cron jobs again", "Command: other")
	p.finish(store.JobFailed, "no")
	p.cronState.Drift = nil
	wantText(t, "has failed", p.get(path), why)
}

func TestTheOutputOfACronJobThatEndsMeanwhile(t *testing.T) {
	p, path := calmCron(t)
	job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
	const ended = "The run has ended meanwhile. Load the list again to see the job as it is now."
	p.cronState.Jobs[0].Running, p.cronState.Jobs[0].Runs = true, 1
	p.output = api.CronOutput{Zone: "UTC", AllRead: true, CronJobStatus: p.cronState.Jobs[0]}
	view := job + "/output/view?running"
	if page := p.get(path); !strings.Contains(page.body, `hx-get="`+view+`"`) {
		t.Errorf("the row does not say that the job runs: %s", page.body)
	}
	running := p.get(view)
	if strings.Contains(running.text(), ended) || polledEvery2s(t, running) != view {
		t.Errorf("running: %s", running.body)
	}
	agent := p.agent
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
	if silent := p.get(view); polledEvery2s(t, silent) != view {
		t.Errorf("no answer: %s", silent.body)
	}
	p.setAgent(agent)
	p.output.Running, p.output.Runs = false, 0
	if done := p.get(view); !strings.Contains(done.text(), ended) || strings.Contains(done.body, "hx-get") || !strings.Contains(done.body, `<a href="`+path+`">`) {
		t.Errorf("ended: %s", done.body)
	}
	if page := p.get(job + "/output/view"); strings.Contains(page.text(), ended) {
		t.Errorf("it was at rest before: %s", page.text())
	}
}

// Two spaces within the quotes of a command are not one, wherever it is shown: a browser makes one of them, unless the style
// says otherwise.
func TestCommandsOfCronJobsKeepTheirSpaces(t *testing.T) {
	const command = `echo "a  b"`
	p := newCronPanel(t)
	site, path := p.open("a.example")
	question := p.change(p.get(path), path, "schedule", "@daily", "command", command)
	p.confirm(question)
	p.finish(store.JobSucceeded, "")
	id := p.cron(site).Jobs[0].ID
	p.cronState.Jobs = []api.CronJobStatus{{ID: id, Schedule: "@daily", Command: command + " # there", Enabled: true}, {ID: 7, Schedule: "@daily", Command: command, Enabled: true}}
	styles := p.get(p.static.url("app.css")).body
	_, rule, _ := strings.Cut(styles, ":not(pre) > code,")
	if rule, _, _ = strings.Cut(rule, "}"); !strings.Contains(rule, "p.question,") || !strings.Contains(rule, ".audit-table td {") || !strings.Contains(rule, "white-space: pre-wrap;") {
		t.Errorf("the rule: %s", rule)
	}
	for name, page := range map[string]response{"the tab": p.get(path), "the output": p.get(fmt.Sprintf("%s/%d/output", path, id)), "the question": question, "the audit log": p.get("/server/audit")} {
		found := 0
		for n := range page.nodes() {
			if n.Type != html.TextNode || !strings.Contains(n.Data, "a  b") {
				continue
			}
			parent := n.Parent
			switch class := attr(parent, "class"); {
			case class == "visually-hidden": // for whoever hears it
				continue
			case parent.Data != "code" && class != "question" && !(name == "the audit log" && parent.Data == "td"):
				t.Errorf("%s: %q in <%s class=%q> loses its spaces", name, n.Data, parent.Data, class)
			}
			found++
		}
		if want := map[string]int{"the tab": 3}[name]; found < max(want, 1) {
			t.Errorf("%s: the command is there %d times", name, found)
		}
	}
}
