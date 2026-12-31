package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// Whoever controls a name decides about the answer. He must not be able to have
// the agent, which is root, look at anything else.
func TestFetchStaysWithTheNameAndTheAddress(t *testing.T) {
	var asked []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		asked = append(asked, scheme+"://"+r.Host+r.URL.Path)
		switch r.URL.Path {
		case "/file":
			w.Write([]byte("proof"))
		case "/https":
			http.Redirect(w, r, "https://"+r.Host+"/file", http.StatusMovedPermanently)
		case "/elsewhere":
			http.Redirect(w, r, "http://other.test/file", http.StatusFound)
		case "/private":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		case "/port":
			http.Redirect(w, r, "http://"+r.Host+":3306/", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/large":
			w.Write([]byte(strings.Repeat("x", 1<<20)))
		}
	})
	plain, secure := httptest.NewServer(handler), httptest.NewTLSServer(handler)
	defer plain.Close()
	defer secure.Close()
	var dialled []string
	old := dialWeb
	t.Cleanup(func() { dialWeb = old })
	dialWeb = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialled = append(dialled, address)
		server := plain
		if strings.HasSuffix(address, ":443") {
			server = secure
		}
		return old(ctx, network, server.Listener.Addr().String())
	}
	to := netip.MustParseAddr("203.0.113.9")
	for path, want := range map[string]struct {
		status, size int
		asked        []string
	}{
		"/file":      {200, 5, []string{"http://a.test/file"}},
		"/https":     {200, 5, []string{"http://a.test/https", "https://a.test/file"}},
		"/elsewhere": {302, 0, []string{"http://a.test/elsewhere"}},
		"/private":   {302, 0, []string{"http://a.test/private"}},
		"/port":      {302, 0, []string{"http://a.test/port"}},
		"/loop":      {302, 0, []string{"http://a.test/loop", "http://a.test/loop", "http://a.test/loop", "http://a.test/loop"}},
		"/large":     {200, maxFetch, []string{"http://a.test/large"}},
	} {
		asked, dialled = nil, nil
		status, body, err := fetchFrom(t.Context(), to, "a.test", path)
		if err != nil || status != want.status || want.status == 200 && len(body) != want.size || !slices.Equal(asked, want.asked) {
			t.Errorf("%s: %d, %d bytes, %v, asked for %q", path, status, len(body), err, asked)
		}
		for _, address := range dialled {
			if host, _, _ := net.SplitHostPort(address); host != to.String() {
				t.Errorf("%s: connected to %s", path, address)
			}
		}
	}
}

// Cloudflare answers with this alert if it has no certificate for a name.
func TestOnlyARefusedHandshakeCounts(t *testing.T) {
	old := dialWeb
	t.Cleanup(func() { dialWeb = old })
	good := httptest.NewUnstartedServer(http.NotFoundHandler())
	good.StartTLS()
	defer good.Close()
	for name, tt := range map[string]struct {
		answer string
		want   edgeAnswer
	}{
		"handshake failure":   {"\x15\x03\x01\x00\x02\x02\x28", edgeRefuses},
		"unrecognized name":   {"\x15\x03\x01\x00\x02\x02\x70", edgeUnknown},
		"internal error":      {"\x15\x03\x01\x00\x02\x02\x50", edgeUnknown},
		"another program":     {"HTTP/1.1 400 Bad Request\r\n\r\n", edgeUnknown},
		"nothing":             {"", edgeUnknown},
		"with a certificate":  {"good", edgeServes},
		"nobody can be asked": {"none", edgeUnknown},
	} {
		var asked []string
		dialWeb = func(ctx context.Context, network, address string) (net.Conn, error) {
			asked = append(asked, address)
			switch tt.answer {
			case "good":
				return old(ctx, network, good.Listener.Addr().String())
			case "none":
				return nil, errors.New("no route")
			}
			here, there := net.Pipe()
			go func() {
				defer there.Close()
				_, _ = there.Read(make([]byte, 4096)) // the greeting
				_, _ = there.Write([]byte(tt.answer))
			}()
			return here, nil
		}
		at := []netip.Addr{netip.MustParseAddr("2606:4700::1"), netip.MustParseAddr("104.16.0.1")}
		if got := askEdge(t.Context(), at, "www.a.test"); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
		// The address of IPv4 first, and the other one only if that has said nothing.
		want := []string{"104.16.0.1:443", "[2606:4700::1]:443"}
		if tt.want != edgeUnknown {
			want = want[:1]
		}
		if !slices.Equal(asked, want) {
			t.Errorf("%s: asked %q", name, asked)
		}
	}
}
