package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	mariadbService = "mariadb.service"

	// packagedUnitDir is where packages put their units.
	packagedUnitDir = "/usr/lib/systemd/system"

	// nginxTests is how often the configuration of nginx is tested before its
	// restart is given up, because the agent may be changing it.
	nginxTests = 3

	deletedMark = " (deleted)"
)

// Replaced by tests.
var testDelay = 2 * time.Second

var stockUnitName = regexp.MustCompile(`^php[0-9]+\.[0-9]+-fpm\.service$`)

// PostDpkg follows up on an installation or upgrade of packages, for
// "simple-panel hook post-dpkg". Packages arrive through unattended-upgrades
// without the panel, and their scripts know nothing of the services of the
// sites. A process goes on using the files that it has loaded, so a security fix
// is installed but not active until the service is restarted.
//
// It restarts the services of sites, nginx and MariaDB whose main process uses a
// program or library that was replaced, and masks the stock PHP-FPM services
// that a package brought. Each restart is passed to report, as is each failure:
// none of them is a reason to stop, and apt must not fail. On a server that was
// not set up it does nothing.
//
// The agent may run an operation at the same time, which is harmless:
//   - systemd handles the jobs of a unit one at a time, and merges a restart
//     with a reload or restart that waits, which then succeeds as well.
//   - try-restart only acts on a unit that runs. A service that the agent is
//     stopping or has removed is therefore not started again.
//   - A new process reads the present files of the agent, which writes each of
//     them in one step, in an order in which they are usable at every moment.
//     nginx is restarted only if the files pass its test.
//   - Nothing here writes a file of the agent.
func (a *Agent) PostDpkg(ctx context.Context, report func(string)) {
	switch ok, err := a.exists(nginxConf); {
	case err != nil:
		report("cannot tell whether the server is set up: " + err.Error())
		return
	case !ok:
		return
	}
	a.maskStockUnits(ctx, report)
	a.restartOutdated(ctx, report)
}

// maskStockUnits masks the PHP-FPM services of PHP packages, which no site uses.
func (a *Agent) maskStockUnits(ctx context.Context, report func(string)) {
	paths, err := filepath.Glob(a.at(filepath.Join(packagedUnitDir, "php*-fpm.service")))
	if err != nil {
		report(err.Error())
		return
	}
	for _, path := range paths {
		unit := filepath.Base(path)
		if !stockUnitName.MatchString(unit) || a.masked(unit) {
			continue
		}
		if err := a.systemctl(ctx, "mask", "--now", unit); err != nil {
			report(fmt.Sprintf("cannot mask %s: %v", unit, err))
			continue
		}
		report("masked " + unit + ", which no site uses")
	}
}

// restartOutdated restarts the services that run replaced files.
func (a *Agent) restartOutdated(ctx context.Context, report func(string)) {
	paths, err := filepath.Glob(a.at(filepath.Join(unitDir, "sp-fpm-*.service")))
	if err != nil {
		report(err.Error())
		return
	}
	var units []string
	for _, path := range paths {
		units = append(units, filepath.Base(path))
	}
	// nginx and MariaDB last: the sites do not work while they restart.
	units = append(units, nginxService, mariadbService)
	res, err := a.run.Run(ctx, sysrun.Cmd{
		Path: systemctl, Args: append([]string{"show", "--property=Id,ActiveState,MainPID"}, units...),
	})
	if err != nil {
		report("cannot ask systemd about the services: " + withStderr(err).Error())
		return
	}
	for block := range strings.SplitSeq(res.Stdout, "\n\n") {
		properties := map[string]string{}
		for line := range strings.Lines(block) {
			key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			properties[key] = value
		}
		unit := properties["Id"]
		pid, _ := strconv.Atoi(properties["MainPID"])
		if state := (unitState{active: properties["ActiveState"]}); !state.running() || pid <= 0 {
			continue // it will load the present files when it starts
		}
		file, gone := a.replacedFile(pid)
		switch {
		case gone != "":
			report(fmt.Sprintf("not restarting %s, because its program %s was removed", unit, gone))
		case file != "":
			a.restart(ctx, unit, file, report)
		}
	}
}

// restart restarts a service that uses a replaced file, without waiting for it.
func (a *Agent) restart(ctx context.Context, unit, file string, report func(string)) {
	if unit == nginxService {
		if err := a.testNginxPatiently(ctx); err != nil {
			report(fmt.Sprintf("not restarting %s, which uses a replaced %s: %v", unit, file, err))
			return
		}
	}
	if err := a.systemctl(ctx, "--no-block", "try-restart", unit); err != nil {
		report(fmt.Sprintf("cannot restart %s: %v", unit, err))
		return
	}
	report(fmt.Sprintf("restarting %s, which used a replaced %s", unit, file))
}

func (a *Agent) testNginxPatiently(ctx context.Context) error {
	for attempt := 1; ; attempt++ {
		err := a.testNginx(ctx)
		if err == nil || attempt >= nginxTests {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(testDelay):
		}
	}
}

// replacedFile returns a program or library below /usr that a process has loaded
// and that was replaced or removed since. Other mappings are marked as deleted
// all the time, such as the shared memory of OPcache. If the program of the
// process is not there any more, only gone names it.
func (a *Agent) replacedFile(pid int) (file, gone string) {
	proc := a.at("/proc/" + strconv.Itoa(pid))
	exe, err := os.Readlink(filepath.Join(proc, "exe"))
	if err != nil {
		return "", "" // it has ended
	}
	program, replaced := replacedPath(exe)
	if replaced {
		if _, err := os.Lstat(a.at(program)); errors.Is(err, fs.ErrNotExist) {
			return "", program
		}
		if strings.HasPrefix(program, "/usr/") {
			return program, ""
		}
	}
	maps, err := os.ReadFile(filepath.Join(proc, "maps"))
	if err != nil {
		return "", ""
	}
	for line := range strings.Lines(string(maps)) {
		// "address perms offset device inode path"
		fields := strings.Fields(line)
		slash := strings.IndexByte(line, '/')
		if len(fields) < 6 || slash < 0 {
			continue
		}
		path, replaced := replacedPath(strings.TrimSuffix(line[slash:], "\n"))
		code := strings.Contains(fields[1], "x") || strings.Contains(filepath.Base(path), ".so")
		if replaced && code && strings.HasPrefix(path, "/usr/") {
			return path, ""
		}
	}
	return "", ""
}

// replacedPath takes the mark of a deleted file off a path of /proc, and the
// name under which dpkg keeps a previous file while it unpacks a new one.
func replacedPath(path string) (string, bool) {
	path, replaced := strings.CutSuffix(path, deletedMark)
	return strings.TrimSuffix(path, ".dpkg-tmp"), replaced
}
