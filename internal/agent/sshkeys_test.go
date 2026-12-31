package agent

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	keyOfOla = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUXMSOKz6vfnEt3hYZDPUmHmxsRTTFi+/dt6ffZ6lz"
	keyOfJan = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE3dLtrRaUJ/1hTAKl/OxpQ9Tx5N4eBYBnnNYRP2ztWT"
)

func siteKey(t *testing.T, name, line string) api.SSHKey {
	t.Helper()
	key, err := ident.ParseSSHKey(line)
	if err != nil {
		t.Fatal(err)
	}
	return api.SSHKey{Name: name, Key: key}
}

// sshServer imitates the SSH server of a host. It has read its files when it was
// reloaded last.
type sshServer struct {
	*server
	loaded  []sshd.Line
	reloads int
	port    int
	deaf    bool // it does not read its files again
	gone    bool // nobody answers
	probes  int  // connections that asked how one can log in

	wrote time.Time // the file with its PID, before that got a later time
	back  time.Time // when the drop-in came back from a backup, with its old time
	moved string    // a file that was put there at the time back, with an older time
}

// newSSHServer is a server with sshd and bubblewrap.
func newSSHServer(t *testing.T) *sshServer {
	t.Helper()
	old := sshDelay
	oldWait := sshWait
	sshDelay, sshWait = time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { sshDelay, sshWait = old, oldWait })
	s := &sshServer{server: newServer(t), port: 22}
	s.ssh = s.handleSSH
	s.changed = func(path string) (time.Time, error) {
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}, err
		}
		if (info.Name() == filepath.Base(sshDropIn) || info.Name() == s.moved) && s.back.After(info.ModTime()) {
			return s.back, nil
		}
		return info.ModTime(), nil
	}
	s.greeting = func(_ context.Context, address string) (string, error) {
		if s.gone || address != fmt.Sprintf("127.0.0.1:%d", s.port) {
			return "", errors.New("nobody listens at " + address)
		}
		return "SSH-2.0-OpenSSH_10.0\r\n", nil
	}
	for path, content := range map[string]string{
		sshd.Program:                  "",
		bubblewrap:                    "",
		"/etc/profile.d/.placeholder": "",
		"/etc/ssh/sshd_config":        sshd.IncludeLine + "\nPasswordAuthentication yes\nUsePAM yes\nAcceptEnv LANG LC_*\n",
		"/etc/ssh/sshd_config.d/50-provider.conf": "X11Forwarding yes\n",
	} {
		s.write(path, content)
	}
	s.listenSSH(22)
	s.readSSH()
	s.reset()
	return s
}

// listenSSH makes /proc show a sshd that listens on a port.
func (s *sshServer) listenSSH(port int) {
	s.t.Helper()
	s.port = port
	s.write("/proc/net/tcp", "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"+
		fmt.Sprintf("   0: 00000000:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4711 1 0 100 0 0 10 0\n", port))
	s.write("/proc/650/status", "Name:\tsshd\nUid:\t0\t0\t0\t0\n")
	s.write("/proc/650/comm", "sshd\n")
	for link, target := range map[string]string{"/proc/650/exe": sshd.Program, "/proc/650/fd/3": "socket:[4711]"} {
		if err := os.MkdirAll(filepath.Dir(s.at(link)), 0o755); err != nil {
			s.t.Fatal(err)
		}
		os.Remove(s.at(link))
		if err := os.Symlink(target, s.at(link)); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *sshServer) setTime(path string, to time.Time) {
	s.t.Helper()
	if err := os.Chtimes(s.at(path), to, to); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sshServer) configured() []sshd.Line {
	s.t.Helper()
	lines, err := sshd.Lines(s.root)
	if err != nil {
		s.t.Fatal(err)
	}
	return lines
}

// readSSH is what sshd does when it starts or is reloaded.
func (s *sshServer) readSSH() {
	if s.deaf {
		return
	}
	s.loaded = s.configured()
	// A real one never reads its files twice within one tick of the clock that Linux stamps files with,
	// four milliseconds on Debian. Here the file would get the same time again, and nobody would see it.
	var info os.FileInfo
	for info == nil || info.ModTime().Equal(s.wrote) {
		s.write("/run/sshd.pid", "650\n")
		var err error
		if info, err = os.Stat(s.at("/run/sshd.pid")); err != nil {
			s.t.Fatal(err)
		}
	}
	s.wrote = info.ModTime()
	// Later than all files, whatever the resolution of the file system is. Its clock is not that of synctest.
	soon := info.ModTime().Add(10 * time.Millisecond)
	if err := os.Chtimes(s.at("/run/sshd.pid"), soon, soon); err != nil {
		s.t.Fatal(err)
	}
}

// laterThanSSH waits until a file that is written now is later than what sshd has written. A pause of some milliseconds is
// not enough: the clock that Linux stamps files with can stand still for longer on a busy machine.
func (s *sshServer) laterThanSSH() {
	s.t.Helper()
	info, err := os.Stat(s.at("/run/sshd.pid"))
	if err != nil {
		s.t.Fatal(err)
	}
	probe := filepath.Join(s.t.TempDir(), "probe") // not where the agent looks
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if err := os.WriteFile(probe, nil, 0o600); err != nil {
			s.t.Fatal(err)
		}
		now, err := os.Stat(probe)
		if err != nil {
			s.t.Fatal(err)
		}
		if now.ModTime().After(info.ModTime()) {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatal("the clock for files stands still")
		}
	}
}

// settings is what these lines mean for a user, or for nobody in particular: the
// first value counts, and those of Match blocks before the others.
func (s *sshServer) settings(lines []sshd.Line, user string) string {
	values := map[string]string{
		"port": "22", "pidfile": "/run/sshd.pid", "passwordauthentication": "yes", "kbdinteractiveauthentication": "yes",
		"pubkeyauthentication": "yes", "permitrootlogin": "without-password", "exposeauthinfo": "no", "usepam": "no",
		"authenticationmethods": "any", "authorizedkeysfile": ".ssh/authorized_keys", "authorizedkeyscommand": "none", "trustedusercakeys": "none",
		"allowagentforwarding": "yes", "allowstreamlocalforwarding": "yes", "allowtcpforwarding": "yes", "permitopen": "any", "permitlisten": "any",
		"permittunnel": "no", "permituserrc": "yes", "permituserenvironment": "no", "x11forwarding": "no", "forcecommand": "none",
	}
	lists := []string{"allowusers", "denyusers", "allowgroups", "denygroups", "acceptenv"}
	var out strings.Builder
	set := map[string]bool{}
	for _, matched := range []bool{true, false} {
		for _, line := range lines {
			keyword := strings.ToLower(line.Keyword)
			if keyword == "match" || keyword == "include" || matched != (line.Match != "") {
				continue
			}
			// The question is about a connection from another address to port 22.
			if matched && (user == "" || strings.Contains(line.Match, "Address") || strings.Contains(line.Match, "LocalPort") || !line.MayApply(user, []string{user})) {
				continue
			}
			switch {
			case slices.Contains(lists, keyword): // they add up, but those of Match blocks replace the others
				if matched || !set[keyword] {
					for _, arg := range line.Args {
						fmt.Fprintf(&out, "%s %s\n", keyword, arg)
					}
				}
				set[keyword] = set[keyword] || matched
			case set[keyword]:
			default:
				values[keyword] = strings.Join(line.Args, " ")
				set[keyword] = true
			}
		}
	}
	fmt.Fprintf(&out, "listenaddress 0.0.0.0:%s\n", values["port"])
	for key, value := range values {
		fmt.Fprintf(&out, "%s %s\n", key, value)
	}
	return out.String()
}

// fromHere makes the blocks for connections from this server itself count.
func fromHere(lines []sshd.Line) []sshd.Line {
	lines = slices.Clone(lines)
	for i := range lines {
		if lines[i].Match == "Match Address 127.0.0.1" {
			lines[i].Match = "Match all"
		}
	}
	return lines
}

func (s *sshServer) handleSSH(c sysruntest.Call) (sysrun.Result, error) {
	switch {
	case c.Path == sshd.Program && slices.Equal(c.Args, []string{"-T"}):
		return sysrun.Result{Stdout: s.settings(s.configured(), "")}, nil
	case c.Path == sshd.Program && len(c.Args) == 3:
		user, _, _ := strings.Cut(strings.TrimPrefix(c.Args[2], "user="), ",")
		lines := s.configured()
		if strings.Contains(c.Args[2], ",addr=127.0.0.1,") {
			lines = fromHere(lines)
		}
		return sysrun.Result{Stdout: s.settings(lines, user)}, nil
	case c.Path == "/usr/bin/ssh":
		s.probes++
		if s.gone {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 255, Stderr: "connection refused"}
		}
		user := c.Args[slices.Index(c.Args, "-l")+1]
		conf := s.settings(fromHere(s.loaded), user)
		if strings.Contains(conf, "refuseconnection yes\n") {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 255, Stderr: "Connection reset by peer"}
		}
		methods := []string{"publickey"}
		for method, setting := range map[string]string{"password": "passwordauthentication", "keyboard-interactive": "kbdinteractiveauthentication"} {
			if strings.Contains(conf, setting+" yes\n") {
				methods = append(methods, method)
			}
		}
		stderr := user + "@127.0.0.1: Permission denied (" + strings.Join(methods, ",") + ")."
		return sysrun.Result{Stderr: stderr}, &sysrun.ExitError{Cmd: c.Path, Code: 255, Stderr: stderr}
	case c.Path == systemctl && slices.Contains([]string{"reload", "reload-or-restart"}, c.Args[0]) && c.Args[1] == "ssh.service":
		s.reloads++
		s.readSSH()
	}
	return sysrun.Result{}, nil
}

// applyKeys makes the keys of a site these and no others, as a panel does that knows all of
// them, and returns the progress.
func (s *sshServer) applyKeys(spec api.SiteSpec, keys ...api.SSHKey) (string, error) {
	s.t.Helper()
	present, err := s.presentSSHKeys(spec.User.String())
	if err != nil {
		s.t.Fatal(err)
	}
	req := api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: keys, Remove: []string{}}
	for _, key := range present {
		if !slices.ContainsFunc(keys, func(k api.SSHKey) bool { return k.Key.Fingerprint() == key.ID }) {
			req.Remove = append(req.Remove, key.ID)
		}
	}
	var progress []string
	_, err = s.applySSHKeys(s.t.Context(), req, func(m string) { progress = append(progress, m) })
	return strings.Join(progress, "\n"), err
}

func (s *sshServer) mustApplyKeys(spec api.SiteSpec, keys ...api.SSHKey) string {
	s.t.Helper()
	progress, err := s.applyKeys(spec, keys...)
	if err != nil {
		s.t.Fatal(err)
	}
	return progress
}

func (s *sshServer) keysStatus(spec api.SiteSpec) api.SSHKeysStatus {
	s.t.Helper()
	status, err := s.sshKeysStatus(s.t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return status
}

func (s *server) mode(path string) fs.FileMode {
	s.t.Helper()
	info, err := os.Lstat(s.at(path))
	if err != nil {
		s.t.Fatal(err)
	}
	return info.Mode()
}

func (s *server) mustRemove(path string) {
	s.t.Helper()
	if err := os.Remove(s.at(path)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) mustRemoveAll(path string) {
	s.t.Helper()
	if err := os.RemoveAll(s.at(path)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) has(path string) bool {
	s.t.Helper()
	ok, err := s.exists(path)
	if err != nil {
		s.t.Fatal(err)
	}
	return ok
}

const siteDropIn = "/etc/ssh/sshd_config.d/01-simple-panel-sites.conf"

func TestSSHKeysApply(t *testing.T) {
	s := newSSHServer(t)
	for _, spec := range []api.SiteSpec{phpSite(t, "a.test"), staticSite(t, "b.test"), proxySite(t, "c.test", "http://127.0.0.1:3000")} {
		s.apply(spec)
		user := spec.User.String()
		keys := "/etc/ssh/authorized_keys.d/" + user
		if s.has(keys) || !strings.Contains(s.read("/etc/passwd"), user) {
			t.Fatalf("%s before it has keys", spec.Domain)
		}
		s.reset()
		reloads := s.reloads
		s.mustApplyKeys(spec, siteKey(t, "Ola's laptop", keyOfOla+" ola@home"), siteKey(t, "Jan", keyOfJan))
		want := "# Managed by simple-panel; changes are overwritten.\n" + keyOfOla + " Ola's laptop\n" + keyOfJan + " Jan\n"
		if got := s.read(keys); got != want || s.mode(keys) != 0o640 {
			t.Errorf("keys %q with mode %v", got, s.mode(keys))
		}
		// Never bash: before the sandbox it would run ~/.bashrc.
		if got := s.shells[user]; got != "/bin/sh" {
			t.Errorf("shell %q", got)
		}
		if s.reloads != reloads {
			t.Error("the SSH server was reloaded, although the site had prepared it")
		}
		if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "stop user-") {
			t.Errorf("new keys ended sessions:\n%s", lines)
		}

		// Again: nothing changes.
		before := s.snapshot()
		s.reset()
		s.mustApplyKeys(spec, siteKey(t, "Ola's laptop", keyOfOla), siteKey(t, "Jan", keyOfJan))
		if got := s.changing(); len(got) > 0 || !maps.Equal(before, s.snapshot()) {
			t.Errorf("the same keys again: %q", got)
		}
		status := s.keysStatus(spec)
		if want := []api.PresentKey{{ID: siteKey(t, "", keyOfOla).Key.Fingerprint(), Name: "Ola's laptop"}, {ID: siteKey(t, "", keyOfJan).Key.Fingerprint(), Name: "Jan"}}; !slices.Equal(status.Keys, want) || status.Problem != "" {
			t.Errorf("status %+v", status)
		}
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("drift %q", state.Drift)
		}
	}
	golden(t, "sshd-sites.conf", []byte(s.read(siteDropIn)))
	if got := s.mode(siteDropIn); got != 0o644 {
		t.Errorf("mode of the drop-in: %v", got)
	}
	session := s.read("/etc/simple-panel/ssh/session")
	for _, want := range []string{"#!/bin/sh\n", "--unshare-pid", "--die-with-parent", "--proc /proc", "/run/dbus", "/etc/simple-panel ", "/proc/self/cgroup"} {
		if !strings.Contains(session, want) {
			t.Errorf("the script of sessions lacks %q", want)
		}
	}
	if s.mode("/etc/simple-panel/ssh/session") != 0o755 || s.mode("/etc/profile.d/simple-panel.sh") != 0o644 || s.mode("/etc/ssh/authorized_keys.d") != fs.ModeDir|0o711 {
		t.Error("wrong modes")
	}
}

// A site has three ways to run something, and each has rules of its own.
func TestNoWayToTheServicesOfSystemd(t *testing.T) {
	sandbox, err := templateFiles.ReadFile("templates/sandbox.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	session := string(sshSessionData)
	n := 0
	for _, m := range regexp.MustCompile(`-(/run/\S+)`).FindAllStringSubmatch(string(sandbox), -1) {
		path := m[1]
		if socket := strings.LastIndex(path, "/io.systemd."); socket >= 0 {
			path = path[:socket] + "/io.systemd.*"
		}
		if n++; !strings.Contains(session, path) {
			t.Errorf("SSH sessions still reach %s", m[1])
		}
	}
	if n < 10 {
		t.Errorf("%d paths found", n)
	}
	// Names of hosts and the journal are needed.
	for _, path := range []string{"/run/systemd/resolve", "/run/systemd/journal", "/run/systemd/notify"} {
		if strings.Contains(string(sandbox), path) || strings.Contains(session, path) {
			t.Errorf("%s is closed", path)
		}
	}
}

// changing returns the calls that could change something.
func (s *sshServer) changing() []string {
	return slices.DeleteFunc(s.lines(), func(line string) bool {
		return strings.HasPrefix(line, sshd.Program+" -T") || strings.HasPrefix(line, "/usr/bin/ssh ")
	})
}

func TestSiteAccountsHaveLimitsAndNoServicesOfTheirOwn(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	limits := unitDir + "/user-20000.slice.d/simple-panel.conf"
	golden(t, "user.slice.conf", []byte(s.read(limits)))
	// systemd would start whatever is in ~/.config/systemd/user, outside of the
	// sandbox.
	manager := unitDir + "/user@20000.service"
	if target, err := os.Readlink(s.at(manager)); err != nil || target != "/dev/null" {
		t.Errorf("the service manager of the user leads to %q, %v", target, err)
	}
	if err := s.remove(limits); err != nil {
		t.Fatal(err)
	}
	if state := s.status(spec); !slices.Contains(state.Drift, limits+" is missing") {
		t.Errorf("drift %q", state.Drift)
	}
	s.apply(spec)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if s.has(filepath.Dir(limits)) || s.has(manager) {
		t.Error("limits are left of a deleted site")
	}
}

func TestSSHKeysRefusals(t *testing.T) {
	s := newSSHServer(t)
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	s.apply(spec)
	ola := siteKey(t, "Ola", keyOfOla)
	many := []api.SSHKey{}
	for range api.MaxSSHKeys + 1 {
		many = append(many, ola)
	}
	for name, tt := range map[string]struct {
		req  api.SSHKeysApply
		code string
	}{
		"user of another site": {api.SSHKeysApply{Site: spec.Domain, User: other.User}, rpc.CodeInvalid},
		"no such site":         {api.SSHKeysApply{Site: other.Domain, User: other.User, Keys: []api.SSHKey{ola}}, rpc.CodeConflict},
		"too many":             {api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: many}, rpc.CodeInvalid},
		"the same key twice":   {api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: []api.SSHKey{ola, siteKey(t, "x", keyOfOla+" x")}}, rpc.CodeInvalid},
		"a name with a line":   {api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: []api.SSHKey{{Name: "a\n" + keyOfJan, Key: ola.Key}}}, rpc.CodeInvalid},
	} {
		tt.req.Remove = []string{} // or it would be refused for that
		s.reset()
		before := s.snapshot()
		_, err := s.applySSHKeys(t.Context(), tt.req, func(string) {})
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != tt.code {
			t.Errorf("%s: %v", name, err)
		}
		if len(s.Calls()) > 0 || !maps.Equal(before, s.snapshot()) || s.has("/etc/ssh/authorized_keys.d/"+spec.User.String()) {
			t.Errorf("%s: something was changed", name)
		}
	}
}

func TestRemovingAnSSHKeyEndsSessions(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	s.apply(spec)
	ola, jan := siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan)
	s.mustApplyKeys(spec, ola, jan)

	const stop = systemctl + " stop user-20000.slice"
	gone := false
	s.before = func(line string) {
		if line == stop {
			gone = !strings.Contains(s.read("/etc/ssh/authorized_keys.d/"+user), keyOfJan)
		}
	}
	s.reset()
	s.mustApplyKeys(spec, ola)
	if !slices.Contains(s.lines(), stop) || !gone {
		t.Errorf("a removed key: %q, gone before the sessions: %v", s.lines(), gone)
	}
	s.before = nil
	s.reset()
	s.mustApplyKeys(spec)
	if s.has("/etc/ssh/authorized_keys.d/"+user) || s.shells[user] != "/usr/sbin/nologin" || !slices.Contains(s.lines(), stop) {
		t.Errorf("without keys: shell %q, %q", s.shells[user], s.lines())
	}
	if status := s.keysStatus(spec); len(status.Keys) != 0 || status.Problem != "" {
		t.Errorf("status %+v", status)
	}
	// Somebody has deleted the line of a key by hand. That ended nothing, and whoever deletes the key in the panel wants it to.
	s.mustApplyKeys(spec, ola)
	s.reset()
	req := api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: []api.SSHKey{ola}, Remove: []string{jan.Key.Fingerprint()}}
	if _, err := s.applySSHKeys(t.Context(), req, func(string) {}); err != nil || !slices.Contains(s.lines(), stop) || len(s.keysStatus(spec).Keys) != 1 {
		t.Errorf("a key that is gone already: %v, %q", err, s.lines())
	}
	s.reset()
	req.Remove = []string{}
	if _, err := s.applySSHKeys(t.Context(), req, func(string) {}); err != nil || slices.Contains(s.lines(), stop) {
		t.Errorf("no key goes: %v, %q", err, s.lines())
	}
	s.mustApplyKeys(spec)

	// Repeated after an interruption, it still makes sure of all of it.
	s.reset()
	s.mustApplyKeys(spec)
	if !slices.Contains(s.lines(), stop) {
		t.Errorf("no keys again: %q", s.lines())
	}
}

// failing applies a first site, which the SSH server is not ready for, and keys.
func failing(t *testing.T, s *sshServer) error {
	t.Helper()
	spec := phpSite(t, "a.test")
	s.apply(spec) // the site itself does not depend on it
	_, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla))
	if s.has("/etc/ssh/authorized_keys.d/" + spec.User.String()) {
		t.Error("the key was written")
	}
	if got := cmp.Or(s.shells[spec.User.String()], "/usr/sbin/nologin"); got != "/usr/sbin/nologin" {
		t.Errorf("the shell is %s", got)
	}
	if s.has(siteDropIn) {
		t.Error("the drop-in is still there")
	}
	return err
}

func wantReported(t *testing.T, err error, wants ...string) {
	t.Helper()
	var reported *rpc.Error
	if !errors.As(err, &reported) {
		t.Fatalf("error %v", err)
	}
	for _, want := range wants {
		if !strings.Contains(reported.Message, want) {
			t.Errorf("message %q, want %q in it", reported.Message, want)
		}
	}
}

// closedBy has a file of the owner turn passwords off, which sshd has read. Whatever is written afterwards is later.
func (s *sshServer) closedBy(path, include string) {
	s.t.Helper()
	s.write("/etc/ssh/sshd_config", "Include "+include+"\n"+s.read("/etc/ssh/sshd_config"))
	s.write(path, "PasswordAuthentication no\nKbdInteractiveAuthentication no\n")
	s.readSSH()
	s.laterThanSSH()
}

// What nobody has told the running server yet must not take effect because of a
// site: it could lock the administrator out.
func TestSSHServerIsLeftAloneIfAReloadWouldChangeMore(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(*sshServer)
		want    []string
	}{
		"another port": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/60-port.conf", "Port 2222\n")
		}, []string{"port 22,", "port 2222", "sudo simple-panel setup"}},
		"a changed file": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/60-users.conf", "AllowUsers admin\n")
			late := time.Now().Add(time.Minute)
			if err := os.Chtimes(s.at("/etc/ssh/sshd_config.d/60-users.conf"), late, late); err != nil {
				t.Fatal(err)
			}
		}, []string{"/etc/ssh/sshd_config.d/60-users.conf", "sudo simple-panel setup", "sudo systemctl reload ssh"}},
		"a removed file": {func(s *sshServer) {
			if err := os.Remove(s.at("/etc/ssh/sshd_config.d/50-provider.conf")); err != nil {
				t.Fatal(err)
			}
			late := time.Now().Add(time.Minute)
			if err := os.Chtimes(s.at("/etc/ssh/sshd_config.d"), late, late); err != nil {
				t.Fatal(err)
			}
		}, []string{"/etc/ssh/sshd_config.d", "sudo simple-panel setup", "sudo systemctl reload ssh"}},
		"a removed file of another directory": {func(s *sshServer) {
			s.closedBy("/etc/ssh/own.d/a.conf", "/etc/ssh/own.d/*.conf")
			s.mustRemove("/etc/ssh/own.d/a.conf")
		}, []string{"/etc/ssh/own.d was changed", "sudo simple-panel setup"}},
		"an emptied file": {func(s *sshServer) {
			s.closedBy("/etc/ssh/own.d/a.conf", "own.d/*.conf")
			s.write("/etc/ssh/own.d/a.conf", "")
		}, []string{"/etc/ssh/own.d/a.conf was changed", "sudo simple-panel setup"}},
		"a file beside that of sshd, which is gone": {func(s *sshServer) {
			s.closedBy("/etc/ssh/own.conf", "own.conf")
			s.mustRemove("/etc/ssh/own.conf")
		}, []string{`/etc/ssh/sshd_config has the line "Include own.conf"`, "sudo simple-panel setup"}},
		"a file elsewhere, which is gone": {func(s *sshServer) {
			s.closedBy("/etc/own/a.conf", "/etc/own/a.conf")
			s.mustRemove("/etc/own/a.conf")
		}, []string{`"Include /etc/own/a.conf"`, sshd.DropInDir}},
		"a file in one of several directories, which is gone": {func(s *sshServer) {
			s.closedBy("/etc/ssh/own.d/x/a.conf", "/etc/ssh/own.d/*/a.conf")
			s.mustRemove("/etc/ssh/own.d/x/a.conf")
		}, []string{`"Include /etc/ssh/own.d/*/a.conf"`, sshd.DropInDir}},
		"a directory that is gone": {func(s *sshServer) {
			s.closedBy("/etc/ssh/own.d/a.conf", "/etc/ssh/own.d/*.conf")
			s.mustRemoveAll("/etc/ssh/own.d")
		}, []string{`"Include /etc/ssh/own.d/*.conf"`, "delete that line"}},
		"the one above it is gone": {func(s *sshServer) {
			s.closedBy("/etc/ssh/own/x/a.conf", "/etc/ssh/own/x/*.conf")
			s.mustRemoveAll("/etc/ssh/own")
		}, []string{`"Include /etc/ssh/own/x/*.conf"`, "delete that line"}},
		"a link that leads to another directory now": {func(s *sshServer) {
			if err := errors.Join(os.MkdirAll(s.at("/etc/ssh/b"), 0o755), os.MkdirAll(s.at("/etc/ssh/a"), 0o755)); err != nil {
				t.Fatal(err)
			}
			s.link("a", "/etc/ssh/own.d")
			s.closedBy("/etc/ssh/own.d/a.conf", "/etc/ssh/own.d/*.conf")
			s.link("b", "/etc/ssh/own.d")
		}, []string{`"Include /etc/ssh/own.d/*.conf"`, "delete that line"}},
		"the directory of the panel is gone": {func(s *sshServer) {
			s.closedBy("/etc/ssh/sshd_config.d/00-simple-panel.conf", "/etc/ssh/sshd_config.d/*.conf")
			s.mustRemoveAll(sshd.DropInDir)
		}, []string{sshd.IncludeLine, "make a directory there"}},
		"not running": {func(s *sshServer) {
			s.write("/proc/net/tcp", "")
		}, []string{"no SSH server is running"}},
		"not installed": {func(s *sshServer) {
			if err := os.Remove(s.at(sshd.Program)); err != nil {
				t.Fatal(err)
			}
		}, []string{"openssh-server"}},
		"drop-ins that are not read": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config", "UsePAM yes\nMatch User x\n"+sshd.IncludeLine+"\n")
			s.readSSH()
		}, []string{sshd.IncludeLine}},
		"a person whose name looks like that of a site": {func(s *sshServer) {
			s.write("/etc/passwd", s.read("/etc/passwd")+"sp_john:x:1001:1001::/home/sp_john:/bin/bash\n")
		}, []string{"sp_john"}},
	} {
		s := newSSHServer(t)
		tt.prepare(s)
		err := failing(t, s)
		t.Log(name, err)
		wantReported(t, err, tt.want...)
		if s.reloads > 0 {
			t.Errorf("%s: the SSH server was reloaded", name)
		}
	}
}

func TestSSHServerComesBackAfterAFailure(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(*sshServer)
		want    []string
	}{
		"sshd rejects it": {func(s *sshServer) {
			s.fail[sshd.Program+" -t"] = "Bad configuration option: x"
		}, []string{"Bad configuration option: x"}},
		"another Match block wins": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/00-a.conf", "Match User *\n    AllowTcpForwarding yes\n")
			s.readSSH()
		}, []string{"/etc/ssh/sshd_config.d/00-a.conf", "AllowTcpForwarding yes", "Match User *"}},
		"a setting for everybody": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/00-a.conf", "PermitUserEnvironment yes\n")
			s.readSSH()
		}, []string{"/etc/ssh/sshd_config.d/00-a.conf", "PermitUserEnvironment yes"}},
		"no PAM": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/00-a.conf", "UsePAM no\n")
			s.readSSH()
		}, []string{"UsePAM no"}},
		"the reload fails": {func(s *sshServer) {
			s.fail[systemctl+" reload ssh.service"] = "Job for ssh.service failed"
		}, []string{"Job for ssh.service failed"}},
	} {
		s := newSSHServer(t)
		tt.prepare(s)
		err := failing(t, s)
		t.Log(name, err)
		wantReported(t, err, tt.want...)
		if !strings.Contains(err.Error(), "as before") && !strings.Contains(name, "rejects") {
			t.Errorf("%s: nothing about the state now: %v", name, err)
		}
		if slices.ContainsFunc(s.loaded, func(l sshd.Line) bool { return l.File == siteDropIn }) {
			t.Errorf("%s: the SSH server still uses the drop-in", name)
		}
		if marker := s.files(unfinishedDir); marker != "" {
			t.Errorf("%s: markers %q", name, marker)
		}
	}
}

func TestSSHServerThatCannotBePutBack(t *testing.T) {
	s := newSSHServer(t)
	for _, verb := range []string{"reload", "reload-or-restart"} {
		s.fail[systemctl+" "+verb+" ssh.service"] = "Job for ssh.service failed"
	}
	wantReported(t, failing(t, s), "could not be put back", "Keep open sessions open")
	if s.files(unfinishedDir) != sshMarker {
		t.Errorf("markers %q", s.files(unfinishedDir))
	}
}

// Killed between writing the files and the reload.
func TestInterruptedChangeOfTheSSHServer(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	if err := s.mark(sshMarker, markApply); err != nil {
		t.Fatal(err)
	}
	late := time.Now().Add(time.Minute) // the running server has not read it
	if err := os.Chtimes(s.at("/etc/ssh/sshd_config.d"), late, late); err != nil {
		t.Fatal(err)
	}
	reloads := s.reloads
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	if s.reloads == reloads || s.files(unfinishedDir) != "" {
		t.Errorf("%d reloads, markers %q", s.reloads-reloads, s.files(unfinishedDir))
	}
}

func TestSSHServerThatKeepsSitesOut(t *testing.T) {
	for _, tt := range []struct{ line, want string }{
		{"AllowUsers root admin", `"AllowUsers root admin sp_*"`},
		{"AllowGroups ssh-users", `"AllowGroups ssh-users sp_*"`},
		{"DenyUsers bad sp_*", `"DenyUsers bad"`},
		{"AllowUsers admin *@192.0.2.0/24", "from some addresses only"},
	} {
		s := newSSHServer(t)
		s.write("/etc/ssh/sshd_config.d/60-users.conf", tt.line+"\n")
		s.readSSH()
		spec := phpSite(t, "a.test")
		s.apply(spec)
		if status := s.keysStatus(spec); status.Problem != "" {
			t.Errorf("%s: a problem without keys: %s", tt.line, status.Problem)
		}
		progress := s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		problem := s.keysStatus(spec).Problem
		for where, text := range map[string]string{"progress": progress, "status": problem} {
			if !strings.Contains(text, tt.want) || !strings.Contains(text, "/etc/ssh/sshd_config.d/60-users.conf") {
				t.Errorf("%s: %s %q", tt.line, where, text)
			}
		}
		// The line is corrected.
		s.write("/etc/ssh/sshd_config.d/60-users.conf", "AllowUsers root sp_*\n")
		if problem := s.keysStatus(spec).Problem; problem != "" {
			t.Errorf("after the correction: %s", problem)
		}
	}
}

// sshd then says nothing to the panel either, which is no reason to do without the keys.
func TestSSHServerThatRefusesThisServerItself(t *testing.T) {
	s := newSSHServer(t)
	const file = "/etc/ssh/sshd_config.d/60-refuse.conf"
	s.write(file, "Match Address 127.0.0.1\nRefuseConnection yes\n")
	s.readSSH()
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	if problem := s.keysStatus(spec).Problem; problem != "" || s.probes > 0 {
		t.Errorf("problem %q, %d probes", problem, s.probes)
	}
	s.write(file, "Match User sp_*\nRefuseConnection yes\n")
	s.readSSH()
	if problem := s.keysStatus(spec).Problem; !strings.Contains(problem, file+` has the line "RefuseConnection yes" below "Match User sp_*"`) {
		t.Errorf("all sites are refused: %q", problem)
	}
}

func TestSSHKeysStatusTellsWhatIsMissing(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	s.write(siteDropIn, "# edited\n")
	if problem := s.keysStatus(spec).Problem; !strings.Contains(problem, siteDropIn+" was changed") {
		t.Errorf("an edited drop-in: %q", problem)
	}
	if drift := s.status(spec).Drift; !slices.Contains(drift, siteDropIn+" was changed") {
		t.Errorf("drift %q", drift)
	}
	if err := os.Remove(s.at(bubblewrap)); err != nil {
		t.Fatal(err)
	}
	if problem := s.keysStatus(spec).Problem; !strings.Contains(problem, "apt-get install bubblewrap") {
		t.Errorf("without bubblewrap: %q", problem)
	}
	_, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
	wantReported(t, err, "apt-get install bubblewrap")
	// Access can always be taken away.
	s.fail[sshd.Program] = "broken"
	s.mustApplyKeys(spec)
	if s.has("/etc/ssh/authorized_keys.d/" + spec.User.String()) {
		t.Error("the key is still there")
	}
	if status, err := s.sshKeysStatus(t.Context(), api.SiteRef{Domain: domain(t, "none.test")}, nil); err != nil || len(status.Keys) > 0 {
		t.Errorf("status of no site: %+v, %v", status, err)
	}
}

// Whoever has just thrown somebody out has to know if he may still be in, also if others keep their keys, and whatever else is wrong.
func TestSessionsThatDidNotEndAreSaid(t *testing.T) {
	const says = "SSH sessions of a removed key may still be open. Apply the keys again to end them."
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	ola := siteKey(t, "Ola", keyOfOla)
	s.mustApplyKeys(spec, ola, siteKey(t, "Jan", keyOfJan))
	s.fail[systemctl+" stop user-20000.slice"] = "no"
	if _, err := s.applyKeys(spec, ola); err == nil {
		t.Fatal("this test needs sessions that do not end")
	}
	if status := s.keysStatus(spec); status.Problem != says || !status.Repairable || status.Closed || len(status.Keys) != 1 {
		t.Errorf("%+v", status)
	}
	s.write(siteDropIn, "# edited\n")
	if status := s.keysStatus(spec); !strings.HasPrefix(status.Problem, says+" "+siteDropIn+" was changed") || !status.Repairable {
		t.Errorf("and another problem: %+v", status)
	}
	clear(s.fail)
	s.mustApplyKeys(spec, ola)
	if status := s.keysStatus(spec); status.Problem != "" {
		t.Errorf("applied again: %+v", status)
	}
	// With a key, a session is what it is for.
	s.write("/proc/4242/status", "Name:\tbash\nState:\tS (sleeping)\nUid:\t20000\t20000\t20000\t20000\n")
	s.write("/proc/4242/cgroup", "0::/user.slice/user-20000.slice/session-1.scope\n")
	if status := s.keysStatus(spec); status.Problem != "" {
		t.Errorf("somebody works: %+v", status)
	}
	// A key of an authority is more than one key.
	path := "/etc/ssh/authorized_keys.d/" + spec.User.String()
	s.write(path, s.read(path)+"cert-authority "+keyOfJan+" ca\n")
	if keys := s.keysStatus(spec).Keys; len(keys) != 2 || keys[1].Name != "ca (an authority, which lets in every key that it has signed) (written by hand)" {
		t.Errorf("%+v", keys)
	}
}

func TestDeletionEndsSSHAccessFirst(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	s.reset()
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	lines := s.lines()
	end, user := slices.Index(lines, systemctl+" stop user-20000.slice"), slices.Index(lines, "/usr/sbin/userdel "+spec.User.String())
	if end < 0 || user < end {
		t.Errorf("deletion: %q", lines)
	}
	if s.has("/etc/ssh/authorized_keys.d/" + spec.User.String()) {
		t.Error("the keys are left")
	}
	// It is for all sites, and closes ~/.ssh/authorized_keys for the next one.
	if !s.has(siteDropIn) {
		t.Error("the drop-in went with one site")
	}
}

// After an upgrade of the panel, sites that are there already get what it brings.
func TestAgentPreparesSSHWhenItStarts(t *testing.T) {
	s := newSSHServer(t)
	s.UpdateSSH(t.Context())
	if s.has(siteDropIn) {
		t.Error("a server without sites was changed")
	}
	spec := phpSite(t, "a.test")
	s.apply(spec)
	limits := unitDir + "/user-20000.slice.d/simple-panel.conf"
	for _, path := range []string{siteDropIn, limits, sshSession} {
		s.write(path, "# of an earlier version\n")
	}
	s.readSSH()
	s.UpdateSSH(t.Context())
	for _, path := range []string{siteDropIn, limits, sshSession} {
		if strings.Contains(s.read(path), "earlier version") {
			t.Errorf("%s was not updated", path)
		}
	}
	reloads := s.reloads
	s.UpdateSSH(t.Context())
	if s.reloads != reloads {
		t.Error("another start reloads the SSH server again")
	}
}

// Without passwords for anybody, a server that has not read the drop-in offers the
// same as one that has. Only the file with its PID tells them apart.
func TestSSHServerThatDoesNotReadItsFiles(t *testing.T) {
	for _, passwords := range []string{"yes", "no"} {
		s := newSSHServer(t)
		s.write("/etc/ssh/sshd_config", sshd.IncludeLine+"\nPasswordAuthentication "+passwords+"\nKbdInteractiveAuthentication "+passwords+"\nUsePAM yes\n")
		s.readSSH()
		s.deaf = true
		spec := phpSite(t, "a.test")
		var progress []string
		if _, err := s.applySite(t.Context(), spec, func(m string) { progress = append(progress, m) }); err != nil {
			t.Fatal(err)
		}
		if text := strings.Join(progress, "\n"); !strings.Contains(text, "has not read") || !strings.Contains(text, "as before") {
			t.Errorf("passwords %s: %s", passwords, text)
		}
		if s.has(siteDropIn) || s.probes > 0 {
			t.Errorf("passwords %s: the drop-in is there: %v, %d probes", passwords, s.has(siteDropIn), s.probes)
		}
	}
	// Without the file nobody can tell.
	s := newSSHServer(t)
	if err := os.Remove(s.at("/run/sshd.pid")); err != nil {
		t.Fatal(err)
	}
	wantReported(t, failing(t, s), "/run/sshd.pid")
	if s.reloads > 0 {
		t.Error("the SSH server was reloaded")
	}
}

func TestSSHServerThatEndsAtTheReload(t *testing.T) {
	s := newSSHServer(t)
	s.before = func(line string) {
		if line == systemctl+" reload ssh.service" {
			s.gone = true
		}
	}
	spec := phpSite(t, "a.test")
	apply := func() string {
		var progress []string
		if _, err := s.applySite(t.Context(), spec, func(m string) { progress = append(progress, m) }); err != nil {
			t.Fatal(err)
		}
		return strings.Join(progress, "\n")
	}
	if text := apply(); strings.Contains(text, "as before") || !strings.Contains(text, "could not be put back") {
		t.Errorf("nobody answers after the rollback: %s", text)
	}
	// The rollback starts it again.
	s = newSSHServer(t)
	s.before = func(line string) {
		switch line {
		case systemctl + " reload ssh.service":
			s.gone = true
		case systemctl + " reload-or-restart ssh.service":
			s.gone = false
		}
	}
	if text := apply(); !strings.Contains(text, "connection refused") || !strings.Contains(text, "as before") {
		t.Errorf("it answers after the rollback: %s", text)
	}
}

// sshd makes an address wait that asks too often.
func TestSSHServerIsAskedOnlyOnce(t *testing.T) {
	s := newSSHServer(t)
	s.apply(phpSite(t, "a.test"))
	s.apply(phpSite(t, "b.test"))
	if s.probes != 1 {
		t.Errorf("%d probes", s.probes)
	}
}

type killedAgent struct{}

// killedAt runs f and ends it when a program is about to start, as if the agent
// was killed.
func (s *server) killedAt(text string, f func()) {
	s.t.Helper()
	defer func() {
		s.before = nil
		if v := recover(); v != (killedAgent{}) {
			s.t.Errorf("not killed at %q: %v", text, v)
		}
	}()
	s.before = func(line string) {
		if strings.Contains(line, text) {
			panic(killedAgent{})
		}
	}
	f()
}

// However the removal of a key stops, the next one does not report success before
// the sessions have ended.
func TestRemovalOfASSHKeyIsFinished(t *testing.T) {
	const stop = systemctl + " stop user-20000.slice"
	for _, left := range []int{0, 1} {
		for _, at := range []string{"/usr/sbin/usermod", stop} {
			for _, how := range []string{"fails", "is killed"} {
				name := fmt.Sprintf("%d keys left, %s %s", left, at, how)
				s := newSSHServer(t)
				spec := phpSite(t, "a.test")
				user := spec.User.String()
				s.apply(spec)
				keys := []api.SSHKey{siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan)}
				s.mustApplyKeys(spec, keys...)
				if left > 0 { // or usermod would have nothing to do
					s.write("/etc/passwd", strings.ReplaceAll(s.read("/etc/passwd"), ":/bin/sh\n", ":/bin/false\n"))
				}
				keys = keys[:left]
				if how == "fails" {
					s.fail[at] = "no"
					if _, err := s.applyKeys(spec, keys...); err == nil {
						t.Errorf("%s: no error", name)
					}
					clear(s.fail)
				} else {
					s.killedAt(at, func() { s.applyKeys(spec, keys...) })
				}
				if data, _ := os.ReadFile(s.at("/etc/ssh/authorized_keys.d/" + user)); strings.Contains(string(data), keyOfJan) {
					t.Errorf("%s: the key still counts", name)
				}
				ended := slices.Contains(s.lines(), stop) && at != stop
				s.reset()
				s.mustApplyKeys(spec, keys...)
				if !ended && !slices.Contains(s.lines(), stop) {
					t.Errorf("%s: success, but the sessions go on: %q", name, s.lines())
				}
				if marker := s.files(unfinishedDir); marker != "" {
					t.Errorf("%s: markers %q", name, marker)
				}
				if state := s.status(spec); len(state.Drift) > 0 {
					t.Errorf("%s: drift %q", name, state.Drift)
				}
			}
		}
	}
}

// The same if somebody applies the site, deletes it, or only the agent starts again.
func TestOthersFinishTheRemovalOfASSHKeyToo(t *testing.T) {
	const stop = systemctl + " stop user-20000.slice"
	for name, next := range map[string]func(*sshServer, api.SiteSpec){
		"site":     func(s *sshServer, spec api.SiteSpec) { s.apply(spec) },
		"start":    func(s *sshServer, _ api.SiteSpec) { s.UpdateSSH(s.t.Context()) },
		"deletion": func(s *sshServer, spec api.SiteSpec) { s.delete(spec) },
	} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
		s.killedAt(stop, func() { s.applyKeys(spec, siteKey(t, "Ola", keyOfOla)) })
		s.reset()
		next(s, spec)
		if !slices.Contains(s.lines(), stop) || s.files(unfinishedDir) != "" {
			t.Errorf("%s: %q, markers %q", name, s.lines(), s.files(unfinishedDir))
		}
	}
}

// What refuses new keys does not protect old ones.
func TestKeysAreRemovedBeforeAnythingIsRefused(t *testing.T) {
	for name, breakIt := range map[string]func(*sshServer){
		"no sandbox": func(s *sshServer) { os.Remove(s.at(bubblewrap)) },
		"broken sshd": func(s *sshServer) {
			s.write(siteDropIn, "# edited\n")
			s.fail[sshd.Program] = "broken"
		},
	} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
		breakIt(s)
		s.reset()
		if _, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla)); err == nil {
			t.Errorf("%s: no error", name)
		}
		keys := s.read("/etc/ssh/authorized_keys.d/" + spec.User.String())
		if strings.Contains(keys, keyOfJan) || !strings.Contains(keys, keyOfOla) || !slices.Contains(s.lines(), systemctl+" stop user-20000.slice") {
			t.Errorf("%s: keys %q, %q", name, keys, s.lines())
		}
	}
	// A line that the panel has not written counts for sshd as well.
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	path := "/etc/ssh/authorized_keys.d/" + spec.User.String()
	s.write(path, s.read(path)+`command="/bin/sh" `+keyOfJan+"\n")
	s.reset()
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	if strings.Contains(s.read(path), keyOfJan) || !slices.Contains(s.lines(), systemctl+" stop user-20000.slice") {
		t.Errorf("a foreign line: %q", s.lines())
	}
}

const sshdGroup = "/system.slice/ssh.service"

// connection adds a process of sshd that serves somebody who has named a user. It
// began so many hundredths of a second after the start of the system, which is
// 1000 seconds ago.
func (s *sshServer) connection(pid, user string, started int) {
	s.process(pid, "0", "sshd-session: "+user+" [priv]", sshd.SessionProgram, sshdGroup, started)
}

func (s *sshServer) process(pid, uid, title, exe, group string, started int) {
	s.t.Helper()
	dir := "/proc/" + pid
	s.write(dir+"/status", "Name:\tsshd-session\nState:\tS (sleeping)\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\n")
	s.write(dir+"/stat", fmt.Sprintf("%s (a ) b) S 1 1 1 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 %d 1 1\n", pid, started))
	s.write(dir+"/cmdline", title+"\x00\x00\x00")
	s.write(dir+"/cgroup", "0::"+group+"\n")
	if err := os.Symlink(exe, s.at(dir+"/exe")); err != nil {
		s.t.Fatal(err)
	}
}

// killed returns the processes that a command line kills, or nil.
func killed(line string) []string {
	pids, ok := strings.CutPrefix(line, "/usr/bin/kill -KILL -- ")
	if !ok || strings.HasPrefix(pids, "-") {
		return nil
	}
	return strings.Fields(pids)
}

// sshd has accepted the key a moment ago, but the session has not begun yet, so it
// is not in the slice that is stopped.
func TestRemovalOfASSHKeyEndsLoginsInProgress(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	s.connection("701", user, 99_900)
	s.process("702", "0", "sshd-session: "+user+" [priv]", sshd.SessionProgram, "/user.slice/user-20000.slice/session-3.scope", 99_900) // the slice sees to it
	s.connection("703", user+"x", 99_900)
	s.connection("704", "admin", 99_900)
	s.process("705", "33", "sshd-session: "+user+" [priv]", sshd.SessionProgram, sshdGroup, 99_900) // anybody can call himself that
	s.process("706", "0", "sshd-session: "+user+" [priv]", "/usr/bin/vim", sshdGroup, 99_900)
	s.connection("707", user, 100_001) // too late for the removed key
	s.connection("708", user, 100_000)
	s.reset()
	s.before = func(line string) {
		for _, pid := range killed(line) {
			if s.has("/etc/ssh/authorized_keys.d/" + user) {
				t.Error("killed while the key still counts")
			}
			os.RemoveAll(s.at("/proc/" + pid))
		}
	}
	s.mustApplyKeys(spec)
	lines := s.lines()
	kill, stop := slices.Index(lines, "/usr/bin/kill -KILL -- 701 708"), slices.Index(lines, systemctl+" stop user-20000.slice")
	if kill < 0 || stop < kill {
		t.Errorf("%q", lines)
	}
	for _, pid := range []string{"702", "703", "704", "705", "706", "707"} {
		if !s.has("/proc/" + pid) {
			t.Errorf("process %s was killed", pid)
		}
	}
}

// Whoever knows the domain knows the user, and can connect all the time without
// any key.
func TestStrangersDoNotKeepSessionsOpen(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
	next := 800
	arrive := func(started int) {
		s.connection(fmt.Sprint(next), user, started)
		next++
	}
	arrive(99_990)
	s.before = func(line string) {
		for _, pid := range killed(line) {
			os.RemoveAll(s.at("/proc/" + pid))
		}
		if strings.HasPrefix(line, "/usr/bin/kill") || strings.Contains(line, " stop user-") {
			arrive(100_000 + next)
		}
	}
	s.reset()
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	if !slices.Contains(s.lines(), systemctl+" stop user-20000.slice") {
		t.Errorf("%q", s.lines())
	}
	s.apply(spec)
	if err := s.delete(spec); err != nil {
		t.Error(err)
	}
}

// Even a login that cannot be ended keeps nobody from changing the site.
func TestEndingSSHSessionsIsBounded(t *testing.T) {
	old := sshEndLimit
	sshEndLimit = 50 * time.Millisecond
	t.Cleanup(func() { sshEndLimit = old })
	const stop = systemctl + " stop user-20000.slice"
	for name, breakIt := range map[string]func(*sshServer, api.SiteSpec){
		"a login that stays": func(s *sshServer, spec api.SiteSpec) { s.connection("900", spec.User.String(), 1) },
		"systemd hangs":      func(s *sshServer, _ api.SiteSpec) { s.hang = func(line string) bool { return line == stop } },
		"systemd refuses":    func(s *sshServer, _ api.SiteSpec) { s.fail[stop] = "no" },
	} {
		inBubble(t, name, func(t *testing.T) {
			s := newSSHServer(t)
			spec := phpSite(t, "a.test")
			s.apply(spec)
			s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
			breakIt(s, spec)
			s.reset()
			// Nobody is told that the key is gone for good while a session may be open.
			if _, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla)); err == nil {
				t.Errorf("%s: no error", name)
			}
			if n := strings.Count(strings.Join(s.lines(), "\n"), stop); n == 0 || name == "a login that stays" && n < 2 {
				t.Errorf("%s: the slice was stopped %d times", name, n)
			}
			for _, enabled := range []bool{true, false} {
				spec.Enabled = enabled
				var progress []string
				if _, err := s.applySite(t.Context(), spec, func(m string) { progress = append(progress, m) }); err != nil {
					t.Errorf("%s: apply, enabled %v: %v", name, enabled, err)
				}
				if text := strings.Join(progress, "\n"); !strings.Contains(text, "sessions that should have ended may still be open") {
					t.Errorf("%s: nothing about the sessions: %s", name, text)
				}
			}
			if s.files(unfinishedDir) != sshSessionsMarker(spec.User.String()) {
				t.Errorf("%s: markers %q", name, s.files(unfinishedDir))
			}
			if err := s.delete(spec); err != nil {
				t.Errorf("%s: delete: %v", name, err)
			}
			if marker := s.files(unfinishedDir); marker != "" || strings.Contains(s.read("/etc/passwd"), spec.User.String()) {
				t.Errorf("%s: left of the site: markers %q", name, marker)
			}
		})
	}
}

func TestInterruptedLimitsAreLoadedLater(t *testing.T) {
	const reload = systemctl + " daemon-reload"
	for _, how := range []string{"fails", "is killed"} {
		s := newServer(t)
		spec := staticSite(t, "a.test")
		apply := func() error {
			_, err := s.applySite(t.Context(), spec, func(string) {})
			return err
		}
		if how == "fails" {
			s.fail[reload] = "no"
			if err := apply(); err == nil {
				t.Error("no error")
			}
			clear(s.fail)
		} else {
			s.killedAt(reload, func() { apply() })
		}
		s.reset()
		s.apply(spec)
		if !slices.Contains(s.lines(), reload) {
			t.Errorf("%s: systemd never learns about the limits: %q", how, s.lines())
		}
		s.reset()
		s.apply(spec)
		if slices.Contains(s.lines(), reload) || s.files(unfinishedDir) != "" {
			t.Errorf("%s: and once more: %q, markers %q", how, s.lines(), s.files(unfinishedDir))
		}
	}
}

func TestApplyingTheSiteRepairsItsSSHAccess(t *testing.T) {
	for _, keys := range []bool{true, false} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		user := spec.User.String()
		s.apply(spec)
		path := "/etc/ssh/authorized_keys.d/" + user
		want := "/usr/sbin/nologin"
		if keys {
			s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
			if err := os.Chmod(s.at(path), 0o666); err != nil {
				t.Fatal(err)
			}
			want = "/bin/sh"
		}
		s.write("/etc/passwd", strings.ReplaceAll(s.read("/etc/passwd"), ":"+want+"\n", ":/bin/bash\n"))
		if drift := s.status(spec).Drift; len(drift) == 0 {
			t.Fatal("no drift")
		}
		if problem := s.keysStatus(spec).Problem; (problem != "") != keys {
			t.Errorf("keys %v: problem %q", keys, problem)
		}
		s.apply(spec)
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("keys %v: drift after the repair: %q", keys, state.Drift)
		}
		if problem := s.keysStatus(spec).Problem; problem != "" {
			t.Errorf("keys %v: %s", keys, problem)
		}
	}
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	s.write("/etc/passwd", strings.ReplaceAll(s.read("/etc/passwd"), ":/bin/sh\n", ":/usr/sbin/nologin\n"))
	if problem := s.keysStatus(spec).Problem; !strings.Contains(problem, "/usr/sbin/nologin") {
		t.Errorf("a wrong shell: %q", problem)
	}
}

// Files of the administrator that come later than the keys.
func TestSSHSettingsOfSitesAreCheckedAgain(t *testing.T) {
	const path = "/etc/ssh/sshd_config.d/00-office.conf"
	for content, refused := range map[string]bool{
		"Match User *\n AllowTcpForwarding yes\n":                                                     true,
		"Match Address 192.0.2.0/24\n AllowTcpForwarding yes\n":                                       true,
		"Match LocalPort 2222\n ForceCommand none\n":                                                  true,
		"Match User sp_*,admin Address 192.0.2.7\n PasswordAuthentication yes\n":                      true,
		"Match Address 192.0.2.7\n ChallengeResponseAuthentication yes\n":                             true,
		"Match Address 192.0.2.7\n SkeyAuthentication yes\n":                                          true,
		"PermitUserEnvironment yes\n":                                                                 true,
		"Match User admin Address 192.0.2.0/24\n AllowTcpForwarding yes\n":                            false,
		"Match User !sp_*,* Address 192.0.2.7\n AllowTcpForwarding yes\n":                             false,
		"Match Group staff\n AllowTcpForwarding yes\n":                                                false,
		"Match Address 192.0.2.0/24\n PasswordAuthentication no\n X11Forwarding NO\n MaxSessions 3\n": false,
		"Match all\n AcceptEnv LD_PRELOAD\n":                                                          true,
	} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		s.write(path, content)
		s.readSSH()
		problem := s.keysStatus(spec).Problem
		_, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
		if (problem != "") != refused || (err != nil) != refused || refused && (!strings.Contains(problem, path) || !strings.Contains(err.Error(), path)) {
			t.Errorf("%q: problem %q, error %v", content, problem, err)
		}
	}
	// Options come before all files.
	for options, refused := range map[string]bool{"-4": false, `"-o ForceCommand=none"`: true, "-f /etc/ssh/other": true} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		s.write("/etc/default/ssh", "SSHD_OPTS="+options+"\n")
		problem := s.keysStatus(spec).Problem
		_, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
		if (problem != "") != refused || (err != nil) != refused || refused && (!strings.Contains(problem, "/etc/default/ssh") || !strings.Contains(err.Error(), "/etc/default/ssh") || !strings.Contains(err.Error(), "simple-panel setup")) {
			t.Errorf("%q: problem %q, error %v", options, problem, err)
		}
	}
	// Blocks after ours change nothing, because the first one counts. Only AcceptEnv
	// adds up.
	for content, refused := range map[string]bool{
		"Match Address 192.0.2.0/24\n AllowTcpForwarding yes\n":     false,
		"Match Address 192.0.2.0/24\n AcceptEnv LANG LD_PRELOAD\n":  true,
		"Match Address 192.0.2.0/24\n AcceptEnv LANG LC_ALL LC_?\n": false,
		"Match all\n AcceptEnv LC_ALL LC_*\n":                       false,
		"Match Address 192.0.2.0/24\n AcceptEnv L*\n":               true,
	} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		s.write("/etc/ssh/sshd_config.d/90-late.conf", content)
		s.readSSH()
		if problem := s.keysStatus(spec).Problem; (problem != "") != refused {
			t.Errorf("late %q: %q", content, problem)
		}
	}
}

// The ports of all SSH servers together are those of the files, but that of the panel would get a new one.
func TestAFileThatWasNotReadWithASecondServer(t *testing.T) {
	const other = "/etc/ssh/sshd_config.d/50-provider.conf"
	const want = "sudo simple-panel setup"
	for _, content := range []string{"X11Forwarding no\n", "Port 22\nPort 2222\n"} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.write("/proc/net/tcp", s.read("/proc/net/tcp")+"   1: 00000000:08AE 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4712 1 0 100 0 0 10 0\n")
		s.write("/proc/651/status", "Name:\tsshd\nUid:\t0\t0\t0\t0\n")
		s.link(sshd.Program, "/proc/651/exe")
		s.link("socket:[4712]", "/proc/651/fd/3")
		s.laterThanSSH()
		s.write(other, content)
		_, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", content, err)
		}
	}
}

// Another file can have come before the drop-in since that was loaded. If then only the
// script of the sessions is out of date, sshd needs no reload, but the sessions of the
// site would still not get into the sandbox.
func TestSSHSettingsAreCheckedWhenOnlyTheScriptChanges(t *testing.T) {
	for _, path := range []string{sshSession, sshProfile} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec) // sshd knows the drop-in, and nobody has access yet
		s.setTime(sshDropIn, time.Now().Add(-time.Hour))
		s.write("/etc/ssh/sshd_config.d/00-office.conf", "Match User sp_*\n ForceCommand none\n")
		s.readSSH()
		s.write(path, "# of an earlier version\n")
		s.reset()
		_, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla))
		if err == nil || !strings.Contains(err.Error(), "00-office.conf") || !strings.Contains(err.Error(), "ForceCommand none") {
			t.Errorf("%s: %v", path, err)
		}
		if ok, _ := s.exists(sshKeysPath(spec.User.String())); ok {
			t.Errorf("%s: the key was let in", path)
		}
		if shell, err := s.shellOf(spec.User.String()); err != nil || shell == sshShell {
			t.Errorf("%s: the shell is %s, %v", path, shell, err)
		}
		if strings.Contains(strings.Join(s.lines(), "\n"), "ssh.service") {
			t.Errorf("%s: sshd was reloaded for nothing: %q", path, s.lines())
		}

		if err := os.Remove(s.at("/etc/ssh/sshd_config.d/00-office.conf")); err != nil {
			t.Fatal(err)
		}
		s.readSSH()
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		if problem := s.keysStatus(spec).Problem; problem != "" {
			t.Errorf("%s: %s", path, problem)
		}
	}
}

// What the page offers to repair, applying the same keys has to repair.
func TestApplyingTheKeysMendsWhatIsRepairable(t *testing.T) {
	for name, tt := range map[string]struct {
		damage     func(s *sshServer, user string)
		repairable bool
	}{
		"no script":     {func(s *sshServer, _ string) { os.Remove(s.at(sshSession)) }, true},
		"no drop-in":    {func(s *sshServer, _ string) { os.Remove(s.at(sshDropIn)); s.readSSH() }, true},
		"mode of keys":  {func(s *sshServer, user string) { os.Chmod(s.at(sshKeysPath(user)), 0o600) }, true},
		"another shell": {func(s *sshServer, user string) { s.ensureShell(s.t.Context(), user, noShell) }, true},
		"no bubblewrap": {func(s *sshServer, _ string) { os.Remove(s.at(bubblewrap)) }, false},
		"only some addresses": {func(s *sshServer, _ string) {
			s.write("/etc/ssh/sshd_config.d/00-x.conf", "AllowUsers admin sp_*@192.0.2.0/24\n")
			s.readSSH()
		}, false},
	} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		if status := s.keysStatus(spec); status.Problem != "" || status.Repairable {
			t.Fatalf("%s: before: %+v", name, status)
		}
		tt.damage(s, spec.User.String())
		if status := s.keysStatus(spec); status.Problem == "" || status.Repairable != tt.repairable {
			t.Errorf("%s: %+v", name, status)
		}
		if !tt.repairable {
			continue
		}
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		if status := s.keysStatus(spec); status.Problem != "" || status.Repairable {
			t.Errorf("%s: after applying the keys: %+v", name, status)
		}
	}
}

func TestListsOfUsersInMatchBlocks(t *testing.T) {
	for content, want := range map[string]string{
		"Match User *\n AllowUsers admin\n":               `"AllowUsers admin sp_*"`,
		"Match all\n DenyUsers sp_* bad\n":                `"DenyUsers bad"`,
		"Match Address 192.0.2.0/24\n AllowUsers admin\n": "192.0.2.0/24",
		// The lists of all blocks that apply add up.
		"Match User *\n AllowUsers admin\nMatch User sp_*\n AllowUsers sp_*\n":               "",
		"Match Address 192.0.2.0/24\n AllowUsers admin\nMatch User sp_*\n AllowUsers sp_*\n": "",
		"Match Address 192.0.2.0/24\n DenyUsers sp_*\nMatch User sp_*\n AllowUsers sp_*\n":   "192.0.2.0/24",
		"Match User admin\n AllowUsers admin\n":                                              "",
		"Match Address 192.0.2.0/24\n AllowUsers sp_*\n":                                     "",
	} {
		s := newSSHServer(t)
		s.write("/etc/ssh/sshd_config.d/60-users.conf", content)
		s.readSSH()
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		problem := s.keysStatus(spec).Problem
		if (problem == "") != (want == "") || !strings.Contains(problem, want) || want != "" && !strings.Contains(problem, "/etc/ssh/sshd_config.d/60-users.conf") {
			t.Errorf("%q: %q, want %q", content, problem, want)
		}
	}
}

// After an interruption the directory has changed because of the panel, but a file
// of the administrator that sshd has not read is still his.
func TestInterruptedChangeDoesNotHideOthers(t *testing.T) {
	s := newSSHServer(t)
	if err := s.mark(sshMarker, markApply); err != nil {
		t.Fatal(err)
	}
	const path = "/etc/ssh/sshd_config.d/60-users.conf"
	s.write(path, "AllowUsers admin\n")
	late := time.Now().Add(time.Minute)
	if err := os.Chtimes(s.at(path), late, late); err != nil {
		t.Fatal(err)
	}
	s.reloads = 0
	wantReported(t, failing(t, s), path)
	if s.reloads > 0 {
		t.Error("the SSH server was reloaded")
	}
}

func TestKeyDirectoryThatSitesCannotEnter(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	dir := s.at("/etc/ssh/authorized_keys.d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := s.applyKeys(spec, siteKey(t, "Ola", keyOfOla))
	wantReported(t, err, "chmod o+x /etc/ssh/authorized_keys.d")
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatal(err)
	}
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if problem := s.keysStatus(spec).Problem; !strings.Contains(problem, "chmod o+x /etc/ssh/authorized_keys.d") {
		t.Errorf("problem %q", problem)
	}
}

// The files are right, but that is all that is right. sshd would take keys that the site
// has written itself, and start sessions without the sandbox.
func TestKeysNeedAnSSHServerThatKnowsTheSites(t *testing.T) {
	ready := func() (*sshServer, api.SiteSpec, api.SSHKey) {
		s := newSSHServer(t)
		spec, key := staticSite(t, "a.test"), siteKey(t, "Ola", keyOfOla)
		s.apply(spec)
		s.mustApplyKeys(spec, key)
		if status := s.keysStatus(spec); status.Problem != "" {
			t.Fatalf("status %+v", status)
		}
		return s, spec, key
	}
	knows := func(s *sshServer) bool {
		return slices.ContainsFunc(s.loaded, func(l sshd.Line) bool { return l.File == sshDropIn })
	}

	// The drop-in was gone for a while, sshd has started without it, and it came back from a
	// backup, with its old time.
	s, spec, key := ready()
	content := s.read(sshDropIn)
	info, err := os.Stat(s.at(sshDropIn))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.at(sshDropIn)); err != nil {
		t.Fatal(err)
	}
	s.readSSH()
	time.Sleep(20 * time.Millisecond)
	s.write(sshDropIn, content)
	if err := errors.Join(os.Chmod(s.at(sshDropIn), info.Mode()), os.Chtimes(s.at(sshDropIn), info.ModTime(), info.ModTime())); err != nil {
		t.Fatal(err)
	}
	s.back = time.Now()
	if knows(s) {
		t.Fatal("the imitation has read it")
	}
	if status := s.keysStatus(spec); !strings.Contains(status.Problem, "may not have read its configuration for sites") || !status.Repairable {
		t.Errorf("status %+v", status)
	}
	s.mustApplyKeys(spec, key)
	if status := s.keysStatus(spec); !knows(s) || status.Problem != "" {
		t.Errorf("knows the sites: %v, status %+v", knows(s), status)
	}

	// It has ended.
	s, spec, key = ready()
	s.write("/proc/net/tcp", "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n")
	if _, err := s.applyKeys(spec, key); err == nil || !strings.Contains(err.Error(), "no SSH server is running") {
		t.Errorf("without sshd: %v", err)
	}
	if status := s.keysStatus(spec); !strings.Contains(status.Problem, "no SSH server is running") || status.Repairable {
		t.Errorf("status %+v", status)
	}
}

// Without a key, "nobody can log in" has to be certain: a site can write keys of its own, which an sshd without its rules takes.
func TestNobodyCanLogInToASiteWithoutAKey(t *testing.T) {
	unread := func(s *sshServer) { // sshd has started without the drop-in, which came back
		content := s.read(sshDropIn)
		s.mustRemove(sshDropIn)
		s.readSSH()
		time.Sleep(20 * time.Millisecond)
		s.write(sshDropIn, content)
		s.back = time.Now()
	}
	for name, tt := range map[string]struct {
		change  func(s *sshServer, spec api.SiteSpec)
		problem string // or it is Closed
		mends   bool
	}{
		"all is well":     {func(*sshServer, api.SiteSpec) {}, "", false},
		"no rules":        {func(s *sshServer, _ api.SiteSpec) { s.mustRemove(sshDropIn); s.readSSH() }, "So it is not certain that nobody can log in", false},
		"rules not read":  {func(s *sshServer, _ api.SiteSpec) { unread(s) }, "may not have read its configuration for sites", false},
		"so it is closed": {func(s *sshServer, spec api.SiteSpec) { unread(s); s.setExpiryOf(spec.User.String(), closedDay) }, "", false},
		"sessions left": {func(s *sshServer, spec api.SiteSpec) {
			if err := s.mark(sshSessionsMarker(spec.User.String()), markApply); err != nil {
				t.Fatal(err)
			}
		}, "SSH sessions of a removed key may still be open", true},
		"sessions left and no rules": {func(s *sshServer, spec api.SiteSpec) {
			s.mustRemove(sshDropIn)
			s.readSSH()
			if err := s.mark(sshSessionsMarker(spec.User.String()), markApply); err != nil {
				t.Fatal(err)
			}
		}, "Apply the keys again to end them. " + sshDropIn, true},
		"somebody is in": {func(s *sshServer, _ api.SiteSpec) {
			s.write("/proc/4242/status", "Name:\tbash\nState:\tS (sleeping)\nUid:\t20000\t20000\t20000\t20000\n")
			s.write("/proc/4242/cgroup", "0::/user.slice/user-20000.slice/session-1.scope\n")
		}, "Somebody is still in over SSH", true},
		"somebody is in without PAM": {func(s *sshServer, spec api.SiteSpec) {
			s.process("4242", "20000", "sshd-session: "+spec.User.String(), sshd.SessionProgram, sshdGroup, 100)
			s.setExpiryOf(spec.User.String(), "1") // which ends nothing
		}, "Somebody is still in over SSH", true},
		"a program of his is left there": {func(s *sshServer, _ api.SiteSpec) {
			s.process("4242", "20000", "sleep", "/usr/bin/sleep", "/system.slice/system-ssh.slice/ssh@1-2.service", 100)
		}, "Somebody is still in over SSH", true},
		"a stranger who only names him": {func(s *sshServer, spec api.SiteSpec) {
			s.connection("4242", spec.User.String(), 100)
			s.write("/proc/4242/status", "Name:\tsshd-session\nState:\tS (sleeping)\nUid:\t0\t20000\t0\t20000\n") // while sshd reads the keys
		}, "", false},
		"only PHP runs": {func(s *sshServer, _ api.SiteSpec) {
			s.write("/proc/4242/status", "Name:\tphp\nState:\tS (sleeping)\nUid:\t20000\t20000\t20000\t20000\n")
			s.write("/proc/4242/cgroup", "0::/simple-panel.slice/x.service\n")
		}, "", false},
		"closed from a day on that has not come": {func(s *sshServer, spec api.SiteSpec) { unread(s); s.setExpiryOf(spec.User.String(), "40000") },
			"may not have read its configuration for sites", false},
	} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		if status := s.keysStatus(spec); status.Closed {
			t.Errorf("%s: closed with a key: %+v", name, status)
		}
		s.mustApplyKeys(spec)
		tt.change(s, spec)
		if status := s.keysStatus(spec); status.Closed != (tt.problem == "") || !strings.Contains(status.Problem, tt.problem) || status.Closed && status.Problem != "" || status.Repairable != tt.mends {
			t.Errorf("%s: %+v", name, status)
		}
		if tt.mends && name != "sessions left and no rules" {
			s.before = func(line string) {
				if ids := killed(line); len(ids) > 0 || strings.HasSuffix(line, " stop user-20000.slice") {
					os.RemoveAll(s.at("/proc/4242"))
				}
			}
			s.mustApplyKeys(spec)
			if status := s.keysStatus(spec); !status.Closed {
				t.Errorf("%s, after applying the keys: %+v", name, status)
			}
		}
	}
	// What cannot be read about a process is not taken for a process that has ended.
	for _, file := range []string{"status", "cgroup"} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.process("4242", "20000", "sshd-session: x", sshd.SessionProgram, sshdGroup, 100)
		s.mustRemove("/proc/4242/" + file)
		s.write("/proc/4242/"+file+"/x", "")
		if status, err := s.sshKeysStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil); err == nil || status.Closed {
			t.Errorf("%s: %+v, %v", file, status, err)
		}
		if err := s.endSSHSessions(t.Context(), spec.User.String(), 20000); err == nil {
			t.Errorf("%s: the sessions count as ended", file)
		}
	}
	s := newSSHServer(t)
	if status, err := s.sshKeysStatus(t.Context(), api.SiteRef{Domain: domain(t, "none.test")}, nil); err != nil || status.Closed {
		t.Errorf("no site: %+v, %v", status, err)
	}
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.mustRemove("/etc/shadow")
	if status, err := s.sshKeysStatus(t.Context(), api.SiteRef{Domain: spec.Domain}, nil); err == nil || status.Closed {
		t.Errorf("what cannot be read is no proof: %+v, %v", status, err)
	}
}

// The owner has deleted the drop-in, and the agent may not write it again, because somebody
// has changed another file that sshd has not read.
func TestSiteWithoutTheSandboxHasNoShell(t *testing.T) {
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	user := spec.User.String()
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	time.Sleep(20 * time.Millisecond)
	s.write("/etc/ssh/sshd_config.d/50-provider.conf", "X11Forwarding no\n")
	s.apply(spec)
	if s.shells[user] != sshShell {
		t.Errorf("shell %q, although only another file is not read yet", s.shells[user])
	}
	if err := os.Remove(s.at(sshDropIn)); err != nil {
		t.Fatal(err)
	}
	s.apply(spec)
	if s.shells[user] != noShell {
		t.Errorf("shell %q without the sandbox", s.shells[user])
	}
}

// A site may only have a shell while the running sshd certainly puts its sessions into the
// sandbox, and one that starts now would do so as well. The table has every state in which
// the files and the running server can be, and what the next look at them does.
func TestShellOnlyWhileTheRunningServerKnowsTheSites(t *testing.T) {
	const other, late = "/etc/ssh/sshd_config.d/50-provider.conf", "/etc/ssh/sshd_config.d/60-late.conf"
	stop := func(s *sshServer) { s.write("/proc/net/tcp", "") }
	comesBack := func(s *sshServer) { // from a backup, with its old time, and sshd has started without it
		content := s.read(sshDropIn)
		info, err := os.Stat(s.at(sshDropIn))
		if err != nil {
			t.Fatal(err)
		}
		s.mustRemove(sshDropIn)
		s.readSSH()
		s.laterThanSSH()
		s.write(sshDropIn, content)
		if err := errors.Join(os.Chmod(s.at(sshDropIn), info.Mode()), os.Chtimes(s.at(sshDropIn), info.ModTime(), info.ModTime())); err != nil {
			t.Fatal(err)
		}
		s.back = time.Now()
	}
	const yes, no = true, false
	for name, tt := range map[string]struct {
		happens func(s *sshServer)
		// Whether the site has a shell after the site or its keys were applied, after a start
		// of the agent, and after its loop, which begins nothing by itself.
		applied, started, looped bool
		says                     string // what the page says after the loop
	}{
		"nothing": {func(*sshServer) {}, yes, yes, yes, ""},

		"the drop-in is gone, sshd still knows it": {func(s *sshServer) { s.mustRemove(sshDropIn) }, no, no, no, sshDropIn},
		"the drop-in is gone, sshd started since":  {func(s *sshServer) { s.mustRemove(sshDropIn); s.readSSH() }, yes, yes, no, sshDropIn},
		"the drop-in says something else":          {func(s *sshServer) { s.write(sshDropIn, "# mine\n"); s.readSSH() }, yes, yes, no, sshDropIn},
		"the script of the sandbox is another":     {func(s *sshServer) { s.write(sshSession, "#!/bin/sh\n") }, yes, yes, no, sshSession},
		"the drop-in came back, not read":          {comesBack, yes, yes, no, "may not have read"},
		"the drop-in came back, read":              {func(s *sshServer) { comesBack(s); s.readSSH() }, yes, yes, yes, ""},
		// A reload would do more than that.
		"the drop-in came back, and another file changed":  {func(s *sshServer) { comesBack(s); s.write(other, "X11Forwarding no\n") }, no, no, no, other},
		"the drop-in came back, and another file is there": {func(s *sshServer) { comesBack(s); s.write(late, "X11Forwarding no\n") }, no, no, no, late},
		"the script too, and another file changed": {func(s *sshServer) {
			comesBack(s)
			s.write(sshSession, "#!/bin/sh\n")
			s.write(other, "X11Forwarding no\n")
		}, no, no, no, other},
		"then somebody reloads it": {func(s *sshServer) {
			comesBack(s)
			s.write(other, "X11Forwarding no\n")
			s.UpdateSSH(t.Context())
			s.readSSH()
		}, yes, yes, yes, ""},

		// sshd is the one that the agent has looked at, so it goes on as before.
		"another file changed, not read": {func(s *sshServer) { s.write(other, "X11Forwarding no\n") }, yes, yes, yes, ""},
		"another file is new, not read":  {func(s *sshServer) { s.write(late, "X11Forwarding no\n") }, yes, yes, yes, ""},
		"another file is gone, not read": {func(s *sshServer) { s.mustRemove(other) }, yes, yes, yes, ""},
		"another port, not read":         {func(s *sshServer) { s.write(late, "Port 2222\n") }, yes, yes, yes, "port 2222"},
		"the files are broken, not read": {func(s *sshServer) { s.fail[sshd.Program] = "Bad configuration option" }, yes, yes, yes, ""},
		// Nobody knows what this one has read.
		"a file that was read was corrected": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/00-x.conf", "Match User sp_*\n ForceCommand none\n")
			s.readSSH()
			s.laterThanSSH()
			s.mustRemove("/etc/ssh/sshd_config.d/00-x.conf")
		}, no, no, no, "may not have read"},
		"another file was read, and one changed since": {func(s *sshServer) {
			s.write(late, "X11Forwarding no\n")
			s.readSSH()
			s.laterThanSSH()
			s.write(late, "X11Forwarding yes\n")
		}, no, no, no, late},

		"another file gives the sites something else": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/00-x.conf", "Match User sp_*\n ForceCommand none\n")
			s.readSSH()
		}, no, no, no, "00-x.conf"},
		"another file gives the sites something else, not read": {func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/00-x.conf", "Match User sp_*\n ForceCommand none\n")
		}, no, no, no, "00-x.conf"},

		// Whoever starts it later has it read the files.
		"sshd is stopped":                              {stop, yes, yes, yes, "no SSH server is running"},
		"sshd is stopped, the drop-in is gone":         {func(s *sshServer) { stop(s); s.mustRemove(sshDropIn) }, no, no, no, sshDropIn},
		"sshd is stopped, the drop-in came back":       {func(s *sshServer) { comesBack(s); stop(s) }, yes, yes, yes, "no SSH server is running"},
		"sshd is stopped and the files are broken":     {func(s *sshServer) { stop(s); s.fail[sshd.Program] = "Bad configuration option" }, no, no, no, "configuration"},
		"somebody has restarted it":                    {func(s *sshServer) { s.readSSH() }, yes, yes, yes, ""},
		"somebody has restarted it, and changed files": {func(s *sshServer) { s.write(other, "X11Forwarding no\n"); s.readSSH() }, yes, yes, yes, ""},
		"it has no file with its PID":                  {func(s *sshServer) { s.mustRemove("/run/sshd.pid") }, no, no, no, "PID"},
		"another one listens at another port": {func(s *sshServer) {
			s.write("/proc/net/tcp", s.read("/proc/net/tcp")+"   1: 00000000:08AE 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4712 1 0 100 0 0 10 0\n")
			if err := os.Symlink("socket:[4712]", s.at("/proc/650/fd/4")); err != nil {
				t.Fatal(err)
			}
		}, no, no, no, "port"},
	} {
		for what, look := range map[string]struct {
			do   func(s *sshServer, spec api.SiteSpec, key api.SSHKey)
			want bool
		}{
			"the site is applied":  {func(s *sshServer, spec api.SiteSpec, _ api.SSHKey) { s.apply(spec) }, tt.applied},
			"the keys are applied": {func(s *sshServer, spec api.SiteSpec, key api.SSHKey) { s.applyKeys(spec, key) }, tt.applied},
			"the agent starts":     {func(s *sshServer, _ api.SiteSpec, _ api.SSHKey) { s.UpdateSSH(t.Context()) }, tt.started},
			"the loop":             {func(s *sshServer, _ api.SiteSpec, _ api.SSHKey) { s.watchSSH(t.Context()) }, tt.looped},
		} {
			s := newSSHServer(t)
			spec, key := staticSite(t, "a.test"), siteKey(t, "Ola", keyOfOla)
			without := staticSite(t, "b.test")
			s.apply(spec)
			if what == "the agent starts" || what == "the loop" {
				s.apply(without)
			}
			s.mustApplyKeys(spec, key)
			s.laterThanSSH()
			tt.happens(s)
			user := spec.User.String()
			before := s.shells[user]
			s.reset()
			reloads := s.reloads
			look.do(s, spec, key)
			where := name + ", then " + what
			if got := s.shells[user]; (got == sshShell) != look.want || got != sshShell && got != noShell {
				t.Errorf("%s: shell %q", where, got)
			}
			if got := s.shells[without.User.String()]; got == sshShell {
				t.Errorf("%s: a site without keys has a shell", where)
			}
			// Nobody gets in with a key of the site itself either, whether the panel has some or not.
			accounts := []string{user}
			if what == "the agent starts" || what == "the loop" {
				accounts = append(accounts, without.User.String())
			}
			for _, account := range accounts {
				if day, err := s.expiryOf(account); err != nil || (day == "") != look.want || day != "" && day != closedDay {
					t.Errorf("%s: the account %s expires on %q, %v", where, account, day, err)
				}
			}
			// The rule behind the table.
			running := s.read("/proc/net/tcp") != ""
			for who, lines := range map[string][]sshd.Line{"runs": s.loaded, "would start": s.configured()} {
				if who == "runs" && !running {
					continue
				}
				if s.accountIsOpen(user) && !strings.Contains(s.settings(lines, user), "forcecommand exec "+sshSession+"\n") {
					t.Errorf("%s: open, although the sshd that %s knows no sandbox", where, who)
				}
			}
			if ended := slices.Contains(s.lines(), systemctl+" stop user-20000.slice"); ended != (before == sshShell && !look.want) {
				t.Errorf("%s: sessions ended: %v", where, ended)
			}
			// It finishes what the start of the agent was kept from, and nothing else.
			if finishes := name == "then somebody reloads it"; what == "the loop" && s.reloads != reloads && !finishes {
				t.Errorf("%s: the loop reloads sshd", where)
			}
			if left := s.files(unfinishedDir); left != "" && left != "-" && !strings.Contains(name, "gone") {
				t.Errorf("%s: markers %q", where, left)
			}
			// The page says why, unless nobody can ask for the status.
			if what != "the loop" || name == "the files are broken, not read" {
				continue
			}
			problem := s.keysStatus(spec).Problem
			if (problem == "") != (tt.says == "") || !strings.Contains(problem, tt.says) || !tt.looped && !strings.Contains(problem, "nobody can log in to this site") {
				t.Errorf("%s: the page says %q", name, problem)
			}
			if drift := strings.Join(s.status(spec).Drift, "\n"); !tt.looped && drift == "" {
				t.Errorf("%s: the site looks right", name)
			}
		}
	}
}

// sshd reads its files some moments before it writes the one with its PID, by whose time everybody knows when that was. So a
// drop-in that is only a little older, or as old, may not have been read. That costs one reload and nobody his shell.
func TestADropInThatCameWhileSSHStarted(t *testing.T) {
	for name, tt := range map[string]struct {
		before  time.Duration // how much older than the file with the PID
		reloads int
	}{
		"in the same tick":        {0, 1},
		"while it was starting":   {200 * time.Millisecond, 1},
		"a while before":          {sshReads, 0},
		"on another day":          {24 * time.Hour, 0},
		"after it, as any change": {-time.Millisecond, 1},
	} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		content := s.read(sshDropIn)
		s.mustRemove(sshDropIn)
		s.readSSH() // without it
		s.write(sshDropIn, content)
		started := time.Now().Add(-time.Minute)
		s.setTime(sshd.DropInDir, started.Add(-tt.before))
		s.setTime(sshDropIn, started.Add(-tt.before))
		s.setTime("/run/sshd.pid", started)
		for _, path := range []string{"/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d/50-provider.conf"} {
			s.setTime(path, started.Add(-time.Hour))
		}
		if tt.before >= sshReads { // then it has read it
			s.loaded = s.configured()
		}
		user, reloads := spec.User.String(), s.reloads
		s.watchSSH(t.Context())
		if shell := s.shells[user]; (shell == sshShell) != (tt.before >= 0) || s.reloads != reloads {
			t.Errorf("%s: shell %q after the loop, %d reloads", name, shell, s.reloads-reloads)
		}
		for range 3 {
			s.apply(spec)
		}
		s.UpdateSSH(t.Context())
		if s.shells[user] != sshShell || s.reloads != reloads+tt.reloads {
			t.Errorf("%s: shell %q, %d reloads", name, s.shells[user], s.reloads-reloads)
		}
		if !strings.Contains(s.settings(s.loaded, user), "forcecommand exec "+sshSession+"\n") {
			t.Errorf("%s: sshd knows no sandbox", name)
		}
	}
}

// A record that is not settled can be about an sshd that was starting while the drop-in came back. Only the times can tell
// whether it knows the rules, once: after that the record is settled.
func TestARecordOfSSHThatIsNotSettled(t *testing.T) {
	const other = "/etc/ssh/sshd_config.d/50-provider.conf"
	type record struct { // without Settled
		File  string
		Inode uint64
		Read  time.Time
		Ports []int
	}
	for name, tt := range map[string]struct {
		before  time.Duration // how much older than the start of sshd the drop-in is
		knows   bool          // whether sshd has read it
		happens func(s *sshServer)
		looped  bool // whether the site has a shell after the loop, if that comes first
		started bool // and after the start of the agent
		reloads int
	}{
		"the server was started on another day": {24 * time.Hour, true, nil, true, true, 0},
		"just long enough before":               {sshReads, true, nil, true, true, 0},
		"in the same moments, and it is right":  {50 * time.Millisecond, true, nil, false, true, 1},
		"in the same moments, and it is wrong":  {50 * time.Millisecond, false, nil, false, true, 1},
		"in the same tick, and it is wrong":     {0, false, nil, false, true, 1},
		"somebody has touched the drop-in":      {-time.Hour, true, nil, false, true, 1},
		"a reload would do more": {50 * time.Millisecond, false, func(s *sshServer) {
			s.write(other, "X11Forwarding no\n")
		}, false, false, 0},
		"it would do more, but all is certain": {time.Hour, true, func(s *sshServer) { s.write(other, "X11Forwarding no\n") }, true, true, 0},
	} {
		for _, first := range []string{"loop", "start"} {
			s := newSSHServer(t)
			spec, without := staticSite(t, "a.test"), staticSite(t, "b.test")
			s.apply(spec)
			s.apply(without)
			s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
			if !tt.knows {
				content := s.read(sshDropIn)
				s.mustRemove(sshDropIn)
				s.readSSH()
				s.write(sshDropIn, content)
			}
			started := time.Now().Add(-2 * time.Hour)
			for _, path := range []string{"/etc/ssh/sshd_config", other} {
				s.setTime(path, started.Add(-48*time.Hour))
			}
			s.setTime(sshDropIn, started.Add(-tt.before))
			s.setTime(sshd.DropInDir, started.Add(-tt.before))
			s.setTime("/run/sshd.pid", started)
			info, err := os.Stat(s.at("/run/sshd.pid"))
			if err != nil {
				t.Fatal(err)
			}
			old, err := json.Marshal(record{"/run/sshd.pid", inodeOf(info), info.ModTime(), []int{22}})
			if err != nil {
				t.Fatal(err)
			}
			s.write(seenSSHPath, string(old)+"\n")
			if tt.happens != nil {
				tt.happens(s)
			}
			user, reloads := spec.User.String(), s.reloads
			check := func(when string, want bool) {
				t.Helper()
				if got := s.shells[user] == sshShell; got != want || s.accountIsOpen(user) != want || s.accountIsOpen(without.User.String()) != want {
					t.Errorf("%s, %s: shell %q, open: %t, the other one: %t", name, when, s.shells[user], s.accountIsOpen(user), s.accountIsOpen(without.User.String()))
				}
				if want && !strings.Contains(s.settings(s.loaded, user), "forcecommand exec "+sshSession+"\n") {
					t.Errorf("%s, %s: a shell without the sandbox", name, when)
				}
			}
			log := captureLog(t)
			if first == "loop" {
				s.watchSSH(t.Context())
				check("after the loop", tt.looped)
				if s.reloads != reloads {
					t.Errorf("%s: the loop reloads sshd", name)
				}
			}
			s.reset()
			s.UpdateSSH(t.Context())
			check("after the start", tt.started)
			if !tt.started { // the page of the keys, the one of the site and the log name the file and the command
				for what, text := range map[string]string{"the keys": s.keysStatus(spec).Problem, "the site": strings.Join(s.status(spec).Drift, "\n"), "the log": log.String()} {
					if !strings.Contains(text, other+" was changed") || !strings.Contains(text, "systemctl reload ssh") || !strings.Contains(text, "nobody can log in to this site") {
						t.Errorf("%s: %s says %q", name, what, text)
					}
				}
			}
			if first == "start" && tt.started && slices.Contains(s.lines(), systemctl+" stop user-20000.slice") {
				t.Errorf("%s: sessions ended", name)
			}
			for range 2 {
				s.UpdateSSH(t.Context())
				s.apply(spec)
				s.watchSSH(t.Context())
			}
			check("later", tt.started)
			if s.reloads != reloads+tt.reloads {
				t.Errorf("%s: %d reloads", name, s.reloads-reloads)
			}
			if !tt.started { // the owner does what the page says
				s.laterThanSSH()
				s.readSSH()
				s.watchSSH(t.Context())
				check("after a reload by the owner", true)
				continue
			}
			// It is settled now, and says the same about sshd.
			var seen seenSSH
			var before record
			data := []byte(s.read(seenSSHPath))
			if err := errors.Join(json.Unmarshal(data, &seen), json.Unmarshal(data, &before)); err != nil || !seen.Settled || before.File != seen.File || before.Inode != seen.Inode || !before.Read.Equal(seen.Read) || !slices.Equal(before.Ports, []int{22}) {
				t.Errorf("%s: the record %s, %v", name, data, err)
			}
		}
	}
}

// The same without any record, if the reload is refused for a reason that says nothing about the rules: somebody has started
// sshd again since the last look, and it is asked and not answered whether it knows them.
func TestAReloadThatIsRefused(t *testing.T) {
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	content := s.read(sshDropIn)
	s.mustRemove(sshDropIn)
	s.readSSH()
	s.write(sshDropIn, content)
	started := time.Now().Add(-time.Hour)
	for _, path := range []string{sshd.DropInDir, sshDropIn} {
		s.setTime(path, started.Add(-50*time.Millisecond))
	}
	for _, path := range []string{"/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d/50-provider.conf"} {
		s.setTime(path, started.Add(-48*time.Hour))
	}
	s.setTime("/run/sshd.pid", started)
	people := s.read("/etc/passwd")
	s.write("/etc/passwd", people+"sp_mine:x:1001:1001::/home/sp_mine:/bin/bash\n")
	user, reloads := spec.User.String(), s.reloads
	for _, when := range []string{"at the start", "with the loop", "at the next start"} {
		log := captureLog(t)
		if when == "with the loop" {
			s.watchSSH(t.Context())
		} else {
			s.UpdateSSH(t.Context())
		}
		if s.shells[user] != noShell || s.accountIsOpen(user) || s.reloads != reloads {
			t.Errorf("%s: shell %q, open: %t, %d reloads", when, s.shells[user], s.accountIsOpen(user), s.reloads-reloads)
		}
		if when == "at the start" && !strings.Contains(log.String(), "sp_mine") {
			t.Errorf("the log does not say why: %s", log)
		}
	}
	if problem := s.keysStatus(spec).Problem; !strings.Contains(problem, "sp_mine") || !strings.Contains(problem, "nobody can log in to this site") {
		t.Errorf("the tab says %q", problem)
	}
	if drift := strings.Join(s.status(spec).Drift, "\n"); !strings.Contains(drift, "sp_mine") || !strings.Contains(drift, "The tab SSH says what to do") {
		t.Errorf("the site says %q", drift)
	}
	s.write("/etc/passwd", strings.ReplaceAll(s.read("/etc/passwd"), "sp_mine:x:1001:1001::/home/sp_mine:/bin/bash\n", ""))
	s.apply(spec)
	if s.shells[user] != sshShell || !s.accountIsOpen(user) || s.reloads != reloads+1 || !strings.Contains(s.settings(s.loaded, user), "forcecommand exec "+sshSession+"\n") {
		t.Errorf("once it is possible: shell %q, open: %t, %d reloads", s.shells[user], s.accountIsOpen(user), s.reloads-reloads)
	}
}

// An update brings another script for sessions, or another drop-in, while something of the owner keeps the agent from reloading
// sshd. Once he has done what the page says, the regular look lets the sites in again. That sshd knows the rules already is no
// reason to keep them out because of the script.
func TestAnUpdateWhileTheOwnerHasSomethingToDo(t *testing.T) {
	const other = "/etc/ssh/sshd_config.d/50-provider.conf"
	const main = "/etc/ssh/sshd_config"
	person := "sp_mine:x:1001:1001::/home/sp_mine:/bin/bash\n"
	for name, obstacle := range map[string]struct {
		appears, goes func(s *sshServer)
		says          string
		before        bool // it keeps the sites out by itself, also without an update
	}{
		"a file that was not read": {func(s *sshServer) { s.write(other, "X11Forwarding no\n") }, func(*sshServer) {}, other + " was changed", false},
		"an error in the configuration": {func(s *sshServer) { s.fail[sshd.Program] = "Bad configuration option" },
			func(s *sshServer) { delete(s.fail, sshd.Program) }, "Bad configuration option", false},
		"another port": {func(s *sshServer) { s.write(other, "Port 2222\n") }, func(s *sshServer) { s.listenSSH(2222) }, "port 2222", false},
		"a person with such a name": {func(s *sshServer) { s.write("/etc/passwd", s.read("/etc/passwd")+person) },
			func(s *sshServer) { s.write("/etc/passwd", strings.ReplaceAll(s.read("/etc/passwd"), person, "")) }, "sp_mine", false},
		"no line for the drop-ins": {func(s *sshServer) { s.write(main, "X11Forwarding no\n") }, func(s *sshServer) { s.write(main, sshd.IncludeLine+"\nUsePAM yes\n") }, "", true},
	} {
		for _, update := range []string{"the script", "the script, and nobody knows what sshd has read", "the drop-in"} {
			s := newSSHServer(t)
			spec, without := staticSite(t, "a.test"), staticSite(t, "b.test")
			s.apply(spec)
			s.apply(without)
			s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
			started := time.Now().Add(-2 * time.Hour)
			for _, path := range []string{main, other, sshDropIn, sshd.DropInDir} {
				s.setTime(path, started.Add(-48*time.Hour))
			}
			if update != "the script" {
				s.setTime(sshDropIn, started.Add(-50*time.Millisecond))
			}
			s.setTime("/run/sshd.pid", started)
			s.mustRemove(seenSSHPath)
			if update == "the script" {
				s.UpdateSSH(t.Context())
			}
			if update == "the drop-in" { // what the version before has written, and its sshd knows
				s.write(sshDropIn, strings.Replace(s.read(sshDropIn), "Match User", "# before\nMatch User", 1))
				s.setTime(sshDropIn, started.Add(-time.Hour))
				s.setTime(sshd.DropInDir, started.Add(-time.Hour))
			}
			s.write(sshSession, "#!/bin/sh\n# before\n")
			obstacle.appears(s)
			user, reloads := spec.User.String(), s.reloads
			where := name + ", " + update
			check := func(when string, want bool) {
				t.Helper()
				if s.shells[user] == sshShell != want || s.accountIsOpen(user) != want || s.accountIsOpen(without.User.String()) != want {
					t.Errorf("%s, %s: shell %q, open: %t, the other one: %t", where, when, s.shells[user], s.accountIsOpen(user), s.accountIsOpen(without.User.String()))
				}
				shut, err := s.shutOutSites()
				if out := len(shut) == 1 && shut[0] == spec.Domain; err != nil || out == want || len(shut) > 1 {
					t.Errorf("%s, %s: the status names %v, %v", where, when, shut, err)
				}
				if want && !strings.Contains(s.settings(s.loaded, user), "forcecommand exec "+sshSession+"\n") {
					t.Errorf("%s, %s: a shell without the sandbox", where, when)
				}
			}
			certain := update == "the script" && !obstacle.before
			s.reset()
			s.UpdateSSH(t.Context())
			check("after the update", certain)
			if s.read(sshSession) != string(sshSessionData) {
				t.Errorf("%s: the script is still the one before", where)
			}
			if ended := slices.Contains(s.lines(), systemctl+" stop user-20000.slice"); ended == certain {
				t.Errorf("%s: sessions ended: %t", where, ended)
			}
			for range 2 {
				s.watchSSH(t.Context())
			}
			check("as long as it is there", certain)
			if s.reloads != reloads {
				t.Errorf("%s: sshd was reloaded over what the owner has changed", where)
			}
			if !certain {
				if problem := s.keysStatus(spec).Problem; !strings.Contains(problem, obstacle.says) || strings.Contains(problem, sshSession) {
					t.Errorf("%s: the tab says %q", where, problem)
				}
			}
			obstacle.goes(s)
			s.laterThanSSH()
			s.readSSH() // systemctl reload ssh
			s.watchSSH(t.Context())
			check("with the first look after it has gone", true)
			if s.read(sshDropIn) != string(sshDropInData) {
				t.Errorf("%s: the drop-in is still the one before", where)
			}
			if problem := s.keysStatus(spec).Problem; problem != "" {
				t.Errorf("%s: the tab still says %q", where, problem)
			}
			after := s.reloads
			s.watchSSH(t.Context())
			if s.reloads != after {
				t.Errorf("%s: the look goes on reloading sshd", where)
			}
		}
	}
}

// A file that somebody has prepared elsewhere and moved there keeps its time. It is as little read as any other.
func TestAFileWithAnOldTimeIsNotActivated(t *testing.T) {
	const other = "/etc/ssh/sshd_config.d/50-provider.conf"
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	content := s.read(sshDropIn)
	s.mustRemove(sshDropIn)
	s.readSSH()
	s.write(sshDropIn, content) // may have come while it was starting
	started := time.Now().Add(-time.Hour)
	for _, path := range []string{sshDropIn, sshd.DropInDir} {
		s.setTime(path, started.Add(-50*time.Millisecond))
	}
	s.setTime("/etc/ssh/sshd_config", started.Add(-48*time.Hour))
	s.setTime("/run/sshd.pid", started)
	s.write(other, "AllowUsers nobody\n")
	s.UpdateSSH(t.Context()) // is refused
	s.write(other, "AllowUsers nobody sp_*\n")
	s.setTime(other, started.Add(-72*time.Hour))
	s.setTime(sshd.DropInDir, started.Add(-50*time.Millisecond))
	s.back, s.moved = time.Now(), filepath.Base(other)
	reloads := s.reloads
	s.watchSSH(t.Context())
	s.UpdateSSH(t.Context())
	if problem := s.keysStatus(spec).Problem; s.reloads != reloads || !strings.Contains(problem, other+" was changed") {
		t.Errorf("%d reloads, and the tab says %q", s.reloads-reloads, problem)
	}
}

// Somebody has started sshd without the rules for sites since the last look, and could have got into a site past the sandbox.
// Whether the agent has something to finish or not: he goes before that is put right.
func TestTheLookShutsOutBeforeItRepairs(t *testing.T) {
	for _, pending := range []bool{false, true} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		s.sshPending = pending
		s.mustRemove(sshDropIn)
		s.readSSH()
		s.reset()
		s.watchSSH(t.Context())
		user := spec.User.String()
		ended := slices.Index(s.lines(), systemctl+" stop user-20000.slice")
		reloaded := slices.IndexFunc(s.lines(), func(line string) bool { return strings.Contains(line, "reload "+sshService) })
		if ended < 0 || pending != (reloaded > ended) || s.shells[user] == sshShell != pending || s.accountIsOpen(user) != pending {
			t.Errorf("something to finish: %t: ended at %d, reloaded at %d, shell %q", pending, ended, reloaded, s.shells[user])
		}
	}
}

// The first attempt of an agent can fail before it has begun. What it says about that is in the log once.
func TestTheLookDoesWhatTheStartCouldNot(t *testing.T) {
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	s.write(sshSession, "#!/bin/sh\n# before\n")
	s.sshPending = New(nil).sshPending // a new agent
	accounts := s.read(accountsPath)
	s.write(accountsPath, "{")
	s.UpdateSSH(t.Context())
	s.write(accountsPath, accounts)
	s.watchSSH(t.Context())
	if s.shells[spec.User.String()] != sshShell || s.read(sshSession) != string(sshSessionData) {
		t.Errorf("shell %q, and the script %q", s.shells[spec.User.String()], s.read(sshSession))
	}

	// No sshd runs by itself, for good.
	s.write("/proc/net/tcp", "")
	s.sshPending = true
	log := captureLog(t)
	for range 4 {
		s.watchSSH(t.Context())
	}
	if times := strings.Count(log.String(), "not prepared for sites"); times != 1 || s.shells[spec.User.String()] != sshShell {
		t.Errorf("said %d times: %s", times, log)
	}
}

// A failure of sshd with the drop-in is not tried again by the look: each attempt reloads it.
func TestTheLookTriesNoFailureAgain(t *testing.T) {
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	s.write(sshDropIn, "# before\n")
	s.readSSH()
	s.deaf = true
	s.UpdateSSH(t.Context())
	reloads := s.reloads
	for range 3 {
		s.watchSSH(t.Context())
	}
	if s.reloads != reloads || s.shells[spec.User.String()] != noShell {
		t.Errorf("%d more reloads, shell %q", s.reloads-reloads, s.shells[spec.User.String()])
	}
}

// Sessions that an sshd has started without the sandbox end, also if it knows the sites by
// now. The programs of the others are in namespaces of their own.
func TestSessionsWithoutTheSandboxEnd(t *testing.T) {
	const stop = systemctl + " stop user-20000.slice"
	for name, tt := range map[string]struct {
		program, title, namespace, group string
		start                            int64 // in hundredths of a second, of 10000
		ends                             bool
	}{
		"a shell in the sandbox":      {"/usr/bin/bash", "-bash", "mnt:[9]", "/user.slice/user-20000.slice/session-1.scope", 100, false},
		"a shell without it":          {"/usr/bin/dash", "sh", "mnt:[1]", "/user.slice/user-20000.slice/session-1.scope", 100, true},
		"files without it":            {sshd.SessionProgram, "sshd-session: sp_a_test@internal-sftp", "mnt:[1]", "/user.slice/user-20000.slice/session-1.scope", 100, true},
		"sshd itself":                 {sshd.SessionProgram, "sshd-session: sp_a_test@pts/0", "mnt:[1]", "/user.slice/user-20000.slice/session-1.scope", 100, false},
		"the sandbox itself":          {"/usr/bin/bwrap", "/usr/bin/bwrap", "mnt:[1]", "/user.slice/user-20000.slice/session-1.scope", 100, false},
		"one that is just being made": {"/usr/bin/dash", "sh", "mnt:[1]", "/user.slice/user-20000.slice/session-1.scope", 9990, false},
		"a shell without PAM":         {"/usr/bin/dash", "sh", "mnt:[1]", "/system.slice/ssh.service", 100, true},
		"without PAM in the sandbox":  {"/usr/bin/bash", "-bash", "mnt:[9]", "/system.slice/ssh.service", 100, false},
		"a cron job":                  {"/usr/bin/bash", "bash", "mnt:[1]", "/sp.slice/x.service", 100, false},
	} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		s.write("/proc/uptime", "100.00 100.00\n")
		s.write("/proc/700/status", "Name:\tx\nState:\tS\nUid:\t20000\t20000\t20000\t20000\n")
		s.write("/proc/700/cmdline", tt.title+"\x00")
		s.write("/proc/700/cgroup", "0::"+tt.group+"\n")
		s.write("/proc/700/stat", fmt.Sprintf("700 (x) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", tt.start))
		for link, target := range map[string]string{"/proc/1/ns/mnt": "mnt:[1]", "/proc/700/ns/mnt": tt.namespace, "/proc/700/exe": tt.program} {
			if err := errors.Join(os.MkdirAll(filepath.Dir(s.at(link)), 0o755), os.Symlink(target, s.at(link))); err != nil {
				t.Fatal(err)
			}
		}
		s.before = func(line string) {
			for _, pid := range killed(line) {
				os.RemoveAll(s.at("/proc/" + pid))
			}
		}
		s.reset()
		s.watchSSH(t.Context())
		if ended := slices.Contains(s.lines(), stop); ended != tt.ends {
			t.Errorf("%s: ended %v", name, ended)
		}
		if s.shells[spec.User.String()] != sshShell {
			t.Errorf("%s: shell %q", name, s.shells[spec.User.String()])
		}
	}
}

// Keys from before a new installation, and lines that root has added, are not the panel's to
// delete without a word.
func TestKeysThatThePanelDoesNotKnowStay(t *testing.T) {
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	ola, jan := siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan)
	s.mustApplyKeys(spec, ola)
	path := sshKeysPath(spec.User.String())
	const strange = "ssh-unheard-of AAAA x"
	limited := `from="192.0.2.7" ` + keyOfJan + " robot"
	s.write(path, s.read(path)+limited+"\n"+strange+"\n")
	os.Chmod(s.at(path), sshKeysMode)
	apply := func(req api.SSHKeysApply) string {
		t.Helper()
		var log []string
		req.Site, req.User = spec.Domain, spec.User
		if _, err := s.applySSHKeys(t.Context(), req, func(m string) { log = append(log, m) }); err != nil {
			t.Fatal(err)
		}
		return strings.Join(log, "\n")
	}
	names := func() string {
		var names []string
		for _, key := range s.keysStatus(spec).Keys {
			names = append(names, key.Name)
		}
		return strings.Join(names, ", ")
	}
	if got := names(); got != "Ola, robot (written by hand), a line that the panel cannot read" {
		t.Errorf("names %q", got)
	}
	// A panel that knows nothing adds a key.
	private := ed25519.NewKeyFromSeed(slices.Repeat([]byte{3}, ed25519.SeedSize))
	public, err := ssh.NewPublicKey(private.Public())
	if err != nil {
		t.Fatal(err)
	}
	third := siteKey(t, "Third", strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))))
	log := apply(api.SSHKeysApply{Keys: []api.SSHKey{third}, Remove: []string{}})
	for _, want := range []string{keyOfOla + " Ola\n", limited + "\n", strange + "\n", third.Key.Bare().String()} {
		if !strings.Contains(s.read(path), want) {
			t.Errorf("the file lacks %q:\n%s", want, s.read(path))
		}
	}
	if !strings.Contains(log, "Keeping 3 more that") || strings.Contains(log, "Ending the SSH sessions") {
		t.Errorf("log:\n%s", log)
	}
	// One of them goes when somebody says so, and sessions end.
	keys := s.keysStatus(spec).Keys
	log = apply(api.SSHKeysApply{Keys: []api.SSHKey{third}, Remove: []string{ola.Key.Fingerprint(), keys[len(keys)-1].ID}})
	if got := s.read(path); strings.Contains(got, "Ola") || strings.Contains(got, strange) || !strings.Contains(got, limited) || !strings.Contains(log, "Ending the SSH sessions") {
		t.Errorf("%s\nlog:\n%s", got, log)
	}
	// The same key without the limits of root: the panel knows it now.
	apply(api.SSHKeysApply{Keys: []api.SSHKey{jan}, Remove: []string{third.Key.Fingerprint()}})
	if got := s.read(path); strings.Contains(got, "from=") || !strings.Contains(got, keyOfJan+" Jan\n") {
		t.Errorf("%s", got)
	}
	apply(api.SSHKeysApply{Remove: []string{jan.Key.Fingerprint()}})
	if ok, _ := s.exists(path); ok {
		t.Error("the file is still there")
	}
}
