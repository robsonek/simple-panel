package scripts

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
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
		if err := sysruntest.WriteProgram(filepath.Join(s.bin, name), []byte(body), 0o755); err != nil {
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

// sandbox is a rendered install.sh that writes to a directory of the test
// instead of /etc and /usr, on a server whose apt-get does what the test says.
type sandbox struct {
	server
	t                        *testing.T
	script, tmp              string
	keyring, source, pinning string
	terminal                 string // what somebody types
}

func newSandbox(t *testing.T, aptGet string) sandbox {
	t.Helper()
	root := t.TempDir()
	s := sandbox{server: newServer(t, "0", "debian", "13", "amd64"), t: t, tmp: filepath.Join(root, "tmp"),
		keyring: filepath.Join(root, "keyring.asc"), source: filepath.Join(root, "simple-panel.sources"), pinning: filepath.Join(root, "simple-panel.pref"), terminal: filepath.Join(root, "tty")}
	s.types("y\n")
	if err := os.Mkdir(s.tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	s.script = renderedInstall(t)
	for name, path := range map[string]string{"keyring": s.keyring, "source_list": s.source, "preferences": s.pinning, "terminal": s.terminal} {
		line := regexp.MustCompile(`(?m)^` + name + `=.*$`)
		if !line.MatchString(s.script) {
			t.Fatalf("install.sh sets no %s", name)
		}
		s.script = line.ReplaceAllString(s.script, name+"="+path)
	}
	// These really work here.
	for name, body := range map[string]string{
		"cat": "exec /bin/cat \"$@\"", "cp": "exec /bin/cp \"$@\"", "rm": "exec /bin/rm \"$@\"",
		"mktemp":  "exec /usr/bin/mktemp -d '" + s.tmp + "/saved.XXXXXX'",
		"apt-get": aptGet,
	} {
		script := "#!/bin/sh\necho \"" + name + " $*\" >>'" + s.log + "'\n" + body + "\n"
		if err := sysruntest.WriteProgram(filepath.Join(s.bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func (s sandbox) types(answer string) {
	s.t.Helper()
	if err := os.WriteFile(s.terminal, []byte(answer), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// One question comes before anything changes, and nothing but a yes goes on.
func TestInstallAsksFirst(t *testing.T) {
	const question = "Is this a fresh Debian 13? SimplePanel sets up this server in its own way and overwrites\nthe settings that are there. [y/N] "
	for name, tt := range map[string]struct {
		answer       string
		prepare      func(s sandbox)
		args         []string
		asks, goesOn bool
	}{
		"yes":               {answer: "Yes\n", asks: true, goesOn: true},
		"y":                 {answer: "y\n", asks: true, goesOn: true},
		"no":                {answer: "n\n", asks: true},
		"only return":       {answer: "\n", asks: true},
		"the end":           {asks: true},
		"something else":    {answer: "yellow\n", asks: true},
		"no terminal":       {prepare: func(s sandbox) { os.Remove(s.terminal) }},
		"interrupted":       {answer: "n\n", prepare: func(s sandbox) { os.WriteFile(s.source, []byte("x"), 0o600) }, goesOn: true},
		"without questions": {answer: "n\n", args: []string{"--non-interactive", "--email", "a@example.com"}, goesOn: true},
	} {
		s := newSandbox(t, "exit 0")
		s.types(tt.answer)
		if tt.prepare != nil {
			tt.prepare(s)
		}
		out, ran, err := s.run(t, s.script, tt.args...)
		if strings.Contains(out, question) != tt.asks || (err == nil) != tt.goesOn || strings.Contains(ran, "apt-get") != tt.goesOn || strings.Contains(ran, "simple-panel setup") != tt.goesOn {
			t.Errorf("%s: %v\n%s\n%s", name, err, out, ran)
		}
		if !tt.goesOn && (s.files() != [3]string{} || !strings.Contains(out, "nothing was changed") && name != "no terminal") {
			t.Errorf("%s: something was changed: %s", name, out)
		}
	}
}

// files are those install.sh writes; "" means that one is not there.
func (s sandbox) files() [3]string {
	var content [3]string
	for i, path := range []string{s.keyring, s.pinning, s.source} {
		data, _ := os.ReadFile(path)
		content[i] = string(data)
	}
	return content
}

func (s sandbox) checkNoTemporaryFiles() {
	s.t.Helper()
	if left, _ := os.ReadDir(s.tmp); len(left) > 0 {
		s.t.Errorf("left in the temporary directory: %v", left)
	}
}

// The wait for another apt reads its message, which must therefore be English
// whatever the language of the administrator is.
func TestInstallWaitsForAptInAnyLanguage(t *testing.T) {
	s := newSandbox(t, `case "$*" in *update*)
	if [ "$LC_ALL" != C.UTF-8 ]; then echo "E: Nie mo\305\274na uzyska\304\207 blokady"; exit 100; fi
	if [ ! -e "$0.waited" ]; then : >"$0.waited"; echo "E: Could not get lock /var/lib/apt/lists/lock"; exit 100; fi ;;
esac`)
	s.script = strings.Replace(s.script, "set -euo pipefail\n", "set -euo pipefail\nexport LANG=pl_PL.UTF-8 LC_ALL=pl_PL.UTF-8\n", 1)
	out, ran, err := s.run(t, s.script)
	if err != nil || !strings.Contains(out, "waiting") || !strings.Contains(ran, "sleep 5") {
		t.Errorf("%v\n%s\n%s", err, out, ran)
	}
}

func TestInstallSaysWhyTheRepositoryIsRefused(t *testing.T) {
	for _, cause := range []string{
		"W: OpenPGP signature verification failed: Missing key 0123",
		"E: Failed to fetch https://packages.example.com/dists/stable/InRelease  Could not resolve host",
	} {
		s := newSandbox(t, "echo '"+cause+"'; exit 100")
		out, _, err := s.run(t, s.script)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		last := lines[len(lines)-1]
		if err == nil || !strings.Contains(last, "cannot read or verify") || !strings.Contains(last, cause[3:]) {
			t.Errorf("%v, the last line:\n%s", err, last)
		}
		if s.files() != [3]string{} {
			t.Errorf("files are left: %q", s.files())
		}
		s.checkNoTemporaryFiles()
	}
}

// Another file with the same repository and another key stops apt altogether.
func TestInstallLeavesAptUsable(t *testing.T) {
	s := newSandbox(t, `case "$*" in *indextargets*) echo "E: Conflicting values set for option Signed-By regarding source https://packages.example.com" >&2; exit 100 ;; esac`)
	out, ran, err := s.run(t, s.script)
	if err == nil || !strings.Contains(out, "together with the other sources of this server: Conflicting values set") || strings.Contains(ran, " install ") {
		t.Errorf("%v\n%s\n%s", err, out, ran)
	}
	if s.files() != [3]string{} {
		t.Errorf("files are left: %q", s.files())
	}
	s.checkNoTemporaryFiles()
}

// The daily run of apt also locks the downloads, for which apt has no time limit.
func TestInstallWaitsAlsoForTheDownloads(t *testing.T) {
	s := newSandbox(t, `case "$*" in *" install "*)
	case "$*" in *--force-confdef*--force-confold*) ;; *) exit 1 ;; esac
	if [ ! -e "$0.waited" ]; then : >"$0.waited"; echo "E: Could not get lock /var/cache/apt/archives/lock" >&2; exit 100; fi
	echo "Setting up simple-panel" ;;
esac`)
	out, ran, err := s.run(t, s.script)
	if err != nil || !strings.Contains(out, "waiting") || !strings.Contains(out, "Setting up simple-panel") || strings.Count(ran, "simple-panel setup") != 1 {
		t.Errorf("%v\n%s\n%s", err, out, ran)
	}
}

// What restoring the files turns off must be on again for the rest.
func TestInstallKeepsStoppingAtFailures(t *testing.T) {
	s := newSandbox(t, "exit 0")
	script := strings.Replace(s.script, "\tadd_repository\n", "\tadd_repository\n\techo \"options: $-\"\n", 1)
	out, _, err := s.run(t, script)
	options := regexp.MustCompile(`options: (\S+)`).FindStringSubmatch(out)
	if err != nil || options == nil || !strings.Contains(options[1], "e") {
		t.Errorf("%v\n%s", err, out)
	}
}

// Ctrl-C or a dropped connection while apt reads the new repository.
func TestInstallInterruptedPutsThePreviousFilesBack(t *testing.T) {
	for _, signal := range []string{"INT", "TERM", "HUP"} {
		for _, previous := range [][3]string{{}, {"old key\n", "old pin\n", "old source\n"}} {
			// The whole process group gets the signal, as from a terminal.
			s := newSandbox(t, "kill -"+signal+" 0; /bin/sleep 5")
			for i, path := range []string{s.keyring, s.pinning, s.source} {
				if previous[i] != "" {
					if err := os.WriteFile(path, []byte(previous[i]), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			out, _, err := s.run(t, s.script)
			if err == nil {
				t.Errorf("%s: it succeeded:\n%s", signal, out)
			}
			if got := s.files(); got != previous {
				t.Errorf("%s: the files are %q, want %q", signal, got, previous)
			}
			s.checkNoTemporaryFiles()
		}
	}
}

// A dropped connection brings more than one signal: sudo sends HUP and then TERM, and
// bash passes on a HUP that ends a process substitution.
func TestInstallInterruptedAgainPutsThePreviousFilesBack(t *testing.T) {
	for name, aptGet := range map[string]string{
		"interrupted": "kill -HUP 0; /bin/sleep 5",
		"refused":     "exit 100",
	} {
		for _, previous := range [][3]string{{}, {"old key\n", "old pin\n", "old source\n"}} {
			s := newSandbox(t, aptGet)
			for i, path := range []string{s.keyring, s.pinning, s.source} {
				if previous[i] != "" {
					if err := os.WriteFile(path, []byte(previous[i]), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			// The next signal arrives when the script begins to put the files back. The HUP of
			// bash may come here too, so the output comes first.
			const begin = "restore_files() {\n"
			script := strings.Replace(s.script, begin, begin+"\t[[ -n ${again-} ]] || { echo again; again=yes; kill -TERM $$; }\n", 1)
			out, _, err := s.run(t, script)
			if err == nil || !strings.Contains(out, "again\n") {
				t.Errorf("%s: %v\n%s", name, err, out)
			}
			if got := s.files(); got != previous {
				t.Errorf("%s: the files are %q, want %q", name, got, previous)
			}
			s.checkNoTemporaryFiles()
		}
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
