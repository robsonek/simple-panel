//go:build vm

package vm

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// releasedDeb is the package of a release, which run.sh makes from its tag, see released_by there.
func releasedDeb(version string) string { return "/tmp/simple-panel_released-" + version + ".deb" }

// newestReleased returns the highest version among the packages of releases that run.sh has put here: other tests of the same run may
// have asked for older ones.
func newestReleased(t *testing.T) string {
	t.Helper()
	debs, err := filepath.Glob(releasedDeb("*"))
	if err != nil || len(debs) == 0 {
		t.Fatalf("no package of a release: %q, %v", debs, err)
	}
	version := ""
	highest := []int{}
	for _, deb := range debs {
		var numbers [3]int
		one := regexp.MustCompile(`released-(.*)\.deb$`).FindStringSubmatch(deb)[1]
		if _, err := fmt.Sscanf(one, "%d.%d.%d", &numbers[0], &numbers[1], &numbers[2]); err != nil {
			t.Fatalf("%s: %v", deb, err)
		}
		if slices.Compare(numbers[:], highest) > 0 {
			version, highest = one, numbers[:]
		}
	}
	return version
}

// blogApp has what matters of WordPress here: one file that answers every address, and one for what is
// due.
const (
	blogApp  = `<?php echo str_starts_with($_SERVER['REQUEST_URI'], '/2026/12/post-') ? 'post' : 'home';`
	blogCron = `<?php file_put_contents(__DIR__ . '/../ticks', time() . "\n", FILE_APPEND);`
)

// addCronJob adds a job in the panel and returns its number.
func (b *browser) addCronJob(t *testing.T, site, schedule, command string) (id int64) {
	t.Helper()
	form := url.Values{"cron_version": {b.fieldOf(t, site+"/cron", "cron_version")}, "schedule": {schedule}, "command": {command}, "enabled": {"on"}}
	question := b.post(t, site+"/cron", form)
	b.jobSucceeds(t, "a cron job", b.confirm(t, site+"/cron", question, "This adds a cron job"))
	for _, m := range regexp.MustCompile(`href="`+site+`/cron/(\d+)"`).FindAllStringSubmatch(b.get(t, site+"/cron").body, -1) {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		id = max(id, n) // they grow
	}
	return id
}

// fieldOf reads a hidden field of a page.
func (b *browser) fieldOf(t *testing.T, path, name string) string {
	t.Helper()
	page := b.get(t, path)
	m := regexp.MustCompile(`name="` + name + `" value="([^"]+)"`).FindStringSubmatch(page.body)
	if m == nil {
		t.Fatalf("%s has no %s: %d %s", path, name, page.status, page.body)
	}
	return m[1]
}

func (b *browser) jobSucceeds(t *testing.T, what string, a answer) {
	t.Helper()
	if status, log := b.jobEnds(t, what, started(t, what, a)); status != "Succeeded" {
		t.Fatalf("%s: %s %q", what, status, log)
	}
}

// ticksOf returns the minutes in which a job of a site has run, one entry for each run.
func ticksOf(t *testing.T, spec api.SiteSpec) (minutes []int) {
	t.Helper()
	for line := range strings.Lines(string(readOptional("/var/www/" + spec.Domain.String() + "/ticks"))) {
		seconds, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil {
			t.Fatal(err)
		}
		minutes = append(minutes, seconds/60)
	}
	return minutes
}

// reloadsOf counts how often the PHP of a site was reloaded.
func reloadsOf(spec api.SiteSpec) int {
	return strings.Count(string(readOptional("/var/log/simple-panel/sites/"+spec.Domain.String()+"/php.log")), "Reloading in progress")
}

// setUpBy has a release set up this server, and returns a browser of its owner.
func setUpBy(t *testing.T, version string) *browser {
	t.Helper()
	return setUpWith(t, releasedDeb(version), version)
}

// setUpWith is setUpBy for any package.
func setUpWith(t *testing.T, deb, version string) *browser {
	t.Helper()
	needCleanBase(t)
	exec.Command("cloud-init", "status", "--wait").Run()
	idleDailyApt(t)
	if err := os.Remove("/usr/bin/simple-panel"); err != nil {
		t.Fatal(err)
	}
	installDeb(t, deb)
	checkInstalled(t, version)
	outsideNetwork(t)
	startedByAdmin(t)
	_, public := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	noNightlyBackup(t)
	refreshed(t)
	b := newBrowser(clientIP(2))
	b.gate = out.gate(t)
	b.signIn(t, "admin", b.createAccount(t, out.link(t), "admin"))
	return b
}

// noNightlyBackup lets the timer of the backups wait for a day that no test sees. Otherwise a test that runs at night
// has one backup more than it has made. The timer stays on, also over an upgrade, so nothing warns of it.
func noNightlyBackup(t *testing.T) {
	t.Helper()
	const dir = "/run/systemd/system/" + backupTimer + ".d"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/zz-test.conf", "[Timer]\nOnCalendar=\nOnCalendar=2099-01-01\nRandomizedDelaySec=0\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", backupTimer)
	if next := property(t, backupTimer, "NextElapseUSecRealtime"); !strings.Contains(next, "2099") {
		t.Fatalf("the next backup is at %q", next)
	}
}

// upgradeJobs are the numbers of the cron jobs in the test below.
type upgradeJobs struct{ ticks, blog, long int64 }

// A server that a release has set up gets the present version while people visit its sites and cron jobs
// run. Everything about it was made in the panel, as an owner does it.
func TestUpgradeFrom013(t *testing.T) {
	b := setUpBy(t, "0.1.3")

	shop, blog, static := openSpec(t, "shop.test", setupPHP), openSpec(t, "blog.test", setupPHP), openSpec(t, "static.test", setupPHP)
	for i, form := range []url.Values{
		{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}},
		{"domain": {"blog.test"}, "kind": {"wordpress"}, "php": {setupPHP}, "public_dir": {"public"}},
		{"domain": {"static.test"}, "kind": {"static"}, "public_dir": {"public"}},
	} {
		b.jobSucceeds(t, "site", b.post(t, "/sites", form))
		if page := b.get(t, fmt.Sprintf("/sites/%d", i+1)); !strings.Contains(page.body, form.Get("domain")) {
			t.Fatalf("site %d is not %s: %d", i+1, form.Get("domain"), page.status)
		}
	}
	put(t, shop, "public/index.php", slowly)
	put(t, shop, "public/version.php", `<?php echo file_get_contents(__DIR__ . '/../version');`)
	put(t, shop, "version", "as in the backup")
	put(t, blog, "public/index.php", blogApp)
	put(t, blog, "public/wp-cron.php", blogCron)
	put(t, static, "public/index.html", "static")
	jobs := upgradeJobs{ticks: b.addCronJob(t, "/sites/1", "* * * * *", "date +%s >>ticks")}
	jobs.blog = b.addCronJob(t, "/sites/2", "* * * * *", "php public/wp-cron.php")
	jobs.long = b.addCronJob(t, "/sites/1", never, "echo begun >>long; sleep 75; echo ended >>long")
	mustRun(t, "backup", "run")
	backups := siteBackups(t, shop).Snapshots
	if len(backups) != 1 {
		t.Fatalf("the backup of the release: %+v", backups)
	}
	put(t, shop, "version", "after the backup")
	if strings.Contains(string(readOptional(hostsFile)), telemetryName) {
		t.Fatal("the release has a line for the reports of PHP, so this test proves nothing about it")
	}
	table := string(readOptional("/etc/cron.d/sp-" + shop.User.String()))
	// The release has compressed a log of PHP.
	shopLog := "/var/log/simple-panel/sites/shop.test/php.log"
	for _, line := range []string{"the first day", "the second day", "the third day"} {
		asSite(t, shop, "echo '"+line+"' >>"+shopLog)
		rotate(t)
	}
	if !exists(shopLog + ".3.gz")() {
		t.Fatal("the release has not compressed the log of PHP, so this test proves nothing about it")
	}

	for _, spec := range []api.SiteSpec{shop, blog} {
		within(t, 2*time.Minute, "cron runs for "+spec.Domain.String()+" before the upgrade", func() bool { return len(ticksOf(t, spec)) > 0 })
	}

	// Visitors, and a job that works for longer than the upgrade takes. The upgrade meets the turn of a
	// minute, when cron starts the others.
	visitors := map[string]*traffic{
		"shop": startTraffic("shop.test", func(n int) string {
			if n%10 == 0 {
				return "/?s=3"
			}
			return "/"
		}, says("done ")),
		"blog":   startTraffic("blog.test", func(n int) string { return fmt.Sprintf("/2026/12/post-%d/", n) }, says("post")),
		"static": startTraffic("static.test", func(int) string { return "/" }, says("static")),
	}
	startCron(t, shop, jobs.long)
	time.Sleep(time.Duration((60+54-time.Now().Second())%60) * time.Second)
	before := activations(t)
	units := []string{"nginx.service", "mariadb.service", fpmUnit(shop) + ".service", fpmUnit(blog) + ".service"}
	pids := mainPIDs(t, units...)
	first := time.Now()
	t.Logf("%s", installDeb(t, newDeb))
	// The agent restarts the PHP of the sites meanwhile, which is looked at below.
	maps.DeleteFunc(before, func(unit, _ string) bool { return strings.HasPrefix(unit, "sp-fpm-") })
	checkRestarted(t, before, newVersion)
	for _, spec := range []api.SiteSpec{shop, blog} {
		within(t, time.Minute, spec.Domain.String()+" has its socket", func() bool {
			return property(t, reloadUnit(spec)+".socket", "ActiveState") == "active" && !exists(formerCommand(spec))()
		})
	}
	t.Logf("the sockets were there %s after the upgrade began", time.Since(first).Round(100*time.Millisecond))
	time.Sleep(15 * time.Second) // requests that wait for the reload have ended, and nothing comes later
	for _, spec := range []api.SiteSpec{shop, blog} {
		if n := reloadsOf(spec); n > 1 {
			t.Errorf("the upgrade has reloaded the PHP of %s %d times", spec.Domain, n)
		}
	}
	// Only PHP is restarted, once and because its sandbox has changed since that release. Its visitors do not
	// notice, see below.
	for unit, pid := range mainPIDs(t, units...) {
		if php := strings.HasPrefix(unit, "sp-fpm-"); (pid != pids[unit]) != php {
			t.Errorf("%s: process %s before, and %s after", unit, pids[unit], pid)
		}
		if n := property(t, unit, "NRestarts"); n != "0" {
			t.Errorf("%s has ended by itself %s times", unit, n)
		}
	}
	for name, w := range visitors {
		checkUpgradeFailures(t, name, w.ends(t, name))
	}

	checkUpgradedLogs(t, shop, shopLog)

	// What is new is there, and works.
	for _, spec := range []api.SiteSpec{shop, blog, static} {
		checkHealthy(t, spec)
	}
	// Each site can ask how it is, and a static one has nothing else that runs.
	if state := property(t, "sp-status-"+static.User.String()+".socket", "ActiveState"); state != "active" {
		t.Errorf("the static site cannot ask how it is: %s", state)
	}
	if left, err := exec.Command("/usr/bin/find", "/etc/systemd/system", "/etc/simple-panel/bin", "-path", "*"+static.User.String()+"*", "-not", "-name", "sp-status-*").Output(); err != nil || len(left) > 0 {
		t.Errorf("the static site has %s, %v", left, err)
	}
	for _, spec := range []api.SiteSpec{shop, blog} {
		checkFormerCommandIsGone(t, spec)
	}
	key, visitor := newKey(t, "ola")
	applyKeys(t, shop, visitor)
	if out, code := (visitorOf{t, clientIP(2), shop, key}).run("simple-panel site reload"); code != 0 || out != reloaded {
		t.Errorf("simple-panel site reload over SSH: exit %d %q", code, out)
	}
	if line, _, _ := strings.Cut(string(readOptional(hostsFile)), "\n"); !strings.HasPrefix(line, "0.0.0.0 "+telemetryName+" # simple-panel: ") {
		t.Errorf("%s begins with %q", hostsFile, line)
	}
	if out := mustRun(t, "telemetry"); !strings.Contains(string(out), "stay on this server") {
		t.Errorf("%s", out)
	}

	// The cron jobs are as they were, and none has missed a minute.
	within(t, 2*time.Minute, "the long job ends", func() bool { return string(readOptional("/var/www/shop.test/long")) == "begun\nended\n" })
	if now := string(readOptional("/etc/cron.d/sp-" + shop.User.String())); now != table || table == "" {
		t.Errorf("the table of cron:\n%s\nand before\n%s", now, table)
	}
	last := int(time.Now().Unix() / 60)
	for _, spec := range []api.SiteSpec{shop, blog} {
		within(t, 2*time.Minute, "cron goes on for "+spec.Domain.String(), func() bool { return slices.Contains(ticksOf(t, spec), last+1) })
		ticks := ticksOf(t, spec)
		for i, minute := range ticks {
			if minute != ticks[0]+i {
				t.Errorf("a job of %s ran in the minutes %v", spec.Domain, ticks)
				break
			}
		}
		id := jobs.ticks
		if spec.Domain == blog.Domain {
			id = jobs.blog
		}
		if run := cronStatus(t, spec, id); run.Last == nil || run.Last.ExitCode != 0 || run.Overlap {
			t.Errorf("%s: %+v", spec.Domain, run)
		}
	}

	checkUpgradedPanel(t, b, shop, jobs)

	// A backup of the release brings its state back, to a site that is there and to one that is not.
	backup := backups[0]
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backup.ID, "--from", backup.Place)
	afterRestoreBackup(t)
	version := func() string { return get(t, "http://shop.test/version.php").body }
	if got := version(); got != "as in the backup" {
		t.Errorf("after the restore: %q", got)
	}
	checkAfterOldBackup(t, shop, map[int64]bool{jobs.ticks: true, jobs.long: false})
	mustRun(t, "site", "delete", "shop.test", "--yes", "--without-backup")
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backup.ID, "--from", backup.Place)
	if got := version(); got != "as in the backup" {
		t.Errorf("after the restore of a site that was deleted: %q", got)
	}
	checkAfterOldBackup(t, shop, map[int64]bool{jobs.ticks: false, jobs.long: false})
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend"); failed != "" {
		t.Errorf("failed units:\n%s", failed)
	}
}

// checkFormerCommandIsGone looks at what a site has in place of the command from before version 0.4.
func checkFormerCommandIsGone(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	if exists(formerCommand(spec))() {
		t.Errorf("%s still has %s", spec.Domain, formerCommand(spec))
	}
	if out := asSite(t, spec, reloadCommand); !strings.HasPrefix(out, reloaded) {
		t.Errorf("%s: %q", spec.Domain, out)
	}
}

// A site of 0.3.0 has programs. None starts again because of the upgrade, and then they can do what is new.
func TestUpgradeFrom030(t *testing.T) {
	b := setUpBy(t, "0.3.0")
	shop, off, mine := openSpec(t, "shop.test", setupPHP), openSpec(t, "off.test", setupPHP), openSpec(t, "mine.test", setupPHP)
	for _, spec := range []api.SiteSpec{shop, off, mine} {
		b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {spec.Domain.String()}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	}
	put(t, shop, "public/index.php", "<?php echo 'shop';")
	put(t, shop, "bot.php", `<?php file_put_contents("$argv[1].txt", "begins with " . file_get_contents('release') . "\n", FILE_APPEND);
pcntl_async_signals(true); $ends = false; pcntl_signal(SIGTERM, function () use (&$ends) { $ends = true; }); while (!$ends) usleep(100000);`)
	put(t, shop, "release", "one")
	pages := programsPageOf(t, b, shop)
	add := func(name string) {
		t.Helper()
		b.jobSucceeds(t, "a program", b.confirm(t, pages.path(), pages.send(t, pages.path(), pages.path(), "name", name, "command", "php bot.php "+name), "This adds the program "+name))
	}
	add("queue")
	add("bot")
	begun := func(name string) string { return string(readOptional("/var/www/shop.test/" + name + ".txt")) }
	eventually(t, "both run", func() bool { return begun("queue") == "begins with one\n" && begun("bot") == "begins with one\n" })
	// One site is disabled, and somebody has changed the command of another one.
	off.Enabled = false
	mustApply(t, off)
	for _, spec := range []api.SiteSpec{shop, off, mine} {
		if !exists(formerCommand(spec))() {
			t.Fatalf("the release has not made %s, so this test proves nothing about it", formerCommand(spec))
		}
	}
	appendTo(t, formerCommand(mine), "# mine\n")
	mustRun(t, "backup", "run")
	backups := siteBackups(t, shop).Snapshots
	if len(backups) != 1 {
		t.Fatalf("the backup of the release: %+v", backups)
	}

	units := []string{programUnit(shop, "queue"), programUnit(shop, "bot")}
	pids := mainPIDs(t, units...)
	installDeb(t, newDeb)
	for _, spec := range []api.SiteSpec{shop, off} {
		within(t, time.Minute, spec.Domain.String()+" has the files of this version", func() bool { return !exists(formerCommand(spec))() })
	}
	time.Sleep(15 * time.Second) // nothing comes later
	for unit, pid := range mainPIDs(t, units...) {
		if pid != pids[unit] {
			t.Errorf("the upgrade has restarted %s", unit)
		}
	}
	checkHealthy(t, shop)
	checkHealthy(t, off)
	// Each site can ask how it is, also the one that is disabled.
	for _, spec := range []api.SiteSpec{shop, off, mine} {
		if out := asSite(t, spec, "/usr/bin/simple-panel status"); !strings.HasPrefix(out, spec.Domain.String()+", ") || strings.Contains(out, "no answer") {
			t.Errorf("%s asks how it is: %s", spec.Domain, out)
		}
	}
	page := b.get(t, pages.path())
	if wantPage(t, "the tab", page, ">queue</a>", ">bot</a>", ">Running</span>"); strings.Contains(page.body, "programs/apply") || strings.Contains(page.body, "It is not restarted for new code.") {
		t.Errorf("the tab finds a difference: %s", page.body)
	}
	// What somebody has changed stays until he has the site applied.
	if !exists(formerCommand(mine))() {
		t.Error("the upgrade has deleted what somebody has changed by hand")
	}
	if out := asSite(t, mine, formerCommand(mine)); !strings.Contains(out, "unknown command \"site-reload\"\nusage: simple-panel site reload\n") {
		t.Errorf("the command from before with the present panel: %q", out)
	}
	if state := status(t, mine); !slices.Contains(state.ByHand, formerCommand(mine)) {
		t.Errorf("nobody says that it is there: %+v", state)
	}
	mustApply(t, mine)
	checkHealthy(t, mine)

	// Their scripts are those of the release. They hear of no pause, and whoever asks for one is told what to do.
	put(t, shop, "public/shell.php", shell)
	ola := reloadVisitor(t, shop, "ola")
	lists := map[string]func() string{
		"the site by itself": func() string { return asSite(t, shop, programCommand+"list") },
		"SSH":                func() string { out, _ := ola.run("simple-panel program list"); return out },
		"PHP":                func() string { return php(t, shop, programCommand+"list") },
		"root":               func() string { return string(mustRun(t, "program", "list", "shop.test")) },
	}
	for where, list := range lists {
		if out := strings.Join(strings.Fields(list()), " "); out != "bot running queue running" {
			t.Errorf("%s lists programs from before the upgrade: %q", where, out)
		}
	}
	if out := asSite(t, shop, programCommand+"stop queue"); !strings.Contains(out, "queue was started before the panel was updated, and cannot be paused until it has started once more. Have it do that with \"simple-panel site reload\"") {
		t.Errorf("%q", out)
	}
	if state := programState(t, shop, "queue"); state != api.ProgramRuns {
		t.Errorf("after that it is %s", state)
	}
	b.jobSucceeds(t, "one gets apart", pages.send(t, pages.own("bot"), pages.own("bot"), "newcode", "-"))
	put(t, shop, "release", "two")
	if out := asSite(t, shop, reloadCommand); !strings.HasSuffix(out, "finished what it is doing: queue.\n") {
		t.Errorf("%q", out)
	}
	within(t, 20*time.Second, "one starts again", func() bool { return begun("queue") == "begins with one\nbegins with two\n" })
	if out := asSite(t, shop, programCommand+"stop queue"); !strings.Contains(out, "queue is paused.") {
		t.Errorf("%q", out)
	}
	pages.says(t, "a pause", pages.own("queue"), ">Paused</span>", "simple-panel program start queue")
	if out := asSite(t, shop, programCommand+"start queue"); out != "queue runs.\n" {
		t.Errorf("%q", out)
	}
	if now := mainPIDs(t, units[1])[units[1]]; now != pids[units[1]] || begun("bot") != "begins with one\n" {
		t.Error("the one that is apart was started again")
	}
	// That one still is from before the upgrade. Somebody stops it on the server.
	output(t, "/usr/bin/systemctl", "stop", "--job-mode=ignore-dependencies", programUnit(shop, "bot"))
	for where, list := range lists {
		if out := strings.Join(strings.Fields(list()), " "); out != "bot does not run queue running" {
			t.Errorf("%s lists one that somebody has stopped: %q", where, out)
		}
	}
	output(t, "/usr/bin/systemctl", "start", programUnit(shop, "bot"))

	// A backup of the release brings its programs back, which start again for new code as they did then.
	mustRun(t, "site", "delete", "shop.test", "--yes", "--without-backup")
	afterRestoreBackup(t)
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backups[0].ID, "--from", backups[0].Place)
	if out := asSite(t, shop, reloadCommand); !strings.HasSuffix(out, "finished what it is doing: bot, queue.\n") {
		t.Errorf("after the restore: %q", out)
	}
	checkHealthy(t, shop)
}

// TestUpgradeFromTheNewestRelease runs before each release is signed: a server of the newest one before it, which run.sh finds by
// its tag, gets this version while people visit its sites. Nobody may notice, and each site has to stay on its own.
//
// The release changes with time, so this only does what every version since 0.5.0 can. The tests with a version in their name are for
// what one release in particular has.
func TestUpgradeFromTheNewestRelease(t *testing.T) {
	version := newestReleased(t)
	t.Logf("the newest release is %s", version)
	b := setUpBy(t, version)
	shop, other, static := openSpec(t, "shop.test", setupPHP), openSpec(t, "other.test", setupPHP), openSpec(t, "static.test", setupPHP)
	for _, form := range []url.Values{
		{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}},
		{"domain": {"other.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}},
		{"domain": {"static.test"}, "kind": {"static"}, "public_dir": {"public"}},
	} {
		b.jobSucceeds(t, form.Get("domain"), b.post(t, "/sites", form))
	}
	homes := map[string]string{"shop.test": "ready", "other.test": "SECRET of the other site", "static.test": "static"}
	put(t, shop, "public/index.php", "<?php echo 'ready';")
	put(t, shop, "public/shell.php", shell)
	put(t, shop, "public/reach.php", reachesSSH)
	put(t, shop, "version", "as in the backup")
	put(t, other, "public/index.php", "<?php echo file_get_contents('../secret');")
	put(t, other, "secret", homes["other.test"])
	put(t, static, "public/index.html", homes["static.test"])
	page := siteAddress(t, b, "shop.test")
	b.addCronJob(t, page, "* * * * *", "date +%s >>ticks")
	// cron compares the time of the directory by the second. If it has looked there between the two steps of writing the table, it
	// would only see the job after another change.
	output(t, "/usr/bin/touch", "--date=2 seconds", "/etc/cron.d")
	mustRun(t, "backup", "run")
	backups := siteBackups(t, shop).Snapshots
	if len(backups) != 1 {
		t.Fatalf("the backup of the release: %+v", backups)
	}
	put(t, shop, "version", "after the backup")
	users := map[string]uint32{}
	for _, spec := range []api.SiteSpec{shop, other, static} {
		users[spec.Domain.String()] = siteUser(t, spec).Uid
	}

	visitors := map[string]*traffic{}
	for name := range users {
		visitors[name] = startTraffic(name, func(int) string { return "/" }, says(homes[name]))
	}
	within(t, 2*time.Minute, "cron runs before the upgrade", func() bool { return len(ticksOf(t, shop)) > 0 })
	pids := mainPIDs(t, "nginx.service", "mariadb.service")
	installDeb(t, newDeb)
	upgraded := time.Now()
	checkInstalled(t, newVersion)
	within(t, 3*time.Minute, "the agent has looked at all files", func() bool {
		list, err := call[api.FileList](t, api.OpFileList, struct{}{})
		return err == nil && !list.Looking && len(list.Changed)+len(list.Problems) == 0
	})
	time.Sleep(15 * time.Second) // nothing comes later
	for name, w := range visitors {
		if wrong := w.ends(t, name); len(wrong) > 0 {
			t.Errorf("%s: %d requests went wrong: %q", name, len(wrong), wrong)
		}
	}
	for unit, pid := range mainPIDs(t, "nginx.service", "mariadb.service") {
		if pid != pids[unit] {
			t.Errorf("the upgrade has restarted %s", unit)
		}
	}

	// Each site is still on its own, and has what it had.
	checkUpgradeIsolation(t, shop, users["shop.test"])
	for _, spec := range []api.SiteSpec{shop, other, static} {
		checkHealthy(t, spec)
		if uid := siteUser(t, spec).Uid; uid != users[spec.Domain.String()] {
			t.Errorf("%s had the user %d, and has %d", spec.Domain, users[spec.Domain.String()], uid)
		}
		if !networkClosed(t, spec.Domain.String()) {
			t.Errorf("the upgrade has opened the network of %s", spec.Domain)
		}
	}
	if got := visitsBody(t, "http://shop.test/reach.php"); got != "Connection refused" {
		t.Errorf("a closed site asks for a port of this server: %q", got)
	}
	if got := strings.TrimSpace(php(t, shop, "ls /var/www")); got != "shop.test" {
		t.Errorf("the sites that PHP of a site sees: %q", got)
	}
	for where, run := range map[string]func(command string) string{
		"PHP":  func(command string) string { return php(t, shop, command) },
		"root": func(command string) string { return asSite(t, shop, command) }, // outside of the sandbox, so only the rights count
	} {
		for _, path := range []string{"/var/www/other.test/secret", "/etc/simple-panel/sites/other.test.json", localKey} {
			if out := run("cat " + path + " 2>&1"); strings.Contains(out, "SECRET") || !strings.Contains(out, "Permission denied") && !strings.Contains(out, "No such file") {
				t.Errorf("a site reads %s, started by %s: %q", path, where, out)
			}
		}
	}

	// The panel goes on with the session from before, and cron with its jobs.
	const account = ">admin</span>" // which only those see who are signed in
	for path, want := range map[string]string{"/": account, "/sites": "other.test", "/server": account, "/backups": account, "/jobs": "shop.test",
		page: "shop.test", page + "/cron": "date +%s >>ticks", page + "/backups": "shop.test"} {
		wantPage(t, path, b.get(t, path), account, want)
	}
	b.jobSucceeds(t, "a new site", b.post(t, "/sites", url.Values{"domain": {"new.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	if !networkClosed(t, "new.test") {
		t.Error("a new site is open")
	}
	within(t, 3*time.Minute, "cron runs after the upgrade", func() bool {
		ticks := ticksOf(t, shop)
		return int64(ticks[len(ticks)-1])*60 > upgraded.Unix()
	})

	// A backup of the release brings its state back.
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backups[0].ID, "--from", backups[0].Place)
	afterRestoreBackup(t)
	if got := asSite(t, shop, "cat /var/www/shop.test/version"); got != "as in the backup" {
		t.Errorf("after the restore: %q", got)
	}
	for name, want := range homes {
		if got := visitsBody(t, "http://"+name+"/"); got != want {
			t.Errorf("%s says %q at the end, want %q", name, got, want)
		}
	}
	checkHealthy(t, shop)
	checkHealthy(t, other)
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend"); failed != "" {
		t.Errorf("failed units:\n%s", failed)
	}
}

// checkUpgradedLogs makes sure that root does not read the log of PHP any more, and that nothing of it was lost.
func checkUpgradedLogs(t *testing.T, spec api.SiteSpec, path string) {
	t.Helper()
	if conf := string(readOptional("/etc/logrotate.d/simple-panel")); !strings.Contains(conf, "\tnocompress\n") {
		t.Errorf("the rotation is still that of the release:\n%s", conf)
	}
	asSite(t, spec, "echo 'after the upgrade' >>"+path)
	rotate(t)
	log := everything(t, path)
	for _, line := range []string{"the first day", "the second day", "the third day", "after the upgrade"} {
		if strings.Count(log, line) != 1 {
			t.Errorf("%q is %d times in the logs of PHP", line, strings.Count(log, line))
		}
	}
	if files, err := filepath.Glob(path + ".*"); err != nil || len(files) != 4 || !exists(path+".3.gz")() || !exists(path+".2")() {
		t.Errorf("%q, %v", files, err)
	}
}

// checkUpgradeFailures allows only for requests that PHP has answered while the site had its one reload:
// the PHP of the release does not wait for them yet. No reload makes a site answer with something else.
func checkUpgradeFailures(t *testing.T, name string, wrong []failure) {
	t.Helper()
	if len(wrong) == 0 {
		return
	}
	latest := slices.MaxFunc(wrong, func(a, b failure) int { return a.begin.Compare(b.begin) }).begin
	earliest := slices.MinFunc(wrong, func(a, b failure) int { return a.end.Compare(b.end) }).end
	if slices.ContainsFunc(wrong, func(f failure) bool { return f.other }) {
		t.Errorf("%s: requests were answered with something else: %q", name, wrong)
	}
	if name == "static" || latest.After(earliest) {
		t.Errorf("%s: requests failed that were not under way at one and the same moment: %q", name, wrong)
	}
	t.Logf("%s: the reload has ended %d requests: %q", name, len(wrong), wrong)
}

// checkUpgradedPanel goes on with the session from before the upgrade.
func checkUpgradedPanel(t *testing.T, b *browser, shop api.SiteSpec, jobs upgradeJobs) {
	t.Helper()
	for _, path := range []string{"/", "/sites", "/server", "/backups", "/php", "/firewall", "/jobs", "/account", "/docs/deployment",
		"/sites/1", "/sites/1/settings", "/sites/1/php", "/sites/1/access", "/sites/1/cron", "/sites/1/ssh", "/sites/1/databases", "/sites/1/logs", "/sites/1/backups", "/sites/2/cron", "/sites/3"} {
		if page := b.get(t, path); page.status != 200 {
			t.Errorf("%s: %d", path, page.status)
		}
	}
	if page := b.get(t, "/sites/1/server"); strings.Contains(page.body, "Apply the settings again") {
		t.Errorf("the page of the site finds a difference: %s", page.body)
	}
	// A server that had a password in front of the panel keeps it.
	if b.gate != "" {
		checkGate(t, clientIP(3))
		wantPage(t, "the server page", b.get(t, "/server"), "On, user name: panel")
	}
	// The recommendations are new. What they say depends on the server, but they have to know.
	settings, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{})
	if err != nil || settings.MemoryMB == 0 || settings.SwapMB < 0 || settings.Database == nil {
		t.Errorf("the settings of the server: %+v, %v", settings, err)
	}
	wantPage(t, "the recommendations", b.get(t, "/server"), `id="advice-title"`)
	wantPage(t, "the cron jobs", b.get(t, "/sites/1/cron"), "date +%s >>ticks", "sleep 75")
	wantPage(t, "the cron job of a blog", b.get(t, "/sites/2/cron"), "php public/wp-cron.php")
	wantPage(t, "the form for a cron job", b.get(t, "/sites/2/cron?fill=wordpress-cron"), "The form is filled for the WordPress cron.")
	for _, site := range []string{"/sites/1/cron", "/sites/2/cron"} {
		if page := b.get(t, site); strings.Contains(page.body, "Apply the cron jobs again") {
			t.Errorf("%s: the page finds a difference: %s", site, page.body)
		}
	}

	// A job from before gets a setting that is new.
	page := fmt.Sprintf("/sites/1/cron/%d", jobs.ticks)
	form := url.Values{"cron_version": {b.fieldOf(t, page, "cron_version")}, "schedule": {"* * * * *"}, "command": {"date +%s >>ticks"}, "enabled": {"on"}, "overlap": {"on"}}
	question := b.post(t, page, form)
	b.jobSucceeds(t, "a job may overlap", b.confirm(t, page, question, "This changes a cron job"))
	if job := cronStatus(t, shop, jobs.ticks); !job.Overlap {
		t.Errorf("%+v", job)
	}
	n := len(ticksOf(t, shop))
	within(t, 90*time.Second, "cron starts it", func() bool { return len(ticksOf(t, shop)) > n })
	checkHealthy(t, shop)
}

// checkAfterOldBackup looks at a site that has got a backup of the release. want says which cron
// jobs it has, and whether they may overlap. A restore of a site that is there leaves them alone.
func checkAfterOldBackup(t *testing.T, spec api.SiteSpec, want map[int64]bool) {
	t.Helper()
	checkHealthy(t, spec)
	if !becomes(20*time.Second, func() bool { return asSite(t, spec, reloadCommand) == reloaded }) {
		t.Error("no reload after the restore")
	}
	jobs, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]bool{}
	for _, job := range jobs.Jobs {
		got[job.ID] = job.Overlap
	}
	if !maps.Equal(got, want) {
		t.Errorf("the cron jobs, and whether they may overlap: %v, want %v", got, want)
	}
}
