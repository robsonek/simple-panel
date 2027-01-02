// Package apt adds the upstream package repositories the panel uses, with
// pinned signing keys, installs packages and configures which repositories
// unattended-upgrades may use. Everything here runs as root.
package apt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Repo is a third-party package repository whose signing keys are pinned.
type Repo struct {
	Name       string // names the keyring and source files
	Program    string // what comes from it, for people. Only those in Wanted have it
	URI        string // ends in a slash
	Suite      string // the codename, as in the Release file
	Components []string
	KeyURL     string
	// Fingerprints are the primary keys that may sign the repository, in full.
	// Any other key in the downloaded file is dropped.
	Fingerprints []string
	// Origin is the Origin field of the signed Release file.
	Origin string
	// Packages, if set, are the names and globs of the only packages apt may take
	// from the repository. Empty leaves it unrestricted.
	Packages []string
	// Version, if set, is a glob for the only versions of Packages that apt may take, wherever they
	// come from. It is for a repository that has all lines of a program, each of which apt would
	// otherwise go to by itself.
	Version string
	// Unversioned are Python regular expressions for the packages that follow the
	// repository's newest version. unattended-upgrades must leave them alone:
	// upgrading one would install a second version beside the running one.
	Unversioned []string
}

// MariaDBLine is the line of versions of MariaDB, which has a repository of its own.
const MariaDBLine = "12.3"

// The upstream repositories, for Debian 13.
var (
	// Sury is not restricted to a list of packages: it also ships newer shared
	// libraries under many names, which its PHP packages need.
	Sury = Repo{
		Name:         "sury",
		URI:          "https://packages.sury.org/php/",
		Suite:        "trixie",
		Components:   []string{"main"},
		KeyURL:       "https://packages.sury.org/php/apt.gpg",
		Fingerprints: []string{"15058500A0235D97F5D10063B188E2B695BD4743"},
		Origin:       "deb.sury.org",
		Unversioned:  []string{`php(?![0-9])(?!.*common)(-.+)?$`, `libapache2-mod-php$`, `libphp-embed$`},
	}
	Nginx = Repo{
		Name:         "nginx",
		URI:          "https://nginx.org/packages/mainline/debian/",
		Suite:        "trixie",
		Components:   []string{"nginx"},
		KeyURL:       "https://nginx.org/keys/nginx_signing.key",
		Fingerprints: []string{"8540A6F18833A80E9C1653A42FD21310B49F6B46"},
		Origin:       "nginx",
		Packages:     []string{"nginx*"},
	}
	MariaDB = Repo{
		Name:       "mariadb",
		Program:    "MariaDB",
		URI:        "https://dlm.mariadb.com/repo/mariadb-server/" + MariaDBLine + "/repo/debian/",
		Suite:      "trixie",
		Components: []string{"main"},
		KeyURL:     "https://mariadb.org/mariadb_release_signing_key.asc",
		// The file holds further keys, which are not accepted until pinned here.
		Fingerprints: []string{"177F4010FE56CA3336300305F1656F24C74CD1D8"},
		Origin:       "MariaDB",
		// The server, its client libraries, mysql-common and Galera.
		Packages: []string{"mariadb-*", "libmariadb*", "libmysqlclient18", "mysql-common", "galera-4*", "galera-arbitrator-4*"},
	}
)

const (
	// renewBefore is how long before its expiry a key is downloaded again.
	renewBefore = 180 * 24 * time.Hour

	maxKey       = 1 << 20 // bytes in a downloaded key file
	fetchTimeout = 30 * time.Second

	// indexAttempts is how often a source is tried before it is given up,
	// because mirrors fail now and then.
	indexAttempts = 3
)

// Replaced by tests.
var (
	preferencesDir = "/etc/apt/preferences.d"

	keyringDir = "/usr/share/keyrings"
	sourcesDir = "/etc/apt/sources.list.d"
	listsDir   = "/var/lib/apt/lists"
	gpgPath    = "/usr/bin/gpg"
	indexDelay = 3 * time.Second
	fetch      = func(ctx context.Context, url string) ([]byte, error) {
		return download(ctx, &http.Client{CheckRedirect: httpsOnly}, url)
	}
)

func (r Repo) keyringPath() string {
	return filepath.Join(keyringDir, "simple-panel-"+r.Name+".gpg")
}

func (r Repo) sourcePath() string {
	return filepath.Join(sourcesDir, "simple-panel-"+r.Name+".sources")
}

func (r Repo) preferencesPath() string {
	return filepath.Join(preferencesDir, "simple-panel-"+r.Name+".pref")
}

// Files are those by which a server has the repository, or something of it.
func (r Repo) Files() []string { return []string{r.sourcePath(), r.preferencesPath()} }

// preferences is the apt_preferences file that keeps the repository to its
// Packages, or nil if it has none. A record that names packages wins over the
// one for "*"; at -1 a version is never installed.
//
// With a Version, the packages of the same names that Debian has are never installed. Otherwise apt
// would take those without a word as soon as this repository does not work.
func (r Repo) preferences() []byte {
	if len(r.Packages) == 0 {
		return nil
	}
	packages, pin := strings.Join(r.Packages, " "), "origin "+r.Host()
	if r.Version != "" {
		pin = "version " + r.Version
	}
	data := fmt.Appendf(nil, "Explanation: Managed by simple-panel; changes are overwritten.\n"+
		"Package: *\nPin: origin %s\nPin-Priority: -1\n\n"+
		"Explanation: What this repository is for.\n"+
		"Package: %s\nPin: %s\nPin-Priority: 500\n",
		r.Host(), packages, pin)
	if r.Version != "" {
		data = fmt.Appendf(data, "\nExplanation: Never those of Debian in their place.\n"+
			"Package: %s\nPin: release o=Debian\nPin-Priority: -1\n", packages)
	}
	return data
}

// source is the deb822 source file of the repository.
func (r Repo) source() []byte {
	return fmt.Appendf(nil, "# Managed by simple-panel; changes are overwritten.\n"+
		"Types: deb\nURIs: %s\nSuites: %s\nComponents: %s\nSigned-By: %s\n",
		r.URI, r.Suite, strings.Join(r.Components, " "), r.keyringPath())
}

// Host is that of the repository, as apt records it for a Release file.
func (r Repo) Host() string {
	u, err := url.Parse(r.URI)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// indexed reports whether apt has a downloaded Release file of the repository,
// which it keeps only after checking the signature.
func (r Repo) indexed() bool {
	_, err := r.releaseFile()
	return err == nil
}

// EnsureRepo adds repo to apt, or brings it up to date: the keyring holds the
// pinned keys that the repository publishes and nothing else, the source is
// signed by that keyring and the preferences restrict what it offers. If nothing
// needs to change it writes nothing. It waits up to ten minutes for other
// package operations; p may be nil.
//
// A changed source is updated on its own to prove that it works, and apt must
// still be able to read all its sources together. If not, the previous files are
// put back, which removes a new source again.
//
// A key that expires within 180 days is downloaded again. If that does not give
// a working repository, the present keyring stays and only a warning is logged.
func EnsureRepo(ctx context.Context, r Runner, repo Repo, p rpc.Progress) error {
	_, err := RenewRepo(ctx, r, repo, p)
	return err
}

// Key says how long the key of a repository works, for one that ends within 180 days.
type Key struct {
	Ends    time.Time // zero if it works for longer
	Problem string    // why there is no newer one
}

// RenewRepo is EnsureRepo for a caller who warns before a key ends.
func RenewRepo(ctx context.Context, r Runner, repo Repo, p rpc.Progress) (Key, error) {
	key, err := ensureRepo(ctx, r, repo, newWaiter(p))
	if err != nil {
		return key, fmt.Errorf("repository %s: %w", repo.Name, err)
	}
	return key, nil
}

// ErrForeignKey means that a repository publishes other keys than those that this version of the panel
// accepts for it.
var ErrForeignKey = errors.New("the repository is signed with an unknown key")

// RemoveRepo undoes EnsureRepo for a repository that was not there before. The source goes first: it
// must never be active without its preferences.
func RemoveRepo(repo Repo) error {
	for _, path := range []string{repo.sourcePath(), repo.preferencesPath(), repo.keyringPath()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// OtherCandidateError means that apt would install something else than what a repository is for.
type OtherCandidateError struct {
	Package, Version string // Version is empty if apt has none at all
}

func (e *OtherCandidateError) Error() string {
	if e.Version == "" {
		return "apt has no version of " + e.Package + " that may be installed"
	}
	return "apt would install " + e.Package + " " + e.Version + ", which is another one"
}

// CheckCandidates returns an OtherCandidateError unless apt would take each of these packages from the
// repository, and in its Version if it has one. A repository that does not work is no error for apt: it
// then takes packages of the same names from elsewhere.
func CheckCandidates(ctx context.Context, r sysrun.Runner, repo Repo, pkgs ...string) error {
	if err := checkPackageNames(pkgs); err != nil {
		return err
	}
	res, err := r.Run(ctx, sysrun.Cmd{Path: aptCache, Args: append([]string{"policy", "--"}, pkgs...)})
	if err != nil {
		return fmt.Errorf("ask apt where packages come from: %w", withStderr(err))
	}
	candidates, from := parseCandidates(res.Stdout), parsePolicy(res.Stdout)
	for _, name := range pkgs {
		version := candidates[name]
		ours := slices.ContainsFunc(from[name][version], func(source string) bool {
			uri, _, _ := strings.Cut(source, " ")
			return strings.TrimSuffix(uri, "/") == strings.TrimSuffix(repo.URI, "/")
		})
		if !ours || repo.Version != "" && !glob(repo.Version).MatchString(version) {
			return &OtherCandidateError{name, version}
		}
	}
	return nil
}

// parseCandidates reads the output of "apt-cache policy" and returns the version of each package that apt
// would install. Those without any are left out.
func parseCandidates(out string) map[string]string {
	candidates, name := map[string]string{}, ""
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\n")
		if line != "" && line[0] != ' ' {
			name = strings.TrimSuffix(line, ":")
		} else if version, ok := strings.CutPrefix(line, "  Candidate: "); ok && packageVersion.MatchString(version) {
			candidates[name] = version
		}
	}
	return candidates
}

// file is a file of a repository as it is and as it should be; nil is none.
type file struct {
	path      string
	old, want []byte
	hidden    bool // not everybody can read it. apt checks signatures as a user of its own
}

func (f file) changed() bool { return !bytes.Equal(f.old, f.want) || f.hidden }

func ensureRepo(ctx context.Context, r Runner, repo Repo, w *waiter) (key Key, err error) {
	if _, err := os.Stat(gpgPath); errors.Is(err, fs.ErrNotExist) {
		if err := w.install(ctx, r, []string{"gnupg"}); err != nil {
			return key, err
		}
	} else if err != nil {
		return key, err
	}
	gpg, err := newGPG(r)
	if err != nil {
		return key, err
	}
	defer gpg.close()

	ring := file{path: repo.keyringPath()}
	preferences := file{path: repo.preferencesPath(), want: repo.preferences()}
	source := file{path: repo.sourcePath(), want: repo.source()}
	for _, f := range []*file{&ring, &preferences, &source} {
		if f.old, err = readOptional(f.path); err != nil {
			return key, err
		}
		if info, err := os.Stat(f.path); err == nil {
			f.hidden = info.Mode().Perm()&0o444 != 0o444
		}
	}
	// usable: the installed keyring is one of ours and apt can still verify with
	// it. due: it should be replaced.
	usable, due := false, true
	if ring.old != nil {
		keys, expires, err := gpg.keys(ctx, ring.old)
		if err != nil && ctx.Err() != nil {
			return key, ctx.Err()
		}
		if err == nil && onlyPinned(keys, repo) {
			usable = expires.IsZero() || time.Until(expires) > 0
			if due = !expires.IsZero() && time.Until(expires) < renewBefore; due {
				key.Ends = expires
			}
		}
	}

	ring.want = ring.old
	if due {
		fresh, err := gpg.fetchKeyring(ctx, repo)
		switch {
		case err == nil:
			ring.want = fresh
			key.Problem = "the repository has not published a newer one"
		case ctx.Err() != nil:
			return key, ctx.Err()
		case !usable:
			return key, err
		default:
			key.Problem = shorten(err.Error())
			slog.Warn("keeping the present repository key, which expires soon", "repository", repo.Name, "error", err)
		}
	}

	configChanged := preferences.changed() || source.changed()
	indexed := repo.indexed()
	// With a key that has expired, only a download tells whether apt still works.
	if usable && !ring.changed() && !configChanged && indexed {
		return key, checkSources(ctx, r)
	}

	var txn sysrun.Txn
	// The source comes last: it must never be active without its preferences.
	err = func() error {
		for _, f := range []file{ring, preferences, source} {
			var err error
			switch {
			case !f.changed():
			case f.want == nil:
				err = txn.Remove(f.path)
			default:
				err = txn.Write(f.path, f.want, 0o644)
			}
			if err != nil {
				return err
			}
		}
		return verify(ctx, w, r, repo)
	}()
	unverified := err != nil
	if err == nil {
		if err = checkSources(ctx, r); err == nil {
			if ring.changed() {
				_, expires, err := gpg.keys(ctx, ring.want)
				if key.Ends = expires; err != nil || expires.IsZero() || time.Until(expires) >= renewBefore {
					key = Key{}
				}
			}
			return key, nil
		}
	}
	if rollback := txn.Rollback(); rollback != nil {
		return key, errors.Join(err, rollback)
	}
	// Only the key was renewed, so what worked before works again.
	if unverified && usable && !configChanged && indexed && ctx.Err() == nil {
		slog.Warn("keeping the present repository key: the new one does not work", "repository", repo.Name, "error", err)
		key.Problem = shorten("the new one does not work: " + err.Error())
		return key, checkSources(ctx, r)
	}
	return key, err
}

// verify downloads the index of this one source. A plain "apt-get update" exits
// with 0 even if a source fails, and apt would then silently install Debian's
// packages instead of the upstream ones.
func verify(ctx context.Context, w *waiter, r sysrun.Runner, repo Repo) error {
	for attempt := 1; ; attempt++ {
		_, err := w.aptGet(ctx, ctx, r, nil, "update",
			"-o", "Dir::Etc::sourcelist="+repo.sourcePath(),
			"-o", "Dir::Etc::sourceparts=-",
			// Without this apt drops the lists of all the other sources.
			"-o", "APT::Get::List-Cleanup=0",
			"-o", "APT::Update::Error-Mode=any")
		if err == nil || ctx.Err() != nil || attempt >= indexAttempts {
			return err
		}
		if err := sleep(ctx, indexDelay); err != nil {
			return err
		}
	}
}

// checkSources makes apt read all its sources together, as every later run will.
// A second file that configures the same repository with another keyring only
// shows up here, and it stops apt altogether. Nothing is downloaded.
func checkSources(ctx context.Context, r sysrun.Runner) error {
	_, err := r.Run(ctx, sysrun.Cmd{Path: aptGet, Args: []string{"indextargets"}, Stdout: io.Discard})
	if err != nil {
		return fmt.Errorf("apt cannot use its sources together: %w", withStderr(err))
	}
	return nil
}

// readOptional returns the content of a file, or nil if there is none.
func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// httpsOnly is the redirect policy of the key download.
func httpsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing a redirect to %s", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

// download returns a small file from an HTTPS server. The client must have
// httpsOnly as its redirect policy.
func download(ctx context.Context, client *http.Client, address string) ([]byte, error) {
	data, err := downloadStart(ctx, client, address, maxKey+1)
	if err == nil && len(data) > maxKey {
		return nil, fmt.Errorf("download %s: larger than %d bytes", address, maxKey)
	}
	return data, err
}

// downloadStart returns no more than the first bytes of a file.
func downloadStart(ctx context.Context, client *http.Client, address string, most int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "https" {
		return nil, fmt.Errorf("%s is not an HTTPS address", address)
	}
	if most <= maxKey { // somebody wants a part. A server that knows no ranges sends all of it, which nobody reads
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", most-1))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("download %s: %s", address, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, most))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", address, err)
	}
	return data, nil
}

// gpg runs GnuPG in a private home directory, so that it neither reads nor
// changes anything of root's.
type gpg struct {
	r    sysrun.Runner
	home string
}

func newGPG(r sysrun.Runner) (gpg, error) {
	home, err := os.MkdirTemp("", "simple-panel-gpg-")
	return gpg{r, home}, err
}

func (g gpg) close() { _ = os.RemoveAll(g.home) } // it only has public keys

// run returns what gpg wrote to stdout.
func (g gpg) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := sysrun.Cmd{
		Path: gpgPath,
		// Nothing here needs a secret key, so no agent is to be left running.
		Args: append([]string{"--homedir", g.home, "--batch", "--no-tty", "--no-options", "--no-autostart"}, args...),
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	res, err := g.r.Run(ctx, cmd)
	if err != nil {
		return nil, withStderr(err)
	}
	return []byte(res.Stdout), nil
}

// keys lists the primary keys in an armoured or binary key file, and returns
// their keyExpiry.
func (g gpg) keys(ctx context.Context, data []byte) (fingerprints []string, expires time.Time, err error) {
	out, err := g.run(ctx, data, "--show-keys", "--with-colons")
	if err != nil {
		return nil, time.Time{}, err
	}
	// A "pub" line is followed by the "fpr" line of the same key; further "fpr"
	// lines belong to subkeys.
	primary := false
	for line := range strings.Lines(string(out)) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), ":")
		if primary && f[0] == "fpr" && len(f) > 9 {
			fingerprints = append(fingerprints, f[9])
		}
		primary = f[0] == "pub"
	}
	return fingerprints, keyExpiry(string(out), time.Now()), nil
}

// fetchKeyring downloads the key file of repo and returns a binary keyring with
// those of its keys that are pinned.
func (g gpg) fetchKeyring(ctx context.Context, repo Repo) ([]byte, error) {
	data, err := fetch(ctx, repo.KeyURL)
	if err != nil {
		return nil, fmt.Errorf("download the signing key: %w", err)
	}
	found, _, err := g.keys(ctx, data)
	if err != nil {
		return nil, fmt.Errorf("read the key file from %s: %w", repo.KeyURL, err)
	}
	var pinned []string
	for _, fingerprint := range found {
		if slices.Contains(repo.Fingerprints, fingerprint) {
			pinned = append(pinned, fingerprint)
		}
	}
	if len(pinned) == 0 {
		return nil, fmt.Errorf("%w: %s has no key with a pinned fingerprint; it has %q", ErrForeignKey, repo.KeyURL, found)
	}
	if _, err := g.run(ctx, data, "--import"); err != nil {
		return nil, fmt.Errorf("import the signing key: %w", err)
	}
	ring, err := g.run(ctx, nil, append([]string{"--export"}, pinned...)...)
	if err != nil {
		return nil, fmt.Errorf("export the signing key: %w", err)
	}
	// gpg also selects a key by the fingerprint of a subkey, so what is about to
	// be trusted is checked once more.
	exported, _, err := g.keys(ctx, ring)
	if err != nil || !onlyPinned(exported, repo) {
		return nil, fmt.Errorf("the keys exported from %s are not the pinned ones", repo.KeyURL)
	}
	return ring, nil
}

// onlyPinned reports whether there is a key and all of them are pinned.
func onlyPinned(fingerprints []string, repo Repo) bool {
	return len(fingerprints) > 0 && !slices.ContainsFunc(fingerprints, func(f string) bool {
		return !slices.Contains(repo.Fingerprints, f)
	})
}

// keyExpiry returns the expiry that decides whether apt can still verify with
// the keys in "gpg --show-keys --with-colons" output at now; zero if nothing
// relevant expires.
//
// Relevant are the primary keys and the subkeys that can sign and are not
// revoked (field 12 holds a key's own capabilities in lowercase; apt does not
// care about an encryption subkey). Field 7 is the expiry in seconds since 1970.
//
// While a key that can sign is still valid, the answer is the earliest expiry of
// the primaries (an expired one is reported, as it invalidates the whole key)
// and of the valid signing subkeys; an expired subkey has then been superseded.
// With no valid signing key left, the latest expiry of the expired subkeys is
// reported: upstream may have extended it, and only a new download can tell.
func keyExpiry(colons string, now time.Time) time.Time {
	var earliest, latestDead time.Time
	liveSigner := false
	for line := range strings.Lines(colons) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), ":")
		if len(f) < 12 || (f[0] != "pub" && f[0] != "sub") {
			continue
		}
		primary, signs := f[0] == "pub", strings.Contains(f[11], "s")
		if !primary && (!signs || f[1] == "r") {
			continue
		}
		var expires time.Time
		if secs, err := strconv.ParseInt(f[6], 10, 64); err == nil && secs > 0 {
			expires = time.Unix(secs, 0)
		}
		live := expires.IsZero() || expires.After(now)
		if signs && live {
			liveSigner = true
		}
		switch {
		case expires.IsZero():
		case primary || live:
			if earliest.IsZero() || expires.Before(earliest) {
				earliest = expires
			}
		case expires.After(latestDead):
			latestDead = expires // of an expired signing subkey
		}
	}
	if !liveSigner && !latestDead.IsZero() && (earliest.IsZero() || latestDead.Before(earliest)) {
		return latestDead
	}
	return earliest
}
