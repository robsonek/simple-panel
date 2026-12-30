package ident

import (
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

const (
	maxSSHKeyLen = 8192
	minRSABits   = 3072
)

// SSHKey is one authorized_keys line holding a public key and an optional
// comment, without options. It is rebuilt from the parsed key.
type SSHKey struct{ line string }

func ParseSSHKey(s string) (SSHKey, error) { return parseSSHKey(s, minRSABits) }

// ParsePresentSSHKey is ParseSSHKey for a key with which somebody logs in already. How long it has to be is up to the SSH
// server.
func ParsePresentSSHKey(s string) (SSHKey, error) { return parseSSHKey(s, 0) }

func parseSSHKey(s string, minRSA int) (SSHKey, error) {
	fail := func(reason string, values ...any) (SSHKey, error) {
		return SSHKey{}, invalid("SSH key", s, reason, values...)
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
		if !ok || public.N.BitLen() < minRSA {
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

// parts returns the type of the key, the key itself in base64 and the comment.
func (k SSHKey) parts() (keyType, blob, comment string) {
	keyType, rest, _ := strings.Cut(k.line, " ")
	blob, comment, _ = strings.Cut(rest, " ")
	return keyType, blob, comment
}

// Type returns the algorithm, for example "ssh-ed25519".
func (k SSHKey) Type() string {
	keyType, _, _ := k.parts()
	return keyType
}

// Comment returns the comment, or "" if there is none.
func (k SSHKey) Comment() string {
	_, _, comment := k.parts()
	return comment
}

// Bare returns the key without its comment. The same key is then equal, whoever
// wrote it down.
func (k SSHKey) Bare() SSHKey {
	keyType, blob, _ := k.parts()
	if blob == "" {
		return SSHKey{}
	}
	return SSHKey{keyType + " " + blob}
}

// Fingerprint returns the SHA-256 fingerprint as ssh and ssh-keygen show it.
func (k SSHKey) Fingerprint() string {
	_, blob, _ := k.parts()
	data, err := base64.StdEncoding.DecodeString(blob)
	if err != nil || len(data) == 0 {
		return ""
	}
	sum := sha256.Sum256(data)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// MaxSSHKeyName is the longest name for a key, in characters.
const MaxSSHKeyName = 64

// CheckSSHKeyName checks what the panel calls a key. The error is safe to show
// next to a form field.
func CheckSSHKeyName(s string) error {
	if strings.TrimSpace(s) == "" {
		return invalid("name", s, "it is empty")
	}
	return CheckLine("name", s, MaxSSHKeyName)
}

// CheckLine checks a text of one line for people, called what in the error. It may
// be empty.
func CheckLine(what, s string, max int) error {
	fail := func(reason string, values ...any) error { return invalid(what, s, reason, values...) }
	switch {
	case strings.TrimSpace(s) != s:
		return fail("it starts or ends with a space")
	case utf8.RuneCountInString(s) > max:
		return fail("it is longer than %d characters", max)
	// Formatting characters could hide or reorder text.
	case hasControl(s) || strings.ContainsFunc(s, func(r rune) bool { return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) }):
		return fail("use one line without control or formatting characters")
	}
	return nil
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
