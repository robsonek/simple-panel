package web

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// fromNginx sends a request as nginx does, for a visitor from an address that has reached the server at another one.
func (p *panel) fromNginx(method, path, visitor, at string) *http.Response {
	r := httptest.NewRequestWithContext(p.t.Context(), method, path, nil)
	r = r.WithContext(contextWithLocalAddr(r.Context(), &net.UnixAddr{Name: "s", Net: "unix"}))
	r.Header.Set("X-Real-IP", visitor)
	if at != "" {
		r.Header.Set(serverAddressHeader, at)
	}
	if p.cookie != nil {
		r.AddCookie(p.cookie)
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w.Result()
}

func TestNothingOnThisServerReachesThePanel(t *testing.T) {
	p := newPanel(t)
	asked := 0
	own, fails := []string{"127.0.0.0/8", "::1/128", "198.51.100.7/32", "10.0.0.5/32", "2001:db8:7::7/128", "10.5.0.0/16"}, false
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op != api.OpServerAddresses {
			return nil, nil
		}
		asked++
		if fails {
			return nil, rpc.Failed("no", nil)
		}
		var answer api.ServerAddresses
		for _, network := range own {
			answer.Own = append(answer.Own, netip.MustParsePrefix(network))
		}
		return answer, nil
	})
	p.account("admin")
	if res := p.post("/login", "login", p.login, "password", p.password, "code", p.code()); !res.redirectsTo("/") {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	look := func(when, visitor, at string, want int) {
		t.Helper()
		// The session does not matter: somebody may have stolen it by way of a site.
		for _, path := range []string{"/login", "/sites", "/static/x", "/setup/x", "/no/such/page"} {
			res := p.fromNginx("GET", path, visitor, at)
			refused := res.Header.Get(api.FromHereHeader) != ""
			if refused != (want == 403) || want == 403 && (res.StatusCode != 403 || len(res.Cookies()) > 0) || want == 503 && res.StatusCode != 503 || want == 200 && res.StatusCode >= 500 {
				t.Errorf("%s: %s from %s at %s: %d, refused %v, want %d", when, path, visitor, at, res.StatusCode, refused, want)
			}
		}
	}
	fails = true
	look("without an answer", "203.0.113.9", "198.51.100.7", 503)
	for _, visitor := range []string{"127.0.0.1", "127.8.8.8", "::1", "::ffff:127.0.0.1", "0.0.0.0", "fe80::1", "169.254.1.1"} {
		look("without an answer", visitor, "198.51.100.7", 403)
	}
	look("without an answer, at the same address", "198.51.100.7", "198.51.100.7", 403)
	look("without an answer, at the same address", "2001:db8:7::7", "2001:db8:7::7", 403)
	// Nobody waits for longer than the agent needs, so the next request asks again.
	fails, asked = false, 0
	look("somebody else", "203.0.113.9", "198.51.100.7", 200)
	for _, visitor := range []string{"198.51.100.7", "::ffff:198.51.100.7", "10.0.0.5", "10.5.77.1", "2001:db8:7::7"} {
		look("at another address of the server", visitor, "192.0.2.80", 403)
	}
	for _, visitor := range []string{"198.51.100.8", "10.0.0.6", "2001:db8:7::8"} {
		look("a neighbour", visitor, "198.51.100.7", 200)
	}
	if asked != 1 {
		t.Errorf("the agent was asked %d times", asked)
	}
	// Addresses can change, and the last answer counts while there is no new one.
	own = append(own, "198.51.100.8/32")
	p.ownAddresses.tried = time.Now().Add(-ownFresh)
	look("a new address", "198.51.100.8", "198.51.100.7", 403)
	fails, p.ownAddresses.tried = true, time.Now().Add(-ownFresh)
	look("the agent has gone", "198.51.100.8", "198.51.100.7", 403)
	look("the agent has gone", "203.0.113.9", "198.51.100.7", 200)
}

// Whoever leaves must not end the question for those that wait for the same answer.
func TestTheQuestionForTheAddressesOutlivesItsVisitor(t *testing.T) {
	p := newPanel(t)
	var asked atomic.Int32
	begun, answer := make(chan struct{}, 10), make(chan struct{})
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op != api.OpServerAddresses {
			return nil, nil
		}
		asked.Add(1)
		begun <- struct{}{}
		<-answer
		return api.ServerAddresses{Own: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}, nil
	})
	visit := func(ctx context.Context) <-chan int {
		status := make(chan int, 1)
		r := httptest.NewRequestWithContext(contextWithLocalAddr(ctx, &net.UnixAddr{Name: "s", Net: "unix"}), "GET", "/login", nil)
		r.Header.Set("X-Real-IP", "203.0.113.9")
		go func() {
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			status <- w.Code
		}()
		return status
	}
	ctx, leave := context.WithCancel(t.Context())
	first := visit(ctx)
	<-begun
	second := visit(t.Context())
	leave()
	close(answer)
	<-first
	if status := <-second; status != 200 || asked.Load() != 1 {
		t.Errorf("the other one gets %d, and the agent was asked %d times", status, asked.Load())
	}
}

// Somebody who has the panel at a port of his own computer, as developers have, uses no nginx.
func TestWithoutNginxNobodyIsFromHere(t *testing.T) {
	p := newPanel(t)
	r := httptest.NewRequest("GET", "/login", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	if res := p.send(r); res.StatusCode != 200 {
		t.Errorf("%d", res.StatusCode)
	}
}
