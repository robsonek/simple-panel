//go:build vm

package vm

import (
	"os"
	"slices"
	"testing"
)

func TestPHPSocketPermissionsInSiteStatus(t *testing.T) {
	webServer(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	checkHealthy(t, a)
	path := "/run/" + fpmUnit(a) + "/fpm.sock"
	check := func() {
		t.Helper()
		if got := status(t, a).Drift; !slices.Equal(got, []string{path + " has another owner or mode"}) {
			t.Errorf("the change of %s is reported as %q", path, got)
		}
		checkHealthy(t, b)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	check()
	mustApply(t, a)
	checkHealthy(t, a)
	if err := os.Chown(path, 0, 0); err != nil {
		t.Fatal(err)
	}
	check()
	mustApply(t, a)
	checkHealthy(t, a)
}
