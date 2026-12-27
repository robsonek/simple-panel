package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// The programs of a site that run all the time are in the store of the panel, and every change goes to the
// agent as a job of the queue. The agent knows how they are, and what they have written.
//
// The server can have programs otherwise than the panel: a change has failed, or root has restored the site.
// The pages say so, and nothing is settled without a word. So a form is only accepted if the panel and the
// server still are as its page has shown them, see sitePrograms.version, and a request has only the program
// that the form is about. To apply all of them again is a decision of its own, and the page says what it
// changes.

const (
	programsVersionField = "programs_version" // see sitePrograms.version

	// programTicksField is in a form that asks whether a program is restarted for new code. The one of a page from
	// before version 0.4 does not, and that it says nothing about it is no answer.
	programTicksField = "asks_newcode"

	programsChanged = "The programs of this site were changed meanwhile, so nothing was done."

	// youngProgram is how long after its start a program is looked at again and again. After a minute, one
	// that ends with an error is not one that cannot run at all.
	youngProgram = 2 * time.Minute

	// stopAsking is the status with which htmx asks no more.
	stopAsking = 286
)

// sitePrograms are the programs of a site, as the panel wants them and as the server has them.
type sitePrograms struct {
	site   store.Site
	list   store.ProgramList
	server []api.ProgramStatus
	silent error // why the agent has not told what the server has
}

// programsOfSite reads the programs of the site that the path names.
func (s *server) programsOfSite(r *http.Request) (all sitePrograms, err error) {
	if all.site, err = s.phpSite(r); err != nil {
		return all, err
	}
	err = s.readPrograms(r.Context(), &all)
	return all, err
}

func (s *server) readPrograms(ctx context.Context, all *sitePrograms) (err error) {
	if all.list, err = s.Store.Programs(ctx, all.site.ID); err != nil {
		return err
	}
	all.ask(ctx, s)
	return nil
}

func (all *sitePrograms) ask(ctx context.Context, s *server) {
	state, err := callAgent[api.ProgramsStatus](ctx, s, api.OpProgramsStatus, api.SiteRef{Domain: all.site.Spec.Domain})
	all.server, all.silent = state.Programs, err
}

// version tells what a page has shown from what is there when its form arrives: the list of the panel, and
// what the server has, without how the programs do.
func (all sitePrograms) version() string {
	if all.silent != nil {
		return fmt.Sprintf("%d-unknown", all.list.Version())
	}
	type present struct {
		api.Program
		Unfinished bool
	}
	programs := make([]present, 0, len(all.server))
	for _, one := range all.server {
		programs = append(programs, present{one.Program, one.Unfinished})
	}
	data, err := json.Marshal(programs)
	if err != nil {
		return "" // no form has this
	}
	return fmt.Sprintf("%d-%x", all.list.Version(), sha256.Sum256(data))
}

func (all sitePrograms) onServer(name ident.ProgramName) *api.ProgramStatus {
	if i := slices.IndexFunc(all.server, func(one api.ProgramStatus) bool { return one.Name == name }); i >= 0 {
		return &all.server[i]
	}
	return nil
}

func (all sitePrograms) listed(name ident.ProgramName) *api.Program {
	if i := slices.IndexFunc(all.list.Programs, func(one api.Program) bool { return one.Name == name }); i >= 0 {
		return &all.list.Programs[i]
	}
	return nil
}

// settled reports whether a difference between the panel and the server is more than a matter of time, or
// of a restore whose settings the panel has not got yet.
func (all sitePrograms) settled() bool {
	pending, _ := splitApply(all.list.Applied)
	return pending == nil && all.site.Status() != store.SiteWorking && !all.site.Restored()
}

// count is how many programs the site has, in the panel or on the server.
func (all sitePrograms) count() int {
	n := len(all.server)
	for _, one := range all.list.Programs {
		if all.onServer(one.Name) == nil {
			n++
		}
	}
	return n
}

// programRow is a program on a page. It is as the server has it: that is what runs, and what a question or the
// form is about. Only if the server does not have it, if nobody knows, or while a change is on its way, it is
// as the panel wants it.
type programRow struct {
	api.Program
	Shown    string // the command, see visible
	Path     string // of its page
	Unlisted bool   // only the server has it
	Going    bool   // it was to be deleted, and may be there
	Differs  string // what the panel wants, if that is something else
	Halfway  bool   // its last change was not finished
	Facts    programFacts

	wanted  *api.Program       // as the panel lists it, or nil
	present *api.ProgramStatus // nil if the server does not have it, or nobody knows
	runs    bool               // it is to run on the server
}

// CanRestart reports whether the agent would restart it.
func (row programRow) CanRestart() bool { return row.runs }

// Unfinished is what the pages say if Halfway.
func (row programRow) Unfinished() string { return unfinishedProgram }

func (row programRow) OnServer() bool { return row.present != nil }

// programRow returns a program by its name. ok is false if neither the panel nor the server has it.
func (s *server) programRow(all sitePrograms, name ident.ProgramName) (row programRow, ok bool) {
	wanted, present := all.listed(name), all.onServer(name)
	pending, _ := splitApply(all.list.Applied)
	switch {
	case present != nil && (wanted == nil || pending == nil):
		row.Program = present.Program
	case wanted != nil:
		row.Program = *wanted
	default:
		return row, false
	}
	row.wanted, row.present, row.Unlisted = wanted, present, wanted == nil
	row.Shown, row.Path = visible([]byte(row.Command)), fmt.Sprintf("/sites/%d/program/%s", all.site.ID, name)
	row.Going = slices.Contains(all.list.Going, name)
	row.runs = present != nil && present.Enabled && all.site.Spec.Enabled
	missing := false
	if all.silent == nil && all.settled() {
		missing = present == nil
		row.Halfway = present != nil && present.Unfinished
		if wanted != nil && present != nil && *wanted != present.Program {
			row.Differs = "The panel has other settings for this program than the server:\n" + settingsBesides(*wanted, present.Program)
		}
	}
	switch {
	case present != nil:
		row.Facts = describeProgram(*present, all.site.Spec.Enabled)
	case missing:
		row.Facts = programFacts{Name: name.String(), State: &statusLabel{"Not on the server", "status-red"}}
	default:
		row.Facts = programFacts{Name: name.String()}
	}
	return row, true
}

// rows returns all programs, those of the panel and those that only the server has. While something is
// being applied, one of the latter is only a matter of time.
func (s *server) programRows(all sitePrograms) (listed, unlisted []programRow) {
	for _, one := range all.list.Programs {
		row, _ := s.programRow(all, one.Name)
		listed = append(listed, row)
	}
	for _, one := range all.server {
		if row, _ := s.programRow(all, one.Name); row.Unlisted && all.settled() {
			unlisted = append(unlisted, row)
		}
	}
	return listed, unlisted
}

// settingsBesides lists the settings of a program that another one with its name does not have, as the form
// calls them.
func settingsBesides(program, other api.Program) string {
	var settings []string
	if program.Command != other.Command {
		settings = append(settings, "Command: "+visible([]byte(program.Command)))
	}
	if program.StopMinutes != other.StopMinutes {
		settings = append(settings, "Time to finish its work: "+counted(program.StopMinutes, "minute")+".")
	}
	if program.Enabled != other.Enabled {
		settings = append(settings, map[bool]string{true: "It is switched on.", false: "It is switched off."}[program.Enabled])
	}
	if program.Apart != other.Apart {
		settings = append(settings, map[bool]string{true: isApart, false: "It is restarted for new code."}[program.Apart])
	}
	return strings.Join(settings, "\n")
}

// isApart is for a program that goes on over deployments and updates of PHP.
const isApart = "It is not restarted for new code."

// asWanted reports whether the server has a program as the panel wants it.
func asWanted(wanted api.Program, found *api.ProgramStatus) bool {
	return found != nil && found.Program == wanted && !found.Unfinished
}

// notRunning reports whether a program does not run although the server is to run it: somebody has stopped it.
func notRunning(found api.ProgramStatus, site store.Site) bool {
	return found.Enabled && site.Spec.Enabled && found.State == api.ProgramOff
}

// isPaused reports whether somebody has asked for a pause of a program with "simple-panel program stop", which is
// usually the site itself. Then nothing in the panel starts it but a restart.
func isPaused(found *api.ProgramStatus) bool {
	return found != nil && (found.State == api.ProgramPaused || found.State == api.ProgramPausing)
}

// starts reports whether this gives the server a command that does not run there now, or only runs once the
// site is enabled. Then somebody has to confirm it, also if the panel lists it already: the one that runs can be
// another one, or none. found is what the server has, or nil.
func starts(program api.Program, found *api.ProgramStatus, site store.Site) bool {
	switch {
	case !program.Enabled:
		return false
	case found == nil || program.Command != found.Command:
		return true
	}
	return !found.Enabled || found.Unfinished || notRunning(*found, site)
}

// changes says what it does to apply all programs again. The server has answered. Whatever starts is named with
// its command, because this is what a code confirms.
func (all sitePrograms) changes() (changes []string) {
	for _, wanted := range all.list.Programs {
		if text := changeOf(wanted, all.onServer(wanted.Name), all.site); text != "" {
			changes = append(changes, "The program "+wanted.Name.String()+" "+text)
		}
	}
	for _, name := range all.list.Going {
		if all.onServer(name) != nil {
			changes = append(changes, fmt.Sprintf("The program %s is deleted with its log. What it does not finish within %d seconds is cut off.", name, int(api.ProgramGrace.Seconds())))
		}
	}
	if len(changes) == 0 {
		changes = []string{"The server has all that is listed here. This only finishes what was cut off."}
	}
	return changes
}

// changeOf says what becomes of a program that is applied again, or returns "". found is what the server has, or
// nil.
func changeOf(wanted api.Program, found *api.ProgramStatus, site store.Site) string {
	begins, command := starts(wanted, found, site), "\nCommand: "+visible([]byte(wanted.Command))
	then := " and started." // with begins
	if !site.Spec.Enabled {
		then = ". It starts once the site is enabled."
	} else if isPaused(found) {
		then = ". It starts once its pause has ended, or somebody restarts it."
	}
	switch {
	case found == nil && begins:
		return "is set up" + then + command
	case found == nil:
		return "is set up, and stays off." + command
	case found.Program != wanted:
		text, before := "is changed.", settingsBesides(found.Program, wanted)
		if begins {
			text = "is changed" + then
		}
		if begins && found.Command == wanted.Command { // or it is among the settings
			text += command
		}
		if notRunning(*found, site) {
			before += "\nIt does not run."
		}
		if found.Unfinished {
			before += "\n" + unfinishedProgram
		}
		return text + "\n" + settingsBesides(wanted, found.Program) + "\nUntil now:\n" + before
	case found.Unfinished && begins && site.Spec.Enabled:
		return "is started again, which finishes its last change." + command
	case found.Unfinished && begins:
		return "is stopped, which finishes its last change. It starts once the site is enabled." + command
	case found.Unfinished:
		return "is stopped, which finishes its last change."
	case begins:
		return "is started. It does not run now." + command
	}
	return ""
}

// unfinishedProgram is for a program whose record on the server is ahead of what systemd does.
const unfinishedProgram = "The last change of this program was not finished. It can still run as it did before that, or run although it is switched off."

// programFacts says how a program is, for the block "program-facts".
type programFacts struct {
	Name    string
	State   *statusLabel // nil if nobody knows
	Since   time.Time    // or zero, also where it would only be the time of the last attempt
	Until   time.Time    // when it has to be finished, or zero
	Memory  string
	Crashes int
	End     string    // how it has ended the last time without being asked
	Ended   time.Time // when that was
	Note    string
	Alarm   bool // the note is about something that needs somebody
	Warn    bool // the note is about something that is easily forgotten
	Apart   bool // see api.Program

	Replaces bool // it takes the place of the one on the page
}

// endOfProgram says how a program has ended.
func endOfProgram(end api.ProgramEnd) string {
	switch {
	case end.Signal == 9:
		return "ended by SIGKILL, which happens when it takes too much memory"
	case end.Signal != 0:
		return "ended by " + signalName(end.Signal)
	case end.ExitCode == 0:
		return "without an error"
	}
	return exitCode(end.ExitCode)
}

func describeProgram(status api.ProgramStatus, siteEnabled bool) programFacts {
	facts := programFacts{Name: status.Name.String(), Since: status.Since, Crashes: status.Crashes, Apart: status.Apart}
	if status.MemoryBytes > 0 {
		facts.Memory = humanSize(status.MemoryBytes)
	}
	if status.LastEnd != nil {
		facts.End, facts.Ended = endOfProgram(*status.LastEnd), status.LastEnd.At
	}
	label := func(text, class string) { facts.State = &statusLabel{text, class} }
	wanted := status.Enabled && siteEnabled
	switch status.State {
	case api.ProgramRuns:
		if label("Running", "status-green"); status.PauseUnknown {
			label("Not known right now", "status-orange")
			facts.Note = "It is there, but it cannot be told whether it works or the site has paused it. If that stays so, restart it."
		}
	case api.ProgramFinishing:
		label("Finishing its work", "status-blue")
		facts.Until, facts.Note = status.Until, finishingProgram(status, siteEnabled)
	case api.ProgramPausing:
		label("Finishing its work", "status-blue")
		facts.Note = "It is being paused, with the command \"simple-panel program stop\". It may first finish what it is doing, for which there is no limit, and then does nothing" + untilItGoesOn(status.Name)
	case api.ProgramPaused:
		label("Paused", "status-orange")
		facts.Warn = true
		facts.Note = "It was paused with the command \"simple-panel program stop\", for example by a deployment. It does nothing" + untilItGoesOn(status.Name)
	case api.ProgramWaits:
		facts.Since = time.Time{}
		label("Starts again in a moment", "status-blue")
		switch {
		case status.LastEnd == nil:
			label("About to start", "status-blue")
		case status.LastEnd.ExitCode == 0 && status.LastEnd.Signal == 0:
			facts.Note = "It has ended by itself. If it does that right after each start, it has nothing to do or is no program that runs all the time, and the pauses in between grow to a minute."
		default:
			facts.Note = "It has ended with an error, and is started again after a pause."
		}
	case api.ProgramBroken:
		facts.Since = time.Time{}
		label("Broken", "status-red")
		facts.Alarm = true
		facts.Note = "It ends with an error right after each start, or the server cannot start it, for example because the site has used up its processes. The server goes on trying, at most once a minute."
		if status.LastEnd == nil {
			facts.Note = "The server cannot start it, usually because the site has used up its processes. It goes on trying, at most once a minute."
		}
	default:
		label("Off", "status-secondary")
		if wanted {
			label("Does not run", "status-red")
			facts.Alarm, facts.Note = true, stoppedProgram
		}
		if wanted && status.Restoring {
			label("Stopped for a restore", "status-blue")
			facts.Alarm, facts.Note = false, "It starts again by itself once the restore of the site has ended or was undone."
		}
	}
	return facts
}

// finishingProgram says what comes of a program that was asked to end.
func finishingProgram(status api.ProgramStatus, siteEnabled bool) string {
	text := "It was asked to end, and may first finish what it is doing. "
	switch {
	case !status.Until.IsZero():
		text += "What is not done by then is cut off."
	case siteEnabled:
		text += "It is not known right now when the rest is cut off."
	default:
		text += fmt.Sprintf("What is not done within %d seconds is cut off.", int(api.ProgramGrace.Seconds()))
	}
	switch {
	case !siteEnabled:
		return text + " The site is disabled, so it stays off after that."
	case status.Enabled:
		text += " After that, it starts again."
	default:
		text += " After that, it stays off."
	}
	return text + " If you change its time to finish its work now, the new one counts from the next time on that it has to end."
}

// untilItGoesOn has the two ways back for a program that is paused.
func untilItGoesOn(name ident.ProgramName) string {
	return fmt.Sprintf(" until the site starts it again with \"simple-panel program start %s\", or somebody restarts it here.", name)
}

const stoppedProgram = "Nothing starts it by itself any more. Somebody may have stopped it on the server. Restart it to have it back."

// changing reports whether a program can soon be in another state, so that a page asks again.
func changing(status api.ProgramStatus, now time.Time) bool {
	switch status.State {
	case api.ProgramRuns:
		return now.Sub(status.Since) < youngProgram
	case api.ProgramOff:
		return status.Restoring && status.Enabled
	}
	return true
}

// programForm is the form for a program.
type programForm struct {
	Name, Command, Minutes string
	Enabled                bool
	NewCode                bool // it is restarted for that, see api.Program.Apart
	Errors                 map[string]string

	Filled  string // the name of the programPreset that it has, or ""
	Present bool   // it is for a program that is there already, whose name stays
}

func newProgramForm() programForm {
	return programForm{Minutes: strconv.Itoa(api.DefaultStopMinutes), Enabled: true, NewCode: true}
}

func programFormOf(program api.Program) programForm {
	return programForm{Name: program.Name.String(), Command: program.Command, Minutes: strconv.Itoa(program.StopMinutes), Enabled: program.Enabled, NewCode: !program.Apart, Present: true}
}

func readProgramForm(values url.Values) programForm {
	return programForm{Name: strings.TrimSpace(values.Get("name")), Command: strings.Trim(values.Get("command"), " "),
		Minutes: strings.TrimSpace(values.Get("minutes")), Enabled: values.Has("enabled"), NewCode: values.Has("newcode") || !values.Has(programTicksField)}
}

// fill puts the form into a program, but for the name of one that is there. It returns false and says why
// at the fields if it cannot.
func (f *programForm) fill(program *api.Program) bool {
	f.Errors = map[string]string{}
	if !f.Present {
		name, err := ident.ParseProgramName(f.Name)
		switch {
		case f.Name == "":
			f.Errors["name"] = "Enter a name."
		case err != nil:
			f.Errors["name"] = "Use up to 31 lower-case letters, digits or -. Begin with a letter, and do not end with -."
		}
		program.Name = name
	}
	switch err := ident.CheckCronCommand(f.Command); {
	case f.Command == "":
		f.Errors["command"] = "Enter a command."
	case err != nil:
		f.Errors["command"] = sentence(err)
	}
	minutes, err := strconv.Atoi(f.Minutes)
	if err != nil || minutes < 1 || minutes > api.MaxStopMinutes {
		f.Errors["minutes"] = fmt.Sprintf("Enter a whole number from 1 to %d.", api.MaxStopMinutes)
	}
	program.Command, program.StopMinutes, program.Enabled, program.Apart = f.Command, minutes, f.Enabled, !f.NewCode
	return len(f.Errors) == 0
}

// programWords says what a program is, for a question.
func programWords(program api.Program) string {
	text := "Command: " + visible([]byte(program.Command)) + "\nTime to finish its work: " + counted(program.StopMinutes, "minute") + "."
	if program.Apart {
		text += " " + isApart
	}
	if !program.Enabled {
		text += " It is switched off."
	}
	return text
}

// runsAs begins a question about a program with who it is.
func runsAs(program api.Program, site store.Site) string {
	begins := "It"
	switch {
	case !program.Enabled && !site.Spec.Enabled:
		begins = "Once it is switched on and the site is enabled, it"
	case !program.Enabled:
		begins = "Once it is switched on, it"
	case !site.Spec.Enabled:
		begins = "The site is disabled. Once it is enabled, the program"
	}
	return fmt.Sprintf("%s runs all the time as the user %s", begins, site.Spec.User)
}

// programsTab is the data of the Programs tab.
type programsTab struct {
	programsState
	Programs []programRow
	Unlisted []programRow
	Form     programForm
	Full     bool // no more programs can be added
	Presets  []programPreset
	Dir      string // where the commands run
	PHP      string // version of php

	SameQueue []string // commands of cron jobs that work on the queue as well, see visible
}

// programPage is the data of the page of a program.
type programPage struct {
	programsState
	Program programRow
	Form    programForm
	Log     logView
	Refresh string // where the text of the log is loaded from again
	File    string // the log on the server
}

// programsState is what both pages say about the last change, and whether there can be another one.
type programsState struct {
	Version string
	Unknown string     // why nothing is known about the programs
	Locked  string     // why else the forms cannot be used
	Pending *store.Job // that applies the programs and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Reapply bool       // applying the programs again would help
	Changes []string   // what that does, if it is known
	Wait    string     // to poll while Pending
	Poll    string     // where the facts are loaded from again, "" if nothing changes soon
}

// Closed reports whether the forms cannot be used. While a change is on its way, nobody knows what comes of
// it, and it takes seconds.
func (t programsState) Closed() bool { return t.Unknown != "" || t.Locked != "" || t.Pending != nil }

func (s *server) programsState(r *http.Request, all sitePrograms) programsState {
	state := programsState{Version: all.version(), Locked: s.listLock(r, all.site, "programs")}
	state.Pending, state.Failed = splitApply(all.list.Applied)
	if state.Pending != nil && r.Method == http.MethodGet {
		state.Wait = fmt.Sprintf("/sites/%d/programs/wait?job=%d", all.site.ID, state.Pending.ID)
	}
	if state.Locked == "" && slices.ContainsFunc(all.server, func(one api.ProgramStatus) bool { return one.Restoring }) {
		state.Locked = "The site is being restored, or a restore of it was cut off. Its programs start again by themselves once that has ended or was undone, and cannot be changed before. Load this page again in a moment."
	}
	if all.silent != nil {
		state.Unknown = agentProblem(all.silent) + " It is therefore not known how the programs of this site are, and they cannot be changed. Load this page again in a moment."
	}
	state.Reapply = state.Failed != nil || slices.ContainsFunc(all.list.Programs, func(wanted api.Program) bool {
		return all.silent == nil && all.settled() && !asWanted(wanted, all.onServer(wanted.Name))
	})
	if state.Reapply && all.silent == nil {
		state.Changes = all.changes()
	}
	return state
}

func (s *server) renderPrograms(w http.ResponseWriter, r *http.Request, status int, all sitePrograms, notice string, form programForm) error {
	tab := programsTab{programsState: s.programsState(r, all), Form: form, Full: all.count() >= api.MaxPrograms,
		Dir: path.Join(api.WebDir, all.site.Spec.Domain.String()), PHP: all.site.Spec.PHP.Version.String()}
	tab.Programs, tab.Unlisted = s.programRows(all)
	tab.Presets = programPresetsOf(all.site, all.taken)
	if r.Method == http.MethodGet && slices.ContainsFunc(all.server, func(one api.ProgramStatus) bool { return changing(one, s.now()) }) {
		tab.Poll = fmt.Sprintf("/sites/%d/programs/states", all.site.ID)
	}
	cron, err := s.Store.CronJobs(r.Context(), all.site.ID)
	if err != nil {
		return err
	}
	tab.SameQueue = sameQueue(all, form, cron.Jobs)
	return s.renderSite(w, r, status, "sites_programs", all.site, notice, tab)
}

// taken reports whether a program of the site has a name.
func (all sitePrograms) taken(name string) bool {
	is := func(other ident.ProgramName) bool { return other.String() == name }
	return slices.ContainsFunc(all.list.Going, is) || slices.ContainsFunc(all.list.Programs, func(one api.Program) bool { return is(one.Name) }) ||
		slices.ContainsFunc(all.server, func(one api.ProgramStatus) bool { return is(one.Name) })
}

// What works on the queue of Laravel. horizon:snapshot and the like do not. The command can stand in quotes or
// brackets, for example in one for flock.
var queueWorkers = regexp.MustCompile(`\bartisan\s+(\S+\s+)*?(queue:work|queue:listen|horizon)([^\w:-]|$)`)

// sameQueue returns the cron jobs that do what a program of the site does as well, or would do if the form
// was sent: take jobs from the queue. It depends on the commands, and not on the kind of the site. Only what
// the server has counts: whoever reads this may delete the cron job.
func sameQueue(all sitePrograms, form programForm, jobs []api.CronJob) (commands []string) {
	works := queueWorkers.MatchString(form.Command) && form.Enabled
	for _, one := range all.server {
		works = works || one.Enabled && queueWorkers.MatchString(one.Command)
	}
	for _, job := range jobs {
		if works && job.Enabled && queueWorkers.MatchString(job.Command) {
			commands = append(commands, visible([]byte(job.Command)))
		}
	}
	return commands
}

func (s *server) siteProgramsPage(w http.ResponseWriter, r *http.Request) error {
	all, err := s.programsOfSite(r)
	if err != nil {
		return err
	}
	form := newProgramForm()
	for _, preset := range programPresetsOf(all.site, all.taken) {
		if preset.Key == r.URL.Query().Get(fillField) && all.count() < api.MaxPrograms {
			form, _ = preset.form(all.site, all.taken)
		}
	}
	return s.renderPrograms(w, r, http.StatusOK, all, "", form)
}

// programStates returns the facts about all programs of a site for a page that has them. They take the
// place of those that are there.
func (s *server) programStates(w http.ResponseWriter, r *http.Request) error {
	all, err := s.programsOfSite(r)
	if err != nil {
		return err
	}
	if all.silent != nil {
		w.WriteHeader(http.StatusNoContent)
		return nil //nolint:nilerr // the page asks again
	}
	status := stopAsking
	var facts []programFacts
	for _, one := range all.server {
		if changing(one, s.now()) {
			status = http.StatusOK
		}
		fact := describeProgram(one, all.site.Spec.Enabled)
		fact.Replaces = true
		facts = append(facts, fact)
	}
	return s.execute(w, status, "sites_programs", "program-states", facts)
}

// programOf returns the program that the path names.
func (s *server) programOf(r *http.Request, all sitePrograms) (row programRow, err error) {
	name, err := ident.ParseProgramName(r.PathValue("name"))
	if err == nil {
		var ok bool
		if row, ok = s.programRow(all, name); ok {
			return row, nil
		}
		if all.silent != nil {
			return row, &statusError{http.StatusServiceUnavailable, "The panel does not know this program, and the server could not be asked about it. Nothing was done. Try again in a moment."}
		}
	}
	return row, &statusError{http.StatusNotFound, "This site has no such program. It may have been deleted."}
}

func (s *server) renderProgram(w http.ResponseWriter, r *http.Request, status int, all sitePrograms, row programRow, notice string, form programForm) error {
	form.Present, form.Name = true, row.Name.String()
	page := programPage{programsState: s.programsState(r, all), Program: row, Form: form,
		Refresh: row.Path + "/log", File: path.Join(api.SiteLogDir, all.site.Spec.Domain.String(), "program-"+row.Name.String()+".log")}
	if row.present != nil {
		page.Log, _ = s.programLog(r, all.site, row.Name)
		if r.Method == http.MethodGet && changing(*row.present, s.now()) {
			page.Poll = fmt.Sprintf("/sites/%d/programs/states", all.site.ID)
		}
	}
	return s.renderSitePage(w, r, status, "sites_program", "sites_programs", all.site, notice, page)
}

func (s *server) siteProgramPage(w http.ResponseWriter, r *http.Request) error {
	all, err := s.programsOfSite(r)
	if err != nil {
		return err
	}
	row, err := s.programOf(r, all)
	if err != nil {
		return err
	}
	return s.renderProgram(w, r, http.StatusOK, all, row, "", programFormOf(row.Program))
}

// programLog asks the agent for the end of what a program has written, and how it is. status is nil without
// an answer.
func (s *server) programLog(r *http.Request, site store.Site, name ident.ProgramName) (view logView, status *api.ProgramStatus) {
	out, err := callAgent[api.ProgramOutput](r.Context(), s, api.OpProgramOutput, api.ProgramRef{Site: site.Spec.Domain, Name: name})
	if reported, ok := errors.AsType[*rpc.Error](err); ok && reported.Code == rpc.CodeConflict {
		view.Failed = sentence(errors.New(reported.Message))
		return view, nil
	} else if err != nil {
		view.Failed = agentProblem(err) + " The log could not be read."
		return view, nil
	}
	text := out.Output
	if len(text) >= api.ProgramOutputLimit {
		view.Shortened = true
		// The first line can lack its beginning. But it can be all there is, and what a program writes in one
		// huge line can be why it has ended.
		if _, whole, _ := bytes.Cut(text, []byte("\n")); len(whole) > 0 {
			text = whole
		}
	}
	if len(text) > 0 {
		view.Lines = bytes.Count(text, []byte("\n"))
		if text[len(text)-1] != '\n' {
			view.Lines++
		}
		view.Parts = []logPart{{Text: visible(text)}}
	}
	return view, &out.ProgramStatus
}

// programLogText is the log of a program for its page, which asks for it again and again, and how the
// program is.
func (s *server) programLogText(w http.ResponseWriter, r *http.Request) error {
	site, err := s.phpSite(r)
	if err != nil {
		return err
	}
	name, err := ident.ParseProgramName(r.PathValue("name"))
	if err != nil {
		return store.ErrNotFound
	}
	log, state := s.programLog(r, site, name)
	if state == nil {
		return s.execute(w, http.StatusBadGateway, "sites_program", "log-text", log) // the browser keeps the text it has, and stops asking
	}
	facts := describeProgram(*state, site.Spec.Enabled)
	facts.Replaces = true
	return s.renderBlock(w, "sites_program", "program-log", struct {
		Log   logView
		Facts programFacts
	}{log, facts})
}

// refusePrograms says why a form cannot be used now, or returns ok. notice can be empty, if the page says
// it anyway.
func (s *server) refusePrograms(r *http.Request, all sitePrograms) (notice string, ok bool) {
	if s.programsState(r, all).Closed() {
		return "", false
	}
	if r.PostForm.Get(programsVersionField) != all.version() || r.PostForm.Has("command") && !r.PostForm.Has(programTicksField) {
		return programsChanged, false
	}
	return "", true
}

const stillInForm = " What you typed is still in the form."

// newProgram reads the form for a new program. ok is false if it has answered.
func (s *server) newProgram(w http.ResponseWriter, r *http.Request) (all sitePrograms, program api.Program, ok bool, err error) {
	if all, err = s.programsOfSite(r); err != nil {
		return
	}
	form := readProgramForm(r.PostForm)
	if notice, ok := s.refusePrograms(r, all); !ok {
		if notice != "" {
			notice += stillInForm
		}
		return all, program, false, s.renderPrograms(w, r, http.StatusConflict, all, notice, form)
	}
	valid := form.fill(&program)
	switch name := program.Name; {
	case form.Errors["name"] != "":
	case slices.Contains(all.list.Going, name):
		form.Errors["name"] = "The program with this name was to be deleted, but that has not worked so far. Delete it again first, or choose another name."
		if all.onServer(name) == nil { // it has no page any more
			form.Errors["name"] = "The deletion of the program with this name was not finished. Apply all programs again first, or choose another name."
		}
	case all.listed(name) != nil:
		form.Errors["name"] = "This site has a program with this name already."
	case all.onServer(name) != nil:
		form.Errors["name"] = "The server has a program with this name already, see above. Take it over there, or choose another name."
	}
	switch {
	case !valid || len(form.Errors) > 0:
		return all, program, false, s.renderPrograms(w, r, http.StatusUnprocessableEntity, all, "", form)
	case all.count() >= api.MaxPrograms:
		return all, program, false, s.renderPrograms(w, r, http.StatusConflict, all, "Nothing was added.", form)
	}
	return all, program, true, nil
}

// prepareNewProgram checks everything about a new program except the code.
func (s *server) prepareNewProgram(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, program, ok, err := s.newProgram(w, r)
	if !ok {
		return "", false, err
	}
	return fmt.Sprintf("This adds the program %s to %s. %s, who can change all files of the site and read the passwords in them.\n%s",
		program.Name, all.site.Spec.Domain, runsAs(program, all.site), programWords(program)), true, nil
}

// createProgram runs after prepareNewProgram and with a valid code.
func (s *server) createProgram(w http.ResponseWriter, r *http.Request) error {
	all, program, ok, err := s.newProgram(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Add the program %s to %s", program.Name, all.site.Spec.Domain)
	id, err := s.Store.AddProgram(r.Context(), all.site.ID, all.list.Version(), program, false, title, visitOf(r).session.UserID, time.Now())
	return s.programsQueued(w, r, auditedProgram(all.site, program, "added"), id, err)
}

// programsQueued finishes a request that was to change the programs, with what the store returned. what
// tells the audit log about it.
func (s *server) programsQueued(w http.ResponseWriter, r *http.Request, what string, id int64, err error) error {
	notice := programsChanged // since a moment ago, as all of these
	switch {
	case errors.Is(err, store.ErrNeedsPHP):
		return noPHP()
	case errors.Is(err, store.ErrTooManyPrograms):
		notice = fmt.Sprintf("The panel lists %d programs of this site, the most it can have, so nothing was done.", api.MaxPrograms)
	case !errors.Is(err, store.ErrSiteChanged):
		return s.listQueued(w, r, api.OpProgramsApply, what, id, err)
	}
	all, err := s.programsOfSite(r)
	if err != nil {
		return err
	}
	return s.renderPrograms(w, r, http.StatusConflict, all, notice, newProgramForm())
}

// auditedProgram names a program and the start of its command for the audit log.
func auditedProgram(site store.Site, program api.Program, did string) string {
	if program.Apart {
		did += ", not restarted for new code"
	}
	return fmt.Sprintf("%s program %s %s: %s", site.Spec.Domain, program.Name, did, startOf(program.Command))
}

// audited is auditedProgram for what happens to a program that is there, with what the panel had if that
// was another command.
func (row programRow) audited(site store.Site, did string) string {
	text := auditedProgram(site, row.Program, did)
	if row.wanted != nil && row.wanted.Command != row.Command {
		text += " (in the panel: " + startOf(row.wanted.Command) + ")"
	}
	return text
}

// needsCode reports whether somebody has to confirm that the server gets this program: if it starts then, or if it
// has another command, which starts once it is switched on.
func (row programRow) needsCode(program api.Program, site store.Site) bool {
	return starts(program, row.present, site) || program.Command != row.Command
}

// prepareApplication asks for a code if it starts something to apply all programs again.
func (s *server) prepareApplication(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, err := s.programsOfSite(r)
	if err != nil {
		return "", false, err
	}
	if notice, ok := s.refusePrograms(r, all); !ok {
		return "", false, s.renderPrograms(w, r, http.StatusConflict, all, notice, newProgramForm())
	}
	if !slices.ContainsFunc(all.list.Programs, func(wanted api.Program) bool {
		row, ok := s.programRow(all, wanted.Name)
		return ok && row.needsCode(wanted, all.site)
	}) {
		return "", true, nil
	}
	return fmt.Sprintf("This applies all programs of %s again, which run as the user %s.\n%s", all.site.Spec.Domain, all.site.Spec.User, strings.Join(all.changes(), "\n")), true, nil
}

// applyPrograms runs after prepareApplication. It has the agent set up all programs as the panel lists them.
func (s *server) applyPrograms(w http.ResponseWriter, r *http.Request) error {
	all, err := s.programsOfSite(r)
	if err != nil {
		return err
	}
	if notice, ok := s.refusePrograms(r, all); !ok {
		return s.renderPrograms(w, r, http.StatusConflict, all, notice, newProgramForm())
	}
	title := "Apply the programs of " + all.site.Spec.Domain.String()
	id, err := s.Store.ApplyPrograms(r.Context(), all.site.ID, all.list.Version(), title, visitOf(r).session.UserID, time.Now())
	return s.programsQueued(w, r, title, id, err)
}

// programAction reads what a form about one program needs. ok is false if it has answered.
func (s *server) programAction(w http.ResponseWriter, r *http.Request) (all sitePrograms, row programRow, ok bool, err error) {
	if all, err = s.programsOfSite(r); err != nil {
		return
	}
	if row, err = s.programOf(r, all); err != nil {
		return
	}
	notice, ok := s.refusePrograms(r, all)
	if ok {
		return all, row, true, nil
	}
	form := programFormOf(row.Program)
	if r.PostForm.Has("command") {
		form = readProgramForm(r.PostForm)
		if notice != "" {
			notice += stillInForm
		}
	}
	return all, row, false, s.renderProgram(w, r, http.StatusConflict, all, row, notice, form)
}

// changedProgram reads the form for a program that is there. ok is false if it has answered.
func (s *server) changedProgram(w http.ResponseWriter, r *http.Request) (all sitePrograms, row programRow, program api.Program, ok bool, err error) {
	if all, row, ok, err = s.programAction(w, r); !ok {
		return
	}
	program = row.Program
	form := readProgramForm(r.PostForm)
	form.Present = true
	switch {
	case !form.fill(&program):
		return all, row, program, false, s.renderProgram(w, r, http.StatusUnprocessableEntity, all, row, "", form)
	case row.Unlisted && row.Going: // its page has no form
		return all, row, program, false, s.renderProgram(w, r, http.StatusConflict, all, row, "Nothing was done.", form)
	}
	return all, row, program, true, nil
}

// prepareProgramChange asks for a code if the change starts something. To give a program another time, or to
// switch it off, needs none.
func (s *server) prepareProgramChange(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, row, program, ok, err := s.changedProgram(w, r)
	if !ok || !row.needsCode(program, all.site) {
		return "", ok, err
	}
	does := "changes the program %s of %s"
	switch {
	case row.Unlisted:
		does = "takes over the program %s of %s, which only the server has, and changes it"
	case row.present == nil:
		does = "sets up the program %s of %s, which the server does not have"
	case program.Command == row.Command && !row.Enabled:
		does = "switches the program %s of %s on"
	case program.Command == row.Command && !all.site.Spec.Enabled:
		does = "finishes the last change of the program %s of %s"
	case program.Command == row.Command:
		does = "starts the program %s of %s again"
	}
	description = fmt.Sprintf("This "+does+". %s. From then on:\n%s", program.Name, all.site.Spec.Domain, runsAs(program, all.site), programWords(program))
	if row.present != nil {
		description += "\nUntil now:\n" + programWords(row.Program)
	}
	if row.present != nil && row.present.Unfinished {
		description += "\n" + unfinishedProgram
	}
	if row.present != nil && row.present.State != api.ProgramOff && row.present.State != api.ProgramPaused {
		description += "\nThe present one may first finish what it is doing."
	}
	if isPaused(row.present) {
		description += "\nIt is paused with the command \"simple-panel program stop\". So it starts only once the site ends that, or once somebody restarts it here."
	}
	return description, true, nil
}

// changeProgram runs after prepareProgramChange. It also takes over a program that only the server has.
func (s *server) changeProgram(w http.ResponseWriter, r *http.Request) error {
	all, row, program, ok, err := s.changedProgram(w, r)
	if !ok {
		return err
	}
	user := visitOf(r).session.UserID
	if row.Unlisted {
		title := fmt.Sprintf("Take over the program %s of %s", program.Name, all.site.Spec.Domain)
		id, err := s.Store.AddProgram(r.Context(), all.site.ID, all.list.Version(), program, true, title, user, time.Now())
		return s.programsQueued(w, r, auditedProgram(all.site, program, "taken over"), id, err)
	}
	title, did := fmt.Sprintf("Change the program %s of %s", program.Name, all.site.Spec.Domain), "changed"
	if program.Enabled != row.Enabled {
		did = map[bool]string{true: "changed and switched on", false: "changed and switched off"}[program.Enabled]
	}
	id, err := s.Store.ChangeProgram(r.Context(), all.site.ID, all.list.Version(), program, title, user, time.Now())
	return s.programsQueued(w, r, auditedProgram(all.site, program, did), id, err)
}

// prepareProgramRestart asks for a code only if the program does not run, or if another command starts than
// runs. Otherwise it may finish its work first, and the site can do the same with "simple-panel program restart". A
// pause has a reason that nobody sees here, so to end it takes one as well.
func (s *server) prepareProgramRestart(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, row, ok, err := s.programAction(w, r)
	if !ok || !row.CanRestart() || !isPaused(row.present) && !row.needsCode(row.Program, all.site) {
		return "", ok, err
	}
	description = fmt.Sprintf("This starts the program %s of %s again. %s.\n%s", row.Name, all.site.Spec.Domain, runsAs(row.Program, all.site), programWords(row.Program))
	if isPaused(row.present) {
		description += "\nIt is paused with the command \"simple-panel program stop\", maybe by a deployment that is still at work. This ends the pause."
	}
	return description, true, nil
}

// restartProgram runs after prepareProgramRestart.
func (s *server) restartProgram(w http.ResponseWriter, r *http.Request) error {
	all, row, ok, err := s.programAction(w, r)
	if !ok {
		return err
	}
	if !row.CanRestart() {
		return s.renderProgram(w, r, http.StatusConflict, all, row, "This program does not run now, so it was not restarted.", programFormOf(row.Program))
	}
	title := fmt.Sprintf("Restart the program %s of %s", row.Name, all.site.Spec.Domain)
	id, err := s.Queue.Enqueue(r.Context(), api.OpProgramRestart, api.ProgramRef{Site: all.site.Spec.Domain, Name: row.Name}, title, visitOf(r).session.UserID)
	return s.listQueued(w, r, api.OpProgramRestart, row.audited(all.site, "restarted"), id, err)
}

// prepareProgramDeletion checks everything about a deletion except the code.
func (s *server) prepareProgramDeletion(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, row, ok, err := s.programAction(w, r)
	if !ok {
		return "", false, err
	}
	what := fmt.Sprintf("This deletes the program %s of %s", row.Name, all.site.Spec.Domain)
	if row.Unlisted && !row.Going {
		what += " that only the server has. The panel cannot bring it back"
	}
	what += ". Its log goes as well."
	grace := int(api.ProgramGrace.Seconds())
	// What it does now counts, and not whether it is switched on: it can still be at work long after that.
	switch {
	case row.present == nil || row.present.State == api.ProgramOff || row.present.State == api.ProgramPaused:
	case row.present.State == api.ProgramFinishing && !all.site.Spec.Enabled:
		what += " It still finishes its work, and is cut off in a moment in any case, because the site is disabled."
	case row.present.State == api.ProgramFinishing:
		what += " It still finishes its work"
		if !row.present.Until.IsZero() {
			what += ", for which it has time until " + cronTime(row.present.Until, time.UTC)
		}
		what += fmt.Sprintf(". A deletion cuts that off after %d seconds. If that must not happen, ", grace)
		if row.present.Enabled { // then it starts again after that, and is never off
			what += "switch it off first, and "
		}
		what += "delete it once it is off."
	default:
		what += fmt.Sprintf(" It has %d seconds to finish what it is doing. What takes longer is cut off. If that must not happen, switch it off first, and delete it once it is off.", grace)
	}
	what += "\n" + programWords(row.Program)
	if row.present != nil && row.present.Unfinished {
		what += "\n" + unfinishedProgram
	}
	if row.Differs != "" {
		what += "\n" + row.Differs
	}
	return what, true, nil
}

// deleteProgram runs after prepareProgramDeletion and with a valid code.
func (s *server) deleteProgram(w http.ResponseWriter, r *http.Request) error {
	all, row, ok, err := s.programAction(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Delete the program %s of %s", row.Name, all.site.Spec.Domain)
	id, err := s.Store.DeleteProgram(r.Context(), all.site.ID, all.list.Version(), row.Name, title, visitOf(r).session.UserID, time.Now())
	return s.programsQueued(w, r, row.audited(all.site, "deleted"), id, err)
}

// hasPrograms says whether a site has programs, in the panel or on the server.
type hasPrograms struct {
	some    bool
	unknown bool // the server can have some
}

func (s *server) hasPrograms(ctx context.Context, site store.Site) (has hasPrograms, err error) {
	if site.Spec.PHP == nil {
		return has, nil
	}
	all := sitePrograms{site: site}
	if err := s.readPrograms(ctx, &all); err != nil {
		return has, err
	}
	return hasPrograms{some: all.count()+len(all.list.Going) > 0, unknown: all.silent != nil}, nil
}

// programsOnServer returns how many programs the server has for a site that the panel may not list.
func (s *server) programsOnServer(ctx context.Context, domain ident.Domain) (int, error) {
	state, err := callAgent[api.ProgramsStatus](ctx, s, api.OpProgramsStatus, api.SiteRef{Domain: domain})
	return len(state.Programs), err
}

// programTrouble is something about a program that needs somebody.
type programTrouble struct {
	*troubleKind
	name string
	text string // instead of troubleKind.text, or ""
}

func (t programTrouble) title() string { return "The program " + t.name + " " + t.one }

func (t programTrouble) words() string {
	if t.text != "" {
		return t.text
	}
	return t.troubleKind.text
}

// troubleKind has the words for a trouble, about one program and about several.
type troubleKind struct {
	key         string // one of status.Keys
	serious     bool
	ofIts       bool // the program is there, and its page is the place for it
	one, many   string
	text, texts string
}

var (
	programsBroken = &troubleKind{"program-broken", true, true, "is broken", "are broken",
		"The server cannot start it, usually because the site has used up its processes. It goes on trying.",
		"They end with an error right after each start, or cannot be started. Their pages show what they have written."}
	programsStopped = &troubleKind{"program-stopped", true, true, "does not run", "do not run",
		stoppedProgram, "Nothing starts them by itself any more. Somebody may have stopped them on the server. Restart them to have them back."}
	programsPaused = &troubleKind{"program-paused", false, true, "is paused", "are paused",
		"", "They do nothing until the site starts each of them again with \"simple-panel program start\", or somebody restarts them on their pages."}
	programsMissing = &troubleKind{"program-differs", true, false, "is not on the server", "are not on the server",
		"The panel lists it, so the site may need it. The tab Programs can apply it again.", "The panel lists them, so the site may need them. The tab Programs can apply them again."}
	programsOffMissing = &troubleKind{"program-differs", false, false, "is not on the server", "are not on the server",
		"The panel lists it, but it is switched off. The tab Programs can apply it again.", "The panel lists them, but they are switched off. The tab Programs can apply them again."}
	programsDiffer = &troubleKind{"program-differs", false, false, "has other settings on the server than in the panel", "have other settings on the server than in the panel",
		"The tab Programs shows both, and can apply those of the panel again.", "The tab Programs shows both, and can apply those of the panel again."}
	programsHalfway = &troubleKind{"program-differs", false, false, "was not completely changed", "were not completely changed",
		"It can still run as it did before that. The tab Programs can apply it again.", "They can still run as they did before that. The tab Programs can apply them again."}
	programsLeft = &troubleKind{"program-differs", true, false, "was to be deleted, but is still there", "were to be deleted, but are still there",
		"It may go on running. The tab Programs can delete it again.", "They may go on running. The tab Programs can delete them again."}
	programsUnlisted = &troubleKind{"program-differs", false, false, "is only on the server", "are only on the server",
		"The panel does not know it. The tab Programs can take it over or delete it.", "The panel does not know them. The tab Programs can take them over or delete them."}
)

// troubles returns what does not work, and differences how the server is not as the panel has it. The latter
// can only be said once all is settled. The server has answered.
func (all sitePrograms) troubles() (troubles, differences []programTrouble) {
	for _, one := range all.server {
		name := one.Name.String()
		switch {
		case slices.Contains(all.list.Going, one.Name): // nobody has to repair it
		case one.State == api.ProgramBroken && one.LastEnd != nil:
			text := "It ends with an error right after each start, or cannot be started. The last end was with " + strings.TrimPrefix(endOfProgram(*one.LastEnd), "ended by ") + ". Its page shows what it has written."
			troubles = append(troubles, programTrouble{programsBroken, name, text})
		case one.State == api.ProgramBroken:
			troubles = append(troubles, programTrouble{programsBroken, name, ""})
		case one.State == api.ProgramPaused:
			text := "It does nothing"
			if !one.Since.IsZero() {
				text = "It has done nothing since " + cronTime(one.Since, time.UTC) + ", and that stays so"
			}
			text += strings.Replace(untilItGoesOn(one.Name), "here", "on its page", 1)
			troubles = append(troubles, programTrouble{programsPaused, name, text})
		case notRunning(one, all.site) && !one.Restoring:
			troubles = append(troubles, programTrouble{programsStopped, name, ""})
		}
	}
	if !all.settled() {
		return troubles, nil
	}
	add := func(kind *troubleKind, name ident.ProgramName) {
		differences = append(differences, programTrouble{kind, name.String(), ""})
	}
	for _, wanted := range all.list.Programs {
		switch found := all.onServer(wanted.Name); {
		case found == nil && wanted.Enabled:
			add(programsMissing, wanted.Name)
		case found == nil:
			add(programsOffMissing, wanted.Name)
		case found.Program != wanted:
			add(programsDiffer, wanted.Name)
		case found.Unfinished:
			add(programsHalfway, wanted.Name)
		}
	}
	for _, found := range all.server {
		switch {
		case all.listed(found.Name) != nil:
		case slices.Contains(all.list.Going, found.Name):
			add(programsLeft, found.Name)
		default:
			add(programsUnlisted, found.Name)
		}
	}
	return troubles, differences
}

const unknownPause = "What the site has written about it cannot be read, or makes no sense."

// pausesUnknown are the programs of which nobody knows whether they work or stand still.
func (all sitePrograms) pausesUnknown() (names []string) {
	for _, one := range all.server {
		if one.PauseUnknown {
			names = append(names, one.Name.String())
		}
	}
	return names
}

// programNotes are for the overview of a site: warnings about its programs, and how those of the server are
// not what the panel wants. That one does not run is among what the agent says about the site.
func (s *server) programNotes(ctx context.Context, site store.Site) (warnings, differences []string) {
	const unknown = "It is not known right now how the programs of this site are."
	all := sitePrograms{site: site}
	if site.Spec.PHP == nil || site.Status() == store.SiteWorking {
		return nil, nil
	}
	var err error
	if all.list, err = s.Store.Programs(ctx, site.ID); err != nil {
		s.Log.Error("cannot read which programs a site has", "site", site.Spec.Domain.String(), "error", err)
		return []string{unknown}, nil
	}
	if all.ask(ctx, s); all.silent != nil { // also if the panel lists none, because the server can have some
		return []string{unknown}, nil
	}
	for _, name := range all.pausesUnknown() {
		warnings = append(warnings, "It is not known right now whether the program "+name+" is paused. "+unknownPause)
	}
	troubles, others := all.troubles()
	for _, one := range troubles {
		if one.troubleKind == programsBroken || one.troubleKind == programsPaused {
			warnings = append(warnings, one.title()+". "+one.words())
		}
	}
	for _, one := range others {
		differences = append(differences, one.title()+". "+one.words())
	}
	return warnings, differences
}

// askPrograms returns the questions about the programs of all sites that have any, for the dashboard.
func (s *server) askPrograms(h *health, sites map[int64]store.ProgramList) (questions []siteQuestion) {
	h.Programs = make([]sitePrograms, 0, len(sites))
	for _, site := range h.Sites {
		if list, some := sites[site.ID]; some && site.Status() != store.SiteWorking {
			h.Programs = append(h.Programs, sitePrograms{site: site, list: list})
		}
	}
	for i := range h.Programs {
		one := &h.Programs[i]
		questions = append(questions, siteQuestion{ask: func(ctx context.Context) { one.ask(ctx, s) }, late: func(err error) { one.silent = err }})
	}
	return questions
}

// aboutPrograms has one warning for each site and kind of trouble, however many programs it is about: a site
// can have ten.
func (h *health) aboutPrograms() {
	asked, inWork := map[int64]bool{}, h.changingSites()
	for _, all := range h.Programs {
		asked[all.site.ID] = true
		if all.silent != nil {
			h.cannotCheckAt(all.site.Spec.Domain.String(), "the programs of "+all.site.Spec.Domain.String(), noAnswer(all.silent), aboutPrograms...)
			continue
		}
		for _, name := range all.pausesUnknown() {
			h.cannotCheckAt(all.site.Spec.Domain.String(), "whether the program "+name+" of "+all.site.Spec.Domain.String()+" is paused", unknownPause, "program-paused")
		}
		troubles, differences := all.troubles()
		if h.lacks(all.site.Spec.Domain) { // which is said anyway
			differences = nil
		}
		h.skipPrograms(all, differences)
		if inWork[all.site.Spec.Domain] {
			troubles = slices.DeleteFunc(troubles, func(one programTrouble) bool { return one.troubleKind == programsStopped })
		}
		h.warnOfPrograms(all.site, append(troubles, differences...))
	}
	if h.Check == nil {
		return
	}
	// Nobody has asked about the programs of the others, because the panel lists none there.
	for _, checked := range h.Check.Sites {
		site := h.site(checked.Domain)
		if site == nil || asked[site.ID] || site.Status() == store.SiteWorking {
			continue
		}
		if checked.ProgramsUnknown {
			h.cannotCheckAt(site.Spec.Domain.String(), "the programs of "+site.Spec.Domain.String(), inAgentLog, aboutPrograms...)
			continue
		}
		if !(sitePrograms{site: *site}).settled() {
			h.skip(site.Spec.Domain.String(), "the programs of "+site.Spec.Domain.String(), notSettled, "program-differs")
			continue
		}
		var troubles []programTrouble
		for _, name := range checked.Programs {
			troubles = append(troubles, programTrouble{programsUnlisted, name.String(), ""})
		}
		h.warnOfPrograms(*site, troubles)
	}
}

// notSettled is the reason if a difference between the panel and the server is no trouble.
const notSettled = "Its last change has not ended yet, or the site was just put back."

// skipPrograms notes what troubles leaves out.
func (h *health) skipPrograms(all sitePrograms, differences []programTrouble) {
	name := all.site.Spec.Domain.String()
	for _, one := range all.server {
		what := "the program " + one.Name.String() + " of " + name
		if slices.Contains(all.list.Going, one.Name) {
			h.skip(name, what, "It is to be deleted.", "program-broken", "program-stopped", "program-paused")
		} else if one.Restoring {
			h.skip(name, what, "It waits for the end of a restore.", "program-broken", "program-stopped", "program-paused")
		}
	}
	if !all.settled() {
		h.skip(name, "whether the programs of "+name+" are as in the panel", notSettled, "program-differs")
	}
	for _, one := range differences {
		if one.troubleKind == programsMissing || one.troubleKind == programsOffMissing {
			h.skip(name, "the program "+one.name+" of "+name, "The server does not have it.", "program-broken", "program-stopped", "program-paused")
		}
	}
}

// changingSites are those that are being changed right now, or whose restore was cut off. Their programs can be
// stopped for that, and start again by themselves.
func (h *health) changingSites() map[ident.Domain]bool {
	inWork := map[ident.Domain]bool{}
	if h.Check != nil {
		for _, site := range h.Check.Sites {
			inWork[site.Domain] = site.State == api.SiteBusy || site.State == api.SiteRestoring
		}
	}
	return inWork
}

func (h *health) warnOfPrograms(site store.Site, troubles []programTrouble) {
	done := map[*troubleKind]bool{}
	for _, first := range troubles {
		if done[first.troubleKind] {
			continue
		}
		done[first.troubleKind] = true
		var names []string
		for _, one := range troubles {
			if one.troubleKind == first.troubleKind {
				names = append(names, one.name)
			}
		}
		w := warning{Key: first.key, Site: site.Spec.Domain.String(), Names: names, Kind: map[bool]string{true: "danger", false: "warning"}[first.serious], Title: first.title(), Text: first.words(),
			Path: fmt.Sprintf("/sites/%d/programs", site.ID), Link: "Go to its programs"}
		if len(names) > 1 {
			w.Title, w.Text = fmt.Sprintf("%d programs %s", len(names), first.many), "These are "+enumerate(names)+". "+first.texts
		} else if first.ofIts {
			w.Path, w.Link = fmt.Sprintf("/sites/%d/program/%s", site.ID, first.name), "Go to the program"
		}
		w.Title = site.Spec.Domain.String() + ": " + w.Title
		h.warn(w)
	}
}
