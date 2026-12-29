package agent

// The jobs of a site are recorded in api.CronDir. For each of them there is a
// oneshot service, which runs "simple-panel cron-run" as the user of the site in
// the same sandbox and slice as its PHP, and a line in /etc/cron.d, which only
// starts that service. So a command is never in the reach of cron, and systemd keeps a job
// from running twice at the same time.
//
// A job that may overlap has a template unit instead, whose instances 1 to api.MaxCronOverlap are its
// runs. cron starts cron-start.sh for it, which takes the first instance that is free. Starting
// that takes longer than starting a unit, and could end after the agent has stopped the job. So the
// agent first changes the table and then waits for the starts that have begun, see awaitStarts.

import (
	"bytes"
	"cmp"
	"context"
	_ "embed" // for the script of the units
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	cronService = "cron.service"

	// cronScript is what the unit of every job starts. It needs the panel only to
	// record the result.
	cronScript = api.CronDir + "/run"

	// cronStarter is what cron starts for a job that may overlap.
	cronStarter = api.CronDir + "/start"
)

// cronStartLimit is how long a start that cron has begun may take. Replaced by tests.
var cronStartLimit = 30 * time.Second

// cronCleanUpLimit is how long the results of removed jobs are deleted for, all
// together, because a site can hold that up. Replaced by tests.
var cronCleanUpLimit = 10 * time.Second

//go:embed templates/cron-run.sh
var cronRunScript []byte

//go:embed templates/cron-start.sh
var cronStartScript []byte

func cronTablePath(user string) string      { return filepath.Join(crontabDir, "sp-"+user) }
func cronRecords(user string) string        { return filepath.Join(api.CronDir, user) }
func siteBin(user string) string            { return filepath.Join(api.SiteBinDir, user) }
func cronUnit(user string, id int64) string { return cronName(user, id) + ".service" }

// cronName is what the units of a job begin with. cronStarter gets it.
func cronName(user string, id int64) string {
	return "sp-cron-" + user + "-" + strconv.FormatInt(id, 10)
}

// cronSlot is the unit of one run of a job that may overlap.
func cronSlot(user string, id int64, slot int) string {
	return cronName(user, id) + "@" + strconv.Itoa(slot) + ".service"
}

// skippedPath is the file in which cronStarter records a start that found no free slot. It is
// also its lock. Only root can open it.
func skippedPath(user string, id int64) string {
	return filepath.Join(cronRecords(user), strconv.FormatInt(id, 10)+skippedSuffix)
}

const skippedSuffix = ".skipped"

// jobUnit is a unit file of a job. A job has one, and two if the change from one kind to the other
// was cut off.
type jobUnit struct {
	id       int64
	overlaps bool
}

func (u jobUnit) path(user string) string {
	if u.overlaps {
		return filepath.Join(unitDir, cronName(user, u.id)+"@.service")
	}
	return filepath.Join(unitDir, cronUnit(user, u.id))
}

// runs is what systemctl takes for all runs of the job. For one that may overlap it is a pattern,
// which stands for those that systemd knows, and it is no error if there is none.
func (u jobUnit) runs(user string) string {
	if u.overlaps {
		return cronName(user, u.id) + "@*.service"
	}
	return cronUnit(user, u.id)
}

// inTable is the word that only the line has that starts the job.
func (u jobUnit) inTable(user string) string {
	if u.overlaps {
		return cronName(user, u.id)
	}
	return cronUnit(user, u.id)
}

// results are the files in which the runs of the job leave their results, below the directory of
// the site.
func (u jobUnit) results() (paths []string) {
	first, last := 0, 0
	if u.overlaps {
		first, last = 1, api.MaxCronOverlap
	}
	for slot := first; slot <= last; slot++ {
		paths = append(paths, api.CronRunFile(u.id, slot), api.CronLogFile(u.id, slot))
	}
	return paths
}

// jobUnits returns the unit files of the jobs of a user.
func (a *Agent) jobUnits(user string) ([]jobUnit, error) {
	var units []jobUnit
	for _, kind := range []struct {
		suffix   string
		overlaps bool
	}{{".service", false}, {"@.service", true}} {
		ids, err := a.cronIDs(unitDir, "sp-cron-"+user+"-", kind.suffix)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			units = append(units, jobUnit{id, kind.overlaps})
		}
	}
	return units, nil
}

// phpProgram is the command line PHP of a version.
func phpProgram(version ident.PHPVersion) string { return "/usr/bin/php" + version.String() }

type cronData struct {
	Domain                    ident.Domain
	User, Slice, Home, LogDir string
	Script, Start             string
	ID                        int64
	Overlap                   bool
	Slots                     int
}

// cronFiles returns what the jobs of a site consist of. The table of cron has no
// data if no job starts by itself.
func cronFiles(spec api.SiteSpec, gid int, jobs []api.CronJob) (files []file, table file, err error) {
	user := spec.User.String()
	table = file{path: cronTablePath(user), mode: 0o644}
	if len(jobs) == 0 {
		return nil, table, nil
	}
	data := cronData{Domain: spec.Domain, User: user, Slice: sliceName(user), Home: siteHome(spec.Domain), LogDir: siteLogs(spec.Domain),
		Script: cronScript, Start: cronStarter, Slots: api.MaxCronOverlap}
	files = []file{{path: cronScript, data: cronRunScript, mode: 0o755}, sliceFile(spec.Domain, user)}
	if slices.ContainsFunc(jobs, func(job api.CronJob) bool { return job.Overlap }) {
		files = append(files, file{path: cronStarter, data: cronStartScript, mode: 0o700})
	}
	var lines bytes.Buffer
	for _, job := range jobs {
		unit := jobUnit{job.ID, job.Overlap}
		record, err := json.Marshal(job)
		if err != nil {
			return nil, table, err
		}
		data.ID, data.Overlap = job.ID, job.Overlap
		files = append(files,
			file{path: filepath.Join(cronRecords(user), api.CronJobFile(job.ID)), data: append(record, '\n'), mode: 0o640, gid: gid},
			file{path: filepath.Join(cronRecords(user), api.CronCommandFile(job.ID)), data: []byte(job.Command + "\n"), mode: 0o640, gid: gid},
			file{path: unit.path(user), data: render("cron.service", data), mode: 0o644})
		if spec.Enabled && job.Enabled {
			start := systemctl + " start --no-block"
			if job.Overlap {
				start = cronStarter
			}
			fmt.Fprintf(&lines, "%s root %s %s\n", job.Schedule, start, unit.inTable(user))
		}
	}
	if lines.Len() > 0 {
		table.data = append([]byte("# Managed by simple-panel; changes are overwritten.\n"), lines.Bytes()...)
	}
	return files, table, nil
}

// cronIDs returns the numbers in the names of the files of jobs in dir.
func (a *Agent) cronIDs(dir, prefix, suffix string) ([]int64, error) {
	entries, err := os.ReadDir(a.at(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), prefix)
		if ok {
			name, ok = strings.CutSuffix(name, suffix)
		}
		if id, err := strconv.ParseInt(name, 10, 64); ok && err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// cronRecord is what the agent knows about a job. Before anything of a job is deleted, Gone
// takes its place, and that goes last. So a deletion that was cut off is finished by the next
// change of the jobs or of the site, and none of them takes the job for one that the site has.
type cronRecord struct {
	api.CronJob
	Gone bool `json:",omitempty"`
}

// knownCronIDs returns the numbers of all jobs of which there is a record or a command,
// those that are being deleted included.
func (a *Agent) knownCronIDs(user string) ([]int64, error) {
	recorded, err := a.cronIDs(cronRecords(user), "", ".json")
	if err != nil {
		return nil, err
	}
	commands, err := a.cronIDs(cronRecords(user), "", ".command")
	return slices.Compact(slices.Sorted(slices.Values(append(recorded, commands...)))), err
}

// recordedUnit returns the unit that a job has by its record, also while it is being deleted. Without
// a record it is one that does not overlap.
func (a *Agent) recordedUnit(user string, id int64) (jobUnit, error) {
	data, err := os.ReadFile(a.at(filepath.Join(cronRecords(user), api.CronJobFile(id))))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return jobUnit{id: id}, err
	}
	var kind struct{ Overlap bool }
	if err := json.Unmarshal(data, &kind); err != nil {
		slog.Warn("the record of a cron job makes no sense", "user", user, "job", id, "error", err)
	}
	return jobUnit{id, kind.Overlap}, nil
}

// loadCronJobs returns the recorded jobs of a user, sorted by ID.
func (a *Agent) loadCronJobs(user string) ([]api.CronJob, error) {
	ids, err := a.cronIDs(cronRecords(user), "", ".json")
	if err != nil {
		return nil, err
	}
	var jobs []api.CronJob
	for _, id := range ids {
		path := filepath.Join(cronRecords(user), api.CronJobFile(id))
		data, err := os.ReadFile(a.at(path))
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since
		}
		if err != nil {
			return nil, err
		}
		var job cronRecord
		if err := json.Unmarshal(data, &job); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if !job.Gone {
			jobs = append(jobs, job.CronJob)
		}
	}
	return jobs, nil
}

// ensureSitePHP keeps the directory whose php is that of the site, and removes it
// for a site without PHP.
func (a *Agent) ensureSitePHP(spec api.SiteSpec, uid int) error {
	user := spec.User.String()
	if spec.PHP == nil {
		return a.removeSiteBin(user)
	}
	if err := a.ensureSiteBin(user, uid); err != nil {
		return err
	}
	return a.ensureLink(filepath.Join(siteBin(user), "php"), phpProgram(spec.PHP.Version))
}

// ensureSiteBin creates the directory for the commands of a site with PHP.
func (a *Agent) ensureSiteBin(user string, uid int) error {
	if err := a.ensureDir(api.SiteBinDir, 0o711, 0, 0); err != nil {
		return err
	}
	return a.ensureDir(siteBin(user), 0o750, 0, uid)
}

func (a *Agent) removeSiteBin(user string) error {
	for _, path := range []string{formerCommandPath(user), mailProgram(user), mailINI(user)} { // with their records
		if err := a.remove(path); err != nil {
			return err
		}
	}
	return os.RemoveAll(a.at(siteBin(user)))
}

// ensureLink makes path a link to target. Renaming replaces an earlier one in one
// step, while somebody may be looking.
func (a *Agent) ensureLink(path, target string) error {
	if now, err := os.Readlink(a.at(path)); err == nil && now == target {
		return nil
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := a.remove(tmp); err != nil {
		return err
	}
	if err := os.Symlink(target, a.at(tmp)); err != nil {
		return err
	}
	return os.Rename(a.at(tmp), a.at(path))
}

// followCron brings the php and the jobs of a site in line with its spec, after
// that was applied.
func (a *Agent) followCron(ctx context.Context, spec api.SiteSpec, uid int) error {
	if err := a.ensureSitePHP(spec, uid); err != nil {
		return err
	}
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return err
	}
	if err := a.syncCron(ctx, ctx, spec, uid, jobs); err != nil {
		return err
	}
	// Whatever it finds is not from this site being applied, and must not keep it from that.
	if err := a.tellCronAll(); err != nil {
		slog.Warn("cron may not know every change of the jobs of the sites", "error", err)
	}
	return nil
}

// syncCron makes the files and units of the jobs of a site those of jobs, which
// are all of them. It can be repeated after an interruption at any point. A job
// that goes is stopped, and so is one that may overlap from now on or no longer, because its unit
// goes, and every job of a disabled site. own is the context for the units
// and the table, which are the jobs themselves, and ctx that for what others use as well.
func (a *Agent) syncCron(ctx, own context.Context, spec api.SiteSpec, uid int, jobs []api.CronJob) error {
	user := spec.User.String()
	installed, err := a.jobUnits(user)
	if err != nil {
		return err
	}
	known, err := a.knownCronIDs(user)
	if err != nil {
		return err
	}
	if len(jobs) == 0 && len(installed) == 0 && len(known) == 0 {
		present := false
		for _, path := range []string{cronTablePath(user), cronRecords(user)} {
			ok, err := a.exists(path)
			if err != nil {
				return err
			}
			present = present || ok
		}
		if !present {
			return nil
		}
	}
	files, table, err := cronFiles(spec, uid, jobs)
	if err != nil {
		return err
	}
	// First of all, nothing must start any more that is about to go.
	if table.data == nil {
		if err := a.remove(table.path); err != nil {
			return err
		}
	}

	leaving, err := a.leavingJobs(user, spec.Enabled, installed, known, jobs)
	if err != nil {
		return err
	}
	if err := a.retireJobs(ctx, spec, uid, leaving); err != nil {
		return err
	}
	if len(jobs) > 0 {
		if err := a.ensureDir(api.CronDir, 0o711, 0, 0); err != nil {
			return err
		}
		if err := a.ensureDir(cronRecords(user), 0o750, 0, uid); err != nil {
			return err
		}
		for _, f := range files {
			// Records and commands always: they say what is to be done.
			if fromTemplate(f.path) {
				dealing := own
				if f.path == cronScript || f.path == cronStarter || f.path == slicePath(user) {
					dealing = ctx // others use them as well
				}
				if due, err := a.mustWrite(dealing, &f); err != nil {
					return err
				} else if !due {
					continue
				}
			}
			if err := a.writeFile(f); err != nil {
				return err
			}
		}
	}
	// Always, because an interrupted attempt may not have got here.
	if err := a.reloadSlice(ctx, sliceName(user)); err != nil {
		return err
	}
	if len(leaving.gone) > 0 {
		// A failed unit stays listed although its file is gone. This fails for
		// the others.
		var units []string
		for _, job := range leaving.gone {
			units = append(units, job.runs(user))
		}
		if err := a.resetFailed(ctx, units...); err != nil {
			slog.Debug("nothing to reset", "units", units, "error", err)
		}
	}
	// Last: by the records an attempt that was cut off is known.
	if len(jobs) == 0 {
		// The slice stays: PHP may be in it.
		return os.RemoveAll(a.at(cronRecords(user)))
	}
	for _, job := range leaving.gone {
		if err := a.remove(filepath.Join(cronRecords(user), api.CronJobFile(job.id))); err != nil {
			return err
		}
	}
	if table.data == nil {
		return nil
	}
	// A new table makes cron read all of them again, so only when it differs.
	if due, err := a.mustWrite(own, &table); err != nil || !due {
		return err
	}
	return a.writeFile(table)
}

// leavingJobs is what has to go before the jobs of a site can be as they should.
type leavingJobs struct {
	gone     []jobUnit      // jobs that go, by ID
	recorded map[int64]bool // which of them have a record or a command
	changed  []jobUnit      // units of jobs that are of the other kind now, or second ones of jobs that go
	stop     []jobUnit
	skipped  map[int64]bool // the jobs that keep the record of a skipped start
}

func (a *Agent) leavingJobs(user string, enabled bool, installed []jobUnit, known []int64, jobs []api.CronJob) (leavingJobs, error) {
	l := leavingJobs{recorded: map[int64]bool{}, skipped: map[int64]bool{}}
	kept := map[int64]jobUnit{}
	for _, job := range jobs {
		kept[job.ID] = jobUnit{job.ID, job.Overlap}
		l.skipped[job.ID] = job.Overlap
	}
	gone := map[int64]jobUnit{}
	for _, unit := range installed {
		now, stays := kept[unit.id]
		_, second := gone[unit.id]
		switch {
		case !stays && !second:
			gone[unit.id] = unit
		case now != unit:
			l.changed = append(l.changed, unit)
			l.skipped[unit.id] = false
		}
		if now != unit || !enabled {
			l.stop = append(l.stop, unit)
		}
	}
	for _, id := range known {
		if _, stays := kept[id]; stays {
			continue
		}
		l.recorded[id] = true
		if _, ok := gone[id]; !ok {
			unit, err := a.recordedUnit(user, id)
			if err != nil {
				return l, err
			}
			gone[id] = unit
		}
	}
	for _, id := range slices.Sorted(maps.Keys(gone)) {
		l.gone = append(l.gone, gone[id])
	}
	return l, nil
}

// retireJobs stops the jobs that have to go and deletes everything of them but their records.
func (a *Agent) retireJobs(ctx context.Context, spec api.SiteSpec, uid int, l leavingJobs) error {
	user := spec.User.String()
	var lines []string // of the table, see inTable
	for _, job := range l.gone {
		lines = append(lines, jobUnit{job.id, false}.inTable(user), jobUnit{job.id, true}.inTable(user))
		if !l.recorded[job.id] {
			continue // only a unit is left
		}
		record := fmt.Sprintf(`{"ID":%d,"Gone":true}`+"\n", job.id)
		if job.overlaps {
			record = fmt.Sprintf(`{"ID":%d,"Overlap":true,"Gone":true}`+"\n", job.id)
		}
		if err := a.writeFile(file{path: filepath.Join(cronRecords(user), api.CronJobFile(job.id)), data: []byte(record), mode: 0o640, gid: uid}); err != nil {
			return err
		}
	}
	for _, unit := range l.changed {
		lines = append(lines, unit.inTable(user))
	}
	// cron must not start them any more while they are being stopped.
	if err := a.dropCronLines(cronTablePath(user), lines); err != nil {
		return err
	}
	if err := a.stopJobs(ctx, user, l.stop); err != nil {
		return err
	}
	cleanUp, cancel := context.WithTimeout(ctx, cronCleanUpLimit)
	defer cancel()
	for _, job := range l.gone {
		for _, path := range []string{job.path(user), filepath.Join(cronRecords(user), api.CronCommandFile(job.id))} {
			if err := a.remove(path); err != nil {
				return err
			}
		}
		a.removeCronResults(cleanUp, spec, uid, job)
	}
	for _, unit := range l.changed {
		// What a run has left is no result of the job as it is now. Neither is what is from
		// before an earlier change, which the site can have kept. The unit goes last: by it an
		// attempt that was cut off is known.
		a.removeCronResults(cleanUp, spec, uid, jobUnit{unit.id, true}, jobUnit{unit.id, false})
		if !unit.overlaps {
			// This fails if systemd knows no such unit.
			if err := a.resetFailed(ctx, unit.runs(user)); err != nil {
				slog.Debug("nothing to reset", "unit", unit.runs(user), "error", err)
			}
		}
		if err := a.remove(unit.path(user)); err != nil {
			return err
		}
	}
	return a.removeSkipped(user, l.skipped)
}

func (a *Agent) resetFailed(ctx context.Context, units ...string) error {
	return a.systemctl(ctx, append([]string{"reset-failed"}, units...)...)
}

// removeSkipped deletes the records of starts that found no free slot, except for those of the
// jobs in keep.
func (a *Agent) removeSkipped(user string, keep map[int64]bool) error {
	ids, err := a.cronIDs(cronRecords(user), "", skippedSuffix)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if keep[id] {
			continue
		}
		if err := a.remove(skippedPath(user, id)); err != nil {
			return err
		}
	}
	return nil
}

// dropCronLines takes the lines with one of these words out of a table of cron, also if somebody has
// written something behind it.
func (a *Agent) dropCronLines(table string, words []string) error {
	data, err := os.ReadFile(a.at(table))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var kept []byte
	jobs, dropped := false, false
	for line := range bytes.Lines(data) {
		fields := strings.Fields(string(line))
		switch {
		case len(fields) == 0 || strings.HasPrefix(fields[0], "#"):
		case slices.ContainsFunc(fields, func(word string) bool { return slices.Contains(words, word) }):
			dropped = true
			continue
		default:
			jobs = true
		}
		kept = append(kept, line...)
	}
	switch {
	case !dropped:
		return nil
	case !jobs:
		return a.remove(table)
	}
	f, err := a.derived(file{path: table, mode: 0o644}, kept)
	if err != nil {
		return err
	}
	return a.writeFile(f)
}

// stopJobs ends all runs of jobs. cron must not start them any more, see awaitStarts.
func (a *Agent) stopJobs(ctx context.Context, user string, jobs []jobUnit) error {
	if len(jobs) == 0 {
		return nil
	}
	units, err := a.settledRuns(ctx, user, jobs)
	if err != nil {
		return err
	}
	if err := a.stopUnits(ctx, units...); err != nil {
		return err
	}
	for _, job := range jobs {
		a.forgetStopped(ctx, user, job)
	}
	return nil
}

// forgetStopped has systemd forget the runs of a job that may overlap which it had to stop before
// they could record that. They have not failed, and nothing else would clear them away: the next
// run usually has another slot.
func (a *Agent) forgetStopped(ctx context.Context, user string, job jobUnit) {
	if !job.overlaps {
		return
	}
	if err := a.resetFailed(ctx, job.runs(user)); err != nil {
		slog.Warn("the runs that were stopped stay listed as failed", "unit", job.runs(user), "error", err)
	}
}

// settledRuns returns what systemctl takes for the runs of jobs that are no longer in the table of
// cron, once no start of cron is under way that could add another one.
func (a *Agent) settledRuns(ctx context.Context, user string, jobs []jobUnit) (units []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, cronStartLimit)
	defer cancel()
	for _, job := range jobs {
		if job.overlaps {
			if err := a.awaitStarts(ctx, user, job.id); err != nil {
				return nil, fmt.Errorf("a start of cron job %d does not end: %w", job.id, err)
			}
		}
		units = append(units, job.runs(user))
	}
	return units, nil
}

// awaitStarts waits until every start of a job is over that has seen the job in the table of cron.
// cronStarter holds this lock from before it looks into the table until systemd has the start. It
// only goes on with a lock on the file that has this name, so nobody misses it here.
func (a *Agent) awaitStarts(ctx context.Context, user string, id int64) error {
	f, err := os.Open(a.at(skippedPath(user, id)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // whoever comes from now on looks into the table later
	}
	if err != nil {
		return err
	}
	defer f.Close() // and with it the lock
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// stopUnits stops services of jobs. A start that was under way, which cron asked
// for a moment ago, cancels the stop, so it is tried once more.
func (a *Agent) stopUnits(ctx context.Context, units ...string) error {
	stop := func() error { return a.systemctl(ctx, append([]string{"stop"}, units...)...) }
	err := stop()
	if err != nil && strings.Contains(complaint(err), "canceled") {
		err = stop()
	}
	return err
}

// siteFS gives access to the directory of a site.
func (a *Agent) siteFS(domain ident.Domain, uid int) (sysrun.SiteFS, error) {
	return sysrun.NewSiteFS(a.run, siteHome(domain), sysrun.Cred{UID: uint32(uid), GID: uint32(uid)})
}

// removeCronResults deletes what jobs have left in the directory of the site. The
// site can prevent that, which changes nothing else.
func (a *Agent) removeCronResults(ctx context.Context, spec api.SiteSpec, uid int, jobs ...jobUnit) {
	if uid == 0 {
		return // the whole directory is about to go
	}
	home, err := a.siteFS(spec.Domain, uid)
	for _, job := range jobs {
		for _, path := range job.results() {
			if err == nil {
				err = home.Remove(ctx, path)
			}
		}
	}
	if err != nil {
		slog.Warn("cannot delete the results of a cron job", "site", spec.Domain.String(), "job", jobs[0].id, "error", err)
	}
}

// removeCron removes everything about the jobs of a site, its php and its slice.
// PHP of the site must be gone.
func (a *Agent) removeCron(ctx context.Context, domain ident.Domain) error {
	spec := api.SiteSpec{Domain: domain, User: ident.DeriveSiteUser(domain)}
	if err := a.syncCron(ctx, ctx, spec, 0, nil); err != nil {
		return err
	}
	user := spec.User.String()
	if ok, err := a.exists(slicePath(user)); err != nil {
		return err
	} else if ok {
		if err := a.systemctl(ctx, "stop", sliceName(user)); err != nil {
			return err
		}
		if err := a.remove(slicePath(user)); err != nil {
			return err
		}
	}
	// Even if the file was gone: an interrupted attempt may not have got here.
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	return a.removeSiteBin(user)
}

// cronDrift adds how the jobs and the php of a site differ from what they should
// be.
func (a *Agent) cronDrift(spec api.SiteSpec, uid int, add func(string, error) error) error {
	user := spec.User.String()
	if spec.PHP != nil {
		link := filepath.Join(siteBin(user), "php")
		if target, err := os.Readlink(a.at(link)); err != nil || target != phpProgram(spec.PHP.Version) {
			add(link+" does not lead to PHP "+spec.PHP.Version.String(), nil)
		}
	}
	jobs, err := a.loadCronJobs(user)
	if err != nil {
		return err
	}
	units, err := a.jobUnits(user)
	if err != nil {
		return err
	}
	found, err := a.knownCronIDs(user)
	if err != nil {
		return err
	}
	for _, unit := range units {
		if slices.ContainsFunc(jobs, func(job api.CronJob) bool { return job.ID == unit.id && job.Overlap != unit.overlaps }) {
			add(fmt.Sprintf("the change of cron job %d was interrupted", unit.id), nil)
		}
		found = append(found, unit.id)
	}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(found))) {
		if !slices.ContainsFunc(jobs, func(job api.CronJob) bool { return job.ID == id }) {
			add(fmt.Sprintf("the deletion of cron job %d was interrupted", id), nil)
		}
	}
	files, table, err := cronFiles(spec, uid, jobs)
	if err != nil {
		return err
	}
	if table.data != nil {
		files = append(files, table)
	} else if ok, err := a.exists(table.path); err != nil {
		return err
	} else if ok {
		add(table.path+" should not exist", nil)
	}
	for _, f := range files {
		if runsPHP(spec) && f.path == slicePath(user) {
			continue // checked with the other files of PHP
		}
		if err := add(a.check(f)); err != nil {
			return err
		}
	}
	return nil
}

// createdSite returns the spec and the user ID of a site that the panel has
// created.
func (a *Agent) createdSite(domain ident.Domain) (api.SiteSpec, int, error) {
	none := rpc.Conflict(fmt.Sprintf("there is no site %s on this server", domain))
	if len(domain.String()) > api.MaxSiteDomain {
		return api.SiteSpec{}, 0, none
	}
	spec, err := a.loadSpec(specPath(domain))
	if err != nil {
		return api.SiteSpec{}, 0, err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return api.SiteSpec{}, 0, err
	}
	if spec == nil {
		return api.SiteSpec{}, 0, none
	}
	acct, ok := accts.Users[ident.DeriveSiteUser(domain).String()]
	if !ok || acct.Domain != domain || spec.User != ident.DeriveSiteUser(domain) {
		return api.SiteSpec{}, 0, none
	}
	return *spec, acct.UID, nil
}

// changingSite is createdSite for an operation that changes something.
func (a *Agent) changingSite(ctx context.Context, domain ident.Domain) (api.SiteSpec, int, error) {
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return api.SiteSpec{}, 0, err
	}
	if kind == markDelete {
		return api.SiteSpec{}, 0, rpc.Conflict(fmt.Sprintf("the deletion of %s was interrupted, delete it again first", domain))
	}
	if err := a.checkRestored(ctx, domain); err != nil {
		return api.SiteSpec{}, 0, err
	}
	return a.createdSite(domain)
}

// beforeRemove refuses a request that waited in the queue of the panel while that was updated,
// see api.CronApply.Remove. To do a part of it would say that something is gone which is not.
func beforeRemove(tab, rest string) error {
	return rpc.Conflict(fmt.Sprintf("The panel was updated since this was asked for. Nothing was changed; ask for it again. "+
		"If this was to delete something, %s: the %s tab of the site has it below \"Only on the server\", where you can delete it.", rest, tab))
}

func validateCron(req api.CronApply) error {
	if req.User != ident.DeriveSiteUser(req.Site) {
		return rpc.Invalid(fmt.Sprintf("the user of %s must be %s", req.Site, ident.DeriveSiteUser(req.Site)))
	}
	if len(req.Jobs) > api.MaxCronJobs {
		return rpc.Invalid(fmt.Sprintf("a site can have at most %d cron jobs", api.MaxCronJobs))
	}
	seen := map[int64]bool{}
	for _, job := range req.Jobs {
		if job.ID <= 0 || seen[job.ID] {
			return rpc.Invalid("every job needs a number of its own")
		}
		seen[job.ID] = true
		if err := ident.CheckCronCommand(job.Command); err != nil {
			return rpc.Invalid(err.Error())
		}
	}
	return nil
}

// applyCron implements api.OpCronApply.
func (a *Agent) applyCron(ctx context.Context, req api.CronApply, p rpc.Progress) (struct{}, error) {
	if err := validateCron(req); err != nil {
		return struct{}{}, err
	}
	if req.Remove == nil {
		return struct{}{}, beforeRemove("Cron", "it still runs")
	}
	defer a.begin(req.Site)()
	spec, uid, err := a.changingSite(ctx, req.Site)
	if err != nil {
		return struct{}{}, err
	}
	if len(req.Jobs) > 0 {
		if ok, err := a.exists(crontabDir); err != nil {
			return struct{}{}, err
		} else if !ok {
			return struct{}{}, rpc.Conflict("cron is not installed on this server; run \"sudo simple-panel setup\" again")
		}
	}
	p("Setting up the cron jobs of " + req.Site.String())
	present, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return struct{}{}, err
	}
	// What the panel does not know must not go without a word.
	unknown := slices.DeleteFunc(present, func(job api.CronJob) bool {
		return slices.Contains(req.Remove, job.ID) || slices.ContainsFunc(req.Jobs, func(known api.CronJob) bool { return known.ID == job.ID })
	})
	if n := len(unknown); n > 0 {
		p(fmt.Sprintf("Keeping %d more that the server has and the panel does not know; the Cron tab of the site shows them", n))
	}
	jobs := slices.SortedFunc(slices.Values(append(unknown, req.Jobs...)), func(a, b api.CronJob) int { return cmp.Compare(a.ID, b.ID) })
	// The jobs of a site that was applied by an earlier version lack its php.
	err = a.ensureSitePHP(spec, uid)
	if err == nil && len(jobs) > 0 {
		err = a.joinSlice(ctx, spec, uid, p) // before the first job can start
	}
	if err == nil {
		err = a.syncCron(ctx, overwriting(ctx, p), spec, uid, jobs) // somebody has just chosen them
	}
	if err == nil {
		err = a.tellCronAll() // an earlier attempt that was cut off or has failed may not have got there
	}
	var reported *rpc.Error
	if errors.As(err, &reported) {
		return struct{}{}, err
	}
	if err != nil {
		return struct{}{}, rpc.Failed("cannot set up the cron jobs, apply them again", err)
	}
	return struct{}{}, nil
}

// joinSlice puts the PHP of a site that was applied by an earlier version into the
// slice that its jobs share with it. Outside of it, PHP and the jobs would each have
// all of the memory and processes that the site may have in total.
func (a *Agent) joinSlice(ctx context.Context, spec api.SiteSpec, uid int, p rpc.Progress) error {
	if !runsPHP(spec) {
		return nil
	}
	user := spec.User.String()
	unit := fpmUnit(user) + ".service"
	present, err := os.ReadFile(a.at(servicePath(user)))
	if err != nil {
		return err
	}
	shown, err := a.showUnits(ctx, "Id,ControlGroup", []string{unit})
	if err != nil {
		return err
	}
	// The process stays where it was started, whatever its file says since.
	group := shown[unit]["ControlGroup"] // empty if it does not run
	inSlice := bytes.Contains(present, []byte("\nSlice="+sliceName(user)+"\n"))
	if inSlice && (group == "" || strings.Contains(group, "/"+sliceName(user)+"/")) {
		return nil
	}
	if kind, err := a.unfinished(spec.Domain.String()); err != nil || kind != "" {
		return errors.Join(err, rpc.Conflict(errInterrupted.Error()))
	}
	byHand, err := a.handmade(servicePath(user))
	if err != nil {
		return err
	}
	if byHand && !inSlice {
		return rpc.Conflict(fmt.Sprintf("somebody has changed %s, so PHP does not share the limits of the site with its cron jobs, and nothing was changed. Apply the site first, which writes that file again", servicePath(user)))
	}
	p("Restarting PHP, which shares the limits of the site with the jobs from now on")
	// The site may have changed the mode of its log, and then PHP does not start.
	if err := a.ensureSiteDirs(spec, uid); err != nil {
		return err
	}
	_, service, _ := fpmFiles(spec, uid, ownMail{})
	c, err := a.newChange(ctx, spec.Domain.String(), sliceFile(spec.Domain, user), service)
	if err != nil {
		return err
	}
	started := false
	return c.commit(func() error {
		if err := a.testPool(ctx, spec, uid); err != nil {
			return err
		}
		started = true
		return a.startFPM(ctx, user, fpmChanges{service: true})
	}, func() error { return nil }, func(ctx context.Context, restore func() error) error {
		err := restore()
		if started {
			err = errors.Join(err, a.undoFPM(ctx, user, uid, fpmChanges{service: true}))
		}
		return err
	})
}

// runCron implements api.OpCronRun.
func (a *Agent) runCron(ctx context.Context, ref api.CronStart, p rpc.Progress) (struct{}, error) {
	spec, _, err := a.changingSite(ctx, ref.Site)
	if err != nil {
		return struct{}{}, err
	}
	if !spec.Enabled {
		return struct{}{}, rpc.Conflict("the site is disabled, so its jobs do not run")
	}
	user := spec.User.String()
	jobs, err := a.loadCronJobs(user)
	if err != nil {
		return struct{}{}, err
	}
	i := slices.IndexFunc(jobs, func(job api.CronJob) bool { return job.ID == ref.ID })
	job := jobUnit{ref.ID, i >= 0 && jobs[i].Overlap}
	ok, err := a.exists(job.path(user))
	if err != nil {
		return struct{}{}, err
	}
	if !ok || ref.ID <= 0 {
		return struct{}{}, rpc.Conflict("the job is not on the server; save it again")
	}
	if !slices.ContainsFunc(jobs, func(job api.CronJob) bool { return job.ID == ref.ID && job.Command == ref.Command }) {
		return struct{}{}, rpc.Conflict("the job was changed and the change is not on the server, which still has another command, so nothing was started; apply the cron jobs again")
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{job.runs(user)})
	if err != nil {
		return struct{}{}, rpc.Failed("cannot ask systemd about the job", err)
	}
	unit := cronUnit(user, ref.ID)
	if job.overlaps {
		// From the other end than cronStarter, so that both can start the job at the same moment.
		slot := api.MaxCronOverlap
		for slot > 0 && jobRuns(shown[cronSlot(user, ref.ID, slot)]) {
			slot--
		}
		if slot == 0 {
			p(fmt.Sprintf("The job has %d runs already, the most that there can be, so nothing was started", api.MaxCronOverlap))
			return struct{}{}, nil
		}
		unit = cronSlot(user, ref.ID, slot)
		if err := a.resetFailed(ctx, job.runs(user)); err != nil { // as cronStarter does
			slog.Debug("nothing to reset", "unit", job.runs(user), "error", err)
		}
	} else if jobRuns(shown[unit]) {
		p("The job runs already")
		return struct{}{}, nil
	}
	if err := a.systemctl(ctx, "start", "--no-block", unit); err != nil {
		return struct{}{}, rpc.Failed("systemd does not start the job: "+complaint(err), err)
	}
	p("The job was started")
	return struct{}{}, nil
}

// stopCron implements api.OpCronStop.
func (a *Agent) stopCron(ctx context.Context, ref api.CronRef, p rpc.Progress) (struct{}, error) {
	spec, _, err := a.changingSite(ctx, ref.Site)
	if err != nil {
		return struct{}{}, err
	}
	user := spec.User.String()
	installed, err := a.jobUnits(user)
	if err != nil {
		return struct{}{}, err
	}
	installed = slices.DeleteFunc(installed, func(unit jobUnit) bool { return unit.id != ref.ID })
	var units []string // two if a change was cut off
	for _, unit := range installed {
		units = append(units, unit.runs(user))
	}
	if len(units) == 0 {
		return struct{}{}, rpc.Conflict("the job is not on the server")
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", units)
	if err != nil {
		return struct{}{}, rpc.Failed("cannot ask systemd about the job", err)
	}
	running := 0
	for _, unit := range shown {
		if jobRuns(unit) {
			running++
		}
	}
	if running == 0 {
		p("The job was not running")
		return struct{}{}, nil
	}
	if err := a.stopUnits(ctx, units...); err != nil {
		return struct{}{}, rpc.Failed("systemd does not stop the job: "+complaint(err), err)
	}
	for _, unit := range installed {
		a.forgetStopped(ctx, user, unit)
	}
	if running > 1 {
		p(fmt.Sprintf("%d runs of the job were stopped", running))
	} else {
		p("The job was stopped")
	}
	return struct{}{}, nil
}

// jobRuns reports whether the oneshot service of a job runs or is about to, by its
// ActiveState and Job. The latter is the number of what systemd has yet to do about the
// unit: "start --no-block" returns when systemd has taken the start on, which can be
// before it has begun with it.
func jobRuns(unit map[string]string) bool {
	switch unit["ActiveState"] {
	case "activating", "active", "deactivating", "reloading":
		return true
	}
	return unit["Job"] != "" && unit["Job"] != "0"
}

// zone returns the time zone of the server, in which cron reads schedules. The
// name is "" and the location nil if it cannot be determined.
func (a *Agent) zone() (string, *time.Location) {
	load := func(name string) (string, *time.Location) {
		if name == "" || name == "Local" {
			return "", nil
		}
		loc, err := time.LoadLocation(name)
		if err != nil {
			return "", nil
		}
		return name, loc
	}
	if target, err := os.Readlink(a.at("/etc/localtime")); err == nil {
		_, name, _ := strings.Cut(target, "zoneinfo/")
		return load(name)
	}
	// A copy does not tell its name. /etc/timezone may, if it is the same zone.
	name, err := os.ReadFile(a.at("/etc/timezone"))
	zone := strings.TrimSpace(string(name))
	if err != nil || !filepath.IsLocal(zone) {
		return "", nil
	}
	rules, err := os.ReadFile(a.at("/etc/localtime"))
	named, namedErr := os.ReadFile(a.at(filepath.Join("/usr/share/zoneinfo", zone)))
	if err != nil || namedErr != nil || !bytes.Equal(rules, named) {
		return "", nil
	}
	return load(zone)
}

// jobState is what is known about a job. slot is the one of the run that was started last.
type jobState struct {
	api.CronJobStatus
	slot    int
	certain bool // that this is the slot, see lastCronRun
}

// slotsOf returns the properties of the runs of a job by their slot, which is 0 for a job that does
// not overlap.
func slotsOf(shown map[string]map[string]string, user string, job jobUnit) map[int]map[string]string {
	slots := map[int]map[string]string{}
	if !job.overlaps {
		if properties, ok := shown[cronUnit(user, job.id)]; ok {
			slots[0] = properties
		}
		return slots
	}
	for slot := 1; slot <= api.MaxCronOverlap; slot++ {
		if properties, ok := shown[cronSlot(user, job.id, slot)]; ok {
			slots[slot] = properties
		}
	}
	return slots
}

// jobStates describes jobs of a site. The first result says why none starts at
// its time.
func (a *Agent) jobStates(ctx context.Context, spec api.SiteSpec, uid int, jobs []api.CronJob) (problem string, states []jobState, err error) {
	user := spec.User.String()
	units := []string{cronService}
	for _, job := range jobs {
		units = append(units, jobUnit{job.ID, job.Overlap}.runs(user))
	}
	asked := a.now()
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: append([]string{"show", "--timestamp=unix", "--property=Id,ActiveState,SubState,Result,Job,ActiveEnterTimestamp", "--"}, units...)})
	if err != nil {
		return "", nil, rpc.Failed("cannot ask systemd about the jobs", withStderr(err))
	}
	shown := parseUnits(res.Stdout)
	installed, err := a.exists(crontabDir)
	if err != nil {
		return "", nil, err
	}
	switch {
	case !installed:
		problem = "cron is not installed on this server, so no job starts by itself."
	case shown[cronService]["ActiveState"] != "active":
		problem = "The cron daemon is not running, so no job starts by itself."
	}
	home, err := a.siteFS(spec.Domain, uid)
	if err != nil {
		return "", nil, err
	}
	_, location := a.zone()
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return "", nil, err // nobody waits any more
		}
		unit := jobUnit{job.ID, job.Overlap}
		state := jobState{CronJobStatus: api.CronJobStatus{ID: job.ID, Schedule: job.Schedule.String(), Command: job.Command, Enabled: job.Enabled, Overlap: job.Overlap}}
		active := map[int]bool{} // by slot
		failed, result := false, ""
		for slot, properties := range slotsOf(shown, user, unit) {
			if jobRuns(properties) {
				active[slot] = true
			} else if properties["ActiveState"] == "failed" {
				failed, result = true, properties["Result"]
			}
		}
		state.Runs = len(active)
		if ok, err := a.exists(unit.path(user)); err != nil {
			return "", nil, err
		} else if !ok {
			state.Problem = "The job is not set up on the server. Save it again."
		} else if failed {
			state.Problem = fmt.Sprintf("The service of the job failed (%s): the job could not be run, or its result not recorded. The log of the server says more: journalctl -u '%s'",
				result, unit.runs(user))
		}
		if spec.Enabled && job.Enabled && problem == "" && location != nil {
			if next, certain := job.Schedule.Next(a.now().In(location)); certain {
				state.Next = next
			}
		}
		if job.Overlap {
			state.Skipped = a.readSkipped(user, job.ID)
		}
		state.Last, state.slot, state.Running, state.certain = a.lastCronRun(ctx, home, unit, active, asked)
		switch {
		case !spec.Enabled || !job.Enabled:
			state.Looked = true // nothing is due
		case !job.Overlap && state.Runs > 0 || state.Running && (state.Last == nil || !state.Last.End.IsZero()):
			state.Looked = true // cron starts no other one, or one begins just now
		case problem == "" && location != nil:
			since := unixTime(shown[cronService]["ActiveEnterTimestamp"])
			if err := a.lookForStarts(user, job, &state.CronJobStatus, since, location); err != nil {
				return "", nil, err
			}
		}
		states = append(states, state)
	}
	return problem, states, nil
}

// lookForStarts finds out whether a job should have started and has not: see api.CronJobStatus.Missed, which it sets. since is
// when cron began to run. The site can write its records, so it can hide this and have itself accused, and nothing else.
func (a *Agent) lookForStarts(user string, job api.CronJob, state *api.CronJobStatus, since time.Time, zone *time.Location) error {
	record, err := os.Lstat(a.at(filepath.Join(cronRecords(user), api.CronJobFile(job.ID))))
	if errors.Is(err, fs.ErrNotExist) || err == nil && since.IsZero() {
		return nil // it is being deleted, or systemd does not say it
	}
	if err != nil {
		return err
	}
	now, begins := a.now(), latest(since, record.ModTime())
	// One start alone can be about to begin.
	due := func(from, until time.Time) time.Time {
		if at, ok := job.Schedule.DueBy(from.In(zone), until); ok && now.Sub(at) >= cronPatience {
			return at
		}
		return time.Time{}
	}
	if last := state.Last; last != nil {
		until := last.End // while it runs, cron starts no other one
		if job.Overlap {
			until = last.Start
		}
		if until.IsZero() {
			return nil // it was cut off, and nobody knows when
		}
		until = latest(until, state.Skipped)
		if begins.After(until) {
			state.Before = due(until, begins)
		}
		begins = latest(begins, until)
	}
	state.Looked = true
	begins = latest(begins, state.Skipped)
	// The first one can also have fallen into the moment in which something changed.
	if first := due(begins, now); !first.IsZero() && !due(first, now).IsZero() {
		state.Missed = first
	}
	return nil
}

// cronPatience is how long after its time a start has been recorded at the latest.
const cronPatience = 2 * time.Minute

func latest(times ...time.Time) time.Time { return slices.MaxFunc(times, time.Time.Compare) }

// readSkipped returns when cronStarter found no free slot last, or zero.
func (a *Agent) readSkipped(user string, id int64) time.Time {
	data, err := os.ReadFile(a.at(skippedPath(user, id))) // only root writes there
	seconds, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || parseErr != nil {
		return time.Time{} // the file is empty as long as that has not happened
	}
	return time.Unix(seconds, 0)
}

// lastCronRun returns the run of a job that was started last, or nil, its slot, and whether it goes
// on. active are the slots that had a run when systemd was asked. It is only certain that this is the last one if the record
// of every slot is missing or makes sense: the site can damage that of a later run, or make it unreadable.
func (a *Agent) lastCronRun(ctx context.Context, home sysrun.SiteFS, job jobUnit, active map[int]bool, asked time.Time) (last *api.CronRun, slot int, running, certain bool) {
	if !job.overlaps {
		data, err := home.ReadTail(ctx, api.CronRunFile(job.id, 0), api.CronRunLimit)
		if err != nil {
			return nil, 0, active[0], true // usually there is none
		}
		return a.parseCronRun(data), 0, active[0], true
	}
	var names []string
	for slot := 1; slot <= api.MaxCronOverlap; slot++ {
		names = append(names, path.Base(api.CronRunFile(job.id, slot)))
	}
	records, unread, err := home.ReadTails(ctx, api.CronResultDir, names, api.CronRunLimit)
	if err != nil {
		slog.Debug("the results of a cron job cannot be read", "job", job.id, "error", err)
		records, unread = make([][]byte, len(names)), make([]bool, len(names))
	}
	slot, certain = 1, err == nil
	for i, data := range records {
		run := a.parseCronRun(data)
		makesSense := !unread[i] && (data == nil || run != nil && !run.Start.IsZero())
		if active[i+1] && (run == nil || !run.End.IsZero() && run.End.Before(asked.Add(-justEnded))) {
			// The record is that of an earlier run in this slot. The present one has not recorded its
			// start yet, so it is newer than all others.
			return run, i + 1, true, err == nil && makesSense
		}
		if run != nil && (last == nil || run.Start.After(last.Start)) {
			last, slot = run, i+1
		}
		certain = certain && makesSense
	}
	return last, slot, last != nil && last.End.IsZero() && active[slot], certain
}

const (
	// justEnded is how long ago a run may have ended that systemd still calls active: its program
	// records the end, and then the unit goes.
	justEnded = 2 * time.Second

	// clockSlack is how far in the future a run may have started.
	clockSlack = 5 * time.Second
)

// parseCronRun returns the record of a run, or nil. The site can have put anything there, so
// only what is plausible gets through.
func (a *Agent) parseCronRun(data []byte) *api.CronRun {
	var run api.CronRun
	if json.Unmarshal(data, &run) != nil {
		return nil
	}
	plausible := func(t time.Time, ahead time.Duration) time.Time {
		if t.Year() < 2000 || t.After(a.now().Add(ahead)) {
			return time.Time{}
		}
		return t
	}
	// A start that is still to come would be newer than all real ones and than each skipped start,
	// for example after the clock was put back.
	run.Start, run.End = plausible(run.Start, clockSlack), plausible(run.End, 24*time.Hour)
	if run.ExitCode < 0 || run.ExitCode > 255 {
		run.ExitCode = 0
		run.Error = api.CronNoSense
	}
	if run.Signal < 0 || run.Signal > 64 {
		run.Signal = 0
		run.Error = api.CronNoSense
	}
	run.Error = tail(run.Error)
	if len(run.Error) > 200 {
		run.Error = strings.ToValidUTF8(run.Error[:200], "")
	}
	return &run
}

// cronStatus implements api.OpCronStatus.
func (a *Agent) cronStatus(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.CronStatus, error) {
	status := api.CronStatus{}
	status.Zone, _ = a.zone()
	spec, uid, err := a.createdSite(ref.Domain)
	var reported *rpc.Error
	if errors.As(err, &reported) {
		status.Problem = "The site is not on the server yet."
		return status, nil
	}
	if err != nil {
		return status, err
	}
	status.SiteEnabled = &spec.Enabled
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return status, err
	}
	shared := []string{cronScript, cronStarter, slicePath(spec.User.String())} // see syncCron
	if err := a.cronDrift(spec, uid, func(wrong string, err error) error {
		if file, _, _ := strings.Cut(wrong, " "); slices.Contains(shared, file) {
			status.Shared = append(status.Shared, wrong)
		} else if wrong != "" {
			status.Drift = append(status.Drift, wrong)
		}
		return err
	}); err != nil {
		return status, err
	}
	// Every other change of the table is among these.
	table := cronTablePath(spec.User.String())
	if info, err := os.Lstat(a.at(table)); err == nil && len(status.Drift) == 0 && !isCronTime(info.ModTime()) {
		status.Drift = append(status.Drift, table+" was written, and cron may not have seen that")
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return status, err
	}
	problem, states, err := a.jobStates(ctx, spec, uid, jobs)
	for _, state := range states {
		status.Jobs = append(status.Jobs, state.CronJobStatus)
	}
	status.Problem = problem
	return status, err
}

// cronOutput implements api.OpCronOutput.
func (a *Agent) cronOutput(ctx context.Context, ref api.CronRef, _ rpc.Progress) (api.CronOutput, error) {
	out := api.CronOutput{}
	out.Zone, _ = a.zone()
	spec, uid, err := a.createdSite(ref.Site)
	if err != nil {
		return out, err
	}
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(jobs, func(j api.CronJob) bool { return j.ID == ref.ID })
	if i < 0 {
		return out, rpc.Conflict("the job is not on the server")
	}
	_, states, err := a.jobStates(ctx, spec, uid, jobs[i:i+1])
	if err != nil {
		return out, err
	}
	out.CronJobStatus = states[0].CronJobStatus
	home, err := a.siteFS(spec.Domain, uid)
	if err != nil {
		return out, err
	}
	// Without the file there is no output.
	out.Output, err = home.ReadTail(ctx, api.CronLogFile(ref.ID, states[0].slot), api.CronOutputLimit)
	out.AllRead = states[0].certain && (err == nil || errors.Is(err, fs.ErrNotExist))
	return out, nil
}
