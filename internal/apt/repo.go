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

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Repo is a third-party package repository whose signing keys are pinned.
type Repo struct {
	Name       string // names the keyring and source files
	URI        string // ends in a slash
	Suite      string // the codename, as in the Release file
	Components []string
	KeyURL     string
	// Fingerprints are the primary keys that may sign the repository, in full.
	// Any other key in the downloaded file is dropped.
	Fingerprints []string
	// Origin is the Origin field of the signed Release file.
	Origin string
	// Unversioned are Python regular expressions for the packages that follow the
	// repository's newest version. unattended-upgrades must leave them alone:
	// upgrading one would install a second version beside the running one.
	Unversioned []string
}

// The upstream repositories, for Debian 13.
var (
	Sury = Repo{
		Name:       "sury",
		URI:        "https://packages.sury.org/php/",
		Suite:      "trixie",
		Components: []string{"main"},
		KeyURL:     "https://packages.sury.org/php/apt.gpg",
		// The second key ships next to the first in Sury's own keyring package.
		Fingerprints: []string{"15058500A0235D97F5D10063B188E2B695BD4743", "45BEA3E529112086C622F8A4B214EAC28059B8AC"},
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
	}
	MariaDB = Repo{
		Name:       "mariadb",
		URI:        "https://dlm.mariadb.com/repo/mariadb-server/12.3/repo/debian/",
		Suite:      "trixie",
		Components: []string{"main"},
		KeyURL:     "https://mariadb.org/mariadb_release_signing_key.asc",
		// The file holds further keys, which are not accepted until pinned here.
		Fingerprints: []string{"177F4010FE56CA3336300305F1656F24C74CD1D8"},
		Origin:       "MariaDB",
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

// source is the deb822 source file of the repository.
func (r Repo) source() []byte {
	return fmt.Appendf(nil, "# Managed by simple-panel; changes are overwritten.\n"+
		"Types: deb\nURIs: %s\nSuites: %s\nComponents: %s\nSigned-By: %s\n",
		r.URI, r.Suite, strings.Join(r.Components, " "), r.keyringPath())
}

// site is the host of the repository, as apt records it for a Release file.
func (r Repo) site() string {
	u, err := url.Parse(r.URI)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// indexed reports whether apt has a downloaded Release file of the repository,
// which it keeps only after checking the signature.
func (r Repo) indexed() bool {
	_, rest, _ := strings.Cut(r.URI, "://")
	name := strings.ReplaceAll(strings.TrimSuffix(rest, "/"), "/", "_") + "_dists_" + r.Suite
	for _, file := range []string{"_InRelease", "_Release"} {
		if _, err := os.Stat(filepath.Join(listsDir, name+file)); err == nil {
			return true
		}
	}
	return false
}

// EnsureRepo adds repo to apt, or brings it up to date: the keyring holds the
// pinned keys that the repository publishes and nothing else, and the source is
// signed by that keyring. If nothing needs to change it writes nothing.
//
// A changed source is updated on its own to prove that it works. If it does not,
// the previous files are put back, which removes a new source again.
//
// A key that expires within 180 days is downloaded again. If that does not give
// a working repository, the present keyring stays and only a warning is logged.
func EnsureRepo(ctx context.Context, r sysrun.Runner, repo Repo) error {
	if err := ensureRepo(ctx, r, repo); err != nil {
		return fmt.Errorf("repository %s: %w", repo.Name, err)
	}
	return nil
}

func ensureRepo(ctx context.Context, r sysrun.Runner, repo Repo) error {
	if _, err := os.Stat(gpgPath); errors.Is(err, fs.ErrNotExist) {
		if err := Install(ctx, r, nil, "gnupg"); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	gpg, err := newGPG(r)
	if err != nil {
		return err
	}
	defer gpg.close()

	installed, err := readOptional(repo.keyringPath())
	if err != nil {
		return err
	}
	oldSource, err := readOptional(repo.sourcePath())
	if err != nil {
		return err
	}
	// usable: the installed keyring is one of ours and apt can still verify with
	// it. due: it should be replaced.
	usable, due := false, true
	if installed != nil {
		keys, err := gpg.keys(ctx, installed)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && onlyPinned(keys, repo) {
			expires := earliestExpiry(keys)
			usable = expires.IsZero() || time.Until(expires) > 0
			due = !expires.IsZero() && time.Until(expires) < renewBefore
		}
	}

	ring := installed
	if due {
		fresh, err := gpg.fetchKeyring(ctx, repo)
		switch {
		case err == nil:
			ring = fresh
		case ctx.Err() != nil:
			return ctx.Err()
		case !usable:
			return err
		default:
			slog.Warn("keeping the present repository key, which expires soon", "repository", repo.Name, "error", err)
		}
	}

	source := repo.source()
	sourceChanged := !bytes.Equal(source, oldSource)
	indexed := repo.indexed()
	if bytes.Equal(ring, installed) && !sourceChanged && indexed {
		return nil
	}

	var txn sysrun.Txn
	err = func() error {
		if !bytes.Equal(ring, installed) {
			if err := txn.Write(repo.keyringPath(), ring, 0o644); err != nil {
				return err
			}
		}
		if sourceChanged {
			if err := txn.Write(repo.sourcePath(), source, 0o644); err != nil {
				return err
			}
		}
		return verify(ctx, r, repo)
	}()
	if err == nil {
		return nil
	}
	if rollback := txn.Rollback(); rollback != nil {
		return errors.Join(err, rollback)
	}
	// Only the key was renewed, so what worked before works again.
	if usable && !sourceChanged && indexed && ctx.Err() == nil {
		slog.Warn("keeping the present repository key: the new one does not work", "repository", repo.Name, "error", err)
		return nil
	}
	return err
}

// verify downloads the index of this one source. A plain "apt-get update" exits
// with 0 even if a source fails, and apt would then silently install Debian's
// packages instead of the upstream ones.
func verify(ctx context.Context, r sysrun.Runner, repo Repo) error {
	w := newWaiter(nil)
	for attempt := 1; ; attempt++ {
		err := w.aptGet(ctx, r, nil, "update",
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
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "https" {
		return nil, fmt.Errorf("%s is not an HTTPS address", address)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", address, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxKey+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", address, err)
	}
	if len(data) > maxKey {
		return nil, fmt.Errorf("download %s: larger than %d bytes", address, maxKey)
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

func (g gpg) close() { os.RemoveAll(g.home) }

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

// key is a primary key of a key file.
type key struct {
	fingerprint string
	expires     time.Time // zero if it does not expire
}

// keys lists the primary keys in an armoured or binary key file.
func (g gpg) keys(ctx context.Context, data []byte) ([]key, error) {
	out, err := g.run(ctx, data, "--show-keys", "--with-colons")
	if err != nil {
		return nil, err
	}
	// A "pub" line is followed by the "fpr" line of the same key; further "fpr"
	// lines belong to subkeys. Field 7 is the expiry in seconds since 1970.
	var keys []key
	var expires time.Time
	primary := false
	for line := range strings.Lines(string(out)) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), ":")
		if primary && f[0] == "fpr" && len(f) > 9 {
			keys = append(keys, key{f[9], expires})
		}
		primary = f[0] == "pub"
		if primary && len(f) > 6 {
			expires = time.Time{}
			if secs, err := strconv.ParseInt(f[6], 10, 64); err == nil && secs > 0 {
				expires = time.Unix(secs, 0)
			}
		}
	}
	return keys, nil
}

// fetchKeyring downloads the key file of repo and returns a binary keyring with
// those of its keys that are pinned.
func (g gpg) fetchKeyring(ctx context.Context, repo Repo) ([]byte, error) {
	data, err := fetch(ctx, repo.KeyURL)
	if err != nil {
		return nil, fmt.Errorf("download the signing key: %w", err)
	}
	keys, err := g.keys(ctx, data)
	if err != nil {
		return nil, fmt.Errorf("read the key file from %s: %w", repo.KeyURL, err)
	}
	var pinned, found []string
	for _, k := range keys {
		found = append(found, k.fingerprint)
		if slices.Contains(repo.Fingerprints, k.fingerprint) {
			pinned = append(pinned, k.fingerprint)
		}
	}
	if len(pinned) == 0 {
		return nil, fmt.Errorf("%s has no key with a pinned fingerprint; it has %q", repo.KeyURL, found)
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
	exported, err := g.keys(ctx, ring)
	if err != nil || !onlyPinned(exported, repo) {
		return nil, fmt.Errorf("the keys exported from %s are not the pinned ones", repo.KeyURL)
	}
	return ring, nil
}

// onlyPinned reports whether there is a key and all of them are pinned.
func onlyPinned(keys []key, repo Repo) bool {
	return len(keys) > 0 && !slices.ContainsFunc(keys, func(k key) bool {
		return !slices.Contains(repo.Fingerprints, k.fingerprint)
	})
}

// earliestExpiry returns when the first key expires, or zero if none does.
// Keys that have expired are left out as long as another one has not.
func earliestExpiry(keys []key) time.Time {
	var live, dead time.Time
	alive := false
	for _, k := range keys {
		switch {
		case k.expires.IsZero():
			alive = true
		case time.Until(k.expires) > 0:
			alive = true
			if live.IsZero() || k.expires.Before(live) {
				live = k.expires
			}
		case k.expires.After(dead):
			dead = k.expires
		}
	}
	if alive {
		return live
	}
	return dead
}
