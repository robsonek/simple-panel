//go:build vm

package vm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	said "github.com/robsonek/simple-panel/internal/status"
)

// statusAsked is an answer of "simple-panel status --json".
type statusAsked struct {
	said.Report
	code int
	out  string
	took time.Duration
}

func (a statusAsked) keys() (keys []string) {
	for _, p := range a.Problems {
		if !slices.Contains(keys, p.Key) {
			keys = append(keys, p.Key)
		}
	}
	slices.Sort(keys)
	return keys
}

// recommended are the keys of the recommendations for the server.
func (a statusAsked) recommended() (keys []string) {
	if a.Server == nil {
		return nil
	}
	for _, p := range a.Server.Recommendations {
		keys = append(keys, p.Key)
	}
	return keys
}

// readStatus reads what a command has printed, whose exit code has to fit.
func readStatus(t *testing.T, who, out string, code int) statusAsked {
	t.Helper()
	a := statusAsked{code: code, out: out}
	if err := json.Unmarshal([]byte(out), &a.Report); err != nil {
		t.Fatalf("%s: exit code %d, %v: %s", who, code, err, out)
	}
	if a.ExitCode() != code || a.Version != said.Version || time.Since(a.Time) > time.Minute {
		t.Errorf("%s: exit code %d for %s", who, code, out)
	}
	return a
}

func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if err == nil {
		return 0
	}
	return exit.ExitCode()
}

// asksAsRoot runs the command for root.
func asksAsRoot(t *testing.T, args ...string) statusAsked {
	t.Helper()
	began := time.Now()
	out, err := exec.Command("/usr/bin/simple-panel", append([]string{"status", "--json"}, args...)...).Output()
	a := readStatus(t, fmt.Sprintf("root %q", args), string(out), exitCodeOf(t, err))
	a.took = time.Since(began)
	return a
}

// asksAsSite runs it as the user of a site.
func asksAsSite(t *testing.T, spec api.SiteSpec) statusAsked {
	t.Helper()
	cred := siteUser(t, spec)
	cmd := exec.Command("/usr/bin/simple-panel", "status", "--json")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	cmd.Dir = "/"
	began := time.Now()
	out, err := cmd.Output()
	a := readStatus(t, spec.Domain.String(), string(out), exitCodeOf(t, err))
	if a.took = time.Since(began); a.About != spec.Domain.String() || a.Server != nil || len(a.Sites) > 1 {
		t.Errorf("%s: %s", spec.Domain, a.out)
	}
	return a
}

// wantStatus waits until exactly these keys are there.
func wantStatus(t *testing.T, what string, limit time.Duration, ask func() statusAsked, keys ...string) {
	t.Helper()
	slices.Sort(keys)
	var last statusAsked
	if !becomes(limit, func() bool { last = ask(); return slices.Equal(last.keys(), keys) && (len(keys) > 0 || last.code == 0) }) {
		t.Errorf("%s: exit code %d, %q, want %q: %s", what, last.code, last.keys(), keys, last.out)
	}
}

// freezer stops every process of its user that it finds but itself, again and again. The agent starts some with the
// rights of the site and waits for them.
const freezer = `timeout 25 python3 - <<'P'
import os, signal, time
me = {os.getpid(), os.getppid()}
while True:
    for pid in filter(str.isdigit, os.listdir("/proc")):
        try:
            if int(pid) not in me and os.stat("/proc/" + pid).st_uid == os.getuid() and b"fsop" in open("/proc/" + pid + "/cmdline", "rb").read(): os.kill(int(pid), signal.SIGSTOP)
        except OSError: pass
    time.sleep(0.001)
P`

// TestPackageStatusWithBackups has a complete server and asks it how it is: when all is well, with trouble of each
// kind, without the web interface and without the agent, and while a site does its worst.
func TestPackageStatusWithBackups(t *testing.T) {
	b := setUpWith(t, newDeb, newVersion)
	needSandbox(t)
	startS3(t)
	shop, blog := phpSpec(t, "shop.test", setupPHP), phpSpec(t, "blog.test", setupPHP)
	for _, spec := range []api.SiteSpec{shop, blog} {
		b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {spec.Domain.String()}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
		tls := programsPageOf(t, b, spec)
		question := tls.send(t, tls.site+"/tls", tls.site+"/tls/mode", "mode", api.TLSSelfSigned) // there is no Let's Encrypt here
		b.jobSucceeds(t, "a certificate of its own", b.confirm(t, tls.site+"/tls/mode", question, "Browsers then warn about the certificate"))
		put(t, spec, "public/index.php", "<?php echo 'fine';")
		put(t, spec, "public/shell.php", shell)
	}
	put(t, shop, "bot.php", "<?php while (true) sleep(1);")
	pages := programsPageOf(t, b, shop)
	b.jobSucceeds(t, "a program", b.confirm(t, pages.path(), pages.send(t, pages.path(), pages.path(), "name", "bot", "command", "php bot.php --password=canary"), "This adds the program bot"))
	job := b.addCronJob(t, pages.site, "0 0 1 1 *", `test ! -e fail || exit 3; : canary`)
	runNow(t, shop, job)

	// What a new server still lacks, if its provider has SSH accept passwords. The image of these machines does not.
	sshAccepts(t, "yes")
	first := asksAsRoot(t)
	t.Logf("a new server: exit code %d, %q\n%s", first.code, first.keys(), first.out)
	if !slices.Contains(first.keys(), "backup-no-remote") || !slices.Contains(first.recommended(), "ssh-passwords") {
		t.Errorf("a new server: %q, recommended %q", first.keys(), first.recommended())
	}
	if strings.Contains(strings.ToLower(first.out), "mariadb") {
		t.Errorf("nobody has wanted MariaDB:\n%s", first.out)
	}
	needMariaDB(t)
	mustRun(t, s3Setup()...)
	mustRun(t, "backup", "run")
	sshAccepts(t, "no")
	server := func() statusAsked { return asksAsRoot(t) }
	site := func() statusAsked { return asksAsRoot(t, "shop.test") }
	owner := func() statusAsked { return asksAsSite(t, shop) }
	wantStatus(t, "all is well on the server", 4*time.Minute, server)
	wantStatus(t, "all is well with the site", time.Minute, site)
	wantStatus(t, "all is well for the user of the site", time.Minute, owner)
	if page := b.get(t, "/"); !strings.Contains(page.body, "Nothing needs you") && !strings.Contains(page.body, "is in order") {
		t.Errorf("all is well for the command, and the dashboard says %s", page.body)
	}
	if t.Failed() {
		t.FailNow() // the rest builds on that
	}
	checkStatusAnswers(t, shop, blog)
	checkStatusTroubles(t, b, shop, job)
	checkStatusWithoutThePanel(t, shop)
	checkStatusOfAnother(t, shop, blog)
	checkStatusFlood(t, b, shop, blog)
	checkWatchingAccount(t)
	uid := siteUser(t, blog).Uid
	mustDelete(t, blog)
	// The panel lists it still.
	if a := asksAsRoot(t, "blog.test"); a.code != 1 || !slices.Equal(a.keys(), []string{"site-missing"}) {
		t.Errorf("a site that is gone from the server: exit code %d: %s", a.code, a.out)
	}
	for who, a := range map[string]statusAsked{"alone": asksAsRoot(t, "blog.test"), "in the list": asksAsRoot(t)} {
		i := slices.IndexFunc(a.Sites, func(site said.Site) bool { return site.Domain == "blog.test" })
		if i < 0 {
			t.Fatalf("%s: %s", who, a.out)
		}
		site := a.Sites[i]
		if site.State != said.SiteMissing || site.MemoryBytes != nil || site.Programs != nil || site.CronJobs != nil || len(site.Backups) != 2 || site.Backups[0].LastSuccess == nil || site.Backups[1].LastSuccess == nil || site.BackupBytes == nil {
			t.Errorf("%s: a site that is not there: %s", who, a.out)
		}
	}
	if left := remains(t, blog, uid); slices.ContainsFunc(left, func(s string) bool { return strings.Contains(s, "sp-status-") }) {
		t.Errorf("a deleted site leaves %q", left)
	}
}

// checkStatusAnswers looks at what is in the answers, from everywhere that code of a site runs.
func checkStatusAnswers(t *testing.T, shop, blog api.SiteSpec) {
	t.Helper()
	all := asksAsRoot(t)
	s := all.Server
	if s == nil || s.Web != said.Running || s.Agent != said.Running || s.MemoryBytes == nil || s.Disks == nil || s.Updates == nil || s.Updates.Looked != nil && s.Updates.Pending == nil || s.Backups == nil || len(s.Backups.Places) != 2 || len(all.Sites) != 2 ||
		s.Versions["nginx"] == "" || s.Versions["mariadb"] == "" || s.Versions["php"+setupPHP] == "" || !strings.HasPrefix(s.Versions["debian"], "13") || s.Versions["kernel"] == "" {
		t.Errorf("the server: %s", all.out)
	}
	mine := asksAsSite(t, shop)
	one := mine.Sites[0]
	for _, site := range all.Sites {
		if site.BackupBytes == nil || site.Domain == "shop.test" && one.BackupBytes != nil && *site.BackupBytes != *one.BackupBytes {
			t.Errorf("the size of %s in its last backup is another one in the list: %s", site.Domain, all.out)
		}
	}
	if one.PHP == nil || one.PHP.Version != setupPHP || one.MemoryBytes == nil || *one.MemoryBytes <= 0 || one.MemoryLimitBytes == nil || *one.MemoryLimitBytes < 256<<20 || one.Tasks == nil || *one.Tasks <= 0 || one.TasksLimit == nil || *one.TasksLimit != 1024 ||
		len(one.Programs) != 1 || one.Programs[0].State != api.ProgramRuns || len(one.CronJobs) != 1 || one.CronJobs[0].Result != said.CronSucceeded || one.Certificate == nil || len(one.Backups) != 2 || one.Backups[1].LastSuccess == nil || one.BackupBytes == nil ||
		one.Differences == nil || len(one.Differences) > 0 || one.Network == nil || one.Network.Certain {
		t.Errorf("the site: %s", mine.out)
	}
	t.Logf("the site: %s, within %s; the server within %s", mine.out, mine.took, all.took)
	text, err := exec.Command("/usr/bin/simple-panel", "status").Output()
	if err != nil || !strings.HasPrefix(string(text), "This server, ") || !strings.Contains(string(text), "shop.test") {
		t.Errorf("as text: %v %s", err, text)
	}
	t.Logf("the server as text:\n%s", text)
	for _, out := range []string{all.out, mine.out, string(text)} {
		if strings.Contains(out, "canary") {
			t.Errorf("the answer has the command of a program or a cron job: %s", out)
		}
	}
	// Root learns that the rules are in place.
	for _, a := range []statusAsked{all, asksAsRoot(t, "shop.test")} {
		for _, site := range a.Sites {
			if n := site.Network; n == nil || !n.Certain || len(n.Exceptions) > 0 {
				t.Errorf("the network of %s: %s", site.Domain, a.out)
			}
		}
	}
	// The process that answers the site is in its slice, and does not count.
	if site := asksAsRoot(t, "shop.test"); site.Sites[0].Tasks == nil || max(*site.Sites[0].Tasks-*one.Tasks, *one.Tasks-*site.Sites[0].Tasks) > 3 {
		t.Errorf("the site has %d processes for its user, and for root: %s", *one.Tasks, site.out)
	}
	ola := reloadVisitor(t, shop, "ola")
	for where, run := range map[string]func(string) string{
		"PHP":                  func(c string) string { return php(t, shop, c) },
		"SSH":                  func(c string) string { out, _ := ola.run(c); return out },
		"outside of a sandbox": func(c string) string { return asSite(t, shop, c) },
	} {
		time.Sleep(3 * time.Second)
		out := run("simple-panel status; echo code $?")
		if !strings.HasPrefix(out, "shop.test, ") || !strings.Contains(out, "code 0") || strings.Contains(out, "blog.test") || strings.Contains(out, "sudo") || !strings.Contains(out, "closed by its settings") {
			t.Errorf("%s: %s", where, out)
		}
		if where == "SSH" {
			t.Logf("the site as text:\n%s", out)
		}
	}
	// A site without PHP has it as well, and one that is disabled.
	var had api.SiteSpec // the settings that the panel has given it
	if err := json.Unmarshal(readOptional("/etc/simple-panel/sites/blog.test.json"), &had); err != nil {
		t.Fatal(err)
	}
	off := had
	off.Enabled = false
	mustApply(t, off)
	if a := asksAsSite(t, blog); len(a.Sites) != 1 || a.Sites[0].PHP == nil {
		t.Errorf("a site that is disabled: %s", a.out)
	}
	mustApply(t, had)
}

// checkStatusTroubles brings about trouble of each kind, and takes it away again.
func checkStatusTroubles(t *testing.T, b *browser, shop api.SiteSpec, job int64) {
	t.Helper()
	systemctl := func(args ...string) func() {
		return func() { t.Helper(); output(t, "/usr/bin/systemctl", args...) }
	}
	server := func() statusAsked { return asksAsRoot(t) }
	site := func() statusAsked { return asksAsRoot(t, "shop.test") }
	owner := func() statusAsked { return asksAsSite(t, shop) }
	for _, tt := range []struct {
		what          string
		begin, end    func()
		server, sites []string
	}{
		{"a stopped service", systemctl("stop", "fail2ban"), systemctl("start", "fail2ban"), []string{"service-down"}, nil},
		{"a restart is needed", func() { write(t, "/run/reboot-required", "") }, func() { os.Remove("/run/reboot-required") }, []string{"reboot-needed"}, nil},
		{"the PHP of the site", systemctl("stop", fpmUnit(shop)+".socket", fpmUnit(shop)+".service"), systemctl("start", fpmUnit(shop)+".socket", fpmUnit(shop)+".service"),
			[]string{"service-down"}, []string{"service-down", "site-differs"}},
		{"a pause", func() { asSite(t, shop, programCommand+"stop bot") }, func() { asSite(t, shop, programCommand+"start bot") }, []string{"program-paused"}, []string{"program-paused"}},
		{"a cron job", func() { put(t, shop, "fail", ""); runNow(t, shop, job) }, func() { asSite(t, shop, "rm /var/www/shop.test/fail"); runNow(t, shop, job) }, nil, []string{"cron-failed"}},
		{"a difference", systemctl("stop", reloadUnit(shop)+".socket"), systemctl("start", reloadUnit(shop)+".socket"), nil, []string{"site-differs"}},
	} {
		tt.begin()
		wantStatus(t, tt.what+", the server", 30*time.Second, server, tt.server...)
		wantStatus(t, tt.what+", the site for root", 30*time.Second, site, tt.sites...)
		wantStatus(t, tt.what+", the site for its user", 60*time.Second, owner, tt.sites...)
		if a := owner(); strings.Contains(a.out, "sudo") || strings.Contains(a.out, "blog.test") || strings.Contains(a.out, "fail2ban") {
			t.Errorf("%s: the user of the site reads %s", tt.what, a.out)
		}
		// The dashboard has the same words.
		page := b.get(t, "/").body
		for _, p := range server().Problems {
			if !strings.Contains(page, p.Title) {
				t.Errorf("%s: the dashboard does not say %q", tt.what, p.Title)
			}
		}
		if tt.what == "a restart is needed" {
			hides(t, b, server)
		}
		tt.end()
		wantStatus(t, "after "+tt.what+", the server", time.Minute, server)
		wantStatus(t, "after "+tt.what+", the site", time.Minute, owner)
	}
	// Passwords over SSH are no trouble, and the report recommends to turn them off.
	advised := func() bool { return slices.Contains(server().recommended(), "ssh-passwords") }
	sshAccepts(t, "yes")
	within(t, 30*time.Second, "passwords over SSH are among the recommendations", advised)
	wantStatus(t, "SSH that accepts passwords", 30*time.Second, server)
	sshAccepts(t, "no")
	within(t, 30*time.Second, "the recommendation about SSH goes", func() bool { return !advised() })
	// Root does the same with a program as the site.
	mustRun(t, "program", "stop", "shop.test", "bot")
	wantStatus(t, "root has paused a program", 30*time.Second, server, "program-paused")
	mustRun(t, "program", "start", "shop.test", "bot")
	wantStatus(t, "root has started it", 30*time.Second, server)
}

// hides hides the only warning, which the report still has, and shows it again.
func hides(t *testing.T, b *browser, server func() statusAsked) {
	t.Helper()
	sends := func(to string) answer {
		t.Helper()
		m := regexp.MustCompile(`action="` + to + `"><input type="hidden" name="problem" value="(\w+)">`).FindStringSubmatch(b.get(t, "/").body)
		if m == nil {
			t.Fatalf("the dashboard has no form for %s", to)
		}
		return b.post(t, to, url.Values{"problem": {m[1]}})
	}
	b.confirm(t, "/warnings/hide", sends("/warnings/hide"), "This hides the warning: ")
	if a := server(); a.code != 0 || len(a.Problems) != 1 || !a.Problems[0].Hidden {
		t.Errorf("a hidden warning: exit code %d, %s", a.code, a.out)
	}
	sends("/warnings/show")
	if a := server(); a.code != 1 || len(a.Problems) != 1 || a.Problems[0].Hidden {
		t.Errorf("shown again: exit code %d, %s", a.code, a.out)
	}
}

func sshAccepts(t *testing.T, passwords string) {
	t.Helper()
	// The first one counts, and the setup has one with 00-simple-panel.conf.
	write(t, "/etc/ssh/sshd_config.d/00-a-test.conf", "PasswordAuthentication "+passwords+"\nPermitRootLogin no\nKbdInteractiveAuthentication no\n")
	output(t, "/usr/bin/systemctl", "reload", "ssh")
}

// checkStatusWithoutThePanel stops the web interface, the agent, and both.
func checkStatusWithoutThePanel(t *testing.T, shop api.SiteSpec) {
	t.Helper()
	server := func() statusAsked { return asksAsRoot(t) }
	output(t, "/usr/bin/systemctl", "stop", serveSock, serveUnit)
	if a := server(); a.code != 1 || !slices.Equal(a.keys(), []string{"panel-stopped"}) || a.Server.Web != said.Stopped || len(a.Unknown) > 0 || len(a.Sites) != 2 {
		t.Errorf("without the web interface: %s", a.out)
	}
	if a := asksAsSite(t, shop); a.code != 0 {
		t.Errorf("without the web interface, the site: %s", a.out)
	}
	output(t, "/usr/bin/systemctl", "stop", agentSock, agentUnit)
	if a := server(); a.code != 1 || !slices.Equal(a.keys(), []string{"agent-stopped", "panel-stopped"}) || a.Server.Web != said.Stopped || a.Server.Agent != said.Stopped || len(a.Unknown) < 5 {
		t.Errorf("without both: %s", a.out)
	}
	output(t, "/usr/bin/systemctl", "start", serveSock, serveUnit) // which brings the socket of the agent back
	output(t, "/usr/bin/systemctl", "stop", agentSock, agentUnit)
	if a := server(); a.code != 1 || !slices.Equal(a.keys(), []string{"agent-stopped"}) || len(a.Unknown) < 14 || len(a.Sites) != 2 || a.Server.Agent != said.Stopped || a.Server.Web != said.Running || a.Server.Services != nil || a.took > 20*time.Second {
		t.Errorf("without the agent, after %s: %s", a.took, a.out)
	}
	if a := asksAsRoot(t, "shop.test"); a.code != 1 || !slices.Equal(a.keys(), []string{"agent-stopped"}) {
		t.Errorf("without the agent, the site for root: %s", a.out)
	}
	if a := asksAsSite(t, shop); a.code != 2 || len(a.Unknown) < 5 || len(a.Problems) > 0 {
		t.Errorf("without the agent, the site: %s", a.out)
	}
	wantChecked(t, "without the agent", 2)
	output(t, "/usr/bin/systemctl", "start", agentSock, agentUnit)
	wantStatus(t, "both run again", 4*time.Minute, server)
	wantStatus(t, "both run again, the site", time.Minute, func() statusAsked { return asksAsSite(t, shop) })
}

// checkStatusOfAnother has a site ask about the other one, in every way that there is.
func checkStatusOfAnother(t *testing.T, shop, blog api.SiteSpec) {
	t.Helper()
	jan := reloadVisitor(t, blog, "jan")
	socket := api.StatusSocket(shop.User.String())
	checkOwner(t, socket, siteUser(t, shop).Uid, siteUser(t, shop).Gid, os.ModeSocket|0o600)
	for where, run := range map[string]func(string) string{
		"SSH":            func(c string) string { out, _ := jan.run(c); return out },
		"PHP":            func(c string) string { return php(t, blog, c) },
		"blog by itself": func(c string) string { return asSite(t, blog, c) },
	} {
		if out := run(`python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect("` + socket + `"); print("connected")' 2>&1`); !strings.Contains(out, "Permission denied") {
			t.Errorf("%s: %s", where, out)
		}
		for _, command := range []string{"status shop.test", "status --json shop.test", api.PanelStatus + " own shop.test", api.PanelStatus + " server"} {
			out := run("simple-panel " + command + " 2>&1; echo code $?")
			if !strings.Contains(out, "code 2") || strings.Contains(out, "shop.test,") || strings.Contains(out, `"domain"`) {
				t.Errorf("%s: %s: %s", where, command, out)
			}
		}
		for _, command := range []string{"systemctl start sp-status-" + shop.User.String() + "@x.service", "cat /var/lib/simple-panel/panel/panel.db", "rm -f " + socket, "sudo -n simple-panel status"} {
			if out := run(command + " >/dev/null 2>&1 && echo DONE; true"); strings.Contains(out, "DONE") {
				t.Errorf("%s: %s works", where, command)
			}
		}
	}
}

// checkStatusFlood has the blog do all that it can against the socket, while others work.
func checkStatusFlood(t *testing.T, b *browser, shop, blog api.SiteSpec) {
	t.Helper()
	units := func() int {
		return strings.Count(output(t, "/usr/bin/systemctl", "list-units", "--all", "--plain", "--no-legend", "sp-status-"+blog.User.String()+"*"), "\n")
	}
	others := func(when string) {
		t.Helper()
		if a := asksAsSite(t, shop); a.code != 0 || a.took > 10*time.Second {
			t.Errorf("%s: the other site after %s: %s", when, a.took, a.out)
		}
		if a := asksAsRoot(t); a.took > 15*time.Second || a.Server == nil || a.Server.Agent != said.Running {
			t.Errorf("%s: root after %s: %s", when, a.took, a.out)
		}
		began := time.Now()
		if page := b.get(t, "/"); page.status != 200 || time.Since(began) > 5*time.Second {
			t.Errorf("%s: the dashboard after %s: %d", when, time.Since(began), page.status)
		}
		began = time.Now()
		if x, err := request("http://shop.test/", nil); err != nil || x.status != 200 && x.status != 301 || time.Since(began) > 2*time.Second {
			t.Errorf("%s: a page of the other site after %s: %d %v", when, time.Since(began), x.status, err)
		}
	}
	flooded := make(chan string)
	go func() { flooded <- asSite(t, blog, fmt.Sprintf(reloadFlood, 20, api.StatusSocket(blog.User.String()))) }()
	time.Sleep(3 * time.Second)
	for range 3 {
		others("during a flood")
		if n := units(); n > 3 { // the socket, its slice, and one that answers
			t.Errorf("systemd has %d units of the socket", n)
		}
	}
	t.Logf("the flood: %s", <-flooded)
	began := time.Now()
	if a := asksAsSite(t, blog); a.code != 0 {
		t.Errorf("after the flood: %s", a.out)
	}
	t.Logf("the blog has an answer %s after its flood", time.Since(began))

	// It stops what the agent runs with its rights.
	frozen := make(chan string)
	go func() { frozen <- asSite(t, blog, freezer) }()
	time.Sleep(time.Second)
	// They only live for a moment, so it does not catch one each time. An answer in time is right as well.
	var a statusAsked
	caught := becomes(15*time.Second, func() bool {
		a = asksAsSite(t, blog)
		return a.code != 0 || a.took > 40*time.Second
	})
	if !caught || len(a.Unknown) == 0 || a.took > 40*time.Second {
		t.Errorf("a site that stops the processes of the agent: exit code %d after %s: %s", a.code, a.took, a.out)
	}
	others("while a site stops the processes of the agent")
	<-frozen
	asSite(t, blog, "pkill -CONT -u $(id -u); true")

	checkStatusAtItsLimits(t, blog, others)

	// It does not read the answer.
	if out := asSite(t, blog, `timeout 5 python3 -c 'import socket, time; s = socket.socket(socket.AF_UNIX); s.connect("`+api.StatusSocket(blog.User.String())+`"); time.sleep(60)'; true`); strings.Contains(out, "Error") {
		t.Errorf("a client that does not read: %s", out)
	}
	wantStatus(t, "the blog in the end", 2*time.Minute, func() statusAsked { return asksAsSite(t, blog) })
	eventually(t, "only the socket is left", func() bool { return units() == 1 })
	if state := property(t, "sp-status-"+blog.User.String()+".socket", "ActiveState"); state != "active" {
		t.Errorf("the socket is %s", state)
	}
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--failed", "--plain", "--no-legend"); strings.Contains(failed, "sp-status-") {
		t.Errorf("failed units: %s", failed)
	}
}

// forks and eats bring the blog to its limits, for as many seconds as the argument says. What the kernel ends comes again.
const (
	forks = `import os, sys, time
end = time.time() + int(sys.argv[1])
while time.time() < end:
    try:
        if os.fork() == 0:
            time.sleep(max(0, end - time.time())); os._exit(0)
    except OSError: time.sleep(0.01)
`
	eats = `import os, sys, time
end = time.time() + int(sys.argv[1])
while time.time() < end:
    if os.fork() == 0:
        mine = []
        while time.time() < end: mine.append(bytearray(b'x' * (10 << 20)))
        os._exit(0)
    os.wait()
`
)

// checkStatusAtItsLimits has the blog ask while it has used up its processes, and then its memory. Whether there is an
// answer is up to the site. But the client ends in time, and others do not notice.
func checkStatusAtItsLimits(t *testing.T, blog api.SiteSpec, others func(when string)) {
	t.Helper()
	slice := "sp-site-" + blog.User.String() + ".slice"
	group := "/sys/fs/cgroup" + property(t, slice, "ControlGroup")
	number := func(name string) (n int) {
		fmt.Sscan(strings.TrimSpace(string(readOptional(group+"/"+name))), &n)
		return n
	}
	// How often the kernel has refused something because of the limit.
	refused := func(file, name string) (n int) {
		for line := range strings.Lines(string(readOptional(group + "/" + file))) {
			if words := strings.Fields(line); len(words) == 2 && words[0] == name {
				fmt.Sscan(words[1], &n)
			}
		}
		return n
	}
	before := number("memory.max")
	if before < 256<<20 {
		t.Fatalf("the slice of the blog has a limit of %d bytes", before)
	}
	for _, tt := range []struct {
		what, script, limit, file, event string
	}{
		{"no process left", forks, "pids.current", "pids.events", "max"},
		{"no memory left", eats, "memory.current", "memory.events", "oom_kill"},
	} {
		// PHP can have been ended by what was before.
		within(t, time.Minute, "the blog answers", func() bool {
			x, err := request("http://blog.test/shell.php", nil)
			return err == nil && x.status < 500
		})
		if tt.what == "no memory left" { // less than it may have, so that this small server is not full before
			if err := os.WriteFile(group+"/memory.max", []byte("200M"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		put(t, blog, "limit.py", tt.script)
		was := refused(tt.file, tt.event)
		php(t, blog, "setsid python3 /var/www/blog.test/limit.py 50 >/dev/null 2>&1 &")
		within(t, 30*time.Second, tt.what, func() bool { return refused(tt.file, tt.event) > was })
		a := asksAsSite(t, blog)
		t.Logf("%s (%d): exit code %d after %s, %q, not known: %d", tt.what, number(tt.limit), a.code, a.took, a.keys(), len(a.Unknown))
		if a.took > 50*time.Second {
			t.Errorf("%s: an answer after %s: %s", tt.what, a.took, a.out)
		}
		others(tt.what)
		if now := refused(tt.file, tt.event); now <= was {
			t.Errorf("%s: the blog was not at its limit", tt.what)
		}
		asSite(t, blog, "pkill -KILL -f limit.py; true")
		// Those that were killed count until they have ended, and PHP could not start what comes next. It would not say so.
		within(t, 30*time.Second, "what was killed has ended", func() bool { return number("pids.current") < 100 })
	}
	if err := os.WriteFile(group+"/memory.max", []byte(fmt.Sprint(before)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wantChecked runs the script for Nagios of docs/status.md on this server itself until it ends with this exit code. For
// a moment, something can be unknown, such as the files of nginx while something else changes the server.
func wantChecked(t *testing.T, what string, want int) {
	t.Helper()
	script := docBlock(t, "status.md", "sh", "ssh watch@ADDRESS)")
	script = strings.Replace(script, "ssh watch@ADDRESS", "simple-panel status --json </dev/null", 1)
	code := -1
	if !becomes(time.Minute, func() bool {
		cmd := exec.Command("/bin/sh", "-s")
		cmd.Stdin = strings.NewReader(script)
		out, err := cmd.Output()
		if len(out) == 0 {
			t.Fatalf("%s: the script for Nagios says nothing: %v", what, err)
		}
		if code = exitCodeOf(t, err); code != want {
			a := asksAsRoot(t)
			t.Logf("%s: the script for Nagios ends with %d, and right after that: %q, not known: %+v", what, code, a.keys(), a.Unknown)
		}
		return code == want
	}) {
		t.Errorf("%s: the script for Nagios ends with %d, want %d", what, code, want)
	}
}

// checkWatchingAccount makes the account of docs/status.md with the commands as they stand there.
func checkWatchingAccount(t *testing.T) {
	t.Helper()
	key, public := newKey(t, "watch")
	block := docBlock(t, "status.md", "sh", "useradd")
	if strings.Count(block, "ssh-ed25519 AAAA") != 1 {
		t.Fatalf("no place for the key: %s", block)
	}
	asRootTypes(t, strings.Replace(block, "ssh-ed25519 AAAA", public, 1))
	login := func(command string) (string, int) {
		t.Helper()
		out, err := sshClient(t, clientIP(2), "watch@"+serverIP, proof{key: key}, command).Output()
		return string(out), exitCodeOf(t, err)
	}
	updates(t)                                                                                          // until then, the report says that they are not known, which is exit code 2
	for _, command := range []string{"", "id", "simple-panel status", "sudo simple-panel backup run"} { // whatever it asks for
		out, code := login(command)
		if a := readStatus(t, "watch: "+command, out, code); code != 0 || a.Server == nil {
			t.Errorf("%q: exit code %d: %s", command, code, out)
		}
	}
	output(t, "/usr/bin/systemctl", "stop", "fail2ban")
	if out, code := login(""); code != 1 || !strings.Contains(out, "service-down") {
		t.Errorf("trouble: exit code %d: %s", code, out)
	}
	wantChecked(t, "something critical", 2)
	output(t, "/usr/bin/systemctl", "start", "fail2ban")
	wantChecked(t, "all is well", 0)
	write(t, "/run/reboot-required", "")
	wantChecked(t, "a warning", 1)
	os.Remove("/run/reboot-required")
	// Also with a shell of its own, it can do nothing else.
	watch := credential(t, "watch")
	if out := asUser(watch, "sudo -n simple-panel status"); !strings.HasPrefix(out, "This server, ") {
		t.Errorf("as text: %s", out)
	}
	for _, command := range []string{"sudo -n simple-panel status shop.test", "sudo -n simple-panel backup list", "sudo -n simple-panel status --json --json", "sudo -n simple-panel", "sudo -n id", "sudo -n -u simple-panel id",
		"simple-panel status", "echo x >>~/.ssh/authorized_keys", "touch ~/x", "cat /etc/sudoers.d/simple-panel-watch"} {
		if out := asUser(watch, command+" && echo DONE; true"); strings.Contains(out, "DONE") {
			t.Errorf("the account that only looks can run %s: %s", command, out)
		}
	}
	remove := docInline(t, "sudo rm -r /var/lib/watch")
	rights, account, ok := strings.Cut(remove, " && ")
	if !ok {
		t.Fatalf("docs/status.md removes the account with %s", remove)
	}
	asRootTypes(t, rights)
	within(t, time.Minute, "the account can go", func() bool { return exec.Command("/usr/bin/sudo", strings.Fields(account)[1:]...).Run() == nil })
	if exists("/etc/sudoers.d/simple-panel-watch")() || exists("/var/lib/watch")() {
		t.Errorf("%s leaves something", remove)
	}
}

// asRootTypes runs what somebody types at a prompt, each line of which must succeed.
func asRootTypes(t *testing.T, lines string) {
	t.Helper()
	cmd := exec.Command("/bin/bash", "-es")
	cmd.Stdin = strings.NewReader(lines)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", lines, err, out)
	}
}

// docInline returns the command in docs/status.md that begins like this and stands within a sentence.
func docInline(t *testing.T, begin string) string {
	t.Helper()
	page, err := os.ReadFile("/tmp/status.md") // see docBlock
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(page), "`"+begin)
	command, _, end := strings.Cut(rest, "`")
	if !ok || !end {
		t.Fatalf("docs/status.md has no %s", begin)
	}
	return begin + command
}
