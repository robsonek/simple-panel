package ident

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// line renders a public key without the type check ParseSSHKey applies.
func line(t *testing.T, key any) string {
	t.Helper()
	pub, err := ssh.NewPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(string(ssh.MarshalAuthorizedKey(pub)), "\n")
}

// skLine builds a security-key public key, which ssh cannot generate.
func skLine(keyType string, fields ...[]byte) string {
	var blob []byte
	for _, f := range append([][]byte{[]byte(keyType)}, fields...) {
		blob = append(blob, ssh.Marshal(struct{ B []byte }{f})...)
	}
	return keyType + " " + base64.StdEncoding.EncodeToString(blob)
}

func TestParseSSHKey(t *testing.T) {
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecPoint, err := ec.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	rsaKey := func(bits int) string {
		k, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		return line(t, &k.PublicKey)
	}
	ed := line(t, edPub)
	blob := strings.Fields(ed)[1]
	ecLine := line(t, &ec.PublicKey)
	rsa3072 := rsaKey(3072)
	skEd := skLine("sk-ssh-ed25519@openssh.com", edPub, []byte("ssh:"))
	skEC := skLine("sk-ecdsa-sha2-nistp256@openssh.com", []byte("nistp256"), ecPoint, []byte("ssh:"))

	runParse(t, ParseSSHKey, []parseCase{
		{ed, ed, true},
		{ed + " user@host", ed + " user@host", true},
		{"  " + ed + "   my  laptop \r\n", ed + " my  laptop", true},
		{strings.Replace(ed, " ", "\t", 1), "", false},
		{ecLine, ecLine, true},
		{rsa3072, rsa3072, true},
		{skEd, skEd, true},
		{skEC, skEC, true},
		{rsaKey(2048), "", false},
		{`command="id" ` + ed, "", false},
		{`command="id" ` + blob, "", false},
		{"command=id " + blob, "", false},
		{"restrict " + ed, "", false},
		{"no-pty,from=10.0.0.1 " + ed, "", false},
		{"ssh-rsa " + blob, "", false},
		{blob, "", false},
		{"ssh-ed25519", "", false},
		{"ssh-ed25519 AAAA", "", false},
		{"ssh-dss AAAAB3NzaC1kc3M=", "", false},
		{ed + "\n" + ed, "", false},
		{"# note\n" + ed, "", false},
		{"garbage\n" + ed, "", false},
		{ed + " a\x00b", "", false},
		{ed + " a\xffb", "", false},
		{ed + " " + strings.Repeat("c", 9000), "", false},
		{"", "", false},
	})
}
