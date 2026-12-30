//go:build vm

package vm

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// numberScript tries what the kernel and the rules for the network keep from sites. Another process of root listens where it
// connects to.
const (
	numberPath   = "/usr/local/lib/sp-test-number.py"
	numberScript = `import socket, sys, threading, time
if sys.argv[1:] == ["listen"]:
    datagrams = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM); datagrams.bind("\0sp-test-number-d")
    threading.Thread(target=lambda: [datagrams.recv(9) for _ in iter(int, 1)], daemon=True).start()
    for f, a in (socket.AF_UNIX, "\0sp-test-number"), (socket.AF_INET, ("127.0.0.1", 3000)):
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
reach("name", lambda: socket.socket(socket.AF_UNIX).connect("\0sp-test-number"))
reach("send", lambda: socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM).sendto(b"x", "\0sp-test-number-d"))
reach("app", lambda: socket.create_connection(("127.0.0.1", 3000), 3))
print("end")
`
	allOfIt = "port port6 range mptcp name send app end\n"
)

// Whoever has a number from 20000 to 29999 is a site for the kernel, with or without an account, and nobody else is. Accounts
// that somebody makes get a lower one.
func TestTheNumbersOfSites(t *testing.T) {
	webServer(t)
	aptGet(t, "install", "nftables", "adduser")
	needSandbox(t)
	needBackups(t)
	finishedSetup(t)
	can := func(as syscall.Credential) string { return asUser(as, "python3 "+numberPath) }
	write(t, numberPath, numberScript)
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-number", "/usr/bin/python3", numberPath, "listen")
	within(t, 20*time.Second, "somebody listens", func() bool { return can(syscall.Credential{}) == allOfIt })

	allowed, closed := phpSpec(t, "allowed.test", "8.4"), phpSpec(t, "closed.test", "8.4")
	allowed.Network.Ports = []ident.Port{parse(t, ident.ParsePort, "3000")}
	mustApply(t, allowed)
	mustApply(t, closed)
	write(t, "/etc/login.defs", "UID_MAX 19999\nGID_MAX 19999\n") // as the setup does, see TestSetupFreshAdminHandover
	// The machine of a test has few numbers for user namespaces, which nobody here needs.
	noNamespaces := []string{"--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0"}
	output(t, "/usr/sbin/useradd", append(noNamespaces, "--create-home", "jan")...)
	output(t, "/usr/sbin/adduser", "--disabled-password", "--gecos", "", "--quiet", "ola")
	output(t, "/usr/sbin/useradd", append(noNamespaces, "--no-create-home", "--uid", "25001", "eve")...)
	for _, name := range []string{"jan", "ola"} {
		if as := credential(t, name); as.Uid >= 20000 || as.Gid >= 20000 {
			t.Errorf("%s has the number %d and the group %d", name, as.Uid, as.Gid)
		}
	}
	for who, want := range map[string]struct {
		as  syscall.Credential
		can string
	}{
		"root": {syscall.Credential{}, allOfIt}, "jan": {credential(t, "jan"), allOfIt}, "ola": {credential(t, "ola"), allOfIt},
		"a site that may use the port": {siteUser(t, allowed), "app end\n"}, "another site": {siteUser(t, closed), "end\n"},
		"an account with such a number": {credential(t, "eve"), "end\n"},
		"nobody with such a number":     {syscall.Credential{Uid: 25000, Gid: 25000}, "end\n"},
		"the last number":               {syscall.Credential{Uid: 29999, Gid: 29999}, "end\n"},
		"the one after it":              {syscall.Credential{Uid: 30000, Gid: 30000}, allOfIt},
	} {
		if got := can(want.as); got != want.can {
			t.Errorf("%s can: %q, want %q", who, got, want.can)
		}
	}
	if got := unguarded(t); len(got) > 0 {
		t.Errorf("the guards: %q", got)
	}
	// Only root can change who that is.
	for _, path := range []string{"/var/lib/simple-panel/accounts.json", "/etc/passwd", "/etc/login.defs"} {
		if out := asUser(siteUser(t, allowed), "[ ! -w "+path+" ] && echo refused"); out != "refused\n" {
			t.Errorf("a site can write %s: %s", path, out)
		}
	}

	// A number is used once.
	last := siteUser(t, closed).Uid
	if _, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: closed.Domain}); err != nil {
		t.Fatal(err)
	}
	if out := strings.TrimSpace(can(syscall.Credential{Uid: last, Gid: last})); out != "end" {
		t.Errorf("with the number of the deleted site: %q", out)
	}
	mustApply(t, closed)
	if uid := siteUser(t, closed).Uid; uid <= last || uid >= 29999 {
		t.Errorf("the next site has the number %d, after %d", uid, last)
	}
}
