package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What needs somebody, and where that can be solved, for the dashboard, the page of the server, "simple-panel status" and the
// mails. The warnings about SSH are in ssh.go, because every page has them.

const (
	// soonExpired is how long before its end a certificate is warned about. Let's Encrypt
	// renews its own long before that.
	soonExpired = 14 * day

	// staleLists is the age of the package lists from which on the panel warns.
	staleLists = 3 * day

	// longScript is how long a script of a package can run before the panel says so. Few need more
	// than some minutes.
	longScript = 30 * time.Minute

	// longStart is how long a service can take to start before the panel says so.
	longStart = 10 * time.Minute
)

// warning is something that needs somebody.
type warning struct {
	Key         string   // one of status.Keys, for "simple-panel status"
	Site        string   // the domain of the site that it is about, or ""
	Names       []string // what it is about, see status.Problem
	Kind        string   // danger or warning, or kindLook
	Title, Text texts.Text
	Command     string     // for the server, "" if there is none
	Path        string     // where it can be solved, "" if only on the server
	Link        texts.Text // what the way there is called
	Section     string     // of the page Server that is about it, or "" if it is on top there, like all that is dangerous
	Listed      bool       // that section has it in a list, so it does not say it once more
}

// The sections of the page Server, by the IDs of their headings.
const (
	stateSection     = "state-title"
	adviceSection    = "advice-title"
	servicesSection  = "services-title"
	updatesSection   = "updates-title"
	automaticSection = "automatic-title"
	filesSection     = "files-title"
	emailSection     = "email-title"
	notifySection    = "notify-title"
)

// health is what the panel knows about the server right now. What is nil is not known.
type health struct {
	Warnings  []warning
	Unchecked []unchecked
	Skipped   []status.Missing // see skip

	Sites        []store.Site
	Server       *api.ServerStatus
	Services     *api.ServiceList
	Updates      *api.UpdatesList
	Backups      *api.BackupList
	Certificates *api.TLSList
	Files        *api.FileList
	Check        *api.SiteCheck
	troubles     map[int64]*siteTrouble      // of the sites, see troublesOf; aboutSites fills it in
	saved        map[string][]api.BackupSite // what the places say about each site, see savedSites
	pending      []store.Job                 // those that wait or run and explain a warning, see underWay
	Nginx        *api.NginxCheck
	Firewall     *api.FirewallStatus
	Settings     *api.ServerSettings
	Usage        *api.DiskUsage
	Notify       *api.NotifyStatus
	Redis        []siteRedis    // of the sites that have any
	Programs     []sitePrograms // the same

	Advice, Hidden []advice    // see adviceOf; Hidden is what somebody does not want to see
	NotKnown       []unchecked // of Settings
}

// unchecked is what could not be checked for the same reason.
type unchecked struct {
	What   []texts.Text
	Sites  []string   // for each of these the site that it is about, or ""
	Keys   [][]string // and the warnings that there could be, see status.Missing
	Reason texts.Text
}

// cannotCheck notes that something about the server is not known. keys are those of the warnings that are missing if
// there is a reason for them.
func (h *health) cannotCheck(what, reason texts.Text, keys ...string) {
	h.cannotCheckAt("", what, reason, keys...)
}

// cannotCheckAt is cannotCheck for something about a site.
func (h *health) cannotCheckAt(site string, what, reason texts.Text, keys ...string) {
	why := texts.InEnglish(reason) // two texts are only equal if they are the same one
	for i := range h.Unchecked {
		if texts.InEnglish(h.Unchecked[i].Reason) == why {
			h.Unchecked[i].What, h.Unchecked[i].Sites, h.Unchecked[i].Keys = append(h.Unchecked[i].What, what), append(h.Unchecked[i].Sites, site), append(h.Unchecked[i].Keys, keys)
			return
		}
	}
	h.Unchecked = append(h.Unchecked, unchecked{[]texts.Text{what}, []string{site}, [][]string{keys}, reason})
}

// skip notes what was not looked at, because the answer would say nothing right now. That is no trouble, so no page says
// it, and it does not change the exit code of "simple-panel status". But without it, whoever compares two reports would
// take a warning for gone that is only left out. So each place here that leaves one out calls this, or cannotCheck.
// site is "" for the server.
func (h *health) skip(site, what, reason string, keys ...string) {
	h.Skipped = append(h.Skipped, status.Missing{Site: site, What: what, Reason: reason, Keys: keys})
}

// inAgentLog is the reason if the agent has none for the page.
var inAgentLog = texts.Of("unchecked.in_agent_log")

// ask has the agent answer something in the background. target stays nil without an answer.
func ask[Resp any](ctx context.Context, s *server, all *sync.WaitGroup, op string, req any, target **Resp, problem *error) {
	all.Go(func() {
		resp, err := callAgent[Resp](ctx, s, op, req)
		if err != nil {
			*problem = err
			return
		}
		*target = &resp
	})
}

// maxSiteQuestions is how many questions about single sites the dashboard asks at the same time. For each of
// them the agent starts a process, and it answers at most 64 requests at once.
const maxSiteQuestions = 16

// siteQuestion is something to ask the agent about one site. late notes that there was no turn for it.
type siteQuestion struct {
	ask  func(context.Context)
	late func(error)
}

// errLate is for a site about which nobody was asked, because the others took all the time.
var errLate = errors.New("there was no time to ask about this site")

// noAnswer explains why nothing is known about a site.
func noAnswer(err error) texts.Text {
	if errors.Is(err, errLate) {
		return texts.Of("unchecked.late")
	}
	return aboutAgent(err)
}

// askAboutSites asks these questions in the background. All of them share the time that a page has.
func (s *server) askAboutSites(ctx context.Context, all *sync.WaitGroup, questions []siteQuestion) {
	all.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, s.agentTimeout)
		defer cancel()
		room := make(chan struct{}, maxSiteQuestions)
		var asked sync.WaitGroup
		for _, question := range questions {
			asked.Go(func() {
				select {
				case room <- struct{}{}:
					defer func() { <-room }()
					question.ask(ctx)
				case <-ctx.Done():
					question.late(errLate)
				}
			})
		}
		asked.Wait()
	})
}

// What the warnings are about that need the same answer of the agent.
var (
	aboutServices     = []string{"service-down", "service-off", "service-missing", "service-replaced", "service-old-program"}
	aboutUpdates      = []string{"updates-unknown", "updates-off", "updates-overdue", "updates-held", "updates-failed", "updates-not-seen", "packages-broken", "packages-stuck", "repository"}
	aboutBackups      = []string{"backup-none", "backup-unscheduled", "backup-old", "backup-failed", "backup-lacks", "backup-damaged", "backup-not-expiring", "backup-no-remote"}
	aboutCertificates = []string{"certificate-missing", "certificate-expired", "certificate-ends", "certificate-not-real"}
	aboutFiles        = []string{"files-outdated", "files-changed", "files-attention"}
	aboutSites        = []string{"site-missing", "site-damaged", "site-unfinished", "site-unknown", "site-failed", "program-differs", "redis-differs"}
	aboutSSH          = []string{"ssh-exceptions", "ssh-old-config", "ssh-config", "ssh-down"}
	aboutRedis        = []string{"redis-down", "redis-full", "redis-almost", "redis-differs"}
	aboutPrograms     = []string{"program-broken", "program-stopped", "program-paused", "program-differs"}
)

// aboutOneSite are all warnings about a site that depend on what the server has of it.
var aboutOneSite = slices.Compact(slices.Sorted(slices.Values(slices.Concat(aboutSites, aboutServices, aboutCertificates, aboutRedis, aboutPrograms, aboutCron, []string{"site-differs", "site-attention"}))))

// aboutSavedSites are the warnings that have sites among their names which were not saved, or not all of them.
var aboutSavedSites = []string{"backup-old", "backup-failed", "backup-lacks"}

// aboutWhatRuns are those of aboutOneSite that a site cannot have as long as it is turned off.
var aboutWhatRuns = slices.DeleteFunc(slices.Clone(aboutOneSite), func(key string) bool {
	return strings.HasPrefix(key, "site-") || strings.HasSuffix(key, "-differs")
})

// dashboardQuestions is what health asks the agent about the server, in this order.
var dashboardQuestions = []struct {
	what texts.Text
	keys []string
}{
	// It also says since when the server runs, without which nobody can tell whether something is overdue.
	{texts.Of("unchecked.disks"), []string{"disk-full", "reboot-needed", "kernel-guard", "network-rules", "email-pending", "backup-old", "updates-not-seen", "database-access"}},
	{texts.Of("unchecked.services"), aboutServices},
	{texts.Of("unchecked.updates"), aboutUpdates},
	{texts.Of("unchecked.backups"), aboutBackups},
	{texts.Of("unchecked.certificates"), aboutCertificates},
	{texts.Of("unchecked.files"), aboutFiles},
	{texts.Of("unchecked.firewall"), []string{"firewall-off", "firewall-open"}},
	{texts.Of("unchecked.sites"), aboutSites},
	{texts.Of("unchecked.nginx"), []string{"nginx-config"}},
	{texts.Of("unchecked.settings"), []string{"clock"}},
	{texts.Of("unchecked.notify"), []string{"notify-failed", "notify-stopped"}},
	{texts.Of("unchecked.usage"), []string{"disk-growing"}},
}

// health asks for everything at once, so it takes as long as the slowest answer.
func (s *server) health(ctx context.Context) (*health, error) {
	h := new(health)
	var err error
	if h.Sites, err = s.Store.Sites(ctx); err != nil {
		return nil, err
	}
	hidden, err := s.Store.HiddenAdvice(ctx)
	if err != nil {
		return nil, err
	}
	redis, err := s.Store.SitesWithRedis(ctx)
	if err != nil {
		return nil, err
	}
	programs, err := s.Store.SitesWithPrograms(ctx)
	if err != nil {
		return nil, err
	}
	if h.pending, err = s.Store.PendingJobs(ctx, api.OpTLSIssue, api.OpTLSEmail); err != nil {
		return nil, err
	}
	var all sync.WaitGroup
	problems := make([]error, len(dashboardQuestions))
	ask(ctx, s, &all, api.OpServerStatus, struct{}{}, &h.Server, &problems[0])
	ask(ctx, s, &all, api.OpServiceList, struct{}{}, &h.Services, &problems[1])
	ask(ctx, s, &all, api.OpUpdatesList, struct{}{}, &h.Updates, &problems[2])
	ask(ctx, s, &all, api.OpBackupList, api.BackupQuery{}, &h.Backups, &problems[3])
	ask(ctx, s, &all, api.OpTLSList, struct{}{}, &h.Certificates, &problems[4])
	ask(ctx, s, &all, api.OpFileList, struct{}{}, &h.Files, &problems[5])
	ask(ctx, s, &all, api.OpFirewallStatus, struct{}{}, &h.Firewall, &problems[6])
	ask(ctx, s, &all, api.OpSiteCheck, struct{}{}, &h.Check, &problems[7])
	ask(ctx, s, &all, api.OpNginxCheck, struct{}{}, &h.Nginx, &problems[8])
	ask(ctx, s, &all, api.OpServerSettings, struct{}{}, &h.Settings, &problems[9])
	ask(ctx, s, &all, api.OpNotifyStatus, struct{}{}, &h.Notify, &problems[10])
	ask(ctx, s, &all, api.OpDiskUsage, api.DiskUsageQuery{}, &h.Usage, &problems[11])
	s.askAboutSites(ctx, &all, append(s.askRedis(h, redis), s.askPrograms(h, programs)...))
	all.Wait()
	for i, about := range dashboardQuestions {
		if problems[i] != nil {
			h.cannotCheck(about.what, aboutAgent(problems[i]), about.keys...)
		}
	}
	if h.Server != nil && len(h.Server.Disks)+len(h.Server.UnknownDisks) == 0 {
		h.cannotCheck(texts.Of("unchecked.disks"), inAgentLog, "disk-full", "disk-growing")
	}
	if h.Server != nil && len(h.Server.UnknownDisks) > 0 {
		h.cannotCheck(texts.Of("unchecked.disk_with", "paths", h.Server.UnknownDisks), inAgentLog, "disk-full", "disk-growing")
	}
	if h.Server != nil && h.Server.EmailUnknown {
		h.cannotCheck(texts.Of("unchecked.email"), inAgentLog, "email-pending")
	}
	if h.Files != nil && h.Files.Unclear {
		h.cannotCheck(texts.Of("unchecked.all_files"), inAgentLog, "files-outdated", "files-attention")
	}
	if h.Server != nil && h.Server.NetworkUnknown {
		h.cannotCheck(texts.Of("unchecked.network"), texts.Of("unchecked.network_not_yet"), "network-rules")
	}
	if h.Files != nil && h.Files.Looking {
		h.cannotCheck(texts.Of("unchecked.files"), texts.Of("unchecked.files_not_yet"), aboutFiles...)
	}

	if h.Services != nil && h.Services.OldUnknown {
		h.cannotCheck(texts.Of("unchecked.old_programs"), inAgentLog, "service-old-program")
	}

	h.aboutNginx()
	h.aboutServices(s.now())
	h.aboutServer(s.now())
	h.aboutGrowth(s.now())
	h.aboutSettings(hidden)
	h.aboutFirewall()
	h.aboutDatabases()
	h.aboutBackups(s)
	h.aboutCertificates(s.now())
	h.aboutSites(s.now())
	h.aboutCounts()
	h.aboutFailedSites(s.now())
	h.aboutRedis()
	h.aboutPrograms()
	h.aboutUpdates(s.now())
	h.aboutFiles()
	h.aboutEmail()
	h.aboutNotify()
	slices.SortStableFunc(h.Warnings, func(x, y warning) int { return severity(x) - severity(y) })
	return h, nil
}

// pageHealth is health for a page, which notes that advice was followed. A command only looks.
func (s *server) pageHealth(ctx context.Context) (*health, error) {
	h, err := s.health(ctx)
	if err != nil {
		return nil, err
	}
	hidden, err := s.Store.HiddenAdvice(ctx)
	if err != nil {
		return nil, err
	}
	s.forgetSolved(ctx, h, hidden)
	return h, nil
}

func severity(w warning) int {
	if w.Kind == "danger" {
		return 0
	}
	return 1
}

func (h *health) warn(w warning) {
	if w.Path == "/server" {
		w.Link = texts.Of("warnings.go_to_server")
	}
	if w.Kind == "danger" {
		w.Section = ""
	}
	if w.Text == nil { // all of it is from the agent, which has said nothing
		w.Text = texts.Verbatim("")
	}
	h.Warnings = append(h.Warnings, w)
}

// isWorkedOn reports whether the agent changes or restores a site right now. A job that only waits is no reason for
// anything that is wrong with the site, and neither is a restore that was cut off.
func (h *health) isWorkedOn(domain ident.Domain) bool {
	busy := func(site api.CheckedSite) bool { return site.Domain == domain && site.State == api.SiteBusy }
	site := h.site(domain)
	return h.Check != nil && slices.ContainsFunc(h.Check.Sites, busy) || site != nil && site.Job.Status == store.JobRunning
}

// isOrdered reports whether a job looks after the certificate of a site.
func (h *health) isOrdered(domain ident.Domain) bool {
	return slices.ContainsFunc(h.pending, func(job store.Job) bool {
		var ref api.SiteRef
		return job.Op == api.OpTLSIssue && json.Unmarshal(job.Payload, &ref) == nil && ref.Domain == domain
	})
}

// site returns a site by its name, or nil.
func (h *health) site(domain ident.Domain) *store.Site {
	for i := range h.Sites {
		if h.Sites[i].Spec.Domain == domain {
			return &h.Sites[i]
		}
	}
	return nil
}

func (h *health) aboutNginx() {
	switch {
	case h.Nginx == nil:
	case h.Nginx.Unknown != "":
		h.cannotCheck(texts.Of("unchecked.nginx"), texts.OnlyEnglish(h.Nginx.Unknown), "nginx-config")
	case h.Nginx.Problem != "":
		text := texts.Of("warnings.nginx_config_text")
		if h.nginxIsDown() {
			text = texts.Of("warnings.nginx_config_down")
		}
		h.warn(warning{Key: "nginx-config", Kind: "danger", Path: "/server", Title: texts.Of("warnings.nginx_config"),
			Text:    texts.Lines(texts.Of("warnings.nginx_says", "problem", sentenceEnd(strings.TrimPrefix(h.Nginx.Problem, "nginx: [emerg] "))), text),
			Command: "sudo simple-panel nginx reload"})
	}
}

// withoutService says what is missing as long as a service does not run, and gone after the next restart of the server.
func withoutService(name string) (now, later texts.Text) {
	switch name {
	case api.ServiceNginx:
		return texts.Of("warnings.without_nginx"), texts.Of("warnings.later_without_nginx")
	case api.ServiceMariaDB:
		return texts.Of("warnings.without_mariadb"), texts.Of("warnings.later_without_mariadb")
	case api.ServiceFail2ban:
		return texts.Of("warnings.without_fail2ban"), texts.Of("warnings.later_without_fail2ban")
	case api.ServiceCron:
		return texts.Of("warnings.without_cron"), texts.Of("warnings.later_without_cron")
	case api.ServicePHP:
		return texts.Of("warnings.without_php"), texts.Of("warnings.later_without_php")
	}
	return texts.Of("warnings.without_service"), texts.Of("warnings.later_without_service")
}

func (h *health) aboutServices(now time.Time) {
	if h.Services == nil {
		return
	}
	for _, service := range h.Services.Services {
		w := warning{Names: []string{service.Name}, Path: "/server", Section: servicesSection, Listed: true}
		if service.Site != nil {
			w.Site = service.Site.String()
		}
		name, skipped := serviceName(service.ServiceRef), serviceTitle(service.ServiceRef)
		without, later := withoutService(service.Name)
		if text := oldProgram(service); text != nil {
			old := w
			old.Key, old.Kind, old.Title, old.Text = "service-old-program", "warning", texts.Of("warnings.service_old", "service", name), text
			h.warn(old)
		}
		if reason := h.serviceIsBusy(service, now); reason != "" {
			h.skip(w.Site, skipped, reason, "service-down", "service-off", "service-missing", "service-replaced")
			continue
		}
		switch service.State {
		case api.ServiceFailed, api.ServiceStopped:
			w.Key, w.Kind, w.Title, w.Text = "service-down", "danger", texts.Of("warnings.service_down", "service", name), without
		case api.ServiceOff:
			w.Key, w.Kind, w.Title, w.Text = "service-off", "warning", texts.Of("warnings.service_off", "service", name), texts.Sentences(texts.Of("warnings.service_off_text"), without)
		case api.ServiceRuns:
			if !service.Disabled {
				continue
			}
			w.Key, w.Kind, w.Title, w.Text = "service-off", "warning", texts.Of("warnings.service_disabled", "service", name), texts.Sentences(texts.Of("warnings.service_disabled_text"), later)
		case api.ServiceMissing:
			if service.Instead != "" {
				w.Key, w.Kind, w.Title, w.Command = "service-replaced", "warning", texts.Of("warnings.service_replaced", "service", name, "other", service.Instead), "sudo apt-get install cron"
				w.Text = texts.Of("warnings.service_replaced_text")
				break
			}
			// The setup installs all of them, and a site has its own as long as it is enabled, so
			// no other one is missing on purpose.
			w.Key, w.Kind, w.Title, w.Text = "service-missing", "danger", texts.Of("warnings.service_missing", "service", name), without
			if service.Site == nil {
				w.Text = texts.Sentences(without, texts.Of("warnings.setup_installs"))
				w.Command = "sudo simple-panel setup"
			} else if site := h.site(*service.Site); site != nil {
				w.Text = texts.Sentences(without, texts.Of("warnings.apply_installs"))
				w.Path, w.Link, w.Section = fmt.Sprintf("/sites/%d/server", site.ID), goToSite, ""
			}
		case api.ServiceStarting:
			if service.Since.IsZero() || now.Sub(service.Since) < longStart {
				h.skip(w.Site, skipped, "It is starting.", "service-down", "service-off", "service-missing", "service-replaced")
				continue
			}
			w.Key, w.Kind, w.Title, w.Text = "service-down", "danger", texts.Of("warnings.service_hangs", "service", name), without
		default:
			h.cannotCheckAt(w.Site, texts.Of("unchecked.service", "service", name), texts.Of("unchecked.service_strange"), aboutServices...)
			continue
		}
		h.warn(w)
	}
}

// catchesUp reports whether the backup that a server has missed while it was off is about to begin: nobody has tried since
// its start, and the timer waits for a part of an hour by chance before it does.
func catchesUp(next, lastRun, started, now time.Time) bool {
	return !next.IsZero() && next.Sub(now) < time.Hour && lastRun.Before(started)
}

// serviceIsBusy says why it is no wonder that a service does not run right now, or returns "". A restore turns a site
// off for as long as it takes, and an update stops a service before it installs another version.
func (h *health) serviceIsBusy(service api.ServiceState, now time.Time) string {
	switch {
	case service.State == api.ServiceRuns:
	case service.Site != nil && h.isWorkedOn(*service.Site):
		return "The site is being changed right now."
	case h.Updates == nil || !h.Updates.Busy:
	case service.State == api.ServiceStopped && !service.Since.IsZero() && now.Sub(service.Since) < longStart,
		// Nobody knows since when it is so. But apt can also wait for an answer for days, and then no package is at work.
		// One that hangs is a problem of its own after some time.
		(service.State == api.ServiceMissing || service.State == api.ServiceStopped && service.Since.IsZero()) && h.Updates.Script != nil:
		return "Packages are being installed or removed right now."
	}
	return ""
}

func (h *health) aboutFullDisks(now time.Time) {
	for _, disk := range h.Server.Disks {
		if disk.Percent < api.FullDisk {
			continue
		}
		w := warning{Key: "disk-full", Names: []string{disk.Path}, Kind: "warning", Path: diskPath, Link: texts.Of("warnings.show_disk"), Title: texts.Of("warnings.disk_full", "path", disk.Path, "percent", texts.Percent(disk.Percent)),
			Text: texts.Sentences(h.fullText(disk.Path), h.largestOn(disk, now))}
		if disk.Percent >= 95 {
			w.Kind = "danger"
		}
		h.warn(w)
	}
}

func (h *health) aboutServer(now time.Time) {
	if h.Server == nil {
		return
	}
	h.aboutFullDisks(now)
	if h.Server.Reboot != nil {
		h.warn(warning{Key: "reboot-needed", Kind: "warning", Path: "/server", Section: stateSection, Title: texts.Of("warnings.reboot"), Text: rebootReason(h.Server.Reboot)})
	}
	h.aboutGuards()
	about := func(names string, title, text texts.Text, command string) {
		h.warn(warning{Key: "network-rules", Names: []string{names}, Kind: "warning", Path: "/server", Section: stateSection, Title: title, Text: text, Command: command})
	}
	switch problem := texts.OnlyEnglish(sentenceEnd(capital(h.Server.NetworkProblem))); {
	case h.Server.NetworkProblem == "" || !h.Server.NetworkClosed && !h.Server.NetworkInPlace: // see adviceAboutNetwork
	case h.Server.NetworkIdle != "":
		about(networkIdle, texts.Of("warnings.network_idle"), texts.Of("warnings.network_idle_text", "sites", h.Server.NetworkIdle), "")
	case h.Server.NetworkInPlace:
		about(networkFiles, texts.Of("warnings.network_unsure"), texts.Sentences(problem, texts.Of("warnings.network_unsure_text")), "")
	default:
		about(networkMissing, networkTitle, texts.Sentences(problem, texts.Of("warnings.network_missing_text")), networkCommand)
	}
	if h.Server.NetworkLoose != "" {
		about(networkFiles, texts.Of("warnings.network_loose"), texts.Of("warnings.network_loose_text", "sites", h.Server.NetworkLoose), "")
	}
	if h.Server.NetworkWaited != "" {
		about(networkStart, texts.Of("warnings.network_waited"), texts.Of("warnings.network_waited_text", "sites", h.Server.NetworkWaited), "sudo journalctl --boot --unit=simple-panel-network")
	}
}

// aboutGuards says what sites are not kept from, with what helps against just that.
func (h *health) aboutGuards() {
	var kernel []string
	add := func(about string, title, text texts.Text, command string) {
		h.warn(warning{Key: "kernel-guard", Names: []string{about}, Kind: "warning", Path: "/server", Section: stateSection, Title: title, Text: text, Command: command})
	}
	for _, one := range h.Server.Unguarded {
		what := texts.OnlyEnglish(sentenceEnd(capital(one.What)))
		switch one.About {
		case api.UnguardedName:
			add(one.About, texts.Of("warnings.guard_name"), texts.Sentences(what, texts.Of("warnings.guard_name_text")), "")
		case api.UnguardedModule:
			add(one.About, texts.Of("warnings.guard_module"), texts.Sentences(what, texts.Of("warnings.guard_module_text")), "")
		case api.UnguardedPeople:
			add(one.About, texts.Of("warnings.guard_people"), texts.Sentences(what, texts.Of("warnings.guard_people_text")), "")
		case api.UnguardedStart:
			add(one.About, texts.Of("warnings.guard_start"), texts.Sentences(what, texts.Of("warnings.guard_start_text")), "sudo systemctl status simple-panel-guard")
		default:
			kernel = append(kernel, one.What)
		}
	}
	if len(kernel) > 0 {
		add(api.UnguardedKernel, texts.Of("warnings.guard_kernel"), texts.Of("warnings.guard_kernel_text", "problems", sentenceEnd(strings.Join(kernel, "; "))), "sudo systemctl restart simple-panel-agent")
	}
}

func (h *health) aboutFirewall() {
	if h.Firewall == nil {
		return
	}
	add := func(key string, title texts.Text) {
		h.warn(warning{Key: key, Kind: "danger", Title: title, Text: texts.Of("warnings.firewall_text"), Path: "/firewall", Link: texts.Of("warnings.go_to_firewall")})
	}
	switch {
	case !h.Firewall.Installed:
		add("firewall-off", texts.Of("warnings.no_firewall"))
	case !h.Firewall.Active:
		add("firewall-off", texts.Of("warnings.firewall_off"))
	case letsInAll(*h.Firewall):
		add("firewall-open", texts.Of("warnings.firewall_open"))
	}
	if !h.Firewall.Installed || !h.Firewall.Active {
		h.skip("", "what the firewall lets in", "There is none, or it is off.", "firewall-open")
	}
}

// aboutDatabases says which ones nobody reaches from other addresses, although they are open. If that is because of the firewall, that
// has a warning of its own.
func (h *health) aboutDatabases() {
	const key = "database-access"
	if h.Server == nil {
		return
	}
	if h.Server.ClosedUnknown {
		h.cannotCheck(texts.Of("unchecked.direct_access"), inAgentLog, key)
	}
	closed := h.Server.ClosedDatabases
	if len(closed) == 0 {
		return
	}
	var names []string
	for _, db := range closed {
		names = append(names, db.Name.String())
	}
	w := warning{Key: key, Names: names, Kind: "warning", Title: texts.Of("warnings.database_access"), Text: texts.Of("warnings.database_access_text", "databases", names)}
	if site := h.site(closed[0].Site); site != nil {
		w.Path, w.Link = fmt.Sprintf("/sites/%d/databases", site.ID), goToSite
	}
	h.warn(w)
}

// rebootReason says what waits for a restart of the server.
func rebootReason(needed *api.RebootNeeded) texts.Text {
	if len(needed.Packages) == 0 {
		return texts.Of("warnings.reboot_text")
	}
	return texts.Of("warnings.reboot_for", "names", texts.Commas(asTheyAre(needed.Packages)))
}

func (h *health) aboutBackups(s *server) {
	if h.Backups == nil {
		return
	}
	var names []string
	add := func(key, kind string, title, text texts.Text) {
		h.warn(warning{Key: key, Names: names, Kind: kind, Title: title, Text: text, Path: "/backups", Link: goToBackups})
	}
	if !h.Backups.Ready {
		add("backup-none", "danger", texts.Of("warnings.no_backups"), texts.Of("warnings.no_backups_text"))
		h.skip("", "how the backups go", "There are none.", aboutBackups...)
		return
	}
	switch {
	case h.Backups.NextUnknown:
		h.cannotCheck(texts.Of("unchecked.next_backup"), inAgentLog, "backup-unscheduled")
	case h.Backups.NextLater:
		h.skip("", "when the next backup runs", "One runs right now.", "backup-unscheduled")
	case h.Backups.Next.IsZero():
		add("backup-unscheduled", "danger", texts.Of("warnings.not_scheduled"), texts.Of("warnings.not_scheduled_text"))
	}
	limit := backupAgeLimit(h.Backups.Hours)
	remote := false
	for _, p := range h.Backups.Places {
		remote = remote || p.Name == api.BackupRemote
		names = []string{p.Name}
		own := itself(p)
		if own.Whole { // see aboutFailedSites
			for _, site := range p.Failing {
				if !h.saidElsewhere(site) {
					names = append(names, site.Domain.String())
				}
			}
		}
		title, condition := texts.Of("warnings.backups_in", "place", placeTitle(p.Name)), h.conditionOf(p, s.now())
		switch condition {
		case placeWell:
		case placeNotKnown:
			if h.Server != nil { // or that is said already, see dashboardQuestions
				h.cannotCheck(texts.Of("unchecked.since_when"), inAgentLog, "backup-old")
			}
		case placeCatchesUp:
			h.skip("", "whether the backups are too old", "The server was off for some time, and makes one now.", aboutSavedSites...)
		case placeOld, placeNeverComplete, placeNeverUsed:
			text := condition.whatIsWrong(limit)
			if own.Error != "" {
				text = texts.Sentences(text, texts.Of("warnings.last_attempt", "reason", own.Error))
			}
			add("backup-old", "danger", title, text)
		case placeFailed:
			add("backup-failed", "danger", title, texts.Of("warnings.backup_failed", "reason", own.Error))
			if h.makesUp(p, s.now()) {
				h.skip("", "whether the backups are too old", "The server was off for some time, and makes one now.", "backup-old")
			}
		case placeNew: // after a restart of the server, that is said again only once it has run for long enough
			h.skip("", "whether the backups are too old", "None has ended yet in a place, and none is overdue.", "backup-old")
		}
		if p.CheckError != "" {
			add("backup-damaged", "danger", title, texts.Of("warnings.backup_damaged", "reason", p.CheckError))
		}
		if p.ExpiryError != "" {
			add("backup-not-expiring", "warning", title, texts.Of("warnings.not_expiring", "reason", sentenceEnd(p.ExpiryError)))
		}
	}
	if names = nil; !remote {
		add("backup-no-remote", "warning", texts.Of("warnings.no_remote"), texts.Of("warnings.no_remote_text"))
	}
}

// makesUp reports whether a server that was off makes the backup now that it has missed, or is about to. Until that has
// ended, it is no wonder that what is there is old.
func (h *health) makesUp(p api.BackupPlace, now time.Time) bool {
	return h.Server != nil && now.Sub(h.Server.Started) < backupAgeLimit(h.Backups.Hours) && (h.Backups.Running || catchesUp(h.Backups.Next, p.LastRun, h.Server.Started, now))
}

// inPlaces are the places within a sentence.
var inPlaces = map[string]texts.Text{api.BackupLocal: texts.Of("warnings.in_local"), api.BackupRemote: texts.Of("warnings.in_remote")}

const (
	shownFailures = 5   // sites with their reasons in a warning
	namedFailures = 30  // sites by their names alone
	mostReason    = 400 // characters of one: a site can have chosen a part of it, such as the name of a file
	shownLost     = 3   // databases of one site
)

// failedSite is a site whose last backup did not succeed in some places.
type failedSite struct {
	name    string
	places  []texts.Text // where
	reasons []string     // for each of them
	lost    []string     // the databases that are not in its backups although all else is
}

func (f *failedSite) add(place texts.Text, one api.BackupSite) {
	if len(one.Lacks) == 0 {
		f.places, f.reasons = append(f.places, place), append(f.reasons, one.Error)
	}
	for _, database := range one.Lacks {
		if !slices.Contains(f.lost, database) {
			f.lost = append(f.lost, database)
		}
	}
}

// why has the reason for each place, or one if it is the same in all of them.
func (f *failedSite) why() texts.Text {
	if len(f.reasons) == 0 {
		return texts.Of("warnings.site_lacked", "site", f.name)
	}
	var all []texts.Text
	for i, reason := range f.reasons {
		if slices.Index(f.reasons, reason) < i {
			continue
		}
		var places []texts.Text
		for j, place := range f.places {
			if f.reasons[j] == reason {
				places = append(places, place)
			}
		}
		reason = sentenceEnd(notify.Cut(status.Line(reason), mostReason))
		if len(all) == 0 {
			all = append(all, texts.Of("warnings.site_failed_in", "site", f.name, "places", places, "reason", reason))
		} else {
			all = append(all, texts.Of("warnings.and_failed_in", "places", places, "reason", reason))
		}
	}
	return texts.Sentences(all...)
}

// aboutFailedSites warns of single sites that were not saved, in one warning for each level, and of those that have lost a
// database in another one: that a site is saved but for that says something else, and only the owner can end it. It comes
// after aboutSites.
//
// If a whole place has failed, its own warning is enough, and has these sites among its names unless they are here as
// well: whoever compares two reports must neither take them for saved nor find them twice. A site of which there is
// nothing to save has a warning that says more.
func (h *health) aboutFailedSites(now time.Time) {
	if h.Backups == nil {
		return
	}
	var failed []*failedSite
	for _, p := range h.Backups.Places {
		if itself(p).Whole {
			continue
		}
		for _, one := range p.Failing {
			name := one.Domain.String()
			if h.hasNothingToSave(one.Domain) {
				continue // see skipSites
			}
			i := slices.IndexFunc(failed, func(f *failedSite) bool { return f.name == name })
			if i < 0 {
				failed, i = append(failed, &failedSite{name: name}), len(failed)
			}
			failed[i].add(inPlaces[p.Name], one)
		}
	}
	kinds := map[string][]*failedSite{}
	var lacking []*failedSite
	for _, f := range failed {
		kind := h.failureKind(f.name, now)
		if kind == "danger" || len(f.reasons) > 0 {
			kinds[kind] = append(kinds[kind], f)
		}
		if kind != "danger" && len(f.lost) > 0 { // or nothing else would be saved either
			lacking = append(lacking, f)
		}
	}
	for _, kind := range []string{"danger", "warning"} {
		if sites := kinds[kind]; len(sites) > 0 {
			h.warn(h.failureOf(kind, sites))
		}
	}
	if len(lacking) > 0 {
		h.warn(lossOf(lacking))
	}
}

// hasNothingToSave reports whether a site is missing or damaged, or is being restored or deleted, which has a warning of
// its own that is more important. Others that have one can be saved like any site.
func (h *health) hasNothingToSave(domain ident.Domain) bool {
	if h.site(domain) == nil {
		return false // only the server has it
	}
	states := []string{api.SiteNoFiles, api.SiteNoUser, api.SiteIncomplete, api.SiteRestoring, api.SiteDeletion}
	return h.lacks(domain) || h.Check != nil && slices.ContainsFunc(h.Check.Sites, func(one api.CheckedSite) bool { return one.Domain == domain && slices.Contains(states, one.State) })
}

// saidElsewhere reports whether aboutFailedSites says as much about a site as its failure in a place in which nothing can be
// saved: it has failed in a place that works for others as well. If it only lacks a database there, that is another warning,
// and enough only if it was the same in the first place.
func (h *health) saidElsewhere(there api.BackupSite) bool {
	return slices.ContainsFunc(h.Backups.Places, func(p api.BackupPlace) bool {
		return !itself(p).Whole && slices.ContainsFunc(p.Failing, func(one api.BackupSite) bool {
			return one.Domain == there.Domain && (len(one.Lacks) == 0 || len(there.Lacks) > 0)
		})
	})
}

// savedSites returns what each place says about a site.
func (h *health) savedSites(site string) []api.BackupSite {
	if h.saved == nil {
		h.saved = map[string][]api.BackupSite{}
		add := func(one api.BackupSite) {
			name := one.Domain.String()
			h.saved[name] = append(h.saved[name], one)
		}
		for _, p := range h.Backups.Places {
			for _, one := range p.Sites {
				add(one)
			}
			for _, one := range p.Failing {
				add(one)
			}
			if p.Site != nil {
				add(*p.Site)
			}
		}
	}
	return h.saved[site]
}

// failureKind is danger if a site has no recent backup anywhere. Otherwise there is something to go back to, and the
// next attempt comes by itself. A new site has to wait for the first run, and all have to if the server was off.
func (h *health) failureKind(site string, now time.Time) string {
	limit, expected := backupAgeLimit(h.Backups.Hours), false
	for _, one := range h.savedSites(site) {
		last := one.LastSuccess
		if one.LastSaved.After(last) {
			last = one.LastSaved
		}
		if !last.IsZero() && now.Sub(last) <= limit {
			return "warning"
		}
		expected = expected || one.OfRun || !last.IsZero()
	}
	if !expected {
		return "warning"
	}
	if !h.wasOld(site) && slices.ContainsFunc(h.Backups.Places, func(p api.BackupPlace) bool { return h.makesUp(p, now) }) {
		// If all that is left to say is that it lacks a database, the other warning is not over.
		h.skip(site, "whether "+site+" has a recent backup", "The server was off for some time, and makes one now.", "backup-failed")
		return "warning"
	}
	return "danger"
}

// wasOld reports whether a site had no recent backup already when it failed last, in each place that knows it. That the
// server was off since then is no reason to wait then.
func (h *health) wasOld(site string) bool {
	limit, known := backupAgeLimit(h.Backups.Hours), false
	for _, p := range h.Backups.Places {
		for _, one := range append(knownSites(p), siteOfPlace(p)...) {
			if one.Domain.String() != site {
				continue
			}
			if last := lastSaved(one); one.Error == "" || !last.IsZero() && p.LastRun.Sub(last) <= limit {
				return false
			}
			known = true
		}
	}
	return known
}

// siteOfPlace returns what a place says about the site that was asked for alone.
func siteOfPlace(p api.BackupPlace) []api.BackupSite {
	if p.Site == nil {
		return nil
	}
	return []api.BackupSite{*p.Site}
}

// namesOfFailed returns the names of sites, and a sentence with them if there are several: that comes before any reason,
// so that none is hidden behind what others have brought about.
func namesOfFailed(sites []*failedSite) (names []string, sentence texts.Text) {
	for _, f := range sites {
		names = append(names, f.name)
	}
	if len(sites) == 1 {
		return names, nil
	}
	return names, texts.Of("warnings.about_sites", "names", andOthers(names, namedFailures))
}

// asTheyAre has names, which are the same in every language.
func asTheyAre(names []string) []texts.Text {
	list := make([]texts.Text, len(names))
	for i, name := range names {
		list[i] = texts.Verbatim(name)
	}
	return list
}

// fromTheServer has what the agent says, which is English in every language.
func fromTheServer(sentences []string) []texts.Text {
	list := make([]texts.Text, len(sentences))
	for i, sentence := range sentences {
		list[i] = texts.OnlyEnglish(sentence)
	}
	return list
}

// andOthers returns the first names, and how many others there are.
func andOthers(names []string, most int) []texts.Text {
	var shown []texts.Text
	for _, name := range names[:min(len(names), most)] {
		shown = append(shown, texts.Verbatim(name))
	}
	if more := len(names) - most; more > 0 {
		shown = append(shown, texts.Of("warnings.others", "n", more))
	}
	return shown
}

// eachFailure begins with a text and has a line for each of the first sites.
func eachFailure(text texts.Text, sites []*failedSite, line func(*failedSite) texts.Text) texts.Text {
	lines := []texts.Text{text}
	for _, f := range sites[:min(len(sites), shownFailures)] {
		lines = append(lines, line(f))
	}
	if more := len(sites) - shownFailures; more > 0 {
		lines = append(lines, texts.Of("warnings.other_reasons", "n", more))
	}
	return texts.Lines(lines...)
}

func (h *health) failureOf(kind string, sites []*failedSite) warning {
	w := warning{Key: "backup-failed", Kind: kind, Path: "/backups", Link: goToBackups}
	one, name, n := len(sites) == 1, sites[0].name, len(sites)
	var text texts.Text
	switch {
	case kind == "danger" && one:
		w.Title, text = texts.Of("warnings.no_recent_backup", "site", name), texts.Of("warnings.no_recent_backup_text")
	case kind == "danger":
		w.Title, text = texts.Of("warnings.no_recent_backups", "n", n), texts.Of("warnings.no_recent_backups_text")
	case one:
		w.Title, text = texts.Of("warnings.last_backup_failed", "site", name), texts.Of("warnings.earlier_stay_of_site")
		if !slices.ContainsFunc(h.savedSites(name), func(one api.BackupSite) bool { return !one.LastSuccess.IsZero() || !one.LastSaved.IsZero() }) {
			text = texts.Of("warnings.none_yet_of_site")
		}
	default:
		w.Title, text = texts.Of("warnings.last_backups_failed", "n", n), texts.Of("warnings.earlier_stay")
	}
	names, about := namesOfFailed(sites)
	w.Names = names
	w.Text = eachFailure(texts.Sentences(text, about, texts.Of("warnings.back_up_at_once")), sites, (*failedSite).why)
	return w
}

// lossOf is about sites that are saved but for a database that MariaDB has lost. No other attempt ends that, only the
// owner. What he has to do comes before the names of the databases, of which a site can have many.
func lossOf(sites []*failedSite) warning {
	w := warning{Key: "backup-lacks", Kind: "warning", Path: "/backups", Link: goToBackups, Title: texts.Of("warnings.backups_lack", "site", sites[0].name)}
	if len(sites) > 1 {
		w.Title = texts.Of("warnings.backups_of_sites_lack", "n", len(sites))
	}
	names, about := namesOfFailed(sites)
	w.Names = names
	w.Text = eachFailure(texts.Sentences(whatToDoAboutLoss, about), sites, func(f *failedSite) texts.Text {
		return texts.Of("warnings.lost_of", "site", f.name, "databases", someLost(f.lost))
	})
	return w
}

var whatToDoAboutLoss = texts.Of("warnings.what_to_do_about_loss")

// someLost names a few of the databases of a site, which can have many with long names.
func someLost(databases []string) texts.Text {
	names := texts.Commas(asTheyAre(databases[:min(len(databases), shownLost)]))
	if more := len(databases) - shownLost; more > 0 {
		return texts.Of("warnings.names_and_others", "names", names, "n", more)
	}
	return names
}

// What the ways to other pages are called.
var (
	goToBackups = texts.Of("warnings.go_to_backups")
	goToSite    = texts.Of("warnings.go_to_site")
)

func (h *health) aboutCertificates(now time.Time) {
	if h.Certificates == nil {
		return
	}
	for _, cert := range h.Certificates.Certificates {
		w := warning{Kind: "danger"}
		skipped := "The certificate of the panel"
		if cert.Site != nil {
			w.Site = cert.Site.String()
			skipped = "The certificate of " + w.Site
			if site := h.site(*cert.Site); site != nil {
				w.Path, w.Link = fmt.Sprintf("/sites/%d/tls", site.ID), texts.Of("warnings.go_to_certificate")
			}
		} else {
			w.Command = "sudo simple-panel setup"
		}
		if cert.Site != nil && (h.isWorkedOn(*cert.Site) || h.isOrdered(*cert.Site)) && (cert.NotAfter.IsZero() || h.waitsForLetsEncrypt(cert)) {
			h.skip(w.Site, skipped, "It is being ordered, or the site is being changed.", aboutCertificates...)
			continue
		}
		title := func(ofPanel, ofSite texts.Text) texts.Text {
			if cert.Site == nil {
				return ofPanel
			}
			return ofSite
		}
		switch left := cert.NotAfter.Sub(now); {
		case cert.NotAfter.IsZero():
			w.Key, w.Text = "certificate-missing", texts.Of("warnings.no_certificate_text")
			w.Title = title(texts.Of("warnings.no_certificate_of_panel"), texts.Of("warnings.no_certificate", "site", w.Site))
		case left <= 0:
			w.Key, w.Text = "certificate-expired", texts.Of("warnings.expired_text")
			w.Title = title(texts.Of("warnings.expired_of_panel"), texts.Of("warnings.expired", "site", w.Site))
		case h.waitsForLetsEncrypt(cert):
			w.Kind = "warning"
			w.Key, w.Title, w.Text = "certificate-not-real", texts.Of("warnings.not_trusted", "site", w.Site), texts.Of("warnings.not_trusted_text")
		case left < soonExpired:
			w.Kind = "warning"
			w.Key, w.Text = "certificate-ends", h.whoRenews(cert)
			w.Title = title(texts.Of("warnings.ends_of_panel", "time", cert.NotAfter), texts.Of("warnings.ends", "site", w.Site, "time", cert.NotAfter))
		default:
			continue
		}
		h.warn(w)
	}
}

// whoRenews says what is to be done about a certificate that ends soon, which depends on where it is
// from.
func (h *health) whoRenews(cert api.UsedCertificate) texts.Text {
	ordered, own := texts.Of("warnings.should_have_renewed"), texts.Of("warnings.signed_itself")
	if cert.Site == nil { // with a command
		if cert.SelfSigned {
			return texts.Sentences(own, texts.Of("warnings.get_new_one"))
		}
		return texts.Sentences(ordered, texts.Of("warnings.renew_it"))
	}
	site := h.site(*cert.Site)
	if site == nil {
		return texts.Of("warnings.renew_unlisted")
	}
	switch site.Spec.TLS.Mode {
	case api.TLSLetsEncrypt:
		return texts.Sentences(ordered, texts.Of("warnings.tab_says_why"))
	case api.TLSCustom:
		return texts.Of("warnings.upload_new_one")
	}
	return texts.Sentences(own, texts.Of("warnings.apply_makes_new_one"))
}

func (h *health) waitsForLetsEncrypt(cert api.UsedCertificate) bool {
	if cert.Site == nil || !cert.SelfSigned {
		return false
	}
	site := h.site(*cert.Site)
	return site != nil && site.Spec.TLS.Mode == api.TLSLetsEncrypt
}

func (h *health) aboutSites(now time.Time) {
	if h.Check != nil {
		var err error
		if h.troubles, err = troublesOf(*h.Check, h.Sites); err != nil {
			h.cannotCheck(texts.Of("unchecked.sites"), inAgentLog, aboutSites...)
		}
	}
	for _, site := range h.Sites {
		name, path := site.Spec.Domain.String(), fmt.Sprintf("/sites/%d", site.ID)
		trouble := h.troubles[site.ID]
		if trouble != nil {
			w := warning{Key: trouble.Key, Site: name, Kind: trouble.Kind, Title: trouble.Title, Text: trouble.Text, Path: path, Link: goToSite}
			if trouble.Missing && h.Backups != nil && slices.ContainsFunc(h.Backups.Deleted, func(d api.DeletedSite) bool { return d.Domain == site.Spec.Domain }) {
				w.Text = texts.Sentences(w.Text, texts.Of("warnings.there_are_backups"))
				w.Path, w.Link = path+"/backups", texts.Of("warnings.restore_site")
			}
			h.warn(w)
		}
		// Its page has both. One of them is enough here.
		if site.Status() == store.SiteAttention && (trouble == nil || trouble.Kind != "danger") {
			h.warn(warning{Key: "site-failed", Site: name, Kind: "danger", Title: texts.Of("warnings.site_failed", "site", name), Text: texts.Of("warnings.site_failed_text"), Path: path, Link: goToSite})
		}
		if site.Spec.PHP == nil {
			continue
		}
		if version := site.Spec.PHP.Version; unsupported(version, now) {
			h.warn(warning{Key: "php-old", Site: name, Kind: "warning", Title: texts.Of("warnings.old_php", "site", name), Text: texts.Of("warnings.old_php_text", "version", version, "day", texts.Day(version.EOL())), Path: path + "/settings", Link: texts.Of("warnings.go_to_settings")})
		}
	}
	h.skipSites()
}

// skipSites notes the sites of which the server cannot say, or not say now, how they are. It must not depend on what the
// server says about them otherwise: of a site that it does not have, that is nothing at all, also in the list of the backups.
func (h *health) skipSites() {
	changing := h.changingSites()
	for _, site := range h.Sites {
		name := site.Spec.Domain.String()
		all := func(reason string) {
			h.skip(name, name, reason, slices.Concat(aboutOneSite, aboutSavedSites, []string{"ssh-sites"})...)
		}
		switch {
		case site.Status() == store.SiteWorking || changing[site.Spec.Domain]:
			all("It is being changed right now.")
		case h.Check == nil || h.Check.Sites == nil:
			all("The server does not say how it is.")
		case h.troubles[site.ID] != nil:
			all("The server does not have it as it should be, so what is missing there says nothing.")
		case h.lacks(site.Spec.Domain): // its creation has failed, which is said
			all("It was never created.")
		case !site.Spec.Enabled:
			h.skip(name, "what runs for "+name, "The site is turned off.", aboutWhatRuns...)
		}
	}
}

func (h *health) aboutUpdates(now time.Time) {
	u := h.Updates
	if u == nil {
		return
	}
	var names []string
	addTo := func(section, key, kind string, title, text texts.Text) {
		h.warn(warning{Key: key, Names: names, Kind: kind, Title: title, Text: text, Path: "/server", Section: section})
	}
	add := func(key, kind string, title, text texts.Text) { addTo(updatesSection, key, kind, title, text) }
	automatic := func(key, kind string, title, text texts.Text) { addTo(automaticSection, key, kind, title, text) }
	listed := func() { h.Warnings[len(h.Warnings)-1].Listed = true }
	h.skipUpdates(u)
	switch {
	case u.Unknown != "" && u.Looking: // which is no trouble: the server or the agent has just started
		h.cannotCheck(texts.Of("unchecked.pending_updates"), texts.OnlyEnglish(sentenceEnd(u.Unknown)), aboutUpdates...)
	case u.Unknown != "":
		add("updates-unknown", "warning", texts.Of("warnings.updates_unknown"), texts.OnlyEnglish(sentenceEnd(u.Unknown)))
	}
	if len(u.Off) > 0 {
		automatic("updates-off", "danger", texts.Of("warnings.updates_off"), texts.Of("warnings.updates_off_text", "reasons", texts.Semicolons(fromTheServer(u.Off))))
	} else if !u.Security {
		automatic("updates-off", "danger", texts.Of("warnings.security_off"), texts.Of("warnings.security_off_text"))
	}
	if len(u.Overdue) > 0 && len(u.Off) == 0 && u.Security {
		automatic("updates-overdue", "warning", texts.Of("warnings.updates_overdue", "time", u.OverdueSince), texts.Of("warnings.updates_overdue_text", "names", some(u.Overdue)))
	}
	if u.Script != nil && now.Sub(u.Script.Since) > longScript {
		h.warn(aboutScript(*u.Script))
	}
	if !u.KeptSince.IsZero() {
		back := slices.DeleteFunc(slices.Clone(u.Kept), func(name string) bool { return slices.Contains(u.Held, name) })
		add("updates-held", "warning", texts.Of("warnings.updates_held", "names", some(back)), texts.Of("warnings.updates_held_text", "day", texts.Day(u.KeptSince)))
		listed()
	}
	for _, source := range u.Sources {
		name := sourceInWarning(source.Name)
		names = []string{source.Name}
		switch {
		case source.Host == "": // see below
		case !source.Auto && source.Really:
			automatic("updates-off", "warning", texts.Of("warnings.source_goes_on", "source", name), texts.Of("warnings.source_goes_on_text", "pattern", strconv.Quote(source.Pattern)))
		case !source.Auto:
			automatic("updates-off", "warning", texts.Of("warnings.source_off", "source", name), texts.Sentences(waitingUpdates(u, source.Name), texts.Of("warnings.source_off_text")))
			if len(u.Off) == 0 && !u.Unmet { // or the page only says that all is blocked
				listed()
			}
		case !source.Really && len(u.Off) == 0:
			automatic("updates-off", "warning", texts.Of("warnings.source_left_out", "source", name), texts.Of("warnings.source_left_out_text"))
		}
		switch {
		case source.Altered != "" && source.Host == "":
			automatic("repository", "warning", texts.Of("warnings.repository_changed", "source", name), texts.Of("warnings.repository_nowhere", "file", source.Altered))
		case source.Altered != "":
			h.warn(warning{Key: "repository", Names: names, Kind: "warning", Path: "/server", Section: automaticSection, Title: texts.Of("warnings.repository_changed", "source", name), Command: "sudo simple-panel setup",
				Text: texts.Of("warnings.repository_changed_text", "file", source.Altered)})
		case !source.KeyEnds.IsZero():
			automatic("repository", "warning", texts.Of("warnings.key_ends", "source", name, "time", source.KeyEnds), texts.Of("warnings.key_ends_text", "problem", sentenceEnd(source.KeyProblem)))
		}
	}
	for _, problem := range u.Problems {
		title := texts.Of("warnings.list_unread")
		names = nil
		if problem.Source != "" {
			names = []string{problem.Source}
			title = repositoryUnread(u, problem.Source)
		}
		add("repository", "warning", title, texts.Of("warnings.list_unread_text", "problem", sentenceEnd(problem.Message)))
	}
	names = nil
	switch {
	// If only some of them could not be read, that is said above.
	case !u.Tried.IsZero() && now.Sub(u.Tried) > staleLists:
		add("updates-not-seen", "warning", texts.Of("warnings.not_looked_since", "time", u.Tried), texts.Of("warnings.perhaps_not_all"))
	case u.Tried.IsZero() && !u.Soon && h.Server != nil && !h.Server.Started.IsZero() && now.Sub(h.Server.Started) > day:
		add("updates-not-seen", "warning", texts.Of("warnings.never_looked"), texts.Of("warnings.perhaps_not_all"))
	case u.Tried.IsZero():
		h.skip("", "whether the server looks for updates", "It has not been running for long.", "updates-not-seen")
	}
	if len(u.Unfinished) > 0 {
		add("packages-broken", "danger", texts.Of("warnings.half_installed"), texts.Of("warnings.half_installed_text", "names", texts.Commas(asTheyAre(u.Unfinished))))
	} else if u.Unmet {
		add("packages-broken", "danger", texts.Of("warnings.versions_differ"), texts.Of("warnings.versions_differ_text"))
	}
	if last := u.Last; last != nil && !last.Running {
		if last.Ended.IsZero() {
			add("updates-failed", "danger", texts.Of("warnings.installation_cut_off"), texts.Of("warnings.installation_cut_off_text", "time", last.Began))
		} else if last.Error != "" {
			add("updates-failed", "warning", texts.Of("warnings.installation_failed"), texts.OnlyEnglish(sentenceEnd(last.Error)))
		}
	}
}

// aboutScript is about a script of a package that has been running for too long.
func aboutScript(script api.PackageScript) warning {
	w := warning{Key: "packages-stuck", Kind: "warning", Path: "/server", Section: updatesSection, Title: texts.Of("warnings.work_on_packages", "time", script.Since)}
	if script.Package != "" {
		w.Title = texts.Of("warnings.script_of_package", "name", script.Package, "time", script.Since)
	}
	text := []texts.Text{texts.Of("warnings.script_runs", "command", script.Command)}
	if script.Waits != "" {
		text = append(text, texts.Of("warnings.script_waits", "command", script.Waits))
	}
	what := texts.Of("warnings.leave_dpkg")
	if script.PID != "" {
		what, w.Command = texts.Of("warnings.end_script"), "sudo kill "+script.PID
	}
	w.Text = texts.Lines(append(text, texts.Sentences(texts.Of("warnings.nothing_else_installed"), what))...)
	return w
}

// skipUpdates notes which warnings aboutUpdates leaves out.
func (h *health) skipUpdates(u *api.UpdatesList) {
	const what = "the updates"
	switch {
	case u.Busy || u.Last != nil && u.Last.Running:
		h.skip("", what, "Packages are being installed or removed right now.", aboutUpdates...)
	case u.Unknown != "" || u.Unmet:
		h.skip("", what, "It is not known which ones are pending.", aboutUpdates...)
	}
	if len(u.Off) > 0 || !u.Security {
		h.skip("", "which updates wait for longer than they should", "They are not installed by themselves.", "updates-off", "updates-overdue")
	}
	if slices.ContainsFunc(u.Sources, func(source api.UpdateSource) bool { return source.Host == "" }) {
		h.skip("", "the updates of a repository", "It was changed, and does not say where it is.", "updates-off", "updates-overdue", "updates-held")
	}
}

// aboutNotify warns if nobody would get a mail although somebody counts on it.
func (h *health) aboutNotify() {
	n := h.Notify
	if n == nil || !n.On {
		return
	}
	w := warning{Kind: "warning", Path: "/server", Section: notifySection}
	switch {
	case n.Broken:
		w.Key, w.Title, w.Command = "notify-failed", texts.Of("warnings.no_mails"), "sudo simple-panel notify setup"
		w.Text = texts.Of("warnings.mails_unread")
	case n.Stopped:
		w.Key, w.Title, w.Command = "notify-stopped", texts.Of("warnings.nobody_looks"), "sudo systemctl enable "+notify.Timer+"; sudo systemctl restart "+notify.Timer
		w.Text = texts.Of("warnings.nobody_looks_text")
	case n.Failing != "" && n.Long:
		w.Key, w.Title, w.Command = "notify-failed", texts.Of("warnings.no_mails"), "sudo simple-panel notify test"
		w.Text = texts.Sentences(texts.Of("warnings.mails_fail_since", "time", n.Since, "problem", sentenceEnd(n.Failing)), texts.Of("warnings.mails_fail_text"))
	default:
		return
	}
	h.warn(w)
}

func (h *health) aboutEmail() {
	if slices.ContainsFunc(h.pending, func(job store.Job) bool { return job.Op == api.OpTLSEmail }) {
		h.skip("", "the e-mail address for Let's Encrypt", "It is being changed right now.", "email-pending")
	} else if h.Server != nil && h.Server.EmailPending {
		h.warn(warning{Key: "email-pending", Kind: "warning", Path: "/server", Section: emailSection, Title: texts.Of("warnings.email_pending"),
			Text: texts.Of("warnings.email_pending_text", "email", h.Server.Email)})
	}
}

func (h *health) aboutFiles() {
	if h.Files == nil {
		return
	}
	if len(h.Files.Problems) > 0 {
		h.warn(warning{Key: "files-outdated", Kind: "warning", Path: "/server", Section: filesSection, Title: texts.Of("warnings.files_old"),
			Text: texts.Sentences(texts.Of("warnings.files_old_text"), texts.OnlyEnglish(sentenceEnd(strings.Join(h.Files.Problems, "; "))))})
	}
	if len(h.Files.Notes) > 0 {
		var text []string
		for _, note := range h.Files.Notes {
			text = append(text, sentenceEnd(note))
		}
		h.warn(warning{Key: "files-attention", Kind: "warning", Path: "/server", Section: filesSection, Title: texts.Of("warnings.files_odd"), Text: texts.OnlyEnglish(strings.Join(text, " "))})
	}
	if len(h.Files.Changed) > 0 {
		var paths []string
		for _, f := range h.Files.Changed {
			paths = append(paths, f.Path)
		}
		h.warn(warning{Key: "files-changed", Names: paths, Kind: "warning", Path: "/server", Section: filesSection, Listed: true, Title: texts.Of("warnings.files_changed"),
			Text: texts.Of("warnings.files_changed_text", "names", texts.Commas(asTheyAre(paths)))})
	}
}

// some names a few of many.
func some(names []string) texts.Text {
	const most = 5
	if len(names) <= most {
		return texts.List(names)
	}
	return texts.Of("warnings.names_and_more", "names", texts.Commas(asTheyAre(names[:most])), "n", len(names)-most)
}

// waitingUpdates counts the updates of a source.
func waitingUpdates(u *api.UpdatesList, source string) texts.Text {
	if u.Unknown != "" || u.Unmet {
		return texts.Of("warnings.waiting_not_known")
	}
	n := 0
	for _, update := range u.Pending {
		if update.Source == source {
			n++
		}
	}
	if n == 0 {
		return texts.Of("warnings.none_waiting")
	}
	return texts.Of("warnings.waiting", "n", n)
}

// sentenceEnd makes sure that a text of somebody else ends like a sentence.
func sentenceEnd(text string) string {
	if text = strings.TrimSpace(text); text == "" || strings.HasSuffix(text, ".") {
		return text
	}
	return text + "."
}

// updateSources are the sources of updates in the order of the pages, and what they are called.
var updateSources = []struct{ name, title string }{
	{api.SourceSecurity, "Debian (security)"},
	{api.SourceDebian, "Debian"},
	{api.SourceNginx, "nginx"},
	{api.SourceSury, "PHP"},
	{api.SourceMariaDB, "MariaDB"},
	{api.SourceRedis, "Redis"},
	{api.SourcePanel, "this panel"},
	{api.SourceOther, "other repositories"},
}

// sourceInTitle is originName in the title of a job.
func sourceInTitle(name string) texts.Text {
	switch name {
	case api.SourceSecurity:
		return texts.Of("titles.debian_security")
	case api.SourcePanel:
		return texts.Of("server.panel_in_text")
	case api.SourceOther:
		return texts.Of("server.other_in_text")
	}
	return texts.Verbatim(originName(name))
}

func originName(name string) string {
	for _, source := range updateSources {
		if source.name == name {
			return source.title
		}
	}
	return name // the host of one that the panel does not know
}

// sourceInWarning is what a warning calls a source of updates.
func sourceInWarning(name string) texts.Text {
	switch name {
	case api.SourceSecurity:
		return texts.Of("warnings.debian_security")
	case api.SourcePanel:
		return texts.Of("server.panel_in_text")
	case api.SourceOther:
		return texts.Of("server.other_in_text")
	}
	return texts.Verbatim(originName(name))
}

// repositoryUnread names a repository with its address.
func repositoryUnread(u *api.UpdatesList, name string) texts.Text {
	for _, source := range u.Sources {
		if source.Name == name {
			return texts.Of("warnings.repository_unread", "source", sourceInWarning(name), "host", source.Host)
		}
	}
	return texts.Of("warnings.unknown_repository_unread", "name", name)
}
