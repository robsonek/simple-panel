package setup

import (
	"os"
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

func TestMain(m *testing.M) {
	reloadWait, pollDelay, resultPause = 0, 0, 0
	sysruntest.WithoutSync()
	os.Exit(m.Run())
}
