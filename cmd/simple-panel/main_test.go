package main

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestVersionPrintsBuildVersion(t *testing.T) {
	old := version
	version = "1.2.3"
	t.Cleanup(func() { version = old })

	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %q)", code, stderr.String())
	}
	if got := stdout.String(); got != "1.2.3\n" {
		t.Errorf("stdout = %q, want %q", got, "1.2.3\n")
	}
}

func TestHelpIsNoError(t *testing.T) {
	for _, arg := range []string{"--help", "-h", "help"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{arg}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.HasPrefix(stdout.String(), "usage: simple-panel") || stderr.Len() != 0 {
			t.Errorf("%s: %d %q %q", arg, code, stdout.String(), stderr.String())
		}
	}
}

// Every command that somebody is told to run needs root, but for those of the user of a site, see ownUsage.
func TestMessagesSaySudo(t *testing.T) {
	without := regexp.MustCompile(`[Rr]un(ning)?:? (\\?")?simple-panel |[^e]: (simple-panel|fail2ban-client) [a-z]|until \\"simple-panel`)
	for _, dir := range []string{".", "../../internal"} {
		if err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".html") && (!strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go")) {
				return err
			}
			data, err := os.ReadFile(path)
			for i, line := range strings.Split(string(data), "\n") {
				if !strings.HasPrefix(strings.TrimSpace(line), "//") && without.MatchString(line) {
					t.Errorf("%s:%d: %s", path, i+1, strings.TrimSpace(line))
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// It looks at the file of the package of nginx, which no site is in, and calls every mistake right.
func TestNobodyIsToldToTestTheWrongFile(t *testing.T) {
	wrong := regexp.MustCompile(`sudo nginx -t|nginx -t *(&&|&amp;&amp;)|systemctl reload nginx`)
	files := []string{"../../README.md"}
	for _, pattern := range []string{"../../docs/*.md", "../../internal/web/templates/*.html"} {
		found, err := filepath.Glob(pattern)
		if err != nil || len(found) == 0 {
			t.Fatal(pattern, err)
		}
		files = append(files, found...)
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if wrong.MatchString(line) && !strings.Contains(line, "looks at another file") {
				t.Errorf("%s:%d: %s", path, i+1, line)
			}
		}
	}
	var stderr bytes.Buffer
	if code := run([]string{"nginx"}, nil, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "nginx reload") {
		t.Errorf("%d %s", code, stderr.String())
	}
}

func TestUnknownCommandIsRejected(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"frobnicate"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), `unknown command "frobnicate"`) {
		t.Errorf("stderr = %q, want it to name the unknown command", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

func TestMissingCommandPrintsUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "usage: simple-panel") {
		t.Errorf("stderr = %q, want a usage line", stderr.String())
	}
}

// Whoever does not know a command looks here first.
func TestUsageNamesEveryCommandForBackups(t *testing.T) {
	_, line, _ := strings.Cut(usage, "simple-panel backup ")
	line, _, _ = strings.Cut(line, "\n")
	named := strings.Split(line, " | ")
	for _, match := range regexp.MustCompile(`simple-panel backup ([a-z-]+)`).FindAllStringSubmatch(backupUsage, -1) {
		if !slices.Contains(named, match[1]) {
			t.Errorf("the usage has no backup %s: %s", match[1], line)
		}
	}
}

func TestTelemetryCommandKnowsItsArguments(t *testing.T) {
	for _, args := range [][]string{{"on"}, {"allow", "now"}, {"--help"}, {""}} {
		var stderr bytes.Buffer
		if code := run(append([]string{"telemetry"}, args...), nil, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "telemetry allow") {
			t.Errorf("%q: %d %s", args, code, stderr.String())
		}
	}
	if os.Geteuid() == 0 {
		return // it would change this computer
	}
	for _, args := range [][]string{nil, {"allow"}, {"block"}} {
		var stderr bytes.Buffer
		if code := run(append([]string{"telemetry"}, args...), nil, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "as root") {
			t.Errorf("%q: %d %s", args, code, stderr.String())
		}
	}
}
