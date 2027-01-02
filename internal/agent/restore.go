package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// A restore first brings everything new next to the old: the files into a directory of
// their own, each database into another one. As long as that takes, the site works as
// before. Then the site stops for a moment, both change places, and it starts again.
//
// A journal says how far this has got, so that it can be undone after a failure and
// after a crash. The process that restores holds the lock of the site all the time; a
// journal whose site is not locked was left by a crash, see KeepRestores.

const (
	// filesParent is on the same file system as the sites, or files could not change
	// places. No domain starts with a dot.
	filesParent = webDir + "/.sp-restore"

	journalFile = "journal.json"

	maxRecord = 4 << 20

	// undoTimeout is how long undoing may take, which nothing can interrupt.
	undoTimeout = 15 * time.Minute

	// keepRestoresEvery is how often the agent looks for a restore that was cut off.
	keepRestoresEvery = 20 * time.Second

	// keepFailures is how long the reason stays why a site has not come back. If it never does,
	// nothing else would remove that.
	keepFailures = 7 * 24 * time.Hour
)

// The phases of a restore.
const (
	phasePreparing = "preparing" // the site is as it was
	phaseReplacing = "replacing" // some of it may be new
	phaseDone      = "done"      // all of it is new, or old again; only leftovers remain
)

// restoreJournal is in a directory of its own for each site, with the definitions of
// the databases before and after, see restoredb.go, and for a while a copy of the backup, see
// restorecopy.go.
type restoreJournal struct {
	Site  ident.Domain
	Began time.Time
	Phase string
	// Failure is why the restore has failed. It is empty if that was cut off.
	Failure string
	// Undone is set together with phaseDone if all of the site is old again, and Missing is
	// what it lacks nevertheless.
	Undone  bool
	Missing string
	// Created: this restore has begun to create the site, so undoing removes it. As long
	// as it is not set, a site with this name is that of somebody else.
	Created  bool
	Files    bool
	NewFiles uint64 // the inode of the new directory
	// NewPostgres is the inode of the data of the new PostgreSQL, once it is complete.
	NewPostgres uint64 `json:",omitempty"`
	// PasswordsBack: undoing has had its one chance to give databases in PostgreSQL their previous passwords.
	PasswordsBack bool `json:",omitempty"`
	// EmptyRedis: the instances of Redis start empty. What they had belongs to the databases that are
	// replaced: jobs in a queue would do again what the restored database knows nothing of.
	EmptyRedis bool
	// Reserved are the databases that nobody else may create or delete meanwhile, see
	// reservedFor.
	Reserved  []reservedDatabase
	Databases []*restoredDatabase
}

func journalDir(domain ident.Domain) string {
	return filepath.Join(restoreDir, ident.DeriveSiteUser(domain).String())
}

func newFiles(domain ident.Domain) string {
	return filepath.Join(filesParent, ident.DeriveSiteUser(domain).String(), "files")
}

// loadJournal returns nil if nothing is being restored.
func (a *Agent) loadJournal(domain ident.Domain) (*restoreJournal, error) {
	return a.readJournal(filepath.Join(journalDir(domain), journalFile))
}

// readJournal returns nil if there is none. One that is empty, cut off or about another site is an
// error: it would say that nothing is unsettled and nothing reserved.
func (a *Agent) readJournal(path string) (*restoreJournal, error) {
	j := new(restoreJournal)
	ok, err := a.readJSON(path, j)
	if _, disk := errors.AsType[*fs.PathError](err); disk {
		return nil, err
	}
	if err == nil && !ok {
		return nil, nil
	}
	if err != nil || j.Site == (ident.Domain{}) || path != filepath.Join(journalDir(j.Site), journalFile) {
		return nil, rpc.Failed(path+" is damaged, so nobody knows whether a restore of the site is still to be finished or undone. Look at it on the server, and delete it only if none is", err)
	}
	return j, nil
}

// journals returns the paths of all of them.
func (a *Agent) journals() ([]string, error) {
	paths, err := filepath.Glob(a.at(filepath.Join(restoreDir, "*", journalFile)))
	for i := range paths {
		paths[i] = strings.TrimPrefix(paths[i], a.root)
	}
	return paths, err
}

func (a *Agent) saveJournal(j *restoreJournal) error {
	return a.writeJSON(filepath.Join(journalDir(j.Site), journalFile), j)
}

// unsettled reports whether the site is in between two states.
func (j *restoreJournal) unsettled() bool {
	return j.Phase == phaseReplacing || j.Phase == phasePreparing && j.Created
}

// attention tells the owner of a site that is not settled what is off and what to do.
func (j *restoreJournal) attention() string {
	text := "A backup of the site is being put in place, or that was interrupted. In that case the server undoes it by itself, usually within a minute."
	if !j.Created {
		text += " Until its previous files and tables are back, the site stays off: no PHP, no cron jobs and no programs run, and only nginx goes on, for example with static files."
	}
	if j.NewPostgres != 0 || slices.ContainsFunc(j.Databases, func(db *restoredDatabase) bool { return db.Kind == api.PostgreSQL && db.PasswordSet }) {
		text += " If the data of PostgreSQL are on another disk, it has to be mounted."
	}
	if slices.ContainsFunc(j.Databases, func(db *restoredDatabase) bool { return db.Kind == api.MariaDB }) {
		text += " If this takes longer, MariaDB may not be running. Then start it as root: sudo systemctl start mariadb"
	}
	return text
}

type restoringKey struct{}

// restoring returns a context for what restores a site or undoes that. Only with it may a
// site be changed that is in between two states, see checkRestored. It belongs to the
// operation and not to the process: the agent does other things at the same time, also while
// undoing waits for its turn.
func restoring(ctx context.Context, domain ident.Domain) context.Context {
	return context.WithValue(ctx, restoringKey{}, domain)
}

// checkRestored refuses to change a site whose restore goes on or was cut off, unless ctx is
// from restoring.
func (a *Agent) checkRestored(ctx context.Context, domain ident.Domain) error {
	if ctx.Value(restoringKey{}) == domain {
		return nil
	}
	j, err := a.loadJournal(domain)
	if err == nil && j != nil && j.unsettled() {
		return rpc.Conflict(fmt.Sprintf("a restore of %s has not ended, or was cut off; then it is undone by itself, usually within a minute. Try again after that", a.called(domain)))
	}
	return err
}

// RestoreOptions say what root or the panel wants to have back.
type RestoreOptions struct {
	Site ident.Domain
	// Place is api.BackupLocal or api.BackupRemote. If it is empty, the place with the
	// newest snapshot of the site is used.
	Place string
	// Snapshot is the ID of a snapshot or its beginning, or empty for the newest one.
	Snapshot string
	// Files and Databases: if neither is set, both are restored.
	Files, Databases bool
	// WithoutBackup leaves out the backup of the present state.
	WithoutBackup bool
	// OnlyMissing refuses to replace a site that is on this server.
	OnlyMissing bool
	// NoWait refuses to restore a site that is busy instead of waiting for its turn. The
	// agent has waited already, as long as somebody waited for the agent.
	NoWait bool
}

// SiteSnapshot is a snapshot of a site.
type SiteSnapshot struct {
	Site ident.Domain
	api.BackupSnapshot
}

// PanelSaved tells when the panel itself was saved last in a place. Last is zero if it was not.
type PanelSaved struct {
	Place string
	Last  time.Time
}

// Snapshots returns the snapshots of a site, or of all if it is nil, in one place or
// in all if that is empty. It asks the repositories, and returns what it got together
// with the reasons why some gave no answer. If it was asked for all, panel has each
// place that has answered.
func (a *Agent) Snapshots(ctx context.Context, site *ident.Domain, place string) (all []SiteSnapshot, panel []PanelSaved, err error) {
	release, err := a.usePlaces(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	repos, err := a.repositoriesAt(place)
	if err != nil {
		return nil, nil, err
	}
	host := ""
	if site != nil {
		host = site.String()
	}
	var errs []error
	for _, r := range repos {
		if _, err := a.probe(ctx, r); err != nil {
			errs = append(errs, err)
			continue
		}
		snaps, err := a.snapshotsIn(ctx, r, host)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		saved := PanelSaved{Place: r.place}
		for _, snap := range snaps { // the newest last
			if snap.Host == panelHost {
				saved.Last = snap.Time
			} else if domain, err := ident.ParseDomain(snap.Host); err == nil {
				all = append(all, SiteSnapshot{domain, snap.shown(r.place)})
			}
		}
		if site == nil {
			panel = append(panel, saved)
		}
	}
	return all, panel, errors.Join(errs...)
}

// shown is a snapshot as the panel and the commands know it.
func (s snapshot) shown(place string) api.BackupSnapshot {
	return api.BackupSnapshot{Place: place, ID: s.ID, Time: s.Time, Size: s.Size, Reason: s.Reason, Lacking: s.Lacking, Name: s.Name}
}

// better reports whether somebody who asks for the newest backup of a site wants a snapshot
// rather than another. One from the future was made with a wrong clock and is the newest one
// only by accident. One that a restore has made has the state that was given up then. Both are
// better than none.
func better(snap, other snapshot, now time.Time) bool {
	if a, b := snap.Time.After(now.Add(clockSkew)), other.Time.After(now.Add(clockSkew)); a != b {
		return b
	}
	return preferred(snap, other)
}

// passedOver tells about snapshots that look newer than the one that is used.
func passedOver(best snapshot, all []snapshot, now time.Time) (warnings []string) {
	id := func(snap snapshot) string { return fmt.Sprintf("%.8s from %s", snap.ID, backupTime(snap.Time)) }
	if best.Time.After(now.Add(clockSkew)) {
		warnings = append(warnings, "the time of this backup is in the future, so a clock was or is wrong. See what \"timedatectl\" says")
	}
	if best.Reason == api.BackupBeforeRestore {
		warnings = append(warnings, "this backup was made before a restore, so it has the state that was replaced then. There is no other one")
	}
	for i := len(all) - 1; i >= 0; i-- {
		switch snap := all[i]; {
		case !snap.Time.After(best.Time):
		case snap.Time.After(now.Add(clockSkew)):
			warnings = append(warnings, "the backup "+id(snap)+" has a time in the future and is left out. See what \"timedatectl\" says. To use it nevertheless, give its ID with --snapshot")
			return warnings
		case snap.Reason == api.BackupBeforeRestore:
			warnings = append(warnings, "the backup "+id(snap)+" is newer, but was made before a restore, so it has the state that was replaced then. To use it nevertheless, give its ID with --snapshot")
			return warnings
		}
	}
	return warnings
}

// only is what somebody has typed to restore only a part, for a command that he is told to run next.
func (o RestoreOptions) only() string {
	switch {
	case o.Files && !o.Databases:
		return " --files"
	case o.Databases && !o.Files:
		return " --db"
	}
	return ""
}

// beforeDeletion tells about the backups of a site that are older than the one that was made for
// its deletion, or returns "". That one may be of no use: somebody may have created the site
// by hand on a new server, and deleted it as soon as he saw that it was empty.
func (a *Agent) beforeDeletion(o RestoreOptions, best snapshot, all []snapshot) string {
	var last, oldest snapshot
	for _, snap := range all {
		if snap.Reason != "" || !snap.Time.Before(best.Time) {
			continue
		}
		if last.ID == "" || snap.Time.After(last.Time) {
			last = snap
		}
		if oldest.ID == "" || snap.Time.Before(oldest.Time) {
			oldest = snap
		}
	}
	if best.Reason != api.BackupBeforeDeletion || last.ID == "" {
		return ""
	}
	return fmt.Sprintf("There are older backups of the site: the last one before the deletion is %.8s from %s, the oldest one is from %s. If the site was empty or broken when it was deleted, for example because somebody had created it by hand on a new server, use one of them. To see all, run: %s. To restore one, run this with its ID: %s",
		last.ID, backupTime(last.Time), oldest.Time.UTC().Format("2 Jan 2006"), a.commandFor("backup list", o.Site), a.commandFor("backup restore", o.Site, "--snapshot ID"+o.only()))
}

func backupTime(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04 UTC") }

// findSnapshot returns the snapshot that o means and where it is. It must be one of
// the site: an ID from elsewhere would bring the files of another site.
func (a *Agent) findSnapshot(ctx context.Context, o RestoreOptions, p rpc.Progress) (*repository, snapshot, error) {
	repos, err := a.repositoriesAt(o.Place)
	if err != nil {
		return nil, snapshot{}, err
	}
	var in *repository
	var best snapshot
	var all []snapshot
	var errs []error
	for _, r := range repos {
		_, err := a.probe(ctx, r)
		var snaps []snapshot
		if err == nil {
			snaps, err = a.snapshotsIn(ctx, r, o.Site.String())
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		matching := 0
		for _, snap := range snaps {
			if o.Snapshot != "" && !strings.HasPrefix(snap.ID, o.Snapshot) {
				continue
			}
			matching++
			all = append(all, snap)
			if in == nil || better(snap, best, a.now()) {
				in, best = r, snap
			}
		}
		if o.Snapshot != "" && matching > 1 {
			return nil, snapshot{}, rpc.Conflict(fmt.Sprintf("more than one backup has an ID that starts with %s, give more of it", o.Snapshot))
		}
	}
	if in != nil && o.Snapshot == "" {
		for _, err := range errs {
			p("Warning: a place did not answer, so a newer backup may be there. " + plain(err))
		}
		slices.SortStableFunc(all, func(a, b snapshot) int { return a.Time.Compare(b.Time) })
		for _, warning := range passedOver(best, all, a.now()) {
			p("Warning: " + warning)
		}
		if older := a.beforeDeletion(o, best, all); older != "" {
			p("Warning: this backup was made for the deletion of the site. " + older)
		}
	}
	switch {
	case in != nil:
		return in, best, nil
	case len(errs) > 0:
		return nil, snapshot{}, errors.Join(errs...)
	case o.Snapshot != "":
		return nil, snapshot{}, rpc.Conflict(fmt.Sprintf("there is no backup %s of %s", o.Snapshot, a.called(o.Site)))
	}
	return nil, snapshot{}, rpc.Conflict("there is no backup of " + a.called(o.Site))
}

// limitedBuffer refuses more than limit bytes. It has only Write: with the other methods of a
// bytes.Buffer, such as ReadFrom, which io.Copy prefers, there would be no limit.
type limitedBuffer struct {
	content bytes.Buffer
	limit   int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.content.Len()+len(p) > b.limit {
		return 0, errors.New("it is too large")
	}
	return b.content.Write(p)
}

// readRecord returns the settings in a snapshot. They are checked like those from the
// web process: a repository may have been written by somebody else.
func (a *Agent) readRecord(ctx context.Context, r *repository, snap snapshot, domain ident.Domain) (*siteRecord, error) {
	data := &limitedBuffer{limit: maxRecord}
	err := a.fromSnapshot(ctx, r, []string{snap.ID, sandboxRecord}, func(_ context.Context, in io.Reader) error {
		_, err := io.Copy(data, in)
		return err
	})
	if err != nil {
		return nil, err
	}
	record := new(siteRecord)
	if err := json.Unmarshal(data.content.Bytes(), record); err != nil {
		return nil, fmt.Errorf("the settings in the backup: %w", err)
	}
	// One that is left out could be a restriction for visitors.
	strict := json.NewDecoder(&data.content)
	strict.DisallowUnknownFields()
	if err := strict.Decode(new(siteRecord)); err != nil {
		return nil, rpc.Conflict(fmt.Sprintf("this backup has settings that this version of the panel does not have (%s), update the panel first", strings.TrimPrefix(err.Error(), "json: ")))
	}
	return record, a.checkRecord(record, domain)
}

func (a *Agent) checkRecord(record *siteRecord, domain ident.Domain) error {
	if record.Version != recordVersion {
		return rpc.Conflict(fmt.Sprintf("this backup is from another version of the panel (%d and not %d), update the panel first", record.Version, recordVersion))
	}
	if err := ident.RequireSet(record); err != nil {
		return fmt.Errorf("the settings in the backup: %w", err)
	}
	if record.Spec.Domain != domain {
		return fmt.Errorf("the settings in the backup are those of %s", record.Spec.Domain)
	}
	if err := validate(record.Spec); err != nil {
		return err
	}
	if err := validateCron(api.CronApply{Site: domain, User: record.Spec.User, Jobs: record.CronJobs}); err != nil {
		return err
	}
	if record.Spec.PHP == nil && len(record.Redis) > 0 {
		return errors.New("the settings in the backup have Redis for a site without PHP")
	}
	if err := validateRedis(api.RedisApply{Site: domain, User: record.Spec.User, Instances: record.Redis, Remove: []ident.RedisName{}}); err != nil {
		return err
	}
	if record.Spec.PHP == nil && len(record.Programs) > 0 {
		return errors.New("the settings in the backup have programs for a site without PHP")
	}
	if err := validatePrograms(api.ProgramsApply{Site: domain, User: record.Spec.User, Programs: record.Programs, Remove: []ident.ProgramName{}}); err != nil {
		return err
	}
	if err := validateSSHKeys(api.SSHKeysApply{Site: domain, User: record.Spec.User, Keys: record.SSHKeys}); err != nil {
		return err
	}
	if slices.ContainsFunc(record.Extensions, func(name string) bool { return !extensionName.MatchString(name) }) {
		return errors.New("the settings in the backup have an extension of PHP that is not as it should be")
	}
	seen := map[string]bool{}
	for _, db := range record.Databases {
		if !db.isWhole() || seen[db.Name.String()] {
			return fmt.Errorf("the settings in the backup have a database %s that is not as it should be", db.Name)
		}
		if err := (api.DBCreate{Name: db.Name, User: db.User, Kind: db.Kind}).Check(); err != nil {
			return fmt.Errorf("the settings in the backup: %w", err)
		}
		seen[db.Name.String()] = true
	}
	return nil
}

// errPresent is the answer to RestoreOptions.OnlyMissing.
var errPresent = errors.New("this site is on this server already, so nothing was restored")

// Restore brings back a site, or a part of it, from a backup. A site that is not on
// this server is created with all its settings. If anything fails, the site is as it was.
func (a *Agent) Restore(ctx context.Context, o RestoreOptions, p rpc.Progress) error {
	ctx = telling(ctx, p)
	if err := a.backupsReady(); err != nil {
		return err
	}
	wait := siteLockWait
	if o.NoWait {
		wait = restoreTurn
	}
	releasePlaces, err := a.usePlacesWithin(ctx, wait)
	if err != nil {
		return err
	}
	defer releasePlaces()
	if len(o.Site.String()) > api.MaxSiteDomain {
		return rpc.Invalid("there cannot be such a site")
	}
	state := siteRestoreState{Began: a.now()}
	release, err := a.turnToRestore(ctx, o, p)
	if err == nil {
		defer release()
		a.recordRestore(o.Site, state)
		var known bool
		var restart func()
		if restart, err = a.useMariaDB(ctx, wait); err == nil {
			if known, err = a.exists(specPath(o.Site)); err == nil {
				err = a.restoreSite(ctx, o, state.Began, p)
			}
			restart() // is possible again
		}
		if err == nil { // whoever comes from other addresses gets in at once, and not only after the next look
			if err := a.settleRemote(ctx, func(string) {}); err != nil {
				slog.Warn("the access to databases from other addresses may not be as before the restore yet", "site", o.Site.String(), "error", err)
			}
		}
		if err == nil && !known && !o.NoWait { // the panel takes over the settings of what it restores
			p("If the panel still lists it from before, with other settings, the page of the site says so and offers to use those of the panel again")
		}
		if err == nil && !known {
			// The site is back, whatever comes of the certificate. That needs changeLock to be
			// free, unlike the rest of what creates a site.
			defer a.certifyRestored(ctx, o.Site, p)
		}
		// One that is back for "all" is as in its newest backup already.
		if err == nil && (!o.OnlyMissing || o.Snapshot != "") {
			a.backUpRestored(ctx, o.Site, p)
		}
	} else if a.restoreIsOpen(o.Site) {
		// The record is about that one.
		return nothingRestored(err)
	}
	if errors.Is(err, errPresent) {
		a.forgetRestore(o.Site) // there was none
		return err
	}
	err = nothingRestored(err)
	state.Ended = a.now()
	if err != nil {
		state.Error = plain(err)
	}
	a.recordRestore(o.Site, state)
	return err
}

// backUpRestored starts a backup of a site that was just restored. Until there is one, its newest
// backup is that of the state which was given up, or that of its deletion. The backup waits for the
// lock of the site, and nobody waits for the backup: it can take as long as the restore.
func (a *Agent) backUpRestored(ctx context.Context, domain ident.Domain, p rpc.Progress) {
	// The site may have been deleted a moment ago, which would keep others away, see
	// aboutToBeDeleted.
	if err := a.changeBackupState(func(s *backupState) error {
		for _, place := range s.Places {
			if of, ok := place.Sites[domain.String()]; ok {
				of.LastDeletion = time.Time{}
				place.Sites[domain.String()] = of
			}
		}
		return nil
	}); err != nil {
		slog.Error("it is not recorded that a site is back", "site", domain.String(), "error", err)
	}
	unit := backupUnit("backup", domain)
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{unit})
	if err == nil && !jobRuns(shown[unit]) { // one that runs waits for the same lock
		err = a.startCommand(ctx, unit, false, p, background, "backup", "run", "--first-name="+domain.String())
	}
	if err != nil {
		slog.Error("no backup of a restored site", "site", domain.String(), "error", err)
		p("Warning: the site was restored, but no backup of it as it is now could be started: " + plain(withStderr(err)) + ". Make one yourself: " + a.commandFor("backup run", domain))
		return
	}
	p("A backup of the site as it is now goes on in the background. The tab Backups of the site shows how that went")
}

// certifyRestored gets a certificate for a site that was created from a backup, unless that had
// one that is still good.
func (a *Agent) certifyRestored(ctx context.Context, domain ident.Domain, p rpc.Progress) {
	spec, err := a.loadSpec(specPath(domain))
	if err != nil {
		slog.Error("no certificate for a restored site", "site", domain.String(), "error", err)
	} else if spec != nil {
		a.certifyApplied(ctx, *spec, chosen, p)
	}
}

func nothingRestored(err error) error {
	if _, ok := errors.AsType[*rpc.Error](err); err == nil || ok {
		return err
	}
	return rpc.Failed("nothing was restored: "+plain(err), err)
}

// turnToRestore takes the lock of a site and settles an earlier restore of it.
func (a *Agent) turnToRestore(ctx context.Context, o RestoreOptions, p rpc.Progress) (release func(), err error) {
	limit := siteLockWait
	if o.NoWait {
		limit = restoreTurn
	}
	release, err = a.lockSiteWithin(ctx, o.Site, limit, p)
	if err != nil {
		return nil, err
	}
	if err := a.finishRestore(ctx, o.Site); err != nil {
		release()
		return nil, fmt.Errorf("an earlier restore of the site was cut off and cannot be undone: %w", err)
	}
	return release, nil
}

// restoreIsOpen reports whether another restore of a site goes on or is not undone yet.
func (a *Agent) restoreIsOpen(domain ident.Domain) bool {
	if j, err := a.loadJournal(domain); err != nil || j != nil {
		return true
	}
	state, err := a.loadBackupState()
	if err != nil {
		return true
	}
	last, ok := state.Restores[domain.String()]
	return ok && last.Ended.IsZero()
}

// restoreSite is Restore for a caller with the lock of the site.
func (a *Agent) restoreSite(ctx context.Context, o RestoreOptions, began time.Time, p rpc.Progress) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	acct, exists := accts.Users[ident.DeriveSiteUser(o.Site).String()]
	exists = exists && acct.Domain == o.Site
	if exists && o.OnlyMissing {
		return errPresent
	}
	if !exists && (o.Files || o.Databases) {
		return rpc.Conflict(fmt.Sprintf("%s is not on this server, so all of it has to be restored. Leave out --files and --db", a.called(o.Site)))
	}
	if !o.Files && !o.Databases {
		o.Files, o.Databases = true, true
	}
	if exists {
		if err := a.checkRestorable(ctx, o.Site); err != nil {
			return err
		}
	}

	p("Looking for the backup")
	r, snap, err := a.findSnapshot(ctx, o, p)
	if err != nil {
		return err
	}
	p(fmt.Sprintf("Using the backup %.8s of %s from %s", snap.ID, backupTime(snap.Time), r.title()))
	if snap.Lacking {
		p("Warning: this backup was made when a database of the site was lost, so it lacks that. An earlier one may have it: " + a.commandFor("backup list", o.Site))
	}
	record, err := a.readRecord(ctx, r, snap, o.Site)
	if err != nil {
		return err
	}
	// It would not start at the very end, and not after undoing that either.
	if err := a.checkNginxVersion(); err != nil {
		return err
	}
	if err := a.wakeNginx(ctx, p); err != nil {
		return err
	}
	spec := record.Spec
	if exists {
		if spec, _, err = a.createdSite(o.Site); err != nil {
			return err
		}
	} else {
		// This is only to say so before anything is installed, for example that another site has one
		// of the names by now. What counts is recreateSite, which also has PHP by then.
		early := spec
		early.PHP = nil
		if err := a.checkMissing(ctx, early); err != nil {
			return err
		}
	}
	if problem, err := a.proxyProblem(spec); err != nil {
		return err
	} else if problem != "" {
		return rpc.Conflict("nothing was restored: " + problem)
	}
	passwords := record.Databases
	if !o.Databases {
		record.Databases = nil
	}
	// This is only to say so early. What counts is beginJournal.
	if _, err := a.checkDatabaseNames(ctx, record.Databases, o.Site); err != nil {
		return err
	}
	servers, err := a.missingServers(record.Databases)
	if err != nil {
		return err
	}
	if err := a.needForRestore(o, record, snap, len(servers)); err != nil {
		return err
	}
	for _, s := range servers {
		p("The databases in the backup need " + s.name() + ", which is not on this server yet")
		if err := a.installServer(ctx, s, p); err != nil {
			return rpc.Failed("nothing was restored, because the databases of the site need "+s.name()+": "+plain(err), err)
		}
	}
	if exists && !o.WithoutBackup {
		p("Making a backup of the site as it is now")
		repos, err := a.repositories()
		if err == nil {
			err = a.backUpNow(ctx, o.Site, api.BackupBeforeRestore, repos, p)
		}
		if err != nil {
			return rpc.Failed(fmt.Sprintf("nothing was restored, because the backup of the present state failed: %s\nIf that state can go, root can restore without a backup of it: %s", plain(err), a.commandFor("backup restore", o.Site, fmt.Sprintf("--snapshot %.8s%s", snap.ID, o.only()), "--no-safety-backup")), err)
		}
	}

	j := &restoreJournal{Site: o.Site, Began: began, Phase: phasePreparing, Files: o.Files, EmptyRedis: o.Databases}
	if o.Databases {
		passwords = nil
	}
	if err := a.beginJournal(ctx, j, record.Databases, passwords, p); err != nil {
		return err
	}
	if len(j.Databases) > 0 {
		p("The configuration in the files has the passwords that the databases had then, so they get those again")
	}
	err = a.restore(restoring(ctx, o.Site), r, snap, record, j, !exists, p)
	if err == nil {
		return nil
	}
	p("Undoing what was done so far")
	a.noteFailure(o.Site, plain(err))
	undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTimeout)
	defer cancel()
	created := j.Created
	missing, undoErr := a.settle(undo, o.Site)
	switch {
	case undoErr != nil:
		return rpc.Failed(fmt.Sprintf("%s. The site could not be put back completely; the server tries that again all the time: %s", plain(err), plain(undoErr)), errors.Join(err, undoErr))
	case missing != "":
		return rpc.Failed(fmt.Sprintf("%s. The files and tables of the site are as they were before, but %s. Apply the settings of the site again in the panel once that is solved", plain(err), missing), err)
	case created:
		return rpc.Failed(plain(err)+". Nothing of the site stays on this server, so you can try again", err)
	case !exists:
		return rpc.Failed(plain(err)+". Nothing was restored", err)
	}
	return rpc.Failed(plain(err)+". The site is as it was before", err)
}

// checkRestorable refuses to replace anything of a site that is in between two states.
func (a *Agent) checkRestorable(ctx context.Context, domain ident.Domain) error {
	if _, _, err := a.changingSite(ctx, domain); err != nil {
		return err
	}
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return err
	}
	if kind != "" {
		return rpc.Conflict(errInterrupted.Error())
	}
	// The new files change places with the present ones. And if only the disk is not mounted,
	// they would come to the wrong one.
	if problem, err := a.filesGone(domain); err != nil {
		return err
	} else if problem != "" {
		return rpc.Conflict(problem)
	}
	mounts, err := a.mountsIn(siteHome(domain))
	if err != nil {
		return err
	}
	if len(mounts) > 0 {
		return rpc.Conflict(fmt.Sprintf("%s is a mount point, so the files cannot be replaced; unmount it first", mounts[0]))
	}
	return nil
}

// missingServers returns the servers that these databases need and that are not installed.
func (a *Agent) missingServers(wanted []databaseRecord) (missing []databaseServer, err error) {
	for _, s := range a.databaseServers() {
		if !slices.ContainsFunc(wanted, func(db databaseRecord) bool { return db.Kind == s.kind }) {
			continue
		}
		if there, err := a.isInstalled(s); err != nil {
			return nil, err
		} else if !there {
			missing = append(missing, s)
		}
	}
	return missing, nil
}

// needForRestore refuses to begin if the disks have too little space. servers is how many are installed for it.
func (a *Agent) needForRestore(o RestoreOptions, record *siteRecord, snap snapshot, servers int) error {
	files, dumps := roomOf(record, snap)
	if o.Files {
		if err := a.needSpace(webDir, files); err != nil {
			return err
		}
	}
	if len(record.Databases) > 0 {
		// Indexes take space as well. The old data stays until the end.
		return a.needSpace("/var/lib", 2*dumps+uint64(servers)*serverRoom)
	}
	return nil
}

// roomOf returns how much of a snapshot are files, and dumps of databases.
func roomOf(record *siteRecord, snap snapshot) (files, dumps uint64) {
	for _, db := range record.Databases {
		dumps += uint64(max(0, db.Size))
	}
	files = uint64(max(0, snap.Size))
	return files - min(files, dumps), dumps
}

// passwordsOf returns what is to happen to the databases of a site if only its files
// are restored: their content stays, but the application only knows the old password.
func (a *Agent) passwordsOf(before []databaseRecord, site ident.Domain) (changes []*restoredDatabase, needed []reservedDatabase, err error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, nil, err
	}
	for _, db := range before {
		if now, ok := dbs.Databases[db.Name.String()]; ok && now.Site == site && now.User == db.User && now.Kind == db.Kind && now.Complete {
			changes = append(changes, &restoredDatabase{Name: db.Name, User: db.User, Kind: db.Kind, Hash: db.Hash, PasswordOnly: true})
			needed = append(needed, reservedDatabase{Name: db.Name, User: db.User, Kind: db.Kind, ID: now.ID})
		}
	}
	return changes, needed, nil
}

// beginJournal begins a restore of these databases, or only of these passwords. From here on
// they are reserved.
func (a *Agent) beginJournal(ctx context.Context, j *restoreJournal, wanted, passwords []databaseRecord, p rpc.Progress) error {
	// It is settled, but maybe not everything of it could be deleted, and this is the only
	// record of that. The lock of the site is enough for this, which can take long.
	if left, err := a.loadJournal(j.Site); err != nil {
		return err
	} else if left != nil {
		if left.unsettled() {
			return errors.New("an earlier restore of the site is not undone yet")
		}
		if err := a.cleanUpRestore(ctx, left); err != nil {
			return fmt.Errorf("the leftovers of an earlier restore cannot be deleted: %w", err)
		}
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return fmt.Errorf("another command is changing this server: %w", err)
	}
	defer release()
	if len(passwords) > 0 {
		j.Databases, j.Reserved, err = a.passwordsOf(passwords, j.Site)
	} else {
		j.Reserved, err = a.checkDatabaseNames(ctx, wanted, j.Site)
	}
	if err != nil {
		return err
	}
	dir := journalDir(j.Site)
	if err := os.RemoveAll(a.at(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(a.at(dir), 0o700); err != nil {
		return err
	}
	return a.saveJournal(j)
}

// restore does the work after everything was checked. create says that the site was not on
// this server. The caller undoes it if it fails.
func (a *Agent) restore(ctx context.Context, r *repository, snap snapshot, record *siteRecord, j *restoreJournal, create bool, p rpc.Progress) error {
	if create {
		if err := a.recreateSite(ctx, record, j, p); err != nil {
			return err
		}
	}
	_, uid, err := a.createdSite(j.Site)
	if err != nil {
		return err
	}
	if err := a.fetchAll(ctx, r, snap, record, j, uid, p); err != nil {
		return err
	}
	if err := a.replace(ctx, record, j, p); err != nil {
		return err
	}
	// From here on nothing can go wrong for the site, and nobody has to wait any more.
	// Leftovers go later if not now: KeepRestores finds the journal.
	if err := a.cleanUpRestore(ctx, j); err != nil {
		slog.Error("the previous state of a restored site is not deleted yet", "site", j.Site.String(), "error", err)
	}
	p("The site was restored")
	return nil
}

// replace puts everything that was fetched in place.
func (a *Agent) replace(ctx context.Context, record *siteRecord, j *restoreJournal, p rpc.Progress) error {
	// If this restore gets no further, undo starts them again.
	if err := a.quietPrograms(ctx, j.Site, p); ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		slog.Warn("the programs of a site get no time to finish", "site", j.Site.String(), "error", err)
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return fmt.Errorf("another command is changing this server: %w", err)
	}
	defer release()
	defer a.begin(j.Site)()
	// Its settings may have changed since, which is no problem, but it must be there.
	spec, uid, err := a.createdSite(j.Site)
	if err != nil {
		return err
	}
	// Until here nothing has changed, and if this refuses, nothing will.
	if err := a.checkStillReserved(ctx, j); err != nil {
		return err
	}
	j.Phase = phaseReplacing
	if err := a.saveJournal(j); err != nil {
		return err
	}
	p("Stopping the site for a moment")
	if err := a.stopSite(ctx, spec, uid); err != nil {
		return fmt.Errorf("the site could not be stopped: %w", err)
	}
	if j.NewPostgres != 0 {
		p("Putting the new PostgreSQL in place")
	}
	if err := a.replacePostgres(ctx, j); err != nil {
		return fmt.Errorf("PostgreSQL could not be replaced: %w", err)
	}
	if err := a.replacePasswords(ctx, j, p); err != nil {
		return fmt.Errorf("the earlier passwords of the databases in PostgreSQL could not be set: %w", err)
	}
	for _, db := range j.Databases {
		if db.Kind == api.PostgreSQL {
			continue
		}
		if db.PasswordOnly {
			p("Setting the earlier password of the database " + db.Name.String())
		} else {
			p("Putting the database " + db.Name.String() + " in place")
		}
		if err := a.replaceDatabase(ctx, j, db); err != nil {
			return fmt.Errorf("the database %s could not be replaced: %w", db.Name, err)
		}
	}
	if j.Files {
		p("Putting the files in place")
		if err := a.exchangeFiles(ctx, j); err != nil {
			return fmt.Errorf("the files could not be replaced: %w", err)
		}
	}
	if j.EmptyRedis {
		if some, err := a.emptyRedis(ctx, spec.User.String()); err != nil {
			return fmt.Errorf("Redis could not be emptied: %w", err)
		} else if some {
			p("Redis starts empty, because what it had belongs to the databases before")
		}
	}
	p("Starting the site")
	if err := a.startSite(ctx, spec); err != nil {
		return fmt.Errorf("the site does not start with what was restored: %w", err)
	}
	if j.NewPostgres != 0 {
		if _, err := a.wakePostgres(ctx, j.Site); err != nil {
			return fmt.Errorf("PostgreSQL of the site does not start with what was restored: %w", err)
		}
	}
	if j.Created {
		if err := a.recreateLists(ctx, record, p); err != nil {
			return err
		}
	}
	j.Phase = phaseDone
	return a.saveJournal(j)
}

// checkMissing is checkState for a site that was not on this server when its restore began.
func (a *Agent) checkMissing(ctx context.Context, spec api.SiteSpec) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	if _, ok := accts.Users[spec.User.String()]; ok {
		return rpc.Conflict(spec.Name().String() + " was created in the meantime")
	}
	return a.checkState(ctx, spec, accts)
}

// recreateSite creates a site that is not on this server from its backup, without its
// content, Redis, cron jobs, programs and SSH keys.
func (a *Agent) recreateSite(ctx context.Context, record *siteRecord, j *restoreJournal, p rpc.Progress) error {
	spec := record.Spec
	if err := a.missRedis(ctx, record, p); err != nil {
		return err
	}
	if spec.PHP != nil {
		taking, done, err := a.takeVersion(ctx, spec.PHP.Version, p)
		if err != nil {
			return err
		}
		defer done() // the site is there then, or is not
		ctx = taking
		if err := a.checkInstalled(spec.PHP.Version); err != nil {
			if _, ok := errors.AsType[*rpc.Error](err); !ok {
				return err
			}
			if _, err := a.installPHP(ctx, api.PHPRef{Version: spec.PHP.Version}, p); err != nil {
				return err
			}
		}
		a.restoreExtensions(ctx, spec.PHP.Version, record.Extensions, p)
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return fmt.Errorf("another command is changing this server: %w", err)
	}
	defer release()
	if err := a.checkMissing(ctx, spec); err != nil {
		return err
	}
	// Only now is it certain that whatever has this name from here on comes from this
	// restore. checkRestored keeps others away from it.
	j.Created = true
	if err := a.saveJournal(j); err != nil {
		return err
	}
	// Before the site, which then uses them from the start.
	dir := filepath.Join(tlsDir, spec.Domain.String())
	if err := a.ensureDir(dir, 0o700, 0, 0); err != nil {
		return err
	}
	for _, name := range certificateNames {
		if data := record.Certificates[name]; leafOf([]byte(data)) != nil {
			if err := a.writeFile(file{path: filepath.Join(dir, name), data: []byte(data), mode: 0o600}); err != nil {
				return err
			}
		}
	}
	p("Creating the site")
	if exceptions := spec.Network.Texts(); len(exceptions) > 0 {
		p("The site has the exceptions from its backup and also reaches " + strings.Join(exceptions, "; ") + ". If this is another server than then, check that these still lead to what the site needs")
	}
	_, err = a.applySite(ctx, spec, p)
	return err
}

// wakeNginx is startNginx for a caller without changeLock.
func (a *Agent) wakeNginx(ctx context.Context, p rpc.Progress) error {
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return fmt.Errorf("another command is changing this server: %w", err)
	}
	defer release()
	return a.startNginx(ctx, p)
}

// recreateLists brings back the Redis, the cron jobs, the programs and SSH keys of a site that was created
// anew. The caller has changeLock.
func (a *Agent) recreateLists(ctx context.Context, record *siteRecord, p rpc.Progress) error {
	domain, user := record.Spec.Domain, record.Spec.User
	a.recreateRedis(ctx, record, p) // before the jobs, which can need it
	if len(record.CronJobs) > 0 {
		if _, err := a.applyCron(ctx, api.CronApply{Site: domain, User: user, Jobs: record.CronJobs, Remove: []int64{}}, p); err != nil {
			return err
		}
	}
	if err := a.recreatePrograms(ctx, record, p); err != nil {
		return err
	}
	if len(record.SSHKeys) == 0 {
		return nil
	}
	if _, err := a.applySSHKeys(ctx, api.SSHKeysApply{Site: domain, User: user, Keys: record.SSHKeys, Remove: []string{}}, p); err != nil {
		// The SSH server of this machine may need something first. That is no reason to
		// go without the site. The site has no shell then.
		slog.Error("the SSH access of a restored site is not set up", "site", domain.String(), "error", err)
		next := "The keys are stored, so apply them again in the panel once that is solved"
		if kept := a.keepSSHKeys(user.String(), record.SSHKeys); kept != nil {
			slog.Error("the SSH keys of a restored site are lost", "site", domain.String(), "error", kept)
			next = "Add the keys again in the panel once that is solved"
		}
		p("Warning: nobody can log in to the site over SSH yet: " + strings.TrimSuffix(plain(err), ".") + ". " + next)
	}
	return nil
}

// keepSSHKeys stores keys that cannot be used yet. Their file is the only record of them, and
// it lets nobody in as long as the site has no shell.
func (a *Agent) keepSSHKeys(user string, keys []api.SSHKey) error {
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	if problem, err := a.keyDirProblem(); err != nil || problem != "" {
		return errors.Join(err, errors.New(problem))
	}
	if ok, err := a.exists(sshKeyDir); err != nil {
		return err
	} else if !ok {
		if err := a.ensureDir(sshKeyDir, 0o711, 0, 0); err != nil {
			return err
		}
	}
	return a.writeFile(sshKeysFile(user, accts.Users[user].UID, keys, nil))
}

// fetchFiles extracts the files of a snapshot next to the site, with the rights of the
// site.
func (a *Agent) fetchFiles(ctx context.Context, r *repository, snap snapshot, j *restoreJournal, uid int) error {
	webGID, err := a.webGID()
	if err != nil {
		return err
	}
	dir := newFiles(j.Site)
	if err := a.removeNewFiles(ctx, j.Site); err != nil {
		return err
	}
	// The site must get in, and nobody can list what is there.
	for _, parent := range []string{filesParent, filepath.Dir(dir)} {
		if err := a.ensureDir(parent, 0o711, 0, 0); err != nil {
			return err
		}
	}
	if err := a.ensureDir(dir, 0o710, uid, webGID); err != nil {
		return err
	}
	info, err := os.Lstat(a.at(dir))
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: inode unknown", dir)
	}
	j.NewFiles = st.Ino
	if err := a.saveJournal(j); err != nil {
		return err
	}
	site, err := sysrun.NewSiteFS(a.run, dir, sysrun.Cred{UID: uint32(uid), GID: uint32(uid)})
	if err != nil {
		return err
	}
	watched, stop := a.watchSpace(ctx, reserve, webDir)
	defer stop()
	if err := a.fromSnapshot(watched, r, []string{"--archive", "tar", snap.ID + ":" + sandboxFiles, "/"}, site.Extract); err != nil {
		return spaceError(watched, err)
	}
	// All of it has to be on the disk before the old files go.
	return a.syncFiles(ctx)
}

// syncFiles writes everything on the file system of the sites to the disk.
func (a *Agent) syncFiles(ctx context.Context) error {
	_, err := a.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/sync", Args: []string{"--file-system", webDir}})
	return withStderr(err)
}

func (a *Agent) removeNewFiles(ctx context.Context, domain ident.Domain) error {
	dir := filepath.Dir(newFiles(domain))
	if ok, err := a.exists(dir); err != nil || !ok {
		return err
	}
	// Nobody else may get in from here on.
	if err := os.Chmod(a.at(dir), 0o700); err != nil {
		return err
	}
	return a.removeTree(ctx, dir)
}

// stopSite ends everything that uses the files and databases of a site, its Redis and its PostgreSQL. PHP, cron jobs, programs
// and SSH sessions see the directory that was there when they began, so none may go on
// with it. The caller has changeLock.
func (a *Agent) stopSite(ctx context.Context, spec api.SiteSpec, uid int) error {
	user := spec.User.String()
	// Without its table, cron starts nothing any more.
	if err := a.remove(cronTablePath(user)); err != nil {
		return err
	}
	jobs, err := a.jobUnits(user)
	if err != nil {
		return err
	}
	runs, err := a.settledRuns(ctx, user, jobs)
	if err != nil {
		return err
	}
	var units []string
	for _, unit := range []string{fpmUnit(user) + ".socket", fpmUnit(user) + ".service"} {
		if ok, err := a.exists(filepath.Join(unitDir, unit)); err != nil {
			return err
		} else if ok {
			units = append(units, unit)
		}
	}
	// Otherwise systemd would start it again as soon as killAll has ended it, and it could lose what it
	// had for longer than a second.
	instances, err := a.redisUnitsOf(user)
	if err != nil {
		return err
	}
	if there, err := a.exists(postgresUnitPath(user)); err != nil {
		return err
	} else if there {
		instances = append(instances, postgresUnit(user))
	}
	// They have had their time in quietPrograms, or were only started by a restore that is undone. Before the
	// others, which they use.
	programs, err := a.programUnitsOf(user)
	if err != nil {
		return err
	}
	if err := a.killPrograms(ctx, programs...); err != nil {
		return err
	}
	// If the power fails before all is in place, they must not start with the server: they would begin to work
	// with half of it at once. startSite enables them again.
	if len(programs) > 0 {
		if err := a.systemctl(ctx, append([]string{"disable"}, programs...)...); err != nil {
			return err
		}
	}
	units = append(units, slices.Concat(runs, instances)...)
	if len(units) > 0 {
		if err := a.stopUnits(ctx, units...); err != nil {
			return err
		}
	}
	for _, job := range jobs {
		a.forgetStopped(ctx, user, job)
	}
	if err := a.endSSHSessions(ctx, user, uid); err != nil {
		slog.Warn("the SSH sessions of a site did not end", "user", user, "error", err)
	}
	return a.killAll(ctx, uid)
}

// startSite is the opposite of stopSite.
func (a *Agent) startSite(ctx context.Context, spec api.SiteSpec) error {
	// Before PHP, which needs it. If that does not work, applySite tries it again and says why.
	for _, name := range ident.RedisNames() {
		if ok, err := a.exists(redisUnitPath(spec.User.String(), name)); err != nil || !ok {
			continue
		}
		if ready, err := a.startRedis(ctx, spec.User.String(), name, "start", redisPatience); err != nil || !ready {
			slog.Warn("Redis is not ready before the rest of a site", "site", spec.Domain.String(), "instance", name.String(), "error", err)
		}
	}
	if there, err := a.exists(postgresUnitPath(spec.User.String())); err == nil && there {
		if ready, err := a.startInstance(ctx, postgresUnit(spec.User.String()), "PostgreSQL", "start", postgresPatience); err != nil || !ready {
			slog.Warn("PostgreSQL is not ready before the rest of a site", "site", spec.Domain.String(), "error", err)
		}
	}
	_, err := a.applySite(ctx, spec, func(string) {})
	return err
}

// settle brings a site whose restore has not ended into one of the two states: the new
// one if everything was in place, otherwise the old one. It can be repeated, which is
// necessary as long as it returns an error: then not everything is back yet, because
// something was in the way that has nothing to do with the site, such as MariaDB that does
// not run. PHP, cron jobs and SSH sessions stay off that long, or the files would run on the
// tables of another time. Only nginx goes on, with static files. The caller has the lock of
// the site.
//
// missing is what the old state lacks nevertheless, if anything, because it was refused.
// That is no reason to go on trying: nobody could change, restore or delete the site
// meanwhile. The site is marked instead, so that the panel says why and offers to apply it
// again.
func (a *Agent) settle(ctx context.Context, domain ident.Domain) (missing string, err error) {
	j, err := a.loadJournal(domain)
	if err != nil || j == nil {
		return "", err
	}
	a.dropCopy(domain) // the rest can take long
	if kind, err := a.unfinished(domain.String()); err != nil {
		return "", err
	} else if kind == markDelete && !j.Created {
		return "", nil // root has begun to delete the site, and repeating that cleans up
	}
	ctx = restoring(ctx, domain)
	if j.Phase != phaseDone {
		if err := a.undo(ctx, j); err != nil {
			return "", err
		}
	}
	// Before the cleanup, at whose end nobody knows any more what has happened.
	a.recordOutcome(j)
	if err := a.cleanUpRestore(ctx, j); err != nil {
		slog.Error("leftovers of a restore are not deleted yet", "site", domain.String(), "error", err)
	}
	return j.Missing, nil
}

// noteFailure stores why a restore has to be undone, for the case that somebody else does
// that later.
func (a *Agent) noteFailure(domain ident.Domain, reason string) {
	// Not the copy of the caller, which can be ahead of what is on the disk.
	j, err := a.loadJournal(domain)
	if err == nil && j != nil {
		j.Failure = reason
		err = a.saveJournal(j)
	}
	if err != nil {
		slog.Error("the reason why a restore has failed is not stored", "site", domain.String(), "error", err)
	}
}

func (a *Agent) undo(ctx context.Context, j *restoreJournal) error {
	release, err := a.acquireWithin(ctx, changeLock, operationWait)
	if err != nil {
		return err
	}
	defer release()
	switch {
	case j.Created:
		if kind, err := a.unfinished(j.Site.String()); err != nil {
			return err
		} else if kind != markDelete { // a deletion that was cut off can have taken it already
			if err := a.putBackPostgres(ctx, j); err != nil {
				return fmt.Errorf("PostgreSQL: %w", err)
			}
		}
		// Its databases are the new ones, which go with it, unless it is not certain that they
		// are.
		for _, db := range j.Databases {
			if db.Created && !db.Own && db.Kind != api.PostgreSQL { // the other ones go with the site
				if err := a.removeCreated(ctx, j, db); err != nil {
					return fmt.Errorf("the database %s: %w", db.Name, err)
				}
			}
		}
		if err := a.removeSite(ctx, j.Site, func(string) {}); err != nil {
			return err
		}
		// If there was no account yet, these are left.
		if err := os.RemoveAll(a.at(filepath.Dir(certificatePath(j.Site)))); err != nil {
			return err
		}
	case j.Phase == phaseReplacing:
		if j.Missing, err = a.putBack(ctx, j); err != nil {
			return err
		}
	default:
		// Nothing has changed yet, but for what replace begins with.
		if err := a.wakePrograms(ctx, j.Site); err != nil {
			slog.Error("the programs of a site that was not restored do not start again", "site", j.Site.String(), "error", err)
		}
	}
	j.Phase, j.Undone = phaseDone, true
	return a.saveJournal(j)
}

// putBack undoes replace. The caller has changeLock.
func (a *Agent) putBack(ctx context.Context, j *restoreJournal) (missing string, err error) {
	defer a.begin(j.Site)()
	spec, uid, err := a.createdSite(j.Site)
	if err != nil {
		return "", err
	}
	var problems []string
	if err := a.stopSite(ctx, spec, uid); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		// PHP that still runs has the directory that is about to be deleted. With this mark,
		// applying the site restarts it.
		if err := a.mark(j.Site.String(), markApply); err != nil {
			return "", err
		}
		problems = append(problems, "the site did not stop: "+plain(err))
	}
	// Each by itself: nothing keeps the files away because of a database.
	err = errors.Join(a.putBackFiles(ctx, j), a.returnRedis(ctx, spec.User.String()))
	if pgErr := cmp.Or(a.putBackPostgres(ctx, j), a.putBackPasswords(ctx, j)); pgErr != nil {
		err = errors.Join(err, fmt.Errorf("PostgreSQL: %w", pgErr))
	}
	for _, db := range slices.Backward(j.Databases) {
		if dbErr := a.putBackDatabase(ctx, j, db); dbErr != nil {
			err = errors.Join(err, fmt.Errorf("the database %s: %w", db.Name, dbErr))
		}
	}
	if err != nil {
		return "", err
	}
	refused := map[*restoredDatabase]error{}
	for _, db := range j.Databases {
		reason, err := a.putBackDefinitions(ctx, j, db)
		if err != nil {
			return "", fmt.Errorf("the views, triggers and routines of the database %s: %w", db.Name, err)
		}
		if reason != nil {
			refused[db] = reason
		}
	}
	if err := a.startSite(ctx, spec); err != nil {
		if a.goingDown(ctx) {
			return "", err
		}
		problems = append(problems, "the site does not start: "+plain(err))
	}
	// Last, because an attempt that is repeated still needs the files.
	for _, db := range j.Databases {
		if lost := db.lostPassword(); lost != "" {
			problems = append(problems, lost)
		}
		if refused[db] == nil {
			continue
		}
		advice, err := a.keepDefinitions(j, db, refused[db])
		if err != nil {
			return "", err
		}
		problems = append(problems, advice)
	}
	if len(problems) == 0 {
		return "", nil
	}
	missing = strings.Join(problems, "; ")
	slog.Error("a restore was undone, but not everything is as before", "site", j.Site.String(), "problems", missing)
	return missing, a.markRepair(j.Site, missing)
}

// goingDown reports whether this process or the server is about to end, so that a failure
// says nothing about the site.
func (a *Agent) goingDown(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	// It fails for every state but "running", and prints it nevertheless.
	res, _ := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"is-system-running"}})
	return strings.TrimSpace(res.Stdout) == "stopping"
}

// repairPath has the reason why a site has to be applied again. No domain has a colon, and
// api.MaxSiteDomain leaves room for this prefix.
func repairPath(domain ident.Domain) string { return markerPath("why:" + domain.String()) }

// markRepair makes the panel offer to apply a site again, and say why.
func (a *Agent) markRepair(domain ident.Domain, reason string) error {
	if err := a.writeFile(file{path: repairPath(domain), data: []byte(reason), mode: 0o600}); err != nil {
		return err
	}
	return a.mark(domain.String(), markApply)
}

// putBackFiles undoes the exchange, if there was one.
func (a *Agent) putBackFiles(ctx context.Context, j *restoreJournal) error {
	if j.NewFiles == 0 {
		return nil
	}
	isNew := func(path string) (new, exists bool, err error) { return a.isInode(path, j.NewFiles) }
	new, here, err := isNew(siteHome(j.Site))
	switch {
	case err != nil:
		return err
	case new:
		return a.exchangeFiles(ctx, j)
	case here:
		return nil
	}
	// Somebody has taken the directory away meanwhile. The previous one may be next to it.
	new, left, err := isNew(newFiles(j.Site))
	if err != nil || new {
		return err
	}
	if !left {
		// Or the disk with both is not mounted yet, after a start of the server.
		if there, err := a.exists(filepath.Dir(newFiles(j.Site))); err != nil || there {
			return err
		}
		return fmt.Errorf("neither the previous files nor those of the backup are there. Is the disk with %s not mounted?", webDir)
	}
	if err := os.Rename(a.at(newFiles(j.Site)), a.at(siteHome(j.Site))); err != nil {
		return err
	}
	return a.syncFiles(ctx)
}

// exchangeFiles makes the new and the present directory of a site change places. That is on
// the disk before the journal goes on, or after a power failure the wrong one could be
// deleted.
func (a *Agent) exchangeFiles(ctx context.Context, j *restoreJournal) error {
	if err := a.exchange(newFiles(j.Site), siteHome(j.Site)); err != nil {
		return err
	}
	return a.syncFiles(ctx)
}

// exchange makes two directories change places in one step.
func (a *Agent) exchange(one, other string) error {
	return exchangePaths(a.at(one), a.at(other))
}

// cleanUpRestore deletes what a restore no longer needs: the new state if it was
// undone, the old one if it is done. The journal goes last.
func (a *Agent) cleanUpRestore(ctx context.Context, j *restoreJournal) error {
	for _, db := range j.Databases {
		if err := a.dropRestoreDatabases(ctx, db); err != nil {
			return err
		}
	}
	if j.Files {
		if err := a.removeNewFiles(ctx, j.Site); err != nil {
			return err
		}
	}
	if err := a.dropImport(ctx, ident.DeriveSiteUser(j.Site).String()); err != nil {
		return err
	}
	if err := a.dropRedisAside(ctx, ident.DeriveSiteUser(j.Site).String()); err != nil {
		return err
	}
	if err := a.removeCopy(j.Site); err != nil {
		return err
	}
	return os.RemoveAll(a.at(journalDir(j.Site)))
}

// finishRestore settles a restore that was cut off. The caller has the lock of the
// site, so no restore is running.
func (a *Agent) finishRestore(ctx context.Context, domain ident.Domain) error {
	j, err := a.loadJournal(domain)
	if err != nil || j == nil {
		return err
	}
	// If MariaDB is being restarted, this begins nevertheless: what the site runs has to stop now,
	// and the rest is tried again until it succeeds.
	if release, err := a.useMariaDB(ctx, lockPoll); err == nil {
		defer release()
	}
	slog.Warn("a restore was cut off", "site", domain.String(), "phase", j.Phase)
	_, err = a.settle(ctx, domain)
	return err
}

// recordRestore notes how the last restore of a site goes, which is all that the panel can
// tell if nobody waits for the end. Of a site that is not here, only a failure is of interest.
func (a *Agent) recordRestore(domain ident.Domain, result siteRestoreState) {
	domains, err := a.siteDomains()
	result.Gone = err == nil && !slices.Contains(domains, domain)
	if err == nil && (!result.Gone || result.Error != "") {
		err = a.changeBackupState(func(s *backupState) error {
			if s.Restores == nil {
				s.Restores = map[string]siteRestoreState{}
			}
			maps.DeleteFunc(s.Restores, func(_ string, r siteRestoreState) bool { return r.Gone && a.now().Sub(r.Ended) > keepFailures })
			s.Restores[domain.String()] = result
			return nil
		})
	}
	if err != nil {
		slog.Error("the state of a restore is not recorded", "site", domain.String(), "error", err)
	}
}

// recordOutcome notes how a restore went that is over. Whoever has begun it may not be there
// any more, or may have given up before it could be undone.
func (a *Agent) recordOutcome(j *restoreJournal) {
	outcome := ""
	if j.Undone {
		outcome = cmp.Or(j.Failure, "it was cut off")
		if j.Created {
			outcome += ". Nothing of the site stays on this server"
		} else if j.Missing == "" {
			outcome += ". The site is as it was before"
		} else {
			outcome += ". The files and tables of the site are as they were before, but " + j.Missing
		}
	}
	state, err := a.loadBackupState()
	if err != nil {
		return // changing it would start it anew
	}
	last := state.Restores[j.Site.String()]
	if last.Ended.IsZero() || last.Error != outcome || !last.Began.Equal(j.Began) {
		a.recordRestore(j.Site, siteRestoreState{Began: j.Began, Ended: a.now(), Error: outcome})
	}
}

// forgetRestore is for a site that is gone. Another one may get its name.
func (a *Agent) forgetRestore(domain ident.Domain) {
	state, err := a.loadBackupState()
	if err != nil {
		return
	}
	if _, ok := state.Restores[domain.String()]; !ok {
		return
	}
	if err := a.changeBackupState(func(s *backupState) error {
		delete(s.Restores, domain.String())
		return nil
	}); err != nil {
		slog.Error("the last restore of a deleted site is still recorded", "site", domain.String(), "error", err)
	}
}

// KeepRestores settles restores that were cut off, for example because the server lost
// power, until ctx ends. It looks right after the start of the agent and then all the
// time, because a restore is a process of its own that can also be killed alone.
func (a *Agent) KeepRestores(ctx context.Context) {
	for {
		if err := a.finishRestores(ctx); err != nil && ctx.Err() == nil {
			slog.Error("a restore that was cut off is not undone yet", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(keepRestoresEvery):
		}
	}
}

// finishUnlessRunning is finishRestore, but leaves a restore alone that is going on.
func (a *Agent) finishUnlessRunning(ctx context.Context, domain ident.Domain) error {
	release, err := a.acquireWithin(ctx, siteLock(domain), lockPoll)
	if err != nil {
		return nil
	}
	defer release()
	return a.finishRestore(ctx, domain)
}

func (a *Agent) finishRestores(ctx context.Context) error {
	paths, err := a.journals()
	if err != nil {
		return err
	}
	var errs []error
	for _, path := range paths {
		j, err := a.readJournal(path)
		if err == nil && j != nil {
			err = a.finishUnlessRunning(ctx, j.Site)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// halfRestored reports whether a site is only there because a restore has begun to create it.
// Undoing that, which every restore does first, removes it again.
func (a *Agent) halfRestored(domain ident.Domain) bool {
	j, err := a.loadJournal(domain)
	return err == nil && j != nil && j.Created && j.unsettled()
}

// named is what a site was called in a backup, for one that is not here. The commands and the list of the backups have its first name.
func named(snap SiteSnapshot) string {
	first := snap.Site.String()
	if snap.Name == "" || snap.Name == first {
		return first
	}
	return snap.Name + " (created as " + first + ")"
}

// RestoreAll restores every site that has a backup in a place and is not on this
// server, and returns those that are back now, also with an error. Sites that were deleted on
// purpose stay away.
func (a *Agent) RestoreAll(ctx context.Context, place string, p rpc.Progress) (restored []ident.Domain, err error) {
	release, err := a.usePlaces(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	snaps, _, silent := a.Snapshots(ctx, nil, place)
	if silent != nil {
		if len(snaps) == 0 {
			return nil, silent
		}
		p("Warning: " + plain(silent) + ". Sites and newer backups may be missing below")
	}
	last, all := map[string]SiteSnapshot{}, map[string][]snapshot{}
	for _, snap := range snaps {
		name := snap.Site.String()
		all[name] = append(all[name], fromShown(snap))
		if other, ok := last[name]; !ok || better(fromShown(snap), fromShown(other), a.now()) {
			last[name] = snap
		}
	}
	here, err := a.siteDomains()
	if err != nil {
		return nil, err
	}
	from := "" // or the command for one site would take a newer backup of a place that was left out here
	if place != "" {
		from = "--from " + place
	}
	present, deleted := 0, 0
	var failed []string
	var reasons []error
	for _, host := range slices.Sorted(maps.Keys(last)) {
		domain := last[host].Site
		p("")
		switch {
		case slices.Contains(here, domain) && !a.halfRestored(domain):
			p(a.called(domain) + ": is on this server already and stays as it is")
			present++
			continue
		case last[host].Reason == api.BackupBeforeDeletion:
			// The deletion may not have come to its end.
			p(fmt.Sprintf("%s: stays away, because its last backup of %s was made for its deletion. To restore it nevertheless, run: %s", named(last[host]), last[host].Time.Format("2 Jan 2006"), a.commandFor("backup restore", domain, from)))
			if older := a.beforeDeletion(RestoreOptions{Site: domain}, fromShown(last[host]), all[host]); older != "" {
				p(older)
			}
			deleted++
			continue
		}
		p(named(last[host]) + ":")
		if err := a.Restore(ctx, RestoreOptions{Site: domain, Place: last[host].Place, OnlyMissing: true}, p); err != nil {
			if ctx.Err() != nil {
				return restored, err
			}
			if errors.Is(err, errPresent) {
				p("Somebody has created it meanwhile, so it stays as it is")
				present++
				continue
			}
			p("Failed: " + plain(err))
			failed = append(failed, named(last[host]))
			reasons = append(reasons, err)
			continue
		}
		restored = append(restored, domain)
	}
	p("")
	p(counted(len(restored), "site") + map[bool]string{true: " was", false: " were"}[len(restored) == 1] + " restored")
	var problems []string
	if len(failed) > 0 {
		problems = append(problems, fmt.Sprintf("these sites were not restored: %s. The first reason: %s", strings.Join(failed, ", "), plain(reasons[0])))
	}
	if silent != nil {
		problems = append(problems, "not every place has answered, so sites may be missing. Run this again once it does: "+plain(silent))
	}
	// Whoever recovers a server must not take an empty or mistyped place for a success. If all
	// are here, there was nothing to do.
	if len(problems) == 0 && len(restored)+present == 0 {
		problems = append(problems, a.nothingThere(place, deleted))
	}
	if len(problems) > 0 {
		return restored, errors.New(strings.Join(problems, "\n"))
	}
	return restored, nil
}

// nothingThere says why there was no site to restore.
func (a *Agent) nothingThere(place string, deleted int) string {
	if deleted > 0 {
		return "every site with a backup was about to be deleted then, so none was restored. To restore one nevertheless, say which one with --first-name"
	}
	var where []string
	repos, err := a.repositoriesAt(place)
	if err != nil {
		return plain(err)
	}
	for _, r := range repos {
		at := localRepository
		if r.remote != nil {
			at = r.address()
		}
		where = append(where, r.title()+" at "+at)
	}
	text := "there is no backup of any site in " + strings.Join(where, " and in ") + ". If you expected some, this is not the place where they are"
	if place != api.BackupLocal {
		text += ". Look at the bucket and the directory with your storage provider, and run \"sudo simple-panel backup setup\" again with the right ones"
	}
	return text
}

func fromShown(s SiteSnapshot) snapshot { return snapshot{ID: s.ID, Time: s.Time, Reason: s.Reason} }
