package setup

import (
	"context"
	"fmt"
	"strings"
)

const ufw = "/usr/sbin/ufw"

// firewall lets in SSH, the websites and the panel. Rules that exist already
// stay.
func (s *Setup) firewall(ctx context.Context) error {
	if err := s.openSSH(ctx); err != nil {
		return err
	}
	if err := s.open(ctx, "websites", "80/tcp", "443/tcp", "443/udp"); err != nil {
		return err
	}
	if err := s.open(ctx, "panel", panelPort+"/tcp"); err != nil {
		return err
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	if err != nil {
		return err
	}
	if strings.Contains(state, "Status: active\n") && strings.Contains(state, "\nDefault: deny (incoming)") {
		return nil
	}
	// sshd may listen elsewhere by now. If so, this is the last moment.
	if err := s.openSSH(ctx); err != nil {
		return err
	}
	for _, args := range [][]string{{"default", "deny", "incoming"}, {"--force", "enable"}} {
		if _, err := s.command(ctx, ufw, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) openSSH(ctx context.Context) error {
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	var rules []string
	for _, port := range ports {
		rules = append(rules, fmt.Sprintf("%d/tcp", port))
	}
	return s.open(ctx, "SSH", rules...)
}

// open adds those rules that are missing.
func (s *Setup) open(ctx context.Context, purpose string, ports ...string) error {
	present, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return err
	}
	for _, port := range ports {
		if hasRule(present, port) {
			continue
		}
		s.note("Opening port " + port + " for " + purpose)
		if _, err := s.command(ctx, ufw, "allow", port, "comment", "simple-panel: "+purpose); err != nil {
			return err
		}
	}
	return nil
}

// hasRule looks for "allow PORT" in the output of "ufw show added".
func hasRule(added, port string) bool {
	for line := range strings.Lines(added) {
		rule, _, _ := strings.Cut(strings.TrimSpace(line), " comment ")
		if rule == "ufw allow "+port {
			return true
		}
	}
	return false
}
