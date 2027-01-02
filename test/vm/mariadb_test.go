//go:build vm

package vm

import (
	"net"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
)

// needMariaDB has MariaDB installed if it is not there, as the first database does.
func needMariaDB(t *testing.T) {
	t.Helper()
	if exists(agent.MariaDBConf)() {
		return
	}
	if _, err := call[struct{}](t, api.OpDBInstall, api.DBInstall{}); err != nil {
		t.Fatal(err)
	}
}

// wantMariaDB looks whether MariaDB runs as the panel wants it, since its last start.
func wantMariaDB(t *testing.T) {
	t.Helper()
	conf := regexp.MustCompile(`innodb_buffer_pool_size = (\d+)M`).FindStringSubmatch(string(readOptional(agent.MariaDBConf)))
	if got := strings.Fields(sql(t, "SELECT @@max_connections, @@innodb_buffer_pool_size DIV 1048576, @@bind_address")); conf == nil || len(got) != 3 || got[0] != "400" || got[1] != conf[1] || got[2] != "127.0.0.1" {
		t.Errorf("MariaDB has %q, and its file says %q", got, conf)
	}
	if adjust := strings.TrimSpace(string(readOptional("/proc/" + property(t, mariadbUnit, "MainPID") + "/oom_score_adj"))); adjust != "-500" {
		t.Errorf("when the memory is full, MariaDB has %s", adjust)
	}
	if state := property(t, mariadbUnit, "ActiveState") + " " + property(t, mariadbUnit, "UnitFileState"); state != "active enabled" {
		t.Errorf("MariaDB is %s", state)
	}
	if !candidateFrom(t, "mariadb-server", apt.MariaDB) {
		t.Error("its updates are not from its own repository")
	}
}

// MariaDB comes to a server whose agent and sites have run without it, and a later setup looks after it. The name has "Setup" in it, so that
// run.sh gives it the package.
func TestMariaDBAfterTheSetup(t *testing.T) {
	needCleanBase(t)
	freshInstall(t)
	_, public := newKey(t, "admin")
	again := func(when string, want ...string) string {
		t.Helper()
		out, err := simplePanel(append([]string{"setup", "--non-interactive"}, want...)...)
		if err != nil || !strings.Contains(out, "\nThe server is ready.\n") {
			t.Fatalf("%s: %v\n%s", when, err, out)
		}
		return out
	}
	again("the first one", "--admin-key", public)
	idleDailyApt(t)
	waitForClock(t)
	report := func() string { t.Helper(); out, _ := simplePanel("status"); return out }
	if text := again("nobody has wanted it") + report(); strings.Contains(strings.ToLower(text), "mariadb") {
		t.Errorf("nobody has wanted MariaDB:\n%s", text)
	}
	checkInstalledServices(t)

	spec := phpSpec(t, "shop.test", setupPHP)
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php
$c = @include dirname(__DIR__) . '/config.php';
mysqli_report(MYSQLI_REPORT_OFF);
foreach (['localhost', '127.0.0.1'] as $host) { $db = @new mysqli($host, 'shop', $c ?: '', 'shop'); echo $db->connect_errno, ' '; }`)
	page := func() string { t.Helper(); return strings.TrimSpace(get(t, "http://shop.test/").body) }
	if got := page(); got != "2002 2002" {
		t.Errorf("without MariaDB, PHP says %q", got)
	}
	// Nor is the port open for whatever the owner runs there.
	other, err := net.Listen("tcp", "127.0.0.1:3306")
	if err != nil {
		t.Fatal(err)
	}
	if got := page(); got != "2002 2002" {
		t.Errorf("with another program at the port, PHP says %q", got)
	}
	other.Close()
	php := property(t, fpmUnit(spec)+".service", "MainPID")
	name := parse(t, ident.ParseDBName, "shop")
	create := api.DBCreate{Site: spec.Domain, Name: name, User: name}
	if _, err := call[api.DBSecret](t, api.OpDBCreate, create); err == nil || !strings.Contains(err.Error(), "MariaDB is not installed on this server") {
		t.Errorf("a database without a server: %v", err)
	}

	// Without the repository nothing stays.
	hosts := output(t, "/usr/bin/cat", "/etc/hosts")
	before := output(t, "/usr/bin/dpkg-query", "-W")
	write(t, "/etc/hosts", hosts+"\n127.0.0.1 dlm.mariadb.com mariadb.org\n")
	if _, err := call[struct{}](t, api.OpDBInstall, api.DBInstall{}); err == nil || !strings.Contains(err.Error(), "Nothing was changed") {
		t.Errorf("without the repository: %v", err)
	}
	write(t, "/etc/hosts", hosts)
	time.Sleep(6 * time.Second) // Go remembers the file for five
	if exists(agent.MariaDBConf)() || exists(apt.MariaDB.Files()[0])() || output(t, "/usr/bin/dpkg-query", "-W") != before || strings.Contains(strings.ToLower(report()), "mariadb") {
		t.Error("something is left of the installation that has failed")
	}

	needMariaDB(t)
	wantMariaDB(t)
	// From its very first start on: nobody has restarted it, and it has never listened elsewhere.
	if log := output(t, "/usr/bin/journalctl", "--no-pager", "--output=cat", "--unit="+mariadbUnit); strings.Count(log, "Started mariadb.service") != 1 || strings.Count(log, "socket: '/run/mysqld/mysqld.sock'") > 1 {
		t.Errorf("MariaDB was started more than once:\n%s", log)
	}
	secret, err := call[api.DBSecret](t, api.OpDBCreate, create)
	if err != nil {
		t.Fatal(err)
	}
	put(t, spec, "config.php", "<?php return '"+secret.Password+"';")
	if got := page(); got != "0 0" || property(t, fpmUnit(spec)+".service", "MainPID") != php {
		t.Errorf("PHP that has run since before says %q", got)
	}
	sql(t, "CREATE TABLE shop.kept (a INT)")
	// Scripts of sites and many applications use the old names.
	for _, name := range []string{"mysql", "mysqldump", "mysqladmin", "mysqlcheck", "mysqlimport"} {
		if out := asSite(t, spec, name+" --version"); !strings.Contains(out, "MariaDB") {
			t.Errorf("%s: %q", name, out)
		}
	}
	if text := report(); !strings.Contains(text, "mariadb running") {
		t.Errorf("the report:\n%s", text)
	}

	// The access from other addresses, which takes a restart, and its certificate.
	outsideNetwork(t)
	of := api.DBReset{Site: spec.Domain, Name: name, ID: idOf(t, spec, "shop")}
	remote, err := call[api.DBSecret](t, api.OpDBRemotePassword, of)
	if err != nil {
		t.Fatal(err)
	}
	open := api.DBRemote{Site: spec.Domain, Name: name, ID: of.ID, From: []netip.Prefix{parse(t, ident.ParseNetwork, clientIP(9))}, Restart: true}
	if _, err := call[struct{}](t, api.OpDBRemote, open); err != nil {
		t.Fatal(err)
	}
	if got := fromAddress(t, clientIP(9), "shop-remote", remote.Password, "SHOW TABLES FROM shop"); got != "kept" {
		t.Errorf("from the address: %q", got)
	}
	if list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: spec.Domain}); err != nil || !strings.Contains(list.Certificate, "BEGIN CERTIFICATE") {
		t.Errorf("its certificate: %+v, %v", list, err)
	}
	pid := property(t, mariadbUnit, "MainPID")
	if out := again("nothing is broken, and a database is open"); property(t, mariadbUnit, "MainPID") != pid {
		t.Errorf("a setup has restarted it:\n%s", out)
	}
	open.Off, open.From = true, nil
	if _, err := call[struct{}](t, api.OpDBRemote, open); err != nil {
		t.Fatal(err)
	}

	ctl := func(args ...string) { t.Helper(); output(t, "/usr/bin/systemctl", args...) }
	for _, one := range []struct {
		when   string
		breaks func()
	}{
		{"it listens as before", func() {}}, // and only its next start ends that
		{"stopped and turned off", func() { ctl("disable", "--now", mariadbUnit) }},
		{"masked", func() { ctl("stop", mariadbUnit); ctl("mask", mariadbUnit) }},
		{"another file", func() {
			write(t, agent.MariaDBConf, "[mariadbd]\nbind-address = *\n")
			ctl("restart", mariadbUnit)
			time.Sleep(1100 * time.Millisecond) // the time of its start is in seconds
		}},
		{"its package is removed", func() { aptGet(t, "remove", "mariadb-server") }},
	} {
		one.breaks()
		again(one.when)
		wantMariaDB(t)
		if got := sql(t, "SHOW TABLES FROM shop"); got != "kept" {
			t.Errorf("%s: the data: %q", one.when, got)
		}
	}

	// The disk with the data is not mounted.
	const data, away = "/var/lib/mysql", "/var/lib/mysql-away"
	ctl("stop", mariadbUnit)
	if err := os.Rename(data, away); err != nil {
		t.Fatal(err)
	}
	if out, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(out, "The databases are missing in "+data) || exists(data)() {
		t.Errorf("without its data: %v\n%s", err, out)
	}
	if text := report(); !strings.Contains(text, "MariaDB does not run") {
		t.Errorf("the report without its data:\n%s", text)
	}
	if err := os.Rename(away, data); err != nil {
		t.Fatal(err)
	}
	again("the data are back")
	if got := sql(t, "SHOW TABLES FROM shop"); got != "kept" {
		t.Errorf("the data are back: %q", got)
	}
	// They are gone for good, and the owner does what it says.
	ctl("stop", mariadbUnit)
	output(t, "/usr/bin/rm", "-r", data)
	output(t, "/usr/bin/env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "--reinstall", "mariadb-server")
	again("an empty one")
	wantMariaDB(t)
	if got := sql(t, "SHOW DATABASES LIKE 'shop'"); got != "" {
		t.Errorf("there is %q", got)
	}
	if list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: spec.Domain}); err != nil || len(list.Databases) != 1 || !list.Databases[0].Missing {
		t.Errorf("the list: %+v, %v", list, err)
	}
}
