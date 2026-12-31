//go:build vm

package vm

import (
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const hsts = "strict-transport-security: max-age=2592000"

// sameHeaders reports whether two lists have the same lines, each as often.
func sameHeaders(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// Browsers are told once and only over https, whatever answers, and no other header is lost by it.
func TestSiteOnlyOverHTTPS(t *testing.T) {
	needWebBase(t)
	accessNetwork(t)
	ca := newIssuer(t)
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	spec.TLS = api.TLSSpec{Mode: api.TLSCustom, HSTS: true}
	mustApply(t, spec)
	put(t, spec, "public/index.php", "<?php if (isset($_GET['own'])) { header('Strict-Transport-Security: max-age=5'); } echo 'a page';")
	put(t, spec, "public/page.html", "a file")

	// what is sent for a URL, without the lines that nobody asks about here.
	sent := func(target string, args ...string) (status int, headers []string) {
		t.Helper()
		status, header, _ := curl(t, strangerIP, target, args...)
		for line := range strings.Lines(header) {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "strict-") || strings.HasPrefix(line, "x-") && !strings.HasPrefix(line, "x-powered-by") || strings.HasPrefix(line, "alt-svc") {
				headers = append(headers, line)
			}
		}
		return status, headers
	}
	wants := func(when, target string, status int, headers ...string) {
		t.Helper()
		got, has := sent(target)
		if got != status || !sameHeaders(has, headers) {
			t.Errorf("%s, %s: %d %q, want %d %q", when, target, got, has, status, headers)
		}
	}
	wants("self-signed", "https://a.test/", 200)
	cert, key := ca.issue(t, "a.test")
	if res, err := call[api.TLSUploaded](t, api.OpTLSUpload, api.TLSUpload{Domain: spec.Domain, Certificate: cert, Key: key}); err != nil || res.Refusal != "" {
		t.Fatalf("upload: %+v, %v", res, err)
	}
	settled(t)
	wants("trusted", "https://a.test/", 200, hsts)
	wants("trusted", "https://a.test/page.html", 200, hsts)
	wants("trusted", "https://a.test/.env", 404, hsts)
	wants("trusted", "http://a.test/", 301)
	wants("the application has its own", "https://a.test/?own", 200, "strict-transport-security: max-age=5")

	// What the owner sends: at every site, at this one, and in a place of it.
	for path, content := range map[string]string{
		"/etc/nginx/simple-panel.d/all/own.conf":    "add_header X-Everywhere yes always;\n",
		"/etc/nginx/simple-panel.d/a.test/own.conf": "add_header X-Here yes always;\nlocation = /own {\n    add_header X-There yes always;\n    return 200 own;\n}\n",
	} {
		if err := os.MkdirAll(path[:strings.LastIndex(path, "/")], 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, path, content)
	}
	output(t, "/usr/bin/simple-panel", "nginx", "reload")
	settled(t)
	const alt, everywhere, here, there = `alt-svc: h3=":443"; ma=86400`, "x-everywhere: yes", "x-here: yes", "x-there: yes"
	wants("with headers of the owner", "https://a.test/", 200, hsts, everywhere, here)
	wants("with headers of the owner", "https://a.test/own", 200, hsts, everywhere, here, there)
	spec.Access.HTTP3 = true
	apply(t, spec)
	wants("with HTTP/3", "https://a.test/page.html", 200, hsts, alt, everywhere, here)
	if status, headers := sent("https://a.test/", "--http3-only"); status != 200 || !sameHeaders(headers, []string{hsts, alt, everywhere, here}) {
		t.Errorf("over HTTP/3: %d %q", status, headers)
	}
	spec.TLS.HSTS = false
	apply(t, spec)
	wants("off, with HTTP/3, as in 0.8.0", "https://a.test/", 200, alt, here)
	spec.Access.HTTP3 = false
	apply(t, spec)
	wants("off, as nginx does it", "https://a.test/", 200, here)
	if err := os.RemoveAll("/etc/nginx/simple-panel.d/a.test"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove("/etc/nginx/simple-panel.d/all/own.conf"); err != nil {
		t.Fatal(err)
	}

	spec.TLS.HSTS = true
	hash, err := call[api.SitePasswordHash](t, api.OpSiteHashPassword, api.SitePassword{Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: hash.Hash}
	apply(t, spec)
	wants("before the password", "https://a.test/", 401, hsts)
	spec.Access.BasicAuth = nil
	spec.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.a.test")}
	apply(t, spec)
	wants("another name is not in the certificate", "https://a.test/", 200, hsts)
	wants("another name is not in the certificate", "http://a.test/", 302)
	wants("a name that is not in the certificate", "http://www.a.test/", 200)
	spec.Aliases, spec.Enabled = nil, false
	apply(t, spec)
	wants("disabled", "https://a.test/", 503)

	// The same in front of an application of its own.
	listener, err := net.Listen("tcp", "127.0.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	app := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/own" {
			w.Header().Set("Strict-Transport-Security", "max-age=7")
		}
	})}
	go app.Serve(listener)
	defer app.Close()
	target := parse(t, ident.ParseProxyTarget, "http://127.0.0.1:3000")
	spec.Enabled, spec.Kind, spec.PHP, spec.PublicDir, spec.Proxy = true, api.KindProxy, nil, ident.PublicDir{}, &target
	apply(t, spec)
	wants("a proxy", "https://a.test/", 200, hsts)
	wants("a proxy whose application has its own", "https://a.test/own", 200, "strict-transport-security: max-age=7")
	app.Close()
	wants("a proxy without its application", "https://a.test/", 502, hsts)
	mustDelete(t, spec)
}
