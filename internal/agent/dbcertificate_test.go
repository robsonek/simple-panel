package agent

import (
	"crypto/x509"
	"encoding/pem"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// certificateOf returns the certificate on the tab, "" for none, and makes sure that a program that knows only it accepts this server.
func (s *server) certificateOf(host string) string {
	s.t.Helper()
	list, err := s.listDatabases(s.t.Context(), api.SiteRef{Domain: domain(s.t, "a.test")}, quiet)
	if err != nil || list.Silent {
		s.t.Fatalf("%+v, %v", list, err)
	}
	if list.Certificate == "" {
		return ""
	}
	block, rest := pem.Decode([]byte(list.Certificate))
	if block == nil || block.Type != "CERTIFICATE" || len(rest) > 0 || strings.Contains(list.Certificate, "KEY") {
		s.t.Fatalf("this is no certificate alone: %q", list.Certificate)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		s.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: host, CurrentTime: s.now()}); err != nil {
		s.t.Errorf("for %s: %v", host, err)
	}
	return list.Certificate
}

func TestTheCertificateOfMariaDBStays(t *testing.T) {
	s, m := remoteServer(t)
	if _, err := os.Stat(s.at(mariadbCertificate)); !os.IsNotExist(err) || strings.Contains(s.read(MariaDBConf), "ssl_") {
		t.Errorf("without direct access: %v", err)
	}
	s.mustOpen("shop", "203.0.113.9")
	first := s.certificateOf("198.51.100.7")
	if first == "" || m.starts != 1 {
		t.Fatalf("%q after %d starts", first, m.starts)
	}
	if info, err := os.Stat(s.at(mariadbCertificate)); err != nil || info.Mode() != 0o640 {
		t.Errorf("%v, %v", info, err)
	}
	m.start()
	if s.certificateOf("198.51.100.7") != first {
		t.Error("another one after a restart")
	}
	s.mustDo(s.openTo("shop", false))
	m.start()
	if m.certified || m.bound != "127.0.0.1" {
		t.Error("closed, it does not go without")
	}
	s.mustDo(s.openTo("shop", false, "203.0.113.9"))
	if s.certificateOf("198.51.100.7") != first {
		t.Error("another one after it was off")
	}

	// Long before it ends there is a new one, and no restart.
	starts, now := m.starts, s.now()
	s.now = func() time.Time { return now.Add(certificateLife - 29*24*time.Hour) }
	m.refusesSSL = true
	s.mustDo(s.renewMariaDB(t.Context()))
	if got := s.certificateOf("198.51.100.7"); got != "" {
		t.Error("the tab has one that MariaDB does not show")
	}
	m.refusesSSL = false
	s.mustDo(s.renewMariaDB(t.Context()))
	second := s.certificateOf("198.51.100.7")
	if second == "" || second == first || m.starts != starts {
		t.Errorf("renewed: %q after %d starts more", second, m.starts-starts)
	}

	// The programs connect to the domain of the panel, once it has one.
	s.write(SetupPath, `{"Finished": true, "Domain": "panel.example.com"}`)
	s.mustDo(s.renewMariaDB(t.Context()))
	third := s.certificateOf("panel.example.com")
	if third == second || s.certificateOf("198.51.100.7") != third || m.starts != starts {
		t.Error("the domain of the panel is not in it")
	}
	s.reset()
	s.mustDo(s.renewMariaDB(t.Context()))
	if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "systemctl") || s.certificateOf("panel.example.com") != third {
		t.Errorf("a look that finds all in order: %s", lines)
	}
}

// A server on which a database was opened with version 0.8.0 goes on with the certificate that MariaDB has made, until it starts again.
func TestTheCertificateWaitsForTheNextStart(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	s.mustRemove(mariadbCertificate)
	s.write(MariaDBConf, strings.Replace(s.read(MariaDBConf), mariadbCertified, "", 1))
	m.start()
	starts, shows := m.starts, m.shows
	s.mustDo(s.renewMariaDB(t.Context()))
	if s.certificateOf("198.51.100.7") != "" || m.starts != starts || m.shows != shows {
		t.Errorf("it was restarted %d times, or shows another one: %v, %v", m.starts-starts, shows, m.shows)
	}
	if drift, err := s.compareServer(t.Context()); err != nil || drift[mariadbPart] != "" {
		t.Errorf("%v, %v", drift, err)
	}
	m.start()
	if s.certificateOf("198.51.100.7") == "" {
		t.Error("not after the next start either")
	}
}

// MariaDB does not start without a file that its configuration names, and no site would have a database.
func TestMariaDBStartsWithoutACertificate(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	first := s.certificateOf("198.51.100.7")
	for name, content := range map[string]string{"nothing in it": "", "half": first} {
		s.write(mariadbCertificate, content)
		conf, err := MariaDBConfig(s.root) // as the setup
		if err != nil || strings.Contains(string(conf), "ssl_") || !strings.Contains(string(conf), "= *") {
			t.Errorf("%s: %v\n%s", name, err, conf)
		}
		s.mustDo(s.renewMariaDB(t.Context()))
		if m.start(); m.bound != "*" || s.certificateOf("198.51.100.7") == "" {
			t.Errorf("%s: it does not come up with a new one", name)
		}
	}
	// If there can be none, nothing is opened, and MariaDB is as before.
	s.mustDo(s.openTo("shop", false))
	s.mustRemove(mariadbCertificate)
	s.write("/etc/group", "root:x:0:\n")
	m.start()
	if err := s.openTo("shop", false, "203.0.113.9"); err == nil || m.bound != "127.0.0.1" || strings.Contains(s.read(MariaDBConf), "ssl_") {
		t.Errorf("%v, it listens at %q", err, m.bound)
	}
}

func TestTheCertificateInAPrivateNetwork(t *testing.T) {
	s, _ := remoteServer(t)
	s.addresses = func() ([]netip.Addr, error) { return nil, nil }
	s.interfaces = func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("fe80::1"), netip.MustParseAddr("192.168.1.5")}, nil
	}
	s.mustOpen("shop", "192.168.1.9")
	if s.certificateOf("192.168.1.5") == "" {
		t.Error("none")
	}
}
