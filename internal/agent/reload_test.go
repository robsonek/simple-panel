package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func TestReloadGolden(t *testing.T) {
	spec := phpSite(t, "general.test")
	socket, service := reloadFiles(spec, []api.Program{aProgram(t, "horizon 180 x"), aProgram(t, "queue 10 x")})
	golden(t, "reload.socket", socket.data)
	golden(t, "reload.service", service.data)
	user := spec.User.String()
	for f, want := range map[*file]string{
		&socket:  unitDir + "/sp-reload-" + user + ".socket",
		&service: unitDir + "/sp-reload-" + user + "@.service",
	} {
		if f.path != want || f.uid != 0 || f.gid != 0 || f.mode.Perm()&0o022 != 0 {
			t.Errorf("%s %o %d:%d, want %s that only root can write", f.path, f.mode, f.uid, f.gid, want)
		}
	}
	if want := "/run/sp-reload-" + user + ".sock"; reloadSocket(user) != want || !strings.Contains(string(socket.data), "\nListenStream="+want+"\n") {
		t.Errorf("the client connects to %s", reloadSocket(user))
	}
}

// reloadParts returns what there is of the socket for "simple-panel site reload", and whether systemd listens.
func (s *server) reloadParts(spec api.SiteSpec) (parts []string, listens bool) {
	s.t.Helper()
	user := spec.User.String()
	for _, path := range []string{reloadSocketPath(user), reloadServicePath(user)} {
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
	all := []string{".socket", "@.service"}
	check := func(when string, want []string, wantListens bool) {
		t.Helper()
		if parts, listens := s.reloadParts(spec); !slices.Equal(parts, want) || listens != wantListens {
			t.Errorf("%s: %q, listens: %v", when, parts, listens)
		}
	}
	s.apply(spec)
	check("created", all, true)

	spec.Enabled = false
	s.apply(spec)
	check("disabled", nil, false)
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
	check("created and disabled", nil, false)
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
	pool, _, _ := fpmFiles(spec, 0, ownMail{})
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
	for _, path := range []string{reloadSocketPath(user), reloadServicePath(user)} {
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
	for _, path := range []string{reloadServicePath(user), reloadSocketPath(user)} {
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

// PHP reads its pool up to process_control_timeout after a reload, and nobody can say when. So
// there must never be one in its place that PHP was not asked about, even if the agent is killed.
func TestAPoolIsTestedBeforeItIsInPlace(t *testing.T) {
	const test = "/usr/sbin/php-fpm8.3 --test --fpm-config "
	for _, refuses := range []bool{false, true} {
		s := newServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		pool := poolPath(spec.User.String())
		before, tested := s.read(pool), ""
		s.before = func(line string) {
			if path, ok := strings.CutPrefix(line, test); ok {
				tested = s.read(path)
				if info, err := os.Lstat(s.at(path)); err != nil || info.Mode() != 0o640 {
					t.Errorf("the pool that is tested: %v, %v", info, err)
				}
			}
			if now := s.read(pool); now != before && now != tested {
				t.Errorf("PHP could read a pool that was not tested before %s", line)
			}
		}
		if refuses {
			s.fail[test] = "[now] ERROR: [" + pool + ".new:4] no"
		}
		s.reset()
		spec.PHP.MemoryMB = 512
		_, err := s.applySite(t.Context(), spec, func(string) {})
		if refuses != (err != nil) || !strings.Contains(tested, "512M") {
			t.Fatalf("refused: %v, tested %q", err, tested)
		}
		if refuses {
			if !strings.Contains(err.Error(), "["+pool+":4]") {
				t.Errorf("the error names a file that nobody has: %v", err)
			}
			if lines := s.lines(); len(lines) == 0 || !strings.HasPrefix(lines[len(lines)-1], test) || s.read(pool) != before {
				t.Errorf("something was changed: %q", lines)
			}
		}
		if files := s.files(fpmDir); files != filepath.Base(pool) {
			t.Errorf("left: %s", files)
		}
		if known, err := s.hashesOf(pool + ".new"); err != nil || len(known) > 0 {
			t.Errorf("a record is left: %q, %v", known, err)
		}
		if state := s.status(spec); state.Attention != "" || len(state.Drift) > 0 {
			t.Errorf("%+v", state)
		}
	}

	// One that was left by an agent that was killed goes with the next change, or with the site.
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	left := poolPath(spec.User.String()) + ".new"
	s.writeAsPanel(left, "old")
	spec.PHP.MemoryMB = 512
	s.apply(spec)
	if ok, err := s.exists(left); ok || err != nil {
		t.Errorf("still there after a change: %v", err)
	}
	s.writeAsPanel(left, "old")
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.exists(left); ok || err != nil {
		t.Errorf("still there without the site: %v", err)
	}
}

// PHP can accept a pool that nginx makes the agent take back, and may have read it by then.
func TestARefusedPoolIsReadNoLonger(t *testing.T) {
	const nginx = nginxProgram + " -t"
	for name, tt := range map[string]struct {
		prepare func(s *server, unit string)
		reads   bool
	}{
		"runs": {func(*server, string) {}, true},
		// One that is stopped stays so, and one that refuses its files goes on. Neither is a reason to
		// call the change unfinished.
		"stopped": {func(s *server, unit string) { delete(s.running, unit) }, false},
		"refuses": {func(s *server, _ string) {
			s.before = func(line string) {
				if strings.Contains(line, nginx) {
					s.breaks("php-fpm8.3 --test", "no")
				}
			}
		}, false},
	} {
		s := newServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		user := spec.User.String()
		tt.prepare(s, fpmUnit(user)+".service")
		before, loaded, earlier := s.read(poolPath(user)), "", s.before
		s.before = func(line string) {
			if earlier != nil {
				earlier(line)
			}
			if strings.Contains(line, " reload sp-fpm-") {
				loaded = s.read(poolPath(user))
			}
		}
		s.fail[nginx] = "no"
		s.reset()
		spec.PHP.MemoryMB = 512
		if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
			t.Fatalf("%s: no error", name)
		}
		if s.read(poolPath(user)) != before || (loaded == before) != tt.reads || !tt.reads && loaded != "" {
			t.Errorf("%s: PHP has read %q", name, loaded)
		}
		if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "restart sp-fpm-") {
			t.Errorf("%s:\n%s", name, lines)
		}
		if marker := s.files(unfinishedDir); marker != "" {
			t.Errorf("%s: markers %q", name, marker)
		}
	}
}

// A later version can change the unit of the socket. systemd has to use the present one, also
// after a change that was taken back.
func TestTheReloadSocketIsThatOfItsUnit(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	path := reloadSocketPath(spec.User.String())
	used := ""
	s.before = func(line string) {
		if strings.Contains(line, " restart sp-reload-") {
			used = s.read(path)
		}
	}
	present := s.read(path)
	s.outdate(path)
	s.apply(spec)
	if used != present {
		t.Errorf("after a change systemd uses\n%s", used)
	}

	s.outdate(path)
	old := s.read(path)
	s.fail["reload-or-restart nginx"] = "no" // after the socket was started
	spec.Aliases = []ident.Domain{domain(t, "b.test")}
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
		t.Fatal("no error")
	}
	if s.read(path) != old || used != old {
		t.Errorf("after a change that was taken back systemd uses\n%s", used)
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

// Before version 0.4, each site with PHP had a command of its own. It goes with the update, whatever the site is, and
// only what somebody has made of it stays until he has the site applied again.
func TestTheFormerCommandGoes(t *testing.T) {
	const script = "#!/bin/sh\nexec /usr/bin/simple-panel site-reload \"$@\"\n"
	shop, off, mine := phpSite(t, "shop.test"), phpSite(t, "off.test"), phpSite(t, "mine.test")
	off.Enabled = false
	s := installed(t, shop, off, mine)
	path := func(spec api.SiteSpec) string { return formerCommandPath(spec.User.String()) }
	gone := func(when string, spec api.SiteSpec) {
		t.Helper()
		there, err := s.exists(path(spec))
		if known, knownErr := s.hashesOf(path(spec)); there || len(known) > 0 || err != nil || knownErr != nil {
			t.Errorf("%s: %s is there: %v, its records: %q, %v, %v", when, path(spec), there, known, err, knownErr)
		}
		if state := s.status(spec); len(state.Drift) > 0 || len(state.ByHand) > 0 {
			t.Errorf("%s: drift %q, by hand %q", when, state.Drift, state.ByHand)
		}
	}
	for _, spec := range []api.SiteSpec{shop, off, mine} {
		gone("a new site", spec)
		s.writeAsPanel(path(spec), script)
	}
	if drift := s.status(shop).Drift; len(drift) != 1 || !strings.Contains(drift[0], "site-reload is still there from an earlier version of the panel") {
		t.Errorf("drift %q", drift)
	}
	const theirs = script + "echo done\n"
	s.write(path(mine), theirs)
	s.reset()
	if !s.RenewFiles(t.Context()) {
		t.Fatalf("not done: %+v", s.renewal)
	}
	gone("after the update", shop)
	gone("after the update, disabled", off)
	if lines := strings.Join(s.acts(), "\n"); strings.Contains(lines, "sp-fpm-") || strings.Contains(lines, nginxService) {
		t.Errorf("PHP and nginx have nothing to do with it:\n%s", lines)
	}
	s.reset()
	if !s.RenewFiles(t.Context()) || len(s.acts()) > 0 {
		t.Errorf("again: %q", s.acts())
	}

	// What somebody has changed stays, and is shown. Applying the site says that it goes.
	if state := s.status(mine); s.read(path(mine)) != theirs || !slices.Equal(state.ByHand, []string{path(mine)}) || len(state.Drift) != 1 {
		t.Errorf("by hand %q, drift %q", state.ByHand, state.Drift)
	}
	said := ""
	if _, err := s.applyCertified(t.Context(), mine, func(line string) { said += line + "\n" }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, "Deleting what somebody has changed by hand in "+path(mine)+": the command is \"simple-panel site reload\" now\n") {
		t.Errorf("said %q", said)
	}
	gone("applied again", mine)

	// Its record can be all that is left.
	s.writeAsPanel(path(shop), script)
	s.mustDo(os.Remove(s.at(path(shop))))
	if !s.RenewFiles(t.Context()) {
		t.Errorf("not done: %+v", s.renewal)
	}
	gone("deleted by hand", shop)
	// A site can get another kind, or go, before the update has got to it.
	s.writeAsPanel(path(shop), script)
	s.apply(staticSite(t, "shop.test"))
	gone("a static site", staticSite(t, "shop.test"))
	s.writeAsPanel(path(off), script)
	if err := s.delete(off); err != nil {
		t.Fatal(err)
	}
	if known, err := s.hashesOf(path(off)); err != nil || len(known) > 0 {
		t.Errorf("a deleted site leaves %q, %v", known, err)
	}
}

// A restore stops PHP, and "simple-panel site reload" has to be able to say that.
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
