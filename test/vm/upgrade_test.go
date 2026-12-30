//go:build vm

package vm

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// releasedDeb is the package of a release, which run.sh makes from its tag, see build_released there.
func releasedDeb(version string) string { return "/tmp/simple-panel_released-" + version + ".deb" }

// newestReleased returns the version of the package of a release that run.sh has put here.
func newestReleased(t *testing.T) string {
	t.Helper()
	debs, err := filepath.Glob(releasedDeb("*"))
	if err != nil || len(debs) != 1 {
		t.Fatalf("the packages of releases: %q, %v", debs, err)
	}
	return regexp.MustCompile(`released-(.*)\.deb$`).FindStringSubmatch(debs[0])[1]
}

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

// TestUpgradeFromTheNewestRelease runs before each release is signed: a server of the newest one before it, which run.sh finds by
// its tag, gets this version while people visit its sites. Nobody may notice, and each site has to stay on its own.
//
// The release changes with time, so this only does what every version since 0.7.0 can. No test is for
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
