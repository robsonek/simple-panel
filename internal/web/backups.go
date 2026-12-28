package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The pages about backups show what the agent knows, start backups and restore one.
// There is no way to delete a backup, to keep it for a shorter time or to turn backups
// off: they have to outlast somebody who has taken over the panel. The pages say what
// root can do on the server.

// shownBackups is how many backups of a site are in the first list.
const shownBackups = 20

// backupAgeLimit returns the age of the last complete backup from which on the pages warn: once two in a row are
// missing. It is never less than six hours, because an upload can take that long, and the next run waits for it.
// If it is not known how often backups are made, it is that of a daily one.
func backupAgeLimit(hours int) time.Duration {
	if !slices.Contains(api.BackupHours, hours) {
		hours = 24
	}
	return time.Duration(max(2*hours, 6)) * time.Hour
}

// placeTitle is what the pages call a place.
func placeTitle(name string) texts.Text {
	if name == api.BackupRemote {
		return texts.Of("backups.remote")
	}
	return texts.Of("backups.on_this_server")
}

// placeNames are the same for whatever is English.
var placeNames = map[string]string{api.BackupLocal: texts.InEnglish(placeTitle(api.BackupLocal)), api.BackupRemote: texts.InEnglish(placeTitle(api.BackupRemote))}

func (s *server) backupList(ctx context.Context, site *store.Site) (api.BackupList, error) {
	var query api.BackupQuery
	if site != nil {
		query.Site = &site.Spec.Domain
	}
	return callAgent[api.BackupList](ctx, s, api.OpBackupList, query)
}

// backupsOf is backupList for a site that the panel may not list.
func (s *server) backupsOf(ctx context.Context, domain ident.Domain) (api.BackupList, error) {
	return callAgent[api.BackupList](ctx, s, api.OpBackupList, api.BackupQuery{Site: &domain})
}

// keptFor says how long backups of a site are kept. That is about each of them, so it says nothing of
// those that stay for longer, see keptBeyond.
func keptFor(list api.BackupList) string {
	expires := func(p api.BackupPlace) bool { return !p.KeepsAll && !p.AsksRetention }
	places := slices.DeleteFunc(slices.Clone(list.Places), func(p api.BackupPlace) bool { return !expires(p) })
	if len(places) == 0 {
		places = list.Places
	}
	if len(places) == 0 {
		return "a time that is not known"
	}
	days := func(a, b api.BackupPlace) int { return a.Keep.Days - b.Keep.Days }
	least := slices.MinFunc(places, days).Keep.Days
	if least != slices.MaxFunc(places, days).Keep.Days || !expires(places[0]) || len(places) < len(list.Places) {
		return fmt.Sprintf("at least %d days", least)
	}
	return fmt.Sprintf("%d days", least)
}

// keptBeyond says which backups of a site that is on the server stay for longer than that, or returns "".
func keptBeyond(list api.BackupList) string {
	var all []string
	for _, p := range list.Places {
		if beyond := p.Keep.Beyond(); beyond != "" && !p.KeepsAll && !p.AsksRetention {
			all = append(all, fmt.Sprintf("%s (%s)", beyond, strings.ToLower(placeNames[p.Name])))
		}
	}
	return strings.Join(all, ", and ")
}

// itself returns how a place does apart from single sites. If that is not known yet, everything counts as its own.
func itself(p api.BackupPlace) api.PlaceItself {
	if p.Own != nil {
		return *p.Own
	}
	return api.PlaceItself{LastSuccess: p.LastSuccess, Error: p.Error, Whole: p.Error != ""}
}

// placeCondition is how a place does itself. The dashboard and the page Backups both go by it.
type placeCondition int

const (
	placeWell          placeCondition = iota
	placeNew                          // nobody could expect a backup there yet
	placeCatchesUp                    // what is there is old because the server was off, and it makes a new one now
	placeOld                          // the last complete backup is
	placeNeverComplete                // backups were made, but none with everything
	placeNeverUsed                    // there was none, although the server has been running for long enough
	placeFailed                       // the last one did, and the one before it is not old
)

func (h *health) conditionOf(p api.BackupPlace, now time.Time) placeCondition {
	own, limit := itself(p), backupAgeLimit(h.Backups.Hours)
	old := !own.LastSuccess.IsZero() && now.Sub(own.LastSuccess) > limit
	never := own.LastSuccess.IsZero() && !p.LastRun.IsZero()
	switch {
	case (old || never) && h.makesUp(p, now):
		return placeCatchesUp
	case old:
		return placeOld
	case never:
		return placeNeverComplete
	case own.Error != "":
		return placeFailed
	case p.LastRun.IsZero() && h.Server != nil && !h.Server.Started.IsZero() && now.Sub(h.Server.Started) > limit:
		return placeNeverUsed
	case p.LastRun.IsZero():
		return placeNew
	}
	return placeWell
}

// whatIsWrong says it for those that need somebody, or returns nil.
func (c placeCondition) whatIsWrong(limit time.Duration) texts.Text {
	switch c {
	case placeOld:
		return texts.Of("backups.older_than", "hours", int(limit/time.Hour))
	case placeNeverComplete:
		return texts.Of("backups.never_complete")
	case placeNeverUsed:
		return texts.Of("backups.never_made", "hours", int(limit/time.Hour))
	}
	return nil
}

// deletedSite is a site that is not on the server, but has backups.
type deletedSite struct {
	api.DeletedSite
	Path  string    // where it can be restored
	Until time.Time // it can be restored; zero if its backups do not expire
	Over  bool      // that time is
}

// Day is the last day on which it can be restored.
func (d deletedSite) Day() texts.Day { return texts.Day(d.Until) }

func describeDeleted(list api.BackupList, d api.DeletedSite) deletedSite {
	site := deletedSite{DeletedSite: d, Path: restorePath(d.Domain)}
	if d.Expires && !slices.ContainsFunc(list.Places, func(p api.BackupPlace) bool {
		return slices.Contains(d.Places, p.Name) && (p.KeepsAll || p.AsksRetention)
	}) {
		// In each place all go once the last one there is older than its days, whatever is kept of a site
		// that is on the server.
		for i, name := range d.Places {
			last := d.Last
			if i < len(d.Newest) {
				last = d.Newest[i].Time
			}
			for _, p := range list.Places {
				if until := last.AddDate(0, 0, p.Keep.Days); p.Name == name && until.After(site.Until) {
					site.Until = until
				}
			}
		}
	}
	return site
}

// backupsLeft says what backups there are of a site that is not on the server, and for how long.
func (s *server) backupsLeft(ctx context.Context, domain ident.Domain) string {
	list, err := s.backupList(ctx, nil)
	i := slices.IndexFunc(list.Deleted, func(d api.DeletedSite) bool { return d.Domain == domain })
	switch {
	case err != nil:
		return "It is not known right now whether there are backups of it."
	case i < 0:
		return "There is no backup of it."
	}
	site := describeDeleted(list, list.Deleted[i])
	kept := "is kept until root deletes it"
	switch {
	case !site.Until.IsZero():
		kept = "is kept until " + site.Until.UTC().Format("2 Jan 2006")
	case slices.ContainsFunc(list.Places, func(p api.BackupPlace) bool { return slices.Contains(site.Places, p.Name) && p.AsksRetention }):
		kept = "is kept until somebody says on the server for how many days backups are to be kept, see the page Backups"
	}
	return fmt.Sprintf("The last backup of it is from %s and %s. As long as it is there, the page Backups can bring the site back.", backupTime(site.Last), kept)
}

func (s *server) runBackups(w http.ResponseWriter, r *http.Request) error {
	return s.startJob(w, r, api.OpBackupRun, api.BackupRun{}, "Back up everything")
}

// chosenSchedule reads the form for the schedule. ok is false if it has answered.
func (s *server) chosenSchedule(w http.ResponseWriter, r *http.Request) (schedule api.BackupSchedule, ok bool, err error) {
	schedule.Hours, err = strconv.Atoi(r.PostForm.Get("hours"))
	if err != nil || schedule.Check() != nil {
		return schedule, false, s.renderBackups(w, r, http.StatusUnprocessableEntity, texts.Of("backups.choose"))
	}
	return schedule, true, nil
}

// prepareSchedule checks everything about a new schedule except the code. That is needed
// for fewer backups than now: they are what is left after an attack.
func (s *server) prepareSchedule(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	schedule, ok, err := s.chosenSchedule(w, r)
	if !ok {
		return "", false, err
	}
	every, loss := intervalName(schedule.Hours), texts.Of("backups.ask_loss", "hours", schedule.Hours)
	list, err := s.backupList(r.Context(), nil)
	switch {
	case err != nil:
		return inQuestion(texts.Of("backups.ask_unknown", "every", every, "why", aboutAgent(err)), loss), true, nil
	case list.Hours != 0 && schedule.Hours > list.Hours:
		return inQuestion(texts.Of("backups.ask_fewer", "every", every, "now", intervalName(list.Hours)), loss), true, nil
	}
	return "", true, nil
}

// scheduleBackups runs after prepareSchedule.
func (s *server) scheduleBackups(w http.ResponseWriter, r *http.Request) error {
	schedule, ok, err := s.chosenSchedule(w, r)
	if !ok {
		return err
	}
	return s.startJob(w, r, api.OpBackupSchedule, schedule, "Back up "+texts.InEnglish(intervalName(schedule.Hours)))
}

// waitForBackups loads a page again once the backup that it shows has ended.
func (s *server) waitForBackups(w http.ResponseWriter, r *http.Request) error {
	return s.waitForBackup(w, r, nil)
}

func (s *server) waitForSiteBackups(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.waitForBackup(w, r, &site)
}

func (s *server) waitForBackup(w http.ResponseWriter, r *http.Request, site *store.Site) error {
	list, err := s.backupList(r.Context(), site)
	runs := list.Running
	if err == nil && site != nil {
		runs = runsFor(list, list.Ready && s.absent(r.Context(), site.Spec.Domain))
	}
	if err != nil || runs {
		w.WriteHeader(http.StatusNoContent)
		return nil //nolint:nilerr // the page asks again
	}
	w.Header().Set("HX-Refresh", "true")
	return nil
}

// runsFor reports whether something runs whose end changes the tab of a site. missing is whether the
// server lacks the site: then no backup has to do with it, also not that of everything.
func runsFor(list api.BackupList, missing bool) bool {
	return list.Restoring || list.Running && !missing
}

// siteBackup is a backup of a site in a list.
type siteBackup struct {
	api.BackupSnapshot
	Where, Remark string
}

// Value names the backup in a form.
func (b siteBackup) Value() string { return b.Place + " " + b.ID }

// Short is its ID as the commands on the server show it.
func (b siteBackup) Short() string { return b.ID[:min(len(b.ID), 8)] }

// label tells it from any other one, also of the same minute.
func (b siteBackup) label() string {
	text := b.Time.UTC().Format("2 Jan 2006, 15:04:05 UTC") + ", " + strings.ToLower(b.Where) + ", ID " + b.Short()
	if b.Remark != "" {
		text += ", " + strings.ToLower(b.Remark)
	}
	return text
}

func backupTime(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04 UTC") }

// Values of the field "what" in the form that restores a backup.
const (
	restoreBoth      = "both"
	restoreFiles     = "files"
	restoreDatabases = "databases"
)

// backupsTab is the data of the Backups tab of a site.
type backupsTab struct {
	Unknown       string // why nothing is known
	List          api.BackupList
	Places        []sitePlace
	Recent, Older []siteBackup
	Choices       []option // of backups to restore
	What          string   // is to be restored
	Kept          string   // for how long
	Beyond        string   // which ones stay for longer, or ""
	Error         string   // about the backup or what is to be restored
	Locked        string   // why the forms cannot be used, see lockReason
	Restored      *lastRestore
	Blocked       string          // why the forms cannot be used at present, whatever the reason
	Runs          bool            // a backup or a restore that this page waits for
	Missing       *missingRestore // instead of the forms if the server does not have the site
}

// sitePlace is how the backups of the site go in a place. Site is nil if there was none.
type sitePlace struct {
	Site  *api.BackupSite
	Title string
}

// lastRestore is how the last restore of a site went.
type lastRestore struct {
	api.BackupRestored
	statusLabel
}

// describeRestore returns nil if there was none or if it goes on, which the page says.
func describeRestore(list api.BackupList) *lastRestore {
	switch r := list.LastRestore; {
	case r == nil || r.Ended.IsZero() && list.Running:
		return nil
	case r.Ended.IsZero():
		return &lastRestore{*r, statusLabel{"Cut off", "status-orange"}}
	case r.Error != "":
		return &lastRestore{*r, statusLabel{"Failed", "status-red"}}
	default:
		return &lastRestore{*r, statusLabel{"Succeeded", "status-green"}}
	}
}

func (s *server) siteBackupsPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderSiteBackups(w, r, http.StatusOK, site, "", "")
}

func (s *server) renderSiteBackups(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice, problem string) error {
	tab := backupsTab{Error: problem, What: restoreBoth, Locked: s.lockReason(r.Context(), site)}
	if what := r.PostForm.Get("what"); what != "" {
		tab.What = what
	}
	list, err := s.backupList(r.Context(), &site)
	if err != nil {
		tab.Unknown = agentProblem(err) + " The backups of the site could not be listed."
	}
	tab.List, tab.Kept, tab.Beyond, tab.Restored = list, keptFor(list), keptBeyond(list), describeRestore(list)
	for _, p := range list.Places {
		tab.Places = append(tab.Places, sitePlace{p.Site, placeNames[p.Name]})
	}
	tab.Recent, tab.Older = describeBackups(list.Snapshots)
	chosen := r.PostForm.Get("backup")
	switch {
	case err == nil && list.Ready && s.absent(r.Context(), site.Spec.Domain):
		tab.Missing, tab.Locked = restoreOf(site.Spec.Domain, &site, list, chosen, problem), ""
		if site.Status() == store.SiteAttention {
			tab.Missing.leaveOut(site.Job)
		}
	case tab.Locked != "":
		tab.Blocked = tab.Locked
	case site.Status() == store.SiteWorking:
		tab.Blocked = "A job of this site has not ended yet."
	case list.Running:
		tab.Blocked = "A backup or a restore is running."
	}
	tab.Runs = runsFor(list, tab.Missing != nil)
	for i, snap := range list.Snapshots {
		b := describeBackup(snap)
		tab.Choices = append(tab.Choices, option{b.Value(), b.label(), b.Value() == chosen || chosen == "" && i == 0})
	}
	return s.renderSite(w, r, status, "sites_backups", site, notice, tab)
}

// describeBackups divides the backups of a site into those of the first list and the others.
func describeBackups(snaps []api.BackupSnapshot) (recent, older []siteBackup) {
	for i, snap := range snaps {
		if i < shownBackups {
			recent = append(recent, describeBackup(snap))
		} else {
			older = append(older, describeBackup(snap))
		}
	}
	return recent, older
}

func describeBackup(snap api.BackupSnapshot) siteBackup {
	b := siteBackup{BackupSnapshot: snap, Where: placeNames[snap.Place]}
	switch snap.Reason {
	case api.BackupBeforeRestore:
		b.Remark = "Before a restore"
	case api.BackupBeforeDeletion:
		b.Remark = "Before a deletion"
	}
	if snap.Lacking {
		// MariaDB did not have it any more then.
		b.Remark = strings.TrimPrefix(b.Remark+", lacks a database", ", ")
		b.Remark = strings.ToUpper(b.Remark[:1]) + b.Remark[1:]
	}
	return b
}

// refuseBackupForm answers a form of the tab that cannot be used now. It returns false
// if it can.
func (s *server) refuseBackupForm(w http.ResponseWriter, r *http.Request, site store.Site) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderSiteBackups(w, r, http.StatusConflict, site, "This site was changed meanwhile, so nothing was done. This is its current state.", "")
	case site.Status() == store.SiteWorking:
		return true, s.renderSiteBackups(w, r, http.StatusConflict, site, "A job of this site has not ended yet, so nothing was done. Send the form again once it has.", "")
	case s.lockReason(r.Context(), site) != "":
		return true, s.renderSiteBackups(w, r, http.StatusConflict, site, "", "")
	}
	return false, nil
}

func (s *server) runSiteBackup(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseBackupForm(w, r, site); refused || err != nil {
		return err
	}
	return s.startJob(w, r, api.OpBackupRun, api.BackupRun{Site: &site.Spec.Domain}, "Back up "+site.Spec.Domain.String())
}

// restoreRequest reads the form that restores a backup. Unless the backup exists, the
// problem says what is wrong.
func (s *server) restoreRequest(r *http.Request, site store.Site) (req api.BackupRestore, backup siteBackup, problem string) {
	req.Site = site.Spec.Domain
	switch r.PostForm.Get("what") {
	case restoreBoth:
		req.Files, req.Databases = true, true
	case restoreFiles:
		req.Files = true
	case restoreDatabases:
		req.Databases = true
	default:
		return req, backup, "Choose what to restore."
	}
	list, err := s.backupList(r.Context(), &site)
	if err != nil {
		return req, backup, agentProblem(err) + " Nothing was restored."
	}
	req.Place, req.Snapshot, _ = strings.Cut(r.PostForm.Get("backup"), " ")
	i := slices.IndexFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == req.Place && snap.ID == req.Snapshot })
	if i < 0 {
		return req, backup, "This backup does not exist any more. Choose another one."
	}
	return req, describeBackup(list.Snapshots[i]), ""
}

// prepareRestore checks everything about a restore except the code.
func (s *server) prepareRestore(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	if refused, err := s.refuseBackupForm(w, r, site); refused || err != nil {
		return "", false, err
	}
	req, backup, problem := s.restoreRequest(r, site)
	if problem != "" {
		return "", false, s.renderSiteBackups(w, r, http.StatusUnprocessableEntity, site, "", problem)
	}
	redis, err := s.redisNamesOf(r.Context(), site)
	if err != nil {
		return "", false, err
	}
	programs, err := s.hasPrograms(r.Context(), site)
	if err != nil {
		return "", false, err
	}
	return restoreQuestion(site, req, backup, redis, programs), true, nil
}

// restoreQuestion says in a few points what a restore does. The page "Backups" of the documentation has the rest.
func restoreQuestion(site store.Site, req api.BackupRestore, backup siteBackup, redis hasRedis, programs hasPrograms) string {
	const databases = "the content of its databases, also of one that was deleted since then"
	files := "all files in " + path.Join(api.WebDir, site.Spec.Domain.String())
	replaced := files + ", and " + databases
	var stays string
	switch {
	case req.Files && req.Databases:
		replaced += ". Changes by hand to the files of its configuration go as well"
		stays = "its settings, cron jobs, programs and SSH keys, and a database that is not in the backup"
	case req.Files:
		replaced = files
		stays = "its settings, cron jobs, programs, SSH keys and databases. But the databases get the passwords that they had then, because the files have those"
		if redis.some() {
			stays += ". Its Redis stays with all of its data"
		}
	default:
		replaced = databases
		stays = "its files, settings, cron jobs, programs and SSH keys, and a database that is not in the backup"
	}
	points := []string{
		"This restores " + site.Spec.Domain.String() + " from the backup of " + backup.label() + ". The site is off for a moment at the end.",
		"- Replaced: " + replaced + ".",
		"- Stays: " + stays + ".",
	}
	if emptied := "its Redis"; req.Databases && (redis.some() || redis.Unknown) {
		if !redis.some() {
			emptied += ", if it has any"
		}
		points = append(points, "- Emptied: "+emptied+", with the jobs and sessions in it. No backup has them.")
	}
	if site.Spec.Enabled && (programs.some || programs.unknown) {
		points = append(points, "- Cut off: what its programs do not finish within 30 seconds.")
	}
	if site.Spec.Enabled {
		points = append(points, "- Can be lost: what changes there while this runs, such as a new order. That can take an hour for a large site. If it matters, disable the site under Settings first, and enable it again afterwards.")
	}
	return strings.Join(append(points, "- Way back: a backup of the present state, which is made first. If that fails, nothing is restored."), "\n")
}

// restoreBackup runs after prepareRestore and with a valid code.
func (s *server) restoreBackup(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	req, backup, problem := s.restoreRequest(r, site)
	if problem != "" {
		return s.renderSiteBackups(w, r, http.StatusUnprocessableEntity, site, "", problem)
	}
	what := "the files and databases"
	if !req.Databases {
		what = "the files"
	} else if !req.Files {
		what = "the databases"
	}
	return s.startJob(w, r, api.OpBackupRestore, req, fmt.Sprintf("Restore %s of %s from the backup %s of %s", what, site.Spec.Domain, backup.Short(), backupTime(backup.Time)))
}

// afterDeletion says what remains of a site once it is deleted.
func (s *server) afterDeletion(ctx context.Context, site store.Site) string {
	list, err := s.backupList(ctx, nil)
	const first = "A last backup is made first. If that fails, nothing is deleted. What the site writes after that backup has begun, until the site is stopped, may not be in it. "
	const restore = "Until then, the page Backups can bring the site back."
	switch {
	case err != nil:
		return first + "How long that backup is kept is not known right now."
	case !list.Ready:
		return "There are no backups on this server yet, and without a last one the panel does not delete a site. To set them up, run on the server: sudo simple-panel setup"
	}
	except, others := "", "a server that was lost"
	if keptBeyond(list) != "" {
		others = "weeks and months and of " + others
	}
	if slices.ContainsFunc(list.Places, func(p api.BackupPlace) bool { return p.KeepsAll }) {
		except = ". In the remote place, this server deletes nothing"
	}
	return first + "The backup is kept for " + keptFor(list) + ". After that, all earlier backups of " + site.Spec.Domain.String() + " are deleted together with it, also those of " + others + except + ". " + restore
}

// databaseAfterDeletion says what remains of a database once it is deleted.
func (s *server) databaseAfterDeletion(ctx context.Context, site store.Site) string {
	list, err := s.backupList(ctx, &site)
	switch {
	case err != nil:
		return "It is not known right now whether there is a backup of it."
	case len(list.Snapshots) == 0:
		return "There is no backup of this site, so this cannot be undone."
	}
	kept := keptFor(list)
	if beyond := keptBeyond(list); beyond != "" {
		kept += "; for longer stays " + beyond
	}
	return fmt.Sprintf("Only what was in it at the last backup of the site, from %s, can be restored, as long as that is kept (%s).", backupTime(list.Snapshots[0].Time), kept)
}

// importSites stores the sites that are on the server but not in the database of the
// panel: root may have restored them, or the panel is new and has never known them. Of those that
// the panel has restored while it still listed them, or wanted to create although they were there, it
// stores the settings that they have now.
func (s *server) importSites(r *http.Request) {
	ctx := r.Context()
	err := s.takeOverSites(r)
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("sites of the server are not in the panel yet", "error", err)
	}
}

func (s *server) takeOverSites(r *http.Request) error {
	ctx := r.Context()
	seen, err := s.Store.NewestJob(ctx)
	if err != nil {
		return err
	}
	// The answer of the agent may be from before the end of one of these.
	pending, err := s.Store.PendingJobs(ctx, api.OpSiteApply, api.OpSiteDelete)
	if err != nil {
		return err
	}
	sites, err := s.Store.Sites(ctx)
	if err != nil {
		return err
	}
	var query api.SiteListQuery
	listed := map[ident.Domain]store.Site{} // whose settings here are not those of the server
	for _, site := range sites {
		if awaitsSettings(site) || notCreated(site) {
			listed[site.Spec.Domain] = site
		} else {
			query.Except = append(query.Except, site.Spec.Domain)
		}
	}
	// A deletion with its last backup can take hours. A site that is listed does not wait for that of
	// another one: it has no job of its own that has not ended, and its version says so.
	if len(pending) > 0 && len(listed) == 0 {
		return nil
	}
	list, err := callAgent[api.SiteList](ctx, s, api.OpSiteList, query)
	if err != nil {
		return err
	}
	var errs []error
	visitOf(r).notTakenOver = map[ident.Domain]error{}
	for _, record := range list.Sites {
		domain := record.Spec.Domain.String()
		if site, ok := listed[record.Spec.Domain]; ok {
			title := "Take over the settings of " + domain + " from its backup"
			if !site.Restored() {
				if record.Spec.Fingerprint() == site.Spec.Fingerprint() {
					errs = append(errs, s.Store.SiteIsCreated(ctx, site.ID, site.Version()))
					continue
				}
				title = "Take over the settings of " + domain + ", which was on the server already"
			}
			_, err = s.Store.ReplaceSite(ctx, site.ID, site.Version(), record, title, time.Now())
		} else if len(pending) > 0 {
			continue
		} else {
			_, err = s.Store.ImportSite(ctx, record, seen, "Take over "+domain+", which is on the server already", time.Now())
		}
		if err != nil {
			visitOf(r).notTakenOver[record.Spec.Domain] = err
			errs = append(errs, err)
			continue
		}
		s.audit(r, "panel", "site.import", domain, resultOK)
		if seen, err = s.Store.NewestJob(ctx); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	if len(list.Sites) > 0 {
		s.Queue.Wake() // cron jobs may have new numbers
	}
	return errors.Join(errs...)
}
