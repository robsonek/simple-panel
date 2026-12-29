package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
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

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/rpc"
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
	h.gateIs(false)
	if out := h.out.String(); strings.Contains(out, "User name:") || strings.Contains(out, "Password:") || !strings.Contains(out, "sudo simple-panel access allow ADDRESS") ||
		!strings.Contains(out, "Save this now, it is only shown once: the emergency password and the recovery key.") {
		t.Errorf("%s", out)
	}
	emergency := h.passwords["admin"]
	if !regexp.MustCompile(`^[A-Za-z0-9]{28}$`).MatchString(emergency) || !strings.Contains(h.out.String(), emergency) {
		t.Errorf("emergency password %q", emergency)
	}
	link := h.field("First account:")
	if link != "https://panel.example.com/setup/FIRSTTOKEN" {
		t.Errorf("link %s", link)
	}
	for _, want := range []string{"https://203.0.113.7/", "ssh admin@panel.example.com", "sudo simple-panel ssh confirm", "NAT", "[14/14]"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("no %q in the output", want)
		}
	}
	if got := h.field("Recovery key:"); got != recoveryKey {
		t.Errorf("recovery key %q", got)
	}
	if !strings.Contains(h.out.String(), " https://203.0.113.7/setup/FIRSTTOKEN\n") {
		t.Error("no link that works before the domain does")
	}
	for _, secret := range []string{emergency, "FIRSTTOKEN"} {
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
	asks := regexp.MustCompile(`^/usr/sbin/sshd -T( -C user=admin,\S+)?$|^/usr/bin/systemctl show |^/usr/bin/ssh .* true$|^/usr/sbin/ip6?tables -S ufw6?-user-input$|apt-get indextargets|^/usr/bin/apt-config dump$|^/usr/bin/sudo -n -l -U admin$|mariadb-admin ping$|^/usr/bin/(?:fail2ban-client (?:status|-d)|simple-panel ask-agent$)|dpkg-query|print-architecture|detect-virt|is-active|^/usr/sbin/ufw (show added|status verbose)$|visudo --check|^/usr/bin/apt-mark showauto |fsop read-tail|setup-link|simple-panel audit -- server.setup|^/test/`)
	for _, line := range h.lines()[calls:] {
		if !asks.MatchString(line) {
			t.Errorf("the second run changes something: %s", line)
		}
	}
	if out := h.out.String(); strings.Contains(out, "First account") || strings.Contains(out, "Emergency") || strings.Contains(out, recoveryKey) || strings.Contains(out, "Save this now") {
		t.Errorf("output of the second run:\n%s", out)
	}
	// The link has expired and nobody used it.
	h.accounts = nil
	h.mustSetup(answers())
	h.field("First account:")

	// A server that was set up before there were backups gets them, and their key.
	h.remove("/etc/simple-panel/backup")
	h.remove(backupConfig)
	h.newKey = "ANOTH-ERKEY-23456"
	h.fail["restart mariadb"] = "disk full"
	h.stop("mariadb.service")
	if err := h.setup(answers()); err == nil || strings.Contains(h.out.String(), h.newKey) {
		t.Errorf("a run that has failed: %v\n%s", err, h.out)
	}
	// The run that made the key could not show it, so the next one does, once.
	delete(h.fail, "restart mariadb")
	h.mustSetup(answers())
	if got := h.field("Recovery key:"); got != h.newKey || !strings.Contains(h.out.String(), "it is only shown once: the recovery key.") {
		t.Errorf("recovery key %q\n%s", got, h.out)
	}
	h.mustSetup(answers())
	if strings.Contains(h.out.String(), h.newKey) {
		t.Errorf("shown again:\n%s", h.out)
	}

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
				h.gateIs(false)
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
		for _, path := range []string{mariadbConf, apt.AutomaticConf, panelConf, panelCertificate, sshDropIn} {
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
	for _, command := range []string{"restart fail2ban", "restart mariadb", "reload ssh.service", "apt-config dump", "reload-or-restart nginx", "nginx -t"} {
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

// Without its new virtual host the panel may still be where it was, and the way there has to stay.
func TestTheFormerPortStaysUntilThePanelHasMoved(t *testing.T) {
	h := ready(t)
	h.rules = append(h.rules, "ufw allow 8443/tcp comment 'simple-panel: panel'\n")
	h.write(panelConf, "# of an earlier version\n")
	h.fail["nginx -t"] = "broken"
	if err := h.setup(answers()); err == nil || !strings.Contains(strings.Join(h.rules, ""), "simple-panel: panel") {
		t.Errorf("%v, rules %q", err, h.rules)
	}
	delete(h.fail, "nginx -t")
	h.mustSetup(answers())
	if strings.Contains(strings.Join(h.rules, ""), "8443") {
		t.Errorf("rules %q", h.rules)
	}
}

func TestTheRefusalOfThePanelCountsAsAnAnswer(t *testing.T) {
	refused := http.Header{api.FromHereHeader: {"refused"}}
	for _, c := range []struct {
		status int
		header http.Header
		want   int
	}{{403, refused, 200}, {403, nil, 403}, {401, nil, 401}, {200, nil, 200}, {503, refused, 503}} {
		if got := panelStatus(&http.Response{StatusCode: c.status, Header: c.header}); got != c.want {
			t.Errorf("%d %v: %d, want %d", c.status, c.header, got, c.want)
		}
	}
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
	if link := h.field("First account:"); link != "https://203.0.113.7/setup/FIRSTTOKEN" {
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
	h.field("First account:")
}

var errGone = errors.New("the terminal is gone")

type brokenTerminal struct{}

func (brokenTerminal) Write([]byte) (int, error) { return 0, errGone }

func TestPanelThatDoesNotAnswerFailsTheSetup(t *testing.T) {
	for name, c := range map[string]struct {
		gate     bool
		statuses func(string) int
	}{
		"the gate is open":     {true, func(string) int { return 200 }},
		"no panel":             {false, func(string) int { return 502 }},
		"it asks for password": {false, func(string) int { return 401 }},
	} {
		h := newHost(t)
		if c.gate {
			h.mustSetup(answers())
			h.withGate()
		}
		h.statuses = c.statuses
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
		"default deny incoming|--force enable"
	if got := strings.Join(rules, "|"); got != want {
		t.Errorf("ufw:\n%s\nwant\n%s", got, want)
	}
	if jails := h.read(jailConf); strings.Count(jails, "port = 2200,2222\n") != 1 {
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
	for name, at := range map[string]string{"while tools are installed": "/test/install ufw", "right before it is on": ufw + " allow 443/udp"} {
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
	mask := h.ran(systemctl + " mask --now php8.5-fpm.service")
	install := slices.IndexFunc(h.lines(), func(l string) bool { return strings.HasPrefix(l, "/test/install php8.5-fpm ") })
	if mask < 0 || install < mask {
		t.Errorf("mask is call %d, the installation %d", mask, install)
	}
}

// The PHP of the package reports its version as soon as it starts, and the repositories have
// other packages that the first steps can bring.
func TestPHPReportsNothingFromTheFirstPackageOn(t *testing.T) {
	const hosts, debian = "/etc/hosts", "127.0.0.1 localhost\n"
	h := newHost(t)
	h.write(hosts, debian)
	installed := false
	h.before = func(line string) {
		if strings.HasPrefix(line, "/test/") {
			installed = true
			if got := h.read(hosts); !strings.HasPrefix(got, "0.0.0.0 telemetry.sury.org # simple-panel: ") || !strings.HasSuffix(got, "\n"+debian) {
				t.Fatalf("before %s: %q", line, got)
			}
		}
	}
	h.mustSetup(answers())
	const said = "sudo simple-panel telemetry allow"
	if !installed || strings.Count(h.out.String(), said) != 1 {
		t.Errorf("installed: %v, output:\n%s", installed, h.out)
	}
	h.mustSetup(answers())
	if strings.Contains(h.out.String(), said) {
		t.Errorf("a later setup:\n%s", h.out)
	}
	h.write(hosts, debian)
	h.mustSetup(answers())
	if strings.Count(h.out.String(), said) != 1 {
		t.Errorf("a later setup that adds the line:\n%s", h.out)
	}

	// Root has allowed it. Neither the first setup nor a later one asks again.
	h = newHost(t)
	h.write(hosts, debian)
	h.write("/etc/simple-panel/telemetry-allowed", "")
	for range 2 {
		h.mustSetup(answers())
		if got := h.read(hosts); got != debian || strings.Contains(h.out.String(), "telemetry") {
			t.Errorf("allowed: %q\n%s", got, h.out)
		}
	}

	// A file that cannot be changed is worth a warning, and no more.
	h = newHost(t)
	h.write("/etc/hosts.real", debian)
	if err := os.Symlink("hosts.real", h.at(hosts)); err != nil {
		t.Fatal(err)
	}
	h.mustSetup(answers())
	if got := h.read(hosts); got != debian || !strings.Contains(h.out.String(), "Warning: PHP can report its version") {
		t.Errorf("a link: %q\n%s", got, h.out)
	}
}

// Version 0.1.0 has installed PHP 8.4, and this one begins with a later one. A server from then keeps
// what it has, or what the owner has made of it, and nobody reads that another one is installed.
func TestALaterSetupInstallsNoOtherPHP(t *testing.T) {
	for name, versions := range map[string][]string{"8.4 only": {"8.4"}, "others": {"8.2", "8.6"}, "none": nil} {
		h := newHost(t)
		h.mustSetup(answers())
		for name := range h.packages {
			if strings.HasPrefix(name, "php") {
				delete(h.packages, name)
			}
		}
		for _, v := range versions {
			version, err := ident.ParsePHPVersion(v)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range apt.PHPPackages(version) {
				h.packages[name] = "installed"
			}
			h.enabled["php"+v+"-fpm.service"], h.units["php"+v+"-fpm.service"] = "masked", "inactive"
		}
		before, done := maps.Clone(h.packages), len(h.lines())
		h.out.Reset()
		if err := h.setup(answers()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		ran := strings.Join(h.lines()[done:], "\n")
		if !maps.Equal(h.packages, before) || strings.Contains(ran, "php8.5") || strings.Contains(h.out.String(), "PHP 8.5") {
			t.Errorf("%s: packages %v, before %v\nran\n%s\n%s", name, h.packages, before, ran, h.out)
		}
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
	golden(t, "panel-open.conf", []byte(h.read(panelConf)))
	h.withGate()
	golden(t, "panel.conf", []byte(h.read(panelConf)))
	golden(t, "fail2ban-jails.conf", []byte(h.read(jailConf)))
	// Whoever mistypes a password must not lose the websites.
	if conf := h.read(jailConf); strings.Count(conf, "\n[") != 1 || strings.Count(conf, "\nport = 22\n") != 1 {
		t.Errorf("a jail closes something else than SSH:\n%s", conf)
	}
	golden(t, "sudoers", []byte(h.read(sudoersPath)))
	golden(t, "updates.conf", []byte(h.read(apt.AutomaticConf)))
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
	if got := h.read(apt.AutomaticConf); strings.Contains(got, "simple-panel,") {
		t.Errorf("without the repository:\n%s", got)
	}
	h.write(apt.PanelSource, "# Managed by simple-panel; changes are overwritten.\n"+
		"Types: deb\nURIs: https://packages.example.com:8080/panel/\nSuites: stable\nComponents: main\n"+
		"Signed-By: /usr/share/keyrings/simple-panel-archive-keyring.asc\n")
	h.mustSetup(answers())
	want := "\t\"origin=simple-panel,codename=stable,site=packages.example.com\";\n"
	if got := h.read(apt.AutomaticConf); !strings.Contains(got, want) || !strings.Contains(got, "site=nginx.org") {
		t.Errorf("no %s in:\n%s", want, got)
	}
	h.write(apt.PanelSource, "Types: deb\n")
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), apt.PanelSource) {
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

// The setup is also the way to check and repair a server that works. No step may rely on
// its files being right: the services can have stopped, and others can have changed what
// the files do.
func TestLaterSetupRepairsWhatIsBroken(t *testing.T) {
	const ready, except = "\nThe server is ready.\n", "\nThe server is ready, except for:\n"
	off := func(unit, state string) func(*host) {
		return func(h *host) { h.enabled[unit] = state; h.stop(unit) }
	}
	repaired := func(ok func(h *host) bool) func(*testing.T, *host, error) {
		return func(t *testing.T, h *host, err error) {
			if err != nil || !ok(h) || !strings.Contains(h.out.String(), ready) {
				t.Errorf("repaired %v, error %v\n%s", ok(h), err, h.out)
			}
		}
	}
	runs := func(unit string) func(*testing.T, *host, error) {
		return repaired(func(h *host) bool { return h.active(unit) == "active" && h.enabled[unit] == "" })
	}
	named := func(parts ...string) func(*testing.T, *host, error) {
		return func(t *testing.T, h *host, err error) {
			for _, part := range parts {
				if err == nil || !strings.Contains(err.Error(), part) || strings.Contains(h.out.String(), "The server is ready") {
					t.Errorf("no %q in %v\n%s", part, err, h.out)
				}
			}
		}
	}
	left := func(unit string, parts ...string) func(*testing.T, *host, error) {
		return func(t *testing.T, h *host, err error) {
			if err != nil || h.enabled[unit] == "" || !strings.Contains(h.out.String(), except) {
				t.Errorf("error %v, state %q\n%s", err, h.enabled[unit], h.out)
			}
			for _, part := range parts {
				if !strings.Contains(h.out.String(), part) {
					t.Errorf("no %q in\n%s", part, h.out)
				}
			}
		}
	}
	// kept is for what the owner has changed: it stays, the other steps still come, and the
	// end names it.
	kept := func(ok func(h *host) bool, parts ...string) func(*testing.T, *host, error) {
		return func(t *testing.T, h *host, err error) {
			if err != nil || !ok(h) || !strings.Contains(h.out.String(), except) {
				t.Errorf("kept %v, error %v\n%s", ok(h), err, h.out)
			}
			for _, part := range parts {
				if !strings.Contains(h.out.String(), part) {
					t.Errorf("no %q in\n%s", part, h.out)
				}
			}
		}
	}
	has := func(path, text string) func(*host) bool {
		return func(h *host) bool { return h.optional(path) == text }
	}
	const askFirst, damaged = "admin ALL=(ALL:ALL) ALL\n", "admin ALL=damaged"
	mode := func(path string, mode os.FileMode) func(*host) bool {
		return func(h *host) bool { info, err := os.Stat(h.at(path)); return err == nil && info.Mode() == mode }
	}

	for name, tt := range map[string]struct {
		breaks func(h *host)
		check  func(t *testing.T, h *host, err error)
	}{
		// Repositories and packages.
		"a repository is gone":   {func(h *host) { h.lostRepos = []string{"mariadb"} }, named("apt does not use the repository of mariadb")},
		"a tool was removed":     {func(h *host) { h.packages["restic"] = "config-files" }, repaired(func(h *host) bool { return h.packages["restic"] == "installed" })},
		"a tool is half there":   {func(h *host) { h.packages["certbot"] = "half-configured" }, repaired(func(h *host) bool { return h.packages["certbot"] == "installed" })},
		"cron does not run":      {func(h *host) { h.stop("cron.service") }, runs("cron.service")},
		"cron is off on purpose": {off("cron.service", "disabled"), left("cron.service", "no cron job runs", "systemctl enable --now cron.service")},

		// The firewall.
		"the firewall is off":        {func(h *host) { h.filtering = false }, repaired(func(h *host) bool { return h.filtering })},
		"it is off after a restart":  {func(h *host) { h.write("/etc/ufw/ufw.conf", "ENABLED=no\n") }, repaired(func(h *host) bool { return h.read("/etc/ufw/ufw.conf") == "ENABLED=yes\n" })},
		"it lets everybody in":       {func(h *host) { h.allows = true }, repaired(func(h *host) bool { return !h.allows })},
		"the owner refuses the rest": {func(h *host) { h.rejects = true }, repaired(func(h *host) bool { return h.rejects })},
		"the owner closes a port": {func(h *host) {
			h.rules = append([]string{"ufw deny 80/tcp\n"}, slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 80/tcp") })...)
			h.stop("simple-panel.service")
		}, kept(func(h *host) bool {
			return h.rules[0] == "ufw deny 80/tcp\n" && h.active("simple-panel.service") == "active"
		}, `the firewall rule "ufw deny 80/tcp" closes port 80/tcp`)},
		"the server has less memory": {func(h *host) { h.write("/proc/meminfo", "MemTotal: 1015000 kB\n") }, kept(func(*host) bool { return true }, "2 GB of memory")},
		"a rule is missing": {func(h *host) {
			h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 443/tcp") })
		}, repaired(func(h *host) bool {
			return slices.Contains(h.rules, "ufw allow 443/tcp comment 'simple-panel: websites'\n")
		})},
		"the port of an earlier version is open": {func(h *host) {
			h.rules = append(h.rules, "ufw allow 8443/tcp comment 'simple-panel: panel'\n", "ufw allow 8443/tcp comment 'mine'\n")
		}, repaired(func(h *host) bool {
			all := strings.Join(h.rules, "")
			return !strings.Contains(all, "simple-panel: panel") && strings.Contains(all, "8443/tcp comment 'mine'")
		})},
		"the panel is still at the port of an earlier version": {func(h *host) {
			h.rules = append(h.rules, "ufw allow 8443/tcp comment 'simple-panel: panel'\n")
			h.listen("00000000:20FB", "nginx", 4711)
		}, kept(func(h *host) bool { return strings.Contains(strings.Join(h.rules, ""), "simple-panel: panel") }, "still opens port 8443", "because nginx listens there")},
		"a rule is only in the file": {func(h *host) { h.unloaded = map[string]bool{"ufw allow 443/tcp": true} }, repaired(func(h *host) bool { return len(h.unloaded) == 0 })},
		"the kernel refuses a rule":  {func(h *host) { h.unloaded, h.deadRules = map[string]bool{"ufw allow 443/tcp": true}, true }, named("port 443/tcp is open in the files of the firewall and closed in the kernel for IPv4")},
		"ufw.service is disabled":    {func(h *host) { h.enabled["ufw.service"] = "disabled" }, left("ufw.service", "every port is open after the next start")},

		// The administrator.
		"sudo was taken away": {func(h *host) { h.remove(sudoersPath) }, kept(has(sudoersPath, ""), "the administrator admin cannot use sudo", "NOPASSWD: ALL' >/etc/sudoers.d/simple-panel")},
		"sudo asks for a password": {func(h *host) {
			h.remove(sudoersPath)
			h.write(sudoersPath, askFirst)
			os.Chmod(h.at(sudoersPath), 0o440)
		}, kept(has(sudoersPath, askFirst), "without a password")},
		"a later file asks for it": {func(h *host) { h.write("/etc/sudoers.d/zz-mine", askFirst) }, kept(has("/etc/sudoers.d/zz-mine", askFirst), "without a password")},
		"sudo cannot read it":      {func(h *host) { h.remove(sudoersPath); h.write(sudoersPath, damaged) }, repaired(func(h *host) bool { return strings.Contains(h.read(sudoersPath), "NOPASSWD") })},
		"sudo ignores it":          {func(h *host) { os.Chmod(h.at(sudoersPath), 0o666) }, repaired(mode(sudoersPath, 0o440))},
		"his keys are gone": {func(h *host) { h.write("/home/admin/.ssh/authorized_keys", "# none\n") }, func(t *testing.T, h *host, err error) {
			if err != nil || !strings.Contains(h.out.String(), "sshd finds no key of admin in /home/admin/.ssh/authorized_keys") || strings.Contains(h.read("/home/admin/.ssh/authorized_keys"), "ssh-") {
				t.Errorf("%v\n%s", err, h.out)
			}
		}},
		"his account is gone": {func(h *host) {
			h.write("/etc/passwd", strings.Replace(h.read("/etc/passwd"), "admin:x:1000", "other:x:1000", 1))
			h.stop("simple-panel.service")
		}, kept(func(h *host) bool { return h.active("simple-panel.service") == "active" }, "the administrator admin does not exist any more")},

		// SSH.
		"sshd has older files": {func(h *host) { h.sshRead = time.Now().Add(-time.Hour) }, repaired(func(h *host) bool { return h.sshRead.IsZero() })},
		"a file of tomorrow": {func(h *host) {
			h.sshRead = time.Now().Add(-time.Hour)
			tomorrow := time.Now().Add(24 * time.Hour)
			h.touchSSH(tomorrow)
		}, repaired(func(h *host) bool { return !h.sshRead.IsZero() })},
		"no ExposeAuthInfo":       {func(h *host) { h.write("/etc/ssh/sshd_config.d/00-a.conf", "ExposeAuthInfo no\n") }, kept(func(*host) bool { return true }, "turns ExposeAuthInfo off")},
		"ssh.service is disabled": {func(h *host) { h.enabled[sshService] = "disabled" }, left(sshService, "nobody can log in over SSH after the next start")},

		// Updates.
		"a timer does not run":       {func(h *host) { h.stop("apt-daily-upgrade.timer") }, runs("apt-daily-upgrade.timer")},
		"a timer is off on purpose":  {off("apt-daily.timer", "masked"), left("apt-daily.timer", "does not look for security updates", "systemctl unmask apt-daily.timer && systemctl enable --now apt-daily.timer")},
		"another file stops updates": {func(h *host) { h.upgrades = "0" }, kept(func(*host) bool { return true }, "there are no automatic security updates", "APT::Periodic::Unattended-Upgrade")},
		"updates every second day":   {func(h *host) { h.upgrades = "2" }, repaired(func(*host) bool { return true })},
		"updates always":             {func(h *host) { h.upgrades = "always" }, repaired(func(*host) bool { return true })},
		"security updates are left out": {func(h *host) { h.noDebian = true },
			kept(func(*host) bool { return true }, "the security updates of Debian are not installed by themselves", "Origins-Pattern")},
		"updates wait for somebody": {func(h *host) { h.write(apt.ManualPath, string(apt.RenderManual([]string{"nginx"}))) },
			kept(func(h *host) bool {
				return !strings.Contains(h.read(apt.AutomaticConf), "origin=nginx") && strings.Contains(h.read(apt.AutomaticConf), "origin=MariaDB")
			},
				"automatic updates from the repositories of nginx are turned off, so security updates wait as well, until somebody installs them", "on the page Server")},
		"another file has updates installed nevertheless": {func(h *host) {
			h.write(apt.ManualPath, string(apt.RenderManual([]string{"nginx"})))
			h.write("/etc/apt/apt.conf.d/99mine", "Unattended-Upgrade::Origins-Pattern {\n\"origin=nginx\";\n};\n")
		}, kept(func(h *host) bool { return h.read("/etc/apt/apt.conf.d/99mine") != "" }, "automatic updates from the repositories of nginx are turned off in the panel, but go on", "origin=nginx")},

		"a site has Redis": {func(h *host) { h.write(apt.RedisSource, "x\n") }, repaired(func(h *host) bool {
			asked := slices.ContainsFunc(h.Calls(), func(c sysruntest.Call) bool {
				return c.Path == "/test/add-repository" && slices.Equal(c.Args, []string{"redis"})
			})
			return asked && strings.Contains(h.read(apt.AutomaticConf), "origin=packages.redis.io")
		})},
		"half of the repository of Redis is left": {func(h *host) { h.write(apt.RedisPreferences, "x\n") }, repaired(func(h *host) bool {
			return strings.Contains(h.read(apt.AutomaticConf), "origin=packages.redis.io")
		})},
		"the repository of Redis does not work": {func(h *host) {
			h.write(apt.RedisSource, "x\n")
			h.fail["add-repository redis"] = "no answer"
			h.stop("nginx.service")
		}, repaired(func(h *host) bool {
			return h.active("nginx.service") == "active" && strings.Contains(h.out.String(), "Warning: the package repository of Redis cannot be used")
		})},

		// The servers.
		"nginx does not run":            {func(h *host) { h.stop("nginx.service") }, runs("nginx.service")},
		"nginx is masked":               {off("nginx.service", "masked"), runs("nginx.service")},
		"PHP of the package is allowed": {func(h *host) { h.enabled["php8.5-fpm.service"] = "enabled"; delete(h.units, "php8.5-fpm.service") }, repaired(func(h *host) bool { return h.enabled["php8.5-fpm.service"] == "masked" })},
		"PHP is half there":             {func(h *host) { h.packages["php8.5-gd"] = "unpacked" }, repaired(func(h *host) bool { return h.packages["php8.5-gd"] == "installed" })},
		"MariaDB does not run":          {func(h *host) { h.stop("mariadb.service") }, runs("mariadb.service")},
		"MariaDB is off on purpose":     {off("mariadb.service", "masked"), left("mariadb.service", "sites have no database")},
		"MariaDB listens everywhere": {func(h *host) {
			h.listen("00000000:0CEA", "mariadbd", 900)
			h.stop("simple-panel.service")
			h.stop("fail2ban.service")
		}, kept(func(h *host) bool {
			return h.active("simple-panel.service") == "active" && h.active("fail2ban.service") == "active"
		}, "MariaDB listens at more than 127.0.0.1")},
		"MariaDB does not start": {func(h *host) {
			h.stop("mariadb.service")
			h.fail["restart mariadb"] = "disk full"
			h.stop("simple-panel.service")
		}, func(t *testing.T, h *host, err error) {
			named("step 10 of 14", "disk full", "sites have no database")(t, h, err)
			if h.active("simple-panel.service") != "active" {
				t.Error("the steps after it did not come")
			}
		}},

		// Backups.
		"no backups by themselves":   {func(h *host) { h.stop("simple-panel-backup.timer") }, runs("simple-panel-backup.timer")},
		"backups are off on purpose": {off("simple-panel-backup.timer", "disabled"), left("simple-panel-backup.timer", "no site is backed up by itself", "systemctl enable --now simple-panel-backup.timer")},
		"the backups are gone": {func(h *host) { h.remove(backupConfig) }, kept(func(h *host) bool { return h.read(backupConfig) == "a repository" },
			"there were no backups any more in /var/backups/simple-panel", "a disk that is not mounted")},
		"the backups are damaged": {func(h *host) { h.write(backupConfig, "x"); h.stop("simple-panel.service") }, func(t *testing.T, h *host, err error) {
			named("the backups on this server cannot be used", "the config file is damaged")(t, h, err)
			if h.active("simple-panel.service") != "active" {
				t.Error("the steps after it did not come")
			}
		}},

		// The notifications, which only some servers have.
		"no mails": {func(h *host) { h.write(notify.SettingsPath, "{}"); h.stop(notify.Timer) }, runs(notify.Timer)},
		"mails are off on purpose": {func(h *host) { h.write(notify.SettingsPath, "{}"); off(notify.Timer, "disabled")(h) },
			left(notify.Timer, "no mail comes about problems", "systemctl enable --now "+notify.Timer)},
		"nobody wants mails": {func(h *host) { h.stop(notify.Timer) }, func(t *testing.T, h *host, err error) {
			if err != nil || h.active(notify.Timer) == "active" || strings.Contains(h.out.String(), notify.Timer) {
				t.Errorf("%v\n%s", err, h.out)
			}
		}},

		// The panel.
		"the panel does not run": {func(h *host) { h.stop("simple-panel.service") }, runs("simple-panel.service")},
		"its socket is disabled": {off("simple-panel.socket", "disabled"), runs("simple-panel.socket")},
		"no rules for the network": {func(h *host) {
			h.noNetwork = "the rules for what sites reach in the network could not be brought up to date: no"
			h.stop("simple-panel-network.service") // which is no news then
		}, func(t *testing.T, h *host, err error) {
			if err != nil || !strings.Contains(h.out.String(), except) || !strings.Contains(h.out.String(), "could not be brought up to date: no") || strings.Contains(h.out.String(), "simple-panel-network") {
				t.Errorf("%v\n%s", err, h.out)
			}
		}},
		"the rules are not loaded":     {func(h *host) { h.stop("simple-panel-network.service") }, runs("simple-panel-network.service")},
		"the guard has not run":        {func(h *host) { h.stop("simple-panel-guard.service") }, runs("simple-panel-guard.service")},
		"the guard is off on purpose":  {off("simple-panel-guard.service", "masked"), left("simple-panel-guard.service", "sites run for a moment", "systemctl unmask simple-panel-guard.service && systemctl enable --now simple-panel-guard.service")},
		"the agent does not run":       {func(h *host) { h.stop("simple-panel-agent.service") }, runs("simple-panel-agent.service")},
		"the agent is masked":          {off("simple-panel-agent.service", "masked"), runs("simple-panel-agent.service")},
		"the panel fails all the time": {func(h *host) { h.broken = "simple-panel.service" }, named("the panel answers nginx with status 502 instead of 200")},
		"the agent fails all the time": {func(h *host) { h.crashing = "simple-panel-agent.service" }, named("the agent does not answer the panel", "simple-panel-agent.service fails and is started again all the time")},
		"MariaDB fails all the time":   {func(h *host) { h.crashing = "mariadb.service" }, named("mariadb.service fails and is started again all the time")},
		"its certificate is a link": {func(h *host) {
			h.write("/etc/ssl/mine.pem", h.read(panelCertificate))
			h.remove(panelCertificate)
			if err := os.Symlink(h.at("/etc/ssl/mine.pem"), h.at(panelCertificate)); err != nil {
				h.t.Fatal(err)
			}
		}, kept(func(h *host) bool {
			info, err := os.Lstat(h.at(panelCertificate))
			return err == nil && !info.Mode().IsRegular()
		}, "is not a file of the setup but a link")},
		"another kind of password": {func(h *host) {
			h.withGate()
			h.write(gatePasswords, "bob:$2y$05$x\n"+h.read(gatePasswords))
			h.statuses = func(string) int { return 401 }
		}, repaired(func(h *host) bool { return strings.HasPrefix(h.read(gatePasswords), "bob:$2y$05$x\n") })},
		"its virtual host was changed": {func(h *host) { h.write(panelConf, "# mine\n") }, repaired(func(h *host) bool { return strings.Contains(h.read(panelConf), "listen 443 ssl") })},
		"its certificate is readable":  {func(h *host) { os.Chmod(h.at(panelCertificate), 0o644) }, repaired(mode(panelCertificate, 0o600))},
		// nginx refuses everything then, also in the step before.
		"its virtual host is broken":   {func(h *host) { h.write(panelConf, "server {\n"); h.strict = true }, repaired(func(h *host) bool { return strings.Contains(h.loaded["nginx.service"], "listen 443 ssl") })},
		"nginx cannot load it":         {func(h *host) { h.remove(panelCertificate); h.strict = true }, repaired(mode(panelCertificate, 0o600))},
		"its certificate is gone":      {func(h *host) { h.remove(panelCertificate) }, repaired(mode(panelCertificate, 0o600))},
		"the password file is private": {func(h *host) { h.withGate(); os.Chmod(h.at(gatePasswords), 0o600) }, repaired(mode(gatePasswords, 0o640))},
		"the password file is gone": {func(h *host) { h.withGate(); h.remove(gatePasswords) }, func(t *testing.T, h *host, err error) {
			if err != nil || h.read(gatePasswords) != "panel:"+sha512crypt(h.field("Password:"))+"\n" || !strings.Contains(h.out.String(), "This is a new one") {
				t.Errorf("%v\n%s", err, h.out)
			}
		}},

		// fail2ban.
		"fail2ban does not run":      {func(h *host) { h.stop("fail2ban.service") }, runs("fail2ban.service")},
		"a jail is missing":          {func(h *host) { h.jails = []string{"sshd"} }, repaired(func(h *host) bool { return h.jails == nil })},
		"a jail is off on purpose":   {func(h *host) { h.jailsOff = []string{"sshd"}; h.stop("fail2ban.service") }, kept(func(h *host) bool { return h.active("fail2ban.service") == "active" }, "the jail sshd of fail2ban is turned off", "jail.local")},
		"fail2ban is off on purpose": {off("fail2ban.service", "disabled"), left("fail2ban.service", "nobody is blocked who guesses passwords", "systemctl enable --now fail2ban.service")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.mustSetup(answers())
			h.accounts = []string{"admin"}
			tt.breaks(h)
			tt.check(t, h, h.setup(answers()))
		})
	}
}

// The refresh of the panel restarts services after an upgrade of packages, which can meet the
// last look of a setup.
func TestSetupWaitsForAServiceThatIsBeingRestarted(t *testing.T) {
	for _, unit := range []string{"nginx.service", "mariadb.service"} {
		h := newHost(t)
		h.mustSetup(answers())
		looked := 0
		h.before = func(line string) {
			switch {
			case strings.Contains(line, "indextargets") && looked == 0:
				looked = 1
			case looked == 1 && strings.Contains(line, " show ") && strings.HasSuffix(line, " "+unit):
				looked, h.units[unit] = 2, "deactivating"
			case looked == 2 && strings.Contains(line, " show ") && strings.HasSuffix(line, " "+unit):
				looked, h.units[unit] = 3, "active"
			}
		}
		if err := h.setup(answers()); err != nil || looked != 3 {
			t.Errorf("%s: looked %d times: %v", unit, looked, err)
		}
	}
}

// apt can bring these back at any time, and then the rules of ufw are gone at the next
// start or stop of the service.
func TestAnotherFirewallStopsALaterSetup(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.units["nftables.service"], h.enabled["nftables.service"] = "active", "enabled"
	before := h.snapshot()
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "systemctl disable --now nftables.service && ufw reload") {
		t.Errorf("%v", err)
	}
	if !maps.Equal(before, h.snapshot()) {
		t.Error("something was changed")
	}
}

// ufw writes a rule to its files and then gives it to the kernel. A setup that is ended in
// between must not make the next one believe that the port is open.
func TestInterruptedRuleOfTheFirewall(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	const text = "ufw allow 2222/tcp"
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 22\nPort 2222\n")
	h.before = func(line string) {
		if strings.HasPrefix(line, "/usr/sbin/"+text) {
			h.rules = append(h.rules, text+" comment 'simple-panel: SSH'\n")
			h.unloaded = map[string]bool{text: true}
			panic(killed{})
		}
	}
	func() {
		defer func() {
			if recover() != (killed{}) {
				t.Fatal("ufw was not ended")
			}
		}()
		h.setup(answers())
	}()
	h.before = nil
	// It refuses, because sshd still listens at port 22 only, and says what to do.
	err := h.setup(answers())
	if err == nil || !strings.Contains(err.Error(), "All these ports are open in the firewall") || len(h.unloaded) > 0 {
		t.Errorf("%v, only in the files: %v", err, h.unloaded)
	}
	// Without the reload it would be a lie.
	h.unloaded, h.deadRules = map[string]bool{text: true}, true
	if err := h.setup(answers()); err == nil || strings.Contains(err.Error(), "All these ports are open") || !strings.Contains(err.Error(), "port 2222/tcp is open in the files of the firewall and closed in the kernel") {
		t.Errorf("%v", err)
	}
}

// Behind NAT without IPv4, or before the network is up.
func TestWithoutADefaultRoute(t *testing.T) {
	h := newHost(t)
	a := answers()
	a.Domain = ident.Domain{}
	h.mustSetup(a)
	h.accounts = []string{"bob"}
	h.start(h.root)
	h.address = func() (netip.Addr, error) { return netip.Addr{}, errors.New("no route") }
	if err := errors.Join(h.Check(t.Context()), h.Setup.Run(t.Context(), a)); err != nil || !strings.Contains(h.out.String(), "https://ADDRESS/") || !strings.Contains(h.out.String(), "it has no default route now") {
		t.Errorf("%v\n%s", err, h.out)
	}
	if err := h.ResetUser(t.Context(), "bob"); err != nil || !strings.Contains(h.out.String(), "https://ADDRESS/setup/RESETTOKEN") {
		t.Errorf("%v\n%s", err, h.out)
	}
}

func TestSummaryHasTheAddressForSSHAsWell(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	if out := h.out.String(); !strings.Contains(out, "  Administrator: ssh admin@panel.example.com\n                 ssh admin@203.0.113.7\n") {
		t.Errorf("%s", out)
	}
}

// The daily upgrade can restart systemd at any moment.
func TestSystemdStartsAgainMeanwhile(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.stop("fail2ban.service")
	const restart = "restart fail2ban.service"
	h.fail[restart] = "D-Bus connection terminated while waiting for jobs."
	tries := 0
	h.before = func(line string) {
		if strings.HasSuffix(line, restart) {
			if tries++; tries == 2 {
				delete(h.fail, restart)
			}
		}
	}
	if err := h.setup(answers()); err != nil || tries != 2 {
		t.Errorf("%v after %d tries", err, tries)
	}
}

// ufw does a change in several steps, and one that is killed in between can leave the
// firewall off or every port closed. The end of the context must not do that, and the note
// is there until the change is done.
func TestChangesOfTheFirewallAreNotCutOff(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.start(h.root)
	if err := h.load(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // the imitation runs nothing with a context that has ended
	h.before = func(line string) {
		if strings.HasPrefix(line, ufw+" reload") {
			if !strings.Contains(h.read(agentSetupPath), firewallPart) {
				t.Error("there is no note while ufw works")
			}
		}
	}
	if err := h.changeFirewall(ctx, "reload"); err != nil {
		t.Errorf("it was cut off: %v", err)
	}
	if strings.Contains(h.read(agentSetupPath), firewallPart) {
		t.Error("the note is left")
	}
	// Every other call only reads.
	for _, name := range must(filepath.Glob("*.go")) {
		data := string(must(os.ReadFile(name)))
		for _, m := range regexp.MustCompile(`ctx, ufw, ("\w+"|\S+)`).FindAllStringSubmatch(data, -1) {
			if !strings.HasSuffix(name, "_test.go") && m[1] != `"status"` && m[1] != `"show"` {
				t.Errorf("%s runs ufw %s without changeFirewall", name, m[1])
			}
		}
	}
}

// Killed in the middle of a reload, ufw has turned itself off, also for the next start.
func TestInterruptedReloadOfTheFirewall(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.start(h.root)
	if err := errors.Join(h.load(), h.mark(firewallPart)); err != nil {
		t.Fatal(err)
	}
	h.filtering = false
	h.write("/etc/ufw/ufw.conf", "ENABLED=no\n")
	h.mustSetup(answers())
	if !h.filtering || h.read("/etc/ufw/ufw.conf") != "ENABLED=yes\n" || strings.Contains(h.read(agentSetupPath), firewallPart) {
		t.Errorf("on %v, %q", h.filtering, h.read(agentSetupPath))
	}
}

// Leaving SSH closed is the decision of the owner only while the firewall is on. If it is
// off, he may have turned it off to get in again.
func TestLaterSetupTurnsOnNoFirewallThatClosesSSH(t *testing.T) {
	const deny = "ufw deny 22/tcp\n"
	const named = `the firewall rule "ufw deny 22/tcp" closes port 22/tcp for IPv4, which this server needs; to remove it, run: ufw delete deny 22/tcp`
	for name, tt := range map[string]struct {
		on     bool
		conf   string // whether it is on after the next start
		client string // who is connected
		says   string // part of the error, "" if there is none
	}{
		"off":                      {false, "ENABLED=no\n", "", "the firewall is off, and the setup leaves it off"},
		"off, somebody connected":  {false, "ENABLED=no\n", "198.51.100.9", "the firewall is off, and the setup leaves it off"},
		"off after the next start": {true, "ENABLED=no\n", "", "the firewall is off after the next start of the system, and the setup leaves it off"},
		"on":                       {true, "ENABLED=yes\n", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := ready(t)
			h.accounts = []string{"admin"}
			h.rules = append([]string{deny}, slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 22/tcp") })...)
			h.filtering = tt.on
			h.write("/etc/ufw/ufw.conf", tt.conf)
			h.stop("simple-panel.service")
			if tt.client != "" {
				h.inSession(tt.client, 22)
			}
			same := func() bool {
				return h.filtering == tt.on && h.read("/etc/ufw/ufw.conf") == tt.conf && slices.Contains(h.rules, deny)
			}
			err := h.setup(answers())
			end := h.out.String()
			if err != nil {
				end = err.Error()
			}
			if (err == nil) != (tt.says == "") || !strings.Contains(end, tt.says) || strings.Count(end, named) != 1 || strings.Contains(end, "\n  - the firewall is off") {
				t.Errorf("%v\n%s", err, h.out)
			}
			if !same() || strings.Contains(h.out.String(), "Turning on the firewall") {
				t.Errorf("on %v, %q, rules %q\n%s", h.filtering, h.read("/etc/ufw/ufw.conf"), h.rules, h.out)
			}
			if h.active("simple-panel.service") != "active" {
				t.Error("the steps after it did not come")
			}

			// The command does not touch the firewall either, and refuses only if that is on.
			h.start(h.root)
			err = h.ConfirmSSH(t.Context(), session())
			if tt.on && (err == nil || !strings.Contains(err.Error(), named)) || !tt.on && err != nil || !same() {
				t.Errorf("ssh confirm: %v, on %v, rules %q", err, h.filtering, h.rules)
			}

			// The advice leads on.
			h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return r == deny })
			if err := h.setup(answers()); err != nil || !h.filtering || h.read("/etc/ufw/ufw.conf") != "ENABLED=yes\n" || !slices.Contains(h.rules, "ufw allow 22/tcp comment 'simple-panel: SSH'\n") {
				t.Errorf("without the rule: %v, on %v, rules %q", err, h.filtering, h.rules)
			}
		})
	}
}

// A rule that only may close SSH is reason enough to leave the firewall off.
func TestLaterSetupTurnsTheFirewallOnOnlyIfSSHCertainlyStaysOpen(t *testing.T) {
	const stranger = "ufw deny from 203.0.113.0/24"
	for _, tt := range []struct {
		rules  string // about SSH, in this order
		client string // who is connected, "" if nobody is
		on     bool
		says   string // part of the error if it stays off
	}{
		// Everybody gets in, at the latest when the setup has opened the port.
		{"", "", true, ""},
		{"ufw allow 22/tcp", "", true, ""},
		{"ufw limit 22", "", true, ""},
		{"ufw allow 20:30/tcp", "", true, ""},
		{"ufw allow OpenSSH", "", true, ""},
		{"ufw deny 2200:2300/tcp", "", true, ""},
		{"ufw deny 'Nginx Full'", "", true, ""},
		// An application.
		{"ufw deny OpenSSH", "", false, "run: ufw delete deny OpenSSH"},
		{"ufw reject OpenSSH", "", false, "run: ufw delete reject OpenSSH"},
		{"ufw deny OpenSSH", office, false, "run: ufw delete deny OpenSSH"},
		{"ufw deny OpenSSH\nufw allow 22/tcp", office, false, "ufw prepend allow from " + office},
		{"ufw deny 'My SSH'", "", false, "run: ufw delete deny 'My SSH'"},
		{"ufw deny OpenSSH\nufw allow 22/tcp", "", false, "run: ufw delete deny OpenSSH"},
		{"ufw allow 22/tcp\nufw deny OpenSSH", "", true, ""},
		// An interface.
		{"ufw deny in on eth0 to any port 22", "", false, "run: ufw delete deny in on eth0 to any port 22"},
		{"ufw deny in on eth0", office, false, "may not let that address in"},
		{"ufw allow 22/tcp\nufw deny in on eth0", "", true, ""},
		{"ufw allow in on wg0 to any port 22", "", false, "run: ufw allow 22/tcp"},
		// A range, and everything.
		{"ufw deny 20:30/tcp", "", false, "run: ufw delete deny 20:30/tcp"},
		{"ufw allow 22/tcp\nufw deny 20:30/tcp", "", true, ""},
		{"ufw deny to any", "", false, "run: ufw delete deny to any"},
		// Some addresses.
		{stranger, "", false, "If you can log in with them, run: ufw enable. To look"}, // and not to remove it
		{stranger + "\nufw deny in on eth0", "", false, "run: ufw delete deny in on eth0"},
		{stranger + "\n" + strings.TrimSpace(officeRule), "", false, "run: ufw allow 22/tcp"},
		{stranger, office, true, ""},
		{stranger, "203.0.113.9", false, "do not let that address in"},
		{"ufw allow 22/tcp\n" + stranger, "", true, ""},
		{strings.TrimSpace(officeRule), "", false, "run: ufw allow 22/tcp"},
		{strings.TrimSpace(officeRule), office, true, ""},
		{strings.TrimSpace(officeRule), home, false, "do not let that address in"},
		{officeRule + "ufw deny 22", "", false, "run: ufw delete deny 22"},
		{officeRule + "ufw deny 22", office, true, ""},
	} {
		t.Run(tt.rules+" "+tt.client, func(t *testing.T) {
			t.Parallel()
			h := ready(t)
			h.accounts = []string{"admin"}
			h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 22/tcp") })
			var mine []string
			for rule := range strings.Lines(tt.rules) {
				mine = append(mine, strings.TrimSpace(rule)+"\n")
			}
			h.rules = append(slices.Clone(mine), h.rules...)
			h.filtering = false
			h.write("/etc/ufw/ufw.conf", "ENABLED=no\n")
			h.stop("simple-panel.service")
			if tt.client != "" {
				h.inSession(tt.client, 22)
			}
			err := h.setup(answers())
			if h.filtering != tt.on || (h.read("/etc/ufw/ufw.conf") == "ENABLED=yes\n") != tt.on || (err == nil) != tt.on {
				t.Errorf("on %v, %v", h.filtering, err)
			}
			if h.active("simple-panel.service") != "active" {
				t.Error("the steps after it did not come")
			}
			for _, rule := range mine {
				if !slices.Contains(h.rules, rule) {
					t.Errorf("%q is gone: %q", rule, h.rules)
				}
			}
			if !tt.on && err != nil {
				rule, _, _ := strings.Cut(tt.rules, "\n")
				for _, want := range []string{"the firewall is off, and the setup leaves it off", rule, "ufw show added", "ufw status numbered", tt.says} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("no %q in %v", want, err)
					}
				}
				if strings.Contains(err.Error(), "delete deny from") {
					t.Errorf("advises to let an attacker in: %v", err)
				}
				if strings.Contains(err.Error(), "\n  - the firewall is off") {
					t.Errorf("said again: %v", err)
				}
			}

			// If the owner turns it on, that is his decision.
			if !tt.on && tt.client == "" {
				h.filtering = true
				h.write("/etc/ufw/ufw.conf", "ENABLED=yes\n")
				if err := h.setup(answers()); err != nil || !h.filtering {
					t.Errorf("already on: %v", err)
				}
			}
		})
	}
}

func TestEveryChangeOfTheOwnerIsNamedOnce(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.rules = append([]string{"ufw deny 80/tcp\n"}, slices.DeleteFunc(h.rules, func(r string) bool { return strings.Contains(r, " 80/tcp") })...)
	if err := h.setup(answers()); err != nil || strings.Count(h.out.String(), "ufw delete deny 80/tcp") != 1 {
		t.Errorf("%v\n%s", err, h.out)
	}
}

func TestRefusalOfALaterSetupTellsReasonsFromChanges(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.write("/proc/meminfo", "MemTotal: 1015000 kB\n")
	h.units["nftables.service"] = "active"
	err := h.setup(answers())
	if err == nil {
		t.Fatal("it goes on")
	}
	reasons, changes, _ := strings.Cut(err.Error(), "\nSomebody has also changed this, which the setup leaves as it is:\n")
	if !strings.Contains(reasons, "nftables.service loads") || strings.Contains(reasons, "2 GB") || !strings.Contains(changes, "2 GB of memory") || strings.Contains(changes, "nftables") {
		t.Errorf("%v", err)
	}
}

// The last step makes a new one only if everything else is right.
func TestMissingPasswordIsNamedBesidesOtherProblems(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.withGate()
	h.remove(gatePasswords)
	h.stop("mariadb.service")
	h.fail["restart mariadb"] = "disk full"
	err := h.setup(answers())
	if err == nil || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), "simple-panel access reset") {
		t.Errorf("%v", err)
	}
}

// Only what these change about SSH is left alone then. The rest of the server is still
// checked and repaired.
func TestLaterSetupLeavesAnSSHServerAloneThatItDoesNotKnow(t *testing.T) {
	const except = "\nThe server is ready, except for:\n"
	for name, tt := range map[string]struct {
		change func(h *host)
		says   []string
	}{
		"options": {func(h *host) { h.write("/etc/default/ssh", "SSHD_OPTS=\"-p 2200\"\n") }, []string{"starts sshd with the options"}},
		"a second sshd": {func(h *host) {
			h.sshdListens(812, 0, "/usr/sbin/sshd", 2300)
		}, []string{"another SSH server (PID 812", "port 2300 is not open in the firewall", "Do not reload"}},
		"a socket": {func(h *host) {
			h.units["ssh.socket"], h.enabled[sshService] = "active", "disabled"
			h.sshdListens(650, 0, "/usr/sbin/sshd")
		}, []string{"systemd listens for SSH (ssh.socket)"}},
		"no Include": {func(h *host) {
			h.write("/etc/ssh/sshd_config", "KbdInteractiveAuthentication no\nPasswordAuthentication yes\n")
		}, []string{"does not read the files in /etc/ssh/sshd_config.d"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := func() *host {
				h := ready(t)
				h.accounts = []string{"admin"}
				tt.change(h)
				h.remove(sshDropIn)                                                           // a change that the setup would take back
				h.rules = append(h.rules, "ufw allow 2022/tcp comment 'simple-panel: SSH'\n") // and a rule that it would delete
				h.stop("simple-panel.service")
				return h
			}
			untouched := func(h *host, calls int) bool {
				return h.optional(sshDropIn) == "" && !slices.ContainsFunc(h.lines()[calls:], func(l string) bool {
					return strings.HasSuffix(l, " ssh.service") && !strings.Contains(l, " show ") || strings.HasPrefix(l, ufw) && strings.Contains(l, "SSH")
				})
			}
			h := start()
			rules, calls := slices.Clone(h.rules), len(h.Calls())
			err := h.setup(answers())
			_, changes, _ := strings.Cut(h.out.String(), except)
			for _, want := range tt.says {
				if err != nil || !strings.Contains(changes, want) {
					t.Errorf("%s: %v, no %q in\n%s", name, err, want, h.out)
				}
			}
			if !untouched(h, calls) || !slices.Equal(rules, h.rules) || h.active("simple-panel.service") != "active" {
				t.Errorf("%s: SSH was changed, or the other steps did not come: %q", name, h.lines()[calls:])
			}

			// Nobody knows which ports the firewall would close.
			for _, off := range []bool{true, false} {
				h = start()
				h.filtering, h.allows = !off, !off
				h.write("/etc/ufw/ufw.conf", map[bool]string{true: "ENABLED=no\n", false: "ENABLED=yes\n"}[off])
				calls = len(h.Calls())
				if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), tt.says[0]) || h.filtering == off || h.allows == off || !untouched(h, calls) {
					t.Errorf("%s, the firewall is off %v: %v, on %v, lets everybody in %v", name, off, err, h.filtering, h.allows)
				}
				if h.active("simple-panel.service") != "active" {
					t.Errorf("%s: the other steps did not come", name)
				}
			}

			// What cannot be right is still an error.
			h = start()
			h.fail["sshd -T"] = "Bad configuration option"
			if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "the configuration of the SSH server does not work") {
				t.Errorf("%s: %v", name, err)
			}
		})
	}

	// Without the Include, what the command has turned off is on again.
	h := ready(t)
	if err := h.ConfirmSSH(t.Context(), session()); err != nil {
		t.Fatal(err)
	}
	h.write("/etc/ssh/sshd_config", "KbdInteractiveAuthentication no\n")
	h.write("/etc/ssh/sshd_config.d/00-a.conf", "PasswordAuthentication yes\n") // the imitation reads this without it
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), `although "simple-panel ssh confirm" has turned that off`) {
		t.Errorf("%v", err)
	}
}

// The packages that provide a cron daemon exclude each other, and the pages of the panel
// look at the service of the package cron.
func TestAnotherCronDaemon(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"cronie", "systemd-cron", "bcron"} {
		want := "the package " + name + " is installed instead"
		h := newHost(t)
		h.packages[name] = "installed"
		before := h.snapshot()
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "apt-get install cron") || !maps.Equal(before, h.snapshot()) {
			t.Errorf("%s, first setup: %v", name, err)
		}
		h = newHost(t)
		h.mustSetup(answers())
		h.accounts = []string{"admin"}
		h.packages["cron"], h.packages[name] = "config-files", "installed"
		h.stop("cron.service")
		calls := len(h.Calls())
		if err := h.setup(answers()); err != nil || !strings.Contains(h.out.String(), "except for:") || !strings.Contains(h.out.String(), want) || h.packages["cron"] == "installed" {
			t.Errorf("%s, later setup: %v\n%s", name, err, h.out)
		}
		if slices.ContainsFunc(h.lines()[calls:], func(l string) bool { return strings.Contains(l, "restart cron") || strings.Contains(l, "enable cron") }) {
			t.Errorf("%s: %q", name, h.lines()[calls:])
		}
	}
}

// A dump or a restore would be cut off.
func TestSetupRestartsMariaDBOnlyIfNothingNeedsIt(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.write(mariadbConf, "changed by hand")
	restarted := false
	run := func(busy error) error {
		t.Helper()
		h.start(h.root)
		h.spareMariaDB = func(_ context.Context, _ sysrun.Runner, restart func() error) error {
			if busy != nil {
				return busy
			}
			restarted = true
			return restart()
		}
		if err := h.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
		return h.Setup.Run(t.Context(), answers())
	}
	if err := run(errors.New("a backup is running")); err == nil || !strings.Contains(err.Error(), "a backup is running") || restarted {
		t.Errorf("during a backup: %v, restarted %v", err, restarted)
	}
	// The owner has a mistake in a file of his own. systemd would stop MariaDB first.
	h.fail["mariadbd --verbose --help"] = "unknown variable 'nonsense=1'"
	calls := len(h.lines())
	if err := run(nil); err == nil || !strings.Contains(err.Error(), "goes on as before") || !strings.Contains(err.Error(), "nonsense=1") {
		t.Errorf("with a mistake: %v", err)
	}
	if slices.ContainsFunc(h.lines()[calls:], func(l string) bool { return strings.Contains(l, "restart mariadb") }) {
		t.Errorf("MariaDB was restarted: %q", h.lines()[calls:])
	}
	delete(h.fail, "mariadbd --verbose --help")
	restarted = false
	// What it has put off is still to do, although the file is right by now.
	if err := run(nil); err != nil || !restarted {
		t.Errorf("after it: %v, restarted %v", err, restarted)
	}
}

// Apt finishes packages of MariaDB that are half installed, whatever it is asked for.
func TestSetupWaitsWithPackagesWhileMariaDBIsNeeded(t *testing.T) {
	h := newHost(t)
	busy := errors.New("a backup is running")
	h.forPackages = func(context.Context, sysrun.Runner) (apt.Runner, error) { return nil, busy }
	touched := false
	h.install = func(context.Context, apt.Runner, rpc.Progress, ...string) error { touched = true; return nil }
	h.minimal = h.install
	h.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { touched = true; return nil }
	for name, step := range map[string]func(context.Context) error{
		"packages": func(ctx context.Context) error { return h.Setup.packages(ctx, "nginx") },
		"tools":    h.Setup.tools,
		"sources":  h.Setup.repositories,
	} {
		if err := step(t.Context()); !errors.Is(err, busy) || touched {
			t.Errorf("%s: %v, apt was used: %v", name, err, touched)
		}
	}
}
