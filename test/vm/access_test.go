//go:build vm

package vm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/cloudflare"
	"github.com/robsonek/simple-panel/internal/ident"
)

// The computer outside also has these addresses. The first two are those of
// Cloudflare as far as this server knows, see fakeCloudflare. The network has
// nothing to do with the internet.
const (
	cloudIP      = "198.51.100.10"
	cloudIPv6    = "2001:db8:cf::10"
	cloudListIP  = "198.51.100.20" // www.cloudflare.com
	strangerIP   = "203.0.113.9"
	strangerIPv6 = "2001:db8:bad::9"
	neighbourIP6 = "2001:db8:bad::a" // the same customer of a provider, as far as anybody can tell
	visitorIP    = "192.0.2.55"      // whom Cloudflare speaks for

	webIP, webIPv6 = "198.51.100.1", "2001:db8:cf::1" // of this server
)

func accessNetwork(t *testing.T) {
	t.Helper()
	outsideNetwork(t)
	for _, command := range []string{
		"addr add " + webIP + "/24 dev sp0", "addr add 203.0.113.1/24 dev sp0",
		"addr add " + webIPv6 + "/64 dev sp0 nodad", "addr add 2001:db8:bad::1/64 dev sp0 nodad",
		"-n outside addr add " + cloudIP + "/24 dev sp1", "-n outside addr add " + cloudListIP + "/24 dev sp1", "-n outside addr add " + strangerIP + "/24 dev sp1",
		"-n outside addr add " + cloudIPv6 + "/64 dev sp1 nodad", "-n outside addr add " + strangerIPv6 + "/64 dev sp1 nodad",
		"-n outside addr add " + neighbourIP6 + "/64 dev sp1 nodad",
	} {
		output(t, "/usr/sbin/ip", strings.Fields(command)...)
	}
}

// issuer is an authority of its own.
type issuer struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newIssuer(t *testing.T) issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := issuer{key: key, cert: &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Access Test"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), KeyUsage: x509.KeyUsageCertSign,
	}}
	der, err := x509.CreateCertificate(rand.Reader, ca.cert, ca.cert, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	if ca.cert, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	return ca
}

// issue returns a certificate and its key in PEM format.
func (ca issuer) issue(t *testing.T, names ...string) (cert, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(0, 6, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca.cert, private.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret}))
}

// fakeCloudflare is www.cloudflare.com as far as this server knows.
type fakeCloudflare struct {
	mu     sync.Mutex
	v4, v6 string
}

func (f *fakeCloudflare) publish(v4, v6 string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.v4, f.v6 = v4, v6
}

func (f *fakeCloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/ips-v4/":
		w.Write([]byte(f.v4))
	case "/ips-v6/":
		w.Write([]byte(f.v6))
	default:
		http.NotFound(w, r)
	}
}

// cloudflareLists returns the built-in lists and the networks of accessNetwork.
func cloudflareLists() (v4, v6 string) {
	v4, v6 = "198.51.100.0/24\n", "2001:db8:cf::/48\n"
	for _, r := range cloudflare.BuiltIn() {
		if r.Addr().Is4() {
			v4 += r.String() + "\n"
		} else {
			v6 += r.String() + "\n"
		}
	}
	return strings.TrimSpace(v4), v6
}

func serveCloudflare(t *testing.T, ca issuer) *fakeCloudflare {
	t.Helper()
	f := &fakeCloudflare{}
	f.publish(cloudflareLists())
	cert, key := ca.issue(t, "www.cloudflare.com")
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	var ln net.Listener
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread() // never unlocked, see dialOutside
		var ns *os.File
		if ns, err = os.Open("/run/netns/" + outside); err != nil {
			return
		}
		defer ns.Close()
		if err = unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err == nil {
			ln, err = net.Listen("tcp", cloudListIP+":443")
		}
	}()
	<-done
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: f, TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}}}
	go server.ServeTLS(ln, "", "")
	t.Cleanup(func() { server.Close() })

	hosts, err := os.OpenFile("/etc/hosts", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(hosts, "%s www.cloudflare.com\n", cloudListIP)
	hosts.Close()
	if err := os.WriteFile("/usr/local/share/ca-certificates/access-test.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/sbin/update-ca-certificates")
	return f
}

// curl asks nginx for a URL from an address outside. status is 0 if there was no
// answer.
func curl(t *testing.T, from, target string, args ...string) (status int, header, body string) {
	t.Helper()
	server := webIP
	if strings.Contains(from, ":") {
		server = "[" + webIPv6 + "]"
	}
	host := strings.Split(strings.SplitN(target, "://", 2)[1], "/")[0]
	args = append([]string{
		"netns", "exec", outside, "/usr/bin/curl", "--silent", "--insecure", "--include", "--max-time", "10", "--interface", from,
		"--resolve", host + ":80:" + server, "--resolve", host + ":443:" + server, "--write-out", "\n%{http_code}", "--path-as-is",
	}, append(args, target)...)
	out, err := exec.Command("/usr/sbin/ip", args...).Output()
	// Between curl 8.14 and nginx 1.31, up to one request over HTTP/3 in a hundred gets no
	// answer at all, also with an nginx that has nothing of the panel, one worker and no
	// reload. That says nothing about the site, so it asks again.
	for range 2 {
		var exit *exec.ExitError
		if !slices.Contains(args, "--http3-only") || !errors.As(err, &exit) || exit.ExitCode() != 28 { // out of time
			break
		}
		t.Logf("no answer over HTTP/3 from %s, asking again", target)
		out, err = exec.Command("/usr/sbin/ip", args...).Output()
	}
	i := strings.LastIndex(string(out), "\n")
	if i < 0 {
		t.Fatalf("curl %s: %v\n%s", target, err, out)
	}
	if status, _ = strconv.Atoi(string(out[i+1:])); (status == 0) != (err != nil) {
		t.Errorf("curl %s from %s: status %d, %v", target, from, status, err)
	}
	header, body, _ = strings.Cut(string(out[:i]), "\r\n\r\n")
	return status, strings.ToLower(header), body
}

const accessPage = `<?php header('Content-Type: text/plain');
echo $_SERVER['SERVER_PROTOCOL'], ' host=', $_SERVER['HTTP_HOST'] ?? '', ' from=', $_SERVER['REMOTE_ADDR'], ' uri=', $_SERVER['REQUEST_URI'],
	' user=', $_SERVER['PHP_AUTH_USER'] ?? '', ' auth=', $_SERVER['HTTP_AUTHORIZATION'] ?? '';`

func TestSiteAccess(t *testing.T) {
	needWebBase(t)
	accessNetwork(t)
	ca := newIssuer(t)
	fake := serveCloudflare(t, ca)
	a := webServer(t)
	within(t, 60*time.Second, "nginx has the list of Cloudflare", inFile("/etc/simple-panel/nginx/cloudflare-ranges.conf", "198.51.100.0/24 1;"))
	// The agent says so once nginx has been reloaded, which is after it wrote the file.
	eventually(t, "the agent logs the change", func() bool { return strings.Contains(a.logged(), "address ranges of Cloudflare have changed") })
	if n := strings.Count(a.logged(), "address ranges of Cloudflare have changed"); n != 1 || !strings.Contains(a.logged(), "added=\"[198.51.100.0/24 2001:db8:cf::/48]\"") {
		t.Errorf("%d lines about the change:\n%s", n, a.logged())
	}

	spec := phpSpec(t, "a.test", "8.4")
	spec.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.a.test")}
	spec.TLS.Mode = api.TLSCustom
	mustApply(t, spec)
	put(t, spec, "public/index.php", accessPage)
	put(t, spec, "public/page.html", "a page")
	cert, key := ca.issue(t, "a.test", "www.a.test")
	upload := func(cert, key string) {
		t.Helper()
		if res, err := call[api.TLSUploaded](t, api.OpTLSUpload, api.TLSUpload{Domain: spec.Domain, Certificate: cert, Key: key}); err != nil || res.Refusal != "" {
			t.Fatalf("upload: %+v, %v", res, err)
		}
	}

	checkHTTP3(t, spec, func() { upload(cert, key) })
	checkVisitors(t, spec)
	checkRedirects(t, spec)
	checkSitePassword(t, spec, a)
	checkChallenges(t, spec)
	checkProxy(t, ca)
	checkManySites(t)

	// A list that is not credible changes nothing, and neither does none at all.
	before, err := os.ReadFile("/etc/simple-panel/nginx/cloudflare-ranges.conf")
	if err != nil {
		t.Fatal(err)
	}
	v4, v6 := cloudflareLists()
	fake.publish(v4+"\n0.0.0.0/1", v6)
	a.signal(t, syscall.SIGTERM)
	a = startAgent(t)
	within(t, 60*time.Second, "the agent has refused the list", func() bool {
		return strings.Contains(a.logged(), "could not be refreshed, the present ones stay")
	})
	if after, err := os.ReadFile("/etc/simple-panel/nginx/cloudflare-ranges.conf"); err != nil || string(after) != string(before) {
		t.Errorf("the list has changed: %v\n%s", err, after)
	}
	mustDelete(t, spec)
	if exists("/etc/simple-panel/passwords/a.test")() {
		t.Error("the password is left")
	}
}

// settled waits until nginx has read the configuration that was just applied and only the
// workers with that are left. nginx starts them some time after the reload has ended, and
// tells the earlier ones to stop still later, so this has to be so for a while. Right after
// a reload, requests over HTTP/3 often get no answer.
func settled(t *testing.T) {
	t.Helper()
	const pause = 100 * time.Millisecond
	quiet := 0
	eventually(t, "nginx has read its configuration", func() bool {
		out, _ := exec.Command("/usr/bin/pgrep", "-f", "^nginx: worker process").Output()
		if strings.Count(string(out), "\n") == runtime.NumCPU() {
			quiet++
		} else {
			quiet = 0
		}
		time.Sleep(pause)
		return time.Duration(quiet)*pause >= time.Second
	})
}

func apply(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	mustApply(t, spec)
	settled(t)
}

func checkHTTP3(t *testing.T, spec api.SiteSpec, trust func()) {
	t.Helper()
	spec.Access.HTTP3 = true
	apply(t, spec)
	if status, header, _ := curl(t, strangerIP, "https://a.test/"); status != 200 || strings.Contains(header, "alt-svc") {
		t.Errorf("HTTP/3 is offered with a self-signed certificate: %d\n%s", status, header)
	}
	if status, _, _ := curl(t, strangerIP, "https://a.test/", "--http3-only"); status != 0 {
		t.Errorf("HTTP/3 with a self-signed certificate: %d", status)
	}
	trust()
	settled(t)
	if status, header, _ := curl(t, strangerIP, "https://a.test/", "--http2"); status != 200 || !strings.Contains(header, `alt-svc: h3=":443"; ma=86400`) {
		t.Errorf("HTTP/3 is not offered: %d\n%s", status, header)
	}
	for from, ip := range map[string]string{strangerIP: strangerIP, strangerIPv6: strangerIPv6} {
		status, header, body := curl(t, from, "https://a.test/x?y=z", "--http3-only")
		if want := "HTTP/3.0 host=a.test from=" + ip + " uri=/x?y=z user= auth="; status != 200 || !strings.HasPrefix(header, "http/3 200") || body != want {
			t.Errorf("HTTP/3 from %s: %d %q, want %q\n%s", from, status, body, want, header)
		}
	}
	// Another site must not get in the way, nor a name that no site has.
	other := phpSpec(t, "b.test", "8.4")
	apply(t, other)
	for _, name := range []string{"b.test", "unknown.test"} {
		if status, _, _ := curl(t, strangerIP, "https://"+name+"/", "--http3-only"); status != 0 {
			t.Errorf("HTTP/3 of %s: %d", name, status)
		}
	}
	mustDelete(t, other)
	settled(t)
	if status, _, _ := curl(t, strangerIP, "https://a.test/", "--http3-only"); status != 200 {
		t.Errorf("HTTP/3 after another site was deleted: %d", status)
	}
	checkHealthy(t, spec)
	spec.Access.HTTP3 = false
	apply(t, spec)
	if status, _, _ := curl(t, strangerIP, "https://a.test/", "--http3-only"); status != 0 {
		t.Errorf("HTTP/3 although it is off: %d", status)
	}
}

func checkVisitors(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	apply(t, spec)
	speaksFor := func(ip string) []string { return []string{"--header", "CF-Connecting-IP: " + ip} }
	seen := func(from string, args ...string) string {
		t.Helper()
		_, _, body := curl(t, from, "https://a.test/", args...)
		_, ip, _ := strings.Cut(body, " from=")
		ip, _, _ = strings.Cut(ip, " ")
		return ip
	}
	for _, tt := range []struct{ from, header, want string }{
		{cloudIP, visitorIP, visitorIP}, {cloudIP, "2001:db8:aaaa::1", "2001:db8:aaaa::1"}, {cloudIPv6, visitorIP, visitorIP},
		{strangerIP, visitorIP, strangerIP}, {strangerIPv6, visitorIP, strangerIPv6}, // anybody can send the header
	} {
		if got := seen(tt.from, speaksFor(tt.header)...); got != tt.want {
			t.Errorf("%s for %s: the site sees %s, want %s", tt.from, tt.header, got, tt.want)
		}
	}
	log, err := os.ReadFile("/var/log/simple-panel/sites/a.test/access.log")
	if err != nil || !strings.Contains(string(log), "\n"+visitorIP+" - ") || strings.Contains(string(log), "\n"+cloudIP+" - ") {
		t.Errorf("access log: %v\n%s", err, log)
	}

	spec.Access.HTTP3 = true
	spec.Access.BlockedIPs = []netip.Prefix{netip.MustParsePrefix(visitorIP + "/32"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8:bad::/48")}
	apply(t, spec)
	for _, args := range [][]string{nil, {"--http3-only"}} {
		for _, tt := range []struct {
			from, header string
			want         int
		}{{cloudIP, visitorIP, 403}, {cloudIP, "192.0.2.56", 200}, {cloudIP, "2001:db8:bad:1::1", 403}, {strangerIP, "192.0.2.56", 403}, {strangerIPv6, "192.0.2.56", 403}, {cloudIPv6, "192.0.2.56", 200}} {
			for _, path := range []string{"/", "/page.html"} {
				if status, _, _ := curl(t, tt.from, "https://a.test"+path, append(speaksFor(tt.header), args...)...); status != tt.want {
					t.Errorf("blocked, %s for %s, %s %v: %d, want %d", tt.from, tt.header, path, args, status, tt.want)
				}
			}
		}
	}
	if status, _, _ := curl(t, strangerIP, "http://a.test/"); status != 403 {
		t.Errorf("a blocked address over http: %d", status)
	}

	spec.Access.BlockedIPs, spec.Access.CloudflareOnly = nil, true
	apply(t, spec)
	checkHealthy(t, spec)
	for _, args := range [][]string{{"--http1.1"}, {"--http2"}, {"--http3-only"}} {
		for from, want := range map[string]int{cloudIP: 200, cloudIPv6: 200, strangerIP: 0, strangerIPv6: 0} {
			if status, _, _ := curl(t, from, "https://a.test/", append(speaksFor(cloudIP), args...)...); status != want {
				t.Errorf("only Cloudflare, %s %v: %d, want %d", from, args, status, want)
			}
		}
	}
	for from, want := range map[string]int{cloudIP: 301, strangerIP: 0} {
		if status, _, _ := curl(t, from, "http://a.test/"); status != want {
			t.Errorf("only Cloudflare over http, %s: %d, want %d", from, status, want)
		}
	}
	// Both also hold for a disabled site.
	spec.Enabled, spec.Access.BlockedIPs = false, []netip.Prefix{netip.MustParsePrefix(visitorIP + "/32")}
	apply(t, spec)
	for _, tt := range []struct {
		from, header string
		want         int
	}{{cloudIP, "192.0.2.56", 503}, {cloudIP, visitorIP, 403}, {strangerIP, "192.0.2.56", 0}} {
		if status, _, _ := curl(t, tt.from, "http://a.test/", speaksFor(tt.header)...); status != tt.want {
			t.Errorf("disabled, %s for %s: %d, want %d", tt.from, tt.header, status, tt.want)
		}
	}
}

func checkRedirects(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	spec.Access.MainDomainOnly = true
	spec.Access.Redirects = []api.Redirect{
		{From: "/old", To: "/new", Code: 301},
		{From: "/a+b(c)&d=e", To: "https://example.com/x?a=1#part", Code: 302},
		{From: "/index.php", To: "/", Code: 301}, // where every other request ends up
		{From: "/page.html", To: "/?p=1", Code: 301},
	}
	apply(t, spec)
	for _, tt := range []struct {
		target   string
		status   int
		location string
	}{
		{"https://a.test/old", 301, "/new"},
		{"https://a.test/old?x=1&y=%20", 301, "/new?x=1&y=%20"},
		{"https://a.test//old", 301, "/new"}, // the same path for nginx
		{"https://a.test/%6Fld", 301, "/new"},
		{"https://a.test/OLD", 200, ""},
		{"https://a.test/old/", 200, ""},
		{"https://a.test/a+b(c)&d=e?x=1", 302, "https://example.com/x?a=1#part"},
		{"https://a.test/index.php", 301, "/"},
		{"https://a.test/", 200, ""},
		{"https://a.test/article/7", 200, ""},
		{"https://a.test/page.html?q=1", 301, "/?p=1"},
		{"https://www.a.test/old?x=1", 301, "https://a.test/old?x=1"},
		{"https://www.a.test/x%2Fy?z=%0a", 301, "https://a.test/x%2Fy?z=%0a"},
		{"http://www.a.test/x?y=z", 301, "https://a.test/x?y=z"},
		{"http://a.test/old", 301, "https://a.test/old"},
	} {
		status, header, _ := curl(t, strangerIP, tt.target)
		location := ""
		if _, rest, ok := strings.Cut(header, "\nlocation: "); ok {
			location, _, _ = strings.Cut(rest, "\r")
		}
		if status != tt.status || location != strings.ToLower(tt.location) {
			t.Errorf("%s: %d %q, want %d %q", tt.target, status, location, tt.status, tt.location)
		}
	}
	checkHealthy(t, spec)
}

func checkSitePassword(t *testing.T, spec api.SiteSpec, a *agentProcess) {
	t.Helper()
	const password = `correct "horse" $1 'x'\`
	hash, err := call[api.SitePasswordHash](t, api.OpSiteHashPassword, api.SitePassword{Password: password})
	if err != nil {
		t.Fatal(err)
	}
	spec.Access.HTTP3 = true
	spec.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: hash.Hash}
	apply(t, spec)
	checkHealthy(t, spec)
	for _, tt := range []struct {
		user string
		want int
	}{{"", 401}, {"bob:wrong password", 401}, {"eve:" + password, 401}, {"bob:" + password, 200}} {
		for _, path := range []string{"/", "/page.html", "/article"} {
			for _, version := range []string{"--http2", "--http3-only"} {
				args := []string{version}
				if tt.user != "" {
					args = append(args, "--user", tt.user)
				}
				status, _, body := curl(t, strangerIP, "https://a.test"+path, args...)
				if status != tt.want {
					t.Errorf("%s as %q with %s: %d, want %d", path, tt.user, version, status, tt.want)
				}
				if status == 200 && path != "/page.html" && !strings.HasSuffix(body, " user= auth=") {
					t.Errorf("the site gets the password: %s", body)
				}
			}
		}
	}
	checkGuesses(t, "bob:"+password)
	// Nobody is asked for it on the way to https.
	if status, _, _ := curl(t, strangerIP, "http://a.test/"); status != 301 {
		t.Errorf("over http: %d", status)
	}
	const file = "/etc/simple-panel/passwords/a.test"
	if got := output(t, "/usr/bin/stat", "-c", "%U:%G %a", file); strings.TrimSpace(got) != "root:www-data 640" {
		t.Errorf("the file is %s", got)
	}
	if out := asSite(t, spec, "cat "+file+"; ls /etc/simple-panel/passwords"); strings.Count(out, "Permission denied") != 2 {
		t.Errorf("the user of the site: %s", out)
	}
	secret := "correct \\\"horse"
	for _, text := range []string{`correct "horse"`, secret} {
		if strings.Contains(a.logged(), text) {
			t.Error("the log of the agent has the password")
		}
		files, _ := exec.Command("/usr/bin/grep", "-rlF", "--", text, "/etc/simple-panel", "/var/lib/simple-panel", "/var/log/simple-panel").Output()
		if len(files) > 0 {
			t.Errorf("files with the password: %s", files)
		}
	}
	spec.Access.BasicAuth = nil
	apply(t, spec)
	if exists(file)() {
		t.Error("the file is left")
	}
	if status, _, _ := curl(t, strangerIP, "https://a.test/"); status != 200 {
		t.Errorf("without a password again: %d", status)
	}
	// A site that asks for no password limits nobody, whatever the browser sends.
	if got := rush(t, strangerIP, 4, 250, "--user", "bob:guess"); got["200"] != 1000 {
		t.Errorf("a site without a password: %v", got)
	}
}

// checkAccessTab compares what the tab Access says about who can open the first site with what nginx does.
func checkAccessTab(t *testing.T, b *browser) {
	t.Helper()
	const tab, vhost = "/sites/1/access", "/etc/simple-panel/nginx/sites/shop.test.conf"
	says := func(when, want string, asks bool) {
		t.Helper()
		if now := b.get(t, tab+"/now"); now.status != 200 || !strings.Contains(now.body, want) {
			t.Errorf("%s: no %q: %d %s", when, want, now.status, now.body)
		}
		eventually(t, fmt.Sprintf("%s: nginx asks for a password: %t", when, asks), func() bool { // after a reload, the old workers can take one more
			status := output(t, "/usr/bin/curl", "--silent", "--output", "/dev/null", "--write-out", "%{http_code}", "--resolve", "shop.test:80:127.0.0.1", "http://shop.test/")
			return (status == "401") == asks
		})
	}
	says("a new site", "Open to everybody", false)
	password := url.Values{"version": {b.fieldOf(t, tab, "version")}, "user": {"bob"}, "password": {"correct horse"}, "confirm_code": {b.freshCode(t)}}
	b.jobSucceeds(t, "a password", b.post(t, tab+"/password", password))
	says("with a password", "Asks for a password", true)
	says("without a certificate", "can be read by others on the way", true)

	// Somebody takes it away behind the panel.
	before, err := os.ReadFile(vhost)
	if err != nil {
		t.Fatal(err)
	}
	write(t, vhost, regexp.MustCompile(`(?m)^    auth_basic.*\n`).ReplaceAllString(string(before), ""))
	output(t, "/usr/bin/simple-panel", "nginx", "reload")
	says("changed by hand", "Not certain", false)
	write(t, vhost, string(before))
	output(t, "/usr/bin/simple-panel", "nginx", "reload")
	says("as before", "Asks for a password", true)

	removal := b.post(t, tab+"/password/delete", url.Values{"version": {b.fieldOf(t, tab, "version")}})
	b.jobSucceeds(t, "no password", b.confirm(t, tab+"/password/delete", removal, "Everybody on the internet can open the site then"))
	says("without a password again", "Open to everybody", false)
}

// rush has several people at one address send n requests each for a file of a.test, as fast as
// they can, and counts the answers by their status.
func rush(t *testing.T, from string, people, n int, args ...string) map[string]int {
	t.Helper()
	server := webIP
	if strings.Contains(from, ":") {
		server = "[" + webIPv6 + "]"
	}
	args = append(append([]string{"netns", "exec", outside, "/usr/bin/curl", "--silent", "--insecure", "--interface", from,
		"--resolve", "a.test:443:" + server, "--parallel", "--parallel-immediate", "--parallel-max", "250", "--max-time", "90",
		"--output", "/dev/null", "--write-out", "%{http_code}\n"}, args...), fmt.Sprintf("https://a.test/page.html?[1-%d]", n))
	counts := map[string]int{}
	var mu sync.Mutex
	var all sync.WaitGroup
	for range people {
		all.Go(func() {
			out, err := exec.Command("/usr/sbin/ip", args...).Output()
			if err != nil {
				t.Errorf("curl from %s: %v", from, err)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, status := range strings.Fields(string(out)) {
				counts[status]++
			}
		})
	}
	all.Wait()
	return counts
}

// checkGuesses tries passwords of a.test as fast as it can.
func checkGuesses(t *testing.T, right string) {
	t.Helper()
	// Ten people behind one address open a page with 100 files.
	began := time.Now()
	if got := rush(t, strangerIP, 10, 101, "--user", right); got["200"] != 1010 {
		t.Errorf("ten people at once: %v", got)
	}
	t.Logf("ten people had their pages after %v", time.Since(began).Round(100*time.Millisecond))

	// Whoever has one address of IPv6 has all that begin with the same half.
	guesses := make(chan map[string]int)
	go func() { guesses <- rush(t, strangerIPv6, 10, 250, "--user", "bob:guess") }()
	time.Sleep(3 * time.Second)
	if got := rush(t, neighbourIP6, 2, 250, "--user", right); got["429"] == 0 {
		t.Errorf("another address of the same visitor, during the guesses: %v", got)
	}
	if got := rush(t, cloudIP, 3, 100, "--user", right); got["200"] != 300 {
		t.Errorf("another visitor, during the guesses: %v", got)
	}
	if got := <-guesses; got["401"] < 1000 || got["429"] < 500 || got["401"]+got["429"] != 2500 {
		t.Errorf("2500 guesses at once: %v", got)
	}
	// Without a password there is nothing to guess: a browser asks like that first.
	if got := rush(t, strangerIP, 4, 250); got["401"] != 1000 {
		t.Errorf("without a password: %v", got)
	}
}

// checkChallenges fetches a file like Let's Encrypt does, with every combination
// of the settings, from an address that is not let in otherwise.
func checkChallenges(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	const dir = "/var/lib/simple-panel/acme/.well-known/acme-challenge"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("proof"), 0o644); err != nil {
		t.Fatal(err)
	}
	hash, err := call[api.SitePasswordHash](t, api.OpSiteHashPassword, api.SitePassword{Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	check := func(spec api.SiteSpec, what string) {
		t.Helper()
		apply(t, spec)
		for _, name := range []string{"a.test", "www.a.test"} {
			if status, _, body := curl(t, strangerIP, "http://"+name+"/.well-known/acme-challenge/token"); status != 200 || body != "proof" {
				t.Errorf("%s, %s: %d %q", name, what, status, body)
			}
		}
		// The exception is for these files only.
		if spec.Access.CloudflareOnly {
			for _, path := range []string{"/", "/.well-known/acme-challenge/../../", "/.well-known/acme-challenge", "/x/.well-known/acme-challenge/token"} {
				if status, _, _ := curl(t, strangerIP, "http://a.test"+path); status != 0 {
					t.Errorf("%s, %s: %d", path, what, status)
				}
			}
		}
	}
	static := spec
	static.Kind, static.PHP = api.KindStatic, nil
	for n := range 64 {
		s := static
		s.Enabled = n&1 == 0
		s.Access = api.AccessSpec{MainDomainOnly: n&2 != 0, HTTP3: n&2 != 0, CloudflareOnly: n&4 != 0}
		if n&8 != 0 {
			s.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: hash.Hash}
		}
		if n&16 != 0 {
			s.Access.BlockedIPs = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}
		}
		if n&32 != 0 {
			s.Access.Redirects = []api.Redirect{{From: "/", To: "/start", Code: 301}, {From: "/token", To: "/x", Code: 302}}
		}
		check(s, fmt.Sprintf("enabled %v, %+v", s.Enabled, s.Access))
	}
	all := api.AccessSpec{
		MainDomainOnly: true, HTTP3: true, CloudflareOnly: true, BasicAuth: &api.BasicAuth{User: "bob", Hash: hash.Hash},
		BlockedIPs: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, Redirects: []api.Redirect{{From: "/", To: "/start", Code: 301}},
	}
	spec.Access = all
	check(spec, "PHP")
	target := parse(t, ident.ParseProxyTarget, "http://127.0.0.1:3999")
	static.Kind, static.Proxy, static.Access = api.KindProxy, &target, all
	check(static, "proxy")
	static.TLS.Mode = api.TLSSelfSigned
	check(static, "without a redirect to https")
	apply(t, spec)
}

// checkProxy makes sure that a program behind a reverse proxy is told the same as
// PHP.
func checkProxy(t *testing.T, ca issuer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:3998")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "host=%s forwarded=%s from=%s/%s auth=%s uri=%s", r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Real-IP"), r.Header.Get("X-Forwarded-For"), r.Header.Get("Authorization"), r.RequestURI)
	})}
	go server.Serve(ln)
	defer server.Close()

	spec := phpSpec(t, "proxy.test", "8.4")
	target := parse(t, ident.ParseProxyTarget, "http://"+ln.Addr().String())
	spec.Kind, spec.PHP, spec.PublicDir, spec.Proxy = api.KindProxy, nil, ident.PublicDir{}, &target
	mustApply(t, spec)
	cert, key := ca.issue(t, "proxy.test")
	if res, err := call[api.TLSUploaded](t, api.OpTLSUpload, api.TLSUpload{Domain: spec.Domain, Certificate: cert, Key: key}); err != nil || res.Refusal != "" {
		t.Fatalf("upload: %+v, %v", res, err)
	}
	hash, err := call[api.SitePasswordHash](t, api.OpSiteHashPassword, api.SitePassword{Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	spec.TLS.Mode = api.TLSCustom
	spec.Access = api.AccessSpec{
		HTTP3: true, CloudflareOnly: true, BasicAuth: &api.BasicAuth{User: "bob", Hash: hash.Hash},
		Redirects: []api.Redirect{{From: "/old", To: "/new", Code: 301}}, BlockedIPs: []netip.Prefix{netip.MustParsePrefix("192.0.2.56/32")},
	}
	apply(t, spec)
	checkHealthy(t, spec)
	for _, version := range []string{"--http1.1", "--http3-only"} {
		status, _, body := curl(t, cloudIP, "https://proxy.test/x?y=z", version, "--user", "bob:correct horse", "--header", "CF-Connecting-IP: "+visitorIP)
		if want := "host=proxy.test forwarded=proxy.test from=" + visitorIP + "/" + visitorIP + " auth= uri=/x?y=z"; status != 200 || body != want {
			t.Errorf("%s: %d %q, want %q", version, status, body, want)
		}
	}
	for want, args := range map[int][]string{
		301: {cloudIP, "https://proxy.test/old"},
		401: {cloudIP, "https://proxy.test/"},
		403: {cloudIP, "https://proxy.test/", "--header", "CF-Connecting-IP: 192.0.2.56"},
		0:   {strangerIP, "https://proxy.test/"},
	} {
		if status, _, _ := curl(t, args[0], args[1], args[2:]...); status != want {
			t.Errorf("%q: %d, want %d", args, status, want)
		}
	}
	mustDelete(t, spec)
}

// checkManySites makes sure that nginx has room for the variables of many sites. It
// says so only if not, and an administrator would see that at every test.
func checkManySites(t *testing.T) {
	t.Helper()
	const dir = "/etc/simple-panel/nginx/sites/"
	var conf strings.Builder
	for i := range 1000 {
		user := fmt.Sprintf("sp_a_long_name_%04d_1a2b3c", i)
		fmt.Fprintf(&conf, "geo $blocked_%[1]s { default 0; 192.0.2.7 1; }\nmap \"$is_challenge$blocked_%[1]s\" $refused_%[1]s { default 0; 01 1; }\n", user)
	}
	if err := os.WriteFile(dir+"many.conf", []byte(conf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir + "many.conf")
	out, err := exec.Command("/usr/sbin/nginx", "-t", "-q", "-c", "/etc/simple-panel/nginx/nginx.conf").CombinedOutput()
	if err != nil || len(out) > 0 {
		t.Errorf("nginx -t with many sites: %v\n%s", err, out)
	}
}

func firewallRule(t *testing.T, port, proto, from, note string) api.FirewallRule {
	t.Helper()
	r := api.FirewallRule{Port: parse(t, ident.ParsePort, port), Proto: proto, Note: note}
	if from != "" {
		network := parse(t, ident.ParseNetwork, from)
		r.From = &network
	}
	return r
}

// applyFirewall has the firewall get these rules. Whatever somebody else has made goes, as whoever answers the question of the page wants it.
func applyFirewall(t *testing.T, rules ...api.FirewallRule) error {
	t.Helper()
	request := api.FirewallApply{Rules: rules, Others: []string{}}
	for _, other := range firewallState(t).Others {
		request.Others = append(request.Others, other.Text)
	}
	_, err := call[struct{}](t, api.OpFirewallApply, request)
	return err
}

func firewallState(t *testing.T) api.FirewallStatus {
	t.Helper()
	state, err := call[api.FirewallStatus](t, api.OpFirewallStatus, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// checkRulesOfOthers has somebody change the rules on the server with ufw. app is for port 9100, on which something listens.
func checkRulesOfOthers(t *testing.T, app api.FirewallRule, check func(what string, want map[string]bool)) {
	t.Helper()
	ufw := func(args string) string { t.Helper(); return output(t, "/usr/sbin/ufw", strings.Fields(args)...) }
	if err := applyFirewall(t, app); err != nil {
		t.Fatal(err)
	}
	passedOn, outgoing := "route allow 9999", "allow out 25/tcp"
	for _, args := range []string{passedOn, outgoing, "prepend deny from " + clientIP(3), "allow 9103/tcp", "allow in on eth9", "limit log 443/tcp comment mine", "allow OpenSSH", "delete allow 80/tcp"} {
		ufw(args)
	}
	check("rules of somebody else", map[string]bool{clientIP(3) + " 9100": false, clientIP(2) + " 9103": true, clientIP(2) + " 80": false})
	state := firewallState(t)
	var names []string
	for _, other := range state.Others {
		names = append(names, other.Text)
		if closes := !strings.HasPrefix(other.Text, "ufw allow "); other.Closes != closes {
			t.Errorf("%+v", other)
		}
	}
	slices.Sort(names)
	if want := []string{"ufw allow 9103/tcp", "ufw allow OpenSSH", "ufw allow in on eth9", "ufw deny from " + clientIP(3), "ufw limit log 443/tcp"}; !slices.Equal(names, want) {
		t.Errorf("the page names %q, want %q", names, want)
	}
	before := ufw("show added")
	if _, err := call[struct{}](t, api.OpFirewallApply, api.FirewallApply{Rules: []api.FirewallRule{app}, Others: names[1:]}); err == nil || !strings.Contains(err.Error(), names[0]) || ufw("show added") != before {
		t.Errorf("one goes that nobody was asked about: %v\n%s", err, ufw("show added"))
	}
	if err := applyFirewall(t, app); err != nil {
		t.Error(err)
	}
	check("without them", map[string]bool{clientIP(3) + " 9100": true, clientIP(2) + " 9103": false, clientIP(2) + " 80": true, clientIP(2) + " 443": true, clientIP(2) + " 22": true})
	if left := ufw("show added"); !strings.Contains(left, "ufw "+passedOn+"\n") || !strings.Contains(left, "ufw "+outgoing+"\n") || len(firewallState(t).Others) > 0 {
		t.Errorf("rules that are left:\n%s", left)
	}
	ufw("route delete allow 9999")
	ufw("delete " + outgoing)

	// ufw is ended while it loads the rules: it is to be on, and the kernel has none. The agent sees that when it starts. A firewall that
	// somebody has turned off stays off.
	output(t, "/lib/ufw/ufw-init", "force-stop")
	check("without rules in the kernel", map[string]bool{clientIP(2) + " 9103": true})
	if state := firewallState(t); state.Active {
		t.Errorf("without rules in the kernel: %+v", state)
	}
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, time.Minute, "the agent loads the rules", func() bool { return firewallState(t).Active })
	check("after the agent has started", map[string]bool{clientIP(2) + " 9103": false, clientIP(2) + " 9100": true, clientIP(2) + " 22": true, clientIP(2) + " 443": true})
	output(t, "/usr/sbin/iptables", "-P", "INPUT", "ACCEPT")
	if state := firewallState(t); !state.Active || state.Refuses {
		t.Errorf("the kernel lets in everybody: %+v", state)
	}
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, time.Minute, "the agent sets the policy", func() bool { return firewallState(t).Refuses })
	ufw("disable")
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	time.Sleep(20 * time.Second)
	if firewallState(t).Active {
		t.Error("the agent has turned on a firewall that somebody has turned off")
	}
	ufw("--force enable")

	// The kernel has lost rules, as if it had refused them.
	for client, args := range map[string][]string{
		clientIP(2): {"/usr/sbin/iptables", "-D", "ufw-user-input"},
		"fd00:5::2": {"/usr/sbin/ip6tables", "-D", "ufw6-user-input"},
	} {
		output(t, args[0], append(args[1:], "-p", "tcp", "-m", "tcp", "--dport", "9100", "-j", "ACCEPT")...)
		check("not in the kernel", map[string]bool{client + " 9100": false})
		if slices.ContainsFunc(firewallState(t).Rules, app.Same) {
			t.Error("the page says that the port is open")
		}
		if err := applyFirewall(t, app); err != nil {
			t.Error(err)
		}
		check("loaded again", map[string]bool{client + " 9100": true})
	}
}

// alwaysReaches connects again and again from an address while change runs, and fails if a first packet is lost even once: the
// kernel would only send the next one after a second.
func alwaysReaches(t *testing.T, what, from string, port int, change func()) {
	t.Helper()
	var wg sync.WaitGroup
	var tried, lost atomic.Int32
	done := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
				conn, err := dialOutside(ctx, from, "tcp", net.JoinHostPort(serverIP, fmt.Sprint(port)))
				cancel()
				if tried.Add(1); err != nil {
					lost.Add(1)
				} else {
					conn.Close()
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	change()
	close(done)
	wg.Wait()
	if lost.Load() > 0 || tried.Load() == 0 {
		t.Errorf("%s: %s did not get in %d times of %d", what, from, lost.Load(), tried.Load())
	}
}

// checkWhoReachesAPort changes port 9100 from everybody to a list, to another list and back. Whoever is wanted before and afterwards is
// never out.
func checkWhoReachesAPort(t *testing.T, check func(what string, want map[string]bool)) {
	t.Helper()
	probe := clientIP(2)
	for i, step := range []struct {
		sources []string
		in      map[string]bool
	}{
		{[]string{""}, map[string]bool{clientIP(3) + " 9100": true, clientIP(6) + " 9100": true}},
		{[]string{probe, clientIP(3), "fd00:5::/64"}, map[string]bool{clientIP(3) + " 9100": true, clientIP(6) + " 9100": false, "fd00:5::2 9100": true}},
		{[]string{probe, clientIP(6)}, map[string]bool{clientIP(3) + " 9100": false, clientIP(6) + " 9100": true, "fd00:5::2 9100": false}},
		{[]string{""}, map[string]bool{clientIP(3) + " 9100": true, "fd00:5::2 9100": true}},
	} {
		var rules []api.FirewallRule
		for _, from := range step.sources {
			rules = append(rules, firewallRule(t, "9100", "tcp", from, ""), firewallRule(t, "9100", "udp", from, ""))
		}
		apply := func() {
			if err := applyFirewall(t, rules...); err != nil {
				t.Errorf("%q: %v", step.sources, err)
			}
		}
		if i == 0 { // nobody gets in yet
			apply()
		} else {
			alwaysReaches(t, fmt.Sprintf("%q", step.sources), probe, 9100, apply)
		}
		check(fmt.Sprintf("%q", step.sources), step.in)
	}
}

// TestSetupFirewallRules uses the packaged agent on a server that was set up, and a
// reboot.
func TestSetupFirewallRules(t *testing.T) {
	const note = `it's "mine" $(reboot); ż`
	app, some := firewallRule(t, "9100", "tcp", "", note), firewallRule(t, "9101", "tcp", clientIP(3), "")
	game := firewallRule(t, "9102", "udp", "fd00:5::/64", "")
	listen := func(port int) {
		t.Helper()
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					_, _ = io.Copy(conn, conn) // until the client has gone
				}()
			}
		}()
	}
	check := func(what string, want map[string]bool) {
		t.Helper()
		for client, ok := range want {
			from, port, _ := strings.Cut(client, " ")
			host := serverIP
			if strings.Contains(from, ":") {
				host = serverIPv6
			}
			if n, _ := strconv.Atoi(port); reaches(from, host, n) != ok {
				t.Errorf("%s: %s reaches port %s: %v, want %v", what, from, port, !ok, ok)
			}
		}
	}
	const v6 = "fd00:5::2"
	// Port 9102 belongs to an IPv6-only UDP rule. A listening TCP service
	// on the same number must stay private, also after loading the saved rules.
	checkGame := func(when string, allowed bool) {
		t.Helper()
		if got := reachesUDP(t, v6, serverIPv6, 9102); got != allowed {
			t.Errorf("%s: IPv6 UDP on 9102 = %t, want %t", when, got, allowed)
		}
		if reachesUDP(t, clientIP(2), serverIP, 9102) {
			t.Errorf("%s: IPv4 reached the IPv6-only UDP service", when)
		}
	}
	open := map[string]bool{
		clientIP(2) + " 9100": true, v6 + " 9100": true, clientIP(2) + " 9101": false, clientIP(3) + " 9101": true, v6 + " 9101": false,
		clientIP(2) + " 9102": false, v6 + " 9102": false,
		clientIP(2) + " 9103": false, clientIP(2) + " 22": true, clientIP(2) + " 443": true,
	}
	if _, err := os.Stat(rebootFile); err == nil {
		if err := os.Remove(rebootFile); err != nil {
			t.Fatal(err)
		}
		waitActive(t, "ufw.service")
		waitActive(t, agentUnit)
		outsideNetwork(t)
		listen(9100)
		listen(9101)
		listen(9102)
		listen(9103)
		check("after the reboot", open)
		checkGame("after the reboot", true)
		if err := applyFirewall(t, app, some, game); err != nil {
			t.Errorf("apply: %v", err)
		}
		if state := firewallState(t); !state.Active || len(state.Rules) != 3 {
			t.Errorf("state after the reboot: %+v", state)
		}
		return
	}

	freshInstall(t)
	outsideNetwork(t)
	_, public := newKey(t, "admin")
	// Somebody has turned on the service that removes the rules of all others at its start and at its end.
	stopDailyApt(t)
	aptGet(t, "update")
	aptGet(t, "install", "nftables")
	write(t, "/etc/nftables.conf", "flush ruleset\n")
	output(t, "/usr/bin/systemctl", "enable", "--now", "nftables.service")
	out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	stopDailyApt(t)
	if state := property(t, "nftables.service", "LoadState") + " " + property(t, "nftables.service", "ActiveState"); state != "masked inactive" || strings.Count(string(out), "Masking nftables.service") != 1 {
		t.Errorf("nftables.service is %s:\n%s", state, out)
	}
	for _, port := range []int{22, 80, 443} {
		if !reaches(clientIP(2), serverIP, port) {
			t.Errorf("port %d is closed after the setup:\n%s", port, output(t, "/usr/sbin/ufw", "show", "added"))
		}
	}
	b := newBrowser(clientIP(2))
	b.gate = out.gate(t)
	// The largest form has to get through nginx. Without a session it leads nowhere.
	for size, want := range map[int]int{320 << 10: 303, 400 << 10: 413} {
		if a := b.post(t, "/sites/1/access", url.Values{"redirects": {strings.Repeat("x", size-20)}}); a.status != want {
			t.Errorf("a form of %d bytes: %d, want %d", size, a.status, want)
		}
	}
	listen(9100)
	listen(9101)
	listen(9102)
	listen(9103)
	setup := output(t, "/usr/sbin/ufw", "show", "added")
	sorted := func(rules string) string { return strings.Join(slices.Sorted(strings.Lines(rules)), "") }

	check("before", map[string]bool{clientIP(2) + " 9100": false, clientIP(3) + " 9101": false})
	if err := applyFirewall(t, app, some, game); err != nil {
		t.Fatal(err)
	}
	check("with rules", open)
	checkGame("with rules", true)
	added := output(t, "/usr/sbin/ufw", "show", "added")
	for _, want := range []string{
		"ufw allow 9100/tcp comment 'simple-panel rule: it_s _mine_ __reboot__ _'\n",
		"ufw allow from " + clientIP(3) + " to any port 9101 proto tcp comment 'simple-panel rule'\n",
		"ufw allow from fd00:5::/64 to any port 9102 proto udp comment 'simple-panel rule'\n",
	} {
		if !strings.Contains(added, want) {
			t.Errorf("no %q in\n%s", want, added)
		}
	}
	// The port of SSH is not one of the list, whatever that says.
	if err := applyFirewall(t, game, some, app, firewallRule(t, "22", "tcp", clientIP(3), "")); err != nil {
		t.Error(err)
	}
	if again := output(t, "/usr/sbin/ufw", "show", "added"); again != added {
		t.Errorf("applying again changed the rules:\n%s", again)
	}

	state := firewallState(t)
	if !state.Active || !state.Refuses || len(state.Fixed) != 4 || len(state.Rules) != 3 || len(state.Others) > 0 || len(state.Differs) > 0 {
		t.Errorf("state %+v", state)
	}
	for _, f := range state.Fixed {
		if !f.Open {
			t.Errorf("%+v is not open", f)
		}
	}
	services := map[string]api.Service{}
	for _, s := range state.Services {
		services[s.Port+"/"+s.Proto] = s
	}
	if s := services["9100/tcp"]; s.Program != "vm.test" || s.Local {
		t.Errorf("port 9100: %+v", s)
	}
	if s := services["3306/tcp"]; s.Program != "mariadbd" || !s.Local {
		t.Errorf("port 3306: %+v", s)
	}
	if s := services["443/udp"]; s.Program != "nginx" || s.Local {
		t.Errorf("port 443/udp: %+v", s)
	}

	// The question before a port is closed says that whoever is connected can go on.
	open9101, err := dialOutside(t.Context(), clientIP(3), "tcp", net.JoinHostPort(serverIP, "9101"))
	if err != nil {
		t.Fatal(err)
	}
	defer open9101.Close()

	// SSH moves to a port that the owner has opened here. It must not be closed.
	conf := "/etc/ssh/sshd_config.d/00-port.conf"
	if err := os.WriteFile(conf, []byte("Port 22\nPort 9100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := applyFirewall(t, app); err != nil {
		t.Error(err)
	}
	check("closed meanwhile", map[string]bool{clientIP(3) + " 9101": false})
	if err := open9101.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Error(err)
	}
	if _, err := open9101.Write([]byte("x")); err != nil {
		t.Errorf("an open connection to a port that was closed: %v", err)
	} else if _, err := io.ReadFull(open9101, make([]byte, 1)); err != nil {
		t.Errorf("no answer over an open connection to a port that was closed: %v", err)
	}
	check("the port of SSH", map[string]bool{clientIP(2) + " 9100": true, clientIP(3) + " 9101": false})
	checkGame("after removing the UDP rule", false)
	if left := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(left, "ufw allow 9100/tcp comment 'simple-panel: SSH'\n") {
		t.Errorf("rules for the port of SSH:\n%s", left)
	}
	// It moves away again, and the setup closes the port.
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
	check("the port of SSH, not in the list", map[string]bool{clientIP(2) + " 9100": true})
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/simple-panel", "setup", "--non-interactive")
	check("SSH has moved away", map[string]bool{clientIP(3) + " 9100": false, clientIP(2) + " 22": true})
	if left := output(t, "/usr/sbin/ufw", "show", "added"); sorted(left) != sorted(setup) {
		t.Errorf("rules that are left:\n%s\nwant\n%s", left, setup)
	}
	checkRulesOfOthers(t, app, check)
	checkWhoReachesAPort(t, check)

	// The firewall is turned off by hand. The panel says so and does not turn it on.
	output(t, "/usr/sbin/ufw", "disable")
	if err := applyFirewall(t, app); err != nil {
		t.Error(err)
	}
	if state := firewallState(t); state.Active || len(state.Rules) != 1 {
		t.Errorf("state without the firewall: %+v", state)
	}
	output(t, "/usr/sbin/ufw", "--force", "enable")

	// Killed in the middle, at any moment.
	for delay := 20 * time.Millisecond; delay < 600*time.Millisecond; delay += 60 * time.Millisecond {
		if err := applyFirewall(t); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			// Alone, or the agent is killed while applyFirewall asks for the rules that are there.
			call[struct{}](t, api.OpFirewallApply, api.FirewallApply{Rules: []api.FirewallRule{app, some, game}, Others: []string{}})
		}()
		time.Sleep(delay)
		output(t, "/usr/bin/systemctl", "kill", "--kill-whom=all", "--signal=KILL", agentUnit)
		<-done
		waitActive(t, agentUnit)
		// It adds what is missing by itself, whenever it was killed. That may have been before it had the list.
		within(t, time.Minute, "the agent finishes the change by itself", func() bool {
			state := firewallState(t)
			return state.Active && state.Refuses && !slices.ContainsFunc(state.Fixed, func(f api.FixedPort) bool { return !f.Open }) && (len(state.Rules) == 0 || len(state.Rules) == 3)
		})
	}
	eventually(t, "the rules are applied again", func() bool { return applyFirewall(t, app, some, game) == nil })
	check("after interruptions", open)
	if again := output(t, "/usr/sbin/ufw", "show", "added"); len(strings.Split(again, "\n")) != len(strings.Split(added, "\n")) {
		t.Errorf("rules after interruptions:\n%s", again)
	}
	if t.Failed() {
		return
	}
	if err := os.WriteFile(rebootFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestSetupWhoReachesSSH has only some addresses reach SSH. Whoever is wanted before and afterwards is never out.
func TestSetupWhoReachesSSH(t *testing.T) {
	freshInstall(t)
	outsideNetwork(t)
	key, public := newKey(t, "admin")
	mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	stopDailyApt(t)
	// This test runs in a session over SSH, which comes from the gateway of the machine.
	route := strings.Fields(output(t, "/usr/sbin/ip", "-4", "route", "show", "default"))
	gateway, err := netip.MustParseAddr(route[slices.Index(route, "via")+1]).Prefix(24)
	if err != nil {
		t.Fatal(err)
	}
	const v6 = "fd00:5::2"
	stranger, probe, admin := clientIP(3), clientIP(2), clientIP(5) // sshd keeps out for some seconds whoever only connects and never logs in
	some := []netip.Prefix{gateway, netip.MustParsePrefix(probe + "/32"), netip.MustParsePrefix(admin + "/32"), netip.MustParsePrefix("fd00:5::/64")}
	change := func(from ...netip.Prefix) {
		t.Helper()
		if _, err := call[struct{}](t, api.OpFirewallApply, api.FirewallApply{SSH: &api.FirewallSSH{From: append([]netip.Prefix{}, ident.Shortest(from)...)}, Others: []string{}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, port int, strangers bool) {
		t.Helper()
		if got := reaches(stranger, serverIP, port); got != strangers {
			t.Errorf("%s: a stranger reaches port %d: %v", when, port, got)
		}
		if !reaches(probe, serverIP, port) || !reaches(v6, serverIPv6, port) {
			t.Errorf("%s: somebody of the list does not reach port %d", when, port)
		}
	}
	check("before", 22, true)
	open, err := dialOutside(t.Context(), stranger, "tcp", net.JoinHostPort(serverIP, "22"))
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	alwaysReaches(t, "from everybody to a list", probe, 22, func() { change(some...) })
	check("with a list", 22, false)
	if !reaches(stranger, serverIP, 443) {
		t.Error("a stranger does not reach the websites")
	}
	// Whoever is connected goes on.
	if err := errors.Join(open.SetDeadline(time.Now().Add(10*time.Second)), func() error { _, err := open.Write([]byte("SSH-2.0-test\r\n")); return err }()); err != nil {
		t.Errorf("an open connection: %v", err)
	}
	for got, buffer := 0, make([]byte, 4096); got < 200; { // the greeting has some 40, and only then comes the answer
		n, err := open.Read(buffer)
		if got += n; err != nil {
			t.Errorf("an open connection: %v after %d bytes", err, got)
			break
		}
	}

	// Neither the setup nor "ssh confirm" opens it again, and another port gets the same list.
	if text, err := ssh(t, admin, "admin@"+serverIP, proof{key: key}, "sudo simple-panel ssh confirm"); err != nil || !strings.Contains(text, "Done.") {
		t.Errorf("ssh confirm: %v\n%s", err, text)
	}
	if text := string(mustRun(t, "setup", "--non-interactive")); !strings.Contains(text, "Only these addresses can reach SSH: ") {
		t.Errorf("the setup does not say who reaches SSH:\n%s", text)
	}
	const conf = "/etc/ssh/sshd_config.d/10-port.conf"
	if err := os.WriteFile(conf, []byte("Port 22\nPort 2222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(text, "systemctl reload ssh") {
		t.Errorf("before sshd has read it: %v\n%s", err, text)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh")
	mustRun(t, "setup", "--non-interactive")
	check("another port", 2222, false)
	check("the first port", 22, false)
	alwaysReaches(t, "from a list to everybody", probe, 22, func() { change() })
	check("everybody again", 22, true)
	check("everybody again", 2222, true)
}
