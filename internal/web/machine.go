package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// This is the page about the server as a whole: how it is, its services, and its updates.

// maxLooks is how often an installation asks again if apt is not ready yet. Each time takes the
// agent about a second.
const maxLooks = 8

// serverOps are the operations that this page starts.
var serverOps = []string{api.OpServiceRestart, api.OpUpdatesLook, api.OpUpdatesInstall, api.OpUpdatesMode, api.OpServerReboot, api.OpFilesRepair, api.OpTLSEmail}

// serviceTitle is what the pages call a service.
func serviceTitle(ref api.ServiceRef) string {
	switch ref.Name {
	case api.ServiceMariaDB:
		return "MariaDB"
	case api.ServicePHP:
		return "PHP of " + ref.Site.String()
	}
	return ref.Name
}

// serviceEffect says what a restart of a service interrupts, and what is missing without it.
func serviceEffect(name string) (restart, without string) {
	switch name {
	case api.ServiceNginx:
		return "All sites and this panel cannot be reached for a moment, and downloads that are running are cut off.", "nobody can reach any site"
	case api.ServiceMariaDB:
		return "All databases are gone for some seconds, on a busy server for longer. Until then, sites that need one show errors.", "sites have no database"
	case api.ServiceFail2ban:
		return "Sites are not affected. Addresses that are blocked stay blocked.", "nobody is kept from guessing passwords"
	case api.ServiceCron:
		return "Sites are not affected. Jobs that are running go on, and one that is due in this moment may be left out.", "no cron job of any site runs"
	case api.ServicePHP:
		return "Requests that this site is answering have up to 10 seconds to end, and new ones wait for that long.", "the site shows only errors"
	}
	return "", "it cannot do its work"
}

// oldProgram says why a service still runs the program from before an update, or returns "".
func oldProgram(s api.ServiceState) string {
	if s.OldSince.IsZero() {
		return ""
	}
	return fmt.Sprintf("It was not restarted after the update of %s, so what that has fixed is not in force: %s The server tries it again every 15 minutes, and this goes away once it has worked.", backupTime(s.OldSince), sentenceEnd(s.OldReason))
}

// isDown reports whether a service does not run, so that starting it interrupts nothing.
func isDown(state string) bool {
	return state == api.ServiceStopped || state == api.ServiceFailed || state == api.ServiceOff
}

// siteOf returns the site of a service, or "" for one of the server.
func siteOf(ref api.ServiceRef) string {
	if ref.Site == nil {
		return ""
	}
	return ref.Site.String()
}

// serviceRow is a service in the list.
type serviceRow struct {
	api.ServiceState
	statusLabel
	Title     texts.Text
	Without   texts.Text // what is missing because it does not run, or nil
	Old       string     // why it runs an old program, or ""
	Enable    string     // the command that has it start again with the server, or ""
	Install   string     // the command that brings back one that was replaced, or ""
	SiteID    int64      // for the PHP of a site that the panel knows
	Can, Down bool       // it can be restarted here, and that is a start because it does not run
	Unlisted  bool       // only the server has the site
	OnlyUntil bool       // the PHP of a site runs, but only until the server restarts
}

// doubtsAboutPHP returns why the PHP of a site does not run as usual. "All running" is only about those without any.
func doubtsAboutPHP(service api.ServiceState) (doubts []string) {
	for _, one := range []struct {
		doubt bool
		why   string
	}{
		{service.State != api.ServiceRuns || service.Instead != "", "it does not run"},
		{service.Disabled, "it does not start again with the server"},
		{!service.OldSince.IsZero() || service.OldReason != "", "it runs the program from before an update"},
	} {
		if one.doubt {
			doubts = append(doubts, one.why)
		}
	}
	return doubts
}

// missesWithout is what is missing as long as a service does not run.
var missesWithout = map[string]texts.Text{
	api.ServiceNginx:    texts.Of("server.without_nginx"),
	api.ServiceMariaDB:  texts.Of("server.without_mariadb"),
	api.ServiceFail2ban: texts.Of("server.without_fail2ban"),
	api.ServiceCron:     texts.Of("server.without_cron"),
	api.ServicePHP:      texts.Of("server.without_php"),
}

// serviceRows returns the services that need a row of their own, and apart from them the PHP of all sites where it runs as
// usual.
func (h *health) serviceRows() (rows, php []serviceRow) {
	if h.Services == nil {
		return nil, nil
	}
	for _, service := range h.Services.Services {
		row := serviceRow{ServiceState: service, Title: texts.Verbatim(serviceTitle(service.ServiceRef)), Can: true, Down: isDown(service.State), Old: oldProgram(service)}
		if row.Down {
			row.Without = missesWithout[service.Name]
		}
		switch service.State {
		case api.ServiceRuns:
			row.statusLabel = statusLabel{texts.Of("server.running"), "status-green"}
			if service.Disabled {
				row.statusLabel = statusLabel{texts.Of("server.running_but_off"), "status-orange"}
				if service.Site == nil {
					row.Enable = "sudo systemctl enable " + service.Name + ".service"
				}
			} else if row.Old != "" {
				row.statusLabel = statusLabel{texts.Of("server.running_but_old"), "status-orange"}
			}
		case api.ServiceStarting:
			row.statusLabel = statusLabel{texts.Of("server.starting"), "status-blue"}
		case api.ServiceStopped:
			row.statusLabel = statusLabel{texts.Of("server.stopped"), "status-red"}
		case api.ServiceFailed:
			row.statusLabel = statusLabel{texts.Of("server.failed"), "status-red"}
		case api.ServiceOff:
			row.statusLabel = statusLabel{texts.Of("server.turned_off"), "status-orange"}
		default:
			row.statusLabel, row.Can = statusLabel{texts.Of("server.not_installed"), "status-red"}, false
			if service.Instead != "" {
				row.statusLabel, row.Install = statusLabel{texts.Of("server.replaced", "package", service.Instead), "status-orange"}, "sudo apt-get install cron"
			}
		}
		if service.Site == nil {
			rows = append(rows, row)
			continue
		}
		if site := h.site(*service.Site); site != nil {
			row.SiteID = site.ID
		} else {
			row.Can, row.Unlisted = false, true
		}
		row.OnlyUntil = service.Disabled && service.State == api.ServiceRuns
		if len(doubtsAboutPHP(service)) == 0 {
			row.Title = texts.Verbatim(service.Site.String())
			php = append(php, row)
			continue
		}
		row.Title = texts.Of("server.php_of", "site", *service.Site)
		rows = append(rows, row)
	}
	return rows, php
}

// listOf stands for a list of updates, so that nobody installs another one than the page has shown.
func listOf(pending []api.Update) string {
	h := sha256.New()
	for _, u := range pending {
		fmt.Fprintf(h, "%q %q %q %q\n", u.Name, u.From, u.To, u.Source)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// machineView is the data of the page.
type machineView struct {
	*health
	Bars    []bar                // what is dangerous
	Unknown []unchecked          // what could not be checked
	About   map[string][]warning // what can wait, by section

	Services []serviceRow
	PHP      []serviceRow // of the sites where it runs as usual
	// OldUnknown: nobody can tell which services still run the program from before an update.
	OldUnknown bool
	Advised    bool       // everything is known that a recommendation could be about
	Up         texts.Text // for how long the server has been running, or nil
	Reboot     time.Time  // from when on it can be restarted, if that is not possible yet
	Pending    *updatesView
	Jobs       []store.Job
	Wait       string     // see waitForServer
	Notice     texts.Text // why what was sent was not done, or nil

	Email, EmailError string // of the form
}

func (s *server) serverPage(w http.ResponseWriter, r *http.Request) error {
	return s.renderServer(w, r, http.StatusOK, nil)
}

func (s *server) renderServer(w http.ResponseWriter, r *http.Request, status int, notice texts.Text) error {
	return s.renderMachine(w, r, status, machineView{Notice: notice})
}

// renderMachine fills in all of view but what its caller knows.
func (s *server) renderMachine(w http.ResponseWriter, r *http.Request, status int, view machineView) error {
	jobs, err := s.Store.PendingJobs(r.Context(), serverOps...)
	if err != nil {
		return err
	}
	h, err := s.pageHealth(r.Context())
	if err != nil {
		return err
	}
	view.health, view.Jobs = h, jobs
	view.Services, view.PHP = h.serviceRows()
	view.Advised = len(h.doubtsAboutAdvice()) == 0
	view.OldUnknown = h.Services != nil && h.Services.OldUnknown
	view.Bars, view.Unknown, view.About, view.Pending = h.bars(view.Services, s.now()), h.unknownHere(), h.waiting(), h.updatesView(s.now())
	if h.Server != nil {
		if view.EmailError == "" {
			view.Email = h.Server.Email
		}
		if !h.Server.Started.IsZero() {
			view.Up = uptime(h.Server.Started, s.now())
		}
		if at := h.Server.Started.Add(api.RebootAfter); s.now().Before(at) {
			view.Reboot = at
		}
	}
	ids := url.Values{}
	for _, job := range jobs {
		ids.Add("job", strconv.FormatInt(job.ID, 10))
	}
	if len(ids) > 0 {
		view.Wait = "/server/wait?" + ids.Encode()
	}
	return s.render(w, r, status, "server", texts.Of("server.title"), view)
}

// waitForServer has the page loaded again once one of its jobs has ended.
func (s *server) waitForServer(w http.ResponseWriter, r *http.Request) error {
	pending, err := s.Store.PendingJobs(r.Context(), serverOps...)
	if err != nil {
		return err
	}
	for _, id := range r.Form["job"] {
		if !slices.ContainsFunc(pending, func(job store.Job) bool { return strconv.FormatInt(job.ID, 10) == id }) {
			w.Header().Set("HX-Refresh", "true")
			return nil
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// chosenService reads which service a form is about.
func (s *server) chosenService(r *http.Request) (api.ServiceRef, error) {
	ref := api.ServiceRef{Name: r.PostForm.Get("service")}
	if id := r.PostForm.Get("site"); id != "" {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return ref, store.ErrNotFound
		}
		site, err := s.Store.SiteByID(r.Context(), n)
		if err != nil {
			return ref, err
		}
		ref.Site = &site.Spec.Domain
	}
	if ref.Check() != nil {
		return ref, &statusError{http.StatusBadRequest, "The panel cannot restart this."}
	}
	return ref, nil
}

// prepareServiceRestart says what a restart interrupts. A service that does not run is started without a question: that
// interrupts nothing, and until then something is missing. What counts is how it is when somebody clicks, not what the
// button has said. If that is not known, the panel asks. The agent only knows a restart, so one that comes back while the
// job waits for another one is interrupted for a moment, and nobody was asked about that.
func (s *server) prepareServiceRestart(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	ref, err := s.chosenService(r)
	if err != nil {
		return "", false, err
	}
	payload, err := json.Marshal(ref)
	if err != nil {
		return "", false, err
	}
	pending, err := s.Store.PendingJobs(r.Context(), api.OpServiceRestart)
	if err != nil {
		return "", false, err
	}
	if slices.ContainsFunc(pending, func(job store.Job) bool { return string(job.Payload) == string(payload) }) {
		return "", false, s.renderServer(w, r, http.StatusConflict, texts.Of("server.restarting_already"))
	}
	list, err := callAgent[api.ServiceList](r.Context(), s, api.OpServiceList, struct{}{})
	if err == nil && slices.ContainsFunc(list.Services, func(now api.ServiceState) bool {
		return now.Name == ref.Name && siteOf(now.ServiceRef) == siteOf(ref) && isDown(now.State)
	}) {
		return "", true, nil
	}
	effect, _ := serviceEffect(ref.Name)
	text := "This restarts " + strings.TrimPrefix(restartTitle(ref), "Restart ") + ". " + effect
	if ref.Name != api.ServiceCron { // whose files nothing can test
		text += "\nBefore that, the panel tests whether it can start again with its present files. If it cannot, it goes on as before."
	}
	return text, true, nil
}

func restartTitle(ref api.ServiceRef) string {
	if ref.Site != nil {
		return "Restart the PHP of " + ref.Site.String()
	}
	return "Restart " + serviceTitle(ref)
}

// restartService runs after prepareServiceRestart.
func (s *server) restartService(w http.ResponseWriter, r *http.Request) error {
	ref, err := s.chosenService(r)
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpServiceRestart, ref, restartTitle(ref))
}

// lookForUpdates needs no code: it installs nothing.
func (s *server) lookForUpdates(w http.ResponseWriter, r *http.Request) error {
	pending, err := s.Store.PendingJobs(r.Context(), api.OpUpdatesLook)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return s.renderServer(w, r, http.StatusConflict, texts.Of("server.looking_already"))
	}
	return s.startJob(w, r, api.OpUpdatesLook, struct{}{}, "Look for updates")
}

func (s *server) installUpdates(w http.ResponseWriter, r *http.Request) error {
	req := api.UpdatesInstall{ID: rand.Text(), Sources: r.PostForm["source"]}
	title := "Finish the installation of packages"
	if len(req.Sources) > 0 || r.PostForm.Get("finish") == "" {
		req.Listed = []api.Update{{}} // follows below
		if req.Check() != nil {
			return &statusError{http.StatusBadRequest, "The panel does not know what is to be updated."}
		}
		var names []string
		for _, source := range updateSources {
			if slices.Contains(req.Sources, source.name) {
				names = append(names, source.title)
			}
		}
		title = "Install the updates of " + enumerate(names)
	}
	pending, err := s.Store.PendingJobs(r.Context(), api.OpUpdatesInstall)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return s.renderServer(w, r, http.StatusConflict, texts.Of("server.installing_already"))
	}
	// Nobody installs what the page has not shown.
	now, err := callAgent[api.UpdatesList](r.Context(), s, api.OpUpdatesList, struct{}{})
	for try := 0; err == nil && now.Looking && try < maxLooks; try++ { // the packages have just changed
		now, err = callAgent[api.UpdatesList](r.Context(), s, api.OpUpdatesList, struct{}{})
	}
	switch req.Listed = now.Pending; {
	case err != nil:
		return s.renderServer(w, r, http.StatusServiceUnavailable, texts.Of("server.no_answer_nothing_installed", "problem", agentProblem(err)))
	case len(req.Sources) == 0:
		req.Listed = now.Repair
	case now.Unknown != "":
		return s.renderServer(w, r, http.StatusServiceUnavailable, texts.Of("server.pending_unknown"))
	}
	if listOf(req.Listed) != r.PostForm.Get("list") || len(req.Sources) > 0 && len(req.Listed) == 0 {
		return s.renderServer(w, r, http.StatusConflict, texts.Of("server.other_updates"))
	}
	return s.startJob(w, r, api.OpUpdatesInstall, req, title)
}

// enumerate writes "a, b and c".
func enumerate(names []string) string {
	last := len(names) - 1
	if last < 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// chosenMode reads the form that says how the updates of a source are installed.
func chosenMode(r *http.Request) (api.UpdatesMode, error) {
	mode := api.UpdatesMode{Source: r.PostForm.Get("source"), Auto: r.PostForm.Get("mode") == "auto"}
	if mode.Check() != nil || !mode.Auto && r.PostForm.Get("mode") != "manual" {
		return mode, &statusError{http.StatusBadRequest, "These updates cannot be changed."}
	}
	return mode, nil
}

// prepareMode checks everything except the code. That is needed to turn automatic updates off: from
// then on, known holes stay open until somebody comes.
func (s *server) prepareMode(_ http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	mode, err := chosenMode(r)
	if err != nil || mode.Auto {
		return "", err == nil, err
	}
	host := map[string]string{api.SourceSury: "packages.sury.org", api.SourceNginx: "nginx.org", api.SourceMariaDB: "dlm.mariadb.com", api.SourceRedis: "packages.redis.io", api.SourcePanel: "the repository of the panel"}[mode.Source]
	return fmt.Sprintf("This turns off the automatic updates of %s, which come from %s. Security updates wait then as well, until somebody installs them on the page Server.\n"+
		"Until you turn them on again, the dashboard warns about it. Security updates of Debian go on as before.", originName(mode.Source), host), true, nil
}

// changeUpdatesMode runs after prepareMode.
func (s *server) changeUpdatesMode(w http.ResponseWriter, r *http.Request) error {
	mode, err := chosenMode(r)
	if err != nil {
		return err
	}
	title := "Turn off automatic updates of %s"
	if mode.Auto {
		title = "Turn on automatic updates of %s"
	}
	return s.startJob(w, r, api.OpUpdatesMode, mode, fmt.Sprintf(title, originName(mode.Source)))
}

// changeEmail needs no code: nobody gets access by the address. A wrong one can keep new
// certificates from being ordered, which the page of the certificate then says.
func (s *server) changeEmail(w http.ResponseWriter, r *http.Request) error {
	typed := r.PostForm.Get("email")
	email, err := ident.ParseEmail(typed)
	if err != nil {
		return s.renderMachine(w, r, http.StatusUnprocessableEntity, machineView{Email: typed, EmailError: sentence(err)})
	}
	pending, err := s.Store.PendingJobs(r.Context(), api.OpTLSEmail)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return s.renderServer(w, r, http.StatusConflict, texts.Of("server.changing_email_already"))
	}
	return s.startJob(w, r, api.OpTLSEmail, api.TLSEmail{Email: email}, "Change the e-mail address for Let's Encrypt to "+email.String())
}

// prepareRepair checks everything except the code, which is needed because the work of
// somebody is lost.
func (s *server) prepareRepair(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	asked := changedFile(r)
	list, err := callAgent[api.FileList](r.Context(), s, api.OpFileList, struct{}{})
	if err != nil {
		return "", false, s.renderServer(w, r, http.StatusServiceUnavailable, texts.Of("server.no_answer_nothing_written", "problem", agentProblem(err)))
	}
	i := slices.IndexFunc(list.Changed, func(f api.ChangedFile) bool { return f.Path == asked.Path })
	if i < 0 {
		return "", false, s.renderServer(w, r, http.StatusConflict, texts.Of("server.file_is_right"))
	}
	if list.Changed[i] != asked {
		return "", false, s.renderServer(w, r, http.StatusConflict, texts.Of("server.other_file", "path", asked.Path))
	}
	pending, err := s.Store.PendingJobs(r.Context(), api.OpFilesRepair)
	if err != nil {
		return "", false, err
	}
	if len(pending) > 0 {
		return "", false, s.renderServer(w, r, http.StatusConflict, texts.Of("server.writing_already"))
	}
	text := fmt.Sprintf("This writes %s again as this version of the panel has it. What somebody has changed in it is lost, so copy it first if you still need it.\n"+
		"If the program that reads it has a test for its files, the panel runs that first, and the present file stays if it does not pass.", asked.Path)
	if strings.HasPrefix(asked.Path, "/etc/mysql/") || strings.Contains(asked.Path, "/mariadb.service.d/") {
		text += "\nIt counts from the next start of MariaDB on."
	}
	for part, effect := range map[string]string{
		"/etc/fail2ban/":               "fail2ban restarts then, and keeps the addresses that it has banned.",
		"/nginx.service.d/":            "nginx restarts then, which cuts off whoever loads something from a site at that moment.",
		"/etc/simple-panel/nginx/":     "nginx reads it at once, without an interruption.",
		"/etc/sysctl.d/":               "The settings count at once, unless somebody has set a stricter value.",
		"simple-panel-network.service": "It counts from the next start of the server on. Sites and their connections go on.",
		"/nftables.service.d/":         "It counts from the next start or reload of nftables.service on.",
		"/etc/modprobe.d/":             "It counts when a program next asks for one of these modules. One that is loaded already stays until the server restarts.",
	} {
		if strings.Contains(asked.Path, part) {
			text += "\n" + effect
		}
	}
	return text, true, nil
}

// changedFile reads which file a form is about, and which content of it somebody has seen.
func changedFile(r *http.Request) api.ChangedFile {
	return api.ChangedFile{Path: r.PostForm.Get("path"), Hash: r.PostForm.Get("hash")}
}

// repairFile runs after prepareRepair and with a valid code.
func (s *server) repairFile(w http.ResponseWriter, r *http.Request) error {
	asked := changedFile(r)
	return s.startJob(w, r, api.OpFilesRepair, api.FilesRepair{Files: []api.ChangedFile{asked}}, "Write "+asked.Path+" again")
}

// prepareReboot checks everything about a restart of the server except the code.
func (s *server) prepareReboot(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	status, err := callAgent[api.ServerStatus](r.Context(), s, api.OpServerStatus, struct{}{})
	if err != nil || status.Boot == "" {
		if err == nil {
			err = errors.New("no boot ID")
		}
		return "", false, s.renderServer(w, r, http.StatusServiceUnavailable, texts.Of("server.no_answer_not_restarted", "problem", agentProblem(err)))
	}
	if status.Boot != r.PostForm.Get("boot") {
		return "", false, s.renderServer(w, r, http.StatusConflict, texts.Of("server.has_restarted"))
	}
	if at := status.Started.Add(api.RebootAfter); s.now().Before(at) {
		return "", false, s.renderServer(w, r, http.StatusConflict, texts.Of("server.has_just_started", "time", at))
	}
	pending, err := s.Store.PendingJobs(r.Context(), api.OpServerReboot)
	if err != nil {
		return "", false, err
	}
	if len(pending) > 0 {
		return "", false, s.renderServer(w, r, http.StatusConflict, texts.Of("server.server_restarting_already"))
	}
	text := "This restarts the server. For a minute or two all sites, their databases and this panel cannot be reached. Cron jobs and SSH sessions that are running are cut off.\n" +
		"Jobs of the panel that are waiting come first. If packages are being installed or only half installed, or a backup or a restore is running, the server is not restarted."
	programs, err := s.Store.SitesWithPrograms(r.Context())
	if err != nil {
		return "", false, err
	}
	if len(programs) > 0 {
		text += fmt.Sprintf("\nPrograms of sites that run all the time may first finish what they are doing, for up to %d minutes. It can take that much longer.", api.ShutdownMinutes)
	}
	if status.Reboot != nil {
		text += "\n" + rebootReason(status.Reboot)
	}
	return text, true, nil
}

// rebootServer runs after prepareReboot and with a valid code.
func (s *server) rebootServer(w http.ResponseWriter, r *http.Request) error {
	return s.startJob(w, r, api.OpServerReboot, api.ServerReboot{Boot: r.PostForm.Get("boot")}, "Restart the server")
}

// uptime says how long something has been like that.
func uptime(since, now time.Time) texts.Text {
	switch d := now.Sub(since); {
	case d < time.Hour:
		return texts.Of("server.under_an_hour")
	case d < 2*day:
		return texts.Of("server.hours", "n", int(d/time.Hour))
	default:
		return texts.Of("server.days", "n", int(d/day))
	}
}
