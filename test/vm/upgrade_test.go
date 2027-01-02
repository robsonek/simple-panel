//go:build vm

package vm

import (
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// vhostOf is the file of nginx for a site, or for the panel.
func vhostOf(name string) string { return "/etc/simple-panel/nginx/sites/" + name + ".conf" }

// A server of version 0.8.0, the first one from which everything comes along, gets this version: with its sites and their
// settings, the account and its session, the firewall, and a backup that can be restored.
func TestUpgradeFromVersion080(t *testing.T) {
	const page = "<?php echo 'site ', file_get_contents('../version');"
	b := setUpWith(t, "/tmp/simple-panel_released.deb", "0.8.0")
	shop, static := phpSpec(t, "shop.test", setupPHP), phpSpec(t, "static.test", setupPHP)
	b.jobSucceeds(t, "shop.test", b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	b.jobSucceeds(t, "static.test", b.post(t, "/sites", url.Values{"domain": {"static.test"}, "aliases": {"www.static.test"}, "kind": {"static"}, "public_dir": {"public"}}))
	put(t, shop, "public/index.php", page)
	put(t, shop, "version", "of the backup")
	put(t, static, "public/index.html", "static")
	site := siteOnPage(t, b, "shop.test")
	access := url.Values{"version": {b.fieldOf(t, site+"/access", "version")}, "redirects": {"/old /new"}, "http3": {"on"}}
	b.jobSucceeds(t, "the access settings", b.confirm(t, site+"/access", b.post(t, site+"/access", access), "/old"))
	other := siteOnPage(t, b, "static.test") + "/access"
	saved := b.post(t, other, url.Values{"version": {b.fieldOf(t, other, "version")}, "main_domain_only": {"on"}})
	if strings.Contains(saved.body, `name="confirm_code"`) {
		saved = b.confirm(t, other, saved, "static.test")
	}
	b.jobSucceeds(t, "only the main domain", saved)
	cert, key := newIssuer(t).issue(t, "shop.test")
	upload := url.Values{"version": {b.fieldOf(t, site+"/tls", "version")}, "certificate": {cert}, "key": {key}, "confirm_code": {b.freshCode(t)}}
	b.jobSucceeds(t, "a certificate", b.post(t, site+"/tls/upload", upload))
	for dir, header := range map[string]string{"all": "X-Everywhere", "shop.test": "X-Here"} {
		dir = "/etc/nginx/simple-panel.d/" + dir
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, dir+"/own.conf", "add_header "+header+" yes always;\n")
	}
	output(t, "/usr/bin/simple-panel", "nginx", "reload")
	out, err := simplePanel("domain", "panel.test") // the panel does not ask how its certificate is
	t.Logf("a domain for the panel: %v\n%s", err, out)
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
	sent := func(name string) string {
		t.Helper()
		var headers []string
		a := get(t, "https://"+name+"/")
		for _, header := range []string{"Alt-Svc", "Strict-Transport-Security", "X-Everywhere", "X-Here"} {
			headers = append(headers, header+": "+strings.Join(a.header.Values(header), " and "))
		}
		return strings.Join(headers, "\n")
	}
	const before = "Alt-Svc: h3=\":443\"; ma=86400\nStrict-Transport-Security: \nX-Everywhere: \nX-Here: yes"
	eventually(t, "nginx has all settings of 0.8.0", func() bool { return sent("shop.test") == before })
	hosts := map[string]string{"shop.test": string(readOptional(vhostOf("shop.test"))), "static.test": string(readOptional(vhostOf("static.test")))}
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
		return strings.Contains(string(readOptional(vhostOf("panel"))), "$panel_hsts")
	})
	eventually(t, "the panel tells browsers to use https at its domain", func() bool {
		return get(t, "https://panel.test/login").header.Get("Strict-Transport-Security") == "max-age=2592000"
	})

	// The kernel has only the guards of this version, without a restart of the server: those before would refuse the port of a PostgreSQL.
	eventually(t, "the guards of this version", func() bool {
		return exists("/sys/fs/bpf/simple_panel_listen4")() && exists("/sys/fs/bpf/simple_panel_listen6")() && !exists("/sys/fs/bpf/simple_panel_bind4")() && !exists("/sys/fs/bpf/simple_panel_bind6")()
	})
	if out := asSite(t, shop, "python3 -c \"import socket; socket.socket().bind(('127.0.0.1', 8100))\""); !strings.Contains(out, "not permitted") {
		t.Errorf("a site can choose a port: %s", out)
	}

	// The update alone changes nothing that a site sends.
	if now := sent("shop.test"); now != before {
		t.Errorf("shop.test sends other headers: %s\nand has sent: %s", now, before)
	}
	// But for one: browsers no longer keep the redirect to the main domain for good, because that can change.
	const keeps, forgets = "        return 301 $scheme://static.test$request_uri;\n", "        rewrite ^ /.simple-panel-main-domain last;\n"
	eventually(t, "the redirect to the main domain ends by itself", func() bool {
		x, err := request("http://www.static.test/x?y=z", nil)
		return err == nil && x.status == 301 && x.header.Get("Location") == "http://static.test/x?y=z" && x.header.Get("Cache-Control") == "max-age=3600"
	})
	location := regexp.MustCompile(`(?s)\n\n    # Browsers may keep this only for a while, because the site can get another main domain\..*?\n    }`)
	for name, was := range hosts {
		now := string(readOptional(vhostOf(name)))
		if name == "static.test" {
			if !strings.Contains(was, keeps) || !strings.Contains(now, forgets) {
				t.Errorf("the redirect to the main domain: %s\nand before: %s", now, was)
			}
			now = strings.Replace(location.ReplaceAllString(now, ""), forgets, keeps, 1)
		}
		if now != was {
			t.Errorf("the virtual host of %s has changed: %s", name, now)
		}
	}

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
		for address, want := range map[string]string{"https://shop.test/": "site " + version, "http://static.test/": "static"} {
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
	eventually(t, "the site tells it too, and loses no header", func() bool {
		return sent("shop.test") == "Alt-Svc: h3=\":443\"; ma=86400\nStrict-Transport-Security: max-age=2592000\nX-Everywhere: yes\nX-Here: yes"
	})

	// The backup brings back the site, and with its settings also that it had none of this.
	mustRun(t, "site", "delete", "shop.test", "--yes")
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backups[0].ID, "--from", backups[0].Place)
	afterRestoreBackup(t)
	answers("after the restore", "of the backup")
	if now := sent("shop.test"); now != before {
		t.Errorf("after the restore, shop.test sends %s\nand not %s", now, before)
	}
	if now := string(readOptional("/etc/simple-panel/sites/shop.test.json")); strings.Contains(now, "HSTS") || !strings.Contains(now, `"/old"`) {
		t.Errorf("the settings after the restore: %s", now)
	}
	os.Remove("/var/www/shop.test/ran.txt")
	within(t, 2*time.Minute, "the cron job runs after the restore", exists("/var/www/shop.test/ran.txt"))
	if failed, _ := exec.Command("/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend").Output(); len(failed) > 0 {
		t.Errorf("failed units:\n%s", failed)
	}
}
