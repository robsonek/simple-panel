package setup

import (
	"context"

	"github.com/robsonek/simple-panel/internal/apt"
)

// apt merges its lists over all files and takes the last of single values, so
// this name has to sort after those of Debian: 20auto-upgrades and
// 50unattended-upgrades.
const updatesConf = "/etc/apt/apt.conf.d/52simple-panel-unattended-upgrades"

// periodic turns the daily run on. A file that apt reads later can turn it off again,
// which resultUpdates looks at.
const periodic = `APT::Periodic::Enable "1";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
`

func (s *Setup) updates(ctx context.Context) error {
	due, err := s.put("updates", map[string][]byte{updatesConf: append(apt.RenderOrigins(repositories), periodic...)})
	if err != nil {
		return err
	}
	// apt reads the file in every run.
	for _, timer := range updateTimers {
		if _, err := s.keep(ctx, timer); err != nil {
			return err
		}
	}
	if !due {
		return nil
	}
	return s.done("updates")
}
