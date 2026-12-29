package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func overlapping(job api.CronJob) api.CronJob {
	job.Overlap = true
	return job
}

// cronRuns returns the units of cron jobs that run.
func (s *server) cronRuns() (units []string) {
	for unit, runs := range s.running {
		if runs && strings.HasPrefix(unit, "sp-cron-") && strings.HasSuffix(unit, ".service") {
			units = append(units, unit)
		}
	}
	slices.Sort(units)
	return units
}

const cronResults = "/var/www/a.test/" + api.CronResultDir

func TestCronOverlapUnits(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 3, "@daily", "true", true))
	if ok, _ := s.exists(cronStarter); ok {
		t.Error("the starter is there without a job that needs it")
	}
	plain := s.read(unitDir + "/" + cronUnit(spec.User.String(), 3))
	s.reset()
	s.mustApplyCron(spec, cronJob(t, 3, "@daily", "true", true), overlapping(cronJob(t, 4, "* * * * *", secretCommand, true)), overlapping(cronJob(t, 5, "@daily", "true", false)))

	user := spec.User.String()
	want := "# Managed by simple-panel; changes are overwritten.\n" +
		"@daily root /usr/bin/systemctl start --no-block sp-cron-" + user + "-3.service\n" +
		"* * * * * root /etc/simple-panel/cron/start sp-cron-" + user + "-4\n"
	if got := s.read(cronTablePath(user)); got != want {
		t.Errorf("cron.d:\n%s\nwant\n%s", got, want)
	}
	if got, want := strings.Join(s.cronUnits(), " "), fmt.Sprintf("sp-cron-%[1]s-3.service sp-cron-%[1]s-4@.service sp-cron-%[1]s-5@.service", user); got != want {
		t.Errorf("units %q, want %q", got, want)
	}
	golden(t, "cron-overlap.service", []byte(s.read(unitDir+"/sp-cron-"+user+"-4@.service")))
	if s.read(unitDir+"/"+cronUnit(user, 3)) != plain {
		t.Error("the unit of the job that does not overlap has changed")
	}
	if info, err := os.Stat(s.at(cronStarter)); err != nil || info.Mode() != 0o700 {
		t.Errorf("the starter: %v, %v", info, err)
	}
	for path, content := range s.snapshot() {
		if strings.Contains(content, "MARKER") && !strings.HasPrefix(path, "/etc/simple-panel/cron/"+user+"/4.") {
			t.Errorf("%s holds the command", path)
		}
	}
	if got := s.lines(); !slices.Equal(got, []string{systemctl + " daemon-reload"}) {
		t.Errorf("calls %q", got)
	}
	if drift := s.drift(spec); drift != "" {
		t.Errorf("drift %q", drift)
	}
	if jobs, err := s.loadCronJobs(user); err != nil || len(jobs) != 3 || jobs[0].Overlap || !jobs[1].Overlap || !jobs[2].Overlap {
		t.Errorf("jobs %+v, %v", jobs, err)
	}
	before := s.snapshot()
	s.mustApplyCron(spec, cronJob(t, 3, "@daily", "true", true), overlapping(cronJob(t, 4, "* * * * *", secretCommand, true)), overlapping(cronJob(t, 5, "@daily", "true", false)))
	for path, content := range s.snapshot() {
		if before[path] != content {
			t.Errorf("%s differs after applying again", path)
		}
	}
	// It is a file from a template like the others, so the page says that somebody has changed it.
	s.write(cronStarter, "#!/bin/sh\n# mine\n")
	if state := s.status(spec); !slices.Contains(state.ByHand, cronStarter) {
		t.Errorf("a changed starter: %+v", state)
	}
}

// switchScene is a site with a job of one kind with runs and results, and a second job that nobody
// touches.
type switchScene struct {
	*server
	spec       api.SiteSpec
	job, other api.CronJob
}

func newSwitchScene(t *testing.T, overlap bool) switchScene {
	t.Helper()
	s := cronServer(t)
	scene := switchScene{server: s, spec: phpSite(t, "a.test"), job: cronJob(t, 5, "* * * * *", "work", true), other: overlapping(cronJob(t, 51, "* * * * *", "other", true))}
	scene.job.Overlap = overlap
	s.apply(scene.spec)
	s.mustApplyCron(scene.spec, scene.job, scene.other)
	user := scene.spec.User.String()
	unit := jobUnit{5, overlap}
	runs := []string{cronUnit(user, 5)}
	if overlap {
		runs = []string{cronSlot(user, 5, 1), cronSlot(user, 5, 2), cronSlot(user, 5, 10)}
		s.states[cronSlot(user, 5, 4)] = "failed failed"
		s.write(skippedPath(user, 5), "1790000000\n")
	}
	for _, run := range append(runs, cronSlot(user, 51, 1)) {
		s.running[run] = true
	}
	s.write(skippedPath(user, 51), "1790000000\n")
	// The second is from before an earlier change, as far as the site has kept it.
	for _, path := range slices.Concat(unit.results(), jobUnit{5, !overlap}.results(), jobUnit{51, true}.results()) {
		s.write("/var/www/a.test/"+path, `{"Start":"2026-12-23T09:55:00Z","End":"2026-12-23T09:55:02Z"}`)
	}
	return scene
}

// clean checks that nothing is left of the kind that the job had.
func (s switchScene) clean(what string) {
	s.t.Helper()
	user := s.spec.User.String()
	now := jobUnit{5, s.job.Overlap}
	units := []string{filepath.Base(now.path(user)), "sp-cron-" + user + "-51@.service"}
	slices.Sort(units)
	if got := s.cronUnits(); !slices.Equal(got, units) {
		s.t.Errorf("%s: units %q, want %q", what, got, units)
	}
	if runs := s.cronRuns(); !slices.Equal(runs, []string{cronSlot(user, 51, 1)}) {
		s.t.Errorf("%s: runs %q", what, runs)
	}
	for unit := range s.states {
		if strings.HasPrefix(unit, "sp-cron-") {
			s.t.Errorf("%s: systemd still knows %s", what, unit)
		}
	}
	for name := range strings.FieldsSeq(s.files(cronResults)) {
		if !strings.HasPrefix(name, "51@") {
			s.t.Errorf("%s: the result %s is left", what, name)
		}
	}
	if got := s.files(cronRecords(user)); got != "5.command 5.json 51.command 51.json 51.skipped" {
		s.t.Errorf("%s: records %q", what, got)
	}
	table := s.read(cronTablePath(user))
	if strings.Count(table, "\n") != 3 || !strings.Contains(table, " "+now.inTable(user)+"\n") || !strings.Contains(table, " "+jobUnit{51, true}.inTable(user)+"\n") {
		s.t.Errorf("%s: table\n%s", what, table)
	}
	if drift := s.drift(s.spec); drift != "" {
		s.t.Errorf("%s: drift %q", what, drift)
	}
	status, err := s.cronStatus(s.t.Context(), api.SiteRef{Domain: s.spec.Domain}, nil)
	if err != nil || len(status.Jobs) != 2 {
		s.t.Fatalf("%s: %+v, %v", what, status, err)
	}
	if job := status.Jobs[0]; job.Last != nil || job.Running || job.Runs != 0 || !job.Skipped.IsZero() || job.Problem != "" || job.Overlap != s.job.Overlap {
		s.t.Errorf("%s: something of before is shown as the present state: %+v", what, job)
	}
	if other := status.Jobs[1]; other.Last == nil || other.Runs != 1 || other.Skipped.IsZero() {
		s.t.Errorf("%s: the other job has lost something: %+v", what, other)
	}
}

func TestCronOverlapCanBeSwitched(t *testing.T) {
	for _, overlap := range []bool{true, false} {
		what := fmt.Sprintf("to %v", overlap)
		s := newSwitchScene(t, !overlap)
		user := s.spec.User.String()
		stops := 0
		s.before = func(line string) {
			if strings.Contains(line, "systemctl stop") {
				stops++
				if table := s.read(cronTablePath(user)); strings.Contains(table, "-5\n") || strings.Contains(table, "-5 ") || strings.Contains(table, "-5.service") || !strings.Contains(table, "-51\n") {
					t.Errorf("%s: the table while the runs are stopped:\n%s", what, table)
				}
			}
		}
		// Somebody has written something behind the commands.
		s.write(cronTablePath(user), strings.ReplaceAll(s.read(cronTablePath(user)), "-5\n", "-5 >/dev/null\n"))
		s.job.Overlap = overlap
		s.mustApplyCron(s.spec, s.job, s.other)
		if stops != 1 {
			t.Errorf("%s: %d stops", what, stops)
		}
		s.clean(what)
		// Any other change of it leaves its runs alone.
		run := cronUnit(user, 5)
		if overlap {
			run = cronSlot(user, 5, 3)
		}
		s.running[run] = true
		s.job.Command, s.job.Enabled = "something else", false
		s.mustApplyCron(s.spec, s.job, s.other)
		if stops != 1 || !s.running[run] {
			t.Errorf("%s: another change ends the runs", what)
		}
	}
}

// The agent can be killed at any moment while it switches a job.
func TestASwitchOfOverlapThatWasCutOff(t *testing.T) {
	readOnly := func(dir string) func(s *server) func() {
		return func(s *server) func() {
			if err := os.Chmod(s.at(dir), 0o500); err != nil {
				t.Fatal(err)
			}
			return func() { os.Chmod(s.at(dir), 0o755) }
		}
	}
	failing := func(key string) func(s *server) func() {
		return func(s *server) func() { s.fail[key] = "cut off"; return func() { clear(s.fail) } }
	}
	for name, cut := range map[string]func(s *server) (restore func()){
		"stop":          failing("systemctl stop"),
		"unit":          readOnly(unitDir),
		"daemon-reload": failing("daemon-reload"),
		"table":         readOnly(crontabDir),
	} {
		for _, overlap := range []bool{true, false} {
			for _, then := range []string{"the change again", "the site, then the change", "the change taken back"} {
				what := fmt.Sprintf("%s, to %v, %s", name, overlap, then)
				s := newSwitchScene(t, !overlap)
				restore := cut(s.server)
				s.job.Overlap = overlap
				err := s.applyCron(s.spec, s.job, s.other)
				restore()
				if err == nil {
					t.Fatalf("%s: it was not cut off", what)
				}
				switch then {
				case "the site, then the change":
					s.apply(s.spec)
					if drift := s.drift(s.spec); drift != "" {
						t.Errorf("%s: after applying the site %q", what, drift)
					}
				case "the change taken back":
					s.mustApplyCron(s.spec, s.job, s.other) // so that the kind of before has gone
					s.job.Overlap = !overlap
				}
				s.mustApplyCron(s.spec, s.job, s.other)
				s.clean(what)
			}
		}
	}
}

// A job can have both units if the switch was cut off, and is deleted then.
func TestDeletionOfAJobWithBothUnits(t *testing.T) {
	for _, overlap := range []bool{true, false} {
		s := newSwitchScene(t, overlap)
		user := s.spec.User.String()
		second := jobUnit{5, !overlap}
		s.writeAsPanel(second.path(user), "[Service]\n")
		run := cronUnit(user, 5)
		if !overlap {
			run = cronSlot(user, 5, 7)
		}
		s.running[run] = true
		if drift := s.drift(s.spec); !strings.Contains(drift, "the change of cron job 5 was interrupted") {
			t.Errorf("nobody sees it: %q", drift)
		}
		if _, err := s.stopCron(t.Context(), api.CronRef{Site: s.spec.Domain, ID: 5}, quiet); err != nil || len(s.cronRuns()) != 1 {
			t.Errorf("after Stop %q, %v", s.cronRuns(), err)
		}
		s.running[run] = true
		s.mustApplyCron(s.spec, s.other)
		if units, runs := s.cronUnits(), s.cronRuns(); len(units) != 1 || len(runs) != 1 {
			t.Errorf("units %q, runs %q", units, runs)
		}
		for name := range strings.FieldsSeq(s.files(cronResults)) {
			if !strings.HasPrefix(name, "51@") {
				t.Errorf("the result %s is left", name)
			}
		}
		if got := s.files(cronRecords(user)); got != "51.command 51.json 51.skipped" {
			t.Errorf("records %q", got)
		}
	}
}

// Whatever a deletion that was cut off has left of a job with overlap is found again.
func TestDeletionOfAnOverlappingJobThatWasCutOff(t *testing.T) {
	for _, key := range []string{"systemctl stop", "daemon-reload"} {
		s := newSwitchScene(t, true)
		s.fail[key] = "cut off"
		if err := s.applyCron(s.spec, s.other); err == nil {
			t.Fatalf("%s: it was not cut off", key)
		}
		clear(s.fail)
		if key == "daemon-reload" {
			// The agent was killed a moment earlier, right after it had deleted the unit. Now only the
			// record says of which kind the job was.
			s.write(cronResults+"/5@3.json", "{}")
			s.states[cronSlot(s.spec.User.String(), 5, 3)] = "failed failed"
		}
		if drift := s.drift(s.spec); !strings.Contains(drift, "the deletion of cron job 5 was interrupted") {
			t.Errorf("%s: nobody sees it: %q", key, drift)
		}
		s.apply(s.spec)
		if units, runs := s.cronUnits(), s.cronRuns(); len(units) != 1 || len(runs) != 1 {
			t.Errorf("%s: units %q, runs %q", key, units, runs)
		}
		if got := s.files(cronResults); strings.Contains(" "+got, " 5@") {
			t.Errorf("%s: results %q", key, got)
		}
		for unit := range s.states {
			t.Errorf("%s: systemd still knows %s", key, unit)
		}
		if drift := s.drift(s.spec); drift != "" {
			t.Errorf("%s: %q", key, drift)
		}
	}
}

// What an earlier version has written stays as it is, byte for byte.
func TestCronRecordsOfEarlierVersionsStay(t *testing.T) {
	const record = `{"ID":3,"Schedule":"*/5 * * * *","Command":"php artisan schedule:run \u003e/dev/null 2\u003e\u00261","Enabled":true}` + "\n"
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 3, "*/5 * * * *", "php artisan schedule:run >/dev/null 2>&1", true))
	path := filepath.Join(cronRecords(spec.User.String()), "3.json")
	if got := s.read(path); got != record {
		t.Fatalf("a new record is %s", got)
	}
	jobs, err := s.loadCronJobs(spec.User.String())
	if err != nil || len(jobs) != 1 || jobs[0].Overlap {
		t.Fatalf("%+v, %v", jobs, err)
	}
	before := s.snapshot()
	s.apply(spec)
	s.mustApplyCron(spec, jobs...)
	for path, content := range s.snapshot() {
		if before[path] != content {
			t.Errorf("%s has changed:\n%s", path, content)
		}
	}
}

// A backup of a job that does not overlap is the one that earlier versions have made, and the job
// comes back from it as it was.
func TestCronJobsInBackupsOfEarlierVersions(t *testing.T) {
	const job = `{"ID":3,"Schedule":"@daily","Command":"backup","Enabled":true}`
	s, r, _ := backupServer(t)
	s.write(crontabDir+"/.placeholder", "")
	s.running["cron.service"] = true
	spec := phpSite(t, "a.test")
	s.mustApplyCron(spec, cronJob(t, 3, "@daily", "backup", true))
	if err := s.RunBackup(t.Context(), spec.Domain, "", quiet); err != nil {
		t.Fatal(err)
	}
	snapshots := r.repos[localAddress].snapshots
	i := slices.IndexFunc(snapshots, func(snap fakeSnapshot) bool { return snap.host == "a.test" })
	if i < 0 || !strings.Contains(strings.Join(strings.Fields(snapshots[i].files["/site.json"]), ""), `"CronJobs":[`+job+`]`) {
		t.Fatalf("the backup has %s", snapshots[max(i, 0)].files["/site.json"])
	}
	if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain, Snapshot: snapshots[i].ID}, quiet); err != nil {
		t.Fatal(err)
	}
	if got := s.read(cronRecords(spec.User.String()) + "/3.json"); got != job+"\n" {
		t.Errorf("the record is %s", got)
	}
	if units := s.cronUnits(); !slices.Equal(units, []string{cronUnit(spec.User.String(), 3)}) {
		t.Errorf("units %q", units)
	}
}

func TestTheLatestRunIsShown(t *testing.T) {
	s := cronServer(t)
	s.now = func() time.Time { return time.Date(2026, 12, 23, 10, 0, 30, 0, time.UTC) }
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, overlapping(cronJob(t, 1, "* * * * *", "true", true)), overlapping(cronJob(t, 2, "* * * * *", "true", true)))
	user := spec.User.String()
	record := func(slot int, content string) {
		s.write("/var/www/a.test/"+api.CronRunFile(1, slot), content)
		s.write("/var/www/a.test/"+api.CronLogFile(1, slot), fmt.Sprintf("output of %d\n", slot))
	}
	look := func() (api.CronJobStatus, string) {
		t.Helper()
		status, err := s.cronStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
		if err != nil || len(status.Jobs) != 2 {
			t.Fatalf("%+v, %v", status, err)
		}
		out, err := s.cronOutput(t.Context(), api.CronRef{Site: spec.Domain, ID: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if a, b := fmt.Sprintf("%+v %+v", out.CronJobStatus, out.Last), fmt.Sprintf("%+v %+v", status.Jobs[0], status.Jobs[0].Last); strings.ReplaceAll(a, fmt.Sprintf("%p", out.Last), "") != strings.ReplaceAll(b, fmt.Sprintf("%p", status.Jobs[0].Last), "") {
			t.Errorf("the page of the output says %s, and the list %s", a, b)
		}
		return status.Jobs[0], strings.TrimSpace(string(out.Output))
	}
	if job, output := look(); job.Last != nil || job.Running || job.Runs != 0 || output != "" || !job.Overlap || !job.Skipped.IsZero() {
		t.Errorf("before the first run: %+v %q", job, output)
	}

	// It is only certain which run was the last, or that there was none, if the record of each slot is missing or makes sense.
	const older = `{"Start":"2026-12-23T09:50:00Z","End":"2026-12-23T09:50:01Z"}`
	for name, tt := range map[string]struct {
		records map[int]string // a directory if it is empty
		certain bool
		output  string
	}{
		"no run yet":                             {nil, true, ""},
		"one run":                                {map[int]string{1: older}, true, "output of 1"},
		"one run in a later slot":                {map[int]string{4: older}, true, "output of 4"},
		"the first is damaged":                   {map[int]string{1: "nonsense"}, false, "output of 1"},
		"the first is missing, and one damaged":  {map[int]string{2: "nonsense"}, false, ""},
		"the first is missing, and one is none":  {map[int]string{10: ""}, false, ""},
		"an old run, and a later one is damaged": {map[int]string{1: older, 3: "{"}, false, "output of 1"},
		"an old run, and one is unreadable":      {map[int]string{1: older, 3: ""}, false, "output of 1"},
		"a run without a start":                  {map[int]string{1: older, 2: "{}"}, false, "output of 1"},
	} {
		for slot, content := range tt.records {
			if record(slot, content); content == "" {
				file := s.at("/var/www/a.test/" + api.CronRunFile(1, slot))
				s.mustDo(errors.Join(os.Remove(file), os.Mkdir(file, 0o755)))
			}
		}
		out, err := s.cronOutput(t.Context(), api.CronRef{Site: spec.Domain, ID: 1}, nil)
		if err != nil || out.AllRead != tt.certain || strings.TrimSpace(string(out.Output)) != tt.output {
			t.Errorf("%s: %q, all read: %v, %v", name, out.Output, out.AllRead, err)
		}
		if tail := s.tail(api.LogQuery{Site: spec.Domain, Kind: api.LogCron, Lines: 5}); tail.AllRead != tt.certain {
			t.Errorf("%s, in the logs: %+v", name, tail)
		}
		for slot := range tt.records {
			s.mustDo(errors.Join(os.RemoveAll(s.at("/var/www/a.test/"+api.CronRunFile(1, slot))), os.RemoveAll(s.at("/var/www/a.test/"+api.CronLogFile(1, slot)))))
		}
	}

	// The job of before is still there, and shown nowhere.
	s.write("/var/www/a.test/"+api.CronRunFile(1, 0), `{"Start":"2026-12-23T09:59:59Z","ExitCode":9}`)
	record(1, `{"Start":"2026-12-23T09:57:00Z"}`)
	record(2, `{"Start":"2026-12-23T09:59:00Z","End":"2026-12-23T09:59:10Z","ExitCode":3}`)
	record(3, `{"Start":"2026-12-23T09:58:00Z"}`)
	record(4, `{`)
	record(5, `{"Start":"9999-12-23T09:58:00Z","ExitCode":5}`)
	s.running[cronSlot(user, 1, 1)], s.running[cronSlot(user, 1, 3)] = true, true
	s.write(skippedPath(user, 1), "1790157540\n")
	// The run that was started last has ended, and earlier ones go on.
	job, output := look()
	if job.Last == nil || job.Last.ExitCode != 3 || job.Running || job.Runs != 2 || output != "output of 2" || job.Skipped.Unix() != 1790157540 {
		t.Errorf("%+v %+v %q", job, job.Last, output)
	}
	// It goes on.
	record(2, `{"Start":"2026-12-23T09:59:00Z"}`)
	s.running[cronSlot(user, 1, 2)] = true
	if job, output := look(); job.Last == nil || job.Last.Start.Minute() != 59 || !job.Running || job.Runs != 3 || output != "output of 2" {
		t.Errorf("%+v %+v %q", job, job.Last, output)
	}
	// One more was started a moment ago, in a slot that had a run before.
	record(6, `{"Start":"2026-12-23T08:00:00Z","End":"2026-12-23T08:00:01Z"}`)
	s.shown[cronSlot(user, 1, 6)] = "Job=417\n"
	if job, _ := look(); !job.Running || job.Runs != 4 || job.Last == nil || job.Last.Start.Hour() != 8 {
		t.Errorf("a run that begins: %+v %+v", job, job.Last)
	}
	delete(s.shown, cronSlot(user, 1, 6))

	// A run that has ended a moment ago is no new one, although systemd still calls it active.
	record(1, `{"Start":"2026-12-23T09:57:00Z","End":"2026-12-23T10:00:29Z"}`)
	if job, output := look(); !job.Running || job.Last == nil || job.Last.Start.Minute() != 59 || output != "output of 2" {
		t.Errorf("an old run ends: %+v %+v %q", job, job.Last, output)
	}
	// Also if it was the last one: then nothing is about to start.
	record(2, `{"Start":"2026-12-23T09:59:00Z","End":"2026-12-23T10:00:29Z"}`)
	if job, _ := look(); job.Running || job.Last == nil || job.Last.Start.Minute() != 59 {
		t.Errorf("the last run ends: %+v %+v", job, job.Last)
	}
	record(2, `{"Start":"2026-12-23T09:59:00Z"}`)
	// A start in the future is none: the clock was put back, or the site has made it up.
	record(10, `{"Start":"2026-12-24T09:00:00Z","End":"2026-12-24T09:00:01Z"}`)
	if job, output := look(); !job.Running || job.Last == nil || job.Last.Start.Minute() != 59 || output != "output of 2" {
		t.Errorf("a start in the future: %+v %+v %q", job, job.Last, output)
	}

	// One reading for all slots, as the site. A failure is one of the job.
	s.states[cronSlot(user, 1, 7)] = "failed failed"
	s.reset()
	if job, _ := look(); !strings.Contains(job.Problem, "journalctl -u 'sp-cron-"+user+"-1@*.service'") {
		t.Errorf("problem %q", job.Problem)
	}
	reads := 0
	for _, c := range s.Calls() {
		if c.Path == panelProgram {
			reads++
			if c.As == nil || *c.As != (sysrun.Cred{UID: 20000, GID: 20000}) {
				t.Errorf("%v as %v", c.Args, c.As)
			}
		}
	}
	if reads != 4 { // two jobs of the list, and the job and its output
		t.Errorf("%d programs were started to read the results", reads)
	}

	// The search through the logs has the same run.
	uid := 20000
	tail, err := s.tailCron(t.Context(), spec, uid, logSearch{want: 10, scan: 1 << 20, chunk: 4096, deadline: time.Now().Add(time.Minute)})
	if err != nil || len(tail.Parts) != 1 || string(tail.Parts[0].Text) != "output of 2\n" {
		t.Errorf("logs: %+v, %v", tail, err)
	}
}

func TestRunNowAndStopOfAnOverlappingJob(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, overlapping(cronJob(t, 1, "@daily", "true", false)), overlapping(cronJob(t, 11, "@daily", "true", false)))
	user := spec.User.String()
	call := func(what string) (said string) {
		t.Helper()
		var err error
		s.reset()
		p := func(m string) { said += m }
		if what == "run" {
			_, err = s.runCron(t.Context(), api.CronStart{Site: spec.Domain, ID: 1, Command: "true"}, p)
		} else {
			_, err = s.stopCron(t.Context(), api.CronRef{Site: spec.Domain, ID: 1}, p)
		}
		if err != nil {
			t.Fatal(err)
		}
		return said
	}
	s.running[cronSlot(user, 11, 10)] = true
	s.states[cronSlot(user, 1, 9)] = "failed failed"
	if said := call("stop"); said != "The job was not running" || len(s.lines()) != 0 {
		t.Errorf("%q %q", said, s.lines())
	}
	for n := range api.MaxCronOverlap {
		if said := call("run"); said != "The job was started" || !s.running[cronSlot(user, 1, 10-n)] || len(s.cronRuns()) != n+2 {
			t.Errorf("start %d: %q, runs %q", n, said, s.cronRuns())
		}
		if len(s.states) != 0 {
			t.Errorf("start %d: the failure of before stays: %v", n, s.states)
		}
	}
	if said := call("run"); !strings.Contains(said, "10 runs already") || len(s.lines()) != 0 {
		t.Errorf("one too many: %q %q", said, s.lines())
	}
	if said := call("stop"); said != "10 runs of the job were stopped" || !slices.Equal(s.cronRuns(), []string{cronSlot(user, 11, 10)}) {
		t.Errorf("%q, runs %q", said, s.cronRuns())
	}
	if len(s.states) != 0 {
		t.Errorf("the runs that were stopped count as failed: %v", s.states)
	}
	// One that has not begun yet.
	s.shown[cronSlot(user, 1, 10)] = "Job=417\n"
	call("run")
	if !s.running[cronSlot(user, 1, 9)] {
		t.Errorf("runs %q", s.cronRuns())
	}
}

// Disabling and deleting a site and stopping it for a restore end every run.
func TestOverlappingJobsOfASiteThatStops(t *testing.T) {
	for what, stop := range map[string]func(s switchScene) error{
		"disabled": func(s switchScene) error { s.spec.Enabled = false; s.apply(s.spec); return nil },
		"deleted":  func(s switchScene) error { return s.delete(s.spec) },
		"restored": func(s switchScene) error { return s.stopSite(t.Context(), s.spec, 20000) },
	} {
		s := newSwitchScene(t, true)
		user := s.spec.User.String()
		s.before = func(line string) {
			if ok, _ := s.exists(cronTablePath(user)); ok && strings.Contains(line, "systemctl stop") && strings.Contains(line, "sp-cron-") {
				t.Errorf("%s: cron can still start jobs during %q", what, line)
			}
		}
		if err := stop(s); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if runs := s.cronRuns(); len(runs) != 0 {
			t.Errorf("%s: %q go on", what, runs)
		}
		for unit := range s.states {
			t.Errorf("%s: systemd calls %s failed, which was only stopped", what, unit)
		}
		if units := s.cronUnits(); (len(units) == 0) != (what == "deleted") {
			t.Errorf("%s: units %q", what, units)
		}
	}
}

// A start that cron has begun is over before the runs of the job are stopped, or it would start one
// that nobody stops.
func TestTheAgentWaitsForStartsOfCron(t *testing.T) {
	limit := cronStartLimit
	t.Cleanup(func() { cronStartLimit = limit })
	for what, change := range map[string]func(s switchScene) error{
		"deletion": func(s switchScene) error { return s.applyCron(s.spec, s.other) },
		"switch":   func(s switchScene) error { s.job.Overlap = false; return s.applyCron(s.spec, s.job, s.other) },
		"restore":  func(s switchScene) error { return s.stopSite(t.Context(), s.spec, 20000) },
	} {
		s := newSwitchScene(t, true)
		user := s.spec.User.String()
		f, err := os.OpenFile(s.at(skippedPath(user, 5)), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		cronStartLimit = 100 * time.Millisecond
		if err := change(s); err == nil || slices.ContainsFunc(s.lines(), func(l string) bool { return strings.Contains(l, "stop sp-cron-") }) {
			t.Errorf("%s: nobody waits: %v", what, err)
		}
		// The start is slow, and has systemd start one more run before it gives the lock back.
		cronStartLimit = time.Minute
		started, released := make(chan struct{}), make(chan struct{})
		go func() {
			time.Sleep(100 * time.Millisecond)
			close(started)
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			close(released)
		}()
		stops := 0
		s.before = func(line string) {
			if strings.Contains(line, "stop") && strings.Contains(line, "sp-cron-") {
				stops++
				select {
				case <-started:
					s.running[cronSlot(user, 5, 7)] = true
				default:
					t.Errorf("%s: the runs are stopped while the start is under way", what)
				}
			}
		}
		if err := change(s); err != nil || stops == 0 {
			t.Errorf("%s: %d stops, %v", what, stops, err)
		}
		<-released
		if runs := s.cronRuns(); slices.ContainsFunc(runs, func(u string) bool { return strings.Contains(u, "-5@") }) {
			t.Errorf("%s: %q go on", what, runs)
		}
	}
}

// cron-start.sh with a systemctl of the test.
func TestCronStarter(t *testing.T) {
	const job = "sp-cron-sp_a_test_52dcf5-5"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, content string, mode os.FileMode) string {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := sysruntest.WriteProgram(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	table := "etc/cron.d/sp-sp_a_test_52dcf5"
	skipped := filepath.Join(root, "etc/simple-panel/cron/sp_a_test_52dcf5/5.skipped")
	// try says whether the lock is taken, as the agent would find it: by the name of the file.
	try := write("try", `#!/usr/bin/perl
open(my $f, "<", "`+skipped+`") or do { print "no file\n"; exit };
print flock($f, 2 | 4) ? "free\n" : "locked\n";
`, 0o755)
	// state/UNIT has what "show" prints about a unit. Each further call goes to the log.
	fake := write("systemctl", `#!/bin/sh
case $1 in
show) for unit; do :; done; cat "`+root+`/state/$unit" 2>/dev/null || printf 'Job=\nActiveState=inactive\n' ;;
start) echo "$*, $(`+try+`)" >>"`+root+`/log" ;;
*) echo "$*" >>"`+root+`/log" ;;
esac
[ ! -e "`+root+`/broken" ]
`, 0o755)
	// This is a real lock, on the descriptor of the caller. after runs as soon as it is there, once.
	flock := write("flock", `#!/usr/bin/perl
open(my $log, ">>", "`+root+`/log"); print $log "flock @ARGV\n"; close($log);
open(my $f, ">>&=", 9) or die; flock($f, 2) or die;
if (rename("`+root+`/after", "`+root+`/ran")) { system("/bin/sh", "`+root+`/ran") }
exit(-e "`+root+`/held" ? 1 : 0);
`, 0o755)
	replace := []string{"/usr/bin/systemctl", fake, "/usr/bin/flock", flock, "/usr/bin/date", "/bin/date", "/usr/bin/rm", "/bin/rm", "/etc/", root + "/etc/"}
	if _, err := os.Stat("/proc/self/fd"); err != nil { // of a computer without it
		replace = append(replace, `[ "$full" -ef /proc/self/fd/9 ]`, write("same", `#!/usr/bin/perl
open(my $f, ">>&=", 9) or die; my @a = stat($f); my @b = stat($ARGV[0]); exit(@b && $a[1] == $b[1] ? 0 : 1);
`, 0o755)+` "$full"`)
	}
	program := write("start", strings.NewReplacer(replace...).Replace(string(cronStartScript)), 0o755)
	fresh := func(line string, busy ...int) {
		t.Helper()
		for _, dir := range []string{"etc", "state", "log", "broken", "held", "after"} {
			if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
				t.Fatal(err)
			}
		}
		write("etc/simple-panel/cron/sp_a_test_52dcf5/5.json", "{}", 0o644)
		write(table, "# Managed\n"+line+"\n", 0o644)
		for _, slot := range busy {
			write("state/"+job+"@"+strconv.Itoa(slot)+".service", "Job=12\nActiveState=activating\n", 0o644)
		}
	}
	run := func() (log string, code int) {
		t.Helper()
		_, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: program, Args: []string{job}})
		if exit, ok := errors.AsType[*sysrun.ExitError](err); ok {
			code = exit.Code
		} else if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(filepath.Join(root, "log")) // none if nothing was called
		return string(data), code
	}
	const line = "* * * * * root /etc/simple-panel/cron/start " + job
	const locked = "flock --timeout 50 9\n"
	started := func(slot int) string {
		return fmt.Sprintf("%sreset-failed %s@*.service\nstart --no-block %[2]s@%[3]d.service, locked\n", locked, job, slot)
	}

	fresh(line)
	if log, code := run(); code != 0 || log != started(1) {
		t.Errorf("nothing runs: %d\n%s", code, log)
	}
	if info, err := os.Stat(skipped); err != nil || info.Mode() != 0o600 || info.Size() != 0 {
		t.Errorf("the lock: %v, %v", info, err)
	}
	fresh(line+" >/dev/null", 1, 2, 4) // somebody has changed the table
	if log, code := run(); code != 0 || log != started(3) {
		t.Errorf("a gap: %d\n%s", code, log)
	}
	// What has failed is free. What waits to start is not, and neither is what is about to end.
	fresh(line, 3)
	write("state/"+job+"@1.service", "Job=7\nActiveState=inactive\n", 0o644)
	write("state/"+job+"@2.service", "Job=\nActiveState=deactivating\n", 0o644)
	write("state/"+job+"@4.service", "Job=\nActiveState=failed\n", 0o644)
	if log, code := run(); code != 0 || log != started(4) {
		t.Errorf("other states: %d\n%s", code, log)
	}
	fresh(line, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
	before := time.Now().Truncate(time.Second)
	for range 2 {
		if log, code := run(); code != 0 || strings.Contains(log, "start --no-block") {
			t.Errorf("all are busy: %d\n%s", code, log)
		}
	}
	data, err := os.ReadFile(skipped)
	seconds, parseErr := strconv.ParseInt(strings.TrimSuffix(string(data), "\n"), 10, 64)
	if at := time.Unix(seconds, 0); err != nil || parseErr != nil || at.Before(before) || at.After(time.Now()) {
		t.Errorf("the record of the skipped start is %q, %v", data, err)
	}

	// The table no longer has the job, or never had: it was deleted, or the site disabled.
	for _, other := range []string{"", "* * * * * root /etc/simple-panel/cron/start " + job + "1", "* * * * * root /usr/bin/systemctl start --no-block " + job + ".service"} {
		fresh(other)
		if log, code := run(); code != 0 || log != "" {
			t.Errorf("table %q: %d\n%s", other, code, log)
		}
		if _, err := os.Stat(skipped); err == nil {
			t.Errorf("table %q: a file is left", other)
		}
	}
	// It goes while this one waits for the lock.
	fresh(line)
	write("after", "rm '"+root+"/"+table+"'\n", 0o644)
	if log, code := run(); code != 0 || log != locked {
		t.Errorf("deleted meanwhile: %d\n%s", code, log)
	}
	if _, err := os.Stat(skipped); err == nil {
		t.Error("deleted meanwhile: a file is left")
	}
	// Another start deletes the file that this one waits for. The agent would not find a lock on it.
	fresh(line)
	write("after", "rm '"+skipped+"'\n", 0o644)
	if log, code := run(); code != 0 || log != locked+started(1) {
		t.Errorf("the file was deleted: %d\n%s", code, log)
	}
	fresh(line)
	write("held", "", 0o644)
	if log, code := run(); code == 0 || log != locked {
		t.Errorf("without the lock: %d\n%s", code, log)
	}
	fresh(line)
	write("broken", "", 0o644)
	if log, code := run(); code == 0 || strings.Contains(log, "start") {
		t.Errorf("systemd does not answer: %d\n%s", code, log)
	}
}
