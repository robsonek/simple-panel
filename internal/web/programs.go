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
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The programs of a site that run all the time are in the store of the panel, and every change goes to the
// agent as a job of the queue. The agent knows how they are, and what they have written.
//
// The server can have programs otherwise than the panel: a change has failed, or root has restored the site.
// The pages say so, and nothing is settled without a word. So a form is only accepted if the panel and the
// server still are as its page has shown them, see sitePrograms.version, and a request has only the program
// that the form is about. To apply all of them again is a decision of its own, and the question before it says
// what it changes.

const (
	programsVersionField = "programs_version" // see sitePrograms.version

	// programTicksField is in a form that asks whether a program is restarted for new code. The one of a page from
	// before version 0.4 does not, and that it says nothing about it is no answer.
	programTicksField = "asks_newcode"

	// youngProgram is how long after its start a program is looked at again and again. After a minute, one
	// that ends with an error is not one that cannot run at all.
	youngProgram = 2 * time.Minute

	// recentError is how long after an error a program is not simply "Running". One that ends every few minutes has the
	// server start it again and again, and is never "Broken". The agent only tells when the last end was: if that was
	// without an error, and the program has ended with some before, they can be from a moment earlier.
	recentError = time.Hour

	// stopAsking is the status with which htmx asks no more.
	stopAsking = 286
)

var programsChanged = texts.Of("sites_programs.changed")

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
	return pending == nil && siteAtRest(all.site)
}

// changing reports whether the job that is on its way is about a program. A difference is only a matter of time then, and for
// all others it is one as before.
func (all sitePrograms) changing(name ident.ProgramName) bool {
	pending, _ := splitApply(all.list.Applied)
	if pending == nil {
		return false
	}
	var job api.ProgramsApply
	if err := json.Unmarshal(pending.Payload, &job); err != nil {
		return true
	}
	return slices.Contains(job.Remove, name) || slices.ContainsFunc(job.Programs, func(one api.Program) bool { return one.Name == name })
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
	Shown    string       // the command, see visible
	Path     string       // of its page
	Unlisted bool         // only the server has it
	Going    bool         // it was to be deleted, and may be there
	Differs  []texts.Text // what the panel wants, if that is something else
	Halfway  bool         // its last change was not finished
	Facts    programFacts

	wanted  *api.Program       // as the panel lists it, or nil
	present *api.ProgramStatus // nil if the server does not have it, or nobody knows
	runs    bool               // it is to run on the server
}

// CanRestart reports whether the agent would restart it.
func (row programRow) CanRestart() bool { return row.runs }

// state is one of those of api.ProgramStatus, or "" if nobody knows.
func (row programRow) state() string {
	if row.present == nil {
		return ""
	}
	return row.present.State
}

func (row programRow) OnServer() bool { return row.present != nil }

// programRow returns a program by its name. ok is false if neither the panel nor the server has it.
func (s *server) programRow(all sitePrograms, name ident.ProgramName) (row programRow, ok bool) {
	wanted, present := all.listed(name), all.onServer(name)
	changing := all.changing(name)
	switch {
	case present != nil && (wanted == nil || !changing):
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
	settled := siteAtRest(all.site) && !changing
	row.Halfway = present != nil && present.Unfinished && !changing // the agent notes it at the beginning of each change
	unlike := present != nil && !row.Going && (wanted == nil || *wanted != present.Program)
	if settled && unlike && wanted != nil {
		row.Differs = settingsBesides(*wanted, present.Program)
	}
	const red, orange, grey = "status-red", "status-orange", "status-secondary"
	switch {
	case present != nil:
		row.Facts = describeProgram(*present, all.site.Spec.Enabled, s.now())
		row.Facts.worst(programView{going: row.Going, halfway: row.Halfway, unlike: unlike && (wanted != nil || !settled) || changing && present.Unfinished, changing: changing, settled: settled})
	case all.silent != nil:
		row.Facts = programFacts{Name: name.String(), State: statusLabel{texts.Of("sites_programs.not_known"), orange}}
	case settled:
		row.Facts = programFacts{Name: name.String(), State: statusLabel{texts.Of("sites_programs.not_on_server"), red}}
	default:
		row.Facts = programFacts{Name: name.String(), State: statusLabel{texts.Of("sites_programs.not_on_server"), grey}}
	}
	return row, true
}

// rows returns all programs, those of the panel and those that only the server has. While one of the latter
// is being deleted, or the site is changed, that is only a matter of time.
func (s *server) programRows(all sitePrograms) (listed, unlisted []programRow) {
	for _, one := range all.list.Programs {
		row, _ := s.programRow(all, one.Name)
		listed = append(listed, row)
	}
	for _, one := range all.server {
		if row, _ := s.programRow(all, one.Name); row.Unlisted && siteAtRest(all.site) && !(row.Going && all.changing(one.Name)) {
			unlisted = append(unlisted, row)
		}
	}
	return listed, unlisted
}

// settingsBesides lists the settings of a program that another one with its name does not have, as the form
// calls them.
func settingsBesides(program, other api.Program) (settings []texts.Text) {
	if program.Command != other.Command {
		settings = append(settings, commandOf(program))
	}
	if program.StopMinutes != other.StopMinutes {
		settings = append(settings, texts.Of("sites_programs.setting_minutes", "n", program.StopMinutes))
	}
	if program.Enabled != other.Enabled {
		settings = append(settings, map[bool]texts.Text{true: texts.Of("sites_programs.setting_on"), false: texts.Of("sites_programs.setting_off")}[program.Enabled])
	}
	if program.Apart != other.Apart {
		settings = append(settings, map[bool]texts.Text{true: texts.Of("sites_programs.apart"), false: texts.Of("sites_programs.with_code_again")}[program.Apart])
	}
	return settings
}

func commandOf(program api.Program) texts.Text {
	return texts.Of("sites_programs.setting_command", "command", visible([]byte(program.Command)))
}

// inLines has each text on a line of a question.
func inLines(all []texts.Text) string {
	lines := make([]string, len(all))
	for i, one := range all {
		lines[i] = inQuestion(one)
	}
	return strings.Join(lines, "\n")
}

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
// its command, because this is what a code confirms. It is nothing if the server has all, and only has to finish what was
// cut off.
func (all sitePrograms) changes() (changes []texts.Text) {
	for _, wanted := range all.list.Programs {
		changes = append(changes, changeOf(wanted, all.onServer(wanted.Name), all.site)...)
	}
	for _, name := range all.list.Going {
		if all.onServer(name) != nil {
			changes = append(changes, texts.Of("sites_programs.ask_all_deleted", "name", name, "seconds", int(api.ProgramGrace.Seconds())))
		}
	}
	return changes
}

// changeOf says what becomes of a program that is applied again, line by line, or returns nothing. found is what the server
// has, or nil.
func changeOf(wanted api.Program, found *api.ProgramStatus, site store.Site) []texts.Text {
	begins, name, command := starts(wanted, found, site), wanted.Name, commandOf(wanted)
	switch {
	case found == nil && begins && site.Spec.Enabled:
		return []texts.Text{texts.Of("sites_programs.ask_all_set_up", "name", name), command}
	case found == nil && begins:
		return []texts.Text{texts.Of("sites_programs.ask_all_set_up_enabled", "name", name), command}
	case found == nil:
		return []texts.Text{texts.Of("sites_programs.ask_all_set_up_off", "name", name), command}
	case found.Program != wanted:
		lines := []texts.Text{texts.Of("sites_programs.ask_all_changed", "name", name)}
		switch {
		case !begins:
		case !site.Spec.Enabled:
			lines[0] = texts.Of("sites_programs.ask_all_changed_enabled", "name", name)
		case isPaused(found):
			lines[0] = texts.Of("sites_programs.ask_all_changed_paused", "name", name)
		default:
			lines[0] = texts.Of("sites_programs.ask_all_changed_started", "name", name)
		}
		if begins && found.Command == wanted.Command { // or it is among the settings
			lines = append(lines, command)
		}
		lines = append(lines, settingsBesides(wanted, found.Program)...)
		lines = append(lines, texts.Of("sites_programs.ask_until_now"))
		lines = append(lines, settingsBesides(found.Program, wanted)...)
		if notRunning(*found, site) {
			lines = append(lines, texts.Of("sites_programs.ask_not_running"))
		}
		if found.Unfinished {
			lines = append(lines, unfinishedProgram)
		}
		if (begins || !wanted.Enabled) && atWork(found) {
			lines = append(lines, texts.Of("sites_programs.ask_present"))
		}
		return lines
	case found.Unfinished && begins && site.Spec.Enabled && atWork(found):
		return []texts.Text{texts.Of("sites_programs.ask_all_again", "name", name), command, texts.Of("sites_programs.ask_present")}
	case found.Unfinished && begins && site.Spec.Enabled:
		return []texts.Text{texts.Of("sites_programs.ask_all_again", "name", name), command}
	case found.Unfinished && begins:
		return []texts.Text{texts.Of("sites_programs.ask_all_stopped_enabled", "name", name), command}
	case found.Unfinished && atWork(found):
		return []texts.Text{texts.Of("sites_programs.ask_all_stopped", "name", name), texts.Of("sites_programs.ask_present")}
	case found.Unfinished:
		return []texts.Text{texts.Of("sites_programs.ask_all_stopped", "name", name)}
	case begins:
		return []texts.Text{texts.Of("sites_programs.ask_all_started", "name", name), command}
	}
	return nil
}

// atWork reports whether a program can have something to finish. One that is about to start again counts as well: whoever reads a
// question must not get another one each time that a program ends and is started again.
func atWork(found *api.ProgramStatus) bool {
	return found != nil && found.State != api.ProgramOff && found.State != api.ProgramPaused
}

// unfinishedProgram is for a program whose record on the server is ahead of what systemd does.
var unfinishedProgram = texts.Of("sites_programs.unfinished")

// runsWell is the class of the one state that is as it should be, see describeProgram.
const runsWell = "status-green"

// programFacts says how a program is, for the block "program-facts".
type programFacts struct {
	Name   string
	State  statusLabel
	Also   texts.Text   // what State would say if nothing worse was true, or nil
	Since  time.Time    // or zero, also where it would only be the time of the last attempt
	Until  time.Time    // when it has to be finished, or zero
	Memory string       // or ""
	Ended  []texts.Text // how it has ended without being asked
	Lately bool         // with an error, as far as is known: a reason to look at it now
	Notes  []texts.Text
	Apart  bool // see api.Program

	Trouble  *programBar
	Replaces bool // it takes the place of the one on the page
}

// programView is what the panel knows about a program besides what the agent tells.
type programView struct {
	going    bool // it was to be deleted
	halfway  bool // its last change was not finished
	unlike   bool // the panel wants something else than the server has
	changing bool // the job that is on its way is about it
	settled  bool // no job changes it or its site, and the panel has the settings of the site
}

// worst gives the program the word that counts most, if something is true that the one of the agent hides. That one is said
// beside it. What does not run at all, and what somebody has to look into, stays as it is: everything else has a sentence of
// its own in the row.
func (f *programFacts) worst(view programView) {
	const orange, blue = "status-orange", "status-blue"
	var word statusLabel
	switch {
	case f.State.Class == "status-red":
		return
	case view.going && view.changing:
		word = statusLabel{texts.Of("sites_programs.word_being_deleted"), blue}
	case view.going:
		word = statusLabel{texts.Of("sites_programs.word_not_deleted"), orange}
	case f.State.Class == orange:
		return
	case f.Lately:
		word = statusLabel{texts.Of("sites_programs.ended_lately"), orange}
	case view.halfway:
		word = statusLabel{texts.Of("sites_programs.not_finished"), orange}
	case view.unlike && view.changing:
		word = statusLabel{texts.Of("sites_programs.being_changed"), blue}
	case view.unlike && view.settled:
		word = statusLabel{texts.Of("sites_programs.other_settings"), orange}
	case view.unlike: // a job changes the site, or its settings are still in a backup
		word = statusLabel{texts.Of("sites_programs.not_known"), orange}
	default:
		return
	}
	f.State, f.Also = word, f.State.Label.(texts.Text)
}

// programBar is a program that does not do its work, on top of the tab: with a button to start it, or the way to
// what it has written.
type programBar struct {
	Name        string
	Title, Text texts.Text
	Path        string // of the page of the program
	Restart     bool
}

// programBars are for the block "program-bars".
type programBars struct {
	Bars     []programBar
	Version  string
	Closed   bool
	Replaces bool
}

// bars returns what is on top of the tab. Nobody has to repair a program that is to go.
func (s *server) programBars(all sitePrograms, state programsState) programBars {
	bars := programBars{Version: state.Version, Closed: state.Closed()}
	for _, one := range all.server {
		if row, _ := s.programRow(all, one.Name); row.Facts.Trouble != nil && !row.Going {
			row.Facts.Trouble.Name, row.Facts.Trouble.Path = row.Name.String(), row.Path
			bars.Bars = append(bars.Bars, *row.Facts.Trouble)
		}
	}
	return bars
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

// howItEnded is endOfProgram for the pages of the programs.
func howItEnded(end api.ProgramEnd) texts.Text {
	name, named := signalNames[end.Signal]
	switch {
	case end.Signal == 9:
		return texts.Of("sites_programs.by_kill")
	case end.Signal != 0 && named:
		return texts.Of("sites_programs.by_signal", "signal", name)
	case end.Signal != 0:
		return texts.Of("sites_programs.by_number", "number", end.Signal)
	case end.ExitCode == 0:
		return texts.Of("sites_programs.without_error")
	case end.ExitCode == 126:
		return texts.Of("sites_programs.with_code_126", "code", end.ExitCode)
	case end.ExitCode == 127:
		return texts.Of("sites_programs.with_code_127", "code", end.ExitCode)
	}
	return texts.Of("sites_programs.with_code", "code", end.ExitCode)
}

// endsOfProgram says how often a program has ended with an error, and how the last time. lately is whether an error can have
// been within the last hour: nobody knows when the others were than the last end.
func endsOfProgram(status api.ProgramStatus, now time.Time) (ends []texts.Text, lately bool) {
	last := status.LastEnd
	known := last != nil && !last.At.IsZero()
	lately = (withError(last) || status.Crashes > 0) && (!known || now.Sub(last.At) < recentError)
	switch {
	case known && withError(last) && status.Crashes > 0:
		return []texts.Text{texts.Of("sites_programs.crashes_last", "n", status.Crashes, "time", last.At, "how", howItEnded(*last))}, lately
	case status.Crashes > 0 && lately:
		ends = append(ends, texts.Of("sites_programs.crashes_when", "n", status.Crashes))
	case status.Crashes > 0:
		ends = append(ends, texts.Of("sites_programs.crashes", "n", status.Crashes))
	}
	if known {
		ends = append(ends, texts.Of("sites_programs.last_end", "time", last.At, "how", howItEnded(*last)))
	}
	return ends, lately
}

func withError(end *api.ProgramEnd) bool { return end != nil && (end.ExitCode != 0 || end.Signal != 0) }

// describeProgram says how a program is by what the agent tells, and worst what else counts. "Running" in green is only one
// that goes on: whatever ends and is started again has another word, or it would look calm between two errors.
// TestCalmWordOfPrograms goes through all that the agent tells.
func describeProgram(status api.ProgramStatus, siteEnabled bool, now time.Time) programFacts {
	const red, orange, blue, grey = "status-red", "status-orange", "status-blue", "status-secondary"
	facts := programFacts{Name: status.Name.String(), Since: status.Since, Apart: status.Apart}
	facts.Ended, facts.Lately = endsOfProgram(status, now)
	if status.MemoryBytes > 0 {
		facts.Memory = humanSize(status.MemoryBytes)
	}
	label := func(text texts.Text, class string, notes ...texts.Text) {
		facts.State, facts.Notes = statusLabel{text, class}, notes
	}
	untilStarted := texts.Of("sites_programs.until_started", "name", status.Name)
	wanted := status.Enabled && siteEnabled
	switch status.State {
	case api.ProgramRuns:
		switch {
		case status.PauseUnknown:
			label(texts.Of("sites_programs.not_known_now"), orange, texts.Of("sites_programs.why_not_known"))
		case facts.Lately:
			label(texts.Of("sites_programs.running_again"), orange)
		case status.LastEnd != nil && now.Sub(status.LastEnd.At) < youngProgram:
			label(texts.Of("sites_programs.started_again"), blue, texts.Of("sites_programs.ended_itself"))
		default:
			label(texts.Of("sites_programs.running"), runsWell)
		}
	case api.ProgramFinishing:
		facts.Until = status.Until
		label(texts.Of("sites_programs.finishing"), blue, finishingProgram(status, siteEnabled)...)
	case api.ProgramPausing:
		label(texts.Of("sites_programs.finishing"), blue, texts.Of("sites_programs.why_pausing"), untilStarted)
	case api.ProgramPaused:
		label(texts.Of("sites_programs.paused"), orange, texts.Of("sites_programs.why_paused"), untilStarted)
	case api.ProgramWaits:
		facts.Since = time.Time{}
		switch {
		case status.LastEnd == nil:
			label(texts.Of("sites_programs.about_to_start"), blue)
		case !withError(status.LastEnd) && facts.Lately:
			label(texts.Of("sites_programs.starts_again"), orange, texts.Of("sites_programs.ended_itself"))
		case !withError(status.LastEnd):
			label(texts.Of("sites_programs.starts_again"), blue, texts.Of("sites_programs.ended_itself"))
		default:
			label(texts.Of("sites_programs.starts_again"), orange, texts.Of("sites_programs.ended_with_error"))
		}
	case api.ProgramBroken:
		facts.Since, facts.Lately = time.Time{}, true
		label(texts.Of("sites_programs.broken"), red, texts.Of("sites_programs.why_broken"))
		if status.LastEnd == nil {
			facts.Notes = []texts.Text{texts.Of("sites_programs.why_not_started")}
		}
		facts.Trouble = &programBar{Title: texts.Of("sites_programs.is_broken", "name", status.Name), Text: texts.Of("sites_programs.is_broken_text")}
	default:
		switch {
		case wanted && status.Restoring:
			facts.Lately = false // it stands still, and whoever starts it looks at it then
			label(texts.Of("sites_programs.stopped_for_restore"), blue, texts.Of("sites_programs.why_restore"))
		case wanted:
			label(texts.Of("sites_programs.does_not_run"), red, texts.Of("sites_programs.why_stopped"))
			facts.Trouble = &programBar{Title: texts.Of("sites_programs.is_stopped", "name", status.Name), Text: texts.Of("sites_programs.is_stopped_text"), Restart: true}
		default:
			facts.Lately = false
			label(texts.Of("sites_programs.off"), grey)
		}
	}
	return facts
}

// finishingProgram says what comes of a program that was asked to end.
func finishingProgram(status api.ProgramStatus, siteEnabled bool) []texts.Text {
	rest, then := texts.Of("sites_programs.rest_seconds", "seconds", int(api.ProgramGrace.Seconds())), texts.Of("sites_programs.then_off")
	switch {
	case !status.Until.IsZero():
		rest = texts.Of("sites_programs.rest_cut_off")
	case siteEnabled:
		rest = texts.Of("sites_programs.rest_unknown")
	}
	switch {
	case !siteEnabled:
		then = texts.Of("sites_programs.then_disabled")
	case status.Enabled:
		then = texts.Of("sites_programs.then_starts")
	}
	return []texts.Text{texts.Of("sites_programs.asked_to_end"), rest, then}
}

// untilItGoesOn has the two ways back for a program that is paused, for the pages that have not moved into the files yet.
func untilItGoesOn(name ident.ProgramName) string {
	return fmt.Sprintf(" until the site starts it again with \"simple-panel program start %s\", or somebody restarts it on its page.", name)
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
	Errors                 map[string]texts.Text

	Filled  texts.Text // that a programPreset has filled it, or nil
	Present bool       // it is for a program that is there already, whose name stays

	CommandHint, MinutesHint texts.Text
}

// hint says at the fields where the command runs, and what counts for one that ends right now.
func (f *programForm) hint(site store.Site, state string) {
	f.CommandHint = texts.Of("sites_programs.command_hint", "user", site.Spec.User, "dir", path.Join(api.WebDir, site.Spec.Domain.String()), "php", site.Spec.PHP.Version)
	f.MinutesHint = texts.Of("sites_programs.minutes_hint", "most", api.MaxStopMinutes)
	if state == api.ProgramFinishing {
		f.MinutesHint = texts.Of("sites_programs.minutes_hint_finishing", "most", api.MaxStopMinutes)
	}
}

// typed reports whether somebody has typed something into it that a program that is there does not have.
func (f programForm) typed(program api.Program) bool {
	present := programFormOf(program)
	return f.Command != present.Command || f.Minutes != present.Minutes || f.Enabled != present.Enabled || f.NewCode != present.NewCode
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
	f.Errors = map[string]texts.Text{}
	if !f.Present {
		name, err := ident.ParseProgramName(f.Name)
		switch {
		case f.Name == "":
			f.Errors["name"] = texts.Of("sites_programs.no_name")
		case err != nil:
			f.Errors["name"] = texts.Of("sites_programs.bad_name")
		}
		program.Name = name
	}
	switch err := ident.CheckCronCommand(f.Command); {
	case f.Command == "":
		f.Errors["command"] = texts.Of("sites_programs.no_command")
	case err != nil:
		f.Errors["command"] = texts.Of("sites_programs.bad_command", "most", ident.MaxCronCommand)
	}
	minutes, err := strconv.Atoi(f.Minutes)
	if err != nil || minutes < 1 || minutes > api.MaxStopMinutes {
		f.Errors["minutes"] = texts.Of("sites_programs.bad_minutes", "most", api.MaxStopMinutes)
	}
	program.Command, program.StopMinutes, program.Enabled, program.Apart = f.Command, minutes, f.Enabled, !f.NewCode
	return len(f.Errors) == 0
}

// programWords says what a program is, for a question.
func programWords(program api.Program) string {
	settings := []texts.Text{texts.Of("sites_programs.setting_minutes", "n", program.StopMinutes)}
	if program.Apart {
		settings = append(settings, texts.Of("sites_programs.apart"))
	}
	if !program.Enabled {
		settings = append(settings, texts.Of("sites_programs.setting_off"))
	}
	return inQuestion(commandOf(program)) + "\n" + inQuestion(settings...)
}

// runsAs says in a question who a program is.
func runsAs(program api.Program, site store.Site) texts.Text {
	switch user := site.Spec.User; {
	case !program.Enabled && !site.Spec.Enabled:
		return texts.Of("sites_programs.ask_runs_both", "user", user)
	case !program.Enabled:
		return texts.Of("sites_programs.ask_runs_off", "user", user)
	case !site.Spec.Enabled:
		return texts.Of("sites_programs.ask_runs_disabled", "user", user)
	default:
		return texts.Of("sites_programs.ask_runs", "user", user)
	}
}

// runsAndReads is runsAs for a new program, with what that user can do.
func runsAndReads(program api.Program, site store.Site) texts.Text {
	switch user := site.Spec.User; {
	case !program.Enabled && !site.Spec.Enabled:
		return texts.Of("sites_programs.ask_runs_reads_both", "user", user)
	case !program.Enabled:
		return texts.Of("sites_programs.ask_runs_reads_off", "user", user)
	case !site.Spec.Enabled:
		return texts.Of("sites_programs.ask_runs_reads_disabled", "user", user)
	default:
		return texts.Of("sites_programs.ask_runs_reads", "user", user)
	}
}

// programsTab is the data of the Programs tab.
type programsTab struct {
	programsState
	Bars     programBars
	Programs []programRow
	Unlisted []programRow
	Form     programForm
	None     bool // the panel lists none, and the server says that it has none
	Unfolded bool // the form, which has something in it, or there is nothing else on the page
	Full     int  // how many programs there are if no more can be added, or 0
	Presets  []programPreset

	SameQueue []string // commands of cron jobs that work on the queue as well, see visible
}

// programPage is the data of the page of a program.
type programPage struct {
	programsState
	Program  programRow
	Form     programForm
	Unfolded bool // the form, which has something in it that is not saved
	Log      logView
	Refresh  string // where the text of the log is loaded from again
	File     string // the log on the server
}

// programsState is what both pages say about the last change, and whether there can be another one.
type programsState struct {
	Version string
	Unknown texts.Text // why nothing is known about the programs
	Locked  texts.Text // why else the forms cannot be used, or nil
	Pending *store.Job // that applies the programs and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Reapply bool       // applying the programs again would help
	HasAll  bool       // or it only finishes what was cut off, because the server has all of them
	Wait    string     // to poll while Pending
	Poll    string     // where the facts are loaded from again, "" if nothing changes soon
}

// Closed reports whether the forms cannot be used. While a change is on its way, nobody knows what comes of
// it, and it takes seconds.
func (t programsState) Closed() bool { return t.Unknown != nil || t.Locked != nil || t.Pending != nil }

func (s *server) programsState(r *http.Request, all sitePrograms) programsState {
	state := programsState{Version: all.version(), Locked: s.listLock(r, all.site)}
	state.Pending, state.Failed = splitApply(all.list.Applied)
	if state.Pending != nil && r.Method == http.MethodGet {
		state.Wait = fmt.Sprintf("/sites/%d/programs/wait?job=%d", all.site.ID, state.Pending.ID)
	}
	if state.Locked == nil && slices.ContainsFunc(all.server, func(one api.ProgramStatus) bool { return one.Restoring }) {
		state.Locked = texts.Of("sites_programs.restored")
	}
	if all.silent != nil {
		state.Unknown = texts.Of("sites_programs.unknown", "reason", aboutAgent(all.silent))
	}
	state.Reapply = state.Failed != nil || all.lacking()
	state.HasAll = all.silent == nil && len(all.changes()) == 0
	return state
}

// lacking reports whether the server does not have all programs as the panel lists them.
func (all sitePrograms) lacking() bool {
	return slices.ContainsFunc(all.list.Programs, func(wanted api.Program) bool {
		return all.silent == nil && all.settled() && !asWanted(wanted, all.onServer(wanted.Name))
	})
}

func (s *server) renderPrograms(w http.ResponseWriter, r *http.Request, status int, all sitePrograms, notice texts.Text, form programForm) error {
	tab := programsTab{programsState: s.programsState(r, all), Unfolded: all.count() == 0 || form.Command != "" || form.Errors != nil}
	if n := all.count(); n >= api.MaxPrograms {
		tab.Full = n
	}
	form.hint(all.site, "")
	tab.Form, tab.Bars = form, s.programBars(all, tab.programsState)
	tab.Programs, tab.Unlisted = s.programRows(all)
	tab.None = all.silent == nil && all.count()+len(all.list.Going) == 0
	tab.Presets = programPresetsOf(all.site, all.taken)
	if r.Method == http.MethodGet && slices.ContainsFunc(all.server, func(one api.ProgramStatus) bool { return changing(one, s.now()) }) {
		tab.Poll = fmt.Sprintf("/sites/%d/programs/states?%s=yes", all.site.ID, barsField)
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
	return s.renderPrograms(w, r, http.StatusOK, all, nil, form)
}

// barsField asks for what is on top of the tab as well, which the page of a program has no place for.
const barsField = "bars"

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
	view := struct {
		Facts []programFacts
		Bars  *programBars
	}{}
	if r.URL.Query().Has(barsField) {
		view.Bars = new(s.programBars(all, s.programsState(r, all)))
		view.Bars.Replaces = true
	}
	for _, one := range all.server {
		if changing(one, s.now()) {
			status = http.StatusOK
		}
		row, _ := s.programRow(all, one.Name)
		row.Facts.Replaces = true
		view.Facts = append(view.Facts, row.Facts)
	}
	return s.execute(w, status, "sites_programs", "program-states", view)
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

func (s *server) renderProgram(w http.ResponseWriter, r *http.Request, status int, all sitePrograms, row programRow, notice texts.Text, form programForm) error {
	form.Present, form.Name = true, row.Name.String()
	form.hint(all.site, row.state())
	page := programPage{programsState: s.programsState(r, all), Program: row, Form: form, Unfolded: form.typed(row.Program),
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
	return s.renderProgram(w, r, http.StatusOK, all, row, nil, programFormOf(row.Program))
}

// programLog asks the agent for the end of what a program has written, and how it is. status is nil without
// an answer.
func (s *server) programLog(r *http.Request, site store.Site, name ident.ProgramName) (view logView, status *api.ProgramStatus) {
	out, err := callAgent[api.ProgramOutput](r.Context(), s, api.OpProgramOutput, api.ProgramRef{Site: site.Spec.Domain, Name: name})
	if reported, ok := errors.AsType[*rpc.Error](err); ok && reported.Code == rpc.CodeConflict {
		view.Failed = texts.Verbatim(sentence(errors.New(reported.Message)))
		return view, nil
	} else if err != nil {
		view.Failed = texts.Of("sites_logs.not_read", "reason", aboutAgent(err))
		return view, nil
	}
	view.AllRead = out.AllRead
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
	list, err := s.Store.Programs(r.Context(), site.ID)
	if err != nil {
		return err
	}
	row, _ := s.programRow(sitePrograms{site: site, list: list, server: []api.ProgramStatus{*state}}, name)
	row.Facts.Replaces = true
	return s.renderBlock(w, "sites_program", "program-log", struct {
		Log   logView
		Facts programFacts
	}{log, row.Facts})
}

// refusePrograms says why a form cannot be used now, or returns ok. notice can be nil, if the page says
// it anyway. typed says that somebody has typed something, which comes back.
func (s *server) refusePrograms(r *http.Request, all sitePrograms, typed bool) (notice texts.Text, ok bool) {
	switch {
	case s.programsState(r, all).Closed():
		return nil, false
	case r.PostForm.Get(programsVersionField) == all.version() && (!r.PostForm.Has("command") || r.PostForm.Has(programTicksField)):
		return nil, true
	case typed:
		return texts.Of("sites_programs.changed_typed"), false
	}
	return programsChanged, false
}

// newProgram reads the form for a new program. ok is false if it has answered.
func (s *server) newProgram(w http.ResponseWriter, r *http.Request) (all sitePrograms, program api.Program, ok bool, err error) {
	if all, err = s.programsOfSite(r); err != nil {
		return
	}
	form := readProgramForm(r.PostForm)
	if notice, ok := s.refusePrograms(r, all, true); !ok {
		return all, program, false, s.renderPrograms(w, r, http.StatusConflict, all, notice, form)
	}
	valid := form.fill(&program)
	switch name := program.Name; {
	case form.Errors["name"] != nil:
	case slices.Contains(all.list.Going, name):
		form.Errors["name"] = texts.Of("sites_programs.name_goes")
		if all.onServer(name) == nil { // it has no page any more
			form.Errors["name"] = texts.Of("sites_programs.name_half_gone")
		}
	case all.listed(name) != nil:
		form.Errors["name"] = texts.Of("sites_programs.name_taken")
	case all.onServer(name) != nil:
		form.Errors["name"] = texts.Of("sites_programs.name_on_server")
	}
	switch {
	case !valid || len(form.Errors) > 0:
		return all, program, false, s.renderPrograms(w, r, http.StatusUnprocessableEntity, all, nil, form)
	case all.count() >= api.MaxPrograms:
		return all, program, false, s.renderPrograms(w, r, http.StatusConflict, all, texts.Of("sites_programs.nothing_added"), form)
	}
	return all, program, true, nil
}

// prepareNewProgram checks everything about a new program except the code.
func (s *server) prepareNewProgram(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, program, ok, err := s.newProgram(w, r)
	if !ok {
		return "", false, err
	}
	return additionQuestion(all.site, program), true, nil
}

func additionQuestion(site store.Site, program api.Program) string {
	return inQuestion(texts.Of("sites_programs.ask_add", "name", program.Name, "site", site.Spec.Domain), runsAndReads(program, site)) + "\n" + programWords(program)
}

// createProgram runs after prepareNewProgram and with a valid code.
func (s *server) createProgram(w http.ResponseWriter, r *http.Request) error {
	all, program, ok, err := s.newProgram(w, r)
	if !ok {
		return err
	}
	if !visitOf(r).confirms(additionQuestion(all.site, program)) { // since a moment ago
		return s.renderPrograms(w, r, http.StatusConflict, all, texts.Of("sites_programs.changed_typed"), readProgramForm(r.PostForm))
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
		notice = texts.Of("sites_programs.too_many", "most", api.MaxPrograms)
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

// starting reports whether to apply all programs again starts something, which takes a code. Everything else is only asked.
func (s *server) starting(all sitePrograms) bool {
	return slices.ContainsFunc(all.list.Programs, func(wanted api.Program) bool {
		row, ok := s.programRow(all, wanted.Name)
		return ok && row.needsCode(wanted, all.site)
	})
}

// prepareApplication says what it changes to apply all programs again, unless that is nothing.
func (s *server) prepareApplication(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, err := s.programsOfSite(r)
	if err != nil {
		return "", false, err
	}
	if notice, ok := s.refusePrograms(r, all, false); !ok {
		return "", false, s.renderPrograms(w, r, http.StatusConflict, all, notice, newProgramForm())
	}
	description = all.applicationQuestion()
	visitOf(r).needsCode = description != "" && s.starting(all)
	return description, true, nil
}

// applicationQuestion says what it changes to apply all programs again, or returns "".
func (all sitePrograms) applicationQuestion() string {
	changes := all.changes()
	if len(changes) == 0 {
		return ""
	}
	return inQuestion(texts.Of("sites_programs.ask_apply", "site", all.site.Spec.Domain, "user", all.site.Spec.User)) + "\n" + inLines(changes)
}

// applyPrograms runs after prepareApplication. It has the agent set up all programs as the panel lists them.
func (s *server) applyPrograms(w http.ResponseWriter, r *http.Request) error {
	all, err := s.programsOfSite(r)
	if err != nil {
		return err
	}
	if notice, ok := s.refusePrograms(r, all, false); !ok {
		return s.renderPrograms(w, r, http.StatusConflict, all, notice, newProgramForm())
	}
	if v := visitOf(r); !v.confirms(all.applicationQuestion()) || s.starting(all) && !v.needsCode { // since a moment ago
		return s.renderPrograms(w, r, http.StatusConflict, all, programsChanged, newProgramForm())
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
	typed := r.PostForm.Has("command")
	notice, ok := s.refusePrograms(r, all, typed)
	if ok {
		return all, row, true, nil
	}
	form := programFormOf(row.Program)
	if typed {
		form = readProgramForm(r.PostForm)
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
		return all, row, program, false, s.renderProgram(w, r, http.StatusUnprocessableEntity, all, row, nil, form)
	case row.Unlisted && row.Going: // its page has no form
		return all, row, program, false, s.renderProgram(w, r, http.StatusConflict, all, row, texts.Of("sites_programs.nothing_done"), form)
	}
	return all, row, program, true, nil
}

// prepareProgramChange asks for a code if the change starts something. To give a program another time, or to
// switch it off, needs none.
func (s *server) prepareProgramChange(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, row, program, ok, err := s.changedProgram(w, r)
	if !ok {
		return "", false, err
	}
	return row.changeQuestion(all, program), true, nil
}

// changeQuestion is what a code confirms before a program gets these settings, or "" if that needs none.
func (row programRow) changeQuestion(all sitePrograms, program api.Program) string {
	if !row.needsCode(program, all.site) {
		return ""
	}
	name, domain := program.Name, all.site.Spec.Domain
	does := texts.Of("sites_programs.ask_change", "name", name, "site", domain)
	switch {
	case row.Unlisted:
		does = texts.Of("sites_programs.ask_take_over", "name", name, "site", domain)
	case row.present == nil:
		does = texts.Of("sites_programs.ask_set_up", "name", name, "site", domain)
	case program.Command == row.Command && !row.Enabled:
		does = texts.Of("sites_programs.ask_switch_on", "name", name, "site", domain)
	case program.Command == row.Command && !all.site.Spec.Enabled:
		does = texts.Of("sites_programs.ask_finish", "name", name, "site", domain)
	case program.Command == row.Command:
		does = texts.Of("sites_programs.ask_start_again", "name", name, "site", domain)
	}
	description := inQuestion(does, runsAs(program, all.site), texts.Of("sites_programs.ask_from_then_on")) + "\n" + programWords(program)
	if row.present != nil {
		description += "\n" + inQuestion(texts.Of("sites_programs.ask_until_now")) + "\n" + programWords(row.Program)
	}
	if row.present != nil && row.present.Unfinished {
		description += "\n" + inQuestion(unfinishedProgram)
	}
	if row.state() == api.ProgramPausing {
		description += "\n" + inQuestion(texts.Of("sites_programs.ask_pausing"))
	} else if atWork(row.present) {
		description += "\n" + inQuestion(texts.Of("sites_programs.ask_present"))
	}
	if row.state() == api.ProgramPaused {
		description += "\n" + inQuestion(texts.Of("sites_programs.ask_paused"))
	}
	return description
}

// changeProgram runs after prepareProgramChange. It also takes over a program that only the server has.
func (s *server) changeProgram(w http.ResponseWriter, r *http.Request) error {
	all, row, program, ok, err := s.changedProgram(w, r)
	if !ok {
		return err
	}
	if !visitOf(r).confirms(row.changeQuestion(all, program)) { // since a moment ago
		return s.renderProgram(w, r, http.StatusConflict, all, row, texts.Of("sites_programs.changed_typed"), readProgramForm(r.PostForm))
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

// begins reports whether a restart starts something, for which somebody needs a code: a program that does not run, another
// command than runs, or one whose pause it ends. That has a reason that nobody sees here. Everything else the site can do itself
// with "simple-panel program restart".
func (row programRow) begins(site store.Site) bool {
	return isPaused(row.present) || row.needsCode(row.Program, site)
}

// prepareProgramRestart asks what restartQuestion says.
func (s *server) prepareProgramRestart(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, row, ok, err := s.programAction(w, r)
	if !ok || !row.CanRestart() {
		return "", ok, err
	}
	visitOf(r).needsCode = row.begins(all.site)
	return row.restartQuestion(all.site), true, nil
}

// restartQuestion says what a restart cuts off, or what it starts. It is "" for a program that waits for its next start, or that
// finishes its work already: that loses nothing by it.
func (row programRow) restartQuestion(site store.Site) string {
	begins, name, domain := row.begins(site), row.Name, site.Spec.Domain
	var sentences []texts.Text // about what is at work now
	switch row.state() {
	case api.ProgramRuns, api.ProgramWaits, api.ProgramBroken: // see atWork
		sentences = append(sentences, texts.Of("sites_programs.ask_work", "n", row.StopMinutes))
	case api.ProgramFinishing:
		sentences = append(sentences, texts.Of("sites_programs.ask_finishes_already"))
	case api.ProgramPausing:
		sentences = append(sentences, texts.Of("sites_programs.ask_ends_pausing", "n", row.StopMinutes))
	case api.ProgramPaused:
		sentences = append(sentences, texts.Of("sites_programs.ask_ends_pause"))
	}
	if row.present.PauseUnknown {
		sentences = append(sentences, texts.Of("sites_programs.ask_pause_unknown"))
	}
	switch {
	case !begins && row.state() != api.ProgramRuns:
		return ""
	case !begins:
		return inQuestion(append([]texts.Text{texts.Of("sites_programs.ask_restart", "name", name, "site", domain)}, sentences...)...)
	}
	description := inQuestion(texts.Of("sites_programs.ask_start_again", "name", name, "site", domain), runsAs(row.Program, site)) + "\n" + programWords(row.Program)
	if len(sentences) > 0 {
		description += "\n" + inQuestion(sentences...)
	}
	return description
}

// restartProgram runs after prepareProgramRestart.
func (s *server) restartProgram(w http.ResponseWriter, r *http.Request) error {
	all, row, ok, err := s.programAction(w, r)
	if !ok {
		return err
	}
	if !row.CanRestart() {
		return s.renderProgram(w, r, http.StatusConflict, all, row, texts.Of("sites_programs.not_restarted"), programFormOf(row.Program))
	}
	if v := visitOf(r); !v.confirms(row.restartQuestion(all.site)) || row.begins(all.site) && !v.needsCode { // since a moment ago
		return s.renderProgram(w, r, http.StatusConflict, all, row, programsChanged, programFormOf(row.Program))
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
	return row.deletionQuestion(all), true, nil
}

func (row programRow) deletionQuestion(all sitePrograms) string {
	name, domain, grace := row.Name, all.site.Spec.Domain, int(api.ProgramGrace.Seconds())
	goes := []texts.Text{texts.Of("sites_programs.ask_delete", "name", name, "site", domain)}
	if row.Unlisted && !row.Going {
		goes[0] = texts.Of("sites_programs.ask_delete_unlisted", "name", name, "site", domain)
	}
	// What it does now counts, and not whether it is switched on: it can still be at work long after that.
	switch {
	case row.present == nil || row.present.State == api.ProgramOff || row.present.State == api.ProgramPaused:
	case row.present.State == api.ProgramFinishing && !all.site.Spec.Enabled:
		goes = append(goes, texts.Of("sites_programs.ask_cut_off_soon"))
	case row.present.State == api.ProgramFinishing:
		cuts := texts.Of("sites_programs.ask_finishing", "seconds", grace)
		if !row.present.Until.IsZero() {
			cuts = texts.Of("sites_programs.ask_finishing_until", "until", row.present.Until, "seconds", grace)
		}
		instead := texts.Of("sites_programs.ask_wait")
		if row.present.Enabled { // then it starts again after that, and is never off
			instead = texts.Of("sites_programs.ask_switch_off_first")
		}
		goes = append(goes, cuts, instead)
	default:
		goes = append(goes, texts.Of("sites_programs.ask_seconds", "seconds", grace), texts.Of("sites_programs.ask_switch_off_first"))
	}
	what := inQuestion(goes...)
	what += "\n" + programWords(row.Program)
	if row.present != nil && row.present.Unfinished {
		what += "\n" + inQuestion(unfinishedProgram)
	}
	if row.Differs != nil {
		what += "\n" + inQuestion(texts.Of("sites_programs.differs")) + "\n" + inLines(row.Differs)
	}
	return what
}

// deleteProgram runs after prepareProgramDeletion and with a valid code.
func (s *server) deleteProgram(w http.ResponseWriter, r *http.Request) error {
	all, row, ok, err := s.programAction(w, r)
	if !ok {
		return err
	}
	if !visitOf(r).confirms(row.deletionQuestion(all)) { // since a moment ago
		return s.renderProgram(w, r, http.StatusConflict, all, row, programsChanged, programFormOf(row.Program))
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
			text += untilItGoesOn(one.Name)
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
