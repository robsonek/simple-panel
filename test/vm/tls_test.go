//go:build vm

package vm

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// The server has these addresses as if it were on the internet.
	publicIP   = "198.51.100.7"
	publicIPv6 = "2001:db8:5::7"
	elsewhere  = "203.0.113.5"
	floating   = "192.52.193.9" // leads to the server, which does not know it

	pebbleURL = "https://localhost:14000/dir" // through limits
	challtest = "http://127.0.0.1:8055/"

	// refusedName is one that the authority does not issue certificates for.
	refusedName = "refused.test"
)

// internet gives the server public addresses, an authority and a DNS for names
// that nobody else knows. The agent and the authority ask only that one. The rest
// of the system goes on with the real one, for packages.
func internet(t *testing.T) *x509.CertPool {
	t.Helper()
	for _, command := range []string{
		"link add sp-public type dummy", "link set sp-public up",
		"route add unreachable " + elsewhere + "/32", // not to the real internet
		"addr add " + publicIP + "/32 dev sp-public", "addr add " + publicIPv6 + "/128 dev sp-public nodad",
	} {
		output(t, "/usr/sbin/ip", strings.Fields(command)...)
	}
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// systemd-resolved asks the servers that it knows, and the agent those that are
	// in here.
	const upstream = "/run/systemd/resolve/resolv.conf"
	resolv, err := os.ReadFile("/etc/resolv.conf")
	if err != nil || !strings.Contains(string(resolv), "127.0.0.53") {
		t.Fatalf("the VM does not use systemd-resolved: %v\n%s", err, resolv)
	}
	output(t, "/usr/bin/mount", "--bind", write("resolv.conf", "nameserver 127.0.0.1\n"), upstream)
	t.Cleanup(func() { exec.Command("/usr/bin/umount", upstream).Run() })
	background(t, nil, "/tmp/pebble-challtestsrv", "-dnsserver", "127.0.0.1:53", "-management", "127.0.0.1:8055",
		"-defaultIPv4", "", "-defaultIPv6", "", "-http01", "", "-https01", "", "-tlsalpn01", "", "-doh", "")

	certificate, err := agent.SelfSigned([]string{"localhost"}, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	both := write("pebble.pem", string(certificate))
	config := write("pebble.json", fmt.Sprintf(`{"pebble": {
		"listenAddress": "127.0.0.1:14001", "managementListenAddress": "127.0.0.1:15000",
		"certificate": %q, "privateKey": %q, "httpPort": 80, "tlsPort": 443, "keyAlgorithm": "ecdsa",
		"domainBlocklist": [%q], "retryAfter": {"authz": 1, "order": 1},
		"profiles": {"default": {"description": "90 days", "validityPeriod": 7776000}}}}`, both, both, refusedName))
	background(t, []string{"PEBBLE_VA_NOSLEEP=1", "PEBBLE_WFE_NONCEREJECT=0"}, "/tmp/pebble", "-config", config, "-dnsserver", "127.0.0.1:53")
	eventually(t, "the DNS server answers", func() bool {
		return tellDNS("add-a", map[string]any{"host": "x.test.", "addresses": []string{elsewhere}}) == nil
	})
	eventually(t, "Pebble answers", func() bool { conn, err := net.Dial("tcp", "127.0.0.1:14001"); return err == nil && conn.Close() == nil })
	limits.serve(t, both)

	// certbot must trust Pebble's own certificate.
	block, _ := pem.Decode(certificate)
	if err := os.WriteFile("/usr/local/share/ca-certificates/pebble.crt", pem.EncodeToMemory(block), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/sbin/update-ca-certificates")
	if err := os.MkdirAll("/etc/simple-panel", 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/etc/simple-panel/acme-server", []byte(pebbleURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	res, err := client.Get("https://127.0.0.1:15000/roots/0")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	root, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(root) {
		t.Fatalf("no root certificate: %s", root)
	}
	return pool
}

// authorityLimits stands before Pebble, which has no limits, and refuses each new order with these words of Let's Encrypt, if there are
// any.
type authorityLimits struct{ words atomic.Pointer[string] }

var limits authorityLimits

// serve takes a file with a certificate and its key.
func (l *authorityLimits) serve(t *testing.T, both string) {
	t.Helper()
	l.words.Store(nil)
	proxy := &httputil.ReverseProxy{
		// Pebble makes its addresses of the host that it was asked for, and certbot signs them.
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "https", Host: "127.0.0.1:14001"})
			r.Out.Host = r.In.Host
		},
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	server := &http.Server{Addr: "127.0.0.1:14000", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if words := l.words.Load(); words != nil && r.URL.Path == "/order-plz" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "urn:ietf:params:acme:error:rateLimited", "detail": *words, "status": http.StatusTooManyRequests})
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	t.Cleanup(func() { server.Close() })
	go func() {
		if err := server.ListenAndServeTLS(both, both); err != http.ErrServerClosed {
			t.Errorf("the server before Pebble: %v", err)
		}
	}()
	eventually(t, "it answers", func() bool { conn, err := net.Dial("tcp", server.Addr); return err == nil && conn.Close() == nil })
}

// background runs a program until the test ends. Its output is shown if the test
// fails.
func background(t *testing.T, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			lines := strings.Split(out.String(), "\n")
			t.Logf("%s:\n%s", name, strings.Join(lines[max(0, len(lines)-60):], "\n"))
		}
	})
}

func tellDNS(what string, request map[string]any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	res, err := http.Post(challtest+what, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", what, res.Status)
	}
	return nil
}

// points sets the A record of a name, and its AAAA record if there is a second
// address.
func points(t *testing.T, name string, addresses ...string) {
	t.Helper()
	for i, kind := range []string{"a", "aaaa"} {
		if err := tellDNS("clear-"+kind, map[string]any{"host": name + "."}); err != nil {
			t.Fatal(err)
		}
		if i < len(addresses) {
			if err := tellDNS("add-"+kind, map[string]any{"host": name + ".", "addresses": addresses[i : i+1]}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// served returns the certificate that nginx has for a name at a port.
func served(t *testing.T, name, port string) *x509.Certificate {
	t.Helper()
	conn, err := tls.Dial("tcp", publicIP+":"+port, &tls.Config{ServerName: name, InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("https://%s:%s: %v", name, port, err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0]
}

// trusts reports whether a browser that knows the authority accepts a name.
func trusts(roots *x509.CertPool, name, port string) bool {
	conn, err := tls.Dial("tcp", publicIP+":"+port, &tls.Config{ServerName: name, RootCAs: roots})
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func tlsState(t *testing.T, spec api.SiteSpec) api.TLSState {
	t.Helper()
	state, err := call[api.TLSState](t, api.OpTLSStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func order(t *testing.T, spec api.SiteSpec) error {
	t.Helper()
	_, err := call[struct{}](t, api.OpTLSIssue, api.SiteRef{Domain: spec.Domain})
	return err
}

func checkRedirect(t *testing.T, name string, want bool) {
	t.Helper()
	eventually(t, fmt.Sprintf("the redirect of %s is %v", name, want), func() bool {
		a, err := request("http://"+name+"/x?y=z", nil)
		return err == nil && ((a.status == 301 || a.status == 302) && a.header.Get("Location") == "https://"+name+"/x?y=z") == want
	})
}

func installCertbot(t *testing.T) {
	t.Helper()
	stopDailyApt(t)
	aptGet(t, "update")
	aptGet(t, "install", "--no-install-recommends", "certbot", "nftables")
	output(t, "/usr/bin/systemctl", "stop", "certbot.timer") // the test renews
}

func TestTLSForSites(t *testing.T) {
	needWebBase(t)
	installCertbot(t)
	a := webServer(t)
	roots := internet(t)
	spec := phpSpec(t, "a.test", "8.4")
	spec.TLS.Mode = api.TLSLetsEncrypt
	points(t, "a.test", elsewhere)

	// The DNS is wrong: the site works, and nobody asks the authority.
	mustApply(t, spec)
	put(t, spec, "public/index.php", "<?php echo 'fine';")
	eventually(t, "the site answers", func() bool { a, err := request("https://a.test/", nil); return err == nil && a.body == "fine" })
	const mismatch = "a.test points to 203.0.113.5, this server is 198.51.100.7"
	if state := tlsState(t, spec); state.Names[0].Problem != mismatch || state.Certificate.Source != api.TLSSelfSigned {
		t.Errorf("state %+v", state)
	}
	if err := order(t, spec); err == nil || !strings.Contains(err.Error(), "conflict: "+mismatch) {
		t.Errorf("order: %v", err)
	}
	points(t, "a.test", publicIP, "2001:db8:5::8")
	if err := order(t, spec); err == nil || !strings.Contains(err.Error(), "a.test points to 2001:db8:5::8, this server is "+publicIPv6) {
		t.Errorf("order with a wrong AAAA record: %v", err)
	}
	if exists("/var/log/letsencrypt/letsencrypt.log")() {
		t.Error("certbot was run")
	}

	// The right DNS.
	points(t, "a.test", publicIP, publicIPv6)
	if err := order(t, spec); err != nil {
		t.Fatalf("order: %v\n%s", err, a.logged())
	}
	eventually(t, "a browser trusts the site", func() bool { return trusts(roots, "a.test", "443") })
	checkRedirect(t, "a.test", true)
	checkHealthy(t, spec)
	if a := get(t, "http://a.test/.well-known/acme-challenge/none"); a.status != 404 {
		t.Errorf("the path for challenges: %d", a.status)
	}
	if a := get(t, "https://a.test/"); a.body != "fine" {
		t.Errorf("https: %d %q", a.status, a.body)
	}

	// An alias, whose DNS follows later. The old certificate stays in use, and the
	// agent gets another one by itself.
	first := served(t, "a.test", "443")
	points(t, "www.a.test", elsewhere)
	spec.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.a.test")}
	mustApply(t, spec)
	checkRedirect(t, "a.test", true)
	checkRedirect(t, "www.a.test", false)
	if !served(t, "a.test", "443").Equal(first) {
		t.Error("the certificate was replaced")
	}
	points(t, "www.a.test", publicIP)
	a.signal(t, syscall.SIGTERM)
	a = startAgent(t) // begins to look after a few seconds
	within(t, 90*time.Second, "the alias is trusted", func() bool { return trusts(roots, "www.a.test", "443") })
	checkRedirect(t, "www.a.test", true)
	checkHealthy(t, spec)
	checkDomainWithoutDNS(t, &a, spec, roots)

	checkKeys(t, roots)
	checkFloatingAddress(t, roots)
	checkFailedOrders(t, &a, spec, roots)
	checkRenewal(t, spec, roots)
	checkKilledOrder(t, &a, roots)
	checkUpload(t, spec)

	mustDelete(t, spec)
	for _, path := range []string{"/etc/letsencrypt/renewal/sp-a.test.conf", "/etc/letsencrypt/live/sp-a.test", "/etc/letsencrypt/archive/sp-a.test", "/etc/simple-panel/tls/a.test"} {
		if exists(path)() {
			t.Errorf("%s is left", path)
		}
	}
	output(t, "/usr/sbin/nginx", "-t", "-q", "-c", "/etc/simple-panel/nginx/nginx.conf")

	checkLimits(t, &a, spec, roots)
}

// checkDomainWithoutDNS takes the first name of a site away, as somebody does who has renamed it in the DNS alone. A new name gets its
// certificate all the same, and the first one comes back by itself.
func checkDomainWithoutDNS(t *testing.T, a **agentProcess, spec api.SiteSpec, roots *x509.CertPool) {
	t.Helper()
	points(t, "a.test")
	points(t, "new.a.test", publicIP)
	more := spec
	more.Aliases = append(slices.Clone(spec.Aliases), parse(t, ident.ParseDomain, "new.a.test"))
	mustApply(t, more)
	eventually(t, "the new name is trusted", func() bool { return trusts(roots, "new.a.test", "443") && trusts(roots, "www.a.test", "443") })
	if names := tlsState(t, spec).Names; names[0].Covered || names[0].Problem != "a.test has no DNS record" || !names[1].Covered || !names[2].Covered {
		t.Errorf("names %+v", names)
	}
	checkRedirect(t, "new.a.test", true)
	checkRedirect(t, "a.test", false)
	if x := get(t, "http://a.test/"); x.status != 200 || x.body != "fine" {
		t.Errorf("the first name over http: %d %q", x.status, x.body)
	}
	if x := get(t, "http://new.a.test/.well-known/acme-challenge/none"); x.status != 404 {
		t.Errorf("the path for challenges: %d", x.status)
	}
	checkHealthy(t, more)
	// Whoever is sent on to the first name does not come to https there without a certificate for it.
	leads := func(when, from, to string) {
		t.Helper()
		eventually(t, fmt.Sprintf("%s: %s leads to %s", when, from, to), func() bool {
			x, err := request(from+"/x?y=z", nil)
			return err == nil && x.status == 302 && x.header.Get("Location") == to+"/x?y=z"
		})
	}
	more.Access.MainDomainOnly = true
	mustApply(t, more)
	for _, from := range []string{"http://new.a.test", "https://new.a.test", "http://www.a.test", "https://www.a.test"} {
		leads("without the first name", from, "http://a.test")
	}
	if x := get(t, "http://a.test/"); x.status != 200 || x.body != "fine" {
		t.Errorf("the first name, to which the others lead: %d %q", x.status, x.body)
	}
	checkHealthy(t, more)
	points(t, "a.test", publicIP, publicIPv6)
	(*a).signal(t, syscall.SIGTERM)
	*a = startAgent(t)
	within(t, 90*time.Second, "the first name is trusted again", func() bool { return trusts(roots, "a.test", "443") })
	checkRedirect(t, "a.test", true)
	points(t, "gone.a.test")
	more.Aliases[1] = parse(t, ident.ParseDomain, "gone.a.test")
	mustApply(t, more)
	for _, from := range []string{"http://gone.a.test", "https://gone.a.test", "http://www.a.test", "https://www.a.test", "http://a.test"} {
		leads("without another name", from, "https://a.test")
	}
	mustApply(t, spec)
	checkRedirect(t, "a.test", true)
	checkHealthy(t, spec)
}

// checkLimits has the authority refuse orders because of one of its limits, as Let's Encrypt does. certbot prints its words, and whoever
// has asked for the order reads them.
func checkLimits(t *testing.T, a **agentProcess, spec api.SiteSpec, roots *x509.CertPool) {
	t.Helper()
	until := time.Now().Add(3 * time.Hour).UTC().Truncate(time.Second)
	words := "too many failed authorizations (5) for \"a.test\" in the last 1h0m0s, retry after " + until.Format(time.DateTime) + " UTC: see https://letsencrypt.org/docs/rate-limits/#authorization-failures-per-identifier-per-account"
	limits.words.Store(&words)
	spec.Aliases, spec.TLS.Mode = nil, api.TLSLetsEncrypt
	mustApply(t, spec)
	shown := until.Add(time.Minute - time.Second).Truncate(time.Minute).Format("2 Jan 2006, 15:04 UTC")
	for range 2 {
		if err := order(t, spec); err == nil || !strings.Contains(err.Error(), "Let's Encrypt itself refuses this for now, until "+shown+". Its words: "+words) {
			t.Errorf("order: %v", err)
		}
	}
	if state := tlsState(t, spec); !state.Next.Equal(until) || !strings.Contains(state.Error, words) {
		t.Errorf("%q, next %v, want %v", state.Error, state.Next, until)
	}
	paused := "Your account is temporarily prevented from requesting certificates for a.test and possibly others. Please visit: https://portal.example/sfe/v1/unpause?jwt=" + strings.Repeat("ab.cd", 80)
	limits.words.Store(&paused)
	if err := order(t, spec); err == nil || !strings.Contains(err.Error(), "Let's Encrypt itself refuses this for now. Its words: "+paused) {
		t.Errorf("order: %v", err)
	}
	unknown := "Service busy; retry later."
	limits.words.Store(&unknown)
	if err := order(t, spec); err == nil || !strings.Contains(err.Error(), "Let's Encrypt says: "+unknown) {
		t.Errorf("order: %v", err)
	}
	limits.words.Store(nil)
	if err := order(t, spec); err != nil {
		t.Fatalf("order: %v\n%s", err, (*a).logged())
	}
	eventually(t, "a browser trusts the site", func() bool { return trusts(roots, "a.test", "443") })
}

func within(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not within %v: %s", limit, what)
}

// checkFloatingAddress maps an address to the server, as providers do outside of
// it. The agent finds out by asking for its own file there.
func checkFloatingAddress(t *testing.T, roots *x509.CertPool) {
	t.Helper()
	spec := phpSpec(t, "floating.test", "8.4")
	spec.TLS.Mode = api.TLSLetsEncrypt
	points(t, "floating.test", floating)
	output(t, "/usr/sbin/ip", "route", "add", "unreachable", floating+"/32")
	mustApply(t, spec)
	if problem := tlsState(t, spec).Names[0].Problem; problem != "floating.test points to "+floating+", this server is "+publicIP {
		t.Errorf("before the address leads here: %q", problem)
	}
	output(t, "/usr/sbin/ip", "route", "del", "unreachable", floating+"/32")
	output(t, "/usr/sbin/nft", "add", "table", "ip", "sp-test")
	output(t, "/usr/sbin/nft", "add", "chain", "ip", "sp-test", "out", "{ type nat hook output priority -100; }")
	output(t, "/usr/sbin/nft", "add", "rule", "ip", "sp-test", "out", "ip", "daddr", floating, "dnat", "to", publicIP)
	if err := order(t, spec); err != nil {
		t.Errorf("order: %v", err)
	}
	eventually(t, "a site behind a floating address is trusted", func() bool { return trusts(roots, "floating.test", "443") })
	if name := tlsState(t, spec).Names[0]; name.Problem != "" || name.Warning != "" {
		t.Errorf("state %+v", name)
	}
	mustDelete(t, spec)
}

// checkFailedOrders has the authority refuse a certificate. The site keeps its
// own, and each order that somebody asks for is placed, however many have failed.
func checkFailedOrders(t *testing.T, a **agentProcess, spec api.SiteSpec, roots *x509.CertPool) {
	t.Helper()
	before := served(t, "a.test", "443")
	points(t, refusedName, publicIP)
	spec.Aliases = append(spec.Aliases, parse(t, ident.ParseDomain, refusedName))
	mustApply(t, spec)
	for range 2 {
		if err := order(t, spec); err == nil || !strings.Contains(err.Error(), "Let's Encrypt") {
			t.Errorf("order: %v", err)
		}
	}
	count := func() int {
		return strings.Count(output(t, "/usr/bin/journalctl", "--quiet", "--output=cat", "--identifier=simple-panel-certbot"), "Ordering a certificate for ")
	}
	orders := count()
	(*a).signal(t, syscall.SIGKILL)
	*a = startAgent(t)
	for range 3 {
		if err := order(t, spec); err == nil || !strings.Contains(err.Error(), "Let's Encrypt") {
			t.Errorf("one more order: %v", err)
		}
	}
	if n := count(); n != orders+3 {
		t.Errorf("certbot was run %d more times", n-orders)
	}
	if !served(t, "a.test", "443").Equal(before) || !trusts(roots, "a.test", "443") {
		t.Error("the site has lost its certificate")
	}
	t.Logf("state after the failures: %+v", tlsState(t, spec))
	spec.Aliases = spec.Aliases[:1]
	mustApply(t, spec)
	checkRedirect(t, "a.test", true)
}

// checkKeys looks at the kind of key that a new certificate has, and that it keeps it when it is renewed.
func checkKeys(t *testing.T, roots *x509.CertPool) {
	t.Helper()
	curve := func() string {
		key, ok := served(t, "a.test", "443").PublicKey.(*ecdsa.PublicKey)
		if !ok {
			return "none"
		}
		return key.Curve.Params().Name
	}
	if got := curve(); got != "P-384" {
		t.Errorf("a new certificate has a key of %s", got)
	}
	for range 2 { // certbot writes the file with each renewal
		before := served(t, "a.test", "443")
		output(t, "/usr/bin/certbot", "renew", "--cert-name", "sp-a.test", "--force-renewal", "--no-random-sleep-on-renew")
		eventually(t, "nginx has the renewed certificate", func() bool { return !served(t, "a.test", "443").Equal(before) })
		if got := curve(); got != "P-384" {
			t.Errorf("the renewed certificate has a key of %s", got)
		}
	}
	if !trusts(roots, "www.a.test", "443") {
		t.Error("nobody trusts the renewed certificate")
	}
}

// checkRenewal has certbot renew, as its timer does, while the agent works.
func checkRenewal(t *testing.T, spec api.SiteSpec, roots *x509.CertPool) {
	t.Helper()
	before, pid := served(t, "a.test", "443"), property(t, "nginx.service", "MainPID")
	failures := probe(t, "https://a.test/", "fine")
	done := make(chan struct{})
	go func() {
		defer close(done)
		other := phpSpec(t, "other.test", "8.4")
		for i := range 6 {
			other.PHP.MemoryMB = 128 + i
			if _, err := call[struct{}](t, api.OpSiteApply, other); err != nil {
				t.Errorf("apply during the renewal: %v", err)
			}
		}
	}()
	out := output(t, "/usr/bin/certbot", "renew", "--cert-name", "sp-a.test", "--force-renewal", "--no-random-sleep-on-renew")
	<-done
	eventually(t, "nginx has the renewed certificate", func() bool { return !served(t, "a.test", "443").Equal(before) })
	if t.Failed() {
		t.Logf("certbot renew:\n%s", out)
	}
	if n := failures(); n > 0 {
		t.Errorf("%d requests failed during the renewal", n)
	}
	if !trusts(roots, "www.a.test", "443") {
		t.Error("nobody trusts the renewed certificate")
	}
	if now := property(t, "nginx.service", "MainPID"); now != pid {
		t.Errorf("nginx was restarted, not reloaded: %s, then %s", pid, now)
	}
	checkHealthy(t, spec)
	// The sites go on after the panel was removed, and so do their renewals.
	const program = "/usr/bin/simple-panel"
	if err := os.Rename(program, program+".away"); err != nil {
		t.Fatal(err)
	}
	before = served(t, "a.test", "443")
	// If nginx refuses its configuration, for whatever reason, the certificate stays.
	const pemPath, broken = "/etc/simple-panel/tls/a.test/letsencrypt.pem", "/etc/nginx/simple-panel.d/other.test/broken.conf"
	old, err := os.ReadFile(pemPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(broken), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("nonsense;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused, _ := exec.Command("/usr/bin/certbot", "renew", "--cert-name", "sp-a.test", "--force-renewal", "--no-random-sleep-on-renew").CombinedOutput()
	if now, err := os.ReadFile(pemPath); err != nil || !bytes.Equal(now, old) || exists(pemPath+".old")() || exists(pemPath+".new")() {
		t.Errorf("the hook has not put the certificate back: %v\n%s", err, refused)
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/certbot", "renew", "--cert-name", "sp-a.test", "--force-renewal", "--no-random-sleep-on-renew")
	eventually(t, "nginx has the certificate renewed without the panel", func() bool { return !served(t, "a.test", "443").Equal(before) })
	if err := os.Rename(program+".away", program); err != nil {
		t.Fatal(err)
	}
	checkHealthy(t, spec)
	conf, err := os.ReadFile("/etc/letsencrypt/renewal/sp-a.test.conf")
	if err != nil || strings.Contains(string(conf), "directory_hooks") || !strings.Contains(string(conf), "server = "+pebbleURL) {
		t.Errorf("configuration of the renewal: %v\n%s", err, conf)
	}
}

// checkKilledOrder kills the agent while certbot runs for a new site.
func checkKilledOrder(t *testing.T, a **agentProcess, roots *x509.CertPool) {
	t.Helper()
	spec := phpSpec(t, "killed.test", "8.4")
	spec.TLS.Mode = api.TLSLetsEncrypt
	points(t, "killed.test", publicIP)
	if !killWhen(t, *a, func() bool { return exec.Command("/usr/bin/pgrep", "--full", "certbot certonly").Run() == nil },
		func() { call[struct{}](t, api.OpSiteApply, spec) }) {
		t.Error("the order was faster")
	}
	output(t, "/usr/sbin/nginx", "-t", "-q", "-c", "/etc/simple-panel/nginx/nginx.conf")
	put(t, spec, "public/index.php", "<?php echo 'alive';")
	for _, target := range []string{"http://killed.test/", "https://killed.test/"} {
		eventually(t, target+" answers after the agent was killed", func() bool { a, err := request(target, nil); return err == nil && a.body == "alive" })
	}
	*a = startAgent(t)
	if state := status(t, spec); state.Attention != "" || len(state.Drift) > 0 {
		t.Errorf("status %+v", state)
	}
	// certbot may have ended the order without the agent, which then finds the
	// certificate. Otherwise the user does not have to wait for the next one.
	time.Sleep(5 * time.Second)
	if err := order(t, spec); err != nil {
		t.Errorf("order: %v", err)
	}
	eventually(t, "the site is trusted", func() bool { return trusts(roots, "killed.test", "443") })
	mustDelete(t, spec)
}

func checkUpload(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	mine, err := agent.SelfSigned([]string{"a.test", "www.a.test"}, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(mine, []byte("-----BEGIN PRIVATE KEY-----"))
	if i < 0 {
		t.Fatal("test certificate lacks its private key")
	}
	secret := strings.Split(string(mine[i:]), "\n")[1]
	res, err := call[api.TLSUploaded](t, api.OpTLSUpload, api.TLSUpload{Domain: spec.Domain, Certificate: string(mine[:i]), Key: string(mine[i:])})
	if err != nil || res.Refusal != "" {
		t.Fatalf("upload: %+v, %v", res, err)
	}
	eventually(t, "nginx has the uploaded certificate", func() bool { return agent.Fingerprint(served(t, "a.test", "443")) == res.Certificate.Fingerprint })
	spec.TLS.Mode = api.TLSCustom
	mustApply(t, spec)
	checkHealthy(t, spec)
	checkRedirect(t, "a.test", false) // it is self-signed

	checkOwner(t, "/etc/simple-panel/tls/a.test/custom.pem", 0, 0, 0o600)
	files, _ := exec.Command("/usr/bin/grep", "-rlF", "--", secret, "/etc", "/var/lib/simple-panel", "/var/log", "/var/cache", "/run").Output()
	if got := strings.TrimSpace(string(files)); got != "/etc/simple-panel/tls/a.test/custom.pem" {
		t.Errorf("files with the private key: %q", got)
	}
	if strings.Contains(output(t, "/usr/bin/journalctl", "--quiet", "--no-pager"), secret) {
		t.Error("the journal has the private key")
	}
	if a := asSite(t, spec, "cat /etc/simple-panel/tls/a.test/custom.pem"); strings.Contains(a, "PRIVATE KEY") {
		t.Error("the user of the site can read the key")
	} else if !strings.Contains(a, "Permission denied") {
		t.Errorf("the user of the site reads the key: %q", a)
	}
}

// TestSetupTLSDomain is about the certificate of the panel itself.
func TestSetupTLSDomain(t *testing.T) {
	freshInstall(t)
	stopDailyApt(t)
	outsideNetwork(t)
	roots := internet(t)
	points(t, "panel.test", publicIP)
	_, public := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--domain", "panel.test", "--admin-key", public)
	stopDailyApt(t) // the setup has turned it on, and it may upgrade systemd meanwhile
	t.Logf("simple-panel setup:\n%s", out)
	if !strings.Contains(string(out), "The certificate of Let's Encrypt covers panel.test.") || strings.Contains(string(out), "self-signed, so") {
		t.Error("the setup did not get a certificate")
	}
	if !trusts(roots, "panel.test", "443") {
		t.Error("nobody trusts the panel")
	}
	checkDomain(t)
	checkPanelNames(t, "panel.test")
	before := etc(t)
	mustRun(t, "setup", "--non-interactive")
	if changed := different(before, etc(t)); len(changed) > 0 {
		t.Errorf("the second setup changed %v", changed)
	}

	checkNginxUpdate(t)
	checkEditedHost(t, roots)

	// Renewed like those of the sites, by the hook.
	old := served(t, "panel.test", "443")
	output(t, "/usr/bin/certbot", "renew", "--cert-name", "sp-panel.test", "--force-renewal", "--no-random-sleep-on-renew")
	eventually(t, "the panel has the renewed certificate", func() bool { return !served(t, "panel.test", "443").Equal(old) })

	// A domain of a site.
	site := phpSpec(t, "shop.test", setupPHP)
	mustApply(t, site)
	before = etc(t)
	if text, err := simplePanel("domain", "Shop.test."); err == nil || !strings.Contains(text, "shop.test belongs to the site shop.test") {
		t.Errorf("the domain of a site: %v\n%s", err, text)
	}
	if changed := different(before, etc(t)); len(changed) > 0 {
		t.Errorf("the refused domain changed %v", changed)
	}

	// Another one, whose DNS is not right yet.
	points(t, "new.test", elsewhere)
	out = mustRun(t, "domain", "new.test")
	t.Logf("simple-panel domain:\n%s", out)
	for _, want := range []string{"new.test points to 203.0.113.5, this server is 198.51.100.7", "https://new.test/", "Warning"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("no %q", want)
		}
	}
	b := newBrowser(clientIP(8))
	for _, name := range []string{serverIP, "new.test"} { // the last one is that whose certificate is looked at below
		if a := b.get(t, "https://"+name+"/"); a.status != 303 {
			t.Errorf("https://%s/: %d", name, a.status)
		}
	}
	if a, err := newBrowser(clientIP(8)).try("GET", "https://panel.test/", nil); !isUnknownName(err) {
		t.Errorf("the former domain: %d, %v", a.status, err)
	}
	if want := out.find(t, `^ +((?:[0-9A-F]{2}:){31}[0-9A-F]{2})$`); b.peer != want {
		t.Errorf("the certificate has the fingerprint %s, the command shows %s", b.peer, want)
	}
	if a := b.get(t, "http://new.test/"); a.status != 302 || a.header.Get("Location") != "https://new.test/" {
		t.Errorf("port 80: %d %s", a.status, a.header.Get("Location"))
	}
	points(t, "new.test", publicIP)
	if out := mustRun(t, "domain", "new.test"); !strings.Contains(string(out), "covers new.test") {
		t.Errorf("with the right DNS:\n%s", out)
	}
	// The workers of nginx from before the reload still answer for a moment.
	eventually(t, "a browser trusts the panel at its new domain", func() bool { return trusts(roots, "new.test", "443") })
	// Let's Encrypt writes to nobody, so the account has no address.
	if out := output(t, "/usr/bin/certbot", "show_account", "--server", pebbleURL); strings.Contains(out, "@") {
		t.Errorf("the account has an address:\n%s", out)
	}
	// The previous one is free for a site, and the agent forgets its certificate.
	mustApply(t, phpSpec(t, "panel.test", setupPHP))
	mustDelete(t, phpSpec(t, "panel.test", setupPHP))
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, time.Minute, "the certificate of the previous domain is gone", missing("/etc/letsencrypt/renewal/sp-panel.test.conf"))
	if !exists("/etc/letsencrypt/renewal/sp-new.test.conf")() {
		t.Error("the certificate of the panel was deleted")
	}
}

// checkEditedHost: the first certificate brings the virtual host of the panel with it, whatever somebody has changed there.
func checkEditedHost(t *testing.T, roots *x509.CertPool) {
	t.Helper()
	const path, mine = "/etc/simple-panel/nginx/sites/edited.test.conf", "    deny 192.0.2.66; # mine\n"
	spec := phpSpec(t, "edited.test", setupPHP)
	spec.TLS.Mode = api.TLSLetsEncrypt
	points(t, "edited.test", elsewhere)
	mustApply(t, spec)
	present, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(present), "    http2 on;\n", "    http2 on;\n"+mine, 1)
	if edited == string(present) {
		t.Fatal("nothing to change")
	}
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "reload", "nginx.service")
	points(t, "edited.test", publicIP)
	if err := order(t, spec); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a browser trusts the edited site", func() bool { return trusts(roots, "edited.test", "443") })
	if now, err := os.ReadFile(path); err != nil || strings.Contains(string(now), mine) {
		t.Errorf("the line of somebody is still there: %v\n%s", err, now)
	}
	if state, err := call[api.SiteState](t, api.OpSiteStatus, api.SiteRef{Domain: spec.Domain}); err != nil || len(state.Drift) > 0 {
		t.Errorf("the page says %q, %v", state.Drift, err)
	}
	mustDelete(t, spec)
}

// checkNginxUpdate starts the agent on a server whose nginx runs with what an earlier
// version wrote. nginx compares the shared memory that it has with what it is to
// have, which "nginx -t" cannot do, so it must have loaded the old files.
func checkNginxUpdate(t *testing.T) {
	t.Helper()
	const conf, panel, vhost = "/etc/simple-panel/nginx/nginx.conf", agent.PanelVhost, "/etc/simple-panel/nginx/sites/old.test.conf"
	const guardedVhost = "/etc/simple-panel/nginx/sites/guarded.test.conf"
	static := func(name string) api.SiteSpec {
		spec := phpSpec(t, name, setupPHP)
		spec.Kind, spec.PHP = api.KindStatic, nil
		return spec
	}
	answers := func(spec api.SiteSpec) {
		t.Helper()
		name := spec.Domain.String()
		put(t, spec, "public/index.html", "home of "+name)
		eventually(t, name+" is served", func() bool {
			a, err := request("http://"+name+"/", nil)
			return err == nil && a.body == "home of "+name
		})
	}
	old := static("old.test")
	mustApply(t, old)
	answers(old)
	// One that asks for a password, from before there was a limit for guesses.
	guarded := static("guarded.test")
	hash, err := call[api.SitePasswordHash](t, api.OpSiteHashPassword, api.SitePassword{Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	guarded.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: hash.Hash}
	mustApply(t, guarded)
	settled(t) // nginx must not be reading the files that are overwritten below
	patient := *httpClient
	patient.Timeout = time.Minute // for those that nginx lets wait
	guess := func(n int) (refused int) {
		t.Helper()
		var mu sync.Mutex
		var guesses sync.WaitGroup
		for range n {
			guesses.Go(func() {
				req, err := http.NewRequest("GET", "http://guarded.test/", nil)
				if err != nil {
					t.Error(err)
					return
				}
				req.SetBasicAuth("bob", "guess")
				res, err := patient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				res.Body.Close()
				mu.Lock()
				defer mu.Unlock()
				if res.StatusCode == http.StatusTooManyRequests {
					refused++
				} else if res.StatusCode != http.StatusUnauthorized {
					t.Errorf("a guess: %d", res.StatusCode)
				}
			})
		}
		guesses.Wait()
		return refused
	}

	for _, edit := range []struct{ path, pattern, with string }{
		{conf, `\bzone=site_(requests|visitors)\b`, "zone=earlier_$1"},
		{conf, `(?ms)^    # Requests with a password\..*^    limit_req_status 429;\n`, ""},
		{guardedVhost, `(?m)^(?:    # .*\n)+    limit_req .*\n`, ""},
		{vhost, `limit_conn site_(requests|visitors) `, "limit_conn earlier_$1 "},
		{guardedVhost, `limit_conn site_(requests|visitors) `, "limit_conn earlier_$1 "},
		{panel, `(?m)^(limit_\w+_zone) \$client_network `, "$1 $$binary_remote_addr "},
		{panel, `\bpanel_rate\b`, "panel_requests"},
		{panel, `\bpanel_visitors\b`, "panel_connections"},
		{panel, `(?m)^    proxy_request_buffering .*\n`, ""},
	} {
		present, err := os.ReadFile(edit.path)
		if err != nil {
			t.Fatal(err)
		}
		earlier := regexp.MustCompile(edit.pattern).ReplaceAllString(string(present), edit.with)
		if earlier == string(present) {
			t.Fatalf("nothing to change in %s", edit.path)
		}
		write(t, edit.path, earlier)
	}
	output(t, "/usr/bin/systemctl", "restart", "nginx.service")
	eventually(t, "the site asks for its password", func() bool { return get(t, "http://guarded.test/").status == 401 })
	if n := guess(300) + guess(300) + guess(300); n != 0 {
		t.Errorf("the earlier version has refused %d guesses", n)
	}
	blocked := func() bool {
		state, err := call[api.TLSState](t, api.OpTLSStatus, api.SiteRef{Domain: old.Domain})
		if err != nil {
			t.Fatal(err)
		}
		return state.UploadsBlocked != ""
	}
	if !blocked() {
		t.Error("a key can be uploaded through the old virtual host of the panel")
	}

	updated := func(times int) {
		t.Helper()
		eventually(t, "the journal says that nginx was updated", func() bool {
			return strings.Count(journalOf(t, agentUnit), "nginx has the configuration of this version now") == times
		})
	}
	pid := property(t, "nginx.service", "MainPID")
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	eventually(t, "nginx has the configuration of this version", inFile(conf, "zone=site_requests:"))
	eventually(t, "so has the panel", inFile(panel, "proxy_request_buffering "))
	updated(1)
	if now := property(t, "nginx.service", "MainPID"); now != pid {
		t.Errorf("nginx was restarted, not reloaded: %s, then %s", pid, now)
	}
	if blocked() {
		t.Error("no key can be uploaded after the update")
	}

	// The site from before looks like one of this version, although nobody has applied
	// it since.
	checkHealthy(t, old)
	checkHealthy(t, guarded)
	settled(t)
	if n := guess(2000); n < 100 {
		t.Errorf("%d of 2000 guesses at once were refused", n)
	}
	mustDelete(t, guarded)

	// nginx really uses the new files: it serves that site and a new one.
	answers(old)
	fresh := static("fresh.test")
	mustApply(t, fresh)
	answers(fresh)
	mustApply(t, old)
	checkHealthy(t, old)
	answers(old)

	// Units from before IPAddressDeny. nginx has to be restarted for another one.
	const unit = "/etc/systemd/system/nginx.service.d/simple-panel.conf"
	present, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	write(t, unit, regexp.MustCompile(`(?m)^IPAddressDeny=.*\n`).ReplaceAllString(string(present), ""))
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "restart", "nginx.service")
	if denied := property(t, "nginx.service", "IPAddressDeny"); denied != "" {
		t.Fatalf("nginx has the new unit already: %q", denied)
	}
	pid = property(t, "nginx.service", "MainPID")
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	updated(2)
	if now := property(t, "nginx.service", "MainPID"); now == pid || now == "0" {
		t.Errorf("nginx was not restarted: %s, then %s", pid, now)
	}
	if denied := property(t, "nginx.service", "IPAddressDeny"); !strings.Contains(denied, "169.254.0.0/16") {
		t.Errorf("nginx may reach %q", denied)
	}
	answers(old)
	checkHealthy(t, old)
	if log, err := os.ReadFile("/var/log/simple-panel/nginx/error.log"); err != nil || strings.Contains(string(log), "[emerg]") {
		t.Errorf("log of nginx: %v\n%s", err, log)
	}
	mustDelete(t, old)
	mustDelete(t, fresh)
}
