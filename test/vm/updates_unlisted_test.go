//go:build vm

package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// An update installs only the packages the page listed. A changed or mirrored repository
// that offers a chosen package an extra dependency, whose script would run as root, must
// have the whole transaction refused, both when the extra appears at plan time and when it
// appears only between the plan and the real run, where only the DPkg guard hook can catch
// it. No marker of such a script may be written.
func TestUpdatesRefuseAnUnlistedPackage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	exec.Command("cloud-init", "status", "--wait").Run()
	stopDailyApt(t)
	markers := []string{"/root/sp-ran-bait", "/root/sp-ran-evil"}
	clean := func() {
		for _, m := range markers {
			os.Remove(m)
		}
	}
	clean()
	noMarkers := func(what string) {
		t.Helper()
		for _, m := range markers {
			if _, err := os.Stat(m); err == nil {
				t.Errorf("%s: a package script ran as root (%s exists)", what, m)
			}
		}
	}
	changer := sysruntest.Changer{Runner: sysrun.Exec{}}
	forget := func([]string) error { return nil }
	refusedExtra := func(what string, err error, name string) {
		t.Helper()
		var more *apt.MoreNeededError
		if !errors.As(err, &more) {
			t.Errorf("%s: want a refusal of %s, got %v", what, name, err)
			return
		}
		got := false
		for _, u := range more.Updates {
			if u.Name == name {
				got = true
			}
		}
		if !got {
			t.Errorf("%s: refusal does not name %s: %v", what, name, err)
		}
	}
	preinst := "touch /root/sp-ran-%s\n"

	// A harmless package is installed from the local repository.
	offer(t, offered{"sp-bait", 1, "", ""})
	aptGet(t, "install", "sp-bait")
	if version(t, "sp-bait") != "1" {
		t.Fatalf("sp-bait is %q, not installed", version(t, "sp-bait"))
	}

	// sp-bait 2 now needs an extra package sp-evil. Both have a preinst that writes a marker
	// as root. The panel asked for sp-bait alone.
	offer(t,
		offered{"sp-bait", 2, "sp-evil (= 1)", fmt.Sprintf(preinst, "bait")},
		offered{"sp-evil", 1, "", fmt.Sprintf(preinst, "evil")},
	)
	two := []apt.Update{{Name: "sp-bait", From: "1", To: "2"}}
	err := apt.Upgrade(ctx, changer, nil, two, two, forget)
	refusedExtra("an extra dependency at plan time", err, "sp-evil")
	noMarkers("upgrade with a hidden dependency")
	if version(t, "sp-bait") != "1" || version(t, "sp-evil") != "" {
		t.Errorf("sp-bait %q, sp-evil %q after a refused upgrade", version(t, "sp-bait"), version(t, "sp-evil"))
	}

	// The same, but the extra package appears only between the plan and the real run, so
	// that only the guard's DPkg hook can catch it.
	offer(t, offered{"sp-bait", 2, "", ""}, offered{"sp-evil", 1, "", fmt.Sprintf(preinst, "evil")})
	run := &beforeRun{do: func() {
		offer(t, offered{"sp-bait", 2, "sp-evil (= 1)", fmt.Sprintf(preinst, "bait")}, offered{"sp-evil", 1, "", fmt.Sprintf(preinst, "evil")})
	}}
	err = apt.Upgrade(ctx, sysruntest.Changer{Runner: run}, nil, two, two, forget)
	if run.do != nil {
		t.Error("apt was not asked, so the hook was not exercised")
	}
	refusedExtra("an extra dependency injected before the run", err, "sp-evil")
	noMarkers("the guard hook")
	if version(t, "sp-bait") != "1" || version(t, "sp-evil") != "" {
		t.Errorf("sp-bait %q, sp-evil %q after the hook refused", version(t, "sp-bait"), version(t, "sp-evil"))
	}

	aptGet(t, "purge", "sp-bait")
	clean()
}
