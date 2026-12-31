package setup

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// The setup looks at nothing but this, and changes nothing before.
func TestOnlyDebian13(t *testing.T) {
	for name, change := range map[string]func(h *host){
		"Ubuntu": func(h *host) {
			h.write("/etc/os-release", "PRETTY_NAME=\"Ubuntu 24.04\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n")
		},
		"a derivative": func(h *host) {
			h.write("/etc/os-release", "PRETTY_NAME=\"Other 13\"\nID=other\nID_LIKE=debian\nVERSION_ID=\"13\"\n")
		},
		"Debian 12": func(h *host) {
			h.write("/etc/os-release", "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=debian\nVERSION_ID=\"12\"\n")
		},
		"Debian testing":       func(h *host) { h.write("/etc/os-release", "PRETTY_NAME=\"Debian GNU/Linux forky/sid\"\nID=debian\n") },
		"another architecture": func(h *host) { h.arch = "riscv64" },
	} {
		h := newHost(t)
		change(h)
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "SimplePanel needs Debian 13 (trixie) on amd64 or arm64, and this is ") || !strings.Contains(err.Error(), "Nothing was changed") || len(h.lines()) != 1 {
			t.Errorf("%s: %v, ran %q", name, err, h.lines())
		}
	}
}

// In one, systemd goes on without the parts of a sandbox that it does not get, and says so only in its log.
func TestNoContainer(t *testing.T) {
	h := newHost(t)
	h.container = "lxc"
	before := h.snapshot()
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "does not work in a container, and this is one (lxc)") || !strings.Contains(err.Error(), "Nothing was changed") || !maps.Equal(before, h.snapshot()) {
		t.Errorf("%v", err)
	}
}

// A netinst without an SSH server gets one, but only once fail2ban is there: a password of a user may be easy to guess.
func TestAServerWithoutSSHGetsItAfterFail2ban(t *testing.T) {
	h := newHost(t)
	h.remove("/usr/sbin/sshd")
	h.remove("/proc/650")
	h.units[sshService] = "inactive"
	delete(h.packages, sshPackage)
	h.mustSetup(answers())
	guard := slices.IndexFunc(h.lines(), func(line string) bool {
		return strings.Contains(line, "install ") && strings.Contains(line, " fail2ban ")
	})
	if server := h.ran("/test/install " + sshPackage); guard < 0 || server < guard || h.active(sshService) != "active" || !strings.Contains(h.read(sshDropIn), "ExposeAuthInfo yes") {
		t.Errorf("fail2ban comes at %d, and SSH at %d:\n%s", guard, server, h.out)
	}
}

func TestMain(m *testing.M) {
	reloadWait, pollDelay, resultPause = 0, 0, 0
	sysruntest.WithoutSync()
	os.Exit(m.Run())
}
