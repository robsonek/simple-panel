package apt

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	foreignKey = "1111111111111111111111111111111111111111"
	suryKey    = "15058500A0235D97F5D10063B188E2B695BD4743"
	oldKey     = "2222222222222222222222222222222222222222"
	newKey     = "3333333333333333333333333333333333333333"
)

// rotating is a repository whose key is being replaced, so two are pinned.
var rotating = Repo{
	Name:         "test",
	URI:          "https://repo.invalid/debian/",
	Suite:        "trixie",
	Components:   []string{"main"},
	KeyURL:       "https://repo.invalid/key",
	Fingerprints: []string{oldKey, newKey},
	Origin:       "Test",
}

const rotatingList = "repo.invalid_debian_dists_trixie"

func preferences(r Repo) string { return filepath.Join(preferencesDir, "simple-panel-"+r.Name+".pref") }

func keyring(r Repo) string { return filepath.Join(keyringDir, "simple-panel-"+r.Name+".gpg") }
func source(r Repo) string  { return filepath.Join(sourcesDir, "simple-panel-"+r.Name+".sources") }

// index makes apt's downloaded Release file of a repo appear.
func index(t *testing.T, name string) {
	writeFile(t, filepath.Join(listsDir, name+"_InRelease"), "")
}

const suryList = "packages.sury.org_php_dists_trixie"

// works sets up a repository as an earlier EnsureRepo would have left it.
func works(t *testing.T, repo Repo, list, key string) *system {
	s := newSystem(t)
	s.downloads[repo.KeyURL] = "KEYS " + key
	if err := EnsureRepo(t.Context(), s.fake, repo, nil); err != nil {
		t.Fatal(err)
	}
	index(t, list)
	s.fetched = nil
	return s
}

// updates counts the runs of "apt-get update".
func (s *system) updates() int {
	n := 0
	for _, c := range s.calls(aptGet) {
		if slices.Contains(c.Args, "update") {
			n++
		}
	}
	return n
}

func TestRepoDefinitions(t *testing.T) {
	for _, tc := range []struct {
		repo                             Repo
		name, uri, key, origin, fprs, co string
	}{
		{Sury, "sury", "https://packages.sury.org/php/", "https://packages.sury.org/php/apt.gpg", "deb.sury.org", suryKey, "main"},
		{Nginx, "nginx", "https://nginx.org/packages/mainline/debian/", "https://nginx.org/keys/nginx_signing.key", "nginx", "8540A6F18833A80E9C1653A42FD21310B49F6B46", "nginx"},
		{MariaDB, "mariadb", "https://dlm.mariadb.com/repo/mariadb-server/12.3/repo/debian/", "https://mariadb.org/mariadb_release_signing_key.asc", "MariaDB", "177F4010FE56CA3336300305F1656F24C74CD1D8", "main"},
		{Redis, "redis", "https://packages.redis.io/deb/", "https://packages.redis.io/keys/deb", "packages.redis.io", "7D18B3118601AE8E7164060C1DAFBC586C45B649", "main"},
	} {
		r := tc.repo
		got := []string{r.Name, r.URI, r.KeyURL, r.Origin, strings.Join(r.Fingerprints, " "), strings.Join(r.Components, " "), r.Suite}
		want := []string{tc.name, tc.uri, tc.key, tc.origin, tc.fprs, tc.co, "trixie"}
		if !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", tc.name, got, want)
		}
	}
}

func TestEnsureRepoAddsSignedSource(t *testing.T) {
	s := newSystem(t)
	s.downloads[Nginx.KeyURL] = "KEYS " + Nginx.Fingerprints[0]
	if err := EnsureRepo(t.Context(), s.fake, Nginx, nil); err != nil {
		t.Fatal(err)
	}
	want := "# Managed by simple-panel; changes are overwritten.\n" +
		"Types: deb\n" +
		"URIs: https://nginx.org/packages/mainline/debian/\n" +
		"Suites: trixie\n" +
		"Components: nginx\n" +
		"Signed-By: " + keyring(Nginx) + "\n"
	if got := read(t, source(Nginx)); got != want {
		t.Errorf("source:\n%s\nwant:\n%s", got, want)
	}
	if got := read(t, keyring(Nginx)); got != "KEYS "+Nginx.Fingerprints[0] {
		t.Errorf("keyring = %q", got)
	}
	calls := s.calls(aptGet)
	if len(calls) != 2 || !slices.Contains(calls[1].Args, "indextargets") {
		t.Fatalf("apt-get calls = %v, want an update and a check of all sources", calls)
	}
	// Only this source, and the lists of the others stay.
	for _, arg := range []string{"update", "Dir::Etc::sourcelist=" + source(Nginx), "Dir::Etc::sourceparts=-",
		"APT::Get::List-Cleanup=0", "APT::Update::Error-Mode=any"} {
		if !slices.Contains(calls[0].Args, arg) {
			t.Errorf("apt-get %v lacks %s", calls[0].Args, arg)
		}
	}
	for _, c := range s.calls(gpgPath) {
		if !slices.Contains(c.Args, "--homedir") {
			t.Errorf("gpg without a private home: %v", c.Args)
		}
	}
}

func TestEnsureRepoRejectsForeignKey(t *testing.T) {
	for name, download := range map[string]string{"foreign": "KEYS " + foreignKey, "not a key": "<html>"} {
		t.Run(name, func(t *testing.T) {
			s := newSystem(t)
			s.downloads[Sury.KeyURL] = download
			err := EnsureRepo(t.Context(), s.fake, Sury, nil)
			if err == nil {
				t.Fatal("no error")
			}
			if name == "foreign" && !strings.Contains(err.Error(), foreignKey) {
				t.Errorf("the error does not name the key found: %v", err)
			}
			if read(t, source(Sury)) != "" || read(t, keyring(Sury)) != "" || len(s.calls(aptGet)) != 0 {
				t.Error("something was installed")
			}
		})
	}
}

func TestEnsureRepoKeepsOnlyPinnedKeys(t *testing.T) {
	s := newSystem(t)
	s.downloads[rotating.KeyURL] = "KEYS " + foreignKey + " " + oldKey
	if err := EnsureRepo(t.Context(), s.fake, rotating, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, keyring(rotating)); got != "KEYS "+oldKey {
		t.Errorf("keyring = %q, want only the pinned key", got)
	}
}

func TestEnsureRepoIsIdempotent(t *testing.T) {
	s := works(t, Sury, suryList, suryKey)
	before, err := os.Stat(source(Sury))
	if err != nil {
		t.Fatal(err)
	}
	runs, updates := len(s.calls(aptGet)), s.updates()
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(source(Sury))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || s.updates() != updates || len(s.fetched) != 0 {
		t.Errorf("a second run changed something: %d updates, fetched %v", s.updates()-updates, s.fetched)
	}
	if calls := s.calls(aptGet)[runs:]; len(calls) != 1 || !slices.Contains(calls[0].Args, "indextargets") {
		t.Errorf("apt-get calls = %v, want only the local check of all sources", calls)
	}
}

// Another file that configures the same repository with another keyring breaks
// every use of apt.
const conflict = "E: Conflicting values set for option Signed-By regarding source https://packages.sury.org/php/ trixie\n" +
	"E: The list of sources could not be read."

func TestEnsureRepoRefusesConflictingSource(t *testing.T) {
	s := newSystem(t)
	s.downloads[Sury.KeyURL] = "KEYS " + suryKey
	s.sources = func() string {
		if read(t, source(Sury)) == "" {
			return ""
		}
		return conflict
	}
	err := EnsureRepo(t.Context(), s.fake, Sury, nil)
	if err == nil || !strings.Contains(err.Error(), "Conflicting values") {
		t.Fatalf("error = %v", err)
	}
	if read(t, source(Sury)) != "" || read(t, keyring(Sury)) != "" {
		t.Error("the source or keyring is still there")
	}
}

func TestEnsureRepoNoticesLaterConflict(t *testing.T) {
	s := works(t, Sury, suryList, suryKey)
	updates := s.updates()
	s.sources = func() string { return conflict }
	err := EnsureRepo(t.Context(), s.fake, Sury, nil)
	if err == nil || !strings.Contains(err.Error(), "Conflicting values") {
		t.Fatalf("error = %v", err)
	}
	if s.updates() != updates || read(t, source(Sury)) == "" {
		t.Error("the unchanged source was updated or removed")
	}
}

func TestEnsureRepoReportsWaiting(t *testing.T) {
	s := newSystem(t)
	s.downloads[Sury.KeyURL] = "KEYS " + suryKey
	if err := os.Remove(gpgPath); err != nil {
		t.Fatal(err)
	}
	busy := map[string]bool{"install": true, "update Dir": true}
	s.apt = func(args []string) (sysrun.Result, error) {
		kind := step(args)
		if strings.Contains(strings.Join(args, " "), "Dir::Etc::sourcelist") {
			kind = "update Dir"
		}
		if busy[kind] {
			delete(busy, kind)
			return exit(100, locked)
		}
		if kind == "install" {
			writeFile(t, gpgPath, "")
		}
		return sysrun.Result{}, nil
	}
	var got messages
	if err := EnsureRepo(t.Context(), s.fake, Sury, got.add); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, m := range got {
		if m == waiting {
			count++
		}
	}
	if count != 1 || len(busy) != 0 {
		t.Errorf("%q reported %d times in %q", waiting, count, got)
	}
}

func TestEnsureRepoLimitsWhatAnUpstreamOffers(t *testing.T) {
	s := newSystem(t)
	for _, repo := range []Repo{Sury, Nginx, MariaDB} {
		s.downloads[repo.KeyURL] = "KEYS " + repo.Fingerprints[0]
		if err := EnsureRepo(t.Context(), s.fake, repo, nil); err != nil {
			t.Fatal(err)
		}
	}
	for repo, want := range map[*Repo][2]string{
		&Nginx:   {"nginx.org", "nginx*"},
		&MariaDB: {"dlm.mariadb.com", "mariadb-* libmariadb* libmysqlclient18 mysql-common galera-4* galera-arbitrator-4*"},
	} {
		content := "Explanation: Managed by simple-panel; changes are overwritten.\n" +
			"Package: *\nPin: origin " + want[0] + "\nPin-Priority: -1\n\n" +
			"Explanation: What this repository is for.\n" +
			"Package: " + want[1] + "\nPin: origin " + want[0] + "\nPin-Priority: 500\n"
		if got := read(t, preferences(*repo)); got != content {
			t.Errorf("%s:\n%s\nwant:\n%s", preferences(*repo), got, content)
		}
	}
	// Sury ships shared libraries under many names.
	if got := read(t, preferences(Sury)); got != "" {
		t.Errorf("Sury is restricted:\n%s", got)
	}
}

func TestEnsureRepoPreferencesBelongToTheSource(t *testing.T) {
	s := newSystem(t)
	s.downloads[Nginx.KeyURL] = "KEYS " + Nginx.Fingerprints[0]
	s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: no index") }
	if err := EnsureRepo(t.Context(), s.fake, Nginx, nil); err == nil {
		t.Fatal("no error")
	}
	if read(t, preferences(Nginx)) != "" || read(t, source(Nginx)) != "" {
		t.Error("the preferences or the source are still there")
	}

	s = works(t, Nginx, "nginx.org_packages_mainline_debian_dists_trixie", Nginx.Fingerprints[0])
	want := read(t, preferences(Nginx))
	if err := os.Remove(preferences(Nginx)); err != nil {
		t.Fatal(err)
	}
	if err := EnsureRepo(t.Context(), s.fake, Nginx, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, preferences(Nginx)) != want {
		t.Error("the preferences were not written again")
	}
}

func TestEnsureRepoRenewsExpiringKey(t *testing.T) {
	for name, expiry := range map[string]string{
		"primary key":    expiresIn(100),
		"signing subkey": expiresIn(400) + "+" + strings.TrimPrefix(expiresIn(100), "@"),
	} {
		t.Run(name, func(t *testing.T) {
			s := works(t, rotating, rotatingList, oldKey+expiry)
			s.downloads[rotating.KeyURL] = "KEYS " + oldKey + " " + newKey
			if err := EnsureRepo(t.Context(), s.fake, rotating, nil); err != nil {
				t.Fatal(err)
			}
			if got := read(t, keyring(rotating)); got != "KEYS "+oldKey+" "+newKey {
				t.Errorf("keyring = %q", got)
			}
		})
	}
}

// The caller warns before a key ends for which there is no other.
func TestRenewRepoSaysHowLongTheKeyWorks(t *testing.T) {
	for _, tt := range []struct {
		present, published string
		days               int // 0: long enough
	}{
		{expiresIn(20), expiresIn(20), 20},
		{expiresIn(20), expiresIn(90), 90},
		{expiresIn(20), expiresIn(400), 0},
		{expiresIn(20), "", 0},
		{expiresIn(300), expiresIn(300), 0},
	} {
		s := works(t, Sury, suryList, suryKey+tt.present)
		s.downloads[Sury.KeyURL] = "KEYS " + suryKey + tt.published
		key, err := RenewRepo(t.Context(), s.fake, Sury, nil)
		if err != nil {
			t.Fatal(err)
		}
		if key.Ends.IsZero() != (tt.days == 0) || tt.days > 0 && (key.Problem == "" || int(time.Until(key.Ends).Hours()+1)/24 != tt.days) {
			t.Errorf("%+v: %+v", tt, key)
		}
	}
}

func TestEnsureRepoLeavesLastingKeyAlone(t *testing.T) {
	s := works(t, Sury, suryList, suryKey+expiresIn(200))
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.fetched) != 0 {
		t.Errorf("fetched %v", s.fetched)
	}
}

func TestEnsureRepoKeepsWorkingKeyring(t *testing.T) {
	for name, download := range map[string]string{"download fails": "", "mismatch": "KEYS " + foreignKey, "unusable": "KEYS " + newKey} {
		t.Run(name, func(t *testing.T) {
			s := works(t, rotating, rotatingList, oldKey+expiresIn(100))
			installed := read(t, keyring(rotating))
			delete(s.downloads, rotating.KeyURL)
			if download != "" {
				s.downloads[rotating.KeyURL] = download
			}
			s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: GPG error") }
			key, err := RenewRepo(t.Context(), s.fake, rotating, nil)
			if err != nil {
				t.Fatalf("a working repository must not fail: %v", err)
			}
			if days := time.Until(key.Ends).Hours() / 24; days < 99 || days > 100 || key.Problem == "" {
				t.Errorf("%+v", key)
			}
			if !strings.Contains(s.log.String(), "level=WARN") {
				t.Errorf("the problem was not reported: %q", s.log.String())
			}
			if len(s.fetched) != 1 {
				t.Errorf("fetched %v", s.fetched)
			}
			if read(t, keyring(rotating)) != installed || read(t, source(rotating)) == "" {
				t.Error("the working keyring or source changed")
			}
		})
	}
}

func TestEnsureRepoFailsWithExpiredKey(t *testing.T) {
	s := works(t, Sury, suryList, suryKey+expiresIn(-1))
	delete(s.downloads, Sury.KeyURL)
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err == nil {
		t.Fatal("an expired key that cannot be replaced is not working")
	}
}

// The upstream may still offer the key that has expired. That nothing changed
// is then no reason to call the repository fine: apt has to say so.
func TestEnsureRepoVerifiesWithTheSameExpiredKey(t *testing.T) {
	s := works(t, Sury, suryList, suryKey+expiresIn(-1))
	updates := s.updates()
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err != nil || s.updates() != updates+1 {
		t.Errorf("error %v after %d updates, want one that decides", err, s.updates()-updates)
	}

	s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: EXPKEYSIG") }
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err == nil || !strings.Contains(err.Error(), "EXPKEYSIG") {
		t.Errorf("error = %v, want the reason apt gave", err)
	}
	if read(t, source(Sury)) == "" || read(t, keyring(Sury)) == "" {
		t.Error("the source or keyring is gone")
	}
}

func TestEnsureRepoRemovesUnusableSource(t *testing.T) {
	s := newSystem(t)
	s.downloads[Sury.KeyURL] = "KEYS " + suryKey
	s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: The repository is not signed.") }
	err := EnsureRepo(t.Context(), s.fake, Sury, nil)
	if err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Fatalf("error = %v, want the reason apt gave", err)
	}
	if read(t, source(Sury)) != "" || read(t, keyring(Sury)) != "" {
		t.Error("the source or keyring is still there")
	}
	if n := len(s.calls(aptGet)); n != indexAttempts {
		t.Errorf("%d attempts, want %d", n, indexAttempts)
	}
}

func TestEnsureRepoRestoresChangedSource(t *testing.T) {
	s := works(t, Sury, suryList, suryKey)
	writeFile(t, source(Sury), "old content\n")
	s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: no index") }
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err == nil {
		t.Fatal("no error")
	}
	if got := read(t, source(Sury)); got != "old content\n" {
		t.Errorf("source = %q", got)
	}
}

func TestEnsureRepoRetriesIndexAndLock(t *testing.T) {
	s := newSystem(t)
	s.downloads[Sury.KeyURL] = "KEYS " + suryKey
	outcomes := []string{"E: Could not get lock /var/lib/apt/lists/lock. It is held by process 7 (apt-get)", "E: Failed to fetch", ""}
	s.apt = func([]string) (sysrun.Result, error) {
		stderr := outcomes[0]
		outcomes = outcomes[1:]
		if stderr != "" {
			return exit(100, stderr)
		}
		return sysrun.Result{}, nil
	}
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 0 {
		t.Errorf("not tried often enough: %q left", outcomes)
	}
}

func TestEnsureRepoInstallsGnupg(t *testing.T) {
	s := newSystem(t)
	s.downloads[Sury.KeyURL] = "KEYS " + suryKey
	if err := os.Remove(gpgPath); err != nil {
		t.Fatal(err)
	}
	s.apt = func(args []string) (sysrun.Result, error) {
		if args[len(args)-1] == "gnupg" {
			writeFile(t, gpgPath, "")
		}
		return sysrun.Result{}, nil
	}
	if err := EnsureRepo(t.Context(), s.fake, Sury, nil); err != nil {
		t.Fatal(err)
	}
	// The package is installed before the source is added.
	calls := s.calls(aptGet)
	if want := []string{"update", "download", "plan", "install", "update", "indextargets"}; !slices.Equal(s.steps(), want) {
		t.Fatalf("steps = %v, want %v", s.steps(), want)
	}
	if args := calls[2].Args; args[len(args)-1] != "gnupg" {
		t.Errorf("apt-get %v does not install gnupg", args)
	}
}

// A package says at its beginning when it was built. No more than that is downloaded.
func TestBuilt(t *testing.T) {
	const start = "!<arch>\ndebian-binary   1798395005  0     0     100644  4         `\n2.0\n"
	content, asked, ranges := start, "", true
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path + " " + r.Header.Get("Range")
		if content == "" {
			http.NotFound(w, r)
			return
		}
		if !ranges {
			r.Header.Del("Range")
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content+strings.Repeat("x", 5000)))
	}))
	t.Cleanup(server.Close)
	old := fetchStart
	fetchStart = func(ctx context.Context, url string) ([]byte, error) {
		data, err := downloadStart(ctx, server.Client(), url, arHeader)
		if len(data) > arHeader {
			t.Errorf("%d bytes were read", len(data))
		}
		return data, err
	}
	t.Cleanup(func() { fetchStart = old })
	repo := Repo{URI: server.URL + "/php/"}
	const file = "pool/main/p/php7.4/php7.4-common_7.4.33-44+debsuryorg13.1+1_amd64.deb"
	for _, ranges = range []bool{true, false} { // some servers send all of it
		built, err := repo.Built(t.Context(), Candidate{File: file})
		if err != nil || !built.Equal(time.Date(2026, 12, 27, 18, 10, 5, 0, time.UTC)) || asked != "/php/"+file+" bytes=0-67" {
			t.Errorf("ranges %t: %v, %v, asked for %q", ranges, built, err, asked)
		}
	}
	for _, content = range []string{"", "<html>", strings.Replace(start, "1798395005", "yesterday ", 1), "!<arch>\n"} {
		if built, err := repo.Built(t.Context(), Candidate{File: file}); err == nil {
			t.Errorf("%q was taken for %v", content, built)
		}
	}
	// apt has the name from the signed list, so this is only for a list that is wrong.
	asked = ""
	for _, file := range []string{"../../other", "/../x"} {
		if _, err := repo.Built(t.Context(), Candidate{File: file}); err == nil || asked != "" {
			t.Errorf("%q: %v, asked for %q", file, err, asked)
		}
	}
}

func TestCandidates(t *testing.T) {
	const shown = `Package: php7.4-common
Source: php7.4
Version: 1:7.4.33-44+debsuryorg13.1+1
Description: documentation, examples and common module for PHP
 Version: this is no field
Filename: pool/main/p/php7.4/php7.4-common_7.4.33-44+debsuryorg13.1+1_amd64.deb

Package: php8.6-common
Version: 8.6.0~rc1-1+debsuryorg13.1+1
Filename: pool/main/p/php8.6/x.deb

Package: php8.5-common
Version: 8.5.14-2
`
	r := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path != aptCache || strings.Join(c.Args, " ") != "show --no-all-versions -- php7.4-common php8.0-common" {
			t.Errorf("ran %s %q", c.Path, c.Args)
		}
		return sysrun.Result{Stdout: shown}, nil
	}}
	found, err := Candidates(t.Context(), r, "php7.4-common", "php8.0-common")
	if err != nil || len(found) != 2 || !found["php7.4-common"].FromSury() || (Candidate{Version: "8.4.16-1~deb13u1"}).FromSury() || found["php7.4-common"].Upstream() != "7.4.33" || found["php8.6-common"].Upstream() != "8.6.0~rc1" ||
		found["php7.4-common"].File != "pool/main/p/php7.4/php7.4-common_7.4.33-44+debsuryorg13.1+1_amd64.deb" {
		t.Errorf("%+v, %v", found, err)
	}
	if _, err := Candidates(t.Context(), r, "--all-versions"); err == nil {
		t.Error("an option was taken for a name")
	}
}

func TestDownload(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("key"))
	}))
	defer plain.Close()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/key":
			w.Write([]byte("key"))
		case "/big":
			w.Write(make([]byte, maxKey+1))
		case "/redirect":
			http.Redirect(w, r, "/key", http.StatusFound)
		case "/downgrade":
			http.Redirect(w, r, plain.URL, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are expected
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = httpsOnly

	for _, path := range []string{"/key", "/redirect"} {
		if data, err := download(t.Context(), client, server.URL+path); err != nil || string(data) != "key" {
			t.Errorf("%s: %q, %v", path, data, err)
		}
	}
	for _, url := range []string{server.URL + "/big", server.URL + "/downgrade", server.URL + "/missing", plain.URL} {
		if data, err := download(t.Context(), client, url); err == nil {
			t.Errorf("%s: got %d bytes", url, len(data))
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := download(ctx, client, server.URL+"/key"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestKeyExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	const day = int64(86400)
	at := func(d int64) string { return strconv.FormatInt(now.Unix()+d*day, 10) }
	// caps is field 12, the key's own capabilities in lowercase (s = sign).
	pub := func(exp, caps string) string {
		return "pub:-:4096:1:AAAAAAAAAAAAAAAA:1552900000:" + exp + "::-:::" + caps + "::::::23::0:\n"
	}
	sub := func(validity, exp, caps string) string {
		return "sub:" + validity + ":4096:1:BBBBBBBBBBBBBBBB:1552900000:" + exp + ":::::" + caps + "::::::23:\n"
	}
	const never = 1 << 40
	for name, tc := range map[string]struct {
		colons string
		days   int64 // from now
	}{
		"no expiry anywhere":                 {pub("", "scESC") + sub("-", "", "e"), never},
		"primary expiry":                     {pub(at(400), "scESC") + sub("-", "", "e"), 400},
		"earlier live signing subkey wins":   {pub(at(400), "cSC") + sub("-", at(100), "s"), 100},
		"encryption subkey is irrelevant":    {pub(at(400), "scESC") + sub("-", at(10), "e"), 400},
		"expired subkey beside a live one":   {pub("", "cSC") + sub("e", at(-30), "s") + sub("-", at(300), "s"), 300},
		"expired subkey, primary signs":      {pub(at(400), "scESC") + sub("e", at(-30), "s"), 400},
		"sole signing subkey expired":        {pub("", "cC") + sub("e", at(-30), "s"), -30},
		"several expired, the latest counts": {pub("", "cC") + sub("e", at(-90), "s") + sub("e", at(-30), "s"), -30},
		"revoked signing subkey is ignored":  {pub(at(400), "scESC") + sub("r", at(50), "s"), 400},
		"expired primary is reported":        {pub(at(-5), "scESC"), -5},
		"unparsable expiry is ignored":       {pub("soon", "scESC"), never},
		"empty output":                       {"", never},
	} {
		got := keyExpiry(tc.colons, now)
		if tc.days == never {
			if !got.IsZero() {
				t.Errorf("%s: %v, want never", name, got)
			}
		} else if want := now.Unix() + tc.days*day; got.Unix() != want {
			t.Errorf("%s: %+d days, want %+d", name, (got.Unix()-now.Unix())/day, tc.days)
		}
	}
}
