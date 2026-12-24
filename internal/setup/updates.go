package setup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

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

// panelSource is the source of the panel's own repository, which install.sh
// writes.
const panelSource = "/etc/apt/sources.list.d/simple-panel.sources"

// updateOrigins are the repositories that unattended-upgrades installs from,
// besides Debian's: also that of the panel, if the server has it.
func (s *Setup) updateOrigins() ([]apt.Repo, error) {
	data, err := os.ReadFile(s.at(panelSource))
	if errors.Is(err, fs.ErrNotExist) {
		return repositories, nil
	}
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		if uri, ok := strings.CutPrefix(strings.TrimSpace(line), "URIs: "); ok {
			panel := apt.Repo{Origin: "simple-panel", Suite: "stable", URI: uri}
			return append(slices.Clone(repositories), panel), nil
		}
	}
	return nil, fmt.Errorf("%s has no address of the repository; run install.sh again", panelSource)
}

func (s *Setup) updates(ctx context.Context) error {
	origins, err := s.updateOrigins()
	if err != nil {
		return err
	}
	due, err := s.put("updates", map[string][]byte{updatesConf: append(apt.RenderOrigins(origins), periodic...)})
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
