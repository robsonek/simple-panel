package setup

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/sshd"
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
	if err := s.closeOldSSH(ctx); err != nil {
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

// firewallOn reports whether the firewall works and an earlier run may have
// turned it on.
func (s *Setup) firewallOn(ctx context.Context) (bool, error) {
	if s.record == nil {
		return false, nil
	}
	if ok, err := s.exists(ufw); !ok || err != nil {
		return false, err
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	return strings.Contains(state, "Status: active\n"), err
}

// keepSSHOpen is openSSH if the firewall is on.
func (s *Setup) keepSSHOpen(ctx context.Context) error {
	if on, err := s.firewallOn(ctx); !on || err != nil {
		return err
	}
	return s.openSSH(ctx)
}

// openSSH opens the ports of the running sshd and those it will have once it
// reads its configuration again. If one of them is not known, it opens the others
// and returns an error.
func (s *Setup) openSSH(ctx context.Context) error {
	running, runningErr := s.runningSSH()
	conf, confErr := sshd.Effective(ctx, s.run)
	ports := append(running, conf.Ports()...)
	slices.Sort(ports)
	var rules []string
	for _, port := range slices.Compact(ports) {
		rules = append(rules, fmt.Sprintf("%d/tcp", port))
	}
	return errors.Join(s.open(ctx, sshPurpose, rules...), runningErr, confErr)
}

// checkSSHOpen makes sure that the firewall, if it is on, lets in every port of
// SSH.
func (s *Setup) checkSSHOpen(ctx context.Context) error {
	if on, err := s.firewallOn(ctx); !on || err != nil {
		return err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	present, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return err
	}
	for _, port := range ports {
		if !hasRule(present, fmt.Sprintf("%d/tcp", port)) {
			return fmt.Errorf("port %d is not open in the firewall, although sshd uses it", port)
		}
	}
	return nil
}

// closeOldSSH removes the rules that openSSH made for ports that sshd neither
// listens on nor is configured for.
func (s *Setup) closeOldSSH(ctx context.Context) error {
	if running, err := s.runningSSH(); err != nil || len(running) == 0 {
		return err
	}
	used, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	present, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return err
	}
	for _, m := range ownSSHRule.FindAllStringSubmatch(present, -1) {
		if port, err := strconv.Atoi(m[1]); err != nil || slices.Contains(used, port) {
			continue
		}
		s.note("Closing port " + m[1] + "/tcp, which SSH no longer uses")
		// With the comment, so that it never hits a rule of the owner.
		if _, err := s.command(ctx, ufw, "delete", "allow", m[1]+"/tcp", "comment", comment(sshPurpose)); err != nil {
			return err
		}
	}
	return nil
}

const sshPurpose = "SSH"

func comment(purpose string) string { return "simple-panel: " + purpose }

var ownSSHRule = regexp.MustCompile(`(?m)^ufw allow (\d+)/tcp comment '` + comment(sshPurpose) + `'$`)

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
		if _, err := s.command(ctx, ufw, "allow", port, "comment", comment(purpose)); err != nil {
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
