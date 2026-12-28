//go:build vm

package vm

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// personScript tries what the kernel and the rules for closed sites keep from sites. Another process of root listens where it
// connects to.
const (
	personPath   = "/usr/local/lib/sp-test-person.py"
	personScript = `import socket, sys, threading, time
if sys.argv[1:] == ["listen"]:
    for f, a in (socket.AF_UNIX, "\0sp-test-people"), (socket.AF_INET, ("127.0.0.1", 3000)):
        s = socket.socket(f); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(a); s.listen(); kept = s if f == socket.AF_UNIX else kept
        threading.Thread(target=lambda s=s: [s.accept() for _ in iter(int, 1)], daemon=True).start()
    time.sleep(1e9)
def bind():
    s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(("127.0.0.1", 8099)); s.close()
def reach(what, do):
    try: do(); print(what, end=" ")
    except OSError: pass
reach("port", bind)
reach("range", lambda: socket.socket().setsockopt(socket.IPPROTO_IP, 51, (40001 << 16 | 40001).to_bytes(4, "little")))
reach("mptcp", lambda: socket.socket(socket.AF_INET, socket.SOCK_STREAM, 262))
reach("name", lambda: socket.socket(socket.AF_UNIX).connect("\0sp-test-people"))
reach("app", lambda: socket.create_connection(("127.0.0.1", 3000), 3))
print("end")
`
	allOfIt = "port range mptcp name app end\n"
)

func personScripts(t *testing.T) {
	t.Helper()
	write(t, personPath, personScript)
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-people", "/usr/bin/python3", personPath, "listen")
	within(t, 20*time.Second, "somebody listens", func() bool { return can(syscall.Credential{}) == allOfIt })
}

// can is what a user can do of that.
func can(as syscall.Credential) string { return asUser(as, "python3 "+personPath) }

func numbered(uid int) syscall.Credential {
	return syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}
}

// newPerson creates an account as somebody does who does not know about the numbers of sites, and wants it to get this one.
func newPerson(t *testing.T, name string, want func(uid uint32) bool) syscall.Credential {
	t.Helper()
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", name)
	as := credential(t, name)
	if !want(as.Uid) || as.Gid != as.Uid {
		t.Fatalf("%s has the number %d and the group %d", name, as.Uid, as.Gid)
	}
	return as
}

func ofSites(uid uint32) bool { return uid >= 20000 && uid <= 29999 }

// Somebody gets a number that is meant for sites, as useradd gives it. Nothing takes him for one, and nobody else gets the
// same because of him.
func TestAPersonWithANumberOfASite(t *testing.T) {
	webServer(t)
	aptGet(t, "install", "nftables", "adduser")
	needSandbox(t)
	needBackups(t)
	finishedSetup(t)
	personScripts(t)
	first, second := phpSpec(t, "first.test", "8.4"), phpSpec(t, "second.test", "8.4")
	mustApply(t, first)
	jan := newPerson(t, "jan", ofSites)
	output(t, "/usr/sbin/adduser", "--disabled-password", "--gecos", "", "--quiet", "ola")
	if uid := credential(t, "ola").Uid; ofSites(uid) {
		t.Errorf("adduser gives the number %d", uid)
	}
	output(t, "/usr/sbin/useradd", "--no-create-home", "sp_lost_123456")

	second.Network.Closed = true
	mustApply(t, second) // the agent looks at the accounts now
	if uid := siteUser(t, second).Uid; uid == jan.Uid || !ofSites(uid) {
		t.Fatalf("the site has the number %d, and jan %d", uid, jan.Uid)
	}
	within(t, 30*time.Second, "jan can do everything", func() bool { return can(jan) == allOfIt })
	for who, want := range map[string]struct {
		as  syscall.Credential
		can string
	}{
		"root": {syscall.Credential{}, allOfIt}, "ola": {credential(t, "ola"), allOfIt},
		"an open site": {*siteCredential(t, first), "app end\n"}, "a closed site": {*siteCredential(t, second), "end\n"},
		"nobody with such a number":  {numbered(25000), "end\n"},
		"the last number":            {numbered(29999), "end\n"},
		"an account with a name for": {credential(t, "sp_lost_123456"), "end\n"},
	} {
		if got := can(want.as); got != want.can {
			t.Errorf("%s can: %q, want %q", who, got, want.can)
		}
	}
	if got := unguarded(t); len(got) > 0 {
		t.Errorf("the guards: %q", got)
	}
	// Only root can say who is a person.
	for _, who := range []string{first.User.String(), "jan"} {
		for _, path := range []string{"/sys/fs/bpf/simple_panel_people", "/var/lib/simple-panel/accounts.json", "/etc/passwd"} {
			if out := asUser(credential(t, who), "[ ! -w "+path+" ] && echo closed"); out != "closed\n" {
				t.Errorf("%s can write %s: %s", who, path, out)
			}
		}
	}
	settings, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{})
	if err != nil || len(settings.People) != 1 || settings.People[0] != (api.Person{Name: "jan", UID: int(jan.Uid)}) || !settings.NumbersOfSites || settings.PeopleUnknown {
		t.Errorf("%+v, %v", settings, err)
	}

	// Whoever shares the number of a site on purpose would lose what he runs.
	uid := strconv.Itoa(int(siteUser(t, first).Uid))
	output(t, "/usr/sbin/useradd", "--non-unique", "--uid", uid, "--no-create-home", "alias")
	if _, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: first.Domain}); err == nil || !strings.Contains(err.Error(), "the account alias of this server has the same number") {
		t.Errorf("a deletion with somebody else who has the number: %v", err)
	}
	checkHealthy(t, first)
	output(t, "/usr/sbin/userdel", "--force", "alias") // as the error says

	// The deletion was cut off when the user of the site was gone, and somebody has got the number.
	mustApply(t, first)
	output(t, "/usr/bin/systemctl", "stop", fpmUnit(first)+".socket", fpmUnit(first)+".service")
	output(t, "/usr/sbin/userdel", "--force", first.User.String())
	output(t, "/usr/sbin/useradd", "--uid", uid, "--create-home", "--shell", "/bin/bash", "eve")
	eve := credential(t, "eve")
	runs := exec.Command("/usr/bin/sleep", "1000")
	runs.SysProcAttr = &syscall.SysProcAttr{Credential: &eve}
	if err := runs.Start(); err != nil {
		t.Fatal(err)
	}
	defer runs.Process.Kill()
	if got := can(eve); got != "app end\n" {
		t.Errorf("as long as the open site is recorded, its number can: %q", got)
	}
	if _, err := call[struct{}](t, api.OpSiteApply, first); err == nil || !strings.Contains(err.Error(), "belongs to eve now") {
		t.Errorf("the site is applied with the number of somebody else: %v", err)
	}
	if out, err := exec.Command("/usr/bin/simple-panel", "site", "delete", "first.test", "--yes", "--without-backup").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := runs.Process.Signal(syscall.Signal(0)); err != nil || strings.HasPrefix(processState(runs.Process.Pid), "Z") {
		t.Error("the deletion has ended what eve runs")
	}
	if exists("/var/www/first.test")() {
		t.Error("the site is still there")
	}
	mustApply(t, second) // the agent looks at the accounts again
	within(t, 30*time.Second, "eve can do everything", func() bool { return can(eve) == allOfIt })
	third := phpSpec(t, "third.test", "8.4")
	third.Network.Closed = true
	mustApply(t, third)
	if n := siteUser(t, third).Uid; n == jan.Uid || n == eve.Uid {
		t.Errorf("a new site has the number %d of a person", n)
	}
	if got := can(*siteCredential(t, third)); got != "end\n" {
		t.Errorf("a new site can: %q", got)
	}

	// The number changes as the documentation says, and then belongs to nobody.
	put(t, second, "public/index.php", "<?php echo 'site';")
	if err := os.WriteFile("/srv/of-jan", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/chown", "jan:jan", "/srv/of-jan", "/home/jan")
	block := strings.ReplaceAll(docBlock(t, "own-settings.md", "sh", "usermod --uid"), "20001", strconv.Itoa(int(jan.Uid)))
	if out := asUser(syscall.Credential{}, "set -e; sudo() { \"$@\"; }; [ -z \"$(getent passwd 1500; getent group 1500)\" ]\n"+strings.Replace(block, "sudo loginctl terminate-user jan\n", "sudo loginctl terminate-user jan || true\n", 1)+"echo fine"); !strings.Contains(out, "fine") {
		t.Errorf("the commands of the documentation: %s", out)
	}
	if out := output(t, "/usr/bin/stat", "-c", "%U %G", "/home/jan", "/home/jan/.bashrc", "/srv/of-jan"); out != strings.Repeat("jan jan\n", 3) || credential(t, "jan").Uid != 1500 {
		t.Errorf("jan has the number %d, and his files are of %q", credential(t, "jan").Uid, out)
	}
	mustApply(t, second)
	within(t, 30*time.Second, "his old number is one of nobody", func() bool { return can(jan) == "end\n" })

	if out, err := exec.Command("/usr/bin/simple-panel", "server", "user-numbers").CombinedOutput(); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	newPerson(t, "kim", func(uid uint32) bool { return !ofSites(uid) })
	fourth := phpSpec(t, "fourth.test", "8.4")
	mustApply(t, fourth) // useradd has a number for it above UID_MAX
	checkHealthy(t, fourth)
	if settings, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{}); err != nil || settings.NumbersOfSites || len(settings.People) != 1 || settings.People[0].Name != "eve" {
		t.Errorf("%+v, %v", settings, err)
	}
}

// processState is the letter of a process in /proc.
func processState(pid int) string {
	_, state, _ := strings.Cut(string(readOptional(fmt.Sprintf("/proc/%d/stat", pid))), ") ")
	return state
}

func siteCredential(t *testing.T, spec api.SiteSpec) *syscall.Credential {
	t.Helper()
	as := siteUser(t, spec)
	return &as
}

// A person with such a number loses nothing with the update, not even for a moment, can log in, and the owner hears of it.
func TestUpgradeFrom040WithAPerson(t *testing.T) {
	b := setUpBy(t, "0.4.0")
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	jan := newPerson(t, "jan", ofSites)
	key, public := newKey(t, "jan")
	output(t, "/usr/bin/install", "-d", "-o", "jan", "-g", "jan", "-m", "0700", "/home/jan/.ssh")
	write(t, "/home/jan/.ssh/authorized_keys", public+"\n")
	output(t, "/usr/bin/chown", "jan:jan", "/home/jan/.ssh/authorized_keys")
	logsIn := func(when string) {
		t.Helper()
		if out, err := ssh(t, clientIP(7), "jan@"+serverIP, proof{key: key}, "python3 "+personPath); err != nil || !strings.HasSuffix(out, "app end\n") {
			t.Errorf("%s, over SSH: %v %s", when, err, out)
		}
	}
	personScripts(t)
	logsIn("before the update")
	const before = "mptcp name app end\n" // that release keeps him from ports
	if got := can(jan); got != before {
		t.Fatalf("before the update he can: %q", got)
	}
	runs := exec.Command("/bin/sh", "-c", "while :; do python3 "+personPath+"; sleep 0.1; done")
	runs.SysProcAttr = &syscall.SysProcAttr{Credential: &jan}
	all := &lockedBuffer{}
	runs.Stdout = all
	if err := runs.Start(); err != nil {
		t.Fatal(err)
	}
	defer runs.Process.Kill()

	installDeb(t, newDeb)
	within(t, time.Minute, "the guard is there", exists(guardPin))
	within(t, time.Minute, "the rules for the network are there", tableLoaded)
	// New sites are closed, which is when the range begins to count.
	b.jobSucceeds(t, "a closed site", b.post(t, "/sites", url.Values{"domain": {"new.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	within(t, 30*time.Second, "a closed site is closed", func() bool { return can(*siteCredential(t, phpSpec(t, "new.test", setupPHP))) == "end\n" })
	if got := can(jan); got != allOfIt {
		t.Errorf("after the update he can: %q", got)
	}
	logsIn("after the update")
	runs.Process.Kill()
	for i, line := range strings.SplitAfter(all.String(), "\n") {
		if line != "" && strings.HasSuffix(line, "\n") && !strings.HasSuffix(line, before) && line != allOfIt && !strings.HasSuffix(line, "mptcp name app end\n") {
			t.Errorf("in round %d he could only: %q", i, line)
		}
	}
	wantPage(t, "the page", b.get(t, "/server"), fmt.Sprintf("The account jan (%d) is no site", jan.Uid), "A new account can get a number that is meant for sites", "sudo simple-panel server user-numbers")
	if got := unguarded(t); len(got) > 0 {
		t.Errorf("the guards: %q", got)
	}
}
