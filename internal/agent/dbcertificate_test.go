package agent

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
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
	if _, err := os.Stat(s.at(MariaDBCertificate)); !os.IsNotExist(err) || strings.Contains(s.read(MariaDBConf), "ssl_") {
		t.Errorf("without direct access: %v", err)
	}
	s.mustOpen("shop", "203.0.113.9")
	first := s.certificateOf("198.51.100.7")
	if first == "" || m.starts != 1 {
		t.Fatalf("%q after %d starts", first, m.starts)
	}
	if info, err := os.Stat(s.at(MariaDBCertificate)); err != nil || info.Mode() != 0o640 {
		t.Errorf("%v, %v", info, err)
	}
	m.start()
	if s.certificateOf("198.51.100.7") != first {
		t.Error("another one after a restart")
	}
	s.mustDo(s.openTo("shop", false))
	m.start()
	if m.bound != "127.0.0.1" {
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
	s.mustRemove(MariaDBCertificate)
	m.start()
	starts, shows := m.starts, m.shows
	s.mustDo(s.renewMariaDB(t.Context()))
	list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet)
	if err != nil || list.Certificate != "" || !list.CertificateLater || m.starts != starts || m.shows != shows {
		t.Errorf("%+v, %v, it was restarted %d times, or shows another one: %v, %v", list, err, m.starts-starts, shows, m.shows)
	}
	if drift, err := s.compareServer(t.Context()); err != nil || drift[mariadbPart] != "" {
		t.Errorf("%v, %v", drift, err)
	}
	m.start()
	if s.certificateOf("198.51.100.7") == "" {
		t.Error("not after the next start either")
	}
}

// MariaDB does not start if a setting names a file that it cannot use, and no site would have a database.
func TestMariaDBStartsWithoutACertificate(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	good := s.read(MariaDBCertificate)
	for name, broken := range map[string]func() error{
		"missing":      func() error { return os.Remove(s.at(MariaDBCertificate)) },
		"not readable": func() error { return os.Chmod(s.at(MariaDBCertificate), 0o600) },
		"empty":        func() error { return os.Truncate(s.at(MariaDBCertificate), 0) },
	} {
		s.mustDo(broken())
		if m.certified && name != "not readable" && s.certificateOf("198.51.100.7") != "" { // which is no "MariaDB does not answer"
			t.Errorf("%s: the tab has one", name)
		}
		m.sinceReset = 0
		if m.start(); m.bound != "*" || m.certified {
			t.Errorf("%s: it does not start with one of its own", name)
		}
		s.mustDo(s.renewMariaDB(t.Context()))
		if m.start(); m.bound != "*" || s.certificateOf("198.51.100.7") == "" || name == "not readable" && s.read(MariaDBCertificate) != good {
			t.Errorf("%s: the panel does not bring it back", name)
		}
		good = s.read(MariaDBCertificate)
	}

	// What somebody has written into it goes, but the certificate stays. No page shows what is in it.
	first := s.certificateOf("198.51.100.7")
	s.write(MariaDBCertificate, "[mariadbd]\nport = 3307\n"+strings.Replace(good, "[simple-panel-certificate]\n", "", 1)+"# mine\n")
	drift, err := s.compareServer(t.Context())
	if says := drift[mariadbPart]; err != nil || !strings.HasPrefix(says, MariaDBCertificate+" was changed. ") || strings.Contains(says, "KEY") {
		t.Errorf("%v, %v", drift, err)
	}
	s.mustDo(s.renewMariaDB(t.Context()))
	if s.read(MariaDBCertificate) != good || s.certificateOf("198.51.100.7") != first {
		t.Errorf("not as before:\n%s", s.read(MariaDBCertificate))
	}

	// MariaDB reads the file also while no database is open, so it is looked after as before.
	s.mustDo(s.openTo("shop", false))
	s.write(MariaDBCertificate, strings.Replace(good, "[simple-panel-certificate]\n", "", 1))
	if drift, err := s.compareServer(t.Context()); err != nil || drift[mariadbPart] == "" {
		t.Errorf("closed: %v, %v", drift, err)
	}
	s.mustDo(s.renewMariaDB(t.Context()))
	if s.read(MariaDBCertificate) != good || strings.Contains(good, "ssl_key") {
		t.Errorf("closed, it is not as before:\n%s", s.read(MariaDBCertificate))
	}

	// If there can be none, nothing is opened, and MariaDB is as before.
	s.mustRemove(MariaDBCertificate)
	s.write("/etc/group", "root:x:0:\n")
	m.start()
	if err := s.openTo("shop", false, "203.0.113.9"); err == nil || m.bound != "127.0.0.1" {
		t.Errorf("%v, it listens at %q", err, m.bound)
	}
}

// A later MariaDB could refuse such a file, and then writes the lines that it does not know. They can be those of the key.
func TestMariaDBIsNotRestartedWithACertificateThatItRefuses(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	groups := []uint32{}
	s.context = func(_ context.Context, c sysrun.Cmd) {
		if c.Path != mariadbProgram {
			return
		}
		if delete(s.fail, "mariadbd --verbose --help"); c.As.GID != nobody { // who cannot read the file
			s.fail["mariadbd --verbose --help"] = "unknown option '--SECRET'"
		}
		groups = append(groups, c.As.GID)
	}
	starts := m.starts
	err := s.restartOf(api.ServiceRef{Name: api.ServiceMariaDB})
	if wantError(t, err, rpc.CodeFailed, "it would not start again: it does not take "+MariaDBCertificate); strings.Contains(fmt.Sprintf("%v %+v", err, errors.Unwrap(err)), "SECRET") {
		t.Errorf("it says %v", err)
	}
	if !slices.Equal(groups, []uint32{nobody, 104}) || m.starts != starts {
		t.Errorf("tested as %v, and started %d times", groups, m.starts-starts)
	}
}

// With a certificate of the owner, whose file counts, there is none of the panel to offer or to expect.
func TestACertificateOfTheOwner(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	m.own = "/etc/ssl/own.pem\n"
	list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet)
	if err != nil || list.Silent || list.Certificate != "" || list.CertificateLater {
		t.Errorf("%+v, %v", list, err)
	}
	shows := m.shows
	s.mustDo(s.renewMariaDB(t.Context()))
	if m.shows != shows {
		t.Error("it was read again")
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
