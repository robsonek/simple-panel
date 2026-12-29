package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// calmCron is a tab with one job about which nothing is to be said.
func calmCron(t *testing.T) (p *cronPanel, path string) {
	t.Helper()
	p = newCronPanel(t)
	site, path := p.open("a.example")
	p.add(path, "30 2 * * *", "work")
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	p.cronState.Jobs = p.asWanted(api.CronStatus{Jobs: []api.CronJobStatus{{ID: p.cron(site).Jobs[0].ID, Next: time.Date(2026, 12, 24, 1, 30, 0, 0, time.UTC),
		Last: &api.CronRun{Start: at, End: at.Add(5 * time.Second), Of: api.CronCommandID("work")}}}}).Jobs
	return p, path
}

// Each change of a job sends all of them, so its question names what comes along.
func TestTheQuestionsAboutCronJobsSayWhatElseTheyChange(t *testing.T) {
	const lacks, differs = "The server lacks these jobs of the list and gets them as well: other.", "The server has these jobs in another way and gets them as they are in the list: other."
	const stops, drift = "Runs of these jobs that are going on are stopped: other.", "This is put right, and what somebody has changed there by hand is lost: /etc/cron.d/sp-x was changed."
	const stillOn = "The site is disabled in the panel, but not on the server, which still runs its jobs."
	const stillOff = "The site is still disabled on the server, so none of its jobs runs before it is enabled there as well."
	const goesOn, disabled = "A run that is going on is not stopped.", "The site is disabled, so none of its jobs runs before the site is enabled again."
	for name, tt := range map[string]struct {
		change      func(p *cronPanel) // the second job is another one
		wants, nots []string
	}{
		"as usual":     {func(*cronPanel) {}, nil, []string{lacks, differs, stops, drift, disabled, stillOn, stillOff}},
		"one lacks":    {func(p *cronPanel) { p.cronState.Jobs = p.cronState.Jobs[:1] }, []string{lacks}, []string{differs}},
		"one differs":  {func(p *cronPanel) { p.cronState.Jobs[1].Schedule = "@hourly" }, []string{differs}, []string{lacks, stops}},
		"one overlaps": {func(p *cronPanel) { p.cronState.Jobs[1].Overlap = true }, []string{differs, stops}, nil},
		"a file":       {func(p *cronPanel) { p.cronState.Drift = []string{"/etc/cron.d/sp-x was changed"} }, []string{drift}, nil},
		"no answer": {func(p *cronPanel) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
		}, []string{"So it is not known which cron jobs the server has now."}, nil},
		"a disabled site": {func(p *cronPanel) {
			settings := sitePath(p.site()) + "/settings"
			p.change(p.get(settings), settings, "enabled", "-")
			p.finish(store.JobSucceeded, "")
		}, []string{disabled}, []string{stillOn, stillOff}},
		"a disabled site that the server runs": {func(p *cronPanel) {
			settings := sitePath(p.site()) + "/settings"
			p.change(p.get(settings), settings, "enabled", "-")
			p.finish(store.JobFailed, "no")
			p.cronState.SiteEnabled = new(true)
		}, []string{stillOn}, []string{disabled}},
		"a site that is only off there": {func(p *cronPanel) { p.cronState.SiteEnabled = new(false) }, []string{stillOff}, []string{disabled}},
	} {
		p, path := calmCron(t)
		p.add(path, "@daily", "other")
		p.cronState.Jobs = p.asWanted(api.CronStatus{Jobs: []api.CronJobStatus{{ID: p.cronState.Jobs[0].ID}, {ID: p.cron(p.site()).Jobs[1].ID}}}).Jobs
		tt.change(p)
		job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
		version := fmt.Sprint(p.cron(p.site()).Version())
		questions := map[string]response{
			"add":    p.post(path, cronVersionField, version, "schedule", "@daily", "command", "new"),
			"change": p.change(p.get(job), job, "command", "changed"),
			"enable": p.post(job+"/enable", cronVersionField, version, "enable", "on"),
			"delete": p.post(job+"/delete", cronVersionField, version),
		}
		for what, question := range questions {
			if !question.isQuestion() || !question.inputs().Has(codeField) {
				t.Fatalf("%s, %s: no question: %d %s", name, what, question.StatusCode, question.text())
			}
			wantText(t, name+", "+what, question, tt.wants...)
			for _, not := range tt.nots {
				if strings.Contains(question.text(), not) {
					t.Errorf("%s, %s: %q in %s", name, what, not, question.text())
				}
			}
		}
		runs := goesOn
		if name == "no answer" {
			runs = "It is not known whether runs of the job that are going on are stopped."
		}
		wantText(t, name, questions["change"], runs)
		wantText(t, name, questions["enable"], runs)
		again := p.post(path+"/apply", cronVersionField, version)
		wantText(t, name+", apply", again, append(tt.wants, "This brings the server to the cron jobs of this list again. Jobs that only the server has stay.")...)
		if strings.Contains(again.text(), "the server has all of them already") != (len(tt.wants) == 0 || strings.Contains(name, "site")) {
			t.Errorf("%s, apply: %s", name, again.text())
		}
		if res := p.agree(again); res.StatusCode != http.StatusSeeOther {
			t.Errorf("%s, apply: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// The question asks the server also while another job waits or runs, whatever that one is about, and names it.
func TestTheQuestionsAboutCronJobsWhileAnotherJobWaits(t *testing.T) {
	facts := []string{"Runs of the job that are going on are stopped.", "The server lacks these jobs of the list and gets them as well: other.", "This is put right, and what somebody has changed there by hand is lost: x was changed."}
	for says, wait := range map[string]func(p *cronPanel, path string){
		"This job of the site has not ended yet, and can change what is said here: Change a.example.": func(p *cronPanel, _ string) {
			settings := sitePath(p.site()) + "/settings"
			if res := p.confirmed(p.get(settings), settings, "public_dir", "web"); res.StatusCode != http.StatusSeeOther {
				t.Fatal(res.StatusCode, res.text())
			}
		},
		"An earlier change of the cron jobs is not on the server yet.": func(p *cronPanel, path string) {
			p.confirmed(p.get(path), path, "schedule", "@hourly", "command", "third")
			facts[1] = "The server lacks these jobs of the list and gets them as well: other and third."
		},
	} {
		facts[1] = "The server lacks these jobs of the list and gets them as well: other."
		p, path := calmCron(t)
		p.add(path, "@daily", "other") // and the server has not got it
		p.cronState.Jobs = p.asWanted(p.cronState).Jobs
		p.cronState.Jobs[0].Overlap, p.cronState.Drift = true, []string{"x was changed"}
		job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
		wantText(t, "nothing waits", p.change(p.get(job), job, "command", "changed"), facts...)
		wait(p, path)
		wantText(t, "a job waits", p.change(p.get(job), job, "command", "changed"), append(facts, says)...)
		again := p.post(path+"/apply", cronVersionField, fmt.Sprint(p.cron(p.site()).Version()))
		if wantText(t, "apply", again, says); strings.Contains(again.text(), "all of them already") {
			t.Error(again.text())
		}
	}
}

// Fifty of the longest commands are more than anybody reads, and more than a form sends.
func TestAQuestionHasOnlyTheStartOfOtherCommands(t *testing.T) {
	p, path := calmCron(t)
	p.add(path, "@daily", strings.Repeat("y", 4096))
	question := p.change(p.get(path), path, "schedule", "@daily", "command", "new")
	wantText(t, "the question", question, "gets them as well: "+strings.Repeat("y", 200)+"….")
}

// What happens to the runs of a job depends on how the server has it, and not on the list.
func TestTheQuestionSaysWhichRunsStop(t *testing.T) {
	p, path := calmCron(t)
	job := fmt.Sprintf("%s/%d", path, p.cronState.Jobs[0].ID)
	ask := func(overlap string) string {
		return p.change(p.get(job), job, "command", "changed", "overlap", overlap).text()
	}
	const stops, goesOn = "Runs of the job that are going on are stopped.", "A run that is going on is not stopped."
	for _, there := range []bool{false, true} {
		p.cronState.Jobs[0].Overlap = there
		for _, wanted := range []string{"-", "on"} {
			question := ask(wanted)
			if want := there != (wanted == "on"); strings.Contains(question, stops) != want || strings.Contains(question, goesOn) == want || strings.Contains(question, "in another way") {
				t.Errorf("the server has %v, wanted %s: %s", there, wanted, question)
			}
		}
	}
	// While another change waits, that one stops them or this one, unless all three are the same.
	p.cronState.Jobs[0].Overlap = false
	if res := p.confirmed(p.get(job), job, "overlap", "on"); res.StatusCode != http.StatusSeeOther {
		t.Fatal(res.StatusCode, res.text())
	}
	for _, there := range []bool{false, true} {
		p.cronState.Jobs[0].Overlap = there
		for _, wanted := range []string{"-", "on"} {
			question := ask(wanted)
			if want := !there || wanted == "-"; strings.Contains(question, stops) != want || strings.Contains(question, goesOn) == want {
				t.Errorf("a change to overlap waits, the server has %v, wanted %s: %s", there, wanted, question)
			}
		}
	}
	p.finish(store.JobSucceeded, "")
	p.confirmed(p.get(job), job, "overlap", "-")
	p.finish(store.JobSucceeded, "")

	p.cronState.Jobs = nil // then only the list can say it
	if !strings.Contains(ask("on"), stops) || !strings.Contains(ask("-"), goesOn) {
		t.Errorf("%s, %s", ask("on"), ask("-"))
	}
}

// A command that only the server has can be anything, and in a question each line is a paragraph.
func TestACommandIsOneLineInAQuestion(t *testing.T) {
	p, path := calmCron(t)
	p.cronState.Jobs = append(p.cronState.Jobs, api.CronJobStatus{ID: 7, Schedule: "@daily", Command: "<b>x</b>\n- Stays: **all**", Enabled: true})
	question := p.submit(path+"/7/delete", p.get(path).form(path+"/7/delete"))
	wantText(t, "the question", question, "Command: <b>x</b>\u240a- Stays: **all** Schedule: @daily (Every day at 00:00).")
	if strings.Contains(question.body, "<b>x") || strings.Contains(question.body, "<li>") {
		t.Errorf("%s", question.body)
	}
}

// A deletion that has failed comes along with every change, so no question may say that all other jobs stay.
func TestTheQuestionsNameTheCronJobsThatWereToBeDeleted(t *testing.T) {
	p, path := calmCron(t)
	p.add(path, "@daily", "leaving")
	jobs := p.cron(p.site()).Jobs
	p.cronState.Jobs = p.asWanted(api.CronStatus{Jobs: []api.CronJobStatus{{ID: jobs[0].ID}, {ID: jobs[1].ID}, {ID: 7, Schedule: "@daily", Command: "found", Enabled: true}}}).Jobs
	leaving := fmt.Sprintf("%s/%d/delete", path, jobs[1].ID)
	p.confirm(p.submit(leaving, p.get(path).form(leaving)))
	const goes, stay = "They are deleted now, and their runs are stopped: leaving.", "Jobs that only the server has stay."
	job := fmt.Sprintf("%s/%d", path, jobs[0].ID)
	ask := func() map[string]response {
		version := fmt.Sprint(p.cron(p.site()).Version())
		return map[string]response{
			"apply":          p.post(path+"/apply", cronVersionField, version),
			"add":            p.post(path, cronVersionField, version, "schedule", "@daily", "command", "new"),
			"change":         p.change(p.get(job), job, "command", "changed"),
			"enable":         p.post(job+"/enable", cronVersionField, version, "enable", "on"),
			"delete another": p.post(path+"/7/delete", cronVersionField, version),
		}
	}
	for _, state := range []string{"waits", "has failed"} {
		if state == "has failed" {
			p.finish(store.JobFailed, "no")
		}
		for what, question := range ask() {
			if wantText(t, state+", "+what, question, goes); strings.Contains(question.text(), " list again. "+stay) || strings.Contains(question.text(), "found") != (what == "delete another") {
				t.Errorf("%s, %s: %s", state, what, question.text())
			}
		}
		wantText(t, state, ask()["apply"], "Other jobs that only the server has stay, except for those that were to be deleted before.")
	}
	// The same one again: it is what the question is about.
	if again := p.post(leaving, cronVersionField, fmt.Sprint(p.cron(p.site()).Version())); !again.isQuestion() || strings.Contains(again.text(), "were to be deleted before") {
		t.Errorf("%d %s", again.StatusCode, again.text())
	}
	// The server has done it after all, so nothing else goes.
	there := p.cronState.Jobs
	p.cronState.Jobs = []api.CronJobStatus{there[0], there[2]}
	if again := ask()["apply"]; !strings.Contains(again.text(), stay) || strings.Contains(again.text(), "to be deleted before") {
		t.Error(again.text())
	}
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("no") })
	for what, question := range ask() {
		if what != "delete another" { // which needs an answer
			wantText(t, "no answer, "+what, question, "Jobs that were to be deleted before are deleted now if the server still has them, and their runs are stopped.")
		}
	}
}
