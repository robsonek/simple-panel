package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

func cronJob(t *testing.T, id int64, schedule, command string, enabled bool) api.CronJob {
	t.Helper()
	s, err := ident.ParseCronExpr(schedule)
	if err != nil {
		t.Fatal(err)
	}
	return api.CronJob{ID: id, Schedule: s, Command: command, Enabled: enabled}
}

// cronServer is a server that has cron.
func cronServer(t *testing.T) *server {
	t.Helper()
	s := newServer(t)
	s.write("/etc/cron.d/.placeholder", "")
	s.running["cron.service"] = true
	if err := os.MkdirAll(s.at("/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/share/zoneinfo/UTC", s.at("/etc/localtime")); err != nil {
		t.Fatal(err)
	}
	return s
}

// applyCron makes the jobs of a site these and no others, as a panel does that knows all of them.
func (s *server) applyCron(spec api.SiteSpec, jobs ...api.CronJob) error {
	s.t.Helper()
	present, err := s.loadCronJobs(spec.User.String())
	if err != nil {
		s.t.Fatal(err)
	}
	req := api.CronApply{Site: spec.Domain, User: spec.User, Jobs: jobs, Remove: []int64{}}
	for _, job := range present {
		if !slices.ContainsFunc(jobs, func(j api.CronJob) bool { return j.ID == job.ID }) {
			req.Remove = append(req.Remove, job.ID)
		}
	}
	_, err = s.Agent.applyCron(s.t.Context(), req, func(string) {})
	return err
}

func (s *server) mustApplyCron(spec api.SiteSpec, jobs ...api.CronJob) {
	s.t.Helper()
	if err := s.applyCron(spec, jobs...); err != nil {
		s.t.Fatal(err)
	}
}

// files returns the names in a directory, or "-" if there is none.
func (s *server) files(dir string) string {
	s.t.Helper()
	entries, err := os.ReadDir(s.at(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return "-"
	}
	if err != nil {
		s.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != ".placeholder" {
			names = append(names, e.Name())
		}
	}
	return strings.Join(names, " ")
}

// drift returns how a site differs from what it should be, in one text.
func (s *server) drift(spec api.SiteSpec) string { return strings.Join(s.status(spec).Drift, "\n") }

func (s *server) cronUnits() []string {
	s.t.Helper()
	paths, err := filepath.Glob(s.at(unitDir + "/sp-cron-*"))
	if err != nil {
		s.t.Fatal(err)
	}
	for i, p := range paths {
		paths[i] = filepath.Base(p)
	}
	return paths
}

const secretCommand = `echo "100% $(id)" >> log; MARKER-OF-THE-COMMAND`

func TestCronApplyWritesScheduleAndUnitsButNoCommand(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.reset()
	s.mustApplyCron(spec, cronJob(t, 3, "*/5 * * * *", secretCommand, true), cronJob(t, 4, "@daily", "true", false), cronJob(t, 12, "@weekly", "true", true))

	user := spec.User.String()
	unit := func(id string) string { return "sp-cron-" + user + "-" + id + ".service" }
	want := "# Managed by simple-panel; changes are overwritten.\n" +
		"*/5 * * * * root /usr/bin/systemctl start --no-block " + unit("3") + "\n" +
		"@weekly root /usr/bin/systemctl start --no-block " + unit("12") + "\n"
	if got := s.read("/etc/cron.d/sp-" + user); got != want {
		t.Errorf("cron.d:\n%s\nwant\n%s", got, want)
	}
	golden(t, "cron.service", []byte(s.read(unitDir+"/"+unit("3"))))
	golden(t, "site.slice", []byte(s.read(unitDir+"/sp-site-"+user+".slice")))
	for path, content := range s.snapshot() {
		if strings.Contains(content, "MARKER") && path != "/etc/simple-panel/cron/"+user+"/3.json" && path != "/etc/simple-panel/cron/"+user+"/3.command" {
			t.Errorf("%s holds the command", path)
		}
	}
	var stored api.CronJob
	if err := json.Unmarshal([]byte(s.read("/etc/simple-panel/cron/"+user+"/3.json")), &stored); err != nil || stored != cronJob(t, 3, "*/5 * * * *", secretCommand, true) {
		t.Errorf("stored job %+v, %v", stored, err)
	}
	if got := s.read("/etc/simple-panel/cron/" + user + "/3.command"); got != secretCommand+"\n" {
		t.Errorf("the plain command file holds %q", got)
	}
	// What the unit starts, also once the program is gone.
	script := s.read("/etc/simple-panel/cron/run")
	for _, want := range []string{"#!/bin/sh\n", "/usr/bin/simple-panel cron-run", "/etc/simple-panel/cron/$user/$1.command", `/bin/bash -`, `c -- "$command"`} {
		if !strings.Contains(script, want) {
			t.Errorf("the script lacks %q:\n%s", want, script)
		}
	}
	for path, mode := range map[string]fs.FileMode{
		"/etc/simple-panel/cron/run":                    0o755,
		"/etc/simple-panel/cron/" + user + "/3.command": 0o640,
		"/etc/simple-panel/cron":                        fs.ModeDir | 0o711,
		"/etc/simple-panel/cron/" + user:                fs.ModeDir | 0o750,
		"/etc/simple-panel/cron/" + user + "/3.json":    0o640,
		"/etc/simple-panel/bin":                         fs.ModeDir | 0o711,
		"/etc/simple-panel/bin/" + user:                 fs.ModeDir | 0o750,
		"/etc/cron.d/sp-" + user:                        0o644,
		unitDir + "/" + unit("3"):                       0o644,
	} {
		info, err := os.Lstat(s.at(path))
		if err != nil || info.Mode() != mode {
			t.Errorf("%s: %v, %v, want %v", path, info, err, mode)
		}
	}
	if target, err := os.Readlink(s.at("/etc/simple-panel/bin/" + user + "/php")); target != "/usr/bin/php8.3" {
		t.Errorf("php is %q, %v", target, err)
	}
	if got := s.lines(); !slices.Equal(got, []string{systemctl + " daemon-reload"}) {
		t.Errorf("calls %q", got)
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}

	// The same again changes nothing, also after an interruption at any point.
	before := s.snapshot()
	os.Remove(s.at("/etc/cron.d/sp-" + user))
	os.Remove(s.at(unitDir + "/" + unit("12")))
	if state := s.status(spec); len(state.Drift) != 2 {
		t.Errorf("drift %q", state.Drift)
	}
	s.mustApplyCron(spec, cronJob(t, 3, "*/5 * * * *", secretCommand, true), cronJob(t, 4, "@daily", "true", false), cronJob(t, 12, "@weekly", "true", true))
	for path, content := range s.snapshot() {
		if before[path] != content {
			t.Errorf("%s differs after applying again", path)
		}
	}
	if s.read("/etc/cron.d/sp-"+user) != want {
		t.Error("cron.d was not restored")
	}
}

func TestCronApplyRemovesWhatIsGone(t *testing.T) {
	s := cronServer(t)
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	s.apply(spec)
	s.apply(other)
	s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true), cronJob(t, 2, "@daily", "true", true))
	s.mustApplyCron(other, cronJob(t, 3, "@daily", "true", true))
	user := spec.User.String()
	s.write("/var/www/a.test/.sp/cron/1.json", "{}")
	s.write("/var/www/a.test/.sp/cron/1.log", "x")
	s.reset()

	// Job 1 goes, job 2 gets another schedule.
	s.mustApplyCron(spec, cronJob(t, 2, "@hourly", "true", true))
	one, two := "sp-cron-"+user+"-1.service", "sp-cron-"+user+"-2.service"
	lines := s.lines()
	if !slices.Contains(lines, systemctl+" stop "+one) || slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "stop") && strings.Contains(l, two) }) {
		t.Errorf("a removed job is stopped and a changed one is not: %q", lines)
	}
	if got := s.files("/etc/simple-panel/cron/" + user); got != "2.command 2.json" {
		t.Errorf("records %q", got)
	}
	if got := s.files("/var/www/a.test/.sp/cron"); got != "" {
		t.Errorf("results %q", got)
	}
	if units := s.cronUnits(); slices.Contains(units, one) || !slices.Contains(units, two) {
		t.Errorf("units %q", units)
	}

	// The last one.
	s.mustApplyCron(spec)
	if got := s.files("/etc/simple-panel/cron/" + user); got != "-" {
		t.Errorf("records %q", got)
	}
	if ok, _ := s.exists("/etc/cron.d/sp-" + user); ok {
		t.Error("cron.d stayed")
	}
	for _, unit := range s.cronUnits() {
		if strings.Contains(unit, user) {
			t.Errorf("%s stayed", unit)
		}
	}
	// PHP of the site is in the slice as well.
	if ok, _ := s.exists(unitDir + "/sp-site-" + user + ".slice"); !ok || slices.ContainsFunc(s.lines(), func(l string) bool { return strings.Contains(l, ".slice") }) {
		t.Errorf("the slice of the site was touched: %q", s.lines())
	}
	s.mustApplyCron(spec)
	if got := s.files("/etc/simple-panel/cron/" + other.User.String()); got != "3.command 3.json" || len(s.cronUnits()) != 1 {
		t.Errorf("the other site has %q and the units %q", got, s.cronUnits())
	}
}

// The agent can stop at any moment while it deletes a job. Whatever is left must still be
// found, and nothing may take the job for one that the site has.
func TestCronDeletionThatWasCutOff(t *testing.T) {
	const records = "/etc/simple-panel/cron/"
	readOnly := func(s *server, dir string) (restore func()) {
		if err := os.Chmod(s.at(dir), 0o500); err != nil {
			t.Fatal(err)
		}
		return func() { os.Chmod(s.at(dir), 0o755) }
	}
	for name, cut := range map[string]func(s *server) (restore func()){
		"stop":          func(s *server) func() { s.fail["systemctl stop"] = "cut off"; return func() { clear(s.fail) } },
		"unit":          func(s *server) func() { return readOnly(s, unitDir) },
		"daemon-reload": func(s *server) func() { s.fail["daemon-reload"] = "cut off"; return func() { clear(s.fail) } },
	} {
		for _, others := range []bool{true, false} {
			for _, again := range []string{"the change", "the site"} {
				s := cronServer(t)
				spec := phpSite(t, "a.test")
				s.apply(spec)
				user := spec.User.String()
				gone, stays := cronJob(t, 3, "*/5 * * * *", secretCommand, true), cronJob(t, 4, "@daily", "true", true)
				var kept []api.CronJob
				want := "-"
				if others {
					kept, want = []api.CronJob{stays}, "4.command 4.json"
				}
				s.mustApplyCron(spec, append(slices.Clone(kept), gone)...)
				restore := cut(s)
				err := s.applyCron(spec, kept...)
				restore()
				if err == nil {
					t.Fatalf("%s: it was not cut off", name)
				}
				what := fmt.Sprintf("%s, others %v, then %s", name, others, again)
				if jobs, err := s.loadCronJobs(user); err != nil || !slices.Equal(jobs, kept) {
					t.Errorf("%s: jobs %+v, %v", what, jobs, err)
				}
				if drift := s.drift(spec); !strings.Contains(drift, "cron job 3") {
					t.Errorf("%s: nobody sees it: %q", what, drift)
				}
				if again == "the site" {
					s.apply(spec)
				} else {
					s.mustApplyCron(spec, kept...)
				}
				if got := s.files(records + user); got != want {
					t.Errorf("%s: records %q, want %q", what, got, want)
				}
				if units := s.cronUnits(); len(units) != len(kept) {
					t.Errorf("%s: units %q", what, units)
				}
				for path, content := range s.snapshot() {
					if strings.Contains(content, "MARKER") {
						t.Errorf("%s: %s has the command", what, path)
					}
				}
				if drift := s.drift(spec); drift != "" {
					t.Errorf("%s: still %q", what, drift)
				}
			}
		}
	}
}

// Earlier versions deleted the record first.
func TestCronFilesWithoutARecordAreFound(t *testing.T) {
	for _, jobs := range [][]api.CronJob{nil, {cronJob(t, 4, "@daily", "true", true)}} {
		s := cronServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		dir := "/etc/simple-panel/cron/" + spec.User.String()
		s.mustApplyCron(spec, append(slices.Clone(jobs), cronJob(t, 3, "@daily", secretCommand, true))...)
		for _, path := range []string{dir + "/3.json", unitDir + "/" + cronUnit(spec.User.String(), 3)} {
			if err := os.Remove(s.at(path)); err != nil {
				t.Fatal(err)
			}
		}
		if drift := s.drift(spec); !strings.Contains(drift, "cron job 3") {
			t.Errorf("nobody sees it: %q", drift)
		}
		s.apply(spec)
		if got := s.files(dir); strings.Contains(got, "3.") {
			t.Errorf("records %q", got)
		}
		if drift := s.drift(spec); drift != "" {
			t.Errorf("drift %q", drift)
		}
	}
}

func TestCronApplyRefuses(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.reset()
	good := cronJob(t, 1, "@daily", "true", true)
	bad := func(change func(*api.CronJob)) []api.CronJob {
		j := good
		change(&j)
		return []api.CronJob{j}
	}
	many := make([]api.CronJob, api.MaxCronJobs+1)
	for i := range many {
		many[i] = cronJob(t, int64(i+1), "@daily", "true", true)
	}
	other := phpSite(t, "b.test")
	for name, req := range map[string]api.CronApply{
		"a new line":      {Site: spec.Domain, User: spec.User, Jobs: bad(func(j *api.CronJob) { j.Command = "true\n* * * * * root id" })},
		"no command":      {Site: spec.Domain, User: spec.User, Jobs: bad(func(j *api.CronJob) { j.Command = "" })},
		"no ID":           {Site: spec.Domain, User: spec.User, Jobs: bad(func(j *api.CronJob) { j.ID = 0 })},
		"an ID twice":     {Site: spec.Domain, User: spec.User, Jobs: []api.CronJob{good, good}},
		"too many":        {Site: spec.Domain, User: spec.User, Jobs: many},
		"another's user":  {Site: spec.Domain, User: other.User, Jobs: []api.CronJob{good}},
		"no such site":    {Site: other.Domain, User: other.User, Jobs: []api.CronJob{good}},
		"a site too long": {Site: domain(t, strings.Repeat(strings.Repeat("a", 60)+".", 4)+"test"), User: spec.User},
	} {
		_, err := s.Agent.applyCron(t.Context(), req, func(string) {})
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeInvalid && reported.Code != rpc.CodeConflict {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(s.lines()) != 0 || len(s.cronUnits()) != 0 {
		t.Errorf("something happened: %q %q", s.lines(), s.cronUnits())
	}

	// Without cron on the server.
	if err := os.RemoveAll(s.at("/etc/cron.d")); err != nil {
		t.Fatal(err)
	}
	if err := s.applyCron(spec, good); err == nil || !strings.Contains(err.Error(), "cron is not installed") {
		t.Errorf("without cron: %v", err)
	}
}

func TestSiteApplyKeepsCronAndPHPRight(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
	user := spec.User.String()
	link := "/etc/simple-panel/bin/" + user + "/php"
	phpIs := func(want string) {
		t.Helper()
		if target, _ := os.Readlink(s.at(link)); target != want {
			t.Errorf("php is %q, want %q", target, want)
		}
	}
	phpIs("/usr/bin/php8.3")

	spec.PHP.Version, _ = ident.ParsePHPVersion("8.5")
	s.apply(spec)
	phpIs("/usr/bin/php8.5")

	// Disabled: nothing starts, and what runs is stopped.
	spec.Enabled = false
	s.reset()
	s.apply(spec)
	unit := "sp-cron-" + user + "-1.service"
	if ok, _ := s.exists("/etc/cron.d/sp-" + user); ok {
		t.Error("a disabled site has cron.d")
	}
	if !slices.Contains(s.lines(), systemctl+" stop "+unit) {
		t.Errorf("the job was not stopped: %q", s.lines())
	}
	if got := s.files("/etc/simple-panel/cron/" + user); got != "1.command 1.json" || !slices.Contains(s.cronUnits(), unit) {
		t.Errorf("the job was lost: %q %q", got, s.cronUnits())
	}
	if _, err := s.runCron(t.Context(), api.CronStart{Site: spec.Domain, ID: 1}, func(string) {}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("run on a disabled site: %v", err)
	}
	spec.Enabled = true
	s.apply(spec)
	if !strings.Contains(s.read("/etc/cron.d/sp-"+user), unit) {
		t.Error("the job does not come back")
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}

	// Without PHP there is no php of the site.
	spec.Kind, spec.PHP = api.KindStatic, nil
	s.apply(spec)
	if ok, _ := s.exists(link); ok {
		t.Error("php stayed")
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
}

func TestDeleteSiteRemovesCron(t *testing.T) {
	s := cronServer(t)
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	s.apply(spec)
	s.apply(other)
	s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
	s.mustApplyCron(other, cronJob(t, 2, "@daily", "true", true))
	s.reset()
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	user := spec.User.String()
	if !slices.Contains(s.lines(), systemctl+" stop sp-cron-"+user+"-1.service") {
		t.Errorf("the job was not stopped: %q", s.lines())
	}
	for _, path := range []string{"/etc/cron.d/sp-" + user, "/etc/simple-panel/cron/" + user, "/etc/simple-panel/bin/" + user, unitDir + "/sp-site-" + user + ".slice"} {
		if ok, _ := s.exists(path); ok {
			t.Errorf("%s stayed", path)
		}
	}
	if !slices.Contains(s.lines(), systemctl+" stop sp-site-"+user+".slice") {
		t.Errorf("the slice was not stopped: %q", s.lines())
	}
	if ok, _ := s.exists(unitDir + "/sp-site-" + other.User.String() + ".slice"); !ok {
		t.Error("the slice of the other site is gone")
	}
	if units := s.cronUnits(); len(units) != 1 || strings.Contains(strings.Join(units, " "), user) {
		t.Errorf("units %q", units)
	}
}

func TestCronRunNow(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", false))
	unit := "sp-cron-" + spec.User.String() + "-1.service"
	run := func(id int64) error {
		s.reset()
		_, err := s.runCron(t.Context(), api.CronStart{Site: spec.Domain, ID: id, Command: "true"}, func(string) {})
		return err
	}
	// Also a disabled job, to try it out.
	if err := run(1); err != nil || !slices.Equal(s.lines(), []string{systemctl + " start --no-block " + unit}) {
		t.Errorf("run: %q, %v", s.lines(), err)
	}
	// The page has another command than the server, because the change has failed.
	s.reset()
	if _, err := s.runCron(t.Context(), api.CronStart{Site: spec.Domain, ID: 1, Command: "false"}, func(string) {}); err == nil || !strings.Contains(err.Error(), "still has another command") || len(s.lines()) != 0 {
		t.Errorf("another command: %q, %v", s.lines(), err)
	}
	if err := run(2); err == nil || len(s.lines()) != 0 {
		t.Errorf("a job that does not exist: %q, %v", s.lines(), err)
	}
	s.states[unit] = "activating start"
	if err := run(1); err != nil || len(s.lines()) != 0 {
		t.Errorf("a running job: %q, %v", s.lines(), err)
	}
	delete(s.states, unit)
	delete(s.running, unit) // it has ended
	s.fail["start --no-block"] = "Unit is masked."
	if err := run(1); err == nil || !strings.Contains(err.Error(), "masked") {
		t.Errorf("a failing start: %v", err)
	}
}

func TestCronStatus(t *testing.T) {
	s := cronServer(t)
	s.now = func() time.Time { return time.Date(2026, 12, 23, 10, 0, 30, 0, time.UTC) }
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec,
		cronJob(t, 1, "*/5 * * * *", "true", true), cronJob(t, 2, "@daily", "true", false),
		cronJob(t, 3, "@daily", "true", true), cronJob(t, 4, "@daily", "true", true))
	user := spec.User.String()
	unit := func(id int) string { return "sp-cron-" + user + "-" + strconv.Itoa(id) + ".service" }
	s.write("/var/www/a.test/.sp/cron/1.json", `{"Start":"2026-12-23T09:55:00Z","End":"2026-12-23T09:55:02Z","ExitCode":3}`)
	s.write("/var/www/a.test/.sp/cron/1.log", "output of 1")
	// What a hostile site may write.
	s.write("/var/www/a.test/.sp/cron/2.json", `{"Start":"9999-01-01T00:00:00Z","End":"2026-12-23T09:00:00Z","ExitCode":-5,"Signal":100000,"Error":"`+strings.Repeat("x", 1000)+`\u001b"}`)
	s.write("/var/www/a.test/.sp/cron/3.json", `{`)
	s.write("/var/www/a.test/.sp/cron/4.json", `{"Error":"`+strings.Repeat("x", 1<<20)+`"}`)
	s.write("/var/www/a.test/.sp/cron/4.log", strings.Repeat("y", 1<<20))
	s.states[unit(1)] = "activating start"
	s.states[unit(3)] = "failed failed"
	s.reset()

	status, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status.Problem != "" || status.Zone == "" || len(status.Jobs) != 4 {
		t.Fatalf("%+v", status)
	}
	one, two, three, four := status.Jobs[0], status.Jobs[1], status.Jobs[2], status.Jobs[3]
	if !one.Running || one.Last == nil || one.Last.ExitCode != 3 || one.Next.IsZero() || one.Next.Minute()%5 != 0 {
		t.Errorf("job 1: %+v %+v", one, one.Last)
	}
	if l := two.Last; l == nil || !l.Start.IsZero() || l.ExitCode != 0 || l.Signal != 0 || len(l.Error) > 210 || strings.Contains(l.Error, "\x1b") || !two.Next.IsZero() {
		t.Errorf("job 2: %+v %+v", two, l)
	}
	if three.Last != nil || three.Running || !strings.Contains(three.Problem, unit(3)) {
		t.Errorf("job 3: %+v", three)
	}
	if four.Last != nil {
		t.Errorf("job 4: %+v", four.Last)
	}
	// Only the site reads its own files, with a limit.
	for _, c := range s.Calls() {
		if c.Path == "/usr/bin/simple-panel" && (c.As == nil || *c.As != (sysrun.Cred{UID: 20000, GID: 20000})) {
			t.Errorf("%v as %v", c.Args, c.As)
		}
	}

	out, err := s.cronOutput(t.Context(), api.CronRef{Site: spec.Domain, ID: 4}, nil)
	if err != nil || len(out.Output) != api.CronOutputLimit {
		t.Errorf("output of 4: %d bytes, %v", len(out.Output), err)
	}
	out, err = s.cronOutput(t.Context(), api.CronRef{Site: spec.Domain, ID: 1}, nil)
	if err != nil || string(out.Output) != "output of 1" || !out.Running || out.Zone == "" || !out.AllRead {
		t.Errorf("output of 1: %q %+v, %v", out.Output, out, err)
	}
	// Without the file there is no output. What the site has made unreadable is something else.
	log := s.at(filepath.Join("/var/www", spec.Domain.String(), api.CronLogFile(1, 0)))
	s.mustDo(errors.Join(os.Remove(log), os.Mkdir(log, 0o755)))
	if out, err = s.cronOutput(t.Context(), api.CronRef{Site: spec.Domain, ID: 1}, nil); err != nil || out.AllRead {
		t.Errorf("unreadable: %+v, %v", out, err)
	}
	s.mustDo(os.Remove(log))
	if out, err = s.cronOutput(t.Context(), api.CronRef{Site: spec.Domain, ID: 1}, nil); err != nil || !out.AllRead || len(out.Output) > 0 {
		t.Errorf("without the file: %+v, %v", out, err)
	}
	if _, err := s.cronOutput(t.Context(), api.CronRef{Site: spec.Domain, ID: 9}, nil); err == nil {
		t.Error("output of a job that does not exist")
	}

	delete(s.running, "cron.service")
	if status, err = s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil); err != nil || !strings.Contains(status.Problem, "cron daemon") {
		t.Errorf("without the daemon: %q, %v", status.Problem, err)
	}
}

// The time of the next start only counts as long as cron reads what the agent has written. Whatever differs is said, by what
// puts it right.
func TestCronStatusSaysWhichFilesAreOthers(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	jobs := []api.CronJob{cronJob(t, 1, "@daily", "true", true), overlapping(cronJob(t, 2, "@daily", "true", true))}
	s.mustApplyCron(spec, jobs...)
	status := func() api.CronStatus {
		t.Helper()
		status, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
		if err != nil || len(status.Jobs) != 2 || status.Jobs[0].Next.IsZero() || status.SiteEnabled == nil || !*status.SiteEnabled {
			t.Fatalf("%+v, %v", status, err)
		}
		return status
	}
	table, unit := cronTablePath(spec.User.String()), jobUnit{1, false}.path(spec.User.String())
	if got := status(); len(got.Drift)+len(got.Shared) > 0 {
		t.Errorf("all is well: %+v", got)
	}
	// The agent was killed before it has told cron.
	if err := os.Chtimes(s.at(table), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := status(); !slices.Equal(got.Drift, []string{table + " was written, and cron may not have seen that"}) || len(got.Shared) > 0 {
		t.Errorf("cron was not told: %+v", got)
	}
	s.mustApplyCron(spec, jobs...)
	off := spec
	off.Enabled = false
	s.apply(off)
	if got, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil); err != nil || got.SiteEnabled == nil || *got.SiteEnabled || len(got.Drift)+len(got.Shared) > 0 {
		t.Errorf("a disabled site: %+v, %v", got, err)
	}
	if got, err := s.cronStatus(t.Context(), api.SiteRef{Domain: domain(t, "none.test")}, nil); err != nil || got.SiteEnabled != nil {
		t.Errorf("no site: %+v, %v", got, err)
	}
	s.apply(spec)
	for path, want := range map[string]string{table: " was changed", unit: " was changed", cronScript: " was changed", cronStarter: " was changed"} {
		shared := path == cronScript || path == cronStarter
		for _, gone := range []bool{false, true} {
			if s.write(path, "# mine\n"); gone {
				s.mustRemove(path)
				want = " is missing"
			}
			got := status()
			has, not := got.Drift, got.Shared
			if shared {
				has, not = not, has
			}
			if !slices.Equal(has, []string{path + want}) || len(not) > 0 {
				t.Errorf("%s%s: %+v", path, want, got)
			}
			if shared {
				s.apply(spec)
			} else {
				s.mustApplyCron(spec, jobs...)
			}
			if got := status(); len(got.Drift)+len(got.Shared) > 0 {
				t.Errorf("%s%s, applied again: %+v", path, want, got)
			}
		}
	}
}

// A job that was due twice and has left no trace is said to, but only if everything about that is known.
func TestACronJobThatWasDueAndHasNotRun(t *testing.T) {
	at := func(text string) time.Time {
		t.Helper()
		when, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		return when
	}
	const none = "0001-01-01T00:00:00Z"
	for name, tt := range map[string]struct {
		schedule           string
		overlap            bool
		cron, written, now string // since when cron runs, when the jobs were written, and the time
		run                string // the record of the last one
		missed, before     string
		zone               string
		unknown, disabled  bool
		change             func(s *server)
	}{
		"in time": {schedule: "@daily", run: `{"Start":"2026-12-23T00:00:01Z","End":"2026-12-23T00:00:09Z"}`, missed: none},
		"running, may overlap": {schedule: "0 * * * *", overlap: true, run: `{"Start":"2026-12-23T01:00:01Z"}`, missed: "2026-12-23T02:00:00Z", change: func(s *server) {
			s.states[cronSlot(phpSite(t, "a.test").User.String(), 1, 1)] = "activating start"
		}},
		"begins, may overlap": {schedule: "0 * * * *", overlap: true, run: `{"Start":"2026-12-23T01:00:01Z","End":"2026-12-23T01:00:09Z"}`, missed: none, change: func(s *server) {
			s.states[cronSlot(phpSite(t, "a.test").User.String(), 1, 1)] = "activating start"
		}},
		"applied since":      {schedule: "@daily", written: "2026-12-23T08:00:00Z", run: `{"Start":"2025-01-23T00:00:01Z","End":"2025-01-23T00:00:09Z"}`, missed: none, before: "2025-01-24T00:00:00Z"},
		"applied since, due": {schedule: "0 * * * *", written: "2026-12-23T05:30:00Z", run: `{"Start":"2026-12-23T01:00:01Z","End":"2026-12-23T01:00:09Z"}`, missed: "2026-12-23T06:00:00Z", before: "2026-12-23T02:00:00Z"},
		"one since then":     {schedule: "@daily", written: "2026-12-22T12:00:00Z", run: `{"Start":"2026-12-22T00:00:01Z","End":"2026-12-22T00:00:09Z"}`, missed: none},
		"left out before": {schedule: "0 * * * *", overlap: true, written: "2026-12-23T09:30:00Z", run: `{"Start":"2026-12-23T08:00:01Z","End":"2026-12-23T08:00:09Z"}`, missed: none, change: func(s *server) {
			s.write(skippedPath(phpSite(t, "a.test").User.String(), 1), strconv.FormatInt(at("2026-12-23T09:00:00Z").Unix(), 10))
		}},
		"applied right now": {schedule: "@daily", now: "2026-12-23T00:00:30Z", written: "2026-12-23T00:00:20Z", run: `{"Start":"2026-12-22T00:00:01Z","End":"2026-12-22T00:00:09Z"}`, missed: none},
		"disabled":          {schedule: "0 * * * *", missed: none, disabled: true},
		"a disabled site": {schedule: "0 * * * *", missed: none, change: func(s *server) {
			off := phpSite(t, "a.test")
			off.Enabled = false
			s.apply(off)
			old := at("2026-12-01T00:10:00Z")
			if err := os.Chtimes(s.at(filepath.Join(cronRecords(off.User.String()), "1.json")), old, old); err != nil {
				t.Fatal(err)
			}
		}},
		"in Santiago":       {schedule: "30 20 * * *", zone: "America/Santiago", cron: "2026-09-01T00:00:00Z", written: "2026-09-01T00:00:00Z", now: "2026-09-06T02:45:00Z", run: `{"Start":"2026-09-05T00:30:01Z","End":"2026-09-06T02:20:00Z"}`, missed: none},
		"in Warsaw":         {schedule: "@daily", zone: "Europe/Warsaw", missed: "2026-12-01T23:00:00Z"},
		"one start":         {schedule: "@daily", run: `{"Start":"2026-12-22T00:00:01Z","End":"2026-12-22T00:00:09Z"}`, missed: none},
		"two starts":        {schedule: "@daily", run: `{"Start":"2026-12-21T00:00:01Z","End":"2026-12-21T00:00:09Z"}`, missed: "2026-12-22T00:00:00Z"},
		"a moment ago":      {schedule: "@daily", now: "2026-12-23T00:01:30Z", run: `{"Start":"2026-12-21T00:00:01Z","End":"2026-12-21T00:00:09Z"}`, missed: none},
		"no record":         {schedule: "0 * * * *", missed: "2026-12-01T01:00:00Z"},
		"cron is new":       {schedule: "0 * * * *", cron: "2026-12-23T08:30:00Z", missed: none},
		"cron is newer":     {schedule: "0 * * * *", cron: "2026-12-23T07:30:00Z", missed: "2026-12-23T08:00:00Z"},
		"the job is new":    {schedule: "0 * * * *", written: "2026-12-23T08:30:00Z", missed: none},
		"cron, not known":   {schedule: "@daily", cron: "-", missed: none, unknown: true},
		"cut off":           {schedule: "@daily", run: `{"Start":"2026-12-02T00:00:01Z"}`, missed: none, unknown: true},
		"a long run":        {schedule: "0 * * * *", run: `{"Start":"2026-12-23T01:00:01Z","End":"2026-12-23T08:10:00Z"}`, missed: none},
		"long, may overlap": {schedule: "0 * * * *", overlap: true, run: `{"Start":"2026-12-23T01:00:01Z","End":"2026-12-23T08:10:00Z"}`, missed: "2026-12-23T02:00:00Z"},
		"cron, stopped":     {schedule: "@daily", missed: none, unknown: true, change: func(s *server) { delete(s.running, "cron.service") }},
		"no zone":           {schedule: "@daily", missed: none, unknown: true, change: func(s *server) { s.mustRemove("/etc/localtime") }},
		"left out": {schedule: "0 * * * *", overlap: true, missed: none, change: func(s *server) {
			s.write(skippedPath(phpSite(t, "a.test").User.String(), 1), strconv.FormatInt(at("2026-12-23T09:00:00Z").Unix(), 10))
		}},
		"runs": {schedule: "@daily", run: `{"Start":"2026-12-02T00:00:01Z"}`, missed: none, change: func(s *server) {
			s.states[cronUnit(phpSite(t, "a.test").User.String(), 1)] = "activating start"
		}},
		"never due": {schedule: "0 0 30 2 *", missed: none},
	} {
		s := cronServer(t)
		now, cron, written := at("2026-12-23T09:59:00Z"), "@"+strconv.FormatInt(at("2026-12-01T00:10:00Z").Unix(), 10), at("2026-12-01T00:10:00Z")
		if tt.now != "" {
			now = at(tt.now)
		}
		if tt.cron == "-" {
			cron = ""
		} else if tt.cron != "" {
			cron = "@" + strconv.FormatInt(at(tt.cron).Unix(), 10)
		}
		if tt.written != "" {
			written = at(tt.written)
		}
		s.now = func() time.Time { return now }
		spec := phpSite(t, "a.test")
		s.apply(spec)
		job, slot := cronJob(t, 1, tt.schedule, "true", !tt.disabled), 0
		if job.Overlap = tt.overlap; tt.overlap {
			slot = 1
		}
		s.mustApplyCron(spec, job)
		if err := os.Chtimes(s.at(filepath.Join(cronRecords(spec.User.String()), "1.json")), written, written); err != nil {
			t.Fatal(err)
		}
		s.shown["cron.service"] = "ActiveEnterTimestamp=" + cron + "\n"
		if tt.run != "" {
			s.write("/var/www/a.test/"+api.CronRunFile(1, slot), tt.run)
		}
		if tt.zone != "" {
			s.mustRemove("/etc/localtime")
			if err := os.Symlink("/usr/share/zoneinfo/"+tt.zone, s.at("/etc/localtime")); err != nil {
				t.Fatal(err)
			}
		}
		if tt.change != nil {
			tt.change(s)
		}
		if tt.before == "" {
			tt.before = none
		}
		status, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
		if err != nil || len(status.Jobs) != 1 {
			t.Fatalf("%s: %+v, %v", name, status, err)
		}
		if got := status.Jobs[0]; !got.Missed.Equal(at(tt.missed)) || !got.Before.Equal(at(tt.before)) || got.Looked == tt.unknown {
			t.Errorf("%s: missed %v, before %v, looked %v", name, got.Missed, got.Before, got.Looked)
		}
	}
}

// On the night in which the clocks go forward, there is no 02:30. When cron starts such a job then is not known, so no time is said.
func TestTheNextStartOnADayOnWhichTheClocksChange(t *testing.T) {
	s := cronServer(t)
	s.mustRemove("/etc/localtime")
	if err := os.Symlink("/usr/share/zoneinfo/Europe/Warsaw", s.at("/etc/localtime")); err != nil {
		t.Fatal(err)
	}
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "30 2 * * *", "true", true), cronJob(t, 2, "0 20 28 * *", "true", true), cronJob(t, 3, "0 0 30 2 *", "true", true))
	for now, want := range map[time.Time][]time.Time{
		time.Date(2026, 3, 27, 12, 0, 0, 0, time.UTC): {time.Date(2026, 3, 28, 1, 30, 0, 0, time.UTC), time.Date(2026, 3, 28, 19, 0, 0, 0, time.UTC), {}},
		time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC): {{}, time.Date(2026, 3, 28, 19, 0, 0, 0, time.UTC), {}},
		time.Date(2026, 3, 29, 12, 0, 0, 0, time.UTC): {time.Date(2026, 3, 30, 0, 30, 0, 0, time.UTC), time.Date(2026, 4, 28, 18, 0, 0, 0, time.UTC), {}},
	} {
		s.now = func() time.Time { return now }
		status, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
		if err != nil || len(status.Jobs) != len(want) {
			t.Fatalf("%v: %+v, %v", now, status, err)
		}
		for i, job := range status.Jobs {
			if !job.Next.Equal(want[i]) {
				t.Errorf("%v, job %d: next %v, want %v", now, job.ID, job.Next, want[i])
			}
		}
	}
}

// Upgrades of packages restart what runs replaced files. A job is not one of
// these: it ends by itself and starts again with the new files.
func TestRefreshLeavesCronJobsAlone(t *testing.T) {
	s := upgraded(t)
	s.write(unitDir+"/sp-cron-a-1.service", "[Service]\nExecStart=/usr/bin/simple-panel cron-run 1\n")
	s.write(unitDir+"/sp-cron-a.slice", "[Slice]\n")
	s.process("sp-cron-a-1.service", 21, "r-xp /usr/bin/php8.3 (deleted)")
	did, reported := s.refresh()
	if len(restarts(did)) != 0 || strings.Contains(strings.Join(append(did, reported...), " "), "sp-cron") {
		t.Errorf("did %q, reported %q", did, reported)
	}
}

// cron must not start a job any more while it is being stopped, so its line goes
// first. The lines of the others stay.
func TestCronApplyTakesRemovedJobsOutOfTheTableFirst(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	one, two := cronJob(t, 1, "* * * * *", "true", true), cronJob(t, 2, "* * * * *", "true", true)
	s.mustApplyCron(spec, one, two)
	user := spec.User.String()
	unit := func(id int) string { return "sp-cron-" + user + "-" + strconv.Itoa(id) + ".service" }
	table := "/etc/cron.d/sp-" + user
	stops := 0
	s.before = func(line string) {
		if strings.Contains(line, "systemctl stop") {
			stops++
			if got := s.read(table); strings.Contains(got, unit(1)) || !strings.Contains(got, unit(2)) {
				t.Errorf("the table while job 1 is stopped:\n%s", got)
			}
		}
	}
	// A new job comes at the same time: its unit does not exist yet.
	s.mustApplyCron(spec, two, cronJob(t, 3, "* * * * *", "true", true))
	if stops != 1 || !strings.Contains(s.read(table), unit(3)) {
		t.Errorf("%d stops, table:\n%s", stops, s.read(table))
	}
}

// A start that was under way cancels the stop.
func TestCronApplyRepeatsACancelledStop(t *testing.T) {
	for _, tt := range []struct {
		stderr string
		times  int // that the stop fails
		ok     bool
		stops  int
	}{
		{"Job for x.service canceled.", 1, true, 2},
		{"Job for x.service canceled.", 2, false, 2},
		{"Access denied", 1, false, 1},
	} {
		s := cronServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
		key, stops := "systemctl stop sp-cron-", 0
		s.before = func(line string) {
			if strings.Contains(line, key) {
				if stops++; stops <= tt.times {
					s.fail[key] = tt.stderr
				} else {
					delete(s.fail, key)
				}
			}
		}
		if err := s.applyCron(spec); (err == nil) != tt.ok || stops != tt.stops {
			t.Errorf("%q %d times: %d stops, %v", tt.stderr, tt.times, stops, err)
		}
	}
}

// The site can hold up what runs as it, so the clean-up of its directory has one
// limit for all jobs together.
func TestCronCleanUpHasOneTimeLimit(t *testing.T) {
	old := cronCleanUpLimit
	cronCleanUpLimit = 100 * time.Millisecond
	t.Cleanup(func() { cronCleanUpLimit = old })
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	var jobs []api.CronJob
	for i := range 20 {
		jobs = append(jobs, cronJob(t, int64(i+1), "@daily", "true", true))
	}
	s.mustApplyCron(spec, jobs...)
	s.hang = func(line string) bool { return strings.Contains(line, "fsop remove") }
	synctest.Test(t, func(t *testing.T) { // with a clock that only runs while everybody waits
		start := time.Now()
		s.mustApplyCron(spec)
		if took := time.Since(start); took < cronCleanUpLimit || took > 2*cronCleanUpLimit {
			t.Errorf("the clean-up took %v", took)
		}
	})
	if got := s.files("/etc/simple-panel/cron/" + spec.User.String()); got != "-" {
		t.Errorf("records %q", got)
	}
}

func TestSiteSliceHoldsPHPAndJobs(t *testing.T) {
	s := cronServer(t)
	spec, static := phpSite(t, "a.test"), staticSite(t, "b.test")
	s.apply(spec)
	s.apply(static)
	user := spec.User.String()
	slice := unitDir + "/sp-site-" + user + ".slice"
	service := unitDir + "/sp-fpm-" + user + ".service"
	for _, path := range []string{slice, service} {
		if ok, _ := s.exists(path); !ok {
			t.Fatalf("%s is missing", path)
		}
	}
	if !strings.Contains(s.read(service), "\nSlice=sp-site-"+user+".slice\n") {
		t.Errorf("PHP is not in the slice:\n%s", s.read(service))
	}
	if ok, _ := s.exists(unitDir + "/sp-site-" + static.User.String() + ".slice"); ok {
		t.Error("a site that runs nothing has a slice")
	}
	s.mustApplyCron(static, cronJob(t, 1, "@daily", "true", true))
	if ok, _ := s.exists(unitDir + "/sp-site-" + static.User.String() + ".slice"); !ok {
		t.Error("the jobs of a static site have no slice")
	}

	// A site from before moves into it when it is applied, with one restart.
	s.write(service, strings.Replace(s.read(service), "Slice=sp-site-"+user+".slice\n", "", 1))
	if err := os.Remove(s.at(slice)); err != nil {
		t.Fatal(err)
	}
	s.reset()
	s.apply(spec)
	lines := strings.Join(s.lines(), "\n")
	if strings.Count(lines, "restart sp-fpm-"+user+".service") != 1 || !strings.Contains(lines, "daemon-reload") {
		t.Errorf("calls:\n%s", lines)
	}
	if state := s.status(spec); len(state.Drift) > 0 {
		t.Errorf("drift %q", state.Drift)
	}
	s.reset()
	s.apply(spec)
	if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "restart sp-fpm-") {
		t.Errorf("restarted again:\n%s", lines)
	}
}

// A site that an earlier version has applied gets jobs without being applied again.
func TestCronApplyMovesPHPIntoTheSlice(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	user := spec.User.String()
	slice, service, unit := slicePath(user), servicePath(user), fpmUnit(user)+".service"
	current := s.read(service)
	outside := strings.Replace(current, "Slice=sp-site-"+user+".slice\n", "", 1)
	earlier := func() {
		s.writeAsPanel(service, outside)
		if err := os.Remove(s.at(slice)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		s.shown[unit] = "ControlGroup=/system.slice/" + unit + "\n"
		s.reset()
	}
	table := "/etc/cron.d/sp-" + user
	job := cronJob(t, 1, "* * * * *", "true", true)
	restart := systemctl + " restart " + unit

	earlier()
	s.before = func(line string) {
		if line == restart {
			if ok, _ := s.exists(table); ok {
				t.Error("jobs could start before PHP shares their limits")
			}
			s.shown[unit] = "ControlGroup=/sp.slice/sp-site.slice/sp-site-" + user + ".slice/" + unit + "\n"
		}
	}
	s.mustApplyCron(spec, job)
	if s.read(service) != current || !slices.Contains(s.lines(), restart) {
		t.Errorf("PHP is not in the slice: %q\n%s", s.lines(), s.read(service))
	}
	if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("state %+v", state)
	}
	s.before = nil
	// Only once.
	s.reset()
	s.mustApplyCron(spec, job, cronJob(t, 2, "@daily", "true", true))
	if slices.Contains(s.lines(), restart) {
		t.Errorf("restarted again: %q", s.lines())
	}

	// The file is right, but the process was not restarted since.
	s.shown[unit] = "ControlGroup=/system.slice/" + unit + "\n"
	s.reset()
	s.mustApplyCron(spec, job)
	if !slices.Contains(s.lines(), restart) {
		t.Errorf("the process stays outside: %q", s.lines())
	}

	// If PHP does not start with it, everything stays, and no job starts.
	s.mustApplyCron(spec)
	for _, failing := range []string{"--test", "restart " + unit} {
		earlier()
		s.fail[failing] = "no"
		err := s.applyCron(spec, job)
		delete(s.fail, failing)
		if err == nil || !strings.Contains(err.Error(), "PHP-FPM") {
			t.Errorf("%s: %v", failing, err)
		}
		if ok, _ := s.exists(table); ok || s.read(service) != outside {
			t.Errorf("%s: a table is there: %v, the service:\n%s", failing, ok, s.read(service))
		}
	}

	// Without jobs there is nothing to share, and a disabled site has no PHP.
	earlier()
	s.mustApplyCron(spec)
	if slices.Contains(s.lines(), restart) {
		t.Errorf("without jobs: %q", s.lines())
	}
}

// "start --no-block" returns before systemd has begun with it.
func TestCronJobThatIsAboutToStart(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
	unit := cronUnit(spec.User.String(), 1)
	ref := api.CronRef{Site: spec.Domain, ID: 1}
	for shown, want := range map[string]bool{"": false, "Job=0\n": false, "Job=\n": false, "Job=417\n": true} {
		s.shown[unit] = shown
		out, err := s.cronOutput(t.Context(), ref, nil)
		if err != nil || out.Running != want {
			t.Errorf("%q: running %v, %v", shown, out.Running, err)
		}
	}
	s.shown[unit] = "Job=417\n"
	s.reset()
	if _, err := s.runCron(t.Context(), api.CronStart{Site: spec.Domain, ID: 1, Command: "true"}, func(string) {}); err != nil || len(s.lines()) != 0 {
		t.Errorf("started twice: %q, %v", s.lines(), err)
	}
	if _, err := s.stopCron(t.Context(), ref, func(string) {}); err != nil || !slices.Equal(s.lines(), []string{systemctl + " stop " + unit}) {
		t.Errorf("stop: %q, %v", s.lines(), err)
	}
}

func TestCronStop(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "* * * * *", "true", true))
	unit := "sp-cron-" + spec.User.String() + "-1.service"
	stop := func(id int64) error {
		s.reset()
		_, err := s.stopCron(t.Context(), api.CronRef{Site: spec.Domain, ID: id}, func(string) {})
		return err
	}
	if err := stop(1); err != nil || len(s.lines()) != 0 {
		t.Errorf("a job that does not run: %q, %v", s.lines(), err)
	}
	s.states[unit] = "activating start"
	if err := stop(1); err != nil || !slices.Equal(s.lines(), []string{systemctl + " stop " + unit}) {
		t.Errorf("stop: %q, %v", s.lines(), err)
	}
	if !strings.Contains(s.read("/etc/cron.d/sp-"+spec.User.String()), unit) {
		t.Error("the job was unscheduled")
	}
	if err := stop(2); err == nil || len(s.lines()) != 0 {
		t.Errorf("a job that does not exist: %q, %v", s.lines(), err)
	}
}

func TestCronTimeZone(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "0 12 1 6 *", "true", true))
	check := func(what, zone string) {
		t.Helper()
		status, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
		if err != nil || status.Zone != zone || status.Jobs[0].Next.IsZero() != (zone == "") {
			t.Errorf("%s: zone %q, next %v, %v", what, status.Zone, status.Jobs[0].Next, err)
		}
	}
	check("a link", "UTC")
	localtime := s.at("/etc/localtime")
	if err := os.Remove(localtime); err != nil {
		t.Fatal(err)
	}
	check("nothing", "")
	s.write("/etc/localtime", "rules of Warsaw")
	check("a copy without a name", "")
	s.write("/etc/timezone", "Europe/Warsaw\n")
	check("a name that does not fit", "")
	s.write("/usr/share/zoneinfo/Europe/Warsaw", "rules of Warsaw")
	check("a copy with its name", "Europe/Warsaw")
}

// After a purge and a new installation the panel knows nothing about the jobs that still run.
func TestJobsThatThePanelDoesNotKnowStay(t *testing.T) {
	s := cronServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "@daily", "backup", true), cronJob(t, 2, "@weekly", "report", false))
	apply := func(req api.CronApply) string {
		t.Helper()
		var log []string
		req.Site, req.User = spec.Domain, spec.User
		if _, err := s.Agent.applyCron(t.Context(), req, func(m string) { log = append(log, m) }); err != nil {
			t.Fatal(err)
		}
		return strings.Join(log, "\n")
	}
	list := func() string {
		t.Helper()
		state, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var jobs []string
		for _, job := range state.Jobs {
			jobs = append(jobs, fmt.Sprintf("%d %s %s %v", job.ID, job.Schedule, job.Command, job.Enabled))
		}
		return strings.Join(jobs, ", ")
	}
	log := apply(api.CronApply{Jobs: []api.CronJob{cronJob(t, 90, "@hourly", "new", true)}, Remove: []int64{}})
	if got := list(); got != "1 @daily backup true, 2 @weekly report false, 90 @hourly new true" || !strings.Contains(log, "Keeping 2 more") {
		t.Errorf("jobs %q\n%s", got, log)
	}
	if table := s.read(cronTablePath(spec.User.String())); !strings.Contains(table, cronUnit(spec.User.String(), 1)) || !strings.Contains(table, cronUnit(spec.User.String(), 90)) {
		t.Errorf("table of cron:\n%s", table)
	}
	if drift := s.status(spec).Drift; len(drift) > 0 {
		t.Errorf("drift %q", drift)
	}
	if log := apply(api.CronApply{Remove: []int64{90, 1, 7}}); list() != "2 @weekly report false" || !strings.Contains(log, "Keeping 1 more") {
		t.Errorf("jobs %q\n%s", list(), log)
	}
	if log := apply(api.CronApply{Remove: []int64{2}}); list() != "" || strings.Contains(log, "Keeping") || s.files(cronRecords(spec.User.String())) != "-" {
		t.Errorf("jobs %q\n%s", list(), log)
	}
}
