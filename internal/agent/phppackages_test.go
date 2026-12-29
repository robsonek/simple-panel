package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
)

const changelogOf84 = "/usr/share/doc/php8.4-common/changelog.Debian.gz"

func zipped(t *testing.T, text string) string {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Of an installed version the server knows when its package was built, and of the others the repository, which is asked with the look
// for updates and only once about each package.
func TestTheDayOfEachPackageOfPHP(t *testing.T) {
	s := newUpdates(t)
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	old, late := time.Date(2026, 12, 27, 18, 10, 5, 0, time.UTC), time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	s.found = map[string]apt.Candidate{
		"php7.4-common": {Version: "1:7.4.33-44+debsuryorg13.1+1", File: "74"}, "php8.4-common": {Version: "8.4.29-2+debsuryorg13.1+1", File: "84"},
		"php8.6-common": {Version: "8.6.1-2+debsuryorg13.1+1", File: "86"},
	}
	s.built = map[string]time.Time{"74": old, "84": late}
	s.write("/usr/sbin/php-fpm8.4", "")
	s.dpkg = "installed php8.4-common 8.4.28-1+debsuryorg13.1+1\nconfig-files php8.3-common 8.3.1-1\n"
	changelog := "php8.4 (8.4.28-1+debsuryorg13.1+1) trixie; urgency=medium\n\n  * Build for trixie\n\n -- Somebody <a@example.com>  Fri, 20 Nov 2026 08:48:00 +0100\n\nphp8.4 (8.4.27-1) unstable; urgency=medium\n\n -- Somebody <a@example.com>  Fri, 23 Oct 2026 08:48:00 +0200\n"
	s.write(changelogOf84, zipped(t, changelog))
	list := func() map[string]api.PHPPackage {
		t.Helper()
		list, err := s.listPHP(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return list.Packages
	}
	built := time.Date(2026, 11, 20, 7, 48, 0, 0, time.UTC)
	same := func(what string, want map[string]api.PHPPackage) {
		t.Helper()
		if got := list(); !maps.EqualFunc(got, want, func(x, y api.PHPPackage) bool { return x.Version == y.Version && x.Built.Equal(y.Built) }) {
			t.Errorf("%s: %+v, want %+v", what, got, want)
		}
	}
	same("before the first look", map[string]api.PHPPackage{"8.4": {Version: "8.4.28", Built: built}})
	if len(s.askedAbout) > 0 {
		t.Errorf("a page has asked about %q", s.askedAbout)
	}

	look := func(want ...string) {
		t.Helper()
		s.askedAbout = nil
		if _, err := s.lookForUpdates(t.Context(), struct{}{}, quiet); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s.askedAbout, want) {
			t.Errorf("asked about %q, want %q", s.askedAbout, want)
		}
	}
	look("74", "84", "86")
	same("after it", map[string]api.PHPPackage{"7.4": {Version: "7.4.33", Built: old}, "8.4": {Version: "8.4.28", Built: built}, "8.6": {Version: "8.6.1"}})
	look("86") // which did not answer
	s.found["php7.4-common"] = apt.Candidate{Version: "1:7.4.33-45+debsuryorg13.1+1", File: "74b"}
	s.built["74b"], s.built["86"] = now.Add(time.Hour), time.Time{}
	look("74b", "86")
	same("a day that cannot be right", map[string]api.PHPPackage{"7.4": {Version: "7.4.33"}, "8.4": {Version: "8.4.28", Built: built}, "8.6": {Version: "8.6.1"}})

	for what, content := range map[string]string{"nothing in it": "", "no archive": changelog, "no entry": zipped(t, "x\n"), "another date": zipped(t, " -- Somebody <a@example.com>  yesterday\n")} {
		s.write(changelogOf84, content)
		if got := list()["8.4"]; got.Version != "8.4.28" || !got.Built.IsZero() {
			t.Errorf("%s: %+v", what, got)
		}
	}
	// Whoever has left the repository does not want it to be asked. What is known stays.
	s.altered["sury"], s.built["74b"] = "/etc/apt/sources.list.d/simple-panel-sury.sources", old
	s.found["php8.6-common"] = apt.Candidate{Version: "8.6.2-1+debsuryorg13.1+1", File: "862"}
	look()
	same("another repository", map[string]api.PHPPackage{"7.4": {Version: "7.4.33"}, "8.4": {Version: "8.4.28"}, "8.6": {Version: "8.6.2"}})
	delete(s.altered, "sury")
	// Somebody waits for an installation of updates, so that does not ask either.
	s.askedAbout = nil
	if _, err := s.install(updateA, "nginx"); err != nil || len(s.askedAbout) > 0 {
		t.Errorf("an installation has asked about %q, %v", s.askedAbout, err)
	}
	if err := s.changeUpdates(func(record *updatesRecord) { record.Tried = time.Time{} }); err != nil {
		t.Fatal(err)
	}
	if err := s.tendUpdates(t.Context()); err != nil || !slices.Equal(s.askedAbout, []string{"862"}) {
		t.Errorf("the look by itself has asked about %q, %v", s.askedAbout, err)
	}
	// Somebody has kept the repository, and takes this version from Debian: its file is not there.
	s.found["php8.6-common"] = apt.Candidate{Version: "8.6.2-1~deb13u1", File: "debian"}
	look()
	same("a version of Debian", map[string]api.PHPPackage{"7.4": {Version: "7.4.33"}, "8.4": {Version: "8.4.28"}, "8.6": {Version: "8.6.2"}})
	// Without the repository nothing is known of what can be installed.
	s.found = nil
	look()
	same("without the repository", map[string]api.PHPPackage{"8.4": {Version: "8.4.28"}})
}

// A repository that does not answer holds a look up once, and not once for each version.
func TestARepositoryThatDoesNotSayTheDays(t *testing.T) {
	s := newUpdates(t)
	s.found = map[string]apt.Candidate{"php7.4-common": {Version: "7.4.33-1+debsuryorg13.1+1", File: "74"}, "php8.2-common": {Version: "8.2.37-1+debsuryorg13.1+1", File: "82"}}
	synctest.Test(t, func(t *testing.T) {
		s.packages.built = func(ctx context.Context, _ apt.Candidate) (time.Time, error) {
			<-ctx.Done()
			return time.Time{}, ctx.Err()
		}
		began := time.Now()
		s.noteBuilds(t.Context())
		if took := time.Since(began); took != phpBuildsLimit {
			t.Errorf("it took %s", took)
		}
	})
	if record, err := s.loadUpdates(); err != nil || record.PHP["7.4"].Version != "7.4.33-1+debsuryorg13.1+1" || record.PHP["8.2"].Version != "8.2.37-1+debsuryorg13.1+1" {
		t.Errorf("%+v, %v", record.PHP, err)
	}
}
