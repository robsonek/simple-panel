package scripts

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const testFingerprint = "0123456789ABCDEF0123456789ABCDEF01234567"

// sourceKeyring has the public keys that the packages of a release ship, and stubKeyring is what
// the stub of gpg exports.
const (
	sourceKeyring = "packaging/simple-panel-archive-keyring.asc"
	stubKeyring   = "-----BEGIN PGP PUBLIC KEY BLOCK-----\nx\n-----END PGP PUBLIC KEY BLOCK-----\n"
)

// checkout is a copy of the files the release scripts use, with stubs of the
// programs they start.
type checkout struct {
	t        *testing.T
	dir, bin string
	env      map[string]string
}

// The stubs record their call. A file fail-NAME next to them makes one fail if
// its arguments contain the content.
const stub = `#!/bin/sh
dir=${0%/*}
echo "${0##*/} $*" >>"$dir/log"
if [ -e "$dir/fail-${0##*/}" ]; then
	case " $* " in *"$(cat "$dir/fail-${0##*/}")"*) exit 1 ;; esac
fi
`

func newCheckout(t *testing.T) *checkout {
	t.Helper()
	c := &checkout{t: t, dir: t.TempDir(), bin: t.TempDir()}
	c.env = map[string]string{"SP_REPO_URL": "https://packages.example.com", "SP_SIGNING_KEY": testFingerprint}
	for _, name := range []string{"scripts/build-repo.sh", "scripts/release.sh", "scripts/build-packages.sh", "scripts/github-build.sh", "scripts/github.sh", "scripts/github-tests.sh", "scripts/keyring.sh", "scripts/upload.sh", "scripts/upload-docs.sh", "scripts/lock.sh", "test/vm/run.sh", "install.sh"} {
		data, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		c.write(name, string(data), 0o755)
	}
	c.write(sourceKeyring, stubKeyring, 0o644)
	gpg := stub + `case " $* " in
*" --show-keys "*) printf 'pub:u:255:22:X:1700000000:::\nfpr:::::::::` + testFingerprint + `:\n' ;;
*" --with-colons "*) printf 'sec:u:\nfpr:::::::::` + testFingerprint + `:\n' ;;
*" --export "*) printf '%s' '` + stubKeyring + `' ;;
*" -o "*) while [ "$1" != -o ]; do shift; done; echo signed >"$2" ;;
esac
`
	// What the container that makes the indexes leaves behind.
	docker := stub + `for arg; do
	case $arg in *:/work) mkdir -p "${arg%:/work}/repo/dists/stable" && echo index >"${arg%:/work}/repo/dists/stable/Release" ;; esac
done
`
	gpgv := stub + "echo '[GNUPG:] GOODSIG 0123 test'\n"
	for name, content := range map[string]string{"gpg": gpg, "gpgv": gpgv, "docker": docker, "make": stub, "gh": githubStub, "limactl": stub} {
		c.program(name, content)
	}
	return c
}

func (c *checkout) write(name, content string, mode fs.FileMode) {
	c.t.Helper()
	path := filepath.Join(c.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := sysruntest.WriteProgram(path, []byte(content), mode); err != nil {
		c.t.Fatal(err)
	}
}

func (c *checkout) program(name, content string) {
	c.t.Helper()
	if err := sysruntest.WriteProgram(filepath.Join(c.bin, name), []byte(content), 0o755); err != nil {
		c.t.Fatal(err)
	}
}

func (c *checkout) fail(name, argument string) { c.program("fail-"+name, argument) }

func (c *checkout) run(script string, args ...string) (string, error) {
	cmd := sysrun.Cmd{
		Path: filepath.Join(c.dir, "scripts", script),
		Args: args,
		Env: []string{"PATH=" + c.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + c.bin,
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"},
	}
	for k, v := range c.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	result, err := sysrun.Exec{}.Run(c.t.Context(), cmd)
	return result.Stdout + result.Stderr, err
}

func (c *checkout) log() string {
	data, _ := os.ReadFile(filepath.Join(c.bin, "log"))
	return string(data)
}

// files returns all files below dir of the checkout.
func (c *checkout) files(dir string) map[string]string {
	c.t.Helper()
	files := map[string]string{}
	filepath.WalkDir(filepath.Join(c.dir, dir), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // what is missing has no files
		}
		data, err := os.ReadFile(path)
		if err != nil {
			c.t.Fatal(err)
		}
		files[strings.TrimPrefix(path, c.dir)] = string(data)
		return nil
	})
	return files
}

func TestBuildRepoPublishesNothingUnlessEverythingWorked(t *testing.T) {
	published := func() *checkout {
		c := newCheckout(t)
		c.write("dist/repo/dists/stable/InRelease", "the published one", 0o644)
		c.write("dist/repo/pool/main/s/simple-panel/simple-panel_1.0.0_arm64.deb", "older", 0o644)
		c.write("dist/repo/simple-panel-archive-keyring.asc", "-----BEGIN PGP PUBLIC KEY BLOCK-----\n", 0o644)
		c.write("dist/repo/install.sh", "repo_url='https://packages.example.com'\n", 0o755)
		c.write("simple-panel.deb", "a package", 0o644)
		return c
	}
	// The stubs let a run succeed, so each breakage below is what stops it.
	c := published()
	if out, err := c.run("build-repo.sh", filepath.Join(c.dir, "simple-panel.deb")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	files := c.files("dist")
	for _, name := range []string{
		"/dist/repo/dists/stable/InRelease", "/dist/repo/dists/stable/Release.gpg", "/dist/repo/install.sh",
		"/dist/repo/simple-panel-archive-keyring.asc",
		// Older versions stay, and so does the replaced repository, once.
		"/dist/repo/pool/main/s/simple-panel/simple-panel_1.0.0_arm64.deb", "/dist/repo.previous/dists/stable/InRelease",
	} {
		if files[name] == "" {
			t.Errorf("no %s in %v", name, slices.Sorted(maps.Keys(files)))
		}
	}
	if script := files["/dist/repo/install.sh"]; strings.Contains(script, "@SP_REPO") || !strings.Contains(script, "repo_url='https://packages.example.com'") {
		t.Errorf("install.sh was not rendered:\n%s", script)
	}

	for name, b := range map[string]struct {
		broken func(*checkout)
		last   string // the program that was started last
	}{
		"no key":                {func(c *checkout) { delete(c.env, "SP_SIGNING_KEY") }, ""},
		"a key that is missing": {func(c *checkout) { c.fail("gpg", "--list-secret-keys") }, "gpg"},
		"no address":            {func(c *checkout) { delete(c.env, "SP_REPO_URL") }, ""},
		"a bad address":         {func(c *checkout) { c.env["SP_REPO_URL"] = "https://example.com/a'b" }, ""},
		"that of a test server": {func(c *checkout) { c.env["SP_REPO_URL"] = "https://staging.example.com" }, ""},
		"a similar address":     {func(c *checkout) { c.env["SP_REPO_URL"] = "https://packages-example.com" }, ""},
		"no apt-ftparchive":     {func(c *checkout) { c.fail("docker", "/tools") }, "docker"},
		"no indexes":            {func(c *checkout) { c.fail("docker", ":/work") }, "docker"},
		"not signed":            {func(c *checkout) { c.fail("gpg", "--clearsign") }, "gpg"},
		"no detached signature": {func(c *checkout) { c.fail("gpg", "--detach-sign") }, "gpg"},
		"a bad signature":       {func(c *checkout) { c.fail("gpgv", "InRelease") }, "gpgv"},
		"apt refuses it":        {func(c *checkout) { c.fail("docker", "/repo:ro") }, "docker"},
		"not the key of before": {func(c *checkout) {
			c.program("gpgv", stub+"case $* in *previous*) exit 2 ;; esac\necho '[GNUPG:] GOODSIG x'\n")
		}, "gpgv"},
	} {
		t.Run(name, func(t *testing.T) {
			c := published()
			before := c.files("dist")
			b.broken(c)
			out, err := c.run("build-repo.sh", filepath.Join(c.dir, "simple-panel.deb"))
			if err == nil {
				t.Errorf("it succeeded:\n%s", out)
			}
			if after := c.files("dist"); !maps.Equal(before, after) {
				t.Errorf("dist changed: %v\n%s", after, out)
			}
			lines := strings.Split(strings.TrimSpace(c.log()), "\n")
			if program, _, _ := strings.Cut(lines[len(lines)-1], " "); program != b.last {
				t.Errorf("it stopped after %q, want %q:\n%s", program, b.last, out)
			}
		})
	}
}

// Two builds at the same time would each start from the same directory, and the later
// one would throw away what the earlier one has added.
func TestOnlyOneScriptWorksWithTheRepository(t *testing.T) {
	c := newCheckout(t)
	c.publish("1.0.0")
	c.write("simple-panel.deb", "a package", 0o644)
	deb := filepath.Join(c.dir, "simple-panel.deb")
	lock := filepath.Join(c.dir, "dist", "repo.lock")
	// The build is in the middle of its work when the others start.
	inside, others := filepath.Join(c.bin, "inside"), filepath.Join(c.bin, "others")
	c.program("gpgv", stub+"[ -e '"+inside+"' ] || { touch '"+inside+"'; while [ ! -e '"+others+"' ]; do sleep 0.05; done; }\necho '[GNUPG:] GOODSIG 0123 test'\n")
	built := make(chan error, 1)
	go func() {
		_, err := c.run("build-repo.sh", deb)
		built <- err
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(inside); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the build does not begin")
		}
	}
	before := c.files("dist/repo")
	web := filepath.Join(t.TempDir(), "web")
	for script, args := range map[string][]string{"build-repo.sh": {deb}, "upload.sh": {web}} {
		if out, err := c.run(script, args...); err == nil || !strings.Contains(out, "rmdir "+lock) {
			t.Errorf("%s: %v\n%s", script, err, out)
		}
	}
	if !maps.Equal(before, c.files("dist/repo")) {
		t.Error("the repository was changed meanwhile")
	}
	if _, err := os.Stat(web); err == nil {
		t.Error("something was uploaded")
	}
	if err := os.WriteFile(others, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-built; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Error("the lock is still there")
	}
	if out, err := c.run("build-repo.sh", deb); err != nil {
		t.Errorf("the next build: %v\n%s", err, out)
	}
	// A failure gives it back as well.
	c.fail("gpg", "--clearsign")
	if out, err := c.run("build-repo.sh", deb); err == nil {
		t.Errorf("no failure:\n%s", out)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Error("the lock is still there after a failure")
	}
}

// A release that stops half-way through the replacement must not be followed by
// one that forgets the older versions.
func TestBuildRepoMovesOnlyOnRequest(t *testing.T) {
	c := newCheckout(t)
	c.write("dist/repo/dists/stable/InRelease", "the published one", 0o644)
	c.write("dist/repo/simple-panel-archive-keyring.asc", "-----BEGIN PGP PUBLIC KEY BLOCK-----\n", 0o644)
	c.write("dist/repo/install.sh", "repo_url='https://old.example.com'\n", 0o755)
	c.write("dist/repo/pool/main/s/simple-panel/simple-panel_1.0.0_arm64.deb", "older", 0o644)
	c.write("simple-panel.deb", "a package", 0o644)
	out, err := c.run("build-repo.sh", filepath.Join(c.dir, "simple-panel.deb"))
	if err == nil || !strings.Contains(out, "repo_url='https://old.example.com'") || !strings.Contains(out, "SP_MOVE_REPOSITORY=yes") {
		t.Errorf("%v\n%s", err, out)
	}
	c.env["SP_MOVE_REPOSITORY"] = "yes"
	if out, err := c.run("build-repo.sh", filepath.Join(c.dir, "simple-panel.deb")); err != nil || !strings.Contains(c.files("dist")["/dist/repo/install.sh"], "repo_url='https://packages.example.com'") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestBuildRepoNoticesAnInterruptedReplacement(t *testing.T) {
	c := newCheckout(t)
	c.write("dist/repo.previous/dists/stable/InRelease", "the published one", 0o644)
	c.write("simple-panel.deb", "a package", 0o644)
	out, err := c.run("build-repo.sh", filepath.Join(c.dir, "simple-panel.deb"))
	if err == nil || !strings.Contains(out, "repo.previous") {
		t.Errorf("%v\n%s", err, out)
	}
}
