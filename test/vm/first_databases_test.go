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
)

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
