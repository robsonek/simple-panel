package web

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
)

// notOfASite are the keys of problems that no single site has.
var notOfASite = []string{
	"panel-stopped", "agent-stopped", "nginx-config", "service-replaced", "network-rules", "disk-full", "disk-growing", "reboot-needed", "clock", "kernel-guard",
	"ssh-exceptions", "ssh-old-config", "ssh-config", "ssh-down", "firewall-off", "firewall-open", "database-access",
	"backup-none", "backup-unscheduled", "backup-damaged", "backup-not-expiring", "backup-no-remote",
	"files-outdated", "files-changed", "files-attention", "email-pending", "notify-failed", "notify-stopped",
	"updates-unknown", "updates-off", "updates-overdue", "updates-held", "updates-failed", "updates-not-seen", "packages-broken", "packages-stuck", "repository",
}

// causes bring about each problem that shop.example can have. "" is a combination that no single key needs.
func causes() map[string]func(p *fullSitePanel) {
	service := func(state string) func(p *fullSitePanel) {
		return func(p *fullSitePanel) { p.services.Services[4].State = state }
	}
	program := func(state string) func(p *fullSitePanel) {
		return func(p *fullSitePanel) { p.programs[0].State = state }
	}
	certificate := func(ends time.Duration) func(p *fullSitePanel) {
		return func(p *fullSitePanel) { p.certs.Certificates[1].NotAfter = p.time.Add(ends) }
	}
	state := func(state string) func(p *fullSitePanel) {
		return func(p *fullSitePanel) { p.broken["shop.example"] = state }
	}
	return map[string]func(p *fullSitePanel){
		"service-down":    service(api.ServiceFailed),
		"service-off":     service(api.ServiceOff),
		"service-missing": service(api.ServiceMissing),
		"service-old-program": func(p *fullSitePanel) {
			p.services.Services[4].OldSince, p.services.Services[4].OldReason = p.time, "x"
		},
		// A whole place that has failed for days has the sites among its names.
		"backup-old": func(p *fullSitePanel) {
			p.place.Error = "x"
			for i := range p.backups.Places {
				p.backups.Places[i].Own = &api.PlaceItself{LastSuccess: p.time.Add(-100 * time.Hour), Error: "x", Whole: true}
			}
		},
		"backup-failed": func(p *fullSitePanel) { p.place.Error = "x" },
		"backup-lacks": func(p *fullSitePanel) {
			p.place.Error, p.place.Lacks, p.place.LastSaved = "x", []string{"shop"}, p.time.Add(-time.Hour)
		},
		"certificate-missing":  func(p *fullSitePanel) { p.certs.Certificates[1].NotAfter = time.Time{} },
		"certificate-expired":  certificate(-time.Hour),
		"certificate-ends":     certificate(time.Hour),
		"certificate-not-real": func(p *fullSitePanel) { p.certs.Certificates[1].SelfSigned = true },
		"site-missing":         state("gone"),
		"site-damaged":         state(api.SiteNoFiles),
		"site-unfinished":      state(api.SiteCutOff),
		"site-unknown":         state(api.SiteUnknown),
		"site-failed": func(p *fullSitePanel) {
			p.applies()
			p.finish(store.JobFailed, "no")
		},
		"site-differs":    func(p *fullSitePanel) { p.state.Drift = []string{"php.log is missing"} },
		"site-attention":  func(p *fullSitePanel) { p.state.Warnings = []string{"The target is loose."} },
		"ssh-sites":       func(p *fullSitePanel) { p.status.SSH.ShutOut = []ident.Domain{p.site.Spec.Domain} },
		"php-old":         func(p *fullSitePanel) { p.time = time.Date(2029, 1, 2, 0, 0, 0, 0, time.UTC) },
		"cron-failed":     func(p *fullSitePanel) { p.cron.Jobs[0].Last.ExitCode = 3 },
		"cron-stopped":    func(p *fullSitePanel) { p.cron.Problem = "cron does not run" },
		"redis-down":      func(p *fullSitePanel) { p.redis[0].State = api.ServiceFailed },
		"redis-full":      func(p *fullSitePanel) { p.redis[0].Refusing = true },
		"redis-almost":    func(p *fullSitePanel) { p.redis[0].Refuse, p.redis[0].UsedBytes = true, p.redis[0].LimitBytes-1 },
		"redis-differs":   func(p *fullSitePanel) { p.redis = nil },
		"program-broken":  program(api.ProgramBroken),
		"program-stopped": program(api.ProgramOff),
		"program-paused":  program(api.ProgramPaused),
		"program-differs": func(p *fullSitePanel) { p.programs = nil },
		"": func(p *fullSitePanel) { // the dashboard has one warning about both
			p.place.Error, p.place.Lacks, p.place.LastSaved = "x", []string{"shop"}, p.time.Add(-100*time.Hour)
			p.place.LastSuccess = p.time.Add(-100 * time.Hour)
		},
	}
}

func (p *fullSitePanel) applies() {
	p.t.Helper()
	if _, err := p.Store.UpdateSite(p.t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(*api.SiteSpec) {}, "x", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
}

// saysNothing takes shop.example out of all that the agent says, but for the list of the sites.
func (p *fullSitePanel) saysNothing() {
	p.services.Services = slices.DeleteFunc(slices.Clone(p.services.Services), func(one api.ServiceState) bool { return one.Site != nil && *one.Site == p.site.Spec.Domain })
	p.certs.Certificates = slices.DeleteFunc(slices.Clone(p.certs.Certificates), func(one api.UsedCertificate) bool { return one.Site != nil && *one.Site == p.site.Spec.Domain })
	p.status.SSH.ShutOut = slices.DeleteFunc(slices.Clone(p.status.SSH.ShutOut), func(one ident.Domain) bool { return one == p.site.Spec.Domain })
	p.programs, p.redis, p.state, p.cron, p.place = nil, nil, api.SiteState{}, api.CronStatus{Zone: "UTC"}, api.BackupSite{Domain: p.site.Spec.Domain}
}

// aboutShop returns the keys of what a report has about shop.example, also among the names of a warning about backups.
func aboutShop(r status.Report) (keys []string) {
	for _, problem := range r.Problems {
		if problem.Site == "shop.example" || problem.Site == "" && slices.Contains(problem.Names, "shop.example") {
			keys = append(keys, problem.Key)
		}
	}
	return keys
}

// A site at which nobody looks right now is not well because of that. Whatever somebody was told about it is still there
// then, or among what can be there. Otherwise a mail would call it solved. It is only over once the site is deleted.
//
// This goes through all keys that there are and all states of a site. A new key belongs into causes or notOfASite.
func TestNoKeyOfASiteIsLostWithIt(t *testing.T) {
	all := causes()
	for key := range status.Keys {
		if (all[key] != nil) == slices.Contains(notOfASite, key) {
			t.Errorf("%s has to be in one of causes and notOfASite", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(all)) {
		if key != "" && status.Keys[key] == "" {
			t.Errorf("there is no key %q", key)
			continue
		}
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			p := newFullSitePanel(t)
			all[key](p)
			d := p.site.Spec.Domain
			reports := map[string]func() status.Report{"the server": p.serverReport, "the site": func() status.Report { return p.siteReport(d, false) }}
			before := map[string][]string{}
			for about, report := range reports {
				before[about] = aboutShop(report())
			}
			if got := slices.Concat(before["the server"], before["the site"]); key != "" && !slices.Contains(got, key) || len(got) == 0 {
				t.Fatalf("it has only %q", got)
			}
			compare := func(state string) {
				t.Helper()
				for about, report := range reports {
					r := report()
					has := aboutShop(r)
					for _, was := range before[about] {
						if !r.CanHave(was, "shop.example") && !slices.ContainsFunc(has, func(is string) bool { return is == was || notify.Becomes(was, is) }) {
							t.Errorf("%s: the report of %s takes %s for solved: %q, %+v", state, about, was, has, r.Skipped)
						}
					}
				}
			}
			// inEachState compares with the agent in each state, with and without what it says about the site otherwise.
			// complete is whether nobody can tell anything about a site that has no trouble either.
			inEachState := func(what string, complete bool) {
				t.Helper()
				const silent = "not said"
				for _, state := range append(valuesNextTo(t, "site.go", "SiteBusy"), "gone", silent) {
					if state == api.SiteComplete && !complete {
						continue
					}
					for _, nothing := range []bool{false, true} {
						was, full := p.lookedAt(), *p
						p.broken, p.silent[api.OpSiteCheck] = map[string]string{"shop.example": state}, state == silent
						if nothing {
							p.saysNothing()
						}
						compare(fmt.Sprintf("%s, state %q, and the agent says nothing else either: %v", what, state, nothing))
						p.has(was)
						p.programs, p.redis, p.state, p.cron, p.place = full.programs, full.redis, full.state, full.cron, full.place
						delete(p.silent, api.OpSiteCheck)
					}
				}
			}
			inEachState("no job", false)
			// The server was off for days, and makes up for the backup now. Until that has ended, nothing is too old.
			for _, whole := range []bool{false, true} {
				was := p.lookedAt()
				p.status.Started, p.backups.Running, p.backups.Places = p.time.Add(-time.Minute), true, slices.Clone(p.backups.Places)
				for i := range p.backups.Places {
					p.backups.Places[i].LastRun = p.time.Add(-99 * time.Hour)
					p.backups.Places[i].Own = &api.PlaceItself{LastSuccess: p.time.Add(-100 * time.Hour), Whole: whole}
					if whole { // the last run before that
						p.backups.Places[i].Own.Error = "x"
					}
				}
				if compare(fmt.Sprint("the server was off, and the places had failed: ", whole)); slices.Contains(aboutShop(p.serverReport()), "backup-old") {
					t.Error("the server was off, and its places are too old")
				}
				p.has(was)
			}
			for op, order := range map[string]func() error{
				"a change": func() error { p.applies(); return nil },
				"a restore": func() error {
					_, err := p.Store.RestoreSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), api.SiteRestore{Site: d}, "x", 0, p.time)
					return err
				},
				"a deletion": func() error {
					_, err := p.Store.DeleteSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), "x", 0, p.time)
					return err
				},
			} {
				if err := order(); err != nil {
					t.Fatal(err)
				}
				inEachState(op+" waits", true)
				job, err := p.startOldest()
				if err != nil {
					t.Fatal(err)
				}
				inEachState(op+" runs", true)
				if err := p.Store.FinishJob(t.Context(), job.ID, store.JobFailed, "no", p.time); err != nil {
					t.Fatal(err)
				}
				inEachState(op+" has failed", false)
			}
			if _, err := p.Store.DeleteSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
			p.saysNothing()
			r := p.serverReport()
			if has := aboutShop(r); len(has) > 0 {
				t.Errorf("it is deleted, and still has %q", has)
			}
			for _, was := range before["the server"] {
				if r.CanHave(was, "shop.example") {
					t.Errorf("it is deleted, and nobody ever learns that %s is over: %+v", was, r.Skipped)
				}
			}
		})
	}
}
