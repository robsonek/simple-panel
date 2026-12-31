package agent

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// MariaDB by itself makes a new certificate at each start, so nobody could check it. While a database is open to other addresses, it gets
// one of the panel, which stays. MariaDB reads the name of the file only at its start. From then on FLUSH SSL has it read the file again,
// and interrupts nobody. On a MariaDB that was started without the file, FLUSH SSL would only make another certificate of its own.

// mariadbCertificate has the certificate and its key, for root and MariaDB. It is no part of any backup, unlike the files in configDir.
// MariaDB does not start if its configuration names a file that is missing, so the file is always written first, and never deleted.
const mariadbCertificate = "/etc/mysql/simple-panel.pem"

const mariadbCertified = "ssl_cert = " + mariadbCertificate + "\nssl_key = " + mariadbCertificate + "\n"

// hasMariaDBCertificate reports whether MariaDB would start with the file below root.
func hasMariaDBCertificate(root string) bool {
	_, err := tls.LoadX509KeyPair(filepath.Join(root, mariadbCertificate), filepath.Join(root, mariadbCertificate))
	return err == nil
}

// mariadbCertificateFile returns the present certificate, or a new one if that ends soon or is not for the domain of the panel. That is
// where programs connect to, and some compare the name. A panel without a domain has the addresses that the server has now.
func (a *Agent) mariadbCertificateFile() (file, error) {
	f := file{path: mariadbCertificate, mode: 0o640}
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
	if err != nil && !os.IsNotExist(err) || usableCertificate(f.data, names, a.now()) {
		return f, err
	}
	addresses, err := a.certifiedAddresses()
	if err != nil {
		return f, err
	}
	f.data, err = SelfSigned(names, addresses, a.now())
	return f, err
}

// certifiedAddresses are those that the internet reaches, or without any all others, for a server in a private network.
func (a *Agent) certifiedAddresses() (all []net.IP, err error) {
	addresses, err := a.addresses()
	if err == nil && len(addresses) == 0 {
		addresses, err = a.interfaces()
	}
	for _, address := range addresses {
		if address.IsGlobalUnicast() {
			all = append(all, address.AsSlice())
		}
	}
	return all, err
}

// shownCertificate asks MariaDB which file it was started with, or "" for none. public is the certificate in that of the panel, if this is
// the one that MariaDB shows now.
func (a *Agent) shownCertificate(ctx context.Context) (public, source string, err error) {
	out, err := a.runSQL(ctx, dbSetLockWait, "SELECT COALESCE(@@ssl_cert, '')", "SHOW GLOBAL STATUS LIKE 'Ssl_server_not_%'")
	if err != nil {
		return "", "", err
	}
	source, status, _ := strings.Cut(out, "\n")
	if source != mariadbCertificate {
		return "", source, nil
	}
	pair, err := tls.LoadX509KeyPair(a.at(mariadbCertificate), a.at(mariadbCertificate))
	if err != nil {
		return "", source, err
	}
	// The two times tell one of the panel from any other: MariaDB begins its own at the present moment, and the panel an hour earlier.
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
	if err == nil && public == "" && source == mariadbCertificate {
		if _, err = a.runSQL(ctx, dbSetLockWait, "FLUSH SSL"); err == nil {
			slog.Info("MariaDB shows a new certificate to whoever comes from other addresses")
		}
	}
	if err != nil {
		slog.Warn("cannot have MariaDB read its certificate again. The next look at the files or its next start does that", "error", err)
	}
}
