package web

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// cronPanel is a sitesPanel whose agent knows about cron jobs.
type cronPanel struct {
	*panel
	cronState api.CronStatus
	output    api.CronOutput
}

func newCronPanel(t *testing.T) *cronPanel {
	t.Helper()
	p := &cronPanel{panel: sitesPanel(t), cronState: api.CronStatus{Zone: "Europe/Warsaw"}}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpCronStatus:
			return p.asWanted(p.cronState), nil
		case api.OpCronOutput:
			return p.output, nil
		}
		return nil, nil
	})
	return p
}

// asWanted gives each job in an answer that has only its number what the panel has about it, and says about the site what the panel wants: the server has done what it was told.
func (p *cronPanel) asWanted(state api.CronStatus) api.CronStatus {
	sites, err := p.Store.Sites(context.Background())
	if err != nil {
		p.t.Error(err)
	}
	state.Jobs = slices.Clone(state.Jobs)
	if state.SiteEnabled == nil && len(sites) > 0 {
		state.SiteEnabled = &sites[0].Spec.Enabled
	}
	for _, site := range sites {
		list, err := p.Store.CronJobs(context.Background(), site.ID)
		if err != nil {
			p.t.Error(err)
		}
		for _, job := range list.Jobs {
			for i, there := range state.Jobs {
				if there.ID == job.ID && there.Schedule == "" {
					state.Jobs[i].Schedule, state.Jobs[i].Command, state.Jobs[i].Enabled, state.Jobs[i].Overlap = job.Schedule.String(), job.Command, job.Enabled, job.Overlap
					state.Jobs[i].Looked = true
				}
			}
		}
	}
	return state
}

func (p *cronPanel) onServer(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func (p *cronPanel) cron(site store.Site) store.CronList {
	p.t.Helper()
	list, err := p.Store.CronJobs(p.t.Context(), site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

// open returns a site and the path of its Cron tab.
func (p *cronPanel) open(name string, fields ...string) (store.Site, string) {
	p.t.Helper()
	site := p.activeSite(name, fields...)
	return site, sitePath(site) + "/cron"
}

// add sends the form for a new job and ends the job that applies it.
func (p *cronPanel) add(path, schedule, command string) {
	p.t.Helper()
	res := p.confirmed(p.get(path), path, "schedule", schedule, "command", command)
	if res.StatusCode != 303 {
		p.t.Fatalf("add: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
}

func (p *cronPanel) lastJob() (store.Job, string) {
	p.t.Helper()
	jobs, err := p.Store.RecentJobs(p.t.Context(), 1)
	if err != nil || len(jobs) != 1 {
		p.t.Fatal(jobs, err)
	}
	return jobs[0], string(jobs[0].Payload)
}

func TestCronTabOfEveryKindOfSite(t *testing.T) {
	for _, fields := range [][]string{
		{"kind", "static"},
		{"kind", "php"},
		{"kind", "laravel"},
		{"kind", "wordpress"},
		{"kind", "proxy", "proxy", "http://127.0.0.1:3000"},
	} {
		p := newCronPanel(t)
		site, path := p.open("a.example", fields...)
		page := p.get(path)
		if page.StatusCode != 200 {
			t.Fatalf("%v: %d", fields, page.StatusCode)
		}
		if overview := p.get(sitePath(site)); !strings.Contains(overview.body, `href="`+path+`"`) {
			t.Errorf("%v: no tab", fields)
		}
		wantText(t, "empty", page, "This site has no cron jobs", "Europe/Warsaw", "All administrators can read it, so secrets belong in files of the site")
		for kind, hint := range map[string]string{"laravel": "Fill the form for the Laravel scheduler Add a cron job", "wordpress": "Fill the form for the WordPress cron Add a cron job"} {
			if strings.Contains(page.text(), hint) != (fields[1] == kind) {
				t.Errorf("%v: the preset for %s: %v", fields, kind, page.text())
			}
		}
	}
}

// Presets are links to the form that everybody has. They change nothing and store nothing.
func TestAPresetOnlyFillsTheForm(t *testing.T) {
	for _, tt := range []struct {
		kind, fill, name string
		about            string
		schedule         string
		command          string
		overlap          bool
	}{
		{"laravel", "laravel-scheduler", "Laravel scheduler", "A task that must not run twice at the same time says so in the project, with withoutOverlapping() .", "* * * * *", "php current/artisan schedule:run", true},
		{"wordpress", "wordpress-cron", "WordPress cron", "define('DISABLE_WP_CRON', true); into wp-config.php , above the comment that says to stop editing.", "*/5 * * * *", "php public/wp-cron.php", false},
	} {
		p := newCronPanel(t)
		site, path := p.open("a.example", "kind", tt.kind)
		if form := p.get(path).form(path); form.Get("command") != "" || form.Has("overlap") {
			t.Errorf("%s: without the link the form has %v", tt.kind, form)
		}
		link := path + "?fill=" + tt.fill
		if page := p.get(path); !strings.Contains(page.body, `href="`+link+`#add-job"`) || !strings.Contains(page.body, `id="add-job"`) {
			t.Errorf("%s: no link to the preset", tt.kind)
		}
		jobs, audit := p.jobs(), len(p.audited())
		page := p.get(link)
		wantText(t, tt.kind, page, "The form is filled for the "+tt.name+". Nothing is added before you confirm it.", tt.about)
		form := page.form(path)
		if form.Get("preset") != tt.schedule || form.Get("schedule") != "" || form.Get("command") != tt.command || form.Has("overlap") != tt.overlap || !form.Has("enabled") {
			t.Errorf("%s: the form has %v", tt.kind, form)
		}
		if len(p.cron(site).Jobs) != 0 || p.jobs() != jobs || len(p.audited()) != audit {
			t.Errorf("%s: the link has changed something", tt.kind)
		}
		// What is sent is an ordinary form: it can be changed, and needs a code.
		res := p.change(page, path, "command", tt.command+" --verbose")
		if !res.isQuestion() || len(p.cron(site).Jobs) != 0 {
			t.Fatalf("%s: added without a code: %d", tt.kind, res.StatusCode)
		}
		wantText(t, "the question", res, "Command: "+tt.command+" --verbose")
		if strings.Contains(res.text(), "It is started even if the previous run is still going.") != tt.overlap {
			t.Errorf("%s: the question: %s", tt.kind, res.text())
		}
		if res = p.confirm(res); res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", tt.kind, res.StatusCode, res.text())
		}
		if got := p.cron(site).Jobs; len(got) != 1 || got[0].Command != tt.command+" --verbose" || got[0].Schedule.String() != tt.schedule || got[0].Overlap != tt.overlap || !got[0].Enabled {
			t.Errorf("%s: the job is %+v", tt.kind, got)
		}
		// Once the job is there, nobody needs the link.
		if page := p.get(path); !strings.Contains(page.body, link) {
			t.Errorf("%s: no link, although the job is another one", tt.kind)
		}
		p.finish(store.JobSucceeded, "")
		p.add(path, tt.schedule, tt.command)
		if page := p.get(path); strings.Contains(page.body, link) {
			t.Errorf("%s: a link for a job that is there", tt.kind)
		}
		// Somebody else's preset, and one that nobody has.
		for _, fill := range []string{"laravel-scheduler", "wordpress-cron", "x", ""} {
			if fill == tt.fill {
				continue
			}
			if form := p.get(path + "?fill=" + fill + "&command=evil").form(path); form.Get("command") != "" {
				t.Errorf("%s: ?fill=%s fills %v", tt.kind, fill, form)
			}
		}
	}
}

func TestPresetDirectories(t *testing.T) {
	for _, tt := range []struct{ kind, dir, want string }{
		{"laravel", "current/public", "php current/artisan schedule:run"},
		{"laravel", "public", "php artisan schedule:run"},
		{"laravel", "a/b/public", "php a/b/artisan schedule:run"},
		{"laravel", "", "php artisan schedule:run"},
		{"wordpress", "public", "php public/wp-cron.php"},
		{"wordpress", "current/web", "php current/web/wp-cron.php"},
		{"wordpress", "", "php wp-cron.php"},
	} {
		public, err := ident.ParsePublicDir(tt.dir)
		if err != nil {
			t.Fatal(err)
		}
		site := store.Site{Spec: api.SiteSpec{PublicDir: public, PHP: &api.PHPSpec{Preset: tt.kind}}}
		presets := cronJobPresetsOf(site)
		if len(presets) != 1 {
			t.Fatalf("%s: %d presets", tt.kind, len(presets))
		}
		form := presets[0].form(site)
		if form.Command != tt.want {
			t.Errorf("%s in %q: %q, want %q", tt.kind, tt.dir, form.Command, tt.want)
		}
		if job := new(api.CronJob); !form.fill(job) || scheduleWords(job.Schedule) == nil {
			t.Errorf("%s: the form is not complete: %v", tt.kind, form.Errors)
		}
	}
	if got := cronJobPresetsOf(store.Site{Spec: api.SiteSpec{PHP: &api.PHPSpec{Preset: api.PresetGeneral}}}); len(got) != 0 {
		t.Errorf("a site without a preset has %v", got)
	}
}

func TestAJobThatMayOverlap(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	page := p.get(path)
	wantText(t, "the form", page, "Start it even if the previous run is still going", "At most 10 runs at the same time.")
	if strings.Contains(page.text(), "If you change this") {
		t.Error("the form for a new job warns about its runs")
	}
	if res := p.confirmed(page, path, "schedule", "* * * * *", "command", "work", "overlap", "on"); res.StatusCode != 303 {
		t.Fatalf("add: %d %s", res.StatusCode, res.text())
	}
	if _, payload := p.lastJob(); !strings.Contains(payload, `"Enabled":true,"Overlap":true}`) {
		t.Errorf("request %s", payload)
	}
	p.finish(store.JobSucceeded, "")
	job := p.cron(site).Jobs[0]
	jobPath := fmt.Sprintf("%s/%d", path, job.ID)

	// Disabling keeps it.
	if res := p.submit(jobPath+"/enable", p.get(path).form(jobPath+"/enable")); res.StatusCode != 303 || !p.cron(site).Jobs[0].Overlap {
		t.Errorf("disabled: %d %+v", res.StatusCode, p.cron(site).Jobs[0])
	}
	p.finish(store.JobSucceeded, "")

	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	shows := func(what string, state api.CronJobStatus, want, not []string) {
		t.Helper()
		state.ID = job.ID
		p.onServer(func() { p.cronState.Jobs = []api.CronJobStatus{state} })
		page := p.get(path)
		wantText(t, what, page, append(want, "Starts even if the previous run is still going.")...)
		for _, not := range not {
			if strings.Contains(page.text(), not) {
				t.Errorf("%s: the page says %q", what, not)
			}
		}
	}
	ended := &api.CronRun{Start: at, End: at.Add(time.Second)}
	shows("three runs", api.CronJobStatus{Running: true, Runs: 3, Last: &api.CronRun{Start: at}}, []string{"Running since 23 Dec 2026, 10:00 CET", "3 runs are going at the same time.", "Stop all"}, []string{"left out"})
	shows("one run", api.CronJobStatus{Running: true, Runs: 1, Last: &api.CronRun{Start: at}}, []string{"Running since"}, []string{"An earlier run is", "runs are going", "Stop all", "left out"})
	shows("the last one has ended", api.CronJobStatus{Runs: 1, Last: ended}, []string{"Succeeded", "An earlier run is still going.", "Stop all"}, nil)
	shows("none", api.CronJobStatus{Last: ended}, []string{"Succeeded"}, []string{"An earlier run is", "runs are going", "Stop all", "left out"})
	shows("a skipped start", api.CronJobStatus{Running: true, Runs: 10, Last: &api.CronRun{Start: at}, Skipped: at.Add(time.Minute)}, []string{"10 runs", "Warning: The start at 23 Dec 2026, 10:01 CET was left out: 10 runs were going, the most there can be."}, nil)
	shows("a start since then", api.CronJobStatus{Last: ended, Skipped: at.Add(-time.Minute)}, []string{"Succeeded"}, []string{"left out"})

	for runs, want := range map[int]string{1: "An earlier run is still going. This is the output of the run that was started last.", 3: "3 runs are going at the same time. This is the output", 0: ""} {
		p.onServer(func() {
			p.output = api.CronOutput{Zone: "UTC", AllRead: true, CronJobStatus: api.CronJobStatus{ID: job.ID, Runs: runs, Last: ended}}
		})
		if page := p.get(jobPath + "/output"); strings.Contains(page.text(), "This is the output of the run") != (runs > 0) || !strings.Contains(page.text(), want) {
			t.Errorf("the output with %d runs: %s", runs, page.text())
		}
	}

	// The form says what a change does to the runs, and so does the question.
	edit := p.get(jobPath)
	wantText(t, "edit", edit, "If you change this, runs that are going on are stopped.")
	if !edit.form(jobPath).Has("overlap") {
		t.Error("the form has lost it")
	}
	if res := p.change(edit, jobPath, "command", "other"); strings.Contains(res.text(), "are going on are stopped") {
		t.Errorf("another change: %s", res.text())
	}
	res := p.change(edit, jobPath, "overlap", "-")
	wantText(t, "the question", res, "Runs of the job that are going on are stopped.")
	if res = p.confirm(res); res.StatusCode != 303 || p.cron(site).Jobs[0].Overlap {
		t.Errorf("switched off: %d %+v", res.StatusCode, p.cron(site).Jobs[0])
	}
}

func TestAddACronJob(t *testing.T) {
	p := newCronPanel(t)
	_, path := p.open("a.example")
	page := p.get(path)
	form := page.form(path)
	if form.Get("schedule") != "" || form.Get("preset") != "" || !form.Has("enabled") || form.Get("cron_version") != "0" {
		t.Errorf("the empty form: %v", form)
	}
	jobs := p.jobs()

	long := strings.Repeat("x", 4097)
	for _, tt := range []struct{ name, preset, schedule, command, field, want string }{
		{"no schedule", "", " ", "true", "schedule", "Choose"},
		{"bad schedule", "", "61 * * * *", "true", "schedule", "not a valid"},
		{"no command", "@daily", "", "  ", "command", "Enter a command"},
		{"two lines", "@daily", "", "true\nrm -rf /", "command", "one line"},
		{"too long", "@daily", "", long, "command", "4,096"},
	} {
		res := p.change(page, path, "preset", tt.preset, "schedule", tt.schedule, "command", tt.command)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt(tt.field), tt.want) {
			t.Errorf("%s: %d, error %q", tt.name, res.StatusCode, res.errorAt(tt.field))
		}
		if got := res.form(path); tt.name == "bad schedule" && (got.Get("schedule") != "61 * * * *" || got.Get("command") != "true") {
			t.Errorf("%s: the form lost %v", tt.name, got)
		}
	}
	if p.jobs() != jobs {
		t.Fatal("a refused form made a job")
	}

	command := `date +%Y >> "a b"; echo '$(id)' <out>`
	res := p.change(page, path, "preset", "*/5 * * * *", "schedule", "1 2 3 4 5", "command", "  "+command+" ")
	wantText(t, "the question", res, "adds a cron job to a.example", "as the user sp_a_example", "Command: "+command, "Schedule: */5 * * * * (Every 5 minutes)")
	if p.jobs() != jobs {
		t.Fatal("a job without a code")
	}
	res = p.confirm(res)
	job, payload := p.lastJob()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpCronApply {
		t.Fatalf("%d %q, job %+v", res.StatusCode, res.Header.Get("Location"), job)
	}
	var req api.CronApply
	if err := json.Unmarshal([]byte(payload), &req); err != nil || len(req.Jobs) != 1 {
		t.Fatal(payload, err)
	}
	stored := req.Jobs[0]
	if stored.Command != command || stored.Schedule.String() != "*/5 * * * *" || !stored.Enabled || req.Site != domain("a.example") {
		t.Errorf("request %+v", req)
	}
	p.wantAudit(fmt.Sprintf("admin | cron.apply | a.example job %d added: %s | %s | queued as job %d", stored.ID, command, clientIP, job.ID))

	// While it waits, and after it has failed.
	wantText(t, "waiting", p.get(path), "The last change of the cron jobs is not on the server yet.", "Every 5 minutes", command)
	p.finish(store.JobFailed, "cron is not installed")
	failed := p.get(path)
	wantText(t, "failed", failed, "failed", "cron is not installed")
	question := p.submit(path+"/apply", failed.form(path+"/apply"))
	wantText(t, "apply again", question, "This puts the cron jobs of this list on the server again. Jobs that only the server has stay. The server lacks these jobs of the list and gets them as well: "+command+".")
	if res := p.agree(question); res.StatusCode != 303 {
		t.Fatalf("apply again: %d %s", res.StatusCode, res.text())
	}
	if job, again := p.lastJob(); job.Op != api.OpCronApply || again != payload {
		t.Errorf("apply again: %+v %s", job, again)
	}
}

func TestTheAuditLogHasTheStartOfACommand(t *testing.T) {
	p := newCronPanel(t)
	_, path := p.open("a.example")
	p.add(path, "@daily", strings.Repeat("ż", 300))
	lines := p.audited()
	want := "added: " + strings.Repeat("ż", 200) + "… |"
	if last := lines[len(lines)-1]; !strings.Contains(last, want) {
		t.Errorf("audit %q", last)
	}
}

func TestCronListShowsTheLastAndNextRun(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	for _, command := range []string{"one", "two", "three", "four", "five", "six"} {
		p.add(path, "30 2 * * *", command)
	}
	jobs := p.cron(site).Jobs
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	ran := func(change func(*api.CronRun)) *api.CronRun {
		run := &api.CronRun{Start: at, End: at.Add(65 * time.Second)}
		change(run)
		return run
	}
	p.onServer(func() {
		p.cronState.Jobs = []api.CronJobStatus{
			{ID: jobs[0].ID, Last: ran(func(r *api.CronRun) { r.Of = api.CronCommandID("one") }), Next: time.Date(2026, 12, 24, 2, 30, 0, 0, time.FixedZone("", 3600))},
			{ID: jobs[1].ID, Last: ran(func(r *api.CronRun) { r.ExitCode, r.Of = 127, api.CronCommandID("before") })},
			{ID: jobs[2].ID, Last: ran(func(r *api.CronRun) { r.Signal = 9 })},
			{ID: jobs[3].ID, Running: true, Last: ran(func(r *api.CronRun) { r.End = time.Time{} })},
			{ID: jobs[4].ID, Last: ran(func(r *api.CronRun) { r.End = time.Time{} })},
			{ID: jobs[5].ID, Problem: "systemd could not run the job (oom-kill)."},
		}
	})
	wantText(t, "list", p.get(path),
		"one Every day at 02:30 , next 24 Dec 2026, 02:30 CET Succeeded 23 Dec 2026, 10:00 CET, took 1 min 5 s Run now",
		"two Every day at 02:30 , next time not known Failed with exit code 127 (command not found) 23 Dec 2026, 10:00 CET, took 1 min 5 s That was the command from before the last change.",
		"Killed by SIGKILL 23 Dec 2026, 10:00 CET, took 1 min 5 s It took too much memory, or somebody has stopped it.", "Running since 23 Dec 2026, 10:00 CET Stop",
		"Ended without a result 23 Dec 2026, 10:00 CET The server may have restarted, or somebody has stopped the job.", "No run recorded Warning: Systemd could not run", "Systemd could not run the job (oom-kill).")

	// The daemon is down.
	p.onServer(func() { p.cronState.Problem = "The cron daemon is not running, so no job starts by itself." })
	wantText(t, "daemon", p.get(path), "cron daemon is not running")

	// A job that the server lacks.
	p.onServer(func() { p.cronState = api.CronStatus{Zone: "UTC"} })
	page := p.get(path)
	wantText(t, "missing", page, "not on the server")
	page.form(path + "/apply")

	// Without the agent the list stays.
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("x", nil) })
	wantText(t, "no agent", p.get(path), "three", "could not check")
}

func TestEditDisableRunAndDeleteACronJob(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	p.add(path, "@daily", "backup")
	job := p.cron(site).Jobs[0]
	jobPath := fmt.Sprintf("%s/%d", path, job.ID)

	edit := p.get(jobPath)
	form := edit.form(jobPath)
	if form.Get("schedule") != "@daily" || form.Get("command") != "backup" || !form.Has("enabled") || form.Get("preset") != "" {
		t.Errorf("edit form %v", form)
	}
	res := p.change(edit, jobPath, "command", "backup --all", "schedule", "0 3 * * *")
	wantText(t, "the question", res, "From then on: Command: backup --all Schedule: 0 3 * * * (Every day at 03:00). Until now: Command: backup Schedule: @daily")
	if got := p.cron(site).Jobs[0]; got.Command != "backup" {
		t.Fatalf("changed without a code: %+v", got)
	}
	question := res
	res = p.confirm(res)
	if res.StatusCode != 303 {
		t.Fatalf("edit: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	if got := p.cron(site).Jobs[0]; got.Command != "backup --all" || got.Schedule.String() != "0 3 * * *" || !got.Enabled {
		t.Errorf("edited %+v", got)
	}
	// The form from before.
	if res := p.change(edit, jobPath, "command", "old"); res.StatusCode != 409 {
		t.Errorf("an old form: %d", res.StatusCode)
	}
	if res := p.confirm(question); res.StatusCode != 409 || p.cron(site).Jobs[0].Command != "backup --all" {
		t.Errorf("an old question: %d", res.StatusCode)
	}

	page := p.get(path)
	if res = p.submit(jobPath+"/enable", page.form(jobPath+"/enable")); res.StatusCode != 303 {
		t.Fatalf("disable: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	if p.cron(site).Jobs[0].Enabled {
		t.Error("still enabled")
	}
	p.wantAudit(fmt.Sprintf("admin | cron.apply | a.example job %d disabled: backup --all | %s | queued as job %d", job.ID, clientIP, p.cron(site).Version()))
	page = p.get(path)
	wantText(t, "disabled", page, "Disabled", "Enable")

	if res = p.submit(jobPath+"/run", page.form(jobPath+"/run")); !res.isQuestion() {
		t.Fatalf("run without a code: %d %s", res.StatusCode, res.text())
	}
	wantText(t, "the question", res, "starts a cron job of a.example once now", "Command: backup --all")
	if res = p.confirm(res); res.StatusCode != 303 {
		t.Fatalf("run: %d %s", res.StatusCode, res.text())
	}
	queued, payload := p.lastJob()
	if queued.Op != api.OpCronRun || payload != fmt.Sprintf(`{"Site":"a.example","ID":%d,"Command":"backup --all"}`, job.ID) {
		t.Errorf("run job %+v %s", queued, payload)
	}
	p.wantAudit(fmt.Sprintf("admin | cron.run | a.example job %d: backup --all | %s | queued as job %d", job.ID, clientIP, queued.ID))
	p.finish(store.JobSucceeded, "")
	if done := p.get(fmt.Sprintf("/jobs/%d", queued.ID)); !strings.Contains(done.body, `href="`+jobPath+`/output"`) {
		t.Error("the job page does not lead to the output")
	}

	// To enable it needs a code, unlike the opposite.
	res = p.submit(jobPath+"/enable", p.get(path).form(jobPath+"/enable"))
	wantText(t, "the question", res, "enables a cron job of a.example", "backup --all")
	if !res.isQuestion() || p.cron(site).Jobs[0].Enabled {
		t.Fatalf("enabled without a code: %d", res.StatusCode)
	}
	if res = p.confirm(res); res.StatusCode != 303 || !p.cron(site).Jobs[0].Enabled {
		t.Fatalf("enable: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")

	// A deletion needs a code.
	res = p.submit(jobPath+"/delete", p.get(path).form(jobPath+"/delete"))
	if res.StatusCode != 200 || !strings.Contains(res.text(), "backup --all") || len(p.cron(site).Jobs) != 1 {
		t.Fatalf("without a code: %d %s", res.StatusCode, res.text())
	}
	confirmed := res.form(jobPath + "/delete")
	confirmed.Set(codeField, p.code())
	if res = p.submit(jobPath+"/delete", confirmed); res.StatusCode != 303 || len(p.cron(site).Jobs) != 0 {
		t.Fatalf("delete: %d %s", res.StatusCode, res.text())
	}
	if res = p.get(jobPath); res.StatusCode != 404 {
		t.Errorf("a deleted job: %d", res.StatusCode)
	}
}

func TestCronJobsOfAnotherSiteAreNotReachable(t *testing.T) {
	p := newCronPanel(t)
	a, pathA := p.open("a.example")
	b, pathB := p.open("b.example")
	p.add(pathA, "@daily", "secret-of-a")
	id := p.cron(a).Jobs[0].ID
	for _, path := range []string{fmt.Sprintf("%s/%d", pathB, id), fmt.Sprintf("%s/%d/output", pathB, id), pathB + "/x", pathB + "/999"} {
		if res := p.get(path); res.StatusCode != 404 || strings.Contains(res.body, "secret-of-a") {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	for _, action := range []string{"", "/run", "/enable", "/delete"} {
		res := p.post(fmt.Sprintf("%s/%d%s", pathB, id, action), "cron_version", "0", "command", "x", "schedule", "@daily")
		if res.StatusCode != 404 {
			t.Errorf("POST %s: %d", action, res.StatusCode)
		}
	}
	if len(p.cron(a).Jobs) != 1 || len(p.cron(b).Jobs) != 0 {
		t.Error("something changed")
	}
}

func TestCronOfASiteThatIsBeingDeletedOrDisabled(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	p.add(path, "@daily", "true")
	page := p.get(path)

	settings := p.get(sitePath(site) + "/settings")
	p.change(settings, sitePath(site)+"/settings", "enabled", "-")
	p.finish(store.JobSucceeded, "")
	disabled := p.get(path)
	wantText(t, "disabled site", disabled, "The site is disabled, so its jobs do not run")
	jobPath := fmt.Sprintf("%s/%d", path, p.cron(site).Jobs[0].ID)
	if res := p.submit(jobPath+"/run", page.form(jobPath+"/run")); res.StatusCode != 409 {
		t.Errorf("run on a disabled site: %d", res.StatusCode)
	}

	current := p.site()
	if _, err := p.Store.DeleteSite(t.Context(), current.ID, current.Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	jobs := p.jobs()
	if res := p.change(page, path, "preset", "@daily", "command", "x"); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("during the deletion: %d", res.StatusCode)
	}
}

func TestAtMostFiftyCronJobs(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example", "kind", "laravel")
	page := p.get(path)
	version := int64(0)
	schedule, _ := ident.ParseCronExpr("@daily")
	for range api.MaxCronJobs {
		_, id, err := p.Store.AddCronJob(t.Context(), site.ID, version, api.CronJob{Schedule: schedule, Command: "true"}, "Add", 0, p.time)
		if err != nil {
			t.Fatal(err)
		}
		version = id
	}
	full := p.get(path)
	wantText(t, "full", full, "50 jobs")
	if strings.Contains(full.body, `id="command"`) {
		t.Error("a form for one more")
	}
	if strings.Contains(p.get(path+"?fill=laravel-scheduler").body, `id="command"`) {
		t.Error("a preset for one more")
	}
	res := p.change(page, path, "preset", "@daily", "command", "x", "cron_version", fmt.Sprint(version))
	if res.StatusCode != 409 || !strings.Contains(res.text(), "50") {
		t.Errorf("one too many: %d %s", res.StatusCode, res.text())
	}
}

func TestCronOutputPage(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	p.add(path, "@daily", "noisy")
	job := p.cron(site).Jobs[0]
	output := fmt.Sprintf("%s/%d/output", path, job.ID)
	for address, title := range map[string]string{output: "Output of a cron job", strings.TrimSuffix(output, "/output"): "Cron job"} {
		if page := p.get(address); !strings.Contains(page.body, "<title>"+title+" · "+site.Spec.Domain.String()+" · ") {
			t.Errorf("%s has not the title %q", address, title)
		}
	}
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	p.onServer(func() {
		p.output = api.CronOutput{Zone: "UTC", Output: []byte("<script>alert(1)</script>\n\ttab\x1b[31mred\r\x00\xff\u202e end"),
			CronJobStatus: api.CronJobStatus{ID: job.ID, Running: true, Last: &api.CronRun{Start: at, Truncated: true}}}
	})
	page := p.get(output)
	for _, want := range []string{"&lt;script&gt;alert(1)&lt;/script&gt;\n\ttab␛[31mred␍␀\ufffd⟨U&#43;202E⟩ end", `hx-get="` + output + `/view?running"`, "Running since", "Only the last 64 KB"} {
		if !strings.Contains(page.body, want) {
			t.Errorf("the page lacks %q: %s", want, page.body)
		}
	}
	for _, forbidden := range []string{"<script>alert", "\x1b", "\x00", "\u202e"} {
		if strings.Contains(page.body, forbidden) {
			t.Errorf("the page has %q", forbidden)
		}
	}
	view := p.get(output+"/view", "HX-Request", "true")
	if strings.Contains(view.body, "<html") || !strings.Contains(view.body, "hx-get") {
		t.Errorf("the fragment: %s", view.body)
	}

	p.onServer(func() {
		p.output.Running = false
		p.output.Last = &api.CronRun{Start: at, End: at.Add(time.Second), ExitCode: 2}
		p.output.Output, p.output.AllRead = nil, true
	})
	done := p.get(output + "/view")
	if strings.Contains(done.body, "hx-get") {
		t.Error("still polling")
	}
	wantText(t, "done", done, "Failed with exit code 2", "No output is recorded.")
	const perhaps = "It is not known whether this is the output of the last run."
	for _, all := range []bool{true, false} {
		p.onServer(func() { p.output.Output, p.output.AllRead = []byte("something"), all })
		if text := p.get(output).text(); strings.Contains(text, perhaps) == all || !strings.Contains(text, "something") {
			t.Errorf("with all records %v: %s", all, text)
		}
	}
	p.onServer(func() { p.output.Output = nil })
	// The site can make the file unreadable, and an earlier agent does not say whether it could be read.
	for _, running := range []bool{false, true} {
		p.onServer(func() { p.output.AllRead, p.output.Running = false, running })
		if page := p.get(output); !strings.Contains(page.text(), "It is not known whether the job has written something: the server could not read its output.") || strings.Contains(page.text(), "No output is recorded") {
			t.Errorf("unreadable, running=%v: %s", running, page.text())
		}
	}
}

// The pages about jobs ask for news all the time, the output even if the agent does not
// answer.
func TestCronPagesDoNotKeepTheSessionAlive(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	p.add(path, "@daily", "true")
	p.onServer(func() { p.output.Running = true })
	output := polledEvery2s(t, p.get(fmt.Sprintf("%s/%d/output", path, p.cron(site).Jobs[0].ID)))
	p.wantSessionToEnd(output)

	p = newCronPanel(t)
	_, path = p.open("a.example")
	if res := p.confirmed(p.get(path), path, "schedule", "@daily", "command", "true"); res.StatusCode != 303 {
		t.Fatalf("%d", res.StatusCode)
	}
	p.wantSessionToEnd(polledEvery2s(t, p.get(path)))
}

// polledEvery2s returns what a page asks for every two seconds.
func polledEvery2s(t *testing.T, page response) string {
	t.Helper()
	for n := range page.nodes() {
		if attr(n, "hx-trigger") == "every 2s" {
			return attr(n, "hx-get")
		}
	}
	t.Fatalf("the page asks for nothing: %s", page.text())
	return ""
}

func TestDescribeSchedule(t *testing.T) {
	for expr, want := range map[string]string{
		"* * * * *": "Every minute", "*/5 * * * *": "Every 5 minutes", "7 * * * *": "Every hour at minute 7",
		"@hourly": "Every hour", "@daily": "Every day at 00:00", "30 2 * * *": "Every day at 02:30",
		"@weekly": "Every Sunday at 00:00", "0 4 * * 1": "Every Monday at 04:00", "0 4 * * 7": "Every Sunday at 04:00",
		"@monthly": "Every month on day 1 at 00:00", "0 0 15 * *": "Every month on day 15 at 00:00",
		"0 */2 * * *": "Every 2 hours, on the hour",
		"1,2 * * * *": "", "0 0 1 1 *": "", "0 0 1 * 1": "",
		// A step that does not divide the hour or the day is not even.
		"*/7 * * * *": "", "*/40 * * * *": "", "*/30 * * * *": "Every 30 minutes",
		"0 */5 * * *": "", "0 */12 * * *": "Every 12 hours, on the hour",
	} {
		c, err := ident.ParseCronExpr(expr)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if words := scheduleWords(c); words != nil {
			got = texts.InEnglish(words)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", expr, got, want)
		}
	}
	for _, preset := range cronPresets {
		c, err := ident.ParseCronExpr(preset.Value)
		if err != nil || scheduleWords(c) == nil {
			t.Errorf("preset %v: %v", preset, err)
		}
	}
	if !slices.ContainsFunc(cronPresets, func(o option) bool { return o.Value == "* * * * *" }) {
		t.Error("no preset for every minute")
	}
}

func TestAConflictKeepsWhatWasTyped(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	p.add(path, "@daily", "one")
	jobPath := fmt.Sprintf("%s/%d", path, p.cron(site).Jobs[0].ID)
	addPage, editPage := p.get(path), p.get(jobPath)
	p.add(path, "@daily", "meanwhile")

	res := p.change(addPage, path, "schedule", "1 2 * * *", "command", "typed for a new job", "enabled", "-")
	form := res.form(path)
	if res.StatusCode != 409 || form.Get("command") != "typed for a new job" || form.Get("schedule") != "1 2 * * *" || form.Has("enabled") {
		t.Errorf("add: %d %v", res.StatusCode, form)
	}
	wantText(t, "add", res, "changed meanwhile")

	res = p.change(editPage, jobPath, "schedule", "3 4 * * *", "command", "typed into the edit")
	form = res.form(jobPath)
	if res.StatusCode != 409 || form.Get("command") != "typed into the edit" || form.Get("schedule") != "3 4 * * *" {
		t.Errorf("edit: %d %v", res.StatusCode, form)
	}
	wantText(t, "edit", res, "changed meanwhile", "Edit a cron job")
	// Sent again, from the current version.
	if res = p.confirm(p.submit(jobPath, form)); res.StatusCode != 303 {
		t.Errorf("again: %d %s", res.StatusCode, res.text())
	}
}

func TestStopARunningCronJob(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	p.add(path, "@daily", "long one")
	job := p.cron(site).Jobs[0]
	stop := fmt.Sprintf("%s/%d/stop", path, job.ID)
	p.onServer(func() { p.cronState.Jobs = []api.CronJobStatus{{ID: job.ID}} })
	if page := p.get(path); strings.Contains(page.body, `action="`+stop+`"`) {
		t.Error("a Stop button for a job that does not run")
	}
	p.onServer(func() { p.cronState.Jobs[0].Running = true })
	page := p.get(path)
	wantText(t, "list", page, "A run that is going on is not stopped if you disable the job.")
	res := p.submit(stop, page.form(stop))
	queued, payload := p.lastJob()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", queued.ID)) || queued.Op != api.OpCronStop || payload != fmt.Sprintf(`{"Site":"a.example","ID":%d}`, job.ID) {
		t.Fatalf("%d %+v %s", res.StatusCode, queued, payload)
	}
	p.wantAudit(fmt.Sprintf("admin | cron.stop | a.example job %d: long one | %s | queued as job %d", job.ID, clientIP, queued.ID))
	p.finish(store.JobSucceeded, "")
	if done := p.get(fmt.Sprintf("/jobs/%d", queued.ID)); !strings.Contains(done.body, fmt.Sprintf(`href="%s/%d/output"`, path, job.ID)) {
		t.Error("the job page does not lead to the output")
	}
}

func TestUnknownTimeZone(t *testing.T) {
	p := newCronPanel(t)
	_, path := p.open("a.example")
	p.onServer(func() { p.cronState.Zone = "" })
	page := p.get(path)
	wantText(t, "unknown zone", page, "which could not be determined")
	if strings.Contains(page.text(), "UTC") {
		t.Errorf("UTC is claimed: %s", page.text())
	}
}

// After a new installation the server still has the jobs from before. They are shown, and only go
// when somebody says so.
func TestCronJobsThatOnlyTheServerHas(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	p.onServer(func() {
		p.cronState.Jobs = []api.CronJobStatus{{ID: 7, Schedule: "@daily", Command: "backup <all>", Enabled: true}, {ID: 9, Schedule: "0 3 * * *", Command: "report", Overlap: true, Running: true, Runs: 10,
			Last: &api.CronRun{Start: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)}, Skipped: time.Date(2026, 12, 23, 9, 5, 0, 0, time.UTC)}}
	})
	page := p.get(path)
	wantText(t, "the tab", page, "The panel knows no cron jobs of this site.", "Only on the server", "One whose deletion has failed goes with the next change of a job.", "backup <all> Every day at 00:00", "report Disabled Every day at 03:00 , does not start by itself Running since 23 Dec 2026, 10:00 CET 10 runs are going at the same time. Warning: The start at 23 Dec 2026, 10:05 CET was left out", "Starts even if the previous run is still going.")
	p.add(path, "@hourly", "new")
	_, payload := p.lastJob()
	if !strings.Contains(payload, `"Remove":[]`) {
		t.Errorf("a new job deletes others: %s", payload)
	}

	action := path + "/7/delete"
	res := p.submit(action, p.get(path).form(action))
	wantText(t, "the question", res, "Only the server has this cron job", "backup <all>", "@daily")
	// Another job may have got the number meanwhile, as far as anybody can tell.
	form := res.form(action)
	p.onServer(func() { p.cronState.Jobs[0].Command = "something else" })
	unused := p.code()
	form.Set(codeField, unused)
	if again := p.submit(action, form); again.StatusCode != 409 || !strings.Contains(again.text(), "has changed since you have read it") || !strings.Contains(again.text(), "something else") {
		t.Errorf("another job: %d %s", again.StatusCode, again.text())
	} else {
		form = again.form(action)
	}
	form.Set(codeField, unused)
	if res = p.submit(action, form); res.StatusCode != 303 {
		t.Fatalf("delete: %d %s", res.StatusCode, res.text())
	}
	job, payload := p.lastJob()
	if !strings.Contains(payload, `"Remove":[7]`) || !strings.Contains(payload, `"Command":"new"`) {
		t.Errorf("request %s", payload)
	}
	p.wantAudit(fmt.Sprintf("admin | cron.apply | a.example job 7 deleted: something else | %s | queued as job %d", clientIP, job.ID))
	if waiting := p.get(path); strings.Contains(waiting.text(), "Only on the server") {
		t.Error("a difference is shown while it is being applied")
	}
	p.finish(store.JobSucceeded, "")
	if res := p.post(path+"/8/delete", "cron_version", fmt.Sprint(p.cron(site).Version())); res.StatusCode != 404 {
		t.Errorf("a job that nobody has: %d", res.StatusCode)
	}
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("x", nil) })
	if res := p.post(path+"/9/delete", "cron_version", fmt.Sprint(p.cron(site).Version())); res.StatusCode != 503 {
		t.Errorf("without an answer: %d", res.StatusCode)
	}
}

// The longest commands, every character encoded, fit into the form that a question sends.
func TestTheLongestCommandCanBeConfirmed(t *testing.T) {
	p := newCronPanel(t)
	site, path := p.open("a.example")
	command := "echo " + strings.Repeat("'", 4091)
	if err := ident.CheckCronCommand(command); err != nil {
		t.Fatal(err)
	}
	p.add(path, "@daily", command)
	jobPath := fmt.Sprintf("%s/%d", path, p.cron(site).Jobs[0].ID)
	if res := p.confirmed(p.get(jobPath), jobPath, "command", command[:4095]+"~"); res.StatusCode != 303 {
		t.Errorf("%d %.300s", res.StatusCode, res.text())
	}
}
