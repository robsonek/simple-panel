// Package scripts tests the shell scripts of this directory.
package scripts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	lockFile  = "web-vendor.lock"
	vendorDir = "internal/web/static/vendor"
)

// tree is a copy of everything vendor-frontend.sh works on.
type tree struct {
	t   *testing.T
	dir string
	bin string // comes first in PATH
}

func newTree(t *testing.T) *tree {
	t.Helper()
	tr := &tree{t, t.TempDir(), t.TempDir()}
	for _, name := range []string{"scripts/vendor-frontend.sh", lockFile} {
		data, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		tr.write(name, string(data))
	}
	if err := os.CopyFS(filepath.Join(tr.dir, vendorDir), os.DirFS(filepath.Join("..", vendorDir))); err != nil {
		t.Fatal(err)
	}
	// Nothing in these tests may reach the network.
	tr.stubCurl(`echo "unexpected curl $*" >&2; exit 1`)
	return tr
}

func (tr *tree) read(name string) string {
	tr.t.Helper()
	data, err := os.ReadFile(filepath.Join(tr.dir, name))
	if err != nil {
		tr.t.Fatal(err)
	}
	return string(data)
}

func (tr *tree) write(name, content string) {
	tr.t.Helper()
	path := filepath.Join(tr.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		tr.t.Fatal(err)
	}
}

// stubCurl replaces curl. The body finds the URL in $url and the argument of -o
// in $out.
func (tr *tree) stubCurl(body string) {
	tr.t.Helper()
	script := `#!/usr/bin/env bash
out=/dev/stdout
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;;
	--data) data=$2; shift ;;
	https://*) url=$1 ;;
	esac
	shift
done
: "$out" "${data:-}" "${url:-}"
` + body + "\n"
	if err := os.WriteFile(filepath.Join(tr.bin, "curl"), []byte(script), 0o755); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *tree) run(args ...string) (output string, err error) {
	result, err := sysrun.Exec{}.Run(tr.t.Context(), sysrun.Cmd{
		Path: filepath.Join(tr.dir, "scripts/vendor-frontend.sh"),
		Args: args,
		Env:  []string{"PATH=" + tr.bin + string(os.PathListSeparator) + os.Getenv("PATH")},
	})
	return result.Stdout + result.Stderr, err
}

func TestVerifyAcceptsTheCommittedFiles(t *testing.T) {
	if out, err := newTree(t).run("verify"); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestVerifyRejects(t *testing.T) {
	const file = vendorDir + "/htmx/htmx.min.js"
	for name, tt := range map[string]struct {
		damage func(*tree)
		want   string
	}{
		"a changed byte": {func(tr *tree) {
			data := []byte(tr.read(file))
			data[len(data)/2] ^= 1
			tr.write(file, string(data))
		}, "htmx.min.js"},
		"a missing file": {func(tr *tree) {
			if err := os.Remove(filepath.Join(tr.dir, file)); err != nil {
				t.Fatal(err)
			}
		}, "htmx.min.js"},
		"a file that is not in the lock": {func(tr *tree) {
			tr.write(vendorDir+"/htmx/extra.js", "alert(1)")
		}, "extra.js"},
		"a URL for another version": {func(tr *tree) {
			tr.write(lockFile, strings.ReplaceAll(tr.read(lockFile), "htmx.org@2.0.11/", "htmx.org@latest/"))
		}, "exact version"},
		"an empty lock": {func(tr *tree) { tr.write(lockFile, "") }, "htmx.min.js"},
	} {
		tr := newTree(t)
		tt.damage(tr)
		if out, err := tr.run("verify"); err == nil || !strings.Contains(out, tt.want) {
			t.Errorf("%s: %v, output %q, want a failure that mentions %q", name, err, out, tt.want)
		}
	}
}

func TestUpdateReplacesFilesAndSums(t *testing.T) {
	tr := newTree(t)
	tabler := tr.read(vendorDir + "/tabler/tabler.min.css")
	tr.stubCurl(`printf 'content of %s' "$url" >"$out"`)
	if out, err := tr.run("update", "htmx", "2.0.99"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	const url = "https://cdn.jsdelivr.net/npm/htmx.org@2.0.99/dist/htmx.min.js"
	if got := tr.read(vendorDir + "/htmx/htmx.min.js"); got != "content of "+url {
		t.Errorf("file = %q", got)
	}
	if got := tr.read(vendorDir + "/htmx/LICENSE"); !strings.Contains(got, "@2.0.99/LICENSE") {
		t.Errorf("licence = %q", got)
	}
	if tr.read(vendorDir+"/tabler/tabler.min.css") != tabler {
		t.Error("another library changed")
	}
	lock := tr.read(lockFile)
	if !strings.Contains(lock, "htmx 2.0.99 "+url+" ") || strings.Contains(lock, "2.0.11") || !strings.Contains(lock, "tabler 1.8.5 ") {
		t.Errorf("lock:\n%s", lock)
	}
	if out, err := tr.run("verify"); err != nil {
		t.Errorf("verify after the update: %v\n%s", err, out)
	}
}

func TestAFailedUpdateChangesNothing(t *testing.T) {
	for name, tt := range map[string]struct {
		curl string
		args []string
	}{
		"second download fails": {`case $url in */LICENSE) exit 22 ;; esac; echo new >"$out"`, []string{"htmx", "2.0.99"}},
		"empty download":        {`: >"$out"`, []string{"htmx", "2.0.99"}},
		"unknown library":       {`echo new >"$out"`, []string{"jquery", "4.0.0"}},
		"not a version":         {`echo new >"$out"`, []string{"htmx", "latest"}},
		"path in the version":   {`echo new >"$out"`, []string{"htmx", "2.0.12/../../x@2.0.12"}},
	} {
		tr := newTree(t)
		lock := tr.read(lockFile)
		tr.stubCurl(tt.curl)
		if out, err := tr.run(append([]string{"update"}, tt.args...)...); err == nil {
			t.Errorf("%s: no error, output %q", name, out)
		}
		if tr.read(lockFile) != lock {
			t.Errorf("%s: the lock changed", name)
		}
		if out, err := tr.run("verify"); err != nil {
			t.Errorf("%s: verify: %v\n%s", name, err, out)
		}
	}
}

func TestOutdatedListsNewerVersionsOnly(t *testing.T) {
	tr := newTree(t)
	tr.stubCurl(`case $url in
https://registry.npmjs.org/htmx.org/latest) echo '{"version":"2.0.100"}' ;;
https://registry.npmjs.org/@tabler/core/latest) echo '{"version":"1.8.4"}' ;;
*) exit 22 ;;
esac`)
	out, err := tr.run("outdated")
	if err != nil || out != "htmx 2.0.11 2.0.100\n" {
		t.Errorf("%v, output %q", err, out)
	}

	tr.stubCurl(`echo '{"version":"3.0.0-beta1"}'`)
	if out, err := tr.run("outdated"); err == nil {
		t.Errorf("a version that is not a release: output %q, want an error", out)
	}
	tr.stubCurl(`exit 22`)
	if out, err := tr.run("outdated"); err == nil {
		t.Errorf("registry down: output %q, want an error", out)
	}
}

func TestVulnerableListsAdvisories(t *testing.T) {
	tr := newTree(t)
	tr.stubCurl(`[ "$url" = https://api.osv.dev/v1/query ] || exit 22
case $data in
*'"name":"@tabler/core"'*'"version":"1.8.5"'*) echo '{"vulns":[{"id":"GHSA-1"},{"id":"GHSA-2"}]}' ;;
*'"name":"htmx.org"'*'"version":"2.0.11"'*) echo '{}' ;;
*) exit 22 ;;
esac`)
	out, err := tr.run("vulnerable")
	if err != nil || out != "tabler 1.8.5 GHSA-1\ntabler 1.8.5 GHSA-2\n" {
		t.Errorf("%v, output %q", err, out)
	}
	tr.stubCurl(`exit 22`)
	if out, err := tr.run("vulnerable"); err == nil {
		t.Errorf("OSV down: output %q, want an error", out)
	}
}
