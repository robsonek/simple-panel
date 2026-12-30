package setup

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
)

const setNTP = timedatectl + " set-ntp true"

const swapOn = systemctl + " enable --now " + swapUnit

func (h *host) hasSwap() bool {
	return strings.Contains(h.read("/proc/swaps"), swapFile+" ") && h.enabled[swapUnit] == "" && strings.Contains(h.optional(agent.SwapPath), "\nWhat="+swapFile+"\n")
}

func TestSetupSetsTheClockAndMakesSwap(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	if lines := h.lines(); !h.hasSwap() || !slices.Contains(lines, mkswap+" --size 2G --file "+swapFile) || !slices.Contains(lines, setNTP) || h.packages["systemd-timesyncd"] != "" {
		t.Errorf("ran %q", lines)
	}
	if conf := h.read(mariadbConf); !strings.Contains(conf, "\ninnodb_buffer_pool_size = 384M\n") { // a quarter of 1976 MB, in steps
		t.Error(conf)
	}
	// A later run makes nothing twice.
	did := len(h.lines())
	h.mustSetup(answers())
	if again := h.lines()[did:]; slices.Contains(again, swapOn) || slices.ContainsFunc(again, func(line string) bool { return strings.HasPrefix(line, mkswap) }) {
		t.Errorf("twice: %q", again)
	}
}

// Whatever a run that was cut off has left, or somebody has turned off, the next one brings the swap back.
func TestSetupGoesOnWithSwap(t *testing.T) {
	for name, change := range map[string]func(h *host){
		"half a file":             func(h *host) { h.write("/proc/swaps", "Filename\n"); h.write(swapFile, "half") },
		"on until the next start": func(h *host) { h.enabled[swapUnit] = "disabled" },
		"without its unit":        func(h *host) { h.remove(agent.SwapPath) },
		"off":                     func(h *host) { h.write("/proc/swaps", "Filename\n") },
	} {
		h := newHost(t)
		h.mustSetup(answers())
		change(h)
		h.mustSetup(answers())
		if !h.hasSwap() || strings.Contains(h.read(swapFile), "half") {
			t.Errorf("%s: %q, %q", name, h.read("/proc/swaps"), h.read(swapFile))
		}
	}
}

// Somebody has turned the swap off until the next start of the server, and the disk has filled up since. The file stays. If it cannot be
// used, or others could read it, no unit is left that looks for it.
func TestSetupKeepsTheFileOfTheSwap(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(h *host) error
		stays  bool
	}{
		"as it was":             {func(*host) error { return nil }, true},
		"half a file":           {func(h *host) error { h.write(swapFile, "half"); return nil }, false},
		"readable by everybody": {func(h *host) error { return os.Chmod(h.at(swapFile), 0o644) }, false},
	} {
		h := newHost(t)
		h.mustSetup(answers())
		h.write("/proc/swaps", "Filename\n")
		h.free = 1 << 30
		if err := tt.change(h); err != nil {
			t.Fatal(err)
		}
		h.mustSetup(answers())
		if tt.stays != h.hasSwap() || tt.stays != (h.optional(swapFile) == "swap") || tt.stays == (h.enabled[swapUnit] == "disabled") {
			t.Errorf("%s: %q, %q, the unit is %q", name, h.read("/proc/swaps"), h.optional(swapFile), h.enabled[swapUnit])
		}
	}
}

func TestSetupWithoutSwap(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(h *host)
		says   string
	}{
		"too little room": {func(h *host) { h.free = swapRoom - 1 }, "There is no swap, because the disk with / has less than 6 GB left"},
		"it fails":        {func(h *host) { h.fail[swapOn] = "swapon failed: Invalid argument" }, "Warning: this server has no swap: "},
		"a disk for it":   {func(h *host) { h.write("/proc/swaps", "Filename\n/dev/vda2 partition 1 0 -2\n") }, ""},
		"another file":    {func(h *host) { h.write("/proc/swaps", "Filename\n/swapfile2 file 1 0 -2\n") }, ""},
	} {
		h := newHost(t)
		tt.change(h)
		h.mustSetup(answers())
		if h.optional(swapFile) != "" || h.optional(agent.SwapPath) != "" && h.enabled[swapUnit] != "disabled" || !strings.Contains(h.out.String(), tt.says) {
			t.Errorf("%s: %q\n%s", name, h.enabled[swapUnit], h.out)
		}
	}
}

// Whoever ends the setup while systemd turns the swap on leaves no unit that looks for a file at each start of the server. If it
// cannot be turned off, the kernel may use the file.
func TestSetupIsEndedWhileItTurnsOnTheSwap(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		h := newHost(t)
		ctx, cancel := context.WithCancel(t.Context())
		h.fail[swapOn] = "signal: terminated"
		h.before = func(line string) {
			if line == swapOn {
				delete(h.enabled, swapUnit) // so far it got
				cancel()
			}
		}
		if stuck {
			h.fail["disable --now "+swapUnit] = "no answer"
		}
		if err := h.swap(ctx); err == nil || !strings.Contains(err.Error(), "signal: terminated") {
			t.Errorf("stuck %v: %v", stuck, err)
		}
		if (h.optional(swapFile) != "") != stuck || (h.enabled[swapUnit] == "disabled") == stuck {
			t.Errorf("stuck %v: the unit is %q, and the file has %q", stuck, h.enabled[swapUnit], h.optional(swapFile))
		}
	}
}

func TestSetupInstallsAProgramForTheClock(t *testing.T) {
	h := newHost(t)
	h.before = func(string) {
		if h.packages["systemd-timesyncd"] == "" {
			h.fail[setNTP] = "NTP not supported"
		} else {
			delete(h.fail, setNTP)
		}
	}
	h.mustSetup(answers())
	if h.packages["systemd-timesyncd"] != "installed" {
		t.Error("it is not installed")
	}

	// Without one, the server gets everything else.
	h = newHost(t)
	h.fail[setNTP] = "NTP not supported"
	h.mustSetup(answers())
	if !strings.Contains(h.out.String(), "Warning: nothing sets the clock of this server: ") || !h.hasSwap() {
		t.Error(h.out)
	}
}
