package setup

import (
	"context"

	"github.com/robsonek/simple-panel/internal/apt"
)

// apt merges its lists over all files and takes the last of single values, so
// this name has to sort after those of Debian: 20auto-upgrades and
// 50unattended-upgrades.
const updatesConf = "/etc/apt/apt.conf.d/52simple-panel-unattended-upgrades"

// periodic turns the daily run on, whatever other files say.
const periodic = `APT::Periodic::Enable "1";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
`

func (s *Setup) updates(ctx context.Context) error {
	due, err := s.put("updates", map[string][]byte{updatesConf: append(apt.RenderOrigins(repositories), periodic...)})
	if err != nil || !due {
		return err
	}
	if _, err := s.command(ctx, systemctl, "enable", "--now", "apt-daily.timer", "apt-daily-upgrade.timer"); err != nil {
		return err
	}
	return s.done("updates")
}
