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
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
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
		"SSH cannot read its files":            func() { p.status.SSH = api.SSHStatus{Broken: true, ShutOut: p.status.SSH.ShutOut} },
		"nobody knows who gets into the sites": func() { p.status.SSH.ShutOut, p.status.SSH.ShutOutUnknown = nil, true },
		"SSH is not clear": func() {
			p.status.SSH = api.SSHStatus{Unclear: true, ShutOut: p.status.SSH.ShutOut}
		},
		"SSH is not clear, with exceptions": func() {
			p.status.SSH = api.SSHStatus{Unclear: true, Exceptions: []string{"Match User x"}, ShutOut: p.status.SSH.ShutOut}
		},
		"the rules for the network were not looked at": func() {
			p.status.NetworkProblem, p.status.NetworkLoose, p.status.NetworkWaited, p.status.NetworkUnknown = "", "", "", true
		},
		"the disks do not answer": func() { p.status.Disks = nil },
		"one disk does not answer": func() {
			p.status.Disks, p.status.UnknownDisks = nil, []string{"/"}
		},
		"no firewall":               func() { p.firewall = api.FirewallStatus{} },
		"the firewall is off":       func() { p.firewall.Active = false },
		"no word about its policy":  func() { p.firewall.Incoming = "" },
		"no backups":                func() { p.backups = api.BackupList{} },
		"a backup runs":             func() { p.backups.Running, p.backups.NextLater, p.backups.Next = true, true, time.Time{} },
		"no answer about the timer": func() { p.backups.NextUnknown, p.backups.Next = true, time.Time{} },
		"a backup after some time off": func() {
			p.backups.Running, p.backups.NextLater, p.backups.Next, p.status.Started = true, true, time.Time{}, p.time.Add(-time.Minute)
		},
		"half a look at the files": func() { p.files.Problems, p.files.Notes, p.files.Unclear = nil, nil, true },
		"files are looked at":      func() { p.files = api.FileList{Looking: true} },
		"nginx cannot be tested":   func() { p.nginx = api.NginxCheck{Unknown: "It takes too long."} },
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

// wantTheSameAboutEachSite compares what is said about a site alone with what is said about it among all others. Nobody
// must be told by one of them that something is urgent, or is there at all, and by the other one that it is not.
func (p *serverPanel) wantTheSameAboutEachSite(state string, all status.Report) {
	p.t.Helper()
	sites, err := p.Store.Sites(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	isPlace := func(name string) bool { return name == api.BackupLocal || name == api.BackupRemote }
	for _, site := range sites {
		name := site.Spec.Domain.String()
		worst := func(levels map[string]string, key, level string) {
			if levels[key] != status.Danger {
				levels[key] = level
			}
		}
		among, alone, withPlace := map[string]string{}, map[string]string{}, false
		for _, problem := range all.Problems {
			switch ofSite := slices.Contains(problem.Names, name) && strings.HasPrefix(problem.Key, "backup-"); {
			case ofSite && slices.ContainsFunc(problem.Names, isPlace):
				withPlace = true // which has a problem of its own that the site alone does not have
			case ofSite, problem.Site == name:
				worst(among, problem.Key, problem.Level)
			}
		}
		r := p.siteReport(site.Spec.Domain, false)
		for _, problem := range r.Problems {
			if problem.Site == name {
				worst(alone, problem.Key, problem.Level)
			}
		}
		for key, level := range among {
			if alone[key] != level {
				p.t.Errorf("%s: %s of %s is %q among all sites, and alone %q", state, key, name, level, alone[key])
			}
		}
		for key, level := range alone {
			// These are only looked at for one site, see aboutState and aboutCronJobs.
			if among[key] == "" && key != "site-differs" && key != "site-attention" && !strings.HasPrefix(key, "cron-") && !(withPlace && strings.HasPrefix(key, "backup-")) {
				p.t.Errorf("%s: %s of %s is %q alone, and nothing among all sites: %q", state, key, name, level, problemsOf(all))
			}
		}
		for _, m := range append(slices.Clone(r.Unknown), r.Skipped...) {
			for _, key := range m.Keys {
				if alone[key] == "" && among[key] != "" {
					p.t.Errorf("%s: %s of %s is there among all sites, and not known alone: %+v", state, key, name, m)
				}
			}
		}
	}
}

// firstWord returns that of a key. Something else with the same one often takes the place of a problem, which is news.
func firstWord(key string) string {
	word, _, _ := strings.Cut(key, "-")
	return word
}

// wantNothingTakenForGone brings the server into each state in which a report says less, and wants every problem from
// before to be in it still, or among what can be there without anybody knowing. Whoever compares two reports, as the
// mails do, would take it for solved otherwise. more are other such states, which put everything back themselves.
func (p *serverPanel) wantNothingTakenForGone(more map[string]func() (undo func())) {
	p.t.Helper()
	before, was := p.serverReport(), p.lookedAt()
	p.wantTheSameAboutEachSite("at first", before)
	compare := func(state string) {
		p.t.Helper()
		after := p.serverReport()
		p.wantTheSameAboutEachSite(state, after)
		for _, problem := range before.Problems {
			still := slices.ContainsFunc(after.Problems, func(other status.Problem) bool {
				return other.Site == problem.Site && (other.Key == problem.Key || slices.Equal(other.Names, problem.Names) && (problem.Site != "" || len(problem.Names) > 0) && firstWord(problem.Key) == firstWord(other.Key))
			})
			can := after.CanHave(problem.Key, problem.Site)
			if problem.Key == "backup-failed" || problem.Key == "backup-lacks" { // it is about the server, and has the sites among its names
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
	// New certificates and another address are ordered.
	email, err := ident.ParseEmail("ola@example.com")
	if err != nil {
		p.t.Fatal(err)
	}
	ordered := []store.NewJob{{Op: api.OpTLSEmail, Title: "x", Payload: mustJSON(p.t, api.TLSEmail{Email: email})}}
	for _, site := range sites {
		ordered = append(ordered, store.NewJob{Op: api.OpTLSIssue, Title: "x", Payload: mustJSON(p.t, api.SiteRef{Domain: site.Spec.Domain})})
	}
	for _, job := range ordered {
		if _, err := p.Store.CreateJob(p.t.Context(), job, p.time); err != nil {
			p.t.Fatal(err)
		}
	}
	compare("certificates and another address are ordered")
	for range ordered {
		p.finish(store.JobSucceeded, "")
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

// Whatever is under way on a server where all is well is no trouble, however long it takes: a mail about it would be
// wrong, and so would be the dashboard.
func TestWhatIsUnderWayIsNoAlarm(t *testing.T) {
	job := func(p *fullSitePanel, op string, req any) {
		t.Helper()
		payload, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Store.CreateJob(t.Context(), store.NewJob{Op: op, Title: "x", Payload: payload}, p.time); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(p *fullSitePanel) {
		t.Helper()
		if _, err := p.Store.UpdateSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(*api.SiteSpec) {}, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		if _, err := p.startOldest(); err != nil {
			t.Fatal(err)
		}
	}
	email, err := ident.ParseEmail("ola@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// A restore turns the site off for as long as it takes.
	off := func(p *fullSitePanel) {
		p.services.Services[4].State, p.services.Services[4].Since = api.ServiceStopped, p.time.Add(-time.Hour)
		p.programs[0].State, p.redis[0].State = api.ProgramOff, api.ServiceStopped
	}
	for name, tt := range map[string]struct {
		change func(p *fullSitePanel)
		code   int // 2 if something is not known because of it
	}{
		"nothing": {func(*fullSitePanel) {}, 0},
		"the backup of every night": {func(p *fullSitePanel) {
			p.backups.Running, p.backups.NextLater, p.backups.Next = true, true, time.Time{}
		}, 0},
		"the first backup after some days without power": {func(p *fullSitePanel) {
			p.backups.Running, p.backups.NextLater, p.backups.Next, p.status.Started = true, true, time.Time{}, p.time.Add(-20*time.Minute)
			for i := range p.backups.Places {
				p.backups.Places[i].LastRun, p.backups.Places[i].LastSuccess = p.time.Add(-100*time.Hour), p.time.Add(-100*time.Hour)
			}
		}, 0},
		"an update installs MariaDB": {func(p *fullSitePanel) {
			p.updates.Busy, p.updates.Last = true, &api.UpdatesRun{Began: p.time, Running: true}
			p.services.Services[1].State, p.services.Services[1].Since = api.ServiceStopped, p.time.Add(-7*time.Minute)
		}, 0},
		"the first backup after some days without power is about to begin": {func(p *fullSitePanel) {
			p.backups.Next, p.status.Started = p.time.Add(25*time.Minute), p.time.Add(-3*time.Minute)
			for i := range p.backups.Places {
				p.backups.Places[i].LastRun, p.backups.Places[i].LastSuccess = p.time.Add(-100*time.Hour), p.time.Add(-100*time.Hour)
			}
		}, 0},
		"an update installs nginx, which is not there in between": {func(p *fullSitePanel) {
			p.updates.Busy, p.updates.Script = true, &api.PackageScript{Package: "nginx", Command: "dpkg", Since: p.time.Add(-time.Minute)}
			p.services.Services[0].State, p.services.Services[0].Since = api.ServiceMissing, time.Time{}
		}, 0},
		"all services restart": {func(p *fullSitePanel) {
			for i := range p.services.Services {
				p.services.Services[i].State, p.services.Services[i].Since = api.ServiceStarting, p.time.Add(-9*time.Minute)
			}
			p.redis[0].State = api.ServiceStarting
		}, 0},
		"the server and its agent have just started": {func(p *fullSitePanel) {
			p.status.Started, p.status.NetworkUnknown = p.time.Add(-time.Minute), true
			p.files = api.FileList{Looking: true}
			p.updates = api.UpdatesList{Unknown: "apt is still looking for them", Looking: true, Security: true, Soon: true, Sources: p.updates.Sources}
			p.settings.ClockSynced, p.settings.ClockKnown, p.settings.ClockSoon = false, false, true
			for i := range p.backups.Places {
				p.backups.Places[i].LastRun, p.backups.Places[i].LastSuccess = time.Time{}, time.Time{}
			}
		}, 2},
		"the panel changes a site": {apply, 0},
		"the panel restores a site": {func(p *fullSitePanel) {
			off(p)
			apply(p)
		}, 0},
		"root restores a site": {func(p *fullSitePanel) {
			off(p)
			p.broken["shop.example"] = api.SiteBusy
		}, 0},
		"a certificate is being ordered": {func(p *fullSitePanel) {
			p.certs.Certificates[1].SelfSigned = true
			job(p, api.OpTLSIssue, api.SiteRef{Domain: p.site.Spec.Domain})
		}, 0},
		"a site gets its first certificate": {func(p *fullSitePanel) {
			p.certs.Certificates[1] = api.UsedCertificate{Site: &p.site.Spec.Domain}
			apply(p)
		}, 0},
		"Let's Encrypt gets another address": {func(p *fullSitePanel) {
			p.status.Email, p.status.EmailPending = "ola@example.com", true
			job(p, api.OpTLSEmail, api.TLSEmail{Email: email})
		}, 0},
	} {
		p := newFullSitePanel(t)
		tt.change(p)
		if r := p.serverReport(); len(r.Problems) > 0 || r.ExitCode() != tt.code {
			t.Errorf("%s: exit code %d, %q, %+v", name, r.ExitCode(), problemsOf(r), r.Unknown)
		}
		if r := p.siteReport(p.site.Spec.Domain, false); len(r.Problems) > 0 {
			t.Errorf("%s: the site: %q", name, problemsOf(r))
		}
		p.wantSameReport(p.get("/"))
	}

	// None of it hides what has nothing to do with it, or what lasts for too long.
	for name, tt := range map[string]struct {
		change func(p *fullSitePanel)
		want   string
	}{
		"MariaDB has failed during an update": {func(p *fullSitePanel) {
			p.updates.Busy, p.services.Services[1].State = true, api.ServiceFailed
		}, "service-down"},
		"MariaDB does not come back": {func(p *fullSitePanel) {
			p.updates.Busy = true
			p.services.Services[1].State, p.services.Services[1].Since = api.ServiceStopped, p.time.Add(-11*time.Minute)
		}, "service-down"},
		"a job of a site only waits": {func(p *fullSitePanel) {
			p.services.Services[4].State = api.ServiceFailed
			if _, err := p.Store.UpdateSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(*api.SiteSpec) {}, "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
		}, "service-down"},
		"a certificate expires while it is ordered": {func(p *fullSitePanel) {
			p.certs.Certificates[1].NotAfter = p.time.Add(-time.Hour)
			job(p, api.OpTLSIssue, api.SiteRef{Domain: p.site.Spec.Domain})
		}, "certificate-expired"},
		"the certificate of another site is ordered": {func(p *fullSitePanel) {
			p.certs.Certificates[1].SelfSigned = true
			job(p, api.OpTLSIssue, api.SiteRef{Domain: p.other.Spec.Domain})
		}, "certificate-not-real"},
		"the timer is off while somebody makes a backup": {func(p *fullSitePanel) {
			p.backups.Running, p.backups.Next = true, time.Time{}
		}, "backup-unscheduled"},
		"nginx is gone, and an apt waits for an answer": {func(p *fullSitePanel) {
			p.updates.Busy = true
			p.services.Services[0].State, p.services.Services[0].Since = api.ServiceMissing, time.Time{}
		}, "service-missing"},
		"the backup after some days without power has failed": {func(p *fullSitePanel) {
			p.backups.Next, p.status.Started = p.time.Add(25*time.Minute), p.time.Add(-3*time.Hour)
			p.backups.Places[0].LastRun, p.backups.Places[0].LastSuccess = p.time.Add(-2*time.Hour), p.time.Add(-100*time.Hour)
		}, "backup-old"},
		"a backup that is too old, on a server that was on all the time": {func(p *fullSitePanel) {
			p.backups.Running, p.backups.NextLater, p.backups.Next = true, true, time.Time{}
			p.backups.Places[0].LastSuccess = p.time.Add(-90 * time.Hour)
		}, "backup-old"},
	} {
		p := newFullSitePanel(t)
		tt.change(p)
		if r := p.serverReport(); len(r.Problems) != 1 || r.Problems[0].Key != tt.want {
			t.Errorf("%s: %q, want %s", name, problemsOf(r), tt.want)
		}
	}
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
	// The same for the rules for the network, until a site is closed.
	p.status.NetworkProblem = "the kernel has none"
	if err := p.Store.HideAdvice(t.Context(), networkAdvice, "all-open"); err != nil {
		t.Fatal(err)
	}
	if r := p.serverReport(); r.ExitCode() != 0 || !r.CanHave("network-rules", "") {
		t.Errorf("%+v, %+v", r.Problems, r.Skipped)
	}
	p.status.NetworkClosed = true
	if r := p.serverReport(); len(r.Problems) != 1 || r.Problems[0].Key != "network-rules" {
		t.Errorf("%+v", r.Problems)
	}
}

// Every warning about a site is one of aboutOneSite, or does not depend on what the server has of it.
func TestWhatDependsOnASite(t *testing.T) {
	others := append([]string{"php-old"}, aboutSavedSites...)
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

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
