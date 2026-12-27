package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestHook(t *testing.T) {
	// This machine is not set up, so there is nothing to do.
	for _, name := range []string{"post-dpkg", "refresh", "cert-renewed"} {
		var out, errOut strings.Builder
		if code := run([]string{"hook", name}, nil, &out, &errOut); code != 0 || out.String()+errOut.String() != "" {
			t.Errorf("%s: exit %d, %q %q", name, code, out.String(), errOut.String())
		}
	}
	// Apt installs nothing if this one fails.
	if code := run([]string{"hook", "packages", t.TempDir()}, nil, io.Discard, io.Discard); code != 1 {
		t.Errorf("nobody has said what may be installed: exit %d", code)
	}
	for _, args := range [][]string{{"hook"}, {"hook", "pre-dpkg"}, {"hook", "packages"}, {"hook", "post-dpkg", "x"}, {"hook", "cert-renewed", "x"}} {
		if code := run(args, nil, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// apt must go on if the hook fails, and if the program is not there: after the
// removal of the package the file stays.
func TestAptRunsTheHook(t *testing.T) {
	data, err := os.ReadFile("../../packaging/99simple-panel-apt")
	if err != nil {
		t.Fatal(err)
	}
	const want = `DPkg::Post-Invoke { "if [ -x /usr/bin/simple-panel ]; then /usr/bin/simple-panel hook post-dpkg || true; fi"; };`
	if !strings.Contains(string(data), "\n"+want+"\n") {
		t.Errorf("%s", data)
	}
	config, err := os.ReadFile("../../packaging/nfpm.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), "dst: /etc/apt/apt.conf.d/99simple-panel\n") {
		t.Error("the package does not ship it")
	}
}

func TestThePackageShipsTheRefresh(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile("../../packaging/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, unit := range []string{"simple-panel-refresh.service", "simple-panel-refresh.timer"} {
		if !strings.Contains(read("nfpm.yaml"), "dst: /usr/lib/systemd/system/"+unit+"\n") {
			t.Errorf("the package does not ship %s", unit)
		}
		// One upgrade arms the timer many times.
		if !strings.Contains(read(unit), "\nStartLimitIntervalSec=0\n") {
			t.Errorf("%s has a start limit", unit)
		}
		if !strings.Contains(read("prerm"), unit) {
			t.Errorf("a removal does not stop %s", unit)
		}
	}
	if !strings.Contains(read("simple-panel-refresh.service"), "\nExecStart=/usr/bin/simple-panel hook refresh\n") {
		t.Error("the service runs something else")
	}
}

// Nothing of a site starts before sysinit.target is reached, and that only wants the unit.
func TestThePackageGuardsSitesAtTheStart(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile("../../packaging/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	unit := read("simple-panel-guard.service")
	for _, line := range []string{"DefaultDependencies=no", "Before=sysinit.target", "WantedBy=sysinit.target", "ExecStart=/usr/bin/simple-panel guard", "RemainAfterExit=yes", "NotifyAccess=main", "FileDescriptorStoreMax=4", "TimeoutStartSec=10s"} {
		if !strings.Contains(unit, "\n"+line+"\n") {
			t.Errorf("the unit lacks %s", line)
		}
	}
	if !strings.Contains(read("nfpm.yaml"), "dst: /usr/lib/systemd/system/simple-panel-guard.service\n") || !strings.Contains(read("postrm"), "simple-panel-guard.service") {
		t.Error("the package does not bring it, or a purge leaves it")
	}
	if !strings.Contains(read("postinst"), `activators="simple-panel-guard.service `) {
		t.Error("an update does not start it before the agent")
	}
	const inRun = "/run/systemd/system/$guard"
	if !strings.Contains(read("prerm"), `cp "/usr/lib/systemd/system/$guard" "`+inRun+`"`) || !strings.Contains(read("postinst"), "\nrm -f /run/systemd/system/simple-panel-guard.service ") {
		t.Error("a removal does not leave the unit until the next start, or an installation leaves it in the way of a newer one")
	}
	_, stopped, _ := strings.Cut(read("prerm"), "deb-systemd-invoke stop")
	if stopped == "" || strings.Contains(stopped, "guard") {
		t.Error("a removal stops it, and gives back what sites must not have")
	}
	var out, errOut strings.Builder
	if code := run([]string{"guard", "x"}, nil, &out, &errOut); code != 2 {
		t.Errorf("exit code %d for an argument: %s", code, errOut.String())
	}
}

// The test of PHP runs as nobody, and root needs this to end one that hangs.
func TestTheRefreshCanKill(t *testing.T) {
	data, err := os.ReadFile("../../packaging/simple-panel-refresh.service")
	if err != nil {
		t.Fatal(err)
	}
	_, set, _ := strings.Cut(string(data), "\nCapabilityBoundingSet=")
	set, _, _ = strings.Cut(set, "\n")
	if !strings.Contains(set+" ", "CAP_KILL ") {
		t.Errorf("CapabilityBoundingSet=%s", set)
	}
}
