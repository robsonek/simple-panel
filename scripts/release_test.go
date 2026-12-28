package scripts

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

func (c *checkout) git(args ...string) string {
	c.t.Helper()
	result, err := sysrun.Exec{}.Run(c.t.Context(), sysrun.Cmd{
		Path: "/usr/bin/git",
		Args: append([]string{"-C", c.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...),
		Env:  []string{"HOME=" + c.bin, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"},
	})
	if err != nil {
		c.t.Fatalf("git %v: %v\n%s%s", args, err, result.Stdout, result.Stderr)
	}
	return result.Stdout
}

func TestReleaseRefuses(t *testing.T) {
	for name, r := range map[string]struct {
		broken func(*checkout)
		args   []string
		want   string
	}{
		"no version":    {args: []string{}, want: "usage"},
		"not a version": {args: []string{"v1.2"}, want: "version"},
		"a dirty tree":  {func(c *checkout) { c.write("new-file", "x", 0o644) }, []string{"1.2.0"}, "not committed"},
		"no tag":        {func(c *checkout) { c.git("tag", "-d", "v1.2.0") }, []string{"1.2.0"}, "git tag -a v1.2.0"},
		"a tag of another commit": {func(c *checkout) {
			c.write("new-file", "x", 0o644)
			c.git("add", "-A")
			c.git("commit", "-qm", "y")
		}, []string{"1.2.0"}, "who has made it"},
		"another key in the source": {func(c *checkout) {
			c.write(sourceKeyring, "another key", 0o644)
			c.git("commit", "-qam", "y")
			c.git("tag", "-f", "v1.2.0")
		}, []string{"1.2.0"}, "scripts/keyring.sh " + sourceKeyring},
		"no key in the source": {func(c *checkout) {
			c.git("rm", "-q", sourceKeyring)
			c.git("commit", "-qm", "y")
			c.git("tag", "-f", "v1.2.0")
		}, []string{"1.2.0"}, "scripts/keyring.sh " + sourceKeyring},
		"a package": {func(c *checkout) {
			c.write("dist/repo/pool/main/s/simple-panel/simple-panel_1.2.0_amd64.deb", "x", 0o644)
		}, []string{"1.2.0"}, "already"},
		"a pre-release": {func(c *checkout) {
			c.write("dist/repo/pool/main/s/simple-panel/simple-panel_1.2.0~rc1_arm64.deb", "x", 0o644)
		}, []string{"1.2.0-rc1"}, "already"},
		"no key":             {func(c *checkout) { delete(c.env, "SP_SIGNING_KEY") }, []string{"1.2.0"}, "SP_SIGNING_KEY"},
		"a missing key":      {func(c *checkout) { c.fail("gpg", "--list-secret-keys") }, []string{"1.2.0"}, "secret key"},
		"no address":         {func(c *checkout) { delete(c.env, "SP_REPO_URL") }, []string{"1.2.0"}, "SP_REPO_URL"},
		"not HTTPS":          {func(c *checkout) { c.env["SP_REPO_URL"] = "http://packages.example.com" }, []string{"1.2.0"}, "https"},
		"no docker":          {func(c *checkout) { c.fail("docker", "info") }, []string{"1.2.0"}, "Docker"},
		"a key by name":      {func(c *checkout) { c.env["SP_SIGNING_KEY"] = "releases@example.com" }, []string{"1.2.0"}, "fingerprint"},
		"an empty extra key": {func(c *checkout) { c.env["SP_EXTRA_KEYS"] = "" }, []string{"1.2.0"}, "SP_EXTRA_KEYS"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCheckout(t)
			c.write(".gitignore", "/dist/\n", 0o644)
			c.git("init", "-q")
			c.git("add", "-A")
			c.git("commit", "-qm", "x")
			c.git("tag", "v1.2.0")
			if r.broken != nil {
				r.broken(c)
			}
			out, err := c.run("release.sh", r.args...)
			if err == nil || !strings.Contains(out, r.want) {
				t.Errorf("%v, want %q:\n%s", err, r.want, out)
			}
			if log := c.log(); strings.Contains(log, "make deb") || strings.Contains(log, "docker run") {
				t.Errorf("it went on:\n%s", log)
			}
		})
	}
}

// What is changed or committed while a release is built is not part of it: every
// step gets the commit that the release started from.
func TestReleaseIsMadeOfOneCommit(t *testing.T) {
	c := newCheckout(t)
	c.write(".gitignore", "/dist/\n", 0o644)
	c.write("code", "the release", 0o644)
	// Every run of make sees the code and then changes it, with and without a commit.
	c.program("make", stub+`cat code >>"$dir/seen"
echo >>"$dir/seen"
echo "after $1" >'`+c.dir+`/code'
/usr/bin/git -C '`+c.dir+`' -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false -c maintenance.auto=false -c gc.auto=0 commit -qam "$1"
echo "and more" >>'`+c.dir+`/code'
for arg; do case $arg in ARCH=*) a=${arg#*=} ;; VERSION=*) v=${arg#*=} ;; OUT=*) o=${arg#*=} ;; esac; done
[ "$1" != deb ] || echo x >"$o/simple-panel_${v}_$a.deb"
[ "$1" != docs ] || { mkdir "$o" && echo "$v" >"$o/index.html"; }
`)
	c.git("init", "-q")
	c.git("add", "-A")
	c.git("commit", "-qm", "x")
	c.git("tag", "v1.2.0")
	out, err := c.run("release.sh", "--without-github", "1.2.0")
	if err != nil || !strings.Contains(out, "SP_DOCS_DIR="+filepath.Join(c.dir, "dist/release/1.2.0/docs")+" scripts/upload-docs.sh ") {
		t.Fatalf("%v\n%s", err, out)
	}
	seen, err := os.ReadFile(filepath.Join(c.bin, "seen"))
	if want := strings.Repeat("the release\n", 5); err != nil || string(seen) != want {
		t.Errorf("the checks and the three builds saw %q, %v, want %q", seen, err, want)
	}
	if files := c.files("dist"); files["/dist/repo/dists/stable/InRelease"] == "" || files["/dist/release/1.2.0/simple-panel_1.2.0_arm64.deb"] == "" || files["/dist/release/1.2.0/docs/index.html"] != "1.2.0\n" {
		t.Errorf("the repository, a package or the documentation is not where it belongs: %v", slices.Sorted(maps.Keys(files)))
	}

	// Only one release at a time: the next one compares its version with what is there.
	lock := filepath.Join(c.dir, "dist", "repo.lock")
	if _, err := os.Stat(lock); err == nil {
		t.Error("the lock is still there")
	}
	if err := os.Mkdir(lock, 0o755); err != nil {
		t.Fatal(err)
	}
	c.git("commit", "-qam", "y")
	c.git("tag", "v1.3.0")
	if out, err := c.run("release.sh", "--without-github", "1.3.0"); err == nil || !strings.Contains(out, "rmdir "+lock) {
		t.Errorf("another release: %v\n%s", err, out)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("the lock of somebody else is gone: %v", err)
	}
}

// Before anything is signed, all checks have passed.
func TestReleaseSignsNothingAfterAFailedCheck(t *testing.T) {
	for name, target := range map[string]string{"host": "check", "guests": "vm-release-security"} {
		t.Run(name, func(t *testing.T) {
			c, _ := tagged(t)
			c.fail("make", target)
			if out, err := c.run("release.sh", "--without-github", "1.2.0"); err == nil || !strings.Contains(out, "make "+target+" failed") || c.signed() {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}
