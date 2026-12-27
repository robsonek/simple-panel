package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// The user of a site learns how the site is with "simple-panel status", which connects to the socket of systemd
// below. Every site has it, also one that is disabled or has no PHP. The service behind it runs as the user of the
// panel, because the answer is made of what the panel wants and of what this agent tells the panel.
func statusUnit(user string) string       { return "sp-status-" + user }
func statusSocketPath(user string) string { return filepath.Join(unitDir, statusUnit(user)+".socket") }
func statusServicePath(user string) string {
	return filepath.Join(unitDir, statusUnit(user)+"@.service")
}

// statusMarker is that of a change of these units. No domain has a colon.
func statusMarker(user string) string { return "status:" + user }

type statusData struct {
	Domain                    ident.Domain
	User, Unit, Socket, Slice string
	Panel, Command            string
}

// statusFiles are the units, the socket last.
func statusFiles(spec api.SiteSpec) []file {
	user := spec.User.String()
	data := statusData{Domain: spec.Domain, User: user, Unit: statusUnit(user), Socket: api.StatusSocket(user), Slice: sliceName(user), Panel: api.PanelUser, Command: api.PanelStatus}
	return []file{
		{path: statusServicePath(user), data: render("status.service", data), mode: 0o644},
		{path: statusSocketPath(user), data: render("status.socket", data), mode: 0o644},
	}
}

// followStatus has systemd listen for "simple-panel status" of a site. The caller has changeLock.
func (a *Agent) followStatus(ctx context.Context, spec api.SiteSpec) error {
	user := spec.User.String()
	var due []file
	for _, f := range statusFiles(spec) {
		if must, err := a.mustWrite(ctx, &f); err != nil {
			return err
		} else if must {
			due = append(due, f)
		}
	}
	socket := statusUnit(user) + ".socket"
	needed := len(due) > 0
	if there, err := a.exists(statusSocketPath(user)); err != nil {
		return err
	} else if there && !needed {
		unit, err := a.unitState(ctx, socket)
		if err != nil {
			return err
		}
		needed = !unit.enabled || !unit.running()
	}
	return a.once(statusMarker(user), needed, func() error {
		for _, f := range due {
			if err := a.writeFile(f); err != nil {
				return err
			}
		}
		if err := a.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
		// Somebody can have deleted it, which nobody repairs without being asked, see gently.
		if there, err := a.exists(statusSocketPath(user)); err != nil || !there {
			return err
		}
		if err := a.systemctl(ctx, "enable", socket); err != nil {
			return err
		}
		return a.systemctl(ctx, "restart", socket)
	})
}

func (a *Agent) statusDrift(ctx context.Context, spec api.SiteSpec, add func(string, error) error) error {
	for _, f := range statusFiles(spec) {
		if err := add(a.checkWritten(f)); err != nil {
			return err
		}
	}
	user := spec.User.String()
	if ok, err := a.exists(statusSocketPath(user)); err != nil || !ok {
		return err // which is said already
	}
	unit, err := a.unitState(ctx, statusUnit(user)+".socket")
	if err == nil && (!unit.running() || !unit.enabled) {
		add(statusUnit(user)+".socket is not running, so the site cannot ask how it is", nil)
	}
	return err
}

// removeStatus ends that. It is no error if there is nothing of it.
func (a *Agent) removeStatus(ctx context.Context, user string) error {
	ok, err := a.exists(statusSocketPath(user))
	if err != nil {
		return err
	}
	if ok {
		for _, args := range [][]string{{"stop", statusUnit(user) + ".socket", statusUnit(user) + "@*.service"}, {"disable", statusUnit(user) + ".socket"}} {
			if err := a.systemctl(ctx, args...); err != nil {
				return err
			}
		}
	}
	return errors.Join(a.remove(statusServicePath(user)), a.remove(statusSocketPath(user)), a.remove(markerPath(statusMarker(user))), a.systemctl(ctx, "daemon-reload"))
}

// maxUsageSites is how many sites an api.SiteUsageQuery can name, which is more than a server can have.
const maxUsageSites = 2000

// siteUsage implements api.OpSiteUsage. It is one question to systemd, however many sites there are.
func (a *Agent) siteUsage(ctx context.Context, req api.SiteUsageQuery, _ rpc.Progress) (api.SiteUsages, error) {
	all := api.SiteUsages{Sites: []api.SiteUsage{}}
	if len(req.Sites) > maxUsageSites {
		return all, rpc.Invalid(fmt.Sprintf("at most %d sites can be asked about at once", maxUsageSites))
	}
	if len(req.Sites) == 0 {
		return all, nil
	}
	var units, asking []string
	for _, domain := range req.Sites {
		user := ident.DeriveSiteUser(domain).String()
		units, asking = append(units, sliceName(user)), append(asking, statusUnit(user)+"@")
	}
	// What answers the user of a site is in the slice as well, and is no part of what the site needs.
	for _, unit := range asking {
		units = append(units, unit+"*.service") // those that run
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,MemoryCurrent,MemoryMax,TasksCurrent,TasksMax", units)
	if err != nil {
		return all, rpc.Failed("systemd does not tell what the sites need", err)
	}
	for i, domain := range req.Sites {
		unit := shown[units[i]]
		number := func(name string) int64 {
			if n, err := strconv.ParseInt(unit[name], 10, 64); err == nil {
				return n
			}
			return -1 // "[not set]", or "infinity"
		}
		without := func(name string) int64 {
			n := number(name)
			for id, of := range shown {
				if own, err := strconv.ParseInt(of[name], 10, 64); err == nil && n >= 0 && strings.HasPrefix(id, asking[i]) {
					n = max(0, n-own)
				}
			}
			return n
		}
		usage := api.SiteUsage{Domain: domain, MemoryBytes: without("MemoryCurrent"), MemoryMost: number("MemoryMax"), Tasks: without("TasksCurrent"), TasksMost: number("TasksMax")}
		if unit["ActiveState"] == "inactive" {
			usage.MemoryBytes, usage.Tasks = 0, 0
		}
		all.Sites = append(all.Sites, usage)
	}
	return all, nil
}

// serverVersions implements api.OpServerVersions.
func (a *Agent) serverVersions(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServerVersions, error) {
	versions := map[string]string{}
	for name, path := range map[string]string{"debian": "/etc/debian_version", "kernel": "/proc/sys/kernel/osrelease"} {
		data, err := os.ReadFile(a.at(path))
		if err != nil {
			slog.Warn("cannot tell a version of the server", "path", path, "error", err)
			continue
		}
		versions[name] = strings.TrimSpace(string(data))
	}
	names := map[string]string{"nginx": "nginx", "mariadb-server": "mariadb", apt.RedisPackages()[0]: "redis"}
	installed, err := apt.UpstreamVersions(ctx, a.run, "nginx", "mariadb-server", apt.RedisPackages()[0], "php[0-9].[0-9]-fpm")
	if err != nil {
		return api.ServerVersions{}, rpc.Failed("dpkg does not tell which versions are installed", err)
	}
	for name, version := range installed {
		if php, ok := strings.CutSuffix(name, "-fpm"); ok {
			versions[php] = version
		} else if short, ok := names[name]; ok {
			versions[short] = version
		}
	}
	return api.ServerVersions{Versions: versions}, nil
}
