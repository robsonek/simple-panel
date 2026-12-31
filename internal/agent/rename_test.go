package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	s.wantOrders("another name", "new.test old.test")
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
	if !strings.Contains(log, "Ordering a certificate from Let's Encrypt for new.test, old.test") {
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
	asBefore := func(what string) {
		t.Helper()
		if s.read(vhostPath(spec.Domain)) != conf || s.read(specPath(spec.Domain)) != record {
			t.Errorf("%s: the site is not as before:\n%s", what, s.read(vhostPath(spec.Domain)))
		}
		if there, err := s.exists(namesPath(spec.Domain)); err != nil || there {
			t.Errorf("%s: nginx goes on answering for the name: %v %v", what, there, err)
		}
		s.uses(what, spec, api.TLSLetsEncrypt, true, "old.test")
	}
	asBefore("refused at the end")
	// certbot has one for new.test alone by now. The site does not take it.
	s.reset()
	s.tendCertificates(t.Context())
	if err := s.CertRenewed(t.Context(), "/etc/letsencrypt/live/sp-old.test"); err != nil {
		t.Error(err)
	}
	s.wantOrders("the loop")
	asBefore("after the loop")

	// What can be known before is said before anything happens.
	_, err = s.applyCertified(t.Context(), renamed, quiet)
	wantError(t, err, rpc.CodeConflict, "other.test already belongs to the site other.test")
	php := phpSite(t, "old.test")
	version, err := ident.ParsePHPVersion("8.1")
	if err != nil {
		t.Fatal(err)
	}
	php.PHP.Version = version
	renamed = called(t, spec, "new.test")
	renamed.Kind, renamed.PHP = php.Kind, php.PHP
	_, err = s.applyCertified(t.Context(), renamed, quiet)
	wantError(t, err, rpc.CodeConflict, "PHP 8.1")
	s.wantOrders("refused at once")
	asBefore("refused at once")
}

// certbot has a certificate for the new name and an alias, but the site has not got that name. The present name would lose its own.
func TestACertificateForANameThatTheSiteDidNotGet(t *testing.T) {
	s := newTLS(t)
	for _, name := range []string{"old.test", "www.old.test", "new.test"} {
		s.records[name] = ownAddress
	}
	spec := leSite(t, "old.test", "www.old.test")
	s.apply(spec)
	renamed := called(t, spec, "new.test")
	s.during = func() { // somebody else is faster
		s.during = nil
		s.apply(staticSite(t, "other.test"))
	}
	renamed.Aliases = append(slices.Clone(renamed.Aliases), domain(t, "other.test"))
	_, err := s.applyCertified(t.Context(), renamed, quiet)
	wantError(t, err, rpc.CodeConflict, "other.test already belongs to the site other.test")
	if got := s.loadLineage("sp-old.test"); got == nil || !slices.Equal(got.names, []string{"new.test", "www.old.test"}) {
		t.Fatalf("certbot has %+v", got)
	}
	s.reset()
	if err := s.CertRenewed(t.Context(), "/etc/letsencrypt/live/sp-old.test"); err != nil {
		t.Error(err)
	}
	s.uses("the hook", spec, api.TLSLetsEncrypt, true, "old.test", "www.old.test")
	s.tendCertificates(t.Context())
	s.uses("the loop", spec, api.TLSLetsEncrypt, true, "old.test", "www.old.test")
	s.wantOrders("nothing is missing")
	// Before the present one ends, the loop orders for the names that the site has.
	s.time = s.time.Add(70 * 24 * time.Hour)
	s.tendCertificates(t.Context())
	s.wantOrders("it ends soon", "old.test www.old.test")
	s.uses("it ends soon", spec, api.TLSLetsEncrypt, true, "old.test", "www.old.test")
}

// The present name is served all the time as it was, until nginx gets the new one together with its certificate. Meanwhile, nginx
// answers the challenges for the new names, over https as well: whatever is in front of the server can send Let's Encrypt there.
func TestTheSiteStaysAsItIsWhileANameIsCertified(t *testing.T) {
	s := newTLS(t)
	for _, name := range []string{"old.test", "www.old.test", "new.test", "www.new.test"} {
		s.records[name] = ownAddress
	}
	spec := leSite(t, "old.test", "www.old.test")
	s.apply(spec)
	to := called(t, spec, "new.test", "old.test", "www.old.test")
	to.Aliases = []ident.Domain{domain(t, "www.new.test")}
	before := s.everyFile()
	s.reset()
	s.during = func() {
		if left := slices.DeleteFunc(differing(before, s.everyFile()), func(path string) bool {
			return path == recordPath(spec.Domain) || strings.HasPrefix(path, "/var/lib/simple-panel/written")
		}); !slices.Equal(left, []string{namesPath(spec.Domain)}) {
			t.Errorf("changed while the certificate is ordered: %q", left)
		}
		golden(t, "names.conf", []byte(s.read(namesPath(spec.Domain))))
		s.tendLeftNames()
		if there, _ := s.exists(namesPath(spec.Domain)); !there {
			t.Error("the loop has taken the file away from the order")
		}
	}
	s.apply(to)
	s.wantOrders("a name with www", "new.test www.new.test old.test www.old.test")
	if there, _ := s.exists(namesPath(spec.Domain)); there {
		t.Error("the file for the challenges is still there")
	}
	s.uses("the new name", to, api.TLSLetsEncrypt, true, "new.test", "www.new.test", "old.test", "www.old.test")
}

func (s *tlsServer) tendLeftNames() {
	s.t.Helper()
	if err := s.forgetLeftNames(s.t.Context()); err != nil {
		s.t.Error(err)
	}
}

// Neither a present name whose DNS is gone nor an alias that Let's Encrypt refuses keeps a site from another name.
func TestAnotherNameWhileThePresentOneIsGone(t *testing.T) {
	for _, records := range []string{"", "error", "203.0.113.5"} {
		s := newTLS(t)
		s.records["old.test"], s.records["www.old.test"], s.records["new.test"], s.answers["203.0.113.5"] = ownAddress, ownAddress, ownAddress, "hello"
		spec := leSite(t, "old.test", "www.old.test")
		s.apply(spec)
		s.reset()
		s.records["old.test"] = records
		s.during = func() { s.uses("meanwhile", spec, api.TLSLetsEncrypt, true, "old.test", "www.old.test") }
		renamed := called(t, spec, "new.test", "old.test")
		s.apply(renamed)
		s.wantOrders(records, "new.test www.old.test")
		s.uses(records, renamed, api.TLSLetsEncrypt, true, "new.test", "www.old.test")
		if state := s.tls(spec); state.Names[2].Name != "old.test" || state.Names[2].Covered || state.Names[2].Problem == "" {
			t.Errorf("the page does not say what is wrong with the earlier name: %+v", state.Names)
		}
	}
}

func TestAnotherNameWithAnAliasThatIsRefused(t *testing.T) {
	const caa = "  Domain: www.old.test\n  Type:   caa\n  Detail: x\n"
	for _, known := range []bool{false, true} {
		s := newTLS(t)
		s.records["old.test"], s.records["www.old.test"], s.records["new.test"] = ownAddress, ownAddress, ownAddress
		spec := leSite(t, "old.test", "www.old.test")
		if known {
			s.refuse = caa
		}
		s.apply(spec)
		s.refuse = ""
		s.time = s.time.Add(time.Hour)
		s.tendCertificates(t.Context())
		s.during = func() {
			calls := s.Calls()
			s.refuse = ""
			if slices.Contains(calls[len(calls)-1].Args, "www.old.test") {
				s.refuse = caa
			}
		}
		s.reset()
		renamed := called(t, spec, "new.test", "old.test")
		s.apply(renamed)
		want := []string{"new.test www.old.test old.test", "new.test old.test"}
		if known {
			want = want[1:]
		}
		s.wantOrders("with a refused alias", want...)
		s.uses("with a refused alias", renamed, api.TLSLetsEncrypt, true, "new.test", "old.test")
	}
}

// The panel stops while certbot works. The change goes on: the site has the new name afterwards, or just what it had.
func TestTheClientLeavesWhileANameIsCertified(t *testing.T) {
	for _, refuse := range []string{"", "  Domain: new.test\n  Type:   caa\n  Detail: x\n"} {
		s := newTLS(t)
		s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
		spec := leSite(t, "old.test")
		s.apply(spec)
		before := s.everyFile()
		client, leave := context.WithCancel(t.Context())
		s.during = func() { leave(); s.refuse = refuse }
		renamed := called(t, spec, "new.test")
		_, err := s.applyCertified(rpc.Attached(t.Context(), client), renamed, quiet)
		if refuse == "" {
			if err != nil {
				t.Error(err)
			}
			s.uses("the client has left", renamed, api.TLSLetsEncrypt, true, "new.test")
			continue
		}
		wantError(t, err, rpc.CodeConflict, "the site keeps the name old.test")
		if left := differing(before, s.everyFile()); !slices.Equal(left, []string{recordPath(spec.Domain)}) {
			t.Errorf("changed: %q", left)
		}
	}
	// Nothing begins for a client that has left before.
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := leSite(t, "old.test")
	s.apply(spec)
	s.reset()
	client, leave := context.WithCancel(t.Context())
	leave()
	if _, err := s.applyCertified(rpc.Attached(t.Context(), client), called(t, spec, "new.test"), quiet); err == nil {
		t.Error("it began")
	}
	s.wantOrders("for nobody")
}

// An agent that is killed during the order leaves the site as it was, and a file that only answers challenges.
func TestTheAgentIsKilledWhileANameIsCertified(t *testing.T) {
	for _, again := range []string{"", "  Domain: new.test\n  Type:   caa\n  Detail: x\n"} {
		s := newTLS(t)
		s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
		spec := leSite(t, "old.test")
		s.apply(spec)
		conf := s.read(vhostPath(spec.Domain))
		renamed := called(t, spec, "new.test")
		s.during = func() { panic("killed") }
		func() {
			defer func() { _ = recover() }()
			s.apply(renamed)
		}()
		s.during, s.naming = nil, ident.Domain{} // the next agent knows nothing of it
		if there, _ := s.exists(namesPath(spec.Domain)); !there || s.read(vhostPath(spec.Domain)) != conf {
			t.Errorf("after the kill: %v\n%s", there, s.read(vhostPath(spec.Domain)))
		}
		if state := s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("after the kill: %+v", state)
		}
		s.refuse = again
		if again == "" {
			s.apply(renamed)
			s.uses("asked again", renamed, api.TLSLetsEncrypt, true, "new.test")
		} else {
			s.reset()
			s.tendCertificates(t.Context())
			s.wantOrders("the loop")
			_, err := s.applyCertified(t.Context(), renamed, quiet)
			wantError(t, err, rpc.CodeConflict, "the site keeps the name old.test")
			// So the name is free.
			other := staticSite(t, "other.test")
			other.Aliases = []ident.Domain{domain(t, "new.test")}
			s.apply(other)
			s.uses("refused later", spec, api.TLSLetsEncrypt, true, "old.test")
		}
		if there, _ := s.exists(namesPath(spec.Domain)); there {
			t.Error("the file for the challenges is still there")
		}
	}
}

// Without the certificate of the site, nginx would refuse every change of any site because of that file.
func TestADeletionTakesTheFileForANameAlong(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := leSite(t, "old.test")
	s.apply(spec)
	s.during = func() { panic("killed") }
	func() {
		defer func() { _ = recover() }()
		s.apply(called(t, spec, "new.test"))
	}()
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{namesPath(spec.Domain), markerPath(namesMarker(spec.Domain))} {
		if there, err := s.exists(path); err != nil || there {
			t.Errorf("%s is left: %v", path, err)
		}
	}
}

// Another site that wants the name does not have to wait until the loop has ordered for all others.
func TestTheLoopFirstEndsWhatAChangeOfANameHasLeft(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := leSite(t, "old.test")
	s.apply(spec)
	s.during = func() { panic("killed") }
	func() {
		defer func() { _ = recover() }()
		s.apply(called(t, spec, "new.test"))
	}()
	s.naming = ident.Domain{}
	s.during = func() {
		if there, _ := s.exists(namesPath(spec.Domain)); there {
			t.Error("the loop orders for another site first")
		}
	}
	late := leSite(t, "late.test")
	s.apply(late)
	s.records["late.test"] = ownAddress
	s.reset()
	s.tendCertificates(t.Context())
	s.wantOrders("the loop", "late.test")

	// Killed right before the file was written.
	if err := s.mark(namesMarker(spec.Domain), markApply); err != nil {
		t.Fatal(err)
	}
	s.during = nil
	s.tendCertificates(t.Context())
	if there, err := s.exists(markerPath(namesMarker(spec.Domain))); err != nil || there {
		t.Errorf("the marker is still there: %v", err)
	}
}

// The files of a site are written again during the order, as right after an update. The challenges go on.
func TestFilesAreRenewedWhileANameIsCertified(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	s.running[nginxService] = true
	spec := leSite(t, "old.test")
	s.apply(spec)
	s.during = func() {
		s.during = nil
		s.write(vhostPath(spec.Domain), "of the version before")
		if err := s.renewSite(t.Context(), spec.Domain); err != nil {
			t.Error(err)
		}
		if conf := s.read(vhostPath(spec.Domain)); !strings.Contains(conf, "server_name old.test;") {
			t.Errorf("the site was not renewed:\n%s", conf)
		}
		if there, _ := s.exists(namesPath(spec.Domain)); !there || !strings.Contains(s.read(namesPath(spec.Domain)), "server_name new.test;") {
			t.Error("nginx does not answer the challenges any more")
		}
	}
	renamed := called(t, spec, "new.test", "old.test")
	s.apply(renamed)
	s.uses("renewed meanwhile", renamed, api.TLSLetsEncrypt, true, "new.test", "old.test")
}

// The loop has waited for certbot while the certificate for the new name was ordered, and one of the present names can be had now. It
// must not order in its place before the site has that one.
func TestTheLoopLeavesASiteAloneThatGetsAName(t *testing.T) {
	for i := range 20 {
		s := newTLS(t)
		s.records["old.test"], s.records["www.old.test"], s.records["new.test"] = ownAddress, "", ownAddress
		spec := leSite(t, "old.test", "www.old.test")
		s.apply(spec)
		s.records["www.old.test"] = ownAddress
		s.time = s.time.Add(24 * time.Hour)
		s.reset()
		var loop sync.WaitGroup
		var release func()
		s.during = func() {
			s.during = nil
			loop.Go(func() {
				_, _, _ = s.certify(t.Context(), spec.Domain, byItself, issueLockWait, quiet) // it has looked before the change began
			})
			var err error
			if release, err = s.acquire(t.Context(), changeLock); err != nil { // for which the change has to wait then
				t.Error(err)
			}
			loop.Go(func() { time.Sleep(time.Duration(20+i) * time.Millisecond); release() })
		}
		renamed := called(t, spec, "new.test", "old.test")
		renamed.Aliases = nil
		s.apply(renamed)
		loop.Wait()
		s.wantOrders("both at once", "new.test old.test")
		s.uses("both at once", renamed, api.TLSLetsEncrypt, true, "new.test", "old.test")
		if s.beingNamed(spec.Domain) {
			t.Error("the loop would never look after this site again")
		}
	}
}

// The site has all that it needs, so its page has nothing to say about a name that it did not get.
func TestARefusedNameIsNoErrorOfTheCertificate(t *testing.T) {
	for what, during := range map[string]func(*tlsServer){
		"refused": func(s *tlsServer) { s.refuse = "  Domain: new.test\n  Type:   caa\n  Detail: x\n" },
		"a limit": func(s *tlsServer) { s.refuse = limitWordsOf(s.time.Add(48 * time.Hour)) },
		"killed":  func(*tlsServer) { panic("killed") },
	} {
		s := newTLS(t)
		s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
		spec := leSite(t, "old.test")
		s.apply(spec)
		s.during = func() { during(s) }
		func() {
			defer func() { _ = recover() }()
			if _, err := s.applyCertified(t.Context(), called(t, spec, "new.test"), quiet); err == nil {
				t.Errorf("%s: it has worked", what)
			}
		}()
		if state := s.tls(spec); state.Error != "" || len(state.Names) != 1 || !state.Names[0].Covered || state.Names[0].Problem != "" {
			t.Errorf("%s: %+v", what, state)
		}
	}
	// What is wrong with a name of its own stays.
	s := newTLS(t)
	s.records["old.test"], s.records["www.old.test"], s.records["new.test"] = ownAddress, ownAddress, ownAddress
	s.refuse = "  Domain: www.old.test\n  Type:   caa\n  Detail: x\n"
	spec := leSite(t, "old.test", "www.old.test")
	s.apply(spec)
	own := s.tls(spec).Error
	s.refuse = "  Domain: new.test\n  Type:   caa\n  Detail: x\n"
	if _, err := s.applyCertified(t.Context(), called(t, spec, "new.test"), quiet); err == nil || own == "" || s.tls(spec).Error != own {
		t.Errorf("%v: %q and before %q", err, s.tls(spec).Error, own)
	}
}

// What Let's Encrypt has said about its limits counts for the names that the site has kept, too.
func TestALimitDuringAChangeOfTheName(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["www.old.test"], s.records["new.test"] = ownAddress, "", ownAddress
	spec := leSite(t, "old.test", "www.old.test")
	s.apply(spec)
	s.records["www.old.test"] = ownAddress
	s.refuse = limitWordsOf(s.time.Add(48 * time.Hour))
	_, err := s.applyCertified(t.Context(), called(t, spec, "new.test", "old.test"), quiet)
	wantError(t, err, rpc.CodeConflict, "Let's Encrypt itself refuses this for now")
	s.reset()
	for range 8 {
		s.time = s.time.Add(5 * time.Hour)
		s.tendCertificates(t.Context())
	}
	s.wantOrders("before the time that Let's Encrypt has said")
	s.time, s.refuse = s.time.Add(9*time.Hour), ""
	s.tendCertificates(t.Context())
	s.wantOrders("after it", "old.test www.old.test")
}

func TestAnotherNameWithManyAliases(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := leSite(t, "old.test")
	for i := range api.MaxAliases {
		name := fmt.Sprintf("a%d.old.test", i)
		s.records[name] = ownAddress
		spec.Aliases = append(spec.Aliases, domain(t, name))
	}
	s.apply(spec)
	_, err := s.applyCertified(t.Context(), called(t, spec, "new.test", "old.test"), quiet)
	wantError(t, err, rpc.CodeInvalid, "at most 50 aliases and earlier names together, and this would be 51")
	s.apply(called(t, spec, "new.test"))
}

// Certificates go by the first name of a site and by the domain of the panel, so these are never the same, whatever the site is called.
func TestThePanelAndAFirstName(t *testing.T) {
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := leSite(t, "old.test")
	s.apply(spec)
	s.apply(called(t, spec, "new.test"))
	for name, want := range map[string]string{"old.test": "new.test, which had it first", "new.test": "new.test", "free.test": ""} {
		if owner, err := s.nameOwner(domain(t, name)); err != nil || owner != want {
			t.Errorf("the panel asks for %s: %q %v, want %q", name, owner, err, want)
		}
	}
	// The other way round, also for a site that a backup brings along.
	s.write(SetupPath, `{"Finished": true, "Domain": "panel.test"}`)
	hidden := called(t, leSite(t, "panel.test"), "other.test")
	for _, isNew := range []bool{false, true} {
		_, err := s.applyRequested(t.Context(), api.SiteApply{SiteSpec: hidden, New: isNew}, quiet)
		wantError(t, err, rpc.CodeConflict, "by its first name panel.test, which is the address of the panel")
	}
}

// Whatever is left of a creation that was cut off, nobody creates a site over the one that had the name first.
func TestANewSiteOverAnInterruptedOne(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.apply(called(t, spec, "b.test"))
	if err := s.mark("a.test", markApply); err != nil {
		t.Fatal(err)
	}
	_, err := s.applyRequested(t.Context(), api.SiteApply{SiteSpec: spec, New: true}, quiet)
	wantError(t, err, rpc.CodeConflict, "a.test was the first name of the site b.test")
}

// A command to copy never means the site that has the name by now.
func TestCommandsAboutASiteWhoseNameAnotherOneHas(t *testing.T) {
	s := newServer(t)
	a, b := staticSite(t, "shop.test"), staticSite(t, "new.shop.test")
	s.apply(a)
	s.apply(b)
	s.apply(called(t, a, "old.shop.test"))
	s.apply(called(t, b, "shop.test"))
	for _, tt := range []struct {
		site api.SiteSpec
		want string
	}{{a, "--site old.shop.test"}, {b, "--site shop.test"}} {
		if got := s.commandFor("backup list", tt.site.Domain); got != "sudo simple-panel backup list "+tt.want {
			t.Errorf("%s: %s", tt.site.Domain, got)
		}
	}
	if got := s.commandFor(deletesSite, a.Domain, "--without-backup"); got != "sudo simple-panel site delete old.shop.test --without-backup" {
		t.Error(got)
	}
	s.write(specPath(a.Domain), "{")
	if got := s.commandFor(deletesSite, a.Domain); got != "sudo simple-panel site delete --first-name shop.test" {
		t.Errorf("with damaged settings: %s", got)
	}
	if err := s.remove(specPath(a.Domain)); err != nil {
		t.Fatal(err)
	}
	if got := s.commandFor("backup restore", a.Domain, "", "--files"); got != "sudo simple-panel backup restore --first-name shop.test --files" {
		t.Errorf("after the deletion: %s", got)
	}
}

// No other place makes such a command, or it could mean another site.
func TestWhoPrintsCommandsAboutASite(t *testing.T) {
	written := regexp.MustCompile(`simple-panel (?:site delete|backup \w+ --(?:site|first-name)) (?:%|"|\w)`)
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if found := written.FindString(string(data)); found != "" {
			t.Errorf("%s: %q does not come from commandFor", path, found)
		}
	}
}

// Nothing of what a site runs stops or starts for another name.
func TestAnotherNameOfASiteThatWorks(t *testing.T) {
	s := newTLS(t)
	s.write("/proc/meminfo", "MemTotal: 2000000 kB\n")
	s.withRedisPackages()
	s.write("/etc/cron.d/.placeholder", "")
	s.running["cron.service"] = true
	if err := os.Symlink("/usr/share/zoneinfo/UTC", s.at("/etc/localtime")); err != nil {
		t.Fatal(err)
	}
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := phpSite(t, "old.test")
	spec.TLS.Mode = api.TLSLetsEncrypt
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 4, "@daily", "true", true))
	s.mustSetRedis(spec, []string{"main 64"})
	s.mustSetPrograms(spec, []string{"queue 1 php artisan queue:work"})
	s.reset()
	s.apply(called(t, spec, "new.test", "old.test"))
	for _, line := range s.lines() {
		if strings.Contains(line, "systemctl") && !strings.Contains(line, " show ") && !strings.Contains(line, "nginx") && !strings.HasSuffix(line, " daemon-reload") {
			t.Errorf("a change of the name does %s", line)
		}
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

// A site that is not here is said by the name that its backup knows. Another one can be called by its first name now.
func TestRestoreAllSaysWhatSitesWereCalled(t *testing.T) {
	s, r, _ := backupServer(t)
	other := staticSite(t, "new.test")
	s.apply(other)
	s.apply(called(t, other, "shop.test"))
	day := func(n int) time.Time { return s.now().AddDate(0, 0, -n) }
	gone := madeAt("shop.test", api.BackupBeforeDeletion, day(1))
	gone.tags = append(gone.tags, calledTag+"old.test")
	r.repos[localAddress].snapshots = []fakeSnapshot{madeAt("new.test", "", day(2)), gone, madeAt("plain.test", api.BackupBeforeDeletion, day(3))}
	var said []string
	_, _ = s.RestoreAll(t.Context(), "", func(line string) { said = append(said, line) })
	text := strings.Join(said, "\n")
	for _, want := range []string{"\nshop.test: is on this server already", "\nold.test (created as shop.test): stays away", "backup restore --first-name shop.test", "\nplain.test: stays away"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "\nshop.test: stays away") {
		t.Errorf("one name for two sites:\n%s", text)
	}
}

// If something goes wrong once the site has its new name, or if it had that already, the panel must not take the name back. It would
// bring the old one along with the next change, and another site could be promised the new one.
func TestAnErrorAfterTheSiteHasItsNewName(t *testing.T) {
	inForce := rpc.InForce(errors.New("x"))
	s := newTLS(t)
	s.records["old.test"], s.records["new.test"] = ownAddress, ownAddress
	spec := phpSite(t, "old.test")
	spec.TLS.Mode = api.TLSLetsEncrypt
	s.apply(spec)
	before := spec.AllNames()
	apply := func(what string, spec api.SiteSpec, says, name string, kept bool) {
		t.Helper()
		_, err := s.applyRequested(t.Context(), api.SiteApply{SiteSpec: spec, Existing: true, Before: &before}, quiet)
		if err == nil || !strings.Contains(err.Error(), says) || (reflect.TypeOf(err) == reflect.TypeOf(inForce)) != kept {
			t.Errorf("%s: %T %v, want %q, in force: %v", what, err, err, says, kept)
		}
		if now, err := s.loadSpec(specPath(spec.Domain)); err != nil || now.Name().String() != name {
			t.Errorf("%s: the server calls it %v, want %s, %v", what, now, name, err)
		}
	}
	renamed := called(t, spec, "new.test", "old.test")
	socket := statusUnit(spec.User.String()) + ".socket"
	delete(s.records, "new.test")
	apply("no certificate", renamed, "there is no certificate for new.test", "old.test", false)

	s.records["new.test"] = ownAddress
	s.write(statusSocketPath(spec.User.String()), "[Socket]\n") // or it would not be started again
	delete(s.enabled, socket)
	s.fail["enable sp-status-"] = "no"
	apply("after the change", renamed, "asks how it is, apply it again", "new.test", true)
	delete(s.fail, "enable sp-status-")

	// The panel has stopped meanwhile, so it does not know that the server has the new name, and then something else is refused.
	refused := renamed
	php := *renamed.PHP
	version, err := ident.ParsePHPVersion("8.1")
	if err != nil {
		t.Fatal(err)
	}
	php.Version = version
	refused.PHP = &php
	apply("another change", refused, "PHP 8.1", "new.test", true)
	apply("a third name", called(t, spec, "third.test", "old.test", "new.test"), "there is no certificate for third.test", "new.test", false)
	if _, err := s.applyRequested(t.Context(), api.SiteApply{SiteSpec: renamed, Existing: true, Before: &before}, quiet); err != nil {
		t.Errorf("again: %v", err)
	}
}
