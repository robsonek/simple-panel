package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

func fpmUnit(user string) string     { return "sp-fpm-" + user }
func fpmSocket(user string) string   { return "/run/" + fpmUnit(user) + "/fpm.sock" }
func poolPath(user string) string    { return filepath.Join(fpmDir, user+".conf") }
func servicePath(user string) string { return filepath.Join(unitDir, fpmUnit(user)+".service") }
func socketPath(user string) string  { return filepath.Join(unitDir, fpmUnit(user)+".socket") }

// The site has its PHP reloaded with "simple-panel site reload", which connects to the socket of
// systemd below. That starts the service, which does one fixed thing.
func reloadUnit(user string) string       { return "sp-reload-" + user }
func reloadSocket(user string) string     { return api.ReloadSocket(user) }
func reloadSocketPath(user string) string { return filepath.Join(unitDir, reloadUnit(user)+".socket") }
func reloadServicePath(user string) string {
	return filepath.Join(unitDir, reloadUnit(user)+"@.service")
}

// formerCommandPath is the command that a site had before version 0.4 in place of "simple-panel site reload".
func formerCommandPath(user string) string { return filepath.Join(siteBin(user), "site-reload") }

// sliceName is the slice of everything that runs as the user of a site.
func sliceName(user string) string { return "sp-site-" + user + ".slice" }
func slicePath(user string) string { return filepath.Join(unitDir, sliceName(user)) }

// sliceFile is the same whether PHP or a cron job needs it.
func sliceFile(domain ident.Domain, user string) file {
	return file{path: slicePath(user), data: render("site.slice", struct{ Domain ident.Domain }{domain}), mode: 0o644}
}

func fpmProgram(version ident.PHPVersion) string {
	return "/usr/sbin/php-fpm" + version.String()
}

// bodyMB is the largest request body for a limit of uploadMB per file.
func bodyMB(uploadMB int) int { return uploadMB + 1 }

type fpmData struct {
	api.PHPSpec
	Domain                    ident.Domain
	User, Unit, Socket, Pool  string
	Slice                     string
	Home, RunDir, LogDir, Log string
	BodyMB                    int
	Bin                       string // the directory for its commands
	Mail                      string // for sendmail_path, or "" if the owner of the server has set that
}

// fpmFiles are the pool configuration and the units of a PHP site. Only the
// pool has to be readable for the site.
func fpmFiles(spec api.SiteSpec, gid int, own ownMail) (pool, service, socket file) {
	user := spec.User.String()
	data := fpmData{
		PHPSpec: *spec.PHP,
		Domain:  spec.Domain,
		User:    user,
		Unit:    fpmUnit(user),
		Slice:   sliceName(user),
		Socket:  fpmSocket(user),
		Pool:    poolPath(user),
		Home:    siteHome(spec.Domain),
		RunDir:  filepath.Join(siteHome(spec.Domain), ident.PanelDir),
		LogDir:  siteLogs(spec.Domain),
		Log:     phpLog(spec.Domain),
		BodyMB:  bodyMB(spec.PHP.UploadMB),
		Bin:     siteBin(user),
	}
	if !own.fpm {
		data.Mail = sendmailPath(user, spec.Domain)
	}
	return file{path: poolPath(user), data: render("fpm.conf", data), mode: 0o640, gid: gid},
		file{path: servicePath(user), data: render("fpm.service", data), mode: 0o644},
		file{path: socketPath(user), data: render("fpm.socket", data), mode: 0o644}
}

type reloadData struct {
	Domain                             ident.Domain
	User, Unit, Socket, Slice, PHPUnit string
	Program, Pool                      string
	Marker                             string // of a change of the site
	Programs                           []reloadedProgram
}

// reloadedProgram is one that starts again with "simple-panel site reload".
type reloadedProgram struct {
	Name    ident.ProgramName
	Pattern string // for its unit
}

// reloadFiles are the units behind "simple-panel site reload", for a site whose PHP runs. programs are all
// that the site has.
func reloadFiles(spec api.SiteSpec, programs []api.Program) (socket, service file) {
	user := spec.User.String()
	data := reloadData{
		Domain:  spec.Domain,
		User:    user,
		Unit:    reloadUnit(user),
		Socket:  reloadSocket(user),
		Slice:   sliceName(user),
		PHPUnit: fpmUnit(user),
		Program: fpmProgram(spec.PHP.Version),
		Pool:    poolPath(user),
		Marker:  markerPath(spec.Domain.String()),
	}
	for _, program := range programs {
		if program.Enabled && !program.Apart {
			unit := programUnit(user, program.Name.String())
			data.Programs = append(data.Programs, reloadedProgram{program.Name, strings.TrimSuffix(unit, "e") + "[e]"})
		}
	}
	return file{path: reloadSocketPath(user), data: render("reload.socket", data), mode: 0o644},
		file{path: reloadServicePath(user), data: render("reload.service", data), mode: 0o644}
}

// formerCommand says what is left of the command from before version 0.4. due is that it can go without asking
// anybody, and byHand that somebody has changed it.
func (a *Agent) formerCommand(user string) (due, byHand bool, err error) {
	path := formerCommandPath(user)
	known, err := a.hashesOf(path)
	if err != nil {
		return false, false, err
	}
	there, err := a.exists(path)
	if err != nil || !there && len(known) == 0 {
		return false, false, err
	}
	edit, err := a.edited(path)
	return edit == "", edit != "", err
}

// dropFormerCommand deletes the command from before version 0.4. What somebody has changed by hand only goes with a
// context of overwriting, which says so.
func (a *Agent) dropFormerCommand(ctx context.Context, user string) error {
	due, byHand, err := a.formerCommand(user)
	if err != nil {
		return err
	}
	path := formerCommandPath(user)
	if say, overwrites := ctx.Value(overwriteKey{}).(rpc.Progress); byHand && overwrites && ctx.Value(gentleKey{}) == nil {
		if due = true; say != nil {
			say("Deleting what somebody has changed by hand in " + path + ": the command is \"simple-panel site reload\" now")
		}
	}
	if !due {
		return nil
	}
	return a.remove(path)
}

// swapLimit is what sandbox.tmpl says about the swap.
var swapLimit = regexp.MustCompile(`# A site gets no more of the swap (?s:.*?)\nMemorySwapMax=.*\n`)

// onlySwapDiffers reports whether a slice has everything on the disk that f has, but for the limit of
// the swap. That needs no restart of what is in it.
func (a *Agent) onlySwapDiffers(f file) bool {
	present, err := os.ReadFile(a.at(f.path))
	return err == nil && bytes.Equal(swapLimit.ReplaceAll(present, nil), swapLimit.ReplaceAll(f.data, nil))
}

// reloadSlice has systemd read all units again, and what runs in this slice get its limit of the swap.
func (a *Agent) reloadSlice(ctx context.Context, slice string) error {
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	return a.limitSwap(ctx, slice)
}

// limitSwap gives a slice that runs the limit of the swap that systemd has read from its files. By
// itself, systemd does that only once something is started in the slice. "systemctl set-property" would
// do it as well, but leaves a file behind that counts more than ours until the next start of the server.
func (a *Agent) limitSwap(ctx context.Context, slice string) error {
	shown, err := a.showUnits(ctx, "Id,ActiveState,ControlGroup,MemorySwapMax", []string{slice})
	if err != nil {
		return err
	}
	unit := shown[slice]
	group, limit := unit["ControlGroup"], unit["MemorySwapMax"]
	if unit["ActiveState"] != "active" || group == "" || limit == "" {
		return nil
	}
	if limit == "infinity" {
		limit = "max"
	}
	path := a.at(filepath.Join("/sys/fs/cgroup", group, "memory.swap.max"))
	present, err := os.ReadFile(path)
	if err == nil && strings.TrimSpace(string(present)) != limit {
		var f *os.File
		if f, err = os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0); err == nil {
			_, err = f.WriteString(limit)
			err = errors.Join(err, f.Close())
		}
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
		return nil // the slice has just ended, or the kernel has no such limit
	}
	return err
}

// poolTestTimeout is needed because the site user can stop the test with a
// signal. Replaced by tests.
var poolTestTimeout = time.Minute

// testPool has PHP-FPM read the pool configuration as the site user.
func (a *Agent) testPool(ctx context.Context, spec api.SiteSpec, uid int) error {
	ctx, cancel := context.WithTimeout(ctx, poolTestTimeout)
	defer cancel()
	return poolRefusal(a.runPoolTest(ctx, spec.PHP.Version, poolPath(spec.User.String()), uid))
}

func poolRefusal(err error) error {
	var exit *sysrun.ExitError
	switch {
	case errors.As(err, &exit):
		return rpc.Failed("PHP-FPM rejected the configuration: "+complaint(err), err)
	case err != nil:
		return rpc.Failed("cannot test the configuration of PHP-FPM", err)
	}
	return nil
}

// newPoolPath is where a pool is until PHP has accepted it.
func newPoolPath(user string) string { return poolPath(user) + ".new" }

// testChangedPool is testPool for a change that is about to be written. PHP that waits for its
// requests after a reload can read its pool at any moment, so that has to stay the previous one until
// the new one was tested.
func (a *Agent) testChangedPool(ctx context.Context, c *change, spec api.SiteSpec, uid int) (err error) {
	user := spec.User.String()
	i := slices.IndexFunc(c.files, func(f file) bool { return f.path == poolPath(user) })
	if i < 0 || !c.differ[poolPath(user)] {
		return a.testPool(ctx, spec, uid)
	}
	f := c.files[i]
	f.path = newPoolPath(user)
	if err := a.remove(f.path); err != nil { // of an agent that was killed
		return err
	}
	defer func() { err = errors.Join(err, a.remove(f.path)) }()
	if err := a.writeFile(f); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, poolTestTimeout)
	defer cancel()
	err = a.runPoolTest(ctx, spec.PHP.Version, f.path, uid)
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok {
		exit.Stderr = strings.ReplaceAll(exit.Stderr, f.path, poolPath(user)) // the name that somebody knows
	}
	return poolRefusal(err)
}

// runPoolTest is the test itself. It also opens the log, which the site can prevent.
func (a *Agent) runPoolTest(ctx context.Context, version ident.PHPVersion, pool string, uid int) error {
	_, err := a.run.Run(ctx, sysrun.Cmd{
		Path: fpmProgram(version),
		Args: []string{"--test", "--fpm-config", pool},
		As:   &sysrun.Cred{UID: uint32(uid), GID: uint32(uid)},
	})
	return err
}

// fpmChanges says which files of a PHP site changed since its services read them. swap is about the
// slice, if nothing else has changed in it; otherwise that counts as a change of the service.
type fpmChanges struct {
	pool, service, socket, swap bool
	reload, reloadSocket        bool // the units of "simple-panel site reload"
}

// startFPM makes the PHP-FPM service of a site run with its present files.
func (a *Agent) startFPM(ctx context.Context, user string, changed fpmChanges) error {
	service, socket := fpmUnit(user)+".service", fpmUnit(user)+".socket"
	if changed.service || changed.socket || changed.swap || changed.reload || changed.reloadSocket {
		if err := a.reloadSlice(ctx, sliceName(user)); err != nil {
			return err
		}
	}
	if changed.socket {
		// Not running at all for a new site.
		if err := a.systemctl(ctx, "stop", service, socket); err != nil {
			return err
		}
	}
	unit, err := a.unitState(ctx, service)
	if err != nil {
		return err
	}
	if !unit.enabled {
		if err := a.systemctl(ctx, "enable", service); err != nil {
			return err
		}
	}
	switch {
	case !unit.running() || changed.service || changed.socket:
		began := time.Now()
		if err := a.systemctl(ctx, "restart", service); err != nil {
			return rpc.Failed("PHP-FPM does not start: "+a.journal(ctx, service, began), err)
		}
	case changed.pool:
		return a.systemctl(ctx, "reload", service)
	}
	return nil
}

// undoFPM is startFPM with the previous files. If PHP refuses them, which the user of the site can
// bring about, one that runs goes on as it is.
func (a *Agent) undoFPM(ctx context.Context, user string, uid int, changed fpmChanges) error {
	unit, err := a.unitState(ctx, fpmUnit(user)+".service")
	if err != nil {
		return err
	}
	if unit.running() {
		err := a.testPresentPool(ctx, user, uid)
		if err != nil {
			return errors.Join(fmt.Errorf("PHP was not restarted with its previous files: %w", err), a.systemctl(ctx, "daemon-reload"))
		}
	}
	return a.startFPM(ctx, user, changed)
}

// reloadPrevious has PHP read its previous files again after a change that nginx has refused before
// PHP was told about it. "simple-panel site reload" does nothing during a change, but after a reload right before
// that, PHP waits for its requests and may only then have read the new files. Nothing here makes the
// change an unfinished one: a site can bring that about, and what it has then is its own doing.
func (a *Agent) reloadPrevious(ctx context.Context, user string, uid int) {
	unit, err := a.unitState(ctx, fpmUnit(user)+".service")
	if err == nil && !unit.running() {
		return
	}
	if err == nil {
		err = a.testPresentPool(ctx, user, uid)
	}
	if err == nil {
		err = a.systemctl(ctx, "reload", fpmUnit(user)+".service")
	}
	if err != nil {
		slog.Warn("PHP of a site was not reloaded after a change that was refused", "user", user, "error", err)
	}
}

// startReload has systemd listen for "simple-panel site reload". startFPM comes first, which has systemd read
// the units.
func (a *Agent) startReload(ctx context.Context, user string, changed bool) error {
	// Somebody can have deleted it, which nobody repairs without being asked, see gently.
	if ok, err := a.exists(reloadSocketPath(user)); err != nil || !ok {
		return err
	}
	socket := reloadUnit(user) + ".socket"
	unit, err := a.unitState(ctx, socket)
	if err != nil {
		return err
	}
	if !unit.enabled {
		if err := a.systemctl(ctx, "enable", socket); err != nil {
			return err
		}
	}
	if changed || !unit.running() {
		return a.systemctl(ctx, "restart", socket)
	}
	return nil
}

// reloadProblem says why "simple-panel site reload" does not work, or returns "". That a file is missing is said
// elsewhere.
func (a *Agent) reloadProblem(ctx context.Context, user string) (string, error) {
	if ok, err := a.exists(reloadSocketPath(user)); err != nil || !ok {
		return "", err
	}
	socket := reloadUnit(user) + ".socket"
	unit, err := a.unitState(ctx, socket)
	if err != nil || unit.running() && unit.enabled {
		return "", err
	}
	return socket + " is not running, so the site cannot reload its PHP", nil
}

// removeReload turns "simple-panel site reload" off and removes its units. The caller has systemd notice that.
func (a *Agent) removeReload(ctx context.Context, user string) error {
	ok, err := a.exists(reloadSocketPath(user))
	if err != nil {
		return err
	}
	if ok {
		for _, verb := range []string{"stop", "disable"} {
			if err := a.systemctl(ctx, verb, reloadUnit(user)+".socket"); err != nil {
				return err
			}
		}
	}
	return errors.Join(a.remove(reloadServicePath(user)), a.remove(reloadSocketPath(user)))
}

// testPresentPool tests the pool of a user with the version of PHP that his unit names.
func (a *Agent) testPresentPool(ctx context.Context, user string, uid int) error {
	unit, err := os.ReadFile(a.at(servicePath(user)))
	if err != nil {
		return err
	}
	m := unitProgram.FindSubmatch(unit)
	if m == nil {
		return errors.New(servicePath(user) + " does not name a version of PHP")
	}
	version, err := ident.ParsePHPVersion(string(m[1]))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, poolTestTimeout)
	defer cancel()
	return withStderr(a.runPoolTest(ctx, version, poolPath(user), uid))
}

// journal returns what was recorded about a unit since then. Some of it may come
// from the site.
func (a *Agent) journal(ctx context.Context, unit string, since time.Time) string {
	if _, err := a.run.Run(ctx, sysrun.Cmd{Path: journalctl, Args: []string{"--sync"}}); err != nil {
		slog.Warn("cannot write out the journal", "error", withStderr(err))
	}
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: journalctl, Args: []string{
		"--quiet", "--no-pager", "--output=cat", "--lines=20",
		fmt.Sprintf("--since=@%d", since.Unix()), "--unit=" + unit,
	}})
	if err != nil {
		slog.Warn("cannot read the journal", "error", withStderr(err))
	}
	return tail(res.Stdout)
}

// unitState is the state of a systemd unit.
type unitState struct {
	active, sub string // ActiveState and SubState
	enabled     bool   // starts with the system
}

// running is also true for a service that reads its configuration again.
func (u unitState) running() bool { return u.active == "active" || u.active == "reloading" }

// stopped is false for a service that is starting.
func (u unitState) stopped() bool { return !u.running() && u.active != "activating" }

// failing reports whether a service ended with an error, even if systemd is
// about to start it again.
func (u unitState) failing() bool {
	return u.active == "failed" || strings.HasPrefix(u.sub, "auto-restart")
}

func (a *Agent) unitState(ctx context.Context, unit string) (unitState, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--property=ActiveState,SubState,UnitFileState", unit}})
	if err != nil {
		return unitState{}, withStderr(err)
	}
	properties := map[string]string{}
	for line := range strings.Lines(res.Stdout) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		properties[key] = value
	}
	return unitState{properties["ActiveState"], properties["SubState"], properties["UnitFileState"] == "enabled"}, nil
}

// showUnits returns properties of several units by name. Id has to be among the
// properties.
func (a *Agent) showUnits(ctx context.Context, properties string, units []string) (map[string]map[string]string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: append([]string{"show", "--property=" + properties, "--"}, units...)})
	if err != nil {
		return nil, withStderr(err)
	}
	return parseUnits(res.Stdout), nil
}

// parseUnits reads the output of "systemctl show" about several units.
func parseUnits(out string) map[string]map[string]string {
	shown := map[string]map[string]string{}
	for block := range strings.SplitSeq(out, "\n\n") {
		of := map[string]string{}
		for line := range strings.Lines(block) {
			key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			of[key] = value
		}
		shown[of["Id"]] = of
	}
	return shown
}

// stockUnit is the PHP-FPM service that comes with a PHP package.
func stockUnit(version ident.PHPVersion) string { return "php" + version.String() + "-fpm.service" }

// masked reports whether a unit was masked.
func (a *Agent) masked(unit string) bool {
	target, err := os.Readlink(a.at(filepath.Join(unitDir, unit)))
	return err == nil && target == "/dev/null"
}

// maskDefaultFPM keeps the service that comes with a PHP package from running.
// No site uses it.
func (a *Agent) maskDefaultFPM(ctx context.Context, version ident.PHPVersion) error {
	if unit := stockUnit(version); !a.masked(unit) {
		return a.systemctl(ctx, "mask", "--now", unit)
	}
	return nil
}

// removeFPM stops the PHP-FPM service of a user, if there is one, and removes
// its files. The one of the service goes last, because configure takes it as the
// sign that there is something to remove.
func (a *Agent) removeFPM(ctx context.Context, user string) error {
	if err := a.removeReload(ctx, user); err != nil {
		return err
	}
	service, socket := fpmUnit(user)+".service", fpmUnit(user)+".socket"
	var units []string // the service last, because the socket could start it again
	for _, unit := range []string{socket, service} {
		ok, err := a.exists(filepath.Join(unitDir, unit))
		if err != nil {
			return err
		}
		if ok {
			units = append(units, unit)
		}
	}
	if len(units) > 0 {
		if err := a.systemctl(ctx, append([]string{"stop"}, units...)...); err != nil {
			return err
		}
		if slices.Contains(units, service) {
			if err := a.systemctl(ctx, "disable", service); err != nil {
				return err
			}
		}
	}
	// systemd removes the socket, but not the directory it has created for it.
	for _, path := range []string{newPoolPath(user), poolPath(user), filepath.Dir(fpmSocket(user)), socketPath(user), servicePath(user)} {
		if err := a.remove(path); err != nil {
			return err
		}
	}
	// Even if the files were gone: an interrupted attempt may not have got here.
	return a.systemctl(ctx, "daemon-reload")
}

// listPHP returns the PHP versions whose PHP-FPM is installed, and those that
// need a repair.
func (a *Agent) listPHP(ctx context.Context, _ struct{}, _ rpc.Progress) (api.PHPList, error) {
	list := api.PHPList{Versions: []ident.PHPVersion{}}
	prefix := a.at("/usr/sbin/php-fpm")
	paths, err := filepath.Glob(prefix + "*")
	if err != nil {
		return list, err
	}
	for _, path := range paths { // sorted, and every version is N.N
		if v, err := ident.ParsePHPVersion(strings.TrimPrefix(path, prefix)); err == nil {
			list.Versions = append(list.Versions, v)
		}
	}
	list.Packages = a.phpPackages(ctx, list.Versions)
	// The list is of use without knowing this.
	states, err := a.phpStates(ctx)
	if err != nil {
		slog.Warn("cannot find out which PHP versions are complete", "error", err)
		return list, nil
	}
	list.Broken, list.Extensions = brokenPHP(states), extensionsOf(states)
	if list.Outdated, err = a.withoutExtensions(ctx, list.Extensions); err != nil {
		slog.Warn("cannot find out which sites use the extensions of their PHP", "error", err)
	}
	if list.Ghostscript, err = a.exists(ghostscript); err == nil {
		list.GhostscriptKnown = true
	} else {
		slog.Warn("cannot find out whether Ghostscript is there", "error", err)
	}
	return list, nil
}

func (a *Agent) checkInstalled(version ident.PHPVersion) error {
	if removing, err := a.isHeld(removalLock(version)); err != nil {
		return err
	} else if removing { // its files can still be there
		return rpc.Conflict(fmt.Sprintf("PHP %s is being removed from this server", version))
	}
	ok, err := a.exists(fpmProgram(version))
	if err == nil && !ok {
		err = rpc.Conflict(fmt.Sprintf("PHP %s is not installed on this server", version))
	}
	return err
}
