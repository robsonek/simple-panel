package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"strconv"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on the scheduled jobs of sites. A job runs as the user of its site.
const (
	// OpCronApply takes a CronApply with all jobs of a site that the panel knows, and
	// removes those that it names. Jobs of a disabled site are kept, but do not run.
	OpCronApply = "cron.apply"

	// OpCronRun takes a CronStart and starts the job now, unless it runs already or, with
	// Overlap, has MaxCronOverlap runs. It does not wait for the job to end. It fails with a conflict if the server has
	// another command under this number: a change may not have got there.
	OpCronRun = "cron.run"

	// OpCronStop takes a CronRef and ends all runs of the job, if there are any.
	// The job stays scheduled.
	OpCronStop = "cron.stop"

	// OpCronStatus takes a SiteRef and returns a CronStatus.
	OpCronStatus = "cron.status"

	// OpCronOutput takes a CronRef and returns a CronOutput.
	OpCronOutput = "cron.output"
)

const (
	// MaxCronJobs is how many jobs a site can have.
	MaxCronJobs = 50

	// MaxCronOverlap is how many runs of a job with Overlap there can be at the same time.
	// cron-start.sh has the same number.
	MaxCronOverlap = 10

	// CronOutputLimit is how much of the end of a job's output is kept.
	CronOutputLimit = 64 << 10

	// CronRunLimit is the largest a stored CronRun can be.
	CronRunLimit = 4 << 10

	// CronDir holds what the agent knows about the jobs, a directory per user
	// with two files per job: see CronJobFile and CronCommandFile. The user may
	// read them.
	CronDir = "/etc/simple-panel/cron"

	// SiteBinDir holds a directory per user that is first in the PATH of its
	// jobs and SSH sessions. Only root can change it.
	SiteBinDir = "/etc/simple-panel/bin"

	// CronResultDir is where the results of jobs are, below the directory of the
	// site. It belongs to the site, so whatever is read there is untrusted.
	CronResultDir = ident.PanelDir + "/cron"
)

// CronJobFile is the name of the file of a job in its directory below CronDir.
func CronJobFile(id int64) string { return fmt.Sprintf("%d.json", id) }

// CronCommandFile is the file next to it that has the command alone, followed by
// a newline, for when the panel is gone.
func CronCommandFile(id int64) string { return fmt.Sprintf("%d.command", id) }

// CronRunFile is where the CronRun of a job is, below the directory of the site,
// and CronLogFile where the end of its output is. slot is 0, or for a job with Overlap from 1
// to MaxCronOverlap: each of the runs that there can be at the same time has files of its own.
func CronRunFile(id int64, slot int) string { return cronResult(id, slot, ".json") }
func CronLogFile(id int64, slot int) string { return cronResult(id, slot, ".log") }

func cronResult(id int64, slot int, suffix string) string {
	name := strconv.FormatInt(id, 10)
	if slot > 0 {
		name += "@" + strconv.Itoa(slot)
	}
	return path.Join(CronResultDir, name+suffix)
}

// CronJob is a command that runs at certain times.
type CronJob struct {
	ID       int64 // positive, never used again, also not after a new installation
	Schedule ident.CronExpr
	Command  string // one line, see ident.CheckCronCommand
	Enabled  bool   // runs at the times of Schedule
	// Overlap: it is started even if the previous run is still going on. Versions before 0.2
	// do not know it, and their records and backups mean false.
	Overlap bool `json:",omitempty"`
}

// CronApply has all jobs of a site that the panel knows. The server can have more, for
// example from before the panel was installed again. Those stay unless Remove names them.
type CronApply struct {
	Site ident.Domain
	User ident.SiteUser // ident.DeriveSiteUser(Site)
	Jobs []CronJob
	// Remove has the IDs of jobs that go, if they are there. It must be there even if it is
	// empty: a request of an earlier version has none, and meant that all others go.
	Remove []int64
}

// CronRef names a job of a site.
type CronRef struct {
	Site ident.Domain
	ID   int64
}

// CronStart names a job of a site and the command that it is to run.
type CronStart struct {
	Site    ident.Domain
	ID      int64
	Command string // CronJob.Command
}

// CronCommandID tells one command from another, for CronRun.Of.
func CronCommandID(command string) string {
	sum := sha256.Sum256([]byte(command))
	return hex.EncodeToString(sum[:16])
}

// CronRun describes the last run of a job. The site can write it, so nothing in
// it is certain.
type CronRun struct {
	Start     time.Time
	End       time.Time // zero while it runs, or if it could not be recorded
	ExitCode  int       // if it ended by itself
	Signal    int       // that ended it, or 0
	Truncated bool      // the output was longer than CronOutputLimit
	Error     string    // why the command could not be run, or CronNoSense
	Of        string    // CronCommandID of the command, "" if an earlier version ran it
}

// CronNoSense is the CronRun.Error of a record in which nothing can be right.
const CronNoSense = "the recorded result makes no sense"

// CronStatus describes the jobs of a site as they are on the server.
type CronStatus struct {
	// Problem says why no job starts at its time, or is empty.
	Problem string
	// SiteEnabled is whether the server has the site enabled, which can differ from the panel. A disabled site has no table
	// of cron. It is nil if there is no such site, and from an agent before 0.6.
	SiteEnabled *bool
	// Zone is the name of the time zone of the server, in which schedules are.
	Zone string
	Jobs []CronJobStatus // sorted by ID
	// Drift lists how the files of the jobs differ from what they should be, so that a job may start at another time than
	// Next, or not at all. Applying the jobs again repairs it. Shared is the same for what other things need as well, and
	// that is only repaired by applying the site.
	Drift, Shared []string
}

// CronJobStatus describes one job.
type CronJobStatus struct {
	ID int64
	// Running: the run that was started last goes on, or is about to begin.
	Running bool
	// Runs is how many runs go on, 0 or 1 without Overlap.
	Runs int
	// Last is the run that was started last, nil if there was none or it cannot be read.
	Last *CronRun
	// Skipped is when cron last wanted to start a job with Overlap that had MaxCronOverlap
	// runs, so that nothing was started. Zero if that has not happened.
	Skipped time.Time
	// Missed is the first time since the last recorded run that the job was due, if it was due once more after that and no run
	// is recorded. It counts from when cron began to run or the jobs of the site were written, if that is later. Before is when
	// the job was due first after the last run and before that moment: no run is recorded for that either, and nobody can say
	// whether there should be one. Without Looked, neither is known.
	Missed, Before time.Time
	Looked         bool
	// Problem says what systemd reports to be wrong with the job, or is empty.
	Problem string
	// Next is when cron starts it next, in the time zone of the server; zero if
	// it does not.
	Next time.Time
	// The job as the server has it, for those that the panel does not know.
	Schedule, Command string
	Enabled, Overlap  bool
}

// CronOutput is the last run of a job and the end of what it wrote.
type CronOutput struct {
	CronJobStatus
	Zone   string
	Output []byte // at most CronOutputLimit bytes, whatever the job wrote
	// AllRead: see LogTail. The file belongs to the site, and so do the records that say which run was the last.
	AllRead bool
}
