//go:build !vm

// These tests run on the host and start no VM.
package vm

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// fakeLima stands in for limactl. Every test passes in its VMs, and "delete" fails
// if $FAKE_DIR/undeletable exists. Tests named TestFails* fail.
// The first start of a VM fails as long as $FAKE_DIR/unstartable has something for it: a line that limactl says.
const fakeLima = `#!/bin/sh
shift # --tty=false
echo "$*" >>"$FAKE_DIR/calls"
case "$*" in
"list "*.Status*) echo Stopped ;;
"list "*.Arch*) echo aarch64 ;;
"list "*) echo sp-base ;;
"clone "*) [ ! -e "$FAKE_DIR/unclonable" ] || { echo "no space left"; exit 1; } ;;
"delete "*) [ ! -e "$FAKE_DIR/undeletable" ] ;;
"start "*) [ ! -s "$FAKE_DIR/unstartable" ] || { cat "$FAKE_DIR/unstartable" >&2; rm "$FAKE_DIR/unstartable"; exit 1; } ;;
*journalctl*) echo "what has happened" ;;
*-test.run=*TestFails*) exit 1 ;;
esac
`

// fakeBuildDeb stands in for build-deb.sh.
const fakeBuildDeb = `#!/bin/sh
mkdir -p "$OUT" && : >"$OUT/simple-panel_${VERSION}_$ARCH.deb"
`

// fakeBuildRepo stands in for build-repo.sh, and fakeGPG for gpg and gpgconf.
const (
	fakeBuildRepo = `#!/bin/sh
mkdir -p "$SP_REPO_DIR"
`
	fakeGPG = `#!/bin/sh
echo fpr:::::::::0123:
`
)

// fakeShasum says that every server for tests was downloaded already, and fakeTar unpacks
// nothing from these. It reads what it gets: run.sh has pipefail, and on a busy computer the echo
// before it would otherwise sometimes find nobody at the other end, and fail.
const (
	fakeCurl = "#!/bin/sh\necho 'a test must not download anything' >&2\nexit 1\n"

	fakeShasum = `#!/bin/sh
case "$*" in *--check*) cat >/dev/null; exit 0 ;; esac
exec /usr/bin/shasum "$@"
`
	fakeTar = `#!/bin/sh
[ "$1" != -xzf ] || exit 0
exec /usr/bin/tar "$@"
`

	// fakeGit has the clone of a release bring the script that makes its package.
	fakeGit = `#!/bin/sh
echo "git $*" >>"$FAKE_DIR/calls"
[ "$1" != clone ] || {
	for work in "$@"; do :; done
	mkdir -p "$work/scripts" && cp "$FAKE_DIR/repo/scripts/build-deb.sh" "$work/scripts/"
}
case "$*" in *" tag --list "*) printf 'v0.10.0-rc1\nv0.9.0\nv0.8.0\n' ;; esac
`
)

// runScript runs a copy of run.sh with a fake limactl, a fake compiler and packages
// without content. It returns the output, the exit status and the calls of limactl.
func runScript(t *testing.T, jobs, run string, undeletable bool, env ...string) (out string, status int, calls string) {
	t.Helper()
	return runScriptIn(t, t.TempDir(), jobs, run, undeletable, env...)
}

// runScriptIn is runScript with a directory that has files for fakeLima.
func runScriptIn(t *testing.T, dir, jobs, run string, undeletable bool, env ...string) (out string, status int, calls string) {
	t.Helper()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := sysruntest.WriteProgram(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	var template []byte // what the base VM was created from, see template_files in run.sh
	for _, name := range append(files, "run.sh", "lima.yaml", "lima-amd64.yaml") {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		write("repo/test/vm/"+name, string(data))
		if name == "lima.yaml" || name == "lima-amd64.yaml" && runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
			template = append(template, data...)
		}
	}
	write("lima/sp-base/sp-ready", fmt.Sprintf("%x\n", sha256.Sum256(template))) // the base VM exists and is complete
	write("bin/limactl", fakeLima)
	write("bin/go", "#!/bin/sh\n")
	write("bin/shasum", fakeShasum)
	write("bin/curl", fakeCurl)
	write("bin/tar", fakeTar)
	write("bin/git", fakeGit)
	write("bin/gpg", fakeGPG)
	write("bin/gpgconf", fakeGPG)
	write("repo/scripts/build-deb.sh", fakeBuildDeb)
	write("repo/scripts/build-repo.sh", fakeBuildRepo)
	if undeletable {
		write("undeletable", "")
	}

	cmd := exec.Command(filepath.Join(dir, "repo/test/vm/run.sh"), "test")
	cmd.Env = append(append(os.Environ(), env...), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
		"LIMA_HOME="+filepath.Join(dir, "lima"), "FAKE_DIR="+dir, "VERSION=test", "JOBS="+jobs, "RUN="+run)
	data, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data), cmd.ProcessState.ExitCode(), string(log)
}

// A VM that is left may still run, so no more than JOBS of them may add up.
func TestRunScriptStopsWhenAVMIsLeft(t *testing.T) {
	for jobs, want := range map[string]int{"1": 1, "2": 2} {
		out, status, calls := runScript(t, jobs, "TestA TestB TestC TestD", true)
		if status == 0 || !strings.Contains(out, "could not be deleted") || !strings.Contains(out, "Not run after the failure:") {
			t.Errorf("JOBS=%s: status %d, output:\n%s", jobs, status, out)
		}
		if got := strings.Count(calls, "clone "); got != want {
			t.Errorf("JOBS=%s: %d VMs were started, want %d:\n%s", jobs, got, want, calls)
		}
	}
}

// QEMU can end before the VM has begun, for example if somebody else has taken its port. That is no failure of the test. A VM that does
// not come up may be one, so it is not tried again.
func TestRunScriptStartsAVMOnceMore(t *testing.T) {
	for said, again := range map[string]bool{
		"[hostagent] Driver stopped due to error: `exit status 1`":        true,
		"panic: listen tcp 127.0.0.1:42721: bind: address already in use": true,
		"did not receive an event with the \"running\" status":            false,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "unstartable"), []byte(said+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, status, calls := runScriptIn(t, dir, "1", "TestA", false)
		if starts := strings.Count(calls, "start "); (status == 0) != again || strings.Contains(out, "was started once more") != again || again && starts != 2 || !again && starts != 1 {
			t.Errorf("%s: status %d, %d starts, output:\n%s", said, status, starts, out)
		}
	}
}

// On a computer that nobody looks at, all tests run, and what a failure leaves is there afterwards.
func TestRunScriptGoesOnForAListOfResults(t *testing.T) {
	dir := t.TempDir()
	results := filepath.Join(dir, "results.txt")
	out, status, calls := runScript(t, "2", "^TestFailsA$ ^TestB$ TestC ^TestFailsD$ ^TestE$", false, "SP_VM_RESULTS="+results, "SP_VM_OUT="+dir)
	if status == 0 || strings.Contains(out, "Not run after the failure") {
		t.Errorf("status %d, output:\n%s", status, out)
	}
	if clones, deleted := strings.Count(calls, "clone "), strings.Count(calls, "delete "); clones != 5 || deleted != 5 {
		t.Errorf("%d VMs were started and %d deleted, want 5 of each:\n%s", clones, deleted, calls)
	}
	data, err := os.ReadFile(results)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(data)) {
		name, result, seconds := strings.Fields(line)[0], strings.Fields(line)[1], strings.Fields(line)[2]
		if _, err := strconv.Atoi(seconds); err != nil {
			t.Errorf("%q has no seconds", line)
		}
		got = append(got, name+" "+result)
	}
	slices.Sort(got)
	if want := []string{"TestB ok", "TestC ok", "TestE ok", "TestFailsA FAIL", "TestFailsD FAIL"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	journals, err := filepath.Glob(dir + "/*/*.journal")
	if err != nil || len(journals) != 2 {
		t.Fatalf("%q, %v", journals, err)
	}
	if status == 3 {
		t.Error("the status says that a VM is left")
	}
	// Only those that have failed leave something.
	if logs, err := filepath.Glob(dir + "/*/*.log"); err != nil || len(logs) != 2 {
		t.Errorf("%q, %v", logs, err)
	}
	if outs, err := filepath.Glob(dir + "/*/*.out"); err != nil || len(outs) != 2 {
		t.Errorf("%q, %v", outs, err)
	}
	if data, err := os.ReadFile(journals[0]); err != nil || string(data) != "what has happened\n" {
		t.Errorf("%q, %v", data, err)
	}

	// Two tests that do not end their VMs are as many as there may be.
	dir = t.TempDir()
	out, status, calls = runScript(t, "2", "TestA TestB TestC TestD", true, "SP_VM_RESULTS="+results, "SP_VM_OUT="+dir)
	if clones := strings.Count(calls, "clone "); clones != 2 || status != 3 {
		t.Errorf("status %d, and %d VMs were started, although none could be deleted:\n%s", status, clones, out)
	}
	if logs, err := filepath.Glob(dir + "/*/*.log"); err != nil || len(logs) != 2 {
		t.Errorf("the logs of the VMs that are left: %q, %v", logs, err)
	}

	// One that could not even be cloned has no journal, and its log says why.
	fakes, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(fakes, "unclonable"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, status, _ = runScriptIn(t, fakes, "1", "TestA", false, "SP_VM_RESULTS="+results, "SP_VM_OUT="+dir)
	logs, err := filepath.Glob(dir + "/*/*.log")
	if err != nil || len(logs) != 1 || status != 1 {
		t.Fatalf("status %d, %q, %v\n%s", status, logs, err, out)
	}
	if data, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(data), "no space left") {
		t.Errorf("%q, %v", data, err)
	}
}

// A share of github.sh has tests for both bases. If a VM is left, the second ones must not come on top of it.
func TestAShareEndsIfAVMIsLeft(t *testing.T) {
	for status, want := range map[string]string{"0": "clean web ", "1": "clean web ", "3": "clean "} {
		dir := t.TempDir()
		write := func(name, content string) {
			t.Helper()
			path := filepath.Join(dir, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), sysruntest.WriteProgram(path, []byte(content), 0o755)); err != nil {
				t.Fatal(err)
			}
		}
		script, err := os.ReadFile("github.sh")
		if err != nil {
			t.Fatal(err)
		}
		write("repo/test/vm/github.sh", string(script))
		write("repo/test/vm/run.sh", `#!/bin/sh
[ "$1" != newest ] || { echo 1.1.0; exit; }
printf '%s ' "$BASE" >>"$FAKE_DIR/bases"
printf '%s ' "$SP_VM_NEWEST" >>"$FAKE_DIR/newest"
mkdir -p "$SP_VM_OUT/1" && echo why >"$SP_VM_OUT/1/$BASE.log" && echo large >"$SP_VM_OUT/1/vm.test"
exit "$STATUS"
`)
		write("bin/git", "#!/bin/sh\n[ \"$*\" = 'rev-parse -q --verify refs/tags/v1.1.0^{commit}' ] && echo its commit\n")
		write("bin/go", "#!/bin/sh\nprintf 'clean ^TestA$\\nweb ^TestB$\\n'\n")
		out := filepath.Join(dir, "out")
		cmd := exec.Command(filepath.Join(dir, "repo/test/vm/github.sh"), "run", out)
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"), "FAKE_DIR="+dir, "STATUS="+status, "SHARES=1", "SHARE=1", "TESTS=all")
		said, err := cmd.CombinedOutput()
		if (err == nil) != (status == "0") {
			t.Errorf("run.sh ends with %s: %v\n%s", status, err, said)
		}
		if bases, err := os.ReadFile(filepath.Join(dir, "bases")); err != nil || string(bases) != want {
			t.Errorf("run.sh ends with %s: it ran for %q, %v, want %q", status, bases, err, want)
		}
		if _, err := os.Stat(filepath.Join(out, "1/clean.log")); err != nil {
			t.Error(err)
		}
		// What the tests upgrade from is what scripts/github-tests.sh reads.
		if data, err := os.ReadFile(filepath.Join(out, "upgraded-from-1.txt")); err != nil || string(data) != "1.1.0 its commit\n" {
			t.Errorf("upgraded from %q, %v", data, err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "newest")); err != nil || strings.Trim(string(data), "1.0 ") != "" || !strings.HasPrefix(string(data), "1.1.0 ") {
			t.Errorf("run.sh was told to upgrade from %q, %v", data, err)
		}
		if _, err := os.Stat(filepath.Join(out, "1/vm.test")); err == nil {
			t.Error("the program stays")
		}
	}
}

func TestRunScriptRunsEveryTest(t *testing.T) {
	out, status, calls := runScript(t, "2", "TestA TestB TestC", false)
	if status != 0 {
		t.Errorf("status %d, output:\n%s", status, out)
	}
	if clones, deleted := strings.Count(calls, "clone "), strings.Count(calls, "delete "); clones != 3 || deleted != 3 {
		t.Errorf("%d VMs were started and %d deleted, want 3 of each:\n%s", clones, deleted, calls)
	}
}

// Which tests run is up to the pattern, not to the words in it.
func TestRunScriptBuildsPackagesForThoseWhoNeedThem(t *testing.T) {
	for pattern, want := range map[string]bool{
		"TestPackageInstall":         true,
		"^Test.*Install$":            true,
		"TestPa(ck|st)age.*/sub/x":   true,
		"TestSmokeIs.*|TestPack":     true,
		"TestSmokeIsCleanDebian13":   false,
		"^TestSmoke.*$/Package":      false,
		"TestSmokeIsCleanDebian13 .": true,
	} {
		out, status, calls := runScript(t, "1", pattern, false)
		if status != 0 {
			t.Fatalf("%s: status %d, output:\n%s", pattern, status, out)
		}
		if got := strings.Contains(calls, "simple-panel_old.deb") && strings.Contains(calls, "simple-panel_new.deb"); got != want {
			t.Errorf("%s: packages were built = %v, want %v", pattern, got, want)
		}
	}
}

func TestRunScriptBuildsTheReleaseForThoseWhoNeedIt(t *testing.T) {
	for pattern, want := range map[string]string{
		"^TestUpgradeFrom.*$":              "0.1.3 0.2.0 0.3.0 0.9.0",
		"TestUpgradeFrom020":               "0.2.0",
		"TestUpgradeFromTheNewestRelease$": "0.9.0",
		"TestPackageUpgrade":               "",
		"TestSmokeIsCleanDebian13":         "",
	} {
		out, status, calls := runScript(t, "1", pattern, false)
		if status != 0 {
			t.Fatalf("%s: status %d, output:\n%s", pattern, status, out)
		}
		var built []string
		for _, version := range []string{"0.1.3", "0.2.0", "0.3.0", "0.8.0", "0.9.0", "0.10.0-rc1"} {
			made, sent := strings.Contains(calls, "checkout --quiet --detach v"+version+"\n"), strings.Contains(calls, "/simple-panel_released-"+version+".deb ")
			if made != sent {
				t.Errorf("%s: %s was built: %t, and sent: %t", pattern, version, made, sent)
			}
			if sent {
				built = append(built, version)
			}
		}
		if got := strings.Join(built, " "); got != want {
			t.Errorf("%s: built %q, want %q:\n%s", pattern, got, want, calls)
		}
	}
}

func TestRunScriptTakesTheReleaseThatItIsTold(t *testing.T) {
	const upgrade = "TestUpgradeFromTheNewestRelease"
	out, status, calls := runScript(t, "1", upgrade, false, "SP_VM_NEWEST=0.8.0")
	if status != 0 || !strings.Contains(calls, "/simple-panel_released-0.8.0.deb ") || strings.Contains(calls, "released-0.9.0") {
		t.Errorf("status %d, output:\n%s\n%s", status, out, calls)
	}
	// Before the first release there is nothing to upgrade from. The others run nevertheless.
	out, status, calls = runScript(t, "2", "TestSmokeIsCleanDebian13 "+upgrade+" TestPackageInstall", false, "SP_VM_NEWEST=none")
	if status != 0 || !strings.Contains(out, "LEFT OUT: "+upgrade) || strings.Contains(calls, "released") || strings.Count(calls, "-test.run=") != 2 {
		t.Errorf("status %d, output:\n%s\n%s", status, out, calls)
	}
}

func TestRunScriptBuildsRepositoriesForThoseWhoNeedThem(t *testing.T) {
	for pattern, want := range map[string]bool{
		"^Test.*LocalRepo$":        true,
		"TestSmokeIsCleanDebian13": false,
	} {
		out, status, calls := runScript(t, "1", pattern, false)
		if status != 0 {
			t.Fatalf("%s: status %d, output:\n%s", pattern, status, out)
		}
		if got := strings.Contains(calls, "repos.tar"); got != want {
			t.Errorf("%s: repositories were built = %v, want %v", pattern, got, want)
		}
	}
}

func TestRunScriptGetsServersForThoseWhoNeedThem(t *testing.T) {
	for pattern, want := range map[string][2]bool{
		"^Test.*ForSites$":         {true, false},
		"^TestB.*Restore$":         {false, true},
		"TestSmokeIsCleanDebian13": {false, false},
	} {
		out, status, calls := runScript(t, "1", pattern, false)
		if status != 0 {
			t.Fatalf("%s: status %d, output:\n%s", pattern, status, out)
		}
		if got := [2]bool{strings.Contains(calls, "/pebble "), strings.Contains(calls, "/versitygw ")}; got != want {
			t.Errorf("%s: ACME and S3 server = %v, want %v:\n%s", pattern, got, want, calls)
		}
	}
}
