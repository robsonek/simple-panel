package scripts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const testRepo = "robsonek/simple-panel"

// githubStub stands in for gh, with what GitHub has in the directory github next to it. As the real
// one does, it only looks at those parts of an attestation that it is asked about, so a check that
// the scripts leave out lets the wrong one through here as well.
const githubStub = stub + `
at() { cat "$dir/github/$1"; }
option() { # option NAME ARGUMENT... prints the value of an option
	name=$1
	shift
	while [ $# -gt 0 ]; do
		[ "$1" != "$name" ] || { echo "$2"; return; }
		shift
	done
}
[ "$GH_HOST" = github.com ] || { echo "asked $GH_HOST" >&2; exit 1; }
[ "$1" != --version ] || { at version; exit; }
repo=$(option --repo "$@")
case "$1 $2" in
"api repos/$(at repo)/commits/refs/tags/v1.2.0") at tag | grep . || { echo "No commit found (HTTP 422)" >&2; exit 1; } ;;
"run list") [ "$repo $(option --workflow "$@") $(option --commit "$@")" = "$(at repo) release.yml $(at tag)" ] || exit 1
	jq --arg event "$(option --event "$@")" '[.[] | select($event == "" or .event == $event)]' "$dir/github/runs" | jq -r "$(option --jq "$@")"
	;;
"api --paginate")
	case $3 in
	"repos/$(at repo)/actions/runs?head_sha=$(at commit)&per_page=100") jq -r "$(option --jq "$@")" "$dir/github/tests" ;;
	"repos/$(at repo)/actions/runs/"[0-9]*"/jobs?filter=all&per_page=100")
		id=${3#*/runs/}
		jq -r "$(option --jq "$@")" "$dir/github/jobs-${id%%/*}"
		;;
	"repos/$(at repo)/actions/runs/22/artifacts?per_page=100") jq -r "$(option --jq "$@")" "$dir/github/artifacts" ;;
	*) echo "not expected: $*" >&2; exit 1 ;;
	esac
	;;
"run download")
	if [ -n "$(option --pattern "$@")" ]; then
		[ "$repo $(option --pattern "$@")" = "$(at repo) share-*" ] && [ -d "$dir/github/shares-$3" ] || exit 1
		cp -R "$dir/github/shares-$3/." "$(option --dir "$@")/"
		exit
	fi
	[ "$3 $repo $(option --name "$@")" = "7 $(at repo) packages" ] || exit 1
	cp "$dir"/github/packages/* "$(option --dir "$@")/"
	;;
"attestation verify")
	file=$3
	shift 3
	limit=30
	sum=$(openssl dgst -sha256 -r "$file") && grep -q "^${sum%% *}$" "$dir/github/attested" || { echo "no attestations found" >&2; exit 1; }
	while [ $# -gt 0 ]; do
		case $1 in
		--deny-self-hosted-runners) [ "$(at runner)" = github-hosted ] || exit 1 ;;
		--repo | --signer-workflow | --source-ref | --source-digest | --signer-digest)
			[ "$2" = "$(at "${1#--}")" ] || { echo "expected $1 to be $2, got $(at "${1#--}")" >&2; exit 1; }
			shift
			;;
		--limit)
			limit=$2
			shift
			;;
		*) echo "unknown option $1" >&2; exit 1 ;;
		esac
		shift
	done
	[ "$limit" -gt "$(at others)" ] || { echo "only attestations of others among the newest $limit" >&2; exit 1; }
	;;
*) echo "not expected: $*" >&2; exit 1 ;;
esac
`

// runs is the list of runs as GitHub gives it: number, branch or tag, status, conclusion and event
// of each, the newest first.
func runs(list ...[5]string) string {
	entries := []map[string]any{}
	for _, r := range list {
		entries = append(entries, map[string]any{"databaseId": json.Number(r[0]), "headBranch": r[1], "status": r[2], "conclusion": r[3], "event": r[4]})
	}
	data, err := json.Marshal(entries)
	if err != nil {
		panic(err)
	}
	return string(data)
}

var finished = [5]string{"7", "v1.2.0", "completed", "success", "push"}

// github is what the stand-in for GitHub answers: files of the directory github.
type github map[string]string

func (c *checkout) github(g github) {
	c.t.Helper()
	dir := filepath.Join(c.bin, "github")
	if err := os.RemoveAll(dir); err != nil {
		c.t.Fatal(err)
	}
	for name, content := range g {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			c.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			c.t.Fatal(err)
		}
	}
}

// head is the commit that is checked out.
func (c *checkout) head() string {
	c.t.Helper()
	return strings.TrimSpace(c.git("rev-parse", "HEAD"))
}

// tagged is a checkout with the tag v1.2.0, whose packages are built by a stub, and what GitHub has
// after it has built the same.
func tagged(t *testing.T) (*checkout, github) {
	t.Helper()
	c := newCheckout(t)
	c.program("make", stub+`[ "$1" = deb ] || exit 0
for arg; do case $arg in ARCH=*) a=${arg#*=} ;; VERSION=*) v=${arg#*=} ;; OUT=*) o=${arg#*=} ;; esac; done
mkdir -p "$o"
echo "package $a" >"$o/simple-panel_${v}_$a.deb"
`)
	c.write(".gitignore", "/dist/\n", 0o644)
	c.write("Makefile", "RACE_all = ./...\nRACE_agent = ./agent\nRACE_web-1 = ./web\n", 0o644)
	c.git("init", "-q")
	c.git("add", "-A")
	c.git("commit", "-qm", "the release before")
	c.git("tag", "-a", "v1.1.0", "-m", "x")
	c.write("code", "x", 0o644)
	c.git("add", "-A")
	c.git("commit", "-qm", "x")
	c.git("tag", "-a", "v1.2.0", "-m", "x")
	head := c.head()
	// It stands in for the command that knows the tests of the source, here two of them. This has tests of its own.
	c.program("go", stub+`[ "$1 $2 $3" = "run ./test/vm/shares -check" ] || exit 1
for name in TestA TestB; do
	[ "$(cat "$4"/*.txt | grep -cE "^$name ")" = 1 ] && grep -qhE "^$name ok [0-9]+$" "$4"/*.txt || { echo "shares: 1 of 2 tests have not passed: $name
exit status 1" >&2; exit 1; }
done
`)
	c.program("sleep", stub+`[ ! -e "$dir/after-sleep" ] || { sh "$dir/after-sleep"; }
`)
	g := github{
		"repo": testRepo, "tag": head, "commit": head, "runs": runs(finished), "version": "gh version 2.102.0 (2026-10-01)\n",
		"signer-workflow": testRepo + "/.github/workflows/release.yml",
		"source-ref":      "refs/tags/v1.2.0", "source-digest": head, "signer-digest": head, "runner": "github-hosted",
		"others":                                "0", // newer attestations for the same files
		"packages/simple-panel_1.2.0_amd64.deb": "package amd64\n",
		"packages/simple-panel_1.2.0_arm64.deb": "package arm64\n",
	}
	g.attest()
	g.tested(head, ciRun, vmRun)
	g.jobs("21", "check", "arm64", "race (agent)", "race (web-1)", "vulncheck: skipped")
	g.jobs("22", "base", "test (1)", "test (2)", "result")
	g["shares-22/share-1/results-1.txt"], g["shares-22/share-2/results-2.txt"] = "TestA ok 12\n", "TestB ok 34\n"
	from := "1.1.0 " + c.git("rev-parse", "v1.1.0^{commit}")
	g["shares-22/share-1/upgraded-from-1.txt"], g["shares-22/share-2/upgraded-from-2.txt"] = from, from
	g["artifacts"] = `{"artifacts": [{"name": "base", "expired": true}, {"name": "share-1", "expired": false}, {"name": "share-2", "expired": false}]}`
	return c, g
}

// attest has an attestation made for the packages that are there.
func (g github) attest() {
	g["attested"] = ""
	for name, content := range g {
		if strings.HasPrefix(name, "packages/") {
			sum := sha256.Sum256([]byte(content))
			g["attested"] += hex.EncodeToString(sum[:]) + "\n"
		}
	}
}

// signed tells whether gpg was asked for a signature.
func (c *checkout) signed() bool { return strings.Contains(c.log(), "--clearsign") }

func TestReleaseWithTheBuildOfGitHub(t *testing.T) {
	c, g := tagged(t)
	c.github(g)
	c.env["GH_HOST"] = "ghe.example.com"
	out, err := c.run("release.sh", "1.2.0")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "the same as those that GitHub has built in "+testRepo) {
		t.Errorf("it does not name the repository:\n%s", out)
	}
	if !c.signed() || c.files("dist/repo")["/dist/repo/dists/stable/InRelease"] == "" {
		t.Errorf("no repository:\n%s", out)
	}
	if !strings.Contains(out, "https://github.com/"+testRepo+"/actions/runs/7") || strings.Contains(out, "WARNING: this release") {
		t.Errorf("it does not say what GitHub has built:\n%s", out)
	}
	// It only reads there.
	for line := range strings.Lines(c.log()) {
		if f := strings.Fields(line); f[0] == "gh" && !slices.Contains([]string{"--version", "api", "run", "attestation"}, f[1]) {
			t.Errorf("it called %q", line)
		}
	}
}

// Whoever can run workflows can attest a package of ours as often as he likes. gh looks at the newest 30 only,
// and would not find the right one behind them.
func TestManyAttestationsHideNothing(t *testing.T) {
	c, g := tagged(t)
	g["others"] = "200"
	c.github(g)
	if out, err := c.run("release.sh", "1.2.0"); err != nil || !c.signed() {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestReleaseStopsUnlessGitHubHasBuiltTheSame(t *testing.T) {
	other := strings.Repeat("ab", 20)
	for name, r := range map[string]struct {
		broken func(*checkout, github)
		want   string
	}{
		"GitHub does not answer": {func(c *checkout, _ github) { c.fail("gh", "/refs/tags/") }, "--without-github"},
		"the tag is not pushed":  {func(_ *checkout, g github) { g["tag"] = "" }, "git push"},
		"the tag was moved":      {func(_ *checkout, g github) { g["tag"] = other }, "another commit"},
		"no list of runs":        {func(c *checkout, _ github) { c.fail("gh", "run list") }, "--without-github"},
		"no run":                 {func(_ *checkout, g github) { g["runs"] = "[]" }, "not built"},
		"a run of a branch":      {func(_ *checkout, g github) { g["runs"] = runs([5]string{"7", "main", "completed", "success", "push"}) }, "not built"},
		"a run that goes on":     {func(_ *checkout, g github) { g["runs"] = runs([5]string{"7", "v1.2.0", "in_progress", "", "push"}) }, "gh run watch 7"},
		"a newer one goes on": {func(_ *checkout, g github) {
			g["runs"] = runs([5]string{"8", "v1.2.0", "queued", "", "push"}, finished)
		}, "gh run watch 8"},
		"a run that failed": {func(_ *checkout, g github) {
			g["runs"] = runs([5]string{"7", "v1.2.0", "completed", "failure", "push"})
		}, "failure"},
		"a run by hand": {func(_ *checkout, g github) {
			g["runs"] = runs([5]string{"7", "v1.2.0", "completed", "success", "workflow_dispatch"})
		}, "not built"},
		"an old gh":              {func(_ *checkout, g github) { g["version"] = "gh version 2.101.0 (2026-09-10)\n" }, "2.102.0"},
		"a gh without a version": {func(_ *checkout, g github) { g["version"] = "gh version DEV\n" }, "2.102.0"},
		"no packages any more":   {func(c *checkout, _ github) { c.fail("gh", "--name packages") }, "download"},
		"one package only":       {func(_ *checkout, g github) { delete(g, "packages/simple-panel_1.2.0_arm64.deb") }, "arm64"},
		"no attestation":         {func(_ *checkout, g github) { g["attested"] = "" }, "attestation"},
		"an attestation for other packages": {func(_ *checkout, g github) {
			g["packages/simple-panel_1.2.0_arm64.deb"] = "package arm65\n"
		}, "attestation"},
		"another workflow":         {func(_ *checkout, g github) { g["signer-workflow"] = testRepo + "/.github/workflows/other.yml" }, "attestation"},
		"a workflow of a branch":   {func(_ *checkout, g github) { g["source-ref"] = "refs/heads/main" }, "attestation"},
		"another commit":           {func(_ *checkout, g github) { g["source-digest"] = other }, "attestation"},
		"a changed workflow":       {func(_ *checkout, g github) { g["signer-digest"] = other }, "attestation"},
		"another computer":         {func(_ *checkout, g github) { g["runner"] = "self-hosted" }, "attestation"},
		"a repository of a friend": {func(c *checkout, _ github) { c.env["SP_GITHUB_REPO"] = "friend/simple-panel" }, "GitHub"},
		// Everything is as it should be, but the code has given something else there.
		"another byte": {func(_ *checkout, g github) {
			g["packages/simple-panel_1.2.0_arm64.deb"] = "package arm65\n"
			g.attest()
		}, "arm64"},
	} {
		t.Run(name, func(t *testing.T) {
			c, g := tagged(t)
			c.write("dist/repo/simple-panel-archive-keyring.asc", stubKeyring, 0o644)
			c.write("dist/repo/dists/stable/InRelease", "the published one", 0o644)
			c.write("dist/repo/install.sh", "repo_url='https://packages.example.com'\n", 0o755)
			before := c.files("dist/repo")
			r.broken(c, g)
			c.github(g)
			out, err := c.run("release.sh", "1.2.0")
			if err == nil || !strings.Contains(out, r.want) {
				t.Errorf("%v, want %q:\n%s", err, r.want, out)
			}
			if c.signed() || !maps.Equal(before, c.files("dist/repo")) {
				t.Errorf("it went on:\n%s", c.log())
			}
		})
	}
}

// To find out why they differ, one needs both.
func TestReleaseKeepsThePackagesThatDiffer(t *testing.T) {
	c, g := tagged(t)
	g["packages/simple-panel_1.2.0_amd64.deb"] = "something else"
	g.attest()
	c.github(g)
	out, err := c.run("release.sh", "1.2.0")
	if err == nil || !strings.Contains(out, "dist/release/1.2.0/github") {
		t.Errorf("%v\n%s", err, out)
	}
	files := c.files("dist/release")
	for name, want := range map[string]string{"": "package amd64\n", "github/": "something else"} {
		if got := files["/dist/release/1.2.0/"+name+"simple-panel_1.2.0_amd64.deb"]; got != want {
			t.Errorf("%q has %q, want %q", name, got, want)
		}
	}
}

// A fork without GitHub, or a day without it: only if somebody says so, and never unnoticed.
func TestReleaseWithoutGitHub(t *testing.T) {
	c, _ := tagged(t)
	out, err := c.run("release.sh", "--without-github", "1.2.0")
	if err != nil || !c.signed() {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Count(out, "WARNING: this release was not compared") != 2 {
		t.Errorf("no warning at the beginning and at the end:\n%s", out)
	}
	if strings.Contains(c.log(), "gh ") {
		t.Errorf("it asked GitHub:\n%s", c.log())
	}
	for _, args := range [][]string{{"1.2.0", "--without-github"}, {"--without-gitlab", "1.2.0"}, {"--without-github"}} {
		if out, err := c.run("release.sh", args...); err == nil || !strings.Contains(out, "usage") {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
}

func TestReleaseOfAFork(t *testing.T) {
	c, g := tagged(t)
	c.env["SP_GITHUB_REPO"] = "friend/simple-panel"
	g["repo"], g["signer-workflow"] = "friend/simple-panel", "friend/simple-panel/.github/workflows/release.yml"
	c.github(g)
	// A variable that was left in the shell would have another repository compared, unnoticed.
	const warning = "WARNING: SP_GITHUB_REPO"
	if out, err := c.run("release.sh", "1.2.0"); err != nil || !strings.Contains(out, warning) {
		t.Errorf("without an origin: %v\n%s", err, out)
	}
	for origin, warned := range map[string]bool{
		"https://notgithub.com/friend/simple-panel": true, "https://github.com/" + testRepo + ".git": true, "https://github.com/friend/simple-panel2": true,
		"https://github.com/friend/simple-panel.git": false, "https://github.com/friend/simple-panel": false,
		"git@github.com:friend/simple-panel.git": false, "ssh://git@github.com/Friend/Simple-Panel": false,
	} {
		c.git("config", "remote.origin.url", origin)
		if err := os.RemoveAll(filepath.Join(c.dir, "dist")); err != nil {
			t.Fatal(err)
		}
		if out, err := c.run("release.sh", "1.2.0"); err != nil || strings.Contains(out, warning) != warned {
			t.Errorf("origin %q: %v, want a warning: %v\n%s", origin, err, warned, out)
		}
	}
	c.env["SP_GITHUB_REPO"] = "https://github.com/friend/simple-panel"
	c.git("tag", "-d", "v1.2.0")
	c.git("tag", "v1.3.0")
	if out, err := c.run("release.sh", "1.3.0"); err == nil || !strings.Contains(out, "SP_GITHUB_REPO") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestPackagesAreBuiltFromTheTag(t *testing.T) {
	c, _ := tagged(t)
	out := filepath.Join(c.dir, "dist", "out")
	if text, err := c.run("build-packages.sh", "v1.2.0", out); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		want := "make deb ARCH=" + arch + " VERSION=1.2.0 OUT=" + out + " KEYRING=" + sourceKeyring + "\n"
		if !strings.Contains(c.log(), want) {
			t.Errorf("no %q in:\n%s", want, c.log())
		}
	}
	// GitHub says which commit its certificate will name.
	c.env["GITHUB_SHA"] = c.head()
	if text, err := c.run("build-packages.sh", "v1.2.0", out); err != nil {
		t.Errorf("%v\n%s", err, text)
	}
	delete(c.env, "GITHUB_SHA")
	// A pre-release sorts before its release.
	c.git("tag", "-d", "v1.2.0")
	c.git("tag", "v1.3.0-rc1")
	if text, err := c.run("build-packages.sh", "v1.3.0-rc1"); err != nil || !strings.Contains(c.log(), "VERSION=1.3.0~rc1 OUT=dist ") {
		t.Errorf("%v\n%s%s", err, text, c.log())
	}

	for name, b := range map[string]struct {
		broken func(*checkout)
		tag    string
		want   string
	}{
		"no tag":        {func(*checkout) {}, "", "usage"},
		"not a version": {func(c *checkout) { c.git("tag", "v1.2.0$(id)") }, "v1.2.0$(id)", "not a tag"},
		"another tag":   {func(*checkout) {}, "v1.3.0", "v1.2.0"},
		"a later commit": {func(c *checkout) {
			c.write("new", "x", 0o644)
			c.git("add", "new")
			c.git("commit", "-qm", "y")
		}, "v1.2.0", "must have the tag"},
		"two tags":                            {func(c *checkout) { c.git("tag", "v1.10.0") }, "v1.2.0", "v1.10.0"},
		"another commit than that of the run": {func(c *checkout) { c.env["GITHUB_SHA"] = strings.Repeat("ab", 20) }, "v1.2.0", "GITHUB_SHA"},
		"changed code":                        {func(c *checkout) { c.write("new", "x", 0o644) }, "v1.2.0", "not committed"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := tagged(t)
			b.broken(c)
			args := []string{b.tag}
			if b.tag == "" {
				args = nil
			}
			text, err := c.run("build-packages.sh", args...)
			if err == nil || !strings.Contains(text, b.want) || strings.Contains(c.log(), "make") {
				t.Errorf("%v, want %q:\n%s", err, b.want, text)
			}
		})
	}
}

// Whatever somebody has set for Go on his computer must not get into the package. Nor may it say
// where Go gets the packager, a toolchain or a linter: only the public database of checksums tells
// whether those are the right ones, and they run next to the key.
func TestTheSettingsOfGoDoNotCount(t *testing.T) {
	build := []string{"GOFLAGS", "GOAMD64", "GOARM64", "GOEXPERIMENT", "GOFIPS140", "GODEBUG"}
	network := []string{"GOPROXY", "GOSUMDB", "GONOSUMDB", "GONOSUMCHECK", "GOPRIVATE", "GONOPROXY", "GOINSECURE"}
	c := newCheckout(t)
	for _, name := range []string{"scripts/build-deb.sh", "Makefile"} {
		content, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		c.write(name, string(content), 0o755)
	}
	c.write("go.mod", "module x\n\ngo 1.27\n\ntoolchain go1.27.3\n", 0o644)
	c.program("go", stub+`env >"$dir/settings"
exit 1
`)
	c.git("init", "-q")
	c.git("add", "-A")
	c.git("commit", "-qm", "x")
	for _, name := range append(build, network...) {
		c.env[name] = "x"
	}
	maps.Copy(c.env, map[string]string{"GOTOOLCHAIN": "go1.99", "GOENV": "/x", "GOWORK": "/x", "ARCH": "amd64", "VERSION": "1.0.0"})

	settings := func(run func() (string, error)) string {
		t.Helper()
		if out, err := run(); err == nil {
			t.Errorf("it succeeded without Go:\n%s", out)
		}
		data, err := os.ReadFile(filepath.Join(c.bin, "settings"))
		if err != nil {
			t.Fatal(err)
		}
		return "\n" + string(data)
	}
	check := func(who, got string, unset []string) {
		t.Helper()
		for _, want := range []string{"GOTOOLCHAIN=go1.27.3", "GOENV=off"} {
			if !strings.Contains(got, "\n"+want+"\n") {
				t.Errorf("%s: no %s", who, want)
			}
		}
		for _, name := range unset {
			if strings.Contains(got, "\n"+name+"=x\n") {
				t.Errorf("%s: %s counts", who, name)
			}
		}
	}
	got := settings(func() (string, error) { return c.run("build-deb.sh") })
	check("build-deb.sh", got, slices.Concat(build, network))
	if !strings.Contains(got, "\nGOWORK=off\n") {
		t.Error("build-deb.sh: GOWORK counts")
	}
	check("make", settings(func() (string, error) {
		cmd := sysrun.Cmd{Path: "/usr/bin/make", Args: []string{"-C", c.dir, "vulncheck"}, Env: []string{"PATH=" + c.bin + ":" + os.Getenv("PATH")}}
		for k, v := range c.env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		result, err := sysrun.Exec{}.Run(t.Context(), cmd)
		return result.Stdout + result.Stderr, err
	}), network)
}

// The key in the source, which a package brings to the servers, is the one that the documentation
// names, and only its public part.
func TestTheKeyInTheSource(t *testing.T) {
	c := newCheckout(t)
	c.gpgHome()
	key, err := filepath.Abs(filepath.Join("..", sourceKeyring))
	if err != nil {
		t.Fatal(err)
	}
	documentation, err := os.ReadFile("../docs/installation.md")
	if err != nil {
		t.Fatal(err)
	}
	listed, primary := 0, false
	for line := range strings.Lines(c.tool("gpg", "--batch", "--with-colons", "--show-keys", key)) {
		f := strings.Split(line, ":")
		switch f[0] {
		case "sec":
			t.Error("it has a secret key")
		case "pub":
			primary = true
		case "fpr":
			if !primary {
				continue
			}
			primary = false
			listed++
			var groups []string
			for g := range slices.Chunk([]byte(f[9]), 4) {
				groups = append(groups, string(g))
			}
			want := strings.Join(groups[:5], " ") + "  " + strings.Join(groups[5:], " ")
			if !strings.Contains(string(documentation), want) {
				t.Errorf("docs/installation.md does not name the key %s", want)
			}
		}
	}
	if listed == 0 {
		t.Error("it has no key")
	}
}
