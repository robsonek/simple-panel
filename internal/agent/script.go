package agent

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// dpkgScript matches the path of a script of a package that dpkg runs. That of a package that is
// just being unpacked does not say its name.
var dpkgScript = regexp.MustCompile(`^/var/lib/dpkg/(?:info/([a-z0-9][a-z0-9+.-]*)(?::[a-z0-9-]+)?\.|tmp\.ci/)(?:preinst|postinst|prerm|postrm|config)$`)

// process is one of /proc, as packageScript needs it.
type process struct {
	pid, parent string
	command     []string
	began       int64 // see uptime
}

// packageScript returns the script of a package that is running now, whoever installs, or dpkg
// itself if that runs none. A script can wait for ever, and with it everything else that needs
// packages. It returns nil if nobody installs anything.
func (a *Agent) packageScript() (*api.PackageScript, error) {
	up, err := a.uptime()
	if err != nil {
		return nil, err
	}
	var all, scripts, others []process
	_, err = a.findProcesses(func(status map[string][]string) bool {
		if len(status["Pid"]) == 0 || len(status["PPid"]) == 0 || len(status["Uid"]) == 0 {
			return false
		}
		p := process{pid: status["Pid"][0], parent: status["PPid"][0]}
		dir := a.at(filepath.Join("/proc", p.pid))
		data, _ := os.ReadFile(filepath.Join(dir, "cmdline")) // nothing if it has ended
		if p.command = strings.Split(strings.TrimRight(string(data), "\x00"), "\x00"); p.command[0] == "" {
			return false
		}
		p.began = startOf(filepath.Join(dir, "stat"))
		all = append(all, p)
		// Anybody can give a process of his own such arguments, but not as root.
		if status["Uid"][0] != "0" {
			return false
		}
		if slices.ContainsFunc(p.command, dpkgScript.MatchString) {
			scripts = append(scripts, p)
		} else if filepath.Base(p.command[0]) == "dpkg" {
			others = append(others, p)
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	found := append(scripts, others...)
	if len(scripts) > 0 {
		found = scripts
	}
	if len(found) == 0 {
		return nil, nil
	}
	oldest := func(x, y process) int { return cmp.Compare(x.began, y.began) }
	top := slices.MinFunc(found, oldest)
	script := &api.PackageScript{Command: shown(top.command), Since: a.now().Add(-time.Duration(up-top.began) * tick).UTC().Truncate(time.Second)}
	for _, arg := range top.command {
		if m := dpkgScript.FindStringSubmatch(arg); m != nil {
			script.Package, script.PID = m[1], top.pid
		}
	}
	// What it waits for itself says more: a script can have hundreds of lines.
	last := top
	for range all { // never in a circle
		children := slices.DeleteFunc(slices.Clone(all), func(p process) bool { return p.parent != last.pid })
		if len(children) == 0 {
			break
		}
		last = slices.MinFunc(children, oldest)
	}
	if last.pid != top.pid {
		script.Waits = shown(last.command)
	}
	return script, nil
}

// shown makes one line of a command, for a page.
func shown(command []string) string {
	line := strings.ReplaceAll(tail(strings.Join(command, " ")), "\n", " ")
	if len(line) > 200 {
		line = strings.ToValidUTF8(line[:200], "") + "..."
	}
	return line
}
