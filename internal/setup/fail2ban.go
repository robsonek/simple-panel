package setup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/robsonek/simple-panel/internal/agent"
)

const (
	fail2banClient = "/usr/bin/fail2ban-client"

	jailConf = "/etc/fail2ban/jail.d/simple-panel.conf"
)

var jails = []string{"sshd"}

// fail2ban blocks addresses that guess passwords of SSH. Nobody loses the websites by that, and so
// neither the panel, which has their port: it refuses such an address itself.
func (s *Setup) fail2ban(ctx context.Context) error {
	numbers, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	due, err := s.put("fail2ban", agent.JailFiles(numbers))
	if err != nil {
		return err
	}
	if err := s.wanted(ctx, fail2banUnit); err != nil {
		return err
	}
	state, err := s.unitState(ctx, fail2banUnit.unit)
	if err != nil {
		return err
	}
	if !due {
		reason := errors.New("it does not run")
		if state.running() { // maybe only since a moment ago, without all jails yet
			reason = poll(ctx, func() error { return s.checkJails(ctx) })
		}
		if reason == nil {
			return nil
		}
		s.note(fmt.Sprintf("Starting %s again: %v", fail2banUnit.unit, reason))
	}
	if _, err := s.command(ctx, fail2banClient, "-t"); err != nil {
		return err
	}
	// Present bans are kept over a restart.
	if err := s.restart(ctx, fail2banUnit); err != nil {
		return err
	}
	if err := poll(ctx, func() error { return s.checkJails(ctx) }); err != nil {
		return err
	}
	return s.done("fail2ban")
}

// checkJails makes sure that fail2ban runs with all jails.
func (s *Setup) checkJails(ctx context.Context) error {
	out, err := s.command(ctx, fail2banClient, "status")
	if err != nil {
		return err
	}
	for _, jail := range jails {
		if !strings.Contains(out, jail) {
			return fmt.Errorf("fail2ban runs without the jail %s", jail)
		}
	}
	return nil
}
