package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// A site can connect to the web server of this server, also with a closed network, and so could try the sign-in from inside: past
// a firewall, and past "simple-panel access allow" if that has an address of the server. Nobody uses the panel from there, so
// whatever comes from an address of the server itself is refused before anything else is looked at. That is also so for a proxy
// site that leads to the panel.

// serverAddressHeader has the address at which nginx got the request. Where somebody can send any header, nothing is asked about
// the address, see fromHere.
const serverAddressHeader = "X-Server-IP"

// connectionHeader has the other end of the connection to nginx. That is not the visitor for a request that comes through
// Cloudflare. The list of its addresses is a file, in which somebody can have entered one of this server.
const connectionHeader = "X-Connection-IP"

// ownFresh is how long the list of the addresses counts. They can change at any time.
const ownFresh = 5 * time.Second

// ownNetworks has the addresses of this server. The web process sees no network, so the agent tells them.
type ownNetworks struct {
	mu    sync.Mutex
	list  []netip.Prefix // nil if the agent has not told them yet
	tried time.Time
}

var errOwnUnknown = errors.New("the agent has not told the addresses of this server yet")

// own returns the list. While the agent does not answer, the last one counts.
func (s *server) own(ctx context.Context) ([]netip.Prefix, error) {
	s.ownAddresses.mu.Lock()
	defer s.ownAddresses.mu.Unlock()
	o := &s.ownAddresses
	if now := time.Now(); o.tried.IsZero() || now.Sub(o.tried) >= ownFresh || now.Before(o.tried) {
		// Whoever leaves must not end it for the others.
		answer, err := callAgent[api.ServerAddresses](context.WithoutCancel(ctx), s, api.OpServerAddresses, struct{}{})
		o.tried = time.Now()
		if err == nil && len(answer.Own) > 0 { // an error is in the log already
			o.list = answer.Own
		}
	}
	if o.list == nil {
		return nil, errOwnUnknown
	}
	return o.list, nil
}

// fromHere reports whether a request comes from this server itself: the visitor, or the other end of the connection. It is only
// asked about requests that nginx has passed on.
func (s *server) fromHere(r *http.Request, visitor netip.Addr) (bool, error) {
	ends := []netip.Addr{visitor}
	if values := r.Header.Values(connectionHeader); len(values) > 0 { // none if somebody keeps an earlier file of nginx, which has no Cloudflare either
		connection, err := netip.ParseAddr(values[0])
		if err != nil || len(values) > 1 {
			return false, fmt.Errorf("the other end of the connection is %q", values)
		}
		ends = append(ends, connection.Unmap().WithZone(""))
	}
	at, atErr := netip.ParseAddr(r.Header.Get(serverAddressHeader))
	for _, end := range ends {
		if end.IsLoopback() || end.IsUnspecified() || end.IsLinkLocalUnicast() {
			return true, nil // nobody can open the panel at a link-local address from elsewhere, because a browser cannot name the link
		}
		if atErr == nil && at.Unmap().WithZone("") == end {
			return true, nil
		}
	}
	own, err := s.own(r.Context())
	return slices.ContainsFunc(own, func(network netip.Prefix) bool { return slices.ContainsFunc(ends, network.Contains) }), err
}

// refuseFromHere answers a request that comes from this server, or of which that is not known, and reports whether it has. The
// answer is plain text: no page is made for it.
func (s *server) refuseFromHere(w http.ResponseWriter, r *http.Request, addr netip.Addr) bool {
	here, err := s.fromHere(r, addr)
	switch {
	case here:
		w.Header().Set(api.FromHereHeader, "refused")
		http.Error(w, "The panel does not answer this server itself. Open it on another computer.", http.StatusForbidden)
	case err != nil:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "The panel is not ready yet, because its agent does not answer. Try again in a moment. If this stays, run on the server: sudo journalctl -u simple-panel-agent", http.StatusServiceUnavailable)
	default:
		return false
	}
	return true
}
