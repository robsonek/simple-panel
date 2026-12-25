package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

func TestReloadGolden(t *testing.T) {
	spec := phpSite(t, "general.test")
	socket, service, command := reloadFiles(spec)
	golden(t, "reload.socket", socket.data)
	golden(t, "reload.service", service.data)
	user := spec.User.String()
	for f, want := range map[*file]string{
		&socket:  unitDir + "/sp-reload-" + user + ".socket",
		&service: unitDir + "/sp-reload-" + user + "@.service",
		&command: "/etc/simple-panel/bin/" + user + "/site-reload",
	} {
		if f.path != want || f.uid != 0 || f.gid != 0 || f.mode.Perm()&0o022 != 0 {
			t.Errorf("%s %o %d:%d, want %s that only root can write", f.path, f.mode, f.uid, f.gid, want)
		}
	}
	if want := "/run/sp-reload-" + user + ".sock"; reloadSocket(user) != want || !strings.Contains(string(socket.data), "\nListenStream="+want+"\n") {
		t.Errorf("the client connects to %s", reloadSocket(user))
	}
}

// reloadParts returns what there is of the socket for site-reload, and whether systemd listens.
func (s *server) reloadParts(spec api.SiteSpec) (parts []string, listens bool) {
	s.t.Helper()
	user := spec.User.String()
	for _, path := range []string{reloadSocketPath(user), reloadServicePath(user), reloadCommandPath(user)} {
		if ok, err := s.exists(path); err != nil {
			s.t.Fatal(err)
		} else if ok {
			parts = append(parts, strings.TrimPrefix(filepath.Base(path), reloadUnit(user)))
		}
		if known, err := s.hashesOf(path); err != nil || len(known) > 0 != slices.Contains(parts, strings.TrimPrefix(filepath.Base(path), reloadUnit(user))) {
			s.t.Errorf("%s: records %q, %v", path, known, err)
		}
	}
	unit := reloadUnit(user) + ".socket"
	if s.running[unit] != s.enabled[unit] {
		s.t.Errorf("%s runs: %v, starts with the server: %v", unit, s.running[unit], s.enabled[unit])
	}
	return parts, s.running[unit]
}

func TestSiteReloadUnitsFollowTheSite(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	all := []string{".socket", "@.service", "site-reload"}
	check := func(when string, want []string, wantListens bool) {
		t.Helper()
		if parts, listens := s.reloadParts(spec); !slices.Equal(parts, want) || listens != wantListens {
			t.Errorf("%s: %q, listens: %v", when, parts, listens)
		}
	}
	s.apply(spec)
	check("created", all, true)
	if info, err := os.Lstat(s.at(reloadCommandPath(spec.User.String()))); err != nil || info.Mode() != 0o755 {
		t.Errorf("the command: %v, %v", info, err)
	}

	spec.Enabled = false
	s.apply(spec)
	// The command says why it does nothing.
	check("disabled", all[2:], false)
	spec.Enabled = true
	s.apply(spec)
	check("enabled again", all, true)

	php := spec
	static := staticSite(t, "a.test")
	s.apply(static)
	check("static", nil, false)
	s.apply(php)
	check("PHP again", all, true)

	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	check("deleted", nil, false)

	spec.Enabled = false
	s.apply(spec)
	check("created and disabled", all[2:], false)
}

func TestDriftOfSiteReload(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	user := spec.User.String()
	unit := reloadUnit(user) + ".socket"
	for name, breakIt := range map[string]func(){
		"stopped":                   func() { delete(s.running, unit) },
		"not started by the server": func() { delete(s.enabled, unit) },
		"without its unit":          func() { os.Remove(s.at(reloadSocketPath(user))) },
		"without the command":       func() { os.Remove(s.at(reloadCommandPath(user))) },
	} {
		breakIt()
		if drift := s.status(spec).Drift; len(drift) != 1 || !strings.Contains(drift[0], "reload") {
			t.Errorf("%s: drift %q", name, drift)
		}
		s.reset()
		s.apply(spec)
		if drift := s.status(spec).Drift; len(drift) > 0 {
			t.Errorf("%s, applied again: drift %q", name, drift)
		}
		if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "restart sp-fpm-") || strings.Contains(lines, "reload sp-fpm-") {
			t.Errorf("%s: PHP has to go on:\n%s", name, lines)
		}
	}
}

// beforeSiteReload makes a site one that version 0.1.2 has written.
func (s *server) beforeSiteReload(spec api.SiteSpec) {
	s.t.Helper()
	user := spec.User.String()
	pool, _, _ := fpmFiles(spec, 0)
	var old []string
	for line := range strings.Lines(string(pool.data)) {
		if !strings.Contains(line, "process_control_timeout") {
			old = append(old, line)
		}
	}
	if len(old) == strings.Count(string(pool.data), "\n") {
		s.t.Fatal("the pool has no process_control_timeout")
	}
	s.writeAsPanel(poolPath(user), strings.Join(old, ""))
	for _, path := range []string{reloadSocketPath(user), reloadServicePath(user), reloadCommandPath(user)} {
		if err := s.remove(path); err != nil {
			s.t.Fatal(err)
		}
	}
	unit := reloadUnit(user) + ".socket"
	delete(s.running, unit)
	delete(s.enabled, unit)
}

func TestAnUpgradeAddsTheReloadSocket(t *testing.T) {
	shop, off, static := phpSite(t, "shop.test"), phpSite(t, "off.test"), staticSite(t, "static.test")
	off.Enabled = false
	s := installed(t, shop, off, static)
	want := s.snapshot()
	s.beforeSiteReload(shop)
	if err := s.remove(reloadCommandPath(off.User.String())); err != nil {
		t.Fatal(err)
	}
	s.reset()
	if !s.RenewFiles(t.Context()) {
		t.Fatalf("not done: %+v", s.renewal)
	}
	for path, data := range s.snapshot() {
		if data != want[path] {
			t.Errorf("%s:\n%s", path, data)
		}
		delete(want, path)
	}
	if len(want) > 0 {
		t.Errorf("missing: %q", want)
	}
	if _, listens := s.reloadParts(shop); !listens {
		t.Error("systemd does not listen")
	}
	lines := strings.Join(s.acts(), "\n")
	if n := strings.Count(lines, " reload sp-fpm-"); n != 1 || strings.Contains(lines, "restart sp-fpm-") || strings.Contains(lines, "stop sp-fpm-") || strings.Contains(lines, nginxService) {
		t.Errorf("PHP is to be reloaded once, and nothing restarted:\n%s", lines)
	}
	s.reset()
	if !s.RenewFiles(t.Context()) || len(s.acts()) > 0 {
		t.Errorf("again: %q", s.acts())
	}
}

// Cut off at any call, the upgrade is finished by the next look.
func TestAnUpgradeThatFailsAddsTheReloadSocketLater(t *testing.T) {
	for _, failing := range []string{"php-fpm8.3 --test", "nginx -t", "daemon-reload", " reload sp-fpm-", "enable sp-reload-", "restart sp-reload-"} {
		shop := phpSite(t, "shop.test")
		s := installed(t, shop)
		s.beforeSiteReload(shop)
		before := s.snapshot()
		s.fail[failing] = "no"
		s.reset()
		if s.RenewFiles(t.Context()) {
			t.Errorf("%s: it counts as done", failing)
		}
		if lines := strings.Join(s.acts(), "\n"); !strings.Contains(lines, failing) || strings.Contains(lines, " stop sp-fpm-") || strings.Contains(lines, " restart sp-fpm-") {
			t.Errorf("%s: ran\n%s", failing, lines)
		}
		if _, listens := s.reloadParts(shop); listens {
			t.Errorf("%s: a socket without its files", failing)
		}
		after := s.snapshot()
		for path := range after {
			if after[path] != before[path] && !strings.HasPrefix(path, unfinishedDir) {
				t.Errorf("%s: %s is not as before", failing, path)
			}
		}
		clear(s.fail)
		if after[markerPath(shop.Domain.String())] != "" {
			s.apply(shop) // as the page of the site says
		} else if !s.RenewFiles(t.Context()) {
			t.Errorf("%s: the next look: %+v", failing, s.renewal)
		}
		if drift := s.status(shop).Drift; len(drift) > 0 {
			t.Errorf("%s: afterwards: %q", failing, drift)
		}
	}
}

// The record of a file is written before the file. If the server loses its power between the two,
// that looks as if somebody had deleted the file.
func TestAnUpgradeThatWasCutOffAddsTheReloadSocket(t *testing.T) {
	shop := phpSite(t, "shop.test")
	user := shop.User.String()
	for _, path := range []string{reloadServicePath(user), reloadSocketPath(user), reloadCommandPath(user)} {
		s := installed(t, shop)
		want := s.read(path)
		s.beforeSiteReload(shop)
		if err := s.recordWritten(path, []byte(want)); err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{renewMarker(shop.Domain), shop.Domain.String()} {
			if err := s.mark(marker, markApply); err != nil {
				t.Fatal(err)
			}
		}
		if !s.RenewFiles(t.Context()) || len(s.status(shop).Drift) > 0 {
			t.Errorf("%s: %+v, %q", path, s.renewal, s.status(shop).Drift)
		}

		// What somebody has really deleted stays so.
		if err := os.Remove(s.at(path)); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.exists(path); !s.RenewFiles(t.Context()) || ok || err != nil {
			t.Errorf("%s was written again without a word", path)
		}
	}
}

// PHP reads its pool up to process_control_timeout after a reload. So one that the site has asked
// for right before a change can read what is refused a moment later.
func TestARefusedPoolIsReadNoLonger(t *testing.T) {
	const php, nginx = "/usr/sbin/php-fpm8.3 --test", nginxProgram + " -t"
	for refuses, reads := range map[string]bool{php: true, nginx: true} {
		s := newServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		user := spec.User.String()
		before, loaded := s.read(poolPath(user)), ""
		s.fail[refuses], s.failOnce = "no", true
		s.before = func(line string) {
			if strings.Contains(line, " reload sp-fpm-") {
				loaded = s.read(poolPath(user))
			}
		}
		s.reset()
		spec.PHP.MemoryMB = 512
		if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
			t.Fatalf("%s: no error", refuses)
		}
		if s.read(poolPath(user)) != before || (loaded == before) != reads {
			t.Errorf("%s: PHP has read %q", refuses, loaded)
		}
		if state := s.status(spec); state.Attention != "" {
			t.Errorf("%s: %+v", refuses, state)
		}
	}

	// One that is stopped stays so, and one that refuses its files goes on. Neither is a reason
	// to call the change unfinished.
	for name, prepare := range map[string]func(s *server, unit string){
		"stopped":  func(s *server, unit string) { delete(s.running, unit) },
		"refusing": func(*server, string) {},
	} {
		s := newServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		prepare(s, fpmUnit(spec.User.String())+".service")
		s.fail[php] = "no"
		s.reset()
		spec.PHP.MemoryMB = 512
		if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
			t.Fatalf("%s: no error", name)
		}
		if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "reload sp-fpm-") || strings.Contains(lines, "restart sp-fpm-") {
			t.Errorf("%s:\n%s", name, lines)
		}
		if marker := s.files(unfinishedDir); marker != "" {
			t.Errorf("%s: markers %q", name, marker)
		}
	}
}

// While the agent changes a site, and after a change that was cut off, nobody knows whether PHP
// can work with the files. The service looks at the marker of the change for that.
func TestSiteReloadWaitsForTheChange(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	user := spec.User.String()
	_, rest, ok := strings.Cut(s.read(reloadServicePath(user)), "\nExecCondition=/usr/bin/test ! -e ")
	marker, _, _ := strings.Cut(rest, "\n")
	if !ok || marker != markerPath("a.test") {
		t.Fatalf("the service looks at %q", marker)
	}
	before, tested := s.read(poolPath(user)), false
	s.before = func(line string) {
		if s.read(poolPath(user)) == before {
			return
		}
		tested = true
		if _, err := os.Lstat(s.at(marker)); err != nil && !strings.Contains(line, "simple-panel") {
			t.Errorf("no marker with the new pool before %s", line)
		}
	}
	spec.PHP.MemoryMB = 512
	if err := s.configure(t.Context(), spec, 20000, func(string) {}); err != nil || !tested {
		t.Fatal(err, tested)
	}
	if _, err := os.Lstat(s.at(marker)); !os.IsNotExist(err) {
		t.Errorf("the marker stays: %v", err)
	}
}

// PHP that cannot read its files ends at a reload. A version that the site has no longer would say
// nothing about them.
func TestSiteReloadTestsThePool(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	user := spec.User.String()
	spec.PHP.Version, _ = ident.ParsePHPVersion("8.5")
	s.reset()
	s.apply(spec)
	if want := " /usr/sbin/php-fpm8.5 --test --fpm-config " + poolPath(user) + "\n"; !strings.Contains(s.read(reloadServicePath(user)), want) {
		t.Errorf("%s", s.read(reloadServicePath(user)))
	}
	if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "sp-reload-") || !strings.Contains(lines, "daemon-reload") {
		t.Errorf("the socket goes on:\n%s", lines)
	}
}

// The command says what to do when the panel is gone.
func TestSiteReloadWithoutThePanel(t *testing.T) {
	if _, err := os.Stat(panelProgram); err == nil {
		t.Skip("there is a panel")
	}
	command := filepath.Join(t.TempDir(), "site-reload")
	if err := os.WriteFile(command, siteReloadScript, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: command})
	var exit *sysrun.ExitError
	if !errors.As(err, &exit) || exit.Code != 1 || res.Stdout != "" || strings.Count(res.Stderr, "\n") != 1 || !strings.Contains(res.Stderr, "systemctl reload sp-fpm-") {
		t.Errorf("%v: %q %q", err, res.Stdout, res.Stderr)
	}
}

// A restore stops PHP, and site-reload has to be able to say that.
func TestARestoreLeavesTheReloadSocket(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	if err := s.stopSite(t.Context(), spec, 20000); err != nil {
		t.Fatal(err)
	}
	if _, listens := s.reloadParts(spec); !listens || s.running[fpmUnit(spec.User.String())+".service"] {
		t.Error("the socket stays and PHP does not")
	}
}
