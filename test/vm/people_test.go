//go:build vm

package vm

import (
	"errors"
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
//
// The machine of a test has few numbers for user namespaces, which nobody here needs, so all accounts go without.
func newPerson(t *testing.T, name string, want func(uid uint32) bool) syscall.Credential {
	t.Helper()
	output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--create-home", "--shell", "/bin/bash", name)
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
	first.Network.Closed = false
	mustApply(t, first)
	jan := newPerson(t, "jan", ofSites)
	output(t, "/usr/sbin/adduser", "--disabled-password", "--gecos", "", "--quiet", "ola")
	if uid := credential(t, "ola").Uid; ofSites(uid) {
		t.Errorf("adduser gives the number %d", uid)
	}
	output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--no-create-home", "sp_lost_123456")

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
	if err != nil || len(settings.People) != 1 || settings.People[0] != (api.Person{Name: "jan", UID: int(jan.Uid)}) || !settings.NumbersOfSites || settings.PeopleUnknown || !settings.PeopleSpared {
		t.Errorf("%+v, %v", settings, err)
	}

	// Whoever shares the number of a site on purpose would lose what he runs.
	uid := strconv.Itoa(int(siteUser(t, first).Uid))
	output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--non-unique", "--uid", uid, "--no-create-home", "alias")
	if _, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: first.Domain}); err == nil || !strings.Contains(err.Error(), "together with another account (alias)") {
		t.Errorf("a deletion with somebody else who has the number: %v", err)
	}
	checkHealthy(t, first)
	output(t, "/usr/sbin/userdel", "--force", "alias") // as the guide says

	// Somebody has deleted the user of the site by hand, another person has got the number, and the site still runs.
	mustApply(t, first)
	put(t, first, "public/index.php", "<?php echo 'site';")
	owned := func() string {
		return output(t, "/usr/bin/stat", "-c", "%n %u %g", "/var/www/first.test/public/index.php", "/var/log/simple-panel/sites/first.test/php.log", "/etc/simple-panel/bin/"+first.User.String())
	}
	before := owned()
	left := exec.Command("/usr/bin/setsid", "/usr/bin/sleep", "4000")
	left.SysProcAttr = &syscall.SysProcAttr{Credential: siteCredential(t, first)}
	if err := left.Start(); err != nil {
		t.Fatal(err)
	}
	go left.Wait()
	output(t, "/usr/sbin/userdel", "--force", first.User.String())
	output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--uid", uid, "--create-home", "--shell", "/bin/bash", "eve")
	eve := credential(t, "eve")
	if got := can(eve); got != "app end\n" {
		t.Errorf("as long as the open site is recorded, its number can: %q", got)
	}
	taken := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "belongs to eve now") {
			t.Errorf("%s with the number of somebody else: %v", what, err)
		}
	}
	_, err = call[struct{}](t, api.OpSiteApply, first)
	taken("the site is applied", err)
	deletion := []string{"site", "delete", "first.test", "--yes", "--without-backup"}
	out, err := exec.Command("/usr/bin/simple-panel", deletion...).CombinedOutput()
	taken("the site is deleted", errors.Join(err, errors.New(string(out))))
	if err := syscall.Kill(left.Process.Pid, 0); err != nil {
		t.Errorf("something has ended what is left of the site: %v", err)
	}
	// The way out that the error names, to its end.
	if got := byTheGuide(t, "eve", uid, "1600", "getent passwd | grep"); !strings.Contains(got, "eve:x:"+uid+":") || !strings.Contains(got, `"Domain": "first.test"`) {
		t.Errorf("the guide does not show who has the number: %s", got)
	}
	said := byTheGuide(t, "eve", uid, "1600", "usermod --uid")
	if got := credential(t, "eve").Uid; got != 1600 || owned() != before {
		t.Errorf("eve has the number %d, and the files of the site were %q and are %q: %s", got, before, owned(), said)
	}
	// The files can be gone as well, as after "userdel --remove".
	output(t, "/usr/sbin/usermod", "--non-unique", "--uid", uid, "eve")
	output(t, "/usr/bin/rm", "-rf", "/var/www/first.test")
	out, err = exec.Command("/usr/bin/simple-panel", deletion...).CombinedOutput()
	taken("the site is deleted without its files", errors.Join(err, errors.New(string(out))))
	output(t, "/usr/sbin/usermod", "--uid", "1600", "eve")
	if out, err := exec.Command("/usr/bin/simple-panel", deletion...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if exists("/var/www/first.test")() || exec.Command("/usr/bin/pgrep", "-U", uid).Run() == nil {
		t.Error("something of the site is left")
	}
	third := phpSpec(t, "third.test", "8.4")
	third.Network.Closed = true
	mustApply(t, third)
	if n := siteUser(t, third).Uid; n == jan.Uid || n == eve.Uid {
		t.Errorf("a new site has the number %d of a person", n)
	}
	if got := can(*siteCredential(t, third)); got != "end\n" {
		t.Errorf("a new site can: %q", got)
	}

	// If the new number is not free, nothing is changed at all, however the lines are pasted.
	janUID := strconv.Itoa(int(jan.Uid))
	refused := byTheGuide(t, "jan", janUID, strconv.Itoa(int(credential(t, "ola").Uid)), "usermod --uid")
	if now := credential(t, "jan"); now.Uid != jan.Uid || now.Gid != jan.Gid {
		t.Errorf("a number that is not free: jan has %d and the group %d: %s", now.Uid, now.Gid, refused)
	}
	// The number changes as the documentation says, also while something of jan runs, and then belongs to nobody.
	busy := exec.Command("/usr/bin/setsid", "/usr/bin/sleep", "4000")
	busy.SysProcAttr = &syscall.SysProcAttr{Credential: &jan}
	if err := busy.Start(); err != nil {
		t.Fatal(err)
	}
	go busy.Wait()
	put(t, second, "public/index.php", "<?php echo 'site';")
	if err := os.WriteFile("/srv/of-jan", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/chown", "jan:jan", "/srv/of-jan", "/home/jan")
	said = byTheGuide(t, "jan", janUID, "1500", "usermod --uid")
	if again := byTheGuide(t, "jan", janUID, "1500", "usermod --uid"); strings.Contains(again, "exit status") { // as the guide says if one of the lines fails
		t.Errorf("the commands once more: %s", again)
	}
	if out := output(t, "/usr/bin/stat", "-c", "%U %G", "/home/jan", "/home/jan/.bashrc", "/srv/of-jan"); out != strings.Repeat("jan jan\n", 3) || credential(t, "jan").Uid != 1500 {
		t.Errorf("jan has the number %d, and his files are of %q: %s", credential(t, "jan").Uid, out, said)
	}
	mustApply(t, second)
	within(t, 30*time.Second, "his old number is one of nobody", func() bool { return can(jan) == "end\n" })

	checkOtherGroups(t)
	if out, err := exec.Command("/usr/bin/simple-panel", "server", "user-numbers").CombinedOutput(); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	newPerson(t, "kim", func(uid uint32) bool { return !ofSites(uid) })
	// useradd takes the quotes away, and so does the panel.
	write(t, "/etc/login.defs", strings.ReplaceAll(string(readOptional("/etc/login.defs")), "19999", `"19999"`))
	newPerson(t, "lea", func(uid uint32) bool { return !ofSites(uid) })
	fourth := phpSpec(t, "fourth.test", "8.4")
	mustApply(t, fourth) // useradd has a number for it above UID_MAX
	checkHealthy(t, fourth)
	if settings, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{}); err != nil || settings.NumbersOfSites || len(settings.People)+len(settings.Shared) > 0 {
		t.Errorf("%+v, %v", settings, err)
	}
	checkAGuardFromBefore(t, second)
}

// checkOtherGroups gives another number to accounts whose group is none of their own name: one that others are in as well, one that
// has their number under another name, and one that has it and is shared.
func checkOtherGroups(t *testing.T) {
	t.Helper()
	output(t, "/usr/sbin/groupadd", "--gid", "20701", "team")
	output(t, "/usr/sbin/groupadd", "--gid", "20702", "everybody")
	output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--no-create-home", "--uid", "1710", "--gid", "everybody", "zoe")
	for i, tt := range []struct{ name, group, after string }{{"max", "users", "users"}, {"mia", "team", "team"}, {"tom", "everybody", "everybody"}} {
		from, to := strconv.Itoa(20700+i), strconv.Itoa(1700+i)
		output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--create-home", "--uid", from, "--gid", tt.group, tt.name)
		file := "/srv/of-" + tt.name
		write(t, file, "")
		output(t, "/usr/bin/chown", tt.name+":"+tt.group, file)
		before := credential(t, tt.name).Gid
		said := byTheGuide(t, tt.name, from, to, "usermod --uid")
		now := credential(t, tt.name)
		wantGID := before // a group with a number of its own keeps that
		if strconv.Itoa(int(before)) == from {
			wantGID = now.Uid
		}
		if got := output(t, "/usr/bin/stat", "-c", "%U %G", file, "/home/"+tt.name); strconv.Itoa(int(now.Uid)) != to || now.Gid != wantGID || got != strings.Repeat(tt.name+" "+tt.after+"\n", 2) {
			t.Errorf("%s in %s: %+v, %q: %s", tt.name, tt.group, now, got, said)
		}
		if again := byTheGuide(t, tt.name, from, to, "usermod --uid"); strings.Contains(again, "exit status") || credential(t, tt.name).Uid != now.Uid || credential(t, tt.name).Gid != now.Gid {
			t.Errorf("%s once more: %s", tt.name, again)
		}
	}
	if zoe := credential(t, "zoe"); zoe.Gid != credential(t, "tom").Gid || zoe.Uid != 1710 {
		t.Errorf("who shares the group is %+v", zoe)
	}
}

// checkAGuardFromBefore has a guard refuse pat of which nobody knows any more. The agent has to notice that by a trial.
func checkAGuardFromBefore(t *testing.T, site api.SiteSpec) {
	t.Helper()
	output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--no-create-home", "--uid", "20800", "pat")
	mustApply(t, site)
	pat := credential(t, "pat")
	within(t, 30*time.Second, "pat can do everything", func() bool { return can(pat) == allOfIt })
	const people, aside = "/sys/fs/bpf/simple_panel_people", "/sys/fs/bpf/sp_test_people"
	spared := func() bool {
		t.Helper()
		settings, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		return settings.PeopleSpared
	}
	if !spared() {
		t.Error("the page does not say that all is well")
	}
	// With the map gone, new guards come next to those that ask it, and it still has pat. So nothing changes for him.
	if err := os.Rename(people, aside); err != nil {
		t.Fatal(err)
	}
	mustApply(t, site)
	if got := can(pat); got != allOfIt {
		t.Errorf("with another map pat can: %q", got)
	}
	if spared() { // but the trial has shown that the guards of before do not follow any more
		t.Error("the page says that all is well while guards are there that know nobody new")
	}
	if got := unguarded(t); len(got) != 1 || !strings.HasPrefix(got[0], api.UnguardedPeople+": ") {
		t.Errorf("the guards: %q", got)
	}
}

// byTheGuide runs the commands of the guide that have part, for another person and other numbers.
func byTheGuide(t *testing.T, name, from, to, part string) string {
	t.Helper()
	block := strings.NewReplacer("20001", from, "1500", to, "jan", name).Replace(docBlock(t, "own-settings.md", "sh", part))
	return asUser(syscall.Credential{}, "sudo() { \"$@\"; }\n"+block)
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
	runs := exec.Command("/bin/bash", "-s")
	runs.Stdin = strings.NewReader("while :; do python3 " + personPath + "; sleep 0.1; done")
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
	// The range begins to count with the first closed site.
	closed := phpSpec(t, "new.test", setupPHP)
	closed.Network.Closed = true
	mustApply(t, closed)
	if got := can(*siteCredential(t, closed)); got != "end\n" {
		t.Errorf("a closed site can: %q", got)
	}
	if got := can(jan); got != allOfIt {
		t.Errorf("after the update he can: %q", got)
	}
	logsIn("after the update")
	runs.Process.Kill()
	for i, line := range strings.SplitAfter(all.String(), "\n") {
		if line != "" && strings.HasSuffix(line, "\n") && !strings.HasSuffix(line, before) {
			t.Errorf("in round %d he could only: %q", i, line)
		}
	}
	wantPage(t, "the page", b.get(t, "/server"), fmt.Sprintf("The account jan (%d) is no site", jan.Uid), "A new account can get a number that is meant for sites", "sudo simple-panel server user-numbers")
	if got := unguarded(t); len(got) > 0 {
		t.Errorf("the guards: %q", got)
	}
}
