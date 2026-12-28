//go:build vm

package vm

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// recorder runs programs for real and notes their command lines.
type recorder struct {
	ran []string
	// before, if set, is called before a program starts.
	before func(sysrun.Cmd)
}

func (r *recorder) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	r.ran = append(r.ran, c.Path+" "+strings.Join(c.Args, " "))
	if r.before != nil {
		r.before(c)
	}
	return sysrun.Exec{}.Run(ctx, c)
}

// updated reports whether "apt-get update" or an installation ran.
func (r *recorder) updated() bool {
	return slices.ContainsFunc(r.ran, func(line string) bool {
		return strings.HasPrefix(line, "/usr/bin/apt-get ") && line != "/usr/bin/apt-get indextargets"
	})
}

// candidate is the version apt would install, or "(none)".
func candidate(t *testing.T, pkg string) string {
	t.Helper()
	policy := output(t, "/usr/bin/apt-cache", "policy", pkg)
	_, rest, ok := strings.Cut(policy, "Candidate: ")
	if !ok {
		t.Fatalf("no candidate of %s:\n%s", pkg, policy)
	}
	version, _, _ := strings.Cut(rest, "\n")
	return version
}

// candidateFrom reports whether the version apt would install is one that the
// repository offers.
func candidateFrom(t *testing.T, pkg string, repo apt.Repo) bool {
	t.Helper()
	want := candidate(t, pkg)
	for line := range strings.Lines(output(t, "/usr/bin/apt-cache", "madison", pkg)) {
		if f := strings.Split(line, "|"); len(f) == 3 &&
			strings.TrimSpace(f[1]) == want && strings.Contains(f[2], strings.TrimSuffix(repo.URI, "/")) {
			return true
		}
	}
	return false
}

// version is the installed version of a package, or "" if it is not installed.
func version(t *testing.T, pkg string) string {
	t.Helper()
	out, _ := exec.Command("/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status} ${Version}", pkg).Output()
	v, ok := strings.CutPrefix(string(out), "installed ")
	if !ok {
		return ""
	}
	return v
}

// interruptDpkg leaves dpkg as a power cut in the middle of an installation
// would: the postinst of a package kills dpkg the first time it runs.
func interruptDpkg(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	debian := filepath.Join(dir, "half", "DEBIAN")
	if err := os.MkdirAll(debian, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"control":  "Package: sp-half\nVersion: 1\nArchitecture: all\nMaintainer: test <test@localhost>\nDescription: test\n",
		"postinst": "#!/bin/sh\nif [ ! -e /run/sp-half ]; then touch /run/sp-half; kill -9 $PPID; fi\n",
	} {
		if err := sysruntest.WriteProgram(filepath.Join(debian, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	deb := filepath.Join(dir, "half.deb")
	output(t, "/usr/bin/dpkg-deb", "--build", filepath.Join(dir, "half"), deb)
	if out, err := exec.Command("/usr/bin/dpkg", "-i", deb).CombinedOutput(); err == nil {
		t.Fatalf("dpkg was not interrupted:\n%s", out)
	}
	if v := version(t, "sp-half"); v != "" {
		t.Fatalf("sp-half is installed (%s) after the interruption", v)
	}
}

// output runs a program that has to succeed and returns what it printed.
func output(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// holdDailyApt waits for apt-daily and apt-daily-upgrade, which systemd starts
// whenever their timers are due, and keeps them waiting until release. A test
// that runs apt or unattended-upgrade would otherwise meet their locks now and
// then. It takes the lock that their script takes.
func holdDailyApt(t *testing.T) (release func()) {
	t.Helper()
	f, err := os.OpenFile("/var/lib/apt/daily_lock", os.O_RDWR|os.O_CREATE, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Minute); ; time.Sleep(time.Second) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }
		}
		if err != syscall.EWOULDBLOCK || time.Now().After(deadline) {
			f.Close()
			t.Fatalf("the daily run of apt does not end: %v", err)
		}
	}
}

// stopDailyApt turns the daily runs of apt off and waits for the present one, for
// a test that expects no packages to change but those that it installs.
func stopDailyApt(t *testing.T) {
	t.Helper()
	output(t, "/usr/bin/systemctl", "stop", "apt-daily.timer", "apt-daily-upgrade.timer")
	holdDailyApt(t)()
}

// idleDailyApt leaves the timers of the daily upgrades alone, which the setup turns on, but has them
// start nothing: that would upgrade libc and with it start systemd again, at any moment.
func idleDailyApt(t *testing.T) {
	t.Helper()
	for _, name := range []string{"apt-daily", "apt-daily-upgrade"} {
		dir := "/run/systemd/system/" + name + ".service.d"
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/idle.conf", []byte("[Service]\nExecStartPre=\nExecStart=\nExecStart=/bin/true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/systemctl", "stop", name+".service")
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
}

// unattendedUpgrade runs unattended-upgrade once no daily run of apt is at it.
func unattendedUpgrade(t *testing.T, args ...string) string {
	t.Helper()
	defer holdDailyApt(t)()
	return output(t, "/usr/bin/unattended-upgrade", args...)
}

// lockFile takes the lock that apt and dpkg take, until the returned function
// is called.
func lockFile(t *testing.T, path string) (unlock func() error) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f.Close
}

// installWhileLocked installs pkg while another process seems to hold a lock.
func installWhileLocked(t *testing.T, ctx context.Context, lock, pkg string) {
	t.Helper()
	unlock := lockFile(t, lock)
	var messages []string
	err := apt.Install(ctx, sysruntest.Changer{Runner: sysrun.Exec{}}, func(m string) {
		messages = append(messages, m)
		if m == "Waiting for another package operation to finish" {
			time.AfterFunc(2*time.Second, func() { unlock() })
		}
	}, pkg)
	if err != nil {
		t.Fatalf("install %s: %v", pkg, err)
	}
	if !slices.Contains(messages, "Waiting for another package operation to finish") {
		t.Errorf("%s: no waiting message in %q", lock, messages)
	}
	if !slices.ContainsFunc(messages, func(m string) bool { return strings.HasPrefix(m, "Setting up "+pkg+" ") }) {
		t.Errorf("no progress of the installation in %q", messages)
	}
}

// dryRun configures unattended-upgrades for repos and asks it which origins it
// allows, and which of the upstream sites it refuses.
func dryRun(t *testing.T, repos []apt.Repo) (allowed string, refused []string) {
	t.Helper()
	if err := sysrun.WriteFile("/etc/apt/apt.conf.d/52simple-panel-unattended-upgrades", apt.RenderOrigins(repos), 0o644, 0, 0); err != nil {
		t.Fatal(err)
	}
	debug := unattendedUpgrade(t, "--dry-run", "--debug")
	_, allowed, ok := strings.Cut(debug, "Allowed origins are: ")
	if !ok {
		t.Fatalf("no allowed origins in:\n%s", debug)
	}
	allowed, _, _ = strings.Cut(allowed, "\n")
	for _, site := range []string{"packages.sury.org", "nginx.org", "dlm.mariadb.com"} {
		// It names the list file of every index that no pattern allows.
		for line := range strings.Lines(debug) {
			if strings.HasPrefix(line, "Marking not allowed") && strings.Contains(line, "/lists/"+site+"_") {
				refused = append(refused, site)
				break
			}
		}
	}
	return allowed, refused
}

func TestReposInstall(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
	defer cancel()
	// A fresh VM may still be setting itself up.
	exec.Command("cloud-init", "status", "--wait").Run()
	run := &recorder{}

	// A repository whose signature the pinned key does not verify.
	broken := apt.Sury
	broken.Name, broken.KeyURL, broken.Fingerprints = "broken", apt.Nginx.KeyURL, apt.Nginx.Fingerprints
	err := apt.EnsureRepo(ctx, sysruntest.Changer{Runner: run}, broken, nil)
	if err == nil {
		t.Fatal("a repository signed by another key was accepted")
	}
	t.Logf("broken repository: %v", err)
	if !strings.Contains(err.Error(), "is not signed") && !strings.Contains(err.Error(), "Missing key") {
		t.Errorf("the repository was refused for another reason: %v", err)
	}
	for _, path := range []string{"/etc/apt/sources.list.d/simple-panel-broken.sources", "/usr/share/keyrings/simple-panel-broken.gpg"} {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s was left behind", path)
		}
	}

	// The same repository, configured by hand with a keyring of its own.
	const other = "/etc/apt/sources.list.d/php.list"
	addOther := func() {
		line := "deb [signed-by=/usr/share/keyrings/other.gpg] " + apt.Sury.URI + " trixie main\n"
		if err := os.WriteFile(other, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	conflicting := func() {
		t.Helper()
		err := apt.EnsureRepo(ctx, sysruntest.Changer{Runner: run}, apt.Sury, nil)
		if err == nil || !strings.Contains(err.Error(), "Conflicting values set for option Signed-By") {
			t.Fatalf("a conflicting source: %v", err)
		}
		t.Logf("conflicting source: %v", err)
	}
	addOther()
	conflicting()
	if _, err := os.Lstat("/etc/apt/sources.list.d/simple-panel-sury.sources"); err == nil {
		t.Error("the conflicting source was left behind")
	}
	output(t, "/usr/bin/apt-get", "indextargets")
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}

	repos := []apt.Repo{apt.Sury, apt.Nginx, apt.MariaDB}
	for _, repo := range repos {
		if err := apt.EnsureRepo(ctx, sysruntest.Changer{Runner: run}, repo, nil); err != nil {
			t.Fatal(err)
		}
		ring := "/usr/share/keyrings/simple-panel-" + repo.Name + ".gpg"
		t.Logf("%s:\n%s", ring, output(t, "/usr/bin/gpg", "--homedir", t.TempDir(), "--show-keys", ring))
	}

	// Nothing to change: nothing written, nothing downloaded.
	source := "/etc/apt/sources.list.d/simple-panel-nginx.sources"
	before, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	run.ran = nil
	for _, repo := range repos {
		if err := apt.EnsureRepo(ctx, sysruntest.Changer{Runner: run}, repo, nil); err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || run.updated() {
		t.Errorf("a second run changed something or ran apt-get update: %v", run.ran)
	}
	// Added later, the other source is noticed as well.
	addOther()
	conflicting()
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}

	// Everything these two publish today belongs to them, so what the
	// preferences refuse is shown with narrower lists.
	for _, pkg := range []string{"nginx-module-njs", "galera-4"} {
		if candidate(t, pkg) == "(none)" {
			t.Errorf("%s is not a candidate", pkg)
		}
	}
	// Debian has a galera-4 of its own; MariaDB's is newer.
	if !candidateFrom(t, "galera-4", apt.MariaDB) {
		t.Errorf("galera-4 has the candidate %s, want MariaDB's", candidate(t, "galera-4"))
	}
	narrowNginx, narrowMariaDB := apt.Nginx, apt.MariaDB
	narrowNginx.Packages = []string{"nginx"}
	narrowMariaDB.Packages = []string{"mariadb-*"}
	for _, repo := range []apt.Repo{narrowNginx, narrowMariaDB} {
		if err := apt.EnsureRepo(ctx, sysruntest.Changer{Runner: run}, repo, nil); err != nil {
			t.Fatal(err)
		}
	}
	// What the narrowed lists leave out is gone, or comes from Debian.
	if v := candidate(t, "nginx-module-njs"); v != "(none)" {
		t.Errorf("nginx-module-njs has the candidate %s, though nginx.org may not offer it", v)
	}
	if candidateFrom(t, "galera-4", apt.MariaDB) {
		t.Errorf("galera-4 has the candidate %s, though MariaDB may not offer it", candidate(t, "galera-4"))
	}
	for _, repo := range []apt.Repo{apt.Nginx, apt.MariaDB} {
		if err := apt.EnsureRepo(ctx, sysruntest.Changer{Runner: run}, repo, nil); err != nil {
			t.Fatal(err)
		}
	}

	var progress []string
	pkgs := []string{"php8.4-fpm", "nginx", "mariadb-server"}
	if err := apt.Install(ctx, sysruntest.Changer{Runner: run}, func(m string) { progress = append(progress, m) }, pkgs...); err != nil {
		t.Fatal(err)
	}
	t.Logf("progress:\n%s", strings.Join(progress, "\n"))
	for pkg, uri := range map[string]string{"php8.4-fpm": apt.Sury.URI, "nginx": apt.Nginx.URI, "mariadb-server": apt.MariaDB.URI} {
		policy := output(t, "/usr/bin/apt-cache", "policy", pkg)
		// The sources of the installed version follow its "***" line.
		_, installed, ok := strings.Cut(policy, "***")
		lines := strings.Split(installed, "\n")
		if !ok || len(lines) < 2 || !strings.Contains(lines[1], strings.TrimSuffix(uri, "/")) {
			t.Errorf("%s was not installed from %s:\n%s", pkg, uri, policy)
		}
	}
	// The preferences leave everything the servers need.
	for _, pkg := range []string{"mariadb-common", "libmariadb3", "mysql-common", "mariadb-server-core"} {
		if v := version(t, pkg); !strings.Contains(v, "maria") {
			t.Errorf("%s has version %q, want MariaDB's", pkg, v)
		}
	}
	t.Logf("galera-4 %q", version(t, "galera-4"))
	output(t, "/usr/bin/apt-get", "check")
	run.ran = nil
	if err := apt.Install(ctx, sysruntest.Changer{Runner: run}, nil, pkgs...); err != nil {
		t.Fatal(err)
	}
	if run.updated() {
		t.Errorf("installed packages were installed again: %v", run.ran)
	}

	// An older nginx must stay when something else is installed beside it.
	var versions []string
	for line := range strings.Lines(output(t, "/usr/bin/apt-cache", "madison", "nginx")) {
		if f := strings.Split(line, "|"); len(f) == 3 && strings.Contains(f[2], "nginx.org") {
			versions = append(versions, strings.TrimSpace(f[1]))
		}
	}
	if len(versions) < 2 {
		t.Fatalf("nginx.org offers %q", versions)
	}
	aptGet(t, "install", "--allow-downgrades", "nginx="+versions[1])
	if err := apt.Install(ctx, sysruntest.Changer{Runner: run}, nil, "nginx", "jq"); err != nil {
		t.Fatal(err)
	}
	if v := version(t, "nginx"); v != versions[1] || version(t, "jq") == "" {
		t.Errorf("nginx is %s, want %s still; jq is %q", v, versions[1], version(t, "jq"))
	}

	installWhileLocked(t, ctx, "/var/lib/apt/lists/lock", "tree")
	installWhileLocked(t, ctx, "/var/lib/dpkg/lock-frontend", "ncdu")

	// The cloud image has it already, a minimal installation may not.
	if err := apt.Install(ctx, sysruntest.Changer{Runner: run}, nil, "unattended-upgrades"); err != nil {
		t.Fatal(err)
	}

	// dpkg was interrupted, and another process holds its lock when the repair
	// starts.
	interruptDpkg(t)
	var messages []string
	locked := false
	run.before = func(c sysrun.Cmd) {
		if c.Path == "/usr/bin/dpkg" && !locked {
			locked = true
			unlock := lockFile(t, "/var/lib/dpkg/lock-frontend")
			time.AfterFunc(2*time.Second, func() { unlock() })
		}
	}
	run.ran = nil
	if err := apt.Install(ctx, sysruntest.Changer{Runner: run}, func(m string) { messages = append(messages, m) }, "sl"); err != nil {
		t.Fatal(err)
	}
	run.before = nil
	repairs := 0
	for _, line := range run.ran {
		if strings.HasPrefix(line, "/usr/bin/dpkg ") {
			repairs++
		}
	}
	for _, want := range []string{"Finishing an interrupted package installation", "Waiting for another package operation to finish"} {
		if !slices.Contains(messages, want) {
			t.Errorf("no %q in %q", want, messages)
		}
	}
	if !locked || repairs < 2 || version(t, "sp-half") != "1" || version(t, "sl") == "" {
		t.Errorf("repairs %d, sp-half %q, sl %q", repairs, version(t, "sp-half"), version(t, "sl"))
	}

	// With nginx alone the other two are refused, which shows that the check
	// below can see a repository that the patterns do not match.
	_, refused := dryRun(t, []apt.Repo{apt.Nginx})
	if want := []string{"packages.sury.org", "dlm.mariadb.com"}; !slices.Equal(refused, want) {
		t.Errorf("refused with nginx alone: %q, want %q", refused, want)
	}
	allowed, refused := dryRun(t, repos)
	t.Logf("allowed origins: %s", allowed)
	for _, want := range []string{
		"origin=deb.sury.org,codename=trixie,site=packages.sury.org",
		"origin=nginx,codename=trixie,site=nginx.org",
		"origin=MariaDB,codename=trixie,site=dlm.mariadb.com",
		"label=Debian-Security",
	} {
		if !strings.Contains(allowed, want) {
			t.Errorf("%q is not allowed: %q", want, allowed)
		}
	}
	if options := output(t, "/usr/bin/apt-config", "dump", "DPkg::Options"); !strings.Contains(options, "--force-confold") || !strings.Contains(options, "--force-confdef") {
		t.Errorf("DPkg::Options of unattended-upgrades:\n%s", options)
	}
	// The patterns must also match what the repositories say about themselves.
	if len(refused) != 0 {
		t.Errorf("refused: %q", refused)
	}

	const match = `import re, sys
patterns, names = sys.argv[1:4], sys.argv[4:]
print(" ".join(n for n in names if any(re.match(p, n) for p in patterns)))`
	blocked := output(t, "/usr/bin/python3", append(append([]string{"-I", "-c", match}, apt.Sury.Unversioned...),
		"php", "php-fpm", "php-mysql", "libapache2-mod-php", "libphp-embed",
		"php8.4", "php8.4-fpm", "php-common", "libapache2-mod-php8.4")...)
	if want := "php php-fpm php-mysql libapache2-mod-php libphp-embed"; strings.TrimSpace(blocked) != want {
		t.Errorf("blacklisted: %q, want %q", strings.TrimSpace(blocked), want)
	}

	if out, err := exec.Command("pgrep", "-a", "gpg-agent|keyboxd|dirmngr").Output(); err == nil {
		t.Errorf("GnuPG daemons are left running:\n%s", out)
	}
}
