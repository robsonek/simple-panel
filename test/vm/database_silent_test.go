//go:build vm

package vm

import (
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// silentOnes returns the titles of what a report says about databases that do not answer.
func silentOnes(a statusAsked) string {
	var titles []string
	for _, p := range a.Problems {
		if p.Key == "database-silent" {
			titles = append(titles, p.Title)
		}
	}
	slices.Sort(titles)
	return strings.Join(titles, "|")
}

// For systemd, a process that is stopped in the middle of its work runs. MariaDB is a matter of all sites, and a PostgreSQL of its own alone.
func TestPackageDatabasesThatDoNotAnswer(t *testing.T) {
	b := setUpWith(t, newDeb, newVersion)
	shop, blog := phpSpec(t, "shop.test", setupPHP), phpSpec(t, "blog.test", setupPHP)
	for _, spec := range []api.SiteSpec{shop, blog} {
		b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {spec.Domain.String()}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	}
	needMariaDB(t)
	installPostgres(t)
	createPG(t, shop, "shop", "shop")
	createPG(t, blog, "blog", "blog")
	if _, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: shop.Domain, Name: parse(t, ident.ParseDBName, "old"), User: parse(t, ident.ParseDBName, "old")}); err != nil {
		t.Fatal(err)
	}
	report := func() string { t.Helper(); return silentOnes(asksAsRoot(t)) }
	if says := report(); says != "" {
		t.Errorf("all of them answer: %q", says)
	}
	signal := func(unit string, what syscall.Signal) {
		t.Helper()
		pid, err := strconv.Atoi(property(t, unit, "MainPID"))
		if err != nil || pid < 2 {
			t.Fatalf("%s has the process %d, %v", unit, pid, err)
		}
		if err := syscall.Kill(pid, what); err != nil {
			t.Fatal(err)
		}
	}

	const ofShop = "PostgreSQL of shop.test runs, but does not answer"
	// systemd wakes up a process that was stopped by a signal, so MariaDB is frozen: it reacts to nothing but SIGKILL.
	hung := property(t, mariadbUnit, "MainPID")
	if err := os.WriteFile("/sys/fs/cgroup"+property(t, mariadbUnit, "ControlGroup")+"/cgroup.freeze", []byte("1"), 0); err != nil {
		t.Fatal(err)
	}
	signal(postgresUnit(shop), syscall.SIGSTOP)
	began := time.Now()
	within(t, 3*time.Minute, "both are in the report", func() bool { return report() == "MariaDB runs, but does not answer|"+ofShop })
	if took := time.Since(began); took < time.Minute {
		t.Errorf("after %s, which is less than two looks", took)
	} else {
		t.Logf("both are in the report after %s", took)
	}
	for _, unit := range []string{mariadbUnit, postgresUnit(shop)} {
		if state := property(t, unit, "ActiveState"); state != "active" {
			t.Errorf("%s is %s", unit, state)
		}
	}
	if says := silentOnes(asksAsSite(t, shop)); says != ofShop+"|The databases of shop.test in MariaDB do not answer" {
		t.Errorf("the user of shop.test reads %q", says)
	}
	if says := silentOnes(asksAsSite(t, blog)); says != "" {
		t.Errorf("the user of blog.test reads %q", says)
	}
	wantPage(t, "the dashboard", b.get(t, "/"), "MariaDB runs, but does not answer", ofShop)
	wantPage(t, "the page Server", b.get(t, "/server"), "Running, but does not answer", "PostgreSQL of 1 site, running")
	if log := output(t, "/usr/bin/journalctl", "--unit=mariadb", "--lines=50"); !strings.Contains(log, "mariadbd") {
		t.Errorf("the command of the warning shows nothing of MariaDB: %s", log)
	}

	// What the warning says to do helps, and it is over at once.
	id := strings.TrimPrefix(siteOnPage(t, b, "shop.test"), "/sites/")
	const restart = "/server/services/restart"
	b.jobSucceeds(t, "a restart of PostgreSQL", b.agree(t, restart, b.post(t, restart, url.Values{"service": {"postgresql"}, "site": {id}}), "This restarts "))
	if says := report(); says != "MariaDB runs, but does not answer" {
		t.Errorf("after the restart: %q", says)
	}
	began = time.Now()
	status, log := b.jobEnds(t, "a restart of MariaDB", b.restarts(t, "mariadb"))
	took := time.Since(began)
	if status != "Succeeded" || !slices.Contains(log, "MariaDB has not ended, so it is killed now") || took < time.Minute || took > 2*time.Minute {
		t.Errorf("a restart of MariaDB that hangs: %s after %s, %q", status, took, log)
	}
	if now := property(t, mariadbUnit, "MainPID"); now == hung || property(t, mariadbUnit, "ActiveState") != "active" {
		t.Errorf("MariaDB still has the process %s", now)
	}
	if out := strings.TrimSpace(output(t, "/usr/bin/mariadb", "-N", "-B", "-e", "SHOW DATABASES LIKE 'old'")); out != "old" {
		t.Errorf("MariaDB has lost its database: %q", out)
	}
	if says := report(); says != "" {
		t.Errorf("after both restarts: %q", says)
	}
	t.Logf("a restart of MariaDB that hangs took %s", took)

	// One that answers is asked to end, and nothing more.
	if status, log := b.jobEnds(t, "another restart of MariaDB", b.restarts(t, "mariadb")); status != "Succeeded" || strings.Contains(strings.Join(log, " "), "killed") {
		t.Errorf("a restart of MariaDB that answers: %s, %q", status, log)
	}

	// The next agent does not know yet whether that is a restart, so it says neither that nor that it is over.
	signal(postgresUnit(shop), syscall.SIGSTOP)
	within(t, 3*time.Minute, "it is silent again", func() bool { return report() == ofShop })
	output(t, "/usr/bin/systemctl", "restart", "simple-panel-agent.service")
	var after statusAsked
	within(t, 20*time.Second, "the agent is back", func() bool { after = asksAsRoot(t); return after.Server.Agent == "running" })
	if says := silentOnes(after); says != "" || !after.CanHave("database-silent", "shop.test") {
		t.Errorf("with another agent: %q, %+v", says, after.Skipped)
	}
	signal(postgresUnit(shop), syscall.SIGCONT)
}
