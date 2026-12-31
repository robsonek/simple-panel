package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/cloudflare"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const someHash = "$6$abcdefgh$UkqJkAEhbiN4qKYtSM5e7rmLsIuiXrgpBrVsYb0bB1mDwCUuTqIYCMcQ91UiLTpPzXwqYV.mIN/BDIUo9oD3d1"

func prefixes(list ...string) []netip.Prefix {
	var all []netip.Prefix
	for _, s := range list {
		all = append(all, netip.MustParsePrefix(s))
	}
	return all
}

// everyAccess has all settings of AccessSpec.
func everyAccess() api.AccessSpec {
	return api.AccessSpec{
		Redirects: []api.Redirect{
			{From: "/old", To: "/new", Code: 301}, {From: "/shop", To: "https://shop.example.com/?from=a#top", Code: 302},
		},
		MainDomainOnly: true, HTTP3: true, CloudflareOnly: true,
		BasicAuth:  &api.BasicAuth{User: "bob", Hash: someHash},
		BlockedIPs: prefixes("192.0.2.7/32", "2001:db8::/32"),
	}
}

func TestVhostWithAccessGolden(t *testing.T) {
	php := phpSite(t, "php.test")
	php.Aliases = []ident.Domain{domain(t, "www.php.test")}
	static, disabled, plain := staticSite(t, "static.test"), staticSite(t, "disabled.test"), staticSite(t, "plain.test")
	plain.Aliases = []ident.Domain{domain(t, "www.plain.test")}
	static.Aliases = []ident.Domain{domain(t, "www.static.test")}
	disabled.Enabled = false
	for name, spec := range map[string]api.SiteSpec{
		"access-php": php, "access-static": static, "access-disabled": disabled, "access-plain": plain,
		"access-proxy": proxySite(t, "proxy.test", "http://127.0.0.1:3000"),
	} {
		spec.Access, spec.TLS.HSTS = everyAccess(), true
		use := certificateUse{path: letsencryptPath(spec.Domain), trusted: true}
		switch name {
		case "access-php": // whose certificate is not for its alias
			use.plain = []string{"www.php.test"}
		case "access-plain": // whose certificate is only for its alias
			use.plain = []string{"plain.test"}
		}
		golden(t, "vhost-"+name+".conf", vhostFile(spec, use).data)
	}
}

// leadsTo does what nginx does with a request before it chooses a location, for the few directives that a virtual host has there. It
// returns the status and where that leads, or 200 if the site answers.
func leadsTo(t *testing.T, conf, scheme, host string) (status int, location string) {
	t.Helper()
	port := map[string]string{"http": "listen 80;", "https": "listen 443 ssl;"}[scheme]
	for _, server := range strings.Split(conf, "\nserver {")[1:] {
		_, names, _ := strings.Cut(server, "server_name ")
		names, _, _ = strings.Cut(names, ";")
		if !strings.Contains(server, port) || !slices.Contains(strings.Fields(names), host) {
			continue
		}
		values := map[string]string{"$scheme": scheme, "$host": host, "$is_challenge": "0", "$request_uri": "/x", "$asked_uri": "/x"}
		put := strings.NewReplacer("$request_uri", "/x", "$scheme", scheme, "$host", host, "$is_challenge", "0")
		holds := true
		for line := range strings.Lines(server) {
			line = strings.TrimSpace(line)
			words := strings.Fields(strings.TrimSuffix(line, ";"))
			switch {
			case strings.HasPrefix(line, "if ($past_cloudflare)"), strings.HasPrefix(line, "if ($refused_"), strings.HasPrefix(line, "if ($is_challenge)"):
				holds = false
			case strings.HasPrefix(line, "if ("):
				is := values[strings.TrimPrefix(words[1], "(")] == strings.TrimSuffix(words[3], ")")
				holds = is == (words[2] == "=")
			case strings.HasPrefix(line, "location / {"), line == "}":
				holds = true
			case strings.HasPrefix(line, "location "): // for other paths
				holds = false
			case holds && strings.HasPrefix(line, "set "):
				values[words[1]] = put.Replace(words[2])
			case holds && strings.HasPrefix(line, "rewrite "): // to a location that only has this
				_, there, _ := strings.Cut(server, "location = "+words[2]+" {")
				if !strings.Contains(there[:strings.Index(there, "}")], "expires 1h;") {
					t.Errorf("browsers keep this for good, and the site can get another name:\n%s", there)
				}
				_, there, _ = strings.Cut(there, "return ")
				words = strings.Fields(there[:strings.Index(there, ";")])
				status, _ := strconv.Atoi(words[0])
				return status, put.Replace(words[1])
			case holds && strings.HasPrefix(line, "return "):
				status, _ := strconv.Atoi(words[1])
				return status, put.Replace(words[2])
			}
		}
		return 200, ""
	}
	t.Fatalf("nobody answers for %s://%s:\n%s", scheme, host, conf)
	return 0, ""
}

// Wherever a visitor of this server comes from, it never sends him to https at a name that the certificate is not for, and browsers
// forget what can change with the next certificate.
func TestWhereEachNameEnds(t *testing.T) {
	const a, www, was = "a.test", "www.a.test", "was.test"
	for _, tt := range []struct {
		covered  []string // nil for a certificate that browsers do not trust
		mainOnly bool
		ends     [4]string // of http://a.test, http://www.a.test, https://a.test and https://www.a.test
	}{
		{[]string{a, www}, false, [4]string{"https://" + a, "https://" + www, "https://" + a, "https://" + www}},
		{[]string{a, www}, true, [4]string{"https://" + a, "https://" + a, "https://" + a, "https://" + a}},
		{[]string{a}, false, [4]string{"https://" + a, "http://" + www, "https://" + a, "https://" + www}},
		{[]string{a}, true, [4]string{"https://" + a, "https://" + a, "https://" + a, "https://" + a}},
		{[]string{www}, false, [4]string{"http://" + a, "https://" + www, "https://" + a, "https://" + www}},
		{[]string{www}, true, [4]string{"http://" + a, "http://" + a, "https://" + a, "http://" + a}},
		{nil, false, [4]string{"http://" + a, "http://" + www, "https://" + a, "https://" + www}},
		{nil, true, [4]string{"http://" + a, "http://" + a, "https://" + a, "https://" + a}}, // as they came
	} {
		for _, http3 := range []bool{false, true} {
			spec := staticSite(t, a)
			spec.Aliases, spec.Access.MainDomainOnly, spec.Access.HTTP3 = []ident.Domain{domain(t, www)}, tt.mainOnly, http3
			use := certificateUse{path: letsencryptPath(spec.Domain), trusted: tt.covered != nil}
			for _, name := range siteNames(spec) {
				if use.trusted && !slices.Contains(tt.covered, name) {
					use.plain = append(use.plain, name)
				}
			}
			// An earlier name leads to the present one, wherever that ends.
			spec.Former = []ident.Domain{domain(t, was)}
			conf := string(vhostFile(spec, use).data)
			ends := append(slices.Clone(tt.ends[:]), tt.ends[0], tt.ends[2])
			if slices.Contains(use.plain, a) {
				ends[5] = tt.ends[0]
			}
			for i, from := range []string{"http://" + a, "http://" + www, "https://" + a, "https://" + www, "http://" + was, "https://" + was} {
				at := from
				for step := 0; ; step++ {
					scheme, host, _ := strings.Cut(at, "://")
					status, location := leadsTo(t, conf, scheme, host)
					if status == 200 {
						break
					}
					at = strings.TrimSuffix(location, "/x")
					scheme, host, _ = strings.Cut(at, "://")
					if use.trusted && scheme == "https" && !slices.Contains(tt.covered, host) {
						t.Errorf("%v, main only %v: %s leads to %s, which has no certificate", tt.covered, tt.mainOnly, from, at)
					}
					if len(use.plain) > 0 && status != 302 && status != 308 { // which ends by itself, see the template
						t.Errorf("%v, main only %v: browsers keep the way from %s to %s: %d", tt.covered, tt.mainOnly, from, at, status)
					}
					if step > 3 {
						t.Fatalf("%v, main only %v: %s goes round in a circle", tt.covered, tt.mainOnly, from)
					}
				}
				if at != ends[i] {
					t.Errorf("%v, main only %v, HTTP/3 %v: %s ends at %s, want %s", tt.covered, tt.mainOnly, http3, from, at, ends[i])
				}
			}
		}
	}
}

// The challenges of Let's Encrypt pass whatever else is set. What nginx makes of it
// is for the tests in a VM.
func TestChallengesAreExemptFromEverything(t *testing.T) {
	for _, kind := range []api.SiteSpec{phpSite(t, "a.test"), staticSite(t, "a.test"), proxySite(t, "a.test", "http://127.0.0.1:3000")} {
		for _, enabled := range []bool{true, false} {
			for _, use := range []certificateUse{{}, {trusted: true}, {trusted: true, plain: []string{"www.a.test"}}} {
				spec := kind
				spec.Enabled, spec.Access, spec.Former = enabled, everyAccess(), []ident.Domain{domain(t, "was.test")}
				conf := string(vhostFile(spec, use).data)
				for server := range strings.SplitSeq(conf, "\nserver {") {
					if !strings.Contains(server, "listen 80;") {
						continue
					}
					_, location, ok := strings.Cut(server, "location ^~ /.well-known/acme-challenge/ {")
					location, _, _ = strings.Cut(location, "}")
					if !ok || strings.Contains(server, "auth_basic_user_file") && !strings.Contains(location, "auth_basic off;") || strings.Contains(location, "return") {
						t.Errorf("%s, enabled %v, %+v:\n%s", spec.Kind, enabled, use, server)
					}
					// Everything before the choice of a location goes by variables that
					// know the path.
					for line := range strings.Lines(server) {
						line = strings.TrimSpace(line)
						if strings.HasPrefix(line, "if (") && !slices.ContainsFunc([]string{"$past_cloudflare)", "$refused_", "$is_challenge)", "$host ", "$to_https ", "$asked_name ", "$asked_uri "},
							func(known string) bool { return strings.HasPrefix(line, "if ("+known) }) {
							t.Errorf("unexpected %s", line)
						}
					}
				}
			}
		}
	}
}

func TestInvalidAccessIsRefused(t *testing.T) {
	s := newServer(t)
	for name, change := range map[string]func(*api.SiteSpec){
		"redirect":          func(s *api.SiteSpec) { s.Access.Redirects[1].To = "/x$host" },
		"to itself":         func(s *api.SiteSpec) { s.Access.Redirects[0].To = "https://www.a.test/old" },
		"challenges":        func(s *api.SiteSpec) { s.Access.Redirects[0].From = "/.well-known/acme-challenge/x" },
		"everybody blocked": func(s *api.SiteSpec) { s.Access.BlockedIPs[0] = netip.MustParsePrefix("0.0.0.0/0") },
		"password":          func(s *api.SiteSpec) { s.Access.BasicAuth.Hash = "secret" },
		"user":              func(s *api.SiteSpec) { s.Access.BasicAuth.User = "a:b" },
	} {
		spec := staticSite(t, "a.test")
		spec.Aliases, spec.Access = []ident.Domain{domain(t, "www.a.test")}, everyAccess()
		change(&spec)
		_, err := s.applySite(t.Context(), spec, func(string) {})
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(s.lines()) > 0 {
		t.Errorf("ran %q", s.lines())
	}
}

// A server that was set up before there were passwords has no directory for them.
func TestPasswordsAfterAnUpgrade(t *testing.T) {
	upgraded := func() *server {
		s := newServer(t)
		s.running[nginxService] = true
		s.write(SetupPath, `{"Finished": true}`)
		if err := os.Remove(s.at(passwordDir)); err != nil {
			t.Fatal(err)
		}
		return s
	}
	hasDir := func(s *server) {
		t.Helper()
		if wrong, err := s.checkOwner(passwordDir, fs.ModeDir|0o711, 0, 0); wrong != "" || err != nil {
			t.Errorf("%s %v", wrong, err)
		}
	}
	s := upgraded()
	if _, err := s.renewNginx(t.Context()); err != nil {
		t.Error(err)
	}
	hasDir(s)

	// The update at the start of the agent has not worked, or not yet.
	s = upgraded()
	spec := staticSite(t, "a.test")
	spec.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: someHash}
	s.apply(spec)
	hasDir(s)
	if got := s.read(passwordPath(spec.Domain)); got != "bob:"+someHash+"\n" {
		t.Errorf("file %q", got)
	}
}

// The workers with the previous configuration ask for the password until they end, and
// would refuse everybody without the file.
func TestThePasswordFileStaysUntilTheOldWorkersHaveEnded(t *testing.T) {
	oldDelay, oldGrace := workerDelay, workerGrace
	t.Cleanup(func() { workerDelay, workerGrace = oldDelay, oldGrace })
	workerDelay, workerGrace = time.Millisecond, time.Minute
	s := newServer(t)
	spec := staticSite(t, "a.test")
	path := passwordPath(spec.Domain)
	spec.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: someHash}
	s.apply(spec)
	s.workers("101")
	reloads := 0
	s.before = func(line string) {
		if !strings.Contains(line, "reload-or-restart nginx") {
			return
		}
		reloads++
		s.workers("101", "102")
		time.AfterFunc(20*time.Millisecond, func() {
			if ok, _ := s.exists(path); !ok {
				t.Error("the file is gone while an old worker runs")
			}
			os.RemoveAll(s.at("/proc/101"))
		})
	}
	spec.Access.BasicAuth = nil
	s.apply(spec)
	if ok, _ := s.exists(path); ok || reloads != 1 {
		t.Errorf("the file stays: %v, %d reloads", ok, reloads)
	}
}

func TestPasswordFileFollowsTheSettings(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	path := passwordPath(spec.Domain)
	s.apply(spec)
	if ok, _ := s.exists(path); ok {
		t.Error("a site without a password has a file")
	}

	spec.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: someHash}
	s.apply(spec)
	if got := s.read(path); got != "bob:"+someHash+"\n" {
		t.Errorf("file %q", got)
	}
	if info, err := os.Stat(s.at(path)); err != nil || info.Mode() != 0o640 {
		t.Errorf("%v %v", info, err)
	}
	if drift := s.status(spec).Drift; len(drift) > 0 {
		t.Errorf("drift %q", drift)
	}
	s.write(path, "eve:"+someHash+"\n")
	if drift := s.status(spec).Drift; len(drift) != 2 && len(drift) != 1 || !strings.Contains(drift[0], path) || strings.Contains(drift[0], "$6$") {
		t.Errorf("drift %q", drift)
	}
	s.apply(spec)

	// nginx refuses the new configuration: the site keeps its password.
	open := spec
	open.Access.BasicAuth = nil
	s.fail["nginx -t"] = "no"
	if _, err := s.applySite(t.Context(), open, func(string) {}); err == nil {
		t.Error("no error")
	}
	if ok, _ := s.exists(path); !ok || !strings.Contains(s.read(vhostPath(spec.Domain)), "auth_basic_user_file "+path) {
		t.Error("the password was removed although nothing changed")
	}
	clear(s.fail)
	s.apply(open)
	if ok, _ := s.exists(path); ok {
		t.Error("the file is left")
	}

	s.apply(spec)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.exists(path); ok {
		t.Error("the file is left after the deletion")
	}
}

func TestHashPassword(t *testing.T) {
	s := newServer(t)
	hash := func(password string) (api.SitePasswordHash, error) {
		return s.hashPassword(t.Context(), api.SitePassword{Password: password}, nil)
	}
	got, err := hash("correct horse")
	if err != nil || got.Hash != someHash {
		t.Fatalf("%v, %v", got, err)
	}
	calls := s.Calls()
	if len(calls) != 1 || !slices.Equal(calls[0].Args, []string{"passwd", "-6", "-stdin"}) || calls[0].Stdin != "correct horse\n" {
		t.Errorf("ran %+v", calls)
	}
	for _, password := range []string{"short", "two\nlines of it", ""} {
		_, err := hash(password)
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeInvalid || password != "" && strings.Contains(err.Error(), password) {
			t.Errorf("%q: %v", password, err)
		}
	}
	// openssl may repeat its input when it fails.
	s.fail["openssl"] = "cannot hash correct horse"
	_, err = hash("correct horse")
	for ; err != nil; err = errors.Unwrap(err) {
		if strings.Contains(err.Error(), "correct horse") {
			t.Errorf("the error tells the password: %v", err)
		}
	}
}

// HTTP/3 and the redirect to https end together with the certificate.
func TestHTTP3NeedsATrustedCertificate(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = "203.0.113.5"
	spec := leSite(t, "a.test")
	spec.Access.HTTP3 = true
	offered := func() bool {
		conf := s.read(vhostPath(spec.Domain))
		quic, header := strings.Contains(conf, "listen 443 quic;") && strings.Contains(conf, "http3 on;"), strings.Contains(conf, "Alt-Svc")
		if quic != header {
			t.Errorf("half of it:\n%s", conf)
		}
		return quic
	}
	s.apply(spec)
	if offered() {
		t.Error("offered with a self-signed certificate")
	}
	s.records["a.test"] = ownAddress
	s.tendCertificates(t.Context())
	if !offered() {
		t.Error("not offered with a trusted one")
	}
	// It is trusted for the domain, although an alias is still missing.
	spec.Aliases, s.records["b.test"] = []ident.Domain{domain(t, "b.test")}, "203.0.113.5"
	s.apply(spec)
	s.uses("an alias is missing", spec, api.TLSLetsEncrypt, true, "a.test")
	if !offered() {
		t.Error("not offered while an alias is missing")
	}
	spec.Aliases = nil
	s.apply(spec)

	s.time = s.time.Add(91 * 24 * 3600e9)
	s.records["a.test"] = "203.0.113.5"
	s.tendCertificates(t.Context())
	s.uses("expired", spec, api.TLSLetsEncrypt, false)
	if offered() {
		t.Error("offered with an expired certificate")
	}

	// Without HTTP/3 the files are the same for both, which must not look like
	// something to do.
	s.time = s.time.Add(-91 * 24 * 3600e9)
	s.records["a.test"] = ownAddress
	spec.Access.HTTP3 = false
	s.apply(spec)
	for _, enabled := range []bool{true, false} {
		spec.Enabled = enabled
		s.apply(spec)
		if s.usesAnother(spec) {
			t.Errorf("enabled %v: there seems to be something to do", enabled)
		}
	}
}

// The header is there exactly as long as http leads to https, and never where a request can come over http.
func TestHSTSEndsWithTheRedirect(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, "203.0.113.5"
	spec := leSite(t, "a.test")
	wants := func(when string, want bool) {
		t.Helper()
		conf := s.read(vhostPath(spec.Domain))
		got := strings.Contains(conf, "add_header Strict-Transport-Security $hsts_"+spec.User.String()+" always;")
		if got != want {
			t.Errorf("%s: sent %v, want %v", when, got, want)
		}
		// One server can have http as well. There $https is empty, and nginx sends no header without a value.
		onlyHTTPS := `map "$https$upstream_http_strict_transport_security" $hsts_` + spec.User.String() + " {\n    default \"\";\n    on      \"max-age=2592000\";\n}\n"
		if got && !strings.Contains(conf, onlyHTTPS) {
			t.Errorf("%s: also over http:\n%s", when, conf)
		}
	}
	s.apply(spec)
	wants("off", false)
	spec.TLS.HSTS = true
	s.apply(spec)
	wants("on", true)
	spec.Aliases = []ident.Domain{domain(t, "b.test")}
	s.apply(spec)
	wants("an alias is not in the certificate", true)
	s.records["b.test"] = ownAddress
	s.tendCertificates(t.Context())
	wants("it is", true)
	spec.Enabled = false
	s.apply(spec)
	wants("disabled", false)
	spec.Enabled = true
	s.apply(spec)
	wants("enabled", true)
	s.records["a.test"], s.records["b.test"] = "203.0.113.5", "203.0.113.5"
	s.time = s.time.Add(91 * 24 * time.Hour)
	s.tendCertificates(t.Context())
	wants("expired", false)
	spec.TLS.Mode = api.TLSSelfSigned
	s.apply(spec)
	wants("self-signed", false)
}

func TestCloudflareNames(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "a.test", "b.test", "c.test", "d.test", "e.test")
	spec.TLS.Mode = ""
	s.apply(spec)
	s.records["a.test"], s.records["b.test"], s.records["c.test"], s.records["d.test"] = "104.16.0.1 2606:4700::1", "104.16.0.1 203.0.113.5", "error", ""
	s.records["e.test"] = "198.51.100.200"
	ask := func() api.CloudflareNames {
		t.Helper()
		got, err := s.cloudflareNames(t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := ask()
	if len(got.Elsewhere) != 3 || got.Elsewhere[0].Name != "b.test" || got.Elsewhere[0].Addresses[0].String() != "203.0.113.5" || len(got.Elsewhere[0].Addresses) != 1 ||
		got.Elsewhere[1].Name != "d.test" || len(got.Elsewhere[1].Addresses) != 0 || got.Elsewhere[2].Name != "e.test" || !slices.Equal(got.Unknown, []string{"c.test"}) {
		t.Errorf("%+v", got)
	}
	// The list that was fetched last counts.
	if err := s.writeJSON(cloudflareList, testRanges("198.51.100.0/24")); err != nil {
		t.Fatal(err)
	}
	if got = ask(); len(got.Elsewhere) != 2 || got.Elsewhere[1].Name != "d.test" && got.Elsewhere[1].Name != "b.test" {
		t.Errorf("with another list: %+v", got)
	}
	if _, err := s.cloudflareNames(t.Context(), api.SiteRef{Domain: domain(t, "none.test")}, nil); err == nil {
		t.Error("a site that does not exist has names")
	}
}

// testRanges returns enough ranges for a list, these among them.
func testRanges(more ...string) cloudflare.Ranges {
	ranges := cloudflare.BuiltIn()
	ranges = append(ranges, prefixes(more...)...)
	slices.SortFunc(ranges, netip.Prefix.Compare)
	return ranges
}

func TestRefreshCloudflare(t *testing.T) {
	s := newServer(t)
	s.running[nginxService] = true
	v4, v6 := "", ""
	for _, r := range cloudflare.BuiltIn() {
		if r.Addr().Is4() {
			v4 += r.String() + "\n"
		} else {
			v6 += r.String() + "\n"
		}
	}
	var failure error
	var asked []string
	s.download = func(_ context.Context, url string) (string, error) {
		asked = append(asked, url)
		if strings.HasSuffix(url, "/ips-v4/") {
			return v4, failure
		}
		return v6, failure
	}
	refresh := func() (added, removed []netip.Prefix) {
		t.Helper()
		s.reset()
		added, removed, err := s.refreshCloudflare(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return added, removed
	}
	if added, removed := refresh(); added != nil || removed != nil {
		t.Errorf("the built-in list again: %v %v", added, removed)
	}
	if !slices.Equal(asked, []string{"https://www.cloudflare.com/ips-v4/", "https://www.cloudflare.com/ips-v6/"}) {
		t.Errorf("asked %q", asked)
	}

	v4 = strings.Replace(v4, "131.0.72.0/22", "198.51.100.0/24", 1)
	test, reload := nginxProgram+" -t -q -c "+nginxConf, systemctl+" reload-or-restart nginx.service"
	if added, removed := refresh(); !slices.Equal(added, prefixes("198.51.100.0/24")) || !slices.Equal(removed, prefixes("131.0.72.0/22")) || !slices.Equal(s.lines(), []string{test, reload}) {
		t.Errorf("%v %v, ran %q", added, removed, s.lines())
	}
	for _, path := range []string{cloudflareRanges, cloudflareTrust} {
		if conf := s.read(path); !strings.Contains(conf, "198.51.100.0/24") || strings.Contains(conf, "131.0.72.0/22") {
			t.Errorf("%s:\n%s", path, conf)
		}
	}
	if added, removed := refresh(); added != nil || removed != nil || len(s.lines()) > 0 {
		t.Errorf("no news: %v %v, ran %q", added, removed, s.lines())
	}
	// Neither the setup nor a new version of the agent brings the old list back.
	s.write(SetupPath, `{"Finished": true}`)
	s.write(PanelVhost, string(PanelVhostConf(PanelHost{})))
	if changed, err := s.renewNginx(t.Context()); changed || err != nil {
		t.Errorf("update: %v %v", changed, err)
	}
	if err := s.ensureNginxBase(t.Context(), nil); err != nil || !strings.Contains(s.read(cloudflareRanges), "198.51.100.0/24") {
		t.Errorf("setup: %v\n%s", err, s.read(cloudflareRanges))
	}

	before := s.snapshot()
	unchanged := func(what string) {
		t.Helper()
		s.reset()
		if _, _, err := s.refreshCloudflare(t.Context()); err == nil {
			t.Errorf("%s: no error", what)
		}
		if after := s.snapshot(); after[cloudflareRanges] != before[cloudflareRanges] || after[cloudflareTrust] != before[cloudflareTrust] {
			t.Errorf("%s: the list has changed", what)
		}
		// After a refusal nginx reads the present files, in case that it has the others.
		ran := s.lines()
		if len(ran) > 0 && ran[0] != test || len(ran) > 1 && !strings.HasSuffix(ran[1], " reload-or-restart nginx.service") || len(ran) > 2 {
			t.Errorf("%s: ran %q", what, s.lines())
		}
	}
	good := v4
	failure = errors.New("no route to host")
	unchanged("offline")
	failure, v4 = nil, "<html>"
	unchanged("an error page")
	v4 = good + "0.0.0.0/1\n"
	unchanged("half of the internet")
	lines := strings.SplitAfter(good, "\n")
	v4 = strings.Join(lines[:len(lines)-1-12], "")
	for i := range 12 {
		v4 += fmt.Sprintf("198.51.%d.0/24\n", 101+i)
	}
	unchanged("more than half of the ranges are gone")
	v4 = good + "203.0.113.0/24\n"
	s.fail["nginx -t"] = "no"
	unchanged("nginx refuses it")
	clear(s.fail)

	// The setup replaces a list that somebody has damaged by the one that was fetched last, or by
	// the built-in one if nobody knows that any more.
	for _, want := range []string{"198.51.100.0/24 1;", "131.0.72.0/22 1;"} {
		s.write(cloudflareRanges, "10.0.0.0/8 1;\n")
		if err := s.ensureNginxBase(t.Context(), nil); err != nil || strings.Contains(s.read(cloudflareRanges), "10.0.0.0/8") || !strings.Contains(s.read(cloudflareRanges), want) {
			t.Errorf("%v\n%s", err, s.read(cloudflareRanges))
		}
		s.write(cloudflareList, "{")
	}
}

// A list that came with an earlier version makes room for that of this one.
func TestBuiltInRangesFollowTheProgram(t *testing.T) {
	s := newServer(t)
	for _, f := range cloudflareFiles(testRanges("198.51.100.0/24")) {
		s.write(f.path, strings.Replace(string(f.data), fetchedNote, "# As of the version of simple-panel.", 1))
	}
	if err := s.ensureNginxBase(t.Context(), nil); err != nil || strings.Contains(s.read(cloudflareRanges), "198.51.100.0/24") {
		t.Errorf("%v\n%s", err, s.read(cloudflareRanges))
	}
}

func TestRefreshBeforeTheSetup(t *testing.T) {
	s := &server{t: t}
	s.Agent = New(sysrun.Exec{})
	s.root = t.TempDir()
	s.download = func(context.Context, string) (string, error) { t.Error("asked"); return "", nil }
	if _, _, err := s.refreshCloudflare(t.Context()); err != errNotSetUp {
		t.Error(err)
	}
}
