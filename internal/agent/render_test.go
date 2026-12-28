package agent

import (
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func TestVhostGolden(t *testing.T) {
	general := phpSite(t, "general.test")
	general.Aliases = []ident.Domain{domain(t, "www.general.test"), domain(t, "żółw.pl")}
	wordpress := phpSite(t, "wordpress.test")
	wordpress.PHP.Preset = api.PresetWordPress
	wordpress.PublicDir = ident.PublicDir{}
	laravel := phpSite(t, "laravel.test")
	laravel.PHP.Preset = api.PresetLaravel
	anyCertificate := proxySite(t, "proxy.test", "https://192.0.2.1:8443")
	anyCertificate.AnyCertificate = true
	disabled := phpSite(t, "disabled.test")
	disabled.Enabled = false

	for name, spec := range map[string]api.SiteSpec{
		"php-general":   general,
		"php-wordpress": wordpress,
		"php-laravel":   laravel,
		"static":        staticSite(t, "static.test"),
		"proxy":         proxySite(t, "proxy.test", "http://127.0.0.1:3000"),
		"proxy-name":    proxySite(t, "proxy.test", "https://app.example.com"),
		"proxy-any":     anyCertificate,
		"disabled":      disabled,
	} {
		conf := vhostFile(spec, certificateUse{path: certificatePath(spec.Domain)})
		golden(t, "vhost-"+name+".conf", conf.data)
		if want := "/etc/simple-panel/nginx/sites/" + spec.Domain.String() + ".conf"; conf.path != want {
			t.Errorf("%s: path %s, want %s", name, conf.path, want)
		}
		if !strings.Contains(string(conf.data), "location ^~ /.well-known/acme-challenge/ {\n        root /var/lib/simple-panel/acme;") {
			t.Errorf("%s: no place for ACME challenges", name)
		}
		if spec.Enabled && !strings.Contains(string(conf.data), `location ~ /\.(?!well-known(?:/|$)) {`) {
			t.Errorf("%s: hidden files are not blocked", name)
		}
	}
}

func TestProxyTargetsThatNeedNoLookup(t *testing.T) {
	for target, byName := range map[string]bool{
		"http://localhost:3000":     false,
		"http://127.0.0.1":          false,
		"http://[2001:db8::1]:8080": false,
		"http://localhost.example":  true,
		"https://app.example.com":   true,
	} {
		conf := string(vhostFile(proxySite(t, "a.test", target), certificateUse{}).data)
		if got := strings.Contains(conf, "proxy_pass $proxy_target;"); got != byName {
			t.Errorf("%s: looked up while running = %v, want %v", target, got, byName)
		}
	}
}

func TestFPMGolden(t *testing.T) {
	pool, service, socket := fpmFiles(phpSite(t, "general.test"), 20001, ownMail{})
	golden(t, "fpm.conf", pool.data)
	golden(t, "fpm.service", service.data)
	golden(t, "fpm.socket", socket.data)
	if pool.mode != 0o640 || pool.uid != 0 || pool.gid != 20001 {
		t.Errorf("the pool file is %o %d:%d, want one that only root writes and the site reads", pool.mode, pool.uid, pool.gid)
	}
}

func TestNginxBaseGolden(t *testing.T) {
	s := newServer(t)
	golden(t, "nginx.conf", []byte(s.read(nginxConf)))
	golden(t, "nginx.service.conf", []byte(s.read(nginxDropIn)))
}

func TestResolvers(t *testing.T) {
	s := newServer(t)
	s.write("/etc/resolv.conf", "# x\nnameserver 192.0.2.1\nsearch example.com\nnameserver 2001:db8::53\nnameserver fe80::1%eth0\nnameserver 169.254.169.254\nnameserver fd00:ec2::254\nnameserver\n")
	got, err := s.resolvers()
	if want := "192.0.2.1 [2001:db8::53]"; err != nil || strings.Join(got, " ") != want {
		t.Errorf("resolvers = %q, %v, want %q", got, err, want)
	}
}

func TestVhostWithRedirectGolden(t *testing.T) {
	spec := staticSite(t, "static.test")
	use := certificateUse{path: letsencryptPath(spec.Domain), redirect: true}
	golden(t, "vhost-redirect.conf", vhostFile(spec, use).data)
	// A disabled site answers with 503 everywhere.
	spec.Enabled = false
	if conf := string(vhostFile(spec, use).data); strings.Contains(conf, "301") {
		t.Errorf("a disabled site redirects:\n%s", conf)
	}
}
