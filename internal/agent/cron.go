package agent

// The jobs of a site are recorded in api.CronDir. For each of them there is a
// oneshot service, which runs "simple-panel cron-run" as the user of the site in
// the same sandbox and slice as its PHP, and a line in /etc/cron.d, which only
// starts that service. So a command is never in the reach of cron, and systemd keeps a job
// from running twice at the same time.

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
	cronService = "cron.service"

	// cronScript is what the unit of every job starts. It needs the panel only to
	// record the result.
	cronScript = api.CronDir + "/run"
)

// cronCleanUpLimit is how long the results of removed jobs are deleted for, all
// together, because a site can hold that up. Replaced by tests.
var cronCleanUpLimit = 10 * time.Second

//go:embed templates/cron-run.sh
var cronRunScript []byte

func cronTablePath(user string) string { return filepath.Join(crontabDir, "sp-"+user) }
func cronRecords(user string) string   { return filepath.Join(api.CronDir, user) }
func siteBin(user string) string       { return filepath.Join(api.SiteBinDir, user) }
func cronUnit(user string, id int64) string {
	return "sp-cron-" + user + "-" + strconv.FormatInt(id, 10) + ".service"
}

// phpProgram is the command line PHP of a version.
func phpProgram(version ident.PHPVersion) string { return "/usr/bin/php" + version.String() }

type cronData struct {
	Domain                    ident.Domain
	User, Slice, Home, LogDir string
	Script                    string
	ID                        int64
}

// cronFiles returns what the jobs of a site consist of. The table of cron has no
// data if no job starts by itself.
func cronFiles(spec api.SiteSpec, gid int, jobs []api.CronJob) (files []file, table file, err error) {
	user := spec.User.String()
	table = file{path: cronTablePath(user), mode: 0o644}
	if len(jobs) == 0 {
		return nil, table, nil
	}
	data := cronData{Domain: spec.Domain, User: user, Slice: sliceName(user), Home: siteHome(spec.Domain), LogDir: siteLogs(spec.Domain), Script: cronScript}
	files = []file{{path: cronScript, data: cronRunScript, mode: 0o755}, sliceFile(spec.Domain, user)}
	var lines bytes.Buffer
	for _, job := range jobs {
		record, err := json.Marshal(job)
		if err != nil {
			return nil, table, err
		}
		data.ID = job.ID
		files = append(files,
			file{path: filepath.Join(cronRecords(user), api.CronJobFile(job.ID)), data: append(record, '\n'), mode: 0o640, gid: gid},
			file{path: filepath.Join(cronRecords(user), api.CronCommandFile(job.ID)), data: []byte(job.Command + "\n"), mode: 0o640, gid: gid},
			file{path: filepath.Join(unitDir, cronUnit(user, job.ID)), data: render("cron.service", data), mode: 0o644})
		if spec.Enabled && job.Enabled {
			fmt.Fprintf(&lines, "%s root %s start --no-block %s\n", job.Schedule, systemctl, cronUnit(user, job.ID))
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
	if err := a.remove(reloadCommandPath(user)); err != nil { // with its record
		return err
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
	return a.syncCron(ctx, ctx, spec, uid, jobs)
}

// syncCron makes the files and units of the jobs of a site those of jobs, which
// are all of them. It can be repeated after an interruption at any point. A job
// that goes is stopped, and so is every job of a disabled site. own is the context for the units
// and the table, which are the jobs themselves, and ctx that for what others use as well.
func (a *Agent) syncCron(ctx, own context.Context, spec api.SiteSpec, uid int, jobs []api.CronJob) error {
	user := spec.User.String()
	installed, err := a.cronIDs(unitDir, "sp-cron-"+user+"-", ".service")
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

	kept := map[int64]bool{}
	for _, job := range jobs {
		kept[job.ID] = true
	}
	gone := slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(installed), known...)))),
		func(id int64) bool { return kept[id] })
	var units, stop []string // of the jobs that go, and those to stop
	for _, id := range gone {
		units = append(units, cronUnit(user, id))
	}
	for _, id := range installed {
		if !kept[id] || !spec.Enabled {
			stop = append(stop, cronUnit(user, id))
		}
	}
	for _, id := range gone {
		if !slices.Contains(known, id) {
			continue // only a unit is left
		}
		record := fmt.Sprintf(`{"ID":%d,"Gone":true}`+"\n", id)
		if err := a.writeFile(file{path: filepath.Join(cronRecords(user), api.CronJobFile(id)), data: []byte(record), mode: 0o640, gid: uid}); err != nil {
			return err
		}
	}
	// cron must not start them any more while they are being stopped.
	if err := a.dropCronLines(table.path, units); err != nil {
		return err
	}
	if len(stop) > 0 {
		if err := a.stopUnits(ctx, stop...); err != nil {
			return err
		}
	}
	cleanUp, cancel := context.WithTimeout(ctx, cronCleanUpLimit)
	defer cancel()
	for _, id := range gone {
		for _, path := range []string{
			filepath.Join(unitDir, cronUnit(user, id)),
			filepath.Join(cronRecords(user), api.CronCommandFile(id)),
		} {
			if err := a.remove(path); err != nil {
				return err
			}
		}
		a.removeCronResults(cleanUp, spec, uid, id)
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
				if f.path == cronScript || f.path == slicePath(user) {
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
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if len(units) > 0 {
		// A failed unit stays listed although its file is gone. This fails for
		// the others.
		if err := a.systemctl(ctx, append([]string{"reset-failed"}, units...)...); err != nil {
			slog.Debug("nothing to reset", "units", units, "error", err)
		}
	}
	// Last: by the records an attempt that was cut off is known.
	if len(jobs) == 0 {
		// The slice stays: PHP may be in it.
		return os.RemoveAll(a.at(cronRecords(user)))
	}
	for _, id := range gone {
		if err := a.remove(filepath.Join(cronRecords(user), api.CronJobFile(id))); err != nil {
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

// dropCronLines takes the lines that start one of units out of a table of cron.
func (a *Agent) dropCronLines(table string, units []string) error {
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
		case slices.Contains(units, fields[len(fields)-1]):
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

// removeCronResults deletes what a job has left in the directory of the site. The
// site can prevent that, which changes nothing else.
func (a *Agent) removeCronResults(ctx context.Context, spec api.SiteSpec, uid int, id int64) {
	if uid == 0 {
		return // the whole directory is about to go
	}
	home, err := a.siteFS(spec.Domain, uid)
	for _, path := range []string{api.CronRunFile(id), api.CronLogFile(id)} {
		if err == nil {
			err = home.Remove(ctx, path)
		}
	}
	if err != nil {
		slog.Warn("cannot delete the result of a cron job", "site", spec.Domain.String(), "job", id, "error", err)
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
	units, err := a.cronIDs(unitDir, "sp-cron-"+user+"-", ".service")
	if err != nil {
		return err
	}
	known, err := a.knownCronIDs(user)
	if err != nil {
		return err
	}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(append(units, known...)))) {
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
	_, service, _ := fpmFiles(spec, uid)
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
	unit := cronUnit(spec.User.String(), ref.ID)
	ok, err := a.exists(filepath.Join(unitDir, unit))
	if err != nil {
		return struct{}{}, err
	}
	if !ok || ref.ID <= 0 {
		return struct{}{}, rpc.Conflict("the job is not on the server; save it again")
	}
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return struct{}{}, err
	}
	if !slices.ContainsFunc(jobs, func(job api.CronJob) bool { return job.ID == ref.ID && job.Command == ref.Command }) {
		return struct{}{}, rpc.Conflict("the job was changed and the change is not on the server, which still has another command, so nothing was started; apply the cron jobs again")
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{unit})
	if err != nil {
		return struct{}{}, rpc.Failed("cannot ask systemd about the job", err)
	}
	if jobRuns(shown[unit]) {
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
	unit := cronUnit(spec.User.String(), ref.ID)
	ok, err := a.exists(filepath.Join(unitDir, unit))
	if err != nil {
		return struct{}{}, err
	}
	if !ok || ref.ID <= 0 {
		return struct{}{}, rpc.Conflict("the job is not on the server")
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{unit})
	if err != nil {
		return struct{}{}, rpc.Failed("cannot ask systemd about the job", err)
	}
	if !jobRuns(shown[unit]) {
		p("The job was not running")
		return struct{}{}, nil
	}
	if err := a.stopUnits(ctx, unit); err != nil {
		return struct{}{}, rpc.Failed("systemd does not stop the job: "+complaint(err), err)
	}
	p("The job was stopped")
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

// jobStates describes jobs of a site. The first result says why none starts at
// its time.
func (a *Agent) jobStates(ctx context.Context, spec api.SiteSpec, uid int, jobs []api.CronJob) (problem string, states []api.CronJobStatus, err error) {
	user := spec.User.String()
	units := []string{cronService}
	for _, job := range jobs {
		units = append(units, cronUnit(user, job.ID))
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,SubState,Result,Job", units)
	if err != nil {
		return "", nil, rpc.Failed("cannot ask systemd about the jobs", err)
	}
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
		unit := cronUnit(user, job.ID)
		state := api.CronJobStatus{ID: job.ID, Running: jobRuns(shown[unit]), Schedule: job.Schedule.String(), Command: job.Command, Enabled: job.Enabled}
		if ok, err := a.exists(filepath.Join(unitDir, unit)); err != nil {
			return "", nil, err
		} else if !ok {
			state.Problem = "The job is not set up on the server. Save it again."
		} else if shown[unit]["ActiveState"] == "failed" {
			state.Problem = fmt.Sprintf("The service of the job failed (%s): the job could not be run, or its result not recorded. The log of the server says more: journalctl -u %s",
				shown[unit]["Result"], unit)
		}
		if spec.Enabled && job.Enabled && problem == "" && location != nil {
			state.Next, _ = job.Schedule.Next(a.now().In(location))
		}
		state.Last = a.readCronRun(ctx, home, job.ID)
		states = append(states, state)
	}
	return problem, states, nil
}

// readCronRun returns the recorded last run of a job, or nil. The site can have
// put anything there, so only what is plausible gets through.
func (a *Agent) readCronRun(ctx context.Context, home sysrun.SiteFS, id int64) *api.CronRun {
	data, err := home.ReadTail(ctx, api.CronRunFile(id), api.CronRunLimit)
	if err != nil {
		return nil // usually there is none
	}
	var run api.CronRun
	if json.Unmarshal(data, &run) != nil {
		return nil
	}
	plausible := func(t time.Time) time.Time {
		if t.Year() < 2000 || t.After(a.now().Add(24*time.Hour)) {
			return time.Time{}
		}
		return t
	}
	run.Start, run.End = plausible(run.Start), plausible(run.End)
	if run.ExitCode < 0 || run.ExitCode > 255 {
		run.ExitCode = 0
		run.Error = "the recorded result makes no sense"
	}
	if run.Signal < 0 || run.Signal > 64 {
		run.Signal = 0
		run.Error = "the recorded result makes no sense"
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
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return status, err
	}
	status.Problem, status.Jobs, err = a.jobStates(ctx, spec, uid, jobs)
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
	out.CronJobStatus = states[0]
	home, err := a.siteFS(spec.Domain, uid)
	if err != nil {
		return out, err
	}
	// Without the file there is no output.
	out.Output, _ = home.ReadTail(ctx, api.CronLogFile(ref.ID), api.CronOutputLimit)
	return out, nil
}
