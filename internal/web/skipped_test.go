package web

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
)

// valuesNextTo returns all constants of package api that are declared together with this one, so that a new one is not
// forgotten in a test.
func valuesNextTo(t *testing.T, path, name string) (values []string) {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), "../api/"+path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range parsed.Decls {
		block, ok := decl.(*ast.GenDecl)
		if !ok || block.Tok != token.CONST {
			continue
		}
		found, all := false, []string(nil)
		for _, spec := range block.Specs {
			spec := spec.(*ast.ValueSpec)
			found = found || spec.Names[0].Name == name
			if len(spec.Values) == 0 {
				continue
			}
			if literal, ok := spec.Values[0].(*ast.BasicLit); ok && literal.Kind == token.STRING {
				value, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				all = append(all, value)
			}
		}
		if found {
			return all
		}
	}
	t.Fatalf("%s is not in %s", name, path)
	return nil
}

// lookedAt is what the agent of a test answers.
type lookedAt struct {
	status   api.ServerStatus
	services api.ServiceList
	updates  api.UpdatesList
	backups  api.BackupList
	certs    api.TLSList
	files    api.FileList
	firewall api.FirewallStatus
	nginx    api.NginxCheck
	broken   map[string]string
}

func (p *serverPanel) lookedAt() lookedAt {
	return lookedAt{p.status, p.services, p.updates, p.backups, p.certs, p.files, p.firewall, p.nginx, p.broken}
}

func (p *serverPanel) has(l lookedAt) {
	p.status, p.services, p.updates, p.backups, p.certs, p.files, p.firewall, p.nginx, p.broken = l.status, l.services, l.updates, l.backups, l.certs, l.files, l.firewall, l.nginx, l.broken
}

// withoutSites takes out what the agent does not say about sites that are off or not there.
func (p *serverPanel) withoutSites() {
	p.services.Services = slices.DeleteFunc(slices.Clone(p.services.Services), func(one api.ServiceState) bool { return one.Site != nil })
	p.certs.Certificates = slices.DeleteFunc(slices.Clone(p.certs.Certificates), func(one api.UsedCertificate) bool { return one.Site != nil })
}

// coversOf are states of the server in which a report says less than otherwise, although nothing was solved.
func (p *serverPanel) coversOf() map[string]func() {
	covers := map[string]func(){
		"packages are being installed": func() {
			p.updates.Busy, p.updates.Script, p.updates.Unfinished, p.updates.Unmet, p.updates.Last = true, nil, nil, false, &api.UpdatesRun{Began: p.time, Running: true}
		},
		"a script that nobody can tell": func() {
			p.updates.Busy, p.updates.Script, p.updates.Unfinished, p.updates.Unmet = true, nil, nil, false
		},
		"nobody knows where the repositories are": func() {
			p.updates.Sources = slices.Clone(p.updates.Sources)
			for i := range p.updates.Sources {
				p.updates.Sources[i] = api.UpdateSource{Name: p.updates.Sources[i].Name, Auto: true, Altered: "/etc/apt/x.sources"}
			}
		},
		"no updates by themselves": func() { p.updates.Off = []string{"a timer does not run"} },
		"no security updates":      func() { p.updates.Security = false },
		"the server has restarted": func() {
			p.status.Started = p.time.Add(-time.Minute)
			p.updates.Soon = p.updates.Tried.IsZero()
		},
		"SSH cannot read its files": func() { p.status.SSH = api.SSHStatus{Broken: true} },
		"SSH is not clear": func() {
			p.status.SSH = api.SSHStatus{Unclear: true}
		},
		"SSH is not clear, with exceptions": func() {
			p.status.SSH = api.SSHStatus{Unclear: true, Exceptions: []string{"Match User x"}}
		},
		"the disks do not answer": func() { p.status.Disks = nil },
		"one disk does not answer": func() {
			p.status.Disks, p.status.UnknownDisks = nil, []string{"/"}
		},
		"no firewall":            func() { p.firewall = api.FirewallStatus{} },
		"the firewall is off":    func() { p.firewall.Active = false },
		"no backups":             func() { p.backups = api.BackupList{} },
		"files are looked at":    func() { p.files = api.FileList{Looking: true} },
		"nginx cannot be tested": func() { p.nginx = api.NginxCheck{Unknown: "It takes too long."} },
		"old programs are not known": func() {
			p.services.Services, p.services.OldUnknown = slices.Clone(p.services.Services), true
			for i := range p.services.Services {
				p.services.Services[i].OldSince = time.Time{}
			}
		},
	}
	for _, looking := range []bool{true, false} {
		covers[fmt.Sprint("the updates are not known, looking: ", looking)] = func() {
			p.updates.Unknown, p.updates.Looking = "apt says no", looking
			p.updates.Kept, p.updates.Held, p.updates.KeptSince, p.updates.Overdue, p.updates.OverdueSince, p.updates.Unmet = nil, nil, time.Time{}, nil, time.Time{}, false
		}
	}
	for _, state := range valuesNextTo(p.t, "server.go", "ServiceStarting") {
		if state == api.ServiceRuns {
			continue
		}
		covers["services are "+state] = func() {
			p.services.Services = slices.Clone(p.services.Services)
			for i := range p.services.Services {
				p.services.Services[i].State, p.services.Services[i].Since = state, p.time
			}
		}
	}
	for _, state := range append(valuesNextTo(p.t, "site.go", "SiteBusy"), "gone") {
		if state == api.SiteComplete {
			continue
		}
		covers["sites are "+state] = func() {
			sites, err := p.Store.Sites(p.t.Context())
			if err != nil {
				p.t.Fatal(err)
			}
			p.broken = map[string]string{}
			for _, site := range sites {
				p.broken[site.Spec.Domain.String()] = state
			}
			p.withoutSites()
		}
	}
	return covers
}

// wantNothingTakenForGone brings the server into each state in which a report says less, and wants every problem from
// before to be in it still, or among what can be there without anybody knowing. Whoever compares two reports, as the
// mails do, would take it for solved otherwise. more are other such states, which put everything back themselves.
func (p *serverPanel) wantNothingTakenForGone(more map[string]func() (undo func())) {
	p.t.Helper()
	before, was := p.serverReport(), p.lookedAt()
	compare := func(state string) {
		p.t.Helper()
		after := p.serverReport()
		for _, problem := range before.Problems {
			still := slices.ContainsFunc(after.Problems, func(other status.Problem) bool {
				return other.Site == problem.Site && (other.Key == problem.Key || slices.Equal(other.Names, problem.Names) && notify.Becomes(problem.Key, other.Key))
			})
			can := after.CanHave(problem.Key, problem.Site)
			if problem.Key == "backup-failed" { // it is about the server, and has the sites among its names
				can = can || !slices.ContainsFunc(problem.Names, func(name string) bool { return !after.CanHave(problem.Key, name) })
			}
			if !still && !can {
				p.t.Errorf("%s: nobody says that %s of %q can still be there: %+v, %+v", state, problem.Key, problem.Site, after.Unknown, after.Skipped)
			}
		}
	}
	covers := p.coversOf()
	for _, state := range slices.Sorted(maps.Keys(covers)) {
		covers[state]()
		compare(state)
		p.has(was)
	}
	for _, state := range slices.Sorted(maps.Keys(more)) {
		undo := more[state]()
		compare(state)
		undo()
	}

	sites, err := p.Store.Sites(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	change := func(enabled bool) {
		for _, site := range sites {
			latest, err := p.Store.SiteByID(p.t.Context(), site.ID)
			if err != nil {
				p.t.Fatal(err)
			}
			if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, latest.Version(), func(spec *api.SiteSpec) { spec.Enabled = enabled }, "x", 0, p.time); err != nil {
				p.t.Fatal(err)
			}
		}
	}
	change(true)
	for _, answers := range []bool{true, false} {
		p.silent[api.OpSiteCheck] = !answers
		compare(fmt.Sprint("sites are being changed, and the agent knows them: ", answers))
	}
	delete(p.silent, api.OpSiteCheck)
	for range sites {
		p.finish(store.JobSucceeded, "")
	}
	change(false)
	for range sites {
		p.finish(store.JobSucceeded, "")
	}
	before.Problems = slices.DeleteFunc(before.Problems, func(problem status.Problem) bool { return problem.Key == "site-failed" }) // which this has solved
	p.withoutSites()
	compare("the sites are turned off")
}

// coversOfSite are such states of the programs and the Redis of a site.
func (p *fullSitePanel) coversOfSite() map[string]func() func() {
	covers := map[string]func() func(){}
	programs := func(name string, change func(*api.ProgramStatus)) {
		covers[name] = func() func() {
			was := p.programs
			p.programs = slices.Clone(was)
			for i := range p.programs {
				change(&p.programs[i])
			}
			return func() { p.programs = was }
		}
	}
	redis := func(name string, change func(*api.RedisInstanceStatus)) {
		covers[name] = func() func() {
			was := p.redis
			p.redis = slices.Clone(was)
			for i := range p.redis {
				change(&p.redis[i])
			}
			return func() { p.redis = was }
		}
	}
	works := []string{api.ProgramRuns, api.ProgramFinishing, api.ProgramWaits, api.ProgramPausing}
	for _, state := range valuesNextTo(p.t, "programs.go", "ProgramBroken") {
		if !slices.Contains(works, state) {
			programs("programs are "+state, func(one *api.ProgramStatus) { one.State = state })
		}
	}
	programs("programs wait for a restore", func(one *api.ProgramStatus) { one.State, one.Restoring = api.ProgramOff, true })
	programs("nobody knows about a pause", func(one *api.ProgramStatus) {
		if one.State == api.ProgramPaused {
			one.State, one.PauseUnknown = api.ProgramRuns, true
		}
	})
	covers["the server has no program"] = func() func() {
		was := p.programs
		p.programs = nil
		return func() { p.programs = was }
	}
	for _, state := range valuesNextTo(p.t, "server.go", "ServiceStarting") {
		if state != api.ServiceRuns {
			redis("Redis is "+state, func(one *api.RedisInstanceStatus) { one.State = state })
		}
	}
	redis("Redis gives no answer", func(one *api.RedisInstanceStatus) {
		if one.State == api.ServiceRuns {
			one.UsedBytes, one.LimitBytes, one.Refusing = 0, 0, false
		}
	})
	covers["the server has no Redis"] = func() func() {
		was := p.redis
		p.redis = nil
		return func() { p.redis = was }
	}
	return covers
}

// The same for what a job of the panel is about to change or has not finished.
func TestWhatAJobIsAboutIsNotSolved(t *testing.T) {
	broken := func(p *fullSitePanel) { p.programs[0].State, p.redis[0].State = api.ProgramBroken, api.ServiceFailed }
	missing := func(p *fullSitePanel) { p.programs, p.redis = nil, nil }
	for name, tt := range map[string]struct {
		before func(*fullSitePanel)
		change func(*fullSitePanel) error
		jobs   int
	}{
		"both are deleted": {broken, func(p *fullSitePanel) error {
			_, err := p.Store.DeleteProgram(t.Context(), p.site.ID, p.lists().Version(), programName("queue"), "x", 0, p.time)
			if err == nil {
				_, err = p.Store.RemoveRedis(t.Context(), p.site.ID, p.instances().Version(), ident.RedisNames()[0], "x", 0, p.time)
			}
			return err
		}, 2},
		"both are applied": {missing, func(p *fullSitePanel) error {
			_, err := p.Store.ApplyPrograms(t.Context(), p.site.ID, p.lists().Version(), "x", 0, p.time)
			if err == nil {
				_, err = p.Store.ApplyRedis(t.Context(), p.site.ID, p.instances().Version(), "x", 0, p.time)
			}
			return err
		}, 2},
	} {
		p := newFullSitePanel(t)
		tt.before(p)
		before := p.serverReport()
		if len(before.Problems) != 2 {
			t.Fatalf("%s: %q", name, problemsOf(before))
		}
		if err := tt.change(p); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wanted := func(when string) {
			t.Helper()
			after := p.serverReport()
			for _, problem := range before.Problems {
				if !after.CanHave(problem.Key, problem.Site) && !slices.ContainsFunc(after.Problems, func(other status.Problem) bool { return other.Key == problem.Key }) {
					t.Errorf("%s, %s: nobody says that %s can still be there: %+v", name, when, problem.Key, after.Skipped)
				}
			}
		}
		wanted("while the jobs wait")
		for range tt.jobs {
			p.finish(store.JobFailed, "no")
		}
		wanted("after they have failed")
	}

	// Programs that only the server has. After a restore, the panel gets its lists from there.
	p := newFullSitePanel(t)
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		answer, err := before(op, req, progress)
		if check, ok := answer.(api.SiteCheck); ok {
			for i := range check.Sites {
				if check.Sites[i].Domain == p.other.Spec.Domain {
					check.Sites[i].Programs = []ident.ProgramName{programName("own")}
				}
			}
		}
		return answer, err
	})
	if r := p.serverReport(); len(r.Problems) != 1 || r.Problems[0].Key != "program-differs" {
		t.Fatalf("%q", problemsOf(r))
	}
	if _, err := p.Store.RestoreSite(t.Context(), p.other.ID, p.latest(p.other.ID).Version(), api.SiteRestore{Site: p.other.Spec.Domain}, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	if r := p.serverReport(); r.ExitCode() != 0 || !r.CanHave("program-differs", "other.example") {
		t.Errorf("%q, %+v", problemsOf(r), r.Skipped)
	}

	// The page of a site and its user.
	p = newFullSitePanel(t)
	p.state.Busy = true
	if r := p.siteReport(p.site.Spec.Domain, true); r.ExitCode() != 0 || !r.CanHave("site-differs", "shop.example") {
		t.Errorf("%+v, %+v", r.Problems, r.Skipped)
	}

	// A site whose creation has failed is not there, and that is all that is known about it.
	q := newServerPanel(t)
	if res := q.createSite("domain", "new.example"); res.isQuestion() {
		q.confirm(res)
	}
	q.finish(store.JobFailed, "no")
	q.broken["new.example"] = "gone"
	if r := q.serverReport(); !slices.Equal(problemsOf(r), []string{"site-failed danger new.example needs attention"}) || !r.CanHave("site-damaged", "new.example") || !r.CanHave("certificate-expired", "new.example") {
		t.Errorf("%q, %+v", problemsOf(r), r.Skipped)
	}
}

func (p *fullSitePanel) lists() store.ProgramList {
	p.t.Helper()
	list, err := p.Store.Programs(p.t.Context(), p.site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

func (p *fullSitePanel) instances() store.RedisList {
	p.t.Helper()
	list, err := p.Store.Redis(p.t.Context(), p.site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

// What was left out does not change what "simple-panel status" says about a server on which all is well: somebody who
// saves a setting is no alarm.
func TestAChangeIsNoAlarm(t *testing.T) {
	p := newFullSitePanel(t)
	if r := p.serverReport(); r.ExitCode() != 0 || len(r.Skipped) > 0 {
		t.Errorf("%+v", r)
	}
	if _, err := p.Store.UpdateSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(*api.SiteSpec) {}, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	for _, r := range []status.Report{p.serverReport(), p.siteReport(p.site.Spec.Domain, false), p.siteReport(p.site.Spec.Domain, true)} {
		if r.ExitCode() != 0 || len(r.Unknown) > 0 || !r.CanHave("program-broken", "shop.example") || !r.CanHave("site-damaged", "shop.example") || r.CanHave("program-broken", "other.example") || r.CanHave("disk-full", "") {
			t.Errorf("%s: %+v, %+v", r.About, r.Unknown, r.Skipped)
		}
	}
}

func (p *panel) latest(id int64) store.Site {
	p.t.Helper()
	site, err := p.Store.SiteByID(p.t.Context(), id)
	if err != nil {
		p.t.Fatal(err)
	}
	return site
}

// A clock that nobody sets is not better because somebody has hidden the advice.
func TestHiddenAdviceIsNotSolved(t *testing.T) {
	p := newServerPanel(t)
	p.settings.ClockSynced = false
	if r := p.serverReport(); !slices.Equal(problemsOf(r), []string{"clock warning " + r.Problems[0].Title}) {
		t.Fatalf("%q", problemsOf(r))
	}
	if err := p.Store.HideAdvice(t.Context(), clockAdvice, adviceAboutClock.State); err != nil {
		t.Fatal(err)
	}
	if r := p.serverReport(); r.ExitCode() != 0 || !r.CanHave("clock", "") {
		t.Errorf("%+v, %+v", r.Problems, r.Skipped)
	}
}

// Every warning about a site is one of aboutOneSite, or does not depend on what the server has of it.
func TestWhatDependsOnASite(t *testing.T) {
	others := []string{"php-old", "backup-failed"}
	for _, key := range append(slices.Clone(aboutOneSite), others...) {
		if status.Keys[key] == "" {
			t.Errorf("there is no key %q", key)
		}
	}
	for key := range status.Keys {
		for _, start := range []string{"site-", "program-", "redis-", "certificate-", "cron-", "service-"} {
			if len(key) > len(start) && key[:len(start)] == start && !slices.Contains(aboutOneSite, key) {
				t.Errorf("%s is not among them", key)
			}
		}
	}
	for _, key := range aboutWhatRuns {
		if !slices.Contains(aboutOneSite, key) {
			t.Errorf("%s only depends on whether a site is turned on", key)
		}
	}
}
