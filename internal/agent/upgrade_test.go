package agent

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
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

// hook runs PostDpkg and returns what it did to units, and what it reported.
func (s *server) hook() (did, reported []string) {
	s.t.Helper()
	s.reset()
	s.PostDpkg(s.t.Context(), func(m string) { reported = append(reported, m) })
	for _, line := range s.lines() {
		if command, ok := strings.CutPrefix(line, "/usr/bin/systemctl "); ok {
			did = append(did, command)
		}
	}
	return did, reported
}

const (
	current  = "r-xp /usr/sbin/php-fpm8.3"
	replaced = "r-xp /usr/sbin/php-fpm8.3 (deleted)"
)

func upgraded(t *testing.T) *server {
	t.Helper()
	old := testDelay
	testDelay = time.Millisecond
	t.Cleanup(func() { testDelay = old })
	s := newServer(t)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		s.write(unitDir+"/sp-fpm-"+name+".service", "[Service]\n")
	}
	return s
}

func TestPostDpkgRestartsWhatUsesReplacedFiles(t *testing.T) {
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
	s.process("mariadb.service", 16, "r-xp /usr/sbin/mariadbd", "r-xp /usr/lib/aarch64-linux-gnu/libcrypto.so.3.dpkg-tmp (deleted)")

	did, reported := s.hook()
	did = slices.DeleteFunc(did, func(c string) bool { return strings.HasPrefix(c, "show ") })
	want := []string{
		"--no-block try-restart sp-fpm-a.service",
		"--no-block try-restart sp-fpm-c.service",
		"--no-block try-restart mariadb.service",
	}
	if !slices.Equal(did, want) {
		t.Errorf("did %q, want %q", did, want)
	}
	wantReports := []string{
		"restarting sp-fpm-a.service, which used a replaced /usr/sbin/php-fpm8.3",
		"restarting sp-fpm-c.service, which used a replaced /usr/lib/aarch64-linux-gnu/libssl.so.3",
		"not restarting sp-fpm-e.service, because its program /usr/sbin/php-fpm8.1 was removed",
		"restarting mariadb.service, which used a replaced /usr/lib/aarch64-linux-gnu/libcrypto.so.3",
	}
	if !slices.Equal(reported, wantReports) {
		t.Errorf("reported %q, want %q", reported, wantReports)
	}
}

func TestPostDpkgTestsNginxBeforeItsRestart(t *testing.T) {
	s := upgraded(t)
	s.process("nginx.service", 20, "r-xp /usr/sbin/nginx", "r-xp /usr/lib/x/libssl.so.3 (deleted)")
	s.reset()
	s.PostDpkg(t.Context(), func(string) {})
	lines := s.lines()
	test := slices.Index(lines, "/usr/sbin/nginx -t -q -c "+nginxConf)
	restart := slices.Index(lines, "/usr/bin/systemctl --no-block try-restart nginx.service")
	if test < 0 || restart < test {
		t.Errorf("%q", lines)
	}

	s.fail["nginx -t"] = "nginx: [emerg] unknown directive"
	did, reported := s.hook()
	if slices.ContainsFunc(did, func(c string) bool { return strings.Contains(c, "try-restart") }) {
		t.Errorf("a broken configuration was loaded: %q", did)
	}
	if len(reported) != 1 || !strings.Contains(reported[0], "unknown directive") || !strings.Contains(reported[0], "nginx.service") {
		t.Errorf("reported %q", reported)
	}
}

func TestPostDpkgMasksStockServices(t *testing.T) {
	s := upgraded(t)
	for _, unit := range []string{"php8.2-fpm.service", "php8.3-fpm.service", "php-common.service", "phpsessionclean.service"} {
		s.write("/usr/lib/systemd/system/"+unit, "")
	}
	if err := os.Symlink("/dev/null", s.at(unitDir+"/php8.3-fpm.service")); err != nil {
		t.Fatal(err)
	}
	did, reported := s.hook()
	did = slices.DeleteFunc(did, func(c string) bool { return strings.HasPrefix(c, "show ") })
	if !slices.Equal(did, []string{"mask --now php8.2-fpm.service"}) || len(reported) != 1 {
		t.Errorf("did %q, reported %q", did, reported)
	}
}

func TestPostDpkgBeforeSetupDoesNothing(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-a.service", 11, replaced)
	s.write("/usr/lib/systemd/system/php8.2-fpm.service", "")
	if err := os.Remove(s.at(nginxConf)); err != nil {
		t.Fatal(err)
	}
	s.reset()
	s.PostDpkg(t.Context(), func(m string) { t.Error(m) })
	if calls := s.Calls(); len(calls) != 0 {
		t.Errorf("%v", calls)
	}
}

func TestPostDpkgGoesOnAfterAFailure(t *testing.T) {
	s := upgraded(t)
	s.process("sp-fpm-a.service", 11, replaced)
	s.process("sp-fpm-b.service", 12, replaced)
	s.fail["try-restart sp-fpm-a.service"] = "Unit sp-fpm-a.service not found."
	did, reported := s.hook()
	if !slices.Contains(did, "--no-block try-restart sp-fpm-b.service") || !strings.Contains(strings.Join(reported, "\n"), "not found") {
		t.Errorf("did %q, reported %q", did, reported)
	}
	s.fail["systemctl show"] = "broken"
	if _, reported := s.hook(); len(reported) == 0 {
		t.Error("a failure was not reported")
	}
}
