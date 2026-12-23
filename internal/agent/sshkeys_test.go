package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	deaf    bool // it goes on with what it has read before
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
	s.greeting = func(_ context.Context, address string) (string, error) {
		if address != fmt.Sprintf("127.0.0.1:%d", s.port) {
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
	if !s.deaf {
		s.loaded = s.configured()
	}
	s.write("/run/sshd.pid", "650\n")
	// Later than all files, whatever the resolution of the file system is.
	soon := time.Now().Add(10 * time.Millisecond)
	if err := os.Chtimes(s.at("/run/sshd.pid"), soon, soon); err != nil {
		s.t.Fatal(err)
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
			if matched {
				f := strings.Fields(line.Match)
				if user == "" || !(strings.EqualFold(f[1], "all") || strings.EqualFold(f[1], "user") && sshd.Match(f[2], user)) {
					continue
				}
			}
			switch {
			case set[keyword]:
			case slices.Contains(lists, keyword):
				for _, arg := range line.Args {
					fmt.Fprintf(&out, "%s %s\n", keyword, arg)
				}
				set[keyword] = matched // other lists of the same kind add to it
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

func (s *sshServer) handleSSH(c sysruntest.Call) (sysrun.Result, error) {
	switch {
	case c.Path == sshd.Program && slices.Equal(c.Args, []string{"-T"}):
		return sysrun.Result{Stdout: s.settings(s.configured(), "")}, nil
	case c.Path == sshd.Program && len(c.Args) == 3:
		user, _, _ := strings.Cut(strings.TrimPrefix(c.Args[2], "user="), ",")
		return sysrun.Result{Stdout: s.settings(s.configured(), user)}, nil
	case c.Path == "/usr/bin/ssh":
		user := c.Args[slices.Index(c.Args, "-l")+1]
		conf := s.settings(s.loaded, user)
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

// applyKeys applies keys and returns the progress.
func (s *sshServer) applyKeys(spec api.SiteSpec, keys ...api.SSHKey) (string, error) {
	var progress []string
	_, err := s.applySSHKeys(s.t.Context(), api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: keys}, func(m string) { progress = append(progress, m) })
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
		if want := []string{siteKey(t, "", keyOfOla).Key.Fingerprint(), siteKey(t, "", keyOfJan).Key.Fingerprint()}; !slices.Equal(status.Fingerprints, want) || status.Problem != "" {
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
	if status := s.keysStatus(spec); len(status.Fingerprints) != 0 || status.Problem != "" {
		t.Errorf("status %+v", status)
	}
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
		}, []string{"/etc/ssh/sshd_config.d/60-users.conf", "systemctl reload ssh"}},
		"a removed file": {func(s *sshServer) {
			if err := os.Remove(s.at("/etc/ssh/sshd_config.d/50-provider.conf")); err != nil {
				t.Fatal(err)
			}
			late := time.Now().Add(time.Minute)
			if err := os.Chtimes(s.at("/etc/ssh/sshd_config.d"), late, late); err != nil {
				t.Fatal(err)
			}
		}, []string{"/etc/ssh/sshd_config.d", "systemctl reload ssh"}},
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
		"the running server goes on as before": {func(s *sshServer) { s.deaf = true }, []string{"offers"}},
		"the server is gone": {func(s *sshServer) {
			s.greeting = func(context.Context, string) (string, error) { return "", errors.New("connection refused") }
		}, []string{"connection refused"}},
		"the reload fails": {func(s *sshServer) {
			s.fail[systemctl+" reload ssh.service"] = "Job for ssh.service failed"
		}, []string{"Job for ssh.service failed"}},
	} {
		s := newSSHServer(t)
		tt.prepare(s)
		err := failing(t, s)
		t.Log(name, err)
		wantReported(t, err, tt.want...)
		if !s.deaf && slices.ContainsFunc(s.loaded, func(l sshd.Line) bool { return l.File == siteDropIn }) {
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
	if status, err := s.sshKeysStatus(t.Context(), api.SiteRef{Domain: domain(t, "none.test")}, nil); err != nil || len(status.Fingerprints) > 0 {
		t.Errorf("status of no site: %+v, %v", status, err)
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
