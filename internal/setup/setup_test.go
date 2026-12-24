package setup

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// field returns what follows a label in the output.
func (h *host) field(label string) string {
	h.t.Helper()
	m := regexp.MustCompile(`(?m)^ *` + regexp.QuoteMeta(label) + ` +(\S+)$`).FindStringSubmatch(h.out.String())
	if m == nil {
		h.t.Fatalf("no %q in:\n%s", label, h.out)
	}
	return m[1]
}

// Behind that proxy, one stranger can have everybody blocked.
func TestTheNameOfThePanelMustNotBeProxied(t *testing.T) {
	for address, want := range map[string]string{
		"203.0.113.7": "If the DNS of panel.example.com is at Cloudflare, leave its proxy off",
		"104.16.0.1":  "Warning: panel.example.com leads to the proxy of Cloudflare",
	} {
		h := newHost(t)
		h.dns = map[string][]netip.Addr{"panel.example.com": {netip.MustParseAddr(address)}}
		h.mustSetup(answers())
		if out := h.out.String(); !strings.Contains(out, want) || strings.Count(out, "Cloudflare") < 1 {
			t.Errorf("%s: no %q in\n%s", address, want, out)
		}
	}
	h := newHost(t)
	a := answers()
	a.Domain = ident.Domain{}
	h.mustSetup(a)
	if strings.Contains(h.out.String(), "Cloudflare") {
		t.Errorf("a panel without a name:\n%s", h.out)
	}
}

func TestSetupShowsTheSecretsOnceAndKeepsNone(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	gate := h.field("Password:")
	if !regexp.MustCompile(`^[A-Za-z0-9]{28}$`).MatchString(gate) {
		t.Errorf("password of the gate: %q", gate)
	}
	if got := h.read(gatePasswords); got != "panel:"+sha512crypt(gate)+"\n" {
		t.Errorf("%s: %q", gatePasswords, got)
	}
	emergency := h.passwords["admin"]
	if len(emergency) != 28 || emergency == gate || !strings.Contains(h.out.String(), emergency) {
		t.Errorf("emergency password %q", emergency)
	}
	link := h.field("First account:")
	if link != "https://panel.example.com:8443/setup/FIRSTTOKEN" {
		t.Errorf("link %s", link)
	}
	for _, want := range []string{"https://203.0.113.7:8443/", "ssh admin@panel.example.com", "sudo simple-panel ssh confirm", "NAT", "[13/13]"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("no %q in the output", want)
		}
	}
	if !strings.Contains(h.out.String(), " https://203.0.113.7:8443/setup/FIRSTTOKEN\n") {
		t.Error("no link that works before the domain does")
	}
	for _, secret := range []string{gate, emergency, "FIRSTTOKEN"} {
		for path, content := range h.snapshot() {
			if strings.Contains(content, secret) {
				t.Errorf("%s has %q", path, secret)
			}
		}
		for _, line := range h.lines() {
			if strings.Contains(line, secret) {
				t.Errorf("an argument has %q: %s", secret, line)
			}
		}
	}

	// Again: nothing changes, and there are no new secrets.
	h.accounts = []string{"admin"}
	files, passwords, calls := h.snapshot(), maps.Clone(h.passwords), len(h.Calls())
	h.mustSetup(answers())
	if after := h.snapshot(); !maps.Equal(after, files) {
		t.Errorf("files changed: %v", after)
	}
	if !maps.Equal(h.passwords, passwords) {
		t.Error("another emergency password")
	}
	asks := regexp.MustCompile(`^/usr/sbin/sshd -T( -C user=admin,\S+)?$|dpkg-query|print-architecture|detect-virt|is-active|^/usr/sbin/ufw (show added|status verbose)$|visudo --check|^/usr/bin/apt-mark showauto |fsop read-tail|setup-link|simple-panel audit -- server.setup|^/test/`)
	for _, line := range h.lines()[calls:] {
		if !asks.MatchString(line) {
			t.Errorf("the second run changes something: %s", line)
		}
	}
	if out := h.out.String(); strings.Contains(out, "First account") || strings.Contains(out, "Emergency") || !strings.Contains(out, "simple-panel access reset") {
		t.Errorf("output of the second run:\n%s", out)
	}
	// The link has expired and nobody used it.
	h.accounts = nil
	h.mustSetup(answers())
	h.field("First account:")

	other := answers()
	other.Domain = ident.Domain{}
	if err := h.setup(other); err == nil || !strings.Contains(err.Error(), "simple-panel domain NAME") {
		t.Errorf("another domain afterwards: %v", err)
	}
}

// The package of the panel brings some of the tools. They must not go with it.
func TestToolsStayWhenThePanelIsRemoved(t *testing.T) {
	h := newHost(t)
	h.auto = []string{"bubblewrap", "libfoo", "libpam-systemd", "logrotate"}
	h.mustSetup(answers())
	if !slices.Equal(h.auto, []string{"libfoo"}) {
		t.Errorf("apt would still remove %q", h.auto)
	}
}

// server is what an interrupted and repeated setup must have in common with one
// that was not interrupted.
func (h *host) server() string {
	h.t.Helper()
	files := h.snapshot()
	files[gatePasswords] = regexp.MustCompile(`\$6\$.*`).ReplaceAllString(files[gatePasswords], "HASH")
	files[panelCertificate] = files[panelCertificate][:12]
	certificate := regexp.MustCompile(`(?s)-----BEGIN.*`)
	var b strings.Builder
	for _, path := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&b, "%s: %s\n", path, files[path])
	}
	for _, unit := range slices.Sorted(maps.Keys(h.loaded)) {
		fmt.Fprintf(&b, "%s uses %s\n", unit, certificate.ReplaceAllString(h.loaded[unit], "CERTIFICATE"))
	}
	fmt.Fprint(&b, h.rules, h.filtering, h.packages)
	return b.String()
}

func TestSetupContinuesAfterEveryInterruption(t *testing.T) {
	reference := newHost(t)
	reference.mustSetup(answers())
	want := reference.server()
	total := len(reference.Calls())
	if total < 30 {
		t.Fatalf("only %d calls", total)
	}
	for _, before := range []bool{true, false} {
		for n := 1; n <= total; n++ {
			t.Run(fmt.Sprintf("before=%v/%d", before, n), func(t *testing.T) {
				t.Parallel()
				h := newHost(t)
				h.kill, h.killBefore = n, before
				t.Logf("killed at %s", h.killedAt())
				h.kill = 0
				h.mustSetup(answers())
				if got := h.server(); got != want {
					t.Errorf("the server is another one:\n%s\nwant\n%s", got, want)
				}
				// The administrator has seen every secret that is valid.
				if gate := h.field("Password:"); h.read(gatePasswords) != "panel:"+sha512crypt(gate)+"\n" {
					t.Error("the shown password is not that of the gate")
				}
				if h.passwords["admin"] == "" || !strings.Contains(h.out.String(), h.passwords["admin"]) {
					t.Error("the emergency password was not shown")
				}
				h.field("First account:")
			})
		}
	}
}

// On a server where the setup has finished, a later run repairs what has changed. If it
// does not get as far as the services, the files look right to the next one.
func TestRepairContinuesAfterEveryInterruption(t *testing.T) {
	broken := func(t *testing.T) *host {
		h := ready(t)
		h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n") // the owner moves SSH
		h.systemctl([]string{"reload", sshService})
		for _, path := range []string{mariadbConf, updatesConf, panelConf, panelCertificate, sshDropIn} {
			h.remove(path)
		}
		h.loaded = map[string]string{}
		h.Fake = &sysruntest.Fake{Handle: h.handle}
		h.calls = 0
		return h
	}
	loaded := func(h *host) map[string]string {
		got := maps.Clone(h.loaded)
		// Every certificate is another one.
		got["nginx.service"] = fmt.Sprint(got["nginx.service"] == h.read(panelConf)+h.read(panelCertificate))
		return got
	}
	reference := broken(t)
	reference.mustSetup(answers())
	want := loaded(reference)
	if len(want) != 4 || want["nginx.service"] != "true" || !strings.Contains(want["fail2ban.service"], "2222") {
		t.Fatalf("the services have read %v", want)
	}
	lines := reference.lines()
	total := len(lines)
	check := func(t *testing.T, h *host) {
		h.mustSetup(answers())
		if got := loaded(h); !maps.Equal(got, want) {
			t.Errorf("the services have read %v, want %v", got, want)
		}
		if strings.Contains(h.read("/etc/simple-panel/setup.json"), "Unfinished") {
			t.Error("something is still marked as unfinished")
		}
	}
	for _, before := range []bool{true, false} {
		for n := 1; n <= total; n++ {
			// Files change between two calls, and services in one.
			if !before && !strings.HasPrefix(lines[n-1], systemctl) {
				continue
			}
			t.Run(fmt.Sprintf("before=%v/%d", before, n), func(t *testing.T) {
				t.Parallel()
				h := broken(t)
				h.kill, h.killBefore = n, before
				t.Logf("killed at %s", h.killedAt())
				h.kill = 0
				check(t, h)
			})
		}
	}
	for _, command := range []string{"restart fail2ban", "restart mariadb", "reload ssh.service", "enable --now apt-daily", "reload-or-restart nginx", "nginx -t"} {
		t.Run(command, func(t *testing.T) {
			h := broken(t)
			h.fail[command] = "broken"
			if err := h.setup(answers()); err == nil {
				t.Fatal("no error")
			}
			delete(h.fail, command)
			check(t, h)
			if n := len(h.Calls()); h.ran("/usr/bin/systemctl restart fail2ban.service") < 0 {
				t.Errorf("fail2ban was not restarted in %d calls", n)
			}
			h.Fake = &sysruntest.Fake{Handle: h.handle}
			h.mustSetup(answers())
			for _, line := range h.lines() {
				if strings.Contains(line, "restart") || strings.Contains(line, "reload") {
					t.Errorf("%s although nothing was left to do", line)
				}
			}
		})
	}
}

// killedAt runs a setup that is killed and returns the program it was running.
func (h *host) killedAt() (line string) {
	defer func() {
		switch v := recover(); v {
		case killed{}:
			line = h.lines()[h.kill-1]
		case nil:
		default:
			panic(v)
		}
	}()
	h.mustSetup(answers())
	h.t.Error("the setup was not killed")
	return ""
}

func TestAnswersCanChangeUntilTheSetupHasFinished(t *testing.T) {
	h := newHost(t)
	h.fail["/test/install nginx"] = "no network"
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "no network") || !strings.Contains(err.Error(), "Installing nginx") {
		t.Fatalf("error %v", err)
	}
	delete(h.fail, "/test/install nginx")
	h.start(h.root)
	if err := h.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if earlier := h.Earlier(); earlier == nil || *earlier != answers() {
		t.Errorf("earlier answers: %+v", earlier)
	}
	other := answers()
	other.Domain = ident.Domain{}
	h.mustSetup(other)
	if conf := h.read(panelConf); strings.Contains(conf, "panel.example.com") || strings.Contains(conf, "listen 80") {
		t.Errorf("the first domain is still there:\n%s", conf)
	}
	if link := h.field("First account:"); link != "https://203.0.113.7:8443/setup/FIRSTTOKEN" {
		t.Errorf("link %s", link)
	}
}

func TestOutputThatFailsDoesNotFinishTheSetup(t *testing.T) {
	h := newHost(t)
	h.start(h.root)
	if err := h.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.Setup.out = brokenTerminal{}
	if err := h.Setup.Run(t.Context(), answers()); !errors.Is(err, errGone) {
		t.Errorf("error %v", err)
	}
	h.mustSetup(answers())
	h.field("Password:")
}

var errGone = errors.New("the terminal is gone")

type brokenTerminal struct{}

func (brokenTerminal) Write([]byte) (int, error) { return 0, errGone }

func TestPanelThatDoesNotAnswerFailsTheSetup(t *testing.T) {
	for name, statuses := range map[string]func(string) int{
		"the gate is open":   func(string) int { return 200 },
		"no panel behind it": func(p string) int { return map[bool]int{true: 401, false: 502}[p == ""] },
		"nobody gets in":     func(string) int { return 401 },
	} {
		h := newHost(t)
		h.statuses = statuses
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "status") {
			t.Errorf("%s: %v", name, err)
		}
		if strings.Contains(h.out.String(), "The server is ready") {
			t.Errorf("%s: reported as ready", name)
		}
	}
}

func TestFirewallOpensTheRealSSHPortsFirst(t *testing.T) {
	h := newHost(t)
	h.write("/etc/ssh/sshd_config", "Port 2222\nPort 2200\n"+h.read("/etc/ssh/sshd_config"))
	h.sshdListens(650, 0, "/usr/sbin/sshd", 2222, 2200)
	h.mustSetup(answers())
	var rules []string
	for _, line := range h.lines() {
		if strings.HasPrefix(line, ufw+" ") && !strings.Contains(line, "show added") && !strings.Contains(line, "status") {
			rules = append(rules, strings.TrimPrefix(line, ufw+" "))
		}
	}
	want := "allow 2200/tcp comment simple-panel: SSH|allow 2222/tcp comment simple-panel: SSH|" +
		"allow 80/tcp comment simple-panel: websites|allow 443/tcp comment simple-panel: websites|allow 443/udp comment simple-panel: websites|" +
		"allow 8443/tcp comment simple-panel: panel|default deny incoming|--force enable"
	if got := strings.Join(rules, "|"); got != want {
		t.Errorf("ufw:\n%s\nwant\n%s", got, want)
	}
	if jails := h.read(jailConf); strings.Count(jails, "port = 2200,2222,8443\n") != 3 {
		t.Errorf("jails:\n%s", jails)
	}
	if !strings.Contains(h.out.String(), "ssh -p 2200 admin@") {
		t.Errorf("output:\n%s", h.out)
	}

	// Without a rule for SSH the firewall must stay off.
	h = newHost(t)
	h.fail[ufw+" allow 22/tcp"] = "broken"
	if err := h.setup(answers()); err == nil || h.filtering {
		t.Errorf("the firewall is on without a rule for SSH: %v", err)
	}
	// Rules of the owner stay, with their comments.
	h = newHost(t)
	h.rules, h.filtering = []string{"ufw allow 22/tcp\n", "ufw allow 80/tcp comment 'mine'\n", "ufw allow 9100/tcp\n"}, true
	h.mustSetup(answers())
	if h.ran(ufw+" allow 22/tcp comment simple-panel: SSH") >= 0 || h.ran(ufw+" allow 80/tcp comment simple-panel: websites") >= 0 || h.ran(ufw+" --force enable") >= 0 {
		t.Errorf("rules were replaced: %v", h.rules)
	}
}

// Between the check at the start and the firewall, packages are installed and
// minutes pass.
func TestFirewallFollowsSSHUntilItIsOn(t *testing.T) {
	for name, at := range map[string]string{"while tools are installed": "/test/install ufw", "right before it is on": ufw + " allow 8443/tcp"} {
		h := newHost(t)
		open := []string(nil)
		h.before = func(line string) {
			if strings.HasPrefix(line, at) {
				h.sshdListens(650, 0, "/usr/sbin/sshd", 2200)
			}
			if line == ufw+" --force enable" {
				open = slices.Clone(h.rules)
			}
		}
		h.setup(answers()) // may fail later, because sshd is not as configured
		all := strings.Join(open, "")
		if !strings.Contains(all, "allow 22/tcp") || !strings.Contains(all, "allow 2200/tcp") {
			t.Errorf("%s: the firewall was turned on with\n%s", name, all)
		}
	}
}

func TestStockPHPServiceIsMaskedBeforeTheInstallation(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	mask := h.ran(systemctl + " mask php8.4-fpm.service")
	install := slices.IndexFunc(h.lines(), func(l string) bool { return strings.HasPrefix(l, "/test/install php8.4-fpm ") })
	if mask < 0 || install < mask {
		t.Errorf("mask is call %d, the installation %d", mask, install)
	}
}

func TestMariaDBMustOnlyListenLocally(t *testing.T) {
	h := newHost(t)
	h.listen("0100007F:0CEA", "mariadbd", 70)
	h.write("/etc/simple-panel/setup.json", `{"Email": "a@example.com", "AdminUser": "admin", "AdminKey": "`+testKey+`"}`)
	h.mustSetup(answers())
	h = newHost(t)
	h.listen("00000000:0CEA", "mariadbd", 70)
	h.write("/etc/simple-panel/setup.json", `{"Email": "a@example.com", "AdminUser": "admin", "AdminKey": "`+testKey+`"}`)
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "MariaDB listens") {
		t.Errorf("error %v", err)
	}
}

// Each database user may have 75 connections, which the default of 151 would
// not survive twice.
func TestMariaDBHasRoomForManyUsers(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	if conf := h.read(mariadbConf); !strings.Contains(conf, "\nmax_connections = 400\n") {
		t.Errorf("%s: %s", mariadbConf, conf)
	}
}

func TestRenderedFiles(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	golden(t, "panel.conf", []byte(h.read(panelConf)))
	golden(t, "fail2ban-jails.conf", []byte(h.read(jailConf)))
	golden(t, "sudoers", []byte(h.read(sudoersPath)))
	golden(t, "updates.conf", []byte(h.read(updatesConf)))
	golden(t, "sshd.conf", []byte(h.read(sshDropIn)))

	h = newHost(t)
	a := answers()
	a.Domain = ident.Domain{}
	h.mustSetup(a)
	golden(t, "panel-address.conf", []byte(h.read(panelConf)))
	if h.read(agentSetupPath)[0] != '{' || strings.Contains(h.read(agentSetupPath), "Domain") {
		t.Errorf("record: %s", h.read(agentSetupPath))
	}
}

const agentSetupPath = "/etc/simple-panel/setup.json"

// A server that install.sh has given the panel's repository also gets new
// versions of the panel by itself.
func TestPanelRepositoryIsUpdatedAutomatically(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	if got := h.read(updatesConf); strings.Contains(got, "simple-panel,") {
		t.Errorf("without the repository:\n%s", got)
	}
	h.write(panelSource, "# Managed by simple-panel; changes are overwritten.\n"+
		"Types: deb\nURIs: https://packages.example.com:8080/panel/\nSuites: stable\nComponents: main\n"+
		"Signed-By: /usr/share/keyrings/simple-panel-archive-keyring.asc\n")
	h.mustSetup(answers())
	want := "\t\"origin=simple-panel,codename=stable,site=packages.example.com\";\n"
	if got := h.read(updatesConf); !strings.Contains(got, want) || !strings.Contains(got, "site=nginx.org") {
		t.Errorf("no %s in:\n%s", want, got)
	}
	h.write(panelSource, "Types: deb\n")
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), panelSource) {
		t.Errorf("a source without an address: %v", err)
	}
}

func TestSetupUsesThePanelsUserForTheDatabase(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	i := slices.IndexFunc(h.Calls(), func(c sysruntest.Call) bool { return slices.Equal(c.Args, []string{"setup-link", "--first"}) })
	if i < 0 || *h.Calls()[i].As != (sysrun.Cred{UID: 990, GID: 990}) {
		t.Errorf("setup-link is call %d", i)
	}
}

func TestLockLastsAsLongAsTheProcess(t *testing.T) {
	lockPath = filepath.Join(t.TempDir(), "lock")
	if err := Lock(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runtime.GC() // closes files that nobody refers to
		time.Sleep(10 * time.Millisecond)
	}
	other, err := os.Open(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Error("another setup can start")
	}
}
