package setup

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/apt"
)

// updateOrigins are the repositories that unattended-upgrades can install from, besides
// Debian's: also that of the panel, if the server has it. manual are the names of those that
// wait for somebody, which is chosen in the panel.
func (s *Setup) updateOrigins() (repos []apt.Repo, manual []string, err error) {
	if repos, err = s.upstream(); err != nil {
		return nil, nil, err
	}
	panel, err := apt.ReadPanelRepo(s.at(apt.PanelSource))
	if err != nil {
		return nil, nil, err
	}
	if panel != nil {
		repos = append(repos, *panel)
	}
	manual, err = apt.ReadManual(s.at(apt.ManualPath))
	return repos, manual, err
}

func (s *Setup) updates(ctx context.Context) error {
	// The agent changes the same file when somebody chooses another mode.
	var due bool
	err := s.exclusively(ctx, s.run, func() error {
		origins, manual, err := s.updateOrigins()
		if err == nil {
			due, err = s.put("updates", map[string][]byte{apt.AutomaticConf: apt.RenderAutomatic(origins, manual)})
		}
		return err
	})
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

func (s *Setup) resultUpdates(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, updateTimers...)
	if err != nil {
		return nil, err
	}
	automatic, err := apt.ReadAutomatic(ctx, s.run)
	if err != nil {
		return nil, err
	}
	const others = "/etc/apt/apt.conf or another file in /etc/apt/apt.conf.d"
	for _, setting := range automatic.Off() {
		problems = append(problems, s.changed("updates "+setting, fmt.Sprintf("there are no automatic security updates, because %s turns %s off", others, setting))...)
	}
	if !automatic.CoversSecurity() {
		problems = append(problems, s.changed("updates security", fmt.Sprintf("the security updates of Debian are not installed by themselves, because %s leaves them out of Unattended-Upgrade::Origins-Pattern", others))...)
	}
	repos, manual, err := s.updateOrigins()
	if err != nil {
		return append(problems, err.Error()), nil
	}
	var left, waiting []string
	for _, repo := range repos {
		switch pattern, manual := automatic.Covers(repo), slices.Contains(manual, repo.Name); {
		case manual && pattern != "":
			problems = append(problems, s.changed("updates origin "+repo.Name, fmt.Sprintf("automatic updates from the repositories of %s are turned off in the panel, but go on: %s has the pattern %q", repo.Name, others, pattern))...)
		case manual:
			waiting = append(waiting, repo.Name)
		case pattern == "":
			left = append(left, repo.Name)
		}
	}
	if len(left) > 0 {
		problems = append(problems, s.changed("updates origins", fmt.Sprintf("updates from the repositories of %s are not installed by themselves, because %s leaves them out", strings.Join(left, ", "), others))...)
	}
	if len(waiting) > 0 {
		s.named["updates manual"] = fmt.Sprintf("automatic updates from the repositories of %s are turned off, so security updates wait as well, until somebody installs them. That was chosen in the panel, on the page Server, and can be changed there", strings.Join(waiting, ", "))
	}
	return problems, nil
}
