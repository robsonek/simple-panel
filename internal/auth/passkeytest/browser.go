// Package passkeytest is a browser with an authenticator, in software, for tests of the code that
// works with passkeys. Its fields make it lie in each way that the panel has to notice.
package passkeytest

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
)

// The algorithms that Browser.Algorithm can have.
const (
	ES256 = -7
	EdDSA = -8
	ES384 = -35
	RS256 = -257
)

// Browser has a page open and an authenticator with all passkeys that were made in it. The zero value,
// with Origin, is one that does everything right.
type Browser struct {
	Origin string // of the page, for example "https://panel.example.com:8443"

	Algorithm int  // of new passkeys, ES256 if it is 0
	Synced    bool // new passkeys can be, and are, on several devices
	Counts    bool // it counts the signatures of each passkey

	Timeout time.Duration // how long the panel had it wait, the last time that it has asked

	// What the panel has to refuse.
	CrossOrigin bool                 // the page is in a frame of another site
	Absent      bool                 // nobody has touched the sensor
	Unverified  bool                 // nobody has checked who it was
	Careless    bool                 // the browser lets any page ask for any domain
	Statement   string               // the format of the statement about a new passkey, "none" if it is empty
	ClientData  func(map[string]any) // changes what is signed
	Answer      func(map[string]any) // changes the answer after it was signed

	keys []*key // the newest last
}

type key struct {
	id, user []byte
	domain   string
	signer   crypto.Signer
	synced   bool
	count    uint32
}

// The options that the panel sends, as far as an authenticator looks at them.
type options struct {
	PublicKey struct {
		Challenge string
		RPID      string `json:"rpId"`
		RP        struct{ ID, Name string }
		User      struct{ ID, Name, DisplayName string }

		Attestation      string
		UserVerification string
		Timeout          int
		PubKeyCredParams []struct {
			Type string
			Alg  int
		}
		AuthenticatorSelection               struct{ ResidentKey, UserVerification string }
		AllowCredentials, ExcludeCredentials []struct{ Type, ID string }
	}
}

func (b *Browser) read(asked []byte) (options, error) {
	var o options
	err := json.Unmarshal(asked, &o)
	if err == nil && len(decode(o.PublicKey.Challenge)) < 16 {
		err = fmt.Errorf("no challenge: %s", asked)
	}
	b.Timeout = time.Duration(o.PublicKey.Timeout) * time.Millisecond
	return o, err
}

func encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func decode(s string) []byte {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	return b
}

// Create makes a passkey, as navigator.credentials.create does, and returns the answer for the panel.
func (b *Browser) Create(asked []byte) (string, error) {
	o, err := b.read(asked)
	if err != nil {
		return "", err
	}
	want := o.PublicKey
	if err := b.mayAskFor(want.RP.ID); err != nil {
		return "", err
	}
	if want.Attestation != "none" || want.AuthenticatorSelection.ResidentKey != "required" || want.AuthenticatorSelection.UserVerification != "required" {
		return "", fmt.Errorf("the panel asks for less than it needs: %s", asked)
	}
	for _, k := range b.keys {
		for _, c := range want.ExcludeCredentials {
			if bytes.Equal(k.id, decode(c.ID)) {
				return "", errors.New("InvalidStateError: it has a passkey for this account")
			}
		}
	}
	algorithm := b.Algorithm
	if algorithm == 0 {
		algorithm = ES256
	}
	signer, public, err := newKey(algorithm)
	if err != nil {
		return "", err
	}
	k := &key{id: make([]byte, 20), user: decode(want.User.ID), domain: want.RP.ID, signer: signer, synced: b.Synced}
	if _, err := rand.Read(k.id); err != nil {
		return "", err
	}
	// As a real one does: an account has one for each domain.
	b.keys = slices.DeleteFunc(b.keys, func(old *key) bool { return old.domain == k.domain && bytes.Equal(old.user, k.user) })
	b.keys = append(b.keys, k)

	data := b.authenticatorData(k, 0x40)
	data = append(data, make([]byte, 16)...) // the model, which it does not tell
	data = binary.BigEndian.AppendUint16(data, uint16(len(k.id)))
	data = append(append(data, k.id...), public...)

	client, err := b.clientData("webauthn.create", want.Challenge)
	if err != nil {
		return "", err
	}
	statement := map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": data}
	if b.Statement != "" {
		signature, err := sign(k.signer, data, client)
		if err != nil {
			return "", err
		}
		format, certificate := strings.CutSuffix(b.Statement, " with a certificate")
		about := map[string]any{"alg": algorithm, "sig": signature}
		if certificate {
			about["x5c"] = []any{[]byte("certificate")}
		}
		statement["fmt"], statement["attStmt"] = format, about
	}
	object, err := webauthncbor.Marshal(statement)
	if err != nil {
		return "", err
	}
	return b.answer(k, map[string]any{
		"clientDataJSON": encode(client), "attestationObject": encode(object), "transports": []string{"internal", "hybrid", "something-new"},
	})
}

// Get signs with a passkey, as navigator.credentials.get does, and returns the answer for the panel.
// Without a list of allowed ones it takes the newest one for the domain.
func (b *Browser) Get(asked []byte) (string, error) {
	o, err := b.read(asked)
	if err != nil {
		return "", err
	}
	want := o.PublicKey
	if err := b.mayAskFor(want.RPID); err != nil {
		return "", err
	}
	if want.UserVerification != "required" {
		return "", fmt.Errorf("the panel does not ask who it is: %s", asked)
	}
	var found *key
	for _, k := range b.keys {
		allowed := len(want.AllowCredentials) == 0
		for _, c := range want.AllowCredentials {
			allowed = allowed || bytes.Equal(k.id, decode(c.ID))
		}
		if allowed && k.domain == want.RPID {
			found = k
		}
	}
	if found == nil {
		return "", errors.New("NotAllowedError: no passkey for " + want.RPID)
	}
	if b.Counts {
		found.count++
	}
	data := b.authenticatorData(found, 0)
	client, err := b.clientData("webauthn.get", want.Challenge)
	if err != nil {
		return "", err
	}
	signature, err := sign(found.signer, data, client)
	if err != nil {
		return "", err
	}
	return b.answer(found, map[string]any{
		"clientDataJSON": encode(client), "authenticatorData": encode(data), "signature": encode(signature), "userHandle": encode(found.user),
	})
}

// Copy returns another browser with the same passkeys, as somebody would have who has copied them.
func (b *Browser) Copy() *Browser {
	other := &Browser{Origin: b.Origin, Algorithm: b.Algorithm, Synced: b.Synced, Counts: b.Counts}
	for _, k := range b.keys {
		same := *k
		other.keys = append(other.keys, &same)
	}
	return other
}

// Rename makes the authenticator say another account for its newest passkey.
func (b *Browser) Rename(user []byte) { b.keys[len(b.keys)-1].user = user }

// Sync puts the newest passkey on several devices, or takes it from them.
func (b *Browser) Sync(synced bool) { b.keys[len(b.keys)-1].synced = synced }

// Passkeys returns how many the authenticator has.
func (b *Browser) Passkeys() int { return len(b.keys) }

// UserHandle returns what the authenticator knows the account of its newest passkey by.
func (b *Browser) UserHandle() []byte { return b.keys[len(b.keys)-1].user }

// mayAskFor is the rule of browsers: a page can use its own domain and those above it.
func (b *Browser) mayAskFor(domain string) error {
	page, err := url.Parse(b.Origin)
	if err != nil {
		return err
	}
	name := page.Hostname()
	if !b.Careless && (page.Scheme != "https" || name != domain && !strings.HasSuffix(name, "."+domain)) {
		return fmt.Errorf("SecurityError: %s cannot use passkeys of %q", b.Origin, domain)
	}
	return nil
}

func (b *Browser) authenticatorData(k *key, flags byte) []byte {
	if !b.Absent {
		flags |= 1
	}
	if !b.Unverified {
		flags |= 4
	}
	if k.synced {
		flags |= 8 | 16
	}
	domain := sha256.Sum256([]byte(k.domain))
	return binary.BigEndian.AppendUint32(append(domain[:], flags), k.count)
}

func (b *Browser) clientData(kind, challenge string) ([]byte, error) {
	data := map[string]any{"type": kind, "challenge": challenge, "origin": b.Origin, "crossOrigin": b.CrossOrigin}
	if b.ClientData != nil {
		b.ClientData(data)
	}
	return json.Marshal(data)
}

func (b *Browser) answer(k *key, response map[string]any) (string, error) {
	if b.Answer != nil {
		b.Answer(response)
	}
	text, err := json.Marshal(map[string]any{"id": encode(k.id), "rawId": encode(k.id), "type": "public-key", "response": response})
	return string(text), err
}

// newKey returns a key and its public part as COSE has it.
func newKey(algorithm int) (crypto.Signer, []byte, error) {
	var signer crypto.Signer
	var public map[int]any
	switch algorithm {
	case ES256, ES384:
		curve, id := elliptic.P256(), 1
		if algorithm == ES384 {
			curve, id = elliptic.P384(), 2
		}
		k, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		point, err := k.PublicKey.Bytes() // 4, X, Y
		if err != nil {
			return nil, nil, err
		}
		size := len(point) / 2
		signer, public = k, map[int]any{1: 2, 3: algorithm, -1: id, -2: point[1 : 1+size], -3: point[1+size:]}
	case EdDSA:
		p, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		signer, public = k, map[int]any{1: 1, 3: algorithm, -1: 6, -2: []byte(p)}
	case RS256:
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, nil, err
		}
		signer, public = k, map[int]any{1: 3, 3: algorithm, -1: k.N.Bytes(), -2: big.NewInt(int64(k.E)).Bytes()}
	default:
		return nil, nil, fmt.Errorf("the authenticator does not know the algorithm %d", algorithm)
	}
	data, err := webauthncbor.Marshal(public)
	return signer, data, err
}

// sign signs what an authenticator does: its own data and the hash of what the browser says.
func sign(signer crypto.Signer, data, client []byte) ([]byte, error) {
	hash := sha256.Sum256(client)
	message := slices.Concat(data, hash[:])
	if _, ok := signer.(ed25519.PrivateKey); ok {
		return signer.Sign(rand.Reader, message, crypto.Hash(0))
	}
	digest := sha256.Sum256(message)
	return signer.Sign(rand.Reader, digest[:], crypto.SHA256)
}

// Must returns what the browser has answered and ends the test if it has not.
func Must(t testing.TB, answer string, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return answer
}
