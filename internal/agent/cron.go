package agent

// The jobs of a site are recorded in api.CronDir. For each of them there is a
// oneshot service, which runs "simple-panel cron-run" as the user of the site in
// the same sandbox as its PHP, and a line in /etc/cron.d, which only starts that
// service. So a command is never in the reach of cron, and systemd keeps a job
// from running twice at the same time.

import (
	"bytes"
	"context"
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

const cronService = "cron.service"

func cronTablePath(user string) string { return filepath.Join(crontabDir, "sp-"+user) }
func cronRecords(user string) string   { return filepath.Join(api.CronDir, user) }
func siteBin(user string) string       { return filepath.Join(api.SiteBinDir, user) }
func cronSlice(user string) string     { return "sp-cron-" + user + ".slice" }
func cronUnit(user string, id int64) string {
	return "sp-cron-" + user + "-" + strconv.FormatInt(id, 10) + ".service"
}

// phpProgram is the command line PHP of a version.
func phpProgram(version ident.PHPVersion) string { return "/usr/bin/php" + version.String() }

type cronData struct {
	Domain                    ident.Domain
	User, Slice, Home, LogDir string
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
	data := cronData{Domain: spec.Domain, User: user, Slice: cronSlice(user), Home: siteHome(spec.Domain), LogDir: siteLogs(spec.Domain)}
	files = []file{{path: filepath.Join(unitDir, data.Slice), data: render("cron.slice", data), mode: 0o644}}
	var lines bytes.Buffer
	for _, job := range jobs {
		record, err := json.Marshal(job)
		if err != nil {
			return nil, table, err
		}
		data.ID = job.ID
		files = append(files,
			file{path: filepath.Join(cronRecords(user), api.CronJobFile(job.ID)), data: append(record, '\n'), mode: 0o640, gid: gid},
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
		var job api.CronJob
		if err := json.Unmarshal(data, &job); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// ensureSitePHP keeps the directory whose php is that of the site, and removes it
// for a site without PHP.
func (a *Agent) ensureSitePHP(spec api.SiteSpec, uid int) error {
	dir := siteBin(spec.User.String())
	if spec.PHP == nil {
		return os.RemoveAll(a.at(dir))
	}
	if err := a.ensureDir(api.SiteBinDir, 0o711, 0, 0); err != nil {
		return err
	}
	if err := a.ensureDir(dir, 0o750, 0, uid); err != nil {
		return err
	}
	link, target := a.at(filepath.Join(dir, "php")), phpProgram(spec.PHP.Version)
	if now, err := os.Readlink(link); err == nil && now == target {
		return nil
	}
	// Renaming replaces it in one step, while jobs may be looking.
	tmp := a.at(filepath.Join(dir, ".php.tmp"))
	if err := a.remove(filepath.Join(dir, ".php.tmp")); err != nil {
		return err
	}
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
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
	return a.syncCron(ctx, spec, uid, jobs)
}

// syncCron makes the files and units of the jobs of a site those of jobs, which
// are all of them. It can be repeated after an interruption at any point. A job
// that goes is stopped, and so is every job of a disabled site.
func (a *Agent) syncCron(ctx context.Context, spec api.SiteSpec, uid int, jobs []api.CronJob) error {
	user := spec.User.String()
	installed, err := a.cronIDs(unitDir, "sp-cron-"+user+"-", ".service")
	if err != nil {
		return err
	}
	recorded, err := a.cronIDs(cronRecords(user), "", ".json")
	if err != nil {
		return err
	}
	if len(jobs) == 0 && len(installed) == 0 && len(recorded) == 0 {
		present := false
		for _, path := range []string{cronTablePath(user), cronRecords(user), filepath.Join(unitDir, cronSlice(user))} {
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
	gone := slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(installed), recorded...)))),
		func(id int64) bool { return kept[id] })
	var stop []string
	for _, id := range installed {
		if !kept[id] || !spec.Enabled {
			stop = append(stop, cronUnit(user, id))
		}
	}
	if len(stop) > 0 {
		if err := a.systemctl(ctx, append([]string{"stop"}, stop...)...); err != nil {
			return err
		}
	}
	var units []string // that were removed
	for _, id := range gone {
		units = append(units, cronUnit(user, id))
		for _, path := range []string{filepath.Join(unitDir, cronUnit(user, id)), filepath.Join(cronRecords(user), api.CronJobFile(id))} {
			if err := a.remove(path); err != nil {
				return err
			}
		}
		a.removeCronResults(ctx, spec, uid, id)
	}

	if len(jobs) == 0 {
		slice := filepath.Join(unitDir, cronSlice(user))
		if ok, err := a.exists(slice); err != nil {
			return err
		} else if ok {
			if err := a.systemctl(ctx, "stop", cronSlice(user)); err != nil {
				return err
			}
			if err := a.remove(slice); err != nil {
				return err
			}
		}
		if err := os.RemoveAll(a.at(cronRecords(user))); err != nil {
			return err
		}
	} else {
		if err := a.ensureDir(api.CronDir, 0o711, 0, 0); err != nil {
			return err
		}
		if err := a.ensureDir(cronRecords(user), 0o750, 0, uid); err != nil {
			return err
		}
		for _, f := range files {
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
	if table.data == nil {
		return nil
	}
	// A new table makes cron read all of them again, so only when it differs.
	if wrong, err := a.check(table); err != nil || wrong == "" {
		return err
	}
	return a.writeFile(table)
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

// removeCron removes everything about the jobs of a site, and its php.
func (a *Agent) removeCron(ctx context.Context, domain ident.Domain) error {
	spec := api.SiteSpec{Domain: domain, User: ident.DeriveSiteUser(domain)}
	if err := a.syncCron(ctx, spec, 0, nil); err != nil {
		return err
	}
	return os.RemoveAll(a.at(siteBin(spec.User.String())))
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
		if err := add(a.check(f)); err != nil {
			return err
		}
	}
	return nil
}

// cronSite returns the spec and the user ID of a site that the panel has
// created.
func (a *Agent) cronSite(domain ident.Domain) (api.SiteSpec, int, error) {
	none := rpc.Conflict(fmt.Sprintf("there is no site %s on this server", domain))
	if len(domain.String()) > maxDomain {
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

// changingSite is cronSite for an operation that changes something.
func (a *Agent) changingSite(domain ident.Domain) (api.SiteSpec, int, error) {
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return api.SiteSpec{}, 0, err
	}
	if kind == markDelete {
		return api.SiteSpec{}, 0, rpc.Conflict(fmt.Sprintf("the deletion of %s was interrupted, delete it again first", domain))
	}
	return a.cronSite(domain)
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
	defer a.begin(req.Site)()
	spec, uid, err := a.changingSite(req.Site)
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
	jobs := slices.SortedFunc(slices.Values(req.Jobs), func(a, b api.CronJob) int { return int(a.ID - b.ID) })
	// The jobs of a site that was applied by an earlier version lack its php.
	err = a.ensureSitePHP(spec, uid)
	if err == nil {
		err = a.syncCron(ctx, spec, uid, jobs)
	}
	if err != nil {
		return struct{}{}, rpc.Failed("cannot set up the cron jobs, apply them again", err)
	}
	return struct{}{}, nil
}

// runCron implements api.OpCronRun.
func (a *Agent) runCron(ctx context.Context, ref api.CronRef, p rpc.Progress) (struct{}, error) {
	spec, _, err := a.changingSite(ref.Site)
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
	state, err := a.unitState(ctx, unit)
	if err != nil {
		return struct{}{}, rpc.Failed("cannot ask systemd about the job", err)
	}
	if jobRuns(state.active) {
		p("The job runs already")
		return struct{}{}, nil
	}
	if err := a.systemctl(ctx, "start", "--no-block", unit); err != nil {
		return struct{}{}, rpc.Failed("systemd does not start the job: "+complaint(err), err)
	}
	p("The job was started")
	return struct{}{}, nil
}

// jobRuns reports whether a oneshot service with this ActiveState runs.
func jobRuns(active string) bool {
	switch active {
	case "activating", "active", "deactivating", "reloading":
		return true
	}
	return false
}

// zone returns the time zone of the server, in which cron reads schedules.
func (a *Agent) zone() (string, *time.Location) {
	target, err := os.Readlink(a.at("/etc/localtime"))
	if err == nil {
		if _, name, ok := strings.Cut(target, "zoneinfo/"); ok {
			if loc, err := time.LoadLocation(name); err == nil {
				return name, loc
			}
		}
	}
	return "UTC", time.UTC
}

// jobStates describes jobs of a site. The first result says why none starts at
// its time.
func (a *Agent) jobStates(ctx context.Context, spec api.SiteSpec, uid int, jobs []api.CronJob) (problem string, states []api.CronJobStatus, err error) {
	user := spec.User.String()
	units := []string{cronService}
	for _, job := range jobs {
		units = append(units, cronUnit(user, job.ID))
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,SubState,Result", units)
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
		state := api.CronJobStatus{ID: job.ID, Running: jobRuns(shown[unit]["ActiveState"])}
		if ok, err := a.exists(filepath.Join(unitDir, unit)); err != nil {
			return "", nil, err
		} else if !ok {
			state.Problem = "The job is not set up on the server. Save it again."
		} else if shown[unit]["ActiveState"] == "failed" {
			state.Problem = fmt.Sprintf("systemd could not run the job (%s). The log of the server says more: journalctl -u %s",
				shown[unit]["Result"], unit)
		}
		if spec.Enabled && job.Enabled && problem == "" {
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
	spec, uid, err := a.cronSite(ref.Domain)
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
	spec, uid, err := a.cronSite(ref.Site)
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
