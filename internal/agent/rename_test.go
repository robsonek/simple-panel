package agent

import (
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// everyFile returns the content of each file of the server, and where each link leads.
func (s *tlsServer) everyFile() map[string]string {
	s.t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			files[strings.TrimPrefix(path, s.root)], err = os.Readlink(path)
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		files[strings.TrimPrefix(path, s.root)] = string(data)
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return files
}

func differing(before, after map[string]string) []string {
	var paths []string
	for path := range maps.Keys(after) {
		if was, ok := before[path]; !ok || was != after[path] {
			paths = append(paths, path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

func called(t *testing.T, spec api.SiteSpec, name string, former ...string) api.SiteSpec {
	t.Helper()
	spec.Main, spec.Former = domain(t, name), nil
	for _, one := range former {
		spec.Former = append(spec.Former, domain(t, one))
	}
	return spec
}

// Nothing that keeps a site apart from others is about its name, so none of it changes: that is why the change can end at any moment.
func TestAnotherNameChangesOnlyWhatVisitorsSee(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := phpSite(t, "old.test")
	spec.TLS.Mode = api.TLSLetsEncrypt
	s.apply(spec)
	before := s.everyFile()
	s.reset()
	log := s.applied(called(t, spec, "new.test", "old.test"))
	s.wantOrders("another name", "old.test new.test")
	for _, path := range differing(before, s.everyFile()) {
		if !slices.Contains([]string{specPath(spec.Domain), vhostPath(spec.Domain), certificatePath(spec.Domain), letsencryptPath(spec.Domain), recordPath(spec.Domain)}, path) && !strings.HasPrefix(path, letsencryptDir+"/") {
			t.Errorf("%s has changed", path)
		}
	}
	for _, line := range s.lines() {
		if strings.Contains(line, "sp-fpm-") && !strings.Contains(line, " show ") || strings.Contains(line, "usermod") {
			t.Errorf("PHP or the user is touched: %s", line)
		}
	}
	if !strings.Contains(log, "The site answers for new.test as well, until there is a certificate for it") {
		t.Errorf("progress:\n%s", log)
	}
	conf := s.read(vhostPath(spec.Domain))
	if !strings.Contains(conf, "server_name new.test;") || !strings.Contains(conf, "server_name old.test;") || !strings.Contains(conf, "return 308 https://new.test$request_uri;") || !strings.Contains(conf, "root /var/www/old.test/public;") {
		t.Errorf("the virtual host:\n%s", conf)
	}
	if state := s.tls(spec); !state.Redirect || state.Names[0].Name != "new.test" || !state.Names[0].Covered || !state.Names[1].Covered {
		t.Errorf("state %+v", state)
	}
	if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("%+v", state)
	}

	// And back, with the certificate that is there.
	s.reset()
	back := spec
	back.Former = []ident.Domain{domain(t, "new.test")}
	s.apply(back)
	s.wantOrders("and back")
	if conf := s.read(vhostPath(spec.Domain)); !strings.Contains(conf, "return 308 https://old.test$request_uri;") {
		t.Errorf("back:\n%s", conf)
	}
	// Without the other name everything is as at the beginning, but for the certificate.
	s.apply(spec)
	after := s.everyFile()
	if after[vhostPath(spec.Domain)] != before[vhostPath(spec.Domain)] || after[specPath(spec.Domain)] != before[specPath(spec.Domain)] {
		t.Errorf("not as at the beginning: %q", differing(before, after))
	}
}

func TestAnotherNameWithoutACertificate(t *testing.T) {
	for what, tt := range map[string]struct {
		records, refuse, says string
	}{
		"it leads elsewhere": {"203.0.113.5", "", "new.test points to 203.0.113.5"},
		"no DNS":             {"", "", "new.test has no DNS record"},
		"refused":            {ownAddress, "  Domain: new.test\n  Type:   caa\n  Detail: x\n", "Let's Encrypt"},
	} {
		s := newTLS(t)
		s.records["old.test"], s.records["new.test"], s.answers["203.0.113.5"] = ownAddress, tt.records, "hello"
		spec := leSite(t, "old.test")
		s.apply(spec)
		conf, record := s.read(vhostPath(spec.Domain)), s.read(specPath(spec.Domain))
		s.refuse = tt.refuse
		_, err := s.applyCertified(t.Context(), called(t, spec, "new.test"), quiet)
		wantError(t, err, rpc.CodeConflict, "the site keeps the name old.test, because there is no certificate for new.test.")
		if !strings.Contains(err.Error(), tt.says) {
			t.Errorf("%s: %v", what, err)
		}
		if s.read(vhostPath(spec.Domain)) != conf || s.read(specPath(spec.Domain)) != record {
			t.Errorf("%s: the site is not as before", what)
		}
		s.uses(what, spec, api.TLSLetsEncrypt, true, "old.test")
	}
}

// The certificate has come, and then something else is wrong with the new settings.
func TestAnotherNameThatIsRefusedAtTheEnd(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := leSite(t, "old.test")
	s.apply(spec)
	conf, record := s.read(vhostPath(spec.Domain)), s.read(specPath(spec.Domain))
	s.reset()
	renamed := called(t, spec, "new.test")
	renamed.Aliases = []ident.Domain{domain(t, "other.test")}
	s.during = func() { // somebody else is faster
		s.during = nil
		s.apply(staticSite(t, "other.test"))
	}
	_, err := s.applyCertified(t.Context(), renamed, quiet)
	wantError(t, err, rpc.CodeConflict, "other.test already belongs to the site other.test")
	if s.read(vhostPath(spec.Domain)) != conf || s.read(specPath(spec.Domain)) != record {
		t.Errorf("the site is not as before:\n%s", s.read(vhostPath(spec.Domain)))
	}
	s.uses("refused at the end", spec, api.TLSLetsEncrypt, true, "old.test")

	// What can be known before is said before anything happens.
	s.reset()
	_, err = s.applyCertified(t.Context(), renamed, quiet)
	wantError(t, err, rpc.CodeConflict, "other.test already belongs to the site other.test")
	s.wantOrders("refused at once")
}

// Somebody has changed the DNS first, so the present name leads nowhere.
func TestAnotherNameWhileThePresentOneIsGone(t *testing.T) {
	for _, records := range []string{"", "error", "203.0.113.5"} {
		s := newTLS(t)
		s.records["old.test"], s.records["www.old.test"], s.records["new.test"] = ownAddress, ownAddress, ownAddress
		spec := leSite(t, "old.test", "www.old.test")
		s.apply(spec)
		s.reset()
		s.records["old.test"] = records
		s.apply(called(t, spec, "new.test"))
		s.wantOrders(records, "www.old.test new.test")
		s.uses(records, called(t, spec, "new.test"), api.TLSLetsEncrypt, true, "www.old.test", "new.test")
	}
}

func TestAnotherNameWithAnotherCertificate(t *testing.T) {
	s := newTLS(t)
	spec := leSite(t, "old.test")
	spec.TLS.Mode = api.TLSCustom
	s.apply(spec)
	chain, key := s.ca.issue(-time.Hour, 80*24*time.Hour, "old.test")
	if res, err := s.upload(spec, chain, key); err != nil || res.Refusal != "" {
		t.Fatalf("%+v %v", res, err)
	}
	renamed := called(t, spec, "new.test", "old.test")
	_, err := s.applyCertified(t.Context(), renamed, quiet)
	wantError(t, err, rpc.CodeConflict, "your certificate is not for new.test, so browsers would refuse the site there, and nothing was changed")
	chain, key = s.ca.issue(-time.Hour, 80*24*time.Hour, "old.test", "new.test")
	if res, err := s.upload(spec, chain, key); err != nil || res.Refusal != "" {
		t.Fatalf("%+v %v", res, err)
	}
	s.apply(renamed)
	s.uses("with both", renamed, api.TLSCustom, true)
	// From now on, one has to be for the present name.
	chain, key = s.ca.issue(-time.Hour, 80*24*time.Hour, "old.test")
	if res, err := s.upload(spec, chain, key); err != nil || !strings.Contains(res.Refusal, "not for new.test") {
		t.Errorf("%+v %v", res, err)
	}
	// Browsers warn about a self-signed one anyway.
	spec.TLS.Mode = api.TLSSelfSigned
	s.apply(called(t, spec, "third.test"))
	s.uses("self-signed", spec, api.TLSSelfSigned, false, "third.test")
	s.wantOrders("nobody has asked for any")
	// The one that was uploaded for an earlier name is still there.
	spec.TLS.Mode = api.TLSCustom
	_, err = s.applyCertified(t.Context(), called(t, spec, "third.test"), quiet)
	wantError(t, err, rpc.CodeConflict, "your certificate is not for third.test")
	s.uses("self-signed as before", spec, api.TLSSelfSigned, false, "third.test")
}

// An old shop makes room for the new one. Its first name stays with it for good, and nobody has to know that.
func TestANameGoesToAnotherSite(t *testing.T) {
	s := newTLS(t)
	for _, name := range []string{"shop.test", "old.shop.test", "new.shop.test"} {
		s.records[name] = ownAddress
	}
	old, fresh := leSite(t, "shop.test"), leSite(t, "new.shop.test")
	s.apply(old)
	s.apply(fresh)
	_, err := s.applyCertified(t.Context(), called(t, fresh, "shop.test"), quiet)
	wantError(t, err, rpc.CodeConflict, "shop.test already belongs to the site shop.test")
	old, fresh = called(t, old, "old.shop.test"), called(t, fresh, "shop.test")
	s.apply(old)
	s.apply(fresh)
	s.uses("the old shop", old, api.TLSLetsEncrypt, true, "old.shop.test")
	s.uses("the new shop", fresh, api.TLSLetsEncrypt, true, "shop.test")
	for name, want := range map[string]string{"shop.test": "new.shop.test", "old.shop.test": "shop.test", "nobody.test": "nobody.test"} {
		if site, err := s.SiteCalled(domain(t, name)); err != nil || site.String() != want {
			t.Errorf("%s is the site %s, %v, want %s", name, site, err, want)
		}
	}
	_, err = s.SiteCalled(domain(t, "new.shop.test"))
	wantError(t, err, rpc.CodeConflict, "new.shop.test is called shop.test now")
	if s.called(old.Domain) != "old.shop.test" || s.called(fresh.Domain) != "shop.test" {
		t.Errorf("called %s and %s", s.called(old.Domain), s.called(fresh.Domain))
	}
	// A third one cannot be created with a name by which the server knows another.
	_, err = s.applyRequested(t.Context(), api.SiteApply{SiteSpec: leSite(t, "new.shop.test"), New: true}, quiet)
	wantError(t, err, rpc.CodeConflict, "new.shop.test was the first name of the site shop.test")
	// What is wrong with one site does not keep root from another.
	s.write(specPath(old.Domain), "{")
	if site, err := s.SiteCalled(domain(t, "shop.test")); err != nil || site != fresh.Domain {
		t.Errorf("with a damaged record: %s, %v", site, err)
	}
}

func TestNamesThatNoSiteCanHave(t *testing.T) {
	s := newServer(t)
	for what, change := range map[string]func(*api.SiteSpec){
		"the first name again": func(s *api.SiteSpec) { s.Main = s.Domain },
		"present and former":   func(s *api.SiteSpec) { s.Main, s.Former = domain(t, "new.test"), []ident.Domain{domain(t, "new.test")} },
		"former and additional": func(s *api.SiteSpec) {
			s.Former, s.Aliases = []ident.Domain{domain(t, "b.test")}, []ident.Domain{domain(t, "b.test")}
		},
		"a circle over an old one": func(s *api.SiteSpec) {
			s.Former = []ident.Domain{domain(t, "b.test")}
			s.Access.Redirects = []api.Redirect{{From: "/a", To: "https://b.test/a", Code: 301}}
		},
	} {
		spec := staticSite(t, "a.test")
		change(&spec)
		if _, err := s.applySite(t.Context(), spec, quiet); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
}

func TestWhereANameLeads(t *testing.T) {
	s := newTLS(t)
	s.apply(leSite(t, "a.test", "www.a.test"))
	s.write(SetupPath, `{"Domain":"panel.test"}`)
	for name, tt := range map[string]struct {
		records, own string
		edge         edgeAnswer
		want         string
	}{
		"here.test":     {ownAddress, ownAddress, 0, api.NameHere},
		"none.test":     {"", ownAddress, 0, api.NameNowhere},
		"silent.test":   {"error", ownAddress, 0, api.NameUnknown},
		"else.test":     {"203.0.113.5", ownAddress, 0, api.NameElsewhere},
		"both.test":     {ownAddress + " 203.0.113.5", ownAddress, 0, api.NameElsewhere},
		"nat.test":      {"203.0.113.5", "", 0, api.NameUnknown},
		"proxied.test":  {"104.16.0.1", ownAddress, edgeServes, api.NameCloudflare},
		"slow.test":     {"104.16.0.1", ownAddress, edgeUnknown, api.NameCloudflare},
		"x.y.test":      {"104.16.0.1", ownAddress, edgeRefuses, api.NameNoCloudflare},
		"www.a.test":    {ownAddress, ownAddress, 0, api.NameTaken},
		"panel.test":    {ownAddress, ownAddress, 0, api.NameTaken},
		"own.site.test": {ownAddress, ownAddress, 0, api.NameHere},
	} {
		s.records[name], s.own, s.edge[name] = tt.records, strings.Fields(tt.own), tt.edge
		verdict, err := s.checkName(t.Context(), api.SiteName{Site: domain(t, "site.test"), Name: domain(t, name)}, nil)
		if err != nil || verdict.State != tt.want {
			t.Errorf("%s: %+v, %v, want %s", name, verdict, err, tt.want)
		}
		if name == "www.a.test" && verdict.Owner != "a.test" || name == "else.test" && !slices.Equal(verdict.Addresses, []netip.Addr{netip.MustParseAddr("203.0.113.5")}) {
			t.Errorf("%s: %+v", name, verdict)
		}
	}
	// Its own names are free for a site.
	if verdict, err := s.checkName(t.Context(), api.SiteName{Site: domain(t, "a.test"), Name: domain(t, "www.a.test")}, nil); err != nil || verdict.State == api.NameTaken {
		t.Errorf("its own name: %+v, %v", verdict, err)
	}
}
