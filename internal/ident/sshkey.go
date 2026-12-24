package ident

import (
	"crypto/rsa"
	"encoding/base64"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	maxSSHKeyLen = 8192
	minRSABits   = 3072
)

// SSHKey is one authorized_keys line holding a public key and an optional
// comment, without options. It is rebuilt from the parsed key.
type SSHKey struct{ line string }

func ParseSSHKey(s string) (SSHKey, error) {
	fail := func(reason string) (SSHKey, error) {
		return SSHKey{}, invalid("SSH key", s, reason)
	}
	// A .pub file ends with a newline; any line break left after this is a
	// second line.
	in := strings.TrimSpace(s)
	if len(in) > maxSSHKeyLen {
		return fail("the key is too long")
	}
	if hasControl(in) {
		return fail("paste a single line without control characters")
	}
	key, comment, options, _, err := ssh.ParseAuthorizedKey([]byte(in))
	if err != nil {
		return fail("not a public key")
	}
	if len(options) > 0 {
		return fail("options before the key type are not allowed")
	}
	switch key.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256,
		ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
	case ssh.KeyAlgoRSA:
		wrapped, ok := key.(ssh.CryptoPublicKey)
		if !ok {
			return fail("not a usable RSA key")
		}
		public, ok := wrapped.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || public.N.BitLen() < minRSABits {
			return fail("RSA keys need at least 3072 bits; prefer ssh-ed25519")
		}
	default:
		return fail("use an ssh-ed25519, ECDSA, security key or RSA public key")
	}
	line := key.Type() + " " + base64.StdEncoding.EncodeToString(key.Marshal())
	if comment != "" {
		line += " " + comment
	}
	return SSHKey{line}, nil
}

func (k SSHKey) String() string { return k.line }

// Type returns the kind of the key, such as "ssh-ed25519".
func (k SSHKey) Type() string {
	kind, _, _ := strings.Cut(k.line, " ")
	return kind
}

// RSABits returns the size of an RSA key, and 0 for all others.
func (k SSHKey) RSABits() int {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k.line))
	if err != nil {
		return 0
	}
	wrapped, ok := key.(ssh.CryptoPublicKey)
	if !ok {
		return 0
	}
	public, ok := wrapped.CryptoPublicKey().(*rsa.PublicKey)
	if !ok {
		return 0
	}
	return public.N.BitLen()
}

func (k SSHKey) MarshalJSON() ([]byte, error) { return marshalString("SSH key", k.line) }

func (k *SSHKey) UnmarshalJSON(data []byte) error {
	return unmarshalString(k, data, ParseSSHKey)
}
