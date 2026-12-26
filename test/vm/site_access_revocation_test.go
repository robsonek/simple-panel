//go:build vm

package vm

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// Follow the first step of docs/security.md. A deployer uses the same key
// for two sites. Removing it from one site must leave the other session open.
func TestRevokingAccessToOneSite(t *testing.T) {
	webServer(t)
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	key, public := newKey(t, "deployer")
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		applyKeys(t, spec, public)
		name := spec.Domain.String()
		put(t, spec, "public/index.php", "<?php echo '"+name+"';")
		within(t, 10*time.Second, name+" answers", func() bool {
			r, err := request("http://"+name+"/", nil)
			return err == nil && r.status == 200 && r.body == name
		})
	}
	applyCron(t, a, cronJobSpec(t, 1, never, "sleep 300"))
	startCron(t, a, 1)
	within(t, 10*time.Second, "the job runs", func() bool {
		return property(t, cronUnit(a, 1), "ActiveState") == "activating"
	})
	first, second := visitorOf{t, clientIP(2), a, key}, visitorOf{t, clientIP(2), b, key}
	const waitForInput = "echo ready; read -r -t 90 line && pwd"
	session, firstIn, out := first.start(waitForInput + " && sleep 300")
	other, secondIn, reply := second.start(waitForInput)
	within(t, 10*time.Second, "both SSH sessions are open", func() bool {
		return out.String() == "ready\n" && reply.String() == "ready\n"
	})
	failures := probe(t, "http://b.test/", "b.test")
	defer func() {
		if n := failures(); n != 0 {
			t.Errorf("%d requests to b.test failed", n)
		}
	}()

	a.Enabled = false
	mustApply(t, a)
	within(t, 10*time.Second, "a.test is disabled", func() bool {
		return get(t, "http://a.test/").status == 503
	})
	for _, unit := range []string{fpmUnit(a) + ".service", fpmUnit(a) + ".socket", cronUnit(a, 1)} {
		if state := property(t, unit, "ActiveState"); state != "inactive" {
			t.Errorf("%s is %s after disabling a.test", unit, state)
		}
	}
	if _, err := io.WriteString(firstIn, "continue\n"); err != nil {
		t.Fatal(err)
	}
	within(t, 10*time.Second, "the session of a.test still works before key removal", func() bool {
		return out.String() == "ready\n/var/www/a.test\n"
	})

	applyKeys(t, a)
	ended := make(chan error, 1)
	go func() { ended <- session.Wait() }()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("the session ended normally instead of being disconnected")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the session of a.test stayed open after removing its key")
	}
	revoked := func() {
		t.Helper()
		if got, code := first.run("pwd"); code == 0 || !strings.Contains(got, "Permission denied (publickey)") {
			t.Errorf("SSH with the removed key: exit %d %q", code, got)
		}
	}
	revoked()
	if _, err := io.WriteString(secondIn, "continue\n"); err != nil {
		t.Fatal(err)
	}
	if err := other.Wait(); err != nil || reply.String() != "ready\n/var/www/b.test\n" {
		t.Errorf("the session of b.test: %v %q", err, reply.String())
	}
	checkHealthy(t, a)
	checkHealthy(t, b)

	a.Enabled = true
	mustApply(t, a)
	within(t, 10*time.Second, "a.test is back", func() bool {
		r, err := request("http://a.test/", nil)
		return err == nil && r.status == 200 && r.body == "a.test"
	})
	revoked()
	if got, code := second.run("pwd"); code != 0 || got != "/var/www/b.test\n" {
		t.Errorf("SSH with the retained key: exit %d %q", code, got)
	}
}
