package agent

import (
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

func TestSelfSignedCertificate(t *testing.T) {
	now := time.Now()
	names := []string{"a.test", "www.a.test"}
	data, err := selfSigned(names, now)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if cert.PublicKeyAlgorithm != x509.ECDSA || cert.IsCA {
		t.Errorf("algorithm %v, CA %v", cert.PublicKeyAlgorithm, cert.IsCA)
	}
	for _, name := range names {
		if err := cert.VerifyHostname(name); err != nil {
			t.Error(err)
		}
	}
	for name, tt := range map[string]struct {
		data  []byte
		names []string
		at    time.Time
		want  bool
	}{
		"now":               {data, names, now, true},
		"nothing":           {nil, names, now, false},
		"only half of it":   {pem.EncodeToMemory(block), names, now, false},
		"one name less":     {data, names[:1], now, false},
		"one name more":     {data, append(names, "b.test"), now, false},
		"about to expire":   {data, names, cert.NotAfter.Add(-certificateRenew), false},
		"well before that":  {data, names, cert.NotAfter.Add(-certificateRenew - time.Hour), true},
		"clock was changed": {data, names, cert.NotBefore.Add(-time.Hour), false},
	} {
		if got := usableCertificate(tt.data, tt.names, tt.at); got != tt.want {
			t.Errorf("%s: usable = %v, want %v", name, got, tt.want)
		}
	}
}

func TestCertificateIsKeptUntilTheNamesChange(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	first := s.read(certificatePath(spec.Domain))
	spec.PHP.MemoryMB = 512
	s.apply(spec)
	if s.read(certificatePath(spec.Domain)) != first {
		t.Error("another certificate without need")
	}
	spec.Aliases = []ident.Domain{domain(t, "b.test")}
	s.apply(spec)
	if s.read(certificatePath(spec.Domain)) == first {
		t.Error("the certificate does not have the new alias")
	}
}
