//go:build !vm

// These tests run on the host and start no VM.
package vm

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeLima stands in for limactl. Every test passes in its VMs, and "delete" fails
// if $FAKE_DIR/undeletable exists.
const fakeLima = `#!/bin/sh
shift # --tty=false
echo "$*" >>"$FAKE_DIR/calls"
case "$*" in
"list "*.Status*) echo Stopped ;;
"list "*.Arch*) echo aarch64 ;;
"list "*) echo sp-base ;;
"delete "*) [ ! -e "$FAKE_DIR/undeletable" ] ;;
esac
`

// runScript runs a copy of run.sh with a fake limactl and a fake compiler. It
// returns the output, the exit status and the calls of limactl.
func runScript(t *testing.T, jobs, run string, undeletable bool) (out string, status int, calls string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"run.sh", "lima.yaml"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		write("repo/test/vm/"+name, string(data))
		if name == "lima.yaml" { // the base VM exists and is complete
			write("lima/sp-base/sp-ready", fmt.Sprintf("%x\n", sha256.Sum256(data)))
		}
	}
	write("bin/limactl", fakeLima)
	write("bin/go", "#!/bin/sh\n")
	if undeletable {
		write("undeletable", "")
	}

	cmd := exec.Command(filepath.Join(dir, "repo/test/vm/run.sh"), "test")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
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

func TestRunScriptRunsEveryTest(t *testing.T) {
	out, status, calls := runScript(t, "2", "TestA TestB TestC", false)
	if status != 0 {
		t.Errorf("status %d, output:\n%s", status, out)
	}
	if clones, deleted := strings.Count(calls, "clone "), strings.Count(calls, "delete "); clones != 3 || deleted != 3 {
		t.Errorf("%d VMs were started and %d deleted, want 3 of each:\n%s", clones, deleted, calls)
	}
}
