package api

import (
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on the programs of sites that run all the time, such as a worker of a queue. A program
// runs as the user of its site, and can do what a cron job of the site can do.
//
// None of them waits until a program has finished its work, which can take hours, but for a program
// that goes: that is ended after ProgramGrace.
const (
	// OpProgramsApply takes a ProgramsApply with all programs of a site that the panel knows, and
	// removes those that it names. A program starts again if its command has changed. Those of a
	// disabled site are kept, but do not run.
	OpProgramsApply = "programs.apply"

	// OpProgramRestart takes a ProgramRef, and returns once the restart is accepted. A program that is
	// finishing its work already is not disturbed: it starts again after that in any case.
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

	// ProgramGrace is how long a program has to end that goes, or whose site is restored or deleted.
	ProgramGrace = 30 * time.Second

	// ProgramDir holds a directory per user with the programs of its site: for each a file NAME.command with
	// the command alone, which the user may read.
	ProgramDir = "/etc/simple-panel/programs"

	// ProgramOutputLimit is how much of the end of the output of a program is returned.
	ProgramOutputLimit = 64 << 10
)

// Program is a command that runs all the time.
type Program struct {
	Name    ident.ProgramName
	Command string // one line, see ident.CheckCronCommand
	// StopMinutes is how long it may go on with what it is doing after it was asked to end.
	StopMinutes int
	Enabled     bool
}

// ProgramsApply has all programs of a site that the panel knows. The server can have more, for example
// from before the panel was installed again. Those stay unless Remove names them.
type ProgramsApply struct {
	Site     ident.Domain
	User     ident.SiteUser // ident.DeriveSiteUser(Site)
	Programs []Program
	// Remove has the names of those that go, if they are there. It must be there even if it is empty.
	Remove []ident.ProgramName
	// Keep has those of Programs that this request is not about. The server can have them otherwise than the
	// panel, for example since root has restored the site. Such a one stays as the server has it, so that
	// whoever changes one program does not change another one with it.
	Keep []ident.ProgramName `json:",omitempty"`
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
	ProgramRuns      = "running"
	ProgramFinishing = "finishing" // it was asked to end, and may go on until Since plus StopMinutes
	ProgramWaits     = "waiting"   // it has ended, and starts again after a pause, or once something else is ready
	// ProgramBroken: it has ended with an error at least three times in a row, each time within a minute.
	// It is started again and again nevertheless, at most once in a minute.
	ProgramBroken = "broken"
	ProgramOff    = "off" // it does not run, and nothing starts it by itself
)

// ProgramsStatus describes the programs of a site as they are on the server.
type ProgramsStatus struct {
	Programs []ProgramStatus // sorted by name
}

// ProgramStatus describes one program. State, times and memory come from systemd. But the site can end its
// own processes, and it decides how a program ends.
type ProgramStatus struct {
	Program           // as it was applied last
	State   string    // one of those above
	Since   time.Time // when that has begun, or zero
	// MemoryBytes is what all of its processes use together, with the files that they have read, or 0.
	MemoryBytes int64
	// Crashes is how often it has ended with an error since the server was started, or since somebody
	// has restarted or changed it with the panel.
	Crashes int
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
}
