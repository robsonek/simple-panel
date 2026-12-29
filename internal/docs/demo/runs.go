package demo

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
)

// This file has what the programs of the sites have written: the output of the cron jobs, and the logs.

// The commands of the cron jobs.
const (
	cronWordPress = "php public/wp-cron.php"
	cronLaravel   = "php current/artisan schedule:run"
	cronReport    = "php current/artisan report:sales --yesterday"
	cronWiki      = "php maintenance/run.php runJobs --maxjobs 200"
	cronExport    = "php maintenance/export.php --to exports/pages.xml"
	cronOldPages  = "php maintenance/run.php deleteArchivedRevisions"
)

// outcome is how a cron job ended the last time.
type outcome struct {
	took    time.Duration
	code    int
	output  string
	earlier int // runs that have begun before the last one and go on
}

var outcomes = map[string]outcome{
	cronWordPress: {took: 2 * time.Second},
	cronLaravel:   {took: time.Second, output: "\n   INFO  No scheduled commands are ready to run.\n\n", earlier: 2},
	cronReport: {took: 48 * time.Second, output: `Sales report for 20 December 2026
  Orders ............................................ 64
  Items ............................................ 151
  Refunds ............................................ 2
Written to storage/reports/2026-12-20.pdf
Sent to reports@example.com
`},
	cronWiki: {took: 3 * time.Second, output: `Running up to 200 jobs
refreshLinks Main_Page ................. good
refreshLinks Checklist_for_new_shops ... good
htmlCacheUpdate Opening_hours .......... good
3 jobs done, 0 left in the queue
`},
	cronExport: {took: 7 * time.Second, code: 1, output: `Exporting 1284 pages to exports/pages.xml
  page 500 of 1284
  page 1000 of 1284
Error: exports/pages.xml: no space left in the quota of 200 MB for exports. Delete an old export first.
`},
}

// zone is that of the server. Its name is known on every computer.
const zone = "UTC"

func (a *agent) cron(site store.Site) (api.CronStatus, error) {
	list, err := a.db.CronJobs(context.Background(), site.ID)
	status := api.CronStatus{Zone: zone}
	for _, job := range list.Jobs {
		status.Jobs = append(status.Jobs, runOf(job))
	}
	return status, err
}

// runOf describes a cron job that has run at all its times until now.
func runOf(job api.CronJob) api.CronJobStatus {
	status := api.CronJobStatus{ID: job.ID, Schedule: job.Schedule.String(), Command: job.Command, Enabled: job.Enabled, Overlap: job.Overlap, Looked: true}
	if !job.Enabled {
		return status
	}
	status.Next, _ = job.Schedule.Next(now)
	last := outcomes[job.Command]
	status.Runs = last.earlier
	for _, back := range []time.Duration{time.Hour, 25 * time.Hour, 8 * 24 * time.Hour} {
		start := now.Add(-back)
		for next, ok := job.Schedule.Next(start); ok && !next.After(now); next, ok = job.Schedule.Next(start) {
			start = next
		}
		if start != now.Add(-back) {
			status.Last = &api.CronRun{Start: start, End: start.Add(last.took), ExitCode: last.code, Of: api.CronCommandID(job.Command)}
			break
		}
	}
	return status
}

func (a *agent) cronOutput(site store.Site, id int64) (api.CronOutput, error) {
	list, err := a.db.CronJobs(context.Background(), site.ID)
	if err != nil {
		return api.CronOutput{}, err
	}
	i := slices.IndexFunc(list.Jobs, func(job api.CronJob) bool { return job.ID == id })
	if i < 0 {
		return api.CronOutput{}, fmt.Errorf("there is no cron job %d", id)
	}
	result := api.CronOutput{AllRead: true, CronJobStatus: runOf(list.Jobs[i]), Zone: zone}
	if list.Jobs[i].Enabled {
		result.Output = []byte(outcomes[list.Jobs[i].Command].output)
	}
	return result, nil
}

// programHorizon is the command of the only program that runs all the time.
const programHorizon = "php current/artisan horizon"

// programs says that all of them have run since the last deployment.
func (a *agent) programs(site store.Site) (status api.ProgramsStatus, err error) {
	list, err := a.db.Programs(context.Background(), site.ID)
	for _, program := range list.Programs {
		status.Programs = append(status.Programs, api.ProgramStatus{Program: program, State: api.ProgramRuns, Since: at(time.December, 18, 13, 26), MemoryBytes: 214_958_080})
	}
	return status, err
}

func (a *agent) programOutput(site store.Site) (api.ProgramOutput, error) {
	status, err := a.programs(site)
	if err != nil || len(status.Programs) != 1 {
		return api.ProgramOutput{}, errors.Join(err, errors.New("only one site has a program"))
	}
	const start, done = "\n   INFO  Horizon started successfully.\n\n", 14
	var text strings.Builder
	text.WriteString(start)
	jobs := []string{`App\Jobs\SendOrderConfirmation`, `App\Jobs\UpdateStock`, `App\Jobs\ResizeProductImage`}
	when := now.Add(-26 * time.Minute)
	for i := range done {
		n := digest("job", fmt.Sprint(i))
		took := 40 + int(n[0])*7
		name := jobs[int(n[1])%len(jobs)]
		when = when.Add(time.Duration(20+int(n[2])%90) * time.Second)
		fmt.Fprintf(&text, "  %s %s %s RUNNING\n", when.Format(time.DateTime), name, strings.Repeat(".", 60-len(name)))
		fmt.Fprintf(&text, "  %s %s %s %4d ms DONE\n", when.Add(time.Second).Format(time.DateTime), name, strings.Repeat(".", 55-len(name)), took)
	}
	return api.ProgramOutput{ProgramStatus: status.Programs[0], Output: []byte(text.String()), AllRead: true}, nil
}

// serverAddresses are those that the names of the sites lead to.
var serverAddresses = []netip.Addr{netip.MustParseAddr("203.0.113.5"), netip.MustParseAddr("2001:db8:5::5")}

// visited are the paths that visitors of a site ask for, one after the other.
var visited = map[string][]string{
	mainSite: {"/", "/css/site.css", "/img/team.webp", "/about/", "/about/contact.html", "/favicon.ico", "/robots.txt"},
	blogSite: {"/", "/2026/12/our-christmas-hours/", "/wp-content/uploads/2026/12/window.webp", "/feed/", "/category/recipes/", "/wp-login.php"},
	shopSite: {"/", "/products/winter-tea", "/cart", "/build/assets/app-4f1c2a.js", "/checkout", "/api/stock?item=1184"},
	wikiSite: {"/index.php?title=Main_Page", "/load.php?modules=site.styles", "/index.php?title=Checklist_for_new_shops", "/index.php?title=Special:Search&search=returns"},
	appSite:  {"/", "/api/orders?open=1", "/socket", "/assets/main.css", "/api/orders/7731"},

	autumnSite: {"/", "/robots.txt"},
}

var browsers = []string{
	"Mozilla/5.0 (X11; Linux x86_64; rv:146.0) Gecko/20100101 Firefox/146.0",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.2 Mobile/15E148 Safari/604.1",
}

// requests is the end of the log of the requests, which is the one that the page opens with.
func requests(spec api.SiteSpec, kind string) (api.LogTail, error) {
	if kind != api.LogAccess {
		return api.LogTail{}, errors.New("this log is not made up")
	}
	const lines = 40
	paths := visited[spec.Domain.String()]
	var text strings.Builder
	when := now.Add(-23 * time.Minute)
	for i := range lines {
		n := digest("request", spec.Domain.String(), fmt.Sprint(i))
		path := paths[int(n[0])%len(paths)]
		client := fmt.Sprintf("198.51.100.%d", 1+int(n[1])%254)
		if n[2]%4 == 0 {
			client = fmt.Sprintf("2001:db8:%x::%x", 256+int(n[1]), 1+int(n[3]))
		}
		user, status, size := "-", 200, 900+int(n[4])*137
		switch {
		case !spec.Enabled:
			status, size = 503, 612
		case path == "/favicon.ico" || path == "/robots.txt":
			status, size = 404, 548
		case n[5]%5 == 0:
			status, size = 304, 0
		}
		if spec.Access.BasicAuth != nil {
			user = spec.Access.BasicAuth.User
		}
		when = when.Add(time.Duration(4+int(n[6])%26) * time.Second)
		fmt.Fprintf(&text, "%s - %s [%s] \"GET %s HTTP/2.0\" %d %d \"-\" \"%s\"\n",
			client, user, when.Format("02/Jan/2006:15:04:05 -0700"), path, status, size, browsers[int(n[7])%len(browsers)])
	}
	return api.LogTail{AllRead: true, Parts: []api.LogPart{{Lines: lines, Text: []byte(text.String())}}}, nil
}
