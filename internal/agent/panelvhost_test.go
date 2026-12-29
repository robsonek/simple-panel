package agent

import (
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

// Somebody whose DNS is not right yet, or not any more, has to get in at the address of the server. With a certificate that
// browsers trust, nothing answers there.
func TestThePanelAnswersAtTheAddressUntilItsDomainWorks(t *testing.T) {
	s := newTLS(t)
	s.write(SetupPath, `{"Domain": "panel.test", "Email": "admin@example.com", "Finished": true}`)
	data, err := SelfSigned([]string{"panel.test"}, nil, s.now())
	if err != nil {
		t.Fatal(err)
	}
	s.write(PanelCertificate, string(data))
	setup, err := s.panelSetup()
	if err != nil {
		t.Fatal(err)
	}
	s.writeAsPanel(PanelVhost, string(s.panelVhostFile(setup).data))
	atAddress := func(when string, want bool) {
		t.Helper()
		access, err := s.panelAccess()
		if err != nil {
			t.Fatal(err)
		}
		conf := s.read(PanelVhost)
		if strings.Contains(conf, "listen 443 ssl default_server;") != want || strings.Contains(conf, "[0-9a-f:.]") != want || access.AtAddress != want {
			t.Errorf("%s: at the address of the server: want %v, the page says %v\n%s", when, want, access.AtAddress, conf)
		}
		if !strings.Contains(conf, "server_name panel.test;") {
			t.Errorf("%s: not at its domain", when)
		}
	}
	atAddress("self-signed", true)

	s.records["panel.test"] = ownAddress
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if done, _, err := s.certifyPanel(t.Context(), func(string) {}); err == nil && done {
		t.Error("nginx refuses it, and it counts as done")
	}
	atAddress("a certificate that nginx refuses", true)
	delete(s.fail, "nginx -t")
	if done, message, err := s.certifyPanel(t.Context(), func(string) {}); err != nil || !done {
		t.Fatalf("%v %q %v", done, message, err)
	}
	atAddress("trusted", false)

	valid := s.loadCertificate(PanelCertificate)
	for name, change := range map[string]func(){
		"expired":         func() { s.time = valid.NotAfter.Add(time.Minute) },
		"another domain":  func() { s.write(SetupPath, strings.Replace(s.read(SetupPath), "panel.test", "other.test", 1)) },
		"no longer there": func() { os.Remove(s.at(PanelCertificate)) },
	} {
		now, record, certificate := s.time, s.read(SetupPath), s.read(PanelCertificate)
		change()
		setup, err := s.panelSetup()
		if err != nil {
			t.Fatal(err)
		}
		if conf := string(s.panelVhostFile(setup).data); !strings.Contains(conf, "listen 443 ssl default_server;") {
			t.Errorf("%s: nobody gets in at the address of the server", name)
		}
		s.time = now
		s.write(SetupPath, record)
		s.write(PanelCertificate, certificate)
	}
}

// Only the panel can be the default at port 443, and nginx takes the first server if none says so.
func TestNoSiteIsTheDefaultAtPort443(t *testing.T) {
	s := newServer(t)
	conf := s.read(nginxConf)
	first, include := strings.Index(conf, "listen 443 ssl;"), strings.Index(conf, "include "+vhostDir)
	if first < 0 || include < first || strings.Contains(conf, "443 ssl default_server") {
		t.Errorf("the server for unknown names is not the first at port 443:\n%s", conf)
	}
	spec := phpSite(t, "a.test")
	s.apply(spec)
	if strings.Contains(s.read(vhostPath(spec.Domain)), "default_server") {
		t.Error("a site is the default")
	}
	// The catch-all has a name of its own, or nginx would take the panel for a second one of the same name.
	if strings.Contains(string(PanelVhostConf(PanelHost{})), "server_name") {
		t.Error("the panel without a domain has a name")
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
