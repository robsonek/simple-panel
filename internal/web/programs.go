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
	programs := make([]api.Program, 0, len(all.server))
	for _, one := range all.server {
		programs = append(programs, one.Program)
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

// programRow is a program on a page.
type programRow struct {
	api.Program        // as the panel wants it, or as the server has it if only that has it
	Shown       string // the command, see visible
	Path        string // of its page
	Unlisted    bool   // only the server has it
	Going       bool   // it was to be deleted, and may be there
	Differs     string // how it is on the server, if that is not what the panel wants
	Facts       programFacts

	present *api.ProgramStatus // nil if the server does not have it, or nobody knows
	runs    bool               // it is to run on the server
}

// CanRestart reports whether the agent would restart it.
func (row programRow) CanRestart() bool { return row.runs }

func (row programRow) OnServer() bool { return row.present != nil }

// programRow returns a program by its name. ok is false if neither the panel nor the server has it.
func (s *server) programRow(all sitePrograms, name ident.ProgramName) (row programRow, ok bool) {
	wanted, present := all.listed(name), all.onServer(name)
	switch {
	case wanted != nil:
		row.Program = *wanted
	case present != nil:
		row.Program, row.Unlisted = present.Program, true
	default:
		return row, false
	}
	row.Shown, row.Path = visible([]byte(row.Command)), fmt.Sprintf("/sites/%d/program/%s", all.site.ID, name)
	row.Going, row.present = slices.Contains(all.list.Going, name), present
	row.runs = present != nil && present.Enabled && all.site.Spec.Enabled
	if wanted != nil && all.silent == nil && all.settled() {
		row.Differs = programDifference(*wanted, present)
	}
	switch {
	case present != nil:
		row.Facts = describeProgram(*present, all.site.Spec.Enabled)
	case row.Differs != "":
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
	return strings.Join(settings, "\n")
}

// programDifference says how a program on the server is not what the panel wants, or returns "".
func programDifference(wanted api.Program, found *api.ProgramStatus) string {
	switch {
	case found == nil:
		return "This program is not on the server."
	case found.Program == wanted:
		return ""
	}
	return "The server has other settings for this program than the panel:\n" + settingsBesides(found.Program, wanted)
}

// changes says what it does to apply all programs again. The server has answered.
func (all sitePrograms) changes() (changes []string) {
	for _, wanted := range all.list.Programs {
		name := "The program " + wanted.Name.String()
		switch found := all.onServer(wanted.Name); {
		case found == nil && wanted.Enabled:
			changes = append(changes, name+" is set up and started.\nCommand: "+visible([]byte(wanted.Command)))
		case found == nil:
			changes = append(changes, name+" is set up, and stays off.")
		case found.Program != wanted:
			changes = append(changes, name+" is changed.\n"+settingsBesides(wanted, found.Program)+"\nUntil now:\n"+settingsBesides(found.Program, wanted))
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
	facts := programFacts{Name: status.Name.String(), Since: status.Since, Crashes: status.Crashes}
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
		label("Running", "status-green")
	case api.ProgramFinishing:
		label("Finishing its work", "status-blue")
		patience := time.Duration(status.StopMinutes) * time.Minute
		if !siteEnabled {
			patience = min(patience, api.ProgramGrace)
		}
		if !status.Since.IsZero() {
			facts.Until = status.Since.Add(patience)
		}
		facts.Note = "It was asked to end, and may first finish what it is doing. What is not done by then is cut off. After that, it stays off."
		if wanted {
			facts.Note = "It was asked to end, and may first finish what it is doing. What is not done by then is cut off. After that, it starts again."
		}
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
	}
	return facts
}

const stoppedProgram = "Nothing starts it by itself any more. Somebody may have stopped it on the server. Restart it to have it back."

// changing reports whether a program can soon be in another state, so that a page asks again.
func changing(status api.ProgramStatus, now time.Time) bool {
	switch status.State {
	case api.ProgramRuns:
		return now.Sub(status.Since) < youngProgram
	case api.ProgramOff:
		return false
	}
	return true
}

// programWarning says what somebody has to do about a program, or returns nil. The title begins with "The
// program".
func programWarning(status api.ProgramStatus, siteEnabled bool) *warning {
	name := "The program " + status.Name.String()
	switch {
	case status.State == api.ProgramBroken:
		text := "The server cannot start it, usually because the site has used up its processes. It goes on trying."
		if status.LastEnd != nil {
			text = "It ends with an error right after each start, or cannot be started. The last end was with " + strings.TrimPrefix(endOfProgram(*status.LastEnd), "ended by ") + ". Its page shows what it has written."
		}
		return &warning{Kind: "danger", Title: name + " is broken", Text: text}
	case status.State == api.ProgramOff && status.Enabled && siteEnabled:
		return &warning{Kind: "danger", Title: name + " does not run", Text: stoppedProgram}
	}
	return nil
}

// programForm is the form for a program.
type programForm struct {
	Name, Command, Minutes string
	Enabled                bool
	Errors                 map[string]string

	Filled  string // the name of the programPreset that it has, or ""
	Present bool   // it is for a program that is there already, whose name stays
}

func newProgramForm() programForm {
	return programForm{Minutes: strconv.Itoa(api.DefaultStopMinutes), Enabled: true}
}

func programFormOf(program api.Program) programForm {
	return programForm{Name: program.Name.String(), Command: program.Command, Minutes: strconv.Itoa(program.StopMinutes), Enabled: program.Enabled, Present: true}
}

func readProgramForm(values url.Values) programForm {
	return programForm{Name: strings.TrimSpace(values.Get("name")), Command: strings.Trim(values.Get("command"), " "),
		Minutes: strings.TrimSpace(values.Get("minutes")), Enabled: values.Has("enabled")}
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
	program.Command, program.StopMinutes, program.Enabled = f.Command, minutes, f.Enabled
	return len(f.Errors) == 0
}

// programWords says what a program is, for a question.
func programWords(program api.Program) string {
	text := "Command: " + visible([]byte(program.Command)) + "\nTime to finish its work: " + counted(program.StopMinutes, "minute") + "."
	if !program.Enabled {
		text += " It is switched off, so it does not run."
	}
	return text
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
	if all.silent != nil {
		state.Unknown = agentProblem(all.silent) + " It is therefore not known how the programs of this site are, and they cannot be changed. Load this page again in a moment."
	}
	state.Reapply = state.Failed != nil || slices.ContainsFunc(all.list.Programs, func(wanted api.Program) bool {
		return all.silent == nil && all.settled() && programDifference(wanted, all.onServer(wanted.Name)) != ""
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

// What works on the queue of Laravel. horizon:snapshot and the like do not.
var queueWorkers = regexp.MustCompile(`\bartisan\s+(\S+\s+)*?(queue:work|queue:listen|horizon)(\s|;|&|\||$)`)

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
		if _, whole, ok := bytes.Cut(text, []byte("\n")); ok { // the first line can lack its beginning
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
	if r.PostForm.Get(programsVersionField) != all.version() {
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
	return fmt.Sprintf("This adds the program %s to %s. It runs all the time as the user %s, who can change all files of the site and read the passwords in them.\n%s",
		program.Name, all.site.Spec.Domain, all.site.Spec.User, programWords(program)), true, nil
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
		notice = "Nothing was added."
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
	return fmt.Sprintf("%s program %s %s: %s", site.Spec.Domain, program.Name, did, startOf(program.Command))
}

// applyPrograms has the agent set up all programs as the panel lists them. It needs no code: somebody has
// confirmed each of them before.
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

// prepareProgramChange asks for a code if something is to run that nobody has confirmed before. To give a
// program another time, or to switch it off, needs none.
func (s *server) prepareProgramChange(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	all, row, program, ok, err := s.changedProgram(w, r)
	if !ok || program.Command == row.Command && (row.Enabled || !program.Enabled) {
		return "", ok, err
	}
	does := "changes the program %s of %s"
	switch {
	case row.Unlisted:
		does = "takes over the program %s of %s, which only the server has, and changes it"
	case program.Command == row.Command:
		does = "switches the program %s of %s on"
	}
	before := row.Program
	if row.present != nil {
		before = row.present.Program
	}
	description = fmt.Sprintf("This "+does+". It runs all the time as the user %s. From then on:\n%s\nUntil now:\n%s",
		program.Name, all.site.Spec.Domain, all.site.Spec.User, programWords(program), programWords(before))
	if row.runs {
		description += "\nThe present one may first finish what it is doing."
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

// restartProgram needs no code: the program may finish its work first, and the site can do the same with
// site-reload.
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
	return s.listQueued(w, r, api.OpProgramRestart, auditedProgram(all.site, row.Program, "restarted"), id, err)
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
	if row.runs {
		what += fmt.Sprintf(" It has %d seconds to finish what it is doing. What takes longer is cut off. If that must not happen, switch it off first, and delete it once it is off.", int(api.ProgramGrace.Seconds()))
	}
	return what + "\n" + programWords(row.Program), true, nil
}

// deleteProgram runs after prepareProgramDeletion and with a valid code.
func (s *server) deleteProgram(w http.ResponseWriter, r *http.Request) error {
	all, row, ok, err := s.programAction(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Delete the program %s of %s", row.Name, all.site.Spec.Domain)
	id, err := s.Store.DeleteProgram(r.Context(), all.site.ID, all.list.Version(), row.Name, title, visitOf(r).session.UserID, time.Now())
	return s.programsQueued(w, r, auditedProgram(all.site, row.Program, "deleted"), id, err)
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

// differences says about each program how the server is not as the panel has it, and what to do. Nothing can
// be said before all is settled, or without an answer.
func (all sitePrograms) differences() (differences []programDiffers) {
	if all.silent != nil || !all.settled() {
		return nil
	}
	for _, wanted := range all.list.Programs {
		name := "The program " + wanted.Name.String()
		switch found := all.onServer(wanted.Name); {
		case found == nil:
			differences = append(differences, programDiffers{true, name + " is not on the server", "The panel lists it, so the site may need it. The tab Programs can apply it again."})
		case found.Program != wanted:
			differences = append(differences, programDiffers{false, name + " has other settings on the server than in the panel", "The tab Programs shows both, and can apply those of the panel again."})
		}
	}
	for _, found := range all.server {
		if all.listed(found.Name) != nil {
			continue
		}
		name := "The program " + found.Name.String()
		if slices.Contains(all.list.Going, found.Name) {
			differences = append(differences, programDiffers{true, name + " was to be deleted, but is still there", "It may go on running. The tab Programs can delete it again."})
		} else {
			differences = append(differences, programDiffers{false, name + " is only on the server", "The panel does not know it. The tab Programs can take it over or delete it."})
		}
	}
	return differences
}

type programDiffers struct {
	serious     bool
	title, text string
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
	if len(all.list.Programs)+len(all.list.Going) == 0 {
		return nil, nil
	}
	if all.ask(ctx, s); all.silent != nil {
		return []string{unknown}, nil
	}
	for _, one := range all.server {
		if slices.Contains(all.list.Going, one.Name) {
			continue // see differences: nobody has to repair it
		}
		if w := programWarning(one, site.Spec.Enabled); w != nil && one.State == api.ProgramBroken {
			warnings = append(warnings, w.Title+". "+w.Text)
		}
	}
	for _, one := range all.differences() {
		differences = append(differences, one.title+". "+one.text)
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

func (h *health) aboutPrograms() {
	for _, all := range h.Programs {
		site := all.site.Spec.Domain.String()
		if all.silent != nil {
			h.cannotCheck("the programs of "+site, noAnswer(all.silent))
			continue
		}
		warn := func(w warning, path, link string) {
			w.Title, w.Path, w.Link = site+": "+w.Title, fmt.Sprintf("/sites/%d/%s", all.site.ID, path), link
			h.warn(w)
		}
		for _, one := range all.server {
			if slices.Contains(all.list.Going, one.Name) {
				continue
			}
			if w := programWarning(one, all.site.Spec.Enabled); w != nil {
				warn(*w, "program/"+one.Name.String(), "Go to the program")
			}
		}
		if h.lacks(all.site.Spec.Domain) { // which is said anyway
			continue
		}
		for _, one := range all.differences() {
			kind := map[bool]string{true: "danger", false: "warning"}[one.serious]
			warn(warning{Kind: kind, Title: one.title, Text: one.text}, "programs", "Go to its programs")
		}
	}
}
