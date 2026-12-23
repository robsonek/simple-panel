package setup

import (
	"context"
	"fmt"
	"strings"

	"github.com/robsonek/simple-panel/internal/sshd"
)

const ufw = "/usr/sbin/ufw"

// firewall lets in SSH, the websites and the panel. Rules that exist already
// stay.
func (s *Setup) firewall(ctx context.Context) error {
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	type rule struct{ port, purpose string }
	var rules []rule
	for _, port := range conf.Ports() {
		rules = append(rules, rule{fmt.Sprintf("%d/tcp", port), "SSH"})
	}
	rules = append(rules, rule{"80/tcp", "websites"}, rule{"443/tcp", "websites"}, rule{"443/udp", "websites"}, rule{"8443/tcp", "panel"})

	present, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return err
	}
	// The one for SSH comes first, and all of them before the firewall is turned on.
	for _, r := range rules {
		if hasRule(present, r.port) {
			continue
		}
		s.note("Opening port " + r.port + " for " + r.purpose)
		if _, err := s.command(ctx, ufw, "allow", r.port, "comment", "simple-panel: "+r.purpose); err != nil {
			return err
		}
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	if err != nil {
		return err
	}
	if strings.Contains(state, "Status: active\n") && strings.Contains(state, "\nDefault: deny (incoming)") {
		return nil
	}
	for _, args := range [][]string{{"default", "deny", "incoming"}, {"--force", "enable"}} {
		if _, err := s.command(ctx, ufw, args...); err != nil {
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
