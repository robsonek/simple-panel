package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sshd"
)

const (
	mariadbConf   = agent.MariaDBConf
	mariadbDropIn = "/etc/systemd/system/mariadb.service.d/simple-panel.conf"
)

// repositories are those of upstream projects that every server gets packages from.
var repositories = apt.Upstream

func (s *Setup) repositories(ctx context.Context) error {
	// Before anything of these repositories is installed: PHP reports its version as soon as it starts.
	agent.SetUpTelemetry(ctx, s.root, s.owner, !s.finished(), s.note)
	for _, repo := range repositories {
		run, err := s.forPackages(ctx, s.run)
		if err != nil {
			return err
		}
		if err := s.ensureRepo(ctx, run, repo, s.note); err != nil {
			return err
		}
	}
	redis, err := s.hasRedis()
	if err != nil || !redis {
		return err
	}
	run, err := s.forPackages(ctx, s.run)
	if err != nil {
		return err
	}
	// Nothing of the setup needs it, and without it the instances of the sites go on.
	if err := s.ensureRepo(ctx, run, apt.Redis, s.note); ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		s.note("Warning: the package repository of Redis cannot be used, so there are no updates of it: " + err.Error())
	}
	return nil
}

// hasRedis reports whether the agent has added the repository of Redis, which it does with the first site
// that wants an instance.
func (s *Setup) hasRedis() (bool, error) {
	source, err := s.exists(apt.RedisSource)
	if err != nil || source {
		return source, err
	}
	return s.exists(apt.RedisPreferences)
}

// upstream returns the repositories of others that the server has.
func (s *Setup) upstream() ([]apt.Repo, error) {
	repos := slices.Clone(repositories)
	redis, err := s.hasRedis()
	if redis {
		repos = append(repos, apt.Redis)
	}
	return repos, err
}

func (s *Setup) packages(ctx context.Context, names ...string) error {
	run, err := s.forPackages(ctx, s.run)
	if err != nil {
		return err
	}
	return s.install(ctx, run, s.note, names...)
}

// aptMark tells apt which packages are there for their own sake.
const aptMark = "/usr/bin/apt-mark"

// toolPackages are those besides the servers. cron recommends a mail server, which this
// server is not to be. What fail2ban recommends is named instead. git and rsync are for
// deployments over SSH.
var toolPackages = []string{"ufw", "fail2ban", "nftables", "python3-pyinotify", "python3-setuptools",
	"certbot", "restic", "cron", "unattended-upgrades", "sudo", "openssl",
	"bubblewrap", "libpam-systemd", "logrotate", "git", "rsync",
	"libbpf1"} // systemd needs it for SocketBindDeny, and ignores that without it

// sshPackage comes after them: on a server that had none, it takes passwords from everywhere until fail2ban watches it.
const sshPackage = "openssh-server"

func (s *Setup) tools(ctx context.Context) error {
	run, err := s.forPackages(ctx, s.run)
	if err != nil {
		return err
	}
	for _, names := range [][]string{toolPackages, {sshPackage}} {
		if err := s.minimal(ctx, run, s.note, names...); err != nil {
			return err
		}
	}
	if err := s.unmask(ctx); err != nil {
		return err
	}
	for _, unit := range toolUnits {
		if err := s.keep(ctx, unit); err != nil {
			return err
		}
	}
	// Some are here because the package of the panel needs them. Sites do too, for
	// SSH and for their logs, so they must stay when that is removed.
	auto, err := s.command(ctx, aptMark, append([]string{"showauto", sshPackage}, toolPackages...)...)
	if err != nil || strings.TrimSpace(auto) == "" {
		return err
	}
	_, err = s.command(ctx, aptMark, append([]string{"manual"}, strings.Fields(auto)...)...)
	return err
}

func (s *Setup) nginx(ctx context.Context) error {
	if err := s.packages(ctx, "nginx"); err != nil {
		return err
	}
	// nginxBase starts it, with the right configuration.
	if err := s.wanted(ctx, nginxUnit); err != nil {
		return err
	}
	return s.exclusively(ctx, s.run, func() error {
		if err := s.repairPanelHost(); err != nil {
			return err
		}
		if err := s.nginxBase(ctx, s.run, s.note); err != nil {
			return err
		}
		problem, err := s.network(ctx, s.run)
		if err == nil && problem != "" {
			err = fmt.Errorf("%s. If its kernel does not know such rules, this server cannot be used, because its sites could reach each other: take one with the kernel of Debian", problem)
		}
		if err != nil {
			return err
		}
		return s.keep(ctx, networkUnit)
	})
}

// php installs the version for new sites. Once the setup has finished, the panel
// manages the versions, and only what dpkg has not finished is left to do.
func (s *Setup) php(ctx context.Context) error {
	if s.record.Finished {
		return s.repairPHP(ctx)
	}
	// Every site has a PHP-FPM service of its own. Masked before the installation, the
	// one of the package never starts. If the server has it already, it ends now: it runs
	// as the user of nginx, who can enter the directories of all sites.
	if _, err := s.command(ctx, systemctl, "mask", "--now", "php"+ident.DefaultPHP().String()+"-fpm.service"); err != nil {
		return err
	}
	return s.packages(ctx, apt.PHPPackages(ident.DefaultPHP())...)
}

// repairPHP finishes interrupted installations, and keeps the services of the packages
// from running.
func (s *Setup) repairPHP(ctx context.Context) error {
	states, err := s.packageStates(ctx)
	if err != nil {
		return err
	}
	var broken []string
	for name, state := range states {
		if strings.HasPrefix(name, "php") && !slices.Contains([]string{"installed", "not-installed", "config-files"}, state) {
			broken = append(broken, name)
		}
	}
	slices.Sort(broken)
	if len(broken) > 0 {
		if err := s.packages(ctx, broken...); err != nil {
			return err
		}
	}
	units, err := s.packagedFPM(ctx)
	if err != nil {
		return err
	}
	for _, unit := range units {
		state, err := s.unitState(ctx, unit)
		if err != nil {
			return err
		}
		if state.masked() && !state.running() {
			continue
		}
		s.note("Masking " + unit + ": every site has a service of its own")
		if _, err := s.command(ctx, systemctl, "mask", "--now", unit); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) mariadb(ctx context.Context) error {
	// Before the installation, so that the server never listens elsewhere.
	if err := os.MkdirAll(s.at("/etc/mysql/mariadb.conf.d"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(s.at(filepath.Dir(mariadbDropIn)), 0o755); err != nil {
		return err
	}
	var due bool
	if err := s.exclusively(ctx, s.run, func() error { // the agent can have it listen for others at any moment
		certificate, gid, err := agent.WantedMariaDBCertificate(s.root)
		if err == nil && certificate != nil {
			_, err = s.ensure(agent.MariaDBCertificate, certificate, 0o640, gid)
		}
		if err != nil {
			return err
		}
		config, err := agent.MariaDBConfig(s.root)
		if err == nil {
			due, err = s.put("mariadb", map[string][]byte{mariadbConf: config, mariadbDropIn: agent.MariaDBDropIn()})
		}
		return err
	}); err != nil {
		return err
	}
	if err := s.packages(ctx, "mariadb-server"); err != nil {
		return err
	}
	if err := s.keep(ctx, mariadbUnit); err != nil {
		return err
	}
	if due {
		if _, err := s.command(ctx, systemctl, "daemon-reload"); err != nil {
			return err
		}
		if err := s.spareMariaDB(ctx, s.run, func() error {
			if err := agent.TestMariaDB(ctx, s.run); err != nil {
				return fmt.Errorf("MariaDB was not restarted and goes on as before, because it would not start again: %w", err)
			}
			return s.restart(ctx, mariadbUnit)
		}); err != nil {
			return err
		}
	}
	if err := s.askMariaDB(ctx); err != nil {
		return err
	}
	return s.done("mariadb")
}

// askMariaDB finds out if the server answers.
func (s *Setup) askMariaDB(ctx context.Context) error {
	_, err := s.command(ctx, "/usr/bin/mariadb-admin", "ping")
	return err
}

func (s *Setup) onlyLocalMariaDB() error {
	if agent.DatabasesListen(s.root) { // somebody has opened one
		return nil
	}
	sockets, err := sshd.Listeners(s.root)
	if err != nil {
		return err
	}
	for _, socket := range sockets {
		if socket.Port == 3306 && socket.Address != sshd.Loopback {
			return fmt.Errorf("MariaDB listens at more than 127.0.0.1, although %s says otherwise. It reads that only at its start: if a database was open to other addresses until lately, its next restart ends this", mariadbConf)
		}
	}
	return nil
}

// backups makes the repository on this server and has the timer start the backups. The
// recovery key is shown at the end, like the other secrets, but unlike them it is stored,
// because every backup needs it. So an interrupted setup loses nothing.
func (s *Setup) backups(ctx context.Context) error {
	local, err := s.backupsOn(ctx, s.run, s.note)
	s.recoveryKey, s.backupsKept = local.Key, local.Kept
	if err != nil {
		return err
	}
	if local.Elsewhere != "" {
		s.note("Warning: " + local.Elsewhere)
	}
	if local.Lost && s.finished() {
		s.note("Warning: there were no backups any more in /var/backups/simple-panel, so the setup has made a new, empty place for them there, with the same recovery key. " +
			"If the earlier ones are on a disk that is not mounted, mount it and run the setup again. Remote backups are not affected")
	}
	if off, err := s.withoutBackups(ctx); off || err != nil {
		return err
	}
	return s.keep(ctx, backupTimer)
}

// withoutBackups reports whether somebody has turned the backups off, as docs/backups.md says. This is the one thing that a
// later run does not turn on again. The dashboard warns of it.
func (s *Setup) withoutBackups(ctx context.Context) (bool, error) {
	state, err := s.unitState(ctx, backupTimer.unit)
	return s.finished() && state.disabled(), err
}

// keyID tells one recovery key from another. Nobody can find the key from it: that has 200
// random bits.
func keyID(key string) string {
	sum := sha256.Sum256([]byte("simple-panel recovery key " + key))
	return hex.EncodeToString(sum[:8])
}
