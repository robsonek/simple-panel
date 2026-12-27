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
	Version int64    // see versionOf; 0 if the panel does not list the site
	Text    string   // what is the case, and what the form does
	Choices []option // of backups; without one there is no form
	Advice  string   // about the choice
	Blocked string   // why the form cannot be used at present
	Error   string   // about the choice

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
func restoreOf(domain ident.Domain, site *store.Site, list api.BackupList, chosen, problem string) *missingRestore {
	const all = "all of it back: its files and databases, its settings, its cron jobs, its programs and its SSH keys."
	m := &missingRestore{Domain: domain, Error: problem}
	some := len(list.Snapshots) > 0
	switch {
	case site == nil && some:
		m.Text = "The server does not have this site. A backup brings " + all
	case site == nil:
		m.Text = "The server does not have this site, and there is no backup of it."
	case site.Creating() && some:
		m.Text = "The server does not have this site yet, but there are backups of an earlier one with this name. Such a backup brings " + all + " They take the place of what the panel lists for the new one."
	case site.Creating():
		m.Text = "The server does not have this site yet, so there is nothing to back up or to restore."
	case some:
		m.Text = "The server does not have this site any more. A backup brings " + all + " They take the place of what the panel still lists for it."
	default:
		m.Text = "The server does not have this site any more, and there is no backup of it, so it cannot be restored. Under Settings you can delete it here as well."
	}
	if site != nil {
		m.Version = site.Version()
		if site.Status() == store.SiteWorking {
			m.Blocked = "A job of this site has not ended yet."
		}
	}
	if list.Restoring {
		m.Blocked = "A restore of this site is running. This page shows when it has ended."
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
		b := describeBackup(snap)
		m.Choices = append(m.Choices, option{b.Value(), b.label(), b.Value() == chosen || chosen == "" && snap.Place == first.Place && snap.ID == first.ID})
	}
	earlier := slices.ContainsFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Reason == "" && snap.Time.Before(first.Time) })
	switch {
	case first.ID != list.Snapshots[0].ID:
		m.Advice = "There is a newer one, but it has a state that a restore has replaced, or a time in the future."
	case first.Reason == api.BackupBeforeDeletion && earlier:
		m.Advice = "The newest one was made when the site was deleted. If the site was empty or broken then, choose an earlier one."
	}
	return m
}

// restorePage is the data of the page about a site that neither the server nor the panel has.
type restorePage struct {
	Domain        ident.Domain
	Notice        string // about the request
	Unknown       string // why nothing is known
	Present       bool   // the server has it nevertheless
	Waits         bool   // for the end of a restore
	Job           *store.Job
	Restore       *missingRestore
	Recent, Older []siteBackup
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
	return s.renderRestorePage(w, r, http.StatusOK, domain, "", "")
}

func (s *server) renderRestorePage(w http.ResponseWriter, r *http.Request, status int, domain ident.Domain, notice, problem string) error {
	view := restorePage{Domain: domain, Notice: notice}
	job, err := s.lastRestoreJob(r.Context(), domain)
	if err != nil {
		return err
	}
	list, err := s.backupsOf(r.Context(), domain)
	check, checkErr := s.checkSites(r.Context())
	switch {
	case err != nil:
		view.Unknown = agentProblem(err) + " The backups of the site could not be listed."
	case checkErr != nil || check.Sites == nil:
		view.Unknown = "It is not known right now whether the server has this site. Load this page again in a moment."
	case !s.absent(r.Context(), domain) && !list.Restoring:
		view.Present = true
	default:
		view.Restore = restoreOf(domain, nil, list, r.PostForm.Get("backup"), problem)
	}
	if job != nil && working(*job) {
		view.Job, view.Waits = job, true
		if view.Restore != nil {
			view.Restore.Blocked = "A restore of this site has not ended yet."
		}
	} else if job != nil && job.Status != store.JobSucceeded && (len(list.Snapshots) == 0 || job.CreatedAt.After(list.Snapshots[0].Time)) {
		view.Job = job // since the last backup, so there was no other site with this name in between
	}
	if view.Restore != nil && view.Job != nil {
		view.Restore.leaveOut(*view.Job)
	}
	view.Waits = view.Waits || list.Restoring
	view.Recent, view.Older = describeBackups(list.Snapshots)
	return s.render(w, r, status, "backups_restore", "Restore "+domain.String(), view)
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
	site   *store.Site // nil if the panel does not list it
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
	refuse := func(status int, notice, problem string) (siteRestore, bool, error) {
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
		return refuse(http.StatusConflict, "This site was changed meanwhile, so nothing was done. This is its current state.", "")
	}
	if want.site != nil && want.site.Status() == store.SiteWorking || job != nil && working(*job) {
		return refuse(http.StatusConflict, "A job of this site has not ended yet, so nothing was done. Send the form again once it has.", "")
	}
	check, err := s.checkSites(ctx)
	if err != nil || check.Sites == nil {
		return want, false, &statusError{http.StatusServiceUnavailable, "It is not known right now whether the server has this site, so nothing was done. Try again in a moment."}
	}
	if !s.absent(ctx, domain) {
		return refuse(http.StatusConflict, "The server has this site, so it was not restored.", "")
	}
	list, err := s.backupsOf(ctx, domain)
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, "", agentProblem(err)+" Nothing was restored.")
	}
	if list.Restoring {
		return refuse(http.StatusConflict, "A restore of this site is running, so nothing was done. Send the form again once it has ended.", "")
	}
	want.Place, want.Snapshot, _ = strings.Cut(r.PostForm.Get("backup"), " ")
	i := slices.IndexFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == want.Place && snap.ID == want.Snapshot })
	if i < 0 {
		return refuse(http.StatusUnprocessableEntity, "", "This backup does not exist any more. Choose another one.")
	}
	want.backup = describeBackup(list.Snapshots[i])
	if want.site == nil {
		// Its other names are only in the backup. The agent looks at them before it changes anything.
		var taken *store.ErrDomainTaken
		if err := s.Store.CheckNames(ctx, 0, api.SiteSpec{Domain: domain}); errors.As(err, &taken) {
			return refuse(http.StatusConflict, "", taken.Error()+". Nothing was restored.")
		} else if err != nil {
			return want, false, err
		}
	}
	return want, true, nil
}

// prepareSiteRestore checks everything about the restore of a site that is not on the server,
// except the code.
func (s *server) prepareSiteRestore(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	want, ok, err := s.wantedRestore(w, r)
	if !ok {
		return "", false, err
	}
	return want.question(whyNotClosed(s.serverNow(r.Context()))), true, nil
}

// question says what comes back. What is in the backup is not known here, so it says what can be.
// cannotClose says why no network can be closed at present, if so.
func (want siteRestore) question(cannotClose string) string {
	points := []string{
		"This brings " + want.Site.String() + " back from the backup of " + want.backup.label() + ".",
		"- Comes back: its files, databases with their passwords, settings and certificates, as they were then.",
		"- Comes back empty: its Redis, if it had any then. No backup has its data.",
		"- Reaches again: what it reached in the network then. If its network was closed, its exceptions count as they were, also if port 3000 or 10.0.0.5 is something else here today. If it was open, or had no such setting yet, it is open.",
		"- Runs again: its programs and enabled cron jobs, for example to send mail, and visitors reach it. If the site was disabled then, it stays off.",
		"- Gets in again: whoever has one of the SSH keys of that time, also if somebody has deleted the key since then.",
	}
	if cannotClose != "" {
		points = append(points, "- In the way: a site whose network was closed then. "+cannotClose+" The restore of such a site fails until that is repaired.")
	}
	if want.site != nil {
		points = append(points, "- Replaced: the settings, cron jobs, programs, SSH keys and Redis that the panel still lists for it.")
	}
	return strings.Join(append(points, "If somebody had broken into the site, choose a backup from before that. If the restore fails, nothing of the site stays on the server."), "\n")
}

// restoreSite runs after prepareSiteRestore and with a valid code.
func (s *server) restoreSite(w http.ResponseWriter, r *http.Request) error {
	want, ok, err := s.wantedRestore(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Restore %s from the backup %s of %s", want.Site, want.backup.Short(), backupTime(want.backup.Time))
	if want.site == nil {
		return s.restoreUnlisted(w, r, want, title)
	}
	site, err := s.Store.RestoreSite(r.Context(), want.site.ID, versionOf(r), want.SiteRestore, title, visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrSiteChanged) { // a moment ago
		return &statusError{http.StatusConflict, sentence(store.ErrSiteChanged) + " Nothing was restored. Open the site again."}
	}
	return s.siteJob(w, r, api.OpSiteRestore, title, site, err)
}

// restoreUnlisted queues the restore of a site that the panel does not list, unless somebody has
// created one with this name, or restored it, a moment ago.
func (s *server) restoreUnlisted(w http.ResponseWriter, r *http.Request, want siteRestore, title string) error {
	session := visitOf(r).session
	id, err := s.Store.RestoreUnlisted(r.Context(), want.SiteRestore, title, session.UserID, time.Now())
	var taken *store.ErrDomainTaken
	switch {
	case errors.As(err, &taken) && taken.Restoring:
		return s.renderRestorePage(w, r, http.StatusConflict, want.Site, restoreGoesOnNotice, "")
	case errors.As(err, &taken):
		return s.renderRestorePage(w, r, http.StatusConflict, want.Site, "", taken.Error()+". Nothing was restored.")
	case err != nil:
		s.audit(r, session.Login, api.OpSiteRestore, title, "not queued")
		return err
	}
	s.Queue.Wake()
	s.showJob(w, r, api.OpSiteRestore, title, id)
	return nil
}

const restoreGoesOnNotice = "A restore of this site is running, so nothing was done. Load this page again once it has ended."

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
func withoutSettings(ctx context.Context, domain ident.Domain) string {
	const first = "This site was restored, but the panel does not have its settings from the backup yet. Until then, nothing about it can be changed here. "
	if reason := nameInTheWay(ctx, domain); reason != "" {
		return first + reason
	}
	return first + "The restore may still be running. Load this page again in a moment."
}

// notTaken says why the panel shows settings for a site that was to be created which are not those
// of the server, or returns "". Nothing can be applied then: the agent refuses it.
func notTaken(ctx context.Context, site store.Site) string {
	reason := nameInTheWay(ctx, site.Spec.Domain)
	if !notCreated(site) || reason == "" {
		return ""
	}
	return "The server has this site already, with other settings, for example because somebody has restored it there. The panel cannot show or change those yet. " + reason
}

// nameInTheWay says which name has kept importSites from taking over the settings of a site, and
// what to do, or returns "".
func nameInTheWay(ctx context.Context, domain ident.Domain) string {
	var taken *store.ErrDomainTaken
	if v, ok := ctx.Value(visitKey{}).(*visit); !ok || !errors.As(v.notTakenOver[domain], &taken) {
		return ""
	}
	return "The reason: " + taken.Error() + ". Take the name away from that site or delete it, and load this page again."
}
