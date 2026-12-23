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
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	foreignKey = "1111111111111111111111111111111111111111"
	suryKey    = "15058500A0235D97F5D10063B188E2B695BD4743"
	suryNext   = "45BEA3E529112086C622F8A4B214EAC28059B8AC"
)

func keyring(r Repo) string { return filepath.Join(keyringDir, "simple-panel-"+r.Name+".gpg") }
func source(r Repo) string  { return filepath.Join(sourcesDir, "simple-panel-"+r.Name+".sources") }

// index makes apt's downloaded Release file of a repo appear.
func index(t *testing.T, name string) {
	writeFile(t, filepath.Join(listsDir, name+"_InRelease"), "")
}

const suryList = "packages.sury.org_php_dists_trixie"

// suryWorks sets up Sury as an earlier EnsureRepo would have left it.
func suryWorks(t *testing.T, key string) *system {
	s := newSystem(t)
	s.downloads[Sury.KeyURL] = "KEYS " + key
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
		t.Fatal(err)
	}
	index(t, suryList)
	s.fetched = nil
	return s
}

func TestRepoDefinitions(t *testing.T) {
	for _, tc := range []struct {
		repo                             Repo
		name, uri, key, origin, fprs, co string
	}{
		{Sury, "sury", "https://packages.sury.org/php/", "https://packages.sury.org/php/apt.gpg", "deb.sury.org", suryKey + " " + suryNext, "main"},
		{Nginx, "nginx", "https://nginx.org/packages/mainline/debian/", "https://nginx.org/keys/nginx_signing.key", "nginx", "8540A6F18833A80E9C1653A42FD21310B49F6B46", "nginx"},
		{MariaDB, "mariadb", "https://dlm.mariadb.com/repo/mariadb-server/12.3/repo/debian/", "https://mariadb.org/mariadb_release_signing_key.asc", "MariaDB", "177F4010FE56CA3336300305F1656F24C74CD1D8", "main"},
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
	if err := EnsureRepo(t.Context(), s.fake, Nginx); err != nil {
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
	if len(calls) != 1 {
		t.Fatalf("apt-get calls = %v, want one", calls)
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
			err := EnsureRepo(t.Context(), s.fake, Sury)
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
	s.downloads[Sury.KeyURL] = "KEYS " + foreignKey + " " + suryKey
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
		t.Fatal(err)
	}
	if got := read(t, keyring(Sury)); got != "KEYS "+suryKey {
		t.Errorf("keyring = %q, want only the pinned key", got)
	}
}

func TestEnsureRepoIsIdempotent(t *testing.T) {
	s := suryWorks(t, suryKey)
	before, err := os.Stat(source(Sury))
	if err != nil {
		t.Fatal(err)
	}
	runs := len(s.calls(aptGet))
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(source(Sury))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || len(s.calls(aptGet)) != runs || len(s.fetched) != 0 {
		t.Errorf("a second run changed something: %d apt-get calls, fetched %v", len(s.calls(aptGet))-runs, s.fetched)
	}
}

// Without the downloaded index apt would install Debian's package instead, so a
// run that was interrupted before the verification must repeat it.
func TestEnsureRepoVerifiesAgainWithoutIndex(t *testing.T) {
	s := suryWorks(t, suryKey)
	if err := os.Remove(filepath.Join(listsDir, suryList+"_InRelease")); err != nil {
		t.Fatal(err)
	}
	runs := len(s.calls(aptGet))
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
		t.Fatal(err)
	}
	if len(s.calls(aptGet)) != runs+1 {
		t.Error("the source was not verified")
	}
}

func TestEnsureRepoRenewsExpiringKey(t *testing.T) {
	s := suryWorks(t, suryKey+expiresIn(100))
	s.downloads[Sury.KeyURL] = "KEYS " + suryKey + " " + suryNext
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
		t.Fatal(err)
	}
	if got := read(t, keyring(Sury)); got != "KEYS "+suryKey+" "+suryNext {
		t.Errorf("keyring = %q", got)
	}
}

func TestEnsureRepoLeavesLastingKeyAlone(t *testing.T) {
	s := suryWorks(t, suryKey+expiresIn(200))
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
		t.Fatal(err)
	}
	if len(s.fetched) != 0 {
		t.Errorf("fetched %v", s.fetched)
	}
}

func TestEnsureRepoKeepsWorkingKeyring(t *testing.T) {
	for name, download := range map[string]string{"download fails": "", "mismatch": "KEYS " + foreignKey, "unusable": "KEYS " + suryNext} {
		t.Run(name, func(t *testing.T) {
			key := suryKey + expiresIn(100)
			s := suryWorks(t, key)
			installed := read(t, keyring(Sury))
			delete(s.downloads, Sury.KeyURL)
			if download != "" {
				s.downloads[Sury.KeyURL] = download
			}
			s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: GPG error") }
			if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
				t.Fatalf("a working repository must not fail: %v", err)
			}
			if !strings.Contains(s.log.String(), "level=WARN") {
				t.Errorf("the problem was not reported: %q", s.log.String())
			}
			if len(s.fetched) != 1 {
				t.Errorf("fetched %v", s.fetched)
			}
			if read(t, keyring(Sury)) != installed || read(t, source(Sury)) == "" {
				t.Error("the working keyring or source changed")
			}
		})
	}
}

func TestEnsureRepoFailsWithExpiredKey(t *testing.T) {
	s := suryWorks(t, suryKey+expiresIn(-1))
	delete(s.downloads, Sury.KeyURL)
	if err := EnsureRepo(t.Context(), s.fake, Sury); err == nil {
		t.Fatal("an expired key that cannot be replaced is not working")
	}
}

func TestEnsureRepoRemovesUnusableSource(t *testing.T) {
	s := newSystem(t)
	s.downloads[Sury.KeyURL] = "KEYS " + suryKey
	s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: The repository is not signed.") }
	err := EnsureRepo(t.Context(), s.fake, Sury)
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
	s := suryWorks(t, suryKey)
	writeFile(t, source(Sury), "old content\n")
	s.apt = func([]string) (sysrun.Result, error) { return exit(100, "E: no index") }
	if err := EnsureRepo(t.Context(), s.fake, Sury); err == nil {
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
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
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
	if err := EnsureRepo(t.Context(), s.fake, Sury); err != nil {
		t.Fatal(err)
	}
	if read(t, gpgPath) != "" || len(s.calls(dpkgQuery)) != 1 {
		t.Error("gnupg was not installed")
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
