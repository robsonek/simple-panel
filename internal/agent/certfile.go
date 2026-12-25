package agent

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

const (
	minRSABits      = 2048
	maxCertificates = 20 // in an upload
	certificateType = "CERTIFICATE"
)

// refusal says why an uploaded certificate is not accepted, without repeating
// anything of it that may be secret.
type refusal struct {
	field  string // of the form: "certificate" or "key"
	reason string
}

// uploaded is a certificate that was accepted.
type uploaded struct {
	pem  []byte // for nginx: the certificate, those of its issuers, the key
	leaf *x509.Certificate
}

// readCertificate checks a certificate that somebody has uploaded for a domain
// and puts its parts in order. It does not matter which part is in which field.
func readCertificate(certificate, key, domain string, now time.Time) (uploaded, *refusal) {
	refuse := func(field, reason string, args ...any) (uploaded, *refusal) {
		return uploaded{}, &refusal{field, fmt.Sprintf(reason, args...)}
	}
	var certs []*x509.Certificate
	var keys []crypto.Signer
	for _, text := range []string{certificate, key} {
		for rest := []byte(text); ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			switch {
			case block.Type == certificateType || block.Type == "TRUSTED CERTIFICATE" || block.Type == "X509 CERTIFICATE":
				cert, err := x509.ParseCertificate(block.Bytes)
				if err != nil {
					return refuse("certificate", "One of the certificates cannot be read. Copy the file again, completely.")
				}
				if !slices.ContainsFunc(certs, cert.Equal) {
					certs = append(certs, cert)
				}
				if len(certs) > maxCertificates {
					return refuse("certificate", "These are too many certificates.")
				}
			case strings.HasSuffix(block.Type, "CERTIFICATE REQUEST"):
				return refuse("certificate", "This is a certificate request (CSR). Paste the certificate that you got for it.")
			case block.Type == "PKCS7":
				return refuse("certificate", "This is a PKCS #7 file. Convert it first: openssl pkcs7 -print_certs -in file.p7b")
			case block.Type == "OPENSSH PRIVATE KEY":
				return refuse("key", "This is a key for SSH, not that of a certificate.")
			case block.Type == "ENCRYPTED PRIVATE KEY" || strings.HasSuffix(block.Type, "PRIVATE KEY") && block.Headers["DEK-Info"] != "":
				return refuse("key", "This key is protected with a passphrase, which the web server cannot enter. Remove it first: openssl pkey -in key.pem -out plain.pem")
			case strings.HasSuffix(block.Type, "PRIVATE KEY"):
				private, reason := parseKey(block)
				if reason != "" {
					return refuse("key", "%s", reason)
				}
				if !slices.ContainsFunc(keys, func(k crypto.Signer) bool { return samePublicKey(k.Public(), private.Public()) }) {
					keys = append(keys, private)
				}
			}
		}
	}
	switch {
	case strings.TrimSpace(certificate) == "" && len(certs) == 0:
		return refuse("certificate", "Paste the certificate.")
	case len(certs) == 0:
		return refuse("certificate", "This is not a complete certificate in PEM format. It begins with -----BEGIN CERTIFICATE----- and ends with -----END CERTIFICATE-----.")
	case len(keys) == 0 && strings.TrimSpace(key) == "":
		return refuse("key", "Paste the private key that belongs to the certificate.")
	case len(keys) == 0:
		return refuse("key", "This is not a complete private key in PEM format. Its first line has BEGIN and PRIVATE KEY.")
	case len(keys) > 1:
		return refuse("key", "This is more than one private key.")
	}

	i := slices.IndexFunc(certs, func(c *x509.Certificate) bool { return samePublicKey(c.PublicKey, keys[0].Public()) })
	if i < 0 {
		return refuse("key", "This key does not belong to the certificate.")
	}
	leaf := certs[i]
	switch {
	case leaf.IsCA && len(leaf.DNSNames) == 0:
		return refuse("certificate", "This is the certificate of an authority, not one for a website.")
	case now.After(leaf.NotAfter):
		return refuse("certificate", "This certificate expired on %s.", leaf.NotAfter.UTC().Format("2 Jan 2006, 15:04 UTC"))
	case now.Before(leaf.NotBefore):
		return refuse("certificate", "This certificate is not valid before %s.", leaf.NotBefore.UTC().Format("2 Jan 2006, 15:04 UTC"))
	case len(leaf.ExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny):
		return refuse("certificate", "This certificate is not meant for websites.")
	case leaf.VerifyHostname(domain) != nil:
		return refuse("certificate", "This certificate is not for %s. It is for %s.", domain, listNames(leaf.DNSNames))
	}

	chain := []*x509.Certificate{leaf}
	last := leaf
	for !isSelfSigned(last) {
		i := slices.IndexFunc(certs, func(c *x509.Certificate) bool { return !slices.Contains(chain, c) && last.CheckSignatureFrom(c) == nil })
		if i < 0 {
			break
		}
		last = certs[i]
		// Browsers have the roots that matter. One that issues for websites directly is most likely
		// private, and stays in the file so that uploadWarnings can tell.
		if !isSelfSigned(last) || len(chain) == 1 {
			chain = append(chain, last)
		}
	}
	var b bytes.Buffer
	for _, cert := range chain {
		pem.Encode(&b, &pem.Block{Type: certificateType, Bytes: cert.Raw})
	}
	der, err := x509.MarshalPKCS8PrivateKey(keys[0])
	if err != nil {
		return refuse("key", "This key cannot be used.")
	}
	pem.Encode(&b, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return uploaded{b.Bytes(), leaf}, nil
}

// uploadWarnings says what visitors may stumble over although nginx can use an
// uploaded certificate.
func uploadWarnings(data []byte, names []string) []string {
	chain := chainOf(data)
	if chain == nil {
		return nil
	}
	cert := chain[0]
	var warnings []string
	if left := uncovered(cert, names); len(left) > 0 {
		warnings = append(warnings, "The certificate is not for "+listNames(left)+", so visitors who use https there see a warning.")
	}
	switch {
	case isSelfSigned(cert):
		warnings = append(warnings, "The certificate is self-signed, so browsers warn about it.")
	case len(chain) == 1:
		warnings = append(warnings, "The certificate of its issuer is missing, so some visitors see a warning. Upload it together with the intermediate certificate that you got with it. If the issuer is an authority of your own that has none, browsers warn everybody who has not installed its root certificate.")
	case isSelfSigned(chain[1]):
		warnings = append(warnings, fmt.Sprintf("The certificate comes from the root %q, which you uploaded with it. If that is an authority of your own, browsers warn everybody who has not installed its root certificate.", describeCertificate("", cert).Issuer))
	}
	return warnings
}

// parseKey reads a private key, or says why it cannot be used.
func parseKey(block *pem.Block) (key crypto.Signer, reason string) {
	var parsed any
	var err error
	switch block.Type {
	case "RSA PRIVATE KEY":
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		parsed, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	}
	if err != nil {
		return nil, "The private key cannot be read. Copy the file again, completely."
	}
	switch k := parsed.(type) {
	case *rsa.PrivateKey:
		if bits := k.N.BitLen(); bits < minRSABits {
			return nil, fmt.Sprintf("This RSA key has only %d bits. It needs %d at least.", bits, minRSABits)
		}
		return k, ""
	case *ecdsa.PrivateKey:
		return k, ""
	}
	return nil, "Browsers do not support this kind of key. Use RSA or ECDSA."
}

func samePublicKey(a, b crypto.PublicKey) bool {
	key, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && key.Equal(b)
}

func isSelfSigned(cert *x509.Certificate) bool {
	return bytes.Equal(cert.RawIssuer, cert.RawSubject) && cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil
}

// listNames names at most ten.
func listNames(names []string) string {
	switch {
	case len(names) == 0:
		return "no domain at all"
	case len(names) > 10:
		return strings.Join(names[:10], ", ") + fmt.Sprintf(" and %d more", len(names)-10)
	}
	return strings.Join(names, ", ")
}

// leafOf returns the certificate in a file that also has its key, or nil if nginx
// could not use the file.
func leafOf(data []byte) *x509.Certificate {
	if chain := chainOf(data); chain != nil {
		return chain[0]
	}
	return nil
}

// chainOf is leafOf together with the certificates of the issuers that are in the file.
func chainOf(data []byte) []*x509.Certificate {
	pair, err := tls.X509KeyPair(data, data)
	if err != nil {
		return nil
	}
	chain := []*x509.Certificate{pair.Leaf}
	for _, der := range pair.Certificate[1:] {
		if cert, err := x509.ParseCertificate(der); err == nil {
			chain = append(chain, cert)
		}
	}
	return chain
}

// Fingerprint is the SHA-256 fingerprint of a certificate as browsers show it.
func Fingerprint(cert *x509.Certificate) string {
	return strings.ReplaceAll(fmt.Sprintf("% X", sha256.Sum256(cert.Raw)), " ", ":")
}

func describeCertificate(source string, cert *x509.Certificate) api.Certificate {
	issuer := cert.Issuer.CommonName
	if organization := strings.Join(cert.Issuer.Organization, ", "); organization != "" && organization != issuer {
		issuer = strings.TrimPrefix(organization+", "+issuer, ", ")
	}
	return api.Certificate{
		Source: source, Names: cert.DNSNames, Issuer: strings.TrimSuffix(issuer, ", "),
		NotBefore: cert.NotBefore, NotAfter: cert.NotAfter, Fingerprint: Fingerprint(cert),
	}
}
