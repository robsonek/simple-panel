package web

import (
	"context"
	"errors"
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

// keptFor returns for how many days backups of a site are kept, and whether that is only the least that is known, or 0 if nobody
// knows. That is about each of them, so it says nothing of those that stay for longer, see keptBeyond.
func keptFor(list api.BackupList) (days int, atLeast bool) {
	expires := func(p api.BackupPlace) bool { return !p.KeepsAll && !p.AsksRetention }
	places := slices.DeleteFunc(slices.Clone(list.Places), func(p api.BackupPlace) bool { return !expires(p) })
	if len(places) == 0 {
		places = list.Places
	}
	if len(places) == 0 {
		return 0, false
	}
	compare := func(a, b api.BackupPlace) int { return a.Keep.Days - b.Keep.Days }
	least := slices.MinFunc(places, compare).Keep.Days
	return least, least != slices.MaxFunc(places, compare).Keep.Days || !expires(places[0]) || len(places) < len(list.Places)
}

// keptBeyond says which backups of a site that is on the server stay for longer than that, or returns nil.
func keptBeyond(list api.BackupList) texts.Text {
	var here, remote texts.Text
	for _, p := range list.Places {
		newest := newestOf(p.Keep)
		switch {
		case newest == nil || p.KeepsAll || p.AsksRetention:
		case p.Name == api.BackupLocal:
			here = texts.Of("sites_databases.newest_here", "newest", newest)
		default:
			remote = texts.Of("sites_databases.newest_remote", "newest", newest)
		}
	}
	if here != nil && remote != nil {
		return texts.Of("sites_databases.newest_in_both", "here", here, "remote", remote)
	}
	if here != nil {
		return here
	}
	return remote
}

// newestOf says which backups stay for longer than the days, or returns nil if none do. It is api.BackupKeep.Beyond for a page.
func newestOf(keep api.BackupKeep) texts.Text {
	weeks, months := texts.Of("sites_databases.of_last_weeks", "n", keep.Weeks), texts.Of("sites_databases.of_last_months", "n", keep.Months)
	switch {
	case keep.Weeks > 1 && keep.Months > 1:
		return texts.Of("sites_databases.newest_of_all", "weeks", texts.Of("sites_databases.last_weeks", "n", keep.Weeks), "months", texts.Of("sites_databases.last_months", "n", keep.Months))
	case keep.Weeks > 0 && keep.Months > 0:
		return texts.Of("sites_databases.newest_of_two", "weeks", weeks, "months", months)
	case keep.Weeks > 0:
		return texts.Of("sites_databases.newest_of", "times", weeks)
	case keep.Months > 0:
		return texts.Of("sites_databases.newest_of", "times", months)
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
func (s *server) backupsLeft(ctx context.Context, domain ident.Domain) texts.Text {
	list, err := s.backupList(ctx, nil)
	i := slices.IndexFunc(list.Deleted, func(d api.DeletedSite) bool { return d.Domain == domain })
	switch {
	case err != nil:
		return texts.Of("sites_settings.absent_backups_unknown")
	case i < 0:
		return texts.Of("sites_settings.absent_no_backup")
	}
	site := describeDeleted(list, list.Deleted[i])
	switch {
	case !site.Until.IsZero():
		return texts.Of("sites_settings.absent_kept_until", "time", site.Last, "day", site.Day())
	case slices.ContainsFunc(list.Places, func(p api.BackupPlace) bool { return slices.Contains(site.Places, p.Name) && p.AsksRetention }):
		return texts.Of("sites_settings.absent_kept_undecided", "time", site.Last)
	}
	return texts.Of("sites_settings.absent_kept_by_root", "time", site.Last)
}

func (s *server) runBackups(w http.ResponseWriter, r *http.Request) error {
	return s.startJob(w, r, api.OpBackupRun, api.BackupRun{}, texts.Of("titles.backup_all"))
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
func (s *server) prepareSchedule(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	schedule, ok, err := s.chosenSchedule(w, r)
	if !ok {
		return nil, false, err
	}
	every, loss := intervalName(schedule.Hours), texts.Of("backups.ask_loss", "n", schedule.Hours)
	list, err := s.backupList(r.Context(), nil)
	switch {
	case err != nil:
		return texts.Sentences(texts.Of("backups.ask_unknown", "every", every, "why", aboutAgent(err)), loss), true, nil
	case list.Hours != 0 && schedule.Hours > list.Hours:
		return texts.Sentences(texts.Of("backups.ask_fewer", "every", every, "now", intervalName(list.Hours)), loss), true, nil
	}
	return nil, true, nil
}

// scheduleBackups runs after prepareSchedule.
func (s *server) scheduleBackups(w http.ResponseWriter, r *http.Request) error {
	schedule, ok, err := s.chosenSchedule(w, r)
	if !ok {
		return err
	}
	return s.startJob(w, r, api.OpBackupSchedule, schedule, scheduleTitle(schedule.Hours))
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
	Remarks []texts.Text // about how it is not like the others
	inText  []texts.Text // the same within a sentence
}

// Value names the backup in a form.
func (b siteBackup) Value() string { return b.Place + " " + b.ID }

// Short is its ID as the commands on the server show it.
func (b siteBackup) Short() string { return b.ID[:min(len(b.ID), 8)] }

// Where is the place.
func (b siteBackup) Where() texts.Text { return placeTitle(b.Place) }

// label tells it from any other one, also of the same minute, within a sentence.
func (b siteBackup) label() texts.Text {
	place, day, clock := texts.Of("sites_backups.in_text_local"), texts.Day(b.Time.UTC()), b.Time.UTC().Format("15:04:05")
	if b.Place == api.BackupRemote {
		place = texts.Of("sites_backups.in_text_remote")
	}
	if len(b.inText) == 0 {
		return texts.Of("sites_backups.label", "day", day, "clock", clock, "place", place, "id", b.Short())
	}
	remark := b.inText[0]
	if len(b.inText) > 1 {
		remark = texts.Of("sites_backups.two_remarks", "first", remark, "second", b.inText[1])
	}
	return texts.Of("sites_backups.label_with", "day", day, "clock", clock, "place", place, "id", b.Short(), "remark", remark)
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
	Unknown  texts.Text // why nothing is known, or nil
	List     api.BackupList
	Places   []sitePlace
	Kept     []keptIn
	NoNext   statusLabel // see timetable
	Next     texts.Text
	Backups  []siteBackup
	Choices  []option   // of backups to restore
	What     string     // is to be restored
	Error    texts.Text // about the backup or what is to be restored
	Locked   texts.Text // why the forms cannot be used, see lockReason
	Restored *lastRestore
	Runs     bool            // a backup or a restore that this page waits for
	Missing  *missingRestore // instead of the forms if the server does not have the site
}

// sitePlace is how the backups of the site go in a place.
type sitePlace struct {
	Title texts.Text
	statusLabel
	Says   []texts.Text // sentences
	Beside []texts.Text // those of them that its word does not say
}

// siteInPlace says how a site is saved in a place, in the words of the page Backups. "Saved" is only true if nothing is
// known against it, of the site or of the place.
func (h *health) siteInPlace(p api.BackupPlace, now time.Time) sitePlace {
	var one api.BackupSite // or nothing is recorded about it there
	if p.Site != nil {
		one = *p.Site
	}
	var newest *api.BackupSnapshot
	if i := slices.IndexFunc(h.Backups.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == p.Name }); i >= 0 {
		newest = &h.Backups.Snapshots[i]
	}
	states := h.siteStates(p, one, now)
	row := sitePlace{Title: placeTitle(p.Name), Says: sayHowSaved(nil, states, one, newest).Says}
	switch {
	case len(states) > 0:
		row.statusLabel = states[0].statusLabel
	case p.Site != nil:
		row.statusLabel = statusLabel{texts.Of("sites_backups.saved"), "status-green"}
	case newest != nil: // for example from before it was brought back
		row.statusLabel = statusLabel{texts.Of("backups.no_new_yet"), "status-secondary"}
	default:
		row.statusLabel, row.Says = statusLabel{texts.Of("sites_backups.none_yet"), "status-secondary"}, nil
	}
	// What is wrong with the place, or with others there, if the states do not say it.
	if own := itself(p); p.Own != nil && own.Error != "" && !own.Whole && (one.Error == "" || !strings.Contains(own.Error, one.Error)) {
		row.Beside = append(row.Beside, texts.Of("sites_backups.other_problem", "reason", oneReason(own.Error)))
	}
	if last := lastSaved(one); !p.CutOff.IsZero() && !p.CutOff.After(now) && (last.IsZero() || !last.Before(p.CutOff)) {
		row.Beside = append(row.Beside, texts.Of("backups.was_cut_off", "time", p.CutOff))
	}
	row.Says = append(row.Says, row.Beside...)
	return row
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
		return &lastRestore{*r, statusLabel{texts.Of("sites_backups.cut_off"), "status-orange"}}
	case r.Error != "":
		return &lastRestore{*r, statusLabel{texts.Of("sites_backups.failed"), "status-red"}}
	default:
		return &lastRestore{*r, statusLabel{texts.Of("sites_backups.succeeded"), "status-green"}}
	}
}

func (s *server) siteBackupsPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderSiteBackups(w, r, http.StatusOK, site, nil, nil)
}

func (s *server) renderSiteBackups(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice, problem texts.Text) error {
	tab := backupsTab{Error: problem, What: restoreBoth, Locked: s.lockReason(r.Context(), site)}
	if what := r.PostForm.Get("what"); what != "" {
		tab.What = what
	}
	list, err := s.askBackups(r.Context(), site, &tab)
	tab.Backups = describeBackups(list.Snapshots)
	chosen := r.PostForm.Get("backup")
	if err == nil && list.Ready && s.absent(r.Context(), site.Spec.Domain) {
		tab.Missing, tab.Locked = restoreOf(site.Spec.Domain, &site, list, chosen, problem), nil
		if site.Status() == store.SiteAttention {
			tab.Missing.leaveOut(site.Job)
		}
	}
	tab.Runs = runsFor(list, tab.Missing != nil)
	for i, b := range tab.Backups {
		tab.Choices = append(tab.Choices, option{b.Value(), b.label(), b.Value() == chosen || chosen == "" && i == 0})
	}
	return s.renderSite(w, r, status, "sites_backups", site, notice, tab)
}

// askBackups fills in how the backups of a site are, for the tab and for the overview.
func (s *server) askBackups(ctx context.Context, site store.Site, tab *backupsTab) (list api.BackupList, err error) {
	if list, err = s.backupList(ctx, &site); err != nil {
		tab.Unknown = texts.Of("sites_backups.not_listed", "why", aboutAgent(err))
	}
	tab.List, tab.Restored = list, describeRestore(list)
	tab.Kept, _ = keptWhere(list.Places)
	tab.NoNext, tab.Next = timetable(list)
	h := &health{Backups: &list}
	for _, p := range list.Places {
		tab.Places = append(tab.Places, h.siteInPlace(p, s.now()))
	}
	return list, err
}

func describeBackups(snaps []api.BackupSnapshot) (all []siteBackup) {
	for _, snap := range snaps {
		all = append(all, describeBackup(snap))
	}
	return all
}

func describeBackup(snap api.BackupSnapshot) siteBackup {
	b := siteBackup{BackupSnapshot: snap}
	add := func(remark, inText texts.Text) {
		b.Remarks, b.inText = append(b.Remarks, remark), append(b.inText, inText)
	}
	switch snap.Reason {
	case api.BackupBeforeRestore:
		add(texts.Of("sites_backups.before_restore"), texts.Of("sites_backups.in_text_before_restore"))
	case api.BackupBeforeDeletion:
		add(texts.Of("sites_backups.before_deletion"), texts.Of("sites_backups.in_text_before_deletion"))
	}
	if snap.Lacking { // MariaDB did not have it any more then
		add(texts.Of("sites_backups.lacks_database"), texts.Of("sites_backups.in_text_lacks_database"))
	}
	return b
}

// refuseBackupForm answers a form of the tab that cannot be used now. It returns false
// if it can.
func (s *server) refuseBackupForm(w http.ResponseWriter, r *http.Request, site store.Site) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderSiteBackups(w, r, http.StatusConflict, site, texts.Of("common.site_changed_meanwhile"), nil)
	case site.Status() == store.SiteWorking:
		return true, s.renderSiteBackups(w, r, http.StatusConflict, site, texts.Of("common.site_busy_nothing_done"), nil)
	case s.lockReason(r.Context(), site) != nil:
		return true, s.renderSiteBackups(w, r, http.StatusConflict, site, nil, nil)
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
	return s.startJob(w, r, api.OpBackupRun, api.BackupRun{Site: &site.Spec.Domain}, texts.Of("titles.backup_site", "site", site.Spec.Domain))
}

// restoreRequest reads the form that restores a backup. Unless the backup exists, the
// problem says what is wrong.
func (s *server) restoreRequest(r *http.Request, site store.Site) (req api.BackupRestore, backup siteBackup, problem texts.Text) {
	req.Site = site.Spec.Domain
	switch r.PostForm.Get("what") {
	case restoreBoth:
		req.Files, req.Databases = true, true
	case restoreFiles:
		req.Files = true
	case restoreDatabases:
		req.Databases = true
	default:
		return req, backup, texts.Of("sites_backups.choose_what")
	}
	list, err := s.backupList(r.Context(), &site)
	if err != nil {
		return req, backup, texts.Of("sites_backups.nothing_restored", "why", aboutAgent(err))
	}
	req.Place, req.Snapshot, _ = strings.Cut(r.PostForm.Get("backup"), " ")
	i := slices.IndexFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == req.Place && snap.ID == req.Snapshot })
	if i < 0 {
		return req, backup, texts.Of("sites_backups.backup_gone")
	}
	return req, describeBackup(list.Snapshots[i]), nil
}

// prepareRestore checks everything about a restore except the code.
func (s *server) prepareRestore(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, false, err
	}
	if refused, err := s.refuseBackupForm(w, r, site); refused || err != nil {
		return nil, false, err
	}
	req, backup, problem := s.restoreRequest(r, site)
	if problem != nil {
		return nil, false, s.renderSiteBackups(w, r, http.StatusUnprocessableEntity, site, nil, problem)
	}
	redis, err := s.redisNamesOf(r.Context(), site)
	if err != nil {
		return nil, false, err
	}
	programs, err := s.hasPrograms(r.Context(), site)
	if err != nil {
		return nil, false, err
	}
	return restoreQuestion(site, req, backup, redis, programs), true, nil
}

// restoreQuestion says in a few points what a restore does. The page "Backups" of the documentation has the rest.
func restoreQuestion(site store.Site, req api.BackupRestore, backup siteBackup, redis hasRedis, programs hasPrograms) texts.Text {
	var replaced, stays texts.Text
	switch {
	case req.Files && req.Databases:
		replaced, stays = texts.Of("sites_backups.ask_replaced", "path", path.Join(api.WebDir, site.Spec.Domain.String())), texts.Of("sites_backups.ask_stays")
	case req.Files:
		replaced, stays = texts.Of("sites_backups.ask_replaced_files", "path", path.Join(api.WebDir, site.Spec.Domain.String())), texts.Of("sites_backups.ask_stays_files")
	default:
		replaced, stays = texts.Of("sites_backups.ask_replaced_databases"), texts.Of("sites_backups.ask_stays_databases")
	}
	lines := []texts.Text{texts.Of("sites_backups.ask_restore", "site", site.Spec.Domain, "backup", backup.label()), texts.Point(replaced)}
	if req.Files && !req.Databases && redis.some() {
		lines = append(lines, texts.Point(stays, texts.Of("sites_backups.ask_redis_stays")))
	} else {
		lines = append(lines, texts.Point(stays))
	}
	switch {
	case req.Databases && redis.some():
		lines = append(lines, texts.Point(texts.Of("sites_backups.ask_redis_emptied")))
	case req.Databases && redis.Unknown:
		lines = append(lines, texts.Point(texts.Of("sites_backups.ask_any_redis_emptied")))
	}
	if site.Spec.Enabled && (programs.some || programs.unknown) {
		lines = append(lines, texts.Point(texts.Of("sites_backups.ask_cut_off")))
	}
	if site.Spec.Enabled {
		lines = append(lines, texts.Point(texts.Of("sites_backups.ask_lost")))
	}
	return texts.Lines(append(lines, texts.Point(texts.Of("sites_backups.ask_way_back")))...)
}

// restoreBackup runs after prepareRestore and with a valid code.
func (s *server) restoreBackup(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	req, backup, problem := s.restoreRequest(r, site)
	if problem != nil {
		return s.renderSiteBackups(w, r, http.StatusUnprocessableEntity, site, nil, problem)
	}
	title := texts.Of("titles.restore_both", "site", site.Spec.Domain, "backup", backup.Short(), "time", backup.Time)
	if !req.Databases {
		title = texts.Of("titles.restore_files", "site", site.Spec.Domain, "backup", backup.Short(), "time", backup.Time)
	} else if !req.Files {
		title = texts.Of("titles.restore_databases", "site", site.Spec.Domain, "backup", backup.Short(), "time", backup.Time)
	}
	return s.startJob(w, r, api.OpBackupRestore, req, title)
}

// afterDeletion says what remains of a site once it is deleted.
func (s *server) afterDeletion(ctx context.Context, site store.Site) texts.Text {
	list, err := s.backupList(ctx, nil)
	first := texts.Of("sites_settings.last_backup")
	switch {
	case err != nil:
		return texts.Sentences(first, texts.Of("sites_settings.last_kept_not_known"))
	case !list.Ready:
		return texts.Of("sites_settings.no_last_backup")
	}
	var kept, nothing texts.Text
	switch days, atLeast := keptFor(list); {
	case days == 0 && !atLeast:
		kept = texts.Of("sites_settings.last_kept_unsaid")
	case atLeast:
		kept = texts.Of("sites_settings.last_kept_at_least", "n", days)
	default:
		kept = texts.Of("sites_settings.last_kept", "n", days)
	}
	earlier := texts.Of("sites_settings.earlier_go", "site", site.Spec.Domain)
	if keptBeyond(list) != nil {
		earlier = texts.Of("sites_settings.earlier_go_beyond", "site", site.Spec.Domain)
	}
	if slices.ContainsFunc(list.Places, func(p api.BackupPlace) bool { return p.KeepsAll }) {
		nothing = texts.Of("sites_settings.remote_deletes_nothing")
	}
	return texts.Sentences(first, kept, earlier, nothing, texts.Of("sites_settings.until_then_back"))
}

// databaseAfterDeletion says what remains of a database once it is deleted.
func (s *server) databaseAfterDeletion(ctx context.Context, site store.Site) texts.Text {
	list, err := s.backupList(ctx, &site)
	switch {
	case err != nil:
		return texts.Of("sites_databases.backup_not_known")
	case len(list.Snapshots) == 0:
		return texts.Of("sites_databases.no_backup")
	}
	var kept texts.Text
	switch days, atLeast := keptFor(list); {
	case days == 0 && !atLeast:
		kept = texts.Of("sites_databases.kept_not_known")
	case atLeast:
		kept = texts.Of("sites_databases.kept_at_least", "n", days)
	default:
		kept = texts.Of("sites_databases.kept_days", "n", days)
	}
	if newest := keptBeyond(list); newest != nil {
		kept = texts.Of("sites_databases.kept_and_longer", "days", kept, "newest", newest)
	}
	return texts.Of("sites_databases.last_backup", "time", list.Snapshots[0].Time, "kept", kept)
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
			title := texts.Of("titles.take_over_restored", "site", domain)
			if !site.Restored() {
				if record.Spec.Fingerprint() == site.Spec.Fingerprint() {
					errs = append(errs, s.Store.SiteIsCreated(ctx, site.ID, site.Version()))
					continue
				}
				title = texts.Of("titles.take_over_settings", "site", domain)
			}
			_, err = s.Store.ReplaceSite(ctx, site.ID, site.Version(), record, titled(title), time.Now())
		} else if len(pending) > 0 {
			continue
		} else {
			_, err = s.Store.ImportSite(ctx, record, seen, titled(texts.Of("titles.take_over", "site", domain)), time.Now())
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
