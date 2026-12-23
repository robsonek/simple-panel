package setup

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// defaultPHP is the version that new sites get.
const defaultPHP = "8.4"

const mariadbConf = "/etc/mysql/mariadb.conf.d/90-simple-panel.cnf"

// repositories are those of upstream projects that the server gets packages from.
var repositories = []apt.Repo{apt.Sury, apt.Nginx, apt.MariaDB}

func (s *Setup) repositories(ctx context.Context) error {
	for _, repo := range repositories {
		if err := s.ensureRepo(ctx, s.run, repo, s.note); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) packages(ctx context.Context, names ...string) error {
	return s.install(ctx, s.run, s.note, names...)
}

// aptMark tells apt which packages are there for their own sake.
const aptMark = "/usr/bin/apt-mark"

func (s *Setup) tools(ctx context.Context) error {
	// cron recommends a mail server, which this server is not to be. What fail2ban
	// recommends is named instead. git and rsync are for deployments over SSH.
	tools := []string{"ufw", "fail2ban", "nftables", "python3-pyinotify", "python3-setuptools",
		"certbot", "restic", "cron", "unattended-upgrades", "sudo", "openssl",
		"bubblewrap", "libpam-systemd", "logrotate", "git", "rsync"}
	if err := s.minimal(ctx, s.run, s.note, tools...); err != nil {
		return err
	}
	// Some are here because the package of the panel needs them. Sites do too, for
	// SSH and for their logs, so they must stay when that is removed.
	auto, err := s.command(ctx, aptMark, append([]string{"showauto"}, tools...)...)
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
	return s.nginxBase(ctx, s.run, s.note)
}

// php installs the version for new sites. Once the setup has finished, the panel
// manages the versions.
func (s *Setup) php(ctx context.Context) error {
	if s.record.Finished {
		return nil
	}
	// Every site has a PHP-FPM service of its own. Masked before the installation,
	// the one of the package never starts.
	if _, err := s.command(ctx, systemctl, "mask", "php"+defaultPHP+"-fpm.service"); err != nil {
		return err
	}
	version, err := ident.ParsePHPVersion(defaultPHP)
	if err != nil {
		return err
	}
	return s.packages(ctx, apt.PHPPackages(version)...)
}

func (s *Setup) mariadb(ctx context.Context) error {
	// Before the installation, so that the server never listens elsewhere.
	if err := os.MkdirAll(s.at("/etc/mysql/mariadb.conf.d"), 0o755); err != nil {
		return err
	}
	changed, err := s.ensure(mariadbConf, render("mariadb.cnf", nil), 0o644, 0)
	if err != nil {
		return err
	}
	if err := s.packages(ctx, "mariadb-server"); err != nil {
		return err
	}
	if !s.due(changed) {
		return nil
	}
	if _, err := s.command(ctx, systemctl, "restart", "mariadb.service"); err != nil {
		return err
	}
	sockets, err := sshd.Listeners(s.root)
	if err != nil {
		return err
	}
	for _, socket := range sockets {
		if socket.Port == 3306 && socket.Address != sshd.Loopback {
			return fmt.Errorf("MariaDB listens at more than 127.0.0.1, although %s forbids it", mariadbConf)
		}
	}
	return nil
}

// backups makes the repository on this server. Its key is shown at the end, like the
// other secrets, but unlike them it is stored, because every backup needs it. So an
// interrupted setup loses nothing.
func (s *Setup) backups(ctx context.Context) error {
	key, created, err := s.backupsOn(ctx, s.run, s.note)
	if created || !s.record.Finished {
		s.recoveryKey = key
	}
	return err
}
