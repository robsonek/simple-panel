//go:build vm

package vm

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// checkFilesAreRenewed puts the files of the version before there were records in place, as they
// are after an upgrade of the package, and starts the agent, as the package does.
func checkFilesAreRenewed(t *testing.T) {
	t.Helper()
	const (
		records = "/var/lib/simple-panel/written"
		jails   = "/etc/fail2ban/jail.d/simple-panel.conf"
		nginx   = "/etc/simple-panel/nginx/nginx.conf"
		kernel  = "/etc/sysctl.d/00-simple-panel.conf"
	)
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shop, blog := phpSpec(t, "renew.test", "8.4"), phpSpec(t, "mine.test", "8.4")
	mustApply(t, shop)
	mustApply(t, blog)
	put(t, shop, "public/index.php", "<?php echo 'php runs';")
	unit := func(spec api.SiteSpec) string { return "/etc/systemd/system/" + fpmUnit(spec) + ".service" }
	want := map[string]string{}
	for _, path := range []string{jails, nginx, unit(shop), unit(blog)} {
		want[path] = read(path)
	}
	started := map[string]string{}
	for _, name := range []string{"nginx.service", "mariadb.service", "fail2ban.service", fpmUnit(shop) + ".service", fpmUnit(blog) + ".service"} {
		started[name] = property(t, name, "ActiveEnterTimestampMonotonic")
	}

	outdate := func(path, pattern, with string) {
		t.Helper()
		old := regexp.MustCompile(pattern).ReplaceAllString(want[path], with)
		if old == want[path] {
			t.Fatalf("%s has nothing like %s", path, pattern)
		}
		write(path, old)
	}
	all := regexp.MustCompile(`(?m)^port = .*$`).FindString(want[jails]) // that of SSH
	outdate(jails, `(?m)^port = .*$`, all)
	write(jails, regexp.MustCompile(`(?m)^# These two leave SSH open\..*\n.*\n`).ReplaceAllString(read(jails), ""))
	outdate(nginx, `(?s)    # Requests with a password\..*?limit_req_status 429;\n\n`, "")
	for _, spec := range []api.SiteSpec{shop, blog} {
		outdate(unit(spec), `# Each connection takes one, (?s:.*?)\nLimitNOFILE=.*\n|# Services of systemd answer everybody here (?s:.*?)\n(?:InaccessiblePaths=.*\n)+|# Most ways to become root (?s:.*?)\nSystemCallFilter=.*\n`, "")
	}
	write(unit(blog), read(unit(blog))+"# mine\n")
	mine := read(unit(blog))
	if err := os.RemoveAll(records); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", "simple-panel-agent.service")

	for deadline := time.Now().Add(2 * time.Minute); read(jails) != want[jails] || read(unit(shop)) != want[unit(shop)] || read(nginx) != want[nginx]; time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("not everything was written again:\n%s", output(t, "/usr/bin/journalctl", "-u", "simple-panel-agent", "-n", "40", "--no-pager"))
		}
	}
	compared := func(changed ...string) {
		t.Helper()
		eventually(t, "the files were compared", func() bool {
			list, err := call[api.FileList](t, api.OpFileList, struct{}{})
			var paths []string
			for _, f := range list.Changed {
				paths = append(paths, f.Path)
			}
			return err == nil && slices.Equal(paths, changed) && len(list.Problems) == 0
		})
	}
	compared()
	if got := read(unit(blog)); got != mine {
		t.Errorf("a file that somebody has changed was written again:\n%s", got)
	}
	state, err := call[api.SiteState](t, api.OpSiteStatus, api.SiteRef{Domain: blog.Domain})
	if err != nil || !slices.ContainsFunc(state.Drift, func(s string) bool { return strings.HasPrefix(s, unit(blog)) }) {
		t.Errorf("the page of the site does not show it: %+v, %v", state, err)
	}
	// Only what needs it was restarted, and it has the new files.
	for name, needed := range map[string]bool{"nginx.service": false, "mariadb.service": false, "fail2ban.service": true, fpmUnit(shop) + ".service": true, fpmUnit(blog) + ".service": false} {
		if restarted := property(t, name, "ActiveEnterTimestampMonotonic") != started[name]; restarted != needed {
			t.Errorf("%s was restarted: %v", name, restarted)
		}
	}
	eventually(t, "fail2ban has its jails", func() bool {
		out := output(t, "/usr/bin/fail2ban-client", "status")
		return strings.Contains(string(out), "simple-panel-gate") && strings.Contains(string(out), "simple-panel-login") && strings.Contains(string(out), "sshd")
	})
	if limit := property(t, fpmUnit(shop)+".service", "LimitNOFILE"); limit != "16384" {
		t.Errorf("PHP runs with the limit %s", limit)
	}
	if a := get(t, "http://renew.test/"); a.body != "php runs" {
		t.Errorf("the site: %d %s", a.status, a.body)
	}

	// What somebody changes from now on stays, and the buttons repair it.
	write(kernel, "# mine\n"+read(kernel))
	output(t, "/usr/bin/systemctl", "restart", "simple-panel-agent.service")
	compared(kernel)
	time.Sleep(3 * time.Second)
	if !strings.HasPrefix(read(kernel), "# mine\n") {
		t.Error("a file of the server that somebody has changed was written again")
	}
	list, err := call[api.FileList](t, api.OpFileList, struct{}{})
	if err != nil || len(list.Changed) != 1 {
		t.Fatalf("%+v, %v", list, err)
	}
	if _, err := call[struct{}](t, api.OpFilesRepair, api.FilesRepair{Files: []api.ChangedFile{{Path: "/etc/passwd"}}}); err == nil {
		t.Error("/etc/passwd can be written")
	}
	seen := read(kernel)
	write(kernel, seen+"# more\n")
	if _, err := call[struct{}](t, api.OpFilesRepair, api.FilesRepair{Files: list.Changed}); err == nil || read(kernel) != seen+"# more\n" {
		t.Errorf("a file that has changed since: %v", err)
	}
	write(kernel, seen)
	if _, err := call[struct{}](t, api.OpFilesRepair, api.FilesRepair{Files: list.Changed}); err != nil || strings.Contains(read(kernel), "# mine") {
		t.Errorf("repair: %v", err)
	}
	if list, err := call[api.FileList](t, api.OpFileList, struct{}{}); err != nil || len(list.Changed)+len(list.Problems) > 0 {
		t.Errorf("after the repair: %+v, %v", list, err)
	}
	mustApply(t, blog)
	if read(unit(blog)) != want[unit(blog)] {
		t.Error("applying the site does not repair its unit")
	}
	mustDelete(t, shop)
	mustDelete(t, blog)
}
