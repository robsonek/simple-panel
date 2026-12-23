package scripts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const testRepoKey = "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nmDMEtest\n-----END PGP PUBLIC KEY BLOCK-----"

func installScript(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// renderedInstall is install.sh as build-repo.sh publishes it.
func renderedInstall(t *testing.T) string {
	t.Helper()
	return strings.NewReplacer("@SP_REPO_URL@", "https://packages.example.com", "@SP_REPO_KEY@", testRepoKey).Replace(installScript(t))
}

// server imitates the machine install.sh runs on: a PATH with programs that
// record that they ran and do nothing else.
type server struct {
	bin, log string
}

func newServer(t *testing.T, uid, id, version, arch string) server {
	t.Helper()
	dir := t.TempDir()
	s := server{filepath.Join(dir, "bin"), filepath.Join(dir, "log")}
	if err := os.Mkdir(s.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	names := []string{"apt-get", "apt-cache", "cat", "chmod", "cp", "curl", "dpkg", "grep", "id", "install", "ln", "mkdir", "mktemp", "mv", "rm", "simple-panel", "sleep", "tee", "touch"}
	for _, name := range names {
		body := "#!/bin/sh\necho \"" + name + " $*\" >>'" + s.log + "'\n"
		switch name {
		case "id":
			body += "echo " + uid + "\n"
		case "dpkg":
			body += "echo " + arch + "\n"
		case "grep":
			// grep -qx PATTERN /etc/os-release
			body += "case $2 in ID=" + id + "|'VERSION_ID=\"" + version + "\"') exit 0 ;; esac\nexit 1\n"
		}
		if err := os.WriteFile(filepath.Join(s.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// run pipes a script into bash, as "curl … | sudo bash" does.
func (s server) run(t *testing.T, script string, args ...string) (output, ran string, err error) {
	t.Helper()
	os.Remove(s.log)
	result, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{
		Path:  "/bin/bash",
		Args:  append([]string{"-s", "--"}, args...),
		Env:   []string{"PATH=" + s.bin},
		Stdin: strings.NewReader(script),
	})
	log, _ := os.ReadFile(s.log)
	return result.Stdout + result.Stderr, string(log), err
}

func TestInstallRefusesAnUnrenderedCopy(t *testing.T) {
	out, ran, err := newServer(t, "0", "debian", "13", "amd64").run(t, installScript(t))
	if err == nil || !strings.Contains(out, "template") {
		t.Errorf("an unrendered install.sh: %v\n%s", err, out)
	}
	if ran != "" {
		t.Errorf("it ran:\n%s", ran)
	}
}

func TestInstallChecksTheServer(t *testing.T) {
	for name, c := range map[string]struct{ uid, id, version, arch, want string }{
		"not root":           {"1000", "debian", "13", "amd64", "root"},
		"another system":     {"0", "ubuntu", "13", "amd64", "Debian 13"},
		"an older Debian":    {"0", "debian", "12", "amd64", "Debian 13"},
		"another processor":  {"0", "debian", "13", "armhf", "amd64 or arm64"},
		"another processor2": {"0", "debian", "13", "riscv64", "amd64 or arm64"},
	} {
		t.Run(name, func(t *testing.T) {
			out, ran, err := newServer(t, c.uid, c.id, c.version, c.arch).run(t, renderedInstall(t))
			if err == nil || !strings.Contains(out, c.want) {
				t.Errorf("%v\n%s", err, out)
			}
			for line := range strings.Lines(ran) {
				if program, _, _ := strings.Cut(line, " "); program != "id" && program != "grep" && program != "dpkg" {
					t.Errorf("it ran %s", line)
				}
			}
		})
	}
}

// A download that is cut short must not run anything.
func TestInstallTruncatedDoesNothing(t *testing.T) {
	// The processor is unsupported, so that even the whole script stops before
	// it writes anything on the machine of this test.
	s := newServer(t, "0", "debian", "13", "armhf")
	script := renderedInstall(t)
	if _, ran, _ := s.run(t, script, "--email", "a@example.com"); !strings.Contains(ran, "dpkg") {
		t.Fatalf("the whole script ran nothing, so this test proves nothing:\n%s", ran)
	}
	var cuts []int
	for n := 0; n < len(script); n += 100 {
		cuts = append(cuts, n)
	}
	// And at every byte of the end, where the call is.
	for n := len(script) - 100; n < len(strings.TrimRight(script, "\n")); n++ {
		cuts = append(cuts, n)
	}
	for _, n := range cuts {
		if out, ran, _ := s.run(t, script[:n], "--email", "a@example.com"); ran != "" {
			t.Errorf("cut after %d bytes, it ran:\n%s%s\nend of the script: %q", n, ran, out, script[max(0, n-40):n])
		}
	}
}
