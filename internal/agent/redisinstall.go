package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// Redis comes with the first site that wants it. The packages and the repository then stay, as with a
// version of PHP. The service of the package never runs.

// redisInstalling is held while the packages are being installed. A restore does that as well, which is
// another process.
const redisInstalling = "/run/simple-panel-installing-redis.lock"

// redisOurs is there from before the panel installs the packages until they are gone. By it the panel knows
// its own Redis from that of somebody else.
const redisOurs = stateDir + "/redis-installed"

// hasRedisRepo reports whether the server has the repository of Redis, or something of it.
func (a *Agent) hasRedisRepo() (bool, error) {
	for _, path := range []string{apt.RedisSource, apt.RedisPreferences} {
		if ok, err := a.exists(path); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// redisPackages is what dpkg has of the packages that a site needs, and of those of others.
type redisPackages map[string]string

// complete reports whether nothing is left to install.
func (s redisPackages) complete() bool {
	return !slices.ContainsFunc(apt.RedisPackages(), func(name string) bool { return s[name] != "installed" })
}

// begun reports whether there is something of the server. The tools alone can be those of the owner.
func (s redisPackages) begun() bool { return apt.Present(s[apt.RedisPackages()[0]]) }

// lookAtRedis returns the state of the packages. As long as the server is not that of the panel, it refuses if
// somebody else has installed one: the panel sees to redisOurs, and to a mask for the service, before it
// installs anything. What somebody installs next to that of the panel is his matter.
func (a *Agent) lookAtRedis(ctx context.Context) (redisPackages, error) {
	names := append(apt.ForeignRedis(), apt.RedisPackages()...)
	states, err := apt.States(ctx, a.run, names...)
	if err != nil {
		return nil, rpc.Failed("cannot find out whether Redis is installed", err)
	}
	ours, err := a.exists(redisOurs)
	if err != nil {
		return nil, err
	}
	if repo, err := a.hasRedisRepo(); err != nil {
		return nil, err
	} else if repo && a.masked(apt.RedisService) {
		ours = true
	}
	if ours && redisPackages(states).begun() {
		return states, nil
	}
	for _, name := range apt.ForeignRedis() {
		if apt.Present(states[name]) {
			return nil, rpc.Conflict(fmt.Sprintf("The package %[1]s is on this server already, and somebody else than the panel has installed it. The panel does not touch it, and nothing was changed. See what uses it: systemctl status %[1]s. "+
				"If nothing does, remove it with sudo apt remove %[1]s and try again. Its data in /var/lib stays then. Otherwise keep it, and connect your sites to it yourself", name))
		}
	}
	return states, nil
}

// guardRedis keeps the service of the package from running, if the panel has installed that: it listens on
// 127.0.0.1 without a password, where every site reaches it. what says what had to be done for that.
func (a *Agent) guardRedis(ctx context.Context) (what string, err error) {
	if ok, err := a.exists(redisOurs); err != nil || !ok {
		return "", err
	}
	states, err := apt.States(ctx, a.run, apt.RedisPackages()...)
	if err != nil {
		return "", err
	}
	if !redisPackages(states).begun() {
		// Somebody has removed it. What he installs then is his own. An installation may be about to begin.
		if held, err := a.isHeld(redisInstalling); err != nil || held {
			return "", err
		}
		return "", a.remove(redisOurs)
	}
	state, err := a.unitState(ctx, apt.RedisService)
	if err != nil {
		return "", err
	}
	// Nobody waits until it has stopped: a site that has reached it decides how long that takes.
	masked, runs := a.masked(apt.RedisService), !state.stopped()
	switch {
	case !masked:
		return "masked " + apt.RedisService + " again", a.systemctl(ctx, "mask", "--now", "--no-block", apt.RedisService)
	case runs:
		return "stopped " + apt.RedisService, a.systemctl(ctx, "stop", "--no-block", apt.RedisService)
	}
	return "", nil
}

// installRedis makes sure that the packages of Redis are there. If they are, apt is not even asked. The
// caller does not have changeLock.
func (a *Agent) installRedis(ctx context.Context, p rpc.Progress) error {
	if states, err := a.lookAtRedis(ctx); err != nil {
		return err
	} else if states.complete() {
		return a.keepRedis(ctx, p)
	}
	return a.whileItSays(followLimit, "The installation", p, func(p rpc.Progress) error {
		release, err := a.acquireSaying(ctx, redisInstalling, operationWait, p)
		if err != nil {
			return rpc.Failed("another installation of Redis has not ended yet, try again in a moment", err)
		}
		defer release()
		states, err := a.lookAtRedis(ctx)
		if err != nil {
			return err
		}
		if states.complete() {
			return a.keepRedis(ctx, p)
		}
		if err := a.addRedis(ctx, states, p); err != nil {
			return err
		}
		a.updateRedis(ctx, p)
		p("Redis is installed")
		return a.keepRedis(ctx, p)
	})
}

// keepRedis is for packages that are there: the panel remembers that they are its own, and guards them.
func (a *Agent) keepRedis(ctx context.Context, p rpc.Progress) error {
	if err := a.claimRedis(); err != nil {
		return err
	}
	what, err := a.guardRedis(ctx)
	if err != nil {
		return rpc.Failed("cannot turn off the service of the package of Redis, which every site could reach. See on the server: systemctl status "+apt.RedisService, err)
	}
	if what != "" {
		p("Every site could reach the service of the package of Redis, so the panel has " + what)
	}
	return nil
}

func (a *Agent) claimRedis() error {
	if ok, err := a.exists(redisOurs); err != nil || ok {
		return err
	}
	return a.writeFile(file{path: redisOurs, mode: 0o600})
}

// addRedis adds the repository and installs the packages, of which there was before. If the server does not
// get there, everything is as it was.
func (a *Agent) addRedis(ctx context.Context, before redisPackages, p rpc.Progress) (err error) {
	hadRepo, err := a.hasRedisRepo()
	if err != nil {
		return err
	}
	hadMask := a.masked(apt.RedisService)
	runner, err := a.runnerForPHP(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			a.withdrawRedis(context.WithoutCancel(ctx), hadRepo, hadMask)
		}
	}()
	p("Checking the package repository of Redis")
	if err := a.ensureRepo(ctx, runner, apt.Redis, p); err != nil {
		return redisRepoProblem(err)
	}
	// Debian has packages of the same names, and apt would take those without a word.
	err = a.packages.candidates(ctx, a.run, apt.Redis, apt.RedisPackages()...)
	if other, ok := errors.AsType[*apt.OtherCandidateError](err); ok {
		return rpc.Failed(fmt.Sprintf("Redis was not installed: %v. The panel only installs Redis %s of %s. Look for a file in /etc/apt/preferences.d or for another repository on this server that has %s, and try again", other, apt.RedisLine, apt.Redis.Host(), other.Package), err)
	}
	if err != nil {
		return rpc.Failed("cannot find out which Redis apt would install", err)
	}
	// Somebody may have installed his own since. Masked before the installation, the service of the
	// package never starts.
	if _, err := a.lookAtRedis(ctx); err != nil {
		return err
	}
	if !hadMask {
		if err := a.systemctl(ctx, "mask", apt.RedisService); err != nil {
			return rpc.Failed("cannot turn off the default service of Redis", err)
		}
	}
	if err := a.claimRedis(); err != nil {
		return err
	}
	if err := a.finishFirst(ctx, "Redis", func() (bool, error) { return a.cutOffRedis(ctx) }, p); err != nil {
		return err
	}
	p("Installing Redis")
	if tools := apt.RedisPackages()[1]; !before.begun() && before[tools] == "installed" {
		p("The package " + tools + " is there already. It is brought to the version of the server, which needs that")
	}
	if err := a.install(ctx, runner, p, apt.RedisPackages()...); err != nil {
		return notInstalled("Redis", err)
	}
	return nil
}

func redisRepoProblem(err error) error {
	host := apt.Redis.Host()
	if needed, ok := errors.AsType[databaseNeeded](err); ok {
		return rpc.Conflict("The package repository of Redis is not set up, " + needed.because())
	}
	if errors.Is(err, apt.ErrForeignKey) {
		return rpc.Failed(fmt.Sprintf("Redis was not installed, because %s is signed with a key that this version of the panel does not know. The project may have changed its key, or somebody else pretends to be it. Update the panel and try again. Do not add the key yourself", host), err)
	}
	return rpc.Failed(fmt.Sprintf("Redis was not installed, because its package repository cannot be used: %s. Nothing was changed. See whether this server reaches it: curl -I %sdists/%s/InRelease. Then try again", strings.TrimSuffix(tail(err.Error()), "."), apt.Redis.URI, apt.Redis.Suite), err)
}

// cutOffRedis is cutOffPHP for the packages of Redis.
func (a *Agent) cutOffRedis(ctx context.Context) (bool, error) {
	states, err := apt.States(ctx, a.run, apt.RedisPackages()...)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(apt.RedisPackages(), func(name string) bool { return apt.Broken(states[name]) }) {
		return true, nil
	}
	return a.packages.unmet(ctx, a.run)
}

// withdrawRedis takes back what addRedis has prepared, unless something of the server is there by now. With
// the mask, the service of somebody who installs Redis himself later would never start.
func (a *Agent) withdrawRedis(ctx context.Context, hadRepo, hadMask bool) {
	states, err := apt.States(ctx, a.run, apt.RedisPackages()...)
	if err == nil && redisPackages(states).begun() {
		return
	}
	if err == nil {
		err = a.remove(redisOurs)
	}
	if err == nil && !hadMask && a.masked(apt.RedisService) {
		err = a.systemctl(ctx, "unmask", apt.RedisService)
	}
	if err == nil && !hadRepo {
		err = a.packages.removeRepo(apt.Redis)
	}
	if err != nil {
		slog.Error("the repository or the mask of Redis stays although it was not installed", "error", err)
	}
}

// updateRedis has the updates of Redis installed by themselves, like those of the other repositories. If
// that does not work, RenewFiles tries it again.
func (a *Agent) updateRedis(ctx context.Context, p rpc.Progress) {
	if ok, err := a.exists(apt.AutomaticConf); err == nil && !ok {
		return // the setup has not come to it yet, or somebody has deleted it
	}
	release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err == nil {
		err = a.renewAutomatic(ctx)
		release()
	}
	if err != nil {
		slog.Error("updates of Redis are not installed by themselves yet", "error", err)
		p("Warning: updates of Redis are not installed by themselves yet: " + strings.TrimSuffix(plain(err), ".") + ". The panel tries that again within some hours")
	}
}

func (a *Agent) redisVersion(ctx context.Context) (string, error) {
	return apt.UpstreamVersion(ctx, a.run, apt.RedisPackages()[0])
}
