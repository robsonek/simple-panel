//go:build vm

package vm

import (
	"html"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// checkDatabaseOfAnApplication has an application with a user of its own run behind a proxy site. It signs in to PostgreSQL with what the page
// says, and the other site does not get there.
func checkDatabaseOfAnApplication(t *testing.T, b *browser, other api.SiteSpec) {
	t.Helper()
	made := b.confirm(t, "/sites", b.post(t, "/sites", url.Values{"domain": {"app.test"}, "kind": {"proxy"}, "proxy": {"http://127.0.0.1:3900"}}), "are passed on to http://127.0.0.1:3900.")
	if made.status != http.StatusSeeOther {
		t.Fatalf("a proxy site: %d %s", made.status, made.body)
	}
	tab := siteOnPage(t, b, "app.test") + "/databases"
	within(t, time.Minute, "the site is created", func() bool {
		return strings.Contains(b.get(t, strings.TrimSuffix(tab, "/databases")).body, ">Active</span>")
	})
	page := b.post(t, tab, url.Values{"version": {versionOn(t, b.get(t, tab))}, "kind": {"postgresql"}, "new_name": {"app"}, "new_user": {"app"}})
	said := map[string]string{"password": passwordOn(t, page)}
	for _, id := range []string{"host", "port", "name", "user"} {
		m := regexp.MustCompile(`id="made-` + id + `">([^<]+)</code>`).FindStringSubmatch(page.body)
		if m == nil {
			t.Fatalf("the page does not say the %s: %s", id, page.body)
		}
		said[id] = m[1]
	}
	if !strings.Contains(page.body, "After a restore on another server, PostgreSQL of this site has another port") {
		t.Error("the page does not say that the port is another one on another server")
	}
	output(t, "/usr/sbin/useradd", "--system", "--shell", "/usr/sbin/nologin", "theapp")
	to := "host=" + said["host"] + " port=" + said["port"] + " dbname=" + said["name"] + " user=" + said["user"] + " connect_timeout=5"
	if out := output(t, "/usr/bin/systemd-run", "--quiet", "--wait", "--pipe", "--uid=theapp", "--setenv=PGPASSWORD="+said["password"], psql, "-X", "-qAt", "-c", "SELECT current_database()", to); strings.TrimSpace(out) != "app" {
		t.Errorf("the application at %s port %s: %q", said["host"], said["port"], out)
	}
	cmd := exec.Command(psql, "-X", "-qAt", "-c", "SELECT 1", to)
	cmd.Env = []string{"PGPASSWORD=" + said["password"]}
	cred := siteUser(t, other)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "Connection refused") {
		t.Errorf("another site at that port: %q, %v", out, err)
	}
	app := api.SiteSpec{Domain: parse(t, ident.ParseDomain, "app.test")}
	if err := dropPG(t, app, "app"); err != nil {
		t.Error(err)
	}
}

// A fresh server has no database server. The first database of each kind brings it, in the browser from the form to the password.
func TestPackageFirstDatabases(t *testing.T) {
	b := setUpWith(t, newDeb, newVersion)
	site := b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}})
	if site.status != http.StatusSeeOther {
		t.Fatalf("a site: %d %s", site.status, site.body)
	}
	const tab = "/sites/1/databases"
	within(t, time.Minute, "the site is created", func() bool { return strings.Contains(b.get(t, "/sites/1").body, ">Active</span>") })

	spec := phpSpec(t, "shop.test", setupPHP)
	disk := func() int {
		t.Helper()
		n, err := strconv.Atoi(strings.TrimSuffix(strings.Fields(output(t, "/usr/bin/df", "--output=used", "-BM", "/var/lib"))[1], "M"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, kind := range []struct {
		name, value, unit string
		says              func(name, password string) *exec.Cmd
	}{
		{"MariaDB", "mariadb", mariadbUnit, func(name, password string) *exec.Cmd {
			return exec.Command("/usr/bin/mariadb", "--no-defaults", "--protocol=tcp", "-h", "127.0.0.1", "--skip-ssl", "-u", name, "-p"+password, "-N", "-B", "-e", "SELECT DATABASE()", name)
		}},
		{"PostgreSQL", "postgresql", postgresUnit(spec), func(name, password string) *exec.Cmd {
			cmd := exec.Command(psql, "-X", "-qAt", "-h", "127.0.0.1", "-U", name, "-d", name, "-c", "SELECT current_database()")
			cmd.Env = []string{"PGPASSWORD=" + password}
			cred := siteUser(t, spec) // only the site is led to its own there
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
			return cmd
		}},
	} {
		page := b.get(t, tab)
		if !strings.Contains(page.body, "Not installed yet: the next page asks about it") {
			t.Errorf("the form does not say that %s is not there", kind.name)
		}
		before, began := disk(), time.Now()
		form := url.Values{"version": {versionOn(t, page)}, "kind": {kind.value}, "new_name": {"for_" + kind.value}, "new_user": {"for_" + kind.value}}
		job := started(t, kind.name, b.agree(t, tab, b.post(t, tab, form), "There is no "+kind.name+" on this server yet."))
		if status, log := b.jobEnds(t, kind.name, job); status != "Succeeded" {
			t.Fatalf("%s: %s %q", kind.name, status, log)
		}
		installed := time.Since(began)
		back := regexp.MustCompile(`href="(` + tab + `\?[^"#]+)#add"`).FindStringSubmatch(b.get(t, job).body)
		if back == nil {
			t.Fatalf("%s: the job does not lead back to the form", kind.name)
		}
		address, err := url.Parse(html.UnescapeString(back[1]))
		if err != nil {
			t.Fatal(err)
		}
		page = b.get(t, address.String())
		if !strings.Contains(page.body, `name="kind" value="`+kind.value+`" checked`) || !strings.Contains(page.body, `value="for_`+kind.value+`"`) {
			t.Errorf("%s: the form is not filled in: %s", kind.name, page.body)
		}
		form.Set("version", versionOn(t, page))
		password := passwordOn(t, b.post(t, tab, form))
		if out, err := kind.says("for_"+kind.value, password).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "for_"+kind.value {
			t.Errorf("%s: the new user gets %q, %v", kind.name, out, err)
		}
		t.Logf("%s: installed in %s, %d MB on the disk with the first database, %s bytes of memory", kind.name, installed, disk()-before, property(t, kind.unit, "MemoryCurrent"))
	}
	page := b.get(t, tab)
	if strings.Contains(page.body, "does not answer") || strings.Contains(page.body, "Not installed") {
		t.Errorf("with both: %s", page.body)
	}
	if page := b.get(t, "/server"); !strings.Contains(page.body, "PostgreSQL of 1 site, running") {
		t.Errorf("the page Server: %s", page.body)
	}
	if out, _ := simplePanel("status"); !strings.Contains(out, "mariadb running") || strings.Contains(out, "PostgreSQL of") {
		t.Errorf("the report:\n%s", out)
	}
	checkDatabaseOfAnApplication(t, b, spec)

	// With its last database there the site loses its PostgreSQL, and then the rules for it.
	rules := func() bool { return strings.Contains(read(t, "/etc/simple-panel/network.nft"), "map @postgresql") }
	if !rules() {
		t.Error("no rule leads the site to its PostgreSQL")
	}
	if err := dropPG(t, spec, "for_postgresql"); err != nil {
		t.Error(err)
	}
	within(t, time.Minute, "the rules for it are gone", func() bool { return !rules() })
}
