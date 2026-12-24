package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// scripted adds one to /proc that has begun so many seconds after the start of the server.
func (s *server) scripted(pid, parent, uid, began int, command ...string) {
	s.t.Helper()
	dir := fmt.Sprintf("/proc/%d/", pid)
	s.write(dir+"status", fmt.Sprintf("Name:\tx\nState:\tS (sleeping)\nPid:\t%d\nPPid:\t%d\nUid:\t%[3]d\t%[3]d\t%[3]d\t%[3]d\n", pid, parent, uid))
	s.write(dir+"cmdline", strings.Join(command, "\x00")+"\x00")
	s.write(dir+"stat", fmt.Sprintf("%d (a) b) S %d 1 1 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 %d 1 1\n", pid, parent, began*100))
}

func TestWhichScriptIsRunning(t *testing.T) {
	s := newServer(t)
	s.now = func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) }
	s.write("/proc/uptime", "9000.00 1.00\n")
	s.scripted(1, 0, 0, 0, "/sbin/init")
	s.scripted(50, 1, 1234, 100, "sh", "/var/lib/dpkg/info/evil.postinst") // of a site
	if got, err := s.packageScript(); got != nil || err != nil {
		t.Errorf("nobody installs anything: %+v, %v", got, err)
	}
	s.scripted(60, 1, 0, 1700, "/usr/bin/dpkg", "--configure", "-a")
	if got, err := s.packageScript(); err != nil || got == nil || got.Command != "/usr/bin/dpkg --configure -a" || got.PID != "60" || got.Package != "" {
		t.Errorf("dpkg itself: %+v, %v", got, err)
	}
	s.scripted(61, 60, 0, 1800, "/usr/bin/perl", "-w", "/usr/share/debconf/frontend", "/var/lib/dpkg/info/mariadb-server.postinst", "configure", "1:12.3")
	s.scripted(62, 61, 0, 1801, "/bin/sh", "/var/lib/dpkg/info/mariadb-server.postinst", "configure", "1:12.3")
	s.scripted(63, 62, 0, 1900, "systemctl", "start\x1b[31m", "mariadb.service")
	got, err := s.packageScript()
	if err != nil || got == nil || got.Package != "mariadb-server" || got.PID != "61" || !strings.HasSuffix(got.Command, "mariadb-server.postinst configure 1:12.3") || got.Waits != "systemctl start[31m mariadb.service" ||
		!got.Since.Equal(time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("%+v, %v", got, err)
	}
}
