package setup

import (
	"slices"
	"strings"
	"testing"
)

const setNTP = timedatectl + " set-ntp true"

func TestSetupSetsTheClockAndMakesSwap(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	const withSwap = "UUID=1 / ext4 rw 0 1" + swapLine
	if got := h.read(fstab); got != withSwap {
		t.Errorf("fstab: %q", got)
	}
	if lines := h.lines(); !slices.Contains(lines, mkswap+" --size 2G --file "+swapFile) || !slices.Contains(lines, setNTP) || h.packages["systemd-timesyncd"] != "" {
		t.Errorf("ran %q", lines)
	}
	if conf := h.read(mariadbConf); !strings.Contains(conf, "\ninnodb_buffer_pool_size = 384M\n") { // a quarter of 1976 MB, in steps
		t.Error(conf)
	}
	// A later run makes nothing twice. After a start of the server without it, there is one again.
	made := func() int {
		return len(slices.DeleteFunc(h.lines(), func(line string) bool { return !strings.HasPrefix(line, mkswap) }))
	}
	before := made()
	h.start(h.root)
	h.mustSetup(answers())
	if made() != before || h.read(fstab) != withSwap {
		t.Errorf("twice: %q", h.read(fstab))
	}
	h.write("/proc/swaps", "Filename\n")
	h.start(h.root)
	h.mustSetup(answers())
	if !strings.Contains(h.read("/proc/swaps"), swapFile) || h.read(fstab) != withSwap {
		t.Errorf("without swap: %q, %q", h.read("/proc/swaps"), h.read(fstab))
	}
}

// A setup that was cut off has left half of a file, or swap that is on and gone after the next start.
func TestSetupGoesOnWithSwap(t *testing.T) {
	h := newHost(t)
	h.write(swapFile, "half")
	h.mustSetup(answers())
	if got := h.read(swapFile); strings.Contains(got, "half") || !strings.Contains(h.read("/proc/swaps"), swapFile) {
		t.Errorf("%q", got)
	}
	h.write(fstab, "UUID=1 / ext4 rw 0 1\n")
	h.mustSetup(answers())
	if got := h.read(fstab); !strings.HasSuffix(got, swapLine) {
		t.Errorf("fstab: %q", got)
	}
}

func TestSetupWithoutSwap(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(h *host)
		says   string
	}{
		"too little room": {func(h *host) { h.free = swapRoom - 1 }, "There is no swap, because the disk with / has less than 6 GB left"},
		"it fails":        {func(h *host) { h.fail[swapon] = "swapon failed: Invalid argument" }, "Warning: this server has no swap: "},
		"a disk for it":   {func(h *host) { h.write("/proc/swaps", "Filename\n/dev/vda2 partition 1 0 -2\n") }, ""},
	} {
		h := newHost(t)
		tt.change(h)
		h.mustSetup(answers())
		if h.optional(swapFile) != "" || strings.Contains(h.read(fstab), swapFile) || !strings.Contains(h.out.String(), tt.says) {
			t.Errorf("%s: %q\n%s", name, h.read(fstab), h.out)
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
	if !strings.Contains(h.out.String(), "Warning: nothing sets the clock of this server: ") || !strings.Contains(h.read(fstab), swapFile) {
		t.Error(h.out)
	}
}
