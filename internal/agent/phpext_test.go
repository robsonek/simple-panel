package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

func phpExtension(t *testing.T, version, name string) api.PHPExtensionRef {
	t.Helper()
	extension, err := ident.ParsePHPExtension(name)
	if err != nil {
		t.Fatal(err)
	}
	return api.PHPExtensionRef{Version: phpVersion(t, version).Version, Extension: extension}
}

// extensionServer has PHP 8.3 with three sites whose PHP runs, one that is disabled, and one of
// another version.
func extensionServer(t *testing.T) (s *server, f *packages, restarted func() []string) {
	t.Helper()
	instantChecks(t)
	s = newServer(t)
	f = fakePackages(s)
	s.dpkg = dpkgStates(t, "8.3", nil) + dpkgStates(t, "8.5", nil)
	names := map[string]string{}
	for i, name := range []string{"c.test", "a.test", "b.test", "off.test", "other.test"} {
		spec := phpSite(t, name)
		spec.Enabled = name != "off.test"
		if name == "other.test" {
			spec.PHP.Version = phpVersion(t, "8.5").Version
		}
		s.apply(spec)
		unit := fpmUnit(spec.User.String()) + ".service"
		names[unit] = name
		if spec.Enabled {
			s.running[unit], s.pids[unit] = true, 100+i
		}
	}
	s.modules = "imagick"
	s.reset()
	return s, f, func() []string {
		var all []string
		for _, line := range s.lines() {
			if unit, ok := strings.CutPrefix(line, systemctl+" restart "); ok {
				all = append(all, names[unit])
			}
		}
		s.reset()
		return all
	}
}

func (s *server) addsExtension(ref api.PHPExtensionRef) (said string, err error) {
	s.t.Helper()
	_, err = s.addPHPExtension(s.t.Context(), ref, func(line string) { said += line + "\n" })
	return said, err
}

func TestAddAPHPExtension(t *testing.T) {
	s, f, restarted := extensionServer(t)
	imagick := phpExtension(t, "8.3", "imagick")
	var order []string
	s.before = func(line string) {
		if strings.Contains(line, "php-fpm8.3") || strings.Contains(line, " restart ") {
			order = append(order, line)
		}
	}
	said, err := s.addsExtension(imagick)
	if err != nil {
		t.Fatal(err)
	}
	// Alone: ImageMagick would run Ghostscript, which it recommends, for whatever a visitor uploads.
	if want := []string{"repository sury", "install alone php8.3-imagick"}; !slices.Equal(f.did, want) {
		t.Errorf("did %q", f.did)
	}
	if got := restarted(); !slices.Equal(got, []string{"a.test", "b.test", "c.test"}) {
		t.Errorf("restarted %q", got)
	}
	// PHP itself is asked first, and then each site is tested before its restart.
	if len(order) != 8 || !strings.HasSuffix(order[0], "-m") || !strings.Contains(order[1], "--test") {
		t.Errorf("order %q", order)
	}
	for i := 2; i+1 < len(order); i += 2 {
		if !strings.Contains(order[i], "--test") || !strings.Contains(order[i+1], " restart ") {
			t.Errorf("order %q", order)
		}
	}
	if !strings.Contains(said, "PHP 8.3 has the extension imagick now") {
		t.Errorf("said %s", said)
	}
	// Those that do not run have it once they start.
	s.running[fpmUnit(phpSite(t, "b.test").User.String())+".service"] = false
	s.pids[fpmUnit(phpSite(t, "b.test").User.String())+".service"] = 0
	if _, err := s.addsExtension(imagick); err != nil {
		t.Error(err)
	}
	if got := restarted(); !slices.Equal(got, []string{"a.test", "c.test"}) {
		t.Errorf("restarted %q", got)
	}
}

// PHP starts without an extension that it cannot load, and only says so.
func TestAnExtensionThatPHPDoesNotLoadGoesAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*server)
		want   string
	}{
		"not loaded":        {func(s *server) { s.modules = "gd" }, "PHP 8.3 does not load it"},
		"PHP does not run":  {func(s *server) { s.fail["php-fpm8.3 -m"] = "Segmentation fault" }, "Segmentation fault"},
		"PHP is not usable": {func(s *server) { s.fail["fpm-test.conf"] = "no such symbol" }, "no such symbol"},
	} {
		s, f, restarted := extensionServer(t)
		tt.change(s)
		_, err := s.addsExtension(phpExtension(t, "8.3", "imagick"))
		wantError(t, err, rpc.CodeFailed, tt.want)
		if err == nil || !strings.Contains(err.Error(), "was removed again") || !slices.Contains(f.did, "remove php8.3-imagick") {
			t.Errorf("%s: %v, did %q", name, err, f.did)
		}
		if got := restarted(); len(got) > 0 {
			t.Errorf("%s: restarted %q", name, got)
		}
		// One that was there already is not of this job.
		f.did, s.dpkg = nil, s.dpkg+"installed php8.3-imagick\n"
		if _, err := s.addsExtension(phpExtension(t, "8.3", "imagick")); err == nil || strings.Contains(err.Error(), "removed again") || slices.Contains(f.did, "remove php8.3-imagick") {
			t.Errorf("%s, there before: %v, did %q", name, err, f.did)
		}
	}
}

func TestSitesKeepRunningIfOneDoesNot(t *testing.T) {
	s, _, restarted := extensionServer(t)
	unit := func(name string) string { return fpmUnit(phpSite(t, name).User.String()) + ".service" }
	pool := poolPath(phpSite(t, "a.test").User.String())
	imagick := phpExtension(t, "8.3", "imagick")
	// A site can spoil its own test, which must not hold up the others.
	s.fail["--fpm-config "+pool] = "cannot open the log"
	_, err := s.addsExtension(imagick)
	wantError(t, err, rpc.CodeFailed, "PHP 8.3 has the extension imagick now, but not every site uses it yet")
	if err == nil || !strings.Contains(err.Error(), "a.test") || !strings.Contains(err.Error(), "cannot open the log") || strings.Contains(err.Error(), "b.test") {
		t.Errorf("%v", err)
	}
	if got := restarted(); !slices.Equal(got, []string{"b.test", "c.test"}) {
		t.Errorf("restarted %q", got)
	}
	delete(s.fail, "--fpm-config "+pool)
	// But one that does not come back is a sign for the others.
	s.fail["restart "+unit("a.test")] = "failed"
	_, err = s.addsExtension(imagick)
	wantError(t, err, rpc.CodeFailed, "b.test, c.test")
	if err == nil || !strings.Contains(err.Error(), "not restarted, because a.test did not come back") {
		t.Errorf("%v", err)
	}
	if got := restarted(); !slices.Equal(got, []string{"a.test"}) {
		t.Errorf("restarted %q", got)
	}
}

func TestRemoveAPHPExtension(t *testing.T) {
	s, f, restarted := extensionServer(t)
	s.dpkg += "installed php8.3-soap\n"
	soap := phpExtension(t, "8.3", "soap")
	remove := func() error { _, err := s.removePHPExtension(t.Context(), soap, quiet); return err }
	if err := remove(); err != nil || !slices.Equal(f.did, []string{"remove php8.3-soap"}) {
		t.Errorf("%v, did %q", err, f.did)
	}
	if got := restarted(); !slices.Equal(got, []string{"a.test", "b.test", "c.test"}) {
		t.Errorf("restarted %q", got)
	}
	for reason, want := range map[string]error{
		"apt would also remove this, which the job has not named: x": &apt.MoreRemovedError{Names: []string{"x"}},
		"apt would also install this: x 2":                           &apt.MoreNeededError{Updates: []apt.Update{{Name: "x", To: "2"}}},
	} {
		f.fail = fmt.Errorf("remove: %w", want)
		wantError(t, remove(), rpc.CodeConflict, reason)
	}
	f.fail = errors.New("broken")
	wantError(t, remove(), rpc.CodeFailed, "cannot remove the extension soap of PHP 8.3")
	if got := restarted(); len(got) > 0 {
		t.Errorf("restarted %q although it is still there", got)
	}
}

// Another package manager is at work. Nobody who changes a site waits for that.
func TestTheRemovalOfAnExtensionWaitsForApt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := extensionServer(t)
		tries := 0
		s.removePackages = func(ctx context.Context, _ apt.Runner, _ rpc.Progress, _ ...string) error {
			release, err := s.acquireWithin(ctx, changeLock, time.Millisecond)
			if err != nil {
				t.Errorf("changeLock is held: %v", err)
				return err
			}
			release()
			if tries++; tries < 3 {
				return apt.ErrLocked
			}
			return nil
		}
		if _, err := s.removePHPExtension(t.Context(), phpExtension(t, "8.3", "imagick"), quiet); err != nil || tries != 3 {
			t.Errorf("%v after %d tries", err, tries)
		}
		s.removePackages = func(context.Context, apt.Runner, rpc.Progress, ...string) error { return apt.ErrLocked }
		_, err := s.removePHPExtension(t.Context(), phpExtension(t, "8.3", "imagick"), quiet)
		wantError(t, err, rpc.CodeFailed, "cannot remove the extension imagick of PHP 8.3")
	})
}

func TestAnExtensionNeedsItsVersion(t *testing.T) {
	s, f, _ := extensionServer(t)
	refused := func(name, code, reason string, ref api.PHPExtensionRef) {
		t.Helper()
		f.did = nil
		_, add := s.addsExtension(ref)
		_, remove := s.removePHPExtension(t.Context(), ref, quiet)
		for _, err := range []error{add, remove} {
			wantError(t, err, code, reason)
		}
		if slices.ContainsFunc(f.did, func(l string) bool { return strings.HasPrefix(l, "install") || strings.HasPrefix(l, "remove") }) {
			t.Errorf("%s: did %q", name, f.did)
		}
	}
	imagick := phpExtension(t, "8.3", "imagick")
	refused("not installed", rpc.CodeConflict, "PHP 8.4 is not installed", phpExtension(t, "8.4", "imagick"))
	// apt would bring some other PHP for it.
	release, err := s.acquire(t.Context(), removalLock(imagick.Version))
	if err != nil {
		t.Fatal(err)
	}
	refused("being removed", rpc.CodeConflict, "is being removed", imagick)
	release()
	// Such as a restore in a terminal, which is another process.
	if release, err = s.acquire(t.Context(), extendingLock(phpVersion(t, "8.5").Version)); err != nil {
		t.Fatal(err)
	}
	refused("another one", rpc.CodeConflict, "Another extension of PHP 8.5 is being added or removed", phpExtension(t, "8.5", "gmp"))
	if err := s.delete(phpSite(t, "other.test")); err != nil {
		t.Fatal(err)
	}
	_, err = s.removePHP(t.Context(), phpVersion(t, "8.5"), quiet)
	wantError(t, err, rpc.CodeConflict, "An extension of PHP 8.5 is being added or removed")
	release()
	f.unmet = true
	refused("cut off", rpc.CodeConflict, "Finish the installation", imagick)
	f.unmet = false
	s.dpkg = dpkgStates(t, "8.3", map[string]string{"php8.3-gd": "unpacked"})
	refused("half installed", rpc.CodeConflict, "Repair", imagick)
}

func TestExtensionsAreCounted(t *testing.T) {
	s, _, _ := extensionServer(t)
	add := s.countedExtension(func(context.Context, api.PHPExtensionRef, rpc.Progress) (struct{}, error) { return struct{}{}, nil })
	for range maxPHP {
		if _, err := add(t.Context(), phpExtension(t, "8.3", "gmp"), quiet); err != nil {
			t.Fatal(err)
		}
	}
	_, err := add(t.Context(), phpExtension(t, "8.3", "gmp"), quiet)
	wantError(t, err, rpc.CodeConflict, "an extension of PHP was added or removed from the panel 20 times within the last hour")
}

// A new server has none of the extensions that somebody has added to the old one.
func TestARestoreBringsTheExtensionsOfASite(t *testing.T) {
	const packages = "installed php8.3-igbinary\ninstalled php8.3-readline\ninstalled php8.3-soap\ninstalled php8.3-pgsql\ninstalled php8.3-memcached\nconfig-files php8.3-gmp\ninstalled php8.5-ldap\n"
	prepare := func() (*server, *fakeRestic, *packagesOf) {
		t.Helper()
		s, r, _ := backupServer(t)
		f := fakePackages(s)
		s.modules = "soap\npgsql"
		s.dpkg = dpkgStates(t, "8.3", nil) + packages
		s.backUp(t)
		return s, r, &packagesOf{f}
	}
	restore := func(s *server) (said string) {
		t.Helper()
		if err := s.delete(phpSite(t, "a.test")); err != nil {
			t.Fatal(err)
		}
		s.dpkg = dpkgStates(t, "8.3", nil)
		if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, func(line string) { said += line + "\n" }); err != nil {
			t.Fatal(err)
		}
		return said
	}
	s, r, f := prepare()
	if record := r.repos[localAddress].snapshots[0].files["/site.json"]; !strings.Contains(strings.Join(strings.Fields(record), ""), `"Extensions":["memcached","pgsql","soap"]`) {
		t.Errorf("the record: %s", record)
	}
	said := restore(s)
	if got := f.installed(); !slices.Equal(got, []string{"php8.3-pgsql", "php8.3-soap"}) {
		t.Errorf("installed %q", got)
	}
	if !strings.Contains(said, "Warning: PHP 8.3 does not have this extension, which it had when the backup was made: memcached.") || !strings.Contains(said, "sudo apt install php8.3-memcached") {
		t.Errorf("said %s", said)
	}

	// Nobody has asked the other site.
	s, _, f = prepare()
	s.apply(phpSite(t, "b.test"))
	said = restore(s)
	if got := f.installed(); len(got) > 0 || !strings.Contains(said, "these extensions") || !strings.Contains(said, "memcached, pgsql, soap") || !strings.Contains(said, "page PHP") {
		t.Errorf("installed %q, said %s", got, said)
	}

	// The site is back without it.
	s, _, f = prepare()
	f.fail = errors.New("no network")
	if said = restore(s); !strings.Contains(said, "memcached, pgsql, soap") {
		t.Errorf("said %s", said)
	}

	// What is not a name is not from the panel.
	record := &siteRecord{Version: recordVersion, SiteRecord: api.SiteRecord{Spec: phpSite(t, "a.test"), CronJobs: []api.CronJob{}, SSHKeys: []api.SSHKey{}}}
	for name, good := range map[string]bool{
		"memcached": true, "x": true, "pdo-pgsql": true, "libvirt-php": true, "phalcon5": true,
		// For apt, a minus at the end means that the package goes.
		"common-": false, "mysql+": false, "gd.": false, "soap; reboot": false, "-o": false, "": false, "soap\n": false, "Soap": false,
	} {
		record.Extensions = []string{name}
		if err := s.checkRecord(record, domain(t, "a.test")); (err == nil) != good || err != nil && !strings.Contains(err.Error(), "extension") {
			t.Errorf("%q: %v", name, err)
		}
	}
	// A backup of a site without PHP, or without others, is as before: earlier versions read it.
	if data, err := json.Marshal(&siteRecord{SiteRecord: record.SiteRecord}); err != nil || strings.Contains(string(data), "Extensions") {
		t.Errorf("%s, %v", data, err)
	}
}

type packagesOf struct{ *packages }

func (f *packagesOf) installed() (names []string) {
	for _, line := range f.did {
		if name, ok := strings.CutPrefix(line, "install alone "); ok {
			names = append(names, name)
		}
	}
	return names
}

// The agent is stopped while dpkg is at work. dpkg ends, but PHP cannot be asked any more.
func TestAStoppedAgentJudgesNoExtension(t *testing.T) {
	for name, change := range map[string]func(*server, context.Context) error{
		"add": func(s *server, ctx context.Context) error {
			_, err := s.addPHPExtension(ctx, phpExtension(t, "8.3", "imagick"), quiet)
			return err
		},
		"remove": func(s *server, ctx context.Context) error {
			_, err := s.removePHPExtension(ctx, phpExtension(t, "8.3", "imagick"), quiet)
			return err
		},
	} {
		s, f, restarted := extensionServer(t)
		ctx, stop := context.WithCancel(t.Context())
		s.installMinimal = func(context.Context, apt.Runner, rpc.Progress, ...string) error { stop(); return nil }
		s.removePackages = func(_ context.Context, _ apt.Runner, _ rpc.Progress, pkgs ...string) error {
			f.did = append(f.did, "remove "+strings.Join(pkgs, " "))
			stop()
			return nil
		}
		s.hang = func(line string) bool { return strings.Contains(line, "php-fpm") } // it is killed
		if err := change(s, ctx); !errors.Is(err, context.Canceled) || isReported(err) {
			t.Errorf("%s: %v", name, err)
		}
		if name == "add" && len(f.did) > 1 || len(restarted()) > 0 {
			t.Errorf("%s: did %q", name, f.did)
		}
	}
}

// A deletion runs next to this.
func TestASiteThatIsGoneMeanwhileIsNoFailure(t *testing.T) {
	s, _, restarted := extensionServer(t)
	s.before = func(line string) {
		if !strings.Contains(line, " restart ") {
			return
		}
		s.before = nil
		if err := s.remove(specPath(domain(t, "b.test"))); err != nil {
			t.Error(err)
		}
		if err := s.mark("c.test", markDelete); err != nil {
			t.Error(err)
		}
	}
	if _, err := s.addsExtension(phpExtension(t, "8.3", "imagick")); err != nil {
		t.Error(err)
	}
	if got := restarted(); !slices.Equal(got, []string{"a.test"}) {
		t.Errorf("restarted %q", got)
	}
}

// Whatever holds the lock for half an hour is not waited for with every site anew.
func TestTheRestartsWaitOnlyOnceForTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, restarted := extensionServer(t)
		release, err := s.acquire(t.Context(), changeLock)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		began := time.Now()
		_, err = s.addsExtension(phpExtension(t, "8.3", "imagick"))
		wantError(t, err, rpc.CodeFailed, "a.test, b.test, c.test")
		if err == nil || !strings.Contains(err.Error(), "something else is changing this server") || time.Since(began) > operationWait+time.Minute {
			t.Errorf("%v after %s", err, time.Since(began))
		}
		if got := restarted(); len(got) > 0 {
			t.Errorf("restarted %q", got)
		}
	})
}

// After an interruption, some sites run without what the version has.
func TestTheListNamesSitesWithoutAnExtension(t *testing.T) {
	s, _, _ := extensionServer(t)
	s.dpkg += "installed php8.3-imagick\ninstalled php8.3-soap\n"
	unit := func(name string) string { return fpmUnit(phpSite(t, name).User.String()) + ".service" }
	const program, imagick, soap = "r-xp /usr/sbin/php-fpm8.3", "r-xp /usr/lib/php/20230831/imagick.so", "r-xp /usr/lib/php/20230831/soap.so"
	s.process(unit("a.test"), 201, program, imagick, soap)
	s.process(unit("b.test"), 202, program, soap)
	s.process(unit("c.test"), 203, program)
	s.running[unit("c.test")], s.pids[unit("c.test")] = false, 0 // it has them once it starts
	list := func() api.PHPList {
		t.Helper()
		list, err := s.listPHP(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	// Somebody has turned them off for all sites.
	if got := list(); len(got.Outdated) > 0 {
		t.Errorf("turned off: %v", got.Outdated)
	}
	s.write("/etc/php/8.3/fpm/conf.d/20-imagick.ini", "extension=imagick.so")
	s.write("/etc/php/8.3/fpm/conf.d/20-soap.ini", "extension=soap.so")
	if got := list(); len(got.Outdated) != 1 || !slices.Equal(got.Outdated["8.3"], []string{"b.test"}) {
		t.Errorf("%v", got.Outdated)
	}
	if got := list(); got.Ghostscript || !got.GhostscriptKnown {
		t.Error("there is no Ghostscript")
	}
	s.write("/usr/bin/gs", "")
	if got := list(); !got.Ghostscript || !got.GhostscriptKnown {
		t.Error("Ghostscript is there")
	}
	// An error is no answer.
	s.mustDo(errors.Join(os.RemoveAll(s.at("/usr/bin")), os.WriteFile(s.at("/usr/bin"), nil, 0o600)))
	if got := list(); got.GhostscriptKnown {
		t.Error("nobody knows whether Ghostscript is there")
	}
}

func TestAnExtensionHasToBeNamed(t *testing.T) {
	for _, op := range []string{api.OpPHPExtensionAdd, api.OpPHPExtensionRemove} {
		for req, missing := range map[string]string{`{"Version":"8.3"}`: "Extension is required", `{"Extension":"soap"}`: "Version is required"} {
			s, f, restarted := extensionServer(t)
			wantError(t, s.ask(op, req), rpc.CodeInvalid, missing)
			if len(f.did) > 0 || len(s.Calls()) > 0 || len(restarted()) > 0 {
				t.Errorf("%s %s: did %q", op, req, f.did)
			}
		}
	}
}

// A restore installs extensions without a question if no other site uses the version. That takes
// minutes, in which none may begin to use it.
func TestNoSiteTakesTheVersionThatARestorePrepares(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		fakePackages(s)
		s.modules = "soap"
		s.dpkg = dpkgStates(t, "8.3", nil) + dpkgStates(t, "8.5", nil) + "installed php8.3-soap\n"
		s.backUp(t)
		other := phpSite(t, "other.test")
		other.PHP.Version = phpVersion(t, "8.5").Version
		s.apply(other)
		if err := s.delete(phpSite(t, "a.test")); err != nil {
			t.Fatal(err)
		}
		s.dpkg = dpkgStates(t, "8.3", nil) + dpkgStates(t, "8.5", nil)
		apply := func(spec api.SiteSpec) error {
			_, err := s.applyCertified(t.Context(), spec, quiet)
			return err
		}
		switched := other
		php := *other.PHP
		php.Version = phpVersion(t, "8.3").Version
		switched.PHP = &php
		installs := 0
		s.installMinimal = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
			installs++
			for name, spec := range map[string]api.SiteSpec{"a new site": phpSite(t, "b.test"), "one with another version": switched} {
				err := apply(spec)
				wantError(t, err, rpc.CodeConflict, "PHP 8.3 is being prepared for a site that is being restored")
				if err == nil {
					t.Errorf("%s takes the version", name)
				}
			}
			_, err := s.removePHP(t.Context(), phpVersion(t, "8.3"), quiet)
			wantError(t, err, rpc.CodeConflict, "PHP 8.3")
			// Nobody else has to wait.
			if err := errors.Join(apply(other), apply(staticSite(t, "static.test"))); err != nil {
				t.Errorf("sites that have nothing to do with it: %v", err)
			}
			return nil
		}
		if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet); err != nil || installs != 1 {
			t.Fatalf("%v, %d installations", err, installs)
		}
		if sites, err := s.sitesUsing(phpVersion(t, "8.3").Version); err != nil || !slices.Equal(sites, []string{"a.test"}) {
			t.Errorf("sites %q, %v", sites, err)
		}
		if err := errors.Join(apply(phpSite(t, "b.test")), apply(switched)); err != nil {
			t.Errorf("afterwards: %v", err)
		}
	})
}

func TestARestoreLooksAgainForOtherSites(t *testing.T) {
	version := phpVersion(t, "8.3").Version
	type result struct {
		alone bool
		err   error
	}
	said := make(chan string, 10) // what those that wait say
	take := func(t *testing.T, s *server) (<-chan result, func()) {
		done, end := make(chan result, 1), make(chan struct{})
		go func() {
			ctx, release, err := s.takeVersion(t.Context(), version, func(line string) { said <- line })
			done <- result{ctx.Value(takesKey{}) == version, err}
			<-end
			release()
		}()
		return done, func() { close(end) }
	}
	free := func(t *testing.T, s *server) {
		t.Helper()
		synctest.Wait()
		if held, err := s.isHeld(restoringLock(version)); err != nil || held {
			t.Errorf("the lock stays: %v, %v", held, err)
		}
	}
	// A site whose creation has waited for changeLock gets it first.
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		release, err := s.acquire(t.Context(), changeLock)
		if err != nil {
			t.Fatal(err)
		}
		done, end := take(t, s)
		synctest.Wait()
		s.write(specPath(domain(t, "b.test")), `{"Domain":"b.test","User":"`+phpSite(t, "b.test").User.String()+`","PHP":{"Version":"8.3"}}`)
		release()
		if got := <-done; got.alone || got.err != nil {
			t.Errorf("%+v", got)
		}
		end()
		free(t, s)
	})
	// A second restore waits for the first one, and then sees its site.
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		first, endFirst := take(t, s)
		if got := <-first; !got.alone || got.err != nil {
			t.Fatalf("%+v", got)
		}
		before := len(said)
		second, endSecond := take(t, s)
		time.Sleep(time.Minute)
		if len(second) > 0 || len(said) == before {
			t.Errorf("the second one does not wait, or does not say so")
		}
		s.write(specPath(domain(t, "a.test")), `{"Domain":"a.test","User":"`+phpSite(t, "a.test").User.String()+`","PHP":{"Version":"8.3"}}`)
		endFirst()
		if got := <-second; got.alone || got.err != nil {
			t.Errorf("%+v", got)
		}
		endSecond()
		free(t, s)
	})
}

// Whatever the panel installs with a version is no extension that somebody has added.
func TestWhatThePanelInstallsComesWithPHP(t *testing.T) {
	for _, version := range ident.PHPVersions() {
		for _, name := range apt.PHPPackages(version) {
			if name = strings.TrimPrefix(name, "php"+version.String()+"-"); !slices.Contains(noExtensions, name) && !ident.ComesWithPHP(name) {
				t.Errorf("%s of PHP %s", name, version)
			}
		}
	}
}
