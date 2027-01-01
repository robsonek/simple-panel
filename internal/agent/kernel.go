package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The panel relies on settings of the kernel to keep sites apart. The last two are on in Debian,
// but somebody may have turned them off. The file is not part of the package, because the sites
// stay when that is removed.
//
// systemd reads the files of all its directories in the order of their names, and the last
// one counts. This one comes first, so it never weakens what somebody else has set.
const (
	kernelConf  = "/etc/sysctl.d/00-simple-panel.conf"
	modulesConf = "/etc/modprobe.d/simple-panel.conf"
	ptraceScope = "/proc/sys/kernel/yama/ptrace_scope"
)

// kernelSetting is one whose value 0 allows everything, and higher ones less.
type kernelSetting struct {
	name string
	path string
	risk string // of the value 0
}

var kernelSettings = []kernelSetting{
	// Debian lets a process look into and change every other one of the same user. The agent
	// starts some as the user of a site, outside of the sandboxes of that site. Those see no
	// process but their own, so this is a second layer: a process can only attach to its own
	// children, which is what debuggers need.
	{"kernel.yama.ptrace_scope", ptraceScope, "code of a site can take over programs that run for it outside of its sandbox"},
	// disable_symlinks of nginx knows links that lead to files of others, but no hard links.
	{"fs.protected_hardlinks", "/proc/sys/fs/protected_hardlinks", "a site can give files of others a second name in its public directory, and nginx shows them to everybody"},
	{"fs.protected_symlinks", "/proc/sys/fs/protected_symlinks", "a site can lead programs of others astray with links in shared directories such as /tmp"},
}

// overcommit decides whether the kernel lets a program have more memory than there is: 0 is a guess of the kernel, 1 always,
// and 2 never. It has nothing to do with keeping sites apart, so it is no weakness if somebody has chosen another value.
var overcommit = kernelSetting{name: "vm.overcommit_memory", path: "/proc/sys/vm/overcommit_memory"}

// workingSet is for how many milliseconds the kernel keeps what somebody has used. Rather than take that away, it ends a
// program, and those of sites come first. Otherwise a site that wants too much memory, on a server without swap or with
// little, has the kernel throw away the programs of all others and read them again all the time, and nobody gets an answer
// for minutes: MemoryMax of a site can be more than is left. sysctl does not know this one, so it counts from the start of
// the agent on.
var workingSet = kernelSetting{name: "lru_gen/min_ttl_ms", path: "/sys/kernel/mm/lru_gen/min_ttl_ms"}

func kernelFile() file {
	return file{path: kernelConf, mode: 0o644, data: []byte("# Managed by simple-panel; changes are overwritten.\n" +
		"# To set a higher value, use a file whose name comes later.\n" +
		"#\n" +
		"# A process cannot attach to another one of the same user, except to its children.\n" +
		"# Otherwise code of a site could take over programs that run outside of its sandbox.\n" +
		"kernel.yama.ptrace_scope = 1\n" +
		"# Nobody can make a hard link to a file that he may not change, or lead others astray with\n" +
		"# a link in /tmp. Otherwise nginx would show files of other sites. Debian has the same.\n" +
		"fs.protected_hardlinks = 1\n" +
		"fs.protected_symlinks = 1\n" +
		"# Redis writes its data to the disk with a second process that shares the memory of the first one.\n" +
		"# Otherwise Linux can refuse to start that one, and a crash loses data.\n" +
		overcommit.name + " = 1\n")}
}

// modulesFile keeps a module away that the kernel would load as soon as a site asks for it. GuardSites says why.
// This counts from the first moment after a start of the server, and also without the panel. "blacklist" would not
// be enough: another module that needs this one could still bring it along.
func modulesFile() file {
	return file{path: modulesConf, mode: 0o644, data: []byte("# Managed by simple-panel; changes are overwritten.\n" +
		"#\n" +
		"# SMC is a protocol for the network cards of mainframes. The kernel would load it for any site that\n" +
		"# asks for it, and open connections that no rule of the firewall about the user of the site sees.\n" +
		"install smc /bin/false\n")}
}

// moduleProblem says that the module was there before the file, or returns "".
func (a *Agent) moduleProblem() (string, error) {
	if loaded, err := a.exists("/sys/module/smc"); err != nil || !loaded {
		return "", err
	}
	return "the kernel has the module smc, which was loaded before the panel kept it away", nil
}

// kernelValue returns the present value. ok is false if the kernel has no such setting.
func (a *Agent) kernelValue(s kernelSetting) (value int, ok bool, err error) {
	data, err := os.ReadFile(a.at(s.path))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if value, err = strconv.Atoi(strings.TrimSpace(string(data))); err != nil {
		return 0, false, fmt.Errorf("%s: %w", s.path, err)
	}
	return value, true, nil
}

// hardenKernel makes sure of the settings, now and after a start of the system. One that
// somebody has made stricter stays.
func (a *Agent) hardenKernel() error {
	for _, f := range []file{kernelFile(), modulesFile()} {
		if err := a.ensureDir(filepath.Dir(f.path), 0o755, 0, 0); err != nil {
			return err
		}
		if due, err := a.mustWrite(f); err != nil {
			return err
		} else if due {
			if err := a.writeFile(f); err != nil {
				return err
			}
		}
	}
	var errs []error
	for _, s := range append(slices.Clone(kernelSettings), overcommit, workingSet) {
		value, ok, err := a.kernelValue(s)
		if err == nil && ok && value <= 0 {
			on := "1\n"
			if s == workingSet {
				on = "1000\n"
			}
			err = os.WriteFile(a.at(s.path), []byte(on), 0o644)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.name, err))
		}
	}
	return errors.Join(errs...)
}

// kernelProblems says which settings allow too much.
func (a *Agent) kernelProblems() (problems []string, err error) {
	for _, s := range kernelSettings {
		value, ok, err := a.kernelValue(s)
		if err != nil {
			return nil, err
		}
		if ok && value <= 0 {
			problems = append(problems, fmt.Sprintf("%s is %d, so %s", s.name, value, s.risk))
		}
	}
	return problems, nil
}
