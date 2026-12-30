//go:build vm

package vm

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// checkFilesAreRenewed puts the files of another version in place, as they are after an upgrade of the package, and starts the
// agent, as the package does.
func checkFilesAreRenewed(t *testing.T) {
	t.Helper()
	const (
		nginx  = "/etc/simple-panel/nginx/nginx.conf"
		kernel = "/etc/sysctl.d/00-simple-panel.conf"
	)
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	shop, blog := phpSpec(t, "renew.test", setupPHP), phpSpec(t, "mine.test", setupPHP)
	mustApply(t, shop)
	mustApply(t, blog)
	calm := phpSpec(t, "calm.test", setupPHP) // only its limit of the swap is new
	mustApply(t, calm)
	calmSlice := "sp-site-" + calm.User.String() + ".slice"
	calmFile, calmSSH := "/etc/systemd/system/"+calmSlice, fmt.Sprintf("/etc/systemd/system/user-%d.slice.d/simple-panel.conf", siteUser(t, calm).Uid)
	calmLimit := "/sys/fs/cgroup" + property(t, calmSlice, "ControlGroup") + "/memory.swap.max"
	put(t, shop, "public/index.php", "<?php echo 'php runs';")
	unit := func(spec api.SiteSpec) string { return "/etc/systemd/system/" + fpmUnit(spec) + ".service" }
	want := map[string]string{}
	for _, path := range []string{nginx, kernel, unit(shop), unit(blog), calmFile, calmSSH} {
		want[path] = read(path)
	}
	started := map[string]string{}
	for _, name := range []string{"nginx.service", "mariadb.service", "fail2ban.service", fpmUnit(shop) + ".service", fpmUnit(blog) + ".service", fpmUnit(calm) + ".service"} {
		started[name] = property(t, name, "ActiveEnterTimestampMonotonic")
	}

	outdate := func(path, pattern, with string) {
		t.Helper()
		old := regexp.MustCompile(pattern).ReplaceAllString(want[path], with)
		if old == want[path] {
			t.Fatalf("%s has nothing like %s", path, pattern)
		}
		write(t, path, old)
	}
	outdate(nginx, `(?s)    # Requests with a password\..*?limit_req_status 429;\n\n`, "")
	for _, spec := range []api.SiteSpec{shop, blog} {
		outdate(unit(spec), `(?m)^LimitNOFILE=.*\n`, "")
	}
	for _, path := range []string{calmFile, calmSSH} {
		outdate(path, `(?s)# A site gets no more of the swap .*?\nMemorySwapMax=.*?\n`, "")
	}
	write(t, calmLimit, "max\n")
	write(t, unit(blog), read(unit(blog))+"# mine\n")
	// Settings of the owner, for nginx as a whole. The panel leaves them alone.
	const own, ownContent = "/etc/nginx/simple-panel.d/all/own.conf", "server {\n    listen 80;\n    server_name own.test;\n    return 200 \"mine\";\n}\n"
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, own, ownContent)
	output(t, "/usr/bin/simple-panel", "nginx", "reload")
	eventually(t, "nginx has the settings of the owner", func() bool { a, err := request("http://own.test/", nil); return err == nil && a.body == "mine" })
	write(t, kernel, "# mine\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", "simple-panel-agent.service")

	want[own] = ownContent
	within(t, 2*time.Minute, "everything is written again, also what somebody has changed", func() bool {
		list, err := call[api.FileList](t, api.OpFileList, struct{}{})
		for path, content := range want {
			if read(path) != content {
				return false
			}
		}
		return err == nil && !list.Looking && len(list.Problems)+len(list.Notes) == 0
	})
	state, err := call[api.SiteState](t, api.OpSiteStatus, api.SiteRef{Domain: blog.Domain})
	if err != nil || len(state.Drift) > 0 {
		t.Errorf("the page of the site: %+v, %v", state, err)
	}
	if a := get(t, "http://own.test/"); a.body != "mine" {
		t.Errorf("the settings of the owner do not count any more: %d %s", a.status, a.body)
	}
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/simple-panel", "nginx", "reload")
	// Only what needs it was restarted, and it has the new files.
	for name, needed := range map[string]bool{"nginx.service": false, "mariadb.service": false, "fail2ban.service": false, fpmUnit(shop) + ".service": true, fpmUnit(blog) + ".service": true, fpmUnit(calm) + ".service": false} {
		restarted := func() bool { return property(t, name, "ActiveEnterTimestampMonotonic") != started[name] }
		if needed { // the file is there a moment before the restart
			eventually(t, name+" was restarted", restarted)
		} else if restarted() {
			t.Errorf("%s was restarted", name)
		}
	}
	eventually(t, "the swap of a site is limited", func() bool { return read(calmLimit) == "536870912\n" })
	if limit := property(t, fpmUnit(shop)+".service", "LimitNOFILE"); limit != "16384" {
		t.Errorf("PHP runs with the limit %s", limit)
	}
	if a := get(t, "http://renew.test/"); a.body != "php runs" {
		t.Errorf("the site: %d %s", a.status, a.body)
	}

	checkAMistakeInNginx(t, shop)
	mustDelete(t, shop)
	mustDelete(t, blog)
	mustDelete(t, calm)
}

// Root has a mistake in a file of his own. nginx goes on with what it has read, but it could not start
// again. So nothing may restart it: not an upgrade of the panel that changes its unit, not one of
// nginx itself, see TestUpgradeWithAMistakeInNginx, and not the button.
func checkAMistakeInNginx(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	target, mistake, correct := nginxMistake(t, spec)
	main, runs, same := nginxProcess(t)
	pid := main()
	mistake()
	failures := probe(t, target, "up")
	// The first page and the page Server say so before anything happens.
	eventually(t, "the panel knows of the mistake", func() bool {
		check, err := call[api.NginxCheck](t, api.OpNginxCheck, struct{}{})
		return err == nil && strings.Contains(check.Problem, "own.conf:1")
	})

	const dropIn = "/etc/systemd/system/nginx.service.d/simple-panel.conf"
	right, err := os.ReadFile(dropIn)
	if err != nil {
		t.Fatal(err)
	}
	// As the previous version has written it.
	write(t, dropIn, string(right)+"# of an earlier version\n")
	installDeb(t, newDeb)
	within(t, time.Minute, "the agent has tried to write the unit of nginx", func() bool {
		list, err := call[api.FileList](t, api.OpFileList, struct{}{})
		return err == nil && slices.ContainsFunc(list.Problems, func(p string) bool { return strings.Contains(p, "own.conf:1") })
	})
	same(pid, "an upgrade of the panel")
	if _, err := call[struct{}](t, api.OpServiceRestart, api.ServiceRef{Name: api.ServiceNginx}); err == nil || !strings.Contains(err.Error(), "goes on as before") {
		t.Errorf("the button: %v", err)
	}
	same(pid, "the button")
	if n := failures(); n > 0 {
		t.Errorf("%d requests failed during an upgrade of the panel", n)
	}
	correct()
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, time.Minute, "the unit of nginx is right", func() bool { now, err := os.ReadFile(dropIn); return err == nil && string(now) == string(right) })
	eventually(t, "nginx has started again with its unit", func() bool { return main() != pid && runs() })
	checkHealthy(t, spec)
}

// The same with a new nginx. What it has fixed is not in force then, which the panel shows until nginx
// could be restarted. This waits for the pass of the agent every 15 minutes.
func TestUpgradeWithAMistakeInNginx(t *testing.T) {
	spec := installedSite(t)
	target, mistake, correct := nginxMistake(t, spec)
	main, runs, same := nginxProcess(t)
	pid := main()
	mistake()
	eventually(t, "the site answers", func() bool { a, err := request(target, nil); return err == nil && a.body == "up" })
	failures := probe(t, target, "up")
	old := func() string {
		t.Helper()
		list, err := call[api.ServiceList](t, api.OpServiceList, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list.Services {
			if s.Name == api.ServiceNginx && !s.OldSince.IsZero() {
				return s.OldReason
			}
		}
		return ""
	}
	t.Log(aptGet(t, "install", "--reinstall", "nginx"))
	within(t, 2*time.Minute, "the panel knows that nginx is not the new one", func() bool { return strings.Contains(old(), "own.conf:1") })
	same(pid, "a new nginx")
	if n := failures(); n > 0 {
		t.Errorf("%d requests failed during an upgrade of nginx", n)
	}
	// Root corrects his file, and nobody does anything else.
	correct()
	within(t, 17*time.Minute, "nginx runs the new program by itself", func() bool { return main() != pid && runs() })
	if reason := old(); reason != "" {
		t.Errorf("it still counts as the old one: %s", reason)
	}
	if program, err := os.Readlink("/proc/" + main() + "/exe"); err != nil || program != "/usr/sbin/nginx" {
		t.Errorf("nginx runs %s, %v", program, err)
	}
	eventually(t, "the site answers", func() bool { a, err := request(target, nil); return err == nil && a.body == "up" })
	checkHealthy(t, spec)
}

// nginxMistake returns the address of a file of a site, and what puts a mistake into the directives of
// root for that site and takes it away.
func nginxMistake(t *testing.T, spec api.SiteSpec) (target string, mistake, correct func()) {
	t.Helper()
	put(t, spec, "public/up.txt", "up")
	target = "http://" + spec.Domain.String() + "/up.txt"
	eventually(t, "the file is there", func() bool { a, err := request(target, nil); return err == nil && a.body == "up" })
	dir := "/etc/nginx/simple-panel.d/" + spec.Domain.String()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return target, func() {
			t.Helper()
			if err := os.WriteFile(dir+"/own.conf", []byte("nonsense on;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, func() {
			t.Helper()
			if err := os.Remove(dir + "/own.conf"); err != nil {
				t.Fatal(err)
			}
		}
}

func nginxProcess(t *testing.T) (main func() string, runs func() bool, same func(pid, what string)) {
	main = func() string { return property(t, "nginx.service", "MainPID") }
	runs = func() bool { return property(t, "nginx.service", "ActiveState") == "active" }
	return main, runs, func(pid, what string) {
		t.Helper()
		if now := main(); now != pid || !runs() {
			t.Errorf("%s: the process of nginx was %s and is %s", what, pid, now)
		}
	}
}
