//go:build vm

package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// Two versions of the package, which run.sh builds for tests that install it, see
// needs_packages there.
const (
	oldDeb, oldVersion = "/tmp/simple-panel_old.deb", "999.0.0~test1"
	newDeb, newVersion = "/tmp/simple-panel_new.deb", "999.0.0~test2"
)

const (
	webSocket  = "/run/simple-panel-web/web.sock"
	panelDir   = "/var/lib/simple-panel/panel"
	agentUnit  = "simple-panel-agent.service"
	serveUnit  = "simple-panel.service"
	agentSock  = "simple-panel-agent.socket"
	serveSock  = "simple-panel.socket"
	rebootFile = "/var/lib/sp-test-reboot" // makes run.sh reboot and run again
)

var panelUnits = []string{agentSock, serveSock, agentUnit, serveUnit}

// aptGet runs apt-get without questions and returns what it printed.
func aptGet(t *testing.T, args ...string) string {
	t.Helper()
	defer holdDailyApt(t)()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/apt-get", append([]string{"-y", "-o", "DPkg::Lock::Timeout=60", "-o", "Acquire::Retries=5"}, args...)...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("apt-get %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// installDeb installs a package file as the panel's repository would: over an
// older or a newer version, whichever is there.
func installDeb(t *testing.T, deb string) string {
	t.Helper()
	return aptGet(t, "install", "--allow-downgrades", deb)
}

// freshInstall removes the program that run.sh put there and installs the
// package.
func freshInstall(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(oldDeb); err != nil {
		t.Fatalf("no package to test: %v", err)
	}
	exec.Command("cloud-init", "status", "--wait").Run()
	if err := os.Remove("/usr/bin/simple-panel"); err != nil {
		t.Fatal(err)
	}
	installDeb(t, oldDeb)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	startedByAdmin(t)
}

func waitActive(t *testing.T, unit string) {
	t.Helper()
	active := false
	eventually(t, unit+" is active", func() bool {
		active = property(t, unit, "ActiveState") == "active"
		return active
	})
	if !active {
		out, _ := exec.Command("/usr/bin/journalctl", "--no-pager", "--lines=30", "--unit="+unit).CombinedOutput()
		t.Fatalf("%s:\n%s", unit, out)
	}
}

// installedSite installs the package, prepares nginx as "simple-panel setup"
// will, and has the packaged agent create a PHP site.
func installedSite(t *testing.T) api.SiteSpec {
	t.Helper()
	needWebBase(t)
	stopDailyApt(t)
	freshInstall(t)
	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err != nil {
		t.Fatal(err)
	}
	recordSites(t)
	spec := phpSpec(t, "package.test", "8.4")
	// No stock PHP-FPM runs on a server that was set up. Those of the prebaked
	// VM would be masked, and so stopped, by the hook after the next apt run.
	output(t, "/usr/bin/systemctl", "mask", "--now", "php8.3-fpm.service", "php8.4-fpm.service", "php8.5-fpm.service")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo "site ", PHP_VERSION;`)
	checkSite(t, spec)
	return spec
}

// recordSites does what the setup does before there can be a site.
func recordSites(t *testing.T) {
	t.Helper()
	if err := agent.New(sysrun.Exec{}).SetUpAccounts(true); err != nil {
		t.Fatal(err)
	}
}

func checkSite(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	eventually(t, spec.Domain.String()+" answers", func() bool {
		a, err := request("http://"+spec.Domain.String()+"/", nil)
		return err == nil && a.status == 200 && strings.HasPrefix(a.body, "site 8.4.")
	})
}

// panel sends a request to the web socket, as nginx will.
func panel(t *testing.T, method, path string, form url.Values) (int, string) {
	t.Helper()
	status, body, err := tryPanel(method, path, form)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, body
}

func tryPanel(method, path string, form url.Values) (int, string, error) {
	client := &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "unix", webSocket)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(method, "http://panel.example"+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Real-IP", "203.0.113.9")
	res, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return res.StatusCode, string(body), err
}

// setupLink makes the panel user write to the database of the panel: a link for
// a new account, which the panel serves while the database has it.
func setupLink(t *testing.T) string {
	t.Helper()
	cred := credential(t, api.PanelUser)
	cmd := exec.Command("/proc/self/exe")
	cmd.Env = []string{devLinkEnv + "=1"}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func checkPanel(t *testing.T, link string) {
	t.Helper()
	if status, body := panel(t, "GET", "/login", nil); status != 200 || !strings.Contains(body, "Sign in") {
		t.Errorf("login page: %d", status)
	}
	if status, _ := panel(t, "GET", link, nil); status != 200 {
		t.Errorf("setup link from the database: %d", status)
	}
	if list, err := call[api.PHPList](t, api.OpPHPList, struct{}{}); err != nil || len(list.Versions) != 3 {
		t.Errorf("php.list through the agent: %v, %v", list.Versions, err)
	}
}

// processStatus returns the fields of /proc/PID/status.
func processStatus(t *testing.T, pid string) map[string][]string {
	t.Helper()
	data, err := os.ReadFile("/proc/" + pid + "/status")
	if err != nil {
		t.Fatal(err)
	}
	status := map[string][]string{}
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(line, ":")
		status[key] = strings.Fields(value)
	}
	return status
}

func gidOf(t *testing.T, group string) int {
	t.Helper()
	g, err := user.LookupGroup(group)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		t.Fatal(err)
	}
	return gid
}

func TestPackageInstall(t *testing.T) {
	spec := installedSite(t)
	cred := credential(t, api.PanelUser)
	www := uint32(gidOf(t, "www-data"))

	for _, f := range []struct {
		path     string
		uid, gid uint32
		mode     fs.FileMode
	}{
		{"/usr/bin/simple-panel", 0, 0, 0o755},
		{"/usr/lib/systemd/system/" + serveUnit, 0, 0, 0o644},
		{"/usr/lib/systemd/system/" + agentUnit, 0, 0, 0o644},
		{"/usr/lib/systemd/system/" + serveSock, 0, 0, 0o644},
		{"/usr/lib/systemd/system/" + agentSock, 0, 0, 0o644},
		{"/usr/lib/systemd/system/" + guardUnit, 0, 0, 0o644},
		{"/usr/lib/sysusers.d/simple-panel.conf", 0, 0, 0o644},
		{"/usr/lib/tmpfiles.d/simple-panel.conf", 0, 0, 0o644},
		{"/usr/share/doc/simple-panel/copyright", 0, 0, 0o644},
		{"/usr/share/doc/simple-panel/third-party-licenses", 0, 0, 0o644},
		{"/var/lib/simple-panel", 0, 0, fs.ModeDir | 0o711},
		{panelDir, cred.Uid, cred.Gid, fs.ModeDir | 0o700},
		{panelDir + "/panel.db", cred.Uid, cred.Gid, 0o600},
		{"/var/lib/simple-panel/acme", 0, 0, fs.ModeDir | 0o755},
		{"/etc/simple-panel", 0, 0, fs.ModeDir | 0o711},
		{"/var/log/simple-panel", 0, 0, fs.ModeDir | 0o711},
		{"/run/simple-panel", 0, 0, fs.ModeDir | 0o755},
		{"/run/simple-panel-web", 0, 0, fs.ModeDir | 0o755},
		{"/run/simple-panel-serve", cred.Uid, cred.Gid, fs.ModeDir | 0o700},
		{api.SocketPath, 0, cred.Gid, fs.ModeSocket | 0o660},
		{webSocket, cred.Uid, www, fs.ModeSocket | 0o660},
	} {
		checkOwner(t, f.path, f.uid, f.gid, f.mode)
	}
	licences, err := os.ReadFile("/usr/share/doc/simple-panel/third-party-licenses")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"modernc.org/sqlite", "golang.org/x/crypto", "rsc.io/qr", "Go standard library", "htmx", "tabler", "bootstrap"} {
		if !strings.Contains(string(licences), want) {
			t.Errorf("no licence of %s", want)
		}
	}
	depends := output(t, "/usr/bin/dpkg-query", "-W", "-f=${Depends}", "simple-panel")
	for _, server := range []string{"nginx", "php", "mariadb"} {
		if strings.Contains(depends, server) {
			t.Errorf("the package depends on %s: %s", server, depends)
		}
	}
	for _, unit := range panelUnits {
		if state := property(t, unit, "UnitFileState"); state != "enabled" {
			t.Errorf("%s is %s", unit, state)
		}
	}

	// serve runs as its own user, with nothing more.
	pid := property(t, serveUnit, "MainPID")
	status := processStatus(t, pid)
	uid, gid := strconv.Itoa(int(cred.Uid)), strconv.Itoa(int(cred.Gid))
	for key, want := range map[string][]string{
		"Uid": {uid, uid, uid, uid}, "Gid": {gid, gid, gid, gid},
		"CapEff": {"0000000000000000"}, "CapPrm": {"0000000000000000"},
		"CapBnd": {"0000000000000000"}, "CapAmb": {"0000000000000000"},
		"NoNewPrivs": {"1"}, "Seccomp": {"2"},
	} {
		if !slices.Equal(status[key], want) {
			t.Errorf("%s of serve = %v, want %v", key, status[key], want)
		}
	}
	// The group www-data can enter every site directory.
	wwwID := strconv.Itoa(int(www))
	u, err := user.Lookup(api.PanelUser)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := u.GroupIds()
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(groups, wwwID) || slices.Contains(status["Groups"], wwwID) {
		t.Errorf("serve is a member of www-data: groups %v, of the process %v", groups, status["Groups"])
	}

	// What serve sees, it cannot change, except for the database, the addresses
	// of the server that it keeps over a restart, and its own /tmp and /var/tmp.
	// find cannot list /var/lib/simple-panel, so the database directory is named.
	// It fails on what it may not list.
	found, _ := exec.Command("/usr/bin/nsenter", "--target="+pid, "--mount", "--",
		"/usr/bin/setpriv", "--reuid="+uid, "--regid="+gid, "--clear-groups", "--",
		"/usr/bin/find", "/", panelDir, "(", "-path", "/proc", "-o", "-path", "/sys", ")", "-prune",
		"-o", "(", "-type", "d", "-o", "-type", "f", ")", "-writable", "-print").Output()
	writable := string(found)
	var other []string
	allowed := regexp.MustCompile(`^(` + panelDir + `(/.*)?|/run/simple-panel-serve(/own-addresses\.json)?|/tmp|/var/tmp)$`)
	for line := range strings.Lines(writable) {
		if path := strings.TrimSpace(line); !allowed.MatchString(path) {
			other = append(other, path)
		}
	}
	if len(other) > 0 || !strings.Contains(writable, panelDir+"\n") {
		t.Errorf("serve can write to %v; all:\n%s", other, writable)
	}

	exposure := output(t, "/usr/bin/systemd-analyze", "security", "--no-pager", serveUnit)
	m := regexp.MustCompile(`Overall exposure level for ` + serveUnit + `: ([0-9.]+)`).FindStringSubmatch(exposure)
	if m == nil {
		t.Fatalf("no exposure level:\n%s", exposure)
	}
	t.Logf("exposure level of %s: %s", serveUnit, m[1])
	if level, err := strconv.ParseFloat(m[1], 64); err != nil || level >= 2 {
		t.Errorf("exposure level %s, want below 2.0:\n%s", m[1], exposure)
	}

	for name, want := range map[string]string{
		"KillMode": "process", "MemoryMax": strconv.Itoa(512 << 20), "Restart": "on-failure",
		"TimeoutStopUSec": "15min", "OOMPolicy": "continue",
	} {
		if got := property(t, agentUnit, name); got != want {
			t.Errorf("%s of the agent = %s, want %s", name, got, want)
		}
	}
	for name, want := range map[string]string{"MemoryMax": strconv.Itoa(512 << 20), "MemorySwapMax": "0", "Restart": "on-failure"} {
		if got := property(t, serveUnit, name); got != want {
			t.Errorf("%s of the panel = %s, want %s", name, got, want)
		}
	}
	if got := processStatus(t, property(t, agentUnit, "MainPID"))["NoNewPrivs"]; !slices.Equal(got, []string{"1"}) {
		t.Errorf("NoNewPrivs of the agent = %v", got)
	}
	if score, err := strconv.Atoi(property(t, agentUnit, "OOMScoreAdjust")); err != nil || score >= 0 {
		t.Errorf("OOMScoreAdjust of the agent = %d, %v", score, err)
	}

	// The sockets of systemd: who may connect, and whom the agent answers.
	nobody := credential(t, "nobody")
	for _, path := range []string{api.SocketPath, webSocket} {
		if answer, code := dialSocket(t, path, nobody); code != cannotConnect {
			t.Errorf("nobody at %s: %d %q", path, code, answer)
		}
	}
	if _, code := dialSocket(t, webSocket, syscall.Credential{Uid: nobody.Uid, Gid: www}); code != 0 {
		t.Errorf("nginx cannot connect to the panel: exit code %d", code)
	}
	if answer, code := dialAs(t, syscall.Credential{}); code != 0 || answer != "" {
		t.Errorf("root at the agent: %d %q", code, answer)
	}
	checkPanel(t, setupLink(t))
	if status, _ := panel(t, "POST", "/login", url.Values{"login": {"admin"}}); status != 422 {
		t.Errorf("failed login: %d", status)
	}
	eventually(t, "the failed login is logged with X-Real-IP", func() bool {
		return strings.Contains(output(t, "/usr/bin/journalctl", "--output=cat", "--unit="+serveUnit), "203.0.113.9 login failed")
	})

	// A process that is killed comes back and uses the same socket.
	for _, unit := range []string{serveUnit, agentUnit} {
		before := property(t, unit, "MainPID")
		output(t, "/usr/bin/systemctl", "kill", "--signal=SIGKILL", "--kill-whom=main", unit)
		eventually(t, unit+" is restarted", func() bool {
			pid := property(t, unit, "MainPID")
			return pid != "0" && pid != before && property(t, unit, "ActiveState") == "active"
		})
	}
	checkPanel(t, setupLink(t))
	checkSite(t, spec)
	checkHealthy(t, spec)
}

// The agent cannot be asked to install packages or upgrade the system yet, so
// this runs what that takes in a service with the settings of its unit. Sites
// are applied and deleted by the packaged agent.
func TestPackageAgentSandbox(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	freshInstall(t)
	recordSites(t)
	// So that the installation below does all that a first one does.
	aptGet(t, "purge", "mariadb-server", "mariadb-server-core")
	if err := os.RemoveAll("/var/lib/mysql"); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile("/usr/lib/systemd/system/" + agentUnit)
	if err != nil {
		t.Fatal(err)
	}
	_, service, _ := strings.Cut(string(unit), "[Service]\n")
	service, _, _ = strings.Cut(service, "\n[")
	args := []string{"--wait", "--pipe", "--collect", "--quiet", "--setenv=DEBIAN_FRONTEND=noninteractive"}
	for line := range strings.Lines(service) {
		line = strings.TrimSpace(line)
		name, _, _ := strings.Cut(line, "=")
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case name == "ExecStart" || name == "Type" || name == "Restart" || name == "RestartSec":
		default:
			args = append(args, "--property="+line)
		}
	}
	const script = `set -eux
apt-get update
# setuid and setgid programs, a system user, a service
apt-get install -y --reinstall passwd
apt-get install -y redis-server
systemctl is-active redis-server
# from the pinned repository
apt-get install -y mariadb-server
systemctl is-active mariadb
apt-cache policy mariadb-server | grep -A1 '^ \*\*\*' | grep dlm.mariadb.com
# as a full upgrade does: the kernel, its initramfs and the boot loader
apt-get install -y --reinstall "linux-image-$(uname -r)"
sysctl --system >/dev/null
# what the operations of the agent do
groupadd --gid 29000 sp-sandbox
useradd --uid 29000 --gid 29000 --no-user-group --no-create-home sp-sandbox
userdel sp-sandbox
printf '[Service]\nType=oneshot\nExecStart=/usr/bin/true\n' >/etc/systemd/system/sp-sandbox.service
systemctl daemon-reload
systemctl start sp-sandbox.service
mkdir -p /var/www/sp-sandbox
chown www-data:www-data /var/www/sp-sandbox
chmod 2750 /var/www/sp-sandbox
rm -rf /var/www/sp-sandbox
apt-get purge -y redis-server redis-tools
`
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/systemd-run", append(args, "/bin/sh", "-s")...)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("in the sandbox of the agent: %v\n%s", err, out)
	}

	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err != nil {
		t.Fatal(err)
	}
	spec := phpSpec(t, "sandbox.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo "site ", PHP_VERSION;`)
	// PHP has a worker now, which the deletion has to end.
	checkSite(t, spec)
	checkHealthy(t, spec)
	mustDelete(t, spec)
	if _, err := os.Lstat("/var/www/" + spec.Domain.String()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the site is still there: %v", err)
	}
	var unknown user.UnknownUserError
	if _, err := user.Lookup(spec.User.String()); !errors.As(err, &unknown) {
		t.Errorf("the user of the site is still there: %v", err)
	}
}

// activations returns when each active service and socket was last started.
func activations(t *testing.T) map[string]string {
	t.Helper()
	// One that reads its settings again just now goes on running.
	list := output(t, "/usr/bin/systemctl", "list-units", "--type=service,socket", "--state=active,reloading", "--plain", "--no-legend", "--full")
	started := map[string]string{}
	for line := range strings.Lines(list) {
		unit := strings.Fields(line)[0]
		if unit == "systemd-timedated.service" { // the agent asks it for the clock, and it ends by itself
			continue
		}
		started[unit] = property(t, unit, "ActiveEnterTimestampMonotonic")
	}
	return started
}

// checkRestarted waits until both services run the installed program again, and
// reports other units that were restarted.
func checkRestarted(t *testing.T, before map[string]string, version string) {
	t.Helper()
	for _, unit := range []string{agentUnit, serveUnit} {
		eventually(t, unit+" runs the new program", func() bool {
			if property(t, unit, "ActiveState") != "active" || property(t, unit, "ActiveEnterTimestampMonotonic") == before[unit] {
				return false
			}
			exe, err := os.Readlink("/proc/" + property(t, unit, "MainPID") + "/exe")
			return err == nil && exe == "/usr/bin/simple-panel"
		})
	}
	if got := strings.TrimSpace(output(t, "/usr/bin/simple-panel", "version")); got != version {
		t.Errorf("version %s, want %s", got, version)
	}
	now := activations(t)
	for unit, at := range before {
		if unit != agentUnit && unit != serveUnit && now[unit] != at {
			t.Errorf("%s was restarted or stopped (%s, then %q)", unit, at, now[unit])
		}
	}
}

func TestPackageUpgrade(t *testing.T) {
	spec := installedSite(t)
	link := setupLink(t)
	fpm := fpmUnit(spec) + ".service"
	before := activations(t)
	for _, unit := range []string{"nginx.service", fpm, agentSock, serveSock} {
		if before[unit] == "" {
			t.Fatalf("%s is not active before the upgrade", unit)
		}
	}
	pids := property(t, "nginx.service", "MainPID") + " " + property(t, fpm, "MainPID")

	installDeb(t, newDeb)
	checkRestarted(t, before, newVersion)
	if got := property(t, "nginx.service", "MainPID") + " " + property(t, fpm, "MainPID"); got != pids {
		t.Errorf("nginx and PHP were restarted: %s, then %s", pids, got)
	}
	checkPanel(t, link)
	checkSite(t, spec)
	checkHealthy(t, spec)

	// An upgrade while the agent works: it finishes first. The reload of nginx
	// waits here for as long as the file exists.
	const hold, wait = "/run/sp-test-hold", "/run/sp-test-wait.sh"
	if err := os.WriteFile(wait, []byte("while [ -e "+hold+" ]; do sleep 0.1; done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dropIn := "/etc/systemd/system/nginx.service.d/sp-test.conf"
	if err := os.WriteFile(dropIn, []byte("[Service]\nExecReload=/bin/sh "+wait+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	if err := os.WriteFile(hold, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	spec.PHP.MaxExecSec = 60 // changes the virtual host
	applied := make(chan error, 1)
	go func() {
		_, err := call[struct{}](t, api.OpSiteApply, spec)
		applied <- err
	}()
	eventually(t, "the agent reloads nginx", func() bool { return property(t, "nginx.service", "ActiveState") == "reloading" })
	before = activations(t)
	agentPID := property(t, agentUnit, "MainPID")

	// Downgrading takes the same path, and dpkg must not wait for the agent: the
	// agent may be the one that runs it.
	installDeb(t, oldDeb)
	select {
	case err := <-applied:
		t.Fatalf("the operation ended early: %v", err)
	case <-time.After(2 * time.Second):
	}
	if pid := property(t, agentUnit, "MainPID"); pid != agentPID {
		t.Errorf("the agent was not left to finish: PID %s, then %s", agentPID, pid)
	}
	// The panel does not wait for it.
	eventually(t, "the panel restarts while the agent works", func() bool {
		return property(t, serveUnit, "ActiveState") == "active" && property(t, serveUnit, "ActiveEnterTimestampMonotonic") != before[serveUnit]
	})
	for _, path := range []string{"/login", link} {
		if status, body := panel(t, "GET", path, nil); status != 200 {
			t.Errorf("the panel while the earlier agent works: %d\n%s", status, body)
		}
	}
	if pid := property(t, agentUnit, "MainPID"); pid != agentPID {
		t.Errorf("the agent has ended too early for this test: PID %s, then %s", agentPID, pid)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-applied:
		if err != nil {
			t.Errorf("the operation during the upgrade: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the operation does not end")
	}
	checkRestarted(t, before, oldVersion)
	checkPanel(t, link)
	checkSite(t, spec)
	checkHealthy(t, spec)

	// Units that the administrator masked must not leave the package half
	// configured, which would break every later run of apt. The agent cannot
	// start without its socket, which is worth a warning; a masked unit itself
	// is left alone.
	output(t, "/usr/bin/systemctl", "mask", agentSock)
	out := installDeb(t, newDeb)
	checkInstalled(t, newVersion)
	if !strings.Contains(out, "simple-panel: warning: ") {
		t.Errorf("no warning that the agent was not restarted:\n%s", out)
	}
	output(t, "/usr/bin/systemctl", "mask", agentUnit)
	out = installDeb(t, oldDeb)
	checkInstalled(t, oldVersion)
	for _, unwanted := range []string{"simple-panel: warning: ", "Failed to", "Job failed"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("masked units were not skipped:\n%s", out)
		}
	}
	output(t, "/usr/bin/systemctl", "unmask", agentSock, agentUnit)
	// systemd listens at a socket that was masked only once that has started anew. Without that, whoever asks the agent before
	// it listens itself is refused, and the panel answers nobody.
	output(t, "/usr/bin/systemctl", "restart", agentSock, agentUnit)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	checkPanel(t, link)
	checkSite(t, spec)
}

func checkInstalled(t *testing.T, want string) {
	t.Helper()
	if got := version(t, "simple-panel"); got != want {
		t.Errorf("installed version %q, want %q", got, want)
	}
}

func TestPackageRemoveAndPurge(t *testing.T) {
	spec := installedSite(t)
	link := setupLink(t)
	needCron(t)
	applyCron(t, spec, cronJobSpec(t, 1, "* * * * *",
		`{ id -u; php -v | head -n 1; printf '%s\n' "100%" "$(echo sub)" "$PATH"; ls /etc/simple-panel 2>/dev/null || echo closed; } >>job.out`))
	jobRuns := func() {
		t.Helper()
		if err := os.Remove("/var/www/package.test/job.out"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		// Waits for the end of a oneshot service.
		output(t, "/usr/bin/systemctl", "start", cronUnit(spec, 1))
		got := strings.Split(string(readOptional("/var/www/package.test/job.out")), "\n")
		want := []string{strconv.Itoa(int(siteUser(t, spec).Uid)), "PHP 8.4.", "100%", "sub",
			"/etc/simple-panel/bin/" + spec.User.String() + ":/usr/local/bin:/usr/bin:/bin", "closed"}
		// cron may have started it at the same time.
		if len(got) < len(want) {
			t.Fatalf("the job wrote %q", got)
		}
		for i := range want {
			if !strings.HasPrefix(got[i], want[i]) {
				t.Errorf("line %d of the job: %q, want %q", i, got[i], want[i])
			}
		}
	}
	jobRuns()

	output(t, "/usr/bin/systemctl", append([]string{"stop"}, panelUnits...)...)
	// PHP starts a worker for this request, without any help of the panel.
	checkSite(t, spec)
	output(t, "/usr/bin/systemctl", append([]string{"start"}, agentSock, serveSock, agentUnit, serveUnit)...)

	// A restore needs the program until its end, and longer if it has to be undone.
	const restore = "simple-panel-restore-sp_test.service"
	output(t, "/usr/bin/systemd-run", "--unit="+restore, "/usr/bin/sleep", "600")
	if out, err := exec.Command("/usr/bin/apt-get", "-y", "remove", "simple-panel").CombinedOutput(); err == nil || !strings.Contains(string(out), "is running: "+restore) {
		t.Errorf("removed during a restore: %v\n%s", err, out)
	}
	if state := property(t, serveUnit, "ActiveState"); state != "active" {
		t.Errorf("the panel is %s after a removal that was refused", state)
	}
	output(t, "/usr/bin/systemctl", "stop", restore)

	// The line about the reports of PHP stays as long as the package is only removed.
	hosts := readOptional("/etc/hosts")
	mustRun(t, "telemetry", "block")
	blocked := readOptional("/etc/hosts")
	if bytes.Equal(blocked, hosts) || !bytes.HasSuffix(blocked, hosts) {
		t.Fatalf("/etc/hosts:\n%s", blocked)
	}

	// A removal stops the refresh that an earlier apt run has armed, too.
	output(t, "/usr/bin/systemctl", "start", "simple-panel-refresh.timer")
	aptGet(t, "remove", "simple-panel")
	if state := property(t, "simple-panel-refresh.timer", "ActiveState"); state == "active" {
		t.Error("the timer of the refresh is left armed")
	}
	gone := func() {
		t.Helper()
		for _, unit := range panelUnits {
			if state := property(t, unit, "ActiveState"); state == "active" {
				t.Errorf("%s still runs", unit)
			}
		}
		for _, path := range []string{"/usr/bin/simple-panel", api.SocketPath, webSocket, "/run/simple-panel-serve"} {
			if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s is still there: %v", path, err)
			}
		}
		checkSite(t, spec)
		// The site goes on, and so do the rules for what it reaches.
		if state := property(t, networkUnit, "ActiveState"); state != "active" || !tableLoaded() {
			t.Errorf("%s is %s, the table is loaded: %t", networkUnit, state, tableLoaded())
		}
		if out := asSite(t, spec, "curl -sS --max-time 5 http://127.0.0.1:22/"); !strings.Contains(out, "Failed to connect") {
			t.Errorf("the site reaches SSH on this server: %s", out)
		}
		// What the unit has done holds until the server restarts, without its file.
		if out := asSite(t, spec, "python3 -c 'import socket; socket.socket(socket.AF_UNIX).bind(\"\\0"+plymouth+"\")'"); !strings.Contains(out, "[Errno 98]") {
			t.Errorf("a site can listen where systemd talks: %s", out)
		}
	}
	gone()
	noStatus := func(when string) {
		t.Helper()
		socket := "sp-status-" + spec.User.String() + ".socket"
		if state := property(t, socket, "ActiveState"); state != "active" {
			t.Errorf("%s: %s is %s", when, socket, state)
		}
		out := asSite(t, spec, `python3 -c 'import socket; s = socket.socket(socket.AF_UNIX); s.settimeout(20); s.connect("`+api.StatusSocket(spec.User.String())+`"); print("answer", s.recv(100))'`)
		if strings.TrimSpace(out) != "answer b''" {
			t.Errorf("%s: the socket for the status says %q", when, out)
		}
		if failed := output(t, "/usr/bin/systemctl", "list-units", "--failed", "--plain", "--no-legend"); strings.Contains(failed, "sp-status-") {
			t.Errorf("%s: failed units: %s", when, failed)
		}
	}
	noStatus("after the removal")
	if now := readOptional("/etc/hosts"); !bytes.Equal(now, blocked) {
		t.Errorf("the removal has changed /etc/hosts:\n%s", now)
	}
	// The jobs go on as the sites do, without a record of their results.
	record := readOptional("/var/www/package.test/.sp/cron/1.json")
	jobRuns()
	if !bytes.Equal(readOptional("/var/www/package.test/.sp/cron/1.json"), record) {
		t.Error("a result was recorded without the program")
	}
	if _, err := os.Stat("/var/www/package.test/job.out"); err != nil {
		t.Error(err)
	}
	// And cron starts them by itself.
	os.Remove("/var/www/package.test/job.out")
	within(t, 90*time.Second, "cron runs the job without the panel", func() bool { return exists("/var/www/package.test/job.out")() })
	if _, err := os.Stat(panelDir + "/panel.db"); err != nil {
		t.Errorf("remove deleted the database: %v", err)
	}

	installDeb(t, oldDeb)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	checkPanel(t, link)
	checkHealthy(t, spec)

	// The site asks how it is all the time meanwhile, which does not keep the user of the panel.
	asking := make(chan string)
	go func() {
		asking <- asSite(t, spec, `SECONDS=0
while [ "$SECONDS" -lt 20 ]; do
	python3 -c 'import socket; s = socket.socket(socket.AF_UNIX); s.connect("`+api.StatusSocket(spec.User.String())+`"); s.recv(100)' 2>/dev/null
done; true`)
	}()
	time.Sleep(2 * time.Second)
	out := aptGet(t, "purge", "simple-panel")
	<-asking
	noStatus("after the purge")
	deleted, kept := purgeSummary(t, out)
	for _, want := range []string{"database", "accounts", "settings", "system user simple-panel"} {
		if !strings.Contains(deleted, want) {
			t.Errorf("purge does not say that it deleted the %s:\n%s", want, out)
		}
	}
	if !strings.Contains(kept, "sites") || !strings.Contains(kept, "sockets for the reload of PHP and for their status") || !strings.Contains(kept, "Redis with its data in /var/lib/simple-panel/redis") {
		t.Errorf("purge does not say what it keeps:\n%s", out)
	}
	if state := property(t, reloadUnit(spec)+".socket", "ActiveState"); state != "active" {
		t.Errorf("the socket for the reload is %s after the purge", state)
	}
	// What it says is what root does from now on at the end of a deployment.
	_, lines, _ := strings.Cut(strings.ReplaceAll(out, "\r", ""), "with the user of the site for USER:\n")
	reload, _, _ := strings.Cut(lines, "\n")
	if reload = strings.TrimSpace(reload); reload != "systemctl reload sp-fpm-USER.service" {
		t.Errorf("what root has to run without the panel: %q", reload)
	}
	asAdministrator(t, strings.ReplaceAll(reload, "USER", spec.User.String()))
	gone()
	if now := readOptional("/etc/hosts"); !bytes.Equal(now, hosts) || !strings.Contains(deleted, "the line for telemetry.sury.org in /etc/hosts") {
		t.Errorf("/etc/hosts after the purge:\n%s\n%s", now, out)
	}
	checkOwner(t, "/etc/hosts", 0, 0, 0o644)
	if _, err := os.Lstat(panelDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still there: %v", panelDir, err)
	}
	var unknown user.UnknownUserError
	if _, err := user.Lookup(api.PanelUser); !errors.As(err, &unknown) {
		t.Errorf("the user %s is still there: %v", api.PanelUser, err)
	}
	var noGroup user.UnknownGroupError
	if _, err := user.LookupGroup(api.PanelUser); !errors.As(err, &noGroup) {
		t.Errorf("the group %s is still there: %v", api.PanelUser, err)
	}
	links, _ := filepath.Glob("/etc/systemd/system/*.wants/simple-panel*")
	if links = slices.DeleteFunc(links, func(link string) bool { return filepath.Base(link) == networkUnit }); len(links) > 0 {
		t.Errorf("enabled units are left: %v", links)
	}
	domain, name := spec.Domain.String(), spec.User.String()
	for _, path := range []string{
		"/var/www/" + domain + "/public/index.php",
		"/etc/simple-panel/nginx/nginx.conf",
		"/etc/simple-panel/nginx/sites/" + domain + ".conf",
		"/etc/simple-panel/sites/" + domain + ".json",
		"/etc/simple-panel/fpm/" + name + ".conf",
		"/etc/simple-panel/tls/" + domain + "/self-signed.pem",
		"/etc/systemd/system/sp-fpm-" + name + ".service",
		"/var/lib/simple-panel/accounts.json",
		"/var/log/simple-panel/sites/" + domain,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("purge: %v", err)
		}
	}
	output(t, "/usr/bin/systemctl", "restart", "nginx.service", fpmUnit(spec)+".service")
	checkSite(t, spec)

	// Installed again, the panel knows the site as its own.
	installDeb(t, oldDeb)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	checkHealthy(t, spec)
	mustApply(t, spec)

	// A process of the panel's user that is left keeps the user, but the purge
	// finishes.
	cred := credential(t, api.PanelUser)
	left := exec.Command("/usr/bin/sleep", "600")
	left.Dir = "/"
	left.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	if err := left.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { left.Process.Kill(); left.Wait() })
	// The same for a file that cannot be replaced.
	mustRun(t, "telemetry", "block")
	output(t, "/usr/bin/mount", "--bind", "/etc/hosts", "/etc/hosts")
	out = aptGet(t, "purge", "simple-panel")
	deleted, _ = purgeSummary(t, out)
	if now := readOptional("/etc/hosts"); !bytes.Equal(now, blocked) || strings.Contains(deleted, "telemetry") || !strings.Contains(out, "/etc/hosts was left as it is") {
		t.Errorf("/etc/hosts, which is a mount, after the purge:\n%s\n%s", now, out)
	}
	if leftovers, _ := filepath.Glob("/etc/sed*"); len(leftovers) > 0 {
		t.Errorf("left behind: %v", leftovers)
	}
	output(t, "/usr/bin/umount", "/etc/hosts")
	if !strings.Contains(out, "simple-panel: warning: ") || strings.Contains(deleted, "system user") {
		t.Errorf("purge with a process of the user:\n%s", out)
	}
	if _, err := os.Lstat(panelDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still there: %v", panelDir, err)
	}
	if status, err := exec.Command("/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status}", "simple-panel").Output(); err == nil && string(status) != "not-installed" {
		t.Errorf("after the purge the package is %s", status)
	}
}

// An administrator can forbid package scripts to start and stop services.
func TestPackageHonoursThePolicyForServices(t *testing.T) {
	stopDailyApt(t) // which would restart other services with an update of Debian
	exec.Command("cloud-init", "status", "--wait").Run()
	if err := os.Remove("/usr/bin/simple-panel"); err != nil {
		t.Fatal(err)
	}
	const policy, asked = "/usr/sbin/policy-rc.d", "/run/sp-test-policy"
	answer := func(code int) {
		t.Helper()
		script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %s\nexit %d\n", asked, code)
		if err := sysruntest.WriteProgram(policy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		os.Remove(asked)
	}
	t.Cleanup(func() { os.Remove(policy) })
	wantAsked := func(when string, want ...string) {
		t.Helper()
		data, err := os.ReadFile(asked)
		if err != nil {
			t.Errorf("%s: %v", when, err)
		}
		// Packages that the panel needs, such as logrotate, may ask as well.
		got := slices.DeleteFunc(strings.Split(strings.TrimSpace(string(data)), "\n"), func(line string) bool { return !strings.HasPrefix(line, "simple-panel") })
		if !slices.Equal(got, want) {
			t.Errorf("%s: the policy was asked %q, want %q", when, got, want)
		}
	}
	started := []string{guardUnit + " start", agentSock + " start", serveSock + " start", "simple-panel-backup.timer start", agentUnit + " restart", serveUnit + " restart"}

	answer(101)
	out := installDeb(t, oldDeb)
	checkInstalled(t, oldVersion)
	wantAsked("installation", started...)
	if says := policy + " forbids to start " + guardUnit + ", so this was left out"; !strings.Contains(out, says) {
		t.Errorf("the package does not say %q:\n%s", says, out)
	}
	for _, unit := range append([]string{guardUnit}, panelUnits...) {
		if state := property(t, unit, "ActiveState"); state != "inactive" {
			t.Errorf("%s is %s although the policy forbids to start it", unit, state)
		}
		if state := property(t, unit, "UnitFileState"); state != "enabled" {
			t.Errorf("%s is %s, so it would not start with the system", unit, state)
		}
	}

	output(t, "/usr/bin/systemctl", append([]string{"start"}, panelUnits...)...)
	// Sites have run without the guard until now. The agent starts it, and the panel says that it was missing.
	within(t, time.Minute, "the guard is there and the panel says since when", func() bool {
		report, _ := simplePanel("status")
		return property(t, guardUnit, "ActiveState") == "active" && strings.Contains(report, "[kernel-guard]") && strings.Contains(report, guardUnit+" did not do its work")
	})
	before := activations(t)
	answer(101)
	installDeb(t, newDeb)
	checkInstalled(t, newVersion)
	wantAsked("upgrade", started...)
	time.Sleep(2 * time.Second) // a restart would not be waited for
	after := activations(t)
	for _, unit := range panelUnits {
		if before[unit] == "" || after[unit] != before[unit] {
			t.Errorf("the policy forbids to restart %s, but it started at %q, then at %q", unit, before[unit], after[unit])
		}
	}

	answer(104) // allowed
	installDeb(t, oldDeb)
	checkRestarted(t, before, oldVersion)

	answer(101)
	aptGet(t, "remove", "simple-panel")
	if state := property(t, serveUnit, "ActiveState"); state != "active" {
		t.Errorf("%s is %s although the policy forbids to stop it", serveUnit, state)
	}
}

// purgeSummary returns what purge says it deleted and what it kept.
func purgeSummary(t *testing.T, out string) (deleted, kept string) {
	t.Helper()
	_, summary, found := strings.Cut(out, "Deleted:")
	deleted, kept, ok := strings.Cut(summary, "Kept:")
	if !found || !ok {
		t.Errorf("no summary of the purge:\n%s", out)
	}
	// The sentences are wrapped.
	return strings.Join(strings.Fields(deleted), " "), strings.Join(strings.Fields(kept), " ")
}

// run.sh reboots the VM if rebootFile is there, and runs the test once more.
func TestPackageReboot(t *testing.T) {
	link, err := os.ReadFile(rebootFile)
	if errors.Is(err, fs.ErrNotExist) {
		installedSite(t)
		if err := os.WriteFile(rebootFile, []byte(setupLink(t)), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rebootFile); err != nil {
		t.Fatal(err)
	}
	// Nobody else can hold the lock of the backups.
	for _, lock := range []string{"mariadb", "backup-local", "backup-remote"} {
		if info, err := os.Stat("/run/simple-panel-" + lock + ".lock"); err != nil || info.Mode() != 0o600 {
			t.Errorf("the lock %s: %v, %v", lock, info, err)
		}
	}
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	spec := phpSpec(t, "package.test", "8.4")
	waitActive(t, "nginx.service")
	checkSite(t, spec)
	checkPanel(t, string(link))
	checkHealthy(t, spec)
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend", "sp-*", "simple-panel*"); failed != "" {
		t.Errorf("failed units:\n%s", failed)
	}
	mustApply(t, spec)
}

// A site has filled the disk of the server. The part that ext4 keeps for root helps the agent,
// but not the panel.
func TestPackageOnAFullDisk(t *testing.T) {
	spec := installedSite(t)
	link := setupLink(t)
	const reserve = "/var/lib/simple-panel/panel/panel.db-reserve"
	if !becomes(30*time.Second, exists(reserve)) {
		t.Fatal("the panel has no reserve")
	}
	site := "/var/www/" + spec.Domain.String()
	free := func() (kilobytes int) {
		fmt.Sscan(strings.Fields(output(t, "/usr/bin/df", "--output=avail", "/var/www"))[1], &kilobytes)
		return kilobytes
	}
	fill := func(name string) {
		t.Helper()
		// What fallocate takes needs no room on the disk of the developer.
		asSite(t, spec, fmt.Sprintf("fallocate -l %dK %s/filler-%s; cat /dev/zero >%s/rest-%s", max(4, free()-50_000), site, name, site, name))
		if got := free(); got > 0 {
			t.Fatalf("%d KB are free", got)
		}
	}
	signInPage := func() bool {
		// Without room, the panel ends after a while and starts again. A request in between gets no answer.
		status, body, err := tryPanel("GET", "/login", nil)
		return err == nil && status == http.StatusOK && strings.Contains(body, "Sign in")
	}
	fill("one")
	// What the panel gives back when it stops is enough for its next start.
	output(t, "/usr/bin/systemctl", "restart", serveUnit)
	eventually(t, "the panel starts on a full disk", signInPage)
	// If the site takes that, the reserve goes.
	output(t, "/usr/bin/systemctl", "stop", serveUnit)
	fill("two")
	output(t, "/usr/bin/systemctl", "start", serveUnit)
	eventually(t, "the panel starts with its reserve", signInPage)
	if status, _ := panel(t, "GET", link, nil); status != http.StatusOK {
		t.Errorf("setup link: %d", status)
	}
	if exists(reserve)() {
		t.Error("the reserve is still there")
	}

	// The site takes that as well.
	output(t, "/usr/bin/systemctl", "stop", serveUnit)
	fill("three")
	output(t, "/usr/bin/systemctl", "start", serveUnit)
	eventually(t, "the panel says why it does not start", func() bool {
		status, body, err := tryPanel("GET", "/sites", nil)
		return err == nil && status == http.StatusServiceUnavailable && strings.Contains(body, "The disk of the server is full")
	})
	if log := output(t, "/usr/bin/journalctl", "--output=cat", "--unit="+serveUnit); !strings.Contains(log, "the disk is full") {
		t.Errorf("the journal does not say it:\n%s", log)
	}
	if state := status(t, spec); !state.Exists {
		t.Errorf("the agent says %+v", state)
	}
	asSite(t, spec, "rm "+site+"/filler-* "+site+"/rest-*")
	if !becomes(time.Minute, signInPage) {
		t.Error("the panel does not come back by itself")
	}
	if !becomes(30*time.Second, exists(reserve)) {
		t.Error("the panel has no reserve again")
	}
	checkSite(t, spec)
}
