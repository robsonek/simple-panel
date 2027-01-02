package web

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// This is what "simple-panel status" says. It is made here, from the same warnings as the dashboard and the overview
// of a site, so that the command and the pages cannot say different things. It runs in a process of its own with the
// rights of the panel, so it also works while the web interface does not. It changes nothing.

const (
	// lookTimeout is for one question of the command to the agent. Unlike a page, it can wait.
	lookTimeout = 8 * time.Second

	// How many questions it asks at once: about the server, about one site for root, and about one for its user, who
	// can have it run all the time. The agent answers at most 64 at once, those of the pages included.
	lookAtServer = 16
	lookAtSite   = 4
	lookByOwner  = 2
)

// lookWait is lookTimeout, but for tests: a busy computer can take longer to answer than the command waits.
var lookWait = lookTimeout

// askedForStatus returns a server that has all that the warnings need, and no pages.
func askedForStatus(d Deps, atOnce int) *server {
	s := &server{Deps: d, agentTimeout: lookWait, agentRoom: make(chan struct{}, atOnce), now: time.Now}
	if d.Now != nil {
		s.now = d.Now
	}
	return s
}

// ServerReport says how the server and all sites are, for root. Of d, only the store, the agent and the log are
// needed. A store that cannot be read is an error, and an agent that does not answer is not.
func ServerReport(ctx context.Context, d Deps) (status.Report, error) {
	s := askedForStatus(d, lookAtServer)
	h, err := s.health(ctx)
	if err != nil {
		return status.Report{}, err
	}
	jobs, err := s.Store.AllCronJobs(ctx)
	if err != nil {
		return status.Report{}, err
	}
	r := status.Report{About: status.AboutServer, Time: s.now().UTC().Truncate(time.Second), Server: &status.Server{Panel: d.Version, Web: status.NotSure, Agent: s.agentState(ctx, h)}}

	var all sync.WaitGroup
	var versions *api.ServerVersions
	var usage *api.SiteUsages
	var versionsErr, usageErr error
	domains := []ident.Domain{}
	facts := make([]siteFacts, len(h.Sites))
	for i, site := range h.Sites {
		facts[i] = siteFacts{site: site, jobs: jobs[site.ID]}
		domains = append(domains, site.Spec.Domain)
		if len(facts[i].jobs.Jobs) > 0 {
			all.Go(func() { facts[i].askCron(ctx, s) })
		} else {
			facts[i].cron = &api.CronStatus{}
		}
	}
	ask(ctx, s, &all, api.OpServerVersions, struct{}{}, &versions, &versionsErr)
	ask(ctx, s, &all, api.OpSiteUsage, api.SiteUsageQuery{Sites: domains}, &usage, &usageErr)
	all.Wait()
	if versionsErr != nil {
		h.cannotCheck(texts.Of("unchecked.versions"), aboutAgent(versionsErr))
	} else {
		r.Server.Versions = versions.Versions
	}
	if usageErr != nil {
		h.cannotCheck(texts.Of("unchecked.memory_of_sites"), aboutAgent(usageErr))
	}
	for i := range facts {
		f := &facts[i]
		name := f.site.Spec.Name().String()
		if f.usage = usageOf(usage, f.site.Spec.Domain); usageErr == nil && f.usage == nil {
			h.cannotCheckAt(name, texts.Of("unchecked.memory_of", "site", name), inAgentLog)
		}
		if f.cron == nil {
			h.cannotCheckAt(name, texts.Of("unchecked.cron_of", "site", name), aboutAgent(f.cronErr), aboutCron...)
		}
		if h.Backups != nil && f.missing(h) {
			f.backups, f.size = backupsLeft(h.Backups, f.site.Spec.Domain)
		} else if h.Backups != nil {
			f.backups, f.size = backupsIn(h.Backups.Places, f.site.Spec.Domain), sizeIn(h.Backups.Places, f.site.Spec.Domain)
		}
		f.server = h.Server
		r.Sites = append(r.Sites, f.describe(h))
	}
	h.withoutAgent(r.Server.Agent)
	if h.Server == nil { // which has more than the disks, that the dashboard names
		h.cannotCheck(texts.Of("unchecked.load_and_memory"), notTold)
	}
	h.fillServer(r.Server)
	h.addTo(&r)
	r.Finish()
	return r, nil
}

// aboutCron are the warnings that need an answer about the cron jobs of a site.
var aboutCron = []string{"cron-failed", "cron-stopped"}

var notTold = texts.Of("unchecked.not_told")

// withoutAgent adds the trouble that the agent does not run, or gives no answer to anything. Pages say that only as the
// reason for each thing that they do not know.
func (h *health) withoutAgent(state string) {
	if state == status.Running {
		return
	}
	title, text := texts.Of("warnings.agent_stopped"), texts.Of("warnings.agent_stopped_text")
	if state == status.NotSure {
		title, text = texts.Of("warnings.agent_silent"), texts.Of("warnings.agent_silent_text")
	}
	h.warn(warning{Key: "agent-stopped", Names: []string{"simple-panel-agent.service"}, Kind: "danger", Title: title, Text: text,
		Command: "sudo systemctl restart simple-panel-agent.socket simple-panel-agent.service; sudo systemctl status simple-panel-agent.service"})
}

// agentState says whether the agent runs, from what it has answered.
func (s *server) agentState(ctx context.Context, h *health) string {
	switch {
	case h.Server != nil || h.Services != nil || h.Check != nil:
		return status.Running
	case s.Agent.Ping(ctx) != nil:
		return status.Stopped
	}
	return status.NotSure
}

// addTo adds the warnings and what is not known, for the server as on the dashboard: with SSH, which is on every page.
func (h *health) addTo(r *status.Report) {
	r.FirstNames = h.firstNames()
	warnings := h.Warnings
	if r.About == status.AboutServer {
		warnings = append(h.sshTroubles(), warnings...)
		h.Unchecked = append(h.Unchecked, h.NotKnown...)
	}
	slices.SortStableFunc(warnings, func(x, y warning) int { return severity(x) - severity(y) })
	for _, w := range warnings {
		p := w.problem()
		p.Hidden = h.hides(w)
		r.Problems = append(r.Problems, p)
	}
	r.Skipped = h.Skipped
	for _, unknown := range h.Unchecked {
		reason := strings.ReplaceAll(texts.InEnglish(unknown.Reason), "Load this page again", "Try it again")
		for i, what := range unknown.What {
			r.Unknown = append(r.Unknown, status.Missing{Site: unknown.Sites[i], What: texts.InEnglish(what), Reason: reason, Keys: unknown.Keys[i]})
		}
	}
}

// sshTroubles returns the warnings about SSH, and notes what is not known about it.
func (h *health) sshTroubles() (warnings []warning) {
	if h.Server == nil {
		h.cannotCheck(texts.Of("unchecked.ssh"), notTold, append(slices.Clone(aboutSSH), "ssh-sites")...)
		return nil
	}
	ssh := h.Server.SSH
	ssh.ShutOut = h.calledAll(ssh.ShutOut)
	switch {
	case ssh.Broken:
		warnings = append(warnings, warning{Key: "ssh-config", Kind: "warning", Title: texts.Of("warnings.ssh_unknown"), Text: texts.Of("warnings.ssh_broken")})
		h.skip("", "who can log in over SSH", "The SSH server cannot read its configuration.", aboutSSH...)
	case ssh.Unclear && len(ssh.Exceptions) == 0:
		h.cannotCheck(texts.Of("unchecked.ssh"), inAgentLog, aboutSSH...)
	case ssh.Unclear:
		h.skip("", "who can log in over SSH", "Not all of it is known.", aboutSSH...)
	}
	if ssh.ShutOutUnknown {
		h.cannotCheck(texts.Of("unchecked.ssh_of_sites"), inAgentLog, "ssh-sites")
	}
	return append(warnings, sshWarnings(ssh)...)
}

func known(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return new(t.UTC().Truncate(time.Second))
}

// atLeastZero returns a number that is not known if it is below 0.
func atLeastZero(n int64) *int64 {
	if n < 0 {
		return nil
	}
	return &n
}

func (h *health) fillServer(to *status.Server) {
	if s := h.Server; s != nil {
		if s.Panel != (ident.Domain{}) {
			to.Address = "https://" + s.Panel.String()
		}
		to.Started, to.CPUs, to.RebootNeeded = known(s.Started), &s.CPUs, new(s.Reboot != nil)
		if s.Load[0] >= 0 {
			to.Load = s.Load[:]
		}
		if s.MemoryMB > 0 {
			to.MemoryBytes, to.MemoryFree = new(int64(s.MemoryMB)<<20), new(int64(s.FreeMB)<<20)
		}
		for _, d := range s.Disks {
			disk := status.Disk{Path: d.Path, UsedBytes: d.Used, TotalBytes: d.Total, Percent: d.Percent}
			if total := d.Files + d.FreeFiles; total > 0 {
				disk.Files, disk.TotalFiles = &d.Files, &total
			}
			to.Disks = append(to.Disks, disk)
		}
	}
	if h.Services != nil {
		to.Services = []status.Service{}
		for _, one := range h.Services.Services {
			if one.Site == nil {
				to.Services = append(to.Services, status.Service{Name: one.Name, State: one.State})
			}
		}
	}
	if u := h.Updates; u != nil {
		to.Updates = &status.Updates{Looked: known(u.Tried)}
		if u.Unknown == "" && !u.Unmet && !u.Tried.IsZero() {
			security := 0
			for _, one := range u.Pending {
				if one.Source == api.SourceSecurity {
					security++
				}
			}
			to.Updates.Pending, to.Updates.Security = new(len(u.Pending)), &security
		}
	}
	if b := h.Backups; b != nil {
		to.Backups = &status.Backups{Next: known(b.Next), Places: []status.Place{}}
		for _, p := range b.Places {
			to.Backups.Places = append(to.Backups.Places, status.Place{Name: p.Name, LastSuccess: known(itself(p).LastSuccess), Failed: itself(p).Error != ""})
		}
	}
	for _, a := range h.Advice {
		to.Recommendations = append(to.Recommendations, status.Problem{Key: a.Key, Title: texts.InEnglish(a.Title), Text: texts.InEnglish(a.Why), Command: a.Command})
	}
}

func usageOf(all *api.SiteUsages, domain ident.Domain) *api.SiteUsage {
	if all == nil {
		return nil
	}
	if i := slices.IndexFunc(all.Sites, func(one api.SiteUsage) bool { return one.Domain == domain }); i >= 0 {
		return &all.Sites[i]
	}
	return nil
}

// backupsIn returns how the backups of a site go in each place, whether it was asked for alone or not.
func backupsIn(places []api.BackupPlace, domain ident.Domain) []status.Place {
	all := []status.Place{}
	for _, p := range places {
		place, of := status.Place{Name: p.Name}, p.Site
		if i := slices.IndexFunc(p.Sites, func(one api.BackupSite) bool { return one.Domain == domain }); of == nil && i >= 0 {
			of = &p.Sites[i]
		}
		if of != nil && of.Domain == domain {
			place.LastSuccess, place.Failed = known(lastSaved(*of)), of.Error != ""
		}
		all = append(all, place)
	}
	return all
}

// sizeIn returns how large the newest backup of a site is in any place, or 0. It is for places that were asked for all
// sites.
func sizeIn(places []api.BackupPlace, domain ident.Domain) int64 {
	var newest *api.BackupSnapshot
	for _, p := range places {
		for _, site := range p.Sites {
			if site.Domain == domain && site.Newest != nil && (newest == nil || site.Newest.Time.After(newest.Time)) {
				newest = site.Newest
			}
		}
	}
	if newest == nil {
		return 0
	}
	return newest.Size
}

// backupsLeft returns what backups there are of a site that the server does not have any more, and how large the newest
// one is, or 0. How the last attempt went is nothing that counts for it.
func backupsLeft(list *api.BackupList, domain ident.Domain) (places []status.Place, size int64) {
	snaps := list.Snapshots // if this site alone was asked for
	for _, d := range list.Deleted {
		if d.Domain == domain {
			snaps = append(slices.Clone(snaps), d.Newest...)
		}
	}
	places = []status.Place{}
	var newest *api.BackupSnapshot
	for _, p := range list.Places {
		place := status.Place{Name: p.Name}
		for i, snap := range snaps {
			if snap.Place != p.Name {
				continue
			}
			if place.LastSuccess == nil || snap.Time.After(*place.LastSuccess) {
				place.LastSuccess = known(snap.Time)
			}
			if newest == nil || snap.Time.After(newest.Time) {
				newest = &snaps[i]
			}
		}
		places = append(places, place)
	}
	if newest == nil {
		return places, 0
	}
	return places, newest.Size
}

// stateByTrouble is what a site is, whatever the last job of the panel says, if something is wrong with it on the server.
var stateByTrouble = map[string]string{"site-missing": status.SiteMissing, "site-damaged": status.SiteDamaged, "site-unfinished": string(store.SiteAttention), "site-unknown": status.NotSure}

func (f *siteFacts) missing(h *health) bool {
	return h.troubles[f.site.ID] != nil && h.troubles[f.site.ID].Missing
}

// siteFacts is what is known about a site besides the warnings.
type siteFacts struct {
	site    store.Site
	jobs    store.CronList
	cron    *api.CronStatus // nil if it is not known
	cronErr error
	usage   *api.SiteUsage
	backups []status.Place
	size    int64             // of the site in its last backup, or 0
	server  *api.ServerStatus // whether the rules for the network are in place; nil if that is not known or not to be told
}

func (f *siteFacts) askCron(ctx context.Context, s *server) {
	state, err := callAgent[api.CronStatus](ctx, s, api.OpCronStatus, api.SiteRef{Domain: f.site.Spec.Domain})
	if f.cronErr = err; err == nil {
		f.cron = &state
	}
}

// describe says how the site is. h has asked about it.
func (f *siteFacts) describe(h *health) status.Site {
	spec := f.site.Spec
	site := status.Site{Domain: spec.Name().String(), Kind: string(spec.Kind), State: string(f.site.Status()), Backups: f.backups, CronJobs: f.cronJobs()}
	if trouble := h.troubles[f.site.ID]; trouble != nil {
		site.State = stateByTrouble[trouble.Key]
	}
	if php := spec.PHP; php != nil {
		site.PHP = &status.PHP{Version: php.Version.String(), MemoryMB: php.MemoryMB, UploadMB: php.UploadMB, MaxSeconds: php.MaxExecSec, MaxInputVars: php.MaxInputVars, MaxRequests: php.MaxChildren}
		if h.Services != nil {
			for _, one := range h.Services.Services {
				if one.Name == api.ServicePHP && one.Site != nil && *one.Site == spec.Domain {
					site.PHP.State = new(one.State)
				}
			}
		}
	}
	if f.size > 0 {
		site.BackupBytes = &f.size
	}
	if f.missing(h) { // nothing of the rest is there
		site.CronJobs = nil
		return site
	}
	site.Disk = h.diskOf(spec.Domain)
	if u := f.usage; u != nil {
		site.MemoryBytes, site.MemoryLimitBytes, site.Tasks, site.TasksLimit = atLeastZero(u.MemoryBytes), atLeastZero(u.MemoryMost), atLeastZero(u.Tasks), atLeastZero(u.TasksMost)
	}
	if h.Certificates != nil {
		for _, cert := range h.Certificates.Certificates {
			if cert.Site != nil && *cert.Site == spec.Domain {
				site.Certificate = &status.Certificate{Ends: known(cert.NotAfter), Trusted: !cert.NotAfter.IsZero() && !cert.SelfSigned && !cert.NotForDomain}
			}
		}
	}
	site.Programs, site.Redis = h.programsIn(f.site), h.redisIn(f.site)
	site.Network = f.network(h)
	return site
}

// network returns what the server has as the settings for the network of the site, or nil if that is not known.
func (f *siteFacts) network(h *health) *status.Network {
	if h.Check == nil {
		return nil
	}
	i := slices.IndexFunc(h.Check.Sites, func(one api.CheckedSite) bool { return one.Domain == f.site.Spec.Domain })
	if i < 0 || h.Check.Sites[i].Network == nil {
		return nil
	}
	return &status.Network{Exceptions: h.Check.Sites[i].Network.Texts(), Certain: f.server != nil && !f.server.NetworkUnknown && networkBroken(*f.server) == ""}
}

// programsIn returns the programs that the server has for a site, or nil if that is not known.
func (h *health) programsIn(site store.Site) []status.Program {
	for _, all := range h.Programs {
		if all.site.ID != site.ID {
			continue
		}
		if all.silent != nil {
			return nil
		}
		programs := []status.Program{}
		for _, one := range all.server {
			program := status.Program{Name: one.Name.String(), State: one.State, Since: known(one.Since), Crashes: one.Crashes}
			if one.PauseUnknown {
				program.State = status.NotSure
			}
			if one.MemoryBytes > 0 {
				program.MemoryBytes = &one.MemoryBytes
			}
			programs = append(programs, program)
		}
		return programs
	}
	// The panel lists none, so nobody has asked how they are.
	if h.Check == nil || site.Status() == store.SiteWorking {
		return nil
	}
	programs := []status.Program{}
	for _, checked := range h.Check.Sites {
		if checked.Domain != site.Spec.Domain {
			continue
		}
		if checked.ProgramsUnknown {
			return nil
		}
		for _, name := range checked.Programs {
			programs = append(programs, status.Program{Name: name.String(), State: status.NotSure})
		}
	}
	return programs
}

// redisIn is programsIn for Redis.
func (h *health) redisIn(site store.Site) []status.Redis {
	instances := []status.Redis{}
	for _, all := range h.Redis {
		if all.Site.ID != site.ID {
			continue
		}
		if all.Unknown != nil {
			return nil
		}
		for _, one := range all.Instances {
			redis := status.Redis{Name: one.Name.String(), State: one.State, Refusing: one.Refusing}
			if answers(one) {
				redis.UsedBytes = &one.UsedBytes
				if one.LimitBytes > 0 {
					redis.LimitBytes = &one.LimitBytes
				}
			}
			instances = append(instances, redis)
		}
	}
	if site.Status() == store.SiteWorking && len(instances) == 0 {
		return nil
	}
	return instances
}

// cronResults are the values of status.CronJob.Result by the colour that the tab Cron gives to a run.
var cronResults = map[string]string{"status-green": status.CronSucceeded, "status-red": status.CronFailed, "status-blue": status.CronRunning,
	"status-orange": status.CronNoResult, "status-secondary": status.CronNever}

// cronJobs returns the jobs that the panel lists, with what the server knows about them, or nil without an answer.
func (f *siteFacts) cronJobs() []status.CronJob {
	if f.cron == nil {
		return nil
	}
	jobs := []status.CronJob{}
	for _, wanted := range f.jobs.Jobs {
		job := status.CronJob{ID: wanted.ID, Schedule: wanted.Schedule.String(), Enabled: wanted.Enabled, Result: status.CronNever}
		if state := f.cronJob(wanted.ID); state != nil {
			job.Result, job.Next = describeRun(*state, wanted.Command, time.UTC).Result, known(state.Next)
			job.Certain = state.Looked && state.Problem == "" && state.Missed.IsZero() && state.Before.IsZero()
			if last := state.Last; last != nil {
				job.Started, job.Ended = known(last.Start), known(last.End)
				if !last.End.IsZero() && last.Error == "" && last.Signal == 0 {
					job.ExitCode = &last.ExitCode
				}
			}
		}
		jobs = append(jobs, job)
	}
	return jobs
}

func (f *siteFacts) cronJob(id int64) *api.CronJobStatus {
	if i := slices.IndexFunc(f.cron.Jobs, func(one api.CronJobStatus) bool { return one.ID == id }); i >= 0 {
		return &f.cron.Jobs[i]
	}
	return nil
}

// ErrNotListed means that the panel has no such site.
var ErrNotListed = errors.New("the panel does not list this site. If it has just come to the server, for example from a backup, the panel takes it over once somebody opens the page Sites")

// calledOtherwise is ErrNotListed for a first name.
type calledOtherwise string

func (e calledOtherwise) Error() string        { return string(e) }
func (e calledOtherwise) Is(target error) bool { return target == ErrNotListed }

// SiteReport says how one site is: what the dashboard warns about, what the overview of the site does, and how its cron
// jobs and backups went. If owner is set, the user of the site reads it, who must not learn anything about the server or
// other sites from it.
func SiteReport(ctx context.Context, d Deps, domain ident.Domain, owner bool) (status.Report, error) {
	atOnce := lookAtSite
	if owner {
		atOnce = lookByOwner
	}
	s := askedForStatus(d, atOnce)
	find := s.siteCalled
	if owner { // its socket says the name by which the server knows it
		find = s.siteNamed
	}
	site, err := find(ctx, domain)
	if err != nil {
		return status.Report{}, err
	}
	if site == nil && !owner {
		if other, err := s.siteNamed(ctx, domain); err != nil {
			return status.Report{}, err
		} else if other != nil {
			return status.Report{}, calledOtherwise(fmt.Sprintf("the site %s is called %s now, so say that name", domain, other.Spec.Name()))
		}
	}
	if site == nil {
		return status.Report{}, ErrNotListed
	}
	r := status.Report{About: site.Spec.Name().String(), Time: s.now().UTC().Truncate(time.Second)}
	h, f, err := s.healthOf(ctx, *site)
	if err != nil {
		return status.Report{}, err
	}
	if !owner {
		h.hidden = s.loadHidden(ctx)
		h.withoutAgent(s.agentState(ctx, h))
		if server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{}); err == nil {
			f.server = &server
		}
	}
	s.aboutState(ctx, h, *site, &f, owner)
	s.aboutCronJobs(h, &f.siteFacts)
	h.aboutSiteBackups(*site, s.now())
	slices.SortStableFunc(h.Warnings, func(x, y warning) int { return severity(x) - severity(y) })

	described := f.describe(h)
	if described.Differences = f.differences; owner {
		described.Differences = f.own
	}
	r.Sites = []status.Site{described}
	h.addTo(&r)
	if owner {
		withholdFrom(&r)
	}
	r.Finish()
	return r, nil
}

// oneSite is what only the report about a single site has.
type oneSite struct {
	siteFacts
	state       api.SiteState
	stateErr    error
	differences []string // nil if they are not known
	own         []string // those of them that the user of the site gets to read
}

// healthOf is health for one site alone: it only knows that one, and warns of nothing else.
func (s *server) healthOf(ctx context.Context, site store.Site) (*health, oneSite, error) {
	domain, name := site.Spec.Domain, site.Spec.Name().String()
	h, f := &health{Sites: []store.Site{site}}, oneSite{siteFacts: siteFacts{site: site}}
	var err error
	if f.jobs, err = s.Store.CronJobs(ctx, site.ID); err != nil {
		return nil, f, err
	}
	redis, err := s.Store.Redis(ctx, site.ID)
	if err != nil {
		return nil, f, err
	}
	programs, err := s.Store.Programs(ctx, site.ID)
	if err != nil {
		return nil, f, err
	}
	if h.pending, err = s.Store.PendingJobs(ctx, api.OpTLSIssue); err != nil {
		return nil, f, err
	}
	var all sync.WaitGroup
	var usage *api.SiteUsages
	problems := make([]error, 7)
	// How long the server has been running decides how urgent something is. No more of it is told here.
	ask(ctx, s, &all, api.OpServerStatus, struct{}{}, &h.Server, &problems[6])
	ask(ctx, s, &all, api.OpServiceList, struct{}{}, &h.Services, &problems[0])
	ask(ctx, s, &all, api.OpBackupList, api.BackupQuery{Site: &domain}, &h.Backups, &problems[1])
	ask(ctx, s, &all, api.OpTLSList, struct{}{}, &h.Certificates, &problems[2])
	ask(ctx, s, &all, api.OpSiteCheck, struct{}{}, &h.Check, &problems[3])
	ask(ctx, s, &all, api.OpSiteUsage, api.SiteUsageQuery{Sites: []ident.Domain{domain}}, &usage, &problems[4])
	ask(ctx, s, &all, api.OpDiskUsage, api.DiskUsageQuery{Site: &domain}, &h.Usage, &problems[5])
	questions := []siteQuestion{
		{ask: func(ctx context.Context) { f.askCron(ctx, s) }, late: func(err error) { f.cronErr = err }},
		{ask: func(ctx context.Context) {
			f.state, f.stateErr = callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: domain})
		}, late: func(err error) { f.stateErr = err }},
	}
	questions = append(questions, s.askRedis(h, map[int64]store.RedisList{site.ID: redis})...)
	questions = append(questions, s.askPrograms(h, map[int64]store.ProgramList{site.ID: programs})...) // also if the panel lists none
	s.askAboutSites(ctx, &all, questions)
	all.Wait()
	for i, about := range []struct {
		what texts.Text
		keys []string
	}{{texts.Of("unchecked.php_runs"), aboutServices}, {texts.Of("unchecked.backups"), []string{"backup-failed"}}, {texts.Of("unchecked.certificate"), aboutCertificates}, {texts.Of("unchecked.site"), aboutSites},
		{texts.Of("unchecked.memory_of_site"), nil}, {texts.Of("unchecked.disk_of_site"), nil}} {
		if problems[i] != nil {
			h.cannotCheckAt(name, about.what, aboutAgent(problems[i]), about.keys...)
		}
	}
	if problems[6] != nil {
		h.cannotCheckAt(name, texts.Of("unchecked.database_answers"), aboutAgent(problems[6]), databaseSilent)
	}
	h.aboutSilence(&site) // before nothing about MariaDB is left
	h.onlyAbout(domain)
	if f.usage = usageOf(usage, domain); f.usage == nil && problems[4] == nil {
		h.cannotCheckAt(name, texts.Of("unchecked.memory_of_site"), inAgentLog)
	}
	if f.cron == nil {
		h.cannotCheckAt(name, texts.Of("unchecked.cron"), noAnswer(f.cronErr), aboutCron...)
	}
	h.aboutServices(s.now())
	h.aboutCertificates(s.now())
	h.aboutSites(s.now())
	if h.Backups != nil {
		if f.backups = backupsIn(h.Backups.Places, domain); f.missing(h) {
			f.backups, _ = backupsLeft(h.Backups, domain)
		}
		if len(h.Backups.Snapshots) > 0 {
			f.size = h.Backups.Snapshots[0].Size
		}
	}
	h.aboutRedis()
	h.aboutPrograms()
	return h, f, nil
}

// onlyAbout takes out what the agent has told about the server and about other sites.
func (h *health) onlyAbout(domain ident.Domain) {
	other := func(site *ident.Domain) bool { return site == nil || *site != domain }
	if h.Services != nil {
		h.Services.Services = slices.DeleteFunc(h.Services.Services, func(one api.ServiceState) bool { return other(one.Site) })
	}
	if h.Certificates != nil {
		h.Certificates.Certificates = slices.DeleteFunc(h.Certificates.Certificates, func(one api.UsedCertificate) bool { return other(one.Site) })
	}
	if h.Check != nil {
		h.Check.Sites = slices.DeleteFunc(h.Check.Sites, func(one api.CheckedSite) bool { return one.Domain != domain })
	}
	if h.Usage != nil {
		h.Usage = &api.DiskUsage{Uses: slices.DeleteFunc(h.Usage.Uses, func(u api.DiskUse) bool { return u.Name != domain.String() })}
	}
}

// inReport is for a warning that only the report about a single site has, which stays English. No page shows it: the
// overview and the tabs of the site have their own words.
func inReport(words string) texts.Text { return texts.Verbatim(words) }

// aboutState adds what the overview of a site says about it. Its Redis and its programs are among the other warnings.
// Whoever has taken over a site must not learn here that a protection against him is off. So owner leaves out
// differences and warnings that are only about the server, and those that say that the site could start without the rules for
// the network.
func (s *server) aboutState(ctx context.Context, h *health, site store.Site, f *oneSite, owner bool) {
	name := site.Spec.Name().String()
	if f.stateErr != nil {
		h.cannotCheckAt(name, texts.Of("unchecked.differences"), noAnswer(f.stateErr), "site-differs", "site-attention")
		return
	}
	if f.state.Busy {
		h.skip(name, "how the server differs from the panel", "The site is being changed right now.", "site-differs", "site-attention")
	}
	said := slices.ContainsFunc(h.Warnings, func(w warning) bool { return strings.HasPrefix(w.Key, "site-") })
	view := s.describeState(ctx, site, f.state, nil)
	if !f.state.Busy && f.state.Attention == "" && f.state.Exists {
		f.differences, f.own = append([]string{}, f.state.Drift...), []string{}
		for _, text := range f.state.Drift {
			if !slices.Contains(f.state.OfServer, text) && !(owner && strings.Contains(text, "/"+api.NetworkDropIn)) {
				f.own = append(f.own, text)
			}
		}
	}
	switch orange := view.Class == "status-orange" || view.Class == "status-red"; {
	case len(view.Drift) > 0 && len(f.own) > 0:
		h.warn(warning{Key: "site-differs", Site: name, Kind: "warning", Title: inReport(name + " is not as the panel has left it"), Text: inReport("The differences are listed below. To apply its settings again on its page puts that right.")})
	case len(view.Drift) > 0 && owner:
	case len(view.Drift) > 0:
		h.warn(warning{Key: "site-differs", Site: name, Kind: "warning", Title: inReport("The server is not as the panel has left it"), Text: inReport("The differences are listed below. They are about the server, and count for all sites.")})
	case view.Others:
		h.warn(warning{Key: "site-differs", Site: name, Kind: "warning", Title: inReport(name + " has other settings on the server than in the panel"), Text: texts.Sentences(view.Text...)})
	case orange && !said && site.Status() != store.SiteWorking:
		h.warn(warning{Key: "site-attention", Site: name, Kind: "warning", Title: inReport(name + " needs attention"), Text: texts.Sentences(view.Text...)})
	}
	for _, text := range f.state.Warnings {
		if owner && slices.Contains(f.state.OfServer, text) {
			continue
		}
		h.warn(warning{Key: "site-attention", Site: name, Kind: "warning", Title: inReport("Something about " + name + " needs attention"), Text: texts.Verbatim(text)})
	}
}

// aboutCronJobs warns of what is red on the tab Cron.
func (s *server) aboutCronJobs(h *health, f *siteFacts) {
	if f.cron == nil {
		return
	}
	name := f.site.Spec.Name().String()
	if f.cron.Problem != "" && len(f.jobs.Jobs) > 0 && f.site.Spec.Enabled {
		h.warn(warning{Key: "cron-stopped", Site: name, Kind: "danger", Title: inReport("No cron job of " + name + " starts at its time"), Text: texts.Verbatim(sentenceEnd(f.cron.Problem))})
	}
	for _, job := range f.cronJobs() {
		wanted, state := f.jobs.Jobs[slices.IndexFunc(f.jobs.Jobs, func(one api.CronJob) bool { return one.ID == job.ID })], f.cronJob(job.ID)
		if state == nil || job.Result == status.CronRunning {
			h.skip(name, "the cron job "+job.Schedule+" of "+name, "It runs right now, or is not on the server yet.", aboutCron...)
		}
		if state == nil || !wanted.Enabled {
			continue
		}
		if !state.Looked && job.Result != status.CronRunning {
			h.skip(name, "whether the cron job "+job.Schedule+" of "+name+" has missed a start", "The last run was cut off, or cron does not run, or the server does not say it.", "cron-stopped")
		}
		if !state.Before.IsZero() && state.Missed.IsZero() && job.Result != status.CronFailed && job.Result != status.CronRunning {
			h.skip(name, "whether the cron job "+job.Schedule+" of "+name+" has missed a start",
				"It was due again at "+cronTime(state.Before, time.UTC)+", and no run is recorded. Cron was started or the jobs were written after that, so it is not known why.", "cron-stopped")
		}
		title := func(what string) texts.Text {
			return inReport("The cron job " + job.Schedule + " of " + name + " " + what)
		}
		number := []string{strconv.FormatInt(job.ID, 10)}
		if state.Problem != "" {
			h.warn(warning{Key: "cron-stopped", Site: name, Names: number, Kind: "danger", Title: title("has a problem"), Text: texts.Verbatim(sentenceEnd(state.Problem))})
		} else if !state.Missed.IsZero() {
			h.warn(warning{Key: "cron-stopped", Site: name, Names: number, Kind: "warning", Title: title("has not run when it was due"),
				Text: inReport("It was due at " + cronTime(state.Missed, time.UTC) + " and again after that, and no run is recorded. Look at the tab Cron of the site.")})
		}
		if job.Result == status.CronFailed {
			outcome, notes := describeRun(*state, wanted.Command, time.UTC).inReport()
			h.warn(warning{Key: "cron-failed", Site: name, Names: number, Kind: "danger", Title: title("has failed"),
				Text: inReport(strings.TrimSpace("The last run: " + outcome + ". Its output is on the tab Cron of the site. " + notes))})
		}
	}
}

// aboutSiteBackups says for each place what aboutFailedSites says for all sites together, and is as urgent.
func (h *health) aboutSiteBackups(site store.Site, now time.Time) {
	if h.Backups == nil {
		return
	}
	name := site.Spec.Name().String()
	kind := h.failureKind(site.Spec.Domain, now)
	if h.Backups.NextUnknown {
		h.cannotCheckAt(name, texts.Of("unchecked.next_backup"), inAgentLog)
	}
	for _, p := range h.Backups.Places {
		place := h.stateOf(p, now)
		if place.NotKnown != nil { // also if the place has nothing about the site
			h.cannotCheckAt(name, texts.Of("unchecked.backups"), place.NotKnown, "backup-failed")
		}
		if p.Site == nil || h.hasNothingToSave(site.Spec.Domain) {
			continue // it is new, or see skipSites
		}
		if p.Site.Error == "" { // whatever the reason is, such as a place that nobody can reach
			switch old := kind == "danger" && h.isOld(*p.Site, now); {
			case old && place.MakesUp:
				h.skip(name, "whether "+name+" has a recent backup", "The server was off for some time, and makes one now.", "backup-failed")
			case old:
				h.warn(warning{Key: "backup-failed", Site: name, Names: []string{p.Name}, Kind: kind, Title: inReport("Backups: " + placeNames[p.Name] + ": no recent one of " + name), Text: texts.Of("backups.saved_nowhere")})
			}
			continue
		}
		h.warn(warning{Key: "backup-failed", Site: name, Names: []string{p.Name}, Kind: kind, Title: inReport("Backups: " + placeNames[p.Name] + ": the last one of " + name + " did not succeed"), Text: texts.Verbatim(sentenceEnd(p.Site.Error))})
	}
}

// seeAdministrator is for the user of a site in place of what is only for the administrator.
const seeAdministrator = "The administrator of the server sees more about it in the panel."

// withheld are the problems in whose text the agent says something as it is, with what the user of the site reads
// instead. It can name files of nginx that belong to another site, where the backups go, or commands of root.
var withheld = map[string]string{
	"site-attention": seeAdministrator, "site-unfinished": seeAdministrator, "site-unknown": seeAdministrator, "service-old-program": seeAdministrator,
	"backup-failed": seeAdministrator, "cron-stopped": seeAdministrator,
	"redis-down":   "What the site keeps in it is missing, and its pages may show errors. " + seeAdministrator,
	databaseSilent: "The site cannot reach its databases there as long as that is so. " + seeAdministrator,
	"redis-full":   "Pages of the site that put a job into its queue or use a session show an error. " + seeAdministrator,
}

// withholdFrom takes out of a report what the user of the site must not learn, and commands of root.
func withholdFrom(r *status.Report) {
	for i := range r.Problems {
		p := &r.Problems[i]
		if text, ok := withheld[p.Key]; ok {
			p.Text = text
		}
		p.Command = ""
	}
}
