package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Backups are made by restic, in a repository on this server and in a remote one,
// if root has set that up. Each works without the other. A snapshot has everything
// of one site: its files, a dump of each database and its settings, see siteRecord.
// Its host is the domain of the site. Snapshots of the panel itself have the host
// panelHost.
//
// Backups are commands of their own, "simple-panel backup ...", in services of
// their own: they take long, need much memory and must go on while a package
// upgrade restarts the agent. The operations of the agent only start them. That is
// also why the web process cannot do more than start them: what deletes backups,
// says how long they are kept or shows the secrets of a repository is only in the
// commands, which root runs.
//
// These locks belong together with those in tls.go, and are taken in this order:
//
//   - placesLock is held, shared, by everything that uses a repository, from beginning to
//     end, and exclusively while a place is set up, see backuprecords.go. Whoever has it
//     exclusively never waits for a siteLock.
//   - siteLock is held while a site is backed up, restored or deleted, from
//     beginning to end. So a site cannot be deleted while restic reads it, which
//     would leave a snapshot of half a site, and neither can a restore.
//   - databaseLock is held, shared, while MariaDB is needed, see mariadblock.go.
//   - changeLock is only held for moments: while the settings of a site are read,
//     and while a restore puts the new files and databases in place. Other changes
//     of a site, and all changes of others, go on during a backup. A file or
//     database that appears, changes or goes meanwhile is in the backup as it was
//     when its turn came. A database is consistent in itself.
//   - expiryLock is held while expired backups are deleted, from reading for how long they
//     are kept, and while root changes that.
//   - repositoryLock is shared by everything that adds to or reads from a
//     repository, and exclusive for what removes something from it. restic has
//     locks too, see backuplocks.go.

const (
	backupDir       = configDir + "/backup" // for root only
	localKeyPath    = backupDir + "/local.key"
	remotePath      = backupDir + "/remote.json"
	remoteKeyPath   = backupDir + "/remote.key"
	sftpKeyPath     = backupDir + "/sftp_key"
	sftpHostsPath   = backupDir + "/sftp_known_hosts"
	retentionPath   = backupDir + "/retention"
	limitPath       = backupDir + "/limit" // see backuplimits.go
	localRepository = "/var/backups/simple-panel"

	backupVarDir    = stateDir + "/backup" // for root only
	backupStatePath = backupVarDir + "/state.json"
	stagingDir      = backupVarDir + "/staging"
	resticCacheDir  = backupVarDir + "/cache"
	resticTempDir   = backupVarDir + "/tmp"
	restoreDir      = backupVarDir + "/restore"

	backupService = "simple-panel-backup.service"
	backupTimer   = "simple-panel-backup.timer"
	timerDropIn   = unitDir + "/" + backupTimer + ".d/schedule.conf"

	runLock         = "/run/simple-panel-backup.lock" // a backup of everything
	backupStateLock = "/run/simple-panel-backup-state.lock"
	// expiryLock is held from reading for how many days backups are kept until those that
	// are older are deleted, and while that number changes.
	expiryLock = "/run/simple-panel-backup-expiry.lock"

	// panelHost is no domain, so no site can have it.
	panelHost = "simple-panel"

	defaultRetention = 14
	minRetention     = 3
	defaultHours     = 24

	// siteLockWait is how long an operation that somebody waits for lets another one
	// on the same site finish.
	siteLockWait = 10 * time.Minute

	systemdRun   = "/usr/bin/systemd-run"
	panelProgram = "/usr/bin/simple-panel"
)

// restoreTurn is how long a restore waits for which the agent has waited already. The site is
// free then, or something else was faster. Replaced by tests.
var restoreTurn = 5 * time.Second

func siteLock(domain ident.Domain) string {
	return "/run/simple-panel-site-" + ident.DeriveSiteUser(domain).String() + ".lock"
}

func snapshotsPath(place string) string {
	return backupVarDir + "/snapshots-" + place + ".json"
}

// lockSite takes siteLock and tells the user if that takes a while.
func (a *Agent) lockSite(ctx context.Context, domain ident.Domain, p rpc.Progress) (release func(), err error) {
	return a.lockSiteWithin(ctx, domain, siteLockWait, p)
}

func (a *Agent) lockSiteWithin(ctx context.Context, domain ident.Domain, limit time.Duration, p rpc.Progress) (release func(), err error) {
	if release, err := a.acquireWithin(ctx, siteLock(domain), time.Second); err == nil || ctx.Err() != nil {
		return release, err
	}
	what := "Waiting until another backup, restore or deletion of " + domain.String() + " has ended"
	// After a restore there is always one, and somebody who has chosen the wrong backup need not
	// wait for it.
	unit := backupUnit("backup", domain)
	if shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{unit}); err == nil && jobRuns(shown[unit]) {
		what = "Waiting until the backup of " + domain.String() + " has ended, which goes on in the background. If you do not need it, end it on the server: sudo systemctl stop " + unit
	}
	p(what)
	release, err = a.acquireWithin(ctx, siteLock(domain), limit)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, rpc.Conflict(fmt.Sprintf("a backup, restore or deletion of %s is still running, try again once it has ended", domain))
	}
	return release, err
}

// lockFor takes a lock with take. waiting and begin are from rpc.Waiting: if nobody waits
// for the operation any more, it does not get the lock.
func lockFor(waiting context.Context, begin func() error, take func(context.Context) (func(), error)) (release func(), err error) {
	release, err = take(waiting)
	if gone := begin(); gone != nil {
		if err == nil {
			release()
		}
		return nil, gone
	}
	return release, err
}

// backupState is what the agent tells about the backups. It is written by the
// commands.
type backupState struct {
	Places   map[string]*placeState
	Notes    map[string]*repositoryNotes `json:",omitempty"` // see backupState.notes
	Manual   []time.Time                 // starts of backups by the web process within the last hour
	Restores map[string]siteRestoreState `json:",omitempty"` // the last one of each site, by domain
}

type siteRestoreState struct {
	Began, Ended time.Time // Ended is zero until it has
	Error        string    // why the site was not restored
	// Gone: the site was not on the server afterwards. Another one that gets its name has
	// nothing to do with this.
	Gone bool `json:",omitempty"`
}

type placeState struct {
	// Repository is the ID of the one that all of this is about, and Since when it became that.
	Repository           string    `json:",omitempty"`
	Since                time.Time `json:",omitzero"`
	LastRun, LastSuccess time.Time
	// LastBegan is when the run had begun that has ended at LastRun, and Began when one had that has not ended.
	LastBegan, Began time.Time `json:",omitzero"`
	Error            string
	Own              *api.PlaceItself `json:",omitempty"`
	Checked          time.Time
	CheckError       string
	Pruned           time.Time
	// ExpiryError is why nothing expires there. That is no reason to call the backups bad.
	ExpiryError string `json:",omitempty"`
	// Misdated are snapshots with a time in the future. Root has looked at the clock since.
	Misdated []string `json:",omitempty"`
	// Paused: nothing has expired in the last run, because no backup was made for so long.
	Paused bool                       `json:",omitempty"`
	Sites  map[string]siteBackupState // by domain
}

// suspect stands for all snapshots of a host that were begun at this time or later. The ID
// of a snapshot is known only once it exists.
type suspect struct {
	Host  string
	Since time.Time
}

type siteBackupState struct {
	LastSuccess time.Time
	// LastDeletion is LastSaved of the last backup that was made for the deletion of the site.
	LastDeletion time.Time `json:",omitzero"`
	Error, Note  string
	// UID is that of the site when this was recorded. Another site of the same name has another one, and none of this is
	// about that. It is 0 in the records of an earlier version.
	UID int `json:",omitempty"`
	// LastSaved is LastSuccess, or later if a backup has everything but the databases that MariaDB has lost. Read is when
	// that one began to read the site, and Lacks has the databases if the last one was like that.
	LastSaved, Read time.Time `json:",omitzero"`
	Lacks           []string  `json:",omitempty"`
	// OfRun: a run of everything has come to the site and has ended.
	OfRun bool `json:",omitempty"`
	// Slow: the last backup was given up because of its limits. It comes last next time.
	Slow bool `json:",omitempty"`
}

// of returns what is known about the site with this UID: nothing if this is about one before it.
func (s siteBackupState) of(uid int) siteBackupState {
	if s.UID != 0 && uid != 0 && s.UID != uid {
		return siteBackupState{}
	}
	return s
}

func (s siteBackupState) isNothing() bool {
	return s.LastSuccess.IsZero() && s.saved().IsZero() && s.Error == ""
}

// saved returns when the site was last saved, but for databases that MariaDB has lost.
func (s siteBackupState) saved() time.Time {
	if s.LastSuccess.After(s.LastSaved) {
		return s.LastSuccess
	}
	return s.LastSaved
}

func (s *backupState) place(name string) *placeState {
	if s.Places == nil {
		s.Places = map[string]*placeState{}
	}
	if s.Places[name] == nil {
		s.Places[name] = &placeState{}
	}
	if s.Places[name].Sites == nil {
		s.Places[name].Sites = map[string]siteBackupState{}
	}
	return s.Places[name]
}

// readJSON reads a file of root into v and reports whether it exists.
func (a *Agent) readJSON(path string, v any) (bool, error) {
	data, err := os.ReadFile(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	if err != nil {
		return true, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

func (a *Agent) writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return a.writeFile(file{path: path, data: append(data, '\n'), mode: 0o600})
}

func (a *Agent) loadBackupState() (*backupState, error) {
	s := new(backupState)
	_, err := a.readJSON(backupStatePath, s)
	return s, err
}

// changeBackupState changes the state, which several commands may do at a time. An
// error of change leaves it as it was.
func (a *Agent) changeBackupState(change func(*backupState) error) error {
	release, err := a.acquireWithin(context.Background(), backupStateLock, 30*time.Second)
	if err != nil {
		return err
	}
	defer release()
	s, err := a.loadBackupState()
	if err != nil {
		slog.Error("the state of the backups cannot be read and starts anew", "error", err)
		s = new(backupState)
	}
	if err := change(s); err != nil {
		return err
	}
	return a.writeJSON(backupStatePath, s)
}

// backupsReady refuses to go on if this server has no repository.
func (a *Agent) backupsReady() error {
	ok, err := a.exists(localKeyPath)
	if err == nil && !ok {
		err = rpc.Conflict("backups are not set up on this server; run \"sudo simple-panel setup\" there")
	}
	return err
}

// newRecoveryKey makes the password of a repository, in groups that people can copy.
func newRecoveryKey() string {
	text := rand.Text() + rand.Text() // each has 26 characters with 5 bits
	var groups []string
	for i := range 8 {
		groups = append(groups, text[5*i:5*i+5])
	}
	return strings.Join(groups, "-")
}

var bareRecoveryKey = regexp.MustCompile(`^[A-Z2-7]{40}$`)

// NormalizeRecoveryKey returns a recovery key as it was made, whatever happened to
// its case, spaces and dashes. Another password, of a repository that was not made by
// the panel, stays as it is.
func NormalizeRecoveryKey(typed string) string {
	typed = strings.TrimSpace(typed)
	bare := strings.NewReplacer("-", "", " ", "").Replace(strings.ToUpper(typed))
	if !bareRecoveryKey.MatchString(bare) {
		return typed
	}
	var groups []string
	for group := range slices.Chunk([]byte(bare), 5) {
		groups = append(groups, string(group))
	}
	return strings.Join(groups, "-")
}

// LocalBackups is the repository on this server, see SetUpBackups.
type LocalBackups struct {
	Key string // the recovery key
	// Lost: this server had one before, but nothing was there any more, so it is a new one.
	Lost bool
	// Elsewhere is as in RemoteResult.
	Elsewhere string
	// Kept says for how long backups are kept.
	Kept string
}

// SetUpBackups makes the repository on this server, unless there is one, and puts the modes
// of its directories right. The timer that backs up the sites is the matter of the caller.
func (a *Agent) SetUpBackups(ctx context.Context, p rpc.Progress) (LocalBackups, error) {
	var local LocalBackups
	if err := os.MkdirAll(a.at(filepath.Dir(localRepository)), 0o755); err != nil { // of Debian
		return local, err
	}
	for _, dir := range []string{backupDir, localRepository, backupVarDir, stagingDir, resticCacheDir, resticTempDir, restoreDir} {
		if err := a.ensureDir(dir, 0o700, 0, 0); err != nil {
			return local, err
		}
	}
	known, err := a.exists(localKeyPath)
	if err != nil {
		return local, err
	}
	if !known {
		// Stored first: a repository without its key is worth nothing.
		if err := a.writeFile(file{path: localKeyPath, data: []byte(newRecoveryKey() + "\n"), mode: 0o600}); err != nil {
			return local, err
		}
	} else if wrong, err := a.checkOwner(localKeyPath, 0o600, 0, 0); err != nil {
		return local, err
	} else if wrong != "" {
		if err := a.setOwner(localKeyPath, 0o600, 0, 0); err != nil {
			return local, err
		}
	}
	repo, err := a.localRepository()
	if err != nil {
		return local, err
	}
	local.Key = repo.password
	// Somebody may have typed it. restic by hand gets this file and takes it as it is.
	if data, err := os.ReadFile(a.at(localKeyPath)); err != nil {
		return local, err
	} else if proper := repo.password + "\n"; string(data) != proper {
		if err := a.writeFile(file{path: localKeyPath, data: []byte(proper), mode: 0o600}); err != nil {
			return local, err
		}
	}
	state, err := a.probe(ctx, repo)
	if state == repositoryMissing || state == repositoryAnother {
		// The records begin anew, so nothing may be at work that writes some. Then it is
		// looked at again.
		release, busy := a.changePlaces(ctx)
		if busy != nil {
			return local, busy
		}
		defer release()
		if repo, err = a.localRepository(); err != nil {
			return local, err
		}
		state, err = a.probe(ctx, repo)
	}
	switch {
	case state == repositoryAnother:
		// Somebody has put it there, for example from the disk of an earlier server, and runs
		// the setup because of that.
		before := repo.id
		repo.id = ""
		if _, err := a.probe(ctx, repo); err != nil {
			return local, err
		}
		found, err := a.contentsOf(ctx, repo, "")
		if err != nil {
			return local, err
		}
		if err := a.bindAnswer(repo, before, found.good); err != nil {
			return local, err
		}
		if err := errors.Join(a.replacePlace(repo, found.good), a.freeAnswer(repo, found.good)); err != nil {
			return local, err
		}
	case state == repositoryMissing:
		if err := a.clearHalfRepository(); err != nil {
			return local, err
		}
		p("Creating the repository " + localRepository)
		if _, err := a.restic(ctx, repo, probeTimeout, "init"); err != nil {
			return local, err
		}
		// The list for the panel is there since the repository was made.
		if local.Lost, err = a.exists(snapshotsPath(api.BackupLocal)); err != nil {
			return local, err
		}
		// What was known about one that is gone says nothing about this one.
		repo.id = ""
		if _, err := a.probe(ctx, repo); err != nil {
			return local, err
		}
		if err := errors.Join(a.replacePlace(repo, []snapshot{}), a.freeAnswer(repo, nil)); err != nil {
			return local, err
		}
	case state == repositoryOtherKey:
		if !known {
			err = errors.Join(err, a.remove(localKeyPath))
		}
		return local, fmt.Errorf("%s has backups from before, which need another recovery key. If you have it, write it into %s. If not, move the directory away: mv %s %s.old. Then run this again: %w",
			localRepository, localKeyPath, localRepository, localRepository, err)
	case err != nil:
		return local, err
	}
	// The state can be new, because it was damaged. An answer that is about one repository needs its ID.
	if known, err := a.localRepository(); err != nil {
		return local, err
	} else if known.id == "" {
		if err := a.changePlace(repo, func(*backupState, *placeState) error { return nil }); err != nil {
			return local, err
		}
	}
	keeps, err := a.retentions()
	if err != nil {
		return local, err
	}
	local.Kept = "for " + keeps.of(repo.place).String()
	// Those of the panel tell more, but nobody waits for restic here.
	if local.Elsewhere, err = a.elsewhereNote(repo, nil); err != nil {
		return local, err
	}
	if _, said := keeps[repo.place]; local.Elsewhere != "" && !said {
		local.Kept = "until you say for how long"
	}
	return local, nil
}

// clearHalfRepository removes what is left if the setup was killed while restic made the
// repository. restic writes the key first and the config last, and refuses to go on with a
// repository that has a key. One with backups in it needs that key and is left alone.
func (a *Agent) clearHalfRepository() error {
	for _, dir := range []string{"data", "index", "snapshots"} {
		err := filepath.WalkDir(a.at(filepath.Join(localRepository, dir)), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				err = fmt.Errorf("%s/config is missing, but there are backups in this directory. If you have that file, put it back. If not, move the directory away: mv %s %s.old. Then run this again",
					localRepository, localRepository, localRepository)
			}
			return err
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return os.RemoveAll(a.at(filepath.Join(localRepository, "keys")))
}

// CheckLocalBackups finds out whether the repository on this server can be used.
func (a *Agent) CheckLocalBackups(ctx context.Context) error {
	if err := a.backupsReady(); err != nil {
		return err
	}
	repo, err := a.localRepository()
	if err == nil {
		_, err = a.probe(ctx, repo)
	}
	return err
}

// calendar returns when systemd starts the backups. The odd minutes keep them away
// from the cron jobs of sites.
func calendar(hours int) (when, delay string) {
	switch hours {
	case 1:
		return "*-*-* *:07:00", "5min"
	case 6:
		return "*-*-* 02,08,14,20:07:00", "30min"
	case 12:
		return "*-*-* 02,14:07:00", "30min"
	}
	return "*-*-* 02:07:00", "30min"
}

func scheduleFile(hours int) file {
	when, delay := calendar(hours)
	return file{path: timerDropIn, mode: 0o644, data: []byte("# Managed by simple-panel; changes are overwritten.\n" +
		"[Timer]\nOnCalendar=\nOnCalendar=" + when + "\nRandomizedDelaySec=" + delay + "\n")}
}

// scheduleBackups implements api.OpBackupSchedule.
func (a *Agent) scheduleBackups(ctx context.Context, req api.BackupSchedule, p rpc.Progress) (struct{}, error) {
	if err := req.Check(); err != nil {
		return struct{}{}, rpc.Invalid(err.Error())
	}
	if err := a.backupsReady(); err != nil {
		return struct{}{}, err
	}
	if err := a.ensureDir(filepath.Dir(timerDropIn), 0o755, 0, 0); err != nil {
		return struct{}{}, err
	}
	// The file is what the page shows, so it goes back if the timer does not follow it.
	var txn sysrun.Txn
	f := scheduleFile(req.Hours)
	// Whatever is in it is the schedule, which somebody has just chosen.
	if _, err := a.mustWrite(overwriting(ctx, nil), &f); err != nil {
		return struct{}{}, err
	}
	if err := a.recordFile(f); err != nil {
		return struct{}{}, err
	}
	if err := txn.Write(a.at(f.path), f.data, f.mode); err != nil {
		return struct{}{}, err
	}
	if err := a.isThere(f.path); err != nil {
		return struct{}{}, err
	}
	// Enabled too: a compromised web process cannot turn backups off, and whoever
	// changes the schedule wants to have some.
	for _, args := range [][]string{{"daemon-reload"}, {"enable", backupTimer}, {"restart", backupTimer}} {
		if err := a.systemctl(ctx, args...); err != nil {
			undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			err = errors.Join(err, txn.Rollback(), a.systemctl(undo, "daemon-reload"), a.systemctl(undo, "start", backupTimer))
			return struct{}{}, rpc.Failed("systemd does not accept the schedule, so it is as before: "+complaint(err), err)
		}
	}
	p(fmt.Sprintf("Backups run every %d hours", req.Hours))
	return struct{}{}, nil
}

// scheduledHours returns how often backups run.
func (a *Agent) scheduledHours() (int, error) {
	for _, hours := range api.BackupHours {
		if wrong, err := a.check(scheduleFile(hours)); err != nil || wrong == "" {
			return hours, err
		}
	}
	return defaultHours, nil
}

// backupUnit is the service in which the web process has a site backed up or
// restored. There is one at a time.
func backupUnit(what string, domain ident.Domain) string {
	return "simple-panel-" + what + "-" + ident.DeriveSiteUser(domain).String() + ".service"
}

// startCommand runs a command of the panel in a service of its own: it goes on if
// the agent is restarted, and does not share the memory limit of the agent. The
// arguments are domains, IDs and constants. With wait it returns when the command has
// ended, and passes on what that says.
func (a *Agent) startCommand(ctx context.Context, unit string, wait bool, p rpc.Progress, properties []string, args ...string) error {
	c := a.commandIn(unit, wait, properties, args...)
	if wait {
		c.Stdout = &lineWriter{line: func(line string) {
			if text := tail(line); text != "" {
				p(text)
			}
		}}
	}
	_, err := a.run.Run(ctx, c)
	return err
}

// commandIn is the call that startCommand makes.
func (a *Agent) commandIn(unit string, wait bool, properties []string, args ...string) sysrun.Cmd {
	run := []string{"--quiet", "--collect", "--unit=" + unit, "--service-type=exec"}
	for _, property := range properties {
		run = append(run, "--property="+property)
	}
	if wait {
		run = append(run, "--wait", "--pipe")
	} else {
		run = append(run, "--no-block")
	}
	return sysrun.Cmd{Path: systemdRun, Args: append(append(run, "--", panelProgram), args...)}
}

// background are the properties of a service that must not get into the way of
// the sites. When memory runs out, a backup goes first.
var background = []string{"Nice=19", "IOSchedulingClass=idle", "CPUWeight=20", "IOWeight=20", "OOMScoreAdjust=600"}

var commandFailed = regexp.MustCompile(`(?m)^simple-panel backup [a-z]+: `)

// commandComplaint is what a command of the panel said when it failed. Lines of its log
// may come before that.
func commandComplaint(err error) string {
	message := complaint(err)
	if at := commandFailed.FindStringIndex(message); at != nil {
		return message[at[1]:]
	}
	return message
}

// runBackup implements api.OpBackupRun.
func (a *Agent) runBackup(ctx context.Context, req api.BackupRun, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := a.backupsReady(); err != nil {
		return none, err
	}
	if req.Site != nil {
		if _, _, err := a.changingSite(ctx, *req.Site); err != nil {
			return none, err
		}
	}
	// Whoever could start any number would keep the server busy and fill the disk. Restores,
	// which make a backup too, have a limit of their own that is higher: somebody who looks
	// for the right one needs several. Whoever has taken over the web process can fill the disk with the files of a
	// site as well; what is in the repository stays in both cases.
	err := a.changeBackupState(func(s *backupState) error {
		s.Manual = slices.DeleteFunc(s.Manual, func(t time.Time) bool { return a.now().Sub(t) >= time.Hour })
		if len(s.Manual) >= api.MaxManualBackups {
			next := s.Manual[0].Add(time.Hour)
			return rpc.Conflict(fmt.Sprintf("%d backups were started within the last hour, which is the most that is possible from the panel. The next one can start at %s", len(s.Manual), next.UTC().Format("2 Jan 2006, 15:04 UTC")))
		}
		s.Manual = append(s.Manual, a.now())
		return nil
	})
	if err != nil {
		return none, err
	}
	shows := "The page Backups"
	if req.Site == nil {
		err = a.systemctl(ctx, "start", "--no-block", backupService)
	} else {
		shows = "The tab Backups of the site"
		var shown map[string]map[string]string
		unit := backupUnit("backup", *req.Site)
		if shown, err = a.showUnits(ctx, "Id,ActiveState,Job", []string{unit}); err == nil && jobRuns(shown[unit]) {
			p("A backup of this site is running already")
			return none, nil
		}
		err = a.startCommand(ctx, unit, false, p, background, "backup", "run", "--site="+req.Site.String())
	}
	if err != nil {
		return none, rpc.Failed("the backup could not be started", withStderr(err))
	}
	p("The backup was started. " + shows + " shows when it has ended")
	return none, nil
}

// lastBackup makes a backup of a site that is about to be deleted. It has to be in
// at least one place.
func (a *Agent) lastBackup(ctx context.Context, domain ident.Domain, p rpc.Progress) error {
	if err := a.backupsReady(); err != nil {
		return err
	}
	err := a.startCommand(ctx, backupUnit("last-backup", domain), true, p, nil,
		"backup", "run", "--site="+domain.String(), "--reason="+api.BackupBeforeDeletion)
	switch {
	case err != nil && ctx.Err() != nil:
		return rpc.Failed("the site was not deleted, because that was stopped. Its last backup goes on. Delete the site again", err)
	case err != nil:
		return rpc.Failed(fmt.Sprintf("the site was not deleted, because its last backup failed: %s\nIf its data can go, root can delete it without one: sudo simple-panel site delete %s --without-backup", commandComplaint(err), domain), withStderr(err))
	}
	return nil
}

// restoreBackup implements api.OpBackupRestore.
func (a *Agent) restoreBackup(ctx context.Context, req api.BackupRestore, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := req.Check(); err != nil {
		return none, rpc.Invalid(err.Error())
	}
	if err := a.backupsReady(); err != nil {
		return none, err
	}
	if _, _, err := a.changingSite(ctx, req.Site); err != nil {
		return none, err
	}
	args := []string{"--from=" + req.Place, "--snapshot=" + req.Snapshot}
	if req.Files {
		args = append(args, "--files")
	}
	if req.Databases {
		args = append(args, "--db")
	}
	return none, a.startRestore(ctx, req.Site, args, func() error { return nil }, p)
}

// restoreMissing implements api.OpSiteRestore.
func (a *Agent) restoreMissing(ctx context.Context, req api.SiteRestore, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := req.Check(); err != nil {
		return none, rpc.Invalid(err.Error())
	}
	if err := a.backupsReady(); err != nil {
		return none, err
	}
	missing := func() error {
		here, err := a.siteDomains()
		if err == nil && slices.Contains(here, req.Site) && !a.halfRestored(req.Site) {
			return rpc.Conflict(fmt.Sprintf("%s is on this server already, so nothing was restored", req.Site))
		}
		return err
	}
	if err := missing(); err != nil {
		return none, err
	}
	// The command looks again with the lock of the site, because of --only-missing.
	return none, a.startRestore(ctx, req.Site, []string{"--from=" + req.Place, "--snapshot=" + req.Snapshot, "--only-missing"}, missing, p)
}

// startRestore runs the command that restores a site, with these arguments, and returns when that
// has ended. check looks once more, with the lock of the site, whether it still makes sense.
func (a *Agent) startRestore(ctx context.Context, site ident.Domain, args []string, check func() error, p rpc.Progress) error {
	// The command goes on without this operation, so it must not be the one that waits: it
	// would replace the site when nobody expects that any more.
	waiting, begin := rpc.Waiting(ctx)
	release, err := lockFor(waiting, begin, func(ctx context.Context) (func(), error) {
		releasePlaces, err := a.usePlaces(ctx)
		if err != nil {
			return nil, err
		}
		releaseSite, err := a.lockSite(ctx, site, p)
		if err != nil {
			releasePlaces()
			return nil, err
		}
		return func() { releaseSite(); releasePlaces() }, nil
	})
	if err != nil {
		return err
	}
	err = check()
	release() // the command takes them itself
	if err != nil {
		return err
	}
	if err := a.oncePer("a restore was started", maxRestores, ". Until then, run on the server: sudo simple-panel backup restore --site "+site.String()); err != nil {
		return err
	}
	err = a.startCommand(ctx, backupUnit("restore", site), true, p, nil, append([]string{"backup", "restore", "--no-wait", "--site=" + site.String()}, args...)...)
	switch {
	case err != nil && ctx.Err() != nil:
		return rpc.Failed("The agent was stopped, but the restore goes on. What the panel shows about the backups of the site says what has become of it", err)
	case err != nil:
		return rpc.Failed(commandComplaint(err), withStderr(err))
	}
	return nil
}

// listBackups implements api.OpBackupList.
func (a *Agent) listBackups(ctx context.Context, req api.BackupQuery, _ rpc.Progress) (api.BackupList, error) {
	var list api.BackupList
	ready, err := a.exists(localKeyPath)
	if err != nil || !ready {
		return list, err
	}
	list.Ready = true
	all, err := a.answers()
	if err != nil {
		return list, rpc.Failed("It is not known for how long backups are kept, so none is deleted: "+err.Error(), err)
	}
	if list.Hours, err = a.scheduledHours(); err != nil {
		return list, err
	}
	state, err := a.loadBackupState()
	if err != nil {
		return list, err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return list, err
	}
	here, uids := map[string]bool{panelHost: true}, map[string]int{}
	for _, acct := range accts.Users {
		here[acct.Domain.String()], uids[acct.Domain.String()] = true, acct.UID
	}
	remote := new(RemoteConfig)
	hasRemote, err := a.readJSON(remotePath, remote)
	if err != nil {
		return list, err
	}
	addresses := map[string]string{api.BackupLocal: localRepository}
	if hasRemote && remote.Check() == nil {
		addresses[api.BackupRemote] = remote.Address()
	}
	places := []string{api.BackupLocal}
	if hasRemote {
		places = append(places, api.BackupRemote)
	}
	deleted := map[ident.Domain]*api.DeletedSite{}
	for _, name := range places {
		of, current := a.currentPlace(state, name, remote)
		described := describePlace(name, of, uids, req.Site)
		described.Address, described.Keep = addresses[name], all.keptIn(&repository{place: name, id: repositoryOf(name, of, remote)})
		described.AsksRetention, described.ExpiryError = false, expiryProblem(state, all, name, of, remote)
		if waitsForRetention(described.ExpiryError) {
			described.AsksRetention = true
		}
		if described.CutOff, err = a.cutOffRun(name, of, remote); err != nil {
			slog.Warn("cannot tell whether a backup of everything was cut off", "error", err)
			described.CutOffUnknown = true // the rest is of use without it, above all for a restore
		}
		list.Places = append(list.Places, described)
		if name == api.BackupRemote {
			list.Places[len(list.Places)-1].KeepsAll = remote.AppendOnly
		}
		var snaps []snapshot
		if current {
			if _, err := a.readJSON(snapshotsPath(name), &snaps); err != nil {
				return list, err
			}
		}
		newest := map[ident.Domain]snapshot{} // of sites that are not here
		addNewest(list.Places[len(list.Places)-1], snaps)
		for _, snap := range snaps {
			if req.Site != nil && snap.Host == req.Site.String() {
				list.Snapshots = append(list.Snapshots, snap.shown(name))
			}
			domain, err := ident.ParseDomain(snap.Host)
			if err != nil || here[snap.Host] {
				continue
			}
			d := deleted[domain]
			if d == nil {
				d = &api.DeletedSite{Domain: domain, Expires: true}
				deleted[domain] = d
			}
			if snap.Time.After(d.Last) {
				d.Last = snap.Time
			}
			if !slices.Contains(d.Places, name) {
				d.Places = append(d.Places, name)
			}
			newest[domain] = snap // they are sorted
		}
		for domain, snap := range newest {
			deleted[domain].Newest = append(deleted[domain].Newest, snap.shown(name))
			deleted[domain].Expires = deleted[domain].Expires && snap.deleted()
		}
	}
	slices.SortStableFunc(list.Snapshots, func(a, b api.BackupSnapshot) int { return b.Time.Compare(a.Time) })
	list.Newest = a.newestOf(list.Snapshots)
	if req.Site == nil {
		for _, d := range deleted {
			list.Deleted = append(list.Deleted, *d)
		}
		slices.SortFunc(list.Deleted, func(a, b api.DeletedSite) int { return strings.Compare(a.Domain.String(), b.Domain.String()) })
	}
	// The rest is of use without these.
	if list.Next, list.NextLater, err = a.nextBackup(ctx); err != nil {
		slog.Warn("cannot tell when the next backup runs", "error", err)
		list.NextUnknown = true
	}
	units := []string{backupService}
	if req.Site != nil {
		units = append(units, backupUnit("backup", *req.Site), backupUnit("last-backup", *req.Site), backupUnit("restore", *req.Site))
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", units)
	if err != nil {
		slog.Warn("cannot tell whether a backup runs", "error", err)
	}
	for _, unit := range shown {
		list.Running = list.Running || jobRuns(unit)
	}
	if req.Site == nil {
		return list, nil
	}
	list.Restoring = a.restores(*req.Site, shown[backupUnit("restore", *req.Site)], here[req.Site.String()])
	if last, ok := state.Restores[req.Site.String()]; ok && last.Gone != here[req.Site.String()] {
		list.LastRestore = &api.BackupRestored{Began: last.Began, Ended: last.Ended, Error: last.Error}
		if last.Ended.IsZero() && !list.Running {
			// Root may have started it, which has no unit. It has this lock then.
			release, err := a.acquireWithin(ctx, siteLock(*req.Site), time.Millisecond)
			if list.Running = err != nil; !list.Running {
				release()
			}
		}
	}
	return list, nil
}

// cutOffRun returns when a run of everything has begun that has neither ended nor goes on, or zero.
func (a *Agent) cutOffRun(name string, of *placeState, remote *RemoteConfig) (time.Time, error) {
	if of.Began.IsZero() {
		return time.Time{}, nil
	}
	if held, err := a.isHeld(runLock); held || err != nil {
		return time.Time{}, err
	}
	// It can have ended since the state was read.
	state, err := a.loadBackupState()
	if err != nil {
		return time.Time{}, err
	}
	now, _ := a.currentPlace(state, name, remote)
	if !now.Began.Equal(of.Began) {
		return time.Time{}, nil
	}
	return of.Began, nil
}

// repositoryOf returns the ID of the repository in a place: the settings are changed first and the state after that.
func repositoryOf(name string, of *placeState, remote *RemoteConfig) string {
	if name == api.BackupRemote {
		return cmp.Or(remote.Repository, of.Repository)
	}
	return of.Repository
}

// expiryProblem returns why nothing expires in a place. That it waits for a number is not what the last run has
// said: there may have been none yet since the place was connected, and the number ends it at once.
func expiryProblem(state *backupState, all answers, name string, of *placeState, remote *RemoteConfig) string {
	id, waits := repositoryOf(name, of, remote), waitsForRetention(of.ExpiryError)
	elsewhere := waits || state.notes(&repository{place: name, id: of.Repository}).Elsewhere
	switch {
	case !(name == api.BackupRemote && remote.AppendOnly) && all.asks(name, id, elsewhere):
		return noRetention
	case waits:
		return ""
	}
	return of.ExpiryError
}

// restores reports whether a site is being restored. unit is what showUnits says about the service in
// which the panel has that done, and here whether the server has the site.
func (a *Agent) restores(site ident.Domain, unit map[string]string, here bool) bool {
	if jobRuns(unit) || a.halfRestored(site) {
		return true
	}
	if here {
		return false // its backups have the lock as well
	}
	held, err := a.isHeld(siteLock(site)) // by the command of root, which has no service
	if err != nil {
		slog.Warn("cannot tell whether a site is being restored", "site", site.String(), "error", err)
	}
	return held
}

// newestOf returns the snapshot of a site that findSnapshot takes if nobody chooses one, or nil.
func (a *Agent) newestOf(snaps []api.BackupSnapshot) *api.BackupSnapshot {
	var best *api.BackupSnapshot
	for i := range snaps {
		if best == nil || better(fromShown(SiteSnapshot{BackupSnapshot: snaps[i]}), fromShown(SiteSnapshot{BackupSnapshot: *best}), a.now()) {
			best = &snaps[i]
		}
	}
	return best
}

// addNewest adds to all sites of a place the newest of its snapshots.
func addNewest(place api.BackupPlace, snaps []snapshot) {
	last := map[string]snapshot{}
	for _, snap := range snaps {
		if before, some := last[snap.Host]; !some || snap.Time.After(before.Time) {
			last[snap.Host] = snap
		}
	}
	for i := range place.Sites {
		if snap, some := last[place.Sites[i].Domain.String()]; some {
			place.Sites[i].Newest = new(snap.shown(place.Name))
		}
	}
}

// describePlace says how a place is. uids are those of the sites that are here.
func describePlace(name string, s *placeState, uids map[string]int, site *ident.Domain) api.BackupPlace {
	place := api.BackupPlace{Name: name, Since: s.Since, LastRun: s.LastRun, LastBegan: s.LastBegan, LastSuccess: s.LastSuccess, Error: s.Error, Checked: s.Checked, CheckError: s.CheckError, ExpiryError: s.ExpiryError, Own: s.Own}
	for _, host := range slices.Sorted(maps.Keys(s.Sites)) {
		domain, err := ident.ParseDomain(host)
		uid, here := uids[host]
		of := s.Sites[host].of(uid)
		if err != nil || !here || of.isNothing() {
			continue
		}
		described := api.BackupSite{Domain: domain, LastSuccess: of.LastSuccess, LastSaved: of.saved(), Lacks: of.Lacks, OfRun: of.OfRun, Error: of.Error, Note: of.Note}
		if site != nil && domain == *site {
			place.Site = &described
		} else if site == nil {
			place.Sites = append(place.Sites, described)
		}
		if of.Error != "" {
			place.Failing = append(place.Failing, described)
		}
	}
	return place
}

// nextBackup asks systemd when the next backup of everything runs. The time is zero if none will, or if the timer has
// started one that still runs: systemd only knows the next time once that has ended, and later is true then.
func (a *Agent) nextBackup(ctx context.Context) (next time.Time, later bool, err error) {
	for range 2 { // a backup can begin or end between the two questions
		if next, err = a.nextOfTimer(ctx); err != nil || !next.IsZero() {
			return next, false, err
		}
		shown, err := a.showUnits(ctx, "Id,ActiveState,SubState", []string{backupTimer})
		if err != nil {
			return next, false, err
		}
		timer := shown[backupTimer]
		if later = timer["ActiveState"] == "active" && timer["SubState"] == "running"; later || timer["ActiveState"] != "active" {
			return next, later, nil
		}
	}
	return next, false, nil
}

func (a *Agent) nextOfTimer(ctx context.Context) (time.Time, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"list-timers", "--all", "--output=json", backupTimer}})
	if err != nil {
		return time.Time{}, withStderr(err)
	}
	var timers []struct{ Next *int64 } // microseconds
	if err := json.Unmarshal([]byte(res.Stdout), &timers); err != nil {
		return time.Time{}, fmt.Errorf("systemctl list-timers: %w", err)
	}
	if len(timers) == 0 || timers[0].Next == nil || *timers[0].Next == 0 {
		return time.Time{}, nil
	}
	return time.UnixMicro(*timers[0].Next).UTC(), nil
}

// listSites implements api.OpSiteList.
func (a *Agent) listSites(_ context.Context, req api.SiteListQuery, _ rpc.Progress) (api.SiteList, error) {
	list := api.SiteList{Sites: []api.SiteRecord{}}
	accts, err := a.loadAccounts()
	if err != nil {
		return list, err
	}
	for _, user := range slices.Sorted(maps.Keys(accts.Users)) {
		domain := accts.Users[user].Domain
		if slices.Contains(req.Except, domain) {
			continue
		}
		if moving, err := a.moving(domain); err != nil || moving {
			if err != nil {
				slog.Error("cannot tell the panel about a site", "site", domain.String(), "error", err)
			}
			continue
		}
		record, ok, err := a.settledSite(domain)
		if err != nil {
			slog.Error("cannot tell the panel about a site", "site", domain.String(), "error", err)
		}
		if ok {
			list.Sites = append(list.Sites, record)
		} else {
			list.Unsettled = append(list.Unsettled, domain)
		}
	}
	return list, nil
}

// moving reports whether a site is being changed or restored right now.
func (a *Agent) moving(domain ident.Domain) (bool, error) {
	if busy, _ := a.running(); busy == domain {
		return true, nil
	}
	journal, err := a.loadJournal(domain)
	return err == nil && journal != nil && journal.unsettled(), err
}

// settledSite is siteSettings for a site whose last change was not interrupted.
func (a *Agent) settledSite(domain ident.Domain) (record api.SiteRecord, ok bool, err error) {
	if kind, err := a.unfinished(domain.String()); err != nil || kind != "" {
		return record, false, err
	}
	return a.siteSettings(domain)
}

// siteSettings returns what the panel stores about a site, if it was created.
func (a *Agent) siteSettings(domain ident.Domain) (record api.SiteRecord, ok bool, err error) {
	spec, err := a.loadSpec(specPath(domain))
	if err != nil || spec == nil {
		return record, false, err
	}
	record.Spec = *spec
	if record.CronJobs, err = a.loadCronJobs(spec.User.String()); err != nil {
		return record, false, err
	}
	if record.Redis, _, err = a.loadRedis(spec.User.String()); err != nil {
		return record, false, err
	}
	if record.Programs, _, err = a.loadPrograms(spec.User.String()); err != nil {
		return record, false, err
	}
	record.SSHKeys, err = a.namedSSHKeys(spec.User.String())
	return record, err == nil, err
}

// namedSSHKeys returns the keys of a site with their names, which are in the
// comments of the file of sshd. A line that somebody has written by hand and that the panel
// cannot store, such as one with options, is left out: it must not be what keeps the site
// from its backups. The SSH tab of the site shows it.
func (a *Agent) namedSSHKeys(user string) ([]api.SSHKey, error) {
	data, err := os.ReadFile(a.at(sshKeysPath(user)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []api.SSHKey
	for line := range strings.Lines(string(data)) {
		fields := strings.SplitN(strings.TrimSpace(line), " ", 3)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		key, err := ident.ParseSSHKey(fields[0] + " " + fields[1])
		if err != nil || len(keys) == api.MaxSSHKeys || slices.ContainsFunc(keys, func(k api.SSHKey) bool { return k.Key == key }) {
			continue
		}
		name := "key"
		if len(fields) == 3 && ident.CheckSSHKeyName(fields[2]) == nil {
			name = fields[2]
		}
		keys = append(keys, api.SSHKey{Name: name, Key: key})
	}
	return keys, nil
}

// spaceLeft returns the free and the whole space of the file system of path, as far
// as root may use it.
func spaceLeft(path string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	// Bavail: what is reserved for root is for the system and not for backups.
	return uint64(st.Bavail) * uint64(st.Bsize), uint64(st.Blocks) * uint64(st.Bsize), nil
}

// spacePoll is how often the free space is looked at. Replaced by tests.
var spacePoll = time.Second

// reserve is how much of a disk backups and restores leave free, for the sites and
// the databases.
func reserve(total uint64) uint64 {
	const gigabyte = 1 << 30
	return min(max(total/20, gigabyte), 10*gigabyte, total/4)
}

// lastReserve is what a backup leaves free that goes to another place. It only has its dumps
// here, and only for a moment. A disk that is nearly full must not keep the sites from having
// a new backup there: that is when they need it most.
func lastReserve(total uint64) uint64 { return reserve(total) / 5 }

// spareFor is what a backup in a repository has to leave free on this server.
func (r *repository) spareFor() func(total uint64) uint64 {
	if r.remote == nil {
		return reserve
	}
	return lastReserve
}

// noSpace says that a disk is too full. It is for the user.
type noSpace struct {
	path              string
	free, need, spare uint64
}

func (e *noSpace) Error() string {
	text := fmt.Sprintf("the disk with %s has only %s free", e.path, formatSize(e.free))
	if e.need > 0 {
		text += fmt.Sprintf(" and this needs about %s", formatSize(e.need))
	}
	return text + fmt.Sprintf("; %s stay free for the sites and databases. Make room or use a larger disk", formatSize(e.spare))
}

func formatSize(n uint64) string {
	size, unit := float64(n), 0
	for ; size >= 1024 && unit < 4; unit++ {
		size /= 1024
	}
	return fmt.Sprintf("%.1f %s", size, []string{"B", "KB", "MB", "GB", "TB"}[unit])
}

// needSpace refuses to begin with something that writes about need bytes to path.
func (a *Agent) needSpace(path string, need uint64) error { return a.needRoom(path, need, reserve) }

// needRoom is needSpace for something that leaves another amount free.
func (a *Agent) needRoom(path string, need uint64, leaves func(total uint64) uint64) error {
	free, total, err := a.space(a.at(path))
	if err != nil {
		return err
	}
	if spare := leaves(total); free < need+spare {
		return &noSpace{path, free, need, spare}
	}
	return nil
}

// watchSpace returns a context that ends when one of these disks gets too full.
// context.Cause then has a noSpace. The caller must call stop, after which nobody looks at them any more.
func (a *Agent) watchSpace(ctx context.Context, leaves func(total uint64) uint64, paths ...string) (watched context.Context, stop func()) {
	watched, cancel := context.WithCancelCause(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			for _, path := range paths {
				if err := a.needRoom(path, 0, leaves); err != nil {
					cancel(err)
					return
				}
			}
			select {
			case <-watched.Done():
				return
			case <-time.After(spacePoll):
			}
		}
	}()
	return watched, func() {
		cancel(context.Canceled)
		<-ended
	}
}

// spaceError returns why watchSpace has ended a context, or err.
func spaceError(watched context.Context, err error) error {
	var full *noSpace
	if err != nil && errors.As(context.Cause(watched), &full) {
		return full
	}
	return err
}

// lineWriter passes on what is written to it by lines.
type lineWriter struct {
	line func(string)
	rest []byte
}

const maxLine = 1 << 20

func (w *lineWriter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b != '\n' {
			if len(w.rest) < maxLine {
				w.rest = append(w.rest, b)
			}
			continue
		}
		w.line(string(w.rest))
		w.rest = w.rest[:0]
	}
	return len(p), nil
}
