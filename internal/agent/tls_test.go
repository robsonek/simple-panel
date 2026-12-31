package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const ownAddress = "198.51.100.7"

// tlsServer is a server with certbot, an authority, and the DNS of the internet.
type tlsServer struct {
	*server
	ca      *authority
	time    time.Time
	records map[string]string // addresses by name; "error" if the DNS does not answer
	own     []string          // addresses of this server
	// answers is what a request for the challenge file gets through an address:
	// "file" for the file, "none" for no connection, or something else. By default
	// only this server has the file, and nobody else answers.
	answers map[string]string
	refuse  string                // what certbot complains about
	edge    map[string]edgeAnswer // of Cloudflare, which has a certificate for every other name
	life    time.Duration         // of new certificates
	lookups int
	fetched []string
	mu      sync.Mutex
	during  func() // is called while certbot runs
}

func newTLS(t *testing.T) *tlsServer {
	t.Helper()
	s := &tlsServer{server: newServer(t), ca: newAuthority(t), time: time.Now(), records: map[string]string{}, answers: map[string]string{}, edge: map[string]edgeAnswer{}, own: []string{ownAddress}, life: 90 * 24 * time.Hour}
	oldPoll, oldTest, oldEnd := lockPoll, selfTestLimit, workersEnd
	lockPoll, selfTestLimit, workersEnd = time.Millisecond, 40*time.Millisecond, time.Millisecond
	t.Cleanup(func() { lockPoll, selfTestLimit, workersEnd = oldPoll, oldTest, oldEnd })
	s.write(SetupPath, `{}`)
	s.write(certbot, "")
	s.now = func() time.Time { return s.time }
	s.certbot = s.runCertbot
	s.addresses = func() ([]netip.Addr, error) {
		var list []netip.Addr
		for _, a := range s.own {
			list = append(list, netip.MustParseAddr(a))
		}
		return list, nil
	}
	s.lookup = func(_ context.Context, name string) ([]netip.Addr, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.lookups++
		if s.records[name] == "error" {
			return nil, errors.New("no answer")
		}
		var list []netip.Addr
		for _, a := range strings.Fields(s.records[name]) {
			list = append(list, netip.MustParseAddr(a))
		}
		return list, nil
	}
	s.askEdge = func(_ context.Context, at []netip.Addr, name string) edgeAnswer {
		for _, address := range at {
			if !s.cloudflare().Contains(address) {
				t.Errorf("%s was tried at %s, which is not Cloudflare", name, address)
			}
		}
		if answer, ok := s.edge[name]; ok {
			return answer
		}
		return edgeServes
	}
	s.fetch = func(ctx context.Context, to netip.Addr, name, path string) (int, string, error) {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.fetched = append(s.fetched, name+" at "+to.String())
		answer := s.answers[to.String()]
		if answer == "" {
			answer = map[bool]string{true: "file", false: "none"}[to.IsLoopback() || slices.Contains(s.own, to.String())]
		}
		switch answer {
		case "file":
			return 200, s.read(filepath.Join(acmeDir, path)), nil
		case "none":
			return 0, "", errors.New("connection refused")
		case "302":
			return 302, "", nil
		case "502":
			return 502, "", nil
		default:
			return 404, answer, nil
		}
	}
	return s
}

func argument(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 {
		return args[i+1]
	}
	return ""
}

// runCertbot does what certbot does to its files.
func (s *tlsServer) runCertbot(c sysruntest.Call) (sysrun.Result, error) {
	name := argument(c.Args, "--cert-name")
	if c.Args[0] == "delete" {
		for _, path := range []string{"/renewal/" + name + ".conf", "/live/" + name, "/archive/" + name} {
			if err := os.RemoveAll(s.at(letsencryptDir + path)); err != nil {
				s.t.Error(err)
			}
		}
		return sysrun.Result{}, nil
	}
	if s.during != nil {
		s.during()
	}
	if s.refuse != "" {
		const stderr = "Some challenges have failed."
		return sysrun.Result{Stdout: s.refuse, Stderr: stderr}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: stderr}
	}
	var names []string
	for i, arg := range c.Args {
		if arg == "-d" {
			names = append(names, c.Args[i+1])
		}
	}
	s.lineage(name, argument(c.Args, "--server"), names...)
	return sysrun.Result{}, nil
}

// lineage puts a new certificate where certbot keeps it.
func (s *tlsServer) lineage(name, server string, names ...string) {
	s.t.Helper()
	at := time.Until(s.time)
	chain, key := s.ca.issue(at-time.Hour, at+s.life, names...)
	s.write(letsencryptDir+"/live/"+name+"/fullchain.pem", chain)
	s.write(letsencryptDir+"/live/"+name+"/privkey.pem", key)
	s.write(letsencryptDir+"/archive/"+name+"/cert1.pem", "")
	s.write(letsencryptDir+"/renewal/"+name+".conf", "fullchain = /etc/letsencrypt/live/"+name+"/fullchain.pem\n[renewalparams]\nserver = "+server+"\nwebroot_path = "+acmeDir+",\n")
}

// leSite is a site with Let's Encrypt.
func leSite(t *testing.T, name string, aliases ...string) api.SiteSpec {
	spec := staticSite(t, name)
	spec.TLS.Mode = api.TLSLetsEncrypt
	for _, alias := range aliases {
		spec.Aliases = append(spec.Aliases, domain(t, alias))
	}
	return spec
}

// orders returns the names of each certificate that was ordered since the last
// reset.
func (s *tlsServer) orders() []string {
	var orders []string
	for _, c := range s.Calls() {
		if c.Path != certbot || c.Args[0] != "certonly" {
			continue
		}
		var names []string
		for i, arg := range c.Args {
			if arg == "-d" {
				names = append(names, c.Args[i+1])
			}
		}
		orders = append(orders, strings.Join(names, " "))
	}
	return orders
}

func (s *tlsServer) wantOrders(what string, want ...string) {
	s.t.Helper()
	if got := s.orders(); !slices.Equal(got, want) {
		s.t.Errorf("%s: ordered %q, want %q", what, got, want)
	}
}

// applied applies a site and returns the progress.
func (s *tlsServer) applied(spec api.SiteSpec) string {
	s.t.Helper()
	var log []string
	if _, err := s.applyCertified(s.t.Context(), spec, func(m string) { log = append(log, m) }); err != nil {
		s.t.Fatal(err)
	}
	return strings.Join(log, "\n")
}

func (s *tlsServer) issue(spec api.SiteSpec) (string, error) {
	var log []string
	_, err := s.issueTLS(s.t.Context(), api.SiteRef{Domain: spec.Domain}, func(m string) { log = append(log, m) })
	return strings.Join(log, "\n"), err
}

func (s *tlsServer) tls(spec api.SiteSpec) api.TLSState {
	s.t.Helper()
	state, err := s.tlsStatus(s.t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return state
}

// uses checks the certificate of a site and whether http leads to https for the names in it.
func (s *tlsServer) uses(what string, spec api.SiteSpec, source string, redirect bool, names ...string) {
	s.t.Helper()
	state := s.tls(spec)
	if state.Certificate == nil {
		s.t.Fatalf("%s: no certificate", what)
	}
	if state.Certificate.Source != source || state.Redirect != redirect || names != nil && !slices.Equal(state.Certificate.Names, names) {
		s.t.Errorf("%s: %+v, redirect %v, want %s for %v, redirect %v", what, *state.Certificate, state.Redirect, source, names, redirect)
	}
	file := map[string]string{api.TLSSelfSigned: "self-signed", api.TLSLetsEncrypt: "letsencrypt", api.TLSCustom: "custom"}[source]
	conf := s.read(vhostPath(spec.Domain))
	if !strings.Contains(conf, "ssl_certificate /etc/simple-panel/tls/"+spec.Domain.String()+"/"+file+".pem;") {
		s.t.Errorf("%s: nginx uses another certificate:\n%s", what, conf)
	}
	if (strings.Contains(conf, "return 301 https://$host$request_uri;") || strings.Contains(conf, "return 302 https://$host$request_uri;")) != redirect {
		s.t.Errorf("%s: redirect is not %v in nginx:\n%s", what, redirect, conf)
	}
	for _, name := range state.Names {
		if redirect && slices.Contains(servedNames(spec), name.Name) && strings.Contains(conf, "if ($host = "+name.Name+") {") == name.Covered {
			s.t.Errorf("%s: %s is in the certificate: %v, and nginx has it stay on http all the same, or not:\n%s", what, name.Name, name.Covered, conf)
		}
	}
	if drift := s.status(spec).Drift; len(drift) > 0 {
		s.t.Errorf("%s: drift %q", what, drift)
	}
}

func TestNewSiteGetsACertificate(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["www.a.test"] = ownAddress, ownAddress
	spec := leSite(t, "a.test", "www.a.test")
	log := s.applied(spec)
	s.wantOrders("apply", "a.test www.a.test")
	s.uses("after apply", spec, api.TLSLetsEncrypt, true, "a.test", "www.a.test")
	if !strings.Contains(log, "The certificate of Let's Encrypt covers a.test, www.a.test") {
		t.Errorf("progress:\n%s", log)
	}
	i := slices.IndexFunc(s.Calls(), func(c sysruntest.Call) bool { return c.Path == certbot })
	want := []string{
		"certonly", "--non-interactive", "--agree-tos", "--register-unsafely-without-email", "--webroot", "--webroot-path", "/var/lib/simple-panel/acme",
		"--cert-name", "sp-a.test", "--server", "https://acme-v02.api.letsencrypt.org/directory",
		"--keep-until-expiring", "--renew-with-new-domains", "--no-directory-hooks", "--key-type", "ecdsa", "--elliptic-curve", "secp384r1", "-d", "a.test", "-d", "www.a.test",
	}
	if got := s.Calls()[i]; !slices.Equal(got.Args, want) {
		t.Errorf("certbot %q", got.Args)
	}
	// certbot renews by itself and then calls this.
	if hook := s.read(renewalHook); !strings.HasPrefix(hook, "#!/bin/sh\n") || !strings.Contains(hook, "/usr/bin/simple-panel hook cert-renewed") {
		t.Errorf("hook:\n%s", hook)
	}
	if info, err := os.Stat(s.at(renewalHook)); err != nil || info.Mode() != 0o755 {
		t.Errorf("hook: %v %v", info, err)
	}
	if info, err := os.Stat(s.at(letsencryptPath(spec.Domain))); err != nil || info.Mode() != 0o600 {
		t.Errorf("certificate with key: %v %v", info, err)
	}

	// Nothing is left to do.
	s.reset()
	s.lookups = 0
	s.tendCertificates(t.Context())
	s.apply(spec)
	if lines := s.lines(); len(lines) != 1 || !strings.Contains(lines[0], "fsop") || s.lookups > 0 {
		t.Errorf("ran %q and looked up %d names", s.lines(), s.lookups)
	}
	// Without the certificate of the panel's own copy, the one of certbot is used.
	if err := os.Remove(s.at(letsencryptPath(spec.Domain))); err != nil {
		t.Fatal(err)
	}
	if drift := s.status(spec).Drift; len(drift) == 0 {
		t.Error("nobody notices that the certificate is missing")
	}
	s.tendCertificates(t.Context())
	s.wantOrders("with a certificate in certbot")
	s.uses("copied again", spec, api.TLSLetsEncrypt, true)
}

func TestWrongDNSIsNamedAndNothingOrdered(t *testing.T) {
	for name, tt := range map[string]struct {
		records, own string
		problem      string
		advice       string
	}{
		"another server":       {"203.0.113.5", ownAddress, "a.test points to 203.0.113.5, this server is 198.51.100.7", "A record"},
		"one of two":           {"198.51.100.7 203.0.113.5", ownAddress, "a.test points to 203.0.113.5, this server is 198.51.100.7", "A record"},
		"wrong AAAA":           {"198.51.100.7 2001:db8::5", ownAddress + " 2001:db8::1", "a.test points to 2001:db8::5, this server is 2001:db8::1", "AAAA record"},
		"AAAA, but only IPv4":  {"198.51.100.7 2001:db8::5", ownAddress, "a.test points to 2001:db8::5, this server is 198.51.100.7", "Delete the AAAA record"},
		"no record":            {"", ownAddress, "a.test has no DNS record", "198.51.100.7"},
		"DNS does not answer":  {"error", ownAddress, "a.test could not be looked up, because the DNS servers gave no answer", ""},
		"private address":      {"10.0.0.5", "", "a.test points to 10.0.0.5, which cannot be reached from the internet", "public address"},
		"floating address?":    {"203.0.113.9", ownAddress, "a.test points to 203.0.113.9, this server is 198.51.100.7", "A record"},
		"loopback address":     {"127.0.0.1", ownAddress, "a.test points to 127.0.0.1, this server is 198.51.100.7", "A record"},
		"NAT, somebody else":   {"203.0.113.9", "", "a.test points to 203.0.113.9, where another server answers", "public address"},
		"NAT for IPv4 only":    {"203.0.113.9", "2001:db8::1", "a.test points to 203.0.113.9, where another server answers", "public address"},
		"NAT with a bad proxy": {"203.0.113.9 10.0.0.1", "", "a.test points to 10.0.0.1, which cannot be reached from the internet", ""},
	} {
		s := newTLS(t)
		s.records["a.test"] = tt.records
		s.own = strings.Fields(tt.own)
		s.answers["203.0.113.9"] = "hello"
		spec := leSite(t, "a.test")
		log := s.applied(spec)
		s.wantOrders(name)
		s.uses(name, spec, api.TLSSelfSigned, false, "a.test")
		if !strings.Contains(log, "There is no certificate from Let's Encrypt yet") || !strings.Contains(log, tt.problem) || !strings.Contains(log, "by itself") {
			t.Errorf("%s: progress lacks %q:\n%s", name, tt.problem, log)
		}
		state := s.tls(spec)
		if len(state.Names) != 1 || state.Names[0].Problem != tt.problem || !strings.Contains(state.Names[0].Advice, tt.advice) || state.Names[0].Covered || !state.Checked.Equal(s.time) {
			t.Errorf("%s: state %+v", name, state)
		}
		_, err := s.issue(spec)
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.Contains(reported.Message, tt.problem) {
			t.Errorf("%s: order now: %v", name, err)
		}
		s.wantOrders(name)
		// Nobody can have the agent, which is root, look at the inside of the network.
		for _, fetched := range s.fetched {
			if strings.HasSuffix(fetched, " at 10.0.0.5") || strings.HasSuffix(fetched, " at 10.0.0.1") {
				t.Errorf("%s: asked for %s", name, fetched)
			}
		}
	}
}

// A provider can map an address to the server that the server does not know, and
// a proxy can pass requests on to it.
func TestNameThatReachesThisServerIsRight(t *testing.T) {
	for name, tt := range map[string]struct{ records, own string }{
		"floating address":          {"203.0.113.9", ownAddress},
		"own and floating address":  {ownAddress + " 203.0.113.9", ownAddress},
		"floating address, no IPv6": {"2001:db8::9", ownAddress},
		"NAT":                       {"203.0.113.9", ""},
		"Cloudflare":                {"104.16.0.1", ownAddress},
		"another proxy":             {"203.0.113.9 2001:db8::9", ownAddress},
	} {
		s := newTLS(t)
		s.records["a.test"], s.own = tt.records, strings.Fields(tt.own)
		s.answers["203.0.113.9"], s.answers["2001:db8::9"], s.answers["104.16.0.1"] = "file", "file", "file"
		spec := leSite(t, "a.test")
		s.apply(spec)
		s.wantOrders(name, "a.test")
		s.uses(name, spec, api.TLSLetsEncrypt, true)
		// Its mode "Flexible" makes a loop with the redirect to https.
		warns := strings.Contains(name, "Cloudflare")
		if got := s.tls(spec).Names[0]; got.Problem != "" || (got.Warning != "") != warns || warns && !strings.Contains(got.Warning, "Full (strict)") {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// nginx reloads in the background, so it may not know a new site yet.
func TestNameIsTriedOnceNginxKnowsTheSite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // with a clock that only runs while everybody waits
		s := newTLS(t)
		s.records["a.test"], s.answers["203.0.113.9"] = "203.0.113.9", "file"
		fetch, local := s.fetch, 0
		s.fetch = func(ctx context.Context, to netip.Addr, name, path string) (int, string, error) {
			s.mu.Lock()
			if to.IsLoopback() {
				local++
			}
			ready := local > 2
			s.mu.Unlock()
			if !ready {
				return 0, "", errors.New("EOF")
			}
			return fetch(ctx, to, name, path)
		}
		spec := leSite(t, "a.test")
		s.apply(spec)
		s.wantOrders("a new site", "a.test")
		s.uses("a new site", spec, api.TLSLetsEncrypt, true)
	})
}

func TestDoubtsAreOnlyWarnings(t *testing.T) {
	for name, tt := range map[string]struct {
		records, own, answer string
		warning              string
	}{
		"Cloudflare":                  {"104.16.0.1 2606:4700::1", ownAddress, "", "behind Cloudflare"},
		"Cloudflare, half of it":      {"104.16.0.1 203.0.113.9", ownAddress, "file", "behind Cloudflare"},
		"Cloudflare and NAT":          {"104.16.0.1", "", "", "behind Cloudflare"},
		"NAT without a way back":      {"203.0.113.9", "", "none", "could not check"},
		"NAT that leads to elsewhere": {"203.0.113.9", "", "302", "could not check"},
	} {
		s := newTLS(t)
		s.records["a.test"] = tt.records
		s.own = strings.Fields(tt.own)
		s.answers["203.0.113.9"] = tt.answer
		spec := leSite(t, "a.test")
		log := s.applied(spec)
		s.wantOrders(name, "a.test")
		s.uses(name, spec, api.TLSLetsEncrypt, true)
		got := s.tls(spec).Names[0]
		if got.Problem != "" || (got.Warning == "") != (tt.warning == "") || !strings.Contains(got.Warning, tt.warning) || !strings.Contains(log, got.Warning) {
			t.Errorf("%s: %+v\n%s", name, got, log)
		}
	}
}

func TestOnlyRightNamesGoIntoTheCertificate(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"], s.records["www.a.test"] = ownAddress, "203.0.113.5", ownAddress
	spec := leSite(t, "a.test", "www.a.test", "b.test")
	log := s.applied(spec)
	s.wantOrders("one name is wrong", "a.test www.a.test")
	s.uses("one name is wrong", spec, api.TLSLetsEncrypt, true, "a.test", "www.a.test")
	if !strings.Contains(log, "b.test points to 203.0.113.5, this server is 198.51.100.7") {
		t.Errorf("progress:\n%s", log)
	}
	if names := s.tls(spec).Names; !names[0].Covered || !names[1].Covered || names[2].Covered || names[2].Problem == "" {
		t.Errorf("names %+v", names)
	}
	// The job is not a failure: the site has a certificate.
	if log, err := s.issue(spec); err != nil || !strings.Contains(log, "b.test points to") {
		t.Errorf("order now: %v\n%s", err, log)
	}
	s.wantOrders("nothing new", "a.test www.a.test")

	// The loop adds the name once it is right.
	s.records["b.test"] = ownAddress
	s.reset()
	s.tendCertificates(t.Context())
	s.wantOrders("the name is right", "a.test www.a.test b.test")
	s.uses("the name is right", spec, api.TLSLetsEncrypt, true, "a.test", "www.a.test", "b.test")

	// A passing problem of the DNS does not take a name out of the certificate.
	spec.Aliases = append(spec.Aliases, domain(t, "c.test"))
	s.records["c.test"], s.records["b.test"] = ownAddress, "error"
	s.reset()
	s.apply(spec)
	s.wantOrders("a covered name cannot be looked up")
	s.uses("a covered name cannot be looked up", spec, api.TLSLetsEncrypt, true, "a.test", "www.a.test", "b.test")

	// An alias that is gone must not stay: its renewal would fail one day.
	spec.Aliases = spec.Aliases[:1]
	s.reset()
	s.apply(spec)
	s.wantOrders("aliases removed", "a.test www.a.test")
	s.uses("aliases removed", spec, api.TLSLetsEncrypt, true, "a.test", "www.a.test")
}

// A floating address or a proxy can fail for a moment. That is no reason to order
// a certificate without a name that has one.
func TestFailedFetchDoesNotTakeANameOut(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"], s.records["c.test"] = ownAddress, "203.0.113.9", ownAddress
	s.answers["203.0.113.9"] = "file"
	spec := leSite(t, "a.test", "b.test")
	s.apply(spec)
	s.uses("both names", spec, api.TLSLetsEncrypt, true, "a.test", "b.test")

	spec.Aliases = append(spec.Aliases, domain(t, "c.test"))
	for _, answer := range []string{"none", "502"} {
		s.answers["203.0.113.9"] = answer
		s.reset()
		s.apply(spec)
		s.wantOrders("the address answers " + answer)
		if got := s.tls(spec).Names[1]; !got.Covered || got.Problem != "b.test points to 203.0.113.9, this server is 198.51.100.7" {
			t.Errorf("%s: %+v", answer, got)
		}
	}
	s.reset()
	s.answers["203.0.113.9"] = "file"
	s.tendCertificates(t.Context())
	s.wantOrders("the address works again", "a.test b.test c.test")

	// Somebody else answers, so the name has moved for good.
	spec.Aliases = append(spec.Aliases, domain(t, "d.test"))
	s.records["d.test"], s.answers["203.0.113.9"] = ownAddress, "hello"
	s.reset()
	s.apply(spec)
	s.wantOrders("another server", "a.test c.test d.test")
}

// The first name is one like the others. The site has that name for good, also after its DNS has gone.
func TestTheDomainDoesNotKeepOtherNamesFromACertificate(t *testing.T) {
	for what, records := range map[string]string{"no record": "", "another server": "203.0.113.5", "no answer": "error"} {
		s := newTLS(t)
		s.records["a.test"], s.records["www.a.test"] = records, ownAddress
		spec := leSite(t, "a.test", "www.a.test")
		log := s.applied(spec)
		s.wantOrders(what, "www.a.test")
		s.uses(what, spec, api.TLSLetsEncrypt, true, "www.a.test")
		if names := s.tls(spec).Names; names[0].Covered || names[0].Problem == "" || !names[1].Covered || !strings.Contains(log, names[0].Problem) {
			t.Errorf("%s: names %+v\n%s", what, names, log)
		}
		if list, err := s.listCertificates(t.Context(), struct{}{}, nil); err != nil || !list.Certificates[0].NotForDomain || list.Certificates[0].SelfSigned {
			t.Errorf("%s: the list has %+v, %v", what, list, err)
		}
		if log, err := s.issue(spec); err != nil || !strings.Contains(log, "covers www.a.test. a.test ") {
			t.Errorf("%s: order now: %v\n%s", what, err, log)
		}
		// Nobody asks Let's Encrypt again for a name that does not lead here.
		for range 10 * 24 {
			s.time = s.time.Add(4 * checkEvery)
			s.tendCertificates(t.Context())
		}
		s.wantOrders(what+", for ten days", "www.a.test")
		// It gets in by itself once it is right, with one order.
		s.records["a.test"] = ownAddress
		s.reset()
		for range 3 {
			s.time = s.time.Add(checkEvery)
			s.tendCertificates(t.Context())
		}
		s.wantOrders(what+", and then it is right", "a.test www.a.test")
		s.uses(what+", and then it is right", spec, api.TLSLetsEncrypt, true, "a.test", "www.a.test")
	}
}

// Browsers that were told to use only https let nobody past a certificate without the name. So one that has it keeps it, as long as
// it is not certain that the name leads elsewhere.
func TestANameIsNotLightlyTakenOutOfTheCertificate(t *testing.T) {
	for name, tt := range map[string]struct{ records, wants string }{
		"for a moment": {"", ""}, "for longer": {"", "www.a.test new.a.test"}, "to another server": {"203.0.113.5", "www.a.test new.a.test"}, "no answer": {"error", ""},
	} {
		s := newTLS(t)
		s.records["a.test"], s.records["www.a.test"], s.answers["203.0.113.5"] = ownAddress, ownAddress, "hello"
		spec := leSite(t, "a.test", "www.a.test", "new.a.test")
		s.apply(spec)
		s.wantOrders("before", "a.test www.a.test")
		s.reset()
		s.records["a.test"], s.records["new.a.test"] = tt.records, ownAddress
		s.time = s.time.Add(checkEvery)
		s.tendCertificates(t.Context())
		s.wantOrders(name + ", at the first look")
		if name == "for a moment" {
			s.records["a.test"], tt.wants = ownAddress, "a.test www.a.test new.a.test"
		}
		s.time = s.time.Add(checkEvery)
		s.tendCertificates(t.Context())
		want := []string{tt.wants}
		if tt.wants == "" {
			want = nil
		}
		s.wantOrders(name+", at the second look", want...)
		// Nothing goes back and forth while it is like that.
		for range 24 * 4 {
			s.time = s.time.Add(checkEvery)
			s.tendCertificates(t.Context())
		}
		s.wantOrders(name+", a day later", want...)
	}

	// At a renewal, Let's Encrypt refuses the name alone. The certificate still has weeks.
	s := newTLS(t)
	s.records["a.test"], s.records["www.a.test"] = ownAddress, ownAddress
	spec := leSite(t, "a.test", "www.a.test")
	s.apply(spec)
	s.reset()
	s.refuse = "  Domain: a.test\n  Type:   caa\n  Detail: x\n"
	s.time = s.time.Add(s.life * 4 / 5)
	refused := s.time
	for s.time.Before(refused.Add(6 * 24 * time.Hour)) {
		s.tendCertificates(t.Context())
		s.time = s.time.Add(4 * checkEvery)
	}
	if got := s.orders(); len(got) > 7 || slices.Contains(got, "www.a.test") {
		t.Errorf("ordered %q in six days", got)
	}
	s.uses("the old one is good", spec, api.TLSLetsEncrypt, true, "a.test", "www.a.test")
	// Before it ends for all, the others get theirs.
	s.reset()
	s.refuse = "  Domain: a.test\n  Type:   caa\n  Detail: x\n"
	s.during = func() {
		if orders := s.orders(); orders[len(orders)-1] == "www.a.test" {
			s.refuse = ""
		}
	}
	for s.time.Before(refused.Add(s.life / 5)) {
		s.tendCertificates(t.Context())
		s.time = s.time.Add(4 * checkEvery)
	}
	s.uses("before the end", spec, api.TLSLetsEncrypt, true)
	if orders := s.orders(); !slices.Contains(orders, "www.a.test") {
		t.Errorf("ordered %q before the end", orders)
	}
}

// Cloudflare refuses the handshake for a name that its certificate is not for. The order succeeds all the same, over http.
func TestCloudflareWithoutACertificateIsNamed(t *testing.T) {
	s := newTLS(t)
	const www, cloudflare = "www.a.test", "104.16.0.1"
	s.records["a.test"], s.records[www], s.answers[cloudflare], s.edge[www] = cloudflare, cloudflare, "file", edgeRefuses
	spec := leSite(t, "a.test", www)
	log := s.applied(spec)
	s.wantOrders("with Cloudflare", "a.test www.a.test")
	names := s.tls(spec).Names
	if names[0].NoCloudflare || !strings.Contains(names[0].Warning, "Full (strict)") {
		t.Errorf("%+v", names[0])
	}
	if !names[1].NoCloudflare || !names[1].Covered || strings.Contains(names[1].Warning, "Full (strict)") || !strings.Contains(names[1].Warning, "Cloudflare has no certificate for www.a.test") || !strings.Contains(log, names[1].Warning) {
		t.Errorf("%+v\n%s", names[1], log)
	}
	// The loop goes on to look, because a new name gets its certificate there a few minutes later. Only an answer ends that.
	s.reset()
	look := func(what string) api.TLSName {
		t.Helper()
		s.lookups, s.time = 0, s.time.Add(checkEvery)
		s.tendCertificates(t.Context())
		if s.wantOrders(what); s.lookups == 0 {
			t.Errorf("%s: nobody has looked", what)
		}
		return s.tls(spec).Names[1]
	}
	if got := look("nothing has changed"); !got.NoCloudflare {
		t.Errorf("nothing has changed: %+v", got)
	}
	s.edge[www] = edgeUnknown
	for range 3 {
		if got := look("no answer of Cloudflare"); !got.NoCloudflare || got.Problem != "" {
			t.Errorf("no answer of Cloudflare: %+v", got)
		}
	}
	s.records[www] = "error"
	for range 3 {
		if got := look("no answer of the DNS"); !got.NoCloudflare || !strings.Contains(got.Problem, "could not be looked up") {
			t.Errorf("no answer of the DNS: %+v", got)
		}
	}
	s.records[www] = cloudflare
	if got := look("the DNS answers again"); !got.NoCloudflare || got.Problem != "" {
		t.Errorf("the DNS answers again: %+v", got)
	}
	s.edge[www] = edgeServes
	if got := look("Cloudflare has one now"); got.NoCloudflare || !strings.Contains(got.Warning, "Full (strict)") {
		t.Errorf("Cloudflare has one now: %+v", got)
	}
	s.lookups = 0
	s.tendCertificates(t.Context())
	if s.wantOrders("nothing was missing"); s.lookups > 0 {
		t.Errorf("%d names were looked up, although nothing is open", s.lookups)
	}

	// The name does not go through Cloudflare any more.
	s.edge[www] = edgeRefuses
	if _, err := s.issue(spec); err != nil || !s.tls(spec).Names[1].NoCloudflare {
		t.Errorf("asked for: %v, %+v", err, s.tls(spec).Names[1])
	}
	s.records[www] = ownAddress
	if got := look("without Cloudflare"); got.NoCloudflare || got.Warning != "" {
		t.Errorf("without Cloudflare: %+v", got)
	}
}

// If Cloudflare has never answered, nobody takes that for a certificate, and the loop finds out.
func TestCloudflareThatDoesNotAnswer(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.answers["104.16.0.1"], s.edge["a.test"] = "104.16.0.1", "file", edgeUnknown
	spec := leSite(t, "a.test")
	s.apply(spec)
	if got := s.tls(spec).Names[0]; got.NoCloudflare || !strings.Contains(got.Warning, "could not be checked whether Cloudflare has a certificate") {
		t.Errorf("%+v", got)
	}
	s.edge["a.test"] = edgeRefuses
	s.time = s.time.Add(checkEvery)
	s.tendCertificates(t.Context())
	if got := s.tls(spec).Names[0]; !got.NoCloudflare {
		t.Errorf("the loop has not found out: %+v", got)
	}

	// Many names that wait for Cloudflare take no time from the lookups of others.
	s = newTLS(t)
	old := inspectTime
	inspectTime = 200 * time.Millisecond
	t.Cleanup(func() { inspectTime = old })
	s.askEdge = func(ctx context.Context, _ []netip.Addr, _ string) edgeAnswer { <-ctx.Done(); return edgeUnknown }
	s.records["a.test"], s.answers["104.16.0.1"] = ownAddress, "file"
	var aliases []string
	for i := range 3 * parallelChecks {
		aliases = append(aliases, fmt.Sprintf("n%d.test", i))
		s.records[aliases[i]] = "104.16.0.1"
	}
	spec = leSite(t, "a.test", aliases...)
	s.apply(spec)
	s.wantOrders("many names", strings.Join(append([]string{"a.test"}, aliases...), " "))
}

// A problem that a check has found with a name in the certificate does not stay on the page once it is over.
func TestAProblemThatIsOverGoes(t *testing.T) {
	for _, records := range []string{"error", "", "203.0.113.5"} {
		s := newTLS(t)
		s.records["a.test"] = ownAddress
		spec := leSite(t, "a.test")
		s.apply(spec)
		s.reset()
		s.records["a.test"] = records
		if _, err := s.issue(spec); err != nil || s.tls(spec).Names[0].Problem == "" {
			t.Errorf("%q: %v, %+v", records, err, s.tls(spec).Names[0])
		}
		s.records["a.test"] = ownAddress
		s.time = s.time.Add(checkEvery)
		s.tendCertificates(t.Context())
		s.wantOrders("no order")
		if got := s.tls(spec).Names[0]; got.Problem != "" {
			t.Errorf("%q: %+v", records, got)
		}
	}
}

func TestFailedOrderKeepsTheOldCertificate(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, ownAddress
	spec := leSite(t, "a.test")
	s.apply(spec)
	before := s.read(letsencryptPath(spec.Domain))
	s.refuse = "  Domain: b.test\n  Type:   connection\n  Detail: 198.51.100.7: Fetching http://b.test/.well-known/acme-challenge/x: Timeout during connect (likely firewall problem)\n"
	spec.Aliases = []ident.Domain{domain(t, "b.test")}
	log := s.applied(spec)
	if !strings.Contains(log, "could not connect to b.test on port 80") {
		t.Errorf("progress:\n%s", log)
	}
	if s.read(letsencryptPath(spec.Domain)) != before {
		t.Error("the certificate was replaced")
	}
	s.uses("after the failure", spec, api.TLSLetsEncrypt, true, "a.test")
	if state := s.tls(spec); !strings.Contains(state.Error, "b.test on port 80") {
		t.Errorf("state %+v", state)
	}
	// What certbot said is in the journal, and nowhere else.
	if !slices.ContainsFunc(s.Calls(), func(c sysruntest.Call) bool {
		return c.Path == systemdCat && strings.Contains(c.Stdin, "Some challenges have failed")
	}) {
		t.Error("no output of certbot in the journal")
	}
	s.refuse = ""
	if _, err := s.issue(spec); err != nil {
		t.Fatal(err)
	}
	s.uses("after the repair", spec, api.TLSLetsEncrypt, true, "a.test", "b.test")
	if state := s.tls(spec); state.Error != "" || !state.Next.IsZero() {
		t.Errorf("state after success %+v", state)
	}
}

// One alias that the authority cannot reach must not keep the others without a
// certificate for ever.
// The name that made an order fail is taken out of the site. Nothing is left to order, and
// the page must not go on to say that something is wrong.
func TestFailureEndsWithItsReason(t *testing.T) {
	for name, end := range map[string]func(s *tlsServer, spec api.SiteSpec){
		"the site is applied":  func(s *tlsServer, spec api.SiteSpec) { s.apply(spec) },
		"the loop looks at it": func(s *tlsServer, spec api.SiteSpec) { s.apply(spec); s.tendCertificates(t.Context()) },
		"somebody asks":        func(s *tlsServer, spec api.SiteSpec) { s.apply(spec); s.issue(spec) },
	} {
		s := newTLS(t)
		s.records["a.test"] = ownAddress
		spec := leSite(t, "a.test")
		s.apply(spec)
		s.uses(name, spec, api.TLSLetsEncrypt, true)
		r, err := s.loadRecord(spec.Domain)
		if err != nil {
			t.Fatal(err)
		}
		r.Error, r.Failures, r.Tried, r.Until = "b.test: CAA record forbids it", 3, s.now(), s.now().Add(time.Hour)
		if err := s.saveRecord(spec.Domain, r); err != nil {
			t.Fatal(err)
		}
		if s.tls(spec).Error == "" {
			t.Fatal("the failure is not shown at all")
		}
		end(s, spec)
		if state := s.tls(spec); state.Error != "" || !state.Next.IsZero() {
			t.Errorf("%s: %q, next %v", name, state.Error, state.Next)
		}
	}
}

func TestRefusedAliasIsLeftOutForADay(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, "104.16.0.1"
	s.refuse = "  Domain: b.test\n  Type:   unauthorized\n  Detail: Non-200 status code\n"
	spec := leSite(t, "a.test", "b.test")
	s.apply(spec)
	s.wantOrders("at first", "a.test b.test")
	s.refuse = ""
	s.time = s.time.Add(checkEvery)
	s.tendCertificates(t.Context())
	s.wantOrders("without it", "a.test b.test", "a.test")
	s.uses("without it", spec, api.TLSLetsEncrypt, true, "a.test")
	if name := s.tls(spec).Names[1]; name.Covered || !strings.Contains(name.Problem, "got another answer from b.test") || !strings.Contains(name.Advice, "once a day") {
		t.Errorf("state %+v", name)
	}
	s.reset()
	for range 5 {
		s.time = s.time.Add(checkEvery)
		s.tendCertificates(t.Context())
	}
	s.wantOrders("within the day")
	// The user knows better.
	if _, err := s.issue(spec); err != nil {
		t.Fatal(err)
	}
	s.wantOrders("asked for", "a.test b.test")
	s.uses("asked for", spec, api.TLSLetsEncrypt, true, "a.test", "b.test")

	// If all are refused, none of them is the reason.
	s = newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, ownAddress
	s.refuse = "  Domain: a.test\n  Type:   connection\n  Detail: x\n\n  Domain: b.test\n  Type:   connection\n  Detail: x\n"
	s.apply(spec)
	s.refuse = ""
	s.time = s.time.Add(checkEvery)
	s.tendCertificates(t.Context())
	s.wantOrders("both refused", "a.test b.test", "a.test b.test")

	// A day later the loop tries by itself.
	s = newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, ownAddress
	s.refuse = "  Domain: b.test\n  Type:   connection\n  Detail: x\n"
	s.apply(spec)
	s.refuse = ""
	s.time = s.time.Add(25 * time.Hour)
	s.tendCertificates(t.Context())
	s.wantOrders("a day later", "a.test b.test", "a.test b.test")
}

// limitWordsOf is what certbot prints if a limit of Let's Encrypt refuses an order, with the words of its program.
func limitWordsOf(until time.Time) string {
	return "Requesting a certificate for a.test\nAn unexpected error occurred:\ntoo many failed authorizations (5) for \"a.test\" in the last 1h0m0s, retry after " +
		until.UTC().Format("2006-01-02 15:04:05") + " UTC: see https://letsencrypt.org/docs/rate-limits/#authorization-failures-per-identifier-per-account\n" +
		"Ask for help or search for solutions at https://community.letsencrypt.org."
}

// Whoever asks for an order gets one each time, and reads what Let's Encrypt says. Only the agent itself waits.
func TestAnOrderThatSomebodyAsksForNeverWaits(t *testing.T) {
	s := newTLS(t)
	s.time = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	s.records["a.test"] = ownAddress
	s.refuse = "no"
	spec := leSite(t, "a.test")
	s.apply(spec)
	want := []string{"a.test"}
	for range 9 {
		if _, err := s.issue(spec); err == nil {
			t.Error("the failure was not reported")
		}
		want = append(want, "a.test")
	}
	s.wantOrders("ten", want...)
	// They do not have the agent wait longer than after one.
	if next := s.tls(spec).Next; !next.Equal(s.time.Add(checkEvery)) {
		t.Errorf("the next one by itself is at %v", next)
	}

	until := s.time.Add(3*time.Hour + 30*time.Second)
	s.refuse = limitWordsOf(until)
	_, err := s.issue(spec)
	wantError(t, err, rpc.CodeConflict, "Let's Encrypt itself refuses this for now, until 29 Dec 2026, 13:01 UTC. Its words: too many failed authorizations (5) for \"a.test\"")
	if state := s.tls(spec); !state.Next.Equal(until) || !strings.Contains(state.Error, "until 29 Dec 2026, 13:01 UTC") {
		t.Errorf("the page says %q, next %v", state.Error, state.Next)
	}
	s.reset()
	// Also a new agent knows it, because it is on the disk.
	again := New(s)
	again.root, again.owner, again.lookup, again.addresses, again.fetch, again.askEdge, again.now = s.root, s.owner, s.lookup, s.addresses, s.fetch, s.askEdge, s.now
	for range 11 { // until 12:45
		s.time = s.time.Add(checkEvery)
		again.tendCertificates(t.Context())
	}
	s.wantOrders("by itself before that time")
	if _, err := s.issue(spec); err == nil {
		t.Error("the failure was not reported")
	}
	s.wantOrders("somebody asks before that time", "a.test")
	s.reset()
	s.refuse = ""
	s.time = until
	s.tendCertificates(t.Context())
	s.wantOrders("by itself at that time", "a.test")
	s.uses("at that time", spec, api.TLSLetsEncrypt, true)
	if r, err := s.loadRecord(spec.Domain); err != nil || r.Failures != 0 || !r.Tried.IsZero() || !r.Until.IsZero() || r.Error != "" {
		t.Errorf("after a success: %+v, %v", r, err)
	}
}

// Whoever saves something else has not asked for a certificate. With other names or another kind of certificate he has.
func TestASavedSiteOrdersOnlyForItsCertificate(t *testing.T) {
	s := newTLS(t)
	for _, name := range []string{"a.test", "b.test", "c.test"} {
		s.records[name] = ownAddress
	}
	s.refuse = "no"
	spec := leSite(t, "a.test", "b.test", "c.test")
	s.apply(spec)
	s.wantOrders("a new site", "a.test b.test c.test")
	saves := func(what string, orders ...string) string {
		t.Helper()
		s.reset()
		said := s.applied(spec)
		s.wantOrders(what, orders...)
		return said
	}
	for i := range 5 {
		spec.Access.HTTP3 = i%2 == 0
		if said := saves("HTTP/3"); !strings.Contains(said, "The last order failed. The next one is at ") || !strings.Contains(said, "\"Check and order now\"") {
			t.Errorf("it says %q", said)
		}
	}
	if r, err := s.loadRecord(spec.Domain); err != nil || r.Failures != 1 {
		t.Errorf("%+v, %v", r, err)
	}
	spec.Aliases[0], spec.Aliases[1] = spec.Aliases[1], spec.Aliases[0]
	saves("the names in another order")
	spec.Aliases = spec.Aliases[:1]
	saves("other names", "a.test c.test")
	saves("the same names again")
	spec.TLS.Mode = api.TLSSelfSigned
	saves("a self-signed one")
	spec.TLS.Mode = api.TLSLetsEncrypt
	saves("Let's Encrypt again", "a.test c.test")
	s.time = s.time.Add(checkEvery)
	saves("after the pause", "a.test c.test")
	s.time = s.time.Add(checkEvery)
	saves("which is longer now")
	if _, err := s.issue(spec); err == nil {
		t.Error("the failure was not reported")
	}
	s.wantOrders("somebody asks", "a.test c.test")

	// The panel has no button for its own, so a command of root never waits.
	s.reset()
	s.write(SetupPath, `{"Domain": "b.test"}`)
	for range 2 {
		if complete, _, err := s.certifyPanel(t.Context(), quiet); complete || err != nil {
			t.Errorf("%t, %v", complete, err)
		}
	}
	s.wantOrders("the panel", "b.test", "b.test")
}

// The time that Let's Encrypt has named counts until it has passed, or until Let's Encrypt has looked at the names again.
func TestTheTimeOfLetsEncryptIsKept(t *testing.T) {
	const network, names = "requests.exceptions.ConnectionError: Max retries exceeded with url: /directory", "  Domain: a.test\n  Type:   connection\n  Detail: x\n"
	s := newTLS(t)
	s.time = s.time.Truncate(time.Second)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	until := s.time.Add(50 * time.Hour)
	fails := func(what, refuse string, want time.Time) {
		t.Helper()
		s.refuse = refuse
		if _, err := s.issue(spec); err == nil {
			t.Errorf("%s: no error", what)
		}
		if next := s.tls(spec).Next; !next.Equal(want) {
			t.Errorf("%s: the next one is at %v, want %v", what, next, want)
		}
	}
	s.refuse = limitWordsOf(until)
	s.apply(spec)
	fails("a limit", limitWordsOf(until), until)
	fails("no answer", network, until)
	fails("an error of certbot", "An unexpected error occurred:\nValueError: x", until)
	s.during = func() { panic("killed") }
	func() {
		defer func() { _ = recover() }()
		s.issue(spec)
	}()
	s.during = nil
	if next := s.tls(spec).Next; !next.Equal(until) {
		t.Errorf("cut off: the next one is at %v", next)
	}
	fails("busy", "Another instance of Certbot is already running.", until)
	fails("it has looked", names, s.time.Add(checkEvery))
	fails("a time without an end", limitWordsOf(s.time.Add(20000*time.Hour)), s.time.Add(longestRefusal))
	fails("a time that is over", limitWordsOf(s.time.Add(-time.Hour)), s.time.Add(checkEvery))
	// With other names it is another order, about which nothing is known.
	fails("a limit again", limitWordsOf(until), until)
	s.records["b.test"], s.refuse = ownAddress, network
	spec.Aliases = append(spec.Aliases, domain(t, "b.test"))
	s.apply(spec)
	if next := s.tls(spec).Next; !next.Equal(s.time.Add(checkEvery)) {
		t.Errorf("other names: the next one is at %v", next)
	}
}

// The agent was killed before it could write down what Let's Encrypt has just said, and only knows an earlier time, which is over. It
// orders once more by itself, not before checkEvery, and then waits as long as it is told.
func TestAnAnswerThatNobodyHasWrittenDown(t *testing.T) {
	s := newTLS(t)
	s.time = s.time.Truncate(time.Second)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	s.refuse = limitWordsOf(s.time.Add(time.Hour))
	s.apply(spec)
	s.time = s.time.Add(2 * time.Hour)
	killed, until := s.time, s.time.Add(30*time.Hour)
	s.refuse, s.during = limitWordsOf(until), func() { panic("killed") }
	func() {
		defer func() { _ = recover() }()
		s.issue(spec)
	}()
	s.during = nil
	s.reset()
	for s.time = killed; s.time.Before(killed.Add(checkEvery)); s.time = s.time.Add(time.Minute) {
		s.tendCertificates(t.Context())
	}
	s.wantOrders("too soon")
	for ; s.time.Before(until); s.time = s.time.Add(checkEvery) {
		s.tendCertificates(t.Context())
	}
	s.wantOrders("until Let's Encrypt goes on", "a.test")
	s.refuse = ""
	s.tendCertificates(t.Context())
	s.uses("after that", spec, api.TLSLetsEncrypt, true, "a.test")
}

// What the agent remembers about a site goes with it.
func TestTheRecordOfADeletedSiteGoes(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	s.refuse = limitWordsOf(s.time.Add(100 * time.Hour))
	spec := leSite(t, "a.test")
	s.apply(spec)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.exists(recordPath(spec.Domain)); ok {
		t.Error("the record is left")
	}
	s.refuse = ""
	s.apply(spec)
	s.wantOrders("created again", "a.test", "a.test")
	s.uses("created again", spec, api.TLSLetsEncrypt, true)

	// certbot was busy when it was deleted.
	s.refuse = "no"
	s.records["b.test"] = ownAddress
	other := leSite(t, "b.test")
	s.apply(other)
	s.write(recordDir+"/gone.test.json", "{}")
	release, err := s.acquire(t.Context(), certbotLock)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.delete(other); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.exists(recordPath(other.Domain)); !ok {
		t.Error("it was deleted without the lock")
	}
	release()
	s.tendCertificates(t.Context())
	domains, err := s.recordedDomains()
	if err != nil || !slices.Equal(domains, []ident.Domain{spec.Domain}) {
		t.Errorf("there are records of %v, %v", domains, err)
	}
}

// Somebody moves many sites whose names do not lead to this server yet. The failures of one stop no other.
func TestFailedOrdersOfManySites(t *testing.T) {
	s := newTLS(t)
	s.refuse = "no"
	const many = 25
	for i := range many {
		spec := leSite(t, fmt.Sprintf("s%d.test", i))
		s.records[spec.Domain.String()] = ownAddress
		s.apply(spec)
	}
	if n := len(s.orders()); n != many {
		t.Errorf("%d orders, want %d", n, many)
	}
}

// A record can be damaged, for example after the disk was full. That is a problem of
// its site only, and ends with it.
func TestUnreadableRecordDoesNotStopOthers(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, ownAddress
	broken, fine := leSite(t, "a.test"), leSite(t, "b.test")
	s.apply(broken)
	s.write(recordPath(broken.Domain), "{")
	s.reset()
	s.apply(fine)
	s.wantOrders("another site", "b.test")
	s.uses("another site", fine, api.TLSLetsEncrypt, true)

	if err := s.delete(broken); err != nil {
		t.Fatal(err)
	}
	// One of a site that was deleted before.
	s.write(recordDir+"/gone.test.json", "")
	s.tendCertificates(t.Context())
	for _, name := range []string{"a.test", "gone.test"} {
		if ok, _ := s.exists(recordPath(domain(t, name))); ok {
			t.Errorf("the record of %s is left", name)
		}
	}
	if ok, _ := s.exists(renewalConf(broken.Domain)); ok {
		t.Error("certbot still has the certificate of the deleted site")
	}
}

// The clock of a server may be wrong for a while.
func TestTimesInTheFutureDoNotCount(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, ownAddress
	s.refuse = "  Domain: b.test\n  Type:   connection\n  Detail: x\n"
	spec := leSite(t, "a.test", "b.test")
	s.time = s.time.Add(48 * time.Hour)
	s.apply(spec)
	s.issue(spec)
	s.issue(spec)
	s.refuse = ""
	s.time = s.time.Add(-48 * time.Hour)
	if next := s.tls(spec).Next; !next.IsZero() {
		t.Errorf("the next order is at %v", next)
	}
	s.reset()
	s.tendCertificates(t.Context())
	s.wantOrders("the clock was set right", "a.test b.test")
	s.uses("the clock was set right", spec, api.TLSLetsEncrypt, true)
}

func TestSiteDeletedWhileTheLoopWorks(t *testing.T) {
	for _, refuse := range []string{"", "no"} {
		s := newTLS(t)
		spec := leSite(t, "a.test")
		s.apply(spec)
		s.records["a.test"], s.refuse = ownAddress, refuse
		s.during = func() {
			s.during = nil
			if err := s.delete(spec); err != nil {
				t.Error(err)
			}
		}
		s.tendCertificates(t.Context())
		s.wantOrders("deleted meanwhile", "a.test")
		for _, path := range []string{recordPath(spec.Domain), renewalConf(spec.Domain), letsencryptPath(spec.Domain)} {
			if ok, _ := s.exists(path); ok {
				t.Errorf("certbot says %q: %s is left", refuse, path)
			}
		}
	}

	// Deleted while the loop waited for its turn.
	s := newTLS(t)
	spec := leSite(t, "a.test")
	s.apply(spec)
	s.records["a.test"] = ownAddress
	release, err := s.acquire(t.Context(), certbotLock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); s.tendCertificates(t.Context()) }()
	time.Sleep(50 * time.Millisecond)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	release()
	<-done
	s.wantOrders("deleted before")
	if ok, _ := s.exists(recordPath(spec.Domain)); ok {
		t.Error("a record is left")
	}
}

func TestSlowAliasesDoNotHoldUpTheDomain(t *testing.T) {
	s := newTLS(t)
	old := inspectTime
	inspectTime = 100 * time.Millisecond
	t.Cleanup(func() { inspectTime = old })
	var aliases []string
	for i := range 3 * parallelChecks {
		aliases = append(aliases, fmt.Sprintf("slow%d.test", i))
	}
	lookup := s.lookup
	s.lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
		if strings.HasPrefix(name, "slow") {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return lookup(ctx, name)
	}
	s.records["a.test"] = ownAddress
	// The domain comes first, but may well be looked up last.
	spec := leSite(t, "a.test", aliases...)
	if log := s.applied(spec); strings.Contains(log, "does not answer") {
		t.Errorf("progress:\n%s", log)
	}
	s.wantOrders("slow aliases", "a.test")
	s.uses("slow aliases", spec, api.TLSLetsEncrypt, true, "a.test")
}

func TestLoopWaitsLongerAfterEachFailure(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	s.refuse = "no"
	spec := leSite(t, "a.test")
	s.apply(spec)
	start := s.time
	var at []time.Duration
	for s.time = start; s.time.Before(start.Add(4 * time.Hour)); s.time = s.time.Add(checkEvery) {
		s.reset()
		s.tendCertificates(t.Context())
		if len(s.orders()) > 0 {
			at = append(at, s.time.Sub(start))
		}
	}
	want := []time.Duration{15 * time.Minute, 45 * time.Minute, 105 * time.Minute, 225 * time.Minute}
	if !slices.Equal(at, want) {
		t.Errorf("orders after %v, want %v", at, want)
	}
	// In the end it is once a day.
	r := certificateRecord{Failures: 100, Tried: start}
	if next := r.nextByItself(start.Add(time.Hour), nil); !next.Equal(start.Add(24 * time.Hour)) {
		t.Errorf("after 100 failures: %v", next.Sub(start))
	}
}

func TestBusyCertbotDoesNotCount(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	s.refuse = "Another instance of Certbot is already running."
	spec := leSite(t, "a.test")
	for range 5 {
		if log := s.applied(spec); !strings.Contains(log, "certbot is busy") {
			t.Errorf("progress:\n%s", log)
		}
	}
	s.refuse = ""
	s.tendCertificates(t.Context())
	s.uses("afterwards", spec, api.TLSLetsEncrypt, true)
}

func TestOrderCutOffCounts(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	for range 3 {
		func() {
			defer func() { recover() }()
			s.during = func() { panic("killed") }
			s.applyCertified(t.Context(), spec, func(string) {})
		}()
	}
	s.during = nil
	s.uses("after the agent was killed", spec, api.TLSSelfSigned, false)
	if state := s.tls(spec); state.Error != "The order was cut off." || !state.Next.Equal(s.time.Add(checkEvery)) {
		t.Errorf("%q, next %v", state.Error, state.Next)
	}
	s.reset()
	s.tendCertificates(t.Context())
	s.wantOrders("at once again")
	// certbot goes on without the agent. What it got is used.
	s.lineage("sp-a.test", defaultACME, "a.test")
	s.tendCertificates(t.Context())
	s.uses("certbot was done", spec, api.TLSLetsEncrypt, true, "a.test")
}

func TestHalfALineageDoesNotBlockOrders(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	// certbot creates an empty configuration first and fills it in last.
	s.write(letsencryptDir+"/renewal/sp-a.test.conf", "")
	s.write(letsencryptDir+"/archive/sp-a.test/cert1.pem", "")
	s.write(letsencryptDir+"/live/sp-a.test/cert.pem", "")
	s.before = func(line string) {
		if strings.HasPrefix(line, certbot+" certonly") {
			for _, path := range []string{"/renewal/sp-a.test.conf", "/archive/sp-a.test", "/live/sp-a.test"} {
				if ok, _ := s.exists(letsencryptDir + path); ok {
					t.Errorf("%s is still there", path)
				}
			}
		}
	}
	s.held[letsencryptDir+"/.certbot.lock"] = true // it may still be at it
	spec := leSite(t, "a.test")
	s.apply(spec)
	s.wantOrders("while certbot runs")
	s.held = map[string]bool{}
	s.tendCertificates(t.Context())
	s.uses("afterwards", spec, api.TLSLetsEncrypt, true)
}

func TestRejectedCertificateRollsBack(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	s.during = func() { s.fail["nginx -t"] = "nginx: [emerg] no" }
	before := map[string]string{}
	s.before = func(line string) {
		if strings.HasPrefix(line, certbot) {
			before = s.snapshot()
		}
	}
	log := s.applied(spec)
	if !strings.Contains(log, "nginx") {
		t.Errorf("progress:\n%s", log)
	}
	if after := s.snapshot(); !maps.Equal(after, before) {
		t.Errorf("not rolled back")
	}
	s.uses("nginx refuses it", spec, api.TLSSelfSigned, false)
	delete(s.fail, "nginx -t")
	s.during, s.before = nil, nil
	s.reset()
	s.tendCertificates(t.Context())
	s.wantOrders("nginx is repaired") // the certificate is there already
	s.uses("nginx is repaired", spec, api.TLSLetsEncrypt, true)
}

func TestChangeThatWasCutOffIsReadAgain(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	func() {
		defer func() { recover() }()
		reloads := 0
		s.before = func(line string) {
			if strings.Contains(line, "reload-or-restart") {
				if reloads++; reloads == 2 { // the first is that of the site
					panic("killed")
				}
			}
		}
		s.applyCertified(t.Context(), spec, func(string) {})
	}()
	s.before = nil
	s.reset()
	if state := s.status(spec); state.Attention != "" {
		t.Errorf("the site needs attention: %q", state.Attention)
	}
	s.tendCertificates(t.Context())
	if !slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
		t.Errorf("nginx was not reloaded: %q", s.lines())
	}
	s.wantOrders("after the restart")
	s.uses("after the restart", spec, api.TLSLetsEncrypt, true)
	s.reset()
	s.tendCertificates(t.Context())
	if len(s.lines()) > 0 {
		t.Errorf("again: %q", s.lines())
	}
}

func TestInterruptedSiteIsAppliedFirst(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "a.test")
	s.apply(spec)
	s.records["a.test"] = ownAddress
	if err := s.mark("a.test", markApply); err != nil {
		t.Fatal(err)
	}
	if _, err := s.issue(spec); err == nil || !strings.Contains(err.Error(), "apply it again first") {
		t.Errorf("order now: %v", err)
	}
	chain, key := s.ca.issue(-time.Hour, year, "a.test")
	if _, err := s.upload(spec, chain, key); err == nil || !strings.Contains(err.Error(), "apply it again first") {
		t.Errorf("upload: %v", err)
	}
	s.tendCertificates(t.Context())
	s.wantOrders("interrupted")
	if s.status(spec).Attention == "" {
		t.Error("the site does not need attention any more")
	}
	s.apply(spec)
	s.uses("applied again", spec, api.TLSLetsEncrypt, true)
}

func TestRenewal(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	s.apply(spec)
	old := s.tls(spec).Certificate.Fingerprint
	s.reset()
	s.lineage("sp-a.test", defaultACME, "a.test") // as certbot renew does
	if err := s.CertRenewed(t.Context(), "/etc/letsencrypt/live/sp-a.test"); err != nil {
		t.Fatal(err)
	}
	test := "/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf"
	if want := []string{test, systemctl + " reload-or-restart nginx.service"}; !slices.Equal(s.lines(), want) {
		t.Errorf("ran %q, want %q", s.lines(), want)
	}
	renewed := s.tls(spec).Certificate.Fingerprint
	if renewed == old {
		t.Error("the old certificate is still in use")
	}
	s.uses("renewed", spec, api.TLSLetsEncrypt, true)

	// Certificates that are not of the panel or whose site is gone are ignored.
	s.reset()
	for _, lineage := range []string{"/etc/letsencrypt/live/a.test", "/etc/letsencrypt/live/sp-gone.test", "/etc/letsencrypt/live/sp-", ""} {
		if err := s.CertRenewed(t.Context(), lineage); err != nil || len(s.lines()) > 0 {
			t.Errorf("%q: %v, ran %q", lineage, err, s.lines())
		}
	}

	// It waits for the operation of an agent that runs. If that takes long, the
	// loop does it.
	release, err := s.acquire(t.Context(), changeLock)
	if err != nil {
		t.Fatal(err)
	}
	s.lineage("sp-a.test", defaultACME, "a.test")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.CertRenewed(ctx, "/etc/letsencrypt/live/sp-a.test"); !errors.Is(err, context.DeadlineExceeded) || len(s.lines()) > 0 {
		t.Errorf("next to an operation: %v, ran %q", err, s.lines())
	}
	release()
	s.tendCertificates(t.Context())
	s.wantOrders("a renewal that the hook missed")
	if s.tls(spec).Certificate.Fingerprint == renewed {
		t.Error("the loop did not use the renewed certificate")
	}
}

// A new certificate brings the nginx file of the panel with it, whatever somebody has changed there.
func TestRenewalReplacesWhatWasChangedByHand(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	s.apply(spec)
	path := vhostPath(spec.Domain)
	want := s.read(path)
	old := s.read(letsencryptPath(spec.Domain))

	renew := map[string]func(){
		"the hook": func() {
			if err := s.CertRenewed(t.Context(), "/etc/letsencrypt/live/sp-a.test"); err != nil {
				t.Error(err)
			}
		},
		"the loop": func() { s.tendCertificates(t.Context()) },
	}
	for name, renew := range renew {
		s.reset()
		s.write(path, strings.ReplaceAll(want, letsencryptPath(spec.Domain), "/etc/ssl/mine.pem"))
		s.lineage("sp-a.test", defaultACME, "a.test")
		renew()
		if s.read(path) != want {
			t.Errorf("%s has left the file:\n%s", name, s.read(path))
		}
		if now := s.read(letsencryptPath(spec.Domain)); now == old {
			t.Errorf("%s did not take the new certificate over", name)
		} else {
			old = now
		}
		if !slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
			t.Errorf("%s: nginx does not know the new certificate: %q", name, s.lines())
		}
	}
	if w := s.tls(spec).Warnings; len(w) > 0 {
		t.Errorf("warnings %q", w)
	}
}

func TestExpiredCertificateDoesNotRedirect(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	s.apply(spec)
	s.records["a.test"] = "203.0.113.5" // so nobody can renew it
	s.reset()
	s.time = s.time.Add(s.life + time.Hour)
	s.tendCertificates(t.Context())
	s.wantOrders("wrong DNS")
	s.uses("expired", spec, api.TLSLetsEncrypt, false)
	s.records["a.test"] = ownAddress
	s.tendCertificates(t.Context())
	s.wantOrders("right DNS", "a.test")
	s.uses("replaced", spec, api.TLSLetsEncrypt, true)
	// The timer of certbot should have renewed it by then.
	s.reset()
	s.time = s.time.Add(s.life * 3 / 5)
	s.tendCertificates(t.Context())
	s.wantOrders("early enough")
	s.time = s.time.Add(s.life / 5)
	s.tendCertificates(t.Context())
	s.wantOrders("nobody renewed it", "a.test")

	// The same with an uploaded one, which nobody orders or looks up.
	for _, mode := range []string{api.TLSCustom, api.TLSLetsEncrypt} { // applied since, or not
		s := newTLS(t)
		spec := leSite(t, "a.test")
		s.apply(spec)
		chain, key := s.ca.issue(-time.Hour, 10*24*time.Hour, "a.test")
		if res, err := s.upload(spec, chain, key); err != nil || res.Refusal != "" {
			t.Fatalf("%+v %v", res, err)
		}
		if spec.TLS.Mode = api.TLSCustom; mode == api.TLSCustom {
			s.apply(spec)
		}
		s.uses("uploaded", spec, api.TLSCustom, true)
		s.lookups = 0
		s.reset()
		s.tendCertificates(t.Context())
		if len(s.lines()) > 0 {
			t.Errorf("while it is valid: %q", s.lines())
		}
		s.time = s.time.Add(11 * 24 * time.Hour)
		s.tendCertificates(t.Context())
		s.uses("uploaded and expired", spec, api.TLSCustom, false)
		if s.wantOrders("uploaded and expired"); s.lookups > 0 || !slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
			t.Errorf("%d lookups, ran %q", s.lookups, s.lines())
		}
	}
}

func TestSelfSignedUploadDoesNotRedirect(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "a.test")
	s.apply(spec)
	both, err := SelfSigned([]string{"a.test"}, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.upload(spec, string(both), ""); err != nil || res.Refusal != "" {
		t.Fatalf("%+v %v", res, err)
	}
	s.uses("self-signed", spec, api.TLSCustom, false)
	// One of an authority that browsers do not know counts: a proxy such as
	// Cloudflare may know it.
	chain, key := s.ca.issue(-time.Hour, year, "a.test")
	if res, err := s.upload(spec, chain, key); err != nil || res.Refusal != "" {
		t.Fatalf("%+v %v", res, err)
	}
	s.uses("private authority", spec, api.TLSCustom, true)
}

func TestLoopLeavesChangesOfRootAlone(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "a.test")
	s.apply(spec)
	s.write(vhostPath(spec.Domain), "# mine\n")
	s.reset()
	s.tendCertificates(t.Context())
	if s.read(vhostPath(spec.Domain)) != "# mine\n" || len(s.lines()) > 0 {
		t.Errorf("ran %q", s.lines())
	}
	if len(s.status(spec).Drift) != 1 {
		t.Errorf("drift %q", s.status(spec).Drift)
	}
}

func TestSelfTestComesBeforeTheOrder(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	s.answers["127.0.0.1"] = "none"
	spec := leSite(t, "a.test")
	if log := s.applied(spec); !strings.Contains(log, "the web server of this server does not answer for a.test on port 80") {
		t.Errorf("progress:\n%s", log)
	}
	s.wantOrders("nginx does not answer")
	delete(s.answers, "127.0.0.1")
	s.tendCertificates(t.Context())
	s.wantOrders("nginx answers", "a.test")

	// Through another address nothing answers then either, which says nothing about
	// the DNS.
	s.records["b.test"], s.answers["203.0.113.9"] = "203.0.113.9", "none"
	s.answers["127.0.0.1"] = "none"
	other := leSite(t, "b.test")
	if log := s.applied(other); !strings.Contains(log, "the web server of this server does not answer for b.test on port 80") || strings.Contains(log, "points to") {
		t.Errorf("progress:\n%s", log)
	}
	if files, err := filepath.Glob(s.at(acmeDir + "/.well-known/acme-challenge/*")); err != nil || len(files) > 0 {
		t.Errorf("left over: %v %v", files, err)
	}
}

func TestAnotherACMEServer(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	spec := leSite(t, "a.test")
	s.apply(spec)
	s.reset()
	s.write(acmeServerFile, "https://acme.test/dir\n")
	s.tendCertificates(t.Context())
	s.wantOrders("another server", "a.test")
	args := s.Calls()[slices.IndexFunc(s.Calls(), func(c sysruntest.Call) bool { return c.Path == certbot })].Args
	if argument(args, "--server") != "https://acme.test/dir" || !slices.Contains(args, "--force-renewal") {
		t.Errorf("certbot %q", args)
	}
	s.reset()
	s.tendCertificates(t.Context())
	s.wantOrders("the same server")

	for content, mode := range map[string]os.FileMode{"http://acme.test/dir": 0o644, "--staging": 0o644, "https://other.test/dir": 0o666} {
		s.write(acmeServerFile, content)
		if err := os.Chmod(s.at(acmeServerFile), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := s.issue(spec); err == nil || !strings.Contains(err.Error(), acmeServerFile) {
			t.Errorf("%q with mode %o: %v", content, mode, err)
		}
	}
	s.wantOrders("wrong files")
}

func TestOtherModesOrderNothing(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"] = ownAddress
	for _, mode := range []string{"", api.TLSSelfSigned, api.TLSCustom} {
		spec := leSite(t, "a.test")
		spec.TLS.Mode = mode
		s.apply(spec)
		s.uses("mode "+mode, spec, api.TLSSelfSigned, false)
		if _, err := s.issue(spec); err == nil || !strings.Contains(err.Error(), "does not use Let's Encrypt") {
			t.Errorf("mode %q: %v", mode, err)
		}
	}
	s.tendCertificates(t.Context())
	if s.wantOrders("other modes"); s.lookups > 0 {
		t.Errorf("%d lookups", s.lookups)
	}
	spec := leSite(t, "a.test")
	spec.TLS.Mode = "none"
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil || !strings.Contains(err.Error(), "invalid: ") {
		t.Errorf("unknown mode: %v", err)
	}
	if _, err := s.issue(leSite(t, "none.test")); err == nil || !strings.Contains(err.Error(), "conflict: ") {
		t.Errorf("unknown site: %v", err)
	}
	if state := s.tls(leSite(t, "none.test")); state.Certificate != nil || state.Names != nil {
		t.Errorf("unknown site: %+v", state)
	}
}

func (s *tlsServer) upload(spec api.SiteSpec, certificate, key string) (api.TLSUploaded, error) {
	return s.uploadTLS(s.t.Context(), api.TLSUpload{Domain: spec.Domain, Certificate: certificate, Key: key}, func(string) {})
}

func TestUpload(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "a.test", "www.a.test")
	s.apply(spec)
	chain, key := s.ca.issue(-time.Hour, year, "a.test")
	res, err := s.upload(spec, chain, key)
	if err != nil || res.Refusal != "" {
		t.Fatalf("%+v, %v", res, err)
	}
	if warnings := s.tls(spec).Warnings; len(warnings) != 1 || !strings.Contains(warnings[0], "not for www.a.test") {
		t.Errorf("warnings %q", warnings)
	}
	if c := res.Certificate; c.Source != api.TLSCustom || !slices.Equal(c.Names, []string{"a.test"}) || !strings.Contains(c.Issuer, "Test Issuer") || len(c.Fingerprint) != 95 {
		t.Errorf("certificate %+v", c)
	}
	s.uses("one name uncovered", spec, api.TLSCustom, true, "a.test")

	chain, key = s.ca.issue(-time.Hour, year, "a.test", "*.a.test")
	if res, err := s.upload(spec, chain, key); err != nil || res.Refusal != "" {
		t.Fatalf("%+v, %v", res, err)
	}
	s.uses("all covered", spec, api.TLSCustom, true)
	if warnings := s.tls(spec).Warnings; len(warnings) > 0 {
		t.Errorf("warnings %q", warnings)
	}
	// The next settings of the panel say so as well.
	spec.TLS.Mode = api.TLSCustom
	s.reset()
	s.apply(spec)
	if slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
		t.Errorf("ran %q", s.lines())
	}
	s.uses("applied", spec, api.TLSCustom, true)

	// A refused one changes nothing.
	before := s.snapshot()
	other, _ := s.ca.issue(-time.Hour, year, "a.test")
	if res, err := s.upload(spec, other, key); err != nil || res.Field != "key" || !strings.Contains(res.Refusal, "does not belong") {
		t.Errorf("%+v, %v", res, err)
	}
	// Nor does one that nginx refuses.
	s.fail["nginx -t"] = "nginx: [emerg] ca md too weak"
	other, otherKey := s.ca.issue(-time.Hour, year, "a.test")
	if _, err := s.upload(spec, other, otherKey); err == nil || !strings.Contains(err.Error(), "too weak") {
		t.Errorf("nginx refuses it: %v", err)
	}
	delete(s.fail, "nginx -t")
	if !maps.Equal(before, s.snapshot()) {
		t.Error("something was changed")
	}
	// Without certbot's help it is back to Let's Encrypt.
	s.records["a.test"], s.records["www.a.test"] = ownAddress, ownAddress
	spec.TLS.Mode = api.TLSLetsEncrypt
	s.apply(spec)
	s.uses("another mode", spec, api.TLSLetsEncrypt, true)
	if state := s.tls(spec); state.Uploaded == nil || !slices.Contains(state.Uploaded.Names, "*.a.test") {
		t.Errorf("the uploaded one is forgotten: %+v", state)
	}
	if _, err := s.upload(leSite(t, "none.test"), chain, key); err == nil || !strings.Contains(err.Error(), "conflict: ") {
		t.Errorf("a site that does not exist: %v", err)
	}
}

// The key is in one file of root and nowhere else.
func TestUploadedKeyStaysSecret(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "a.test")
	s.apply(spec)
	chain, key := s.ca.issue(-time.Hour, year, "a.test")
	secret := strings.Split(key, "\n")[1]
	var said []string
	res, err := s.uploadTLS(t.Context(), api.TLSUpload{Domain: spec.Domain, Certificate: chain, Key: key}, func(m string) { said = append(said, m) })
	if err != nil {
		t.Fatal(err)
	}
	s.fail["nginx -t"] = "nginx: [emerg] no"
	_, failure := s.upload(spec, chain, key)
	answer, _ := json.Marshal(res)
	state, _ := json.Marshal(s.tls(spec))
	for what, text := range map[string]string{"answer": string(answer), "state": string(state), "progress": strings.Join(said, "\n"), "error": fmt.Sprintf("%v %+v", failure, failure)} {
		if strings.Contains(text, secret) {
			t.Errorf("the %s has the key: %s", what, text)
		}
	}
	for _, c := range s.Calls() {
		if strings.Contains(strings.Join(c.Args, " ")+strings.Join(c.Env, " ")+c.Stdin, secret) {
			t.Errorf("%s was given the key", c.Path)
		}
	}
	for path, content := range s.snapshot() {
		if strings.Contains(content, secret) != (path == customPath(spec.Domain)) {
			t.Errorf("%s has the key, or lacks it", path)
		}
	}
	if info, err := os.Stat(s.at(customPath(spec.Domain))); err != nil || info.Mode() != 0o600 {
		t.Errorf("%v %v", info, err)
	}
}

// Another name needs a new certificate. The kind of key that somebody has chosen stays.
func TestANewNameKeepsTheKindOfKey(t *testing.T) {
	for what, tt := range map[string]struct{ conf, want string }{
		"nothing chosen":          {"", "--key-type ecdsa --elliptic-curve secp384r1"},
		"a kind without a curve":  {"key_type = ecdsa\n", "--key-type ecdsa --elliptic-curve secp384r1"},
		"another curve":           {"key_type = ecdsa\nelliptic_curve = secp256r1\n", "--key-type ecdsa --elliptic-curve secp256r1"},
		"RSA":                     {"key_type = rsa\n", "--key-type rsa"},
		"RSA of a certain length": {"key_type = rsa\nrsa_key_size = 4096\n", "--key-type rsa --rsa-key-size 4096"},
	} {
		s := newTLS(t)
		s.records["a.test"], s.records["www.a.test"] = ownAddress, ownAddress
		s.apply(leSite(t, "a.test"))
		conf := renewalConf(domain(t, "a.test"))
		s.write(conf, s.read(conf)+tt.conf)
		s.reset()
		s.apply(leSite(t, "a.test", "www.a.test"))
		s.wantOrders(what, "a.test www.a.test")
		for _, c := range s.Calls() {
			if args := strings.Join(c.Args, " "); c.Path == certbot && !strings.Contains(args, " "+tt.want+" -d ") {
				t.Errorf("%s: certbot %s", what, args)
			}
		}
	}
}

func TestDeletionTakesTheCertificateAway(t *testing.T) {
	s := newTLS(t)
	s.records["a.test"], s.records["b.test"] = ownAddress, ownAddress
	a, b := leSite(t, "a.test"), leSite(t, "b.test")
	s.apply(a)
	s.apply(b)
	if err := s.delete(a); err != nil {
		t.Fatal(err)
	}
	gone := func(what, name string) {
		t.Helper()
		for _, path := range []string{letsencryptDir + "/renewal/sp-" + name + ".conf", letsencryptDir + "/live/sp-" + name, tlsDir + "/" + name, recordPath(domain(t, name))} {
			if ok, _ := s.exists(path); ok {
				t.Errorf("%s: %s is left", what, path)
			}
		}
	}
	gone("deleted", "a.test")
	s.uses("the other one", b, api.TLSLetsEncrypt, true)

	// If certbot is at work, the loop does it later. What is not the panel's stays.
	s.fail[certbot+" delete"] = "Another instance of Certbot is already running."
	if err := s.delete(b); err != nil {
		t.Fatal(err)
	}
	s.lineage("sp-foreign.test", defaultACME, "foreign.test")
	conf := letsencryptDir + "/renewal/sp-foreign.test.conf"
	s.write(conf, strings.ReplaceAll(s.read(conf), acmeDir, "/srv/web"))
	s.lineage("other.test", defaultACME, "other.test")
	s.tendCertificates(t.Context())
	clear(s.fail)
	s.tendCertificates(t.Context())
	gone("later", "b.test")
	for _, name := range []string{"sp-foreign.test", "other.test"} {
		if ok, _ := s.exists(letsencryptDir + "/renewal/" + name + ".conf"); !ok {
			t.Errorf("%s was deleted", name)
		}
	}
}

// The names of files have at most 255 bytes, also that of the longest domain.
func TestFilesOfTheLongestDomain(t *testing.T) {
	longest := domain(t, strings.Repeat("a23456789.", 24)+"a.a")
	if len(longest.String()) != api.MaxSiteDomain {
		t.Fatal(len(longest.String()))
	}
	for _, path := range []string{specPath(longest), vhostPath(longest), recordPath(longest), markerPath(tlsMarker(longest)), renewalConf(longest) + ".new"} { // certbot writes that first
		if n := len(filepath.Base(path)); n > 255 {
			t.Errorf("%s: %d bytes", path, n)
		}
	}
}

func TestPanelCertificate(t *testing.T) {
	s := newTLS(t)
	write := func(name string) {
		s.write(SetupPath, `{"Domain": "`+name+`"}`)
		data, err := SelfSigned([]string{name}, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		s.write(PanelCertificate, string(data))
	}
	write("panel.test")
	s.records["panel.test"] = ownAddress
	s.tendCertificates(t.Context())
	s.wantOrders("the setup is not that far")
	s.write(PanelVhost, "")
	first := s.read(PanelCertificate)
	s.records["panel.test"] = "203.0.113.5"
	done, message, err := s.certifyPanel(t.Context(), func(string) {})
	if err != nil || done || !strings.Contains(message, "panel.test points to 203.0.113.5, this server is 198.51.100.7") {
		t.Errorf("%v %q %v", done, message, err)
	}
	if s.wantOrders("wrong DNS"); s.read(PanelCertificate) != first {
		t.Error("the certificate was replaced")
	}
	s.records["panel.test"] = ownAddress
	done, message, err = s.certifyPanel(t.Context(), func(string) {})
	if err != nil || !done || !strings.Contains(message, "covers panel.test") {
		t.Errorf("%v %q %v", done, message, err)
	}
	s.wantOrders("right DNS", "panel.test")
	if !slices.Contains(s.lines(), systemctl+" reload-or-restart nginx.service") {
		t.Errorf("ran %q", s.lines())
	}
	// Renewed like any other.
	issued := s.read(PanelCertificate)
	s.lineage("sp-panel.test", defaultACME, "panel.test")
	if err := s.CertRenewed(t.Context(), "/etc/letsencrypt/live/sp-panel.test"); err != nil || s.read(PanelCertificate) == issued {
		t.Errorf("renewal: %v", err)
	}
	// The agent gets it without anybody asking, and forgets the previous domain.
	write("new.test")
	s.records["new.test"] = ownAddress
	s.reset()
	s.tendCertificates(t.Context())
	s.wantOrders("new domain", "new.test")
	if ok, _ := s.exists(letsencryptDir + "/renewal/sp-panel.test.conf"); ok {
		t.Error("the certificate of the previous domain is left")
	}
	// Nginx refuses it: the previous one comes back.
	issued = s.read(PanelCertificate)
	s.lineage("sp-new.test", defaultACME, "new.test")
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if err := s.CertRenewed(t.Context(), "/etc/letsencrypt/live/sp-new.test"); err == nil || s.read(PanelCertificate) != issued {
		t.Errorf("nginx refuses it: %v", err)
	}
	delete(s.fail, "nginx -t")

	// No domain, no certificate.
	s.write(SetupPath, `{}`)
	if done, message, err := s.certifyPanel(t.Context(), func(string) {}); err != nil || done || message == "" {
		t.Errorf("without a domain: %v %q %v", done, message, err)
	}
}

func TestOwnerOfAName(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "a.test", "www.a.test")
	s.apply(spec)
	for name, want := range map[string]string{"a.test": "a.test", "www.a.test": "a.test", "b.test": ""} {
		if got, err := s.nameOwner(domain(t, name)); err != nil || got != want {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
}

func TestExplainCertbot(t *testing.T) {
	for output, want := range map[string]string{
		"  Domain: a.test\n  Type:   dns\n  Detail: DNS problem: NXDOMAIN looking up A for a.test\n":                                                                                                                          "Let's Encrypt found no usable DNS record for a.test",
		"  Domain: a.test\n  Type:   unauthorized\n  Detail: 1.2.3.4: Invalid response from http://a.test: 404\n":                                                                                                             "Let's Encrypt got another answer from a.test than this server gives",
		"  Domain: a.test\n  Type:   caa\n  Detail: CAA record for a.test prevents issuance\n":                                                                                                                                "The CAA record of a.test does not allow Let's Encrypt",
		"  Domain: a.test\n  Type:   weird\n  Detail: Something new\n":                                                                                                                                                        "Let's Encrypt refused a.test: Something new",
		"  Domain: a.test\n  Type:   connection\n  Detail: x\n\n  Domain: b.test\n  Type:   dns\n  Detail: y\n":                                                                                                               "b.test",
		"An unexpected error occurred:\ntoo many certificates (5) already issued for this exact set of identifiers in the last 168h0m0s, retry after 2026-12-24 01:02:03 UTC: see https://letsencrypt.org/docs\nAsk for help": "Let's Encrypt itself refuses this for now, until 24 Dec 2026, 01:03 UTC. Its words: too many certificates (5) already issued for this exact set of identifiers in the last 168h0m0s, retry after 2026-12-24 01:02:03 UTC: see https://letsencrypt.org/docs",
		"An unexpected error occurred:\ntoo many new orders (300) from this account in the last 3h0m0s, retry after some time":                                                                                                "Let's Encrypt itself refuses this for now. Its words: too many new orders (300) from this account in the last 3h0m0s, retry after some time",
		"An unexpected error occurred:\nYour account is temporarily prevented from requesting certificates for a.test and possibly others. Please visit: https://portal.example/sfe/v1/unpause?jwt=ab.cd\nAsk for help":       "Let's Encrypt itself refuses this for now. Its words: Your account is temporarily prevented from requesting certificates for a.test and possibly others. Please visit: https://portal.example/sfe/v1/unpause?jwt=ab.cd",
		"An unexpected error occurred:\nThere were too many requests of a given type\nAsk for help":                                                                                                                           "Let's Encrypt itself refuses this for now, and does not say until when.",
		"An unexpected error occurred:\nService busy; retry later.\nAsk for help":                                                                                                                                             "Let's Encrypt says: Service busy; retry later.",
		"An unexpected error occurred:\nToo many flowers :: Come back tomorrow\nAsk for help":                                                                                                                                 "Let's Encrypt says: Too many flowers :: Come back tomorrow",
		"An unexpected error occurred:\nValueError: x\nAsk for help":                                                                                                                                                          "journalctl -t simple-panel-certbot",
		"There were too many requests of a given type :: Error creating new order :: too many failed authorizations recently":                                                                                                 "Let's Encrypt itself refuses this for now. Its words: There were too many requests of a given type :: Error creating new order :: too many failed authorizations recently",
		"Error creating new order :: Cannot issue for \"a.test\": Domain name does not end with a valid public suffix (TLD)":                                                                                                  "Let's Encrypt does not issue certificates for these names",
		"requests.exceptions.ConnectionError: HTTPSConnectionPool(host='acme-v02.api.letsencrypt.org', port=443): Max retries exceeded with url: /directory":                                                                  "This server cannot reach Let's Encrypt",
		"The service is down for maintenance or had an internal error. Check https://letsencrypt.status.io/ for more details.":                                                                                                "a problem of its own",
		"An unexpected error occurred:\nOrder included an identifier for which issuance is forbidden by policy: \"a.test\"":                                                                                                   "Let's Encrypt does not issue certificates for these names",
		"Traceback": "journalctl -t simple-panel-certbot",
	} {
		got := explainCertbot(output).message
		if !strings.Contains(got, want) || strings.Contains(got, "\n") {
			t.Errorf("%q: %q, want %q", output, got, want)
		}
	}
}

// Whoever deals with a certificate gets a running nginx. What happens by itself leaves one
// alone that somebody has stopped.
func TestCertificatesAndAStoppedNginx(t *testing.T) {
	s := newTLS(t)
	site := leSite(t, "a.test")
	s.records["a.test"] = "203.0.113.5" // no certificate yet
	s.apply(site)
	started := func() bool { return slices.Contains(s.lines(), systemctl+" start nginx.service") }
	stop := func() { delete(s.running, nginxService); s.reset() }

	stop()
	s.records["a.test"] = ownAddress
	s.tendCertificates(t.Context())
	if s.running[nginxService] {
		t.Errorf("the loop has started nginx: %q", s.lines())
	}

	stop()
	s.issueTLS(t.Context(), api.SiteRef{Domain: site.Domain}, func(string) {})
	if !started() || !s.running[nginxService] {
		t.Errorf("an order: %q", s.lines())
	}

	stop()
	before := s.snapshot()
	s.fail["start nginx.service"], s.journal = "no", "Address already in use"
	if _, err := s.uploadTLS(t.Context(), api.TLSUpload{Domain: site.Domain, Certificate: "x", Key: "x"}, func(string) {}); err != nil {
		t.Error(err) // that is no certificate, which is said first
	}
	certificate, err := SelfSigned([]string{"a.test"}, nil, s.now())
	if err != nil {
		t.Fatal(err)
	}
	upload := api.TLSUpload{Domain: site.Domain, Certificate: string(certificate), Key: string(certificate)}
	if _, err := s.uploadTLS(t.Context(), upload, func(string) {}); err == nil || !strings.Contains(err.Error(), "Address already in use") || !maps.Equal(before, s.snapshot()) {
		t.Errorf("an upload without nginx: %v", err)
	}
	clear(s.fail)
	s.reset()
	if up, err := s.uploadTLS(t.Context(), upload, func(string) {}); err != nil || up.Refusal != "" || !started() {
		t.Errorf("an upload: %+v, %v, ran %q", up, err, s.lines())
	}
}

// certbot can need minutes, for which a command of root must not have to wait.
func TestTheLockIsFreeWhileCertbotRuns(t *testing.T) {
	s := newTLS(t)
	s.running[nginxService] = true
	s.records["a.test"] = ownAddress
	calls := 0
	s.during = func() {
		calls++
		release, err := s.acquireWithin(t.Context(), changeLock, 50*time.Millisecond)
		if err != nil {
			t.Errorf("while certbot runs, nobody can change anything: %v", err)
			return
		}
		release()
	}
	spec := leSite(t, "a.test")
	s.applied(spec)
	s.life = time.Hour // the next order gets another one
	s.time = s.time.Add(80 * 24 * time.Hour)
	if _, err := s.issue(spec); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("certbot ran %d times, want 2", calls)
	}
	if use := s.chooseCertificate(spec); sourceOf(use.path) != api.TLSLetsEncrypt || !strings.Contains(s.read(vhostPath(spec.Domain)), use.path) {
		t.Errorf("the site uses %+v", use)
	}
}

// A mistake is found without an upload, in the same words.
func TestCheckingACertificateChangesNothing(t *testing.T) {
	s := newTLS(t)
	s.running[nginxService] = true
	spec := staticSite(t, "a.test")
	s.apply(spec)
	chain, key := s.ca.issue(-time.Hour, 24*time.Hour, "a.test")
	other, _ := s.ca.issue(-time.Hour, 24*time.Hour, "b.test")
	s.reset()
	before := s.snapshot()
	for name, req := range map[string]api.TLSUpload{
		"good":           {Domain: spec.Domain, Certificate: chain, Key: key},
		"another domain": {Domain: spec.Domain, Certificate: other, Key: key},
		"nonsense":       {Domain: spec.Domain, Certificate: "x", Key: "x"},
	} {
		res, err := s.checkTLS(t.Context(), req, nil)
		if err != nil || (res.Refusal == "") != (name == "good") {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
		if name != "good" {
			if up, err := s.uploadTLS(t.Context(), req, func(string) {}); err != nil || up.Refusal != res.Refusal || up.Field != res.Field {
				t.Errorf("%s: the upload says %+v, %v, the check %+v", name, up, err, res)
			}
		}
	}
	if !maps.Equal(before, s.snapshot()) || len(s.lines()) > 0 {
		t.Errorf("something was changed, ran %q", s.lines())
	}
	if _, err := s.checkTLS(t.Context(), api.TLSUpload{Domain: domain(t, "none.test"), Certificate: chain, Key: key}, nil); err == nil {
		t.Error("a site that does not exist")
	}
}

func TestCertificateList(t *testing.T) {
	s := newTLS(t)
	if list, err := s.listCertificates(t.Context(), struct{}{}, nil); err != nil || len(list.Certificates) != 0 {
		t.Errorf("without a site: %+v, %v", list, err)
	}
	spec := leSite(t, "a.test")
	s.records["a.test"] = ownAddress
	s.apply(spec)
	s.apply(staticSite(t, "b.test"))
	off := staticSite(t, "off.test")
	off.Enabled = false
	s.apply(off)
	s.write(PanelVhost, "")
	list, err := s.listCertificates(t.Context(), struct{}{}, nil)
	if err != nil || len(list.Certificates) != 3 {
		t.Fatalf("%+v, %v", list, err)
	}
	panel, a, b := list.Certificates[0], list.Certificates[1], list.Certificates[2]
	if panel.Site != nil || !panel.NotAfter.IsZero() {
		t.Errorf("the panel, which has none: %+v", panel)
	}
	if *a.Site != spec.Domain || a.SelfSigned || !a.NotAfter.After(s.now()) {
		t.Errorf("a: %+v", a)
	}
	if !b.SelfSigned || b.NotAfter.IsZero() {
		t.Errorf("b: %+v", b)
	}
}
