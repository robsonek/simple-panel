//go:build vm

// Package vm holds the tests that run as root inside a disposable Debian 13 VM.
// Run them from the host with: make vm-test RUN=TestName
package vm

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestSmokeIsCleanDebian13(t *testing.T) {
	release, err := os.ReadFile("/etc/os-release")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(strings.Split(string(release), "\n"), "VERSION_CODENAME=trixie") {
		t.Errorf("/etc/os-release is not Debian trixie:\n%s", release)
	}

	if uid := os.Geteuid(); uid != 0 {
		t.Errorf("euid = %d, want 0", uid)
	}

	// The exit status is non-zero for "degraded", so only the output matters.
	out, err := exec.Command("systemctl", "is-system-running", "--wait").Output()
	if state := strings.TrimSpace(string(out)); state != "running" && state != "degraded" {
		t.Errorf("systemctl is-system-running = %q (%v), want running or degraded", state, err)
	}
}

func TestSmokeBinaryIsInstalled(t *testing.T) {
	out, err := exec.Command("/usr/bin/simple-panel", "version").CombinedOutput()
	if err != nil {
		t.Fatalf("simple-panel version: %v\n%s", err, out)
	}
	// "dev" would mean the binary was built without -ldflags "-X main.version=...".
	if v := strings.TrimSpace(string(out)); v == "" || v == "dev" {
		t.Errorf("simple-panel version = %q, want the build version", v)
	}
}
