package agent

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"
)

// authority issues certificates for tests: a root and an intermediate one.
type authority struct {
	t         *testing.T
	root, sub *x509.Certificate
	key       *ecdsa.PrivateKey // of sub
	serial    int64
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	ca := &authority{t: t}
	template := func(name string) *x509.Certificate {
		ca.serial++
		return &x509.Certificate{
			SerialNumber: big.NewInt(ca.serial), Subject: pkix.Name{CommonName: name, Organization: []string{name}}, IsCA: true, BasicConstraintsValid: true,
			NotBefore: time.Now().AddDate(-5, 0, 0), NotAfter: time.Now().AddDate(10, 0, 0), KeyUsage: x509.KeyUsageCertSign,
		}
	}
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if ca.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	root := template("Test Root")
	ca.root = ca.sign(root, root, rootKey.Public(), rootKey)
	ca.sub = ca.sign(template("Test Issuer"), ca.root, ca.key.Public(), rootKey)
	return ca
}

func (ca *authority) sign(template, parent *x509.Certificate, public crypto.PublicKey, by crypto.PrivateKey) *x509.Certificate {
	ca.t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, template, parent, public, by)
	if err != nil {
		ca.t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		ca.t.Fatal(err)
	}
	return cert
}

func pemOf(certs ...*x509.Certificate) string {
	var b strings.Builder
	for _, cert := range certs {
		pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	}
	return b.String()
}

func keyPEM(t *testing.T, key crypto.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// leaf returns a certificate for a key, valid between two times from now.
func (ca *authority) leaf(key crypto.Signer, from, to time.Duration, names ...string) *x509.Certificate {
	ca.serial++
	return ca.sign(&x509.Certificate{
		SerialNumber: big.NewInt(ca.serial), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(from), NotAfter: time.Now().Add(to),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca.sub, key.Public(), ca.key)
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// issue returns a chain and a new key as an authority would.
func (ca *authority) issue(from, to time.Duration, names ...string) (chain, key string) {
	private := newKey(ca.t)
	return pemOf(ca.leaf(private, from, to, names...), ca.sub), keyPEM(ca.t, private)
}

const year = 365 * 24 * time.Hour

func TestReadCertificateAcceptsAnyOrder(t *testing.T) {
	ca := newAuthority(t)
	key := newKey(t)
	leaf := ca.leaf(key, -time.Hour, year, "a.test", "*.a.test")
	other := newAuthority(t).sub
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sec1 := "-----BEGIN EC PARAMETERS-----\nBggqhkjOPQMBBw==\n-----END EC PARAMETERS-----\n" +
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ec}))
	rsaLeaf := ca.leaf(rsaKey, -time.Hour, year, "a.test")
	pkcs1 := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}))
	for name, tt := range map[string]struct {
		certificate, key string
		warning          string
	}{
		"in order":              {pemOf(leaf, ca.sub), keyPEM(t, key), ""},
		"root first":            {pemOf(ca.root, ca.sub, leaf), keyPEM(t, key), ""},
		"twice and a foreigner": {pemOf(ca.sub, leaf, leaf, other), keyPEM(t, key), ""},
		"with text around it":   {"subject=a.test\r\n" + strings.ReplaceAll(pemOf(leaf, ca.sub), "\n", "\r\n") + "end", keyPEM(t, key), ""},
		"key in the same field": {keyPEM(t, key) + pemOf(leaf, ca.sub), "", ""},
		"fields swapped":        {keyPEM(t, key), pemOf(leaf, ca.sub), ""},
		"EC key of openssl":     {pemOf(leaf, ca.sub), sec1, ""},
		"RSA key of openssl":    {pemOf(rsaLeaf, ca.sub), pkcs1, ""},
		"no issuer":             {pemOf(leaf), keyPEM(t, key), "issuer"},
	} {
		got, refused := readCertificate(tt.certificate, tt.key, "a.test", time.Now())
		if refused != nil {
			t.Errorf("%s: refused: %+v", name, refused)
			continue
		}
		if warnings := uploadWarnings(got.pem, []string{"a.test"}); strings.Contains(strings.Join(warnings, " "), "issuer") != (tt.warning != "") {
			t.Errorf("%s: warnings %q", name, warnings)
		}
		// The certificate comes first, then its issuer, no root, and the key.
		var types []string
		var certs []*x509.Certificate
		for rest := got.pem; ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			types = append(types, block.Type)
			if block.Type == "CERTIFICATE" {
				cert, err := x509.ParseCertificate(block.Bytes)
				if err != nil {
					t.Fatal(err)
				}
				certs = append(certs, cert)
			}
		}
		want := []string{"CERTIFICATE", "CERTIFICATE", "PRIVATE KEY"}
		if tt.warning != "" {
			want = want[1:]
		}
		if !slices.Equal(types, want) || certs[0].Subject.CommonName != "a.test" || len(certs) > 1 && !certs[1].Equal(ca.sub) {
			t.Errorf("%s: %v", name, types)
		}
	}
}

// An authority of one's own often has no intermediate certificate. To ask for that does not help.
func TestACertificateOfAPrivateRoot(t *testing.T) {
	ca := newAuthority(t)
	rootKey, key := newKey(t), newKey(t)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "My Root"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(year), KeyUsage: x509.KeyUsageCertSign}
	root := ca.sign(template, template, rootKey.Public(), rootKey)
	leaf := ca.sign(&x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{"a.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(year)}, root, key.Public(), rootKey)
	for _, tt := range []struct{ certificate, want, not string }{
		{pemOf(root, leaf), `comes from the root "My Root"`, "is missing"},
		{pemOf(leaf), "is missing", "comes from the root"},
	} {
		got, refused := readCertificate(tt.certificate, keyPEM(t, key), "a.test", time.Now())
		if refused != nil {
			t.Fatalf("refused: %+v", refused)
		}
		if warnings := strings.Join(uploadWarnings(got.pem, []string{"a.test"}), " "); !strings.Contains(warnings, tt.want) || strings.Contains(warnings, tt.not) {
			t.Errorf("warnings %q", warnings)
		}
		if cert := leafOf(got.pem); cert == nil || !cert.Equal(leaf) {
			t.Error("the site does not get its own certificate")
		}
	}
}

func TestReadCertificateRefuses(t *testing.T) {
	ca := newAuthority(t)
	key := newKey(t)
	good := pemOf(ca.leaf(key, -time.Hour, year, "a.test"), ca.sub)
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := ca.sign(&x509.Certificate{
		SerialNumber: big.NewInt(99), DNSNames: []string{"a.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(year),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca.sub, key.Public(), ca.key)
	block := func(kind, body string) string {
		return "-----BEGIN " + kind + "-----\n" + body + "\n-----END " + kind + "-----\n"
	}
	for name, tt := range map[string]struct{ certificate, key, field, want string }{
		"nothing":           {"", "", "certificate", "Paste the certificate"},
		"no PEM":            {"hello", keyPEM(t, key), "certificate", "-----BEGIN CERTIFICATE-----"},
		"cut off":           {good[:300], keyPEM(t, key), "certificate", "-----BEGIN CERTIFICATE-----"},
		"garbage in it":     {block("CERTIFICATE", "aGVsbG8="), keyPEM(t, key), "certificate", "cannot be read"},
		"a request":         {block("CERTIFICATE REQUEST", "aGVsbG8="), keyPEM(t, key), "certificate", "certificate request"},
		"PKCS 7":            {block("PKCS7", "aGVsbG8="), keyPEM(t, key), "certificate", "PKCS #7"},
		"no key":            {good, "", "key", "Paste the private key"},
		"garbage as key":    {good, block("PRIVATE KEY", "aGVsbG8="), "key", "cannot be read"},
		"two keys":          {good, keyPEM(t, key) + keyPEM(t, newKey(t)), "key", "more than one"},
		"another key":       {good, keyPEM(t, newKey(t)), "key", "does not belong to the certificate"},
		"encrypted":         {good, block("ENCRYPTED PRIVATE KEY", "aGVsbG8="), "key", "openssl pkey -in"},
		"encrypted old":     {good, "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00\n\naGVsbG8=\n-----END RSA PRIVATE KEY-----\n", "key", "openssl pkey -in"},
		"key of SSH":        {good, block("OPENSSH PRIVATE KEY", "aGVsbG8="), "key", "SSH"},
		"small RSA":         {pemOf(ca.leaf(small, -time.Hour, year, "a.test")), keyPEM(t, small), "key", "2048"},
		"Ed25519":           {pemOf(ca.leaf(ed, -time.Hour, year, "a.test")), keyPEM(t, ed), "key", "RSA or ECDSA"},
		"expired":           {pemOf(ca.leaf(key, -year, -time.Hour, "a.test")), keyPEM(t, key), "certificate", "expired on"},
		"not valid yet":     {pemOf(ca.leaf(key, time.Hour, year, "a.test")), keyPEM(t, key), "certificate", "not valid before"},
		"another domain":    {pemOf(ca.leaf(key, -time.Hour, year, "b.test", "www.a.test")), keyPEM(t, key), "certificate", "It is for b.test, www.a.test"},
		"only the issuer":   {pemOf(ca.sub), keyPEM(t, key), "key", "does not belong to the certificate"},
		"the issuer's own":  {pemOf(ca.sub), keyPEM(t, ca.key), "certificate", "authority"},
		"not for a website": {pemOf(client), keyPEM(t, key), "certificate", "websites"},
	} {
		_, refused := readCertificate(tt.certificate, tt.key, "a.test", time.Now())
		if refused == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if refused.field != tt.field || !strings.Contains(refused.reason, tt.want) {
			t.Errorf("%s: %+v, want %q at %s", name, refused, tt.want, tt.field)
		}
		if strings.Contains(refused.reason, "PRIVATE KEY-----") || strings.Contains(refused.reason, "aGVsbG8") {
			t.Errorf("%s: the reason repeats the input: %s", name, refused.reason)
		}
	}
}
