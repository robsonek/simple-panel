package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net/http"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

// Anybody can enter five wrong passwords for a login that he knows, and nobody else can use that
// account with a password then. So that this does not keep its owner out, a browser that he has
// signed in with has attempts of its own. It proves that with a cookie, which opens nothing: whoever
// has a copy of it can try five passwords in fifteen minutes, as everybody can.
//
// The cookie is signed with the hash of the password, whose salt nobody knows. So it needs no place
// in the database, and a new password ends it.

const (
	knownName = "__Host-known"
	knownLife = 90 * 24 * time.Hour

	knownNonce = 16
	knownBytes = knownNonce + 8 + sha256.Size // with the time at which it ends
)

// KnownBrowser returns the cookie by which LoginKnown knows a browser again. Only whoever has just
// signed in as this account, or changed its password, may get it.
func (s *Service) KnownBrowser(ctx context.Context, login string) (*http.Cookie, error) {
	u, err := s.store.UserByLogin(ctx, login)
	if err != nil {
		return nil, err
	}
	value := make([]byte, knownNonce, knownBytes)
	if _, err := io.ReadFull(s.random, value); err != nil {
		return nil, err
	}
	value = binary.BigEndian.AppendUint64(value, uint64(s.now().Add(knownLife).Unix()))
	value = append(value, knownSum(u, value)...)
	return &http.Cookie{
		Name: knownName, Value: base64.RawURLEncoding.EncodeToString(value), Path: "/", MaxAge: int(knownLife / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}, nil
}

// KnownMark returns what a request has of KnownBrowser, for LoginKnown.
func KnownMark(r *http.Request) string {
	cookie, err := r.Cookie(knownName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

// knownBrowser returns what tells the browser with this mark from all others of the account, or "" if
// the mark is not one for it.
func (s *Service) knownBrowser(u store.User, mark string) string {
	if u.ID == 0 { // everybody knows the hash of the dummy
		return ""
	}
	value, err := base64.RawURLEncoding.Strict().DecodeString(mark)
	if err != nil || len(value) != knownBytes {
		return ""
	}
	said, sum := value[:knownNonce+8], value[knownNonce+8:]
	if !hmac.Equal(sum, knownSum(u, said)) || s.now().Unix() >= int64(binary.BigEndian.Uint64(said[knownNonce:])) {
		return ""
	}
	return string(said)
}

func knownSum(u store.User, said []byte) []byte {
	sum := hmac.New(sha256.New, []byte(u.PasswordHash))
	sum.Write([]byte("a browser that is known\x00"))
	sum.Write(binary.BigEndian.AppendUint64(nil, uint64(u.ID)))
	sum.Write(said)
	return sum.Sum(nil)
}
