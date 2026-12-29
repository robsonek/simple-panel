package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

var (
	cheap  = argonParams{memory: 8, time: 1, threads: 1}
	home   = netip.MustParseAddr("192.0.2.1")
	office = netip.MustParseAddr("192.0.2.2")
)

const goodPassword = "correct horse battery"

// panel is a service on a fresh database whose clock only moves by hand.
type panel struct {
	*Service
	t    *testing.T
	path string
	time time.Time

	accounts map[string]*account // by login, as they are now
}

func newPanel(t *testing.T) *panel {
	t.Helper()
	p := &panel{accounts: map[string]*account{}, t: t, path: filepath.Join(t.TempDir(), "panel.db"), time: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	db, err := store.Open(p.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p.Service = newService(db, func() time.Time { return p.time }, rand.Reader, cheap)
	return p
}

func (p *panel) sleep(d time.Duration) { p.time = p.time.Add(d) }

type account struct {
	login, password string
	totp            TOTP
	recovery        []string
}

// account creates an account, and moves the clock so that the code used for it
// is not the current one any more.
func (p *panel) account(login string) *account {
	p.t.Helper()
	token, err := p.CreateAccountToken(p.t.Context(), login)
	if err != nil {
		p.t.Fatal(err)
	}
	return p.redeem(token, login, goodPassword)
}

func (p *panel) redeem(token, login, password string) *account {
	p.t.Helper()
	pending, err := p.PendingSetup(p.t.Context(), token)
	if err != nil {
		p.t.Fatal(err)
	}
	codes, _, err := p.RedeemSetupToken(p.t.Context(), token, login, password, pending.TOTP.Code(p.time))
	if err != nil {
		p.t.Fatal(err)
	}
	p.sleep(totpPeriod)
	p.accounts[login] = &account{login, password, pending.TOTP, codes}
	return p.accounts[login]
}

// login logs in with a fresh code and returns the session.
func (p *panel) login(a *account) (*Session, *http.Cookie) {
	p.t.Helper()
	p.sleep(totpPeriod)
	cookie, _, err := p.Login(p.t.Context(), a.login, a.password, a.totp.Code(p.time), home, "")
	if err != nil {
		p.t.Fatal(err)
	}
	s, err := p.session(cookie)
	if err != nil {
		p.t.Fatal(err)
	}
	return s, cookie
}

func (p *panel) session(cookie *http.Cookie) (*Session, error) {
	r := httptest.NewRequestWithContext(p.t.Context(), "GET", "/", nil)
	r.AddCookie(cookie)
	return p.SessionFromRequest(r)
}

// stored reports whether the database files contain data.
func (p *panel) stored(data []byte) bool {
	p.t.Helper()
	for _, name := range []string{p.path, p.path + "-wal"} {
		content, err := os.ReadFile(name)
		if err != nil {
			p.t.Fatal(err)
		}
		if bytes.Contains(content, data) {
			return true
		}
	}
	return false
}

// occupyHashSlots makes every password computation wait until the test ends or
// the returned function is called.
func occupyHashSlots(t *testing.T) (release func()) {
	for range cap(hashSlots) {
		hashSlots <- struct{}{}
	}
	released := false
	release = func() {
		if !released {
			released = true
			for range cap(hashSlots) {
				<-hashSlots
			}
		}
	}
	t.Cleanup(release)
	return release
}

// impatient is a context that ends while a caller waits for a hash slot.
func impatient(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}
