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
		"no key":        {func(c *checkout) { delete(c.env, "SP_SIGNING_KEY") }, []string{"1.2.0"}, "SP_SIGNING_KEY"},
		"a missing key": {func(c *checkout) { c.fail("gpg", "--list-secret-keys") }, []string{"1.2.0"}, "secret key"},
		"no address":    {func(c *checkout) { delete(c.env, "SP_REPO_URL") }, []string{"1.2.0"}, "SP_REPO_URL"},
		"not HTTPS":     {func(c *checkout) { c.env["SP_REPO_URL"] = "http://packages.example.com" }, []string{"1.2.0"}, "https"},
		"no docker":     {func(c *checkout) { c.fail("docker", "info") }, []string{"1.2.0"}, "Docker"},
		"no GnuPG":      {func(c *checkout) { c.fail("gpg", "--version") }, []string{"1.2.0"}, "brew install gnupg"},
		"no Lima":       {func(c *checkout) { c.fail("limactl", "--version") }, []string{"--tests-here", "1.2.0"}, "brew install lima"},
		"no tag of the newest release": {func(c *checkout) {
			c.write("dist/repo/pool/main/s/simple-panel/simple-panel_1.1.0_amd64.deb", "x", 0o644)
		}, []string{"1.2.0"}, "its tag v1.1.0 is not here"},
		"no machines":        {func(c *checkout) { c.fail("make", "vm-base-web") }, []string{"--without-github", "1.2.0"}, "virtual machines"},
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
			if log := c.log(); strings.Contains(log, "make deb") || strings.Contains(log, "docker run") && name != "no tag of the newest release" || strings.Contains(log, "gh ") {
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
	c.program("make", stub+`[ -z "$MAKEFLAGS$GOFLAGS" ] || { echo "make $1 gets the flags $MAKEFLAGS $GOFLAGS"; exit 1; }
[ "${UNFINISHED-not set}" = "" ] || { echo "make $1 gets the language ${UNFINISHED-not set}"; exit 1; }
cat code >>"$dir/seen"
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
	c.env["UNFINISHED"] = "de" // as for somebody who translates
	c.env["MAKEFLAGS"], c.env["GOFLAGS"] = "-i", "-mod=mod"
	out, err := c.run("release.sh", "--without-github", "1.2.0")
	if err != nil || !strings.Contains(out, "SP_DOCS_DIR="+filepath.Join(c.dir, "dist/release/1.2.0/docs")+" scripts/upload-docs.sh ") {
		t.Fatalf("%v\n%s", err, out)
	}
	seen, err := os.ReadFile(filepath.Join(c.bin, "seen"))
	if want := strings.Repeat("the release\n", 7); err != nil || string(seen) != want {
		t.Errorf("the vulnerabilities, the machines, the checks and the three builds saw %q, %v, want %q", seen, err, want)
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

// The tests on virtual machines have keys of their own, so they get nothing about the key and the repository of the release, and the
// logs of a test that has failed are still there afterwards.
func TestReleaseKeepsTheLogsOfTheGuestsAndItsSettingsFromThem(t *testing.T) {
	c, _ := tagged(t)
	c.env["SP_EXTRA_KEYS"] = testFingerprint
	c.env["SP_REPO_DIR"] = filepath.Join(c.dir, "elsewhere")
	c.program("make", stub+`case $1 in
vm-*)
	echo "$1:" $(env | grep ^SP_ | cut -d= -f1 | sort) >>"$dir/log"
	mkdir -p "$SP_VM_OUT/1" && echo "why it has failed" >"$SP_VM_OUT/1/$1.log"
	echo downloaded >dist/versitygw/server
	[ "$1" != vm-release-security ] ;;
deb)
	for arg; do case $arg in ARCH=*) a=${arg#*=} ;; VERSION=*) v=${arg#*=} ;; OUT=*) o=${arg#*=} ;; esac; done
	mkdir -p "$o" && echo x >"$o/simple-panel_${v}_$a.deb" ;;
esac
`)
	logs := filepath.Join(c.dir, "dist/release/1.2.0/vm")
	out, err := c.run("release.sh", "--without-github", "1.2.0")
	if err == nil || !strings.Contains(out, "make vm-release-security failed") || !strings.Contains(out, "The logs are in "+logs+" ") || c.signed() {
		t.Errorf("%v\n%s", err, out)
	}
	if got, err := os.ReadFile(logs + "/1/vm-release-security.log"); string(got) != "why it has failed\n" {
		t.Errorf("the log: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(c.dir, "dist/versitygw/server")); string(got) != "downloaded\n" {
		t.Errorf("what the tests have downloaded: %q, %v", got, err)
	}
	for _, target := range []string{"vm-base-web", "vm-release-security"} {
		if log := c.log(); !strings.Contains(log, "\n"+target+": SP_VM_NEWEST SP_VM_OUT\n") {
			t.Errorf("%s knows more than it should:\n%s", target, log)
		}
	}
}

// The upgrade that is tried begins with the version that servers have, and not with one whose tag was given up.
func TestReleaseTriesTheUpgradeFromThePublishedVersion(t *testing.T) {
	for name, r := range map[string]struct{ tags, published, want string }{
		"published":                 {"v1.9.0 v1.10.0", "1.9.0 1.10.0", "1.10.0"},
		"a tag was given up":        {"v1.9.0 v1.10.0", "1.9.0", "1.9.0"},
		"a pre-release":             {"v1.9.0 v1.10.0-rc1", "1.9.0 1.10.0~rc1", "1.9.0"},
		"only a pre-release":        {"v1.9.0 v1.10.0-rc1", "1.10.0~rc1", "1.9.0"},
		"the repository is missing": {"v1.9.0 v1.10.0 v1.11.0-rc1", "", "1.10.0"},
		"the first release":         {"", "", "none"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCheckout(t)
			c.write(".gitignore", "/dist/\n", 0o644)
			c.git("init", "-q")
			c.git("add", "-A")
			c.git("commit", "-qm", "x")
			for tag := range strings.FieldsSeq(r.tags) {
				c.git("tag", tag)
			}
			for version := range strings.FieldsSeq(r.published) {
				for _, arch := range []string{"amd64", "arm64"} {
					c.write("dist/repo/pool/main/s/simple-panel/simple-panel_"+version+"_"+arch+".deb", "x", 0o644)
				}
			}
			c.write("code", "x", 0o644)
			c.git("add", "-A")
			c.git("commit", "-qm", "y")
			c.git("tag", "v2.0.0")
			c.program("make", stub+`[ "$1" != vm-base-web ] || { echo "newest: $SP_VM_NEWEST" >>"$dir/log"; exit 1; }`)
			out, _ := c.run("release.sh", "--without-github", "2.0.0")
			if log := c.log(); !strings.Contains(log, "newest: "+r.want+"\n") {
				t.Errorf("want %s:\n%s\n%s", r.want, log, out)
			}
			if warned := strings.Contains(out, "no upgrade is tried"); warned != (r.want == "none") {
				t.Errorf("it warns: %t\n%s", warned, out)
			}
		})
	}
}

// Before anything is signed, all checks have passed.
func TestReleaseSignsNothingAfterAFailedCheck(t *testing.T) {
	for name, target := range map[string]string{"host": " check ", "guests": " vm-release-security "} {
		t.Run(name, func(t *testing.T) {
			c, _ := tagged(t)
			c.fail("make", target)
			if out, err := c.run("release.sh", "--without-github", "1.2.0"); err == nil || !strings.Contains(out, "make"+target+"failed") || c.signed() {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}
