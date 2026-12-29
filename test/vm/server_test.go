//go:build vm

package vm

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// ownRebootFile tells run.sh that the test restarts the server itself.
const ownRebootFile = "/var/lib/sp-test-own-reboot"

// serverState is what the first half of the test leaves for the one after the reboot.
type serverState struct {
	Gate   string
	Secret []byte
	Job    string // path of the page about the restart
	Boot   string
}

// started returns the page of the job that an answer leads to.
func started(t *testing.T, what string, a answer) string {
	t.Helper()
	path := a.header.Get("Location")
	if a.status != http.StatusSeeOther || !strings.HasPrefix(path, "/jobs/") {
		t.Fatalf("%s: %d %s", what, a.status, a.body)
	}
	return path
}

// jobEnds waits for the end of a job. The panel may be restarted meanwhile.
func (b *browser) jobEnds(t *testing.T, what, path string) (status string, log []string) {
	t.Helper()
	var page answer
	within(t, 20*time.Minute, what+" ends", func() bool {
		a, err := b.try("GET", path, nil)
		if err != nil || a.status != http.StatusOK {
			return false
		}
		page = a
		return !strings.Contains(a.body, "/progress?seen=")
	})
	m := regexp.MustCompile(`status-dot" aria-hidden="true"></span>(\w+)`).FindStringSubmatch(page.body)
	if m == nil {
		t.Fatalf("%s has no status: %s", what, page.body)
	}
	for _, line := range regexp.MustCompile(`</time> <span>([^<]*)</span>`).FindAllStringSubmatch(page.body, -1) {
		log = append(log, html.UnescapeString(line[1]))
	}
	t.Logf("%s: %s\n%s", what, m[1], strings.Join(log, "\n"))
	return m[1], log
}

func (b *browser) does(t *testing.T, what, path string, form url.Values) (log []string) {
	t.Helper()
	status, log := b.jobEnds(t, what, started(t, what, b.post(t, path, form)))
	if status != "Succeeded" {
		t.Errorf("%s: %s", what, status)
	}
	return log
}

func wantPage(t *testing.T, what string, page answer, want ...string) {
	t.Helper()
	text := html.UnescapeString(page.body)
	for _, w := range want {
		if page.status != http.StatusOK || !strings.Contains(text, w) {
			t.Errorf("%s: status %d, lacks %q", what, page.status, w)
		}
	}
}

func updates(t *testing.T) api.UpdatesList {
	t.Helper()
	var list api.UpdatesList
	// The first answer after a change takes apt a moment.
	within(t, time.Minute, "apt says what is pending", func() bool {
		var err error
		if list, err = call[api.UpdatesList](t, api.OpUpdatesList, struct{}{}); err != nil {
			t.Fatal(err)
		}
		return list.Unknown == ""
	})
	return list
}

func pendingOf(list api.UpdatesList, name string) *api.Update {
	for i := range list.Pending {
		if list.Pending[i].Name == name {
			return &list.Pending[i]
		}
	}
	return nil
}

// Everything about the page of the server on a server from install.sh, whose repository can
// also bring a new version of the panel. It ends with a restart of the server.
func TestServerInstallFromRepo(t *testing.T) {
	if data, err := os.ReadFile(rebootFile); err == nil {
		var state serverState
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		serverAfterReboot(t, state)
		return
	}
	exec.Command("cloud-init", "status", "--wait").Run()
	if err := os.Remove("/usr/bin/simple-panel"); err != nil {
		t.Fatal(err)
	}
	repo := servePackages(t)
	outsideNetwork(t)
	_, public := newKey(t, "admin")
	out, err := oneLine(t, "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	if err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
	stopAptTimers(t)
	printed := setupOutput(out)
	b := newBrowser(clientIP(2))
	b.gate = printed.gate(t)
	totp := b.createAccount(t, printed.link(t), "admin")
	b.signIn(t, "admin", totp)

	// Every page leads to the documentation, which names this version. Nobody learns it before the sign-in.
	version := strings.TrimSpace(output(t, "/usr/bin/simple-panel", "version"))
	wantPage(t, "dashboard", b.get(t, "/"), `href="/docs"`)
	wantPage(t, "documentation", b.get(t, "/docs"), "For simple-panel "+version)
	stranger := newBrowser(clientIP(2))
	stranger.gate = b.gate
	if page := stranger.get(t, "/login"); page.status != http.StatusOK || strings.Contains(page.body, version) {
		t.Errorf("the sign-in tells the version: %d %s", page.status, page.body)
	}

	checkServices(t, b)
	older := olderNginx(t)
	checkManualMode(t, b, older)
	checkFinish(t, b, older)
	checkInstallation(t, b, older)
	checkCutOffInstallation(t, b, older)
	checkCutBetweenTwo(t, b)
	checkDrift(t, b)
	checkPanelUpdate(t, b, repo)
	checkRepositories(t, b)

	wantPage(t, "audit log", b.get(t, "/server/audit"), "updates.install", "updates.mode", "service.restart", "server.setup", "on the server", clientIP(2))
	restartServer(t, b, serverState{Gate: b.gate, Secret: totp.Secret})
}

func checkServices(t *testing.T, b *browser) {
	t.Helper()
	wantPage(t, "server page", b.get(t, "/server"), "nginx", "MariaDB", "fail2ban", "cron", "Running for")
	// The agent can find out all of this in its own unit. TestEveryRecommendationCanBeFollowed has the rest.
	if s, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{}); err != nil || !s.ClockKnown || s.Database == nil || s.MemoryMB == 0 || s.SwapMB != 0 || s.FreeMB <= 0 || s.Zone == "" {
		t.Errorf("the settings of the server: %+v, %v", s, err)
	}
	wantPage(t, "server page", b.get(t, "/server"), "Recommendations", "This server has no swap")
	if log := b.does(t, "look for updates", "/server/updates/look", nil); len(log) == 0 {
		t.Error("the search for updates says nothing")
	}
	output(t, "/usr/bin/systemctl", "stop", "cron.service")
	wantPage(t, "dashboard", b.get(t, "/"), `href="/server">Go to the server<span class="visually-hidden">: cron does not run</span>`)
	b.does(t, "start cron", "/server/services/restart", url.Values{"service": {"cron"}})
	if state := property(t, "cron.service", "ActiveState"); state != "active" {
		t.Errorf("cron is %s", state)
	}
	for _, name := range []string{"nginx", "mariadb", "fail2ban"} {
		before := property(t, name+".service", "MainPID")
		if status, _ := b.jobEnds(t, "restart "+name, b.restarts(t, name)); status != "Succeeded" {
			t.Errorf("restart %s: %s", name, status)
		}
		if after := property(t, name+".service", "MainPID"); after == before || after == "0" {
			t.Errorf("%s: PID %s, then %s", name, before, after)
		}
	}

	// The lock is that of the commands of the backups, which are other processes.
	hold := func(how string) (wait func() error) {
		t.Helper()
		cmd := exec.Command("/usr/bin/flock", "--verbose", how, "/run/simple-panel-mariadb.lock", "/usr/bin/sleep", "6")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		return cmd.Wait
	}
	held := hold("--shared")
	if _, err := call[struct{}](t, api.OpServiceRestart, api.ServiceRef{Name: "mariadb"}); err == nil || !strings.Contains(err.Error(), "a backup, a restore") {
		t.Errorf("a restart of MariaDB that something needs: %v", err)
	}
	if err := held(); err != nil {
		t.Error(err)
	}

	// A file that nginx refuses keeps it from being restarted, and the server too.
	const broken = "/etc/simple-panel/nginx/sites/zz-broken.conf"
	if err := os.WriteFile(broken, []byte("nonsense;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := property(t, "nginx.service", "MainPID")
	status, _ := b.jobEnds(t, "restart nginx with a broken file", b.restarts(t, "nginx"))
	if after := property(t, "nginx.service", "MainPID"); status != "Failed" || after != before {
		t.Errorf("a broken file: %s, PID %s, then %s", status, before, after)
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ssh", "ufw", "nginx.service", ""} {
		if _, err := call[struct{}](t, api.OpServiceRestart, api.ServiceRef{Name: name}); err == nil {
			t.Errorf("%q was restarted", name)
		}
	}
}

// restarts asks for the restart of a service that runs, and returns the page of the job.
func (b *browser) restarts(t *testing.T, name string) string {
	t.Helper()
	const path = "/server/services/restart"
	return started(t, "restart "+name, b.agree(t, path, b.post(t, path, url.Values{"service": {name}}), "This restarts "))
}

func bootID(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// olderNginx installs an older version of nginx, which is one of those that apt has installed
// for others, with a configuration file that somebody has changed.
func olderNginx(t *testing.T) string {
	t.Helper()
	newest := version(t, "nginx")
	older := ""
	for _, m := range regexp.MustCompile(`(?m)^     (\S+~trixie) `).FindAllStringSubmatch(output(t, "/usr/bin/apt-cache", "policy", "nginx"), -1) {
		if m[1] != newest {
			older = m[1]
			break
		}
	}
	if older == "" {
		t.Fatal("nginx.org has only one version")
	}
	aptGet(t, "install", "--allow-downgrades", "nginx="+older)
	output(t, "/usr/bin/apt-mark", "auto", "nginx")
	f, err := os.OpenFile("/etc/nginx/nginx.conf", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("# changed by hand\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	list := updates(t)
	if u := pendingOf(list, "nginx"); u == nil || u.From != older || u.To != newest || u.Source != api.SourceNginx {
		t.Fatalf("nginx is not pending: %+v", list)
	}
	if !list.Security || len(list.Off) != 2 { // stopAptTimers has stopped both
		t.Errorf("automatic updates: %+v", list)
	}
	return older
}

func checkManualMode(t *testing.T, b *browser, older string) {
	t.Helper()
	manual := url.Values{"source": {"nginx"}, "mode": {"manual"}}
	what := "turn off automatic updates of nginx"
	status, _ := b.jobEnds(t, what, started(t, what, b.confirm(t, "/server/updates/mode", b.post(t, "/server/updates/mode", manual), "Security updates wait then as well")))
	if status != "Succeeded" {
		t.Fatalf("%s: %s", what, status)
	}
	wantPage(t, "dashboard", b.get(t, "/"), "Automatic updates of nginx are turned off")
	before := updates(t)
	unattended := unattendedUpgrade(t, "--verbose")
	if got := version(t, "nginx"); got != older {
		t.Errorf("unattended-upgrades has installed nginx %s:\n%s", got, unattended)
	}
	// Whatever else was pending came: the security updates of Debian go on.
	after := updates(t)
	for _, u := range before.Pending {
		if u.Source == api.SourceSecurity && pendingOf(after, u.Name) != nil {
			t.Errorf("a security update of Debian was left out: %+v\n%s", u, unattended)
		}
	}
	// The setup keeps the choice.
	if out, err := simplePanel("setup"); !strings.Contains(out, "automatic updates from the repositories of nginx are turned off") {
		t.Errorf("the setup, again: %v\n%s", err, out)
	}
	stopAptTimers(t)
	b.does(t, "turn on automatic updates of nginx", "/server/updates/mode", url.Values{"source": {"nginx"}, "mode": {"auto"}})
	if debug := unattendedUpgrade(t, "--dry-run", "--debug"); !strings.Contains(debug, "origin=nginx,codename=trixie,site=nginx.org") {
		t.Errorf("unattended-upgrades does not cover nginx:\n%s", debug)
	}
}

// installs is the form of the page as it is now, for these sources.
func (b *browser) installs(t *testing.T, sources ...string) url.Values {
	t.Helper()
	updates(t) // the page has the answer then
	m := regexp.MustCompile(`name="source" value="[a-z]+">\s*<input type="hidden" name="list" value="([0-9a-f]+)"`).FindStringSubmatch(b.get(t, "/server").body)
	if m == nil {
		t.Fatal("the page has nothing to install")
	}
	return url.Values{"source": sources, "list": {m[1]}}
}

// finishes is the form of "Finish the installation" as it is now.
func (b *browser) finishes(t *testing.T) url.Values {
	t.Helper()
	updates(t)
	m := regexp.MustCompile(`(?s)name="finish" value="yes">\s*<input type="hidden" name="list" value="([0-9a-f]+)"`).FindStringSubmatch(b.get(t, "/server").body)
	if m == nil {
		t.Fatal("the page has nothing to finish")
	}
	return url.Values{"finish": {"yes"}, "list": {m[1]}}
}

const halfPackage, halfAllowed = "sp-half", "/root/sp-half-allowed"

// halfInstalled leaves halfPackage, which dpkg cannot configure until there is a file halfAllowed.
func halfInstalled(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/x/DEBIAN", 0o755); err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]struct {
		text string
		mode os.FileMode
	}{
		"control":  {"Package: " + halfPackage + "\nVersion: 1\nArchitecture: all\nMaintainer: x <x@example.com>\nDescription: x\n", 0o644},
		"postinst": {"#!/bin/sh\nset -e\n[ -e " + halfAllowed + " ]\nsleep 8\n", 0o755},
	} {
		if err := os.WriteFile(dir+"/x/DEBIAN/"+name, []byte(file.text), file.mode); err != nil {
			t.Fatal(err)
		}
	}
	defer holdDailyApt(t)()
	output(t, "/usr/bin/dpkg-deb", "--root-owner-group", "--build", dir+"/x", dir+"/x.deb")
	os.Remove(halfAllowed)
	if out, err := exec.Command("/usr/bin/dpkg", "--install", dir+"/x.deb").CombinedOutput(); err == nil {
		t.Fatalf("dpkg has installed it: %s", out)
	}
}

// "Finish the installation" installs no update, although one is pending. The script that it runs
// is named meanwhile.
func checkFinish(t *testing.T, b *browser, older string) {
	t.Helper()
	halfInstalled(t)
	if list := updates(t); !slices.Equal(list.Unfinished, []string{halfPackage}) || pendingOf(list, "nginx") == nil {
		t.Fatalf("%+v", list)
	}
	wantPage(t, "server page", b.get(t, "/server"), "Packages are only half installed", halfPackage, "Finish the installation")
	if err := os.WriteFile(halfAllowed, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	path := started(t, "finish", b.post(t, "/server/updates/install", b.finishes(t)))
	within(t, time.Minute, "the script is named", func() bool {
		list, err := call[api.UpdatesList](t, api.OpUpdatesList, struct{}{})
		script := list.Script
		return err == nil && script != nil && script.Package == halfPackage && strings.Contains(script.Command, "/var/lib/dpkg/info/"+halfPackage+".postinst configure") && script.Waits == "sleep 8" && time.Since(script.Since) < time.Minute
	})
	if status, _ := b.jobEnds(t, "finish", path); status != "Succeeded" {
		t.Error(status)
	}
	if got := version(t, halfPackage); got != "1" {
		t.Errorf("%s %q is installed", halfPackage, got)
	}
	if got := version(t, "nginx"); got != older {
		t.Errorf("nginx %s was installed with it", got)
	}
}

func checkInstallation(t *testing.T, b *browser, older string) {
	t.Helper()
	updates(t) // the page does not wait for apt, and has the answer then
	wantPage(t, "server page", b.get(t, "/server"), older)
	// Something else than what was shown.
	form := b.installs(t, "nginx")
	if a := b.post(t, "/server/updates/install", url.Values{"source": {"nginx"}, "list": {"00"}}); a.status != http.StatusConflict {
		t.Errorf("another list: %d", a.status)
	}
	shown := api.UpdatesInstall{ID: "CCCCCCCCCCCCCCCCCCCC", Sources: []string{"nginx"}, Listed: []api.Update{{Name: "nginx", From: older, To: older + "+x", Source: api.SourceNginx}}}
	if _, err := call[struct{}](t, api.OpUpdatesInstall, shown); err == nil || !strings.Contains(err.Error(), "has changed since it was shown. There is now: nginx ") || version(t, "nginx") != older {
		t.Errorf("another version than the page has shown: %v, nginx %s", err, version(t, "nginx"))
	}
	log := b.does(t, "install nginx", "/server/updates/install", form)
	list := updates(t)
	if got := version(t, "nginx"); got == older || pendingOf(list, "nginx") != nil {
		t.Errorf("nginx %s is installed, pending %+v", got, list.Pending)
	}
	if last := list.Last; last == nil || last.Error != "" || last.Ended.IsZero() || len(last.Updates) != 1 || last.Updates[0].From != older {
		t.Errorf("the last installation: %+v", last)
	}
	if !slices.ContainsFunc(log, func(line string) bool { return strings.HasPrefix(line, "Update: nginx from "+older) }) {
		t.Errorf("log %q", log)
	}
	if data, err := os.ReadFile("/etc/nginx/nginx.conf"); err != nil || !strings.Contains(string(data), "# changed by hand") {
		t.Errorf("the configuration file was replaced: %v", err)
	}
	if out := output(t, "/usr/bin/apt-mark", "showauto", "nginx"); strings.TrimSpace(out) != "nginx" {
		t.Errorf("apt takes nginx for installed by hand: %q", out)
	}
	if a, err := call[struct{}](t, api.OpUpdatesInstall, api.UpdatesInstall{ID: "AAAAAAAAAAAAAAAAAAAA", Sources: []string{"--force"}, Listed: []api.Update{{Name: "nginx"}}}); err == nil {
		t.Errorf("another source: %v", a)
	}
}

// Somebody kills everything that installs, dpkg included, as a loss of power would.
func checkCutOffInstallation(t *testing.T, b *browser, older string) {
	t.Helper()
	aptGet(t, "install", "--allow-downgrades", "nginx="+older)
	if pendingOf(updates(t), "nginx") == nil {
		t.Fatal("nginx is not pending")
	}
	path := started(t, "install nginx", b.post(t, "/server/updates/install", b.installs(t, "nginx")))
	killed := becomes(5*time.Minute, func() bool {
		data, _ := os.ReadFile("/var/lib/simple-panel/updates/run.log")
		return strings.Contains(string(data), "\nUnpacking nginx") && exec.Command("/usr/bin/systemctl", "kill", "--signal=KILL", "simple-panel-updates.service").Run() == nil
	})
	status, log := b.jobEnds(t, "an installation that is killed", path)
	if !killed || status != "Succeeded" || !slices.Contains(log, "The installation was cut off. Going on with it") {
		t.Errorf("killed: %v, %s", killed, status)
	}
	if got := version(t, "nginx"); got == older || got == "" {
		t.Errorf("nginx %q is installed", got)
	}
	if list := updates(t); len(list.Unfinished) > 0 {
		t.Errorf("only half installed: %q", list.Unfinished)
	}
	if audit := output(t, "/usr/bin/dpkg", "--audit"); audit != "" {
		t.Errorf("dpkg --audit: %s", audit)
	}
}

const twoSource, twoDir = "/etc/apt/sources.list.d/sp-two.list", "/srv/sp-two"

// offered is a package of a repository of the test.
type offered struct {
	name    string
	version int
	depends string
	preinst string // lines of it
}

// offer makes these the only packages of that repository, and has apt read its list.
func offer(t *testing.T, packages ...offered) {
	t.Helper()
	if err := os.MkdirAll(twoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var index strings.Builder
	for _, o := range packages {
		dir, deb := t.TempDir(), fmt.Sprintf("%s_%d.deb", o.name, o.version)
		control := fmt.Sprintf("Package: %s\nVersion: %d\nArchitecture: all\nMaintainer: x <x@example.com>\nDescription: x\n", o.name, o.version)
		if o.depends != "" {
			control += "Depends: " + o.depends + "\n"
		}
		if err := errors.Join(os.MkdirAll(dir+"/DEBIAN", 0o755), os.Chmod(dir, 0o755), os.WriteFile(dir+"/DEBIAN/control", []byte(control), 0o644),
			sysruntest.WriteProgram(dir+"/DEBIAN/preinst", []byte("#!/bin/sh\n"+o.preinst), 0o755)); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/dpkg-deb", "--root-owner-group", "--build", dir, twoDir+"/"+deb)
		data, err := os.ReadFile(twoDir + "/" + deb)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&index, "%sFilename: ./%s\nSize: %d\nSHA256: %x\n\n", control, deb, len(data), sha256.Sum256(data))
	}
	if err := errors.Join(os.WriteFile(twoDir+"/Packages", []byte(index.String()), 0o644), os.WriteFile(twoSource, []byte("deb [trusted=yes] file:"+twoDir+" ./\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "update", "-o", "Dir::Etc::sourcelist="+twoSource, "-o", "Dir::Etc::sourceparts=-", "-o", "APT::Get::List-Cleanup=0")
}

// twoPackages offers sp-a and sp-b in these versions, which need each other in the same one. The
// unpacking of sp-b 2 can take a while.
func twoPackages(t *testing.T, versions ...int) {
	t.Helper()
	var packages []offered
	for _, v := range versions {
		a, b := offered{"sp-a", v, fmt.Sprintf("sp-b (= %d)", v), ""}, offered{"sp-b", v, fmt.Sprintf("sp-a (= %d)", v), ""}
		if v == 2 {
			b.preinst = "[ ! -e /run/sp-two-slow ] || { rm /run/sp-two-slow; sleep 60; }\n"
		}
		packages = append(packages, a, b)
	}
	offer(t, packages...)
}

// An installation is killed between two packages that need each other in the same version.
func checkCutBetweenTwo(t *testing.T, b *browser) {
	t.Helper()
	both := func(what, want string) {
		t.Helper()
		if x, y := version(t, "sp-a"), version(t, "sp-b"); x != want || y != want {
			t.Fatalf("%s: sp-a %q, sp-b %q, want %s", what, x, y, want)
		}
		if out := output(t, "/usr/bin/apt-get", "-s", "check"); strings.Contains(out, "Unmet") {
			t.Errorf("%s: %s", what, out)
		}
	}
	twoPackages(t, 1)
	aptGet(t, "install", "sp-a", "sp-b")
	both("at the beginning", "1")

	// It goes on by itself, with what it was asked for.
	twoPackages(t, 1, 2)
	if err := os.WriteFile("/run/sp-two-slow", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	path := started(t, "install two", b.post(t, "/server/updates/install", b.installs(t, "other")))
	within(t, 5*time.Minute, "the second one is being unpacked", func() bool { return !exists("/run/sp-two-slow")() })
	output(t, "/usr/bin/systemctl", "kill", "--signal=KILL", "simple-panel-updates.service")
	if status, log := b.jobEnds(t, "an installation that is killed between two packages", path); status != "Succeeded" || !slices.Contains(log, "The installation was cut off. Going on with it") {
		t.Errorf("%s: %q", status, log)
	}
	both("after an installation that was killed", "2")

	// Somebody else was cut off. The page says what the repair needs, and a source that waits stays.
	twoPackages(t, 1, 2, 3)
	func() {
		defer holdDailyApt(t)()
		exec.Command("/usr/bin/dpkg", "--unpack", twoDir+"/sp-a_3.deb").Run()
	}()
	finish := func(what, unfinished string, repair ...string) {
		t.Helper()
		list := updates(t)
		var needed []string
		for _, u := range list.Repair {
			needed = append(needed, u.Name+" "+u.From+" "+u.To)
		}
		if !list.Unmet || strings.Join(list.Unfinished, " ") != unfinished || !slices.Equal(needed, repair) {
			t.Fatalf("%s: %+v", what, list)
		}
		wantPage(t, what, b.get(t, "/server"), "Finish the installation")
		b.does(t, what, "/server/updates/install", b.finishes(t))
	}
	finish("one is unpacked, and the other is not", "sp-a", "sp-b 2 3")
	both("after it was finished", "3")

	// Nothing is half installed, and apt refuses everything.
	twoPackages(t, 1, 2, 3, 4)
	func() {
		defer holdDailyApt(t)()
		output(t, "/usr/bin/dpkg", "--force-depends", "--install", twoDir+"/sp-b_4.deb")
	}()
	finish("versions that do not go together", "", "sp-a 3 4")
	both("after the versions go together again", "4")

	output(t, "/usr/bin/dpkg", "--purge", "sp-a", "sp-b")
	if err := os.Remove(twoSource); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sp-a", "sp-b"} {
		if v := version(t, name); v != "" {
			t.Errorf("%s %s is still there", name, v)
		}
	}
}

// A file of a site that somebody has changed shows up on its page, and the button there puts it
// right.
func checkDrift(t *testing.T, b *browser) {
	t.Helper()
	a := b.post(t, "/sites", url.Values{"domain": {"drift.test"}, "kind": {"static"}, "public_dir": {"public"}})
	if status, _ := b.jobEnds(t, "create a site", started(t, "create a site", a)); status != "Succeeded" {
		t.Fatal(status)
	}
	m := regexp.MustCompile(`href="(/sites/\d+)"`).FindStringSubmatch(b.get(t, "/sites").body)
	if m == nil {
		t.Fatal("the site is not in the list")
	}
	const vhost = "/etc/simple-panel/nginx/sites/drift.test.conf"
	f, err := os.OpenFile(vhost, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(f, "# changed by hand")
	f.Close()
	wantPage(t, "the site", b.get(t, m[1]+"/server"), vhost+" was changed", m[1]+"/apply")
	// Whoever has changed it may have closed something, so this takes a code.
	question := b.post(t, m[1]+"/apply", url.Values{"version": {versionOn(t, b.get(t, m[1]+"/settings"))}})
	b.jobSucceeds(t, "apply the site again", b.confirm(t, m[1]+"/apply", question, "Somebody has changed files of this site on the server by hand, and this writes them again: "+vhost))
	if page := b.get(t, m[1]+"/server"); strings.Contains(page.body, "was changed") {
		t.Errorf("still changed: %s", page.body)
	}
}

// The package restarts the agent and the panel in the middle of the job.
func checkPanelUpdate(t *testing.T, b *browser, repo *packageServer) {
	t.Helper()
	repo.publish(reposDir + "/new")
	aptUpdate(t)
	if u := pendingOf(updates(t), "simple-panel"); u == nil || u.Source != api.SourcePanel || u.To != newVersion {
		t.Fatalf("the panel is not pending: %+v", u)
	}
	wantPage(t, "server page", b.get(t, "/server"), "This panel is away for some seconds.")
	pids := property(t, agentUnit, "MainPID") + " " + property(t, serveUnit, "MainPID")
	log := b.does(t, "update the panel", "/server/updates/install", b.installs(t, "panel"))
	checkVersion(t, newVersion)
	within(t, time.Minute, "agent and panel were restarted", func() bool {
		now := strings.Fields(property(t, agentUnit, "MainPID") + " " + property(t, serveUnit, "MainPID"))
		before := strings.Fields(pids)
		return len(now) == 2 && now[0] != before[0] && now[1] != before[1]
	})
	for _, line := range []string{"Updating package lists", "Update: simple-panel from " + oldVersion + " to " + newVersion} {
		n := 0
		for _, l := range log {
			if l == line {
				n++
			}
		}
		if n != 1 {
			t.Errorf("the log has %q %d times: %q", line, n, log)
		}
	}
	if !strings.HasPrefix(log[len(log)-1], "All of them are installed") {
		t.Errorf("the log ends with %q", log[len(log)-1])
	}
}

// The agent looks for updates by itself, and says which repository does not work.
func checkRepositories(t *testing.T, b *browser) {
	t.Helper()
	within(t, 6*time.Minute, "the agent has looked for updates", func() bool { return !updates(t).Refreshed.IsZero() })
	const key = "/usr/share/keyrings/simple-panel-nginx.gpg"
	good, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.ReadFile("/usr/share/keyrings/simple-panel-sury.gpg")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, other, 0o644); err != nil {
		t.Fatal(err)
	}
	old := api.UpdatesInstall{ID: "DDDDDDDDDDDDDDDDDDDD", Sources: []string{"mariadb"}, Listed: []api.Update{{Name: "mariadb-server", From: "1", To: "2", Source: api.SourceMariaDB}}}
	if _, err := call[struct{}](t, api.OpUpdatesInstall, old); err != nil {
		t.Errorf("install with a repository that cannot be verified: %v", err)
	}
	list := updates(t)
	if !slices.ContainsFunc(list.Problems, func(p api.SourceProblem) bool { return p.Source == api.SourceNginx }) {
		t.Errorf("problems %+v", list.Problems)
	}
	wantPage(t, "dashboard", b.get(t, "/"), "nginx (nginx.org) cannot be read or verified")
	if err := os.WriteFile(key, good, 0o644); err != nil {
		t.Fatal(err)
	}
}

// checkRefusedReboots looks at everything that keeps the panel from restarting the server.
func checkRefusedReboots(t *testing.T, b *browser) {
	t.Helper()
	refused := func(what, says string) {
		t.Helper()
		if _, err := call[struct{}](t, api.OpServerReboot, api.ServerReboot{Boot: bootID(t)}); err == nil || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	var up float64
	if _, err := fmt.Sscan(string(readOptional("/proc/uptime")), &up); err != nil {
		t.Fatal(err)
	}
	if left := api.RebootAfter - time.Duration(up*float64(time.Second)); left > 0 {
		refused("a server that has just started", "has only been running for")
		wantPage(t, "server page", b.get(t, "/server"), "The server can be restarted here again at")
		t.Logf("waiting %s until the server can be restarted", left)
		time.Sleep(left + time.Second)
	}
	halfInstalled(t)
	refused("half a package", halfPackage)
	output(t, "/usr/bin/dpkg", "--purge", halfPackage)
	output(t, "/usr/bin/systemctl", "disable", "nginx.service")
	refused("nginx is turned off", "sudo systemctl enable nginx.service")
	wantPage(t, "server page", b.get(t, "/server"), "It does not start again with the server")
	output(t, "/usr/bin/systemctl", "enable", "nginx.service")
	const broken = "/etc/simple-panel/nginx/sites/zz-broken.conf"
	if err := os.WriteFile(broken, []byte("nonsense;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused("a broken file", "nginx would not start again")
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
}

// checkComesBack turns off what lets the owner in. It is the last thing that this server sees: after
// some of this, systemd takes the running ssh.service for ended, and can crash when it really ends.
func checkComesBack(t *testing.T) {
	t.Helper()
	// The agent sees this mount as well, and does not have to wait for another quarter of an hour.
	uptime := t.TempDir() + "/uptime"
	if err := os.WriteFile(uptime, []byte("5000.00 1.00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/mount", "--bind", uptime, "/proc/uptime")
	refused := func(what, says string) {
		t.Helper()
		if _, err := call[struct{}](t, api.OpServerReboot, api.ServerReboot{Boot: bootID(t)}); err == nil || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	systemctl := func(args ...string) { t.Helper(); output(t, "/usr/bin/systemctl", args...) }

	was := strings.TrimSpace(output(t, "/usr/bin/systemctl", "get-default"))
	systemctl("set-default", "rescue.target")
	refused("another target", "systemctl get-default")
	systemctl("set-default", was)
	network := ""
	for _, unit := range []string{"systemd-networkd.service", "networking.service"} {
		if property(t, unit, "ActiveState") == "active" {
			network = unit
		}
	}
	systemctl("mask", network)
	refused("the network is masked", "sudo systemctl unmask "+network)
	systemctl("unmask", network)

	// Sessions go on without it, and nobody could come back.
	systemctl("disable", "ssh.service")
	refused("SSH is turned off", "sudo systemctl enable ssh.service")
	systemctl("mask", "ssh.service")
	refused("SSH is masked", "sudo systemctl unmask ssh.service && sudo systemctl enable ssh.service && sudo systemctl reboot")
	systemctl("unmask", "ssh.service")
	systemctl("enable", "ssh.service")
	if state := property(t, "ssh.service", "ActiveState"); state == "active" {
		t.Log("systemd still knows that ssh.service runs")
	} else {
		refused("SSH that systemd takes for "+state, "Do not end or restart the SSH server now")
	}
}

func restartServer(t *testing.T, b *browser, state serverState) {
	t.Helper()
	checkRefusedReboots(t, b)
	if err := os.WriteFile("/run/reboot-required", []byte("*** System restart required ***\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/run/reboot-required.pkgs", []byte("linux-image-of-this-test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantPage(t, "dashboard", b.get(t, "/"), "The server has to be restarted", "linux-image-of-this-test")
	state.Boot = bootID(t)
	form := url.Values{"boot": {state.Boot}}
	question := b.post(t, "/server/reboot", form)
	// Everything that is known afterwards has to be on the disk before.
	state.Job = fmt.Sprintf("/jobs/%d", lastJob(t, b)+1)
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(ownRebootFile, []byte(state.Boot), 0o600), os.WriteFile(rebootFile, data, 0o600)); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/sync")
	if t.Failed() {
		return // the VM stays as it is
	}
	if path := started(t, "restart the server", b.confirm(t, "/server/reboot", question, "linux-image-of-this-test")); path != state.Job {
		t.Errorf("the job is %s, not %s", path, state.Job)
	}
	// The end of this program comes before that of the server.
}

func lastJob(t *testing.T, b *browser) (id int) {
	t.Helper()
	m := regexp.MustCompile(`href="/jobs/(\d+)"`).FindStringSubmatch(b.get(t, "/jobs").body)
	if m == nil {
		t.Fatal("no jobs")
	}
	fmt.Sscan(m[1], &id)
	return id
}

func serverAfterReboot(t *testing.T, state serverState) {
	outsideNetwork(t)
	if bootID(t) == state.Boot {
		t.Fatal("the server has not restarted")
	}
	b := newBrowser(clientIP(2))
	b.gate = state.Gate
	within(t, 2*time.Minute, "the panel answers", func() bool {
		a, err := b.try("GET", "/login", nil)
		return err == nil && a.status == http.StatusOK
	})
	// A server that is back within half a minute would get the code of the confirmation again.
	time.Sleep(31 * time.Second)
	b.signIn(t, "admin", auth.TOTP{Secret: state.Secret})
	if status, log := b.jobEnds(t, "the restart", state.Job); status != "Succeeded" || len(log) != 2 || !strings.Contains(log[1], "has restarted") {
		t.Errorf("the restart: %s, %q", status, log)
	}
	page := b.get(t, "/server")
	wantPage(t, "server page", page, "less than an hour")
	if strings.Contains(page.body, "has to be restarted") {
		t.Error("the server is still to be restarted")
	}
	// The same page again must not restart it again.
	if a := b.post(t, "/server/reboot", url.Values{"boot": {state.Boot}}); a.status != http.StatusConflict {
		t.Errorf("an old page: %d", a.status)
	}
	if _, err := call[struct{}](t, api.OpServerReboot, api.ServerReboot{Boot: state.Boot}); err != nil {
		t.Errorf("an old request: %v", err)
	}
	// Nor can somebody who knows the new one.
	if _, err := call[struct{}](t, api.OpServerReboot, api.ServerReboot{Boot: bootID(t)}); err == nil || !strings.Contains(err.Error(), "has only been running for") {
		t.Errorf("at once again: %v", err)
	}
	checkComesBack(t)
}
