//go:build vm

package vm

import (
	"testing"

	"golang.org/x/sys/unix"
)

// Inspect the mounts of the running pool, and the control group as seen by
// the worker that answers the request.
func TestPHPKernelProtection(t *testing.T) {
	webServer(t)
	namespaces := map[string]string{phpNamespace(t, "1", "cgroup"): "systemd"}
	for _, name := range []string{"a.test", "b.test"} {
		spec := phpSpec(t, name, "8.4")
		mustApply(t, spec)
		put(t, spec, "public/index.php", "<?php readfile('/proc/self/cgroup');")
		eventually(t, name+" answers", func() bool {
			resp, err := request("http://"+name+"/", nil)
			return err == nil && resp.status == 200
		})
		if got := get(t, "http://"+name+"/").body; got != "0::/\n" {
			t.Errorf("%s sees control groups %q, want only its own root", name, got)
		}
		unit := fpmUnit(spec) + ".service"
		pid := property(t, unit, "MainPID")
		ns := phpNamespace(t, pid, "cgroup")
		if other, ok := namespaces[ns]; ok {
			t.Errorf("%s shares its cgroup namespace with %s", name, other)
		}
		namespaces[ns] = name
		for _, path := range []string{"/sys/fs/cgroup", "/proc/sys"} {
			var st unix.Statfs_t
			if err := unix.Statfs("/proc/"+pid+"/root"+path, &st); err != nil {
				t.Fatal(err)
			}
			if st.Flags&unix.ST_RDONLY == 0 {
				t.Errorf("%s has a writable mount at %s", name, path)
			}
		}
		for _, key := range []string{"ProtectKernelTunables", "ProtectKernelModules", "ProtectKernelLogs"} {
			if got := property(t, unit, key); got != "yes" {
				t.Errorf("%s has %s=%q, want yes", unit, key, got)
			}
		}
	}
}
