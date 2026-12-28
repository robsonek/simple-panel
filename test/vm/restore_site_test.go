//go:build vm

package vm

import (
	"fmt"
	"html"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// backupChoice finds the backups that a form offers: the value of each, and what it says.
var backupChoice = regexp.MustCompile(`<option value="((?:local|remote) [0-9a-f]{64})"[^>]*>([^<]*)</option>`)

// TestRestoreOfADeletedSiteInThePanel deletes a site as root does, and brings it back with the
// button of the panel: while the panel lists it, once it does not, and with a panel that is
// restarted in the middle.
func TestRestoreOfADeletedSiteInThePanel(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	needCron(t)
	needSandbox(t)
	b := signedInPanel(t)
	needBackups(t)
	outsideNetwork(t)

	spec, password := shop(t, "shop.test", "8.4", "shop")
	applyCron(t, spec, cronJobSpec(t, 7, "* * * * *", "echo ran >>/var/www/shop.test/ran.txt"))
	key, public := newKey(t, "ola")
	applyKeys(t, spec, public)
	mustSetRedis(t, spec, []string{"second 64 refuse"})
	// Its network is closed, with exceptions, which no page shows yet.
	aptGet(t, "install", "nftables")
	database := parse(t, ident.ParsePort, "5432")
	spec.Network = api.NetworkSpec{Closed: true, Ports: []ident.Port{parse(t, ident.ParsePort, "3000")}, Networks: []api.NetworkAccess{{Network: netip.MustParsePrefix("10.0.0.5/32"), Port: &database}}}
	mustApply(t, spec)
	const restoreForm = "/backups/restore/shop.test"
	path := func() string {
		t.Helper()
		m := regexp.MustCompile(`<a href="(/sites/\d+)">shop\.test</a>`).FindStringSubmatch(b.get(t, "/sites").body)
		if m == nil {
			t.Fatal("the panel does not list the site")
		}
		return m[1]
	}
	site := path() // which takes it over
	mustRun(t, "backup", "run", "--site", "shop.test")
	good := siteBackups(t, spec).Snapshots[0]
	inRedis(t, spec, "second", "SET", "job", "of the site before")

	// Since that backup, the site has been changed on the server and in the panel.
	changeShop(t, spec, "shop", password)
	question := b.post(t, site+"/settings", url.Values{"version": {versionOn(t, b.get(t, site+"/settings"))}, "enabled": {"on"}, "kind": {"php"}, "php": {"8.4"}, "public_dir": {"public"}, "aliases": {"later.test"}})
	job(t, b, b.confirm(t, site+"/settings", question, "later.test"), "Succeeded")

	restore := func(page answer) answer {
		t.Helper()
		if page.status != 200 {
			t.Fatalf("no form: %d %s", page.status, page.body)
		}
		choices := backupChoice.FindAllStringSubmatch(page.body, -1)
		if !slices.ContainsFunc(choices, func(c []string) bool { return strings.Contains(c[2], "before a deletion") }) {
			t.Errorf("the backup of the deletion is not offered: %q", choices)
		}
		form := url.Values{"version": {versionOn(t, page)}, "backup": {good.Place + " " + good.ID}}
		question := b.post(t, restoreForm, form)
		if !strings.Contains(question.body, "Allowed again:</strong> port 3000 of this server and 10.0.0.5 port 5432.") || !strings.Contains(question.body, "At port 3000:</strong>") {
			t.Errorf("the question does not name the exceptions of the backup: %s", question.body)
		}
		return b.confirm(t, restoreForm, question, "This brings shop.test back from the backup of "+good.Time.UTC().Format("2 Jan 2006, 15:04:05 UTC"))
	}
	isBack := func(when string) {
		t.Helper()
		page := b.get(t, path())
		if !strings.Contains(page.body, ">Active</span>") || strings.Contains(page.body, "later.test") {
			t.Errorf("%s: the panel shows %s", when, page.body)
		}
		if server := b.get(t, path()+"/server"); !strings.Contains(server.body, "The server matches the settings.") {
			t.Errorf("%s: on the server: %s", when, server.body)
		}
		if tab := b.get(t, path()+"/cron"); !strings.Contains(html.UnescapeString(tab.body), "echo ran >>/var/www/shop.test/ran.txt") {
			t.Errorf("%s: the tab Cron: %s", when, tab.body)
		}
		rules, record := string(readOptional(networkRules)), string(readOptional("/etc/simple-panel/sites/shop.test.json"))
		if !strings.Contains(record, "10.0.0.5/32") || !strings.Contains(rules, " . 3000 }") || !strings.Contains(rules, " . 10.0.0.5/32 . 5432 }") {
			t.Errorf("%s: the network of the site is another one: %s", when, record)
		}
		checkShop(t, spec, "apple one")
		checkObjects(t, spec, "shop", password)
		checkHealthy(t, spec)
		checkNoLeftovers(t)
		if out, code := (visitorOf{t, clientIP(2), spec, key}).run("cat version"); code != 0 || strings.TrimSpace(out) != "one" {
			t.Errorf("%s: over SSH: %d %s", when, code, out)
		}
		if status := redisStatus(t, spec, "second"); !status.Refuse || status.MemoryMB != 64 || status.Problem != "" {
			t.Errorf("%s: Redis: %+v", when, status)
		}
		wantInRedis(t, when, spec, "second", "0", "DBSIZE") // the jobs belong to the site before
		inRedis(t, spec, "second", "SET", "job", "of the site before")
		os.Remove("/var/www/shop.test/ran.txt")
		within(t, 90*time.Second, when+": the cron job runs again", exists("/var/www/shop.test/ran.txt"))
	}
	deleted := func() {
		t.Helper()
		afterRestoreBackup(t)
		mustRun(t, "site", "delete", "shop.test", "--yes")
		if exists("/var/www/shop.test")() {
			t.Fatal("the site is still there")
		}
	}

	deleted()
	if overview := b.get(t, site+"/server"); !strings.Contains(overview.body, `href="`+site+`/backups">Restore it from a backup`) {
		t.Errorf("the overview has no way to the backups: %s", overview.body)
	}
	tab := b.get(t, site+"/backups")
	if strings.Contains(tab.body, "Back up now") || strings.Contains(tab.body, "disabled") {
		t.Errorf("the tab has forms that nobody can use: %s", tab.body)
	}
	job(t, b, restore(tab), "Succeeded")
	isBack("listed")

	// It is there now, and nothing brings it back a second time.
	put(t, spec, "version", "three")
	form := url.Values{"version": {versionOn(t, b.get(t, site+"/backups"))}, "backup": {good.Place + " " + good.ID}}
	if again := b.post(t, restoreForm, form); again.status != http.StatusConflict || !strings.Contains(again.body, "The server has this site, so it was not restored.") {
		t.Errorf("a second time: %d %s", again.status, again.body)
	}
	if _, err := call[struct{}](t, api.OpSiteRestore, api.SiteRestore{Site: spec.Domain, Place: good.Place, Snapshot: good.ID}); err == nil || !strings.Contains(err.Error(), "is on this server already") {
		t.Errorf("a web process that does not look: %v", err)
	}
	checkShop(t, spec, "apple three")

	// The panel forgets the site as well.
	deleted()
	settings := b.get(t, site+"/settings")
	b.confirmDeletion(t, site, settings, "shop.test")
	if list := b.get(t, "/sites"); strings.Contains(list.body, ">shop.test</a>") {
		t.Fatalf("the panel still lists it: %s", list.body)
	}
	if list := b.get(t, "/backups"); !strings.Contains(list.body, `href="`+restoreForm+`"`) {
		t.Errorf("the page Backups does not lead to the restore: %s", list.body)
	}

	// Another site has its name by now.
	other := phpSpec(t, "other.test", "8.4")
	other.Aliases = append(other.Aliases, spec.Domain)
	mustApply(t, other)
	if _, err := call[struct{}](t, api.OpSiteRestore, api.SiteRestore{Site: spec.Domain, Place: good.Place, Snapshot: good.ID}); err == nil || !strings.Contains(err.Error(), "shop.test already belongs to the site other.test") {
		t.Errorf("a name of another site: %v", err)
	}
	mustDelete(t, other)
	checkNoLeftovers(t)

	job(t, b, restore(b.get(t, restoreForm)), "Succeeded")
	isBack("not listed")

	// The panel is restarted while the restore runs, which waits for another change of the server.
	deleted()
	site = path()
	busy, err := os.OpenFile("/run/simple-panel-agent.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	page := b.get(t, site+"/backups")
	if err := syscall.Flock(int(busy.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	started := restore(page)
	unit := "simple-panel-restore-" + spec.User.String() + ".service"
	within(t, time.Minute, "the restore runs", func() bool { return property(t, unit, "ActiveState") == "active" })
	output(t, "/usr/bin/systemctl", "restart", devServe)
	eventually(t, "the panel is back", func() bool { a, err := b.try("GET", "/jobs", nil); return err == nil && a.status == 200 })
	job(t, b, started, "Interrupted")
	if state := property(t, unit, "ActiveState"); state != "active" {
		t.Errorf("the restore is %s after the restart of the panel", state)
	}
	tab = b.get(t, site+"/backups")
	if !strings.Contains(tab.body, "it goes on by itself") || !strings.Contains(tab.body, "A backup or a restore is running") {
		t.Errorf("the page does not say how it goes on: %s", tab.body)
	}
	// Nobody creates or deletes the site meanwhile, neither in the panel nor past it.
	for what, a := range map[string]answer{
		"the deletion":    b.post(t, site+"/delete", url.Values{"version": {versionOn(t, tab)}, "confirm_domain": {"shop.test"}}),
		"a new beginning": b.post(t, site+"/recreate", url.Values{"version": {versionOn(t, tab)}}),
	} {
		if a.status != http.StatusConflict || !strings.Contains(a.body, "A restore of this site is running, so nothing was done.") {
			t.Errorf("%s: %d %s", what, a.status, a.body)
		}
	}
	past := make(chan error, 1)
	go func() {
		_, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: spec.Domain})
		past <- err
	}()
	time.Sleep(3 * time.Second)
	if err := syscall.Flock(int(busy.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := <-past; err == nil || !strings.Contains(err.Error(), "shop.test has come to this server in the meantime, so nothing was deleted") {
		t.Errorf("a deletion that waited: %v", err)
	}
	empty := phpSpec(t, "shop.test", "8.4")
	empty.Kind, empty.PHP = api.KindStatic, nil
	if _, err := call[struct{}](t, api.OpSiteApply, api.SiteApply{SiteSpec: empty, New: true}); err == nil || !strings.Contains(err.Error(), "shop.test is on this server already, with settings of its own") {
		t.Errorf("a creation that waited: %v", err)
	}
	within(t, 3*time.Minute, "the restore ends", func() bool { return property(t, unit, "ActiveState") != "active" })
	isBack("after the restart")
	if t.Failed() {
		t.Logf("%s", output(t, "/usr/bin/journalctl", "--no-pager", "--quiet", "--unit="+unit))
	}
}

// job waits until the job has ended to which an answer leads, and looks how.
func job(t *testing.T, b *browser, started answer, want string) {
	t.Helper()
	path := started.header.Get("Location")
	if started.status != http.StatusSeeOther || !strings.HasPrefix(path, "/jobs/") {
		t.Fatalf("no job: %d %s", started.status, started.body)
	}
	var page answer
	if !becomes(5*time.Minute, func() bool {
		page = b.get(t, path)
		return page.status == 200 && !strings.Contains(page.body, "hx-trigger")
	}) || !strings.Contains(page.body, fmt.Sprintf(">%s</span>", want)) && !strings.Contains(page.body, "</span>"+want+"</span>") {
		t.Fatalf("the job is not %s: %s", want, page.body)
	}
}

// confirmDeletion deletes a site in the panel that the server does not have any more.
func (b *browser) confirmDeletion(t *testing.T, site string, settings answer, name string) {
	t.Helper()
	form := url.Values{"version": {versionOn(t, settings)}, "confirm_domain": {name}}
	job(t, b, b.confirm(t, site+"/delete", b.post(t, site+"/delete", form), "The server does not have "+name), "Succeeded")
}
