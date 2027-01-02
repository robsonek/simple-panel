package agent

import (
	"context"
	"crypto/tls"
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
	if block == nil || block.Type != "CERTIFICATE" || len(rest) > 0 || strings.Contains(list.Certificate, "PRIVATE KEY") {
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
	if drift, err := s.compareServer(t.Context()); err != nil || drift[api.MariaDB.String()] != "" {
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
	if says := drift[api.MariaDB.String()]; err != nil || !strings.HasPrefix(says, MariaDBCertificate+" was changed. ") || strings.Contains(says, "PRIVATE KEY") {
		t.Errorf("%v, %v", drift, err)
	}
	s.mustDo(s.renewMariaDB(t.Context()))
	if s.read(MariaDBCertificate) != good || s.certificateOf("198.51.100.7") != first {
		t.Errorf("not as before:\n%s", s.read(MariaDBCertificate))
	}

	// MariaDB reads the file also while no database is open, so it is looked after as before.
	s.mustDo(s.openTo("shop", false))
	s.write(MariaDBCertificate, strings.Replace(good, "[simple-panel-certificate]\n", "", 1))
	if drift, err := s.compareServer(t.Context()); err != nil || drift[api.MariaDB.String()] == "" {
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

// livesAt gives the server these addresses. The first one is that of its way into the internet, or "" if there is none now.
func (s *server) livesAt(main string, others ...string) {
	var all []netip.Addr
	for _, address := range append([]string{main}, others...) {
		if address != "" {
			all = append(all, netip.MustParseAddr(address))
		}
	}
	s.interfaces = func() ([]netip.Addr, error) { return all, nil }
	s.addresses = func() ([]netip.Addr, error) {
		return slices.DeleteFunc(slices.Clone(all), func(address netip.Addr) bool { return !isPublic(address) }), nil
	}
	s.mainAddress = func() (netip.Addr, error) {
		if main == "" {
			return netip.Addr{}, errors.New("no route")
		}
		return all[0], nil
	}
}

func TestTheCertificateInAPrivateNetwork(t *testing.T) {
	s, _ := remoteServer(t)
	s.livesAt("192.168.1.5", "127.0.0.1", "fe80::1", "172.17.0.1")
	s.mustOpen("shop", "192.168.1.9")
	if s.certificateOf("192.168.1.5") == "" || s.certificateOf("172.17.0.1") == "" {
		t.Error("none")
	}
}

// Without a domain, programs compare the address. But each new certificate shuts out those that have the old one.
func TestTheCertificateFollowsTheServerToAnotherAddress(t *testing.T) {
	const docker = "172.17.0.1"
	type now struct {
		at     []string // see livesAt
		wanted string   // a new certificate has to be for this address, or it stays
	}
	for name, test := range map[string]struct {
		made []string
		then []now
	}{
		"another IPv4 address, and the same IPv6 one": {[]string{"198.51.100.7", "2001:db8::7"}, []now{{[]string{"198.51.100.8", "2001:db8::7"}, "198.51.100.8"}}},
		"at home, with Docker":                        {[]string{"192.168.1.5", docker}, []now{{[]string{"192.168.1.6", docker}, "192.168.1.6"}}},
		"one of two":                                  {[]string{"198.51.100.7", "203.0.113.70"}, []now{{[]string{"198.51.100.8", "203.0.113.70"}, "198.51.100.8"}}},
		"behind the NAT of a provider":                {[]string{"10.0.0.5", "2001:db8::7"}, []now{{[]string{"10.0.0.5", "2001:db8::7"}, ""}, {[]string{"10.0.0.6", "2001:db8::7"}, "10.0.0.6"}}},
		"only IPv6, another network":                  {[]string{"2001:db8::7"}, []now{{[]string{"2001:db8:1::7"}, "2001:db8:1::7"}}},
		"without a network at first":                  {[]string{""}, []now{{[]string{"198.51.100.7"}, "198.51.100.7"}}},

		"temporary IPv6 addresses": {[]string{"198.51.100.7", "2001:db8::7", "2001:db8::a1"}, []now{{[]string{"198.51.100.7", "2001:db8::7", "2001:db8::b2"}, ""}, {[]string{"198.51.100.7", "2001:db8::7"}, ""}}},
		"which lead outside":       {[]string{"2001:db8::a1", "2001:db8::7"}, []now{{[]string{"2001:db8::b2", "2001:db8::7"}, ""}, {[]string{"2001:db8::c3", "2001:db8::7"}, ""}}},
		"IPv4 is down for a moment": {[]string{"198.51.100.7", "2001:db8::7"}, []now{
			{[]string{"2001:db8::7"}, ""}, {[]string{"2001:db8::b2", "2001:db8::7"}, ""}, {[]string{"", docker}, ""}, {[]string{""}, ""}, {[]string{"198.51.100.7", "2001:db8::7"}, ""}}},
		"another interface comes and goes": {[]string{"198.51.100.7"}, []now{{[]string{"198.51.100.7", "203.0.113.70"}, ""}, {[]string{"198.51.100.7"}, ""}}},
		"a second one is down":             {[]string{"198.51.100.7", "203.0.113.70"}, []now{{[]string{"198.51.100.7"}, ""}, {[]string{"203.0.113.70"}, ""}, {[]string{"198.51.100.7", "203.0.113.70"}, ""}}},
		"a VPN takes the way out":          {[]string{"198.51.100.7"}, []now{{[]string{"10.8.0.2", "198.51.100.7"}, ""}, {[]string{"198.51.100.7"}, ""}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, m := remoteServer(t)
			at := s.now()
			s.now = func() time.Time { return at } // all are made in the same second
			s.livesAt(test.made[0], test.made[1:]...)
			s.mustOpen("shop", "203.0.113.9")
			starts, old := m.starts, s.read(MariaDBCertificate)
			for i, then := range test.then {
				s.livesAt(then.at[0], then.at[1:]...)
				for range 2 { // the second look finds all in order
					s.mustDo(s.renewMariaDB(t.Context()))
					if isNew := s.read(MariaDBCertificate) != old; isNew != (then.wanted != "") {
						t.Errorf("step %d: a new one: %t", i, isNew)
					}
					if then.wanted == "" {
						continue
					}
					if s.certificateOf(then.wanted) == "" {
						t.Errorf("step %d: MariaDB does not show it", i)
					}
					old, then.wanted = s.read(MariaDBCertificate), ""
				}
			}
			if m.starts != starts {
				t.Error("MariaDB was restarted")
			}
		})
	}
	// With a domain, nobody compares the address.
	s, _ := remoteServer(t)
	s.write(SetupPath, `{"Finished": true, "Domain": "panel.example.com"}`)
	s.mustOpen("shop", "203.0.113.9")
	old := s.read(MariaDBCertificate)
	s.livesAt("198.51.100.8")
	if s.mustDo(s.renewMariaDB(t.Context())); s.read(MariaDBCertificate) != old {
		t.Error("a new one, although the panel has a domain")
	}
}

// MariaDB tells only the dates, so no certificate has those of the one before, whatever the clock does.
func TestNoTwoCertificatesOfMariaDBHaveTheSameDates(t *testing.T) {
	s, _ := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	at := s.now().Truncate(time.Second)
	seen := map[time.Time]bool{}
	for i, by := range []time.Duration{0, 0, 0, 999 * time.Millisecond, time.Second, 2 * time.Second, -time.Minute, 0, 30 * time.Minute} {
		s.now = func() time.Time { return at.Add(by) }
		s.write(SetupPath, fmt.Sprintf(`{"Finished": true, "Domain": "p%d.example.com"}`, i))
		s.mustDo(s.renewMariaDB(t.Context()))
		pair, err := tls.LoadX509KeyPair(s.at(MariaDBCertificate), s.at(MariaDBCertificate))
		if err != nil {
			t.Fatal(err)
		}
		if seen[pair.Leaf.NotBefore] || !usableCertificate([]byte(s.read(MariaDBCertificate)), []string{fmt.Sprintf("p%d.example.com", i)}, s.now()) {
			t.Errorf("step %d: another one began at %s as well, or this one cannot be used", i, pair.Leaf.NotBefore)
		}
		seen[pair.Leaf.NotBefore] = true
		if s.certificateOf(fmt.Sprintf("p%d.example.com", i)) == "" {
			t.Errorf("step %d: MariaDB does not show it", i)
		}
	}
}
