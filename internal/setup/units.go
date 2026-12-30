package setup

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/robsonek/simple-panel/internal/notify"
)

// service is a unit of systemd that the server needs.
type service struct {
	unit    string
	without string // what is missing without it, for "..., so ..."

	// once: it only does something at the start of the system, or whether it runs is
	// looked at in another way.
	once bool
}

var (
	nginxUnit    = service{unit: "nginx.service", without: "nobody can reach the panel or a site"}
	mariadbUnit  = service{unit: "mariadb.service", without: "sites have no database"}
	fail2banUnit = service{unit: "fail2ban.service", without: "nobody is blocked who guesses passwords"}
	cronUnit     = service{unit: "cron.service", without: "no cron job runs"}
	ufwUnit      = service{unit: "ufw.service", without: "every port is open after the next start of the system", once: true}
	sshUnit      = service{unit: sshService, without: "nobody can log in over SSH after the next start of the system", once: true}

	// The setup only looks at it if the kernel has taken the rules, and then agent.EnsureNetwork has started it.
	networkUnit = service{unit: "simple-panel-network.service", without: "nothing notes what sites reach in the network after the next start of the system, until the panel has started"}

	backupTimer = service{unit: "simple-panel-backup.timer", without: "no site is backed up by itself"}

	// Only a server for which somebody has set up the notifications needs this one, see mails.
	notifyTimer = service{unit: notify.Timer, without: "no mail comes about problems"}

	updateTimers = []service{
		{unit: "apt-daily.timer", without: "the server does not look for security updates"},
		{unit: "apt-daily-upgrade.timer", without: "the server does not install security updates"},
	}

	// The first one comes before all sites when the server starts. The sockets come before the services, which they
	// start.
	panelUnits = []service{
		{unit: "simple-panel-guard.service", without: "sites run for a moment after each start of the server without all that the kernel keeps them from"},
		{unit: "simple-panel-agent.socket", without: "the panel cannot change anything"},
		{unit: "simple-panel.socket", without: "the panel does not answer"},
		{unit: "simple-panel-agent.service", without: "the panel cannot change anything"},
		{unit: "simple-panel.service", without: "the panel does not answer"},
	}
)

// unitState is what systemd says about a unit.
type unitState struct {
	load, active, sub, file string
	restarts                string // how often systemd has started it again by itself
}

func (u unitState) masked() bool { return u.load == "masked" || strings.HasPrefix(u.file, "masked") }

// disabled reports whether the unit does not start with the system. Units without an
// [Install] section have other states.
func (u unitState) disabled() bool { return u.file == "disabled" || u.masked() }

// running is false for a service that has failed and waits for its next start, which systemd
// calls "activating" as well.
func (u unitState) running() bool {
	return u.active == "active" || u.active == "reloading" || u.active == "activating" && !strings.HasPrefix(u.sub, "auto-restart")
}

func (s *Setup) unitState(ctx context.Context, unit string) (unitState, error) {
	out, err := s.command(ctx, systemctl, "show", "--property=LoadState,ActiveState,SubState,UnitFileState,NRestarts", unit)
	if err != nil {
		return unitState{}, err
	}
	values := map[string]string{}
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		values[key] = value
	}
	return unitState{values["LoadState"], values["ActiveState"], values["SubState"], values["UnitFileState"], values["NRestarts"]}, nil
}

// wanted makes a unit start with the system, also if somebody has turned it off.
func (s *Setup) wanted(ctx context.Context, u service) error {
	state, err := s.unitState(ctx, u.unit)
	if err != nil || !state.disabled() {
		return err
	}
	if s.finished() {
		s.note(fmt.Sprintf("Turning %s on again: without it %s", u.unit, u.without))
	}
	if state.masked() {
		if _, err := s.command(ctx, systemctl, "unmask", u.unit); err != nil {
			return err
		}
	}
	_, err = s.command(ctx, systemctl, "enable", u.unit)
	return err
}

// keep is wanted, and starts the unit if it does not run.
func (s *Setup) keep(ctx context.Context, u service) error {
	if err := s.wanted(ctx, u); err != nil {
		return err
	}
	state, err := s.unitState(ctx, u.unit)
	if err != nil || state.running() {
		return err
	}
	s.note("Starting " + u.unit + ", which does not run")
	return s.restart(ctx, u)
}

// lostSystemd is what systemctl says if systemd starts itself again meanwhile. The daily
// upgrade does that for a new version of libc, and nobody knows what became of the unit.
var lostSystemd = regexp.MustCompile(`D-Bus connection terminated|Connection reset by peer|Transport endpoint is not connected`)

// restart starts a unit, or starts it again.
func (s *Setup) restart(ctx context.Context, u service) error {
	// systemd refuses one that has failed several times within seconds. An error only
	// says that it has not.
	_, _ = s.command(ctx, systemctl, "reset-failed", u.unit)
	_, err := s.command(ctx, systemctl, "restart", u.unit)
	if err != nil && lostSystemd.MatchString(err.Error()) {
		_, err = s.command(ctx, systemctl, "restart", u.unit)
	}
	if err != nil {
		return fmt.Errorf("%s does not start, so %s; look at \"journalctl -u %s\": %w", u.unit, u.without, u.unit, err)
	}
	return nil
}

// mails returns the timer of the notifications if somebody has set them up.
func (s *Setup) mails() ([]service, error) {
	if on, err := s.exists(notify.SettingsPath); err != nil || !on {
		return nil, err
	}
	return []service{notifyTimer}, nil
}
