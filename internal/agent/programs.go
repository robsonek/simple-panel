package agent

// A site with PHP can have programs that run all the time, such as a worker of a queue. Each is a service of
// its own, in the slice and in the sandbox of the site: see program.service.tmpl. What is wanted of one is in
// a record in programDir, next to its command.
//
// The site decides what a program does, how long it takes to end and how often it ends. So nobody waits for
// one with changeLock, and restarts are only asked for: systemd starts the program again once it has ended,
// whenever that is, with the files that are there then. A program that goes, or whose site is restored,
// deleted or disabled, has no more than programGrace. What is left after that is killed: by programEnd for a
// disabled site, which nobody waits for, and otherwise by whoever waits for it without changeLock. If somebody
// else changes the site in that time, he kills what is to go at once.
//
// Two scripts belong to all programs. program-run.sh is the first process of each and passes the signal to
// end on. program-end.sh measures the time that a program has for that, and keeps how it has ended.
//
// The site can pause a program with "simple-panel program stop", for example while a deployment changes the
// database. Nothing of root has a part in that: the command writes into a file next to the log, and program-run.sh looks
// there. That directory belongs to root, so the site can write into these files, but never put something else in
// their place, and the names of the panel are the only ones there. systemd sees a program that runs.

import (
	"bytes"
	"cmp"
	"context"
	_ "embed" // for the scripts of the units
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	programDir    = api.ProgramDir
	programScript = programDir + "/run"
	programEnd    = programDir + "/end"

	// programEndsDir is where programEnd keeps how programs have ended, a file for each unit.
	programEndsDir = "/run/simple-panel-programs"

	// programHealthy is how long a program has to run to be more than one that ends at once, and
	// programFailures how often in a row it may do that with an error before it counts as broken.
	// programEnd has the same time.
	programHealthy  = time.Minute
	programFailures = 3
)

// Replaced by tests.
var (
	programGrace = api.ProgramGrace
	programPoll  = 200 * time.Millisecond

	// pauseLimit is for the look at what a site has written about its pauses. A page waits for it.
	pauseLimit = 5 * time.Second
)

//go:embed templates/program-run.sh
var programRunScript []byte

//go:embed templates/program-end.sh
var programEndScript []byte

// programUnit has no other user of a site in it: their names have no minus.
func programUnit(user, name string) string { return "sp-program-" + user + "-" + name + ".service" }
func programUnitPath(user, name string) string {
	return filepath.Join(unitDir, programUnit(user, name))
}
func programRecords(user string) string { return filepath.Join(programDir, user) }
func programRecordPath(user, name string) string {
	return filepath.Join(programRecords(user), name+".json")
}
func programCommandPath(user, name string) string {
	return filepath.Join(programRecords(user), name+".command")
}
func programLog(domain ident.Domain, name string) string {
	return filepath.Join(siteLogs(domain), "program-"+name+".log")
}

// programPause and programSays are the files of a program for its pauses, see program-run.sh. The site
// writes both.
func programPause(domain ident.Domain, name string) string { return api.ProgramPause(domain, name) }
func programSays(domain ident.Domain, name string) string  { return api.ProgramSays(domain, name) }

// programWrites are all files that a program or the site writes about it.
func programWrites(domain ident.Domain, name string) []string {
	log := programLog(domain, name)
	return []string{log, log + ".1", programPause(domain, name), programSays(domain, name)}
}

// reloadMarker is that of a change of what "simple-panel site reload" does. No domain has a colon.
func reloadMarker(user string) string { return "reload:" + user }

// programMarker is that of a change after which a program has to start again. No domain has a colon.
func programMarker(user, name string) string { return "program:" + user + "-" + name }

// systemctlPrograms asks systemd for something about programs that run, and does not wait for it. A job of
// systemd usually waits for those of all units that come before or after it. So without this, a restart of
// MariaDB would wait until the last program of all sites has finished its work, and an update of its
// package with it.
func (a *Agent) systemctlPrograms(ctx context.Context, verb string, units ...string) error {
	return a.systemctlWithin(ctx, checkLimit, append([]string{verb, "--no-block", "--job-mode=ignore-dependencies"}, units...)...)
}

// programRecord is what the agent knows about a program. Before anything of one is deleted, Gone takes its
// place, and that goes last. So a deletion that was cut off is finished by the next change of the site.
type programRecord struct {
	api.Program
	PHP  string `json:",omitempty"` // the version of the site when it was applied last
	Gone bool   `json:",omitempty"`
}

func (a *Agent) loadProgramRecord(user, name string) (*programRecord, error) {
	record := new(programRecord)
	path := programRecordPath(user, name)
	if ok, err := a.readJSON(path, record); err != nil || !ok {
		return nil, err
	}
	if record.Name.String() != name {
		return nil, fmt.Errorf("%s is about another program", path)
	}
	return record, nil
}

// loadPrograms returns the programs of a site, sorted by name. gone are those of which something is left
// although nobody wants them.
func (a *Agent) loadPrograms(user string) (programs []api.Program, gone []ident.ProgramName, err error) {
	names := map[string]ident.ProgramName{}
	for _, place := range []struct{ dir, prefix, suffix string }{
		{programRecords(user), "", ".json"}, {programRecords(user), "", ".command"}, {unitDir, strings.TrimSuffix(programUnit(user, ""), ".service"), ".service"},
	} {
		entries, err := os.ReadDir(a.at(place.dir))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		for _, entry := range entries {
			text, ok := strings.CutPrefix(entry.Name(), place.prefix)
			if ok {
				text, ok = strings.CutSuffix(text, place.suffix)
			}
			if name, err := ident.ParseProgramName(text); ok && err == nil {
				names[text] = name
			}
		}
	}
	for _, name := range slices.SortedFunc(maps.Values(names), func(x, y ident.ProgramName) int { return strings.Compare(x.String(), y.String()) }) {
		record, err := a.loadProgramRecord(user, name.String())
		switch {
		case err != nil:
			return nil, nil, err
		case record == nil || record.Gone:
			gone = append(gone, name)
		default:
			programs = append(programs, record.Program)
		}
	}
	return programs, gone, nil
}

type programTemplate struct {
	api.Program
	Domain       ident.Domain
	User, Slice  string
	Home, LogDir string
	Log          string
	Script, End  string
	Redis        []string // the units of all instances that the site can have
	Backstop     int      // minutes
}

// programCommandFile is what programScript runs.
func programCommandFile(spec api.SiteSpec, gid int, program api.Program) file {
	return file{path: programCommandPath(spec.User.String(), program.Name.String()), data: []byte(program.Command + "\n"), mode: 0o640, gid: gid}
}

func programUnitFile(spec api.SiteSpec, program api.Program) file {
	user := spec.User.String()
	data := programTemplate{
		Program: program, Domain: spec.Domain, User: user, Slice: sliceName(user), Home: siteHome(spec.Domain), LogDir: siteLogs(spec.Domain),
		Log: programLog(spec.Domain, program.Name.String()), Script: programScript, End: programEnd, Backstop: program.StopMinutes + 2,
	}
	for _, name := range ident.RedisNames() {
		data.Redis = append(data.Redis, redisUnit(user, name)+".service") // systemd does not mind if there is none
	}
	return file{path: programUnitPath(user, program.Name.String()), data: render("program.service", data), mode: 0o644}
}

// programScripts are what all programs have in common.
func programScripts() []file {
	return []file{{path: programScript, data: programRunScript, mode: 0o755}, {path: programEnd, data: programEndScript, mode: 0o700}}
}

// programFilesOf are all files from templates that the programs of a site need.
func programFilesOf(spec api.SiteSpec, programs []api.Program) []file {
	if len(programs) == 0 {
		return nil
	}
	files := append(programScripts(), sliceFile(spec.Domain, spec.User.String()))
	for _, program := range programs {
		files = append(files, programUnitFile(spec, program))
	}
	return files
}

// followPrograms brings the programs of a site in line with its spec, after that was applied, and finishes
// what was cut off.
func (a *Agent) followPrograms(ctx context.Context, spec api.SiteSpec, uid int) error {
	programs, gone, err := a.loadPrograms(spec.User.String())
	if err != nil {
		return err
	}
	if err := a.removePrograms(ctx, spec.Domain, gone); err != nil {
		return err
	}
	if err := a.syncPrograms(ctx, ctx, spec, uid, programs); err != nil {
		return err
	}
	if err := a.followReload(ctx, spec); err != nil { // also if there is none left
		return err
	}
	return a.remove(markerPath(sitePrograms(spec.User.String())))
}

// syncPrograms makes programs of a site what they are to be. All others stay as they are. A program starts
// again only if its command or the version of PHP has changed. What else is new, such as a
// stricter sandbox of a later version, counts from its next start on. own is the context for the units,
// and ctx that for what others use as well. The caller has changeLock.
//
// It can be repeated after an interruption at any point.
func (a *Agent) syncPrograms(ctx, own context.Context, spec api.SiteSpec, uid int, programs []api.Program) error {
	if len(programs) == 0 || spec.PHP == nil { // see checkState for the latter
		return nil
	}
	user := spec.User.String()
	if err := a.ensureDir(programDir, 0o711, 0, 0); err != nil {
		return err
	}
	if err := a.ensureDir(programRecords(user), 0o750, 0, uid); err != nil {
		return err
	}
	for _, f := range append(programScripts(), sliceFile(spec.Domain, user)) {
		if due, err := a.mustWrite(ctx, &f); err != nil {
			return err
		} else if !due {
			continue
		}
		if err := a.writeFile(f); err != nil {
			return err
		}
	}
	restart := map[string]bool{}
	for _, program := range programs {
		again, err := a.writeProgram(own, spec, uid, program)
		if err != nil {
			return err
		}
		restart[program.Name.String()] = again
	}
	// Always, because an interrupted attempt may not have got here.
	if err := a.reloadSlice(ctx, sliceName(user)); err != nil {
		return err
	}
	if err := a.followReload(ctx, spec); err != nil {
		return err
	}
	if !spec.Enabled {
		if at, err := a.atWork(ctx, user); err != nil {
			return err
		} else if len(at) > 0 {
			tell(ctx, fmt.Sprintf("The programs of the site have %d seconds to finish what they are doing, and are ended then", int(programGrace.Seconds())))
		}
	}
	for _, program := range programs {
		if err := a.runProgram(ctx, spec, program, restart[program.Name.String()]); err != nil {
			return err
		}
	}
	return nil
}

// programsToReload returns the programs of a site that has a unit to reload it, which names them. For another one, a
// record that cannot be read is no reason not to disable it.
func (a *Agent) programsToReload(spec api.SiteSpec) ([]api.Program, error) {
	if !runsPHP(spec) {
		return nil, nil
	}
	programs, _, err := a.loadPrograms(spec.User.String())
	return programs, err
}

// followReload has "simple-panel site reload" restart those programs that a site has now, and that are to have the
// new files. The caller has changeLock.
func (a *Agent) followReload(ctx context.Context, spec api.SiteSpec) error {
	marker := reloadMarker(spec.User.String())
	if !runsPHP(spec) {
		return a.remove(markerPath(marker)) // then nothing can be reloaded
	}
	programs, err := a.programsToReload(spec)
	if err != nil {
		return err
	}
	_, unit := reloadFiles(spec, programs)
	due, err := a.mustWrite(ctx, &unit)
	if err != nil {
		return err
	}
	if wrong, err := a.check(unit); err != nil {
		return err
	} else if wrong != "" && !due {
		tell(ctx, "Somebody has changed "+unit.path+" by hand. So \"simple-panel site reload\" goes on to restart the programs that are named there")
	}
	return a.once(marker, due, func() error {
		if due {
			if err := a.writeFile(unit); err != nil {
				return err
			}
		}
		return a.systemctl(ctx, "daemon-reload")
	})
}

// writeProgram writes the files of a program. again reports whether it has to start again because of that.
// Then, and if it is new, its marker stays until runProgram.
func (a *Agent) writeProgram(ctx context.Context, spec api.SiteSpec, uid int, program api.Program) (again bool, err error) {
	user, name := spec.User.String(), program.Name.String()
	before, err := a.loadProgramRecord(user, name)
	if err != nil {
		return false, err
	}
	// Somebody has switched it on, and it is not to wait for a site that has forgotten its pause.
	if program.Enabled && (before == nil || !before.Enabled) {
		if err := a.endPause(spec.Domain, name, uid); err != nil {
			return false, err
		}
	}
	for _, path := range programWrites(spec.Domain, name) {
		if err := a.ensureSiteLog(path, uid); err != nil {
			return false, err
		}
	}
	kind, err := a.unfinished(programMarker(user, name))
	if err != nil {
		return false, err
	}
	record := programRecord{Program: program, PHP: spec.PHP.Version.String()}
	command, unit := programCommandFile(spec, uid, program), programUnitFile(spec, program)
	other, err := a.mustWrite(ctx, &command)
	if err != nil {
		return false, err
	}
	again = kind != "" || before != nil && (other || before.PHP != record.PHP && !program.Apart)
	if (again || before == nil) && kind == "" {
		if err := a.mark(programMarker(user, name), markApply); err != nil {
			return false, err
		}
	}
	if before == nil || *before != record {
		if err := a.writeJSON(programRecordPath(user, name), record); err != nil {
			return false, err
		}
	}
	if other {
		if err := a.writeFile(command); err != nil {
			return false, err
		}
	}
	due, err := a.mustWrite(ctx, &unit)
	if err == nil && due {
		err = a.writeFile(unit)
	}
	return again, err
}

// runProgram has systemd start or stop a program, as it is to be, and does not wait for that.
func (a *Agent) runProgram(ctx context.Context, spec api.SiteSpec, program api.Program, again bool) error {
	user, name := spec.User.String(), program.Name.String()
	unit := programUnit(user, name)
	state, err := a.unitState(ctx, unit)
	if err != nil {
		return err
	}
	wanted := spec.Enabled && program.Enabled
	if wanted != state.enabled {
		// Somebody can have deleted the file, which nobody repairs without being asked, see gently.
		if there, err := a.exists(programUnitPath(user, name)); err != nil || !there {
			return err
		}
		if err := a.systemctl(ctx, map[bool]string{true: "enable", false: "disable"}[wanted], unit); err != nil {
			return err
		}
	}
	// Also one that is switched off by itself: if it still ends because its site was disabled, it has its own time again.
	if spec.Enabled {
		if err := a.remove(hurryPath(unit)); err != nil {
			return err
		}
	}
	idle := state.active == "inactive" || state.active == "failed"
	switch {
	case !wanted && !idle:
		// A disabled site may be one that somebody has taken over. A program alone keeps its time.
		if !spec.Enabled {
			err = a.hurry(unit)
		}
		if err == nil {
			err = a.systemctlPrograms(ctx, "stop", unit)
		}
	case !wanted:
	case again:
		if err = a.forgetEnds(unit); err == nil {
			err = a.systemctlPrograms(ctx, "restart", unit)
		}
	case state.stopped():
		// Also if it is about to end because it was not wanted before: then it starts after that. This one
		// waits for MariaDB, if that is starting.
		err = a.systemctlWithin(ctx, checkLimit, "start", "--no-block", unit)
	}
	if err != nil {
		return err
	}
	return a.remove(markerPath(programMarker(user, name)))
}

// forgetEnds has the count of crashes begin anew.
func (a *Agent) forgetEnds(unit string) error { return a.remove(filepath.Join(programEndsDir, unit)) }

// hurry has programEnd leave a program that ends no more than half a minute, whatever its time is and
// however long it has been at it. That also holds if the agent is not there any more.
func (a *Agent) hurry(unit string) error {
	if err := a.ensureDir(programEndsDir, 0o700, 0, 0); err != nil {
		return err
	}
	return a.writeFile(file{path: hurryPath(unit), mode: 0o600})
}

func hurryPath(unit string) string { return filepath.Join(programEndsDir, unit+".soon") }

// untilPath is where programEnd keeps when it cuts a program off that is finishing its work.
func untilPath(unit string) string { return filepath.Join(programEndsDir, unit+".until") }

// readUntil returns when a program is cut off that is finishing its work, or zero if that is not known: right
// after it was asked to end, or if a script from before this file existed waits for it.
func (a *Agent) readUntil(unit, pid string) time.Time {
	data, err := os.ReadFile(a.at(untilPath(unit)))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("it is not known until when a program may finish its work", "unit", unit, "error", err)
		}
		return time.Time{}
	}
	of, text, _ := strings.Cut(strings.TrimSpace(string(data)), " ")
	at, err := strconv.ParseInt(text, 10, 64)
	if err != nil || of != pid { // it is being written, or was left by another run
		return time.Time{}
	}
	return time.Unix(at, 0).UTC()
}

// sitePrograms is the marker of a site whose programs were stopped for something that may not come, see
// quietPrograms. No domain has a colon.
func sitePrograms(user string) string { return "programs:" + user }

// retirePrograms begins to remove programs, and returns their units. Each is asked to end, and starts no
// more. What is left of it goes with removePrograms.
func (a *Agent) retirePrograms(ctx context.Context, user string, names []ident.ProgramName) (units []string, err error) {
	for _, name := range names {
		record, err := a.loadProgramRecord(user, name.String())
		if err != nil {
			return nil, err
		}
		if record != nil && !record.Gone {
			if err := a.writeJSON(programRecordPath(user, name.String()), programRecord{Program: api.Program{Name: name}, Gone: true}); err != nil {
				return nil, err
			}
		}
		if ok, err := a.exists(programUnitPath(user, name.String())); err != nil {
			return nil, err
		} else if ok {
			units = append(units, programUnit(user, name.String()))
		}
	}
	if len(units) == 0 {
		return nil, nil
	}
	// First of all it must not start with the server any more.
	if err := a.systemctl(ctx, append([]string{"disable"}, units...)...); err != nil {
		return nil, err
	}
	for _, unit := range units {
		if err := a.hurry(unit); err != nil {
			return nil, err
		}
	}
	return units, a.systemctlPrograms(ctx, "stop", units...)
}

// awaitPrograms waits until these units have ended, for at most programGrace. The site decides how long that
// takes, so the caller does not have changeLock.
func (a *Agent) awaitPrograms(ctx context.Context, units []string) error {
	if len(units) == 0 {
		return nil
	}
	for began := time.Now(); ; {
		shown, err := a.showUnits(ctx, "Id,ActiveState,Job", units)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(units, func(unit string) bool { return jobRuns(shown[unit]) }) || time.Since(began) >= programGrace {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(programPoll):
		}
	}
}

// killPrograms ends these units at once, whatever they are doing.
func (a *Agent) killPrograms(ctx context.Context, units ...string) error {
	if len(units) == 0 {
		return nil
	}
	err := a.systemctlPrograms(ctx, "stop", units...)
	if err == nil {
		// With programEnd, which waits for their end.
		err = a.systemctlWithin(ctx, checkLimit, append([]string{"kill", "--kill-whom=all", "--signal=KILL"}, units...)...)
	}
	if err != nil {
		slog.Debug("programs of a site are stopped without a signal of ours", "units", units, "error", err) // one that does not run cannot be killed
	}
	return a.systemctlWithin(ctx, restartLimit, append([]string{"stop", "--job-mode=ignore-dependencies"}, units...)...)
}

// programUnitsOf returns the units of the programs of a site that have a file.
func (a *Agent) programUnitsOf(user string) (units []string, err error) {
	paths, err := filepath.Glob(a.at(programUnitPath(user, "*")))
	for _, path := range paths {
		units = append(units, filepath.Base(path))
	}
	return units, err
}

// atWork returns the units of the programs of a site that run, or are about to.
func (a *Agent) atWork(ctx context.Context, user string) ([]string, error) {
	units, err := a.programUnitsOf(user)
	if err != nil || len(units) == 0 {
		return nil, err
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", units)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(units, func(unit string) bool { return !jobRuns(shown[unit]) }), nil
}

// quietPrograms has the programs of a site end before that is restored or deleted. They may still finish what
// takes less than programGrace. The caller has the lock of the site and not changeLock. If it does not come to
// what it was about to do, it calls wakePrograms. If it cannot do that any more, the marker tells the renewal.
func (a *Agent) quietPrograms(ctx context.Context, domain ident.Domain, p rpc.Progress) error {
	user := ident.DeriveSiteUser(domain).String()
	units, err := a.atWork(ctx, user)
	if err != nil || len(units) == 0 {
		return err
	}
	if err := a.mark(sitePrograms(user), markApply); err != nil {
		return err
	}
	p(fmt.Sprintf("Waiting for at most %d seconds until the programs of the site have finished what they are doing", int(programGrace.Seconds())))
	// Then programEnd says the right time to whoever asks, also if this has to wait for its turn after that.
	for _, unit := range units {
		if err := a.hurry(unit); err != nil {
			return err
		}
	}
	if err := a.systemctlPrograms(ctx, "stop", units...); err != nil {
		return err
	}
	return a.awaitPrograms(ctx, units)
}

// wakePrograms starts the programs of a site that should run and do not.
func (a *Agent) wakePrograms(ctx context.Context, domain ident.Domain) error {
	spec, _, err := a.createdSite(domain)
	if isReported(err) {
		return nil
	}
	if err != nil {
		return err
	}
	programs, _, err := a.loadPrograms(spec.User.String())
	if err != nil {
		return err
	}
	if !spec.Enabled {
		programs = nil
	}
	var units []string
	for _, program := range programs {
		if ok, err := a.exists(programUnitPath(spec.User.String(), program.Name.String())); err != nil {
			return err
		} else if ok && program.Enabled {
			units = append(units, programUnit(spec.User.String(), program.Name.String()))
		}
	}
	for _, unit := range units {
		if err := a.remove(hurryPath(unit)); err != nil {
			return err
		}
	}
	if len(units) > 0 {
		if err := a.systemctlWithin(ctx, checkLimit, append([]string{"start", "--no-block"}, units...)...); err != nil {
			return err
		}
	}
	return a.remove(markerPath(sitePrograms(spec.User.String())))
}

// removePrograms deletes programs with their logs, and kills those that still run. It is no error if
// there is nothing of them. The caller has changeLock.
func (a *Agent) removePrograms(ctx context.Context, domain ident.Domain, names []ident.ProgramName) error {
	if len(names) == 0 {
		return nil
	}
	user := ident.DeriveSiteUser(domain).String()
	units, err := a.retirePrograms(ctx, user, names)
	if err != nil {
		return err
	}
	if err := a.killPrograms(ctx, units...); err != nil {
		return err
	}
	var all []string
	for _, name := range names {
		unit := programUnit(user, name.String())
		all = append(all, unit)
		for _, path := range append(programWrites(domain, name.String()), programUnitPath(user, name.String()), programCommandPath(user, name.String()), markerPath(programMarker(user, name.String())),
			filepath.Join(programEndsDir, unit), filepath.Join(programEndsDir, unit+".asked"), hurryPath(unit), untilPath(unit)) {
			if err := a.remove(path); err != nil {
				return err
			}
		}
	}
	// Even if the files were gone: an interrupted attempt may not have got here.
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	// A failed unit stays listed although its file is gone. This fails for the others.
	if err := a.resetFailed(ctx, all...); err != nil {
		slog.Debug("nothing to reset", "units", all, "error", err)
	}
	for _, name := range names {
		if err := a.remove(programRecordPath(user, name.String())); err != nil {
			return err
		}
	}
	// It stays as long as there are others.
	if left, err := os.ReadDir(a.at(programRecords(user))); err == nil && len(left) == 0 {
		return a.remove(programRecords(user))
	}
	return nil
}

// removeSitePrograms deletes all programs of a site.
func (a *Agent) removeSitePrograms(ctx context.Context, domain ident.Domain) error {
	programs, gone, err := a.loadPrograms(ident.DeriveSiteUser(domain).String())
	if err != nil {
		return err
	}
	for _, program := range programs {
		gone = append(gone, program.Name)
	}
	if err := a.removePrograms(ctx, domain, gone); err != nil {
		return err
	}
	user := ident.DeriveSiteUser(domain).String()
	return errors.Join(a.remove(markerPath(reloadMarker(user))), a.remove(markerPath(sitePrograms(user))))
}

// restartSitePrograms has the programs of a site start again that run, once each has finished what it is
// doing, because the PHP of the site has changed. Those that have nothing to do with the code of the site go on.
func (a *Agent) restartSitePrograms(ctx context.Context, user string) error {
	programs, _, err := a.loadPrograms(user)
	var units []string
	for _, program := range programs {
		if !program.Apart {
			units = append(units, programUnit(user, program.Name.String()))
		}
	}
	if err != nil || len(units) == 0 {
		return err
	}
	return a.systemctlPrograms(ctx, "try-restart", units...)
}

// programDrift adds how the programs of a site differ from what they should be. That one is broken is
// the matter of the site.
func (a *Agent) programDrift(ctx context.Context, spec api.SiteSpec, uid int, add func(string, error) error) error {
	user := spec.User.String()
	programs, gone, err := a.loadPrograms(user)
	if err != nil {
		return err
	}
	for _, name := range gone {
		add(fmt.Sprintf("the deletion of the program %s was interrupted", name), nil)
	}
	for _, f := range programFilesOf(spec, programs) {
		if runsPHP(spec) && f.path == slicePath(user) {
			continue // checked with the other files of PHP
		}
		if err := add(a.checkWritten(f)); err != nil {
			return err
		}
	}
	if kind, err := a.unfinished(reloadMarker(user)); err != nil {
		return err
	} else if kind != "" {
		add("the change of which programs \"simple-panel site reload\" restarts was interrupted", nil)
	}
	for _, program := range programs {
		name := program.Name.String()
		if err := add(a.check(programCommandFile(spec, uid, program))); err != nil {
			return err
		}
		if kind, err := a.unfinished(programMarker(user, name)); err != nil {
			return err
		} else if kind != "" {
			add(fmt.Sprintf("the last change of the program %s was interrupted", name), nil)
		}
		state, err := a.unitState(ctx, programUnit(user, name))
		if err != nil {
			return err
		}
		wanted := spec.Enabled && program.Enabled
		switch {
		case wanted && (!state.enabled || state.active == "inactive" || state.active == "failed"):
			add(programUnit(user, name)+" is not running", nil)
		case !wanted && (state.enabled || state.running()):
			add(programUnit(user, name)+" should not run", nil)
		}
	}
	return nil
}

func validatePrograms(req api.ProgramsApply) error {
	if req.User != ident.DeriveSiteUser(req.Site) {
		return rpc.Invalid(fmt.Sprintf("the user of %s must be %s", req.Site, ident.DeriveSiteUser(req.Site)))
	}
	if req.Remove == nil {
		return rpc.Invalid("it is missing which programs are to go")
	}
	if len(req.Programs) > api.MaxPrograms {
		return rpc.Invalid(tooManyPrograms)
	}
	seen := map[ident.ProgramName]bool{}
	for _, name := range req.Remove {
		seen[name] = true
	}
	for _, program := range req.Programs {
		if seen[program.Name] {
			return rpc.Invalid(fmt.Sprintf("the program %s is given twice, or is to go and to stay", program.Name))
		}
		seen[program.Name] = true
		if err := ident.CheckCronCommand(program.Command); err != nil {
			return rpc.Invalid(err.Error())
		}
		if program.StopMinutes < 1 || program.StopMinutes > api.MaxStopMinutes {
			return rpc.Invalid(fmt.Sprintf("the time that the program %s has to finish its work must be from 1 to %d minutes", program.Name, api.MaxStopMinutes))
		}
	}
	for _, name := range req.New {
		if !slices.ContainsFunc(req.Programs, func(program api.Program) bool { return program.Name == name }) {
			return rpc.Invalid(fmt.Sprintf("the program %s is new, but not among the programs", name))
		}
	}
	return nil
}

var tooManyPrograms = fmt.Sprintf("a site can have at most %d programs", api.MaxPrograms)

// applyPrograms implements api.OpProgramsApply. It takes changeLock itself, and not while it waits for the
// programs that go.
func (a *Agent) applyPrograms(ctx context.Context, req api.ProgramsApply, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := validatePrograms(req); err != nil {
		return none, err
	}
	leaving, err := exclusively(a, a.setPrograms)(ctx, req, p)
	if err != nil || leaving == nil {
		return none, err
	}
	const again = "the programs that are to go run no more, but are not deleted yet. Apply the programs again"
	if err := a.awaitPrograms(ctx, leaving); err != nil {
		return none, rpc.Failed(again, err)
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		return none, rpc.Failed(again, err)
	}
	defer release()
	defer a.begin(req.Site)()
	// Whatever has happened meanwhile, this only takes away what still has to go.
	spec, _, err := a.changingSite(ctx, req.Site)
	if err != nil {
		return none, err
	}
	_, gone, err := a.loadPrograms(spec.User.String())
	if err == nil {
		err = a.removePrograms(ctx, req.Site, gone)
	}
	if err != nil {
		return none, rpc.Failed(again, err)
	}
	return none, nil
}

// setPrograms does what a request asks for, but that programs that go are only asked to end. leaving is
// not nil if there are any, and has their units. The caller has changeLock.
func (a *Agent) setPrograms(ctx context.Context, req api.ProgramsApply, p rpc.Progress) (leaving []string, err error) {
	defer a.begin(req.Site)()
	spec, uid, err := a.changingSite(ctx, req.Site)
	if err != nil {
		return nil, err
	}
	if spec.PHP == nil && len(req.Programs) > 0 {
		return nil, rpc.Conflict("only a site with PHP can have programs")
	}
	user := spec.User.String()
	present, gone, err := a.loadPrograms(user)
	if err != nil {
		return nil, err
	}
	for _, program := range present {
		if slices.Contains(req.New, program.Name) {
			return nil, rpc.Conflict(fmt.Sprintf("the server has the program %s of %s already, which the panel did not know. Nothing was changed. The tab Programs shows how it is there", program.Name, req.Site))
		}
	}
	p("Setting up the programs of " + req.Site.String())
	others := slices.DeleteFunc(slices.Clone(present), func(program api.Program) bool {
		return slices.Contains(req.Remove, program.Name) || slices.ContainsFunc(req.Programs, func(known api.Program) bool { return known.Name == program.Name })
	})
	if len(others)+len(req.Programs) > api.MaxPrograms && len(req.Programs) > 0 {
		return nil, rpc.Conflict(fmt.Sprintf("%s, and the server has %s besides. The tab Programs of the site shows them, also those that are only on the server, and there you can delete them", tooManyPrograms, counted(len(others), "program")))
	}
	for _, program := range others {
		p(fmt.Sprintf("The program %s stays as it is", program.Name))
	}
	if len(req.Programs) > 0 {
		// The site may be from an earlier version.
		err = a.ensureSitePHP(spec, uid)
		if err == nil {
			err = a.joinSlice(ctx, spec, uid, p)
		}
	}
	// What is left of an earlier program must not get into a new one with its name.
	var before []ident.ProgramName
	going := slices.Clone(req.Remove)
	for _, name := range gone {
		if slices.ContainsFunc(req.Programs, func(program api.Program) bool { return program.Name == name }) {
			before = append(before, name)
		} else {
			going = append(going, name)
		}
	}
	if err == nil {
		err = a.removePrograms(ctx, req.Site, before)
	}
	if err == nil {
		err = a.syncPrograms(ctx, overwriting(ctx, p), spec, uid, req.Programs) // somebody has just chosen them
	}
	if err == nil {
		if leaving, err = a.retirePrograms(ctx, user, going); err == nil && len(going) > 0 {
			err = a.followReload(ctx, spec)
		}
		if err == nil && len(leaving) > 0 {
			p(fmt.Sprintf("Waiting for at most %d seconds until what goes has finished what it is doing", int(programGrace.Seconds())))
		}
	}
	if err != nil && !isReported(err) {
		return nil, rpc.Failed("cannot set up the programs, apply them again", err)
	}
	if err == nil && leaving == nil && len(going) > 0 {
		leaving = []string{} // there can be files without a unit
	}
	return leaving, err
}

// recreatePrograms brings back the programs of a site that was created anew. The caller has changeLock.
func (a *Agent) recreatePrograms(ctx context.Context, record *siteRecord, p rpc.Progress) error {
	if len(record.Programs) == 0 {
		return nil
	}
	_, err := a.setPrograms(ctx, api.ProgramsApply{Site: record.Spec.Domain, User: record.Spec.User, Programs: record.Programs, Remove: []ident.ProgramName{}}, p)
	return err
}

// restartProgram implements api.OpProgramRestart. The caller has changeLock.
func (a *Agent) restartProgram(ctx context.Context, ref api.ProgramRef, p rpc.Progress) (struct{}, error) {
	var none struct{}
	spec, uid, err := a.changingSite(ctx, ref.Site)
	if err != nil {
		return none, err
	}
	program, err := a.programOf(spec, ref.Name)
	if err != nil {
		return none, err
	}
	switch {
	case !spec.Enabled:
		return none, rpc.Conflict("the site is disabled, so its programs do not run")
	case !program.Enabled:
		return none, rpc.Conflict("the program is switched off")
	}
	unit := programUnit(spec.User.String(), ref.Name.String())
	if ok, err := a.exists(programUnitPath(spec.User.String(), ref.Name.String())); err != nil {
		return none, err
	} else if !ok {
		return none, rpc.Conflict("the program is not set up on the server; save it again")
	}
	if err := a.oncePer(unit+" was restarted", maxProgramRestarts, ". The site itself can do it at any time with the command \"simple-panel program restart\""); err != nil {
		return none, err
	}
	state, err := a.unitState(ctx, unit)
	pause := pauseOf{}
	if err == nil && state.running() {
		pause = a.readPauses(ctx, spec.Domain, uid, []api.Program{program})[program.Name]
	}
	if err == nil {
		// Whatever the site has forgotten or left there: whoever does this wants the program to run.
		err = a.endPause(spec.Domain, program.Name.String(), uid)
	}
	if err == nil {
		err = a.forgetEnds(unit)
	}
	if err == nil {
		err = a.systemctlPrograms(ctx, "restart", unit)
	}
	if err != nil {
		return none, rpc.Failed("systemd does not restart the program: "+complaintOr(err), err)
	}
	if state.active == "deactivating" {
		p("The program is finishing its work already, and starts again after that") // its time can be another one by now
	} else if pause.state == api.ProgramPaused {
		p("The program was paused. That has ended, and it was started")
	} else if pause.state == api.ProgramPausing {
		p(fmt.Sprintf("The program was about to be paused. That is over, and it starts again once it has finished what it is doing, after at most %s", counted(program.StopMinutes, "minute")))
	} else if state.running() {
		p(fmt.Sprintf("The program starts again once it has finished what it is doing, after at most %s", counted(program.StopMinutes, "minute")))
	} else {
		p("The program was started")
	}
	return none, nil
}

// programOf returns a program of a site as it was applied last.
func (a *Agent) programOf(spec api.SiteSpec, name ident.ProgramName) (api.Program, error) {
	record, err := a.loadProgramRecord(spec.User.String(), name.String())
	if err == nil && (record == nil || record.Gone) {
		err = rpc.Conflict("the program is not on the server")
	}
	if err != nil {
		return api.Program{}, err
	}
	return record.Program, nil
}

// programEnds is what programEnd has kept about a unit.
type programEnds struct {
	crashes, quick int
	last           *api.ProgramEnd
}

func (a *Agent) readEnds(unit string) (ends programEnds) {
	data, err := os.ReadFile(a.at(filepath.Join(programEndsDir, unit)))
	if errors.Is(err, fs.ErrNotExist) {
		return ends // it has not ended yet
	}
	numbers := map[string]int{}
	for line := range strings.Lines(string(data)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		n, parseErr := strconv.Atoi(value)
		err = cmp.Or(err, parseErr)
		numbers[name] = n
	}
	if err != nil || len(numbers) == 0 {
		slog.Warn("it is not known how a program has ended", "unit", unit, "error", err)
		return ends
	}
	ends.crashes, ends.quick = numbers["crashes"], numbers["quick"]
	ends.last = &api.ProgramEnd{At: time.Unix(int64(numbers["at"]), 0).UTC()}
	switch status := numbers["status"]; {
	case numbers["how"] != 1: // CLD_EXITED
		ends.last.Signal = status
	case status > 128 && status <= 128+64:
		// The shell that waits for the command says it this way.
		ends.last.Signal = status - 128
	default:
		ends.last.ExitCode = status
	}
	return ends
}

// programProperties are what programState needs of a unit.
const programProperties = "Id,LoadState,ActiveState,SubState,UnitFileState,Result,Job,MainPID,MemoryCurrent,ActiveEnterTimestamp,StateChangeTimestamp"

// programState says how a program is. now is the time of the server.
func programState(shown map[string]string, ends programEnds, now time.Time) (state string, since time.Time) {
	_, since = serviceState(shown)
	broken := ends.quick >= programFailures
	switch active := shown["ActiveState"]; {
	case active == "active" || active == "reloading":
		if broken && now.Sub(since) < programHealthy {
			return api.ProgramBroken, since
		}
		return api.ProgramRuns, since
	case active == "deactivating" && shown["MainPID"] != "" && shown["MainPID"] != "0":
		// If it had ended by itself, it would be gone.
		return api.ProgramFinishing, since
	case active == "activating" || active == "deactivating" || shown["Job"] != "" && shown["Job"] != "0":
		// Then programEnd could not be started either.
		if broken || shown["Result"] == "resources" {
			return api.ProgramBroken, since
		}
		return api.ProgramWaits, since
	}
	return api.ProgramOff, since
}

// stoppedForRestore reports whether a restore has stopped the programs of a site and has not started them again.
// First it only asks them to end, while the site still is as it was: then the marker of quietPrograms is there.
func (a *Agent) stoppedForRestore(spec api.SiteSpec) (bool, error) {
	j, err := a.loadJournal(spec.Domain)
	if err != nil || j == nil || j.Phase == phaseDone {
		return false, err
	}
	kind, err := a.unfinished(sitePrograms(spec.User.String()))
	return j.unsettled() || kind != "", err
}

// pauseOf is what there is about the pause of a program. Without one, state is "".
type pauseOf struct {
	unknown bool      // it is not known whether there is one
	state   string    // ProgramPaused or ProgramPausing
	since   time.Time // when the site has asked for it, or zero
}

// readPauses reads what a site says about the pauses of these programs. It can write what it likes there, which
// only changes what is shown about its own programs.
func (a *Agent) readPauses(ctx context.Context, domain ident.Domain, uid int, programs []api.Program) map[ident.ProgramName]pauseOf {
	pauses := map[ident.ProgramName]pauseOf{}
	var names []string
	for _, program := range programs {
		names = append(names, filepath.Base(programPause(domain, program.Name.String())), filepath.Base(programSays(domain, program.Name.String())))
	}
	ctx, cancel := context.WithTimeout(ctx, pauseLimit)
	defer cancel()
	logs, err := sysrun.NewSiteFS(a.run, siteLogs(domain), sysrun.Cred{UID: uint32(uid), GID: uint32(uid)})
	var texts [][]byte
	// A state can be about to be written. If it makes no sense after a moment either, the script is one from before
	// there were pauses, which writes none and heeds none, or the site has put something there itself.
	for try := 0; err == nil && try < 4 && (try == 0 || oddState(texts)); try++ {
		if try > 0 {
			time.Sleep(programPoll / 4)
		}
		texts, err = logs.ReadTails(ctx, ".", names, 64)
	}
	if err != nil {
		slog.Debug("it is not known whether programs of a site are paused", "site", domain.String(), "error", err)
		for _, program := range programs {
			pauses[program.Name] = pauseOf{unknown: true}
		}
		return pauses
	}
	for i, program := range programs {
		asked, says := texts[2*i], strings.TrimSpace(string(texts[2*i+1]))
		// Between the two, for up to two seconds, the program does not know of it yet.
		state := map[string]string{"paused": api.ProgramPaused, "ends": api.ProgramPausing}[says]
		if len(asked) == 0 || state == "" {
			pauses[program.Name] = pauseOf{unknown: oddState(texts[2*i : 2*i+2])}
			continue
		}
		pause := pauseOf{state: state}
		if at, err := strconv.ParseInt(strings.SplitN(strings.TrimSpace(string(asked)), " ", 2)[0], 10, 64); err == nil && at > 0 && at <= a.now().Unix() {
			pause.since = time.Unix(at, 0).UTC()
		}
		pauses[program.Name] = pause
	}
	return pauses
}

// oddState reports whether a program is to be paused, by what readPauses has read, and the script says nothing that it
// can say.
func oddState(texts [][]byte) bool {
	for i := 0; i < len(texts); i += 2 {
		if len(texts[i]) > 0 && !slices.Contains([]string{"begins", "runs", "ends", "paused"}, strings.TrimSpace(string(texts[i+1]))) {
			return true
		}
	}
	return false
}

// endPause has a program not be paused any more, as "simple-panel program start" does. It empties the file and never
// makes a new one: a command that begins a pause at this moment would write into the one from before, and say that
// the program stands still. The directory belongs to root, so nothing else can be in its place. It does not wait for
// the lock of those commands, which the site could keep.
func (a *Agent) endPause(domain ident.Domain, name string, uid int) error {
	path := programPause(domain, name)
	if err := os.Truncate(a.at(path), 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return a.ensureSiteLog(path, uid)
}

// describePrograms returns how programs of a site are. uid is that of the site.
func (a *Agent) describePrograms(ctx context.Context, spec api.SiteSpec, uid int, programs []api.Program) ([]api.ProgramStatus, error) {
	user := spec.User.String()
	list := make([]api.ProgramStatus, 0, len(programs))
	if len(programs) == 0 {
		return list, nil
	}
	var units []string
	for _, program := range programs {
		units = append(units, programUnit(user, program.Name.String()))
	}
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: append([]string{"show", "--timestamp=unix", "--property=" + programProperties, "--"}, units...)})
	if err != nil {
		return nil, rpc.Failed("systemd does not tell how the programs are", withStderr(err))
	}
	shown := parseUnits(res.Stdout)
	restoring, err := a.stoppedForRestore(spec)
	if err != nil {
		return nil, err
	}
	pauses := map[ident.ProgramName]pauseOf{}
	if slices.ContainsFunc(units, func(unit string) bool { return shown[unit]["ActiveState"] == "active" }) {
		pauses = a.readPauses(ctx, spec.Domain, uid, programs)
	}
	for i, program := range programs {
		status := api.ProgramStatus{Program: program, Restoring: restoring}
		ends := a.readEnds(units[i])
		status.State, status.Since = programState(shown[units[i]], ends, a.now())
		status.Crashes, status.LastEnd = ends.crashes, ends.last
		if status.State == api.ProgramFinishing {
			status.Until = a.readUntil(units[i], shown[units[i]]["MainPID"])
		}
		kind, err := a.unfinished(programMarker(user, program.Name.String()))
		if err != nil {
			return nil, err
		}
		// The record has the new settings before the unit follows them.
		status.Unfinished = kind != "" || !(spec.Enabled && program.Enabled) && (shown[units[i]]["UnitFileState"] == "enabled" || status.State == api.ProgramRuns)
		// systemd only sees the script that waits. One that is asked to end is not waiting any more.
		if pause := pauses[program.Name]; shown[units[i]]["ActiveState"] == "active" {
			if status.PauseUnknown = pause.unknown; pause.state != "" {
				status.State, status.Since = pause.state, pause.since
			}
		}
		if bytes, err := strconv.ParseInt(shown[units[i]]["MemoryCurrent"], 10, 64); err == nil && bytes > 0 { // "[not set]" if it does not run
			status.MemoryBytes = bytes
		}
		list = append(list, status)
	}
	return list, nil
}

// programsStatus implements api.OpProgramsStatus.
func (a *Agent) programsStatus(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.ProgramsStatus, error) {
	status := api.ProgramsStatus{Programs: []api.ProgramStatus{}}
	spec, uid, err := a.createdSite(ref.Domain)
	if isReported(err) {
		return status, nil // the site is not on the server yet
	}
	if err != nil {
		return status, err
	}
	programs, _, err := a.loadPrograms(spec.User.String())
	if err != nil {
		return status, err
	}
	list, err := a.describePrograms(ctx, spec, uid, programs)
	if err == nil {
		status.Programs = list
	}
	return status, err
}

// programOutput implements api.OpProgramOutput. The site owns the log, so its rights are enough to read it.
func (a *Agent) programOutput(ctx context.Context, ref api.ProgramRef, _ rpc.Progress) (api.ProgramOutput, error) {
	out := api.ProgramOutput{}
	spec, uid, err := a.createdSite(ref.Site)
	if err != nil {
		return out, err
	}
	program, err := a.programOf(spec, ref.Name)
	if err != nil {
		return out, err
	}
	list, err := a.describePrograms(ctx, spec, uid, []api.Program{program})
	if err != nil {
		return out, err
	}
	out.ProgramStatus = list[0]
	logs, err := sysrun.NewSiteFS(a.run, siteLogs(spec.Domain), sysrun.Cred{UID: uint32(uid), GID: uint32(uid)})
	if err != nil {
		return out, err
	}
	name := filepath.Base(programLog(spec.Domain, ref.Name.String()))
	names := []string{name + ".1", name}
	parts, err := logs.ReadTails(ctx, ".", names, api.ProgramOutputLimit)
	if err != nil {
		slog.Debug("the log of a program cannot be read", "site", spec.Domain.String(), "program", ref.Name.String(), "error", err)
		return out, nil // the site can bring that about
	}
	out.Output = bytes.Join(parts, nil)
	out.Output = out.Output[max(0, len(out.Output)-api.ProgramOutputLimit):]
	out.AllRead = true
	for i, part := range parts {
		// Usually there is no earlier file, and nobody asks for it if there is something newer.
		if part == nil && (i == len(parts)-1 || len(out.Output) == 0) {
			_, err := logs.ReadTail(ctx, names[i], 0)
			out.AllRead = out.AllRead && errors.Is(err, fs.ErrNotExist)
		}
	}
	return out, nil
}
