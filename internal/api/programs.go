package api

import (
	"path/filepath"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on the programs of sites that run all the time, such as a worker of a queue. A program
// runs as the user of its site, and can do what a cron job of the site can do.
//
// None of them waits until a program has finished its work, which can take hours, but for a program
// that goes: that is ended after ProgramGrace.
const (
	// OpProgramsApply takes a ProgramsApply, sets up the programs in it, and removes those that it
	// names. A program starts again if its command has changed. Those of a disabled site are kept, but
	// do not run. When a site is disabled, they have ProgramGrace.
	OpProgramsApply = "programs.apply"

	// OpProgramRestart takes a ProgramRef, and returns once the restart is accepted. A program that is
	// finishing its work already is not disturbed: it starts again after that in any case. It ends a pause.
	OpProgramRestart = "programs.restart"

	// OpProgramsStatus takes a SiteRef and returns a ProgramsStatus.
	OpProgramsStatus = "programs.status"

	// OpProgramOutput takes a ProgramRef and returns a ProgramOutput.
	OpProgramOutput = "programs.output"
)

const (
	// MaxPrograms is how many programs a site can have.
	MaxPrograms = 10

	// DefaultStopMinutes is what a new program gets as Program.StopMinutes, and MaxStopMinutes the
	// most that it can have. The least is 1.
	DefaultStopMinutes = 10
	MaxStopMinutes     = 180

	// ShutdownMinutes is the most that a program gets when the server restarts, whatever its
	// StopMinutes are. program-end.sh has the same number.
	ShutdownMinutes = 10

	// ProgramGrace is how long a program has to end that goes, or whose site is restored, deleted or
	// disabled. program-end.sh has the same number.
	ProgramGrace = 30 * time.Second

	// ProgramDir holds a directory per user with the programs of its site: for each a file NAME.command with
	// the command alone, which the user may read.
	ProgramDir = "/etc/simple-panel/programs"

	// SiteReloadPrograms is the first word of the line with the names of the programs that start again, in what
	// reload.service.tmpl prints for "simple-panel site reload".
	SiteReloadPrograms = "programs"

	// ProgramOutputLimit is how much of the end of the output of a program is returned.
	ProgramOutputLimit = 64 << 10
)

// ProgramPause is the file of a program that has something in it as long as the program is paused, and ProgramSays
// is where its script writes how it is, see program-run.sh. Both belong to the site, in a directory of root.
func ProgramPause(domain ident.Domain, name string) string {
	return filepath.Join(SiteLogDir, domain.String(), "program-"+name+".pause")
}

func ProgramSays(domain ident.Domain, name string) string {
	return filepath.Join(SiteLogDir, domain.String(), "program-"+name+".state")
}

// Program is a command that runs all the time.
type Program struct {
	Name    ident.ProgramName
	Command string // one line, see ident.CheckCronCommand
	// StopMinutes is how long it may go on with what it is doing after it was asked to end. A change counts from
	// the next time on that it is asked.
	StopMinutes int
	Enabled     bool
	// Apart: it has nothing to do with the code of the site. So what gives the others new code leaves it alone:
	// "simple-panel site reload", an update or an extension of PHP, and another version of PHP. It is left out if it
	// is false, because the backups of a site have this, and a version before 0.4 refuses what it does not know.
	Apart bool `json:",omitempty"`
}

// ProgramsApply has the programs of a site that are to be set up or changed. All others stay as they are: a
// request about one of them says nothing about another one, which can be different on the server than the
// panel shows it.
type ProgramsApply struct {
	Site     ident.Domain
	User     ident.SiteUser // ident.DeriveSiteUser(Site)
	Programs []Program
	// Remove has the names of those that go, if they are there. It must be there even if it is empty.
	Remove []ident.ProgramName
	// New has those of Programs that the server does not have, so far as the panel knows. If it has one, nobody
	// has seen that, so the request is refused as a whole.
	New []ident.ProgramName `json:",omitempty"`
}

// ProgramRef names a program of a site.
type ProgramRef struct {
	Site ident.Domain
	Name ident.ProgramName
}

// Values of ProgramStatus.State.
const (
	ProgramRuns = "running"
	// ProgramFinishing: it was asked to end, and may first finish what it is doing, see ProgramStatus.Until.
	ProgramFinishing = "finishing"
	ProgramWaits     = "waiting" // it has ended, and starts again after a pause, or once something else is ready
	// ProgramBroken: it has ended with an error at least three times in a row, each time within a minute.
	// Or systemd cannot start it at all, for example because the site has used up its processes. It is
	// started again and again nevertheless, at most once in a minute.
	ProgramBroken = "broken"
	ProgramOff    = "off" // it does not run, and nothing starts it by itself
	// ProgramPausing: somebody has asked for a pause with "simple-panel program stop", usually the site itself, and
	// the program may first finish what it is doing, for which there is no limit. ProgramPaused: it has ended, and
	// starts again with "simple-panel program start", or once somebody restarts it in the panel. Both are what
	// files of the site say.
	ProgramPausing = "pausing"
	ProgramPaused  = "paused"
)

// ProgramsStatus describes the programs of a site as they are on the server.
type ProgramsStatus struct {
	Programs []ProgramStatus // sorted by name
}

// ProgramStatus describes one program. State, times and memory come from systemd, but for a pause. But the site can
// end its own processes, and it decides how a program ends.
type ProgramStatus struct {
	Program           // as it was applied last
	State   string    // one of those above
	Since   time.Time // when that has begun, or zero. For a pause it is when somebody has asked for it
	// Until is when a program that is finishing is cut off, or zero if that is not known. It does not follow from
	// StopMinutes, which can have changed since it was asked to end: a new time counts from the next end on. And
	// the server may have begun to restart, or the site was disabled.
	Until time.Time
	// PauseUnknown: it runs for systemd, and it cannot be told whether it works or stands still: what the site has written
	// about a pause cannot be read, or makes no sense.
	PauseUnknown bool `json:",omitempty"`
	// Restoring: a restore has stopped the programs of the site, or has been cut off. They start by themselves
	// once it has ended or was undone, and cannot be changed before that.
	Restoring bool
	// MemoryBytes is what all of its processes use together, with the files that they have read, or 0.
	MemoryBytes int64
	// Crashes is how often it has ended with an error since the server was started, or since somebody
	// has restarted or changed it with the panel.
	Crashes int
	// Unfinished: its last change was cut off. It can still run with the command from before that, or run
	// although it is switched off.
	Unfinished bool
	// LastEnd is the last time in that period that it has ended without being asked, or nil.
	LastEnd *ProgramEnd
}

// ProgramEnd is how a program has ended.
type ProgramEnd struct {
	At       time.Time
	ExitCode int // if it ended by itself; 0 is no error
	Signal   int // that ended it, or 0
}

// ProgramOutput is a program and the end of what it wrote.
type ProgramOutput struct {
	ProgramStatus
	Output []byte // at most ProgramOutputLimit bytes, whatever the program wrote
	// AllRead: see LogTail. The log belongs to the site.
	AllRead bool
}
