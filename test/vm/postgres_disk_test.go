//go:build vm

package vm

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// What the PostgreSQL of a site takes counts for the site. On a disk without room, one that writes nothing still reads, one that
// has to start does not, and all of them come back by themselves once there is room. A site that ends its own is a trouble of this site.
func TestPostgresOnAFullDisk(t *testing.T) {
	webServer(t)
	stopDailyApt(t)
	needSandbox(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	sites := []api.SiteSpec{a, b}
	aptGet(t, "update")
	for _, spec := range sites {
		mustApply(t, spec)
	}
	installPostgres(t)
	in := map[string]func(string) string{}
	for _, spec := range sites {
		name := "shop" + spec.Domain.String()[:1]
		password, cred := createPG(t, spec, name, name), siteUser(t, spec)
		in[spec.Domain.String()] = func(statement string) string {
			return strings.TrimSpace(asUser(cred, inPG("user="+name+" dbname="+name, password, statement)))
		}
		if out := in[spec.Domain.String()]("CREATE TABLE kept (v text); INSERT INTO kept VALUES ('here'); SELECT v FROM kept"); out != "here" {
			t.Fatal(out)
		}
	}
	// states is what the page Server and the report go by.
	states := func() (all string) {
		t.Helper()
		list, err := call[api.ServiceList](t, api.OpServiceList, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		for _, one := range list.Services {
			if one.Name == api.ServicePostgreSQL {
				all += one.Site.String() + " " + one.State + " "
			}
		}
		return strings.TrimSpace(all)
	}
	still := func(when string, spec api.SiteSpec) {
		t.Helper()
		if out := in[spec.Domain.String()]("SELECT v FROM kept WHERE v = 'here'"); out != "here" {
			t.Errorf("%s, %s says %q", when, spec.Domain, out)
		}
	}

	const big = "INSERT INTO big SELECT string_agg(md5(random()::text), '') FROM generate_series(1, 2000000) i GROUP BY i % 1000"
	in["a.test"]("CREATE TABLE big (v text)")
	in["a.test"](big)
	use := measured(t, a)
	if got, want := use.Parts[api.UsePostgreSQL], du(t, postgresData(a)); got < 90<<20 || got < want*9/10 || got > want*11/10 || use.AtLeast {
		t.Errorf("PostgreSQL of a takes %+v, and du says %d", use, want)
	}

	room, err := strconv.Atoi(strings.Trim(strings.Fields(output(t, "/usr/bin/df", "-BM", "--output=avail", "/var/lib"))[1], "M"))
	if err != nil {
		t.Fatal(err)
	}
	writer := exec.Command("/bin/bash", "-s")
	// A test that fails leaves a server at which somebody can look.
	makeRoom := sync.OnceFunc(func() {
		if writer.Process != nil {
			_ = syscall.Kill(-writer.Process.Pid, syscall.SIGKILL)
			_ = writer.Wait()
		}
		asSite(t, a, "rm -f /var/www/a.test/fill*")
		_ = os.Remove("/var/ballast")
	})
	t.Cleanup(makeRoom)
	output(t, "/usr/bin/fallocate", "-l", fmt.Sprintf("%dM", room-200), "/var/ballast")
	out := ""
	for range 10 {
		if out = in["a.test"](big); out != "" {
			break
		}
	}
	// It says that there is no room, or ends if that is so for the log of its changes, and then starts again.
	if t.Logf("a has filled the disk: %q, %s", out, states()); out == "" {
		t.Error("the disk is not full")
	}
	still("on a full disk", b)

	// Somebody writes on, so that not a block is left.
	cred := siteUser(t, a)
	writer.Stdin = strings.NewReader("cd /var/www/a.test; n=0; while :; do n=$((n+1)); dd if=/dev/zero of=fill$n bs=4k status=none 2>/dev/null; sleep 0.05; done")
	writer.SysProcAttr = &syscall.SysProcAttr{Credential: &cred, Setpgid: true}
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	still("without a block left", b)
	for range 5 { // until the log of the changes has no room either
		t.Logf("a writes: %q, %s", in["a.test"]("DO $$ BEGIN FOR i IN 1..200000 LOOP INSERT INTO kept VALUES (md5(i::text)); COMMIT; END LOOP; END $$"), states())
	}
	for _, spec := range sites {
		output(t, "/usr/bin/systemctl", "kill", "--kill-whom=all", "--signal=KILL", postgresUnit(spec))
	}
	within(t, time.Minute, "the panel says that they do not run", func() bool { return states() == "a.test failed b.test failed" })
	if _, err := call[struct{}](t, api.OpServiceRestart, api.ServiceRef{Name: api.ServicePostgreSQL, Site: &b.Domain}); err == nil || !strings.Contains(err.Error(), "No space left on device") {
		t.Errorf("a start on a full disk: %v", err)
	}
	makeRoom()
	within(t, 90*time.Second, "both come back by themselves", func() bool { return states() == "a.test running b.test running" })
	still("with room again", a)
	still("with room again", b)
	if out := in["a.test"]("INSERT INTO kept VALUES ('again'); SELECT count(*) FROM kept WHERE v = 'again'"); out != "1" {
		t.Errorf("with room again, a says %q", out)
	}

	said := map[string]int{}
	for range 40 {
		asSite(t, a, "pkill -KILL -u "+a.User.String()+" postgres; true")
		time.Sleep(500 * time.Millisecond)
		now := strings.Fields(states())
		said["a "+now[1]]++
		said["b "+now[3]]++
	}
	if t.Logf("a ends its own again and again: %v", said); said["b running"] != 40 || said["a failed"] < 30 {
		t.Errorf("a ends its own again and again: %v", said)
	}
}
