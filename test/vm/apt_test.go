//go:build vm

package vm

import (
	"context"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// recorder runs programs for real and notes which ones.
type recorder struct{ ran []string }

func (r *recorder) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	r.ran = append(r.ran, c.Path)
	return sysrun.Exec{}.Run(ctx, c)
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
	err := apt.Install(ctx, sysrun.Exec{}, func(m string) {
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
	debug := output(t, "/usr/bin/unattended-upgrade", "--dry-run", "--debug")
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
	err := apt.EnsureRepo(ctx, run, broken)
	if err == nil {
		t.Fatal("a repository signed by another key was accepted")
	}
	t.Logf("broken repository: %v", err)
	for _, path := range []string{"/etc/apt/sources.list.d/simple-panel-broken.sources", "/usr/share/keyrings/simple-panel-broken.gpg"} {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s was left behind", path)
		}
	}

	repos := []apt.Repo{apt.Sury, apt.Nginx, apt.MariaDB}
	for _, repo := range repos {
		if err := apt.EnsureRepo(ctx, run, repo); err != nil {
			t.Fatal(err)
		}
		ring := "/usr/share/keyrings/simple-panel-" + repo.Name + ".gpg"
		t.Logf("%s:\n%s", ring, output(t, "/usr/bin/gpg", "--homedir", t.TempDir(), "--show-keys", ring))
	}

	// Nothing to change: nothing written, no apt-get.
	source := "/etc/apt/sources.list.d/simple-panel-nginx.sources"
	before, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	run.ran = nil
	for _, repo := range repos {
		if err := apt.EnsureRepo(ctx, run, repo); err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || slices.Contains(run.ran, "/usr/bin/apt-get") {
		t.Errorf("a second run changed something or ran apt-get: %v", run.ran)
	}

	var progress []string
	pkgs := []string{"php8.4-fpm", "nginx", "mariadb-server"}
	if err := apt.Install(ctx, run, func(m string) { progress = append(progress, m) }, pkgs...); err != nil {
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
	run.ran = nil
	if err := apt.Install(ctx, run, nil, pkgs...); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(run.ran, "/usr/bin/apt-get") {
		t.Errorf("installed packages were installed again: %v", run.ran)
	}

	installWhileLocked(t, ctx, "/var/lib/apt/lists/lock", "tree")
	installWhileLocked(t, ctx, "/var/lib/dpkg/lock-frontend", "ncdu")

	// The cloud image has it already, a minimal installation may not.
	if err := apt.Install(ctx, run, nil, "unattended-upgrades"); err != nil {
		t.Fatal(err)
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
