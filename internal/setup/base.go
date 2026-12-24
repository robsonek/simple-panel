package setup

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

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

// toolPackages are those besides the servers. cron recommends a mail server, which this
// server is not to be. What fail2ban recommends is named instead.
var toolPackages = []string{"ufw", "fail2ban", "nftables", "python3-pyinotify", "python3-setuptools",
	"certbot", "restic", "cron", "unattended-upgrades", "sudo", "openssl",
	"libbpf1"} // systemd needs it for SocketBindDeny, and ignores that without it

func (s *Setup) tools(ctx context.Context) error {
	names, cron, err := s.toolNames(ctx)
	if err != nil {
		return err
	}
	if err := s.minimal(ctx, s.run, s.note, names...); err != nil || !cron {
		return err
	}
	_, err = s.keep(ctx, cronUnit)
	return err
}

// toolNames returns toolPackages, without cron if somebody has replaced it after the setup.
// Check names that.
func (s *Setup) toolNames(ctx context.Context) (names []string, cron bool, err error) {
	other, err := s.anotherCron(ctx)
	if err != nil || other == "" || !s.finished() {
		return toolPackages, true, err
	}
	return slices.DeleteFunc(slices.Clone(toolPackages), func(name string) bool { return name == "cron" }), false, nil
}

func (s *Setup) nginx(ctx context.Context) error {
	if err := s.packages(ctx, "nginx"); err != nil {
		return err
	}
	// nginxBase starts it, with the right configuration.
	if _, err := s.wanted(ctx, nginxUnit); err != nil {
		return err
	}
	return s.exclusively(ctx, s.run, func() error {
		if err := s.repairPanelHost(); err != nil {
			return err
		}
		return s.nginxBase(ctx, s.run, s.note)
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
	if _, err := s.command(ctx, systemctl, "mask", "--now", "php"+defaultPHP+"-fpm.service"); err != nil {
		return err
	}
	var names []string
	for _, name := range []string{"fpm", "cli", "mbstring", "xml", "bcmath", "curl", "intl", "zip", "gd", "redis", "mysql"} {
		names = append(names, "php"+defaultPHP+"-"+name)
	}
	return s.packages(ctx, names...)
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
	due, err := s.put("mariadb", map[string][]byte{mariadbConf: render("mariadb.cnf", nil)})
	if err != nil {
		return err
	}
	if err := s.packages(ctx, "mariadb-server"); err != nil {
		return err
	}
	on, err := s.keep(ctx, mariadbUnit)
	if err != nil {
		return err
	}
	if on && due {
		if err := s.restart(ctx, mariadbUnit); err != nil {
			return err
		}
	}
	if on {
		if err := s.askMariaDB(ctx); err != nil {
			return err
		}
	}
	return s.done("mariadb")
}

// askMariaDB finds out if the server answers.
func (s *Setup) askMariaDB(ctx context.Context) error {
	_, err := s.command(ctx, "/usr/bin/mariadb-admin", "ping")
	return err
}

func (s *Setup) onlyLocalMariaDB() error {
	sockets, err := s.listeners()
	if err != nil {
		return err
	}
	for _, socket := range sockets {
		if socket.port == 3306 && socket.address != loopback {
			return fmt.Errorf("MariaDB listens at more than 127.0.0.1, although %s forbids it", mariadbConf)
		}
	}
	return nil
}
