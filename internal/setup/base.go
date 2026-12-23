package setup

import (
	"context"
	"fmt"
	"os"

	"github.com/robsonek/simple-panel/internal/apt"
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

func (s *Setup) tools(ctx context.Context) error {
	// cron recommends a mail server, which this server is not to be. What fail2ban
	// recommends is named instead.
	return s.minimal(ctx, s.run, s.note, "ufw", "fail2ban", "nftables", "python3-pyinotify", "python3-setuptools",
		"certbot", "restic", "cron", "unattended-upgrades", "sudo", "openssl",
		"libbpf1") // systemd needs it for SocketBindDeny, and ignores that without it
}

func (s *Setup) nginx(ctx context.Context) error {
	if err := s.packages(ctx, "nginx"); err != nil {
		return err
	}
	return s.exclusively(ctx, s.run, func() error { return s.nginxBase(ctx, s.run, s.note) })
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
	var names []string
	for _, name := range []string{"fpm", "cli", "mbstring", "xml", "bcmath", "curl", "intl", "zip", "gd", "redis", "mysql"} {
		names = append(names, "php"+defaultPHP+"-"+name)
	}
	return s.packages(ctx, names...)
}

func (s *Setup) mariadb(ctx context.Context) error {
	// Before the installation, so that the server never listens elsewhere.
	if err := os.MkdirAll(s.at("/etc/mysql/mariadb.conf.d"), 0o755); err != nil {
		return err
	}
	due, err := s.put("mariadb", map[string][]byte{mariadbConf: render("mariadb.cnf", nil)})
	if err != nil {
		return err
	}
	if err := s.packages(ctx, "mariadb-server"); err != nil {
		return err
	}
	if !due {
		return nil
	}
	if _, err := s.command(ctx, systemctl, "restart", "mariadb.service"); err != nil {
		return err
	}
	sockets, err := s.listeners()
	if err != nil {
		return err
	}
	for _, socket := range sockets {
		if socket.port == 3306 && socket.address != loopback {
			return fmt.Errorf("MariaDB listens at more than 127.0.0.1, although %s forbids it", mariadbConf)
		}
	}
	return s.done("mariadb")
}
