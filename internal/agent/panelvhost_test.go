package agent

import (
	"net/netip"
	"regexp"
	"strings"
	"testing"
)

// Only the panel can be the default at port 443, and nginx takes the first server if none says so.
func TestNoSiteIsTheDefaultAtPort443(t *testing.T) {
	s := newServer(t)
	conf := s.read(nginxConf)
	name := regexp.MustCompile(`(?m)^        server_name _ "~(.+)";$`).FindStringSubmatch(conf)
	if name == nil {
		t.Fatalf("nobody takes the names that no site has:\n%s", conf)
	}
	for host, refused := range map[string]bool{
		"shop.example": true, "a": true, "1.2.3.4.example": true, "4.3.2.1.in-addr.arpa": true, "1a": true, "x[": true, "xn--p1ai": true,
		"203.0.113.7": false, "[2001:db8::7]": false, "[::1]": false,
	} {
		if regexp.MustCompile(name[1]).MatchString(host) != refused {
			t.Errorf("%s: want %v", host, refused)
		}
	}
	first, include := strings.Index(conf, "listen 443 ssl;"), strings.Index(conf, "include "+vhostDir)
	if first < 0 || include < first || strings.Contains(conf, "443 ssl default_server") {
		t.Errorf("the server for unknown names is not the first at port 443:\n%s", conf)
	}
	spec := phpSite(t, "a.test")
	s.apply(spec)
	if strings.Contains(s.read(vhostPath(spec.Domain)), "default_server") {
		t.Error("a site is the default")
	}
	panel := string(PanelVhostConf(PanelHost{}))
	if !strings.Contains(panel, "listen 443 ssl default_server;") || !strings.Contains(panel, "listen [::]:443 ssl default_server;") {
		t.Errorf("the panel does not answer at the address of the server:\n%s", panel)
	}
	// The catch-all has a name of its own, or nginx would take the panel for a second one of the same name.
	if strings.Contains(panel, "server_name") {
		t.Error("the panel without a domain has a name")
	}
}

// Only its domain is told to browsers, so the way in by the address stays.
func TestThePanelAsksForHTTPSAtItsDomain(t *testing.T) {
	if conf := string(PanelVhostConf(PanelHost{})); strings.Contains(conf, "add_header") || strings.Contains(conf, "hsts") {
		t.Errorf("without a domain:\n%s", conf)
	}
	tls, http, ok := strings.Cut(string(PanelVhostConf(PanelHost{Domain: domain(t, "panel.test")})), "listen 80;")
	name := regexp.MustCompile(`map \$host \$panel_hsts \{\n    default +"";\n    "~(.+)" "max-age=2592000";\n\}`).FindStringSubmatch(tls)
	if !ok || name == nil || !strings.Contains(tls, "add_header Strict-Transport-Security $panel_hsts always;") || strings.Contains(http, "add_header") {
		t.Fatalf("%s listen 80; %s", tls, http)
	}
	for host, want := range map[string]bool{"panel.test": true, "203.0.113.7": false, "[2001:db8::7]": false, "x.panel.test": false, "panelxtest": false} {
		if regexp.MustCompile(name[1]).MatchString(host) != want {
			t.Errorf("%s: want %v", host, want)
		}
	}
}

func TestOwnNetworks(t *testing.T) {
	own, err := ownNetworks()
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range own {
		if network.Contains(netip.MustParseAddr("127.0.0.1")) {
			return
		}
	}
	t.Errorf("%v lacks 127.0.0.1", own)
}
