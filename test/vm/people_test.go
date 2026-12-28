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
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
)

// personScript tries what the kernel and the rules for closed sites keep from sites. Another process of root listens where it
// connects to.
const (
	personPath   = "/usr/local/lib/sp-test-person.py"
	personScript = `import socket, sys, threading, time
if sys.argv[1:] == ["listen"]:
    datagrams = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM); datagrams.bind("\0sp-test-people-d")
    threading.Thread(target=lambda: [datagrams.recv(9) for _ in iter(int, 1)], daemon=True).start()
    for f, a in (socket.AF_UNIX, "\0sp-test-people"), (socket.AF_INET, ("127.0.0.1", 3000)):
        s = socket.socket(f); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(a); s.listen(); kept = s if f == socket.AF_UNIX else kept
        threading.Thread(target=lambda s=s: [s.accept() for _ in iter(int, 1)], daemon=True).start()
    time.sleep(1e9)
def bind(family, address):
    s = socket.socket(family); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind((address, 8099)); s.close()
def reach(what, do):
    try: do(); print(what, end=" ")
    except OSError: pass
reach("port", lambda: bind(socket.AF_INET, "127.0.0.1"))
reach("port6", lambda: bind(socket.AF_INET6, "::1"))
reach("range", lambda: socket.socket().setsockopt(socket.IPPROTO_IP, 51, (40001 << 16 | 40001).to_bytes(4, "little")))
reach("mptcp", lambda: socket.socket(socket.AF_INET, socket.SOCK_STREAM, 262))
reach("name", lambda: socket.socket(socket.AF_UNIX).connect("\0sp-test-people"))
reach("send", lambda: socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM).sendto(b"x", "\0sp-test-people-d"))
reach("app", lambda: socket.create_connection(("127.0.0.1", 3000), 3))
print("end")
`
	allOfIt = "port port6 range mptcp name send app end\n"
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
	if err != nil || len(settings.People) != 1 || settings.People[0] != (api.Person{Name: "jan", UID: int(jan.Uid)}) || !settings.NumbersOfSites || settings.PeopleUnknown {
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
	checkWhatIsAttached(t, second)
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

// checkWhatIsAttached has guards that ask another map, which nobody knows of any more, and a program of somebody else. The agent
// sees both in the kernel, takes the first ones away and leaves the other one alone.
func checkWhatIsAttached(t *testing.T, site api.SiteSpec) {
	t.Helper()
	newcomer := func(name string, uid int) {
		t.Helper()
		output(t, "/usr/sbin/useradd", "--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0", "--no-create-home", "--uid", strconv.Itoa(uid), name)
		mustApply(t, site)
		within(t, 30*time.Second, name+" can do everything", func() bool { return can(credential(t, name)) == allOfIt })
	}
	doubt := func() string {
		t.Helper()
		settings, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		return settings.PeopleDoubt
	}
	certain := func(when string) {
		t.Helper()
		within(t, 30*time.Second, "it is certain "+when, func() bool { return doubt() == "" }) // the rules may just be loaded
		if got := unguarded(t); len(got) > 0 {
			t.Errorf("%s: %q", when, got)
		}
	}
	newcomer("pat", 20800)
	certain("with a new account")
	const people = "/sys/fs/bpf/simple_panel_people"
	if err := os.Rename(people, "/sys/fs/bpf/sp_test_people"); err != nil {
		t.Fatal(err)
	}
	mustApply(t, site)
	newcomer("sue", 20801) // whom the guards with the other map do not know
	certain("with guards of before")

	// The agent was ended right after it had made a new map: the present guards ask another one than its file says. Sites have to
	// be guarded all the time, and people are let alone once there are guards for that map.
	if err := os.Rename(people, "/sys/fs/bpf/sp_test_people2"); err != nil {
		t.Fatal(err)
	}
	pinEmptyMap(t, people)
	stop := make(chan struct{})
	had := make(chan string, 1)
	go func() {
		for all := ""; ; {
			if got := can(*siteCredential(t, site)); got != "end\n" {
				all += got
			}
			select {
			case <-stop:
				had <- all
				return
			default:
			}
		}
	}()
	for range 3 {
		mustApply(t, site)
	}
	close(stop)
	if got := <-had; got != "" {
		t.Errorf("while the guards were replaced, the site could: %q", got)
	}
	within(t, 30*time.Second, "sue can do everything again", func() bool { return can(credential(t, "sue")) == allOfIt })
	certain("with guards for a new map")

	// Many servers have IPv6 turned off.
	const ipv6 = "/proc/sys/net/ipv6/conf/all/disable_ipv6"
	write(t, ipv6, "1")
	mustApply(t, site)
	certain("without IPv6")
	write(t, ipv6, "0")

	detach := attachStranger(t)
	mustApply(t, site)
	if got := doubt(); !strings.Contains(got, `(the kernel calls it "stranger")`) || len(unguarded(t)) > 0 {
		t.Errorf("with a program of somebody else: %q, %q", got, unguarded(t))
	}
	detach() // fails if the agent has taken it away
	mustApply(t, site)
	certain("without it again")
}

func bpf(t *testing.T, command int, attr unsafe.Pointer, size uintptr) int {
	t.Helper()
	fd, _, errno := unix.Syscall(unix.SYS_BPF, uintptr(command), uintptr(attr), size)
	if errno != 0 {
		t.Fatalf("bpf %d: %v", command, errno)
	}
	return int(fd)
}

// pinEmptyMap makes a map like that of people, with nobody in it.
func pinEmptyMap(t *testing.T, path string) {
	t.Helper()
	create := struct{ kind, keySize, valueSize, entries uint32 }{unix.BPF_MAP_TYPE_ARRAY, 4, 10000, 1}
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	pin := struct {
		path      unsafe.Pointer
		fd, flags uint32
	}{unsafe.Pointer(name), uint32(bpf(t, unix.BPF_MAP_CREATE, unsafe.Pointer(&create), unsafe.Sizeof(create))), 0}
	bpf(t, unix.BPF_OBJ_PIN, unsafe.Pointer(&pin), unsafe.Sizeof(pin))
}

// attachStranger attaches a program to all processes that lets everything pass, where the guard of sockets is.
func attachStranger(t *testing.T) (detach func()) {
	t.Helper()
	insns := [2]uint64{0x1_0000_00b7, 0x95} // r0 = 1, return
	license := [4]byte{'M', 'I', 'T'}
	load := struct {
		kind, count         uint32
		insns, license      unsafe.Pointer
		logLevel, logSize   uint32
		log                 unsafe.Pointer
		kernel, flags       uint32
		name                [16]byte
		ifindex, attachType uint32
	}{kind: unix.BPF_PROG_TYPE_CGROUP_SOCK, count: 2, insns: unsafe.Pointer(&insns), license: unsafe.Pointer(&license), attachType: unix.BPF_CGROUP_INET_SOCK_CREATE}
	copy(load.name[:], "stranger")
	root, err := os.Open("/sys/fs/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	attach := struct{ target, prog, kind, flags uint32 }{uint32(root.Fd()), uint32(bpf(t, unix.BPF_PROG_LOAD, unsafe.Pointer(&load), unsafe.Sizeof(load))), unix.BPF_CGROUP_INET_SOCK_CREATE, unix.BPF_F_ALLOW_MULTI}
	bpf(t, unix.BPF_PROG_ATTACH, unsafe.Pointer(&attach), unsafe.Sizeof(attach))
	return func() {
		t.Helper()
		attach.flags = 0
		bpf(t, unix.BPF_PROG_DETACH, unsafe.Pointer(&attach), unsafe.Sizeof(attach))
		root.Close()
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
	const before = "mptcp name send app end\n" // that release keeps him from ports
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

	// The file of one of the old guards is gone, so only the kernel knows that it is there.
	if err := os.Remove("/sys/fs/bpf/simple_panel_bind4"); err != nil {
		t.Fatal(err)
	}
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
