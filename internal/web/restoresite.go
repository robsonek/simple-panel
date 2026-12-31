package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// A site that is not on the server any more comes back from a backup, always with all of it.
// That is another operation than the restore of a site that is there, so that neither can do
// what the other one was confirmed for.
//
// The panel may still list the site: then the form is on its tab Backups. Otherwise it has a page
// of its own below the page Backups. Both send it to the same address.

// restorePath is where the form of a site leads that the server does not have.
func restorePath(domain ident.Domain) string { return "/backups/restore/" + domain.String() }

// missingRestore is the data of the "restore-missing" block.
type missingRestore struct {
	Domain  ident.Domain
	Version int64      // see versionOf; 0 if the panel does not list the site
	Text    texts.Text // what is the case, and what the form does
	Choices []option   // of backups; without one there is no form
	Advice  texts.Text // about the choice, or nil
	Blocked texts.Text // why the form cannot be used at present, or nil
	Error   texts.Text // about the choice, or nil

	Last *lastRestore // that has failed, see leaveOut
}

// leaveOut drops the reason of the last restore if this job, which the page shows, has it already.
// The message of a job can be another one: that the agent was stopped, and the restore goes on.
func (m *missingRestore) leaveOut(shown store.Job) {
	if m.Last != nil && strings.Contains(shown.Message, m.Last.Error) {
		m.Last = nil
	}
}

// Path is where the form leads.
func (m missingRestore) Path() string { return restorePath(m.Domain) }

// restoreOf describes the restore of a site that the server does not have. site is nil if the
// panel does not list it either, and list is about this site.
func restoreOf(domain ident.Domain, site *store.Site, list api.BackupList, chosen string, problem texts.Text) *missingRestore {
	m := &missingRestore{Domain: domain, Error: problem}
	name := calledLast(list.Snapshots, domain)
	if site != nil {
		name = site.Spec.Name().String()
	}
	some := len(list.Snapshots) > 0
	switch {
	case site == nil && some:
		m.Text = texts.Of("backups_restore.not_here")
	case site == nil:
		m.Text = texts.Of("backups_restore.not_here_no_backup")
	case site.Creating() && some:
		m.Text = texts.Of("backups_restore.earlier_one")
	case site.Creating():
		m.Text = texts.Of("backups_restore.not_created")
	case some:
		m.Text = texts.Of("backups_restore.lost")
	default:
		m.Text = texts.Of("backups_restore.lost_no_backup")
	}
	if site != nil {
		m.Version = site.Version()
		if site.Status() == store.SiteWorking {
			m.Blocked = texts.Of("backups_restore.job_runs")
		}
	}
	if list.Restoring {
		m.Blocked = texts.Of("backups_restore.restore_runs")
	}
	if !some {
		return m
	}
	// One from before the newest backup is about an earlier time.
	if last := describeRestore(list); last != nil && last.Error != "" && last.Began.After(list.Snapshots[0].Time) {
		m.Last = last
	}
	first := list.Snapshots[0]
	if list.Newest != nil {
		first = *list.Newest
	}
	for _, snap := range list.Snapshots {
		b := describeBackup(snap, domain, name)
		m.Choices = append(m.Choices, b.choice(b.Value() == chosen || chosen == "" && snap.Place == first.Place && snap.ID == first.ID))
	}
	earlier := slices.ContainsFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Reason == "" && snap.Time.Before(first.Time) })
	switch {
	case first.ID != list.Snapshots[0].ID:
		m.Advice = texts.Of("backups_restore.newer_given_up")
	case first.Reason == api.BackupBeforeDeletion && earlier:
		m.Advice = texts.Of("backups_restore.choose_earlier")
	}
	return m
}

// restorePage is the data of the page about a site that neither the server nor the panel has.
type restorePage struct {
	Domain  ident.Domain
	Name    string     // what it was called at last
	Notice  texts.Text // about the request, or nil
	Unknown texts.Text // why nothing is known, or nil
	Present bool       // the server has it nevertheless
	Waits   bool       // for the end of a restore
	Job     *store.Job
	Restore *missingRestore
	Backups []siteBackup
}

// restoreSitePage leads to the tab of the site if the panel lists it.
func (s *server) restoreSitePage(w http.ResponseWriter, r *http.Request) error {
	domain, err := ident.ParseDomain(r.PathValue("domain"))
	if err != nil {
		return store.ErrNotFound
	}
	s.importSites(r) // it can have come back
	site, err := s.siteNamed(r.Context(), domain)
	if err != nil {
		return err
	}
	if site != nil {
		path := fmt.Sprintf("/sites/%d", site.ID)
		if s.absent(r.Context(), domain) {
			path += "/backups"
		}
		http.Redirect(w, r, path, http.StatusSeeOther)
		return nil
	}
	return s.renderRestorePage(w, r, http.StatusOK, domain, nil, nil)
}

func (s *server) renderRestorePage(w http.ResponseWriter, r *http.Request, status int, domain ident.Domain, notice, problem texts.Text) error {
	view := restorePage{Domain: domain, Notice: notice}
	job, err := s.lastRestoreJob(r.Context(), domain)
	if err != nil {
		return err
	}
	list, err := s.backupsOf(r.Context(), domain)
	check, checkErr := s.checkSites(r.Context())
	switch {
	case err != nil:
		view.Unknown = texts.Of("sites_backups.not_listed", "why", aboutAgent(err))
	case checkErr != nil || check.Sites == nil:
		view.Unknown = texts.Of("backups_restore.presence_not_known")
	case !s.absent(r.Context(), domain) && !list.Restoring:
		view.Present = true
	default:
		view.Restore = restoreOf(domain, nil, list, r.PostForm.Get("backup"), problem)
	}
	if job != nil && working(*job) {
		view.Job, view.Waits = job, true
		if view.Restore != nil {
			view.Restore.Blocked = texts.Of("backups_restore.restore_not_ended")
		}
	} else if job != nil && job.Status != store.JobSucceeded && (len(list.Snapshots) == 0 || job.CreatedAt.After(list.Snapshots[0].Time)) {
		view.Job = job // since the last backup, so there was no other site with this name in between
	}
	if view.Restore != nil && view.Job != nil {
		view.Restore.leaveOut(*view.Job)
	}
	view.Waits = view.Waits || list.Restoring
	view.Name = calledLast(list.Snapshots, domain)
	view.Backups = describeBackups(list.Snapshots, domain, view.Name)
	return s.render(w, r, status, "backups_restore", texts.Of("backups_restore.title", "site", view.Name), view)
}

func working(job store.Job) bool {
	return job.Status == store.JobQueued || job.Status == store.JobRunning
}

// lastRestoreJob returns the last job that was to bring a site back, or nil.
func (s *server) lastRestoreJob(ctx context.Context, domain ident.Domain) (*store.Job, error) {
	job, err := s.Store.LastSiteJob(ctx, api.OpSiteRestore, domain)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return &job, err
}

// waitForRestore loads the page of a site again once its restore has ended.
func (s *server) waitForRestore(w http.ResponseWriter, r *http.Request) error {
	domain, err := ident.ParseDomain(r.PathValue("domain"))
	if err != nil {
		return store.ErrNotFound
	}
	job, err := s.lastRestoreJob(r.Context(), domain)
	if err != nil {
		return err
	}
	if list, err := s.backupsOf(r.Context(), domain); err != nil || list.Restoring || job != nil && working(*job) {
		w.WriteHeader(http.StatusNoContent)
		return nil //nolint:nilerr // the page asks again
	}
	w.Header().Set("HX-Refresh", "true")
	return nil
}

// siteRestore is a request to bring a site back.
type siteRestore struct {
	api.SiteRestore
	called ident.Domain // what the site was called in the backup, and is once it is back
	site   *store.Site  // nil if the panel does not list it
	backup siteBackup
}

// wantedRestore reads and checks the form. ok is false if it has answered.
func (s *server) wantedRestore(w http.ResponseWriter, r *http.Request) (want siteRestore, ok bool, err error) {
	ctx := r.Context()
	domain, err := ident.ParseDomain(r.PathValue("domain"))
	if err != nil {
		return want, false, store.ErrNotFound
	}
	want.Site = domain
	if want.site, err = s.siteNamed(ctx, domain); err != nil {
		return want, false, err
	}
	job, err := s.lastRestoreJob(ctx, domain)
	if err != nil {
		return want, false, err
	}
	refuse := func(status int, notice, problem texts.Text) (siteRestore, bool, error) {
		if want.site != nil {
			return want, false, s.renderSiteBackups(w, r, status, *want.site, notice, problem)
		}
		return want, false, s.renderRestorePage(w, r, status, domain, notice, problem)
	}
	var version int64
	if want.site != nil {
		version = want.site.Version()
	}
	if versionOf(r) != version {
		return refuse(http.StatusConflict, texts.Of("common.site_changed_meanwhile"), nil)
	}
	if want.site != nil && want.site.Status() == store.SiteWorking || job != nil && working(*job) {
		return refuse(http.StatusConflict, texts.Of("common.site_busy_nothing_done"), nil)
	}
	check, err := s.checkSites(ctx)
	if err != nil || check.Sites == nil {
		return want, false, &statusError{http.StatusServiceUnavailable, texts.Of("sites_settings.maybe_there")}
	}
	if !s.absent(ctx, domain) {
		return refuse(http.StatusConflict, texts.Of("backups_restore.is_here"), nil)
	}
	list, err := s.backupsOf(ctx, domain)
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, nil, texts.Of("sites_backups.nothing_restored", "why", aboutAgent(err)))
	}
	if list.Restoring {
		return refuse(http.StatusConflict, texts.Of("backups_restore.running_send_again"), nil)
	}
	want.Place, want.Snapshot, _ = strings.Cut(r.PostForm.Get("backup"), " ")
	i := slices.IndexFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == want.Place && snap.ID == want.Snapshot })
	if i < 0 {
		return refuse(http.StatusUnprocessableEntity, nil, texts.Of("sites_backups.backup_gone"))
	}
	if want.called, err = ident.ParseDomain(calledThen(list.Snapshots[i], domain)); err != nil {
		return want, false, err
	}
	want.backup = describeBackup(list.Snapshots[i], domain, want.called.String())
	var id int64
	if want.site != nil {
		id = want.site.ID
	}
	// Its other names are only in the backup. The agent looks at them before it changes anything.
	var taken *store.ErrDomainTaken
	if err := s.Store.CheckNames(ctx, id, calledSpec(domain, want.called)); errors.As(err, &taken) {
		return refuse(http.StatusConflict, nil, nameTaken(taken))
	} else if err != nil {
		return want, false, err
	}
	return want, true, nil
}

// prepareSiteRestore checks everything about the restore of a site that is not on the server,
// except the code.
func (s *server) prepareSiteRestore(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	want, ok, err := s.wantedRestore(w, r)
	if !ok {
		return nil, false, err
	}
	patient(w, s.backupTimeout+15*time.Second)
	return want.question(s.restoredNetwork(r.Context(), want, r.PostForm, notClosable(s.serverNow(r.Context())))), true, nil
}

// question says what comes back. Of what is in the backup, only the network is known here, which has lines of its own, so it
// says what can be.
func (want siteRestore) question(network []texts.Text) texts.Text {
	lines := []texts.Text{
		texts.Of("backups_restore.ask", "site", want.called, "backup", want.backup.label()),
		texts.Point(texts.Of("backups_restore.ask_comes_back")),
		texts.Point(texts.Of("backups_restore.ask_redis")),
		texts.Point(texts.Of("backups_restore.ask_runs")),
		texts.Point(texts.Of("backups_restore.ask_gets_in")),
	}
	lines = append(lines, network...)
	if want.site != nil {
		lines = append(lines, texts.Point(texts.Of("backups_restore.ask_replaced")))
	}
	return texts.Lines(append(lines, texts.Of("backups_restore.ask_end"))...)
}

// restoreSite runs after prepareSiteRestore and with a valid code.
func (s *server) restoreSite(w http.ResponseWriter, r *http.Request) error {
	want, ok, err := s.wantedRestore(w, r)
	if !ok {
		return err
	}
	title := texts.Of("titles.restore_site", "site", want.called, "backup", want.backup.Short(), "time", want.backup.Time)
	if want.site == nil {
		return s.restoreUnlisted(w, r, want, title)
	}
	req := want.SiteRestore
	if want.called != want.Site {
		req.Called = want.called
	}
	site, err := s.Store.RestoreSite(r.Context(), want.site.ID, versionOf(r), req, titled(title), visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrSiteChanged) { // a moment ago
		return &statusError{http.StatusConflict, texts.Of("error.site_changed_not_restored")}
	}
	return s.siteJob(w, r, api.OpSiteRestore, title, site, err)
}

// restoreUnlisted queues the restore of a site that the panel does not list, unless somebody has
// created one with this name, or restored it, a moment ago.
func (s *server) restoreUnlisted(w http.ResponseWriter, r *http.Request, want siteRestore, title texts.Text) error {
	session := visitOf(r).session
	id, err := s.Store.RestoreUnlisted(r.Context(), want.SiteRestore, want.called, titled(title), session.UserID, time.Now())
	var taken *store.ErrDomainTaken
	switch {
	case errors.As(err, &taken) && taken.Restoring:
		return s.renderRestorePage(w, r, http.StatusConflict, want.Site, restoreGoesOnNotice, nil)
	case errors.As(err, &taken):
		return s.renderRestorePage(w, r, http.StatusConflict, want.Site, nil, nameTaken(taken))
	case err != nil:
		s.audit(r, session.Login, api.OpSiteRestore, texts.InEnglish(title), "not queued")
		return err
	}
	s.Queue.Wake()
	s.showJob(w, r, api.OpSiteRestore, title, id)
	return nil
}

var restoreGoesOnNotice = texts.Of("backups_restore.running_load_again")

// nameTaken says which site has a name, and that nothing was done because of that.
func nameTaken(taken *store.ErrDomainTaken) texts.Text {
	switch {
	case taken.First:
		return texts.Of("site_blocks.name_cannot_be_had", "why", ownerOf(taken))
	case taken.Restoring:
		return texts.Of("backups_restore.name_being_restored", "name", taken.Name)
	case taken.Given:
		return texts.Of("backups_restore.name_given_up", "name", taken.Name, "site", taken.Owner)
	}
	return texts.Of("backups_restore.name_taken", "name", taken.Name, "site", taken.Owner)
}

// restoreGoesOn reports whether a site is being restored, although no job says so: the panel was
// restarted meanwhile, or root does it. The server can seem to have the site by then, because a restore
// creates it first. Without an answer it is false, and the agent looks itself.
func (s *server) restoreGoesOn(ctx context.Context, domain ident.Domain) bool {
	list, err := s.backupsOf(ctx, domain)
	return err == nil && list.Restoring
}

// notCreated reports whether the creation of a site has not succeeded that the server must not have
// had. If it has the site with other settings, the panel takes those over.
func notCreated(site store.Site) bool { return site.New() && site.Status() == store.SiteAttention }

// awaitsSettings reports whether a restore of a site has ended, and the panel does not have the
// settings from the backup yet. If the restore has failed, there are none.
func awaitsSettings(site store.Site) bool {
	return site.Restored() && site.Status() != store.SiteWorking
}

// withoutSettings says why nothing about a site can be changed that has come back from a backup, but
// whose settings here are still those from before.
func withoutSettings(ctx context.Context, domain ident.Domain) texts.Text {
	if taken := nameInTheWay(ctx, domain); taken != nil {
		return texts.Sentences(texts.Of("site_blocks.no_settings_name", "name", ownerOf(taken)), whatHelps(taken))
	}
	return texts.Of("site_blocks.no_settings")
}

// notTaken says why the panel shows settings for a site that was to be created which are not those
// of the server, or returns nil. Nothing can be applied then: the agent refuses it.
func notTaken(ctx context.Context, site store.Site) texts.Text {
	taken := nameInTheWay(ctx, site.Spec.Domain)
	if !notCreated(site) || taken == nil {
		return nil
	}
	return texts.Sentences(texts.Of("site_blocks.not_taken", "name", ownerOf(taken)), whatHelps(taken))
}

// nameInTheWay says which name has kept importSites from taking over the settings of a site, and to whom it belongs, or
// returns nil.
func nameInTheWay(ctx context.Context, domain ident.Domain) *store.ErrDomainTaken {
	var taken *store.ErrDomainTaken
	if v, ok := ctx.Value(visitKey{}).(*visit); !ok || !errors.As(v.notTakenOver[domain], &taken) {
		return nil
	}
	return taken
}

// whatHelps says what frees the name that another site has. It names that site: whoever deletes the one that he looks at loses
// what he has just brought back.
func whatHelps(taken *store.ErrDomainTaken) texts.Text {
	switch {
	case taken.Restoring:
		return texts.Of("site_blocks.name_wait")
	case taken.Given:
		return texts.Of("site_blocks.name_let_go", "site", taken.Owner)
	}
	return texts.Of("site_blocks.name_take_away", "site", taken.Owner)
}

// ownerOf says why a site cannot have a name: who has it.
func ownerOf(taken *store.ErrDomainTaken) texts.Text {
	switch {
	case taken.First:
		return texts.Of("site_blocks.name_first", "name", taken.Name, "site", taken.Owner)
	case taken.Restoring:
		return texts.Of("site_blocks.name_being_restored", "name", taken.Name)
	case taken.Given:
		return texts.Of("site_blocks.name_given_up", "name", taken.Name, "site", taken.Owner)
	}
	return texts.Of("site_blocks.name_taken", "name", taken.Name, "site", taken.Owner)
}
