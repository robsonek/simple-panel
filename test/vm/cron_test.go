//go:build vm

package vm

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// needCron installs cron the way the setup does, if the VM lacks it.
func needCron(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/usr/sbin/cron"); err != nil {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		if err := apt.InstallMinimal(ctx, sysruntest.Changer{Runner: sysrun.Exec{}}, func(m string) { t.Log(m) }, "cron"); err != nil {
			t.Fatal(err)
		}
	}
	output(t, "/usr/bin/systemctl", "enable", "--now", "cron.service")
}

func cronJobSpec(t *testing.T, id int64, schedule, command string) api.CronJob {
	t.Helper()
	return api.CronJob{ID: id, Schedule: parse(t, ident.ParseCronExpr, schedule), Command: command, Enabled: true}
}

// never is a schedule that does not come up while a test runs.
const never = "0 0 29 2 *"

// applyCron makes the jobs of a site these and no others.
func applyCron(t *testing.T, spec api.SiteSpec, jobs ...api.CronJob) {
	t.Helper()
	present, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	req := api.CronApply{Site: spec.Domain, User: spec.User, Jobs: jobs, Remove: []int64{}}
	for _, job := range present.Jobs {
		if !slices.ContainsFunc(jobs, func(j api.CronJob) bool { return j.ID == job.ID }) {
			req.Remove = append(req.Remove, job.ID)
		}
	}
	if _, err := call[struct{}](t, api.OpCronApply, req); err != nil {
		t.Fatalf("cron.apply %s: %v", spec.Domain, err)
	}
}

func cronOutput(t *testing.T, spec api.SiteSpec, id int64) api.CronOutput {
	t.Helper()
	out, err := call[api.CronOutput](t, api.OpCronOutput, api.CronRef{Site: spec.Domain, ID: id})
	if err != nil {
		t.Fatalf("cron.output %s %d: %v", spec.Domain, id, err)
	}
	return out
}

func startCron(t *testing.T, spec api.SiteSpec, id int64) {
	t.Helper()
	command, err := os.ReadFile(filepath.Join(api.CronDir, spec.User.String(), api.CronCommandFile(id)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call[struct{}](t, api.OpCronRun, api.CronStart{Site: spec.Domain, ID: id, Command: strings.TrimSuffix(string(command), "\n")}); err != nil {
		t.Fatalf("cron.run %s %d: %v", spec.Domain, id, err)
	}
}

// ranSince waits for a run that began after since to end.
func ranSince(t *testing.T, spec api.SiteSpec, id int64, since time.Time, limit time.Duration) (out api.CronOutput) {
	t.Helper()
	within(t, limit, fmt.Sprintf("job %d of %s ends", id, spec.Domain), func() bool {
		out = cronOutput(t, spec, id)
		return !out.Running && out.Last != nil && out.Last.Start.After(since) && !out.Last.End.IsZero()
	})
	return out
}

func runNow(t *testing.T, spec api.SiteSpec, id int64) api.CronOutput {
	t.Helper()
	since := time.Now()
	startCron(t, spec, id)
	return ranSince(t, spec, id, since, time.Minute)
}

func cronUnit(spec api.SiteSpec, id int) string {
	return "sp-cron-" + spec.User.String() + "-" + strconv.Itoa(id) + ".service"
}

func TestCronJobs(t *testing.T) {
	webServer(t)
	needCron(t)
	a, b := phpSpec(t, "a.test", "8.3"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	put(t, b, ".env", "SECRET of b")
	put(t, b, "public/index.php", "<?php echo 'fine';")
	eventually(t, "b answers", func() bool { x, err := request("http://b.test/", nil); return err == nil && x.body == "fine" })
	if out := output(t, "/usr/bin/php", "-v"); !strings.HasPrefix(out, "PHP 8.5.") {
		t.Fatalf("this test needs another default than the site's version: %s", out)
	}
	uid := siteUser(t, a).Uid
	applyCron(t, b, cronJobSpec(t, 100, never, "echo SECRET of b"))
	// Something of b that runs.
	applyCron(t, b, cronJobSpec(t, 100, never, "echo SECRET of b"), cronJobSpec(t, 101, never, "sleep 600"))
	startCron(t, b, 101)
	var pidB string
	within(t, 10*time.Second, "the job of b runs", func() bool {
		pidB = property(t, cronUnit(b, 101), "MainPID")
		return pidB != "0"
	})
	if err := os.WriteFile("/tmp/of-root", []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}

	// What a job must not reach, and what it has to.
	refused := []string{
		"cat /var/www/b.test/.env", "ls /var/www/b.test", "touch /var/www/new",
		"ls /etc/simple-panel", "ls /etc/simple-panel/cron", "ls /etc/simple-panel/bin", "ls /etc/simple-panel/sites", "ls /etc/simple-panel/fpm",
		"ls /etc/simple-panel/cron/" + b.User.String(), "cat /etc/simple-panel/cron/" + b.User.String() + "/100.json",
		"ls /etc/simple-panel/bin/" + b.User.String(), "cat /etc/simple-panel/sites/b.test.json",
		"echo x >> /etc/simple-panel/cron/" + a.User.String() + "/1.json", "ln -sf /bin/true /etc/simple-panel/bin/" + a.User.String() + "/php",
		"ls /var/log/simple-panel/sites", "cat /etc/shadow", "ls -d /proc/" + pidB, "kill -TERM " + pidB,
		"cat /tmp/of-root", "systemctl stop " + fpmUnit(b), "echo x > /etc/cron.d/x",
	}
	probeScript := "exec 2>&1\n"
	for i, command := range refused {
		probeScript += fmt.Sprintf("( %s ) >/dev/null 2>&1 && echo REACHED-%d\n", command, i)
	}
	probeScript += `cat /etc/simple-panel/cron/` + a.User.String() + `/1.json >/dev/null && echo own-command
touch here && echo wrote-here
echo "processes of $(for p in /proc/[0-9]*; do stat -c %u $p 2>/dev/null; done | sort -u | tr '\n' ' ')"
echo done
`
	put(t, a, "probe.sh", probeScript)

	const literal = `printf '%s\n' "100%" '50% off' "it's \"x\"" 'a $(b) c' "$(id -un)" \$HOME; date +%Y-%m-%d >stamp; echo a; echo b >&2; echo c`
	jobs := []api.CronJob{
		cronJobSpec(t, 1, never, "id -u; id -g; id -G; pwd; php -v | head -n 1; env | grep -E '^(HOME|USER|LANG|PATH)=' | sort"),
		cronJobSpec(t, 2, never, literal),
		cronJobSpec(t, 3, never, "echo before; exit 7"),
		cronJobSpec(t, 4, never, "bash probe.sh"),
		cronJobSpec(t, 5, never, "echo start >> runs; while [ ! -e go ]; do sleep 0.2; done; echo end >> runs"),
		cronJobSpec(t, 6, never, "kill -KILL $$"),
		cronJobSpec(t, 7, never, "yes | head -c 500000000; echo THE END"),
		cronJobSpec(t, 8, never, "echo eating; tail /dev/zero; echo after"),
		cronJobSpec(t, 9, "* * * * *", "date +%s >> minutes"),
	}
	applied := time.Now()
	applyCron(t, a, jobs...)
	checkHealthy(t, a)

	table := "/etc/cron.d/sp-" + a.User.String()
	checkOwner(t, table, 0, 0, 0o644)
	if status, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: a.Domain}); err != nil || len(status.Drift)+len(status.Shared) > 0 {
		t.Errorf("the files of the jobs right after they were written: %+v, %v", status, err)
	} else if i := slices.IndexFunc(status.Jobs, func(job api.CronJobStatus) bool { return !job.Looked || !job.Missed.IsZero() }); i >= 0 || status.SiteEnabled == nil || !*status.SiteEnabled {
		t.Errorf("whether a job has missed a start: %+v", status)
	}
	data, err := os.ReadFile(table)
	if err != nil || strings.Contains(string(data), "printf") || !strings.Contains(string(data), "* * * * * root /usr/bin/systemctl start --no-block "+cronUnit(a, 9)+"\n") {
		t.Errorf("%s: %s, %v", table, data, err)
	}
	gid := uid
	checkOwner(t, "/etc/simple-panel/cron/"+a.User.String(), 0, gid, fs.ModeDir|0o750)
	checkOwner(t, "/etc/simple-panel/cron/"+a.User.String()+"/1.json", 0, gid, 0o640)
	for key, want := range map[string]string{
		"NoNewPrivileges": "yes", "ProtectSystem": "strict", "ProtectHome": "yes", "PrivateTmp": "yes",
		"PrivateDevices": "yes", "ProtectProc": "invisible", "RestrictSUIDSGID": "yes", "TasksMax": "1024",
		"OOMScoreAdjust": "500", "User": a.User.String(), "Group": a.User.String(), "Type": "oneshot",
		"Slice": "sp-site-" + a.User.String() + ".slice",
	} {
		if got := property(t, cronUnit(a, 1), key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	// PHP and the jobs of a site are in one slice, with one limit together.
	slice := "sp-site-" + a.User.String() + ".slice"
	for _, unit := range []string{cronUnit(a, 1), fpmUnit(a) + ".service"} {
		if got := property(t, unit, "Slice"); got != slice {
			t.Errorf("%s is in %s", unit, got)
		}
	}
	if got := property(t, slice, "TasksMax"); got != "1024" {
		t.Errorf("TasksMax of the slice = %s", got)
	}
	for _, unit := range []string{cronUnit(a, 1), slice} {
		if got, want := property(t, unit, "MemoryMax"), property(t, fpmUnit(a)+".service", "MemoryMax"); got != want {
			t.Errorf("MemoryMax of %s = %s, of PHP %s", unit, got, want)
		}
	}

	// Whoever looks right after "Run now" must not be told that nothing runs, or the page
	// would show the run before for ever.
	for range 20 {
		since := time.Now()
		startCron(t, a, 1)
		if out := cronOutput(t, a, 1); !out.Running && (out.Last == nil || out.Last.Start.Before(since)) {
			t.Fatalf("a run that was just started is not known: %+v", out.CronJobStatus)
		}
		ranSince(t, a, 1, since, time.Minute)
	}

	applyCron(t, b, cronJobSpec(t, 100, never, "echo SECRET of b"), cronJobSpec(t, 101, never, "sleep 600"), cronJobSpec(t, 102, never, "true"))
	if group := property(t, fpmUnit(b)+".service", "ControlGroup"); !strings.Contains(group, "/sp-site-"+b.User.String()+".slice/") {
		t.Errorf("PHP of b is in %s, and not where its jobs are", group)
	}
	eventually(t, "b still answers", func() bool { x, err := request("http://b.test/", nil); return err == nil && x.body == "fine" })
	checkHealthy(t, b)

	// As the user of the site, with its PHP.
	out := runNow(t, a, 1)
	lines := strings.Split(string(out.Output), "\n")
	id := strconv.Itoa(int(uid))
	want := []string{id, id, id, "/var/www/a.test", "PHP 8.3.", "HOME=/var/www/a.test", "LANG=C.UTF-8",
		"PATH=/etc/simple-panel/bin/" + a.User.String() + ":/usr/local/bin:/usr/bin:/bin", "USER=" + a.User.String()}
	if len(lines) != len(want)+1 || out.Last.ExitCode != 0 {
		t.Fatalf("job 1: %+v %q", out.Last, out.Output)
	}
	for i := range want {
		if !strings.HasPrefix(lines[i], want[i]) || i != 4 && lines[i] != want[i] {
			t.Errorf("job 1, line %d: %q, want %q", i, lines[i], want[i])
		}
	}
	checkOwner(t, "/var/www/a.test/.sp/cron", uid, gid, fs.ModeDir|0o700)
	checkOwner(t, "/var/www/a.test/.sp/cron/1.log", uid, gid, 0o600)

	// Exactly as typed in a shell.
	out = runNow(t, a, 2)
	typed := "100%\n50% off\nit's \"x\"\na $(b) c\n" + a.User.String() + "\n$HOME\na\nb\nc\n"
	if string(out.Output) != typed {
		t.Errorf("job 2: %q, want %q", out.Output, typed)
	}
	if shell := asSite(t, a, "cd /var/www/a.test && "+literal); shell != typed {
		t.Errorf("a shell prints %q", shell)
	}
	if stamp, err := os.ReadFile("/var/www/a.test/stamp"); err != nil || string(stamp) != time.Now().Format("2006-01-02\n") {
		t.Errorf("stamp %q, %v", stamp, err)
	}

	out = runNow(t, a, 3)
	if out.Last.ExitCode != 7 || string(out.Output) != "before\n" || out.Problem != "" {
		t.Errorf("job 3: %+v %q %q", out.Last, out.Output, out.Problem)
	}
	if state := property(t, cronUnit(a, 3), "ActiveState"); state != "inactive" {
		t.Errorf("a command that fails leaves the unit %s", state)
	}
	if out = runNow(t, a, 6); out.Last.Signal != 9 {
		t.Errorf("job 6: %+v", out.Last)
	}

	out = runNow(t, a, 4)
	wantProbe := "own-command\nwrote-here\nprocesses of " + id + " \ndone\n"
	if string(out.Output) != wantProbe {
		for i, command := range refused {
			if strings.Contains(string(out.Output), fmt.Sprintf("REACHED-%d\n", i)) {
				t.Errorf("a job of a could run %q", command)
			}
		}
		t.Errorf("job 4: %q, want %q", out.Output, wantProbe)
	}

	// What a job leaves behind comes to the first process of its namespace, which clears it
	// away. Otherwise it would count for the limit of processes for as long as the job runs.
	applyCron(t, a, append(slices.Clone(jobs), cronJobSpec(t, 11, never, "for i in 1 2 3 4 5; do (setsid true &); done; sleep 1; grep -l '^State:.Z' /proc/[0-9]*/status | wc -l"))...)
	if out = runNow(t, a, 11); string(out.Output) != "0\n" {
		t.Errorf("processes that have ended and stay: %s", out.Output)
	}
	applyCron(t, a, jobs...)

	// A start while the job runs does nothing.
	startCron(t, a, 5)
	within(t, 10*time.Second, "job 5 runs", func() bool { return inFile("/var/www/a.test/runs", "start")() })
	startCron(t, a, 5)
	output(t, "/usr/bin/systemctl", "start", "--no-block", cronUnit(a, 5))
	time.Sleep(2 * time.Second)
	if out := cronOutput(t, a, 5); !out.Running || out.Last == nil || !out.Last.End.IsZero() {
		t.Errorf("job 5 while it runs: %+v %+v", out, out.Last)
	}
	// A new schedule does not end it.
	jobs[4] = cronJobSpec(t, 5, "0 1 29 2 *", jobs[4].Command)
	applyCron(t, a, jobs...)
	if out := cronOutput(t, a, 5); !out.Running {
		t.Error("the change of the schedule ended the job")
	}
	since := time.Now().Add(-time.Minute)
	put(t, a, "go", "")
	ranSince(t, a, 5, since, 20*time.Second)
	if runs, _ := os.ReadFile("/var/www/a.test/runs"); string(runs) != "start\nend\n" {
		t.Errorf("job 5 ran more than once: %q", runs)
	}

	// Stop ends a run, and keeps the job.
	if err := os.Remove("/var/www/a.test/go"); err != nil {
		t.Fatal(err)
	}
	since = time.Now()
	startCron(t, a, 5)
	within(t, 10*time.Second, "job 5 has recorded its start", func() bool {
		out = cronOutput(t, a, 5)
		return out.Running && out.Last != nil && out.Last.Start.After(since)
	})
	if _, err := call[struct{}](t, api.OpCronStop, api.CronRef{Site: a.Domain, ID: 5}); err != nil {
		t.Fatal(err)
	}
	if out = cronOutput(t, a, 5); out.Running || out.Last == nil || !out.Last.Start.After(since) || out.Last.Signal != 15 {
		t.Errorf("the stopped job: %+v %+v", out, out.Last)
	}
	put(t, a, "go", "")

	// Output without end: little memory and disk.
	out = runNow(t, a, 7)
	if !out.Last.Truncated || len(out.Output) != api.CronOutputLimit || !strings.HasSuffix(string(out.Output), "y\nTHE END\n") || out.Last.ExitCode != 0 {
		t.Errorf("job 7: %+v, %d bytes", out.Last, len(out.Output))
	}
	small := func() {
		t.Helper()
		kB, _ := strconv.Atoi(strings.Fields(output(t, "/usr/bin/du", "-sk", "/var/www/a.test"))[0])
		if kB > 1024 {
			t.Errorf("the site directory has %d kB", kB)
		}
	}
	small()

	// Memory: the command ends, the result is recorded, the server goes on.
	out = runNow(t, a, 8)
	if out.Last.Signal != 0 && out.Last.Signal != 9 || out.Last.Signal == 0 && !strings.Contains(string(out.Output), "Killed") {
		t.Errorf("job 8: %+v %q", out.Last, out.Output)
	}
	if x := get(t, "http://b.test/"); x.body != "fine" {
		t.Errorf("b: %d %q", x.status, x.body)
	}

	// A job that writes forever, seen while it runs, and stopped by its removal.
	jobs[6] = cronJobSpec(t, 7, never, "yes")
	applyCron(t, a, jobs...)
	startCron(t, a, 7)
	within(t, 20*time.Second, "output while it runs", func() bool {
		out = cronOutput(t, a, 7)
		return out.Running && strings.HasPrefix(string(out.Output), "y\n")
	})
	time.Sleep(3 * time.Second)
	if memory, err := strconv.Atoi(property(t, cronUnit(a, 7), "MemoryCurrent")); err != nil || memory > 100<<20 {
		t.Errorf("a flood takes %d bytes of memory (%v)", memory, err)
	}
	small()
	// A request that does not say what goes could mean that all others do.
	incomplete := map[string]any{"Site": a.Domain, "User": a.User, "Jobs": append(jobs[:6:6], jobs[7:]...)}
	if _, err := call[struct{}](t, api.OpCronApply, incomplete); err == nil || !strings.Contains(err.Error(), "it is missing which cron jobs are to go") || !cronOutput(t, a, 7).Running {
		t.Errorf("a request without what goes: %v", err)
	}
	applyCron(t, a, append(jobs[:6:6], jobs[7:]...)...)
	if state := property(t, cronUnit(a, 7), "LoadState"); state != "not-found" || exists("/var/www/a.test/.sp/cron/7.log")() {
		t.Errorf("the removed job: %s", state)
	}

	// A fork bomb stays within the limit, and others are not starved.
	jobs[6] = cronJobSpec(t, 10, never, "bomb() { bomb | bomb & }; bomb; sleep 30; echo over")
	applyCron(t, a, jobs...)
	startCron(t, a, 10)
	time.Sleep(5 * time.Second)
	tasks, err := strconv.Atoi(property(t, slice, "TasksCurrent"))
	if err != nil || tasks > 1024 || tasks < 500 {
		t.Errorf("the fork bomb has %d tasks (%v)", tasks, err)
	}
	if x := get(t, "http://b.test/"); x.body != "fine" {
		t.Errorf("b during the bomb: %d %q", x.status, x.body)
	}
	applyCron(t, b, cronJobSpec(t, 100, never, "echo of b"), cronJobSpec(t, 101, never, "sleep 600"))
	if got := runNow(t, b, 100); string(got.Output) != "of b\n" {
		t.Errorf("a job of b during the bomb: %q", got.Output)
	}
	// What the panel says about the bomb.
	if st, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: a.Domain}); err != nil {
		t.Error(err)
	} else {
		for _, j := range st.Jobs {
			if j.ID == 10 {
				t.Logf("during the fork bomb: running %v, problem %q, last %+v", j.Running, j.Problem, j.Last)
			}
		}
	}
	applyCron(t, a, append(jobs[:6:6], jobs[7:]...)...)
	within(t, 30*time.Second, "the processes of the bomb end", func() bool {
		return property(t, cronUnit(a, 10), "LoadState") == "not-found" && len(processesOf(uid)) <= 8
	})

	// cron starts it by itself at the next minute.
	within(t, time.Until(applied.Add(150*time.Second))+time.Second, "cron runs the job", func() bool { return exists("/var/www/a.test/minutes")() })
	stamp, _ := os.ReadFile("/var/www/a.test/minutes")
	first, _ := strconv.ParseInt(strings.Fields(string(stamp) + " 0")[0], 10, 64)
	if second := time.Unix(first, 0).Second(); first < applied.Unix() || second > 10 {
		t.Errorf("cron ran the job at %v, applied %v", time.Unix(first, 0), applied)
	}
	st, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: a.Domain})
	if err != nil || st.Problem != "" || st.Zone == "" {
		t.Fatalf("status %+v, %v", st, err)
	}
	for _, j := range st.Jobs {
		if j.ID == 9 && (j.Last == nil || j.Next.Before(time.Now()) || j.Next.Second() != 0) {
			t.Errorf("job 9: %+v", j)
		}
	}
	output(t, "/usr/bin/systemctl", "stop", "cron.service")
	if st, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: a.Domain}); err != nil || !strings.Contains(st.Problem, "cron daemon") {
		t.Errorf("without the daemon: %q, %v", st.Problem, err)
	}
	output(t, "/usr/bin/systemctl", "start", "cron.service")

	// Another version of PHP.
	a.PHP.Version = parse(t, ident.ParsePHPVersion, "8.4")
	mustApply(t, a)
	if got := runNow(t, a, 1); !strings.Contains(string(got.Output), "\nPHP 8.4.") {
		t.Errorf("after the change of the version: %q", got.Output)
	}

	// A disabled site runs nothing, and what runs ends.
	if err := os.Remove("/var/www/a.test/go"); err != nil {
		t.Fatal(err)
	}
	startCron(t, a, 5)
	within(t, 10*time.Second, "job 5 runs", func() bool { return property(t, cronUnit(a, 5), "ActiveState") == "activating" })
	a.Enabled = false
	mustApply(t, a)
	if exists(table)() {
		t.Error("a disabled site has " + table)
	}
	if state := property(t, cronUnit(a, 5), "ActiveState"); state == "activating" || state == "active" {
		t.Errorf("job 5 of the disabled site is %s", state)
	}
	if _, err := call[struct{}](t, api.OpCronRun, api.CronStart{Site: a.Domain, ID: 1}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("run on a disabled site: %v", err)
	}
	checkHealthy(t, a)
	a.Enabled = true
	mustApply(t, a)
	checkHealthy(t, a)
	if !exists(table)() {
		t.Error("the jobs do not come back")
	}
	a.Kind, a.PHP = api.KindStatic, nil
	mustApply(t, a)
	if exists("/etc/simple-panel/bin/" + a.User.String())() {
		t.Error("a static site has a php")
	}
	checkHealthy(t, a)
	runNow(t, a, 1)

	// Deletion ends what runs.
	startCron(t, a, 5)
	within(t, 10*time.Second, "job 5 runs", func() bool { return property(t, cronUnit(a, 5), "ActiveState") == "activating" })
	mustDelete(t, a)
	if left := remains(t, a, uid); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	if got := runNow(t, b, 100); string(got.Output) != "of b\n" {
		t.Errorf("a job of b after the deletion: %q", got.Output)
	}
}

// TestCronReboot runs twice: run.sh reboots the VM when the reboot file is there.
func TestCronReboot(t *testing.T) {
	spec := phpSpec(t, "a.test", "8.3")
	data, err := os.ReadFile(rebootFile)
	if err != nil {
		webServer(t)
		needCron(t)
		mustApply(t, spec)
		applyCron(t, spec, cronJobSpec(t, 1, "* * * * *", "date +%s >> minutes; php -v | head -n 1"))
		if err := os.WriteFile(rebootFile, []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.Remove(rebootFile); err != nil {
		t.Fatal(err)
	}
	before, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	// cron needs neither the agent nor the panel.
	booted := time.Now()
	within(t, 3*time.Minute, "a run after the reboot", func() bool {
		fields := strings.Fields(string(readOptional("/var/www/a.test/minutes")))
		if len(fields) == 0 {
			return false
		}
		last, _ := strconv.ParseInt(fields[len(fields)-1], 10, 64)
		return last > before && last >= booted.Add(-2*time.Minute).Unix()
	})
	startAgent(t)
	out := ranSince(t, spec, 1, time.Unix(before, 0), time.Minute)
	if out.Last.ExitCode != 0 || !strings.HasPrefix(string(out.Output), "PHP 8.3.") {
		t.Errorf("%+v %q", out.Last, out.Output)
	}
	checkHealthy(t, spec)
}

// One site takes the memory of a server without swap bit by bit. What others have just used stays there, so they get their answers
// until the kernel has ended the job. Otherwise all of them would wait for a quarter of a minute or for many minutes.
func TestCronJobThatTakesTheMemory(t *testing.T) {
	webServer(t)
	needCron(t)
	if swaps := strings.Count(string(readOptional("/proc/swaps")), "\n"); swaps != 1 {
		t.Fatal("this VM has swap")
	}
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	put(t, b, "public/index.php", `<?php echo shell_exec("php -r 'echo \"fine\";'");`)
	// The last of the memory goes slowly: that is when the kernel throws away the programs of others.
	put(t, a, "taker.py", `import re, time
free = int(re.search('MemAvailable: +([0-9]+)', open('/proc/meminfo').read())[1]) >> 10
taken = []
while True:
    taken.append(bytearray(b'x' * (1 << 20)))
    if len(taken) > free - 250: time.sleep(0.05)
`)
	applyCron(t, a, cronJobSpec(t, 1, never, "tail /dev/zero"), cronJobSpec(t, 2, never, "python3 taker.py"))
	// Without this, everybody is stopped in about every second run of what follows, so that alone would not find it each time.
	if got := string(readOptional("/sys/kernel/mm/lru_gen/min_ttl_ms")); got != "1000\n" {
		t.Errorf("min_ttl_ms is %q", got)
	}
	// The first one empties the memory of what nobody needs any more. It is the second one that has stopped everybody.
	for _, id := range []int64{1, 2, 1, 2} {
		since := time.Now()
		startCron(t, a, id)
		var slowest time.Duration
		var out api.CronOutput
		for deadline := since.Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			asked := time.Now()
			x, err := request("http://b.test/", nil)
			if slowest = max(slowest, time.Since(asked)); slowest > 5*time.Second || err != nil || x.body != "fine" {
				os.WriteFile("/sys/fs/cgroup"+property(t, cronUnit(a, int(id)), "ControlGroup")+"/cgroup.kill", []byte("1"), 0) // or nobody gets any further
				t.Fatalf("job %d: the other site had to wait for %v: %v %d %q", id, slowest, err, x.status, x.body)
			}
			if out = cronOutput(t, a, id); !out.Running && out.Last != nil && out.Last.Start.After(since) && !out.Last.End.IsZero() {
				break
			}
		}
		t.Logf("job %d: slowest answer after %v", id, slowest)
		if out.Running || out.Last == nil || out.Last.Signal != 9 && !strings.Contains(string(out.Output), "Killed") {
			t.Errorf("job %d: %+v %q", id, out.Last, out.Output)
		}
	}
}

func readOptional(path string) []byte {
	data, _ := os.ReadFile(path)
	return data
}

// processesOf returns the processes of a user.
func processesOf(uid uint32) []string {
	out, _ := exec.Command("/usr/bin/pgrep", "--uid", strconv.Itoa(int(uid))).Output()
	return strings.Fields(string(out))
}

// A job that is deleted a moment before cron would start it again, and takes a
// while to stop.
func TestCronDeleteAtTheMinute(t *testing.T) {
	webServer(t)
	needCron(t)
	a := phpSpec(t, "a.test", "8.4")
	mustApply(t, a)
	uid := siteUser(t, a).Uid
	// cron-run gives it a few seconds, as it ignores being asked to end.
	slow := cronJobSpec(t, 1, "* * * * *", "date +%s >> slow; trap '' TERM; sleep 1000")
	kept := cronJobSpec(t, 2, "* * * * *", "date +%s >> kept")
	applyCron(t, a, slow, kept)
	// cron has read the table once it has run a job.
	within(t, 90*time.Second, "cron runs the jobs", func() bool {
		return exists("/var/www/a.test/kept")() && exists("/var/www/a.test/slow")()
	})
	time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute - time.Second)))
	starts := len(strings.Fields(string(readOptional("/var/www/a.test/slow"))))
	keptRuns := len(strings.Fields(string(readOptional("/var/www/a.test/kept"))))
	applyCron(t, a, kept)
	// Past the minute, and the one after it.
	within(t, 90*time.Second, "cron goes on with the job that stays", func() bool {
		return len(strings.Fields(string(readOptional("/var/www/a.test/kept")))) >= keptRuns+2
	})
	if got := len(strings.Fields(string(readOptional("/var/www/a.test/slow")))); got != starts {
		t.Errorf("the deleted job started %d more times", got-starts)
	}
	table := string(readOptional("/etc/cron.d/sp-" + a.User.String()))
	if strings.Contains(table, cronUnit(a, 1)) || !strings.Contains(table, cronUnit(a, 2)) {
		t.Errorf("the table is %q", table)
	}
	if state := property(t, cronUnit(a, 1), "LoadState"); state != "not-found" {
		t.Errorf("the unit of the deleted job is %s", state)
	}
	if left := processesOf(uid); len(left) > 3 { // PHP
		t.Errorf("processes of the site: %v", left)
	}
	if out, _ := exec.Command("/usr/bin/pgrep", "--uid", strconv.Itoa(int(uid)), "--full", "sleep 1000").Output(); len(out) > 0 {
		t.Errorf("the deleted job still runs: %s", out)
	}
}
