package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// Debian lets a process look into and change every other one of the same user. The
// agent starts some as the user of a site, outside of the sandboxes of that site. Those
// see no process but their own, so this is a second layer: a process can only attach to
// its own children, which is what debuggers need. The file is not part of the package,
// because the sites stay when that is removed.
//
// systemd reads the files of all its directories in the order of their names, and the last
// one counts. This one comes first, so it never weakens what somebody else has set.
const (
	ptraceConf  = "/etc/sysctl.d/00-simple-panel.conf"
	ptraceScope = "/proc/sys/kernel/yama/ptrace_scope"
)

func ptraceFile() file {
	return file{path: ptraceConf, mode: 0o644, data: []byte("# Managed by simple-panel; changes are overwritten.\n" +
		"# A process cannot attach to another one of the same user, except to its children.\n" +
		"# Otherwise code of a site could take over programs that run outside of its sandbox.\n" +
		"# To set a higher value, use a file whose name comes later.\n" +
		"kernel.yama.ptrace_scope = 1\n")}
}

// ptraceValue returns the present setting. Higher ones allow less, and 0 means that
// everything is allowed. ok is false if the kernel has no such setting.
func (a *Agent) ptraceValue() (value int, ok bool, err error) {
	data, err := os.ReadFile(a.at(ptraceScope))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if value, err = strconv.Atoi(strings.TrimSpace(string(data))); err != nil {
		return 0, false, fmt.Errorf("%s: %w", ptraceScope, err)
	}
	return value, true, nil
}

// limitPtrace makes sure of the setting, now and after a start of the system. One that
// somebody has made stricter stays.
func (a *Agent) limitPtrace() error {
	if err := a.ensureDir("/etc/sysctl.d", 0o755, 0, 0); err != nil {
		return err
	}
	if wrong, err := a.check(ptraceFile()); err != nil {
		return err
	} else if wrong != "" {
		if err := a.writeFile(ptraceFile()); err != nil {
			return err
		}
	}
	value, ok, err := a.ptraceValue()
	if err != nil || !ok || value > 0 {
		return err
	}
	return os.WriteFile(a.at(ptraceScope), []byte("1\n"), 0o644)
}

// ptraceProblem says that the setting allows too much, or returns "".
func (a *Agent) ptraceProblem() (string, error) {
	value, ok, err := a.ptraceValue()
	if err != nil || !ok || value > 0 {
		return "", err
	}
	return "kernel.yama.ptrace_scope is 0, so code of a site can take over programs that run for it outside of its sandbox", nil
}
