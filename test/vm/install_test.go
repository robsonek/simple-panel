//go:build vm

package vm

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// run.sh builds these repositories on the host with build-repo.sh and temporary
// keys A, B and C, for tests named *InstallFrom*:
//
//	repo     version 1, signed with A; the package ships A
//	new      repo with version 2 added, which ships A and B, signed with A
//	rotated  new, signed with B
//	other    version 1, signed with B
//	lost     version 1, signed with C, which no server knows
const (
	reposTar = "/tmp/repos.tar"
	reposDir = "/srv/sp-repos"
	repoURL  = "http://repo.test:8000"

	repoKeyring = "/usr/share/keyrings/simple-panel-archive-keyring.asc"
	repoSource  = "/etc/apt/sources.list.d/simple-panel.sources"
	repoPin     = "/etc/apt/preferences.d/simple-panel.pref"
)

// packageServer is the web server that the repository is uploaded to.
type packageServer struct {
	dir       atomic.Pointer[string]
	installer atomic.Pointer[string] // the install.sh it offers
}

func (s *packageServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/install.sh" {
		http.ServeFile(w, r, *s.installer.Load())
		return
	}
	http.FileServer(http.Dir(*s.dir.Load())).ServeHTTP(w, r)
}

// publish makes the server offer a repository and its install.sh.
func (s *packageServer) publish(dir string) {
	installer := filepath.Join(dir, "install.sh")
	s.dir.Store(&dir)
	s.installer.Store(&installer)
}

func servePackages(t *testing.T) *packageServer {
	t.Helper()
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/tar", "-xf", reposTar, "-C", reposDir)
	hosts, err := os.OpenFile("/etc/hosts", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hosts.Close()
	if _, err := io.WriteString(hosts, "127.0.0.1 repo.test\n"); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:8000")
	if err != nil {
		t.Fatal(err)
	}
	s := &packageServer{}
	s.publish(reposDir + "/repo")
	server := &http.Server{Handler: s}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return s
}

// oneLine does what "curl -fsSL URL/install.sh | sudo bash -s -- args" does.
func oneLine(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	curl := exec.CommandContext(ctx, "/usr/bin/curl", "-fsSL", repoURL+"/install.sh")
	bash := exec.CommandContext(ctx, "/bin/bash", append([]string{"-s", "--"}, args...)...)
	script, err := curl.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	bash.Stdin = script
	if err := curl.Start(); err != nil {
		t.Fatal(err)
	}
	out, err := bash.CombinedOutput()
	if fetch := curl.Wait(); fetch != nil {
		t.Fatalf("curl: %v\n%s", fetch, out)
	}
	return string(out), err
}

func checkNotInstalled(t *testing.T) {
	t.Helper()
	if got := version(t, "simple-panel"); got != "" {
		t.Errorf("simple-panel %s is installed", got)
	}
	if _, err := os.Lstat("/usr/bin/simple-panel"); err == nil {
		t.Error("/usr/bin/simple-panel is there")
	}
	for _, path := range []string{"/etc/simple-panel/setup.json", api.SocketPath} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("expected no %s after the refused installation, got %v", path, err)
		}
	}
	if reaches(clientIP(2), serverIP, 443) || reaches("fd00:5::2", serverIPv6, 443) {
		t.Error("the panel port is open after the refused installation")
	}
}

// tampered is the repository with packages that were changed on the web server:
// same names and sizes, other content.
func tampered(t *testing.T) string {
	t.Helper()
	dir := "/srv/sp-tampered"
	output(t, "/usr/bin/cp", "-a", reposDir+"/repo", dir)
	debs, err := filepath.Glob(dir + "/pool/main/s/simple-panel/*.deb")
	if err != nil || len(debs) == 0 {
		t.Fatal("no packages: ", err)
	}
	for _, deb := range debs {
		data, err := os.ReadFile(deb)
		if err != nil {
			t.Fatal(err)
		}
		data[len(data)/2] ^= 1
		if err := os.WriteFile(deb, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// stopAptTimers ends the daily runs of apt, which the setup turns on and which
// start at once. The test does their work itself, and their locks would get in
// its way.
func stopAptTimers(t *testing.T) {
	t.Helper()
	output(t, "/usr/bin/systemctl", "stop", "apt-daily.timer", "apt-daily-upgrade.timer")
	for deadline := time.Now().Add(10 * time.Minute); ; time.Sleep(time.Second) {
		states := property(t, "apt-daily.service", "ActiveState") + " " + property(t, "apt-daily-upgrade.service", "ActiveState")
		// Both run once and end.
		if states == "inactive inactive" || states == "failed inactive" || states == "inactive failed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daily runs of apt do not end: %s", states)
		}
	}
}

// aptUpdate reads the panel's repository and fails on any problem with it.
func aptUpdate(t *testing.T) {
	t.Helper()
	aptGet(t, "update", "-o", "Dir::Etc::sourcelist="+repoSource, "-o", "Dir::Etc::sourceparts=-",
		"-o", "APT::Get::List-Cleanup=0", "-o", "APT::Update::Error-Mode=any")
}

func checkVersion(t *testing.T, want string) {
	t.Helper()
	checkInstalled(t, want)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	for _, unit := range []string{agentUnit, serveUnit} {
		eventually(t, unit+" runs the installed program", func() bool {
			exe, err := os.Readlink("/proc/" + property(t, unit, "MainPID") + "/exe")
			return err == nil && exe == "/usr/bin/simple-panel"
		})
	}
	if got := strings.TrimSpace(output(t, "/usr/bin/simple-panel", "version")); got != want {
		t.Errorf("simple-panel version says %s, want %s", got, want)
	}
}

// firstCommand is that of docs/installation.md on a server on which nobody has done anything yet, typed by root, or by another
// user with sudo. A no changes nothing.
func firstCommand(t *testing.T, name string) {
	t.Helper()
	exec.Command("cloud-init", "status", "--wait").Run()
	if err := os.Remove("/usr/bin/simple-panel"); err != nil {
		t.Fatal(err)
	}
	servePackages(t)
	startedByAdmin(t)
	_, public := newKey(t, name)
	root, sudo := []string{}, "sudo "
	if name == "root" {
		startedBy(t, "")
		sudo = ""
	} else {
		root = []string{"/usr/sbin/runuser", "-u", name, "--"}
	}
	page, err := os.ReadFile("/tmp/installation.md") // run.sh puts it there
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://robsonek.github.io/simple-panel"
	line := sudo + "apt update && " + sudo + "apt install -y curl && curl -fsSL " + url + "/install.sh | " + sudo + "bash"
	if !strings.Contains(string(page), "\n"+line+"\n") {
		t.Fatalf("docs/installation.md does not have the line %s", line)
	}
	line = strings.ReplaceAll(line, url, repoURL) + " -s -- --admin-key '" + public + "'"
	// Each answer comes once its question is there, as from a person. What is typed before that, the sudo of "apt update" can read from
	// the terminal and give to apt, and then it is gone.
	types := func(answers ...string) (string, error) {
		t.Helper()
		p := startOnTerminal(t, line, root...)
		p.limit = 5 * time.Minute // the package is installed between two of them
		for i := 0; i < len(answers); i += 2 {
			p.wait(answers[i])
			io.WriteString(p.in, answers[i+1]+"\n")
		}
		return p.ends(15 * time.Minute)
	}
	const fresh = "Is this a fresh Debian 13? SimplePanel sets up"
	before := etc(t)
	out, err := types(fresh, "n")
	if err == nil || !strings.Contains(out, "nothing was changed") {
		t.Fatalf("no: %v\n%s", err, out)
	}
	changed := slices.DeleteFunc(different(before, etc(t)), func(path string) bool {
		return strings.HasPrefix(path, "/home/"+name) // where sudo leaves a file when it is used for the first time
	})
	if len(changed) > 0 || version(t, "simple-panel") != "" {
		t.Errorf("no has changed %v", changed)
	}
	out, err = types(fresh, "y", "Domain of the panel", "", "E-mail address", "admin@example.com")
	t.Logf("the first command of %s:\n%s", name, out)
	if err != nil || !strings.Contains(out, "\nThe server is ready.\n") || !strings.Contains(out, " ssh "+name+"@") {
		t.Errorf("yes: %v", err)
	}
	// The same command later asks nothing any more.
	if out, err := types(); err != nil || strings.Contains(out, "fresh Debian") || !strings.Contains(out, "\nThe server is ready.\n") {
		t.Errorf("again: %v\n%s", err, out)
	}
}

func TestInstallFromNothingAsRoot(t *testing.T) { firstCommand(t, "root") }
func TestInstallFromNothingBySudo(t *testing.T) { firstCommand(t, "admin") }

func TestInstallFromLocalRepo(t *testing.T) {
	exec.Command("cloud-init", "status", "--wait").Run()
	if err := os.Remove("/usr/bin/simple-panel"); err != nil {
		t.Fatal(err)
	}
	server := servePackages(t)
	outsideNetwork(t)
	startedByAdmin(t)
	_, public := newKey(t, "admin")
	flags := []string{"--non-interactive", "--email", "admin@example.com", "--admin-key", public}

	// A repository that another key has signed: refused, and nothing stays.
	installer := reposDir + "/repo/install.sh"
	server.publish(reposDir + "/other")
	server.installer.Store(&installer)
	out, err := oneLine(t, flags...)
	t.Logf("another key:\n%s", out)
	if err == nil || !strings.Contains(out, "cannot read or verify the repository") {
		t.Errorf("a repository signed with another key: %v", err)
	}
	checkNotInstalled(t)
	lists, _ := filepath.Glob("/var/lib/apt/lists/repo.test*")
	for _, path := range append(lists, repoKeyring, repoSource, repoPin) {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s was left behind", path)
		}
	}

	// A package that does not match the signed index: apt refuses it.
	server.publish(tampered(t))
	out, err = oneLine(t, flags...)
	t.Logf("a changed package:\n%s", out)
	if err == nil || !strings.Contains(out, "Hash Sum mismatch") {
		t.Errorf("a changed package: %v", err)
	}
	checkNotInstalled(t)

	// The real thing, over what the failed run left.
	server.publish(reposDir + "/repo")
	out, err = oneLine(t, flags...)
	if err != nil {
		t.Fatalf("install.sh: %v", err)
	}
	stopAptTimers(t)
	checkVersion(t, oldVersion)
	printed := setupOutput(out)
	b := newBrowser(clientIP(2))
	b.gate = printed.gate(t)
	b.signIn(t, "admin", b.createAccount(t, printed.link(t), "admin"))
	checkPage := func() {
		t.Helper()
		// Check both listeners after installation, upgrades and key changes.
		// The session above must keep working.
		for _, from := range []string{clientIP(3), "fd00:5::2"} {
			visitor := newBrowser(from)
			if a := visitor.get(t, "/sites"); a.status != http.StatusSeeOther || a.header.Get("Location") != "/login" {
				t.Errorf("without a panel session from %s: got %d, want a redirect to login", from, a.status)
			}
		}
		if a := b.get(t, "/sites"); a.status != http.StatusOK {
			t.Errorf("the panel: %d\n%s", a.status, a.body)
		}
		if list, err := call[api.PHPList](t, api.OpPHPList, struct{}{}); err != nil || len(list.Versions) != 1 {
			t.Errorf("php.list through the agent: %v, %v", list.Versions, err)
		}
	}
	checkPage()
	if owner := output(t, "/usr/bin/dpkg", "-S", repoKeyring); !strings.HasPrefix(owner, "simple-panel:") {
		t.Errorf("the keyring belongs to %s", owner)
	}
	// The panel may be taken from its repository, at 500, and nothing else: -1.
	policy := output(t, "/usr/bin/apt-cache", "policy", "simple-panel")
	if !strings.Contains(policy, "*** "+oldVersion+" 500") || !strings.Contains(policy, "-1 "+repoURL) {
		t.Errorf("apt-cache policy:\n%s", policy)
	}
	debug := unattendedUpgrade(t, "--dry-run", "--debug")
	_, allowed, _ := strings.Cut(debug, "Allowed origins are: ")
	allowed, _, _ = strings.Cut(allowed, "\n")
	if !strings.Contains(allowed, "origin=simple-panel,codename=stable,site=repo.test") {
		t.Errorf("unattended-upgrades does not cover the panel: %s", allowed)
	}

	// Run again, the installer changes nothing and shows no secrets.
	out, err = oneLine(t)
	t.Logf("install.sh, the second time:\n%s", out)
	if err != nil {
		t.Errorf("install.sh again: %v", err)
	}
	if secret := regexp.MustCompile(`/setup/|[A-Za-z0-9]{28}`).FindString(out); secret != "" {
		t.Errorf("the second run shows secrets: %s", secret)
	}
	checkPage()

	// A release reaches the server by itself: what the daily timers do.
	server.publish(reposDir + "/new")
	aptGet(t, "update")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	release := holdDailyApt(t)
	upgrade, err := exec.CommandContext(ctx, "/usr/bin/unattended-upgrade", "--verbose").CombinedOutput()
	release()
	t.Logf("unattended-upgrade:\n%s", upgrade)
	if err != nil {
		t.Fatalf("unattended-upgrade: %v", err)
	}
	checkVersion(t, newVersion)
	checkPage()

	// The new package has brought a second key, so the repository can change to
	// it.
	server.publish(reposDir + "/rotated")
	aptUpdate(t)
	if policy := output(t, "/usr/bin/apt-cache", "policy", "simple-panel"); !strings.Contains(policy, "Candidate: "+newVersion) {
		t.Errorf("after the change of the key:\n%s", policy)
	}

	// The key is lost and the repository signed with a new one. apt refuses it,
	// until install.sh is run again.
	server.publish(reposDir + "/lost")
	release = holdDailyApt(t)
	update := exec.Command("/usr/bin/apt-get", "update", "-o", "APT::Update::Error-Mode=any")
	refusal, err := update.CombinedOutput()
	release()
	if err == nil || !strings.Contains(string(refusal), "Missing key") {
		t.Errorf("a repository signed with an unknown key: %v\n%s", err, refusal)
	}
	out, err = oneLine(t)
	t.Logf("install.sh with a new key:\n%s", out)
	if err != nil {
		t.Errorf("install.sh with a new key: %v", err)
	}
	aptUpdate(t)
	checkVersion(t, newVersion)
	checkPage()

	// Removed, the panel leaves no source behind that apt would complain about.
	aptGet(t, "remove", "simple-panel")
	for _, path := range []string{repoKeyring, repoSource, repoPin} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
	aptGet(t, "update", "-o", "APT::Update::Error-Mode=any")
}
