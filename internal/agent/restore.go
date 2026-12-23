package agent

import (
	"bytes"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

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
)

// The phases of a restore.
const (
	phasePreparing = "preparing" // the site is as it was
	phaseReplacing = "replacing" // some of it may be new
	phaseDone      = "done"      // all of it is new, only leftovers remain
)

// restoreJournal is in a directory of its own for each site, with the definitions of
// the databases before and after, see restoredb.go.
type restoreJournal struct {
	Site  ident.Domain
	Phase string
	// Created: the site was not on this server before, so undoing removes it.
	Created   bool
	Files     bool
	NewFiles  uint64 // the inode of the new directory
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
	j := new(restoreJournal)
	ok, err := a.readJSON(filepath.Join(journalDir(domain), journalFile), j)
	if err != nil || !ok {
		return nil, err
	}
	return j, nil
}

func (a *Agent) saveJournal(j *restoreJournal) error {
	return a.writeJSON(filepath.Join(journalDir(j.Site), journalFile), j)
}

// checkRestored refuses to change a site whose restore was cut off. The command that
// restores it may do that.
func (a *Agent) checkRestored(domain ident.Domain) error {
	if a.restoringNow() == domain {
		return nil
	}
	j, err := a.loadJournal(domain)
	if err == nil && j != nil && j.Phase != phasePreparing {
		return rpc.Conflict(fmt.Sprintf("a restore of %s has not ended, or was cut off; then it is undone within a few minutes. Try again after that", domain))
	}
	return err
}

// setRestoring lets this process change a site that is being restored, until end is
// called.
func (a *Agent) setRestoring(domain ident.Domain) (end func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.restoring
	a.restoring = domain
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.restoring = before
	}
}

func (a *Agent) restoringNow() ident.Domain {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.restoring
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
}

// SiteSnapshot is a snapshot of a site.
type SiteSnapshot struct {
	Site ident.Domain
	api.BackupSnapshot
}

// Snapshots returns the snapshots of a site, or of all if it is nil, in one place or
// in all if that is empty. It asks the repositories, and returns what it got together
// with the reasons why some gave no answer.
func (a *Agent) Snapshots(ctx context.Context, site *ident.Domain, place string) ([]SiteSnapshot, error) {
	repos, err := a.repositoriesAt(place)
	if err != nil {
		return nil, err
	}
	host := ""
	if site != nil {
		host = site.String()
	}
	var all []SiteSnapshot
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
		for _, snap := range snaps {
			domain, err := ident.ParseDomain(snap.Host)
			if err != nil {
				continue // that of the panel
			}
			all = append(all, SiteSnapshot{domain, api.BackupSnapshot{Place: r.place, ID: snap.ID, Time: snap.Time, Size: snap.Size, Reason: snap.Reason}})
		}
	}
	return all, errors.Join(errs...)
}

// findSnapshot returns the snapshot that o means and where it is. It must be one of
// the site: an ID from elsewhere would bring the files of another site.
func (a *Agent) findSnapshot(ctx context.Context, o RestoreOptions) (*repository, snapshot, error) {
	repos, err := a.repositoriesAt(o.Place)
	if err != nil {
		return nil, snapshot{}, err
	}
	var in *repository
	var best snapshot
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
			if in == nil || snap.Time.After(best.Time) {
				in, best = r, snap
			}
		}
		if o.Snapshot != "" && matching > 1 {
			return nil, snapshot{}, rpc.Conflict(fmt.Sprintf("more than one backup has an ID that starts with %s, give more of it", o.Snapshot))
		}
	}
	switch {
	case in != nil:
		return in, best, nil
	case len(errs) > 0:
		return nil, snapshot{}, errors.Join(errs...)
	case o.Snapshot != "":
		return nil, snapshot{}, rpc.Conflict(fmt.Sprintf("there is no backup %s of %s", o.Snapshot, o.Site))
	}
	return nil, snapshot{}, rpc.Conflict("there is no backup of " + o.Site.String())
}

// limitedBuffer refuses more than limit bytes.
type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, errors.New("it is too large")
	}
	return b.Buffer.Write(p)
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
	if err := json.Unmarshal(data.Bytes(), record); err != nil {
		return nil, fmt.Errorf("the settings in the backup: %w", err)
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
	if err := validateSSHKeys(api.SSHKeysApply{Site: domain, User: record.Spec.User, Keys: record.SSHKeys}); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, db := range record.Databases {
		if !charsetName.MatchString(db.Charset) || !charsetName.MatchString(db.Collation) || !passwordHashSQL.MatchString(db.Hash) || seen[db.Name.String()] {
			return fmt.Errorf("the settings in the backup have a database %s that is not as it should be", db.Name)
		}
		seen[db.Name.String()] = true
	}
	return nil
}

// Restore brings back a site, or a part of it, from a backup. A site that is not on
// this server is created with all its settings. If anything fails, the site is as it was.
func (a *Agent) Restore(ctx context.Context, o RestoreOptions, p rpc.Progress) error {
	err := a.restoreSite(ctx, o, p)
	if _, ok := errors.AsType[*rpc.Error](err); err == nil || ok {
		return err
	}
	return rpc.Failed("nothing was restored: "+plain(err), err)
}

func (a *Agent) restoreSite(ctx context.Context, o RestoreOptions, p rpc.Progress) error {
	if err := a.backupsReady(); err != nil {
		return err
	}
	if len(o.Site.String()) > maxDomain {
		return rpc.Invalid("there cannot be such a site")
	}
	releaseSite, err := a.lockSite(ctx, o.Site, p)
	if err != nil {
		return err
	}
	defer releaseSite()
	if err := a.finishRestore(ctx, o.Site); err != nil {
		return fmt.Errorf("an earlier restore of the site was cut off and cannot be undone: %w", err)
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	acct, exists := accts.Users[ident.DeriveSiteUser(o.Site).String()]
	exists = exists && acct.Domain == o.Site
	if !exists && (o.Files || o.Databases) {
		return rpc.Conflict(fmt.Sprintf("%s is not on this server, so all of it has to be restored. Leave out --files and --db", o.Site))
	}
	if !o.Files && !o.Databases {
		o.Files, o.Databases = true, true
	}
	if exists {
		if err := a.checkRestorable(o.Site); err != nil {
			return err
		}
	}

	p("Looking for the backup")
	r, snap, err := a.findSnapshot(ctx, o)
	if err != nil {
		return err
	}
	p(fmt.Sprintf("Using the backup %.8s of %s from %s", snap.ID, snap.Time.Format("2 Jan 2006, 15:04 UTC"), r.title()))
	record, err := a.readRecord(ctx, r, snap, o.Site)
	if err != nil {
		return err
	}
	passwords := record.Databases
	if !o.Databases {
		record.Databases = nil
	}
	if err := a.checkDatabaseNames(ctx, record, o.Site); err != nil {
		return err
	}
	if err := a.needForRestore(o, record, snap); err != nil {
		return err
	}
	if exists && !o.WithoutBackup {
		p("Making a backup of the site as it is now")
		repos, err := a.repositories()
		if err == nil {
			err = a.backUpNow(ctx, o.Site, api.BackupBeforeRestore, repos, p)
		}
		if err != nil {
			return rpc.Failed("nothing was restored, because the backup of the present state failed: "+plain(err), err)
		}
	}

	j := &restoreJournal{Site: o.Site, Phase: phasePreparing, Files: o.Files, Created: !exists}
	if !o.Databases {
		if j.Databases, err = a.passwordsOf(passwords, o.Site); err != nil {
			return err
		}
		if len(j.Databases) > 0 {
			p("The configuration in the files has the passwords that the databases had then, so they get those again")
		}
	}
	if err := a.beginJournal(j); err != nil {
		return err
	}
	defer a.setRestoring(o.Site)()
	err = a.restore(ctx, r, snap, record, j, p)
	if err == nil {
		return nil
	}
	p("Undoing what was done so far")
	undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTimeout)
	defer cancel()
	if undoErr := a.settle(undo, o.Site); undoErr != nil {
		return rpc.Failed(fmt.Sprintf("%s. The site could not be put back completely; the server tries that again all the time: %s", plain(err), plain(undoErr)), errors.Join(err, undoErr))
	}
	if j.Created {
		return rpc.Failed(plain(err)+". Nothing of the site stays on this server, so you can try again", err)
	}
	return rpc.Failed(plain(err)+". The site is as it was before", err)
}

// checkRestorable refuses to replace anything of a site that is in between two states.
func (a *Agent) checkRestorable(domain ident.Domain) error {
	if _, _, err := a.changingSite(domain); err != nil {
		return err
	}
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return err
	}
	if kind != "" {
		return rpc.Conflict(errInterrupted.Error())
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

// needForRestore refuses to begin if the disks have too little space.
func (a *Agent) needForRestore(o RestoreOptions, record *siteRecord, snap snapshot) error {
	dumps := uint64(0)
	for _, db := range record.Databases {
		dumps += uint64(max(0, db.Size))
	}
	files := uint64(max(0, snap.Size))
	files -= min(files, dumps)
	if o.Files {
		if err := a.needSpace(webDir, files); err != nil {
			return err
		}
	}
	if len(record.Databases) > 0 {
		// Indexes take space as well. The old data stays until the end.
		return a.needSpace("/var/lib", 2*dumps)
	}
	return nil
}

// passwordsOf returns what is to happen to the databases of a site if only its files
// are restored: their content stays, but the application only knows the old password.
func (a *Agent) passwordsOf(before []databaseRecord, site ident.Domain) ([]*restoredDatabase, error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, err
	}
	var changes []*restoredDatabase
	for _, db := range before {
		if now, ok := dbs.Databases[db.Name.String()]; ok && now.Site == site && now.User == db.User && now.Complete {
			changes = append(changes, &restoredDatabase{Name: db.Name, User: db.User, Hash: db.Hash, PasswordOnly: true})
		}
	}
	return changes, nil
}

func (a *Agent) beginJournal(j *restoreJournal) error {
	dir := journalDir(j.Site)
	if err := os.RemoveAll(a.at(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(a.at(dir), 0o700); err != nil {
		return err
	}
	return a.saveJournal(j)
}

// restore does the work after everything was checked. The caller undoes it if it fails.
func (a *Agent) restore(ctx context.Context, r *repository, snap snapshot, record *siteRecord, j *restoreJournal, p rpc.Progress) error {
	if j.Created {
		if err := a.recreateSite(ctx, record, j, p); err != nil {
			return err
		}
	}
	spec, uid, err := a.createdSite(j.Site)
	if err != nil {
		return err
	}
	if j.Files {
		p("Fetching the files")
		if err := a.fetchFiles(ctx, r, snap, j, uid); err != nil {
			return fmt.Errorf("the files could not be restored: %w", err)
		}
	}
	for i := range record.Databases {
		db := &record.Databases[i]
		p("Fetching the database " + db.Name.String())
		if err := a.fetchDatabase(ctx, r, snap, db, j); err != nil {
			return fmt.Errorf("the database %s could not be restored: %w", db.Name, err)
		}
	}

	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return fmt.Errorf("another command is changing this server: %w", err)
	}
	defer release()
	defer a.begin(j.Site)()
	// Its settings may have changed since, which is no problem, but it must be there.
	if spec, uid, err = a.createdSite(j.Site); err != nil {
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
	for _, db := range j.Databases {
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
		if err := a.exchange(newFiles(j.Site), siteHome(j.Site)); err != nil {
			return fmt.Errorf("the files could not be replaced: %w", err)
		}
	}
	p("Starting the site")
	if err := a.startSite(ctx, spec); err != nil {
		return fmt.Errorf("the site does not start with what was restored: %w", err)
	}
	if j.Created {
		if err := a.recreateLists(ctx, record, p); err != nil {
			return err
		}
	}
	j.Phase = phaseDone
	if err := a.saveJournal(j); err != nil {
		return err
	}
	// From here on nothing can go wrong for the site. Leftovers go later if not now.
	if err := a.cleanUpRestore(ctx, j); err != nil {
		slog.Error("the previous state of a restored site is not deleted yet", "site", j.Site.String(), "error", err)
	}
	p("The site was restored")
	return nil
}

// recreateSite creates a site that is not on this server from its backup, without its
// content, cron jobs and SSH keys.
func (a *Agent) recreateSite(ctx context.Context, record *siteRecord, j *restoreJournal, p rpc.Progress) error {
	spec := record.Spec
	if spec.PHP != nil {
		if err := a.checkInstalled(spec.PHP.Version); err != nil {
			if _, ok := errors.AsType[*rpc.Error](err); !ok {
				return err
			}
			if _, err := a.installPHP(ctx, api.PHPRef{Version: spec.PHP.Version}, p); err != nil {
				return err
			}
		}
	}
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return fmt.Errorf("another command is changing this server: %w", err)
	}
	defer release()
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	if _, ok := accts.Users[spec.User.String()]; ok {
		// Undoing must not delete what somebody else has just made.
		j.Created = false
		return errors.Join(rpc.Conflict(spec.Domain.String()+" was created in the meantime"), a.saveJournal(j))
	}
	if err := a.checkState(spec, accts); err != nil {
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
	_, err = a.applySite(ctx, spec, p)
	return err
}

// recreateLists brings back the cron jobs and SSH keys of a site that was created
// anew. The caller has changeLock.
func (a *Agent) recreateLists(ctx context.Context, record *siteRecord, p rpc.Progress) error {
	domain, user := record.Spec.Domain, record.Spec.User
	if len(record.CronJobs) > 0 {
		if _, err := a.applyCron(ctx, api.CronApply{Site: domain, User: user, Jobs: record.CronJobs}, p); err != nil {
			return err
		}
	}
	if len(record.SSHKeys) == 0 {
		return nil
	}
	if _, err := a.applySSHKeys(ctx, api.SSHKeysApply{Site: domain, User: user, Keys: record.SSHKeys}, p); err != nil {
		// The SSH server of this machine may need something first. That is no reason to
		// go without the site.
		slog.Error("the SSH keys of a restored site are missing", "site", domain.String(), "error", err)
		p("Warning: nobody can log in to the site over SSH yet: " + plain(err) + ". Add the keys again in the panel once that is solved")
	}
	return nil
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
	watched, stop := a.watchSpace(ctx, webDir)
	defer stop()
	if err := a.fromSnapshot(watched, r, []string{"--archive", "tar", snap.ID + ":" + sandboxFiles, "/"}, site.Extract); err != nil {
		return spaceError(watched, err)
	}
	// All of it has to be on the disk before the old files go.
	_, err = a.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/sync", Args: []string{"--file-system", filepath.Dir(dir)}})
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

// stopSite ends everything that uses the files and databases of a site. PHP, cron jobs
// and SSH sessions see the directory that was there when they began, so none may go on
// with it. The caller has changeLock.
func (a *Agent) stopSite(ctx context.Context, spec api.SiteSpec, uid int) error {
	user := spec.User.String()
	// Without its table, cron starts nothing any more.
	if err := a.remove(cronTablePath(user)); err != nil {
		return err
	}
	ids, err := a.cronIDs(unitDir, "sp-cron-"+user+"-", ".service")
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
	for _, id := range ids {
		units = append(units, cronUnit(user, id))
	}
	if len(units) > 0 {
		if err := a.stopUnits(ctx, units...); err != nil {
			return err
		}
	}
	if err := a.endSSHSessions(ctx, user, uid); err != nil {
		slog.Warn("the SSH sessions of a site did not end", "user", user, "error", err)
	}
	return a.killAll(ctx, uid)
}

// startSite is the opposite of stopSite.
func (a *Agent) startSite(ctx context.Context, spec api.SiteSpec) error {
	_, err := a.applySite(ctx, spec, func(string) {})
	return err
}

// settle brings a site whose restore has not ended into one of the two states: the new
// one if everything was in place, otherwise the old one. It can be repeated. The caller
// has the lock of the site.
func (a *Agent) settle(ctx context.Context, domain ident.Domain) error {
	j, err := a.loadJournal(domain)
	if err != nil || j == nil {
		return err
	}
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return err
	}
	defer release()
	defer a.setRestoring(domain)()
	if j.Phase == phaseDone {
		return a.cleanUpRestore(ctx, j)
	}
	if j.Created {
		// Its databases are the new ones, which go with it.
		if err := a.removeSite(ctx, domain, func(string) {}); err != nil {
			return err
		}
		return a.cleanUpRestore(ctx, j)
	}
	if j.Phase == phaseReplacing {
		defer a.begin(domain)()
		spec, uid, err := a.createdSite(domain)
		if err != nil {
			return err
		}
		if err := a.stopSite(ctx, spec, uid); err != nil {
			return err
		}
		for _, db := range slices.Backward(j.Databases) {
			if err := a.putBackDatabase(ctx, j, db); err != nil {
				return fmt.Errorf("the database %s: %w", db.Name, err)
			}
		}
		if err := a.putBackFiles(j); err != nil {
			return err
		}
		if err := a.startSite(ctx, spec); err != nil {
			return err
		}
	}
	return a.cleanUpRestore(ctx, j)
}

// putBackFiles undoes the exchange, if there was one.
func (a *Agent) putBackFiles(j *restoreJournal) error {
	if j.NewFiles == 0 {
		return nil
	}
	info, err := os.Lstat(a.at(siteHome(j.Site)))
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Ino != j.NewFiles {
		return nil
	}
	return a.exchange(newFiles(j.Site), siteHome(j.Site))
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
	return os.RemoveAll(a.at(journalDir(j.Site)))
}

// finishRestore settles a restore that was cut off. The caller has the lock of the
// site, so no restore is running.
func (a *Agent) finishRestore(ctx context.Context, domain ident.Domain) error {
	j, err := a.loadJournal(domain)
	if err != nil || j == nil {
		return err
	}
	slog.Warn("a restore was cut off", "site", domain.String(), "phase", j.Phase)
	return a.settle(ctx, domain)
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

func (a *Agent) finishRestores(ctx context.Context) error {
	paths, err := filepath.Glob(a.at(filepath.Join(restoreDir, "*", journalFile)))
	if err != nil {
		return err
	}
	var errs []error
	for _, path := range paths {
		var j restoreJournal
		if _, err := a.readJSON(strings.TrimPrefix(path, a.root), &j); err != nil {
			errs = append(errs, err)
			continue
		}
		release, err := a.acquireWithin(ctx, siteLock(j.Site), lockPoll)
		if err != nil {
			continue // it is being restored right now
		}
		errs = append(errs, a.finishRestore(ctx, j.Site))
		release()
	}
	return errors.Join(errs...)
}

// RestoreAll restores every site that has a backup in a place and is not on this
// server. Sites that were deleted on purpose stay away.
func (a *Agent) RestoreAll(ctx context.Context, place string, p rpc.Progress) error {
	snaps, err := a.Snapshots(ctx, nil, place)
	if err != nil && len(snaps) == 0 {
		return err
	}
	last := map[string]SiteSnapshot{}
	for _, snap := range snaps {
		if name := snap.Site.String(); snap.Time.After(last[name].Time) {
			last[name] = snap
		}
	}
	here, err := a.siteDomains()
	if err != nil {
		return err
	}
	var failed []string
	var reasons []error
	restored := 0
	for _, host := range slices.Sorted(maps.Keys(last)) {
		domain := last[host].Site
		p("")
		switch {
		case slices.Contains(here, domain):
			p(host + ": is on this server already and stays as it is")
			continue
		case last[host].Reason == api.BackupBeforeDeletion:
			p(fmt.Sprintf("%s: was deleted on %s. To restore it nevertheless, run: simple-panel backup restore --site %s", host, last[host].Time.Format("2 Jan 2006"), host))
			continue
		}
		p(host + ":")
		if err := a.Restore(ctx, RestoreOptions{Site: domain, Place: last[host].Place}, p); err != nil {
			if ctx.Err() != nil {
				return err
			}
			p("Failed: " + plain(err))
			failed = append(failed, host)
			reasons = append(reasons, err)
			continue
		}
		restored++
	}
	p("")
	p(fmt.Sprintf("%d sites were restored", restored))
	if len(failed) > 0 {
		return fmt.Errorf("these sites were not restored: %s. The first reason: %s", strings.Join(failed, ", "), plain(reasons[0]))
	}
	return nil
}
