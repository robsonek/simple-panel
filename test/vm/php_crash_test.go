//go:build vm

package vm

import (
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// A crash must stay with one pool even when both sites use the same PHP version.
func TestPHPCrashLeavesTheOtherSiteRunning(t *testing.T) {
	webServer(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	answers := func(spec api.SiteSpec) {
		t.Helper()
		name := spec.Domain.String()
		eventually(t, name+" serves its own files", func() bool {
			resp, err := request("http://"+name+"/", nil)
			return err == nil && resp.status == 200 && resp.body == name
		})
	}
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		put(t, spec, "owner", spec.Domain.String())
		put(t, spec, "public/index.php", "<?php readfile(__DIR__.'/../owner');")
		answers(spec)
	}
	unit := fpmUnit(a) + ".service"
	before := mainPIDs(t, unit, fpmUnit(b)+".service", "nginx.service")
	failures := probe(t, "http://b.test/", "b.test")
	defer func() {
		if n := failures(); n != 0 {
			t.Errorf("%d requests to b.test failed during the crash of a.test", n)
		}
	}()
	output(t, "/usr/bin/systemctl", "kill", "--kill-whom=main", "--signal=KILL", unit)
	restarted(t, before, unit)
	answers(a)
	checkHealthy(t, a)
	checkHealthy(t, b)
}
