package agent

import (
	"errors"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

func TestEnsureNginxBase(t *testing.T) {
	s := newServer(t) // has called it once
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if lines := s.lines(); len(lines) > 0 {
		t.Errorf("a second call ran %q", lines)
	}

	// Another main configuration needs a reload, another unit a restart.
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\n")
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	test := "/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf"
	if want := []string{test, systemctl + " reload-or-restart nginx.service", systemctl + " enable nginx.service"}; !slices.Equal(s.lines(), want) {
		t.Errorf("ran %q, want %q", s.lines(), want)
	}
	s.reset()
	if err := os.Remove(s.at(nginxDropIn)); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{test, systemctl + " daemon-reload", systemctl + " restart nginx.service", systemctl + " enable nginx.service"}; !slices.Equal(s.lines(), want) {
		t.Errorf("ran %q, want %q", s.lines(), want)
	}
}

func TestEnsureNginxBaseRollsBack(t *testing.T) {
	s := newServer(t)
	before := s.snapshot()
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\n")
	s.fail["nginx -t"] = "nginx: [emerg] no"
	err := s.ensureNginxBase(t.Context(), nil)
	var reported *rpc.Error
	if !errors.As(err, &reported) || !strings.Contains(reported.Message, "[emerg] no") {
		t.Errorf("error = %v", err)
	}
	if lines := s.lines(); !maps.Equal(before, s.snapshot()) || len(lines) != 2 || lines[1] != systemctl+" reload-or-restart nginx.service" {
		t.Errorf("not rolled back, or something else ran: %q", s.lines())
	}
}

func TestEnsureNginxBaseNeedsNginx(t *testing.T) {
	s := newServer(t)
	if err := os.Remove(s.at(nginxProgram)); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureNginxBase(t.Context(), nil); err == nil {
		t.Error("no error")
	}
}

func TestEnsureNginxBaseReloadsAgainAfterAFailure(t *testing.T) {
	s := newServer(t)
	old := s.read(nginxConf)
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\n")
	reloads := 0
	s.before = func(line string) {
		if strings.Contains(line, "reload-or-restart") {
			delete(s.fail, "reload-or-restart")
			if reloads++; reloads == 1 {
				s.fail["reload-or-restart"] = "Job failed"
			} else if s.read(nginxConf) != old {
				t.Error("the second reload does not find the previous file")
			}
		}
	}
	if err := s.ensureNginxBase(t.Context(), nil); err == nil {
		t.Error("no error")
	}
	if reloads != 2 {
		t.Errorf("%d reloads, want 2", reloads)
	}
}

// A new version of the panel may bring another configuration.
func TestUpdateNginxBaseAfterAnUpgrade(t *testing.T) {
	outdate := func(s *server) {
		s.writeAsPanel(nginxConf, strings.Replace(s.read(nginxConf), "$limited_site zone", "$server_name zone", 1))
	}
	test, reload := "/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf", systemctl+" reload-or-restart nginx.service"

	s := newServer(t)
	want := s.read(nginxConf)
	s.running[nginxService] = true
	outdate(s)
	if done := s.RenewFiles(t.Context()); !done || len(s.lines()) > 0 || s.read(nginxConf) == want {
		t.Errorf("before the end of the setup: %v, %q", done, s.lines())
	}
	s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
	// The name servers are not part of the version: at the start of the system they
	// may not be known yet.
	s.write("/etc/resolv.conf", "")
	if changed, err := s.renewNginx(gently(t.Context())); !changed || err != nil {
		t.Fatalf("%v, %v", changed, err)
	}
	if got := s.read(nginxConf); got != want {
		t.Errorf("configuration:\n%s", got)
	}
	if got := s.read(PanelVhost); got != string(PanelVhostConf(ident.Domain{})) {
		t.Errorf("virtual host of the panel:\n%s", got)
	}
	if !slices.Equal(s.lines(), []string{test, reload}) {
		t.Errorf("ran %q", s.lines())
	}
	s.reset()
	if changed, err := s.renewNginx(gently(t.Context())); changed || err != nil || len(s.lines()) > 0 {
		t.Errorf("again: %v, %v, %q", changed, err, s.lines())
	}

	// nginx is not started by this.
	outdate(s)
	delete(s.running, nginxService)
	if changed, err := s.renewNginx(gently(t.Context())); !changed || err != nil || !slices.Equal(s.lines(), []string{test}) {
		t.Errorf("while nginx does not run: %v, %v, %q", changed, err, s.lines())
	}

	s.running[nginxService] = true
	outdate(s)
	before := s.snapshot()
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if changed, err := s.renewNginx(gently(t.Context())); changed || err == nil || !maps.Equal(before, s.snapshot()) {
		t.Errorf("nginx refuses it: %v, %v", changed, err)
	}
}

// nginx refuses to reload if a zone that it has gets another key, while "nginx -t"
// finds nothing wrong. If this fails, give the zone a new name.
func TestZonesKeepTheirKeys(t *testing.T) {
	s := newServer(t)
	want := map[string]string{
		"sites": "$server_name", "visitors": "$client_network", "site_requests": "$limited_site",
		"site_visitors": "$limited_visitor", "panel_rate": "$client_network", "panel_visitors": "$client_network",
		"site_passwords": "$password_visitor",
	}
	got := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^ *limit_(?:conn|req)_zone (\S+) zone=(\w+):`).FindAllStringSubmatch(s.read(nginxConf)+string(PanelVhostConf(ident.Domain{})), -1) {
		got[m[2]] = m[1]
	}
	if !maps.Equal(got, want) {
		t.Errorf("keys by zone: %v, want %v", got, want)
	}
}

// The virtual host that the panel had before there were uploads lets nginx write a
// private key to a temporary file.
func TestUploadsWaitForTheVirtualHostOfThePanel(t *testing.T) {
	s := newServer(t)
	s.running[nginxService] = true
	d := domain(t, "panel.example")
	s.write(SetupPath, `{"Domain": "panel.example", "Email": "a@example.com", "Finished": true}`)
	s.writeAsPanel(PanelVhost, strings.Replace(string(PanelVhostConf(d)), "client_body_buffer_size", "# client_body_buffer_size", 1))
	site := staticSite(t, "a.test")
	s.apply(site)
	blocked := func() bool {
		t.Helper()
		state, err := s.tlsStatus(t.Context(), api.SiteRef{Domain: site.Domain}, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.uploadTLS(t.Context(), api.TLSUpload{Domain: site.Domain, Certificate: "x", Key: "x"}, func(string) {})
		var reported *rpc.Error
		if refused := errors.As(err, &reported) && reported.Code == rpc.CodeConflict; refused != (state.UploadsBlocked != "") || refused && reported.Message != state.UploadsBlocked {
			t.Errorf("status says %q, an upload gives %v", state.UploadsBlocked, err)
		}
		return state.UploadsBlocked != ""
	}
	if !blocked() {
		t.Error("a key can be uploaded through the old virtual host")
	}

	s.fail["nginx -t"] = "nginx: [emerg] no"
	if _, err := s.renewNginx(gently(t.Context())); err == nil || !blocked() {
		t.Errorf("after an update that failed: %v", err)
	}
	delete(s.fail, "nginx -t")
	if changed, err := s.renewNginx(gently(t.Context())); !changed || err != nil || blocked() {
		t.Errorf("after the update: %v, %v", changed, err)
	}
	if got := s.read(PanelVhost); got != string(PanelVhostConf(d)) {
		t.Errorf("virtual host of the panel:\n%s", got)
	}

	s.write(PanelVhost, s.read(PanelVhost)+"# mine\n")
	if state, err := s.tlsStatus(t.Context(), api.SiteRef{Domain: site.Domain}, nil); err != nil || !strings.Contains(state.UploadsBlocked, "Somebody has changed") {
		t.Errorf("changed by hand: %q, %v", state.UploadsBlocked, err)
	}
	s.write(PanelVhost, string(PanelVhostConf(d)))

	// nginx may not have read the new file if the agent was killed in between.
	if err := s.mark(nginxMarker, markApply); err != nil {
		t.Fatal(err)
	}
	if !blocked() {
		t.Error("a key can be uploaded although the update was interrupted")
	}
}

// The virtual hosts that an earlier version wrote count their requests in the zone
// of that version. If they stayed, every site would seem to be changed by hand, and
// the agent would no longer correct how it uses its certificate.
func TestUpdateBringsTheSitesUpToDate(t *testing.T) {
	const old = "    limit_conn sites 1000;\n"
	current := strings.TrimPrefix(string(newLimit), "\n")
	s := newServer(t)
	s.running[nginxService] = true
	plain, edited, limited, both := staticSite(t, "plain.test"), staticSite(t, "edited.test"), staticSite(t, "limited.test"), staticSite(t, "both.test")
	for _, spec := range []api.SiteSpec{plain, edited, limited, both} {
		s.apply(spec)
	}
	s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
	s.write(PanelVhost, string(PanelVhostConf(ident.Domain{})))
	s.write(ptraceScope, "0\n")
	want := s.snapshot()
	outdate := func(spec api.SiteSpec, line, more string) {
		t.Helper()
		path := vhostPath(spec.Domain)
		conf := strings.Replace(s.read(path), current, line, 1)
		if conf == s.read(path) {
			t.Fatalf("%s has no such line", path)
		}
		// Before there were records, as the version then wrote it.
		if err := os.Remove(s.at(writtenPath(path))); err != nil {
			t.Fatal(err)
		}
		s.write(path, conf+more)
	}
	outdate(plain, old, "")
	// Between two versions there was also a limit for a visitor, in a zone of another name.
	outdate(both, old+visitorComment+"    limit_conn visitors 400;\n", "")
	outdate(edited, old, "# mine\n")
	outdate(limited, "    limit_conn sites 50;\n", "") // a limit of the administrator
	before := s.snapshot()

	s.reset()
	s.fail["nginx -t"] = "nginx: [emerg] no"
	// Then the sites follow one by one, see renewSites.
	if changed, err := s.renewNginx(gently(t.Context())); changed || err != nil || !maps.Equal(before, s.snapshot()) {
		t.Errorf("nginx refuses it: %v, %v", changed, err)
	}
	delete(s.fail, "nginx -t")
	s.reset()
	if changed, err := s.renewNginx(gently(t.Context())); !changed || err != nil {
		t.Fatalf("%v, %v", changed, err)
	}
	test, reload := "/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf", systemctl+" reload-or-restart nginx.service"
	if !slices.Equal(s.lines(), []string{test, reload}) {
		t.Errorf("ran %q, want one change", s.lines())
	}
	if err := s.hardenKernel(gently(t.Context())); err != nil || s.read(ptraceScope) != "1\n" {
		t.Errorf("ptrace_scope is %q after a start of the agent: %v", s.read(ptraceScope), err)
	}

	for _, spec := range []api.SiteSpec{plain, both} {
		if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("state of the untouched site %s: %+v", spec.Domain, state)
		}
	}
	if use, ok := s.usedCertificate(plain); !ok || use != s.chooseCertificate(plain) {
		t.Errorf("used certificate %+v, %v", use, ok)
	}
	if got := s.read(vhostPath(edited.Domain)); got != want[vhostPath(edited.Domain)]+"# mine\n" {
		t.Errorf("the edited file:\n%s", got)
	}
	if len(s.status(edited).Drift) == 0 {
		t.Error("the edited file does not count as changed any more")
	}
	if got := s.read(vhostPath(limited.Domain)); got != before[vhostPath(limited.Domain)] {
		t.Errorf("the file with another limit:\n%s", got)
	}
	s.reset()
	if changed, err := s.renewNginx(gently(t.Context())); changed || err != nil || len(s.lines()) > 0 {
		t.Errorf("again: %v, %v, %q", changed, err, s.lines())
	}
}

// Every guess of the password of a site costs nginx a hash. Sites that had a password before
// there was a limit get it as well, and no others.
func TestUpdateLimitsGuessesAtProtectedSites(t *testing.T) {
	const limit = "    limit_req zone=site_passwords burst=1200 delay=200;\n"
	s := newServer(t)
	s.running[nginxService] = true
	plain, protected, edited, commented := staticSite(t, "plain.test"), staticSite(t, "protected.test"), staticSite(t, "edited.test"), staticSite(t, "commented.test")
	for _, spec := range []*api.SiteSpec{&protected, &edited, &commented} {
		spec.Access.BasicAuth = &api.BasicAuth{User: "ola", Hash: someHash}
	}
	for _, spec := range []api.SiteSpec{plain, protected, edited, commented} {
		s.apply(spec)
		if got := strings.Contains(s.read(vhostPath(spec.Domain)), limit); got != (spec.Access.BasicAuth != nil) {
			t.Errorf("%s has a limit for passwords: %v", spec.Domain, got)
		}
	}
	s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
	s.write(PanelVhost, string(PanelVhostConf(ident.Domain{})))
	want := s.snapshot()

	// An earlier version, whose main configuration has no such zone either.
	earlier := func(spec api.SiteSpec) string {
		conf := s.read(vhostPath(spec.Domain))
		before, rest, ok := strings.Cut(conf, passwordComment+limit)
		if !ok {
			t.Fatalf("no limit in\n%s", conf)
		}
		return before + rest
	}
	s.write(vhostPath(protected.Domain), earlier(protected))
	s.write(vhostPath(edited.Domain), strings.Replace(earlier(edited), "auth_basic \"Password required\"", "auth_basic \"Only for Ola\"", 1)+"# mine\n")
	s.write(vhostPath(commented.Domain), strings.Replace(s.read(vhostPath(commented.Domain)), limit, "    # limit_req zone=site_passwords burst=1200 delay=200;\n", 1))
	kept := s.read(vhostPath(commented.Domain))
	conf := s.read(nginxConf)
	i, j := strings.Index(conf, "    # Requests with a password."), strings.Index(conf, "    limit_req_status 429;\n\n")
	if i < 0 || j < i {
		t.Fatalf("no zone in\n%s", conf)
	}
	s.write(nginxConf, conf[:i]+conf[j+len("    limit_req_status 429;\n\n"):])
	if err := os.RemoveAll(s.at(writtenDir)); err != nil { // it had no records
		t.Fatal(err)
	}

	if changed, err := s.renewNginx(gently(t.Context())); !changed || err != nil {
		t.Fatalf("%v, %v", changed, err)
	}
	for _, path := range []string{nginxConf, vhostPath(plain.Domain), vhostPath(protected.Domain)} {
		if got := s.read(path); got != want[path] {
			t.Errorf("%s:\n%s", path, got)
		}
	}
	if drift := s.status(protected).Drift; len(drift) > 0 {
		t.Errorf("the site seems to be changed by hand: %q", drift)
	}
	if got := s.read(vhostPath(edited.Domain)); strings.Count(got, limit) != 1 || !strings.Contains(got, "Only for Ola") || !strings.HasSuffix(got, "# mine\n") {
		t.Errorf("the edited file:\n%s", got)
	}
	if got := s.read(vhostPath(commented.Domain)); got != kept {
		t.Errorf("somebody has turned the limit off, but:\n%s", got)
	}
	s.reset()
	if changed, err := s.renewNginx(gently(t.Context())); changed || err != nil || len(s.lines()) > 0 {
		t.Errorf("again: %v, %v, %q", changed, err, s.lines())
	}
}

// Earlier versions gave nginx link-local name servers, which it cannot use now.
func TestUpdateReplacesNameServersThatAreOutOfReach(t *testing.T) {
	for resolv, want := range map[string]string{
		"nameserver 192.0.2.1\n":       "192.0.2.1",
		"nameserver 169.254.169.254\n": "",
	} {
		s := newServer(t)
		s.running[nginxService] = true
		spec := proxySite(t, "name.test", "http://app.example.com")
		s.apply(spec)
		s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
		s.writeAsPanel(nginxConf, strings.Replace(s.read(nginxConf), "resolver 127.0.0.53;", "resolver 169.254.169.254;", 1))
		s.write("/etc/resolv.conf", resolv)
		var log strings.Builder
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		changed, err := s.renewNginx(gently(t.Context()))
		slog.SetDefault(previous)
		if !changed || err != nil {
			t.Fatalf("%v, %v", changed, err)
		}
		if got := strings.Join(presentResolvers([]byte(s.read(nginxConf))), " "); got != want {
			t.Errorf("name servers %q, want %q", got, want)
		}
		lost := want == ""
		if got := strings.Contains(log.String(), "level=ERROR") && strings.Contains(log.String(), "name.test"); got != lost {
			t.Errorf("logged %q", log.String())
		}
		if got := s.status(spec).Attention != ""; got != lost {
			t.Errorf("attention %q", s.status(spec).Attention)
		}
	}
}

// Directives of the owner are read at the next reload, which may be the next start of the
// server. Then nothing answers any more, so somebody has to say it before.
func TestStatusWarnsBeforeNginxCannotStart(t *testing.T) {
	s := newServer(t)
	s.running[nginxService] = true
	spec := staticSite(t, "a.test")
	s.apply(spec)
	if state := s.status(spec); len(state.Warnings) > 0 {
		t.Errorf("warnings %q", state.Warnings)
	}
	s.fail["nginx -t"] = `nginx: [emerg] unknown directive "x" in /etc/nginx/simple-panel.d/a.test/x.conf:1`
	state := s.status(spec)
	if len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "a.test/x.conf:1. It goes on") || state.Attention != "" || len(state.Drift) > 0 {
		t.Errorf("%+v", state)
	}

	// While somebody else changes the files, they may not fit together for a moment.
	old := statusTest
	statusTest = 100 * time.Millisecond
	defer func() { statusTest = old }()
	release, err := s.acquire(t.Context(), changeLock)
	if err != nil {
		t.Fatal(err)
	}
	if state := s.status(spec); len(state.Warnings) > 0 {
		t.Errorf("during a change: %q", state.Warnings)
	}
	release()
	// One that does not end says nothing.
	delete(s.fail, "nginx -t")
	s.hang = func(line string) bool { return strings.Contains(line, "nginx -t") }
	if state := s.status(spec); len(state.Warnings) > 0 {
		t.Errorf("without an answer: %q", state.Warnings)
	}
	s.hang = nil

	s.running[nginxService] = false
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if state := s.status(spec); len(state.Warnings) > 0 || !strings.Contains(state.Attention, "nginx does not run") {
		t.Errorf("without nginx: %+v", state)
	}
}
