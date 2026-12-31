package agent

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// MariaDB by itself makes a new certificate at each start, so nobody could check it. While a database is open to other addresses, it gets
// one of the panel, which stays. MariaDB reads the name of the file only at its start. From then on FLUSH SSL has it read the file again,
// and interrupts nobody. On a MariaDB that was started without the file, FLUSH SSL would only make another certificate of its own.

// MariaDBCertificate is the file with the setting, the certificate and its key, for root and MariaDB. MariaDB does not start if a setting names a
// file that is missing or that it cannot read. This one it leaves out then, with the setting, and makes a certificate itself. The other
// programs that read the directory do not know its groups, or cannot read it either. It is no part of any backup.
const MariaDBCertificate = "/etc/mysql/mariadb.conf.d/91-simple-panel-certificate.cnf"

// MariaDB takes the key from the file of ssl_cert. A line with ssl_key would also count for an owner who has only an ssl_cert of his own, and
// MariaDB does not start with a key that does not fit. The last group is one that no program reads, and OpenSSL leaves out all that is no
// certificate or key.
const mariadbCertified = "# Managed by simple-panel; changes are overwritten.\n# This has a private key: show it to nobody.\n[mariadbd]\nssl_cert = " + MariaDBCertificate + "\n[simple-panel-certificate]\n"

// mariadbCertificateFile returns the present certificate, or a new one if that ends soon or is not for the domain of the panel. That is
// where programs connect to, and some compare the name. A panel without a domain has the addresses of the server in it, see isElsewhere.
func (a *Agent) mariadbCertificateFile() (file, error) {
	f := file{path: MariaDBCertificate, mode: 0o640}
	groups, err := a.ids("/etc/group")
	if err != nil {
		return f, err
	}
	gid, there := groups["mysql"]
	if f.gid = gid; !there {
		return f, errors.New("this server has no group mysql, which has to read the certificate of MariaDB")
	}
	setup, err := a.panelSetup()
	if err != nil {
		return f, err
	}
	var names []string
	if setup.Domain != (ident.Domain{}) {
		names = []string{setup.Domain.String()}
	}
	f.data, err = os.ReadFile(a.at(f.path))
	if err != nil && !os.IsNotExist(err) {
		return f, err
	}
	pair := onlyPEM(f.data)
	present, err := tls.X509KeyPair(pair, pair)
	now, before := a.now(), present.Leaf // nil if there is none that can be read
	if err == nil && usableCertificate(pair, names, now) {
		elsewhere := false
		if len(names) == 0 {
			elsewhere, err = a.isElsewhere(before.IPAddresses)
		}
		if err != nil {
			return f, err
		}
		if !elsewhere {
			f.data = append([]byte(mariadbCertified), pair...)
			return f, nil
		}
	}
	// MariaDB tells one certificate from another only by its dates, see shownCertificate. So the next one begins at least a second later.
	if before != nil {
		if next := before.NotBefore.Add(time.Second); now.After(next) && now.Add(-certificateEarlier).Before(next) {
			now = next.Add(certificateEarlier)
		}
	}
	addresses, err := a.certifiedAddresses()
	if err != nil {
		return f, err
	}
	pair, err = SelfSigned(names, addresses, now)
	f.data = append([]byte(mariadbCertified), pair...)
	return f, err
}

// WantedMariaDBCertificate returns what belongs into MariaDBCertificate below root, and its group, for the setup: MariaDB would not start with a
// damaged one. It returns nil without such a file, because only the agent makes the first one, and without MariaDB.
func WantedMariaDBCertificate(root string) (data []byte, gid int, err error) {
	a := New(nil)
	a.root = root
	there, err := a.exists(MariaDBCertificate)
	if err != nil || !there {
		return nil, 0, err
	}
	if groups, err := a.ids("/etc/group"); err != nil || groups["mysql"] == 0 {
		return nil, 0, err
	}
	f, err := a.mariadbCertificateFile()
	return f.data, f.gid, err
}

// onlyPEM leaves out what stands around the certificate and the key.
func onlyPEM(data []byte) (pair []byte) {
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		pair = append(pair, pem.EncodeToMemory(block)...)
	}
	return pair
}

// certifiedAddresses are the main address first, if there is one now, and then those that the internet reaches, or without any all others, for a
// server in a private network.
func (a *Agent) certifiedAddresses() (all []net.IP, err error) {
	addresses, err := a.addresses()
	if err == nil && len(addresses) == 0 {
		addresses, err = a.interfaces()
	}
	if main, err := a.mainAddress(); err == nil {
		addresses = append([]netip.Addr{main}, slices.DeleteFunc(slices.Clone(addresses), func(address netip.Addr) bool { return address == main })...)
	}
	for _, address := range addresses {
		if address.IsGlobalUnicast() {
			all = append(all, address.AsSlice())
		}
	}
	return all, err
}

// isElsewhere reports whether the server has moved to another address since a certificate was made for these. Each new certificate shuts out
// the programs that have the old one, so an address that only comes and goes is no reason: the former main address, which is the first, has to
// be gone, and the present one has to be missing. An IPv6 address can be one for a day only, so there all of them have to be gone.
func (a *Agent) isElsewhere(certified []net.IP) (bool, error) {
	main, err := a.mainAddress()
	if err != nil || !main.IsGlobalUnicast() {
		return false, nil //nolint:nilerr // there is no way out at the moment, and so no new address
	}
	present, err := a.interfaces()
	if err != nil {
		return false, err
	}
	is := func(ip net.IP) bool { return ip.Equal(main.AsSlice()) }
	here := func(ip net.IP) bool {
		address, ok := netip.AddrFromSlice(ip)
		return ok && slices.Contains(present, address.Unmap())
	}
	if slices.ContainsFunc(certified, is) || len(certified) > 0 && here(certified[0]) {
		return false, nil
	}
	return main.Is4() || !slices.ContainsFunc(certified, here), nil
}

// shownCertificate asks MariaDB which file it was started with, or "" for none. public is the certificate in that of the panel, if this is
// the one that MariaDB shows now. An error is one of asking MariaDB: a file that is gone meanwhile only means that there is none to offer.
func (a *Agent) shownCertificate(ctx context.Context) (public, source string, err error) {
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT COALESCE(@@ssl_cert, '')", "SHOW GLOBAL STATUS LIKE 'Ssl_server_not_%'")
	if err != nil {
		return "", "", err
	}
	source, status, _ := strings.Cut(out, "\n")
	if source != MariaDBCertificate {
		return "", source, nil
	}
	pair, err := tls.LoadX509KeyPair(a.at(MariaDBCertificate), a.at(MariaDBCertificate))
	if err != nil {
		slog.Warn("the certificate of MariaDB cannot be used, and the next look at the files writes it again", "error", err)
		return "", source, nil
	}
	// The two times tell one of the panel from any other: MariaDB begins its own at the present moment, and the panel
	// an hour earlier, and never two with the same times.
	const layout = "Jan _2 15:04:05 2006 GMT"
	for name, at := range map[string]time.Time{"Ssl_server_not_before": pair.Leaf.NotBefore, "Ssl_server_not_after": pair.Leaf.NotAfter} {
		if !strings.Contains(status, name+"\t"+at.UTC().Format(layout)+"\n") {
			return "", source, nil
		}
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]})), source, nil
}

// refreshMariaDBCertificate has a running MariaDB show the present certificate, if it was started with the file. One that does not run, or was
// started without it, reads the file at its next start.
func (a *Agent) refreshMariaDBCertificate(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout) // the caller has changeLock
	defer cancel()
	public, source, err := a.shownCertificate(ctx)
	if err == nil && public == "" && source == MariaDBCertificate {
		if _, err = a.runSQL(ctx, dbSetLockWait, "FLUSH SSL"); err == nil {
			slog.Info("MariaDB shows a new certificate to whoever comes from other addresses")
		}
	}
	if err != nil {
		slog.Warn("cannot have MariaDB read its certificate again. The next look at the files or its next start does that", "error", err)
	}
}
