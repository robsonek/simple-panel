//go:build vm

package vm

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

func overlapSpec(t *testing.T, id int64, schedule, command string) api.CronJob {
	t.Helper()
	job := cronJobSpec(t, id, schedule, command)
	job.Overlap = true
	return job
}

func cronStatus(t *testing.T, spec api.SiteSpec, id int64) api.CronJobStatus {
	t.Helper()
	status, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(status.Jobs, func(job api.CronJobStatus) bool { return job.ID == id })
	if i < 0 {
		t.Fatalf("no job %d: %+v", id, status)
	}
	return status.Jobs[i]
}

// cronName is what the units of a job begin with, and what cron gives to its starter.
func cronName(spec api.SiteSpec, id int) string {
	return strings.TrimSuffix(cronUnit(spec, id), ".service")
}

// asCron starts a job as cron does at its time.
func asCron(spec api.SiteSpec, id int) error {
	out, err := exec.Command("/etc/simple-panel/cron/start", cronName(spec, id)).CombinedOutput()
	if err != nil || len(out) > 0 {
		return fmt.Errorf("start: %v %s", err, out)
	}
	return nil
}

// sleepers returns the processes "sleep SECONDS" of a user. Each test has a number of its own.
func sleepers(uid uint32, seconds int) int {
	out, _ := exec.Command("/usr/bin/pgrep", "--uid", strconv.Itoa(int(uid)), "--full", fmt.Sprintf("^sleep %d$", seconds)).Output()
	return len(strings.Fields(string(out)))
}

// unitsOf returns what systemd knows about the units of a job.
func unitsOf(t *testing.T, spec api.SiteSpec, id int) string {
	t.Helper()
	return strings.TrimSpace(output(t, "/usr/bin/systemctl", "list-units", "--all", "--plain", "--no-legend", cronUnit(spec, id), cronName(spec, id)+"@*.service"))
}

func TestCronJobsOverlap(t *testing.T) {
	webServer(t)
	needCron(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	uid := siteUser(t, a).Uid

	// Of its own accord: 150 s every minute are three runs, once the first has nearly ended.
	const work = `echo "begun $(date +%s)"; echo x >>begun; sleep 150; echo ended`
	applyCron(t, a, overlapSpec(t, 1, "* * * * *", work))
	checkHealthy(t, a)
	// A run counts from the moment at which systemd begins to start it. Its process comes a little later.
	within(t, 200*time.Second, "three runs at the same time", func() bool { return cronStatus(t, a, 1).Runs == 3 && sleepers(uid, 150) == 3 })
	out := cronOutput(t, a, 1)
	if n := sleepers(uid, 150); n != 3 || !out.Running || out.Runs != 3 || !out.Skipped.IsZero() || out.Problem != "" {
		t.Errorf("%d processes, %+v", n, out.CronJobStatus)
	}
	within(t, 10*time.Second, "the output is that of the third run", func() bool {
		out := cronOutput(t, a, 1)
		return out.Last != nil && strings.HasPrefix(string(out.Output), "begun "+strconv.FormatInt(out.Last.Start.Unix(), 10)[:9])
	})
	for slot := 1; slot <= 3; slot++ {
		if !exists("/var/www/a.test/" + api.CronRunFile(1, slot))() {
			t.Errorf("no result in slot %d", slot)
		}
	}
	// After 150 s the first one ends and the others go on.
	within(t, 60*time.Second, "the first run has ended", func() bool {
		return inFile("/var/www/a.test/"+api.CronLogFile(1, 1), "ended")()
	})
	if status := cronStatus(t, a, 1); status.Runs < 2 {
		t.Errorf("the others: %+v", status)
	}
	stop := func(spec api.SiteSpec, id int64) {
		t.Helper()
		if _, err := call[struct{}](t, api.OpCronStop, api.CronRef{Site: spec.Domain, ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	// A moment away from the minute, when cron starts the next one.
	for time.Now().Second() > 50 || time.Now().Second() < 5 {
		time.Sleep(time.Second)
	}
	stop(a, 1)
	status := cronStatus(t, a, 1)
	if n := sleepers(uid, 150); n != 0 || status.Runs != 0 || status.Running || status.Last == nil || status.Last.Signal != 15 || status.Problem != "" {
		t.Errorf("after Stop: %d processes, %+v %+v", n, status, status.Last)
	}

	// Many at the same moment take a slot each, and the eleventh and twelfth none.
	long := overlapSpec(t, 2, never, "echo $$; sleep 601")
	applyCron(t, a, long, overlapSpec(t, 21, never, "sleep 602"))
	before := time.Now().Truncate(time.Second)
	if err := asCron(a, 21); err != nil {
		t.Fatal(err)
	}
	var starts sync.WaitGroup
	for range 12 {
		starts.Go(func() {
			if err := asCron(a, 2); err != nil {
				t.Error(err)
			}
		})
	}
	starts.Wait()
	within(t, 20*time.Second, "ten runs", func() bool { return sleepers(uid, 601) == 10 })
	status = cronStatus(t, a, 2)
	if status.Runs != 10 || !status.Running || status.Skipped.Before(before) || status.Skipped.After(time.Now()) || status.Last == nil || !status.Skipped.After(status.Last.Start.Add(-2*time.Second)) {
		t.Errorf("twelve starts: %+v %+v", status, status.Last)
	}
	startCron(t, a, 2) // finds nothing free either
	if n := sleepers(uid, 601); n != 10 {
		t.Errorf("%d runs", n)
	}
	// The limits are those of the site, and nothing of it is in another slice.
	for _, key := range []string{"Slice", "ControlGroup"} {
		if got := property(t, cronName(a, 2)+"@10.service", key); !strings.Contains(got, "sp-site-"+a.User.String()+".slice") {
			t.Errorf("%s = %s", key, got)
		}
	}
	// The page is there soon, although every slot has a result.
	begun := time.Now()
	cronStatus(t, a, 2)
	if took := time.Since(begun); took > time.Second {
		t.Errorf("the status took %v", took)
	}

	// The site has no say in it: it cannot hold the lock, start another one or stop them.
	records := "/etc/simple-panel/cron/" + a.User.String()
	checkOwner(t, records+"/2.skipped", 0, 0, 0o600)
	checkOwner(t, "/etc/simple-panel/cron/start", 0, 0, 0o700)
	put(t, a, "probe.sh", fmt.Sprintf("exec 2>&1\n(flock -n 9 && echo LOCKED) 9<%s/2.skipped\n/etc/simple-panel/cron/start %s && echo STARTED\nsystemctl stop %s@1.service && echo STOPPED\necho x >%s/2.skipped && echo WRITTEN\n", records, cronName(a, 2), cronName(a, 2), records))
	applyCron(t, a, long, overlapSpec(t, 21, never, "sleep 602"), cronJobSpec(t, 3, never, "bash probe.sh; echo done"))
	if out := string(runNow(t, a, 3).Output); !strings.HasSuffix(out, "done\n") || strings.Contains(out, "LOCKED") || strings.Contains(out, "STARTED") || strings.Contains(out, "STOPPED") || strings.Contains(out, "WRITTEN") {
		t.Errorf("a job of the site: %q", out)
	}

	// A start waits for the lock on a file that is deleted meanwhile. The agent would not find that
	// lock, so the start has to take one on the file that is there then.
	lock := records + "/22.skipped"
	applyCron(t, a, long, overlapSpec(t, 21, never, "sleep 602"), overlapSpec(t, 22, never, "sleep 608"))
	held, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	gone := make(chan error, 1)
	go func() {
		time.Sleep(2 * time.Second)
		gone <- errors.Join(os.Remove(lock), held.Close()) // and with it the lock
	}()
	if err := asCron(a, 22); err != nil {
		t.Error(err)
	}
	select {
	case err := <-gone:
		if err != nil {
			t.Error(err)
		}
	default:
		t.Error("the start did not wait for the lock")
	}
	within(t, 10*time.Second, "the start that has waited", func() bool { return sleepers(uid, 608) == 1 })
	checkOwner(t, lock, 0, 0, 0o600)
	stop(a, 22)

	stop(a, 2)
	if n, other := sleepers(uid, 601), sleepers(uid, 602); n != 0 || other != 1 {
		t.Errorf("after Stop: %d runs, and %d of the other job", n, other)
	}
	startCron(t, a, 2)
	within(t, 10*time.Second, "one more", func() bool { status := cronStatus(t, a, 2); return status.Runs == 1 && sleepers(uid, 601) == 1 })
	if unit := cronName(a, 2) + "@10.service"; property(t, unit, "ActiveState") != "activating" {
		t.Errorf("Run now did not take %s: %s", unit, unitsOf(t, a, 2))
	}

	// It works without the panel, and nothing is recorded then.
	stop(a, 2)
	applyCron(t, a, overlapSpec(t, 4, never, "echo x >>alone; sleep 603"))
	if err := os.Rename("/usr/bin/simple-panel", "/usr/bin/simple-panel.away"); err != nil {
		t.Fatal(err)
	}
	err = asCron(a, 4)
	if err == nil {
		err = asCron(a, 4)
	}
	ok := becomes(10*time.Second, func() bool { return sleepers(uid, 603) == 2 })
	if err := os.Rename("/usr/bin/simple-panel.away", "/usr/bin/simple-panel"); err != nil {
		t.Fatal(err)
	}
	if err != nil || !ok {
		t.Errorf("without the panel: %v, %d runs", err, sleepers(uid, 603))
	}

	// What fails before the command begins is said, until the next start.
	asSite(t, a, "cd /var/www/a.test && rm -rf .sp/cron && touch .sp/cron")
	applyCron(t, a, overlapSpec(t, 5, never, "true"))
	if err := asCron(a, 5); err != nil {
		t.Fatal(err)
	}
	within(t, 10*time.Second, "a failure is said", func() bool { return strings.Contains(cronStatus(t, a, 5).Problem, "result not recorded") })
	asSite(t, a, "cd /var/www/a.test && rm .sp/cron")
	if out := runNow(t, a, 5); out.Problem != "" || out.Last.ExitCode != 0 {
		t.Errorf("after the failure: %+v", out.CronJobStatus)
	}

	// Disabled, and deleted.
	applyCron(t, a, overlapSpec(t, 6, "* * * * *", "sleep 604"))
	for range 3 {
		startCron(t, a, 6)
	}
	within(t, 10*time.Second, "three runs", func() bool { return sleepers(uid, 604) >= 3 })
	a.Enabled = false
	mustApply(t, a)
	if err := asCron(a, 6); err != nil { // cron was about to
		t.Error(err)
	}
	if n, units := sleepers(uid, 604), unitsOf(t, a, 6); n != 0 || units != "" {
		t.Errorf("a disabled site has %d runs and the units %q", n, units)
	}
	checkHealthy(t, a)
	a.Enabled = true
	mustApply(t, a)
	for range 3 {
		startCron(t, a, 6)
	}
	within(t, 10*time.Second, "three runs", func() bool { return sleepers(uid, 604) >= 3 })
	mustDelete(t, a)
	if left := remains(t, a, uid); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	checkHealthy(t, b)
}

// Cron starts a job all the time while it is switched, deleted and its site is disabled. Nothing
// may be left that nobody finds any more.
func TestCronOverlapIsSwitchedWhileItStarts(t *testing.T) {
	webServer(t)
	needCron(t)
	a := phpSpec(t, "a.test", "8.4")
	mustApply(t, a)
	uid := siteUser(t, a).Uid
	const command = "sleep 605"
	quit := make(chan struct{})
	var callers sync.WaitGroup
	for range 4 {
		callers.Go(func() {
			for {
				select {
				case <-quit:
					return
				default:
					// It fails if the directory goes meanwhile, or the unit.
					_ = exec.Command("/etc/simple-panel/cron/start", cronName(a, 1)).Run()
				}
			}
		})
	}
	defer func() { close(quit); callers.Wait() }()
	other := cronJobSpec(t, 2, never, "true")
	runs := 0
	for round := range 12 {
		applyCron(t, a, overlapSpec(t, 1, "0 0 29 2 *", command), other)
		within(t, 20*time.Second, "it runs", func() bool { return sleepers(uid, 605) > 0 })
		runs += sleepers(uid, 605)
		switch round % 3 {
		case 0:
			plain := cronJobSpec(t, 1, "0 0 29 2 *", command)
			applyCron(t, a, plain, other)
			if n, units := sleepers(uid, 605), unitsOf(t, a, 1); n != 0 || units != "" {
				t.Errorf("round %d: switched off, with %d runs and the units %q", round, n, units)
			}
			startCron(t, a, 1)
			within(t, 10*time.Second, "it runs once", func() bool { return sleepers(uid, 605) == 1 })
			if status := cronStatus(t, a, 1); status.Runs != 1 || status.Overlap {
				t.Errorf("round %d: %+v", round, status)
			}
		case 1:
			applyCron(t, a, other)
		case 2:
			a.Enabled = false
			mustApply(t, a)
		}
		if round%3 != 0 {
			if n, units := sleepers(uid, 605), unitsOf(t, a, 1); n != 0 || units != "" {
				t.Errorf("round %d: %d runs and the units %q", round, n, units)
			}
		}
		checkHealthy(t, a)
		if !a.Enabled {
			a.Enabled = true
			mustApply(t, a)
		}
	}
	t.Logf("%d runs were stopped", runs)

	// The end of the last switch is that of a plain job, whose results are its own.
	applyCron(t, a, overlapSpec(t, 1, "0 0 29 2 *", command), other)
	within(t, 20*time.Second, "it runs", func() bool { return cronStatus(t, a, 1).Last != nil })
	applyCron(t, a, cronJobSpec(t, 1, "0 0 29 2 *", command), other)
	if status := cronStatus(t, a, 1); status.Last != nil || status.Running || status.Runs != 0 || !status.Skipped.IsZero() {
		t.Errorf("something of before is shown: %+v", status)
	}
	if left, _ := filepath.Glob("/var/www/a.test/.sp/cron/1*"); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	// A start that was under way can make the file of its lock again, and deletes it then.
	records := func() []string {
		found, _ := filepath.Glob("/etc/simple-panel/cron/" + a.User.String() + "/1.*")
		return found
	}
	if !becomes(5*time.Second, func() bool { return len(records()) == 2 }) {
		t.Errorf("records: %q", records())
	}
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--failed", "--plain", "--no-legend", "sp-cron-*"); failed != "" {
		t.Errorf("failed units: %s", failed)
	}
}

// A backup has the kind of a job, and a restore ends its runs.
func TestCronOverlapInABackup(t *testing.T) {
	webServer(t)
	needCron(t)
	needBackups(t)
	a := phpSpec(t, "a.test", "8.4")
	mustApply(t, a)
	uid := siteUser(t, a).Uid
	put(t, a, "version", "one")
	jobs := []api.CronJob{overlapSpec(t, 1, "* * * * *", "sleep 606"), cronJobSpec(t, 2, never, "true")}
	applyCron(t, a, jobs...)
	mustRun(t, "backup", "run")
	snapshot := siteBackups(t, a).Snapshots[0]
	for range 3 {
		startCron(t, a, 1)
	}
	within(t, 10*time.Second, "three runs", func() bool { return sleepers(uid, 606) >= 3 })
	pids := func() string {
		out, _ := exec.Command("/usr/bin/pgrep", "--uid", strconv.Itoa(int(uid)), "--full", "^sleep 606$").Output()
		return strings.Join(strings.Fields(string(out)), " ")
	}
	before := pids()
	quit, done := make(chan struct{}), make(chan struct{})
	go func() { // as if it was always the minute
		defer close(done)
		for {
			select {
			case <-quit:
				return
			default:
				_ = exec.Command("/etc/simple-panel/cron/start", cronName(a, 1)).Run()
			}
		}
	}()
	restore := func() {
		t.Helper()
		if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: a.Domain, Place: snapshot.Place, Snapshot: snapshot.ID, Files: true, Databases: true}); err != nil {
			t.Fatal(err)
		}
	}
	put(t, a, "version", "two")
	restore()
	close(quit)
	<-done
	if err := asCron(a, 1); err != nil {
		t.Error(err)
	}
	within(t, 10*time.Second, "a run after the restore", func() bool { return pids() != "" })
	after := pids()
	for pid := range strings.FieldsSeq(after) {
		if slices.Contains(strings.Fields(before), pid) {
			t.Errorf("the run %s goes on, with the files of before", pid)
		}
		// Whoever began before the restore has the directory of that time.
		if text := output(t, "/usr/bin/nsenter", "--mount=/proc/"+pid+"/ns/mnt", "--", "/usr/bin/cat", "/var/www/a.test/version"); strings.TrimSpace(text) != "one" {
			t.Errorf("the run %s sees the version %q", pid, text)
		}
	}
	checkHealthy(t, a)
	if status := cronStatus(t, a, 1); !status.Overlap || !status.Enabled {
		t.Errorf("%+v", status)
	}

	// A run that cannot record its end counts as failed. Here only the restore has ended it.
	applyCron(t, a, overlapSpec(t, 1, never, "sleep 606"), jobs[1])
	asSite(t, a, "cd /var/www/a.test && rm -rf .sp/cron && touch .sp/cron")
	startCron(t, a, 1)
	startCron(t, a, 1)
	within(t, 10*time.Second, "two more runs", func() bool { return sleepers(uid, 606) >= 2 })
	restore()
	if n, units := sleepers(uid, 606), unitsOf(t, a, 1); n != 0 || units != "" {
		t.Errorf("after the restore %d runs, and systemd knows %q", n, units)
	}

	// Of a site that is gone.
	mustDelete(t, a)
	if n := sleepers(uid, 606); n != 0 {
		t.Errorf("%d runs of a deleted site", n)
	}
	mustRun(t, "backup", "restore", "--site", "a.test", "--snapshot", snapshot.ID, "--from", snapshot.Place)
	uid = siteUser(t, a).Uid
	if status := cronStatus(t, a, 1); !status.Overlap || !status.Enabled || status.Command != "sleep 606" {
		t.Errorf("after the deletion: %+v", status)
	}
	if status := cronStatus(t, a, 2); status.Overlap {
		t.Errorf("the other job: %+v", status)
	}
	if err := asCron(a, 1); err != nil {
		t.Error(err)
	}
	within(t, 10*time.Second, "a run", func() bool { return sleepers(uid, 606) > 0 })
	checkHealthy(t, a)
}
