package agent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	certificateLife  = 10 * 365 * 24 * time.Hour
	certificateRenew = 30 * 24 * time.Hour // before it expires

	certificateEarlier = time.Hour // than now it begins, for clients whose clock is late
)

// certificatePath is a file with both the certificate and its key. As two files
// they would not match for a moment while they are replaced, and nginx, if it
// was started in that moment, would refuse to run for any site.
func certificatePath(domain ident.Domain) string {
	return filepath.Join(tlsDir, domain.String(), "self-signed.pem")
}

// siteNames are all names of a site, its present one first.
func siteNames(spec api.SiteSpec) []string { return namesOf(spec.Names()) }

// servedNames are those of siteNames at which the site itself answers.
func servedNames(spec api.SiteSpec) []string {
	spec.Former = nil
	return siteNames(spec)
}

func namesOf(domains []ident.Domain) []string {
	names := make([]string, len(domains))
	for i, domain := range domains {
		names[i] = domain.String()
	}
	return names
}

// certificateFile returns the present certificate of a site if it can be used
// for all of its names, or else a new one.
func (a *Agent) certificateFile(spec api.SiteSpec) (f file, usable bool, err error) {
	f = file{path: certificatePath(spec.Domain), mode: 0o600}
	names := siteNames(spec)
	f.data, err = os.ReadFile(a.at(f.path))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return f, false, err
	}
	if usableCertificate(f.data, names, time.Now()) {
		return f, true, nil
	}
	f.data, err = SelfSigned(names, nil, time.Now())
	return f, false, err
}

func usableCertificate(data []byte, names []string, now time.Time) bool {
	pair, err := tls.X509KeyPair(data, data)
	return err == nil && slices.Equal(pair.Leaf.DNSNames, names) &&
		now.After(pair.Leaf.NotBefore) && now.Add(certificateRenew).Before(pair.Leaf.NotAfter)
}

// SelfSigned returns a new key and a certificate for domain names and addresses.
func SelfSigned(names []string, addresses []net.IP, now time.Time) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		// A domain can be longer than the 64 characters of a common name.
		Subject:               pkix.Name{CommonName: "SimplePanel self-signed"},
		DNSNames:              names,
		IPAddresses:           addresses,
		NotBefore:             now.Add(-certificateEarlier),
		NotAfter:              now.Add(certificateLife),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})...), nil
}
