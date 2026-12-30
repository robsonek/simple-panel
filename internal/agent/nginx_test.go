package agent

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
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
		s.write(nginxConf, strings.Replace(s.read(nginxConf), "$limited_site zone", "$server_name zone", 1))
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
	if changed, err := s.renewNginx(t.Context()); !changed || err != nil {
		t.Fatalf("%v, %v", changed, err)
	}
	if got := s.read(nginxConf); got != want {
		t.Errorf("configuration:\n%s", got)
	}
	if got := s.read(PanelVhost); got != string(PanelVhostConf(PanelHost{})) {
		t.Errorf("virtual host of the panel:\n%s", got)
	}
	if !slices.Equal(s.lines(), []string{test, reload}) {
		t.Errorf("ran %q", s.lines())
	}
	s.reset()
	if changed, err := s.renewNginx(t.Context()); changed || err != nil || len(s.lines()) > 0 {
		t.Errorf("again: %v, %v, %q", changed, err, s.lines())
	}

	// nginx is not started by this.
	outdate(s)
	delete(s.running, nginxService)
	if changed, err := s.renewNginx(t.Context()); !changed || err != nil || !slices.Equal(s.lines(), []string{test}) {
		t.Errorf("while nginx does not run: %v, %v, %q", changed, err, s.lines())
	}

	s.running[nginxService] = true
	outdate(s)
	before := s.snapshot()
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if changed, err := s.renewNginx(t.Context()); changed || err == nil || !maps.Equal(before, s.snapshot()) {
		t.Errorf("nginx refuses it: %v, %v", changed, err)
	}
}

// nginx refuses to reload if a zone that it has gets another key, while "nginx -t"
// finds nothing wrong. If this fails, give the zone a new name.
func TestZonesKeepTheirKeys(t *testing.T) {
	s := newServer(t)
	want := map[string]string{
		"site_requests": "$limited_site",
		"site_visitors": "$limited_visitor", "panel_rate": "$client_network", "panel_visitors": "$client_network",
		"site_passwords": "$password_visitor",
	}
	got := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^ *limit_(?:conn|req)_zone (\S+) zone=(\w+):`).FindAllStringSubmatch(s.read(nginxConf)+string(PanelVhostConf(PanelHost{})), -1) {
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
	s.write(PanelVhost, strings.Replace(string(PanelVhostConf(PanelHost{Domain: d})), "proxy_request_buffering", "# proxy_request_buffering", 1))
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
	if _, err := s.renewNginx(t.Context()); err == nil || !blocked() {
		t.Errorf("after an update that failed: %v", err)
	}
	delete(s.fail, "nginx -t")
	if changed, err := s.renewNginx(t.Context()); !changed || err != nil || blocked() {
		t.Errorf("after the update: %v, %v", changed, err)
	}
	if got := s.read(PanelVhost); got != string(PanelVhostConf(PanelHost{Domain: d})) {
		t.Errorf("virtual host of the panel:\n%s", got)
	}

	if s.write(PanelVhost, s.read(PanelVhost)+"# mine\n"); !blocked() {
		t.Error("a key can be uploaded through a virtual host that somebody has changed")
	}
	s.write(PanelVhost, string(PanelVhostConf(PanelHost{Domain: d})))

	// nginx may not have read the new file if the agent was killed in between.
	if err := s.mark(nginxMarker, markApply); err != nil {
		t.Fatal(err)
	}
	if !blocked() {
		t.Error("a key can be uploaded although the update was interrupted")
	}
}

// The virtual hosts of all sites and the main configuration change together, so that nginx reads them once. If it refuses
// that, they stay, and the sites follow one by one, see renewSites.
func TestNginxReadsTheHostsOfAnUpgradeOnce(t *testing.T) {
	plain, other, edited := staticSite(t, "plain.test"), staticSite(t, "other.test"), staticSite(t, "edited.test")
	s := installed(t, plain, other, edited)
	want := s.snapshot()
	s.outdate(nginxConf, vhostPath(plain.Domain), vhostPath(other.Domain), vhostPath(edited.Domain))
	s.write(vhostPath(edited.Domain), s.read(vhostPath(edited.Domain))+"# mine\n")
	before := s.snapshot()
	tests := 0
	s.before = func(line string) {
		if strings.Contains(line, "nginx -t") {
			if tests++; tests == 1 {
				s.fail["nginx -t"] = "nginx: [emerg] no"
			} else {
				delete(s.fail, "nginx -t")
			}
		}
	}
	if changed, err := s.renewNginx(t.Context()); !changed || err != nil || s.read(nginxConf) != want[nginxConf] || s.read(vhostPath(plain.Domain)) != before[vhostPath(plain.Domain)] {
		t.Errorf("nginx refuses all of them together: %v, %v", changed, err)
	}
	s.before = nil
	s.reset()
	if changed, err := s.renewNginx(t.Context()); !changed || err != nil {
		t.Fatalf("%v, %v", changed, err)
	}
	if lines := []string{"/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf", systemctl + " reload-or-restart nginx.service"}; !slices.Equal(s.lines(), lines) {
		t.Errorf("ran %q, want one change", s.lines())
	}
	for _, spec := range []api.SiteSpec{plain, other, edited} {
		if s.read(vhostPath(spec.Domain)) != want[vhostPath(spec.Domain)] || len(s.status(spec).Drift) > 0 {
			t.Errorf("%s: %q", spec.Domain, s.status(spec).Drift)
		}
	}
}

// nginx asks the name servers of the system, whatever its file has: none that it cannot reach, and nothing that is no address.
func TestARenewalWritesTheNameServersOfTheSystem(t *testing.T) {
	for resolv, want := range map[string]string{
		"nameserver 192.0.2.1\n":       "192.0.2.1",
		"nameserver 169.254.169.254\n": "", // that of systemd-resolved, which may never answer
		"nameserver ns.example.com\n":  "",
	} {
		s := newServer(t)
		s.running[nginxService] = true
		spec := proxySite(t, "name.test", "http://app.example.com")
		s.apply(spec)
		s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
		s.write(nginxConf, strings.Replace(s.read(nginxConf), "resolver 127.0.0.53;", "resolver ns.example.com 10.0.0.300;", 1))
		s.write("/etc/resolv.conf", resolv)
		var log strings.Builder
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		changed, err := s.renewNginx(t.Context())
		slog.SetDefault(previous)
		if !changed || err != nil {
			t.Fatalf("%v, %v", changed, err)
		}
		if conf := s.read(nginxConf); !strings.Contains(conf, "    resolver "+cmp.Or(want, "127.0.0.53")+";\n") {
			t.Errorf("want the name server %q:\n%s", want, conf)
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

// While /etc/resolv.conf is empty or gone, a renewal takes no name server away from nginx that works.
func TestNginxKeepsItsNameServersWhileThereAreNoOthers(t *testing.T) {
	const has = "    resolver 192.0.2.1 [2001:db8::53];\n"
	for name, tt := range map[string]struct{ line, want string }{
		"as it was":       {has, has},
		"with a name":     {"    resolver ns.example.com 192.0.2.1 10.0.0.300 169.254.169.254 [2001:db8::53] valid=30s;\n", has},
		"none at all":     {"", "    resolver 127.0.0.53;\n"},
		"nothing of that": {"    resolver ns.example.com;\n", "    resolver 127.0.0.53;\n"},
	} {
		for _, gone := range []bool{false, true} {
			s := newServer(t)
			s.running[nginxService] = true
			s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
			s.write(nginxConf, strings.Replace(s.read(nginxConf), "    resolver 127.0.0.53;\n", tt.line, 1))
			s.write("/etc/resolv.conf", "")
			if gone {
				if err := os.Remove(s.at("/etc/resolv.conf")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.renewNginx(t.Context()); err != nil {
				t.Fatal(err)
			}
			if conf := s.read(nginxConf); !strings.Contains(conf, tt.want) {
				t.Errorf("%s, gone %t: want %q:\n%s", name, gone, tt.want, conf)
			}
			if others, err := s.asksOthers(); err != nil || others {
				t.Errorf("%s, gone %t: still to be done: %t, %v", name, gone, others, err)
			}
			s.write("/etc/resolv.conf", "nameserver 192.0.2.7\n")
			if _, err := s.renewNginx(t.Context()); err != nil || !strings.Contains(s.read(nginxConf), "    resolver 192.0.2.7;\n") {
				t.Errorf("%s, gone %t: not the new one: %v", name, gone, err)
			}
		}
	}
}

// The owner enters other name servers, for example those that know an internal name. A target is checked with these, so nginx
// has to ask them before the site counts, and for the sites that are there soon afterwards.
func TestNginxAsksTheNameServersThatATargetIsCheckedWith(t *testing.T) {
	const before, after = "    resolver 127.0.0.53;\n", "    resolver 192.0.2.1 [2001:db8::53];\n"
	named, address := proxySite(t, "name.test", "http://app.example.com"), proxySite(t, "address.test", "http://127.0.0.1:3000")
	start := func() *server {
		s := newServer(t)
		s.running[nginxService] = true
		s.apply(address)
		s.write("/etc/resolv.conf", "nameserver 192.0.2.1\nnameserver 2001:db8::53\n")
		return s
	}
	asks := func(s *server, when, want string) {
		t.Helper()
		if conf := s.read(nginxConf); !strings.Contains(conf, want) {
			t.Errorf("%s: want %q:\n%s", when, want, conf)
		}
	}

	s := start()
	address.Aliases = []ident.Domain{domain(t, "www.address.test")}
	s.apply(address)
	asks(s, "a site that needs no name", before)
	seen := ""
	s.asNginx = func(context.Context, string) ([]netip.Addr, bool) {
		seen = s.read(nginxConf)
		return []netip.Addr{netip.MustParseAddr("192.0.2.80")}, true
	}
	s.write(portRange, "32768\t60999\n")
	inRange := proxySite(t, "name.test", "http://app.example.com:40000")
	s.apply(inRange)
	asks(s, "a site with a name", after)
	if !strings.Contains(seen, after) {
		t.Error("the target was looked up before nginx had the name servers")
	}
	s.apply(named)
	asks(s, "another target", after)

	// nginx refuses the file: it goes on with the one before, and the site is not there.
	s = start()
	s.breaks("nginx -t", "nginx: [emerg] no")
	if _, err := s.applySite(t.Context(), named, func(string) {}); err == nil {
		t.Error("the site was applied")
	}
	asks(s, "refused", before)
	if there, err := s.exists(specPath(named.Domain)); there || err != nil {
		t.Errorf("the site is there: %t, %v", there, err)
	}

	// Without any change of a site.
	s = start()
	release, err := s.acquire(t.Context(), changeLock)
	if err != nil {
		t.Fatal(err)
	}
	previous := followWait
	defer func() { followWait = previous }()
	followWait = time.Millisecond
	if err := s.followNameServers(t.Context()); err != nil {
		t.Error(err)
	}
	asks(s, "while somebody else changes the server", before)
	release()
	followWait = previous
	if err := s.followNameServers(t.Context()); err != nil {
		t.Error(err)
	}
	asks(s, "after a while", after)
	s.write("/etc/resolv.conf", "")
	if err := s.followNameServers(t.Context()); err != nil {
		t.Error(err)
	}
	asks(s, "a file that is empty for a moment", after)
	s.reset()
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\nnameserver 2001:db8::53\noptions edns0\n")
	if err := s.followNameServers(t.Context()); err != nil || len(s.lines()) > 0 {
		t.Errorf("nothing has changed: %v", err)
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

// Root breaks a file of the panel and restarts the server: nginx does not start until the agent has put the file right. One
// that somebody has stopped stays off.
func TestNginxStartsOnceItsFilesAreRight(t *testing.T) {
	for state, starts := range map[string]bool{"failed failed": true, "inactive dead": false} {
		s := installed(t)
		if info, err := os.Stat(s.at(customDir + "/all")); err != nil || !info.IsDir() {
			t.Errorf("there is no place for directives of the owner: %v", err)
		}
		s.outdate(nginxConf)
		delete(s.running, nginxService)
		s.states[nginxService] = state
		s.reset()
		if !s.RenewFiles(t.Context()) || s.running[nginxService] != starts {
			t.Errorf("%s: it runs: %t, ran %q", state, s.running[nginxService], s.lines())
		}
	}
}

// The directory for all sites stands beside those of the single ones, which have the name of a domain, also one such as app.conf.
func TestNoSiteHasTheNameOfTheDirectoryForAll(t *testing.T) {
	if domain, err := ident.ParseDomain("all"); err == nil {
		t.Errorf("%s is a domain", domain)
	}
	if conf := installed(t).read(nginxConf); !strings.Contains(conf, "include "+customDir+"/all/*.conf;") || strings.Contains(conf, "include "+customDir+"/*") {
		t.Errorf("nginx reads other files of the owner:\n%s", conf)
	}
}
