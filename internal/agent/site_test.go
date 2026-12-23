package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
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
		}, "250"},
		"51 aliases": {func(s *api.SiteSpec) {
			for i := range 51 {
				s.Aliases = append(s.Aliases, domain(t, fmt.Sprintf("x%d.a.test", i)))
			}
		}, "50 aliases"},
		"domain as alias":       {func(s *api.SiteSpec) { s.Aliases = []ident.Domain{s.Domain} }, "twice"},
		"alias twice":           {func(s *api.SiteSpec) { s.Aliases = []ident.Domain{domain(t, "x.test"), domain(t, "X.test.")} }, "twice"},
		"no kind":               {func(s *api.SiteSpec) { s.Kind = "" }, "must be php, static or proxy"},
		"unknown kind":          {func(s *api.SiteSpec) { s.Kind = "node" }, "must be php, static or proxy"},
		"php without section":   {func(s *api.SiteSpec) { s.PHP = nil }, "PHP settings"},
		"static with php":       {func(s *api.SiteSpec) { s.Kind = api.KindStatic }, "PHP settings"},
		"php with proxy":        {func(s *api.SiteSpec) { s.Proxy = proxy }, "proxy target"},
		"proxy without section": {func(s *api.SiteSpec) { s.Kind, s.PHP = api.KindProxy, nil }, "proxy target"},
		"panel directory": {func(s *api.SiteSpec) {
			s.PublicDir, _ = ident.ParsePublicDir(".sp/sessions")
		}, ".sp"},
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
	spec := phpSite(t, strings.Repeat("a23456789.", 24)+"a2345678.a")
	if n := len(spec.Domain.String()); n != 250 {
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
		"/usr/sbin/useradd --uid 20000 --gid 20000 --no-user-group --home-dir /var/www/a.test --no-create-home --shell /usr/sbin/nologin --key SUB_UID_COUNT=0 --key SUB_GID_COUNT=0 " + user,
		"/usr/bin/simple-panel fsop mkdir-all /var/www/a.test .sp/sessions 0700",
		"/usr/bin/simple-panel fsop mkdir-all /var/www/a.test .sp/tmp 0700",
		"/usr/bin/simple-panel fsop mkdir-all /var/www/a.test public 0755",
		"/usr/sbin/php-fpm8.3 --test --fpm-config /etc/simple-panel/fpm/" + user + ".conf",
		"/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf",
		"/usr/bin/systemctl mask --now php8.3-fpm.service",
		"/usr/bin/systemctl daemon-reload",
		"/usr/bin/systemctl stop sp-fpm-" + user + ".service sp-fpm-" + user + ".socket",
		"/usr/bin/systemctl enable sp-fpm-" + user + ".service",
		"/usr/bin/systemctl start sp-fpm-" + user + ".service",
		"/usr/bin/systemctl reload-or-restart nginx.service",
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
	unit := "sp-fpm-" + spec.User.String()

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
	step("PHP was stopped", func() { delete(s.running, unit+".service") }, "start "+unit+".service")
	step("a vhost was edited", func() { s.write(vhostPath(spec.Domain), "edited") }, reloadNginx)
	step("the certificate is gone", func() {
		if err := os.Remove(s.at(certificatePath(spec.Domain))); err != nil {
			t.Fatal(err)
		}
	}, reloadNginx)
	step("disabled", func() { spec.Enabled = false }, reloadNginx,
		"stop "+unit+".socket "+unit+".service", "disable "+unit+".service", "daemon-reload")
	step("still disabled", func() {})
	step("enabled", func() { spec.Enabled = true }, "daemon-reload", "stop "+unit+".service "+unit+".socket",
		"enable "+unit+".service", "start "+unit+".service", reloadNginx)
	step("static", func() { spec.Kind, spec.PHP = api.KindStatic, nil }, reloadNginx,
		"stop "+unit+".socket "+unit+".service", "disable "+unit+".service", "daemon-reload")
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
			for _, line := range s.lines() {
				if strings.HasPrefix(line, systemctl) {
					t.Errorf("a service was changed: %s", line)
				}
			}
			if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
				t.Errorf("status = %+v", state)
			}

			// A new site leaves nothing behind either, except for its user.
			fresh := phpSite(t, "fresh.test")
			fresh.PHP.Version = changed.PHP.Version
			if _, err := s.applySite(t.Context(), fresh, func(string) {}); err == nil {
				t.Error("no error for a new site")
			}
			if after := s.snapshot(); !maps.Equal(before, after) {
				t.Errorf("files differ after the rollback of a new site: %v", after)
			}
			clear(s.fail)
			s.apply(fresh)
		})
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
	s.fail["start "+unit] = "Job failed"
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
		t.Fatal("no error")
	}
	if !maps.Equal(before, s.snapshot()) {
		t.Errorf("files differ after the rollback: %v", s.snapshot())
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
		if state := s.status(spec); state.Attention == "" {
			t.Errorf("before %s: nothing tells about the interruption: %+v", at, state)
		}
		s.reset()
		s.apply(spec)
		if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("before %s: status after the second attempt = %+v", at, state)
		}
		// Whatever the first attempt has done, nginx must know the site now.
		if !slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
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
	if state := s.status(spec); !strings.Contains(state.Attention, "interrupted") {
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
	if state := s.status(spec); !strings.Contains(state.Attention, "interrupted") {
		t.Errorf("status after a failed attempt = %+v", state)
	}
	// The files are right, but PHP-FPM has not read them.
	s.reset()
	s.apply(spec)
	if want := systemctl + " restart sp-fpm-" + spec.User.String() + ".service"; !slices.Contains(s.lines(), want) &&
		!slices.Contains(s.lines(), strings.Replace(want, "restart", "start", 1)) {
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
		if state := s.status(spec); state.Exists || state.Attention != "" {
			t.Errorf("%s: status = %+v", at, state)
		}
		if state := s.status(other); !state.Exists || len(state.Drift) > 0 {
			t.Errorf("%s: status of the other site = %+v", at, state)
		}
	}
	fresh()
	interrupt(t, s, func() error { return s.delete(spec) }, func(at string) {
		if state := s.status(spec); !strings.Contains(state.Attention, "deletion was interrupted") {
			t.Errorf("before %s: status = %+v", at, state)
		}
		checkRefused(t, s, "apply during a deletion", spec, rpc.CodeConflict, "delete it again")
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
	if len(s.lines()) != 1 {
		t.Errorf("the deletion went on: %q", s.lines())
	}
	if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention == "" {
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

func TestListPHP(t *testing.T) {
	s := newServer(t)
	s.write("/usr/sbin/php-fpm9.9", "") // not a version the panel supports
	list, err := s.listPHP(t.Context(), struct{}{}, nil)
	if err != nil || fmt.Sprint(list.Versions) != "[8.3 8.5]" {
		t.Errorf("listPHP = %v, %v", list.Versions, err)
	}
}
