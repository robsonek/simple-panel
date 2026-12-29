//go:build vm

package vm

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Stop at the boundary between dpkg unpacking and configuring an upgrade.
// The next boot must keep the site isolated even before dpkg resumes.
func TestPackageResumeAfterUnpack(t *testing.T) {
	const domain = "resume.test"
	if !exists(rebootFile)() {
		setUpWith(t, oldDeb, oldVersion)
		stopDailyApt(t)
		spec := phpSpec(t, domain, setupPHP)
		mustApply(t, spec)
		put(t, spec, "public/index.php", "<?php echo 'ready';")
		uid := siteUser(t, spec).Uid
		if uid == 0 {
			t.Fatal("expected an unprivileged site")
		}
		checkUpgradeIsolation(t, spec, uid)
		output(t, "/usr/bin/dpkg", "--unpack", newDeb)
		checkUnpacked(t)
		checkUpgradeIsolation(t, spec, uid)
		write(t, rebootFile, strconv.Itoa(int(uid)))
		return
	}

	stopDailyApt(t)
	outsideNetwork(t)
	uid, err := strconv.ParseUint(strings.TrimSpace(string(readOptional(rebootFile))), 10, 32)
	if err != nil || uid == 0 {
		t.Fatalf("invalid saved site UID: %v", err)
	}
	if err := os.Remove(rebootFile); err != nil {
		t.Fatal(err)
	}
	// Reconstruct only the identity, without installing anything on this boot.
	spec := openSpec(t, domain, setupPHP)
	spec.Network.Closed = true
	checkUnpacked(t)
	checkUpgradeIsolation(t, spec, uint32(uid))
	before := mainPIDs(t, agentUnit, serveUnit, "nginx.service", fpmUnit(spec)+".service")
	output(t, "/usr/bin/dpkg", "--configure", "simple-panel")
	checkInstalled(t, newVersion)
	restarted(t, before, agentUnit, serveUnit)
	checkUpgradeIsolation(t, spec, uint32(uid))
	if audit := output(t, "/usr/bin/dpkg", "--audit"); strings.TrimSpace(audit) != "" {
		t.Errorf("dpkg after recovery: %s", audit)
	}
}

func checkUnpacked(t *testing.T) {
	t.Helper()
	got := output(t, "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status} ${Version}", "simple-panel")
	if strings.TrimSpace(got) != "unpacked "+newVersion {
		t.Fatalf("expected the new package awaiting configuration, got %q", got)
	}
}

func checkUpgradeIsolation(t *testing.T, spec api.SiteSpec, uid uint32) {
	t.Helper()
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	waitActive(t, "nginx.service")
	checkGuardUnit(t)
	panelUser := credential(t, api.PanelUser)
	checkOwner(t, api.SocketPath, 0, panelUser.Gid, os.ModeSocket|0o660)
	checkOwner(t, webSocket, panelUser.Uid, uint32(gidOf(t, "www-data")), os.ModeSocket|0o660)
	checkOwner(t, localKey, 0, 0, 0o600)
	for _, unit := range []string{agentUnit, serveUnit} {
		status := processStatus(t, property(t, unit, "MainPID"))
		if !slices.Equal(status["NoNewPrivs"], []string{"1"}) || !slices.Equal(status["Seccomp"], []string{"2"}) {
			t.Errorf("%s lost its process restrictions", unit)
		}
		if unit == serveUnit && !slices.Equal(status["CapBnd"], []string{"0000000000000000"}) {
			t.Error("the panel has capabilities")
		}
	}
	eventually(t, "the site answers after the package change", func() bool {
		page, err := request("http://"+spec.Domain.String()+"/", nil)
		return err == nil && page.status == 200 && page.body == "ready"
	})
	if siteUser(t, spec).Uid != uid || property(t, fpmUnit(spec)+".service", "User") != spec.User.String() {
		t.Error("the site changed identity")
	}
	state := networkOf(t, spec)
	if state.Applied == nil || state.Rules != api.NetworkRulesLoaded || !state.Network.Closed ||
		state.Problem != "" || len(state.Network.Ports) != 0 || len(state.Network.Networks) != 0 {
		t.Error("expected a closed site with its network rules loaded and no exceptions")
	}
	want := 303 // to the sign-in
	if exists("/etc/simple-panel/gate.htpasswd")() {
		want = 401 // an earlier version has set this server up, and it keeps its password in front of the panel
	}
	if page := newBrowser(clientIP(2)).get(t, "/sites"); page.status != want {
		t.Errorf("panel without a session: HTTP %d, want %d", page.status, want)
	}
}
