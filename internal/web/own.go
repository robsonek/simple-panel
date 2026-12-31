package web

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// A site can connect to the web server of this server, and so could try the sign-in from inside: past
// a firewall, and past "simple-panel access allow" if that has an address of the server. Nobody uses the panel from there, so
// whatever comes from an address of the server itself is refused before anything else is looked at. That is also so for a proxy
// site that leads to the panel.

// serverAddressHeader has the address at which nginx got the request. Where somebody can send any header, nothing is asked about
// the address, see fromHere.
const serverAddressHeader = "X-Server-IP"

// ownFresh is how long a list of the addresses counts. They can change at any time.
const ownFresh = 5 * time.Second

// ownNetworks has the addresses of this server. The web process sees no network, so the agent tells them.
type ownNetworks struct {
	mu    sync.Mutex
	list  []netip.Prefix // nil if the agent has not told them yet
	kept  []netip.Prefix // what the file has, see Deps.OwnAddresses
	tried time.Time
}

var errOwnUnknown = errors.New("the agent has not told the addresses of this server yet")

// own returns the list. While the agent does not answer, the last one counts. Without any, nobody gets in, so the next request
// asks again at once; only those that have waited for the same question take its answer.
func (s *server) own(ctx context.Context) ([]netip.Prefix, error) {
	came := time.Now()
	s.ownAddresses.mu.Lock()
	defer s.ownAddresses.mu.Unlock()
	o := &s.ownAddresses
	due := o.tried.Before(came)
	if now := time.Now(); o.list != nil {
		due = now.Sub(o.tried) >= ownFresh || now.Before(o.tried)
	}
	if due {
		// Whoever leaves must not end it for the others.
		answer, err := callAgent[api.ServerAddresses](context.WithoutCancel(ctx), s, api.OpServerAddresses, struct{}{})
		o.tried = time.Now()
		if err == nil && len(answer.Own) > 0 { // an error is in the log already
			o.list = answer.Own
			s.keepOwn()
		}
	}
	if o.list == nil {
		return nil, errOwnUnknown
	}
	return o.list, nil
}

// keptOwn takes what the panel knew before its restart. An agent that is being restarted as well first ends its operation, which
// can take a quarter of an hour, and nobody would get in until then. The agent is still asked at the first request.
func (s *server) keptOwn() {
	if s.OwnAddresses == "" {
		return
	}
	var list []netip.Prefix
	data, err := os.ReadFile(s.OwnAddresses)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err == nil {
		err = json.Unmarshal(data, &list)
	}
	if err != nil {
		s.Log.Warn("the addresses of this server from before the restart cannot be read, so the panel waits for the agent", "error", err)
		return
	}
	if len(list) > 0 {
		s.ownAddresses.list, s.ownAddresses.kept = list, list
	}
}

// keepOwn writes the list for the next start if it is another one. A file that cannot be written goes: an earlier list could lack
// an address, and without any, the next start waits for the agent.
func (s *server) keepOwn() {
	o := &s.ownAddresses
	if s.OwnAddresses == "" || slices.Equal(o.list, o.kept) {
		return
	}
	next := s.OwnAddresses + ".new"
	data, err := json.Marshal(o.list)
	if err == nil {
		err = os.WriteFile(next, data, 0o600)
	}
	if err == nil {
		err = os.Rename(next, s.OwnAddresses)
	}
	if err != nil {
		o.kept = nil // so it is tried again
		s.Log.Warn("the addresses of this server cannot be kept for the next start of the panel", "error", errors.Join(err, os.RemoveAll(s.OwnAddresses)))
		return
	}
	o.kept = o.list
}

// fromHere reports whether a request comes from this server itself. It is only asked about requests that nginx has passed on.
func (s *server) fromHere(r *http.Request, addr netip.Addr) (bool, error) {
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() {
		return true, nil // nobody can open the panel at a link-local address from elsewhere, because a browser cannot name the link
	}
	if at, err := netip.ParseAddr(r.Header.Get(serverAddressHeader)); err == nil && at.Unmap().WithZone("") == addr {
		return true, nil
	}
	own, err := s.own(r.Context())
	return slices.ContainsFunc(own, func(network netip.Prefix) bool { return network.Contains(addr) }), err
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
		w.Header().Set("Retry-After", "1")
		http.Error(w, "The panel is not ready yet, because its agent does not answer. Try again in a moment. If this stays, run on the server: sudo journalctl -u simple-panel-agent", http.StatusServiceUnavailable)
	default:
		return false
	}
	return true
}
