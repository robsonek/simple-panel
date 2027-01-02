package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// usageFor answers api.OpSiteUsage.
func usageFor(req json.RawMessage) (any, error) {
	var query api.SiteUsageQuery
	if err := json.Unmarshal(req, &query); err != nil {
		return nil, err
	}
	var all api.SiteUsages
	for _, domain := range query.Sites {
		all.Sites = append(all.Sites, api.SiteUsage{Domain: domain, MemoryBytes: 120 << 20, MemoryMost: 3 << 30, Tasks: 14, TasksMost: 1024})
	}
	return all, nil
}

// All questions about sites share this time. With less, a report on a busy computer leaves something out, and says so.
func init() { lookWait = time.Minute }

func TestHowLongTheCommandWaits(t *testing.T) {
	if lookTimeout < 5*time.Second || lookTimeout > 10*time.Second {
		t.Errorf("the command waits for %s: the agent needs a moment, and nobody waits for long", lookTimeout)
	}
}

func (p *panel) reportDeps() Deps {
	return Deps{Store: p.Store, Agent: p.Agent, Log: p.Log, Version: testVersion, Now: p.now}
}

func (p *panel) serverReport() status.Report {
	p.t.Helper()
	r, err := ServerReport(p.t.Context(), p.reportDeps())
	if err != nil {
		p.t.Fatal(err)
	}
	return r
}

func (p *panel) siteReport(domain ident.Domain, owner bool) status.Report {
	p.t.Helper()
	r, err := SiteReport(p.t.Context(), p.reportDeps(), domain, owner)
	if err != nil {
		p.t.Fatal(err)
	}
	return r
}

// problemsOf returns "KEY LEVEL TITLE" for each problem, sorted.
func problemsOf(r status.Report) (all []string) {
	for _, p := range r.Problems {
		all = append(all, p.Key+" "+p.Level+" "+p.Title)
	}
	slices.Sort(all)
	return all
}

// warningsOn returns "LEVEL TITLE" for each warning of a page.
func warningsOn(page response) (all []string) {
	for n := range page.nodes() {
		classes := strings.Fields(attr(n, "class"))
		if !slices.Contains(classes, "notice") {
			continue
		}
		level := status.Warning
		if slices.Contains(classes, "alert-danger") {
			level = status.Danger
		}
		for c := range n.Descendants() {
			if c.Data == "strong" {
				all = append(all, level+" "+textOf(c))
			}
		}
	}
	return all
}

// opsOfReport are the questions of a report to the agent.
var opsOfReport = []string{api.OpServerStatus, api.OpServiceList, api.OpUpdatesList, api.OpBackupList, api.OpTLSList, api.OpFileList, api.OpFirewallStatus, api.OpSiteCheck, api.OpNginxCheck, api.OpNotifyStatus, api.OpServerSettings, api.OpServerVersions,
	api.OpSiteUsage, api.OpDiskUsage, api.OpCronStatus, api.OpRedisStatus, api.OpProgramsStatus, api.OpSiteStatus}

// wantKeysOfUnknown takes one answer of the agent away after the other. Each problem that is not in the report then has
// to be among the keys of what is not known, or whoever compares two reports would take it for gone.
func (p *serverPanel) wantKeysOfUnknown() {
	p.t.Helper()
	before := p.serverReport()
	var hidden []store.HiddenProblem // what is hidden stays so, although nobody can say that it is still there
	for _, problem := range before.Problems {
		for _, name := range notify.NamesOf(problem) {
			hidden = append(hidden, store.HiddenProblem{Key: problem.Key, Site: problem.Site, Name: name, Level: problem.Level})
		}
	}
	if err := p.Store.HideProblems(p.t.Context(), hidden...); err != nil {
		p.t.Fatal(err)
	}
	for _, op := range opsOfReport {
		if p.silent[op] {
			continue
		}
		p.mu.Lock()
		p.silent[op] = true
		p.mu.Unlock()
		r := p.serverReport()
		if err := p.forgetHidden(p.t.Context()); err != nil {
			p.t.Fatal(err)
		}
		p.mu.Lock()
		delete(p.silent, op)
		p.mu.Unlock()
		for _, problem := range before.Problems {
			same := func(other status.Problem) bool { return other.Key == problem.Key && other.Site == problem.Site }
			if !slices.ContainsFunc(r.Problems, same) && !r.CanHave(problem.Key, problem.Site) {
				p.t.Errorf("without %s, nobody says that %s of %q may be there: %+v, %+v", op, problem.Key, problem.Site, r.Unknown, r.Skipped)
			}
		}
		left, err := p.Store.HiddenProblems(p.t.Context())
		for _, one := range hidden {
			if err != nil || !left[one] {
				p.t.Errorf("without %s, %+v is not hidden any more: %v", op, one, err)
			}
		}
		hidden = slices.DeleteFunc(hidden, func(one store.HiddenProblem) bool { return !left[one] })
	}
	if err := p.Store.ShowProblems(p.t.Context(), hidden...); err != nil {
		p.t.Fatal(err)
	}
}

// shownOn returns "LEVEL TITLE" for each warning of the dashboard. Several that are alike are one bar or row, which has each of
// them in it.
func shownOn(home response) (all []string) {
	titles := func(of *html.Node) (first string, each []string) {
		for n := range of.Descendants() {
			switch {
			case n.Data == "strong" && n.Parent.Parent.Data == "li":
				each = append(each, strings.TrimSuffix(textOf(n), "."))
			case first == "" && (n.Data == "strong" || n.Data == "summary"):
				first = strings.TrimSuffix(strings.TrimPrefix(textOf(n), "Warning: "), ".")
			}
		}
		return first, each
	}
	for n := range home.nodes() {
		classes := strings.Fields(attr(n, "class"))
		var level string
		switch {
		case slices.Contains(classes, "alert-danger") && slices.Contains(classes, "notice"):
			level = status.Danger
		case slices.Contains(classes, "fold-line"):
			level = status.Warning
		default:
			continue
		}
		first, each := titles(n)
		if len(each) == 0 {
			each = []string{first}
		}
		for _, title := range each {
			all = append(all, level+" "+title)
		}
	}
	return all
}

// otherWords are what the bars of the dashboard say in place of the title or the text of a report, as the pages do to which
// they lead. "" is for a problem that another bar has in it.
func (p *serverPanel) otherWords(r status.Report, problem status.Problem) (title, text string) {
	title, text = problem.Title, problem.Text
	has := func(key string) bool {
		return slices.ContainsFunc(r.Problems, func(other status.Problem) bool { return other.Key == key })
	}
	if problem.Level != status.Danger {
		return title, text
	}
	switch problem.Key {
	case "service-down":
		php := slices.DeleteFunc(slices.Clone(r.Problems), func(other status.Problem) bool { return other.Key != "service-down" || other.Site == "" })
		if !strings.Contains(title, "does not come to the end") && (problem.Site == "" || len(php) == 1) {
			text = "until it runs again."
		}
	case "packages-broken":
		text = "Finish the installation"
	case "updates-failed":
		if text = "Nothing of it is left to finish"; has("packages-broken") {
			title = ""
		} else if len(p.updates.Pending) > 0 {
			text = problem.Text
		}
	}
	return title, text
}

// notesOnly are what the dashboard has besides the problems of a report.
var notesOnly = []string{"danger The firewall is not as in the panel"}

// wantSameReport compares what the command says with the dashboard: the same problems with the same words, and no
// silence about what is not known.
func (p *serverPanel) wantSameReport(page response) {
	p.t.Helper()
	r := p.serverReport()
	inReport := []string(nil)
	onPage := slices.DeleteFunc(shownOn(page), func(shown string) bool { return slices.Contains(notesOnly, shown) }) // see TestTheNotesOfTheDashboard
	notes := len(onPage) < len(shownOn(page))
	for _, problem := range r.Problems {
		title, text := p.otherWords(r, problem)
		if title != "" {
			inReport = append(inReport, problem.Level+" "+title)
		}
		if status.Keys[problem.Key] == "" {
			p.t.Errorf("%q has the key %q, which nobody knows", problem.Title, problem.Key)
		}
		if inMail := problem.Key != notify.KeyFailed && problem.Key != notify.KeyStopped && problem.Key != "packages-stuck"; inMail && notify.CommandFor(problem.Key, problem.Command) != problem.Command {
			p.t.Errorf("no mail about %s has the command %q, see commands in package notify", problem.Key, problem.Command)
		}
		if problem.Text == "" || title != "" && !page.hasText(text) || !page.hasText(problem.Command) {
			p.t.Errorf("the page does not say %q %q", text, problem.Command)
		}
	}
	slices.Sort(onPage)
	slices.Sort(inReport)
	if !slices.Equal(onPage, inReport) {
		p.t.Errorf("the dashboard says\n%q, and the command\n%q", onPage, inReport)
	}
	unknown := strings.Contains(page.text(), "could not be checked") || strings.Contains(page.text(), "hardly anything else is known")
	if unknown != (len(r.Unknown) > 0) {
		p.t.Errorf("the dashboard cannot check something: %v, and the command: %+v", unknown, r.Unknown)
	}
	calm := strings.Contains(page.text(), "is in order") || strings.Contains(page.text(), "Nothing needs you")
	if calm != (r.ExitCode() == 0 && !notes) {
		p.t.Errorf("all is well on the dashboard: %v, exit code %d", calm, r.ExitCode())
	}
	p.wantKeysOfUnknown()
	p.wantOnlyTheAgentInEnglish()
}

// wantOnlyTheAgentInEnglish writes all warnings in a language that has only files. What stays in usual letters then has to be
// from an answer of the agent, or it is English of the panel's own in Go code.
func (p *serverPanel) wantOnlyTheAgentInEnglish() {
	p.t.Helper()
	h, err := p.pageHealth(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	answers := []any{h.Server, h.Settings, h.Services, h.Updates, h.Backups, h.Certificates, h.Files, h.Firewall, h.Nginx, h.Notify, h.Usage, h.Check, h.Sites}
	for _, one := range h.Redis {
		answers = append(answers, one.Instances)
	}
	for _, one := range h.Programs {
		answers = append(answers, one.server)
	}
	said, err := json.Marshal(answers)
	if err != nil {
		p.t.Fatal(err)
	}
	known, other := strings.ToLower(string(said)), anotherLanguage(p.t)
	look := func(text texts.Text, names ...string) {
		p.t.Helper()
		written, err := other.HTML(text)
		if err != nil {
			p.t.Error(err)
			return
		}
		for _, found := range englishOn(response{body: string(written)}, append(names, "MariaDB", "nginx", "fail2ban", "PHP", "Redis", "Debian", "UTC")...) {
			for _, word := range regexp.MustCompile(`[A-Za-z]{2,}`).FindAllString(found, -1) {
				if !strings.Contains(known, strings.ToLower(word)) {
					p.t.Errorf("%q is English in every language: %s", found, texts.InEnglish(text))
					break
				}
			}
		}
	}
	for _, w := range h.Warnings {
		look(w.Title, w.Names...)
		look(w.Text, w.Names...)
		if w.Path != "" {
			look(w.Link)
		}
	}
	for _, unknown := range append(h.Unchecked, h.NotKnown...) {
		look(unknown.Reason)
		for _, what := range unknown.What {
			look(what)
		}
	}
}

// Every warning has a key that is known, and every key that is known is that of a warning.
func TestEveryWarningHasAKey(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{"panel-stopped": true} // the panel cannot say that of itself
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		set := token.NewFileSet()
		parsed, err := parser.ParseFile(set, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec: // these only say what an answer is needed for, as the next ones
				return !strings.HasPrefix(n.Names[0].Name, "about") && n.Names[0].Name != "dashboardQuestions"
			case *ast.CallExpr:
				if called, ok := n.Fun.(*ast.SelectorExpr); ok && (strings.HasPrefix(called.Sel.Name, "cannotCheck") || called.Sel.Name == "skip") {
					return false
				}
			case *ast.BasicLit:
				if text, err := strconv.Unquote(n.Value); err == nil && status.Keys[text] != "" {
					used[text] = true
				}
			case *ast.CompositeLit:
				if name, ok := n.Type.(*ast.Ident); !ok || name.Name != "warning" {
					return true
				}
				has := map[string]bool{}
				for _, field := range n.Elts {
					if pair, ok := field.(*ast.KeyValueExpr); ok {
						has[pair.Key.(*ast.Ident).Name] = true
					}
				}
				if has["Title"] && !has["Key"] {
					t.Errorf("%s: a warning without a key", set.Position(n.Pos()))
				}
			}
			return true
		})
	}
	for _, key := range slices.Sorted(maps.Keys(status.Keys)) {
		if !used[key] {
			t.Errorf("nothing warns with the key %q", key)
		}
	}
}

// canary is what no report may have in it.
const canary = "canary-3f9a"

// fullSitePanel is a panel with a site that has something of everything, and another site next to it.
type fullSitePanel struct {
	*serverPanel
	site, other store.Site
	state       api.SiteState
	programs    []api.ProgramStatus
	redis       []api.RedisInstanceStatus
	cron        api.CronStatus
	place       api.BackupSite
	asked       map[string]int
}

// ofPostgres gives shop.example a PostgreSQL of its own, which ran since an hour ago, and then changes what the agent says about it.
func ofPostgres(change func(one *api.ServiceState)) func(p *fullSitePanel) {
	return func(p *fullSitePanel) {
		one := api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePostgreSQL, Site: &p.site.Spec.Domain}, State: api.ServiceRuns, Since: p.time.Add(-time.Hour)}
		change(&one)
		p.services.Services = append(p.services.Services, one)
	}
}

func newFullSitePanel(t *testing.T) *fullSitePanel {
	t.Helper()
	p := &fullSitePanel{serverPanel: newServerPanel(t), asked: map[string]int{}}
	p.site, p.other = p.activeSite("shop.example", "kind", "php"), p.activeSite("other.example", "kind", "php")
	d := p.site.Spec.Domain
	hour := func(n int) time.Time { return p.time.Add(time.Duration(n) * time.Hour) }
	p.state = api.SiteState{Exists: true, Applied: p.site.Spec.Fingerprint()}
	p.networks = map[string]*api.NetworkSpec{"shop.example": new(closedExcept([]string{"25"}, "10.0.0.5/32 5432")), "other.example": {}}
	queue := api.Program{Name: programName("queue"), Command: "php artisan --token=" + canary, StopMinutes: 10, Enabled: true}
	p.programs = []api.ProgramStatus{{Program: queue, State: api.ProgramRuns, Since: hour(-3), MemoryBytes: 40 << 20}}
	main := api.RedisInstance{Name: ident.RedisNames()[0], MemoryMB: 256}
	p.redis = []api.RedisInstanceStatus{{RedisInstance: main, State: api.ServiceRuns, UsedBytes: 10 << 20, LimitBytes: 256 << 20}}
	schedule, err := ident.ParseCronExpr("*/5 * * * *")
	if err != nil {
		t.Fatal(err)
	}
	job := api.CronJob{Schedule: schedule, Command: "curl https://x/?key=" + canary, Enabled: true}
	for _, add := range []func() error{
		func() error {
			_, err := p.Store.AddProgram(t.Context(), p.site.ID, 0, queue, false, "x", 0, p.time)
			return err
		},
		func() error {
			_, err := p.Store.AddRedis(t.Context(), p.site.ID, 0, main, false, "x", 0, p.time)
			return err
		},
		func() (err error) {
			job, _, err = p.Store.AddCronJob(t.Context(), p.site.ID, 0, job, "x", 0, p.time)
			return err
		},
	} {
		if err := add(); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	p.cron = api.CronStatus{Zone: "UTC", Jobs: []api.CronJobStatus{{ID: job.ID, Last: &api.CronRun{Start: hour(-1), End: hour(-1).Add(3 * time.Second)}, Next: hour(1), Enabled: true, Command: job.Command, Looked: true}}}
	p.place = api.BackupSite{Domain: d, LastSuccess: hour(-8)}
	for _, site := range []*store.Site{&p.site, &p.other} {
		p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns})
		p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: hour(24 * 60)})
	}

	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		p.mu.Lock()
		p.asked[op]++
		silent := p.silent[op]
		p.mu.Unlock()
		if silent {
			return nil, rpc.Failed(canary, nil)
		}
		var ref api.SiteRef
		mine := json.Unmarshal(req, &ref) == nil && ref.Domain == d
		switch op {
		case api.OpSiteStatus:
			if !mine {
				return api.SiteState{Exists: true, Applied: p.other.Spec.Fingerprint()}, nil
			}
			return p.state, nil
		case api.OpProgramsStatus:
			if mine {
				return api.ProgramsStatus{Programs: p.programs}, nil
			}
			return api.ProgramsStatus{}, nil
		case api.OpRedisStatus:
			if mine {
				return api.RedisStatus{Instances: p.redis}, nil
			}
			return api.RedisStatus{}, nil
		case api.OpCronStatus:
			if mine {
				return p.cron, nil
			}
			return api.CronStatus{Zone: "UTC"}, nil
		case api.OpBackupList:
			var query api.BackupQuery
			if err := json.Unmarshal(req, &query); err != nil {
				t.Error(err)
			}
			answer, err := before(op, req, progress)
			list := answer.(api.BackupList)
			list.Places = slices.Clone(list.Places)
			for i := range list.Places {
				if query.Site != nil && *query.Site == d {
					list.Places[i].Site = &p.place
				} else if query.Site == nil {
					mine := p.place // the last place has the newest one
					mine.Newest = &api.BackupSnapshot{Time: hour(-9 + i), Size: int64(4+i) << 20}
					list.Places[i].Sites = []api.BackupSite{{Domain: p.other.Spec.Domain}, mine}
					if mine.Error != "" {
						list.Places[i].Failing = []api.BackupSite{mine}
					}
				}
			}
			if query.Site != nil {
				list.Snapshots = []api.BackupSnapshot{{Size: 5 << 20}}
			}
			return list, err
		}
		return before(op, req, progress)
	})
	return p
}

func TestReportOfASite(t *testing.T) {
	p := newFullSitePanel(t)
	php := p.site.Spec.PHP
	for _, owner := range []bool{false, true} {
		r := p.siteReport(p.site.Spec.Domain, owner)
		if r.Status != status.OK || r.ExitCode() != 0 || len(r.Problems)+len(r.Unknown) > 0 || r.About != "shop.example" || r.Server != nil || len(r.Sites) != 1 {
			t.Fatalf("%+v", r)
		}
		data, err := json.Marshal(r.Sites[0])
		if err != nil {
			t.Fatal(err)
		}
		want := `{"domain":"shop.example","kind":"php","state":"active",` +
			fmt.Sprintf(`"php":{"version":"8.4","state":"running","memory_mb":%d,"upload_mb":%d,"max_seconds":%d,"max_input_vars":%d,"max_requests":%d},`, php.MemoryMB, php.UploadMB, php.MaxExecSec, php.MaxInputVars, php.MaxChildren) +
			`"memory_bytes":125829120,"memory_limit_bytes":3221225472,"tasks":14,"tasks_limit":1024,` +
			`"programs":[{"name":"queue","state":"running","since":"2026-12-23T07:01:00Z","memory_bytes":41943040,"crashes":0}],` +
			fmt.Sprintf(`"redis":[{"name":"%s","state":"running","used_bytes":10485760,"limit_bytes":268435456,"refusing":false}],`, ident.RedisNames()[0]) +
			fmt.Sprintf(`"cron_jobs":[{"id":%d,"schedule":"*/5 * * * *","enabled":true,"result":"succeeded","started":"2026-12-23T09:01:00Z","ended":"2026-12-23T09:01:03Z","exit_code":0,"next":"2026-12-23T11:01:00Z","certain":true}],`, p.cron.Jobs[0].ID) +
			fmt.Sprintf(`"network":{"exceptions":["port 25 of this server","10.0.0.5 port 5432"],"certain":%t},`, !owner) +
			`"certificate":{"ends":"2027-02-21T10:01:00Z","trusted":true},` +
			`"backups":[{"name":"local","last_success":"2026-12-23T02:01:00Z","failed":false},{"name":"remote","last_success":"2026-12-23T02:01:00Z","failed":false}],` +
			`"disk":{"counted":"2026-12-23T08:01:00Z","bytes":3221225472,"at_least":false,"file_bytes":2147483648,"database_bytes":1073741824,"log_bytes":0,"redis_bytes":0},` +
			`"backup_bytes":5242880,"differences":[]}`
		if string(data) != want {
			t.Errorf("owner: %v:\n%s\nwant\n%s", owner, data, want)
		}
	}
	if _, err := SiteReport(t.Context(), p.reportDeps(), domain("none.example"), true); !errors.Is(err, ErrNotListed) {
		t.Errorf("a site that there is not: %v", err)
	}
}

// Each trouble of a site has its key, for root and for the user of the site, and most of them are on the dashboard with
// the same words.
func TestTroublesOfASite(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *fullSitePanel)
		want   string // "KEY LEVEL"
		only   bool   // the dashboard does not have it
	}{
		"PHP is down": {func(p *fullSitePanel) { p.services.Services[4].State = api.ServiceFailed }, "service-down danger", false},
		"certificate": {func(p *fullSitePanel) { p.certs.Certificates[1].NotAfter = p.time.Add(-time.Hour) }, "certificate-expired danger", false},
		"no files":    {func(p *fullSitePanel) { p.broken["shop.example"] = api.SiteNoFiles }, "site-damaged danger", false},
		"cut off": {func(p *fullSitePanel) {
			p.broken["shop.example"], p.state.Attention = api.SiteCutOff, "x"
		}, "site-unfinished danger", false},
		"PostgreSQL is down":            {ofPostgres(func(one *api.ServiceState) { one.State = api.ServiceFailed }), "service-down danger", false},
		"PostgreSQL stopped":            {ofPostgres(func(one *api.ServiceState) { one.State = api.ServiceStopped }), "service-down danger", false},
		"PostgreSQL hangs in its start": {ofPostgres(func(one *api.ServiceState) { one.State, one.Since = api.ServiceStarting, one.Since.Add(-time.Hour) }), "service-down danger", false},
		"PostgreSQL is turned off":      {ofPostgres(func(one *api.ServiceState) { one.State = api.ServiceOff }), "service-off warning", false},
		"PostgreSQL will not start":     {ofPostgres(func(one *api.ServiceState) { one.Disabled = true }), "service-disabled warning", false},
		"PostgreSQL has no unit":        {ofPostgres(func(one *api.ServiceState) { one.State = api.ServiceMissing }), "service-missing danger", false},
		"PostgreSQL is an old program":  {ofPostgres(func(one *api.ServiceState) { one.OldSince, one.OldReason = one.Since, "no room" }), "service-old-program warning", false},
		"PostgreSQL without its data": {func(p *fullSitePanel) {
			p.state.Drift = []string{"the data of PostgreSQL are missing in /var/lib/simple-panel/postgresql/x"}
		}, "site-differs warning", true},
		"a broken program":     {func(p *fullSitePanel) { p.programs[0].State = api.ProgramBroken }, "program-broken danger", false},
		"a paused program":     {func(p *fullSitePanel) { p.programs[0].State = api.ProgramPaused }, "program-paused warning", false},
		"a stopped program":    {func(p *fullSitePanel) { p.programs[0].State = api.ProgramOff }, "program-stopped danger", false},
		"a missing program":    {func(p *fullSitePanel) { p.programs = nil }, "program-differs danger", false},
		"Redis is down":        {func(p *fullSitePanel) { p.redis[0].State = api.ServiceFailed }, "redis-down danger", false},
		"Redis is full":        {func(p *fullSitePanel) { p.redis[0].Refusing = true }, "redis-full danger", false},
		"a missing Redis":      {func(p *fullSitePanel) { p.redis = nil }, "redis-differs danger", false},
		"a failed cron job":    {func(p *fullSitePanel) { p.cron.Jobs[0].Last.ExitCode = 3 }, "cron-failed danger", true},
		"a killed cron job":    {func(p *fullSitePanel) { p.cron.Jobs[0].Last.Signal = 9 }, "cron-failed danger", true},
		"no cron job starts":   {func(p *fullSitePanel) { p.cron.Problem = "cron does not run" }, "cron-stopped danger", true},
		"a job that was due":   {func(p *fullSitePanel) { p.cron.Jobs[0].Missed = p.time.Add(-time.Hour) }, "cron-stopped warning", true},
		"a problem with a job": {func(p *fullSitePanel) { p.cron.Jobs[0].Problem = "bad unit" }, "cron-stopped danger", true},
		"a failed backup":      {func(p *fullSitePanel) { p.place.Error = "no room" }, "backup-failed warning", true}, // see TestSitesWithoutABackup
		"a difference":         {func(p *fullSitePanel) { p.state.Drift = []string{"php.log is missing"} }, "site-differs warning", true},
		"other settings":       {func(p *fullSitePanel) { p.state.Applied = "x" }, "site-differs warning", true},
		"a warning":            {func(p *fullSitePanel) { p.state.Warnings = []string{"The target is loose."} }, "site-attention warning", true},
		"attention":            {func(p *fullSitePanel) { p.state.Attention = "It cannot reach its target." }, "site-attention warning", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // each case looks at a server of its own in many states
			p := newFullSitePanel(t)
			tt.change(p)
			for _, owner := range []bool{false, true} {
				r := p.siteReport(p.site.Spec.Domain, owner)
				if r.ExitCode() != 1 || r.Problems[0].Key+" "+r.Problems[0].Level != tt.want {
					t.Errorf("owner: %v: %+v, exit code %d", owner, r.Problems, r.ExitCode())
				}
				for _, problem := range r.Problems { // a backup can fail in both places
					if problem.Key != r.Problems[0].Key || problem.Site != "shop.example" {
						t.Errorf("owner: %v: also %+v", owner, problem)
					}
				}
			}
			all := p.serverReport()
			if name == "a failed backup" {
				if got := problemsOf(all); !slices.Equal(got, []string{"backup-failed warning The last backup of shop.example did not succeed"}) {
					t.Errorf("the server: %q", got)
				}
			} else if !tt.only && !slices.Equal(problemsOf(all), problemsOf(p.siteReport(p.site.Spec.Domain, false))) || tt.only && all.ExitCode() != 0 {
				t.Errorf("the server: %q", problemsOf(all))
			}
			p.wantSameReport(p.get("/"))
			p.wantNothingTakenForGone(p.coversOfSite())
		})
	}
}

// How a program has ended is said in the language of the page, also by a signal that has no name here.
func TestHowABrokenProgramHasEnded(t *testing.T) {
	const begin, end = "It ends with an error right after each start, or cannot be started. The last end was ", ". Its page shows what it has written."
	for want, last := range map[string]api.ProgramEnd{
		"with SIGKILL, which happens when it takes too much memory": {Signal: 9}, "with SIGSEGV": {Signal: 11}, "with signal 8": {Signal: 8},
		"with exit code 3": {ExitCode: 3}, "with exit code 127 (command not found)": {ExitCode: 127},
	} {
		p := newFullSitePanel(t)
		p.programs[0].State, p.programs[0].LastEnd = api.ProgramBroken, &last
		if r := p.serverReport(); len(r.Problems) != 1 || r.Problems[0].Text != begin+want+end {
			t.Errorf("%s: %+v", want, r.Problems)
		}
		other, err := anotherLanguage(t).HTML(lastEnd(last))
		if found := englishOn(response{body: string(other)}, "SIGKILL", "SIGSEGV"); err != nil || len(found) > 0 {
			t.Errorf("%s: %v, in English: %q", want, err, found)
		}
	}
}

// A job that has never left a record is not said to have run, whatever else is said about it.
func TestTheResultsOfCronJobsInTheReport(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(job *api.CronJobStatus, now time.Time)
		want   string
	}{
		"in order":              {func(*api.CronJobStatus, time.Time) {}, "succeeded"},
		"due, and no record":    {func(job *api.CronJobStatus, now time.Time) { job.Last, job.Missed = nil, now.Add(-time.Hour) }, "never"},
		"due":                   {func(job *api.CronJobStatus, now time.Time) { job.Missed = now.Add(-time.Hour) }, "succeeded"},
		"due before":            {func(job *api.CronJobStatus, now time.Time) { job.Before = now.Add(-time.Hour) }, "succeeded"},
		"nobody could look":     {func(job *api.CronJobStatus, _ time.Time) { job.Looked = false }, "succeeded"},
		"systemd has a problem": {func(job *api.CronJobStatus, _ time.Time) { job.Problem = "x" }, "no result"},
	} {
		p := newFullSitePanel(t)
		tt.change(&p.cron.Jobs[0], p.time)
		r := p.siteReport(p.site.Spec.Domain, false)
		if len(r.Sites) != 1 || len(r.Sites[0].CronJobs) != 1 || r.Sites[0].CronJobs[0].Result != tt.want {
			t.Errorf("%s: %+v, want %s", name, r.Sites, tt.want)
		}
		if len(r.Sites) == 1 && len(r.Sites[0].CronJobs) == 1 && r.Sites[0].CronJobs[0].Certain != (name == "in order") {
			t.Errorf("%s: certain is %v", name, r.Sites[0].CronJobs[0].Certain)
		}
		if says := slices.ContainsFunc(r.Skipped, func(one status.Missing) bool { return slices.Equal(one.Keys, []string{"cron-stopped"}) }); says != (name == "nobody could look" || name == "due before") {
			t.Errorf("%s: whether nobody could look: %v in %+v", name, says, r.Skipped)
		}
	}
}

// What is not known is said, with null in its place, and is never taken for a trouble or for none.
func TestWhatIsNotKnownAboutASite(t *testing.T) {
	for op, field := range map[string]string{
		api.OpProgramsStatus: "Programs", api.OpRedisStatus: "Redis", api.OpCronStatus: "CronJobs", api.OpTLSList: "Certificate", api.OpBackupList: "Backups",
		api.OpSiteUsage: "MemoryBytes", api.OpDiskUsage: "Disk", api.OpSiteStatus: "Differences", api.OpSiteCheck: "", api.OpServiceList: "",
	} {
		p := newFullSitePanel(t)
		p.silent[op] = true
		reports := map[string]status.Report{"root": p.siteReport(p.site.Spec.Domain, false), "owner": p.siteReport(p.site.Spec.Domain, true)}
		if op != api.OpSiteStatus { // which is only asked about one site
			reports["server"] = p.serverReport()
		}
		for who, r := range reports {
			if r.Status != status.Unknown || r.ExitCode() != 2 || len(r.Unknown) == 0 || len(r.Problems) > 0 {
				t.Errorf("%s, %s: exit code %d, %+v, %+v", op, who, r.ExitCode(), r.Unknown, r.Problems)
			}
			i := slices.IndexFunc(r.Sites, func(site status.Site) bool { return site.Domain == "shop.example" })
			if field != "" && !reflect.ValueOf(r.Sites[i]).FieldByName(field).IsNil() {
				t.Errorf("%s, %s: %s is %+v", op, who, field, r.Sites[i])
			}
			if data, err := json.Marshal(r); err != nil || strings.Contains(string(data), canary) {
				t.Errorf("%s, %s: the report has the error of the agent: %s", op, who, data)
			}
		}
	}
}

// What the panel lists and the server does not have any more is no active site without memory and backups.
func TestAReportSaysThatASiteIsNotThere(t *testing.T) {
	hour := func(p *fullSitePanel, n int) time.Time { return p.time.Add(time.Duration(n) * time.Hour) }
	for state, want := range map[string]string{"gone": status.SiteMissing, api.SiteNoFiles: status.SiteDamaged, api.SiteNoUser: status.SiteDamaged, api.SiteCutOff: "attention", api.SiteUnknown: status.NotSure, "": "active"} {
		p := newFullSitePanel(t)
		p.broken["shop.example"] = state
		left := []api.BackupSnapshot{{Place: api.BackupLocal, Time: hour(p, -30), Size: 3 << 20}, {Place: api.BackupRemote, Time: hour(p, -8), Size: 5 << 20}}
		if state == "gone" { // the agent knows none of its records then
			p.state = api.SiteState{}
			p.services.Services = slices.Delete(p.services.Services, 4, 5)
			p.backups.Deleted = []api.DeletedSite{{Domain: domain("else.example"), Newest: []api.BackupSnapshot{{Place: api.BackupLocal, Time: p.time, Size: 1}}}, {Domain: p.site.Spec.Domain, Newest: left}}
			before := p.agent
			p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
				answer, err := before(op, req, progress)
				if list, ok := answer.(api.BackupList); ok {
					one := list.Snapshots != nil
					for i := range list.Places {
						list.Places[i].Site, list.Places[i].Sites = nil, nil
					}
					if list.Snapshots = nil; one {
						list.Snapshots, list.Deleted = []api.BackupSnapshot{left[1], left[0]}, nil
					}
					answer = list
				}
				return answer, err
			})
		}
		for who, r := range map[string]status.Report{"server": p.serverReport(), "root": p.siteReport(p.site.Spec.Domain, false)} {
			site := r.Sites[slices.IndexFunc(r.Sites, func(site status.Site) bool { return site.Domain == "shop.example" })]
			if site.State != want || site.PHP == nil || len(r.Unknown) > 0 || (r.ExitCode() == 0) != (state == "") {
				t.Errorf("%q, %s: %+v, exit code %d, not known: %+v", state, who, site, r.ExitCode(), r.Unknown)
			}
			if site.BackupBytes == nil || *site.BackupBytes != 5<<20 {
				t.Errorf("%q, %s: the size of the last backup: %v", state, who, site.BackupBytes)
			}
			if state != "gone" {
				if site.MemoryBytes == nil || site.Programs == nil || site.CronJobs == nil || site.Backups[0].LastSuccess == nil {
					t.Errorf("%q, %s: what is there is missing: %+v", state, who, site)
				}
				continue
			}
			if site.MemoryBytes != nil || site.Tasks != nil || site.Programs != nil || site.Redis != nil || site.CronJobs != nil || site.Certificate != nil || site.PHP.State != nil || site.Differences != nil {
				t.Errorf("%s: a site that is not there has %+v", who, site)
			}
			for i, place := range site.Backups {
				if place.LastSuccess == nil || !place.LastSuccess.Equal(left[i].Time) || place.Name != left[i].Place {
					t.Errorf("%s: its backups: %+v", who, site.Backups)
				}
			}
			r.Sites = slices.DeleteFunc(r.Sites, func(site status.Site) bool { return site.Domain != "shop.example" })
			var text strings.Builder
			if r.Print(&text); strings.Contains(text.String(), "no backup yet") || strings.Contains(text.String(), "0 B") || !strings.Contains(text.String(), "missing") || !strings.Contains(text.String(), "23 Dec 2026, 02:") {
				t.Errorf("%s: %s", who, text.String())
			}
		}
	}
}

// Whether a program is paused can be unknown while everything else about it is known. That is neither a trouble nor well.
func TestAPauseThatNobodyKnows(t *testing.T) {
	p := newFullSitePanel(t)
	p.programs[0].PauseUnknown = true
	for who, r := range map[string]status.Report{"root": p.siteReport(p.site.Spec.Domain, false), "owner": p.siteReport(p.site.Spec.Domain, true), "server": p.serverReport()} {
		i := slices.IndexFunc(r.Sites, func(site status.Site) bool { return site.Domain == "shop.example" })
		one := r.Sites[i].Programs[0]
		if r.ExitCode() != 2 || len(r.Problems) > 0 || len(r.Unknown) != 1 || r.Unknown[0].What != "whether the program queue of shop.example is paused" || r.Unknown[0].Site != "shop.example" || one.State != status.NotSure || one.MemoryBytes == nil {
			t.Errorf("%s: exit code %d, %+v, %+v, %+v", who, r.ExitCode(), r.Problems, r.Unknown, one)
		}
	}
	page := p.get("/")
	wantText(t, "dashboard", page, "could not be checked", "whether the program queue of shop.example is paused")
	p.wantSameReport(page)
	p.wantRow(p.site, "Programs", "Not known right now : queue")
	wantText(t, "its page", p.get(pageOf(p.site, "queue")), "Not known right now", "restart it")
}

// Whoever reads the report of his site learns nothing about the server, another site or a password from it, whatever
// the agent says.
func TestTheUserOfASiteLearnsNothingAboutOthers(t *testing.T) {
	p := newFullSitePanel(t)
	leak := "nginx: /etc/nginx/simple-panel.d/other.example/" + canary
	p.state.Warnings = []string{leak}
	// As the agent writes them, see TestWhatIsAboutTheServerIsNamed there. The first ones are about files of the site and
	// its units, whose names follow from its own.
	user := p.site.Spec.User.String()
	mine := []string{"/etc/systemd/system/sp-fpm-" + user + ".service was changed", "/etc/simple-panel/nginx/sites/shop.example.conf was changed",
		"sp-reload-" + user + ".socket is not running, so the site cannot reload its PHP", "/var/log/simple-panel/sites/shop.example/php.log is missing", "/run/sp-fpm-" + user + "/fpm.sock is missing"}
	p.state.OfServer = []string{leak, "fs.protected_symlinks is 0, so a site can lead programs of others astray with links in shared directories such as /tmp", agent.LinkProblem(api.SiteLogDir),
		"/etc/ssh/sshd_config.d/01-simple-panel-sites.conf was changed", "the account " + user + " is open, although a key of the site itself could let somebody in: /etc/ssh/sshd_config.d/01-simple-panel-sites.conf was changed"}
	p.state.Drift = append(slices.Clone(mine), p.state.OfServer...)
	p.programs[0].State, p.programs[0].LastEnd = api.ProgramBroken, &api.ProgramEnd{At: p.time, ExitCode: 1}
	p.redis[0].State, p.redis[0].Problem = api.ServiceFailed, "It does not run. To see why, run on the server: sudo journalctl -u sp-redis-"+user+"-main.service"
	p.place.Error = leak
	p.cron.Problem, p.cron.Jobs[0].Problem = leak, leak
	p.cron.Jobs[0].Last.ExitCode, p.cron.Jobs[0].Last.Error = 1, "fork: no"
	for i := range p.backups.Places {
		p.backups.Places[i].Address, p.backups.Places[i].Error, p.backups.Places[i].CheckError = leak, leak, leak
		p.backups.Places[i].Failing = []api.BackupSite{{Domain: p.other.Spec.Domain, Error: leak}}
	}
	p.backups.Deleted = []api.DeletedSite{{Domain: domain("gone.example")}}
	p.services.Services[0].State, p.services.Services[5].State = api.ServiceFailed, api.ServiceFailed
	p.services.Services[4].OldSince, p.services.Services[4].OldReason = p.time, leak
	p.certs.Certificates[0].NotAfter, p.certs.Certificates[2].NotAfter = time.Time{}, time.Time{}
	p.status.SSH.Exceptions, p.status.Unguarded = []string{"SSH"}, []api.Unguarded{{About: api.UnguardedKernel, What: "sites can open sockets of unusual kinds"}, {About: api.UnguardedName, What: "an unusual name"}}
	// While a restore is cut off, that is said and not that there is no backup.
	for _, attention := range []string{"", leak} {
		p.state.Attention = attention
		other := "backup-failed"
		if delete(p.broken, "shop.example"); attention == "" {
			p.broken["shop.example"], other = api.SiteRestoring, "site-unfinished"
		}
		r := p.siteReport(p.site.Spec.Domain, true)
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		r.Print(&text)
		for _, never := range []string{canary, "other.example", "gone.example", "sudo", "nginx:", "sshd", "SSH", "MariaDB", "protected", "is a link", "unusual"} {
			if strings.Contains(string(data), never) || strings.Contains(text.String(), never) {
				t.Errorf("attention %q: he reads %q: %s\n%s", attention, never, data, text.String())
			}
		}
		// Paths are fine if they are those of his own site.
		for _, path := range regexp.MustCompile(`/(?:etc|var|run|usr)/[^\s",]+`).FindAllString(string(data)+text.String(), -1) {
			if !strings.Contains(path, user) && !strings.Contains(path, "shop.example") {
				t.Errorf("attention %q: he reads of %s", attention, path)
			}
		}
		if attention == "" && !slices.Equal(r.Sites[0].Differences, mine) {
			t.Errorf("his differences: %q", r.Sites[0].Differences)
		}
		for _, key := range []string{"cron-failed", "cron-stopped", other, "service-old-program", "redis-down", "program-broken"} {
			if !slices.ContainsFunc(r.Problems, func(p status.Problem) bool { return p.Key == key }) {
				t.Errorf("attention %q: he does not learn of %s: %q", attention, key, problemsOf(r))
			}
		}
		if data, err := json.Marshal(p.siteReport(p.site.Spec.Domain, false)); err != nil || !strings.Contains(string(data), canary) {
			t.Errorf("root does not read all of it: %s, %v", data, err)
		}
	}
	// If only the server differs, that is a matter of its administrator: a protection that is off is nothing for whoever has
	// taken over the site.
	only := newFullSitePanel(t)
	only.state.Drift, only.state.OfServer = p.state.OfServer, p.state.OfServer
	if r := only.siteReport(p.site.Spec.Domain, true); r.ExitCode() != 0 || len(r.Unknown) > 0 || r.Sites[0].Differences == nil || len(r.Sites[0].Differences) > 0 {
		t.Errorf("only the server differs, and he reads %+v", r)
	}
	if r := only.siteReport(p.site.Spec.Domain, false); r.ExitCode() != 1 || len(r.Problems) != 1 || r.Problems[0].Key != "site-differs" || len(r.Sites[0].Differences) != len(p.state.OfServer) {
		t.Errorf("only the server differs, and root reads %+v", r)
	}
	// The same for the rules for his network.
	only = newFullSitePanel(t)
	before, err := json.Marshal(only.siteReport(p.site.Spec.Domain, true))
	if err != nil {
		t.Fatal(err)
	}
	only.status.NetworkProblem = "the rules could not be loaded"
	// The agent says it about the site as well, see TestTheFilesOfASite there.
	only.state.Warnings = []string{"It is not certain what this site reaches in the network, because the rules could not be loaded."}
	only.state.OfServer = only.state.Warnings
	if after, err := json.Marshal(only.siteReport(p.site.Spec.Domain, true)); err != nil || string(after) != string(before) {
		t.Errorf("he learns that the rules are missing: %s, %v, before: %s", after, err, before)
	}
	if r := only.siteReport(p.site.Spec.Domain, false); r.ExitCode() != 1 || len(r.Problems) != 1 || r.Problems[0].Text != only.state.Warnings[0] {
		t.Errorf("root does not read it: %q", problemsOf(r))
	}
	// And for the files that bind his site to the rules, which are among its own.
	for _, what := range []string{" is missing", " was changed"} {
		only.state.Drift = []string{"/etc/systemd/system/sp-site-" + user + ".slice.d/" + api.NetworkDropIn + what}
		if after, err := json.Marshal(only.siteReport(p.site.Spec.Domain, true)); err != nil || string(after) != string(before) {
			t.Errorf("he learns that his site could start without the rules: %s, %v", after, err)
		}
		r := only.siteReport(p.site.Spec.Domain, false)
		if i := slices.IndexFunc(r.Problems, func(p status.Problem) bool { return p.Key == "site-differs" }); i < 0 || strings.Contains(r.Problems[i].Text, "all sites") || !slices.Equal(r.Sites[0].Differences, only.state.Drift) {
			t.Errorf("root reads %q, %q", problemsOf(r), r.Sites[0].Differences)
		}
	}
	// Nor does root get the commands of programs and cron jobs, which can have passwords in them.
	p = newFullSitePanel(t)
	for _, r := range []status.Report{p.serverReport(), p.siteReport(p.site.Spec.Domain, false)} {
		if data, err := json.Marshal(r); err != nil || strings.Contains(string(data), canary) {
			t.Errorf("%s, %v", data, err)
		}
	}
}

// A site can have its report made all the time, which must leave the agent to others.
func TestTheReportOfASiteAsksLittleAtOnce(t *testing.T) {
	p := newFullSitePanel(t)
	before, now, most := p.agent, 0, 0
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		p.mu.Lock()
		now++
		most = max(most, now)
		p.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		answer, err := before(op, req, progress)
		p.mu.Lock()
		now--
		p.mu.Unlock()
		return answer, err
	})
	p.siteReport(p.site.Spec.Domain, true)
	if most > lookByOwner {
		t.Errorf("%d questions at once", most)
	}
	for op, n := range p.asked {
		if n != 1 {
			t.Errorf("%s was asked %d times", op, n)
		}
	}
}

// An agent that says nothing, for example because the site has stopped a process that it waits for, does not hold up the
// report for longer than the caller waits.
func TestAReportEnds(t *testing.T) {
	p := newFullSitePanel(t)
	before, release := p.agent, make(chan struct{})
	t.Cleanup(func() { close(release) })
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteStatus || op == api.OpCronStatus || op == api.OpRedisStatus {
			<-release
		}
		return before(op, req, progress)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	r, err := SiteReport(ctx, p.reportDeps(), p.site.Spec.Domain, true)
	if err != nil || r.ExitCode() != 2 || len(r.Unknown) < 3 || time.Since(began) > 5*time.Second {
		t.Errorf("after %s: %+v, %v", time.Since(began), r, err)
	}
}

func TestReportOfTheServer(t *testing.T) {
	p := newFullSitePanel(t)
	p.status.SSH.Passwords, p.status.Panel = true, domain("panel.example")
	p.updates.Pending = []api.Update{{Name: "a", Source: api.SourceSecurity}, {Name: "b", Source: api.SourceNginx}}
	r := p.serverReport()
	if r.Status != status.OK || r.About != status.AboutServer || !r.Time.Equal(p.time) || len(r.Sites) != 2 {
		t.Errorf("%+v", r)
	}
	s := r.Server
	if s.Agent != status.Running || s.Panel != testVersion || s.Address != "https://panel.example" || *s.MemoryBytes != 4000<<20 || *s.MemoryFree != 1000<<20 || len(s.Disks) != 1 || len(s.Services) != 4 || *s.Updates.Pending != 2 || *s.Updates.Security != 1 ||
		*s.RebootNeeded || len(s.Backups.Places) != 2 || s.Versions["nginx"] != "1.28.0" || len(s.Recommendations) != 1 || s.Recommendations[0].Key != sshAdvice {
		t.Errorf("%+v", s)
	}
	for _, site := range r.Sites {
		if last := site.Backups[0].LastSuccess; (last == nil) != (site.Domain == "other.example") {
			t.Errorf("the last backup of %s: %v", site.Domain, last)
		}
		// As for one site alone.
		if n := site.BackupBytes; site.Domain == "other.example" && n != nil || site.Domain == "shop.example" && (n == nil || *n != 5<<20) {
			t.Errorf("the size of %s: %v", site.Domain, n)
		}
	}
	// What somebody has hidden is not here either. The command forgets nothing.
	if err := p.Store.HideAdvice(t.Context(), sshAdvice, "accepted"); err != nil {
		t.Fatal(err)
	}
	if r := p.serverReport(); len(r.Server.Recommendations) != 0 {
		t.Errorf("hidden: %+v", r.Server.Recommendations)
	}
	p.status.SSH.Passwords = false
	p.serverReport()
	if hidden, err := p.Store.HiddenAdvice(t.Context()); err != nil || hidden[sshAdvice] == "" {
		t.Errorf("the command has changed something: %v, %v", hidden, err)
	}
}

// The report of a site leaves out others at several places, one behind the other. Each works alone.
func TestEachBarrierForTheUserOfASiteWorksAlone(t *testing.T) {
	r := status.Report{About: "shop.example", Problems: []status.Problem{{Key: "certificate-expired", Text: "x", Command: "sudo x"}, {Key: "redis-full", Text: canary}, {Key: "backup-failed", Text: canary}}}
	withholdFrom(&r)
	if r.Problems[0].Text != "x" || r.Problems[0].Command != "" || strings.Contains(fmt.Sprint(r.Problems), canary) {
		t.Errorf("%+v", r.Problems)
	}

	mine, other := domain("shop.example"), domain("other.example")
	h := &health{
		Check:        &api.SiteCheck{Sites: []api.CheckedSite{{Domain: other, State: api.SiteNoFiles}, {Domain: mine}}},
		Services:     &api.ServiceList{Services: []api.ServiceState{{ServiceRef: api.ServiceRef{Name: api.ServiceNginx}}, {ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &other}}, {ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &mine}}}},
		Certificates: &api.TLSList{Certificates: []api.UsedCertificate{{}, {Site: &other}, {Site: &mine}}},
		Server:       &api.ServerStatus{SSH: api.SSHStatus{Stale: true, Down: true}},
		Usage:        &api.DiskUsage{Uses: []api.DiskUse{{Name: other.String()}, {Name: mine.String()}, {Name: api.UseBackups}}},
	}
	h.onlyAbout(mine)
	if len(h.Usage.Uses) != 1 || h.Usage.Uses[0].Name != mine.String() {
		t.Errorf("%+v", h.Usage)
	}
	if len(h.Check.Sites) != 1 || h.Check.Sites[0].Domain != mine || len(h.Services.Services) != 1 || *h.Services.Services[0].Site != mine || len(h.Certificates.Certificates) != 1 || *h.Certificates.Certificates[0].Site != mine {
		t.Errorf("%+v %+v %+v", h.Check.Sites, h.Services.Services, h.Certificates.Certificates)
	}
	for about, want := range map[string]int{"shop.example": 0, status.AboutServer: 2} {
		r := status.Report{About: about}
		if h.addTo(&r); len(r.Problems) != want {
			t.Errorf("the report about %s has %+v", about, r.Problems)
		}
	}
}

// Without the agent hardly anything is known, which is a trouble of its own. The report is complete nevertheless.
func TestReportWithoutTheAgent(t *testing.T) {
	p := newFullSitePanel(t)
	stopped, silent := p.reportDeps(), p.reportDeps()
	stopped.Agent = rpc.NewClient(filepath.Join(t.TempDir(), "none"))
	for state, d := range map[string]Deps{status.Stopped: stopped, status.NotSure: silent} {
		if state == status.NotSure { // it takes connections, and answers nothing
			for _, op := range opsOfReport {
				p.silent[op] = true
			}
		}
		r, err := ServerReport(t.Context(), d)
		if err != nil || r.Server.Agent != state || r.ExitCode() != 1 || !slices.Equal(problemsOf(r), []string{"agent-stopped danger " + r.Problems[0].Title}) || r.Problems[0].Command == "" || notify.CommandFor("agent-stopped", r.Problems[0].Command) != r.Problems[0].Command || len(r.Sites) != 2 {
			t.Fatalf("%s: %+v, %v", state, r, err)
		}
		if s := r.Server; s.MemoryBytes != nil || s.Load != nil || s.Services != nil || s.Updates != nil || s.Backups != nil || s.RebootNeeded != nil || s.Disks != nil || s.Versions != nil {
			t.Errorf("%s: %+v", state, s)
		}
		// Each thing that is null because of that is named.
		var named []string
		for _, unknown := range r.Unknown {
			named = append(named, unknown.What)
		}
		for _, what := range []string{"the disks", "the services", "the updates", "the backups", "the certificates", "the files of the panel", "the firewall", "the sites", "the configuration of nginx", "the settings of the server",
			"the load, the memory, and whether the server has to be restarted", "who can log in over SSH", "which versions are installed", "how much memory the sites use", "what the sites take of the disks",
			"the programs of shop.example", "the Redis of shop.example", "how the cron jobs of shop.example ran"} {
			if !slices.Contains(named, what) {
				t.Errorf("%s: nobody says that %s is not known: %q", state, what, named)
			}
		}
		for _, owner := range []bool{false, true} {
			r, err = SiteReport(t.Context(), d, p.site.Spec.Domain, owner)
			code := map[bool]int{false: 1, true: 2}[owner] // he learns only that hardly anything is known
			if err != nil || r.ExitCode() != code || len(r.Unknown) < 7 || r.Sites[0].State != "active" || r.Sites[0].PHP == nil || len(r.Problems) > 0 == owner {
				t.Errorf("%s, owner: %v: %+v, %v", state, owner, r, err)
			}
		}
	}
}

// notInMails are the commands that a mail leaves out, with the reason.
var notInMails = map[string]string{
	"sudo kill ":                     "it has the number of a process, and whoever has taken over the panel could write that of another one",
	"sudo systemctl enable ":         "only a page has it, or it is about the mails",
	"sudo simple-panel notify setup": "no mail is about the mails",
	"sudo simple-panel notify test":  "no mail is about the mails",
	"sudo simple-panel ssh confirm":  "it is advice",
}

// Each command that the panel shows is one that a mail has, too, or somebody has decided that it does not. That it has
// it for the right key is for wantSameReport.
func TestTheMailsKnowAllCommands(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, path := range append(paths, "../../cmd/simple-panel/status.go") {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			literal, ok := n.(*ast.BasicLit)
			if !ok {
				return true
			}
			command, err := strconv.Unquote(literal.Value)
			if err != nil || !strings.HasPrefix(command, "sudo ") {
				return true
			}
			found++
			known := func(key string) bool { return notify.CommandFor(key, command) != "" }
			if notInMails[command] == "" && !slices.ContainsFunc(slices.Collect(maps.Keys(status.Keys)), known) {
				t.Errorf("%s: no mail has the command %q, see commands in package notify", path, command)
			}
			return true
		})
	}
	if found < 15 {
		t.Errorf("only %d commands", found)
	}
}

// Several troubles with the same key are told apart by what they are about, or the second one would be no news.
func TestTroublesWithTheSameKeyHaveNames(t *testing.T) {
	p := newServerPanel(t)
	p.status.SSH.Exceptions = []string{"one", "two"}
	for _, about := range []string{api.UnguardedKernel, api.UnguardedPorts, api.UnguardedModule, api.UnguardedName, api.UnguardedStart} {
		p.status.Unguarded = append(p.status.Unguarded, api.Unguarded{About: about, What: about + " x"})
	}
	p.status.NetworkProblem, p.status.NetworkWaited = "no", "a.example"
	var got []string
	for _, problem := range p.serverReport().Problems {
		got = append(got, problem.Key+" "+strings.Join(problem.Names, "+"))
	}
	slices.Sort(got)
	if want := []string{"kernel-guard kernel x+ports x", "kernel-guard module x", "kernel-guard name x", "kernel-guard start x", "network-rules rules", "network-waited a.example", "ssh-exceptions one+two"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

// What a site reaches is in the report.
func TestTheNetworkInTheReport(t *testing.T) {
	p := newFullSitePanel(t)
	name := p.site.Spec.Domain
	line := func(r status.Report) string {
		t.Helper()
		var text strings.Builder
		r.Print(&text)
		m := regexp.MustCompile(`(?m)^  Network +(.*)$`).FindStringSubmatch(text.String())
		if m == nil {
			t.Fatalf("no line about the network:\n%s", text.String())
		}
		return m[1]
	}
	closed := p.networks[name.String()]
	for _, c := range []struct {
		when       string
		network    *api.NetworkSpec
		server     api.ServerStatus
		silent     bool
		root, user string
	}{
		{"all is well", closed, api.ServerStatus{}, false, "closed, 2 exceptions", "closed by its settings, 2 exceptions"},
		{"no exceptions", &api.NetworkSpec{}, api.ServerStatus{}, false, "closed", "closed by its settings"},
		{"the rules are missing", closed, api.ServerStatus{NetworkProblem: "no nft"}, false, "closed by its settings, 2 exceptions", "closed by its settings, 2 exceptions"},
		{"another site does not start", closed, api.ServerStatus{NetworkProblem: "these sites do not start: other.example", NetworkInPlace: true, NetworkIdle: "other.example"}, false, "closed, 2 exceptions", "closed by its settings, 2 exceptions"},
		{"nobody has looked", closed, api.ServerStatus{NetworkUnknown: true}, false, "closed by its settings, 2 exceptions", "closed by its settings, 2 exceptions"},
		{"no answer about the rules", closed, api.ServerStatus{}, true, "closed by its settings, 2 exceptions", "closed by its settings, 2 exceptions"},
		{"the site is being changed", nil, api.ServerStatus{}, false, "not known", "not known"},
	} {
		p.networks[name.String()], p.status, p.silent[api.OpServerStatus] = c.network, c.server, c.silent
		root, user := p.siteReport(name, false), p.siteReport(name, true)
		if line(root) != c.root || line(user) != c.user {
			t.Errorf("%s: root reads %q and the user %q, want %q and %q", c.when, line(root), line(user), c.root, c.user)
		}
		if code := map[bool]int{true: 2}[c.silent]; root.ExitCode() != code || user.ExitCode() != code { // nobody can tell whether the databases answer
			t.Errorf("%s: that is taken for a trouble: %q, %q", c.when, problemsOf(root), problemsOf(user))
		}
		all := p.serverReport()
		i := slices.IndexFunc(all.Sites, func(site status.Site) bool { return site.Domain == name.String() })
		if got := all.Sites[i].Network; (got == nil) != (c.network == nil) || got != nil && got.Certain != (root.Sites[0].Network != nil && root.Sites[0].Network.Certain) {
			t.Errorf("%s: the report of the server has %+v", c.when, got)
		}
	}
}
