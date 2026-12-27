package agent

import (
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func TestStatusGolden(t *testing.T) {
	spec := phpSite(t, "general.test")
	user := spec.User.String()
	files := statusFiles(spec)
	for i, want := range []string{unitDir + "/sp-status-" + user + "@.service", unitDir + "/sp-status-" + user + ".socket"} {
		if f := files[i]; f.path != want || f.uid != 0 || f.gid != 0 || f.mode.Perm()&0o022 != 0 {
			t.Errorf("%s %o %d:%d, want %s that only root can write", f.path, f.mode, f.uid, f.gid, want)
		}
	}
	golden(t, "status.service", files[0].data)
	golden(t, "status.socket", files[1].data)
}

// What answers a site runs with the rights of the panel, takes nothing from the site, and knows by its unit alone
// which site it is about.
func TestTheServiceForTheStatusTrustsTheSiteWithNothing(t *testing.T) {
	spec := phpSite(t, "general.test")
	service, socket := string(statusFiles(spec)[0].data), string(statusFiles(spec)[1].data)
	for _, line := range []string{"User=simple-panel", "Group=simple-panel", "StandardInput=null", "UnsetEnvironment=REMOTE_ADDR REMOTE_PORT", "NoNewPrivileges=yes", "CapabilityBoundingSet=", "ProtectControlGroups=strict", "ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes",
		"Slice=sp-site-" + spec.User.String() + ".slice", "ExecStart=/usr/bin/simple-panel panel-status own general.test", "TimeoutStartSec=25s"} {
		if !strings.Contains(service, "\n"+line+"\n") {
			t.Errorf("the service has no %q", line)
		}
	}
	if n := strings.Count(service, "\nExec"); n != 1 {
		t.Errorf("the service starts %d programs", n)
	}
	for _, line := range []string{"SocketUser=" + spec.User.String(), "SocketMode=0600", "MaxConnections=1", "Backlog=4", "PollLimitBurst=4"} {
		if !strings.Contains(socket, "\n"+line+"\n") {
			t.Errorf("the socket has no %q", line)
		}
	}
	if want := "\nListenStream=" + api.StatusSocket(spec.User.String()) + "\n"; !strings.Contains(socket, want) {
		t.Errorf("the client connects elsewhere than %q", want)
	}
}

// statusParts returns which files of the status of a site there are, and whether systemd listens.
func (s *server) statusParts(spec api.SiteSpec) (n int, listens bool) {
	s.t.Helper()
	user := spec.User.String()
	for _, path := range []string{statusSocketPath(user), statusServicePath(user)} {
		there, err := s.exists(path)
		if err != nil {
			s.t.Fatal(err)
		}
		if there {
			n++
		}
		if known, err := s.hashesOf(path); err != nil || len(known) > 0 != there {
			s.t.Errorf("%s: records %q, %v", path, known, err)
		}
	}
	unit := statusUnit(user) + ".socket"
	if s.running[unit] != s.enabled[unit] {
		s.t.Errorf("%s runs: %v, starts with the server: %v", unit, s.running[unit], s.enabled[unit])
	}
	return n, s.running[unit]
}

func TestEverySiteCanAskHowItIs(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	check := func(when string, want int) {
		t.Helper()
		if n, listens := s.statusParts(spec); n != want || listens != (want > 0) {
			t.Errorf("%s: %d files, listens: %v", when, n, listens)
		}
	}
	s.apply(spec)
	check("created", 2)
	s.reset()
	s.apply(spec)
	if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "sp-status-") {
		t.Errorf("applied again: %s", lines)
	}
	spec.Enabled = false
	s.apply(spec)
	check("disabled", 2)
	for _, other := range []api.SiteSpec{staticSite(t, "a.test"), proxySite(t, "a.test", "http://127.0.0.1:3000")} {
		s.apply(other)
		check(string(other.Kind), 2)
	}
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	check("deleted", 0)
	if kind, err := s.unfinished(statusMarker(spec.User.String())); kind != "" || err != nil {
		t.Errorf("a deleted site leaves the marker %q, %v", kind, err)
	}
}

func TestDriftOfTheStatusOfASite(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	user := spec.User.String()
	unit := statusUnit(user) + ".socket"
	for name, breakIt := range map[string]func(){
		"stopped":                   func() { delete(s.running, unit) },
		"not started by the server": func() { delete(s.enabled, unit) },
		"without its unit":          func() { os.Remove(s.at(statusSocketPath(user))) },
		"another service":           func() { s.write(statusServicePath(user), "[Service]\nExecStart=/bin/true\n") },
	} {
		breakIt()
		if state := s.status(spec); len(state.Drift) != 1 || !strings.Contains(state.Drift[0], "sp-status-") || len(state.OfServer) > 0 {
			t.Errorf("%s: %+v", name, state)
		}
		s.apply(spec)
		if drift := s.status(spec).Drift; len(drift) > 0 {
			t.Errorf("%s, applied again: drift %q", name, drift)
		}
	}
	// What nobody has asked for leaves the work of somebody alone, and the pages name it.
	s.write(statusServicePath(user), "[Service]\nExecStart=/bin/true\n")
	if !s.RenewFiles(t.Context()) || !strings.Contains(s.read(statusServicePath(user)), "/bin/true") {
		t.Error("the renewal has replaced the work of somebody")
	}
	if state := s.status(spec); !slices.Equal(state.ByHand, []string{statusServicePath(user)}) {
		t.Errorf("changed by hand: %q", state.ByHand)
	}
}

func TestAnUpgradeAddsTheStatusSocket(t *testing.T) {
	shop, off, static := phpSite(t, "shop.test"), phpSite(t, "off.test"), staticSite(t, "static.test")
	off.Enabled = false
	for _, failing := range []string{"", "daemon-reload", "restart sp-status-", "enable sp-status-"} {
		s := installed(t, shop, off, static)
		want := s.snapshot()
		for _, spec := range []api.SiteSpec{shop, off, static} { // as an earlier version leaves them
			user := spec.User.String()
			for _, path := range []string{statusSocketPath(user), statusServicePath(user)} {
				if err := s.remove(path); err != nil {
					t.Fatal(err)
				}
			}
			delete(s.running, statusUnit(user)+".socket")
			delete(s.enabled, statusUnit(user)+".socket")
		}
		s.reset()
		if failing != "" {
			s.fail[failing] = "no"
			if s.RenewFiles(t.Context()) {
				t.Errorf("%s fails, and all is well", failing)
			}
			delete(s.fail, failing)
		}
		if !s.RenewFiles(t.Context()) {
			t.Fatalf("after %q: %+v", failing, s.renewal)
		}
		for path, data := range s.snapshot() {
			if data != want[path] {
				t.Errorf("after %q: %s:\n%s", failing, path, data)
			}
			delete(want, path)
		}
		if len(want) > 0 {
			t.Errorf("after %q: missing: %q", failing, want)
		}
		for _, spec := range []api.SiteSpec{shop, off, static} {
			if n, listens := s.statusParts(spec); n != 2 || !listens {
				t.Errorf("after %q: %s: %d files, listens: %v", failing, spec.Domain, n, listens)
			}
		}
		if lines := strings.Join(s.acts(), "\n"); strings.Contains(lines, "sp-fpm-") || strings.Contains(lines, nginxService) {
			t.Errorf("after %q: something is restarted for that:\n%s", failing, lines)
		}
	}
}

// If systemd does not take the socket when somebody applies the site, the next look at the files does it: they are right
// already, so only the marker says that something is missing.
func TestASocketThatDidNotStartComesLater(t *testing.T) {
	for _, failing := range []string{"restart sp-status-", "enable sp-status-"} {
		shop := phpSite(t, "shop.test")
		s := installed(t, shop)
		user := shop.User.String()
		s.writeAsPanel(statusSocketPath(user), "[Socket]\n")
		delete(s.enabled, statusUnit(user)+".socket")
		s.fail[failing] = "no"
		if _, err := s.applyCertified(t.Context(), shop, func(string) {}); err == nil || !strings.Contains(err.Error(), "asks how it is") {
			t.Errorf("%s fails: %v", failing, err)
		}
		delete(s.fail, failing)
		delete(s.running, statusUnit(user)+".socket")
		if !s.RenewFiles(t.Context()) {
			t.Fatalf("%s: %+v", failing, s.renewal)
		}
		if n, listens := s.statusParts(shop); n != 2 || !listens {
			t.Errorf("%s: %d files, listens: %v", failing, n, listens)
		}
	}
}

// The user of a site reads what differs about the site, and not what is about the server.
func TestWhatIsAboutTheServerIsNamed(t *testing.T) {
	for name, tt := range map[string]struct {
		happens func(s *sshServer)
		want    []string // a part of each text, in this order
		ofSite  int      // how many others there are
	}{
		"nothing":                 {func(*sshServer) {}, nil, 0},
		"a setting of the kernel": {func(s *sshServer) { s.write("/proc/sys/fs/protected_symlinks", "0\n") }, []string{"fs.protected_symlinks is 0"}, 0},
		"the guard of the ports":  {func(s *sshServer) { s.unguarded = errors.New("no bpf") }, []string{"sites can open ports of this server"}, 0},
		"a link for all their logs": {func(s *sshServer) {
			moved := s.at("/var/moved")
			if err := errors.Join(os.Rename(s.at(siteLogDir), moved), os.Symlink(moved, s.at(siteLogDir))); err != nil {
				t.Fatal(err)
			}
		}, []string{siteLogDir + " is a link"}, 0},
		"a file of the SSH server": {func(s *sshServer) { s.write(sshSession, "#!/bin/sh\n") }, []string{sshSession + " was changed", "although a key of the site itself could let somebody in"}, 0},
		"and the site was shut out for it": {func(s *sshServer) {
			s.write(sshSession, "#!/bin/sh\n")
			s.watchSSH(t.Context())
		}, []string{sshSession + " was changed", "nobody can log in to this site over SSH"}, 0},
		"the socket of its PHP": {func(s *sshServer) {
			if err := os.Remove(s.at(fpmSocket(ident.DeriveSiteUser(domain(t, "a.test")).String()))); err != nil {
				t.Fatal(err)
			}
		}, nil, 1},
	} {
		s := newSSHServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		delete(s.enabled, statusUnit(spec.User.String())+".socket") // this one is about the site
		tt.happens(s)
		state := s.status(spec)
		if len(state.OfServer) != len(tt.want) || len(state.Drift) != len(tt.want)+1+tt.ofSite {
			t.Errorf("%s: of the server: %q, all: %q", name, state.OfServer, state.Drift)
			continue
		}
		for i, text := range state.OfServer {
			if !strings.Contains(text, tt.want[i]) || !slices.Contains(state.Drift, text) {
				t.Errorf("%s: %q, want %q", name, text, tt.want[i])
			}
		}
	}
}

func TestSiteUsage(t *testing.T) {
	s := newServer(t)
	a, b, c := domain(t, "a.test"), domain(t, "b.test"), domain(t, "c.test")
	for d, shown := range map[ident.Domain]string{a: "MemoryCurrent=1000\nMemoryMax=5000\nTasksCurrent=3\nTasksMax=1024\n", b: "MemoryCurrent=[not set]\nMemoryMax=infinity\nTasksCurrent=[not set]\nTasksMax=1024\n"} {
		unit := sliceName(ident.DeriveSiteUser(d).String())
		s.shown[unit] = shown
		s.running[unit] = d == a
	}
	unit := sliceName(ident.DeriveSiteUser(c).String())
	s.running[unit], s.shown[unit] = true, "MemoryCurrent=[not set]\n"
	got, err := s.siteUsage(t.Context(), api.SiteUsageQuery{Sites: []ident.Domain{b, a, c}}, nil)
	want := []api.SiteUsage{{Domain: b, MemoryMost: -1, TasksMost: 1024}, {Domain: a, MemoryBytes: 1000, MemoryMost: 5000, Tasks: 3, TasksMost: 1024}, {Domain: c, MemoryBytes: -1, MemoryMost: -1, Tasks: -1, TasksMost: -1}}
	if err != nil || !slices.Equal(got.Sites, want) {
		t.Errorf("%+v, %v", got, err)
	}
	if n := len(s.Calls()); n != 1 {
		t.Errorf("%d programs for three sites", n)
	}
	// What answers the user of the site is no part of it, also if there are two for a moment.
	s.Fake.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		id := statusUnit(ident.DeriveSiteUser(a).String()) + "@"
		if !slices.Contains(c.Args, id+"*.service") {
			t.Errorf("nobody asks what answers: %q", c.Args)
		}
		return sysrun.Result{Stdout: "Id=" + sliceName(ident.DeriveSiteUser(a).String()) + "\nActiveState=active\nMemoryCurrent=1000\nMemoryMax=5000\nTasksCurrent=30\nTasksMax=1024\n\n" +
			"Id=" + id + "4-1-1001.service\nActiveState=activating\nMemoryCurrent=300\nTasksCurrent=9\n\nId=" + id + "5-2-1001.service\nActiveState=activating\nMemoryCurrent=[not set]\nTasksCurrent=1\n"}, nil
	}
	got, err = s.siteUsage(t.Context(), api.SiteUsageQuery{Sites: []ident.Domain{a}}, nil)
	if want := (api.SiteUsage{Domain: a, MemoryBytes: 700, MemoryMost: 5000, Tasks: 20, TasksMost: 1024}); err != nil || len(got.Sites) != 1 || got.Sites[0] != want {
		t.Errorf("while somebody asks: %+v, %v", got, err)
	}
	if got, err := s.siteUsage(t.Context(), api.SiteUsageQuery{}, nil); err != nil || got.Sites == nil || len(got.Sites) > 0 {
		t.Errorf("without a site: %+v, %v", got, err)
	}
	if _, err := s.siteUsage(t.Context(), api.SiteUsageQuery{Sites: make([]ident.Domain, maxUsageSites+1)}, nil); err == nil {
		t.Error("it takes any number of sites")
	}
}

func TestServerVersions(t *testing.T) {
	s := newServer(t)
	s.write("/etc/debian_version", "13.2\n")
	s.write("/proc/sys/kernel/osrelease", "6.12.57+deb13-arm64\n")
	s.dpkg = "installed nginx 1.28.0-1~trixie\ninstalled mariadb-server 1:11.8.3-0+deb13u1\ninstalled php8.4-fpm 8.4.15-1\nconfig-files redis-server 6:8.0-1\n"
	got, err := s.serverVersions(t.Context(), struct{}{}, nil)
	want := map[string]string{"debian": "13.2", "kernel": "6.12.57+deb13-arm64", "nginx": "1.28.0", "mariadb": "11.8.3", "php8.4": "8.4.15"}
	if err != nil || !maps.Equal(got.Versions, want) {
		t.Errorf("%q, %v", got.Versions, err)
	}
	// What cannot be read is missing, and an error of dpkg is one.
	if err := os.Remove(s.at("/etc/debian_version")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.serverVersions(t.Context(), struct{}{}, nil); err != nil || got.Versions["debian"] != "" || got.Versions["nginx"] == "" {
		t.Errorf("%q, %v", got.Versions, err)
	}
	s.Fake.Handle = func(sysruntest.Call) (sysrun.Result, error) {
		return sysrun.Result{}, &sysrun.ExitError{Code: 2}
	}
	if _, err := s.serverVersions(t.Context(), struct{}{}, nil); err == nil {
		t.Error("dpkg has failed, and nobody says so")
	}
}
