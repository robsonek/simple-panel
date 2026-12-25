package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"sync"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
)

const (
	contentSecurityPolicy = "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

	maxBody = 64 << 10 // bytes in a request, unless its route has largeForm
)

// visit is what is known about a request besides the request itself.
type visit struct {
	addr    netip.Addr
	session *auth.Session // nil on public routes and before the check

	// The answer of the agent about all sites, which several parts of a page need.
	checking   sync.Once
	checked    api.SiteCheck
	checkError error
}

type visitKey struct{}

func visitOf(r *http.Request) *visit { return r.Context().Value(visitKey{}).(*visit) }

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "same-origin") // a setup link must not leak
	header.Set("Cache-Control", "no-store")      // static files replace it

	addr, err := clientAddr(r)
	r = r.WithContext(context.WithValue(r.Context(), visitKey{}, &visit{addr: addr}))
	defer func() {
		switch v := recover(); v {
		case nil:
		case http.ErrAbortHandler:
			panic(v)
		default:
			s.fail(w, r, fmt.Errorf("panic: %v\n%s", v, debug.Stack()))
		}
	}()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.handler.ServeHTTP(w, r)
}

// clientAddr returns the address of the client. Everybody who can open a TCP
// connection can also send any header, so X-Real-IP counts only on a Unix
// socket, where the peer has no address of its own.
func clientAddr(r *http.Request) (netip.Addr, error) {
	var addr netip.Addr
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if local != nil && local.Network() == "unix" {
		values := r.Header.Values("X-Real-IP")
		if len(values) != 1 {
			return addr, fmt.Errorf("%d X-Real-IP headers, the reverse proxy must set exactly one", len(values))
		}
		var err error
		if addr, err = netip.ParseAddr(values[0]); err != nil {
			return addr, fmt.Errorf("X-Real-IP from the reverse proxy: %w", err)
		}
	} else {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return addr, fmt.Errorf("address of the client: %w", err)
		}
		addr = peer.Addr()
	}
	return addr.Unmap().WithZone(""), nil
}

// statusError is an error that the user caused and may read.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string { return e.message }

// fail answers a request with an error page. Only a statusError shows its text;
// the details of an unexpected error go to the log.
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var known *statusError
	var full *store.FullError
	switch {
	case errors.Is(err, auth.ErrNoSession):
		toLogin(w, r)
		return
	case errors.As(err, &known):
	case errors.Is(err, store.ErrNotFound):
		known = &statusError{http.StatusNotFound, "This page does not exist."}
	case r.Context().Err() != nil:
		return // the client has left, which is also the likely reason of err
	case errors.As(err, &full):
		s.Log.Error("the disk is full", "route", r.Pattern, "error", err)
		text := "The disk of the server is full, so the panel cannot store anything. "
		if full.Freed {
			text += "It has just freed the small reserve that it keeps for this, so try the same once more, and then disable or delete what fills the disk. If it does not work, free"
		} else {
			text += "Free"
		}
		known = &statusError{http.StatusInsufficientStorage, text + " some space over SSH, for example by deleting backups that are older than 7 days: sudo simple-panel backup retention --days 7. That also counts for the remote place from the next backup on, until you set the days back. If this server has taken over the backups of a lost one, it counts for those too, so take a number that is large enough for them. More about that is in docs/backups.md, \"The disk is full\"."}
	default:
		// Not the path: that of a setup link is secret.
		s.Log.Error("request failed", "route", r.Pattern, "error", err)
		known = &statusError{http.StatusInternalServerError, "The panel could not do this. The reason is in its log on the server."}
	}
	err = s.render(w, r, known.status, "error", http.StatusText(known.status), known.message)
	if err != nil {
		s.Log.Error("error page", "error", err)
		http.Error(w, known.message, known.status)
	}
}

func toLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") != "" {
		// htmx would follow a redirect and put the login page into the fragment.
		w.Header().Set("HX-Redirect", "/login")
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
