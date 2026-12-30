//go:build vm

package vm

import (
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// redisApp writes into an instance and reads from it, as any application does. It gets the socket in its address.
const redisApp = `<?php
$s = stream_socket_client('unix://' . $_GET['socket'], $code, $error, 3) or exit($error);
fwrite($s, "SET from-php {$_GET['value']}\r\nGET from-php\r\n");
echo trim(fgets($s)), ' ', trim(fgets($s)), ' ', trim(fgets($s));`

// TestRedisInThePanel does with the page of the panel all that somebody does with Redis: adds it, uses it
// in the site with what the page shows, changes it, removes it, and restores the site.
func TestRedisInThePanel(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	b := signedInPanel(t)
	needBackups(t)
	spec, _ := shop(t, "shop.test", "8.4", "shop")
	put(t, spec, "public/redis.php", redisApp)
	m := regexp.MustCompile(`<a href="(/sites/\d+)">shop\.test</a>`).FindStringSubmatch(b.get(t, "/sites").body)
	if m == nil {
		t.Fatal("the panel does not list the site")
	}
	site := m[1]
	path := site + "/redis"
	form := func(fields url.Values) url.Values {
		t.Helper()
		m := regexp.MustCompile(`name="redis_version" value="([^"]+)"`).FindStringSubmatch(b.get(t, path).body)
		if m == nil {
			t.Fatal("the tab has no form")
		}
		fields.Set("redis_version", m[1])
		return fields
	}
	settings := func(name, memory, full string) url.Values {
		return form(url.Values{"name": {name}, "memory": {memory}, "full": {full}})
	}
	remove := func(name string) {
		t.Helper()
		question := b.post(t, path+"/"+name+"/remove", form(url.Values{}))
		job(t, b, b.confirm(t, path+"/"+name+"/remove", question, "This removes Redis "+name+" of shop.test with all of its data."), "Succeeded")
	}
	writes := func(when, name string) {
		t.Helper()
		m := regexp.MustCompile(`id="socket-` + name + `">([^<]+)</code>`).FindStringSubmatch(b.get(t, path).body)
		if m == nil {
			t.Fatalf("%s: the tab has no socket of Redis %s", when, name)
		}
		value := fmt.Sprintf("v%d", time.Now().UnixNano())
		got := get(t, "http://shop.test/redis.php?"+url.Values{"socket": {m[1]}, "value": {value}}.Encode()).body
		if got != fmt.Sprintf("+OK $%d %s", len(value), value) {
			t.Errorf("%s: PHP gets %q from Redis %s", when, got, name)
		}
	}

	// The first one brings the package.
	wantPage(t, "a site without Redis", b.get(t, path), "This server has no Redis yet", "Add Redis")
	if keys, _ := b.advised(t); slices.Contains(keys, "overcommit") {
		t.Error("advice about Redis on a server without it")
	}
	units := []string{"nginx.service", "mariadb.service", fpmUnit(spec) + ".service"}
	pids, reloads := mainPIDs(t, units...), reloadsOf(spec)
	log := strings.Join(b.does(t, "the first one", path, settings("main", "64", "remove")), "\n")
	if !strings.Contains(log, "Installing Redis") {
		t.Errorf("the job says %s", log)
	}
	if now := mainPIDs(t, units...); !maps.Equal(now, pids) || reloadsOf(spec) != reloads {
		t.Errorf("the installation of Redis has restarted something, or reloaded PHP: %v, and before %v", now, pids)
	}
	b.does(t, "the second one", path, settings("second", "16", "refuse"))
	page := b.get(t, path)
	wantPage(t, "two instances", page, "</span>Running</span>", "of 64.0 MB", "of 16.0 MB", "$redis->connect('"+redisSocket(t, spec, "main")+"');")
	if strings.Contains(page.body, "Add a second Redis") || strings.Contains(page.body, "ot on the server") {
		t.Errorf("the tab: %s", page.body)
	}
	writes("added", "main")
	writes("added", "second")
	checkHealthy(t, spec)

	// One that refuses new data gets full. All three places say so until it has more memory.
	if taken, last := fillRedis(t, spec, "second", "job", 1300); taken != 1300 {
		t.Fatalf("only %d were taken: %s", taken, last)
	}
	places := map[string]string{"the tab": path, "the overview": site + "/server", "the dashboard": "/"}
	full := regexp.MustCompile(`Redis second is (8[5-9]|9\d)% full|</span>Almost full</span>`)
	for place, address := range places {
		if page := b.get(t, address); !full.MatchString(page.body) {
			t.Errorf("%s does not say that it is almost full: %s", place, page.body)
		}
	}
	if refused := b.post(t, path+"/second", settings("", "9999999", "refuse")); refused.status != http.StatusUnprocessableEntity || !strings.Contains(refused.body, "which is half of the memory of this server") {
		t.Errorf("more than the server has: %d %s", refused.status, refused.body)
	}
	b.does(t, "more memory", path+"/second", settings("", "64", "refuse"))
	for place, address := range places {
		if page := b.get(t, address); page.status != 200 || full.MatchString(page.body) {
			t.Errorf("%s still says that it is almost full: %d", place, page.status)
		}
	}
	wantPage(t, "after the change", b.get(t, path), "of 64.0 MB (2")
	wantInRedis(t, "after the change", spec, "second", "1301", "DBSIZE")
	writes("changed", "second")
	// That can lose jobs, so the panel asks first. A cache may then remove what does not fit.
	anyway := func(action string, form url.Values) {
		t.Helper()
		job(t, b, b.agree(t, action, b.post(t, action, form), "jobs that wait in it and sessions"), "Succeeded")
	}
	anyway(path+"/second", settings("", "16", "remove"))
	b.does(t, "back", path+"/second", settings("", "64", "refuse"))

	checkOvercommitAdvice(t, b)

	writes("before other settings", "second")
	// The server gets other settings past the panel, as with an older backup that root restores.
	mustSetRedis(t, spec, []string{"main 64", "second 32 refuse"})
	for place, address := range places {
		difference := "Redis second has other settings on the server than in the panel. There it has 32 MB and refuses new data when it is full."
		switch place {
		case "the overview":
			difference = ">Other settings</span>"
		case "the tab":
			difference = "On the server it has 32 MB and refuses new data when it is full."
		}
		wantPage(t, "other settings, "+place, b.get(t, address), difference)
	}
	again := b.agree(t, path+"/apply", b.post(t, path+"/apply", form(url.Values{})), "Redis second gets 64 MB and refuses new data when it is full. At present it has 32 MB and refuses new data when it is full.")
	job(t, b, again, "Succeeded")
	for place, address := range places {
		if page := b.get(t, address); page.status != 200 || strings.Contains(page.body, "ther settings") {
			t.Errorf("%s still has a difference: %d %s", place, page.status, page.body)
		}
	}
	wantInRedis(t, "after all of that", spec, "second", "v", "GETRANGE", "from-php", "0", "0")
	// A web process that asks for a new one without having seen the one that is there.
	unseen := api.RedisApply{Site: spec.Domain, User: spec.User, Remove: []ident.RedisName{}, New: []ident.RedisName{parse(t, ident.ParseRedisName, "second")},
		Instances: []api.RedisInstance{{Name: parse(t, ident.ParseRedisName, "second"), MemoryMB: 256}}}
	if _, err := call[struct{}](t, api.OpRedisApply, unseen); err == nil || !strings.Contains(err.Error(), "the server has Redis second of shop.test already") {
		t.Errorf("a new one with the name of one that is there: %v", err)
	}
	if status := redisStatus(t, spec, "second"); status.MemoryMB != 64 || !status.Refuse {
		t.Errorf("it was changed: %+v", status)
	}

	// A restore by root has made a queue of main, which has jobs by now. A form about second leaves it alone.
	mustSetRedis(t, spec, []string{"main 64 refuse"})
	wantInRedis(t, "main as a queue", spec, "main", "1", "RPUSH", "jobs", "one")
	for _, memory := range []string{"48", "64"} {
		log := strings.Join(b.does(t, "only second", path+"/second", settings("", memory, "refuse")), "\n")
		if !strings.Contains(log, "Redis main stays as it is") {
			t.Errorf("the job says %s", log)
		}
	}
	if status := redisStatus(t, spec, "main"); !status.Refuse || inRedis(t, spec, "main", "LLEN", "jobs") != "1" || inRedis(t, spec, "main", "CONFIG", "GET", "maxmemory-policy") != "maxmemory-policy\nnoeviction" {
		t.Errorf("a form about second has changed main: %+v", status)
	}
	wantPage(t, "main is still different", b.get(t, path), "On the server it has 64 MB and refuses new data when it is full.", "Apply it again")
	anyway(path+"/apply", form(url.Values{}))
	if status := redisStatus(t, spec, "main"); status.Refuse {
		t.Errorf("apply it again: %+v", status)
	}

	remove("main")
	if page := b.get(t, path); strings.Contains(page.body, `id="redis-main"`) || !strings.Contains(page.body, "Add a second Redis") {
		t.Errorf("after the removal: %s", page.body)
	}
	if left, _ := filepath.Glob(redisData + "/*-main"); len(left) > 0 || exists("/etc/systemd/system/"+redisUnit(spec, "main"))() {
		t.Errorf("left: %q", left)
	}
	writes("the other one", "second")

	// The site is deleted as root does it, and comes back with the button.
	mustRun(t, "backup", "run", "--site", "shop.test")
	good := siteBackups(t, spec).Snapshots[0]
	backup := good.Place + " " + good.ID
	tab := b.get(t, site+"/backups")
	question := b.post(t, site+"/backups/restore", url.Values{"version": {versionOn(t, tab)}, "backup": {backup}, "what": {"both"}})
	wantPage(t, "the question of a restore", question, "Emptied:</strong> its Redis, with the jobs and sessions in it. No backup has them.")
	back := func(when, from string) {
		t.Helper()
		const restore = "/backups/restore/shop.test"
		form := url.Values{"version": {versionOn(t, b.get(t, from))}, "backup": {backup}}
		job(t, b, b.confirm(t, restore, b.post(t, restore, form), "Comes back empty:</strong> its Redis, if it had any then."), "Succeeded")
		m := regexp.MustCompile(`<a href="(/sites/\d+)">shop\.test</a>`).FindStringSubmatch(b.get(t, "/sites").body)
		if m == nil {
			t.Fatalf("%s: the panel does not list the site", when)
		}
		site, path = m[1], m[1]+"/redis"
		page := b.get(t, path)
		text := html.UnescapeString(page.body)
		if !strings.Contains(text, `id="redis-second"`) || !strings.Contains(text, `value="64"`) || strings.Contains(text, "Only on the server") || strings.Contains(text, "Not on the server") || strings.Contains(text, `id="redis-main"`) {
			t.Errorf("%s: the tab: %s", when, text)
		}
		wantInRedis(t, when, spec, "second", "0", "DBSIZE")
		writes(when, "second")
		// It is an instance of the panel, which can be changed like any other.
		b.does(t, when+": a change", path+"/second", settings("", "32", "refuse"))
		b.does(t, when+": back", path+"/second", settings("", "64", "refuse"))
		checkHealthy(t, spec)
	}
	afterRestoreBackup(t)
	mustRun(t, "site", "delete", "shop.test", "--yes")
	wantPage(t, "a missing site", b.get(t, path), "The server does not have this site any more")
	back("listed", site+"/backups")

	// The panel does not know the site any more either.
	afterRestoreBackup(t)
	mustRun(t, "site", "delete", "shop.test", "--yes")
	b.confirmDeletion(t, site, b.get(t, site+"/settings"), "shop.test")
	back("not listed", "/backups/restore/shop.test")

	remove("second")
	if left, _ := filepath.Glob(redisData + "/*"); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	wantPage(t, "nothing is left", b.get(t, path), "Redis keeps data in the memory of the server", "Add Redis")
	checkHealthy(t, spec)
	checkNoLeftovers(t)
}

// checkOvercommitAdvice follows the recommendation that a server with Redis gets.
func checkOvercommitAdvice(t *testing.T, b *browser) {
	t.Helper()
	const running = "/proc/sys/vm/overcommit_memory"
	value := func(want, when string) {
		t.Helper()
		if data, err := os.ReadFile(running); err != nil || strings.TrimSpace(string(data)) != want {
			t.Errorf("%s: the kernel has %q, %v, want %s", when, data, err, want)
		}
	}
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "--groups", "sudo", owner)
	write(t, "/etc/sudoers.d/owner", owner+" ALL=(ALL) NOPASSWD: ALL\n")
	value("0", "before")
	_, commands := b.advised(t)
	command := commands["overcommit"]
	if command == "" {
		t.Fatalf("the page recommends %q", commands)
	}
	const later = "/etc/sysctl.d/99-other.conf"
	write(t, later, "vm.overcommit_memory = 0\n")
	failsAsOwner(t, "another file counts more", command, later)
	os.Remove(later)
	value("0", "after a refusal")
	asOwner(t, command)
	value("1", "after the command")
	if keys, _ := b.advised(t); slices.Contains(keys, "overcommit") {
		t.Errorf("it is still recommended: %q", keys)
	}
	if info, err := os.Stat(overcommitFile); err != nil || info.Mode() != 0o644 {
		t.Errorf("%v, %v", info, err)
	}
	// As at the start of the server.
	if err := os.WriteFile(running, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/lib/systemd/systemd-sysctl")
	value("1", "after a start of the server")
	wantPage(t, "audit log", b.get(t, "/server/audit"), "server.overcommit")
}
