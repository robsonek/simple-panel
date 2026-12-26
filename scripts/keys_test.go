package scripts

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// gpgHome makes the checkout use the real gpg, with keys of its own in a
// temporary directory. Docker stays a stub.
func (c *checkout) gpgHome() {
	c.t.Helper()
	for _, name := range []string{"gpg", "gpgv"} {
		if err := os.Remove(filepath.Join(c.bin, name)); err != nil {
			c.t.Fatal(err)
		}
	}
	// Short, for the socket of the agent.
	home, err := os.MkdirTemp("/tmp", "sp-gpg-test.")
	if err != nil {
		c.t.Fatal(err)
	}
	c.env["GNUPGHOME"] = home
	c.t.Cleanup(func() {
		// The context of the test has ended by now.
		if _, err := (sysrun.Exec{}).Run(context.Background(), sysrun.Cmd{
			Path: "/usr/bin/env",
			Args: []string{"gpgconf", "--homedir", home, "--kill", "all"},
			Env:  []string{"PATH=" + os.Getenv("PATH")},
		}); err != nil {
			c.t.Error(err)
		}
		os.RemoveAll(home)
	})
}

// tool runs a program of this machine in the environment of the scripts.
func (c *checkout) tool(name string, args ...string) string {
	c.t.Helper()
	result, err := sysrun.Exec{}.Run(c.t.Context(), sysrun.Cmd{
		Path: "/usr/bin/env",
		Args: append([]string{name}, args...),
		Env:  []string{"PATH=" + os.Getenv("PATH"), "GNUPGHOME=" + c.env["GNUPGHOME"]},
	})
	if err != nil {
		c.t.Fatalf("%s %v: %v\n%s", name, args, err, result.Stderr)
	}
	return result.Stdout
}

// newKey creates a key and returns its fingerprint.
func (c *checkout) newKey(email, expiry string) string {
	c.t.Helper()
	c.tool("gpg", "--batch", "--quiet", "--passphrase", "", "--quick-generate-key", "test <"+email+">", "ed25519", "sign", expiry)
	for line := range strings.Lines(c.tool("gpg", "--batch", "--list-secret-keys", "--with-colons", "<"+email+">")) {
		if f := strings.Split(line, ":"); f[0] == "fpr" {
			return f[9]
		}
	}
	c.t.Fatal("no key of " + email)
	return ""
}

// trusted returns the fingerprints in the published keyring.
func (c *checkout) trusted() string {
	c.t.Helper()
	var found []string
	for line := range strings.Lines(c.tool("gpg", "--batch", "--with-colons", "--show-keys", filepath.Join(c.dir, "dist/repo/simple-panel-archive-keyring.asc"))) {
		if f := strings.Split(line, ":"); f[0] == "fpr" {
			found = append(found, f[9])
		}
	}
	return strings.Join(found, " ")
}

func (c *checkout) build() (string, error) {
	c.write("simple-panel.deb", "a package", 0o644)
	return c.run("build-repo.sh", filepath.Join(c.dir, "simple-panel.deb"))
}

func (c *checkout) refused(want string) {
	c.t.Helper()
	before := c.files("dist")
	out, err := c.build()
	if err == nil || !strings.Contains(out, want) {
		c.t.Errorf("%v, want %q:\n%s", err, want, out)
	}
	after := c.files("dist")
	if len(after) != len(before) || after["/dist/repo/dists/stable/InRelease"] != before["/dist/repo/dists/stable/InRelease"] {
		c.t.Errorf("dist changed:\n%s", out)
	}
}

func TestKeysAreNamedByFingerprintOnly(t *testing.T) {
	c := newCheckout(t)
	c.gpgHome()
	key := c.newKey("releases@example.com", "2y")
	other := c.newKey("xreleases@example.com", "2y") // its address contains the other one
	missing := strings.Repeat("AB", 20)
	for name, value := range map[string]string{"an address": "releases@example.com", "a short id": key[24:], "two fingerprints": key + " " + other} {
		c.env["SP_SIGNING_KEY"] = value
		t.Log(name)
		c.refused("fingerprint")
	}
	c.env["SP_SIGNING_KEY"] = key
	for value, want := range map[string]string{
		"": "SP_EXTRA_KEYS", "  ": "SP_EXTRA_KEYS", "xreleases@example.com": "fingerprint",
		missing: missing, other + " " + missing: missing,
		// Every one of the list counts, however it is separated.
		other + "\n" + missing: missing, other + "\t" + missing: missing, "\n" + other + "\n\n" + missing + "\n": missing,
	} {
		c.env["SP_EXTRA_KEYS"] = value
		c.refused(want)
	}

	delete(c.env, "SP_EXTRA_KEYS")
	out, err := c.build()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := c.trusted(); got != key {
		t.Errorf("trusted %s, want %s only", got, key)
	}
	if !strings.Contains(out, "Servers will trust") || !strings.Contains(strings.ReplaceAll(out, " ", ""), key) || strings.Contains(out, "xreleases") {
		t.Errorf("the keys are not shown:\n%s", out)
	}
	// Lower case and both keys.
	c.env["SP_SIGNING_KEY"], c.env["SP_EXTRA_KEYS"] = strings.ToLower(key), other
	if out, err := c.build(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := c.trusted(); !strings.Contains(got, key) || !strings.Contains(got, other) || len(strings.Fields(got)) != 2 {
		t.Errorf("trusted %s", got)
	}
}

func TestAnotherSigningKeyThanBefore(t *testing.T) {
	c := newCheckout(t)
	c.gpgHome()
	first := c.newKey("a@example.com", "2y")
	second := c.newKey("b@example.com", "2y")
	c.env["SP_SIGNING_KEY"] = first
	if out, err := c.build(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	c.env["SP_SIGNING_KEY"] = second
	c.refused("SP_REPLACE_LOST_KEY")
	c.env["SP_REPLACE_LOST_KEY"] = "yes"
	out, err := c.build()
	if err != nil || !strings.Contains(out, "WARNING") {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := c.trusted(); got != second {
		t.Errorf("trusted %s, want %s", got, second)
	}
}

// gpgv succeeds for a key that has expired; servers do not.
func TestAKeyThatExpiredSinceTheLastRelease(t *testing.T) {
	c := newCheckout(t)
	c.gpgHome()
	key := c.newKey("a@example.com", "seconds=4")
	c.env["SP_SIGNING_KEY"] = key
	if out, err := c.build(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	time.Sleep(5 * time.Second)
	c.tool("gpg", "--batch", "--quiet", "--quick-set-expire", key, "1y")
	c.refused("SP_REPLACE_LOST_KEY")
}

// releasable is a checkout in which release succeeds with the real
// gpg and stubs for the rest.
func releasable(t *testing.T) *checkout {
	t.Helper()
	c := newCheckout(t)
	c.gpgHome()
	// make deb: a file instead of a package, and a note of its keyring.
	c.program("make", stub+`[ "$1" = deb ] || exit 0
for arg; do case $arg in ARCH=*) a=${arg#*=} ;; VERSION=*) v=${arg#*=} ;; OUT=*) o=${arg#*=} ;; KEYRING=*) k=${arg#*=} ;; esac; done
echo package >"$o/simple-panel_${v}_$a.deb"
cp "$k" "$dir/shipped.asc"
`)
	c.write(".gitignore", "/dist/\n", 0o644)
	c.git("init", "-q")
	return c
}

// release publishes 1.0.0 from a commit with the keys that it is signed with.
func (c *checkout) release() (string, error) {
	c.t.Helper()
	if out, err := c.run("keyring.sh", filepath.Join(c.dir, sourceKeyring)); err != nil {
		c.t.Fatalf("%v\n%s", err, out)
	}
	c.git("add", "-A")
	c.git("commit", "-qm", "x")
	c.git("tag", "v1.0.0")
	return c.run("release.sh", "--without-github", "1.0.0")
}

// The subkey is what signs, so servers stop accepting releases when it expires.
func TestReleaseWarnsOfAnExpiringSigningSubkey(t *testing.T) {
	for _, subkey := range []string{"", "30d", "3y"} {
		c := releasable(t)
		key := c.newKey("a@example.com", "5y")
		if subkey != "" {
			c.tool("gpg", "--batch", "--quiet", "--passphrase", "", "--quick-add-key", key, "ed25519", "sign", subkey)
		}
		c.env["SP_SIGNING_KEY"] = key
		out, err := c.release()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got, want := strings.Contains(out, "expires within a year"), subkey == "30d"; got != want {
			t.Errorf("a subkey %q: warned %v, want %v\n%s", subkey, got, want, out)
		}
	}
}

func TestReleaseWarnings(t *testing.T) {
	c := releasable(t)
	c.env["SP_SIGNING_KEY"] = c.newKey("a@example.com", "30d")
	out, err := c.release()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"expires", "new one is started", "scripts/upload.sh"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	shipped, _ := os.ReadFile(filepath.Join(c.bin, "shipped.asc"))
	if published := c.files("dist/repo")["/dist/repo/simple-panel-archive-keyring.asc"]; published == "" || published != string(shipped) {
		t.Errorf("the package ships another keyring than install.sh:\n%s\n%s", shipped, published)
	}
}

// Servers get the new date of a key only from the package, so the key in the source must have it.
func TestReleaseNoticesAKeyThatWasExtended(t *testing.T) {
	c := releasable(t)
	key := c.newKey("a@example.com", "2y")
	c.env["SP_SIGNING_KEY"] = key
	if out, err := c.release(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	c.tool("gpg", "--batch", "--quiet", "--quick-set-expire", key, "4y")
	c.git("commit", "-q", "--allow-empty", "-m", "y")
	c.git("tag", "v1.1.0")
	if out, err := c.run("release.sh", "--without-github", "1.1.0"); err == nil || !strings.Contains(out, "scripts/keyring.sh "+sourceKeyring) {
		t.Errorf("%v\n%s", err, out)
	}
}
