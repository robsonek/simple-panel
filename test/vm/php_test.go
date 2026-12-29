//go:build vm

package vm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// panelWithWeb installs the package on the prebaked VM and sets it up for sites,
// as far as sites need it. The agent is the one of the package.
func panelWithWeb(t *testing.T) {
	t.Helper()
	needWebBase(t)
	stopDailyApt(t)
	installDeb(t, newDeb)
	// apt has just run the hook, on a server that is not set up.
	if state := property(t, "php8.5-fpm.service", "LoadState"); state == "masked" {
		t.Fatal("the hook acted before the setup")
	}
	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "update") // the prebaked VM may have old package lists
}

func answersPHP(t *testing.T, spec api.SiteSpec, version string) {
	t.Helper()
	eventually(t, fmt.Sprintf("%s answers with PHP %s", spec.Domain, version), func() bool {
		a, err := request("http://"+spec.Domain.String()+"/", nil)
		return err == nil && a.status == 200 && strings.HasPrefix(a.body, version+".")
	})
}

// mainPIDs are the main processes of units, which must all run.
func mainPIDs(t *testing.T, units ...string) map[string]string {
	t.Helper()
	pids := map[string]string{}
	for _, unit := range units {
		eventually(t, unit+" runs", func() bool {
			return property(t, unit, "ActiveState") == "active" && property(t, unit, "MainPID") != "0"
		})
		pids[unit] = property(t, unit, "MainPID")
	}
	return pids
}

// replacedFiles are the files below /usr that a process has loaded and that were
// replaced since.
func replacedFiles(t *testing.T, pid string) []string {
	t.Helper()
	maps, err := os.ReadFile("/proc/" + pid + "/maps")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Readlink("/proc/" + pid + "/exe")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, line := range append(strings.Split(string(maps), "\n"), exe) {
		if i := strings.Index(line, "/usr/"); i >= 0 && strings.HasSuffix(line, " (deleted)") {
			files = append(files, line[i:])
		}
	}
	return files
}

// restarted checks that exactly these units got a new process since before, and
// that none of them runs a replaced file.
func restarted(t *testing.T, before map[string]string, units ...string) map[string]string {
	t.Helper()
	for _, unit := range units {
		eventually(t, unit+" is restarted", func() bool {
			pid := property(t, unit, "MainPID")
			return pid != "0" && pid != before[unit] && property(t, unit, "ActiveState") == "active"
		})
	}
	after := map[string]string{}
	for unit, old := range before {
		after[unit] = property(t, unit, "MainPID")
		if !slices.Contains(units, unit) && after[unit] != old {
			t.Errorf("%s was restarted", unit)
		}
		if files := replacedFiles(t, after[unit]); len(files) > 0 {
			t.Errorf("%s runs replaced files: %q", unit, files)
		}
	}
	return after
}

func hookLog(t *testing.T) string {
	t.Helper()
	output(t, "/usr/bin/journalctl", "--sync")
	return output(t, "/usr/bin/journalctl", "--quiet", "--no-pager", "--output=cat", "--identifier=simple-panel-refresh")
}

func TestPHPUpgradeRestartsSites(t *testing.T) {
	panelWithWeb(t)
	up, other := phpSpec(t, "up.test", "8.4"), phpSpec(t, "other.test", "8.3")
	for _, spec := range []api.SiteSpec{up, other} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", `<?php echo PHP_VERSION;`)
		answersPHP(t, spec, spec.PHP.Version.String())
	}
	upUnit, otherUnit := fpmUnit(up)+".service", fpmUnit(other)+".service"
	pids := mainPIDs(t, upUnit, otherUnit, "nginx.service", "mariadb.service")

	// A package that no service uses. OPcache and its like map memory that is
	// marked as deleted all the time, which must not count.
	aptGet(t, "install", "--reinstall", "hostname")
	refreshed(t)
	pids = restarted(t, pids)
	maps, _ := os.ReadFile("/proc/" + pids[upUnit] + "/maps")
	t.Logf("%d mappings of the running PHP are marked as deleted", strings.Count(string(maps), "(deleted)"))
	// The stock services of the versions without a site were masked on the way.
	for _, version := range []string{"8.3", "8.4", "8.5"} {
		unit := "php" + version + "-fpm.service"
		if load, active := property(t, unit, "LoadState"), property(t, unit, "ActiveState"); load != "masked" || active == "active" {
			t.Errorf("%s is %s and %s", unit, load, active)
		}
	}
	if log := hookLog(t); strings.Contains(log, "restarting") {
		t.Errorf("the journal: %s", log)
	}

	// The upgrade of one PHP version replaces its files.
	aptGet(t, "install", "--reinstall", "php8.4-fpm", "php8.4-common")
	refreshed(t)
	pids = restarted(t, pids, upUnit)
	answersPHP(t, up, "8.4")
	answersPHP(t, other, "8.3")
	want := "restarting " + upUnit + ", which uses a replaced \"/usr/"
	if log := hookLog(t); strings.Count(log, "restarting ") != 1 || !strings.Contains(log, want) {
		t.Errorf("the journal, want one line with %q: %s", want, log)
	}

	// A library that all of them use.
	aptGet(t, "install", "--reinstall", "libssl3t64")
	refreshed(t)
	restarted(t, pids, upUnit, otherUnit, "nginx.service", "mariadb.service")
	answersPHP(t, up, "8.4")
	answersPHP(t, other, "8.3")
	checkHealthy(t, up)
	checkHealthy(t, other)
	t.Logf("the journal:\n%s", hookLog(t))

	noErrors(t)

	// The hook must not fail apt when it cannot do its work.
	if err := os.Rename("/usr/bin/simple-panel", "/usr/bin/simple-panel.away"); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "install", "--reinstall", "hostname")
	if err := sysruntest.WriteProgram("/usr/bin/simple-panel", []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "install", "--reinstall", "hostname")
}

// checkDaysOfPackages compares what the package of 8.2 on the server says about its day with what the repository says, and asks
// about a version that is not installed and one that does not exist.
func checkDaysOfPackages(t *testing.T) {
	t.Helper()
	const installed, old = "php8.2-common", "php7.4-common"
	found, err := apt.Candidates(t.Context(), sysrun.Exec{}, installed, old, "php9.9-common")
	if err != nil || len(found) != 2 || !found[installed].FromSury() || !found[old].FromSury() {
		t.Fatalf("%+v, %v", found, err)
	}
	list, err := call[api.PHPList](t, api.OpPHPList, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	built, err := apt.Sury.Built(t.Context(), found[installed])
	if here := list.Packages["8.2"]; err != nil || built.IsZero() || !here.Built.Equal(built) || here.Version != found[installed].Upstream() {
		t.Errorf("on the server %+v, in the repository %+v of %v, %v", here, found[installed], built, err)
	}
	if built, err := apt.Sury.Built(t.Context(), found[old]); err != nil || built.Year() < 2022 || built.After(time.Now()) || !strings.HasPrefix(found[old].Upstream(), "7.4.") {
		t.Errorf("%+v of %v, %v", found[old], built, err)
	}
}

func TestPHPInstallAndRemove(t *testing.T) {
	panelWithWeb(t)
	ref := api.PHPRef{Version: parse(t, ident.ParsePHPVersion, "8.2")}
	installed := func() []ident.PHPVersion {
		t.Helper()
		list, err := call[api.PHPList](t, api.OpPHPList, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		return list.Versions
	}
	if slices.Contains(installed(), ref.Version) {
		t.Fatal("PHP 8.2 is installed already")
	}
	if _, err := call[struct{}](t, api.OpPHPInstall, ref); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(installed(), ref.Version) {
		t.Errorf("installed: %v", installed())
	}
	for _, name := range []string{"fpm", "cli", "mbstring", "xml", "bcmath", "curl", "intl", "zip", "gd", "redis", "mysql", "sqlite3"} {
		status := output(t, "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status}", "php8.2-"+name)
		if status != "installed" {
			t.Errorf("php8.2-%s is %s", name, status)
		}
	}
	if list, err := call[api.PHPList](t, api.OpPHPList, struct{}{}); err != nil || !slices.Contains(list.Extensions["8.2"], "sqlite3") || slices.Contains(list.Extensions["8.2"], "fpm") {
		t.Errorf("extensions: %v, %v", list.Extensions, err)
	}
	checkDaysOfPackages(t)
	if load, active := property(t, "php8.2-fpm.service", "LoadState"), property(t, "php8.2-fpm.service", "ActiveState"); load != "masked" || active == "active" {
		t.Errorf("the stock service is %s and %s", load, active)
	}

	spec := phpSpec(t, "old.test", "8.2")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo PHP_VERSION;`)
	answersPHP(t, spec, "8.2")
	if _, err := call[struct{}](t, api.OpPHPRemove, ref); err == nil || !strings.Contains(err.Error(), "conflict: PHP 8.2 is used by old.test") {
		t.Errorf("removing a version in use: %v", err)
	}
	answersPHP(t, spec, "8.2")

	spec.PHP.Version = parse(t, ident.ParsePHPVersion, "8.4")
	mustApply(t, spec)
	answersPHP(t, spec, "8.4")
	removeNextToApt(t, ref)
	if slices.Contains(installed(), ref.Version) {
		t.Errorf("still installed: %v", installed())
	}
	if _, err := os.Stat("/etc/php/8.2/fpm/php.ini"); err != nil {
		t.Errorf("the configuration of PHP is gone: %v", err)
	}
	answersPHP(t, spec, "8.4")
	checkHealthy(t, spec)
	// The agent ran apt inside its own service, and the hook with it.
	refreshed(t)
	noErrors(t)
}

// A script of a package waits for ever. The removal gives up after ten minutes without a sign, but
// dpkg goes on, and somebody has to read what it writes until its end.
func TestPHPRemovalThatHangs(t *testing.T) {
	panelWithWeb(t)
	const script, hold = "/var/lib/dpkg/info/php8.2-fpm.prerm", "/run/sp-test-hold"
	ref := api.PHPRef{Version: parse(t, ident.ParsePHPVersion, "8.2")}
	old, other := phpSpec(t, "old.test", "8.2"), phpSpec(t, "other.test", "8.4") // which installs something, so before dpkg hangs
	if _, err := call[struct{}](t, api.OpPHPInstall, ref); err != nil {
		t.Fatal(err)
	}
	refreshed(t)
	data, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	head, rest, _ := strings.Cut(string(data), "\n")
	if err := sysruntest.WriteProgram(script, []byte(head+"\nwhile [ -e "+hold+" ]; do sleep 1; done\n"+rest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hold, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if _, err := call[struct{}](t, api.OpPHPRemove, ref); err == nil || !strings.Contains(err.Error(), "It goes on") || !strings.Contains(err.Error(), "php8.2-fpm.prerm") {
		t.Fatalf("after %s: %v", time.Since(began), err)
	}
	t.Logf("given up after %s", time.Since(began).Round(time.Second))
	if _, err := call[struct{}](t, api.OpSiteApply, old); err == nil || !strings.Contains(err.Error(), "PHP 8.2 is being removed") {
		t.Errorf("a site with the version that goes away: %v", err)
	}
	mustApply(t, other) // the lock is free

	pid := property(t, agentUnit, "MainPID")
	output(t, "/usr/bin/systemctl", "--no-block", "restart", agentUnit)
	time.Sleep(10 * time.Second)
	if now, state := property(t, agentUnit, "MainPID"), property(t, agentUnit, "ActiveState"); now != pid || state != "deactivating" {
		t.Errorf("the agent did not wait for dpkg: PID %s, then %s, %s", pid, now, state)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	within(t, 2*time.Minute, "another agent runs", func() bool {
		return property(t, agentUnit, "MainPID") != pid && property(t, agentUnit, "ActiveState") == "active"
	})
	if out := output(t, "/usr/bin/dpkg", "--audit"); out != "" {
		t.Errorf("dpkg has not finished:\n%s", out)
	}
	if status := output(t, "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status}", "php8.2-fpm"); status != "config-files" {
		t.Errorf("php8.2-fpm is %s", status)
	}
	if _, err := call[struct{}](t, api.OpSiteApply, old); err == nil || !strings.Contains(err.Error(), "PHP 8.2 is not installed") {
		t.Errorf("after the removal: %v", err)
	}
	checkHealthy(t, other)
}

// removeNextToApt removes a version while another package manager is at work. Until that has
// ended, the removal must not keep others from changing the server.
func removeNextToApt(t *testing.T, ref api.PHPRef) {
	t.Helper()
	unlock := lockFile(t, "/var/lib/dpkg/lock-frontend")
	done := make(chan error, 1)
	go func() {
		_, err := call[struct{}](t, api.OpPHPRemove, ref)
		done <- err
	}()
	time.Sleep(3 * time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := agent.Exclusively(ctx, sysrun.Exec{}, func() error { return nil }); err != nil {
		t.Errorf("nothing else can change the server: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the removal did not wait: %v", err)
	default:
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// refreshed waits until the restarts that follow a run of dpkg are done.
func refreshed(t *testing.T) {
	t.Helper()
	idle := func(unit string) bool {
		state := property(t, unit, "ActiveState")
		return state == "inactive" || state == "failed"
	}
	time.Sleep(2 * time.Second) // the hook does not wait for systemd
	for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(time.Second) {
		if idle("simple-panel-refresh.timer") && idle("simple-panel-refresh.service") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the refresh does not end:\n%s", hookLog(t))
		}
	}
}

// starts counts how often a unit was started since then.
func starts(t *testing.T, unit string, since time.Time) int {
	t.Helper()
	output(t, "/usr/bin/journalctl", "--sync")
	out := output(t, "/usr/bin/journalctl", "--quiet", "--no-pager", "--output=cat", fmt.Sprintf("--since=@%d", since.Unix()),
		"UNIT="+unit, "MESSAGE_ID=39f53479d3a045ac8e11786248231fbf") // "Started ..."
	return strings.Count(out, "\n")
}

// An upgrade of several libraries runs dpkg again and again, within the few
// seconds in which systemd starts a service only five times.
func TestPHPUpgradeRestartsOnce(t *testing.T) {
	panelWithWeb(t)
	spec := phpSpec(t, "once.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo PHP_VERSION;`)
	answersPHP(t, spec, "8.4")
	refreshed(t)
	units := []string{fpmUnit(spec) + ".service", "nginx.service", "mariadb.service"}
	pids := mainPIDs(t, units...)

	libraries := []string{"libssl3t64", "zlib1g", "libpcre2-8-0", "libcrypt1", "libzstd1", "liblzma5", "libssl3t64"}
	// Downloaded first, so that the steps follow each other closely.
	aptGet(t, append([]string{"install", "--reinstall", "--download-only"}, libraries...)...)
	since := time.Now()
	time.Sleep(time.Second)
	for _, library := range libraries {
		aptGet(t, "install", "--reinstall", library)
	}
	refreshed(t)
	restarted(t, pids, units...)
	noErrors(t)
	for _, unit := range units {
		if n := starts(t, unit, since); n != 1 {
			t.Errorf("%s was started %d times", unit, n)
		}
		if state := property(t, unit, "ActiveState"); state != "active" {
			t.Errorf("%s is %s", unit, state)
		}
	}
	answersPHP(t, spec, "8.4")
	t.Logf("the journal:\n%s", hookLog(t))
}

// noErrors checks that the refresh could do all that it wanted.
func noErrors(t *testing.T) {
	t.Helper()
	output(t, "/usr/bin/journalctl", "--sync")
	out := output(t, "/usr/bin/journalctl", "--quiet", "--no-pager", "--output=cat", "--identifier=simple-panel-refresh", "--priority=err")
	if out != "" {
		t.Errorf("the refresh failed:\n%s", out)
	}
}

func TestPHPUpgradeKeepsSitesOfABrokenPHP(t *testing.T) {
	panelWithWeb(t)
	up, other := phpSpec(t, "up.test", "8.4"), phpSpec(t, "other.test", "8.3")
	for _, spec := range []api.SiteSpec{up, other} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", `<?php echo PHP_VERSION;`)
		answersPHP(t, spec, spec.PHP.Version.String())
	}
	refreshed(t)
	upUnit, otherUnit := fpmUnit(up)+".service", fpmUnit(other)+".service"
	pids := mainPIDs(t, upUnit, otherUnit, "nginx.service", "mariadb.service")

	// An upgrade that brings a PHP which cannot start.
	output(t, "/usr/bin/cp", "/usr/bin/false", "/usr/sbin/php-fpm8.4.sp-test")
	if err := os.Rename("/usr/sbin/php-fpm8.4.sp-test", "/usr/sbin/php-fpm8.4"); err != nil {
		t.Fatal(err)
	}
	// While a package manager works, the refresh puts itself off.
	unlock := lockFile(t, "/var/lib/dpkg/lock-frontend")
	output(t, "/usr/bin/systemctl", "start", "simple-panel-refresh.service")
	if state := property(t, "simple-panel-refresh.timer", "ActiveState"); state != "active" {
		t.Errorf("the timer is %s while dpkg is locked", state)
	}
	if log := hookLog(t); !strings.Contains(log, "a package manager still works") || strings.Contains(log, "restarting sp-") {
		t.Errorf("the journal: %s", log)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}

	// A library that all of them use, and apt runs the hook.
	aptGet(t, "install", "--reinstall", "libssl3t64")
	refreshed(t)
	eventually(t, "the others are restarted", func() bool {
		return property(t, otherUnit, "MainPID") != pids[otherUnit] && property(t, "nginx.service", "MainPID") != pids["nginx.service"]
	})
	if pid := property(t, upUnit, "MainPID"); pid != pids[upUnit] {
		t.Errorf("the site of the broken PHP was restarted: %s, then %s", pids[upUnit], pid)
	}
	answersPHP(t, up, "8.4")
	if log, want := hookLog(t), "PHP 8.4 does not start, so these keep running: "+upUnit; !strings.Contains(log, want) {
		t.Errorf("the journal lacks %q: %s", want, log)
	}

	// The next upgrade brings one that works.
	aptGet(t, "install", "--reinstall", "php8.4-fpm")
	refreshed(t)
	eventually(t, "the site is restarted", func() bool {
		pid := property(t, upUnit, "MainPID")
		return pid != "0" && pid != pids[upUnit] && len(replacedFiles(t, pid)) == 0
	})
	answersPHP(t, up, "8.4")
	checkHealthy(t, up)
	t.Logf("the journal:\n%s", hookLog(t))
}

// A process that runs is better than one that cannot start, be it with an old file.
func TestPHPUpgradeKeepsWhatWouldNotStart(t *testing.T) {
	panelWithWeb(t)
	closed, other := phpSpec(t, "closed.test", "8.4"), phpSpec(t, "other.test", "8.4")
	for _, spec := range []api.SiteSpec{closed, other} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", `<?php echo PHP_VERSION;`)
		answersPHP(t, spec, "8.4")
	}
	refreshed(t)
	closedUnit, otherUnit := fpmUnit(closed)+".service", fpmUnit(other)+".service"
	pids := mainPIDs(t, closedUnit, otherUnit, "nginx.service", "mariadb.service")

	// The running process has its log open, and another one could not open it.
	asSite(t, closed, "chmod 0 /var/log/simple-panel/sites/closed.test/php.log")
	// MariaDB does not start with an option that it does not know.
	const broken = "/etc/mysql/mariadb.conf.d/99-sp-test.cnf"
	if err := os.WriteFile(broken, []byte("[mariadbd]\nsp-test-no-such-option=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "install", "--reinstall", "libssl3t64")
	refreshed(t)
	for unit, stays := range map[string]bool{closedUnit: true, "mariadb.service": true, otherUnit: false, "nginx.service": false} {
		if pid := property(t, unit, "MainPID"); property(t, unit, "ActiveState") != "active" || (pid == pids[unit]) != stays {
			t.Errorf("%s: %s, PID %s, then %s", unit, property(t, unit, "ActiveState"), pids[unit], pid)
		}
	}
	answersPHP(t, closed, "8.4")
	answersPHP(t, other, "8.4")
	log := hookLog(t)
	for _, want := range []string{"not restarting " + closedUnit + ", which would not start again", "not restarting mariadb.service, which uses a replaced"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal lacks %q: %s", want, log)
		}
	}

	// The next upgrade finds both in order. MariaDB has a setting of a plugin that was
	// installed with SQL.
	output(t, "/usr/bin/mariadb", "--execute=INSTALL SONAME 'server_audit'")
	if err := os.WriteFile(broken, []byte("[mariadbd]\nserver_audit_logging=OFF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustApply(t, closed)
	aptGet(t, "install", "--reinstall", "libssl3t64")
	refreshed(t)
	restarted(t, pids, closedUnit, otherUnit, "nginx.service", "mariadb.service")
	t.Logf("the journal:\n%s", hookLog(t))
}

// A PHP that hangs when it is tested must not keep the refresh from ending.
func TestPHPUpgradeWithAHangingPHP(t *testing.T) {
	panelWithWeb(t)
	spec := phpSpec(t, "hang.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo PHP_VERSION;`)
	answersPHP(t, spec, "8.4")
	refreshed(t)
	unit := fpmUnit(spec) + ".service"
	pids := mainPIDs(t, unit, "nginx.service", "mariadb.service")

	if err := sysruntest.WriteProgram("/usr/sbin/php-fpm8.4.sp-test", []byte("#!/bin/sh\nexec sleep 1000\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("/usr/sbin/php-fpm8.4.sp-test", "/usr/sbin/php-fpm8.4"); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "install", "--reinstall", "libssl3t64")
	refreshed(t)
	for _, server := range []string{"nginx.service", "mariadb.service"} {
		if property(t, server, "MainPID") == pids[server] || property(t, server, "ActiveState") != "active" {
			t.Errorf("%s was not restarted", server)
		}
	}
	if property(t, unit, "MainPID") != pids[unit] {
		t.Error("the site of the hanging PHP was restarted")
	}
	answersPHP(t, spec, "8.4")
	if log := hookLog(t); !strings.Contains(log, "PHP 8.4 does not start, so these keep running: "+unit) {
		t.Errorf("not reported: %s", log)
	}
	if out, err := exec.Command("/usr/bin/pgrep", "--full", "sleep 1000").CombinedOutput(); err == nil {
		t.Errorf("the test of PHP still runs: %s", out)
	}
}

// withoutSury returns what runs commands of docs/php-without-sury.md: every block that has one of the
// parts, together. The output must contain want.
func withoutSury(t *testing.T) (run func(want string, parts ...string)) {
	t.Helper()
	docs, err := os.ReadFile("/tmp/php-without-sury.md") // run.sh puts it there
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	for _, m := range regexp.MustCompile("(?ms)^ *```sh\n(.*?)^ *```$").FindAllStringSubmatch(string(docs), -1) {
		blocks = append(blocks, m[1])
	}
	return func(want string, parts ...string) {
		t.Helper()
		var script string
		for _, part := range parts {
			i := slices.IndexFunc(blocks, func(block string) bool { return strings.Contains(block, part) })
			if i < 0 {
				t.Fatalf("the documentation has no commands with %q", part)
			}
			script += blocks[i]
		}
		// Nobody is there who answers apt.
		script = strings.ReplaceAll(script, "sudo apt install ", "sudo DEBIAN_FRONTEND=noninteractive apt-get -y install ")
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-s")
		cmd.Stdin = strings.NewReader("{\n" + script + "} </dev/null\n") // or apt would read the rest of it
		out, err := cmd.CombinedOutput()
		t.Logf("$ %s\n%s", script, out)
		if err != nil || !strings.Contains(string(out), want) {
			t.Fatalf("%v, want %q", err, want)
		}
	}
}

// checkNothingFromSury looks at the packages after the change.
func checkNothingFromSury(t *testing.T) {
	t.Helper()
	for _, line := range strings.Split(output(t, "/usr/bin/dpkg-query", "-W", "-f", "${db:Status-Status} ${Package} ${Version}\n"), "\n") {
		if strings.HasPrefix(line, "installed ") && strings.Contains(line, "debsuryorg") {
			t.Errorf("left from Sury: %s", line)
		}
	}
	if got := version(t, "php8.4-fpm"); !strings.Contains(got, "deb13") {
		t.Errorf("PHP is %s", got)
	}
}

// Sury has stopped working for good, on a server as version 0.1.0 has set it up: with PHP 8.4.
func TestPHPUpgradeToDebianWithoutSury(t *testing.T) {
	panelWithWeb(t)
	run := withoutSury(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo PHP_VERSION, " "; $all = get_loaded_extensions(); sort($all); echo implode(",", $all);`)
	answersPHP(t, spec, "8.4")
	extensions := func() string {
		t.Helper()
		a, err := request("http://a.test/", nil)
		if err != nil {
			t.Fatal(err)
		}
		_, all, _ := strings.Cut(a.body, " ")
		return all
	}
	before := extensions()
	for _, version := range []string{"8.3", "8.5"} {
		if _, err := call[struct{}](t, api.OpPHPRemove, api.PHPRef{Version: parse(t, ident.ParsePHPVersion, version)}); err != nil {
			t.Fatal(err)
		}
	}
	refreshed(t)
	unit := fpmUnit(spec) + ".service"
	pids := mainPIDs(t, unit)

	run("", "mv /etc/apt/sources.list.d/simple-panel-sury.sources")
	run("php8.4-fpm", "sury=$(", "--allow-downgrades")
	checkNothingFromSury(t)
	refreshed(t)
	restarted(t, pids, unit)
	answersPHP(t, spec, "8.4")
	if after := extensions(); after != before {
		t.Errorf("extensions before\n%s\nafter\n%s", before, after)
	}
	checkHealthy(t, spec)
}

// The same on a server that never had PHP 8.4, as the setup leaves it.
func TestPHPUpgradeToDebianWithoutPHP84(t *testing.T) {
	panelWithWeb(t)
	run := withoutSury(t)
	ref := func(version string) api.PHPRef { return api.PHPRef{Version: parse(t, ident.ParsePHPVersion, version)} }
	for _, version := range []string{"8.3", "8.4"} {
		if _, err := call[struct{}](t, api.OpPHPRemove, ref(version)); err != nil {
			t.Fatal(err)
		}
	}
	// All packages of the panel, and not only those of the prebaked VM.
	if _, err := call[struct{}](t, api.OpPHPInstall, ref(setupPHP)); err != nil {
		t.Fatal(err)
	}
	spec := phpSpec(t, "a.test", setupPHP)
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo PHP_VERSION, " ", extension_loaded("Zend OPcache") && extension_loaded("redis") && extension_loaded("gd") ? "complete" : "incomplete";`)
	answersPHP(t, spec, setupPHP)
	complete := func() {
		t.Helper()
		if a, err := request("http://a.test/", nil); err != nil || !strings.HasSuffix(a.body, " complete") {
			t.Errorf("extensions: %q, %v", a.body, err)
		}
	}
	complete()

	run("", "mv /etc/apt/sources.list.d/simple-panel-sury.sources")
	run("", "systemctl mask php8.4-fpm.service")
	answersPHP(t, spec, setupPHP) // it goes on until somebody changes the site
	if list, err := call[api.PHPList](t, api.OpPHPList, struct{}{}); err != nil || fmt.Sprint(list.Versions) != "[8.4 "+setupPHP+"]" {
		t.Errorf("the page PHP: %v, %v", list.Versions, err)
	}
	spec.PHP.Version = ref("8.4").Version
	mustApply(t, spec)
	answersPHP(t, spec, "8.4")
	if _, err := call[struct{}](t, api.OpPHPRemove, ref(setupPHP)); err != nil {
		t.Fatal(err)
	}
	refreshed(t)
	unit := fpmUnit(spec) + ".service"
	pids := mainPIDs(t, unit)
	run("php-common", "sury=$(", "--allow-downgrades") // 8.4 is that of Debian already
	checkNothingFromSury(t)
	refreshed(t)
	restarted(t, pids, unit)
	answersPHP(t, spec, "8.4")
	complete()
	checkHealthy(t, spec)
}
