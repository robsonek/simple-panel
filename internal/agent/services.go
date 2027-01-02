package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	fail2banService = "fail2ban.service"
	fail2banClient  = "/usr/bin/fail2ban-client"
)

// serviceUnit is a service of the server by its name in api.ServiceRef.
type serviceUnit struct{ name, unit string }

// serviceUnits are the services that the panel can restart, besides the PHP and the PostgreSQL of sites. SSH and
// the firewall are missing on purpose: whoever has got into the panel must not be able to cut
// off the owner, and a restart that fails would do the same.
func (a *Agent) serviceUnits() ([]serviceUnit, error) {
	units := []serviceUnit{{api.ServiceNginx, nginxService}}
	there, err := a.isInstalled(a.mariadbServer())
	if there {
		units = append(units, serviceUnit{api.ServiceMariaDB, mariadbService})
	}
	return append(units, serviceUnit{api.ServiceFail2ban, fail2banService}, serviceUnit{api.ServiceCron, cronService}), err
}

// databaseRestart is how long a database server may take to stop and start. It writes its memory to the
// disk first. Replaced by tests.
var databaseRestart = 5 * time.Minute

// listServices implements api.OpServiceList.
func (a *Agent) listServices(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServiceList, error) {
	var list api.ServiceList
	var units []string
	add := func(unit string, ref api.ServiceRef) {
		units = append(units, unit)
		list.Services = append(list.Services, api.ServiceState{ServiceRef: ref})
	}
	services, err := a.serviceUnits()
	if err != nil {
		return list, err
	}
	for _, s := range services {
		add(s.unit, api.ServiceRef{Name: s.name})
	}
	if _, err := a.loadDatabases(); err != nil { // the list could lack a PostgreSQL whose unit is gone
		return list, err
	}
	hasPostgres := a.whoHasPostgres()
	if ok, err := a.exists(specDir); err != nil {
		return list, err
	} else if ok {
		if err := a.eachSpec(func(spec api.SiteSpec) {
			if runsPHP(spec) {
				add(fpmUnit(spec.User.String())+".service", api.ServiceRef{Name: api.ServicePHP, Site: &spec.Domain})
			}
			has, unknown := hasPostgres(spec)
			if err = errors.Join(err, unknown); has {
				add(postgresUnit(spec.User.String()), api.ServiceRef{Name: api.ServicePostgreSQL, Site: &spec.Domain})
			}
		}); err != nil {
			return list, err
		}
		if err != nil {
			return list, err
		}
	}
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: append([]string{"show", "--timestamp=unix",
		"--property=Id,LoadState,ActiveState,SubState,UnitFileState,ActiveEnterTimestamp,ActiveExitTimestamp,StateChangeTimestamp,MainPID"}, units...)})
	if err != nil {
		return list, rpc.Failed("systemd does not tell how the services are", withStderr(err))
	}
	shown := parseUnits(res.Stdout)
	old, err := a.oldPrograms()
	if err != nil {
		slog.Error("it is not known which services run an old program", "error", err)
		list.OldUnknown = true
	}
	for i, unit := range units {
		// Whoever has restarted it meanwhile, another process has the new program.
		if o, ok := old[unit]; ok && strconv.Itoa(o.PID) == shown[unit]["MainPID"] {
			list.Services[i].OldSince, list.Services[i].OldReason = o.Since, o.Reason
		}
		list.Services[i].State, list.Services[i].Since = serviceState(shown[unit])
		if list.Services[i].State == api.ServiceMissing && unit == cronService {
			if list.Services[i].Instead, err = a.otherCron(ctx); err != nil {
				return list, err
			}
		}
		list.Services[i].Disabled = list.Services[i].State == api.ServiceRuns && !startsAlone(shown[unit])
	}
	return list, nil
}

// otherCron returns the package that somebody has installed instead of cron after the setup, or "".
// The setup leaves that as it is.
func (a *Agent) otherCron(ctx context.Context) (string, error) {
	names := []string{"cronie", "systemd-cron", "bcron"}
	states, err := apt.States(ctx, a.run, names...)
	if err != nil {
		return "", rpc.Failed("it cannot be told whether another cron is installed", err)
	}
	for _, name := range names {
		if states[name] == "installed" {
			return name, nil
		}
	}
	return "", nil
}

// startsAlone reports whether a unit starts together with the server. unit has its LoadState and
// UnitFileState.
func startsAlone(unit map[string]string) bool {
	return unit["LoadState"] != "masked" && unit["UnitFileState"] == "enabled"
}

// unixTime reads a time as showUnits asks for it. It returns zero if there is none.
func unixTime(value string) time.Time {
	if seconds, err := strconv.ParseInt(strings.TrimPrefix(value, "@"), 10, 64); err == nil && seconds > 0 {
		return time.Unix(seconds, 0).UTC()
	}
	return time.Time{}
}

func serviceState(unit map[string]string) (state string, since time.Time) {
	u := unitState{active: unit["ActiveState"], sub: unit["SubState"]}
	changed := "StateChangeTimestamp"
	if u.running() {
		changed = "ActiveEnterTimestamp" // the other one is also that of a reload
	}
	since = unixTime(unit[changed])
	if left := unixTime(unit["ActiveExitTimestamp"]); u.active == "deactivating" && !left.IsZero() {
		since = left // systemd has several states on the way down, and each would begin anew
	}
	switch off := unit["UnitFileState"] == "disabled" || unit["LoadState"] == "masked"; {
	case unit == nil || unit["LoadState"] == "not-found":
		return api.ServiceMissing, time.Time{}
	case u.running():
		return api.ServiceRuns, since
	case u.failing():
		return api.ServiceFailed, since
	case u.active == "activating", u.active == "deactivating": // as a restart begins. If it stays away, the next look says so
		return api.ServiceStarting, since
	case off:
		return api.ServiceOff, since
	}
	return api.ServiceStopped, since
}

// restartService implements api.OpServiceRestart. Whatever can be tested is tested before: a
// service that works is better than one that does not come back.
func (a *Agent) restartService(ctx context.Context, req api.ServiceRef, p rpc.Progress) (struct{}, error) {
	if err := req.Check(); err != nil {
		return struct{}{}, rpc.Invalid(err.Error())
	}
	switch req.Name {
	case api.ServiceNginx:
		return exclusively(a, a.restartTestedNginx)(ctx, req, p)
	case api.ServicePHP:
		return exclusively(a, a.restartSitePHP)(ctx, api.SiteRef{Domain: *req.Site}, p)
	case api.ServiceMariaDB:
		return struct{}{}, a.restartServer(ctx, a.mariadbServer(), p)
	case api.ServicePostgreSQL:
		return struct{}{}, a.restartSitePostgres(ctx, *req.Site, p)
	case api.ServiceFail2ban:
		p("Testing the configuration of fail2ban")
		if err := a.testCommand(ctx, fail2banClient, "--test"); err != nil {
			return struct{}{}, rpc.Failed("fail2ban was not restarted, because it refuses its configuration: "+complaint(err), err)
		}
		return struct{}{}, a.restartUnit(ctx, fail2banService, restartLimit, p)
	case api.ServiceCron:
		return struct{}{}, a.restartUnit(ctx, cronService, restartLimit, p)
	}
	return struct{}{}, rpc.Invalid("the panel cannot restart a service " + req.Name)
}

func (a *Agent) testCommand(ctx context.Context, path string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	_, err := a.run.Run(ctx, sysrun.Cmd{Path: path, Args: args})
	return err
}

// restartTestedNginx is for a caller with changeLock: nginx reads the files of all sites.
func (a *Agent) restartTestedNginx(ctx context.Context, _ api.ServiceRef, p rpc.Progress) (struct{}, error) {
	p("Testing the configuration of nginx")
	test, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	if err := a.testNginx(test); err != nil {
		reason := "its configuration could not be tested"
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			reason = reported.Message
		}
		return struct{}{}, rpc.Failed("nginx was not restarted and goes on as before: "+reason, err)
	}
	if err := a.nginxComesBack(ctx); err != nil {
		return struct{}{}, err
	}
	return struct{}{}, a.restartUnit(ctx, nginxService, restartLimit, p)
}

// restartSitePHP is for a caller with changeLock.
func (a *Agent) restartSitePHP(ctx context.Context, ref api.SiteRef, p rpc.Progress) (struct{}, error) {
	spec, uid, err := a.changingSite(ctx, ref.Domain)
	if err != nil {
		return struct{}{}, err
	}
	if !runsPHP(spec) {
		return struct{}{}, rpc.Conflict(spec.Name().String() + " runs no PHP")
	}
	defer a.begin(ref.Domain)()
	p("Testing the configuration of PHP")
	if err := a.testPool(ctx, spec, uid); err != nil {
		return struct{}{}, err
	}
	return struct{}{}, a.restartUnit(ctx, fpmUnit(spec.User.String())+".service", restartLimit, p)
}

// restartSitePostgres does not take changeLock: the site decides how long that takes.
func (a *Agent) restartSitePostgres(ctx context.Context, domain ident.Domain, p rpc.Progress) error {
	spec, _, err := a.changingSite(ctx, domain)
	if err != nil {
		return err
	}
	unit, name := postgresUnit(spec.User.String()), "PostgreSQL of "+spec.Name().String()
	if there, err := a.exists(filepath.Join(unitDir, unit)); err != nil {
		return err
	} else if !there {
		return rpc.Conflict(name + " is not there: it comes with the first database of the site there, and goes with the last one")
	}
	if there, err := a.hasPostgresData(spec.User.String()); err != nil {
		return err
	} else if !there {
		return lostPostgres(spec.Name().String(), spec.User.String())
	}
	p("Testing the configuration of PostgreSQL")
	release, busy, err := a.postgresTurn(ctx, unit)
	if err != nil {
		return rpc.Failed(name+" was not restarted and goes on as before, because it would not start again: "+why(err), err)
	} else if busy {
		return rpc.Conflict(name + " was not restarted, because a backup, a restore or a change of the site is at work. Try again once that has ended")
	}
	defer release()
	return a.restartUnit(ctx, unit, restartLimit, p)
}

// restartUnit restarts a unit, or starts it, because somebody has asked for it, and makes sure
// that it stays up.
func (a *Agent) restartUnit(ctx context.Context, unit string, limit time.Duration, p rpc.Progress) error {
	shown, err := a.showUnits(ctx, "Id,LoadState", []string{unit})
	if err != nil {
		return rpc.Failed("systemd does not answer", err)
	}
	switch shown[unit]["LoadState"] {
	case "masked":
		return rpc.Conflict(fmt.Sprintf("somebody has turned %s off for good. To turn it on, run on the server: sudo systemctl unmask %s", unit, unit))
	case "not-found":
		return rpc.Conflict(unit + " is not on this server")
	}
	p("Restarting " + unit)
	began := time.Now()
	if err := a.systemctlWithin(ctx, limit, "restart", unit); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return rpc.Failed(fmt.Sprintf("%s has not come back within %s. systemd goes on with it; the page Server shows what becomes of it", unit, limit), err)
		}
		return rpc.Failed(fmt.Sprintf("%s does not start: %s", unit, a.journal(ctx, unit, began)), err)
	}
	// Some fail a moment after their start.
	_, stopped, err := a.checkUnits(ctx, []string{unit})
	if err != nil {
		return rpc.Failed("it is not known whether "+unit+" runs", err)
	}
	if len(stopped) > 0 {
		return rpc.Failed(fmt.Sprintf("%s was started, but does not stay up: %s", unit, a.journal(ctx, unit, began)), nil)
	}
	p(unit + " runs")
	return nil
}

// longWork says what would be cut off if a database server or the whole server were restarted now, or returns "".
func (a *Agent) longWork(ctx context.Context) (string, error) {
	for _, path := range packageLocks {
		if locked, err := a.locked(path); err != nil {
			return "", err
		} else if locked {
			return "packages are being installed or removed", nil
		}
	}
	if running, err := a.updatesRunning(ctx); err != nil {
		return "", err
	} else if running {
		return "updates are being installed", nil
	}
	if held, err := a.isHeld(SetupLock); err != nil {
		return "", err
	} else if held {
		return "a command of the panel is changing the server", nil
	}
	return a.backupWork(ctx)
}

// backupWork says which backup or restore is running, or returns "". Those that somebody has
// started in a terminal have no unit, but locks.
func (a *Agent) backupWork(ctx context.Context) (string, error) {
	const all = "a backup is running"
	if held, err := a.isHeld(runLock); err != nil {
		return "", err
	} else if held {
		return all, nil
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return "", err
	}
	units := []string{backupService}
	names := map[string]string{backupService: all}
	for _, acct := range accts.Users {
		j, err := a.loadJournal(acct.Domain)
		if err != nil {
			return "", err
		}
		if j != nil && j.Phase != phaseDone {
			return fmt.Sprintf("%s is being restored from a backup", a.called(acct.Domain)), nil
		}
		for what, says := range map[string]string{"backup": "a backup of %s is running", "last-backup": "the last backup of %s is running", "restore": "%s is being restored from a backup"} {
			unit := backupUnit(what, acct.Domain)
			units = append(units, unit)
			names[unit] = fmt.Sprintf(says, a.called(acct.Domain))
		}
	}
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", units)
	if err != nil {
		return "", err
	}
	for _, unit := range units {
		if jobRuns(shown[unit]) {
			return names[unit], nil
		}
	}
	for _, acct := range accts.Users {
		if held, err := a.isHeld(siteLock(acct.Domain)); err != nil {
			return "", err
		} else if held {
			return fmt.Sprintf("a backup, restore or deletion of %s is running", a.called(acct.Domain)), nil
		}
	}
	return "", nil
}
