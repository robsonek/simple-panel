//go:build vm

package vm

import (
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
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

// reloadsOf counts how often the PHP of a site was reloaded.
func reloadsOf(spec api.SiteSpec) int {
	return strings.Count(string(readOptional("/var/log/simple-panel/sites/"+spec.Domain.String()+"/php.log")), "Reloading in progress")
}

// setUpWith has a package set up this server, and returns a browser of its owner.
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
