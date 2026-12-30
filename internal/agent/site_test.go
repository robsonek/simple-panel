package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// checkRefused applies a spec that must be refused without changing anything.
func checkRefused(t *testing.T, s *server, name string, spec api.SiteSpec, code, reason string) {
	t.Helper()
	before := s.snapshot()
	s.reset()
	_, err := s.applySite(t.Context(), spec, func(string) {})
	var reported *rpc.Error
	if !errors.As(err, &reported) || reported.Code != code || !strings.Contains(reported.Message, reason) {
		t.Errorf("%s: error %v, want %s with %q", name, err, code, reason)
	}
	if calls := s.Calls(); len(calls) != 0 {
		t.Errorf("%s: programs were started: %v", name, calls)
	}
	if !maps.Equal(before, s.snapshot()) {
		t.Errorf("%s: files were changed", name)
	}
}

func TestInvalidSpecs(t *testing.T) {
	s := newServer(t)
	proxy := proxySite(t, "a.test", "http://127.0.0.1:1").Proxy
	for name, tt := range map[string]struct {
		change func(*api.SiteSpec)
		reason string
	}{
		"another user": {func(s *api.SiteSpec) { s.User = ident.DeriveSiteUser(domain(t, "b.test")) }, "user"},
		"long domain": {func(s *api.SiteSpec) {
			s.Domain = domain(t, strings.Repeat("a23456789.", 24)+"a23456789.a") // 251
			s.User = ident.DeriveSiteUser(s.Domain)
		}, "longer than 243 characters"},
		"51 aliases": {func(s *api.SiteSpec) {
			for i := range 51 {
				s.Aliases = append(s.Aliases, domain(t, fmt.Sprintf("x%d.a.test", i)))
			}
		}, "50 aliases"},
		"domain as alias":          {func(s *api.SiteSpec) { s.Aliases = []ident.Domain{s.Domain} }, "twice"},
		"alias twice":              {func(s *api.SiteSpec) { s.Aliases = []ident.Domain{domain(t, "x.test"), domain(t, "X.test.")} }, "twice"},
		"no kind":                  {func(s *api.SiteSpec) { s.Kind = "" }, "must be php, static or proxy"},
		"unknown kind":             {func(s *api.SiteSpec) { s.Kind = "node" }, "must be php, static or proxy"},
		"php without section":      {func(s *api.SiteSpec) { s.PHP = nil }, "PHP settings"},
		"static with php":          {func(s *api.SiteSpec) { s.Kind = api.KindStatic }, "PHP settings"},
		"php with proxy":           {func(s *api.SiteSpec) { s.Proxy = proxy }, "proxy target"},
		"proxy without section":    {func(s *api.SiteSpec) { s.Kind, s.PHP = api.KindProxy, nil }, "proxy target"},
		"php with any certificate": {func(s *api.SiteSpec) { s.AnyCertificate = true }, "https"},
		"http with any certificate": {func(s *api.SiteSpec) {
			s.Kind, s.PHP, s.Proxy, s.AnyCertificate = api.KindProxy, nil, proxy, true
		}, "https"},
		"preset":            {func(s *api.SiteSpec) { s.PHP.Preset = "drupal" }, "preset"},
		"little memory":     {func(s *api.SiteSpec) { s.PHP.MemoryMB = 63 }, "MemoryMB must be from 64 to 4096"},
		"much memory":       {func(s *api.SiteSpec) { s.PHP.MemoryMB = 4097 }, "MemoryMB"},
		"no upload":         {func(s *api.SiteSpec) { s.PHP.UploadMB = 0 }, "UploadMB must be from 1 to 2048"},
		"large upload":      {func(s *api.SiteSpec) { s.PHP.UploadMB = 2049 }, "UploadMB"},
		"short execution":   {func(s *api.SiteSpec) { s.PHP.MaxExecSec = 9 }, "MaxExecSec must be from 10 to 3600"},
		"long execution":    {func(s *api.SiteSpec) { s.PHP.MaxExecSec = 3601 }, "MaxExecSec"},
		"few variables":     {func(s *api.SiteSpec) { s.PHP.MaxInputVars = 999 }, "MaxInputVars must be from 1000 to 100000"},
		"many variables":    {func(s *api.SiteSpec) { s.PHP.MaxInputVars = 100001 }, "MaxInputVars"},
		"no children":       {func(s *api.SiteSpec) { s.PHP.MaxChildren = 0 }, "MaxChildren must be from 1 to 200"},
		"too many children": {func(s *api.SiteSpec) { s.PHP.MaxChildren = 201 }, "MaxChildren"},
	} {
		spec := phpSite(t, "a.test")
		tt.change(&spec)
		checkRefused(t, s, name, spec, rpc.CodeInvalid, tt.reason)
	}
}

func TestLongestDomain(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, strings.Repeat("a23456789.", 24)+"a.a")
	if n := len(spec.Domain.String()); n != api.MaxSiteDomain {
		t.Fatalf("the domain has %d characters", n)
	}
	s.apply(spec)
	if state := s.status(spec); !state.Exists || len(state.Drift) > 0 {
		t.Errorf("status = %+v", state)
	}
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
}

func TestConflictingSpecs(t *testing.T) {
	s := newServer(t)
	first := phpSite(t, "first.test")
	first.Aliases = []ident.Domain{domain(t, "www.first.test")}
	s.apply(first)

	withAlias := func(name, alias string) api.SiteSpec {
		spec := phpSite(t, name)
		spec.Aliases = []ident.Domain{domain(t, alias)}
		return spec
	}
	checkRefused(t, s, "domain is an alias elsewhere", phpSite(t, "WWW.First.test"), rpc.CodeConflict, "www.first.test already belongs to the site first.test")
	checkRefused(t, s, "alias is an alias elsewhere", withAlias("b.test", "www.first.test"), rpc.CodeConflict, "first.test")
	checkRefused(t, s, "alias is a domain elsewhere", withAlias("b.test", "first.test"), rpc.CodeConflict, "first.test")

	missing := phpSite(t, "b.test")
	missing.PHP.Version, _ = ident.ParsePHPVersion("8.4")
	checkRefused(t, s, "version is not installed", missing, rpc.CodeConflict, "PHP 8.4 is not installed")

	b := phpSite(t, "b.test")
	passwd, group := s.read("/etc/passwd"), s.read("/etc/group")
	s.write("/etc/passwd", passwd+b.User.String()+":x:1001:1001::/home/x:/bin/bash\n")
	checkRefused(t, s, "foreign user", b, rpc.CodeConflict, "not created by the panel")
	s.write("/etc/passwd", passwd)
	s.write("/etc/group", group+b.User.String()+":x:1001:\n")
	checkRefused(t, s, "foreign group", b, rpc.CodeConflict, "not created by the panel")
	s.write("/etc/group", group)

	if err := os.Mkdir(s.at("/var/www/b.test"), 0o755); err != nil {
		t.Fatal(err)
	}
	checkRefused(t, s, "foreign directory", b, rpc.CodeConflict, "/var/www/b.test exists")
	if err := os.Remove(s.at("/var/www/b.test")); err != nil {
		t.Fatal(err)
	}

	// Two domains with the same user name, which takes a collision of 24 bits.
	accts, err := s.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	accts.Users[b.User.String()] = account{domain(t, "collision.test"), 20005}
	if err := s.saveAccounts(accts); err != nil {
		t.Fatal(err)
	}
	checkRefused(t, s, "colliding user", b, rpc.CodeConflict, "collision.test")
	// Such a site cannot be deleted by the name of the other one either.
	s.reset()
	if err := s.delete(b); err != nil || len(s.Calls()) > 0 {
		t.Errorf("delete = %v, calls %v", err, s.Calls())
	}
	if accts, _ = s.loadAccounts(); accts.Users[b.User.String()].UID != 20005 {
		t.Error("the account of the other site was removed")
	}
}

func TestApplyNeedsTheBase(t *testing.T) {
	s := newServer(t)
	if err := os.Remove(s.at(nginxConf)); err != nil {
		t.Fatal(err)
	}
	checkRefused(t, s, "no base", phpSite(t, "a.test"), rpc.CodeConflict, "not set up")
}

func TestApplyCreatesASite(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)

	user := spec.User.String()
	want := []string{
		"/usr/sbin/groupadd --gid 20000 " + user,
		"/usr/sbin/useradd --uid 20000 --gid 20000 --no-user-group --home-dir /var/www/a.test --no-create-home --shell /usr/sbin/nologin --expiredate 2 --inactive -1 --key PASS_MAX_DAYS=-1 --key SUB_UID_COUNT=0 --key SUB_GID_COUNT=0 " + user,
		"/usr/bin/systemctl daemon-reload", // for the files that bind it to the rules for the network
		"/usr/bin/systemctl daemon-reload", // for the limits of its SSH sessions
		"/usr/bin/simple-panel fsop mkdir-all /var/www/a.test .sp/sessions 0700",
		"/usr/bin/simple-panel fsop mkdir-all /var/www/a.test .sp/tmp 0700",
		"/usr/bin/simple-panel fsop mkdir-all /var/www/a.test public 0755",
		"/usr/sbin/php-fpm8.3 --test --fpm-config /etc/simple-panel/fpm/" + user + ".conf.new",
		"/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf",
		"/usr/bin/systemctl mask --now php8.3-fpm.service",
		"/usr/bin/systemctl daemon-reload",
		"/usr/bin/systemctl stop sp-fpm-" + user + ".service sp-fpm-" + user + ".socket",
		"/usr/bin/systemctl enable sp-fpm-" + user + ".service",
		"/usr/bin/systemctl restart sp-fpm-" + user + ".service",
		"/usr/bin/systemctl enable sp-reload-" + user + ".socket",
		"/usr/bin/systemctl restart sp-reload-" + user + ".socket",
		"/usr/bin/systemctl reload-or-restart nginx.service",
		"/usr/bin/systemctl daemon-reload",
		"/usr/bin/systemctl enable sp-status-" + user + ".socket",
		"/usr/bin/systemctl restart sp-status-" + user + ".socket",
	}
	if got := s.lines(); !slices.Equal(got, want) {
		t.Errorf("programs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, c := range s.Calls() {
		asSite := strings.Contains(c.Path, "php-fpm") || c.Path == "/usr/bin/simple-panel"
		if asSite != (c.As != nil) || asSite && (c.As.UID != 20000 || c.As.GID != 20000) {
			t.Errorf("%s ran as %v", c.Path, c.As)
		}
	}
	for path, mode := range map[string]fs.FileMode{
		"/var/www":                                     fs.ModeDir | 0o711,
		"/var/www/a.test":                              fs.ModeDir | 0o710,
		"/var/log/simple-panel/sites/a.test":           fs.ModeDir | 0o750,
		"/var/log/simple-panel/sites/a.test/php.log":   0o640,
		"/etc/simple-panel":                            fs.ModeDir | 0o711,
		"/etc/simple-panel/tls/a.test":                 fs.ModeDir | 0o700,
		"/etc/simple-panel/tls/a.test/self-signed.pem": 0o600,
		"/etc/simple-panel/sites/a.test.json":          0o600,
		poolPath(user):                                 0o640,
	} {
		if info, err := os.Lstat(s.at(path)); err != nil || info.Mode() != mode {
			t.Errorf("%s: %v, %v, want %v", path, info, err, mode)
		}
	}
	if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("status = %+v", state)
	}
}

func TestWhatRestartsAndReloads(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	unit, reload := "sp-fpm-"+spec.User.String(), "sp-reload-"+spec.User.String()+".socket"

	step := func(name string, change func(), want ...string) {
		t.Helper()
		change()
		s.reset()
		s.apply(spec)
		got := slices.DeleteFunc(s.lines(), func(line string) bool { return !strings.HasPrefix(line, systemctl) })
		for i := range got {
			got[i] = strings.TrimPrefix(got[i], systemctl+" ")
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
		if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("%s: status = %+v", name, state)
		}
	}
	const reloadNginx = "reload-or-restart nginx.service"
	step("nothing", func() {})
	step("pool settings", func() { spec.PHP.MemoryMB = 512 }, "reload "+unit+".service")
	step("version", func() { spec.PHP.Version, _ = ident.ParsePHPVersion("8.5") },
		"mask --now php8.5-fpm.service", "daemon-reload", "restart "+unit+".service")
	step("alias", func() { spec.Aliases = []ident.Domain{domain(t, "b.test")} }, reloadNginx)
	step("PHP was stopped", func() { delete(s.running, unit+".service") }, "restart "+unit+".service")
	step("PHP keeps failing", func() { s.states[unit+".service"] = "activating auto-restart" }, "restart "+unit+".service")
	step("a reload is in progress", func() { s.states[unit+".service"] = "reloading reload" })
	step("pool settings during a reload", func() { spec.PHP.MemoryMB = 128 }, "reload "+unit+".service")
	step("version during a reload", func() {
		s.states[unit+".service"] = "reloading reload"
		spec.PHP.Version, _ = ident.ParsePHPVersion("8.3")
	}, "daemon-reload", "restart "+unit+".service")
	step("a vhost was edited", func() { s.write(vhostPath(spec.Domain), "edited") }, reloadNginx)
	step("the certificate is gone", func() {
		if err := os.Remove(s.at(certificatePath(spec.Domain))); err != nil {
			t.Fatal(err)
		}
	}, reloadNginx)
	step("disabled", func() { spec.Enabled = false }, reloadNginx,
		"stop "+reload, "disable "+reload, "stop "+unit+".socket "+unit+".service", "disable "+unit+".service", "daemon-reload")
	step("still disabled", func() {})
	step("enabled", func() { spec.Enabled = true }, "daemon-reload", "stop "+unit+".service "+unit+".socket",
		"enable "+unit+".service", "restart "+unit+".service", "enable "+reload, "restart "+reload, reloadNginx)
	step("the site cannot reload its PHP", func() { delete(s.running, reload) }, "restart "+reload)
	step("static", func() { spec.Kind, spec.PHP = api.KindStatic, nil }, reloadNginx,
		"stop "+reload, "disable "+reload, "stop "+unit+".socket "+unit+".service", "disable "+unit+".service", "daemon-reload")
}

func TestRejectedConfigurationIsRolledBack(t *testing.T) {
	const complaint = `nginx: [emerg] unknown directive "x" in /etc/nginx/simple-panel.d/a.test/x.conf:1`
	for name, tt := range map[string]struct{ program, complaint string }{
		"nginx":   {"/usr/sbin/nginx -t", complaint},
		"PHP-FPM": {"/usr/sbin/php-fpm8.5 --test", "ERROR: failed to parse"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			spec := phpSite(t, "a.test")
			s.apply(spec)
			changed := phpSite(t, "a.test")
			changed.Aliases = []ident.Domain{domain(t, "b.test")}
			changed.PHP.Version, _ = ident.ParsePHPVersion("8.5")
			s.write(nginxProgram, "")
			before := s.snapshot()

			s.reset()
			s.fail[tt.program] = tt.complaint
			_, err := s.applySite(t.Context(), changed, func(string) {})
			var reported *rpc.Error
			if !errors.As(err, &reported) || reported.Code != rpc.CodeFailed || !strings.Contains(reported.Message, tt.complaint) {
				t.Errorf("error = %v, want it to contain the complaint", err)
			}
			if after := s.snapshot(); !maps.Equal(before, after) {
				t.Errorf("files differ after the rollback: %v", after)
			}
			// nginx may have read the new files by itself. PHP is asked before they are written.
			calls := slices.DeleteFunc(s.lines(), func(line string) bool { return !strings.HasPrefix(line, systemctl) })
			want := []string{systemctl + " reload-or-restart nginx.service"}
			if name == "PHP-FPM" {
				want = nil
			}
			if !slices.Equal(calls, want) {
				t.Errorf("ran %q, want %q", calls, want)
			}
			if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
				t.Errorf("status = %+v", state)
			}

			// A new site leaves nothing behind either, except for its user and the
			// limits of that.
			fresh := phpSite(t, "fresh.test")
			fresh.PHP.Version = changed.PHP.Version
			if _, err := s.applySite(t.Context(), fresh, func(string) {}); err == nil {
				t.Error("no error for a new site")
			}
			after := s.snapshot()
			delete(after, sshLimitsPath(minUID+1))
			if !maps.Equal(before, after) {
				t.Errorf("files differ after the rollback of a new site: %v", after)
			}
			clear(s.fail)
			s.apply(fresh)
		})
	}
}

// A package or logrotate reloads nginx whenever it likes.
func TestAReloadInTheMiddleOfAChangeIsUndone(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	before := s.read(vhostPath(spec.Domain))
	loaded := before
	s.before = func(line string) {
		switch {
		case strings.Contains(line, "restart sp-fpm-"): // while PHP starts
			loaded = s.read(vhostPath(spec.Domain))
		case strings.Contains(line, "reload-or-restart nginx"):
			loaded = s.read(vhostPath(spec.Domain))
		}
	}
	s.fail["restart sp-fpm-"] = "it does not start"
	if _, err := s.applySite(t.Context(), phpSite(t, "a.test"), func(string) {}); err == nil {
		t.Fatal("no error")
	}
	if s.read(vhostPath(spec.Domain)) != before || loaded != before {
		t.Error("nginx still uses the new virtual host")
	}
}

// Whoever applies a site wants it to be reached.
func TestApplyStartsNginx(t *testing.T) {
	const test, start = nginxProgram + " -t -q -c " + nginxConf, systemctl + " start nginx.service"
	unchanged := func(*api.SiteSpec) {}
	for name, tt := range map[string]struct {
		spec   func(t *testing.T, name string) api.SiteSpec
		change func(*api.SiteSpec)
	}{
		"static, unchanged":      {staticSite, unchanged},
		"PHP, unchanged":         {phpSite, unchanged},
		"only PHP changes":       {phpSite, func(s *api.SiteSpec) { s.PHP.MemoryMB = 512 }},
		"the virtual host, too":  {phpSite, func(s *api.SiteSpec) { s.Aliases = []ident.Domain{domain(t, "b.test")} }},
		"the site is turned off": {phpSite, func(s *api.SiteSpec) { s.Enabled = false }},
	} {
		s := newServer(t)
		spec := tt.spec(t, "a.test")
		s.apply(spec)
		s.reset()
		s.apply(spec)
		if calls := s.lines(); slices.ContainsFunc(calls, func(l string) bool { return strings.Contains(l, "nginx") }) {
			t.Errorf("%s: something is done to an nginx that runs: %q", name, calls)
		}

		delete(s.running, nginxService)
		if state := s.status(spec); !strings.Contains(state.Attention, "nginx does not run") {
			t.Errorf("%s: state without nginx: %+v", name, state)
		}
		tt.change(&spec)
		s.reset()
		s.apply(spec)
		calls := s.lines()
		if at := slices.Index(calls, start); at < 0 || slices.Index(calls, test) < 0 || slices.Index(calls, test) > at || !s.running[nginxService] {
			t.Errorf("%s: ran %q", name, calls)
		}
		if state := s.status(spec); state.Attention != "" || len(state.Drift) > 0 {
			t.Errorf("%s: state afterwards: %+v", name, state)
		}
	}
}

func TestNginxThatDoesNotStart(t *testing.T) {
	const reason = "bind() to 0.0.0.0:80 failed (98: Address already in use)"
	for _, changed := range []bool{false, true} {
		s := newServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		delete(s.running, nginxService)
		s.states[nginxService] = "failed failed"
		if changed {
			spec.Aliases = []ident.Domain{domain(t, "b.test")}
		}
		before := s.snapshot()
		s.fail["start nginx.service"], s.journal = "Job failed", reason+"\n"
		_, err := s.applySite(t.Context(), spec, func(string) {})
		var reported *rpc.Error
		if !errors.As(err, &reported) || !strings.Contains(reported.Message, "nginx does not start") || !strings.Contains(reported.Message, reason) {
			t.Errorf("changed %v: %v", changed, err)
		}
		if !maps.Equal(before, s.snapshot()) {
			t.Errorf("changed %v: not rolled back, or a marker is left", changed)
		}
	}

	// The configuration comes first: it may be the reason why nginx has stopped.
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	delete(s.running, nginxService)
	s.reset()
	s.fail["nginx -t"] = "nginx: [emerg] unknown directive"
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil || !strings.Contains(err.Error(), "unknown directive") {
		t.Errorf("a broken configuration: %v", err)
	}
	if slices.Contains(s.lines(), systemctl+" start nginx.service") {
		t.Error("nginx was started with it")
	}
}

// A site can be deleted without nginx, which has nothing of it any more.
func TestDeleteWithoutNginx(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	delete(s.running, nginxService)
	s.fail["start nginx.service"], s.fail["reload-or-restart nginx.service"] = "no", "no"
	if err := s.delete(spec); err != nil {
		t.Error(err)
	}
}

// What the owner has written for a site outlives it.
func TestDirectivesOfTheOwnerAreMentioned(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	apply := func() string {
		t.Helper()
		var log []string
		if _, err := s.applySite(t.Context(), spec, func(line string) { log = append(log, line) }); err != nil {
			t.Fatal(err)
		}
		return strings.Join(log, "\n")
	}
	const own = "/etc/nginx/simple-panel.d/a.test/*.conf"
	if log := apply(); strings.Contains(log, own) {
		t.Errorf("without any: %s", log)
	}
	s.write(customDir+"/a.test/x.conf", "expires 1h;")
	if log := apply(); strings.Contains(log, own) {
		t.Errorf("a site that has them already: %s", log)
	}
	var log []string
	if _, err := s.deleteSite(t.Context(), api.SiteRef{Domain: spec.Domain}, func(line string) { log = append(log, line) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(log, "\n"), own+" stay") || s.read(customDir+"/a.test/x.conf") == "" {
		t.Errorf("deletion: %q", log)
	}
	if log := apply(); !strings.Contains(log, own) {
		t.Errorf("a new site with the old name: %s", log)
	}
}

func TestFailedStartIsRolledBack(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	unit := "sp-fpm-" + spec.User.String() + ".service"
	before := s.snapshot()

	changed := phpSite(t, "a.test")
	changed.PHP.Version, _ = ident.ParsePHPVersion("8.5")
	failing := true
	s.before = func(line string) {
		// Only the first restart, not the one with the previous files.
		if strings.Contains(line, "restart "+unit) {
			delete(s.fail, "restart "+unit)
			if failing {
				s.fail["restart "+unit] = "Job failed"
			}
			failing = false
		}
	}
	s.reset()
	if _, err := s.applySite(t.Context(), changed, func(string) {}); err == nil {
		t.Fatal("no error")
	}
	after := s.snapshot()
	delete(after, unitDir+"/php8.5-fpm.service")
	if !maps.Equal(before, after) {
		t.Errorf("files differ after the rollback: %v", after)
	}
	lines := s.lines()
	if want := []string{systemctl + " daemon-reload", systemctl + " restart " + unit}; !slices.Equal(lines[len(lines)-2:], want) {
		t.Errorf("last calls %q, want %q", lines, want)
	}
	if slices.Contains(lines, systemctl+" reload-or-restart nginx.service") {
		t.Error("nginx was reloaded")
	}
}

func TestFailedFirstStartLeavesNoService(t *testing.T) {
	s := newServer(t)
	s.apply(phpSite(t, "other.test"))
	before := s.snapshot()
	spec := phpSite(t, "a.test")
	unit := "sp-fpm-" + spec.User.String()
	s.fail["restart "+unit] = "Job failed"
	s.journal = "ERROR: failed to open error_log\nx\x1b[2Jy\n"
	_, err := s.applySite(t.Context(), spec, func(string) {})
	var reported *rpc.Error
	if !errors.As(err, &reported) || !strings.Contains(reported.Message, "ERROR: failed to open error_log\nx[2Jy") {
		t.Errorf("error = %q, want it to give the reason", err)
	}
	after := s.snapshot()
	delete(after, sshLimitsPath(minUID+1)) // they belong to the user, which stays
	if !maps.Equal(before, after) {
		t.Errorf("files differ after the rollback: %v", after)
	}
	if s.enabled[unit+".service"] || !slices.Contains(s.lines(), systemctl+" stop "+unit+".socket "+unit+".service") {
		t.Errorf("the service is left: %q", s.lines())
	}
}

// interrupt calls op again and again, killing it (as far as a panic is like a
// signal) before a later program each time, until it gets through. After each
// interruption it calls recovered.
func interrupt(t *testing.T, s *server, op func() error, recovered func(at string)) {
	t.Helper()
	for n := 1; ; n++ {
		count, at := 0, ""
		s.before = func(line string) {
			if count++; count == n {
				at = line
				panic("killed")
			}
		}
		func() {
			defer func() {
				if r := recover(); r != nil && r != "killed" {
					panic(r)
				}
			}()
			if err := op(); err != nil {
				t.Errorf("before %s: %v", at, err)
			}
		}()
		s.before = nil
		if at == "" {
			if n < 5 {
				t.Errorf("only %d interruptions", n-1)
			}
			return
		}
		recovered(at)
	}
}

func TestInterruptedApplyCanBeRepeated(t *testing.T) {
	s := newServer(t)
	i := 0
	var spec api.SiteSpec
	interrupt(t, s, func() error {
		i++
		spec = phpSite(t, fmt.Sprintf("a%d.test", i))
		_, err := s.applySite(t.Context(), spec, func(string) {})
		return err
	}, func(at string) {
		// Once the site works, only the socket for its status can be missing, which is a difference.
		state := s.status(spec)
		works := state.Exists && state.Attention == ""
		if works && !slices.ContainsFunc(state.Drift, func(text string) bool { return strings.Contains(text, "sp-status-") }) {
			t.Errorf("before %s: nothing tells about the interruption: %+v", at, state)
		}
		s.reset()
		s.apply(spec)
		if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("before %s: status after the second attempt = %+v", at, state)
		}
		// Whatever the first attempt has done, nginx must know the site now.
		if !works && !slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
			t.Errorf("before %s: nginx was not reloaded: %q", at, s.lines())
		}
	})
	accts, err := s.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for name, acct := range accts.Users {
		if seen[acct.UID] {
			t.Errorf("%s shares the number %d", name, acct.UID)
		}
		seen[acct.UID] = true
	}
}

func TestInterruptedChangeIsReported(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	spec.PHP.MemoryMB = 512
	s.before = func(line string) {
		if strings.Contains(line, "systemctl reload") {
			panic("killed")
		}
	}
	func() {
		defer func() { recover() }()
		s.applySite(t.Context(), spec, func(string) {})
	}()
	s.before = nil
	if state := s.status(spec); !strings.Contains(state.Attention, "interrupted") || state.Deleting {
		t.Errorf("status = %+v", state)
	}
	// An attempt that fails puts back the files of the interrupted one, about
	// which nobody knows more than before.
	failing := spec
	failing.Aliases = []ident.Domain{domain(t, "b.test")}
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if _, err := s.applySite(t.Context(), failing, func(string) {}); err == nil {
		t.Error("no error")
	}
	clear(s.fail)
	if state := s.status(spec); !strings.Contains(state.Attention, "interrupted") || state.Deleting {
		t.Errorf("status after a failed attempt = %+v", state)
	}
	// The files are right, but PHP-FPM has not read them.
	s.reset()
	s.apply(spec)
	if want := systemctl + " restart sp-fpm-" + spec.User.String() + ".service"; !slices.Contains(s.lines(), want) {
		t.Errorf("PHP-FPM was not started again: %q", s.lines())
	}
}

func TestDeleteRemovesEverythingAndCanBeRepeated(t *testing.T) {
	s := newServer(t)
	other := phpSite(t, "a.test.example") // begins with the name of the deleted site
	s.apply(other)
	// The unit of the PHP package is masked once and for all.
	s.apply(phpSite(t, "warmup.test"))
	if err := s.delete(phpSite(t, "warmup.test")); err != nil {
		t.Fatal(err)
	}
	before := s.snapshot()
	passwd, group := s.read("/etc/passwd"), s.read("/etc/group")

	spec := phpSite(t, "a.test")
	next := 20002
	fresh := func() {
		s.apply(spec)
		accts, err := s.loadAccounts()
		if err != nil {
			t.Fatal(err)
		}
		if got := accts.Users[spec.User.String()].UID; got != next {
			t.Errorf("the user has the number %d, want the unused %d", got, next)
		}
		next++
	}
	gone := func(at string) {
		t.Helper()
		if after := s.snapshot(); !maps.Equal(before, after) {
			t.Errorf("%s: left behind or changed: %v", at, after)
		}
		if s.read("/etc/passwd") != passwd || s.read("/etc/group") != group {
			t.Errorf("%s: the user or group is left", at)
		}
		for _, path := range []string{siteHome(spec.Domain), siteLogs(spec.Domain), tlsDir + "/a.test"} {
			if ok, err := s.exists(path); ok || err != nil {
				t.Errorf("%s: %s is left (%v)", at, path, err)
			}
		}
		if state := s.status(spec); state.Exists || state.Attention != "" || state.Deleting {
			t.Errorf("%s: status = %+v", at, state)
		}
		if state := s.status(other); !state.Exists || len(state.Drift) > 0 {
			t.Errorf("%s: status of the other site = %+v", at, state)
		}
	}
	fresh()
	interrupt(t, s, func() error { return s.delete(spec) }, func(at string) {
		state := s.status(spec)
		if strings.Contains(at, "--reason=deletion") {
			// The last backup comes first, and until it is made nothing happens.
			if !state.Exists || len(state.Drift) > 0 || state.Attention != "" || state.Deleting {
				t.Errorf("before %s: status = %+v", at, state)
			}
		} else {
			if !strings.Contains(state.Attention, "deletion was interrupted") || !state.Deleting {
				t.Errorf("before %s: status = %+v", at, state)
			}
			checkRefused(t, s, "apply during a deletion", spec, rpc.CodeConflict, "delete it again")
		}
		s.reset()
		if err := s.delete(spec); err != nil {
			t.Fatalf("before %s: second attempt: %v", at, err)
		}
		if !slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
			t.Errorf("before %s: nginx may still serve the site: %q", at, s.lines())
		}
		gone("before " + at)
		fresh()
	})
	gone("uninterrupted")
	if err := s.delete(spec); err != nil {
		t.Errorf("deleting a site that is gone: %v", err)
	}
}

func TestDeleteNeedsAValidConfiguration(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.fail["nginx -t"] = "nginx: [emerg] broken by root"
	s.reset()
	err := s.delete(spec)
	var reported *rpc.Error
	if !errors.As(err, &reported) || !strings.Contains(reported.Message, "broken by root") {
		t.Errorf("error = %v", err)
	}
	if len(s.lines()) != 2 { // with the last backup
		t.Errorf("the deletion went on: %q", s.lines())
	}
	if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention == "" || !state.Deleting {
		t.Errorf("status = %+v", state)
	}
	clear(s.fail)
	if err := s.delete(spec); err != nil {
		t.Error(err)
	}
}

func TestDeleteLeavesForeignThingsAlone(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.write("/var/www/a.test/index.html", "from the administrator")
	s.reset()
	if err := s.delete(spec); err != nil || len(s.Calls()) > 0 {
		t.Errorf("delete = %v, calls %v", err, s.Calls())
	}
	if s.read("/var/www/a.test/index.html") == "" {
		t.Error("the directory of the administrator was emptied")
	}
}

func TestDeleteRefusesMounts(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	mounts := s.read("/proc/self/mountinfo")
	s.write("/proc/self/mountinfo", mounts+"30 22 254:1 /srv /var/www/a.test.example/x rw - ext4 /dev/vda1 rw\n"+
		`31 22 254:1 /srv /var/www/a.test/my\040data rw - ext4 /dev/vda1 rw`+"\n")
	before := s.snapshot()
	s.reset()
	err := s.delete(spec)
	var reported *rpc.Error
	if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.Contains(reported.Message, "/var/www/a.test/my data") {
		t.Errorf("error = %v", err)
	}
	if len(s.Calls()) > 0 || !maps.Equal(before, s.snapshot()) {
		t.Error("something was changed")
	}
	if state := s.status(spec); state.Deleting || state.Attention != "" {
		t.Errorf("a refused deletion has begun: %+v", state)
	}
	s.write("/proc/self/mountinfo", mounts)
	if err := s.delete(spec); err != nil {
		t.Error(err)
	}
}

func TestDeleteWaitsForTheProcessesToEnd(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	// Processes that keep starting others: twice, someone is left.
	status := func(pid, state, uids string) {
		s.write("/proc/"+pid+"/status", "Name:\tx\nState:\t"+state+"\nUid:\t"+uids+"\n")
	}
	status("7", "S (sleeping)", "20001\t20001\t20001\t20001") // of another site
	status("8", "Z (zombie)", "20000\t20000\t20000\t20000")
	status("10", "S (sleeping)", "1\t1\t20000\t1")
	kills := 0
	s.before = func(line string) {
		if strings.HasPrefix(line, "/usr/bin/kill -KILL -- -1") {
			if kills++; kills == 2 {
				if err := os.RemoveAll(s.at("/proc/10")); err != nil {
					t.Error(err)
				}
			}
		}
		if strings.HasPrefix(line, "/usr/bin/rm ") && kills != 2 {
			t.Errorf("files are deleted after %d of 2 rounds", kills)
		}
	}
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if kills != 2 {
		t.Errorf("%d rounds, want 2", kills)
	}
	for _, c := range s.Calls() {
		if c.Path == "/usr/bin/kill" && (c.As == nil || c.As.UID != 20000) {
			t.Errorf("kill ran as %v", c.As)
		}
	}
}

func TestStatusReportsDrift(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	if state := s.status(spec); state.Exists || len(state.Drift) > 0 {
		t.Errorf("status of an unknown site = %+v", state)
	}
	s.apply(spec)
	unit := "sp-fpm-" + spec.User.String()
	for name, tt := range map[string]struct {
		change func() error
		want   string
	}{
		"edited":      {func() error { s.write(vhostPath(spec.Domain), "x"); return nil }, vhostPath(spec.Domain) + " was changed"},
		"removed":     {func() error { return os.Remove(s.at(servicePath(spec.User.String()))) }, servicePath(spec.User.String()) + " is missing"},
		"mode":        {func() error { return os.Chmod(s.at(poolPath(spec.User.String())), 0o644) }, "another owner or mode"},
		"home":        {func() error { return os.Chmod(s.at("/var/www/a.test"), 0o755) }, "/var/www/a.test has another owner or mode"},
		"certificate": {func() error { return os.Remove(s.at(certificatePath(spec.Domain))) }, "self-signed.pem is missing"},
		"php.log":     {func() error { return os.Chmod(s.at(phpLog(spec.Domain)), 0) }, phpLog(spec.Domain) + " has another owner or mode"},
		"failing":     {func() error { s.states[unit+".service"] = "activating auto-restart"; return nil }, unit + ".service keeps failing"},
		"failed":      {func() error { s.states[unit+".service"] = "failed failed"; return nil }, unit + ".service keeps failing"},
		"stopped":     {func() error { delete(s.running, unit+".socket"); return nil }, unit + ".service is not running"},
	} {
		if err := tt.change(); err != nil {
			t.Fatal(err)
		}
		if state := s.status(spec); !state.Exists || len(state.Drift) != 1 || !strings.Contains(state.Drift[0], tt.want) {
			t.Errorf("%s: status = %+v, want %q", name, state, tt.want)
		}
		delete(s.running, unit+".service") // so that it is started together with the socket
		s.apply(spec)
		if state := s.status(spec); len(state.Drift) > 0 {
			t.Errorf("%s: still %q after applying the site again", name, state.Drift)
		}
	}
	s.dropLine("/etc/passwd", spec.User.String())
	if state := s.status(spec); len(state.Drift) != 1 || !strings.Contains(state.Drift[0], "user") {
		t.Errorf("status without the user = %+v", state)
	}
}

func TestStatusChecksTheLivePHPSocket(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	socket := fpmSocket(spec.User.String())
	want := func(problem string) {
		t.Helper()
		if got := s.status(spec).Drift; !slices.Equal(got, []string{problem}) {
			t.Errorf("drift %q, want %q", got, problem)
		}
	}
	if err := os.Chmod(s.at(socket), 0o600); err != nil {
		t.Fatal(err)
	}
	want(socket + " has another owner or mode")
	if err := os.Remove(s.at(socket)); err != nil {
		t.Fatal(err)
	}
	want(socket + " is missing")
	s.apply(spec)
	if got := s.status(spec).Drift; len(got) != 0 {
		t.Fatalf("after the repair: %q", got)
	}
	if err := os.Remove(s.at(socket)); err != nil {
		t.Fatal(err)
	}
	s.write(socket, "keep")
	if err := os.Chmod(s.at(socket), 0o660); err != nil {
		t.Fatal(err)
	}
	want(socket + " is not a socket")
	_, err := s.applyCertified(t.Context(), spec, quiet)
	wantError(t, err, rpc.CodeConflict, "is not a socket")
	if s.read(socket) != "keep" {
		t.Error("the file in place of the socket was changed")
	}
	dir := filepath.Dir(socket)
	if err := os.Chmod(s.at(dir), 0o770); err != nil {
		t.Fatal(err)
	}
	want(dir + " has another owner or mode")
	_, err = s.applyCertified(t.Context(), spec, quiet)
	wantError(t, err, rpc.CodeConflict, dir+" has another owner or mode")
}

func TestSiteCannotPreventItsDeactivation(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)

	s.fail["fsop mkdir-all /var/www/a.test public"] = "fsop: not a directory"
	var progress []string
	if _, err := s.applySite(t.Context(), spec, func(m string) { progress = append(progress, m) }); err != nil {
		t.Errorf("the public directory is optional: %v", err)
	}
	if !slices.ContainsFunc(progress, func(m string) bool { return strings.Contains(m, "public directory") }) {
		t.Errorf("no word about the public directory in %q", progress)
	}

	s.fail["fsop"] = "fsop: not a directory"
	_, err := s.applySite(t.Context(), spec, func(string) {})
	var reported *rpc.Error
	if !errors.As(err, &reported) || !strings.Contains(reported.Message, ".sp/sessions") {
		t.Errorf("error = %v, want it to name the directory", err)
	}
	spec.Enabled = false
	s.apply(spec)
	if err := s.delete(spec); err != nil {
		t.Error(err)
	}
}

// The site user can stop every process that runs as itself.
func TestStoppedPoolTestDoesNotBlockTheAgent(t *testing.T) {
	old := poolTestTimeout
	poolTestTimeout = 10 * time.Millisecond
	t.Cleanup(func() { poolTestTimeout = old })
	s := newServer(t)
	s.run = stopped{s.run}
	_, err := s.applySite(t.Context(), phpSite(t, "a.test"), func(string) {})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v", err)
	}
}

// stopped is a Runner whose php-fpm never ends by itself.
type stopped struct{ sysrun.Runner }

func (r stopped) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if strings.Contains(c.Path, "php-fpm") {
		select {
		case <-ctx.Done():
			return sysrun.Result{}, ctx.Err()
		case <-time.After(5 * time.Second):
			return sysrun.Result{}, errors.New("no timeout")
		}
	}
	return r.Runner.Run(ctx, c)
}

func TestStatusDuringAnOperation(t *testing.T) {
	s := newServer(t)
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	s.apply(other)
	s.apply(spec)
	spec.PHP.MemoryMB = 512
	asked, asking := 0, false
	s.before = func(line string) {
		if asking || strings.Contains(line, "--reason=deletion") {
			return // that is the status itself, or nothing has begun yet
		}
		asking = true
		defer func() { asking = false }()
		asked++
		if state := s.status(spec); !state.Busy || !state.Exists || state.Attention != "" || len(state.Drift) > 0 {
			t.Errorf("before %s: status = %+v", line, state)
		}
		if state := s.status(other); state.Busy || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("before %s: status of the other site = %+v", line, state)
		}
	}
	s.apply(spec)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	s.before = nil
	if asked < 8 {
		t.Errorf("asked only %d times", asked)
	}
	if state := s.status(other); state.Busy {
		t.Errorf("status afterwards = %+v", state)
	}
	if _, err := s.applySite(t.Context(), api.SiteSpec{Domain: spec.Domain}, func(string) {}); err == nil {
		t.Error("no error")
	}
	if state := s.status(spec); state.Busy {
		t.Error("busy after a refused operation")
	}
}

// An operation may begin or end while the status is being collected.
func TestStatusDoesNotMixTwoMoments(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	first := true
	s.before = func(line string) {
		if strings.Contains(line, "systemctl show") && first {
			first = false
			done := s.begin(spec.Domain)
			s.write(vhostPath(spec.Domain), "half")
			s.apply(spec) // puts it right
			done()
		}
	}
	// This status has already compared the files when the operation runs.
	s.write(vhostPath(spec.Domain), "half")
	if state := s.status(spec); state.Busy || len(state.Drift) > 0 {
		t.Errorf("status = %+v", state)
	}
}

func TestNamesOfAnInterruptedSiteStayTaken(t *testing.T) {
	s := newServer(t)
	first := phpSite(t, "first.test")
	first.Aliases = []ident.Domain{domain(t, "shared.test")}
	s.apply(first)
	second := phpSite(t, "second.test")
	second.Aliases = first.Aliases

	// The spec without the alias is stored, but the vhost still has it.
	first.Aliases = nil
	old := s.read(vhostPath(first.Domain))
	s.before = func(line string) {
		if strings.Contains(line, "nginx -t") {
			s.write(vhostPath(first.Domain), old)
			panic("killed")
		}
	}
	func() {
		defer func() { recover() }()
		s.applySite(t.Context(), first, func(string) {})
	}()
	s.before = nil
	checkRefused(t, s, "name of an interrupted site", second, rpc.CodeConflict, "shared.test still belongs to the site first.test")
	s.apply(phpSite(t, "third.test")) // has nothing to do with it
	s.apply(first)
	s.apply(second)
}

// The disk with the files may only not be mounted. An empty directory would look as if all was
// well, and would soon be all that the backups have.
func TestASiteWithoutItsFilesIsNotApplied(t *testing.T) {
	s, _, _ := backupServer(t)
	spec, _, err := s.createdSite(domain(t, "a.test"))
	if err != nil {
		t.Fatal(err)
	}
	s.backUp(t)
	home := s.at(siteHome(spec.Domain))
	if err := os.Rename(home, home+".elsewhere"); err != nil {
		t.Fatal(err)
	}
	wantError(t, func() error { _, err := s.applyCertified(t.Context(), spec, quiet); return err }(), rpc.CodeConflict, "not mounted")
	if err := s.ensureSiteDirs(spec, 1); err == nil {
		t.Error("ensureSiteDirs makes an empty directory")
	}
	if ok, err := s.exists(siteHome(spec.Domain)); ok || err != nil {
		t.Errorf("there is a directory: %v, %v", ok, err)
	}
	if state := s.status(spec); !strings.HasPrefix(state.Attention, "The directory /var/www/a.test with all files") {
		t.Errorf("state %+v", state)
	}
	// What the message says works.
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	s.apply(spec)
	s.mustRestore(t, RestoreOptions{Site: spec.Domain})
	if got := s.read("/var/www/a.test/public/index.html"); got != "one" {
		t.Errorf("restored %q", got)
	}
}

func TestNameThatNginxKnowsTwiceIsAnError(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	before := s.snapshot()
	s.warning = `nginx: [warn] conflicting server name "b.test" on 0.0.0.0:80, ignored`
	spec.Aliases = []ident.Domain{domain(t, "b.test")}
	_, err := s.applySite(t.Context(), spec, func(string) {})
	var reported *rpc.Error
	if !errors.As(err, &reported) || !strings.Contains(reported.Message, `conflicting server name "b.test"`) {
		t.Errorf("error = %v", err)
	}
	if !maps.Equal(before, s.snapshot()) {
		t.Error("not rolled back")
	}
	// It does not say where they are.
	s.write(vhostDir+"/by-hand.conf", "server {\n    # server_name commented.test;\n    server_name www.c.test\n        \"B.test\";\n}\n")
	_, err = s.applySite(t.Context(), spec, func(string) {})
	if want := `The name "b.test" is in ` + vhostPath(spec.Domain) + " and " + vhostDir + "/by-hand.conf. Remove"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want %q", err, want)
	}
	// Wherever nginx reads it.
	s.mustRemove(vhostDir + "/by-hand.conf")
	own := customDir + "/a.test/own.conf"
	s.write(own, "server_name b.test;\n")
	_, err = s.applySite(t.Context(), spec, func(string) {})
	if want := `The name "b.test" is in ` + own + " and " + vhostPath(spec.Domain) + ". Remove"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want %q", err, want)
	}
	s.mustRemove(own)
	_, err = s.applySite(t.Context(), spec, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "more than once") || strings.Contains(err.Error(), "Remove") {
		t.Errorf("only in one file: %v", err)
	}
	s.warning = "nginx: [warn] something harmless"
	s.apply(spec)
}

func TestDirectoryOfDeployerIsNotCreated(t *testing.T) {
	s := newServer(t)
	for public, want := range map[string]bool{"current": false, "current/public": false, "currently": true, "web/current": true} {
		spec := phpSite(t, "a.test")
		spec.PublicDir, _ = ident.ParsePublicDir(public)
		s.reset()
		s.apply(spec)
		if got := slices.Contains(s.lines(), "/usr/bin/simple-panel fsop mkdir-all /var/www/a.test "+public+" 0755"); got != want {
			t.Errorf("%s: created = %v, want %v", public, got, want)
		}
	}
}

// workers makes nginx have a process per PID, besides its main process 100.
func (s *server) workers(pids ...string) {
	s.t.Helper()
	old, err := filepath.Glob(s.at("/proc/[0-9]*"))
	if err != nil {
		s.t.Fatal(err)
	}
	for _, path := range old {
		if err := os.RemoveAll(path); err != nil {
			s.t.Fatal(err)
		}
	}
	s.write("/run/nginx.pid", "100\n")
	s.write("/proc/7/status", "Name:\tx\nState:\tS (sleeping)\nPPid:\t1\n")
	for _, pid := range pids {
		s.write("/proc/"+pid+"/status", "Name:\tnginx\nState:\tS (sleeping)\nPPid:\t100\n")
	}
}

func TestPHPRunsUntilTheOldWorkersHaveEnded(t *testing.T) {
	oldDelay, oldGrace := workerDelay, workerGrace
	t.Cleanup(func() { workerDelay, workerGrace = oldDelay, oldGrace })
	workerDelay = time.Millisecond
	for name, tt := range map[string]struct {
		grace time.Duration
		ends  bool
	}{
		"they end":    {time.Minute, true},
		"they do not": {20 * time.Millisecond, false},
	} {
		s := newServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.workers("101", "102")
		workerGrace = tt.grace
		var ended atomic.Bool
		s.before = func(line string) {
			switch {
			case strings.Contains(line, "reload-or-restart nginx"):
				s.workers("101", "103", "104") // 101 has a request to finish
				if tt.ends {
					time.AfterFunc(20*time.Millisecond, func() {
						ended.Store(true)
						os.RemoveAll(s.at("/proc/101"))
					})
				}
			case strings.Contains(line, "systemctl stop") && ended.Load() != tt.ends:
				t.Errorf("%s: PHP is stopped while old workers run", name)
			}
		}
		spec.Kind, spec.PHP = api.KindStatic, nil
		s.reset()
		s.apply(spec)
		if len(s.running) != 5 { // services and sockets of the imitation for nginx and the rules for the network, and the socket for the status
			t.Errorf("%s: still running: %v", name, s.running)
		}
	}
}

func TestFailedReloadIsRepeatedWithThePreviousFiles(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	old := s.read(vhostPath(spec.Domain))
	reloads := 0
	s.before = func(line string) {
		if !strings.Contains(line, "reload-or-restart nginx") {
			return
		}
		delete(s.fail, "reload-or-restart")
		if reloads++; reloads == 1 {
			s.fail["reload-or-restart"] = "Job failed"
		} else if s.read(vhostPath(spec.Domain)) != old {
			t.Error("the second reload does not find the previous files")
		}
	}
	changed := spec
	changed.Aliases = []ident.Domain{domain(t, "b.test")}
	if _, err := s.applySite(t.Context(), changed, func(string) {}); err == nil {
		t.Error("no error")
	}
	if reloads != 2 {
		t.Errorf("%d reloads, want 2", reloads)
	}
}

func TestMarkerStaysUntilPHPIsRemoved(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	spec.Enabled = false
	s.fail["disable sp-fpm-"] = "Failed"
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
		t.Error("no error")
	}
	if state := s.status(spec); state.Attention == "" {
		t.Errorf("status = %+v", state)
	}
	// The site is disabled all the same.
	if !strings.Contains(s.read(vhostPath(spec.Domain)), "return 503;") {
		t.Error("the vhost was put back")
	}
	clear(s.fail)

	// Killed after the unit was removed, but before systemd knows.
	s.before = func(line string) {
		if strings.Contains(line, "daemon-reload") {
			panic("killed")
		}
	}
	func() {
		defer func() { recover() }()
		s.applySite(t.Context(), spec, func(string) {})
	}()
	s.before = nil
	if state := s.status(spec); state.Attention == "" {
		t.Errorf("status after the interruption = %+v", state)
	}
	s.reset()
	s.apply(spec)
	if !slices.Contains(s.lines(), systemctl+" daemon-reload") {
		t.Errorf("systemd still knows the unit: %q", s.lines())
	}
	if state := s.status(spec); state.Attention != "" || len(state.Drift) > 0 {
		t.Errorf("status in the end = %+v", state)
	}
}

func TestListPHP(t *testing.T) {
	s := newServer(t)
	s.write("/usr/sbin/php-fpm9.9", "") // not a version the panel supports
	list, err := s.listPHP(t.Context(), struct{}{}, nil)
	if err != nil || fmt.Sprint(list.Versions) != "[8.3 8.5]" {
		t.Errorf("listPHP = %v, %v", list.Versions, err)
	}
}

// nginx may not talk to link-local name servers, so with those alone a proxy to a
// name would only ever answer with errors.
func TestApplyProxyNeedsANameServer(t *testing.T) {
	s := newServer(t)
	s.write("/etc/resolv.conf", "nameserver 169.254.169.254\n")
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	s.apply(proxySite(t, "address.test", "http://127.0.0.1:3000"))
	before := s.snapshot()
	_, err := s.applySite(t.Context(), proxySite(t, "name.test", "http://app.example.com"), func(string) {})
	var reported *rpc.Error
	if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.Contains(reported.Message, "resolv.conf") {
		t.Errorf("error = %v", err)
	}
	if !maps.Equal(before, s.snapshot()) {
		t.Error("something was written")
	}

	// The configuration of an earlier version may name such a server.
	if got := presentResolvers([]byte("http {\n    resolver 169.254.169.254 192.0.2.1 [2001:db8::53] [fe80::1];\n")); strings.Join(got, " ") != "192.0.2.1 [2001:db8::53]" {
		t.Errorf("present name servers = %q", got)
	}
}

// The name servers can go while a proxy to a name exists: then its state says so.
func TestAProxyThatLosesItsNameServer(t *testing.T) {
	s := newServer(t)
	named, address := proxySite(t, "name.test", "http://app.example.com"), proxySite(t, "address.test", "http://127.0.0.1:3000")
	disabled := proxySite(t, "off.test", "http://app.example.com")
	disabled.Enabled = false
	for _, spec := range []api.SiteSpec{named, address, disabled} {
		s.apply(spec)
	}
	if state := s.status(named); state.Attention != "" {
		t.Fatalf("attention %q", state.Attention)
	}
	s.write("/etc/resolv.conf", "nameserver 169.254.169.254\n")
	var said []string
	if err := s.ensureNginxBase(t.Context(), func(m string) { said = append(said, m) }); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(said, func(m string) bool { return strings.HasPrefix(m, "Warning: ") && strings.HasSuffix(m, ": name.test") }) {
		t.Errorf("said %q", said)
	}
	if state := s.status(named); !strings.Contains(state.Attention, "resolv.conf") || len(state.Drift) > 0 {
		t.Errorf("state %+v", state)
	}
	for _, spec := range []api.SiteSpec{address, disabled} {
		if state := s.status(spec); state.Attention != "" {
			t.Errorf("%s: attention %q", spec.Domain, state.Attention)
		}
	}
}

// Root has deleted the site after somebody has opened a form of the panel.
func TestAChangeCreatesNoSite(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	apply := func(existing bool) error {
		_, err := s.applyRequested(t.Context(), api.SiteApply{SiteSpec: spec, Existing: existing}, quiet)
		return err
	}
	before := s.snapshot()
	wantError(t, apply(true), rpc.CodeConflict, "a.test is not on this server any more")
	if !maps.Equal(before, s.snapshot()) {
		t.Error("something was changed nevertheless")
	}
	if err := apply(false); err != nil {
		t.Fatal(err)
	}
	if err := apply(true); err != nil {
		t.Errorf("a site that is there: %v", err)
	}
	// The record alone is gone, and the site can be repaired.
	s.mustRemove(specPath(spec.Domain))
	if err := apply(true); err != nil {
		t.Errorf("a site without its record: %v", err)
	}
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	wantError(t, apply(true), rpc.CodeConflict, "not on this server any more")
}

func TestTheStateSaysWhetherASiteHasFiles(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	if state := s.status(spec); !state.Empty {
		t.Errorf("a new site: %+v", state)
	}
	s.write(filepath.Join(siteHome(spec.Domain), "public/index.html"), "x")
	if state := s.status(spec); state.Empty {
		t.Errorf("a site with a file: %+v", state)
	}
}

// The first page asks this about all sites at once.
func TestSitesAreCheckedAtOnce(t *testing.T) {
	s := newServer(t)
	names := map[string]func(spec api.SiteSpec){
		"fine.test":  func(api.SiteSpec) {},
		"files.test": func(spec api.SiteSpec) { os.RemoveAll(s.at(siteHome(spec.Domain))) },
		"user.test": func(spec api.SiteSpec) {
			s.write("/etc/passwd", regexp.MustCompile("(?m)^"+spec.User.String()+":.*\n").ReplaceAllString(s.read("/etc/passwd"), ""))
		},
		"record.test":  func(spec api.SiteSpec) { s.mustRemove(specPath(spec.Domain)) },
		"cut.test":     func(spec api.SiteSpec) { s.write(markerPath(spec.Domain.String()), markApply) },
		"deleted.test": func(spec api.SiteSpec) { s.write(markerPath(spec.Domain.String()), markDelete) },
		"restore.test": func(spec api.SiteSpec) {
			s.write(filepath.Join(journalDir(spec.Domain), journalFile), fmt.Sprintf(`{"Site": %q, "Phase": %q, "Databases": [{}]}`, spec.Domain, phaseReplacing))
		},
		"unread.test": func(spec api.SiteSpec) { s.write(filepath.Join(journalDir(spec.Domain), journalFile), "{") },
	}
	for name := range names {
		s.apply(phpSite(t, name))
	}
	for name, change := range names {
		change(phpSite(t, name))
	}
	check := func() string {
		t.Helper()
		s.reset()
		got, err := s.checkSites(t.Context(), struct{}{}, nil)
		if err != nil || got.Sites == nil {
			t.Fatal(got, err)
		}
		if lines := s.lines(); len(lines) > 0 {
			t.Errorf("it is not cheap: %q", lines)
		}
		var all []string
		for _, site := range got.Sites {
			all = append(all, site.Domain.String()+": "+site.State)
			if (site.State == api.SiteRestoring) != strings.Contains(site.Text, "sudo systemctl start mariadb") {
				t.Errorf("%+v", site)
			}
		}
		slices.Sort(all)
		return strings.Join(all, ", ")
	}
	// What one reaches is only told if nothing about it is unfinished.
	reached := func() string {
		t.Helper()
		got, err := s.checkSites(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		for _, site := range got.Sites {
			if site.Network != nil {
				all = append(all, fmt.Sprintf("%s: %q", site.Domain, site.Network.Texts()))
			}
		}
		slices.Sort(all)
		return strings.Join(all, ", ")
	}
	record, err := specFile(allowing(phpSite(t, "files.test"), ports(t, "25"), nil))
	if err != nil {
		t.Fatal(err)
	}
	s.write(record.path, string(record.data))
	if got, want := reached(), `files.test: ["port 25 of this server"], fine.test: [], user.test: []`; got != want {
		t.Errorf("they reach %s, want %s", got, want)
	}
	const want = "cut.test: cut off, deleted.test: deletion, files.test: no files, fine.test: , record.test: incomplete, restore.test: restoring, unread.test: unknown, user.test: no user"
	if got := check(); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	// Somebody is at work on one, here or in another process.
	done := s.begin(domain(t, "files.test"))
	release, err := s.acquire(t.Context(), siteLock(domain(t, "deleted.test")))
	if err != nil {
		t.Fatal(err)
	}
	if got := check(); !strings.Contains(got, "files.test: busy") || !strings.Contains(got, "deleted.test: busy") {
		t.Errorf("meanwhile: %s", got)
	}
	done()
	release()
	end := s.beginDeletion(domain(t, "fine.test"))
	if got := check(); !strings.Contains(got, "fine.test: busy") {
		t.Errorf("before its deletion: %s", got)
	}
	end()
	if got := check(); got != want {
		t.Errorf("afterwards: %s", got)
	}
	empty := newServer(t)
	if got, err := empty.checkSites(t.Context(), struct{}{}, nil); err != nil || got.Sites == nil || len(got.Sites) > 0 {
		t.Errorf("without sites: %+v, %v", got, err)
	}
}
