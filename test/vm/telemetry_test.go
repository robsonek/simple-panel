//go:build vm

package vm

import (
	"bytes"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	hostsFile     = "/etc/hosts"
	telemetryName = "telemetry.sury.org"
)

// dnsWatch sees every DNS query of this server, on all of its networks.
type dnsWatch struct {
	t         *testing.T
	addresses []string // of telemetryName
	log       string
}

func watchDNS(t *testing.T) *dnsWatch {
	t.Helper()
	addresses, err := net.DefaultResolver.LookupIP(t.Context(), "ip", telemetryName)
	if err != nil || len(addresses) == 0 {
		t.Fatalf("this test needs the internet: %v", err)
	}
	w := &dnsWatch{t: t, log: filepath.Join(t.TempDir(), "dns")}
	// PHP takes only one of them, and that of IPv6 if there is one, to which a VM has no way. So all of
	// them are at the computer outside, and the test sends no report to anybody.
	outsideNetwork(t)
	for _, a := range addresses {
		w.addresses = append(w.addresses, a.String())
		family, bits, via := "-4", "/32", clientIP(2)
		if a.To4() == nil {
			family, bits, via = "-6", "/128", "fd00:5::2"
		}
		output(t, "/usr/sbin/ip", "-n", outside, "addr", "add", a.String()+bits, "dev", "lo")
		output(t, "/usr/sbin/ip", family, "route", "add", a.String()+bits, "via", via, "dev", "sp0")
	}
	file, err := os.Create(w.log)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	filter := []string{"port", "53"}
	for _, a := range w.addresses {
		filter = append(filter, "or", "host", a)
	}
	cmd := exec.Command("/usr/bin/tcpdump", append([]string{"-i", "any", "-n", "-l", "--immediate-mode"}, filter...)...)
	cmd.Stdout = file
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	// It sees both kinds, or its silence would prove nothing.
	eventually(t, "tcpdump sees queries", func() bool {
		net.DefaultResolver.LookupIP(t.Context(), "ip4", "packages.sury.org")
		return strings.Contains(string(readOptional(w.log)), "packages.sury.org")
	})
	return w
}

// reports returns the queries of PHP so far that have stayed on this server, and those that have left
// it, also such for the address of the name.
func (w *dnsWatch) reports() (kept, left []string) {
	w.t.Helper()
	time.Sleep(time.Second) // PHP does not wait for an answer
	local := regexp.MustCompile(` lo +\w+ +IP 127\.0\.0\.1\.\d+ > 127\.0\.0\.1\.53: .* TXT\? `)
	for line := range strings.Lines(string(readOptional(w.log))) {
		switch {
		case local.MatchString(line):
			kept = append(kept, line)
		case strings.Contains(line, telemetryName), slices.ContainsFunc(w.addresses, func(a string) bool { return strings.Contains(line, "> "+a+".") }):
			left = append(left, line)
		}
	}
	return kept, left
}

func TestPHPReportsNothing(t *testing.T) {
	needCleanBase(t)
	stopDailyApt(t)
	freshInstall(t)
	aptGet(t, "update")
	aptGet(t, "install", "tcpdump")
	w := watchDNS(t)
	// No line break at its end, which must stay like that.
	original := append(bytes.TrimRight(readOptional(hostsFile), "\n"), "\n10.9.8.7 db.internal"...)
	if err := os.WriteFile(hostsFile, original, 0o644); err != nil {
		t.Fatal(err)
	}
	line := func() string {
		t.Helper()
		data := readOptional(hostsFile)
		first, rest, _ := bytes.Cut(data, []byte("\n"))
		if bytes.Equal(data, original) {
			return ""
		}
		if !bytes.Equal(rest, original) || !bytes.HasPrefix(first, []byte("0.0.0.0 "+telemetryName+" # simple-panel: ")) {
			t.Errorf("%s:\n%s", hostsFile, data)
		}
		checkOwner(t, hostsFile, 0, 0, 0o644)
		return string(first)
	}
	silent := func(what string) {
		t.Helper()
		if _, left := w.reports(); len(left) > 0 {
			t.Fatalf("%s: these have left the server:\n%s", what, strings.Join(left, ""))
		}
	}

	_, public := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	if line() == "" || strings.Count(string(out), "sudo simple-panel telemetry allow") != 1 {
		t.Errorf("simple-panel setup:\n%s", out)
	}
	silent("the setup")

	ref := api.PHPRef{Version: parse(t, ident.ParsePHPVersion, "8.4")}
	if _, err := call[struct{}](t, api.OpPHPInstall, ref); err != nil {
		t.Fatal(err)
	}
	silent("the installation of a version")
	refreshed(t)
	spec := phpSpec(t, "reports.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo PHP_VERSION;`)
	answersPHP(t, spec, "8.4")
	unit := fpmUnit(spec) + ".service"
	reload := func() { t.Helper(); output(t, "/usr/bin/systemctl", "reload", unit) }
	kept, _ := w.reports()
	if len(kept) == 0 {
		t.Error("no report has stayed here so far")
	}
	// One after the other: a reload is over for systemd before PHP has begun anew, and a restart would come before its report.
	for _, step := range []struct {
		what string
		do   func()
	}{
		{"a reload", reload},
		{"a restart", func() { output(t, "/usr/bin/systemctl", "restart", unit) }},
		{"a test of the configuration", func() { output(t, "/usr/sbin/php-fpm8.4", "--test") }},
	} {
		before := len(kept)
		step.do()
		within(t, 20*time.Second, "a report of "+step.what+" has stayed here", func() bool { kept, _ = w.reports(); return len(kept) > before })
	}
	answersPHP(t, spec, "8.4")
	silent("a site")
	t.Logf("%d reports stayed here, the last one: %s", len(kept), kept[len(kept)-1])
	if got := mustRun(t, "telemetry"); !strings.Contains(string(got), "stay on this server") {
		t.Errorf("simple-panel telemetry: %s", got)
	}

	// As at the start of a server whose provider writes the file anew.
	restartAgent := func() {
		t.Helper()
		output(t, "/usr/bin/systemctl", "restart", agentUnit)
		waitActive(t, agentUnit)
	}
	if err := os.WriteFile(hostsFile, original, 0o644); err != nil {
		t.Fatal(err)
	}
	restartAgent()
	eventually(t, "the agent puts the line back", func() bool { return line() != "" })

	// What cannot be replaced in one step stays as it is, and only a warning says so.
	names := func() string { t.Helper(); return output(t, "/usr/bin/ls", "-A", "/etc") }
	present := readOptional(hostsFile)
	for name, tt := range map[string]struct{ on, off []string }{
		"is a mount":        {[]string{"/usr/bin/mount", "--bind", hostsFile, hostsFile}, []string{"/usr/bin/umount", hostsFile}},
		"cannot be changed": {[]string{"/usr/bin/chattr", "+i", hostsFile}, []string{"/usr/bin/chattr", "-i", hostsFile}},
	} {
		list := names()
		output(t, tt.on[0], tt.on[1:]...)
		out, err := simplePanel("telemetry", "allow")
		if err == nil || !strings.Contains(out, name) || !bytes.Equal(readOptional(hostsFile), present) || names() != list {
			t.Errorf("%s: allow: %v %s", name, err, out)
		}
		restartAgent() // which tries the same
		eventually(t, "the agent warns", func() bool { return strings.Contains(journalOf(t, agentUnit), name) })
		if !bytes.Equal(readOptional(hostsFile), present) || names() != list {
			t.Errorf("%s: the agent has changed something", name)
		}
		output(t, tt.off[0], tt.off[1:]...)
		mustRun(t, "telemetry", "block")
	}
	silent("the agent")

	pid := property(t, unit, "MainPID")
	if got := mustRun(t, "telemetry", "allow"); line() != "" || !strings.Contains(string(got), "next start or reload") {
		t.Errorf("allowed: %s", got)
	}
	silent("the command alone")
	if now := property(t, unit, "MainPID"); now != pid {
		t.Errorf("the command has restarted PHP: %s, then %s", pid, now)
	}
	reload()
	// Looking the name up is not a report yet.
	report := regexp.MustCompile(` sp0 +Out +IP6? \S+ > \S+\.53: .* TXT\? \S+\.telemetry\.sury\.org\. `)
	var left []string
	within(t, 30*time.Second, "a report leaves the server once it is allowed", func() bool {
		_, left = w.reports()
		return report.MatchString(strings.Join(left, ""))
	})
	if !report.MatchString(strings.Join(left, "")) {
		t.Fatalf("it has not: %s", left)
	}
	t.Logf("allowed: %s", strings.Join(left, ""))
	restartAgent()
	eventually(t, "the agent has begun", func() bool { _, err := call[api.PHPList](t, api.OpPHPList, struct{}{}); return err == nil })
	if line() != "" {
		t.Error("the agent has added the line again")
	}

	mustRun(t, "telemetry", "block")
	_, left = w.reports()
	reload()
	if _, now := w.reports(); line() == "" || len(now) != len(left) {
		t.Errorf("blocked again: %d reports have left the server, then %d", len(left), len(now))
	}
	if _, err := os.Lstat("/etc/simple-panel/telemetry-allowed"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the record is still there: %v", err)
	}
	answersPHP(t, spec, "8.4")
}
