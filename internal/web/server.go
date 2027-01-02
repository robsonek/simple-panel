// Package web is the user interface of the panel: pages rendered on the server,
// with htmx to refresh parts of them.
package web

import (
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// Deps is what the pages work with.
type Deps struct {
	Store *store.Store
	Auth  *auth.Service
	Agent *rpc.Client // for what a page shows; changes go through the queue
	Queue *jobs.Queue
	Log   *slog.Logger

	// FailedLogins gets a line in LoginFailedFormat for each login with wrong credentials.
	FailedLogins io.Writer

	// Version of the program. Only who is signed in is shown it, but it is no secret: the static files are there for everybody, and
	// what is in them can differ between versions.
	Version string

	// OwnAddresses is a file for the addresses of this server, or "" to keep them only in memory. It has to be gone after a
	// restart of the server, which can have others then.
	OwnAddresses string

	// Now is what the pages take for the present, for example to warn of a certificate that ends
	// soon. It is time.Now if it is nil: only the demo on the site of the documentation stands still.
	Now func() time.Time

	// UnfinishedLanguages are the tags of languages that are offered although they are not finished, for a trial.
	UnfinishedLanguages []string
}

// New returns the handler of the whole panel.
//
// The address of a client is the peer address on a TCP listener. On a Unix
// socket it is the X-Real-IP header, so nobody but the reverse proxy may be able
// to connect to it.
//
// finish has to be called after the last request and before the store is closed. It
// records what the audit log still lacks.
func New(d Deps) (handler http.Handler, finish func()) {
	s := newServer(d)
	return s, s.refusals.finish
}

type server struct {
	Deps
	failedLogins *log.Logger
	refusals     *refusals
	ownAddresses ownNetworks   // see fromHere
	said         saidOnce      // what the next page of a session says, see sayOnce
	authTimeout  time.Duration // for a request that checks or sets a password
	agentTimeout time.Duration // for a page that asks the agent something
	agentRoom    chan struct{} // for as many questions to the agent as there can be at once; nil is no limit
	// for a form that waits for a password from the agent, see secretFromAgent
	databaseTimeout time.Duration
	networkTimeout  time.Duration // for what a site reaches, which no page waits for
	// overviewLimits are for what the overview may ask longer than agentTimeout. The agent looks at each file of a site for its
	// status. About the network it waits for others that ask the same: the tab gives it half a minute, for which nobody waits here.
	overviewLimits map[string]time.Duration
	backupTimeout  time.Duration // for the question before a site is brought back, which needs its backup
	now            func() time.Time
	static         *staticFiles
	languages      []offer  // English first
	inEnglish      sync.Map // the pages that could not be written in a language, by "LANGUAGE PAGE", so that the log says it once
	routes         []route
	mux            *http.ServeMux
	handler        http.Handler // the mux behind the check for requests from other sites

	sshMu       sync.Mutex
	sshAskAfter time.Time // the agent did not answer and is left alone until then
}

func newServer(d Deps) *server {
	s := &server{
		Deps:         d,
		failedLogins: log.New(d.FailedLogins, "", 0),
		// A login that waits for its turn occupies an entry of the limiter.
		authTimeout:     10 * time.Second,
		agentTimeout:    2 * time.Second,
		databaseTimeout: api.DBSecretTimeout,
		networkTimeout:  api.SiteNetworkWait + 2*time.Second,
		overviewLimits:  map[string]time.Duration{api.OpSiteStatus: 8 * time.Second, api.OpSiteNetwork: 4 * time.Second},
		backupTimeout:   api.BackupNetworkWait + 5*time.Second,
		now:             time.Now,
		static:          loadStatic(),
		mux:             http.NewServeMux(),
	}
	if d.Now != nil {
		s.now = d.Now
	}
	s.keptOwn()
	s.refusals = &refusals{period: refusalPeriod, write: s.writeAudit}
	choices, err := texts.Choices()
	if err != nil { // which must not keep the panel from starting
		d.Log.Error("a language of the panel is left out", "error", err)
	}
	s.languages = offers(choices, d.UnfinishedLanguages, d.Log)

	csrf := http.NewCrossOriginProtection()
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, r, &statusError{http.StatusForbidden, texts.Of("error.other_site")})
	}))
	s.handler = csrf.Handler(s.mux)

	s.handle("GET /static/", s.serveStatic, public, wordless)
	s.handle("GET /login", s.loginPage, public)
	s.handle("POST /login", s.login, public)
	s.handle("POST /login/passkey/begin", s.beginPasskeyLogin, public)
	s.handle("POST /login/passkey", s.passkeyLogin, public)
	s.handle("GET /setup/{token}", s.setupPage, public)
	s.handle("POST /setup/{token}", s.setup, public)

	s.handle("GET /{$}", s.home)
	s.handle("GET /sites", s.sites)
	s.handle("POST /sites", s.createSite, destructive("Create the site"), prepared(s.prepareCreation))
	s.handle("GET /sites/new", s.newSitePage)
	s.handle("GET /sites/new/www", s.newSiteWWW)
	s.handle("POST /warnings/hide", s.hideWarning, destructive("Hide the warning"), prepared(s.prepareHiding))
	s.handle("POST /warnings/show", s.showWarning)
	s.handle("GET /sites/wait", s.waitForSites, automatic)
	s.handle("GET /sites/sizes", s.sites, automatic) // see the block sizes-again
	s.handle("GET /sites/unlisted", s.unlistedSites)
	s.handle("GET /sites/{id}", s.sitePage)
	s.handle("GET /sites/{id}/server", s.siteOnServer)
	s.handle("GET /sites/{id}/size", s.siteSize, automatic)
	s.handle("GET /sites/{id}/settings", s.siteSettingsPage)
	s.handle("POST /sites/{id}/settings", s.changeSite, asks("Change the site"), prepared(s.prepareChange))
	s.handle("POST /sites/{id}/name", s.changeName, asks("Change the name of the site"), prepared(s.prepareName))
	s.handle("POST /sites/{id}/name/remove", s.removeFormer, asks("Remove the earlier name"), prepared(s.prepareFormer))
	s.handle("POST /sites/{id}/apply", s.applySite, destructive("Apply the settings again"), prepared(s.prepareApply))
	s.handle("POST /sites/{id}/recreate", s.recreateSite, destructive("Create the site anew"), prepared(s.prepareRecreation))
	s.handle("POST /sites/{id}/delete", s.deleteSite, destructive("Delete the site"), prepared(s.prepareDeletion))
	s.handle("GET /sites/{id}/php", s.sitePHPPage)
	s.handle("POST /sites/{id}/php", s.changePHP, destructive("Change the limits of PHP"), prepared(s.prepareSettings))
	s.handle("GET /sites/{id}/tls", s.siteTLSPage)
	s.handle("POST /sites/{id}/tls/issue", s.orderCertificate)
	s.handle("POST /sites/{id}/tls/mode", s.changeTLSMode, destructive("Change the certificate"), prepared(s.prepareTLSMode))
	s.handle("POST /sites/{id}/tls/hsts", s.changeHSTS, destructive("Change how browsers open the site"), prepared(s.prepareHSTS))
	s.handle("POST /sites/{id}/tls/upload", s.uploadCertificate, destructive("Upload a certificate"), prepared(s.prepareUpload), inForm(s.askUploadAgain))
	s.handle("GET /sites/{id}/access", s.siteAccessPage)
	s.handle("POST /sites/{id}/access", s.changeAccess, largeForm(maxAccessBody), destructive("Change the access settings"), prepared(s.prepareAccess))
	s.handle("GET /sites/{id}/access/now", s.siteAccessNow)
	s.handle("GET /sites/{id}/access/cloudflare", s.siteCloudflare)
	s.handle("POST /sites/{id}/access/password", s.setSitePassword, destructive("Set the password of the site"), prepared(s.prepareSitePassword), inForm(s.askSitePasswordAgain))
	s.handle("POST /sites/{id}/access/password/delete", s.removeSitePassword, destructive("Remove the password of the site"), prepared(s.preparePasswordRemoval))
	s.handle("GET /sites/{id}/databases", s.siteDatabasesPage)
	s.handle("POST /sites/{id}/databases", s.createDatabase, mayAsk("Install MariaDB", "Install PostgreSQL"))
	s.handle("POST /sites/{id}/databases/password", s.resetDatabasePassword, destructive("Set a new password for the database"), prepared(s.prepareDatabasePassword))
	s.handle("GET /sites/{id}/databases/direct/certificate/{kind}", s.directCertificate)
	s.handle("POST /sites/{id}/databases/direct", s.turnOnDirect, destructive("Turn on direct access"), prepared(s.prepareDirect(false)))
	s.handle("POST /sites/{id}/databases/direct/change", s.changeDirect, asks("Change direct access"), prepared(s.prepareDirect(true)))
	s.handle("POST /sites/{id}/databases/direct/password", s.resetDirectPassword, destructive("Set a new password for direct access"), prepared(s.prepareDirectPassword))
	s.handle("POST /sites/{id}/databases/direct/off", s.turnOffDirect)
	s.handle("POST /sites/{id}/databases/delete", s.deleteDatabase, destructive("Delete the database"), prepared(s.prepareDatabaseDeletion))
	s.handle("GET /sites/{id}/redis", s.siteRedisPage)
	s.handle("POST /sites/{id}/redis", s.addRedis, asks("Take over Redis"), prepared(s.prepareRedisChange))
	s.handle("GET /sites/{id}/redis/wait", s.waitForRedis, automatic)
	s.handle("POST /sites/{id}/redis/apply", s.applyRedis, asks("Apply Redis again"), prepared(s.prepareRedisApplication))
	s.handle("POST /sites/{id}/redis/{name}", s.changeRedis, asks("Change Redis"), prepared(s.prepareRedisChange))
	s.handle("POST /sites/{id}/redis/{name}/remove", s.removeRedis, destructive("Remove Redis"), prepared(s.prepareRedisRemoval))
	s.handle("GET /sites/{id}/cron", s.siteCronPage)
	s.handle("POST /sites/{id}/cron", s.createCronJob, destructive("Add the cron job"), prepared(s.prepareNewCronJob))
	s.handle("GET /sites/{id}/cron/wait", s.waitForList, automatic)
	s.handle("POST /sites/{id}/cron/apply", s.applyCronJobs, asks("Apply the cron jobs again"), prepared(s.prepareCronApply))
	s.handle("GET /sites/{id}/cron/{job}", s.cronJobPage)
	s.handle("POST /sites/{id}/cron/{job}", s.changeCronJob, destructive("Change the cron job"), prepared(s.prepareCronChange))
	s.handle("POST /sites/{id}/cron/{job}/enable", s.enableCronJob, destructive("Enable the cron job"), prepared(s.prepareEnabling))
	s.handle("POST /sites/{id}/cron/{job}/run", s.runCronJob, destructive("Run the cron job now"), prepared(s.prepareCronRun))
	s.handle("POST /sites/{id}/cron/{job}/stop", s.stopCronJob)
	s.handle("POST /sites/{id}/cron/{job}/delete", s.deleteCronJob, destructive("Delete the cron job"), prepared(s.prepareCronDeletion))
	s.handle("GET /sites/{id}/cron/{job}/output", s.cronOutputPage)
	s.handle("GET /sites/{id}/cron/{job}/output/view", s.cronOutputBlock, automatic)
	// A program can have any name, so its pages are not below those of all.
	s.handle("GET /sites/{id}/programs", s.siteProgramsPage)
	s.handle("POST /sites/{id}/programs", s.createProgram, destructive("Add the program"), prepared(s.prepareNewProgram))
	s.handle("GET /sites/{id}/programs/wait", s.waitForList, automatic)
	s.handle("GET /sites/{id}/programs/states", s.programStates, automatic)
	s.handle("POST /sites/{id}/programs/apply", s.applyPrograms, asks("Apply all programs again"), prepared(s.prepareApplication))
	s.handle("GET /sites/{id}/program/{name}", s.siteProgramPage)
	s.handle("GET /sites/{id}/program/{name}/log", s.programLogText, automatic)
	s.handle("POST /sites/{id}/program/{name}", s.changeProgram, destructive("Change the program"), prepared(s.prepareProgramChange))
	s.handle("POST /sites/{id}/program/{name}/restart", s.restartProgram, asks("Restart the program"), prepared(s.prepareProgramRestart))
	s.handle("POST /sites/{id}/program/{name}/delete", s.deleteProgram, destructive("Delete the program"), prepared(s.prepareProgramDeletion))
	s.handle("GET /sites/{id}/ssh", s.siteSSHPage)
	s.handle("POST /sites/{id}/ssh", s.addSSHKey, destructive("Add the SSH key"), prepared(s.prepareNewKey))
	s.handle("GET /sites/{id}/ssh/wait", s.waitForList, automatic)
	s.handle("POST /sites/{id}/ssh/apply", s.applySSHKeys, asks("Apply the SSH keys again"), prepared(s.prepareSSHKeys))
	s.handle("POST /sites/{id}/ssh/{key}/delete", s.deleteSSHKey, destructive("Delete the SSH key"), prepared(s.prepareKeyDeletion))
	s.handle("POST /sites/{id}/ssh/unlisted/delete", s.deleteUnlistedKey, destructive("Delete the SSH key"), prepared(s.prepareUnlistedKeyDeletion))
	s.handle("GET /sites/{id}/network", s.siteNetworkPage)
	s.handle("GET /sites/{id}/network/now", s.siteNetworkNow)
	s.handle("POST /sites/{id}/network/allow-port", s.changeNetwork(s.allowPort), destructive("Allow this port"), prepared(s.prepareNetwork(s.allowPort)))
	s.handle("POST /sites/{id}/network/allow-network", s.changeNetwork(s.allowNetwork), destructive("Allow this network"), prepared(s.prepareNetwork(s.allowNetwork)))
	s.handle("POST /sites/{id}/network/remove", s.changeNetwork(s.removeException), asks("Remove the exception"), prepared(s.prepareNetwork(s.removeException)))
	s.handle("GET /sites/{id}/logs", s.siteLogsPage)
	s.handle("GET /sites/{id}/logs/view", s.siteLogText, automatic)
	s.handle("GET /sites/{id}/backups", s.siteBackupsPage)
	s.handle("GET /sites/{id}/backups/wait", s.waitForSiteBackups, automatic)
	s.handle("POST /sites/{id}/backups/run", s.runSiteBackup)
	s.handle("POST /sites/{id}/backups/restore", s.restoreBackup, destructive("Restore the site"), prepared(s.prepareRestore))
	s.handle("GET /php", s.phpPage)
	s.handle("GET /php/wait", s.waitForPHP, automatic)
	s.handle("POST /php/install", s.installPHP)
	s.handle("POST /php/remove", s.removePHP, destructive("Remove PHP"), prepared(s.prepareRemoval))
	s.handle("POST /php/extensions/add", s.addExtension, destructive("Add the extension"), prepared(s.prepareExtension))
	s.handle("POST /php/extensions/remove", s.removeExtension, destructive("Remove the extension"), prepared(s.prepareExtensionRemoval))
	s.handle("GET /firewall", s.firewallPage)
	s.handle("GET /firewall/wait", s.waitForList, automatic)
	s.handle("POST /firewall", s.changeFirewall, destructive("Open the port"), prepared(s.prepareOpening))
	s.handle("POST /firewall/port", s.changeFirewall, asks("Change who reaches the port"), prepared(s.preparePortChange))
	s.handle("POST /firewall/port/delete", s.changeFirewall, asks("Close the port"), prepared(s.prepareClosing))
	s.handle("POST /firewall/ssh", s.changeFirewall, asks("Change who reaches SSH"), prepared(s.prepareSSHChange))
	s.handle("POST /firewall/apply", s.changeFirewall, asks("Apply the rules again"), prepared(s.prepareFirewall))
	s.handle("GET /backups", s.backupsPage)
	s.handle("GET /backups/wait", s.waitForBackups, automatic)
	s.handle("POST /backups/run", s.runBackups)
	s.handle("POST /backups/schedule", s.scheduleBackups, destructive("Change the schedule of the backups"), prepared(s.prepareSchedule))
	s.handle("GET /backups/restore/{domain}", s.restoreSitePage)
	s.handle("GET /backups/restore/{domain}/wait", s.waitForRestore, automatic)
	s.handle("POST /backups/restore/{domain}", s.restoreSite, destructive("Bring the site back"), prepared(s.prepareSiteRestore))
	s.handle("GET /server", s.serverPage)
	s.handle("GET /server/wait", s.waitForServer, automatic)
	s.handle("POST /server/services/restart", s.restartService, asks("Restart the service"), prepared(s.prepareServiceRestart))
	s.handle("POST /server/updates/look", s.lookForUpdates)
	s.handle("POST /server/updates/install", s.installUpdates)
	s.handle("POST /server/updates/mode", s.changeUpdatesMode, destructive("Turn off automatic updates"), prepared(s.prepareMode))
	s.handle("POST /server/reboot", s.rebootServer, destructive("Restart the server"), prepared(s.prepareReboot))
	s.handle("POST /server/gate", s.setGate, destructive("Set the password in front of the panel"), prepared(s.prepareGate), inForm(s.askGateAgain))
	s.handle("POST /server/gate/remove", s.removeGate, destructive("Remove the password in front of the panel"), prepared(s.prepareGateRemoval))
	s.handle("POST /server/advice/hide", s.hideAdvice)
	s.handle("POST /server/advice/show", s.showAdvice)
	s.handle("GET /server/disk", s.diskPage)
	s.handle("GET /server/disk/sizes", s.diskPage, automatic) // see the block sizes-again
	s.handle("GET /server/audit", s.auditPage)
	s.handle("GET /jobs", s.jobs)
	s.handle("GET /jobs/{id}", s.jobPage)
	s.handle("GET /jobs/{id}/progress", s.jobProgress, automatic)
	s.handle("GET /docs", s.docsPage)
	s.handle("GET /docs/{name}", s.docsPage)
	s.handle("GET "+englishDocs, s.docsPage)
	s.handle("GET "+englishDocs+"/{name}", s.docsPage)
	s.handle("GET /account", s.accountPage)
	s.handle("POST /account/password", s.changePassword)
	s.handle("POST /account/language", s.changeLanguage)
	s.handle("POST /account/passkeys", s.addPasskey)
	s.handle("POST /account/passkeys/new", s.createPasskey)
	s.handle("POST /account/passkeys/{id}/remove", s.removePasskey, destructive("Remove the passkey"), prepared(s.preparePasskeyRemoval))
	s.handle("POST /logout", s.logout)
	s.handle("/", func(http.ResponseWriter, *http.Request) error { return store.ErrNotFound })
	return s
}

// handler answers a request, or returns an error before it has written
// anything. See server.fail for what becomes of the error.
type handler func(http.ResponseWriter, *http.Request) error

type route struct {
	pattern     string // for http.ServeMux
	public      bool
	automatic   bool     // pages ask for it by themselves
	wordless    bool     // the answer has no language
	destructive string   // what the user has to confirm with a code, empty if nothing
	asks        string   // what he has to confirm without one, empty if nothing
	mayAsk      []string // what the handler itself asks about in the same way, as installFor does
	unechoed    []string // fields that the confirmation page must not repeat
	prepare     prepare
	askAgain    askAgain
	maxBody     int64
}

type routeOption func(*route)

// public makes a route available without a session, and lets its requests have only as much as its form needs: anybody can send
// many of them at once.
func public(rt *route) { rt.public, rt.maxBody = true, strangerBody }

// wordless marks a route whose answer is the same in every language. An error of it has one, see server.fail.
func wordless(rt *route) { rt.wordless = true }

// largeForm lets the requests to a route have more than maxBody bytes. nginx has a
// limit as well, see panel.conf.
func largeForm(bytes int64) routeOption { return func(rt *route) { rt.maxBody = bytes } }

// automatic marks a route that an open page asks for again and again. Such requests
// do not keep the session alive, or it would never end while nobody is there.
func automatic(rt *route) { rt.automatic = true }

// destructive makes a POST route ask for a fresh code, or for a passkey in its place, before every
// request that reaches the handler. The text says what the code confirms, for example
// "Delete the site".
//
// That is for whatever destroys something, and for whatever gives somebody more than the
// session that he has: somebody at an unlocked computer or with a copied cookie has no
// authenticator, and must not be able to get lasting access to a site or to its data.
//
// The form can contain the code already, in the field of the "code-field" block.
// Without a valid one, the user gets a page that asks for it and repeats the
// other fields. That is a whole page, so htmx must not send the form.
//
// The page repeats the fields in its HTML. The author of a route must name every
// field that can hold a secret in unechoed. Such a field is left out, so it is
// missing from the request after the confirmation, and the handler must refuse
// that instead of taking it for empty. A form with a secret should therefore
// have a field for the code itself, see inForm.
func destructive(what string, unechoed ...string) routeOption {
	return func(rt *route) { rt.destructive, rt.unechoed = what, unechoed }
}

// asks makes a POST route show what it does before it does that, without a code. It is for what can break something and be
// undone, and gives nobody more than he has. The route needs a prepare, and its question is only confirmed by a request that
// names it, so nobody confirms another one than he has read.
func asks(what string) routeOption { return func(rt *route) { rt.asks = what } }

// mayAsk names the questions that the handler of a route asks by itself with confirm, because only its own work shows whether there is one.
func mayAsk(what ...string) routeOption { return func(rt *route) { rt.mayAsk = what } }

// prepare looks at a request to a destructive route, or to one that asks, before a code is asked for or
// used up. It returns what exactly will happen, for example to which site, for the
// confirmation page; each line of it is a paragraph. An empty text means that this
// request needs no code. Unless the request is ok, prepare has answered it, or returns
// an error.
//
// A question and the request that confirms it are two requests. If the text is another
// one by then, the user is asked again. So it has to name everything that counts and can
// change in between, or the form has to have the version that it was made from.
type prepare func(http.ResponseWriter, *http.Request) (description texts.Text, ok bool, err error)

// prepared adds a prepare to such a route. It runs for every request, so
// the handler can rely on what it has checked.
func prepared(p prepare) routeOption {
	return func(rt *route) { rt.prepare = p }
}

// askAgain shows the form of a request again whose code is missing or wrong, with all that was
// typed except secrets.
type askAgain func(w http.ResponseWriter, r *http.Request, status int, codeError texts.Text) error

// inForm is for a form that has a secret and a field for the code, and says itself what
// happens. There is no confirmation page, which could not repeat the secret.
func inForm(again askAgain) routeOption {
	return func(rt *route) { rt.askAgain = again }
}

// handle registers a route. All routes go through it. Without options, a route
// needs a session.
func (s *server) handle(pattern string, h handler, options ...routeOption) {
	rt := route{pattern: pattern, maxBody: maxBody}
	for _, option := range options {
		option(&rt)
	}
	if rt.destructive != "" && (rt.public || !strings.HasPrefix(pattern, "POST ")) {
		panic(fmt.Sprintf("web: %s: only a private POST route can be destructive", pattern))
	}
	if rt.asks != "" && (rt.public || rt.destructive != "" || rt.prepare == nil || rt.askAgain != nil || !strings.HasPrefix(pattern, "POST ")) {
		panic(fmt.Sprintf("web: %s: only a private POST route that says what it does and needs no code can ask", pattern))
	}
	s.routes = append(s.routes, rt)
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if err := s.serve(rt, h, w, r); err != nil {
			s.fail(w, r, err)
		}
	})
}

func (s *server) serve(rt route, h handler, w http.ResponseWriter, r *http.Request) error {
	if !rt.public {
		find := s.Auth.SessionFromRequest
		if rt.automatic {
			find = s.Auth.PeekSession
		}
		session, err := find(r)
		if err != nil {
			return err
		}
		visitOf(r).session = session
	}
	if !rt.wordless {
		s.speak(r)
	}
	if !rt.public && r.Method == http.MethodPost && r.ContentLength != 0 {
		// Whoever has a session may have a slow connection. Everybody else has as long as the server gives, see newServer in
		// cmd/simple-panel.
		answer := http.NewResponseController(w)
		if err := errors.Join(answer.SetReadDeadline(time.Now().Add(formTime)), answer.SetWriteDeadline(time.Now().Add(2*formTime))); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, rt.maxBody)
	if err := parseForm(r); err != nil {
		return err
	}
	if !rt.wordless {
		s.answerAsAsked(r)
	}
	if rt.destructive != "" || rt.asks != "" {
		if confirmed, err := s.confirm(w, r, rt); !confirmed || err != nil {
			return err
		}
	}
	return h(w, r)
}

// parseForm reads the form of a request. ParseForm ignores a body in any other
// format than that of a plain form, which would look like missing fields.
func parseForm(r *http.Request) error {
	if r.Method == http.MethodPost && r.ContentLength != 0 {
		format, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || format != "application/x-www-form-urlencoded" {
			return &statusError{http.StatusUnsupportedMediaType, texts.Of("error.form_format")}
		}
	}
	err := r.ParseForm()
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return &statusError{http.StatusRequestEntityTooLarge, texts.Of("error.form_large")}
	case err != nil:
		return &statusError{http.StatusBadRequest, texts.Of("error.form_unreadable")}
	}
	return nil
}
