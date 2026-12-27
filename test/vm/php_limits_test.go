//go:build vm

package vm

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Check the aggregate limits in the kernel. A limit on a single PHP process
// would leave the rest of the site's processes outside the budget.
func TestPHPSiteLimits(t *testing.T) {
	webServer(t)
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	var total int64
	if _, err := fmt.Sscanf(read("/proc/meminfo"), "MemTotal: %d kB", &total); err != nil || total <= 0 {
		t.Fatal("cannot read the size of memory")
	}
	for _, name := range []string{"a.test", "b.test"} {
		spec := phpSpec(t, name, "8.4")
		mustApply(t, spec)
		unit := fpmUnit(spec) + ".service"
		slice := "sp-site-" + spec.User.String() + ".slice"
		group := property(t, slice, "ControlGroup")
		if group == "" || property(t, unit, "ControlGroup") != group+"/"+unit {
			t.Fatalf("%s is outside %s", unit, slice)
		}
		dir := "/sys/fs/cgroup" + group + "/"
		for file, want := range map[string]string{
			"pids.max": "1024", "cpu.weight": "20", "memory.swap.max": "536870912",
		} {
			if got := read(dir + file); got != want {
				t.Errorf("%s has %s=%s, want %s", slice, file, got, want)
			}
		}
		limit, err := strconv.ParseInt(read(dir+"memory.max"), 10, 64)
		if err != nil || limit < total*1024*74/100 || limit > total*1024*76/100 {
			t.Errorf("%s has memory.max=%d, want 75%% of %d kB", slice, limit, total)
		}
		// Check the rules loaded by systemd on both levels.
		for _, target := range []string{slice, unit} {
			if got := property(t, target, "SocketBindDeny"); got != "1-65535" {
				t.Errorf("%s has SocketBindDeny=%q", target, got)
			}
			blocked := strings.Fields(property(t, target, "IPAddressDeny"))
			for _, prefix := range []string{"169.254.0.0/16", "fe80::/10", "fd00:ec2::254/128"} {
				if !slices.Contains(blocked, prefix) {
					t.Errorf("%s lacks IPAddressDeny for %s", target, prefix)
				}
			}
		}
	}
}
