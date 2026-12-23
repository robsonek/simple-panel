package scripts

import (
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

func (c *checkout) git(args ...string) {
	c.t.Helper()
	result, err := sysrun.Exec{}.Run(c.t.Context(), sysrun.Cmd{
		Path: "/usr/bin/git",
		Args: append([]string{"-C", c.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...),
		Env:  []string{"HOME=" + c.bin, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"},
	})
	if err != nil {
		c.t.Fatalf("git %v: %v\n%s%s", args, err, result.Stdout, result.Stderr)
	}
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
		"a tag":         {func(c *checkout) { c.git("tag", "v1.2.0") }, []string{"1.2.0"}, "already"},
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
		"a failed check":     {func(c *checkout) { c.fail("make", "check") }, []string{"1.2.0"}, "make check"},
		"a key by name":      {func(c *checkout) { c.env["SP_SIGNING_KEY"] = "releases@example.com" }, []string{"1.2.0"}, "fingerprint"},
		"an empty extra key": {func(c *checkout) { c.env["SP_EXTRA_KEYS"] = "" }, []string{"1.2.0"}, "SP_EXTRA_KEYS"},
		"a commit during the checks": {func(c *checkout) {
			c.program("make", stub+"/usr/bin/git -C '"+c.dir+"' -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false commit -q --allow-empty -m y\n")
		}, []string{"1.2.0"}, "changed while"},
		"a change during the checks": {func(c *checkout) { c.program("make", stub+"echo x >'"+c.dir+"/new-file'\n") }, []string{"1.2.0"}, "not committed"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCheckout(t)
			c.write(".gitignore", "/dist/\n", 0o644)
			c.git("init", "-q")
			c.git("add", "-A")
			c.git("commit", "-qm", "x")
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
