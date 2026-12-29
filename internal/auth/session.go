package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

const (
	// The __Host- prefix makes browsers refuse the cookie from another host, for
	// another path or over plain HTTP.
	cookieName = "__Host-simple_panel"

	sessionIdle = time.Hour
	sessionLife = 12 * time.Hour

	// lastSeenEvery limits how often a session is written. The stored time is
	// too old by at most this much, so a session can end that much early.
	lastSeenEvery = time.Minute

	tokenSize = 32
)

// ErrNoSession means that the request, or the caller, is not logged in.
var ErrNoSession = errors.New("not logged in")

// Session is a logged-in user.
type Session struct {
	UserID   int64
	Login    string
	Language string // that the account wants, or "" for that of the browser

	tokenHash []byte
}

// ID tells a session from every other one, for what somebody else keeps about it. It is made of the hash of the token, so nobody
// can sign in with it, and it is another one after ChangePassword.
func (s *Session) ID() string { return sessionOwner(s.tokenHash) }

// SessionID is the ID of the session that a cookie from ChangePassword goes on with.
func SessionID(cookie *http.Cookie) string { return sessionOwner(tokenHash(cookie.Value)) }

// newToken returns an unguessable token. Only its tokenHash may be stored.
func newToken(random io.Reader) (string, error) {
	raw := make([]byte, tokenSize)
	if _, err := io.ReadFull(random, raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func tokenHash(token string) []byte {
	hash := sha256.Sum256([]byte(token))
	return hash[:]
}

func sessionCookie(token string) *http.Cookie {
	return &http.Cookie{
		Name: cookieName, Value: token, Path: "/",
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
}

// ExpiredCookie returns the cookie that makes a browser forget its session.
func ExpiredCookie() *http.Cookie {
	c := sessionCookie("")
	c.MaxAge = -1
	return c
}

// startSession uses up the code that u was checked with and logs u in. It
// returns ErrInvalidCredentials if the code or the credentials stopped being
// valid after the check.
func (s *Service) startSession(ctx context.Context, u store.User, c store.Code) (*http.Cookie, error) {
	token, err := newToken(s.random)
	if err != nil {
		return nil, err
	}
	now := s.now()
	err = s.store.StartSession(ctx, u, c, tokenHash(token), now, now.Add(-sessionLife), now.Add(-sessionIdle))
	if err != nil {
		return nil, invalidIfStale(err)
	}
	return sessionCookie(token), nil
}

// SessionFromRequest returns the session of a request, or ErrNoSession. A
// session ends after an hour without requests, and twelve hours after the login.
func (s *Service) SessionFromRequest(r *http.Request) (*Session, error) {
	session, err := s.requestSession(r)
	if err != nil {
		return nil, err
	}
	if now := s.now(); now.Sub(session.LastSeenAt) >= lastSeenEvery {
		// Without room on the disk, all pages have to go on that only read. The session then
		// ends an hour after the last time that could be stored.
		if err := s.store.TouchSession(r.Context(), session.TokenHash, now); err != nil {
			slog.Error("it cannot be stored that a session is used", "error", err)
		}
	}
	return newSession(session), nil
}

// PeekSession is SessionFromRequest for a request that the browser makes by itself,
// again and again. The session does not live longer for it: nobody may be there.
func (s *Service) PeekSession(r *http.Request) (*Session, error) {
	session, err := s.requestSession(r)
	if err != nil {
		return nil, err
	}
	return newSession(session), nil
}

func newSession(s store.Session) *Session {
	return &Session{UserID: s.User.ID, Login: s.User.Login, Language: s.User.Language, tokenHash: s.TokenHash}
}

func (s *Service) requestSession(r *http.Request) (store.Session, error) {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return store.Session{}, ErrNoSession
	}
	return s.liveSession(r.Context(), tokenHash(cookie.Value))
}

func (s *Service) liveSession(ctx context.Context, hash []byte) (store.Session, error) {
	session, err := s.store.SessionByHash(ctx, hash)
	if errors.Is(err, store.ErrNotFound) {
		return store.Session{}, ErrNoSession
	}
	if err != nil {
		return store.Session{}, err
	}
	now := s.now()
	if now.Sub(session.CreatedAt) >= sessionLife || now.Sub(session.LastSeenAt) >= sessionIdle {
		if err := s.store.DeleteSession(ctx, hash); err != nil {
			return store.Session{}, fmt.Errorf("expired session: %w", err)
		}
		return store.Session{}, ErrNoSession
	}
	return session, nil
}

// Logout ends the session. The response should also set ExpiredCookie.
func (s *Service) Logout(ctx context.Context, session *Session) error {
	return s.store.DeleteSession(ctx, session.tokenHash)
}
