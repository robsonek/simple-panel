//go:build vm

package vm

import (
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A server of version 0.8.0, the first one from which everything comes along, gets this version: with its sites and their
// settings, the account and its session, the firewall, and a backup that can be restored.
func TestUpgradeFromVersion080(t *testing.T) {
	const page = "<?php echo 'site ', file_get_contents('../version');"
	b := setUpWith(t, "/tmp/simple-panel_released.deb", "0.8.0")
	shop, static := phpSpec(t, "shop.test", setupPHP), phpSpec(t, "static.test", setupPHP)
	b.jobSucceeds(t, "shop.test", b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	b.jobSucceeds(t, "static.test", b.post(t, "/sites", url.Values{"domain": {"static.test"}, "kind": {"static"}, "public_dir": {"public"}}))
	put(t, shop, "public/index.php", page)
	put(t, shop, "version", "of the backup")
	put(t, static, "public/index.html", "static")
	site := siteOnPage(t, b, "shop.test")
	access := url.Values{"version": {b.fieldOf(t, site+"/access", "version")}, "redirects": {"/old /new"}, "http3": {"on"}}
	b.jobSucceeds(t, "the access settings", b.confirm(t, site+"/access", b.post(t, site+"/access", access), "/old"))
	b.addCronJob(t, site, "* * * * *", "echo ran >>ran.txt")
	port := url.Values{"firewall_version": {b.fieldOf(t, "/firewall", "firewall_version")}, "port": {"8099"}, "proto": {"tcp"}, "who": {"all"}}
	b.jobSucceeds(t, "a port", b.confirm(t, "/firewall", b.post(t, "/firewall", port), "8099"))
	mustRun(t, "backup", "run")
	backups := siteBackups(t, shop).Snapshots
	if len(backups) != 1 {
		t.Fatalf("the backup of 0.8.0: %+v", backups)
	}
	put(t, shop, "version", "after the backup")
	users := map[string]uint32{"shop.test": siteUser(t, shop).Uid, "static.test": siteUser(t, static).Uid}
	record := string(readOptional("/etc/simple-panel/sites/shop.test.json"))

	installDeb(t, newDeb)
	checkInstalled(t, newVersion)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	within(t, 3*time.Minute, "the panel answers with the session from before", func() bool {
		a, err := b.try("GET", "/sites", nil)
		return err == nil && a.status == 200
	})
	if left := output(t, "/usr/bin/find", panelDir, "-name", "panel.db-before*"); left != "" { // the schema is the same
		t.Errorf("there is a copy of the database although no step has run: %s", left)
	}
	within(t, 3*time.Minute, "the files of the server are those of this version", func() bool {
		return strings.Contains(string(readOptional("/etc/simple-panel/nginx/sites/panel.conf")), "limit_req_zone") && property(t, "nginx.service", "ActiveState") == "active"
	})

	// All is there, and nothing differs from the server.
	wantPage(t, "sites", b.get(t, "/sites"), ">shop.test</a>", ">static.test</a>")
	wantPage(t, "access", b.get(t, site+"/access"), "/old /new")
	wantPage(t, "cron", b.get(t, site+"/cron"), "echo ran >>ran.txt")
	wantPage(t, "the firewall", b.get(t, "/firewall"), "8099")
	wantPage(t, "the server", b.get(t, site+"/server"), "The server matches the settings.")
	if now := string(readOptional("/etc/simple-panel/sites/shop.test.json")); now != record {
		t.Errorf("the record of the site has changed: %s, was %s", now, record)
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(rules, "8099") {
		t.Errorf("the port is closed: %s", rules)
	}
	answers := func(when, version string) {
		t.Helper()
		for address, want := range map[string]string{"http://shop.test/": "site " + version, "http://static.test/": "static"} {
			var got answer
			within(t, time.Minute, when+": "+address, func() (ok bool) {
				a, err := request(address, nil)
				got = a
				return err == nil && a.status == 200 && a.body == want
			})
			if got.body != want {
				t.Errorf("%s, %s: %d %q", when, address, got.status, got.body)
			}
		}
	}
	answers("after the update", "after the backup")
	for name, uid := range users {
		spec := phpSpec(t, name, setupPHP)
		if now := siteUser(t, spec).Uid; now != uid {
			t.Errorf("%s had the user %d, and has %d", name, uid, now)
		}
	}
	checkHealthy(t, shop)

	// Somebody signs in anew, and saves what 0.8.0 did not know.
	again := newBrowser(clientIP(3))
	again.gate = b.gate
	b.freshCode(t)
	again.signIn(t, "admin", b.totp)
	tab := site + "/tls"
	again.jobSucceeds(t, "only https", again.post(t, tab+"/hsts", url.Values{"version": {versionOn(t, again.get(t, tab))}, "hsts": {"on"}}))
	wantPage(t, "without a certificate", again.get(t, tab), "This is on, but has no effect now")

	// The backup brings back the site, and with its settings also that it had none of this.
	mustRun(t, "site", "delete", "shop.test", "--yes")
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backups[0].ID, "--from", backups[0].Place)
	afterRestoreBackup(t)
	answers("after the restore", "of the backup")
	if now := string(readOptional("/etc/simple-panel/sites/shop.test.json")); strings.Contains(now, "HSTS") || !strings.Contains(now, `"/old"`) {
		t.Errorf("the settings after the restore: %s", now)
	}
	os.Remove("/var/www/shop.test/ran.txt")
	within(t, 2*time.Minute, "the cron job runs after the restore", exists("/var/www/shop.test/ran.txt"))
	if failed, _ := exec.Command("/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend").Output(); len(failed) > 0 {
		t.Errorf("failed units:\n%s", failed)
	}
}
