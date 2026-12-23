package agent

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// process makes a unit active with a main process that maps files. Every file is
// "PERMS PATH", with " (deleted)" after the path of a replaced one. The first is
// the program.
func (s *server) process(unit string, pid int, files ...string) {
	s.t.Helper()
	s.running[unit] = true
	s.pids[unit] = pid
	var maps strings.Builder
	for i, f := range files {
		perms, path, _ := strings.Cut(f, " ")
		fmt.Fprintf(&maps, "%012x-%012x %s 00000000 fe:01 %d                   %s\n", i<<20, i<<20+4096, perms, 100+i, path)
	}
	maps.WriteString("ffff00000000-ffff00001000 rw-p 00000000 00:00 0                          [stack]\n")
	s.write(fmt.Sprintf("/proc/%d/maps", pid), maps.String())
	_, program, _ := strings.Cut(files[0], " ")
	if err := os.Symlink(program, s.at(fmt.Sprintf("/proc/%d/exe", pid))); err != nil {
		s.t.Fatal(err)
	}
}

// refresh runs Refresh and returns what it did to units, and what it reported,
// errors with "error: " in front.
func (s *server) refresh() (did, reported []string) {
	s.t.Helper()
	s.reset()
	s.Refresh(s.t.Context(), func(failed bool, m string) {
		if failed {
			m = "error: " + m
		}
		reported = append(reported, m)
	})
	for _, line := range s.lines() {
		if command, ok := strings.CutPrefix(line, "/usr/bin/systemctl "); ok && !strings.HasPrefix(command, "show ") {
			did = append(did, command)
		}
	}
	return did, reported
}

const (
	current  = "r-xp /usr/sbin/php-fpm8.3"
	replaced = "r-xp /usr/sbin/php-fpm8.3 (deleted)"
	oldSSL   = "r-xp /usr/lib/x/libssl.so.3 (deleted)"
	armed    = "--no-block restart simple-panel-refresh.timer"
)

func unitOf(s *server, name, version string) {
	s.write(unitDir+"/sp-fpm-"+name+".service", "[Service]\nExecStart=/usr/sbin/php-fpm"+version+" --nodaemonize\n")
}

func upgraded(t *testing.T) *server {
	t.Helper()
	old := testDelay
	testDelay = time.Millisecond
	t.Cleanup(func() { testDelay = old })
	s := newServer(t)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		unitOf(s, name, "8.3")
	}
	return s
}

// restarts leaves out everything but the restarts.
func restarts(did []string) []string {
	return slices.DeleteFunc(did, func(c string) bool { return !strings.Contains(c, "restart") })
}

func wantCalls(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("did %q, want %q", got, want)
	}
}

func TestTheHookOnlyArmsTheTimer(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-a.service", 11, replaced)
	s.reset()
	if err := s.PostDpkg(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCalls(t, s.lines(), []string{"/usr/bin/systemctl " + armed})

	if err := os.Remove(s.at(nginxConf)); err != nil {
		t.Fatal(err)
	}
	s.reset()
	if err := s.PostDpkg(t.Context()); err != nil {
		t.Fatal(err)
	}
	if did, reported := s.refresh(); len(s.Calls()) != 0 || len(did)+len(reported) != 0 {
		t.Errorf("before the setup: %v %v", s.Calls(), reported)
	}
}

func TestRefreshRestartsWhatUsesReplacedFiles(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-a.service", 11, replaced)
	// What a healthy PHP maps, and data that is not a program.
	s.process("sp-fpm-b.service", 12, current,
		"rw-s /dev/zero (deleted)", "rw-s /memfd:opcache (deleted)", "r--p /usr/lib/locale/locale-archive (deleted)", "r-xp /tmp/x.so (deleted)")
	s.process("sp-fpm-c.service", 13, current, "r--p /usr/lib/aarch64-linux-gnu/libssl.so.3 (deleted)")
	s.process("sp-fpm-d.service", 14, replaced)
	s.running["sp-fpm-d.service"] = false
	// Its package was removed, so a restart could only end it.
	s.process("sp-fpm-e.service", 15, "r-xp /usr/sbin/php-fpm8.1 (deleted)")
	// dpkg keeps the previous file under another name for a moment.
	s.process("mariadb.service", 16, "r-xp /usr/sbin/mariadbd", "r-xp /usr/lib/x/libcrypto.so.3.dpkg-tmp (deleted)")
	s.process("nginx.service", 17, "r-xp /usr/sbin/nginx", oldSSL)

	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{
		"try-restart sp-fpm-a.service sp-fpm-c.service",
		"try-restart mariadb.service",
		"try-restart nginx.service",
	})
	wantCalls(t, reported, []string{
		`not restarting sp-fpm-e.service, because its program "/usr/sbin/php-fpm8.1" was removed`,
		`restarting sp-fpm-a.service, which uses a replaced "/usr/sbin/php-fpm8.3"`,
		`restarting sp-fpm-c.service, which uses a replaced "/usr/lib/aarch64-linux-gnu/libssl.so.3"`,
		`restarting mariadb.service, which uses a replaced "/usr/lib/x/libcrypto.so.3"`,
		`restarting nginx.service, which uses a replaced "/usr/lib/x/libssl.so.3"`,
	})
}

func TestRefreshRestartsSitesInBatches(t *testing.T) {
	s := upgraded(t)
	for i, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		unitOf(s, name, "8.3")
		s.process("sp-fpm-"+name+".service", 11+i, replaced)
	}
	did, _ := s.refresh()
	wantCalls(t, restarts(did), []string{
		"try-restart sp-fpm-a.service sp-fpm-b.service sp-fpm-c.service sp-fpm-d.service sp-fpm-e.service",
		"try-restart sp-fpm-f.service sp-fpm-g.service",
	})
}

func TestRefreshTestsNginxBeforeItsRestart(t *testing.T) {
	s := upgraded(t)
	s.process("nginx.service", 20, "r-xp /usr/sbin/nginx", oldSSL)
	s.refresh()
	lines := s.lines()
	test := slices.Index(lines, "/usr/sbin/nginx -t -q -c "+nginxConf)
	restart := slices.Index(lines, "/usr/bin/systemctl try-restart nginx.service")
	if test < 0 || restart < test {
		t.Errorf("%q", lines)
	}

	s.fail["nginx -t"] = "nginx: [emerg] unknown directive"
	did, reported := s.refresh()
	if len(restarts(did)) != 0 {
		t.Errorf("a broken configuration was loaded: %q", did)
	}
	if len(reported) != 1 || !strings.HasPrefix(reported[0], "error: not restarting nginx.service") || !strings.Contains(reported[0], "unknown directive") {
		t.Errorf("reported %q", reported)
	}
}

func TestRefreshTestsEveryVersionOfPHPOnce(t *testing.T) {
	s := upgraded(t)
	unitOf(s, "c", "8.5")
	s.process("sp-fpm-a.service", 11, replaced)
	s.process("sp-fpm-b.service", 12, replaced)
	s.process("sp-fpm-c.service", 13, current, oldSSL)
	s.fail["php-fpm8.3 --test"] = "cannot load"

	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-c.service"})
	var tests []sysruntest.Call
	for _, c := range s.Calls() {
		if slices.Contains(c.Args, "--test") {
			tests = append(tests, c)
		}
	}
	// As nobody and with a configuration of its own, so that no site has a say.
	if len(tests) != 2 || tests[0].As == nil || tests[0].As.UID != 65534 || tests[0].As.GID != 65534 ||
		!slices.Contains(tests[0].Args, "/run/simple-panel-refresh/fpm-test.conf") {
		t.Errorf("tests %+v", tests)
	}
	if got := strings.Join(reported, "\n"); strings.Count(got, "error: PHP 8.3 does not start") != 1 || !strings.Contains(got, "sp-fpm-a.service") {
		t.Errorf("reported %q", reported)
	}

	// The next run tries again.
	delete(s.fail, "php-fpm8.3 --test")
	did, _ = s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-a.service sp-fpm-b.service sp-fpm-c.service"})
}

// The process of a site runs as the user of the site, who chooses what it maps.
func TestASiteCannotForgeReportsOrRestartOthers(t *testing.T) {
	s := upgraded(t)
	const forged = "/var/www/a.test/x\x1b[2J\nrestarting mariadb.service"
	s.process("sp-fpm-a.service", 11, "r-xp "+forged+" (deleted)")
	s.process("sp-fpm-b.service", 12, "r-xp /home/x\x1b.so (deleted)", "r-xp /var/www/a.test/usr/lib/y.so (deleted)")
	s.process("sp-fpm-c.service", 13, current, "r-xp /usr/lib/a\x1b[31mb.so (deleted)")
	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-c.service"})
	wantCalls(t, reported, []string{`restarting sp-fpm-c.service, which uses a replaced "/usr/lib/a\x1b[31mb.so"`})
}

func TestRefreshVerifiesTheRestarts(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-a.service", 11, replaced)
	s.process("mariadb.service", 16, "r-xp /usr/sbin/mariadbd", oldSSL)
	s.before = func(line string) {
		if strings.Contains(line, "try-restart sp-fpm-a.service") {
			s.states["sp-fpm-a.service"] = "failed failed"
		}
		if strings.Contains(line, "try-restart mariadb.service") {
			s.states["mariadb.service"] = "activating auto-restart"
		}
	}
	did, reported := s.refresh()
	wantCalls(t, did, []string{
		"try-restart sp-fpm-a.service", "reset-failed sp-fpm-a.service", "restart sp-fpm-a.service",
		"try-restart mariadb.service", "reset-failed mariadb.service", "restart mariadb.service",
	})
	if slices.ContainsFunc(reported, func(m string) bool { return strings.HasPrefix(m, "error: ") }) {
		t.Errorf("reported %q", reported)
	}

	s.fail["systemctl restart sp-fpm-a.service"] = "no"
	_, reported = s.refresh()
	if !slices.Contains(reported, "error: sp-fpm-a.service is not running after its restart") {
		t.Errorf("reported %q", reported)
	}

	// The agent has removed the site meanwhile, which is no failure.
	s.before = func(line string) {
		if strings.Contains(line, "try-restart sp-fpm-a.service") {
			s.running["sp-fpm-a.service"] = false
			os.Remove(s.at(unitDir + "/sp-fpm-a.service"))
		}
	}
	delete(s.states, "sp-fpm-a.service")
	delete(s.states, "mariadb.service")
	s.running["sp-fpm-a.service"] = true
	did, reported = s.refresh()
	if slices.Contains(did, "restart sp-fpm-a.service") || strings.Contains(strings.Join(reported, ""), "error: ") {
		t.Errorf("did %q, reported %q", did, reported)
	}
}

func waited(s *server, t *testing.T, since time.Duration) {
	t.Helper()
	s.write(waitingFile, strconv.FormatInt(time.Now().Add(-since).Unix(), 10))
}

func busyServer(t *testing.T) *server {
	t.Helper()
	s := upgraded(t)
	s.process("sp-fpm-a.service", 11, replaced)
	s.process("mariadb.service", 16, "r-xp /usr/sbin/mariadbd", oldSSL)
	s.process("nginx.service", 17, "r-xp /usr/sbin/nginx", oldSSL)
	return s
}

func TestRefreshWaitsForThePackageManager(t *testing.T) {
	for name, make := range map[string]func(*server){
		"dpkg":                func(s *server) { s.held["/var/lib/dpkg/lock-frontend"] = true },
		"unattended-upgrades": func(s *server) { s.held["/run/unattended-upgrades.lock"] = true },
		"half-configured":     func(s *server) { s.dpkg = "half-configured libfoo\ninstalled nginx\n" },
	} {
		s := busyServer(t)
		make(s)
		did, reported := s.refresh()
		wantCalls(t, did, []string{armed})
		if len(reported) != 1 {
			t.Errorf("%s: reported %q", name, reported)
		}
		// Said once, not every half a minute.
		did, reported = s.refresh()
		wantCalls(t, did, []string{armed})
		if len(reported) != 0 {
			t.Errorf("%s: reported again %q", name, reported)
		}
		// It ends, and the wait with it.
		s.held, s.dpkg = map[string]bool{}, "installed nginx\nconfig-files x\n"
		did, _ = s.refresh()
		if len(restarts(did)) != 3 {
			t.Errorf("%s: after the wait %q", name, did)
		}
		if ok, err := s.exists(waitingFile); ok || err != nil {
			t.Errorf("%s: the wait is remembered: %v", name, err)
		}
	}
}

func TestRefreshGoesOnAfterAnHour(t *testing.T) {
	for name, tt := range map[string]struct {
		make func(*server)
		want []string
	}{
		"a lock stays": {func(s *server) { s.held["/var/lib/dpkg/lock"] = true },
			[]string{"try-restart sp-fpm-a.service", "try-restart nginx.service"}},
		"MariaDB is half-configured": {func(s *server) { s.dpkg = "half-configured mariadb-server\n" },
			[]string{"try-restart sp-fpm-a.service", "try-restart nginx.service"}},
		"nginx is unpacked": {func(s *server) { s.dpkg = "unpacked nginx\n" },
			[]string{"try-restart sp-fpm-a.service", "try-restart mariadb.service"}},
		"PHP is half-configured": {func(s *server) { s.dpkg = "half-configured php8.3-common\n" },
			[]string{"try-restart mariadb.service", "try-restart nginx.service"}},
		"something else": {func(s *server) { s.dpkg = "half-installed libfoo\n" },
			[]string{"try-restart sp-fpm-a.service", "try-restart mariadb.service", "try-restart nginx.service"}},
	} {
		s := busyServer(t)
		tt.make(s)
		waited(s, t, 61*time.Minute)
		did, reported := s.refresh()
		if got := restarts(did); !slices.Equal(got, tt.want) {
			t.Errorf("%s: did %q, want %q", name, got, tt.want)
		}
		if len(reported) == 0 || !strings.HasPrefix(reported[0], "error: ") {
			t.Errorf("%s: reported %q", name, reported)
		}
		if slices.Contains(did, armed) {
			t.Errorf("%s: armed again", name)
		}
	}
}

// The timer that elapses while the service runs is lost.
func TestRefreshComesAgainAfterAChangeOfPackages(t *testing.T) {
	s := upgraded(t)
	s.write("/var/lib/dpkg/status", "one")
	s.process("sp-fpm-a.service", 11, replaced)
	s.before = func(line string) {
		if strings.Contains(line, "try-restart") {
			s.write("/var/lib/dpkg/status", "one and two")
		}
	}
	did, _ := s.refresh()
	wantCalls(t, did, []string{"try-restart sp-fpm-a.service", armed})
}

func TestRefreshMasksStockServices(t *testing.T) {
	s := upgraded(t)
	for _, unit := range []string{"php8.2-fpm.service", "php8.3-fpm.service", "php-common.service", "phpsessionclean.service"} {
		s.write("/usr/lib/systemd/system/"+unit, "")
	}
	if err := os.Symlink("/dev/null", s.at(unitDir+"/php8.3-fpm.service")); err != nil {
		t.Fatal(err)
	}
	did, reported := s.refresh()
	wantCalls(t, did, []string{"mask --now php8.2-fpm.service"})
	if len(reported) != 1 {
		t.Errorf("reported %q", reported)
	}
}

func TestRefreshReportsWhatItCannotDo(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-a.service", 11, replaced)
	s.fail["systemctl show"] = "broken"
	if _, reported := s.refresh(); len(reported) == 0 || !strings.HasPrefix(reported[0], "error: ") {
		t.Errorf("reported %q", reported)
	}
}
