//go:build vm

package vm

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// panelWithWeb installs the package on the prebaked VM and sets it up for sites,
// as far as sites need it. The agent is the one of the package.
func panelWithWeb(t *testing.T) {
	t.Helper()
	needWebBase(t)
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
	return output(t, "/usr/bin/journalctl", "--quiet", "--no-pager", "--output=cat", "--identifier=simple-panel-hook")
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
	pids = restarted(t, pids, upUnit)
	answersPHP(t, up, "8.4")
	answersPHP(t, other, "8.3")
	want := "restarting " + upUnit + ", which used a replaced /usr/"
	if log := hookLog(t); strings.Count(log, "restarting ") != 1 || !strings.Contains(log, want) {
		t.Errorf("the journal, want one line with %q: %s", want, log)
	}

	// A library that all of them use.
	aptGet(t, "install", "--reinstall", "libssl3t64")
	restarted(t, pids, upUnit, otherUnit, "nginx.service", "mariadb.service")
	answersPHP(t, up, "8.4")
	answersPHP(t, other, "8.3")
	checkHealthy(t, up)
	checkHealthy(t, other)
	t.Logf("the journal:\n%s", hookLog(t))

	// The hook must not fail apt when it cannot do its work.
	if err := os.Rename("/usr/bin/simple-panel", "/usr/bin/simple-panel.away"); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "install", "--reinstall", "hostname")
	if err := os.WriteFile("/usr/bin/simple-panel", []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	aptGet(t, "install", "--reinstall", "hostname")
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
	for _, name := range []string{"fpm", "cli", "mbstring", "xml", "bcmath", "curl", "intl", "zip", "gd", "redis", "mysql"} {
		status := output(t, "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status}", "php8.2-"+name)
		if status != "installed" {
			t.Errorf("php8.2-%s is %s", name, status)
		}
	}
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
	if _, err := call[struct{}](t, api.OpPHPRemove, ref); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(installed(), ref.Version) {
		t.Errorf("still installed: %v", installed())
	}
	if _, err := os.Stat("/etc/php/8.2/fpm/php.ini"); err != nil {
		t.Errorf("the configuration of PHP is gone: %v", err)
	}
	answersPHP(t, spec, "8.4")
	checkHealthy(t, spec)
}
