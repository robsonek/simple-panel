package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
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
	return s.refreshIn(s.t.Context())
}

func (s *server) refreshIn(ctx context.Context) (did, reported []string) {
	s.t.Helper()
	s.reset()
	s.Refresh(ctx, func(failed bool, m string) {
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

// userOf is the user of the site NAME.test.
func userOf(name string) string {
	domain, err := ident.ParseDomain(name + ".test")
	if err != nil {
		panic(err)
	}
	return ident.DeriveSiteUser(domain).String()
}

func unitOf(s *server, name, version string) {
	s.t.Helper()
	accts, err := s.loadAccounts()
	if err != nil {
		s.t.Fatal(err)
	}
	accts.Users[userOf(name)] = account{domain(s.t, name+".test"), accts.NextUID}
	accts.NextUID++
	if err := s.saveAccounts(accts); err != nil {
		s.t.Fatal(err)
	}
	s.write(unitDir+"/sp-fpm-"+userOf(name)+".service", "[Service]\nExecStart=/usr/sbin/php-fpm"+version+" --nodaemonize\n")
}

func upgraded(t *testing.T) *server {
	t.Helper()
	old := testDelay
	testDelay = time.Millisecond
	t.Cleanup(func() { testDelay = old })
	restart, check, php := restartLimit, checkLimit, poolTestTimeout
	restartLimit, checkLimit = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { restartLimit, checkLimit, poolTestTimeout = restart, check, php })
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
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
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
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
	// What a healthy PHP maps, and data that is not a program.
	s.process("sp-fpm-sp_b_test_ae869e.service", 12, current,
		"rw-s /dev/zero (deleted)", "rw-s /memfd:opcache (deleted)", "r--p /usr/lib/locale/locale-archive (deleted)", "r-xp /tmp/x.so (deleted)")
	s.process("sp-fpm-sp_c_test_d1b4a3.service", 13, current, "r--p /usr/lib/aarch64-linux-gnu/libssl.so.3 (deleted)")
	s.process("sp-fpm-sp_d_test_f69245.service", 14, replaced)
	s.running["sp-fpm-sp_d_test_f69245.service"] = false
	// Its package was removed, so a restart could only end it.
	s.process("sp-fpm-sp_e_test_73bf8a.service", 15, "r-xp /usr/sbin/php-fpm8.1 (deleted)")
	// dpkg keeps the previous file under another name for a moment.
	s.process("mariadb.service", 16, "r-xp /usr/sbin/mariadbd", "r-xp /usr/lib/x/libcrypto.so.3.dpkg-tmp (deleted)")
	s.process("nginx.service", 17, "r-xp /usr/sbin/nginx", oldSSL)

	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{
		"try-restart mariadb.service",
		"try-restart nginx.service",
		"try-restart sp-fpm-sp_a_test_52dcf5.service sp-fpm-sp_c_test_d1b4a3.service",
	})
	wantCalls(t, reported, []string{
		`not restarting sp-fpm-sp_e_test_73bf8a.service, because its program "/usr/sbin/php-fpm8.1" was removed`,
		`restarting mariadb.service, which uses a replaced "/usr/lib/x/libcrypto.so.3"`,
		`restarting nginx.service, which uses a replaced "/usr/lib/x/libssl.so.3"`,
		`restarting sp-fpm-sp_a_test_52dcf5.service, which uses a replaced "/usr/sbin/php-fpm8.3"`,
		`restarting sp-fpm-sp_c_test_d1b4a3.service, which uses a replaced "/usr/lib/aarch64-linux-gnu/libssl.so.3"`,
	})
}

func TestRefreshRestartsSitesInBatches(t *testing.T) {
	s := upgraded(t)
	for i, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		unitOf(s, name, "8.3")
		s.process("sp-fpm-"+userOf(name)+".service", 11+i, replaced)
	}
	did, _ := s.refresh()
	wantCalls(t, restarts(did), []string{
		"try-restart sp-fpm-sp_a_test_52dcf5.service sp-fpm-sp_b_test_ae869e.service sp-fpm-sp_c_test_d1b4a3.service sp-fpm-sp_d_test_f69245.service sp-fpm-sp_e_test_73bf8a.service",
		"try-restart sp-fpm-sp_f_test_a8f02d.service sp-fpm-sp_g_test_a917a4.service",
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
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
	s.process("sp-fpm-sp_b_test_ae869e.service", 12, replaced)
	s.process("sp-fpm-sp_c_test_d1b4a3.service", 13, current, oldSSL)
	s.fail["php-fpm8.3 --test"] = "cannot load"

	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-sp_c_test_d1b4a3.service"})
	var tests []sysruntest.Call
	for _, c := range s.Calls() {
		if slices.Contains(c.Args, "--test") && !strings.HasPrefix(c.Args[2], fpmDir) { // the pool of a site is another matter
			tests = append(tests, c)
		}
	}
	// As nobody and with a configuration of its own, so that no site has a say.
	if len(tests) != 2 || tests[0].As == nil || tests[0].As.UID != 65534 || tests[0].As.GID != 65534 ||
		!slices.Contains(tests[0].Args, "/run/simple-panel-refresh/fpm-test.conf") {
		t.Errorf("tests %+v", tests)
	}
	if got := strings.Join(reported, "\n"); strings.Count(got, "error: PHP 8.3 does not start") != 1 || !strings.Contains(got, "sp-fpm-sp_a_test_52dcf5.service") {
		t.Errorf("reported %q", reported)
	}

	// The next run tries again.
	delete(s.fail, "php-fpm8.3 --test")
	did, _ = s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-sp_a_test_52dcf5.service sp-fpm-sp_b_test_ae869e.service", "try-restart sp-fpm-sp_c_test_d1b4a3.service"})
}

// The process of a site runs as the user of the site, who chooses what it maps.
func TestASiteCannotForgeReportsOrRestartOthers(t *testing.T) {
	s := upgraded(t)
	const forged = "/var/www/a.test/x\x1b[2J\nrestarting mariadb.service"
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, "r-xp "+forged+" (deleted)")
	s.process("sp-fpm-sp_b_test_ae869e.service", 12, "r-xp /home/x\x1b.so (deleted)", "r-xp /var/www/a.test/usr/lib/y.so (deleted)")
	s.process("sp-fpm-sp_c_test_d1b4a3.service", 13, current, "r-xp /usr/lib/a\x1b[31mb.so (deleted)")
	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-sp_c_test_d1b4a3.service"})
	wantCalls(t, reported, []string{`restarting sp-fpm-sp_c_test_d1b4a3.service, which uses a replaced "/usr/lib/a\x1b[31mb.so"`})
}

func TestRefreshVerifiesTheRestarts(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
	s.process("mariadb.service", 16, "r-xp /usr/sbin/mariadbd", oldSSL)
	s.before = func(line string) {
		if strings.Contains(line, "try-restart sp-fpm-sp_a_test_52dcf5.service") {
			s.states["sp-fpm-sp_a_test_52dcf5.service"] = "failed failed"
		}
		if strings.Contains(line, "try-restart mariadb.service") {
			s.states["mariadb.service"] = "activating auto-restart"
		}
	}
	did, reported := s.refresh()
	wantCalls(t, did, []string{
		"try-restart mariadb.service", "reset-failed mariadb.service", "restart mariadb.service",
		"try-restart sp-fpm-sp_a_test_52dcf5.service", "reset-failed sp-fpm-sp_a_test_52dcf5.service", "restart sp-fpm-sp_a_test_52dcf5.service",
	})
	if slices.ContainsFunc(reported, func(m string) bool { return strings.HasPrefix(m, "error: ") }) {
		t.Errorf("reported %q", reported)
	}

	s.fail["systemctl restart sp-fpm-sp_a_test_52dcf5.service"] = "no"
	_, reported = s.refresh()
	if !slices.Contains(reported, "error: sp-fpm-sp_a_test_52dcf5.service is not running after its restart") {
		t.Errorf("reported %q", reported)
	}

	// The agent has removed the site meanwhile, which is no failure.
	s.before = func(line string) {
		if strings.Contains(line, "try-restart sp-fpm-sp_a_test_52dcf5.service") {
			s.running["sp-fpm-sp_a_test_52dcf5.service"] = false
			os.Remove(s.at(unitDir + "/sp-fpm-sp_a_test_52dcf5.service"))
		}
	}
	delete(s.states, "sp-fpm-sp_a_test_52dcf5.service")
	delete(s.states, "mariadb.service")
	s.running["sp-fpm-sp_a_test_52dcf5.service"] = true
	did, reported = s.refresh()
	if slices.Contains(did, "restart sp-fpm-sp_a_test_52dcf5.service") || strings.Contains(strings.Join(reported, ""), "error: ") {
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
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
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
			[]string{"try-restart nginx.service", "try-restart sp-fpm-sp_a_test_52dcf5.service", armed}},
		"MariaDB is half-configured": {func(s *server) { s.dpkg = "half-configured mariadb-server\n" },
			[]string{"try-restart nginx.service", "try-restart sp-fpm-sp_a_test_52dcf5.service"}},
		"nginx is unpacked": {func(s *server) { s.dpkg = "unpacked nginx\n" },
			[]string{"try-restart mariadb.service", "try-restart sp-fpm-sp_a_test_52dcf5.service"}},
		"PHP is half-configured": {func(s *server) { s.dpkg = "half-configured php8.3-common\n" },
			[]string{"try-restart mariadb.service", "try-restart nginx.service"}},
		"something else": {func(s *server) { s.dpkg = "half-installed libfoo\n" },
			[]string{"try-restart mariadb.service", "try-restart nginx.service", "try-restart sp-fpm-sp_a_test_52dcf5.service"}},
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
	}
}

// The timer that elapses while the service runs is lost.
func TestRefreshComesAgainAfterAChangeOfPackages(t *testing.T) {
	s := upgraded(t)
	s.write("/var/lib/dpkg/status", "one")
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
	s.before = func(line string) {
		if strings.Contains(line, "try-restart") {
			s.write("/var/lib/dpkg/status", "one and two")
		}
	}
	did, _ := s.refresh()
	wantCalls(t, did, []string{"try-restart sp-fpm-sp_a_test_52dcf5.service", armed})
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
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
	s.fail["systemctl show"] = "broken"
	if _, reported := s.refresh(); len(reported) == 0 || !strings.HasPrefix(reported[0], "error: ") {
		t.Errorf("reported %q", reported)
	}
}

// Without an answer of dpkg it is not known whether everything is ready.
func TestRefreshWaitsIfItCannotAskDpkg(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
	s.hang = func(line string) bool { return strings.Contains(line, "dpkg-query") }
	did, reported := s.refresh()
	wantCalls(t, did, []string{armed})
	if got := strings.Join(reported, "\n"); !strings.Contains(got, "error: ") || !strings.Contains(got, "it is not known whether dpkg has finished") {
		t.Errorf("reported %q", reported)
	}
	s.hang = nil
	did, _ = s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-sp_a_test_52dcf5.service"})
}

// refreshWithin is refresh, which must not need more than a few seconds.
func (s *server) refreshWithin() (did, reported []string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 5*time.Second)
	defer cancel()
	did, reported = s.refreshIn(ctx)
	if ctx.Err() != nil {
		s.t.Errorf("the refresh did not end: %q", reported)
	}
	return did, reported
}

// A user of a site controls its processes, and can make them slow.
func TestASlowSiteHoldsUpNothing(t *testing.T) {
	for name, state := range map[string]string{
		"slow to stop":  "deactivating stop-sigterm",
		"slow to start": "activating start",
	} {
		s := busyServer(t)
		unitOf(s, "c", "8.5")
		s.process("sp-fpm-sp_c_test_d1b4a3.service", 13, current, oldSSL)
		s.hang = func(line string) bool { return strings.Contains(line, "try-restart sp-fpm-sp_a_test_52dcf5.service") }
		s.before = func(line string) {
			if strings.Contains(line, "try-restart sp-fpm-sp_a_test_52dcf5.service") {
				s.states["sp-fpm-sp_a_test_52dcf5.service"] = state
			}
		}
		did, reported := s.refreshWithin()
		// A unit that is still stopping or starting is not started a second time.
		wantCalls(t, restarts(did), []string{
			"try-restart mariadb.service", "try-restart nginx.service",
			"try-restart sp-fpm-sp_a_test_52dcf5.service", "try-restart sp-fpm-sp_c_test_d1b4a3.service",
		})
		if !slices.Contains(reported, "error: sp-fpm-sp_a_test_52dcf5.service is not running after its restart") {
			t.Errorf("%s: reported %q", name, reported)
		}
	}
}

func TestEveryStepOfTheRefreshHasALimit(t *testing.T) {
	for name, tt := range map[string]struct {
		hangs, reported string
	}{
		"test of nginx":  {"nginx -t", "not restarting nginx.service"},
		"test of PHP":    {"php-fpm8.3 --test", "PHP 8.3 does not start"},
		"restart":        {"try-restart mariadb.service", "cannot restart mariadb.service"},
		"second attempt": {"systemctl restart mariadb.service", "cannot start mariadb.service again"},
		"masking":        {"mask --now", "cannot mask php8.2-fpm.service"},
	} {
		s := busyServer(t)
		poolTestTimeout = 100 * time.Millisecond
		s.write("/usr/lib/systemd/system/php8.2-fpm.service", "")
		s.before = func(line string) {
			if strings.Contains(line, "try-restart mariadb.service") {
				s.states["mariadb.service"] = "failed failed"
			}
		}
		s.hang = func(line string) bool { return strings.Contains(line, tt.hangs) }
		did, reported := s.refreshWithin()
		if !strings.Contains(strings.Join(reported, "\n"), "error: "+tt.reported) {
			t.Errorf("%s: reported %q", name, reported)
		}
		// The run goes on.
		last := "try-restart sp-fpm-sp_a_test_52dcf5.service"
		if name == "test of PHP" {
			last = "try-restart nginx.service"
		}
		if !slices.Contains(did, last) {
			t.Errorf("%s: did %q", name, did)
		}
	}
}

func TestRefreshArmsTheTimerAfterItsOwnEnd(t *testing.T) {
	s := upgraded(t)
	s.write("/var/lib/dpkg/status", "one")
	s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
	ctx, cancel := context.WithCancel(t.Context())
	s.before = func(line string) {
		if strings.Contains(line, "try-restart") {
			s.write("/var/lib/dpkg/status", "one and two")
			cancel()
		}
	}
	if did, _ := s.refreshIn(ctx); !slices.Contains(did, armed) {
		t.Errorf("did %q", did)
	}
}

// The process that runs has its log open. Its user can have changed the mode of the file
// since, and then no other process could take its place.
func TestRefreshKeepsASiteWhosePoolDoesNotStart(t *testing.T) {
	s := upgraded(t)
	for i, name := range []string{"a", "b", "c"} {
		s.process("sp-fpm-"+userOf(name)+".service", 11+i, replaced)
	}
	s.fail["--fpm-config /etc/simple-panel/fpm/sp_b_test_ae869e.conf"] = "ERROR: failed to open error_log (/x/php.log): Permission denied (13)\n<3>forged"
	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-sp_a_test_52dcf5.service sp-fpm-sp_c_test_d1b4a3.service"})
	i := slices.IndexFunc(reported, func(m string) bool {
		return strings.HasPrefix(m, "error: not restarting sp-fpm-sp_b_test_ae869e.service")
	})
	if i < 0 || !strings.Contains(reported[i], "Permission denied") || strings.Contains(reported[i], "\n") {
		t.Errorf("reported %q", reported)
	}
	accts, err := s.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range s.Calls() {
		if slices.Contains(c.Args, "/etc/simple-panel/fpm/sp_a_test_52dcf5.conf") && (c.As == nil || int(c.As.UID) != accts.Users[userOf("a")].UID) {
			t.Errorf("the pool of a was tested as %+v", c.As)
		}
	}

	// One that holds up its own test does not keep the others waiting for long.
	delete(s.fail, "--fpm-config /etc/simple-panel/fpm/sp_b_test_ae869e.conf")
	s.hang = func(line string) bool { return strings.Contains(line, "/fpm/sp_c_test_d1b4a3.conf") }
	did, reported = s.refreshWithin()
	wantCalls(t, restarts(did), []string{"try-restart sp-fpm-sp_a_test_52dcf5.service sp-fpm-sp_b_test_ae869e.service"})
	if !strings.Contains(strings.Join(reported, "\n"), "did not end in time") {
		t.Errorf("reported %q", reported)
	}
}

// An upgrade can have broken a library without breaking a package of MariaDB.
func TestRefreshKeepsMariaDBThatWouldNotStart(t *testing.T) {
	s := busyServer(t)
	s.fail["mariadbd --verbose --help"] = "/usr/sbin/mariadbd: error while loading shared libraries: libssl.so.3: cannot open shared object file"
	did, reported := s.refresh()
	wantCalls(t, restarts(did), []string{"try-restart nginx.service", "try-restart sp-fpm-sp_a_test_52dcf5.service"})
	if !strings.Contains(strings.Join(reported, "\n"), "error: not restarting mariadb.service, which uses a replaced \"/usr/lib/x/libssl.so.3\"") {
		t.Errorf("reported %q", reported)
	}
	for _, c := range s.Calls() {
		if c.Path == mariadbProgram && (c.As == nil || c.As.UID != nobody) {
			t.Errorf("tested as %+v", c.As)
		}
	}
}

// The table of plugins is in the data of MariaDB, which the test does not read.
func TestRefreshTestsMariaDBWithItsPlugins(t *testing.T) {
	s := busyServer(t)
	s.write("/usr/lib/mysql/plugin/server_audit.so", "")
	s.plugins = "server_audit.so\t/usr/lib/mysql/plugin/\ngone.so\t/usr/lib/mysql/plugin/\n--evil.so\t/usr/lib/mysql/plugin/\n"
	did, _ := s.refresh()
	if !slices.Contains(did, "try-restart mariadb.service") {
		t.Errorf("did %q", did)
	}
	if want := mariadbProgram + " --verbose --help --plugin-load-add=server_audit"; !slices.Contains(s.lines(), want) {
		t.Errorf("no %q in %q", want, s.lines())
	}
	// Without an answer the test goes on as well as it can.
	s.fail["PLUGIN_LIBRARY"] = "Can't connect"
	s.refresh()
	if want := mariadbProgram + " --verbose --help"; !slices.Contains(s.lines(), want) {
		t.Errorf("no %q in %q", want, s.lines())
	}
}

// What was tried for one upgrade was not tried for the next one.
func TestAnotherUpgradeBeginsAnew(t *testing.T) {
	s := upgraded(t)
	s.write(dpkgStatus, "one")
	s.process("sp-fpm-sp_a_test_52dcf5.service", 100, replaced)
	pass := func() {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		s.before = func(line string) {
			if strings.Contains(line, "try-restart sp-fpm-") {
				cancel()
			}
		}
		s.refreshIn(ctx)
	}
	pass()
	stamp := s.packagesStamp()
	if err := s.writeRefreshFile(triedFile, []byte(stamp+"\nsp-fpm-sp_a_test_52dcf5.service")); err != nil {
		t.Fatal(err)
	}
	if r := s.newRefreshRun(stamp, func(bool, string) {}); !r.tried["sp-fpm-sp_a_test_52dcf5.service"] {
		t.Errorf("the same upgrade: %v", r.tried)
	}
	s.write(dpkgStatus, "another")
	if r := s.newRefreshRun(s.packagesStamp(), func(bool, string) {}); len(r.tried) > 0 {
		t.Errorf("another upgrade: %v", r.tried)
	}
	pass() // the time is over once more
	if tried := s.read(triedFile); strings.Contains(tried, "sp-fpm-sp_a_test_52dcf5.service") {
		t.Errorf("tried %q", tried)
	}
}

// When its time is over, a pass leaves the rest to the next one, which begins there.
func TestRefreshGoesOnAfterItsDeadline(t *testing.T) {
	s := upgraded(t)
	for i := range 12 {
		name := fmt.Sprintf("s%02d", i)
		unitOf(s, name, "8.3")
		s.process("sp-fpm-"+userOf(name)+".service", 100+i, replaced)
	}
	restartLimit = time.Minute
	var batches []string
	pass := func(slow bool) (did, reported []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		n := 0
		s.before = func(line string) {
			if _, units, ok := strings.Cut(line, "try-restart "); ok {
				batches = append(batches, regexp.MustCompile(`sp-fpm-sp_(\w+)_test_[0-9a-f]{6}\.service`).ReplaceAllString(units, "$1"))
				if n++; slow && n == 2 {
					cancel() // the time is over during the second batch of every pass
				}
			}
		}
		return s.refreshIn(ctx)
	}
	did, _ := pass(true)
	if !slices.Contains(did, armed) {
		t.Errorf("did %q, want that it comes back", did)
	}
	did, _ = pass(true)
	if !slices.Contains(did, armed) {
		t.Errorf("the second time: did %q", did)
	}
	want := []string{
		"s00 s01 s02 s03 s04", "s05 s06 s07 s08 s09", // cut off
		"s05 s06 s07 s08 s09", "s10 s11 s00 s01 s02", // cut off
	}
	if !slices.Equal(batches, want) {
		t.Errorf("batches %q, want %q", batches, want)
	}
	// The services still use the replaced files here, but every one was tried.
	did, reported := pass(false)
	if slices.Contains(did, armed) {
		t.Errorf("it does not end: did %q, reported %q", did, reported)
	}
	if ok, _ := s.exists(triedFile); ok {
		t.Error("the next upgrade would not begin anew")
	}
}

// That the time is over says nothing about what was being tested. It is tested again.
func TestRefreshTakesTheEndOfItsTimeForNoAnswer(t *testing.T) {
	for name, test := range map[string]string{
		"a version of PHP": "php-fpm8.3 --test --fpm-config /run/", "the pools": "php-fpm8.3 --test --fpm-config " + fpmDir,
		"MariaDB": mariadbProgram + " --verbose", "nginx": nginxProgram + " -t",
	} {
		s := upgraded(t)
		unitOf(s, "z", "8.5")
		s.process(mariadbService, 9, "r-xp "+mariadbProgram, oldSSL)
		s.process(nginxService, 10, "r-xp /usr/sbin/nginx (deleted)")
		s.process("sp-fpm-sp_a_test_52dcf5.service", 11, replaced)
		s.process("sp-fpm-sp_b_test_ae869e.service", 12, replaced)
		s.process("sp-fpm-sp_z_test_335c8e.service", 13, current, oldSSL)
		checkLimit = 10 * time.Second
		ctx, cancel := context.WithCancel(t.Context())
		var cut atomic.Bool // the pools are tested at the same time
		s.before = func(line string) {
			if strings.Contains(line, test) {
				cut.Store(true)
				cancel()
			}
		}
		s.hang = func(line string) bool { return strings.Contains(line, test) }
		did, reported := s.refreshIn(ctx)
		if !cut.Load() || !slices.Contains(did, armed) {
			t.Errorf("%s: cut off %v, did %q, want that it comes back", name, cut.Load(), did)
		}
		if got := strings.Join(reported, "\n"); strings.Contains(got, "error: ") {
			t.Errorf("%s: an answer that nobody has given: %q", name, reported)
		}
		s.before, s.hang = nil, nil
		did, reported = s.refresh()
		want := []string{"try-restart mariadb.service", "try-restart nginx.service", "try-restart sp-fpm-sp_a_test_52dcf5.service sp-fpm-sp_b_test_ae869e.service", "try-restart sp-fpm-sp_z_test_335c8e.service"}
		if got := slices.Sorted(slices.Values(restarts(did))); !slices.Equal(got, want) {
			t.Errorf("%s: the next time: did %q, reported %q", name, did, reported)
		}
	}
}

// A service that is restarted with files that are half changed keeps them, even if the
// agent puts the previous ones back.
func TestRefreshWaitsForAChangeOfTheAgent(t *testing.T) {
	s := busyServer(t)
	locked := false
	other := New(s.Fake)
	other.root = s.root
	s.before = func(line string) {
		if strings.Contains(line, "restart") && !strings.Contains(line, refreshTimer) {
			release, err := other.acquireWithin(t.Context(), changeLock, time.Millisecond)
			if err == nil {
				release()
				t.Errorf("%q while the agent may change files", line)
			}
			locked = true
		}
	}
	if did, _ := s.refresh(); len(restarts(did)) != 3 || !locked {
		t.Errorf("did %q", did)
	}
}

func TestRefreshStopsAtABatchThatDoesNotComeBack(t *testing.T) {
	sites := func(broken int) (did, reported []string) {
		s := upgraded(t)
		unitOf(s, "z", "8.5")
		s.process("sp-fpm-sp_z_test_335c8e.service", 30, current, oldSSL)
		for i, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
			unitOf(s, name, "8.3")
			unit := "sp-fpm-" + userOf(name) + ".service"
			s.process(unit, 11+i, replaced)
			if i < broken {
				s.fail["systemctl restart "+unit] = "no"
			}
		}
		s.before = func(line string) {
			for i, name := range []string{"a", "b", "c", "d", "e"} {
				if i < broken && strings.Contains(line, "try-restart sp-fpm-sp_a_test_52dcf5.service") {
					s.states["sp-fpm-"+userOf(name)+".service"] = "failed failed"
				}
			}
		}
		did, reported = s.refreshWithin()
		return slices.DeleteFunc(did, func(c string) bool { return !strings.HasPrefix(c, "try-restart ") }), reported
	}
	did, reported := sites(5)
	wantCalls(t, did, []string{
		"try-restart sp-fpm-sp_a_test_52dcf5.service sp-fpm-sp_b_test_ae869e.service sp-fpm-sp_c_test_d1b4a3.service sp-fpm-sp_d_test_f69245.service sp-fpm-sp_e_test_73bf8a.service",
		"try-restart sp-fpm-sp_z_test_335c8e.service",
	})
	want := "error: not restarting sp-fpm-sp_f_test_a8f02d.service, sp-fpm-sp_g_test_a917a4.service: no site of PHP 8.3 that was restarted before them is known to run again"
	if !slices.Contains(reported, want) {
		t.Errorf("reported %q", reported)
	}
	// One that runs shows that the version does.
	did, _ = sites(4)
	if !slices.Contains(did, "try-restart sp-fpm-sp_f_test_a8f02d.service sp-fpm-sp_g_test_a917a4.service") {
		t.Errorf("did %q", did)
	}
}

// That systemd does not say how the services are is no proof that they run.
func TestRefreshStopsWhenItCannotTellWhetherABatchRuns(t *testing.T) {
	for name, failing := range map[string]string{"the first check": "try-restart sp-fpm-sp_a_test_52dcf5.service", "the second one": "restart sp-fpm-sp_e_test_73bf8a.service"} {
		t.Run(name, func(t *testing.T) {
			s := upgraded(t)
			s.fail["systemctl restart sp-fpm-"] = "no"
			for i, name := range []string{"a", "b", "c", "d", "e", "f"} {
				unitOf(s, name, "8.3")
				s.process("sp-fpm-"+userOf(name)+".service", 11+i, replaced)
			}
			s.before = func(line string) {
				if strings.Contains(line, "try-restart sp-fpm-sp_a_test_52dcf5.service") {
					for _, name := range []string{"a", "b", "c", "d", "e"} {
						s.states["sp-fpm-"+userOf(name)+".service"] = "failed failed"
					}
				}
				if strings.Contains(line, failing) {
					s.fail["systemctl show"] = "broken"
				}
			}
			did, reported := s.refreshWithin()
			if slices.Contains(did, "try-restart sp-fpm-sp_f_test_a8f02d.service") {
				t.Errorf("did %q", did)
			}
			all := strings.Join(reported, "\n")
			if !strings.Contains(all, "error: cannot tell whether sp-fpm-") || !strings.Contains(all, "error: not restarting sp-fpm-sp_f_test_a8f02d.service: no site") {
				t.Errorf("reported %q", reported)
			}
		})
	}
}

func TestAReloadingUnitRuns(t *testing.T) {
	s := upgraded(t)
	s.process("nginx.service", 20, "r-xp /usr/sbin/nginx", oldSSL)
	s.before = func(line string) {
		if strings.Contains(line, "try-restart") {
			s.states["nginx.service"] = "reloading reload"
		}
	}
	if _, reported := s.refresh(); strings.Contains(strings.Join(reported, ""), "error: ") {
		t.Errorf("reported %q", reported)
	}
}

// MariaDB must not stay on old files because a package manager is stuck.
func TestRefreshComesBackForMariaDB(t *testing.T) {
	errorsOf := func(reported []string) []string {
		return slices.DeleteFunc(slices.Clone(reported), func(m string) bool { return !strings.HasPrefix(m, "error: ") })
	}
	s := busyServer(t)
	s.held["/var/lib/dpkg/lock"] = true
	for hour := range 3 {
		waited(s, t, 61*time.Minute)
		did, reported := s.refresh()
		lines := errorsOf(reported)
		if len(lines) != 1 || !strings.Contains(lines[0], "mariadb.service") || !strings.Contains(lines[0], "a package manager still works") {
			t.Errorf("hour %d: %q", hour, lines)
		}
		if !slices.Contains(did, armed) {
			t.Errorf("hour %d: did %q", hour, did)
		}
		// The next runs of the hour say nothing.
		did, reported = s.refresh()
		wantCalls(t, did, []string{armed})
		if len(reported) != 0 {
			t.Errorf("hour %d: reported again %q", hour, reported)
		}
	}
}
