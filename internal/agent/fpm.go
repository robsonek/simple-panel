package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
func fpmProgram(version ident.PHPVersion) string {
	return "/usr/sbin/php-fpm" + version.String()
}

// bodyMB is the largest request body for a limit of uploadMB per file.
func bodyMB(uploadMB int) int { return uploadMB + 1 }

type fpmData struct {
	api.PHPSpec
	Domain                    ident.Domain
	User, Unit, Socket, Pool  string
	Home, RunDir, LogDir, Log string
	BodyMB                    int
}

// fpmFiles are the pool configuration and the units of a PHP site. Only the
// pool has to be readable for the site.
func fpmFiles(spec api.SiteSpec, gid int) (pool, service, socket file) {
	user := spec.User.String()
	data := fpmData{
		PHPSpec: *spec.PHP,
		Domain:  spec.Domain,
		User:    user,
		Unit:    fpmUnit(user),
		Socket:  fpmSocket(user),
		Pool:    poolPath(user),
		Home:    siteHome(spec.Domain),
		RunDir:  filepath.Join(siteHome(spec.Domain), panelDir),
		LogDir:  siteLogs(spec.Domain),
		Log:     phpLog(spec.Domain),
		BodyMB:  bodyMB(spec.PHP.UploadMB),
	}
	return file{path: poolPath(user), data: render("fpm.conf", data), mode: 0o640, gid: gid},
		file{path: servicePath(user), data: render("fpm.service", data), mode: 0o644},
		file{path: socketPath(user), data: render("fpm.socket", data), mode: 0o644}
}

// poolTestTimeout is needed because the site user can stop the test with a
// signal. Replaced by tests.
var poolTestTimeout = time.Minute

// testPool has PHP-FPM read the pool configuration as the site user.
func (a *Agent) testPool(ctx context.Context, spec api.SiteSpec, uid int) error {
	ctx, cancel := context.WithTimeout(ctx, poolTestTimeout)
	defer cancel()
	_, err := a.run.Run(ctx, sysrun.Cmd{
		Path: fpmProgram(spec.PHP.Version),
		Args: []string{"--test", "--fpm-config", poolPath(spec.User.String())},
		As:   &sysrun.Cred{UID: uint32(uid), GID: uint32(uid)},
	})
	var exit *sysrun.ExitError
	switch {
	case errors.As(err, &exit):
		return rpc.Failed("PHP-FPM rejected the configuration: "+complaint(err), err)
	case err != nil:
		return rpc.Failed("cannot test the configuration of PHP-FPM", err)
	}
	return nil
}

// fpmChanges says which files of a PHP site changed since its services read them.
type fpmChanges struct{ pool, service, socket bool }

// startFPM makes the PHP-FPM service of a site run with its present files.
func (a *Agent) startFPM(ctx context.Context, user string, changed fpmChanges) error {
	service, socket := fpmUnit(user)+".service", fpmUnit(user)+".socket"
	if changed.service || changed.socket {
		if err := a.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	if changed.socket {
		// Not running at all for a new site.
		if err := a.systemctl(ctx, "stop", service, socket); err != nil {
			return err
		}
	}
	active, enabled, err := a.unitState(ctx, service)
	if err != nil {
		return err
	}
	if !enabled {
		if err := a.systemctl(ctx, "enable", service); err != nil {
			return err
		}
	}
	switch {
	case !active:
		return a.systemctl(ctx, "start", service)
	case changed.service:
		return a.systemctl(ctx, "restart", service)
	case changed.pool:
		return a.systemctl(ctx, "reload", service)
	}
	return nil
}

// unitState reports whether a unit runs and whether it starts with the system.
func (a *Agent) unitState(ctx context.Context, unit string) (active, enabled bool, err error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--property=ActiveState,UnitFileState", unit}})
	if err != nil {
		return false, false, withStderr(err)
	}
	lines := strings.Split(res.Stdout, "\n")
	return slices.Contains(lines, "ActiveState=active"), slices.Contains(lines, "UnitFileState=enabled"), nil
}

// maskDefaultFPM keeps the service that comes with a PHP package from running.
// No site uses it.
func (a *Agent) maskDefaultFPM(ctx context.Context, version ident.PHPVersion) error {
	unit := "php" + version.String() + "-fpm.service"
	if target, err := os.Readlink(a.at(filepath.Join(unitDir, unit))); err == nil && target == "/dev/null" {
		return nil
	}
	return a.systemctl(ctx, "mask", "--now", unit)
}

// removeFPM stops the PHP-FPM service of a user, if there is one, and removes
// its files. The one of the service goes last, because it tells a repeated
// attempt that there is something to do.
func (a *Agent) removeFPM(ctx context.Context, user string) error {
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
	for _, path := range []string{poolPath(user), filepath.Dir(fpmSocket(user)), socketPath(user), servicePath(user)} {
		if err := a.remove(path); err != nil {
			return err
		}
	}
	if len(units) == 0 {
		return nil
	}
	return a.systemctl(ctx, "daemon-reload")
}

// listPHP returns the PHP versions whose PHP-FPM is installed.
func (a *Agent) listPHP(context.Context, struct{}, rpc.Progress) (api.PHPList, error) {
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
	return list, nil
}

func (a *Agent) checkInstalled(version ident.PHPVersion) error {
	ok, err := a.exists(fpmProgram(version))
	if err == nil && !ok {
		err = rpc.Conflict(fmt.Sprintf("PHP %s is not installed on this server", version))
	}
	return err
}
