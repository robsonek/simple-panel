package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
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

// The dashboard is the first page after the login. It says what needs somebody, and where that
// can be solved. The warnings about SSH are not here, because every page has them.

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
	Kind        string   // danger or warning
	Title, Text string
	Command     string // for the server, "" if there is none
	Path, Link  string // where it can be solved, "" if only on the server
	Section     string // of the page Server that is about it, or "" if it is on top there, like all that is dangerous
	Listed      bool   // that section has it in a list, so it does not say it once more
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
	What   []string
	Sites  []string   // for each of these the site that it is about, or ""
	Keys   [][]string // and the warnings that there could be, see status.Missing
	Reason string
}

// cannotCheck notes that something about the server is not known. keys are those of the warnings that are missing if
// there is a reason for them.
func (h *health) cannotCheck(what, reason string, keys ...string) {
	h.cannotCheckAt("", what, reason, keys...)
}

// cannotCheckAt is cannotCheck for something about a site.
func (h *health) cannotCheckAt(site, what, reason string, keys ...string) {
	for i := range h.Unchecked {
		if h.Unchecked[i].Reason == reason {
			h.Unchecked[i].What, h.Unchecked[i].Sites, h.Unchecked[i].Keys = append(h.Unchecked[i].What, what), append(h.Unchecked[i].Sites, site), append(h.Unchecked[i].Keys, keys)
			return
		}
	}
	h.Unchecked = append(h.Unchecked, unchecked{[]string{what}, []string{site}, [][]string{keys}, reason})
}

// skip notes what was not looked at, because the answer would say nothing right now. That is no trouble, so no page says
// it, and it does not change the exit code of "simple-panel status". But without it, whoever compares two reports would
// take a warning for gone that is only left out. So each place here that leaves one out calls this, or cannotCheck.
// site is "" for the server.
func (h *health) skip(site, what, reason string, keys ...string) {
	h.Skipped = append(h.Skipped, status.Missing{Site: site, What: what, Reason: reason, Keys: keys})
}

// inAgentLog is the reason if the agent has none for the page.
const inAgentLog = "The reason is in the log of the agent."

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
func noAnswer(err error) string {
	if errors.Is(err, errLate) {
		return "The server did not answer in time."
	}
	return agentProblem(err)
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
	aboutSSH          = []string{"ssh-open", "ssh-exceptions", "ssh-old-config", "ssh-config", "ssh-down"}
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
	what string
	keys []string
}{
	// It also says since when the server runs, without which nobody can tell whether something is overdue.
	{"the disks", []string{"disk-full", "reboot-needed", "kernel-guard", "network-rules", "email-pending", "backup-old", "updates-not-seen"}},
	{"the services", aboutServices},
	{"the updates", aboutUpdates},
	{"the backups", aboutBackups},
	{"the certificates", aboutCertificates},
	{"the files of the panel", aboutFiles},
	{"the firewall", []string{"firewall-off", "firewall-open"}},
	{"the sites", aboutSites},
	{"the configuration of nginx", []string{"nginx-config"}},
	{"the settings of the server", []string{"clock"}},
	{"the notifications by mail", []string{"notify-failed", "notify-stopped"}},
	{"what the sites take of the disks", []string{"disk-growing"}},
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
			h.cannotCheck(about.what, agentProblem(problems[i]), about.keys...)
		}
	}
	if h.Server != nil && len(h.Server.Disks)+len(h.Server.UnknownDisks) == 0 {
		h.cannotCheck("the disks", inAgentLog, "disk-full", "disk-growing")
	}
	if h.Server != nil && len(h.Server.UnknownDisks) > 0 {
		h.cannotCheck("the disk with "+enumerate(h.Server.UnknownDisks), inAgentLog, "disk-full", "disk-growing")
	}
	if h.Server != nil && h.Server.EmailUnknown {
		h.cannotCheck("the e-mail address for Let's Encrypt", inAgentLog, "email-pending")
	}
	if h.Files != nil && h.Files.Unclear {
		h.cannotCheck("all files of the panel", inAgentLog, "files-outdated", "files-attention")
	}
	if h.Server != nil && h.Server.NetworkUnknown {
		h.cannotCheck("the rules for what sites reach in the network", "The agent has started and has not looked at them yet.", "network-rules")
	}
	if h.Files != nil && h.Files.Looking {
		h.cannotCheck("the files of the panel", "The agent has started and has not looked at all of them yet.", aboutFiles...)
	}

	if h.Services != nil && h.Services.OldUnknown {
		h.cannotCheck("which services still run the program from before an update", inAgentLog, "service-old-program")
	}

	h.aboutNginx()
	h.aboutServices(s.now())
	h.aboutServer(s.now())
	h.aboutGrowth(s.now())
	h.aboutSettings(hidden)
	h.aboutFirewall()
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
		w.Link = "Go to the server"
	}
	if w.Kind == "danger" {
		w.Section = ""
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
		h.cannotCheck("the configuration of nginx", h.Nginx.Unknown, "nginx-config")
	case h.Nginx.Problem != "":
		h.warn(warning{Key: "nginx-config", Kind: "danger", Path: "/server", Title: "nginx cannot start again with its present files",
			Text:    "nginx says: " + sentenceEnd(strings.TrimPrefix(h.Nginx.Problem, "nginx: [emerg] ")) + "\nThe nginx that runs goes on with what it has read before. But after the next start of the server, nobody would reach any site or this panel. Correct that file, or whatever it names, on the server. Then run this, which also shows all that nginx says:",
			Command: "sudo simple-panel nginx reload"})
	}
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
		title := serviceTitle(service.ServiceRef)
		_, without := serviceEffect(service.Name)
		if text := oldProgram(service); text != "" {
			old := w
			old.Key, old.Kind, old.Title, old.Text = "service-old-program", "warning", title+" still runs the program from before an update", text
			h.warn(old)
		}
		if reason := h.serviceIsBusy(service, now); reason != "" {
			h.skip(w.Site, title, reason, "service-down", "service-off", "service-missing", "service-replaced")
			continue
		}
		switch service.State {
		case api.ServiceFailed, api.ServiceStopped:
			w.Key, w.Kind, w.Title, w.Text = "service-down", "danger", title+" does not run", fmt.Sprintf("As long as that is so, %s.", without)
		case api.ServiceOff:
			w.Key, w.Kind, w.Title, w.Text = "service-off", "warning", title+" is turned off", fmt.Sprintf("Somebody has done that on the server. As long as that is so, %s.", without)
		case api.ServiceRuns:
			if !service.Disabled {
				continue
			}
			w.Key, w.Kind, w.Title, w.Text = "service-off", "warning", title+" does not start again with the server", fmt.Sprintf("Somebody has turned it off, and it was started again since. After the next restart of the server, %s.", without)
		case api.ServiceMissing:
			if service.Instead != "" {
				w.Key, w.Kind, w.Title, w.Command = "service-replaced", "warning", title+" was replaced by "+service.Instead, "sudo apt-get install cron"
				w.Text = "Cron jobs of sites may run with it, but the panel cannot tell whether they do. To have the one back that it knows, run on the server:"
				break
			}
			// The setup installs all of them, and a site has its own as long as it is enabled, so
			// no other one is missing on purpose.
			w.Key, w.Kind, w.Title, w.Text = "service-missing", "danger", title+" is not installed", fmt.Sprintf("As long as that is so, %s. ", without)
			if service.Site == nil {
				w.Text += "The setup installs it again. Run on the server:"
				w.Command = "sudo simple-panel setup"
			} else if site := h.site(*service.Site); site != nil {
				w.Text += "Apply the site again: that puts its files back."
				w.Path, w.Link, w.Section = fmt.Sprintf("/sites/%d/server", site.ID), "Go to the site", ""
			}
		case api.ServiceStarting:
			if service.Since.IsZero() || now.Sub(service.Since) < longStart {
				h.skip(w.Site, title, "It is starting.", "service-down", "service-off", "service-missing", "service-replaced")
				continue
			}
			w.Key, w.Kind, w.Title, w.Text = "service-down", "danger", title+" does not come to the end of its start", fmt.Sprintf("As long as that is so, %s.", without)
		default:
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
		w := warning{Key: "disk-full", Names: []string{disk.Path}, Kind: "warning", Path: diskPath, Link: diskLink, Title: fmt.Sprintf("The disk with %s is %d%% full", disk.Path, disk.Percent),
			Text: "Once it is full, databases stop and uploads fail, and backups on this server stop a little before that. Delete what is not needed, or get a larger one. The page Backups has the command that keeps backups for a shorter time, which makes room at once." + h.largestOn(disk, now)}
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
		h.warn(warning{Key: "reboot-needed", Kind: "warning", Path: "/server", Section: stateSection, Title: "The server has to be restarted", Text: rebootReason(h.Server.Reboot)})
	}
	h.aboutGuards()
	switch problem := sentenceEnd(capital(h.Server.NetworkProblem)); {
	case h.Server.NetworkProblem == "" || !h.Server.NetworkClosed && !h.Server.NetworkInPlace: // see adviceAboutNetwork
	case h.Server.NetworkIdle != "":
		h.warn(warning{Key: "network-rules", Names: []string{networkIdle}, Kind: "warning", Path: "/server", Section: stateSection, Title: "Closed sites do not start",
			Text: "The rules for what they reach in the network were not there when they were to start. The rules are in place again, but these sites still do not start: " + h.Server.NetworkIdle + ". The logs of each site say why. All other sites run as usual."})
	case h.Server.NetworkInPlace:
		h.warn(warning{Key: "network-rules", Names: []string{networkFiles}, Kind: "warning", Path: "/server", Section: stateSection, Title: "It is not known whether closed sites wait for their rules",
			Text: problem + " The rules are in place. But a closed site whose files are damaged could start without them after a restart of the server. The panel looks again every few minutes."})
	default:
		h.warn(warning{Key: "network-rules", Names: []string{networkMissing}, Kind: "warning", Path: "/server", Section: stateSection, Title: networkTitle,
			Text:    problem + " All other sites run as usual. The panel tries it again every few minutes. To see more, run on the server:",
			Command: networkCommand})
	}
	if h.Server.NetworkLoose != "" {
		h.warn(warning{Key: "network-rules", Names: []string{networkFiles}, Kind: "warning", Path: "/server", Section: stateSection, Title: "Closed sites could start without their rules",
			Text: "Somebody has changed or deleted a file simple-panel-network.conf of these closed sites: " + h.Server.NetworkLoose + ". As long as that is so, they start after a restart of the server also if the rules for what they reach in the network are missing. The page of the site names the file. To have it written anew, apply the settings of the site again."})
	}
	if h.Server.NetworkWaited != "" {
		h.warn(warning{Key: "network-rules", Names: []string{networkStart}, Kind: "warning", Path: "/server", Section: stateSection, Title: "Closed sites did not start with the server",
			Text:    "The rules for what they reach in the network could not be loaded then, and without them a closed site does not start: " + h.Server.NetworkWaited + ". The panel starts them once the rules are there. It could happen at the next start again, and this stays until then. To see why, run on the server:",
			Command: "sudo journalctl --boot --unit=simple-panel-network"})
	}
}

// aboutGuards says what sites are not kept from, with what helps against just that.
func (h *health) aboutGuards() {
	var kernel []string
	add := func(about, title, text, command string) {
		h.warn(warning{Key: "kernel-guard", Names: []string{about}, Kind: "warning", Path: "/server", Section: stateSection, Title: title, Text: text, Command: command})
	}
	for _, one := range h.Server.Unguarded {
		what := sentenceEnd(capital(one.What))
		switch one.About {
		case api.UnguardedName:
			add(one.About, "A site can hear what this server starts", what+" It can do nothing with that but learn. To end it, turn that site off in the panel. Its programs end within half a minute, and right after that the panel takes the name, so this line goes. Then turn the site on again. A restart of the server ends it as well.", "")
		case api.UnguardedModule:
			add(one.About, "The kernel has a module that no site needs", what+" It goes when the server restarts, so nothing has to be done before the next restart.", "")
		case api.UnguardedPeople:
			add(one.About, "An account can be kept from what only sites should be kept from", what+" Nothing is open that should not be. A restart of the server mostly puts it right. The page Server names the accounts.", "")
		case api.UnguardedStart:
			add(one.About, "Sites were not kept from everything", what+" The panel makes up for it as far as it can, but what sites have opened before that stays until they end it. A restart of the server puts it right, if the unit works again. To see how it is, run on the server:",
				"sudo systemctl status simple-panel-guard")
		default:
			kernel = append(kernel, one.What)
		}
	}
	if len(kernel) > 0 {
		add(api.UnguardedKernel, "The kernel does not keep sites from all that it should", "Sites go on as before, but this is not as it should be: "+sentenceEnd(strings.Join(kernel, "; "))+
			" The panel tries it at every start. A kernel of your own, or a server that is a container, may not have what it takes. To try it again, run on the server:",
			"sudo systemctl restart simple-panel-agent")
	}
}

func (h *health) aboutFirewall() {
	if h.Firewall == nil {
		return
	}
	add := func(key, title string) {
		h.warn(warning{Key: key, Kind: "danger", Title: title, Text: "Every program on this server that listens on a port can then be reached from outside, those of sites included.", Path: "/firewall", Link: "Go to the firewall"})
	}
	switch {
	case !h.Firewall.Installed:
		add("firewall-off", "This server has no firewall")
	case !h.Firewall.Active:
		add("firewall-off", "The firewall is off")
	case letsInAll(*h.Firewall):
		add("firewall-open", "The firewall lets in whatever no rule is about")
	case !isFirewallOn(*h.Firewall):
		h.cannotCheck("what the firewall does with connections that no rule is about", "It gives an answer that the panel does not know. Look at the output of ufw status verbose on the server.", "firewall-open")
	}
	if !h.Firewall.Installed || !h.Firewall.Active {
		h.skip("", "what the firewall lets in", "There is none, or it is off.", "firewall-open")
	}
}

// rebootReason says what waits for a restart of the server.
func rebootReason(needed *api.RebootNeeded) string {
	if len(needed.Packages) == 0 {
		return "Updates that are installed only take effect after that."
	}
	return "These updates are installed, but only take effect after that: " + strings.Join(needed.Packages, ", ") + "."
}

func (h *health) aboutBackups(s *server) {
	if h.Backups == nil {
		return
	}
	var names []string
	add := func(key, kind, title, text string) {
		h.warn(warning{Key: key, Names: names, Kind: kind, Title: title, Text: text, Path: "/backups", Link: "Go to the backups"})
	}
	if !h.Backups.Ready {
		add("backup-none", "danger", "This server makes no backups", "What is lost or deleted cannot be had back.")
		h.skip("", "how the backups go", "There are none.", aboutBackups...)
		return
	}
	switch {
	case h.Backups.NextUnknown:
		h.cannotCheck("when the next backup runs", inAgentLog, "backup-unscheduled")
	case h.Backups.NextLater:
		h.skip("", "when the next backup runs", "One runs right now.", "backup-unscheduled")
	case h.Backups.Next.IsZero():
		add("backup-unscheduled", "danger", "No backup is scheduled", "Somebody has turned the timer off.")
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
		title, condition := "Backups: "+placeNames[p.Name], h.conditionOf(p, s.now())
		switch condition {
		case placeWell:
		case placeNotKnown:
			if h.Server != nil { // or that is said already, see dashboardQuestions
				h.cannotCheck("since when the server runs", inAgentLog, "backup-old")
			}
		case placeCatchesUp:
			h.skip("", "whether the backups are too old", "The server was off for some time, and makes one now.", aboutSavedSites...)
		case placeOld, placeNeverComplete, placeNeverUsed:
			text := texts.InEnglish(condition.whatIsWrong(limit))
			if own.Error != "" {
				text += " The last attempt did not succeed: " + own.Error
			}
			add("backup-old", "danger", title, text)
		case placeFailed:
			add("backup-failed", "danger", title, "The last backup did not succeed: "+own.Error)
			if h.makesUp(p, s.now()) {
				h.skip("", "whether the backups are too old", "The server was off for some time, and makes one now.", "backup-old")
			}
		case placeNew: // after a restart of the server, that is said again only once it has run for long enough
			h.skip("", "whether the backups are too old", "None has ended yet in a place, and none is overdue.", "backup-old")
		}
		if p.CheckError != "" {
			add("backup-damaged", "danger", title, "The last check has found a problem, so backups there may be damaged: "+p.CheckError)
		}
		if p.ExpiryError != "" {
			add("backup-not-expiring", "warning", title, "New backups are made, but no old one is deleted at present, so they need more and more space: "+sentenceEnd(p.ExpiryError))
		}
	}
	if names = nil; !remote {
		add("backup-no-remote", "warning", "The backups are only on this server", "If its disk breaks or somebody takes the server over, they are lost with the sites.")
	}
}

// makesUp reports whether a server that was off makes the backup now that it has missed, or is about to. Until that has
// ended, it is no wonder that what is there is old.
func (h *health) makesUp(p api.BackupPlace, now time.Time) bool {
	return h.Server != nil && now.Sub(h.Server.Started) < backupAgeLimit(h.Backups.Hours) && (h.Backups.Running || catchesUp(h.Backups.Next, p.LastRun, h.Server.Started, now))
}

// inPlaces are the places within a sentence.
var inPlaces = map[string]string{api.BackupLocal: "on this server", api.BackupRemote: "in the remote place"}

const (
	shownFailures = 5   // sites with their reasons in a warning
	namedFailures = 30  // sites by their names alone
	mostReason    = 400 // characters of one: a site can have chosen a part of it, such as the name of a file
	shownLost     = 3   // databases of one site
)

// failedSite is a site whose last backup did not succeed in some places.
type failedSite struct {
	name    string
	places  []string // where, in words
	reasons []string // for each of them
	lost    []string // the databases that are not in its backups although all else is
}

func (f *failedSite) add(place string, one api.BackupSite) {
	if len(one.Lacks) == 0 {
		f.places, f.reasons = append(f.places, place), append(f.reasons, one.Error)
	}
	for _, database := range one.Lacks {
		if !slices.Contains(f.lost, database) {
			f.lost = append(f.lost, database)
		}
	}
}

// String has the reason for each place, or one if it is the same in all of them.
func (f *failedSite) String() string {
	if len(f.reasons) == 0 {
		return f.name + ": the last one lacked a database."
	}
	var texts []string
	for i, reason := range f.reasons {
		if slices.Index(f.reasons, reason) < i {
			continue
		}
		var places []string
		for j, place := range f.places {
			if f.reasons[j] == reason {
				places = append(places, place)
			}
		}
		texts = append(texts, enumerate(places)+": "+sentenceEnd(notify.Cut(status.Line(reason), mostReason)))
	}
	return f.name + ", " + strings.Join(texts, " And ")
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
func namesOfFailed(sites []*failedSite) (names []string, sentence string) {
	for _, f := range sites {
		names = append(names, f.name)
	}
	if len(sites) == 1 {
		return names, ""
	}
	shown := names
	if more := len(names) - namedFailures; more > 0 {
		shown = append(slices.Clone(names[:namedFailures]), counted(more, "other"))
	}
	return names, " It is about " + enumerate(shown) + "."
}

// eachFailure has a line for each of the first sites.
func eachFailure(sites []*failedSite, line func(*failedSite) string) string {
	var lines []string
	for _, f := range sites[:min(len(sites), shownFailures)] {
		lines = append(lines, line(f))
	}
	if more := len(sites) - shownFailures; more > 0 {
		lines = append(lines, fmt.Sprintf("The page Backups has the reasons of the other %d.", more))
	}
	return "\n" + strings.Join(lines, "\n")
}

func (h *health) failureOf(kind string, sites []*failedSite) warning {
	w := warning{Key: "backup-failed", Kind: kind, Path: "/backups", Link: "Go to the backups"}
	one, name, many := len(sites) == 1, sites[0].name, counted(len(sites), "site")
	switch {
	case kind == "danger" && one:
		w.Title, w.Text = name+" has no recent backup", "Its backups do not succeed, so what changes on it is saved nowhere."
	case kind == "danger":
		w.Title, w.Text = many+" have no recent backup", "Their backups do not succeed, so what changes on them is saved nowhere."
	case one:
		w.Title, w.Text = "The last backup of "+name+" did not succeed", "Its earlier backups stay, and the next attempt comes by itself."
		if !slices.ContainsFunc(h.savedSites(name), func(one api.BackupSite) bool { return !one.LastSuccess.IsZero() || !one.LastSaved.IsZero() }) {
			w.Text = "It has none yet. The next attempt comes by itself."
		}
	default:
		w.Title, w.Text = "The last backups of "+many+" did not succeed", "Earlier backups stay, and the next attempt comes by itself."
	}
	names, about := namesOfFailed(sites)
	w.Names = names
	w.Text += about + " The tab Backups of a site starts one at once." + eachFailure(sites, (*failedSite).String)
	return w
}

// lossOf is about sites that are saved but for a database that MariaDB has lost. No other attempt ends that, only the
// owner. What he has to do comes before the names of the databases, of which a site can have many.
func lossOf(sites []*failedSite) warning {
	w := warning{Key: "backup-lacks", Kind: "warning", Path: "/backups", Link: "Go to the backups", Title: "The backups of " + sites[0].name + " lack a database"}
	if len(sites) > 1 {
		w.Title = "The backups of " + counted(len(sites), "site") + " lack a database"
	}
	names, about := namesOfFailed(sites)
	w.Names = names
	w.Text = whatToDoAboutLoss + about + eachFailure(sites, func(f *failedSite) string { return f.name + ": " + someLost(f.lost) + "." })
	return w
}

const whatToDoAboutLoss = "MariaDB does not have it any more. Everything else is saved. Restore the databases from an earlier backup on the tab Backups of the site, or delete the database on its tab Databases if it can go. Until then, each new backup lacks it."

// someLost names a few of the databases of a site, which can have many with long names.
func someLost(databases []string) string {
	text := strings.Join(databases[:min(len(databases), shownLost)], ", ")
	if more := len(databases) - shownLost; more > 0 {
		text += " and " + counted(more, "other")
	}
	return text
}

func (h *health) aboutCertificates(now time.Time) {
	if h.Certificates == nil {
		return
	}
	for _, cert := range h.Certificates.Certificates {
		w := warning{Kind: "danger"}
		what := "The certificate of the panel"
		if cert.Site != nil {
			w.Site = cert.Site.String()
			what = "The certificate of " + cert.Site.String()
			if site := h.site(*cert.Site); site != nil {
				w.Path, w.Link = fmt.Sprintf("/sites/%d/tls", site.ID), "Go to the certificate"
			}
		} else {
			w.Command = "sudo simple-panel setup"
		}
		if cert.Site != nil && (h.isWorkedOn(*cert.Site) || h.isOrdered(*cert.Site)) && (cert.NotAfter.IsZero() || h.waitsForLetsEncrypt(cert)) {
			h.skip(w.Site, what, "It is being ordered, or the site is being changed.", aboutCertificates...)
			continue
		}
		switch left := cert.NotAfter.Sub(now); {
		case cert.NotAfter.IsZero():
			w.Key, w.Title, w.Text = "certificate-missing", strings.Replace(what, "The certificate of", "There is no certificate for", 1), "It is missing or cannot be read. Browsers refuse the connection."
		case left <= 0:
			w.Key, w.Title, w.Text = "certificate-expired", what+" has expired", "Browsers warn everybody who opens it."
		case h.waitsForLetsEncrypt(cert):
			w.Kind = "warning"
			w.Key, w.Title, w.Text = "certificate-not-real", cert.Site.String()+" has no trusted certificate", "It is to have one from Let's Encrypt, but still uses one that the server has signed itself, so browsers warn everybody who opens it. The tab Certificate of the site says what is in the way."
		case left < soonExpired:
			w.Kind = "warning"
			w.Key, w.Title, w.Text = "certificate-ends", what+" ends on "+cert.NotAfter.UTC().Format("2 Jan 2006, 15:04 UTC"), h.whoRenews(cert)
		default:
			continue
		}
		h.warn(w)
	}
}

// whoRenews says what is to be done about a certificate that ends soon, which depends on where it is
// from.
func (h *health) whoRenews(cert api.UsedCertificate) string {
	const (
		ordered = "It is from Let's Encrypt and should have been renewed long before that. "
		own     = "The server has signed it itself. "
	)
	if cert.Site == nil { // with a command
		if cert.SelfSigned {
			return own + "To get a new one, run on the server:"
		}
		return ordered + "To renew it, or to see what is in the way, run on the server:"
	}
	site := h.site(*cert.Site)
	if site == nil {
		return "One from Let's Encrypt should have been renewed long before that. One that you have uploaded needs a new one from you."
	}
	switch site.Spec.TLS.Mode {
	case api.TLSLetsEncrypt:
		return ordered + "The tab Certificate of the site says what is in the way."
	case api.TLSCustom:
		return "You have uploaded it, so the panel cannot renew it. Upload a new one before that."
	}
	return own + "Apply the site again: that makes a new one."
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
			h.cannotCheck("the sites", inAgentLog, aboutSites...)
		}
	}
	for _, site := range h.Sites {
		name, path := site.Spec.Domain.String(), fmt.Sprintf("/sites/%d", site.ID)
		trouble := h.troubles[site.ID]
		if trouble != nil {
			w := warning{Key: trouble.Key, Site: name, Kind: trouble.Kind, Title: trouble.Title, Text: trouble.Text, Path: path, Link: "Go to the site"}
			if trouble.Missing && h.Backups != nil && slices.ContainsFunc(h.Backups.Deleted, func(d api.DeletedSite) bool { return d.Domain == site.Spec.Domain }) {
				w.Text += " There are backups of it."
				w.Path, w.Link = path+"/backups", "Restore the site"
			}
			h.warn(w)
		}
		// Its page has both. One of them is enough here.
		if site.Status() == store.SiteAttention && (trouble == nil || trouble.Kind != "danger") {
			h.warn(warning{Key: "site-failed", Site: name, Kind: "danger", Title: name + " needs attention", Text: "Its last change did not succeed, so the server may not have what the panel shows.", Path: path, Link: "Go to the site"})
		}
		if site.Spec.PHP == nil {
			continue
		}
		if text := unsupported(site.Spec.PHP.Version, now); text != "" {
			h.warn(warning{Key: "php-old", Site: name, Kind: "warning", Title: name + " runs an old PHP", Text: text + " Choose a newer version.", Path: path + "/settings", Link: "Go to its settings"})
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
	addTo := func(section, key, kind, title, text string) {
		h.warn(warning{Key: key, Names: names, Kind: kind, Title: title, Text: text, Path: "/server", Section: section})
	}
	add := func(key, kind, title, text string) { addTo(updatesSection, key, kind, title, text) }
	automatic := func(key, kind, title, text string) { addTo(automaticSection, key, kind, title, text) }
	listed := func() { h.Warnings[len(h.Warnings)-1].Listed = true }
	h.skipUpdates(u)
	switch {
	case u.Unknown != "" && u.Looking: // which is no trouble: the server or the agent has just started
		h.cannotCheck("the pending updates", sentenceEnd(u.Unknown), aboutUpdates...)
	case u.Unknown != "":
		add("updates-unknown", "warning", "The pending updates are not known", sentenceEnd(u.Unknown))
	}
	if len(u.Off) > 0 {
		automatic("updates-off", "danger", "No updates are installed by themselves", "Security updates of Debian are not either. The reason: "+strings.Join(u.Off, "; ")+".")
	} else if !u.Security {
		automatic("updates-off", "danger", "Security updates of Debian are not installed by themselves", "A file of your own in /etc/apt/apt.conf.d leaves them out of Unattended-Upgrade::Origins-Pattern.")
	}
	if len(u.Overdue) > 0 && len(u.Off) == 0 && u.Security {
		automatic("updates-overdue", "warning", "Security updates of Debian have been waiting since "+u.OverdueSince.UTC().Format("2 Jan 2006, 15:04 UTC"),
			"They should have been installed by themselves: "+some(u.Overdue)+". What keeps them from it is in /var/log/unattended-upgrades/unattended-upgrades.log on the server. The list of pending updates has a button that installs them now.")
	}
	if script := u.Script; script != nil && now.Sub(script.Since) > longScript {
		title, text := "Work on packages has been going on since "+script.Since.UTC().Format("2 Jan 2006, 15:04 UTC"), "This is running: "+script.Command+"\n"
		if script.Package != "" {
			title = "A script of the package " + script.Package + " has been running since " + script.Since.UTC().Format("2 Jan 2006, 15:04 UTC")
		}
		if script.Waits != "" {
			text += "It waits for: " + script.Waits + "\n"
		}
		w := warning{Key: "packages-stuck", Kind: "warning", Path: "/server", Section: updatesSection, Title: title, Text: text + "Until it ends, nothing else can be installed, not even security updates. "}
		if script.PID == "" {
			w.Text += "Do not end dpkg itself: that leaves packages half installed. The log on the server may say more: /var/log/dpkg.log"
		} else {
			w.Text += "The installation then fails if somebody ends it, and the page Server can finish that. If it hangs, end it on the server:"
			w.Command = "sudo kill " + script.PID
		}
		h.warn(w)
	}
	if !u.KeptSince.IsZero() {
		back := slices.DeleteFunc(slices.Clone(u.Kept), func(name string) bool { return slices.Contains(u.Held, name) })
		add("updates-held", "warning", "Updates of "+some(back)+" are held back", "The first one has been waiting since "+u.KeptSince.UTC().Format("2 Jan 2006")+". Nobody installs them, not even if they are security updates, because they do not go together with what is installed, or others would have to be removed for them. The page Server says how to look at that.")
		listed()
	}
	for _, source := range u.Sources {
		name := originName(source.Name)
		names = []string{source.Name}
		switch {
		case source.Host == "": // see below
		case !source.Auto && source.Really:
			automatic("updates-off", "warning", "Automatic updates of "+name+" are turned off, but go on", fmt.Sprintf("A file of your own in /etc/apt/apt.conf.d has the pattern %q.", source.Pattern))
		case !source.Auto:
			automatic("updates-off", "warning", "Automatic updates of "+name+" are turned off", waitingUpdates(u, source.Name)+" Security updates wait as well, until somebody installs them on the page Server.")
			if len(u.Off) == 0 && !u.Unmet { // or the page only says that all is blocked
				listed()
			}
		case !source.Really && len(u.Off) == 0:
			automatic("updates-off", "warning", "Updates of "+name+" are not installed by themselves", "A file of your own in /etc/apt/apt.conf.d leaves them out.")
		}
		switch {
		case source.Altered != "" && source.Host == "":
			automatic("repository", "warning", "The repository of "+name+" was changed", source.Altered+" does not say where the repository is, so the panel does not know its updates. If that was not on purpose, run install.sh again.")
		case source.Altered != "":
			h.warn(warning{Key: "repository", Names: names, Kind: "warning", Path: "/server", Section: automaticSection, Title: "The repository of " + name + " was changed", Command: "sudo simple-panel setup",
				Text: fmt.Sprintf("%s is gone or has another content than the panel gives it, so the panel does not renew the key of the repository. If that was not on purpose, run this on the server:", source.Altered)})
		case !source.KeyEnds.IsZero():
			automatic("repository", "warning", "The key of the repository of "+name+" ends on "+source.KeyEnds.UTC().Format("2 Jan 2006, 15:04 UTC"), "After that there are no updates from it, not even security updates. The panel looks for a newer one every day, but has none: "+sentenceEnd(source.KeyProblem))
		}
	}
	for _, problem := range u.Problems {
		title := "A list of packages cannot be read"
		names = nil
		if problem.Source != "" {
			names = []string{problem.Source}
			title = "The repository " + sourceHost(u, problem.Source) + " cannot be read or verified"
		}
		add("repository", "warning", title, "There are no updates from it until that works again: "+sentenceEnd(problem.Message))
	}
	names = nil
	switch {
	// If only some of them could not be read, that is said above.
	case !u.Tried.IsZero() && now.Sub(u.Tried) > staleLists:
		add("updates-not-seen", "warning", "Updates have not been looked for since "+u.Tried.UTC().Format("2 Jan 2006, 15:04 UTC"), "What is pending may therefore not be all.")
	case u.Tried.IsZero() && !u.Soon && h.Server != nil && !h.Server.Started.IsZero() && now.Sub(h.Server.Started) > day:
		add("updates-not-seen", "warning", "Updates were never looked for", "What is pending may therefore not be all.")
	case u.Tried.IsZero():
		h.skip("", "whether the server looks for updates", "It has not been running for long.", "updates-not-seen")
	}
	if len(u.Unfinished) > 0 {
		add("packages-broken", "danger", "Packages are only half installed", strings.Join(u.Unfinished, ", ")+". Whatever needs them may not work. The page Server can finish that.")
	} else if u.Unmet {
		add("packages-broken", "danger", "The versions of some packages do not go together", "An installation was cut off between packages that need each other. Until that is finished, nothing else can be installed, not even security updates. The page Server can finish it.")
	}
	if last := u.Last; last != nil && !last.Running {
		if last.Ended.IsZero() {
			add("updates-failed", "danger", "The last installation of updates was cut off", "It began at "+last.Began.UTC().Format("2 Jan 2006, 15:04 UTC")+". Install the updates again: that finishes it.")
		} else if last.Error != "" {
			add("updates-failed", "warning", "The last installation of updates did not succeed", sentenceEnd(last.Error))
		}
	}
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
		w.Key, w.Title, w.Command = "notify-failed", "No mails about problems go out", "sudo simple-panel notify setup"
		w.Text = "Their settings cannot be read. Until you enter them again, new problems are only here. Run on the server:"
	case n.Stopped:
		w.Key, w.Title, w.Command = "notify-stopped", "Nobody looks for problems to send a mail about", "sudo systemctl enable "+notify.Timer+"; sudo systemctl restart "+notify.Timer
		w.Text = "The timer for that is off, or nothing has come of it for an hour. Until that is over, new problems are only here. To turn it on again, run on the server:"
	case n.Failing != "" && n.Long:
		w.Key, w.Title, w.Command = "notify-failed", "No mails about problems go out", "sudo simple-panel notify test"
		w.Text = "Since " + n.Since.UTC().Format("2 Jan 2006, 15:04 UTC") + ": " + sentenceEnd(n.Failing) + " New problems are only here until then. If the settings are right, the next attempt comes by itself. To correct them, use notify setup in place of notify test. Run on the server:"
	default:
		return
	}
	h.warn(w)
}

func (h *health) aboutEmail() {
	if slices.ContainsFunc(h.pending, func(job store.Job) bool { return job.Op == api.OpTLSEmail }) {
		h.skip("", "the e-mail address for Let's Encrypt", "It is being changed right now.", "email-pending")
	} else if h.Server != nil && h.Server.EmailPending {
		h.warn(warning{Key: "email-pending", Kind: "warning", Path: "/server", Section: emailSection, Title: "Let's Encrypt may still have the earlier e-mail address",
			Text: "The panel has " + h.Server.Email + ", but the account at Let's Encrypt has not got that yet, or it is not known. Change the address again. The last attempt says what was in the way."})
	}
}

func (h *health) aboutFiles() {
	if h.Files == nil {
		return
	}
	if len(h.Files.Problems) > 0 {
		h.warn(warning{Key: "files-outdated", Kind: "warning", Path: "/server", Section: filesSection, Title: "Some files are still those of an earlier version of the panel",
			Text: "They could not be brought up to date, so what is new in them does not work yet. The panel tries again by itself. " + sentenceEnd(strings.Join(h.Files.Problems, "; "))})
	}
	if len(h.Files.Notes) > 0 {
		var text []string
		for _, note := range h.Files.Notes {
			text = append(text, sentenceEnd(note))
		}
		h.warn(warning{Key: "files-attention", Kind: "warning", Path: "/server", Section: filesSection, Title: "Something about the files of the panel is not as it should be", Text: strings.Join(text, " ")})
	}
	if len(h.Files.Changed) > 0 {
		var paths []string
		for _, f := range h.Files.Changed {
			paths = append(paths, f.Path)
		}
		h.warn(warning{Key: "files-changed", Names: paths, Kind: "warning", Path: "/server", Section: filesSection, Listed: true, Title: "Files of the panel were changed or deleted by hand",
			Text: "The panel leaves them like that, so new versions of it do not improve them: " + strings.Join(paths, ", ") + "."})
	}
}

// some names a few of many.
func some(names []string) string {
	const most = 5
	if len(names) <= most {
		return enumerate(names)
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}

// waitingUpdates counts the updates of a source.
func waitingUpdates(u *api.UpdatesList, source string) string {
	if u.Unknown != "" || u.Unmet {
		return "How many are waiting is not known right now."
	}
	n := 0
	for _, update := range u.Pending {
		if update.Source == source {
			n++
		}
	}
	if n == 0 {
		return "No update is waiting right now."
	}
	if n == 1 {
		return "1 update is waiting."
	}
	return fmt.Sprintf("%d updates are waiting.", n)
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

func originName(name string) string {
	for _, source := range updateSources {
		if source.name == name {
			return source.title
		}
	}
	return name // the host of one that the panel does not know
}

// sourceHost is originName with the address, for a message about the repository.
func sourceHost(u *api.UpdatesList, name string) string {
	for _, source := range u.Sources {
		if source.Name == name {
			return fmt.Sprintf("of %s (%s)", originName(name), source.Host)
		}
	}
	return name
}

// dashboard is the data of the page.
type dashboard struct {
	*health
	Calm   bool // nothing needs anybody, not even SSH, and everything was checked
	Jobs   []store.Job
	Backup time.Time // the last complete one, zero if there is none or it is not known

	Advised string // how much advice there is besides the warnings, or ""
}

const shownJobs = 5

func (s *server) home(w http.ResponseWriter, r *http.Request) error {
	s.importSites(r)
	h, err := s.pageHealth(r.Context())
	if err != nil {
		return err
	}
	for _, unknown := range h.NotKnown { // the page of the server has these in the card about them
		for i, what := range unknown.What {
			h.cannotCheck(what, unknown.Reason, unknown.Keys[i]...)
		}
	}
	view := dashboard{health: h, Advised: h.advised(), Calm: len(h.Warnings) == 0 && len(h.Unchecked) == 0 && h.Server != nil && !sshNeedsAttention(h.Server.SSH)}
	if view.Jobs, err = s.Store.RecentJobs(r.Context(), shownJobs); err != nil {
		return err
	}
	if h.Backups != nil {
		for _, place := range h.Backups.Places {
			if last := itself(place).LastSuccess; last.After(view.Backup) {
				view.Backup = last
			}
		}
	}
	return s.render(w, r, http.StatusOK, "dashboard", "Dashboard", view)
}

// sshNeedsAttention reports whether the layout shows a warning about SSH.
func sshNeedsAttention(ssh api.SSHStatus) bool {
	return ssh.Passwords || ssh.Root || len(ssh.Exceptions) > 0 || ssh.Unclear || ssh.Stale || ssh.Broken || ssh.Down || len(ssh.ShutOut) > 0 || ssh.ShutOutUnknown
}
