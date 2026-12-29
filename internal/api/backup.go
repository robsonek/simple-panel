package api

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on backups. There is none that deletes a backup, shortens how long
// they are kept, turns them off or tells anything secret about where they are:
// backups have to survive a web process that somebody else has taken over. Root
// does all that on the server with "simple-panel backup".
const (
	// OpBackupRun takes a BackupRun and starts a backup, which goes on by itself
	// after the answer. OpBackupList tells what became of it. At most
	// MaxManualBackups can be started within an hour.
	OpBackupRun = "backup.run"

	// OpBackupList takes a BackupQuery and returns a BackupList. It tells what is
	// known on this server, without asking the remote repository.
	OpBackupList = "backup.list"

	// OpBackupRestore takes a BackupRestore. The site must exist. It makes a backup
	// of the present state first, and does nothing if that fails.
	OpBackupRestore = "backup.restore"

	// OpSiteRestore takes a SiteRestore and brings a site back that is not on the server, all of it.
	// It is refused if the site is there, so it never replaces anything: that is OpBackupRestore,
	// which in turn never creates a site.
	OpSiteRestore = "site.restore"

	// OpBackupSchedule takes a BackupSchedule.
	OpBackupSchedule = "backup.schedule"

	// OpSiteList takes a SiteListQuery and returns a SiteList: what a panel that has
	// lost its database, or never had these sites, needs to know about them.
	OpSiteList = "site.list"
)

// Values of BackupPlace.Name and BackupRestore.Place.
const (
	BackupLocal  = "local"  // on this server
	BackupRemote = "remote" // on S3 or SFTP
)

// Values of BackupSnapshot.Reason. It is empty for all others.
const (
	BackupBeforeRestore  = "restore"
	BackupBeforeDeletion = "deletion"
)

// MaxManualBackups is how many backups can be started within an hour.
const MaxManualBackups = 4

// BackupHours are the values of BackupSchedule.Hours.
var BackupHours = []int{1, 6, 12, 24}

// BackupRun asks for a backup of one site, or of everything.
type BackupRun struct{ Site *ident.Domain }

// BackupQuery asks for the state of the backups, and for the snapshots of a site
// if one is given.
type BackupQuery struct{ Site *ident.Domain }

// BackupSchedule says how often everything is backed up.
type BackupSchedule struct{ Hours int }

func (s BackupSchedule) Check() error {
	if !slices.Contains(BackupHours, s.Hours) {
		return errors.New("backups run every 1, 6, 12 or 24 hours")
	}
	return nil
}

// BackupRestore replaces the files or the databases of a site, or both.
type BackupRestore struct {
	Site      ident.Domain
	Place     string // BackupLocal or BackupRemote
	Snapshot  string // BackupSnapshot.ID
	Files     bool
	Databases bool
}

var snapshotID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (r BackupRestore) Check() error {
	if err := checkSnapshot(r.Place, r.Snapshot); err != nil {
		return err
	}
	if !r.Files && !r.Databases {
		return errors.New("choose the files, the databases or both")
	}
	return nil
}

// SiteRestore brings back a site with everything that a backup of it has.
type SiteRestore struct {
	Site     ident.Domain
	Place    string // BackupLocal or BackupRemote
	Snapshot string // BackupSnapshot.ID
}

func (r SiteRestore) Check() error { return checkSnapshot(r.Place, r.Snapshot) }

func checkSnapshot(place, id string) error {
	switch {
	case place != BackupLocal && place != BackupRemote:
		return errors.New("the place of the backup must be local or remote")
	case !snapshotID.MatchString(id):
		return errors.New("this is not the ID of a backup")
	}
	return nil
}

// BackupList is the state of the backups of this server.
type BackupList struct {
	Ready       bool      // there is a repository on this server
	Hours       int       // see BackupSchedule
	Next        time.Time // zero if none is scheduled, or for one of the next two reasons
	NextLater   bool      // the timer has started a backup, and has its next time only once that has ended
	NextUnknown bool      // systemd does not tell
	Running     bool      // of everything, or of the site that was asked for
	// Restoring: the site that was asked for is being restored. Running also counts backups, of
	// which none has to do with a site that is not on the server.
	Restoring bool
	Places    []BackupPlace
	Snapshots []BackupSnapshot // of the site that was asked for, the newest first
	// Newest is the one of Snapshots that a restore takes if nobody chooses one: not always the
	// first, because that may have a state that was given up, or a time in the future.
	Newest      *BackupSnapshot
	Deleted     []DeletedSite   // that can still be restored
	LastRestore *BackupRestored // of the site that was asked for, if there was one
}

// BackupRestored is how a restore went.
type BackupRestored struct {
	Began time.Time
	// Ended is zero if the restore has not come to its end: it goes on if
	// BackupList.Running is set, and otherwise it was cut off.
	Ended time.Time
	Error string // why the site was not restored
}

// BackupPlace is a repository. The times are zero if there was none yet.
type BackupPlace struct {
	Name    string
	Address string // where it is, without any secret; "" if that is not known
	// Since is when this server began to use the place, or zero if that was not recorded.
	Since   time.Time `json:",omitzero"`
	LastRun time.Time // of everything
	// LastBegan is when that run had begun, or zero if that was not recorded. A site whose last backup is older was left out,
	// because something else was at work with it.
	LastBegan time.Time `json:",omitzero"`
	// CutOff is when a later run had begun that has not come to its end, for example because the server was restarted. It is
	// zero while one goes on.
	CutOff time.Time `json:",omitzero"`
	// CutOffUnknown: nobody can tell whether such a run goes on.
	CutOffUnknown bool      `json:",omitempty"`
	LastSuccess   time.Time // the last run in which everything was saved
	Error         string    // why the last run was no success
	Checked       time.Time
	CheckError    string // what the last check found
	ExpiryError   string // why no old backup was deleted in the last run
	KeepsAll      bool   // this server never deletes anything there
	// Keep says which backups stay there. It means nothing if KeepsAll or AsksRetention is set.
	Keep BackupKeep
	// AsksRetention: nothing expires there until root says for how long to keep backups.
	AsksRetention bool
	// Own is how the place does itself, which a single site cannot change. It is nil before the first run of
	// everything after an update from a version that did not tell the two apart.
	Own     *PlaceItself
	Site    *BackupSite
	Failing []BackupSite // whose last backup failed
	Sites   []BackupSite // all, if no single one was asked for
}

// PlaceItself is what the runs of everything say about a place without its sites, unless all of them failed.
type PlaceItself struct {
	LastSuccess time.Time
	Error       string
	Whole       bool // nothing could be saved there, of no site
}

// BackupKeep says which backups of each site stay in a place: all of the last days, and the newest one of
// each of the last weeks and months that have one. After a time without any backup, these are not the present week
// or month, nor those before it, so no text may say that.
type BackupKeep struct {
	Days          int
	Weeks, Months int // 0 for none beyond the days
}

// String goes on after "kept for".
func (k BackupKeep) String() string {
	text := fmt.Sprintf("%d days", k.Days)
	if beyond := k.Beyond(); beyond != "" {
		text += ", and " + beyond
	}
	return text
}

// Beyond says which backups stay for longer than the days, or returns "" if none do.
func (k BackupKeep) Beyond() string {
	each := func(n int, name string) string {
		if n == 1 {
			return "the latest " + name + " that has one"
		}
		return fmt.Sprintf("each of the last %d %ss that have one", n, name)
	}
	var of []string
	switch {
	case k.Weeks > 1 && k.Months > 1:
		of = []string{fmt.Sprintf("each of the last %d weeks and %d months that have one", k.Weeks, k.Months)}
	default:
		if k.Weeks > 0 {
			of = append(of, each(k.Weeks, "week"))
		}
		if k.Months > 0 {
			of = append(of, each(k.Months, "month"))
		}
	}
	if len(of) == 0 {
		return ""
	}
	return "the newest one of " + strings.Join(of, " and of ")
}

// BackupSite is how the backups of one site go.
type BackupSite struct {
	Domain      ident.Domain
	LastSuccess time.Time
	Error       string // of the last one
	Note        string // what the last one had to leave out
	// LastSaved is LastSuccess, or later if a backup has everything but databases that MariaDB has lost. Lacks has these
	// if the last one was like that.
	LastSaved time.Time `json:",omitzero"`
	Lacks     []string  `json:",omitempty"`
	// OfRun: a run of everything has come to the site and has ended. Before that, nobody could expect a backup.
	OfRun bool `json:",omitempty"`
	// Newest is the newest snapshot of the site in the place, or nil. Only BackupPlace.Sites has it.
	Newest *BackupSnapshot `json:",omitempty"`
}

// BackupSnapshot is a backup of a site.
type BackupSnapshot struct {
	Place  string
	ID     string
	Time   time.Time
	Size   int64 // of the files and dumps in it
	Reason string
	// Lacking: MariaDB had lost a database of the site, so it has everything but that.
	Lacking bool
}

// DeletedSite has backups, but is not on this server.
type DeletedSite struct {
	Domain ident.Domain
	Last   time.Time // of its last backup
	Places []string
	// Newest has its newest snapshot in each of Places, in the same order.
	Newest []BackupSnapshot
	// Expires: somebody has deleted it, and its backups go in all places once they are
	// old enough. Those of a site that was lost in another way stay.
	Expires bool
}

// SiteListQuery asks for all sites but these.
type SiteListQuery struct{ Except []ident.Domain }

// SiteList is the answer. A site that is being created, deleted or restored right now is in
// neither list.
type SiteList struct {
	Sites []SiteRecord
	// Unsettled are sites whose last change did not finish or whose settings cannot be read.
	Unsettled []ident.Domain
}

// SiteRecord is everything that the panel stores about a site.
type SiteRecord struct {
	Spec     SiteSpec
	CronJobs []CronJob
	SSHKeys  []SSHKey
	// Redis has the instances, without their data. Without any it is left out: versions before 0.3
	// refuse a record with a field that they do not know.
	Redis []RedisInstance `json:",omitempty"`
	// Programs are left out without any, for the same reason.
	Programs []Program `json:",omitempty"`
}
