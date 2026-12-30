//go:build vm

package vm

import (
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

func applyFirewall(t *testing.T, rules ...api.FirewallRule) error {
	t.Helper()
	remove := []api.FirewallRule{}
	for _, e := range firewallState(t).Rules {
		if e.Own && e.Rule != nil {
			remove = append(remove, *e.Rule)
		}
	}
	_, err := call[struct{}](t, api.OpFirewallApply, api.FirewallApply{Rules: rules, Remove: remove})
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

// checkUnlistedRules: a rule of the panel that is not in its list stays until somebody deletes it.
func checkUnlistedRules(t *testing.T) {
	t.Helper()
	old := firewallRule(t, "4711", "tcp", "", "")
	if err := applyFirewall(t, old); err != nil {
		t.Fatal(err)
	}
	has := func() bool {
		return slices.ContainsFunc(firewallState(t).Rules, func(e api.FirewallEntry) bool { return e.Own && e.Is(old) })
	}
	if _, err := call[struct{}](t, api.OpFirewallApply, api.FirewallApply{Remove: []api.FirewallRule{}}); err != nil || !has() {
		t.Errorf("without a word about it, the rule is there: %v, %v", has(), err)
	}
	if _, err := call[struct{}](t, api.OpFirewallApply, api.FirewallApply{}); err == nil || !has() {
		t.Errorf("a request without what goes: %v, %v", has(), err)
	}
	if _, err := call[struct{}](t, api.OpFirewallApply, api.FirewallApply{Remove: []api.FirewallRule{old}}); err != nil || has() {
		t.Errorf("deleted by name, the rule is there: %v, %v", has(), err)
	}
}

// setupWithRules sets up a server on which the owner has rules of ufw already.
func setupWithRules(t *testing.T, public string) setupOutput {
	t.Helper()
	stopDailyApt(t)
	aptGet(t, "update")
	aptGet(t, "install", "ufw")
	// A rule that closes a port which the setup needs. It is not touched.
	output(t, "/usr/sbin/ufw", "deny", "log", "22")
	added := func() string { return output(t, "/usr/sbin/ufw", "show", "added") }
	before := added()
	refused, err := simplePanel("setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	if err == nil || !strings.Contains(refused, `the firewall rule "ufw deny log 22" closes port 22/tcp`) || !strings.Contains(refused, "Nothing was changed") || added() != before || exists("/usr/sbin/nginx")() {
		t.Errorf("setup behind a deny: %v\n%s", err, refused)
	}
	_, remove, _ := strings.Cut(refused, "to remove it, run: ufw ")
	remove, _, _ = strings.Cut(remove, "\n")
	output(t, "/usr/sbin/ufw", strings.Fields(remove)...)
	// Rules that let in only some and name none of these ports, for example for a VPN. They
	// say nothing about the websites and the panel, so the first setup opens those for
	// everybody. For one that names the port, see checkOwnersRules.
	some := [][]string{
		{"allow", "OpenSSH"},
		{"allow", "in", "on", "eth0"},
		{"allow", "from", "10.0.0.0/8"},
		{"allow", "from", "any", "port", "53"},
	}
	for _, args := range some {
		output(t, "/usr/sbin/ufw", args...)
	}
	out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	stopDailyApt(t)
	for _, port := range []int{22, 80, 443} {
		if !reaches(clientIP(2), serverIP, port) {
			t.Errorf("port %d is closed after the setup:\n%s", port, added())
		}
	}
	for _, args := range some {
		output(t, "/usr/sbin/ufw", append([]string{"delete"}, args...)...)
	}
	return out
}

// checkOwnersRules has the owner make rules that are about the port of a rule of the
// panel. app is for port 9100, on which something listens.
func checkOwnersRules(t *testing.T, app api.FirewallRule, check func(what string, want map[string]bool)) {
	t.Helper()
	ufw := func(args ...string) string { t.Helper(); return output(t, "/usr/sbin/ufw", args...) }
	added := func() string { return ufw("show", "added") }

	// Rules that write a log. ufw would replace them.
	for _, mine := range []string{"allow log 9100/tcp", "limit log-all 9100/tcp", "deny log 9100/tcp"} {
		ufw(strings.Fields(mine)...)
		before := added()
		err := applyFirewall(t, app)
		if allowed := strings.HasPrefix(mine, "allow"); allowed != (err == nil) || !allowed && !strings.HasSuffix(err.Error(), "leaves alone: ufw "+mine) {
			t.Errorf("%s: %v", mine, err)
		}
		if err := applyFirewall(t); err != nil {
			t.Errorf("%s: %v", mine, err)
		}
		if after := added(); after != before {
			t.Errorf("%s was changed:\n%s", mine, after)
		}
		ufw(append([]string{"delete"}, strings.Fields(mine)...)...)
	}

	// Rules in front that close the port without being about exactly the same.
	for _, mine := range []string{"deny 9100", "reject 9000:9200/tcp", "deny proto tcp from any"} {
		ufw(strings.Fields(mine)...)
		if err := applyFirewall(t, app); err == nil || !strings.Contains(err.Error(), "conflict: The firewall has another rule about port 9100/tcp for everybody") {
			t.Errorf("%s: %v", mine, err)
		}
		check(mine, map[string]bool{clientIP(2) + " 9100": false})
		ufw(append([]string{"delete"}, strings.Fields(mine)...)...)
	}
	// Behind the rule it changes nothing.
	if err := applyFirewall(t, app); err != nil {
		t.Error(err)
	}
	ufw("deny", "9100")
	if err := applyFirewall(t, app); err != nil {
		t.Errorf("a deny behind the rule: %v", err)
	}
	check("a deny behind the rule", map[string]bool{clientIP(2) + " 9100": true})
	ufw("delete", "deny", "9100")

	// The owner turns on logging for a rule of the panel. It can still be deleted.
	ufw("allow", "log", "9100/tcp", "comment", "simple-panel rule")
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
	check("a rule with a log is deleted", map[string]bool{clientIP(2) + " 9100": false})
	checkUnlistedRules(t)

	// The setup leaves such rules alone too.
	ufw("allow", "log", "443/tcp", "comment", "mine")
	before := added()
	mustRun(t, "setup", "--non-interactive")
	stopDailyApt(t)
	if after := added(); after != before {
		t.Errorf("the setup changed the rules:\n%s\nbefore\n%s", after, before)
	}
	ufw("allow", "443/tcp", "comment", "simple-panel: websites")

	// He lets only some reach the panel. The page says so, and nothing opens it for others.
	limit := []string{"from", clientIP(2), "to", "any", "port", "443", "proto", "tcp"}
	ufw("delete", "allow", "443/tcp")
	ufw("delete", "allow", "443/udp")
	ufw(append([]string{"allow"}, limit...)...)
	before = added()
	limited := func() string {
		t.Helper()
		for _, f := range firewallState(t).Fixed {
			if f.Port == "443" && f.Proto == "tcp" && !f.Open {
				return f.Limited
			}
		}
		return ""
	}
	if got := limited(); !strings.HasPrefix(got, "Only some addresses can reach the websites and the panel at port 443") || !strings.Contains(got, clientIP(2)) {
		t.Errorf("the limited panel: %q", got)
	}
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
	out := mustRun(t, "setup", "--non-interactive")
	if !strings.Contains(string(out), limited()) {
		t.Errorf("the page says %q, and the setup\n%s", limited(), out)
	}
	if after := added(); after != before {
		t.Errorf("rules with a limited panel:\n%s\nbefore\n%s", after, before)
	}
	check("a limited panel", map[string]bool{clientIP(2) + " 443": true, clientIP(3) + " 443": false})
	ufw("allow", "443/tcp", "comment", "simple-panel: websites")
	ufw("allow", "443/udp", "comment", "simple-panel: websites")
	ufw(append([]string{"delete", "allow"}, limit...)...)

	// An application is known by the ports that ufw has for it.
	const profile = "/etc/ufw/applications.d/sp-test"
	if err := os.WriteFile(profile, []byte("[My App]\ntitle=x\ndescription=x\nports=9100/tcp\n\n[Other App]\ntitle=x\ndescription=x\nports=9200/tcp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ufw("deny", "Other App")
	if err := applyFirewall(t, app); err != nil {
		t.Errorf("a rule for another application: %v", err)
	}
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
	ufw("deny", "My App")
	if err := applyFirewall(t, app); err == nil || !strings.Contains(err.Error(), "ufw deny 'My App'") {
		t.Errorf("behind a rule for the application: %v", err)
	}
	for _, name := range []string{"My App", "Other App"} {
		ufw("delete", "deny", name)
	}
	if err := os.Remove(profile); err != nil {
		t.Fatal(err)
	}

	// SSH that is only open through an application, and websites that a rule closes for one
	// kind of address.
	ufw("allow", "OpenSSH")
	ufw("delete", "allow", "22/tcp")
	ufw("deny", "proto", "tcp", "from", "::/0", "to", "any", "port", "80")
	for _, f := range firewallState(t).Fixed {
		switch f.Port {
		case "22":
			if !f.Open {
				t.Errorf("SSH through an application: %+v", f)
			}
		case "80":
			if f.Open || f.Only != "IPv4" || f.Closed != "ufw deny 80/tcp" {
				t.Errorf("a rule closes port 80 for IPv6: %+v", f)
			}
		}
	}
	check("SSH through an application", map[string]bool{clientIP(2) + " 22": true, clientIP(2) + " 80": true, "fd00:5::2 80": false})
	ufw("allow", "22/tcp", "comment", "simple-panel: SSH")
	ufw("delete", "allow", "OpenSSH")
	ufw("allow", "80/tcp", "comment", "simple-panel: websites")
}

// checkOldSSHPort opens a port on the page that SSH has used before, while the rule from
// that time is still there. app is for port 9100.
func checkOldSSHPort(t *testing.T, app api.FirewallRule, check func(what string, want map[string]bool)) {
	t.Helper()
	output(t, "/usr/sbin/ufw", "allow", "9100/tcp", "comment", "simple-panel: SSH")
	left := func() (texts []string) {
		for _, e := range firewallState(t).Rules {
			if e.Left {
				texts = append(texts, e.Text)
			}
		}
		return texts
	}
	if got := left(); !slices.Equal(got, []string{"ufw allow 9100/tcp"}) {
		t.Errorf("left over from SSH: %q", got)
	}
	if err := applyFirewall(t, app); err != nil {
		t.Error(err)
	}
	if got := left(); len(got) > 0 {
		t.Errorf("still left over: %q", got)
	}
	mustRun(t, "setup", "--non-interactive")
	check("a port that SSH has left, after the setup", map[string]bool{clientIP(2) + " 9100": true})
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
	check("closed on the page", map[string]bool{clientIP(2) + " 9100": false})
}

// checkKernelRules takes rules of the panel out of the kernel, as if it had refused them.
func checkKernelRules(t *testing.T, app api.FirewallRule, check func(what string, want map[string]bool)) {
	t.Helper()
	const v6 = "fd00:5::2"
	for client, args := range map[string][]string{
		clientIP(2): {"/usr/sbin/iptables", "-D", "ufw-user-input"},
		v6:          {"/usr/sbin/ip6tables", "-D", "ufw6-user-input"},
	} {
		if err := applyFirewall(t, app); err != nil {
			t.Error(err)
		}
		output(t, args[0], append(args[1:], "-p", "tcp", "--dport", "9100", "-j", "ACCEPT")...)
		check("without the rule in the kernel", map[string]bool{client + " 9100": false})
		if err := applyFirewall(t, app); err != nil {
			t.Error(err)
		}
		check("applied again", map[string]bool{clientIP(2) + " 9100": true, v6 + " 9100": true})
	}
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
	check("deleted", map[string]bool{clientIP(2) + " 9100": false, v6 + " 9100": false})
}

// checkLimitOfRule limits the first rule, as somebody does on the server, with another one behind it that lets everybody in. The first
// one only goes if somebody has confirmed that the limit goes as well.
func checkLimitOfRule(t *testing.T, rules ...api.FirewallRule) {
	t.Helper()
	const around = "9090:9110/tcp"
	limited, others := rules[0], rules[1:]
	port := limited.Port.String() + "/" + limited.Proto
	output(t, "/usr/sbin/ufw", "limit", port, "comment", "simple-panel rule")
	output(t, "/usr/sbin/ufw", "allow", around)
	for _, kept := range [][]api.FirewallRule{{limited}, nil} {
		_, err := call[struct{}](t, api.OpFirewallApply, api.FirewallApply{Rules: others, Remove: []api.FirewallRule{limited}, Kept: kept})
		if stays := kept != nil; (err != nil) != stays || stays && !strings.Contains(err.Error(), "nobody has confirmed that, so it stays") {
			t.Errorf("a limit, confirmed: %t: %v", !stays, err)
		} else if left := output(t, "/usr/sbin/ufw", "show", "added"); strings.Contains(left, "ufw limit "+port) != stays {
			t.Errorf("a limit, confirmed: %t:\n%s", !stays, left)
		}
	}
	output(t, "/usr/sbin/ufw", "delete", "allow", around)
	if err := applyFirewall(t, rules...); err != nil {
		t.Error(err)
	}
}

// checkHalvesOfRules deletes halves of rules by their numbers, as somebody does who
// reads "ufw status numbered". Port 9100 is one of the panel, 9103 one of the owner.
func checkHalvesOfRules(t *testing.T, rules ...api.FirewallRule) {
	t.Helper()
	number := func(port, kind string) string {
		t.Helper()
		for line := range strings.Lines(output(t, "/usr/sbin/ufw", "status", "numbered")) {
			if m := regexp.MustCompile(`^\[ *(\d+)\] ` + port + `( \(v6\))? `).FindStringSubmatch(line); m != nil && (m[2] != "") == (kind == "IPv6") {
				return m[1]
			}
		}
		t.Fatalf("no rule for %s with %s", port, kind)
		return ""
	}
	entry := func(state api.FirewallStatus, text string) (found api.FirewallEntry) {
		for _, e := range state.Rules {
			if e.Text == text {
				found = e
			}
		}
		return found
	}
	for kind, left := range map[string]string{"IPv4": "IPv6", "IPv6": "IPv4"} {
		for _, port := range []string{"9100/tcp", "9103/tcp", "443/udp"} {
			output(t, "/usr/sbin/ufw", "--force", "delete", number(port, kind))
		}
		state := firewallState(t)
		for _, text := range []string{"ufw allow 9100/tcp", "ufw allow 9103/tcp"} {
			if e := entry(state, text); e.Only != left {
				t.Errorf("without %s: %+v", kind, e)
			}
		}
		for _, f := range state.Fixed {
			if half := f.Port+"/"+f.Proto == "443/udp"; f.Open == half || half && f.Only != left {
				t.Errorf("without %s: %+v", kind, f)
			}
		}
		// The panel mends its own rule, and the setup the one for websites.
		if err := applyFirewall(t, rules...); err != nil {
			t.Error(err)
		}
		if e := entry(firewallState(t), "ufw allow 9100/tcp"); e.Only != "" || e.IPv4 == 0 || e.IPv6 == 0 {
			t.Errorf("without %s, applied again: %+v", kind, e)
		}
		if out, err := simplePanel("setup", "--non-interactive"); err != nil {
			t.Errorf("the setup without %s: %v\n%s", kind, err, out)
		}
		state = firewallState(t)
		for _, f := range state.Fixed {
			if !f.Open {
				t.Errorf("without %s, after the setup: %+v", kind, f)
			}
		}
		if e := entry(state, "ufw allow 9103/tcp"); e.Only != left {
			t.Errorf("without %s, the owner's rule: %+v", kind, e)
		}

		// The owner closes the other half. The panel never takes that rule away.
		all := map[string]string{"IPv4": "0.0.0.0/0", "IPv6": "::/0"}[kind]
		output(t, "/usr/sbin/ufw", "deny", "proto", "tcp", "from", all, "to", "any", "port", "9100")
		for range 2 {
			if err := applyFirewall(t, rules...); err != nil {
				t.Error(err)
			}
			state = firewallState(t)
			if own, denied := entry(state, "ufw allow 9100/tcp"), entry(state, "ufw deny 9100/tcp"); own.Only != left || denied.Only != kind {
				t.Errorf("%s denied: %+v and %+v", kind, own, denied)
			}
		}
		output(t, "/usr/sbin/ufw", "delete", "deny", "9100/tcp")
		if err := applyFirewall(t, rules...); err != nil {
			t.Error(err)
		}
		output(t, "/usr/sbin/ufw", "allow", "9103/tcp")

		// One half is of the owner, and the panel deletes its own one. That names the kind of address, as in "from ::/0", and the other
		// half stays, in the files and in the kernel.
		kernel := func(kind string) string {
			t.Helper()
			program := map[string][]string{"IPv4": {"/usr/sbin/iptables", "ufw-user-input"}, "IPv6": {"/usr/sbin/ip6tables", "ufw6-user-input"}}[kind]
			var at []string
			for line := range strings.Lines(output(t, program[0], "-S", program[1])) {
				if strings.Contains(line, "--dport 9100 ") {
					at = append(at, strings.TrimSpace(line))
				}
			}
			return strings.Join(at, "\n")
		}
		for action, target := range map[string]string{"deny": "-j DROP", "allow": "-j ACCEPT"} {
			output(t, "/usr/sbin/ufw", "--force", "delete", number("9100/tcp", kind))
			output(t, "/usr/sbin/ufw", action, "proto", "tcp", "from", all, "to", "any", "port", "9100")
			if own := entry(firewallState(t), "ufw allow 9100/tcp"); action == "deny" && own.Only != left || kernel(left) == "" {
				t.Errorf("before the half for %s is deleted: %+v, in the kernel %q", left, own, kernel(left))
			}
			if err := applyFirewall(t, rules[1:]...); err != nil {
				t.Error(err)
			}
			his := entry(firewallState(t), "ufw "+action+" 9100/tcp")
			if his.Only != kind || his.Own || !strings.Contains(kernel(kind), target) || kernel(left) != "" {
				t.Errorf("the half for %s is deleted: of the other one the files have %+v and the kernel %q, and of this one the kernel has %q", left, his, kernel(kind), kernel(left))
			}
			output(t, "/usr/sbin/ufw", "delete", action, "9100/tcp")
			if err := applyFirewall(t, rules...); err != nil {
				t.Error(err)
			}
			if own := entry(firewallState(t), "ufw allow 9100/tcp"); own.Only != "" || !own.Own {
				t.Errorf("the panel opens the port again: %+v", own)
			}
		}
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
		clientIP(2) + " 9103": true, clientIP(2) + " 22": true, clientIP(2) + " 443": true,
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
		if state := firewallState(t); !state.Active || len(state.Rules) != 4 {
			t.Errorf("state after the reboot: %+v", state)
		}
		return
	}

	freshInstall(t)
	outsideNetwork(t)
	_, public := newKey(t, "admin")
	out := setupWithRules(t, public)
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
	output(t, "/usr/sbin/ufw", "allow", "9103/tcp") // the owner's
	setup := output(t, "/usr/sbin/ufw", "show", "added")
	sorted := func(rules string) string { return strings.Join(slices.Sorted(strings.Lines(rules)), "") }

	check("before", map[string]bool{clientIP(2) + " 9100": false, clientIP(3) + " 9101": false, clientIP(2) + " 9103": true})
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
	before := etc(t)
	if err := applyFirewall(t, game, some, app); err != nil {
		t.Error(err)
	}
	if again := output(t, "/usr/sbin/ufw", "show", "added"); again != added || len(different(before, etc(t))) > 0 {
		t.Errorf("applying again changed %v:\n%s", different(before, etc(t)), again)
	}
	for _, port := range []string{"22", "80", "443"} {
		if err := applyFirewall(t, app, some, game, firewallRule(t, port, "tcp", "", "")); err == nil || !strings.Contains(err.Error(), "conflict: Port "+port+"/tcp is used by this server itself") {
			t.Errorf("port %s: %v", port, err)
		}
	}

	state := firewallState(t)
	if !state.Active || state.Incoming != "deny" || len(state.Fixed) != 4 || len(state.Rules) != 4 {
		t.Errorf("state %+v", state)
	}
	for _, f := range state.Fixed {
		if !f.Open {
			t.Errorf("%+v is not open", f)
		}
	}
	checkHalvesOfRules(t, app, some, game)
	checkLimitOfRule(t, app, some, game)
	if left := output(t, "/usr/sbin/ufw", "show", "added"); sorted(left) != sorted(added) {
		t.Errorf("after the halves:\n%s", left)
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
	if err := applyFirewall(t, app, firewallRule(t, "9100", "udp", "", ""), firewallRule(t, "9100", "tcp", clientIP(3), "")); err == nil {
		t.Error("another rule for the port of SSH was accepted")
	}
	if err := applyFirewall(t); err != nil {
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
	if left := output(t, "/usr/sbin/ufw", "show", "added"); strings.Contains(left, "9100/udp") || !strings.Contains(left, "ufw allow 9100/tcp comment 'simple-panel: SSH'\n") {
		t.Errorf("rules for the port of SSH:\n%s", left)
	}
	// It moves away again, and the setup closes the port. The same for some addresses.
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/sbin/ufw", "delete", "allow", "9100/tcp", "comment", "simple-panel: SSH")
	if err := applyFirewall(t, firewallRule(t, "9100", "tcp", clientIP(3), "")); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(conf, []byte("Port 22\nPort 9100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	check("SSH for some", map[string]bool{clientIP(2) + " 9100": false, clientIP(3) + " 9100": true})
	output(t, "/usr/bin/simple-panel", "setup", "--non-interactive")
	check("SSH has moved away", map[string]bool{clientIP(3) + " 9100": false, clientIP(2) + " 22": true})
	if left := output(t, "/usr/sbin/ufw", "show", "added"); sorted(left) != sorted(setup) { // halves that come back are last
		t.Errorf("rules that are left:\n%s\nwant\n%s", left, setup)
	}

	checkOldSSHPort(t, app, check)
	if left := output(t, "/usr/sbin/ufw", "show", "added"); sorted(left) != sorted(setup) {
		t.Errorf("rules after the old port of SSH:\n%s\nwant\n%s", left, setup)
	}
	checkKernelRules(t, app, check)

	checkOwnersRules(t, app, check)
	if left := output(t, "/usr/sbin/ufw", "show", "added"); sorted(left) != sorted(setup) { // halves that come back are last
		t.Errorf("rules after those of the owner:\n%s\nwant\n%s", left, setup)
	}

	// The firewall is turned off by hand. The panel says so and does not turn it on.
	output(t, "/usr/sbin/ufw", "disable")
	if err := applyFirewall(t, app); err != nil {
		t.Error(err)
	}
	if state := firewallState(t); state.Active || len(state.Rules) != 2 {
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
			call[struct{}](t, api.OpFirewallApply, api.FirewallApply{Rules: []api.FirewallRule{app, some, game}, Remove: []api.FirewallRule{}})
		}()
		time.Sleep(delay)
		output(t, "/usr/bin/systemctl", "kill", "--kill-whom=all", "--signal=KILL", agentUnit)
		<-done
		waitActive(t, agentUnit)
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
