package setup

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/sshd"
)

const ufw = "/usr/sbin/ufw"

// firewall lets in SSH, the websites and the panel. Rules that exist already
// stay.
func (s *Setup) firewall(ctx context.Context) error {
	if err := errors.Join(s.openSSH(ctx)); err != nil {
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
	if limits, err := s.sshLimits(ctx); err != nil {
		return err
	} else if limits != "" {
		s.note(limits + ". The setup leaves that as it is")
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	if err != nil {
		return err
	}
	if strings.Contains(state, "Status: active\n") && strings.Contains(state, "\nDefault: deny (incoming)") {
		return nil
	}
	// sshd may listen elsewhere by now, or somebody may have come from another address.
	// If so, this is the last moment.
	if err := errors.Join(s.openSSH(ctx)); err != nil {
		return err
	}
	if reason, err := s.checkSSHLimits(ctx); err != nil {
		return err
	} else if reason != "" {
		return errors.New(reason)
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
func (s *Setup) keepSSHOpen(ctx context.Context) (firewall, ssh error) {
	if on, err := s.firewallOn(ctx); !on || err != nil {
		return err, nil
	}
	return s.openSSH(ctx)
}

// openSSH opens the ports of the running sshd and those it will have once it
// reads its configuration again. The first error is about the firewall. If the
// second is not nil, some ports are not known, and only the others were opened.
func (s *Setup) openSSH(ctx context.Context) (firewall, ssh error) {
	running, runningErr := s.runningSSH()
	conf, confErr := sshd.Effective(ctx, s.run)
	ports := append(running, conf.Ports()...)
	slices.Sort(ports)
	var rules []string
	for _, port := range slices.Compact(ports) {
		rules = append(rules, fmt.Sprintf("%d/tcp", port))
	}
	return s.open(ctx, sshPurpose, rules...), errors.Join(runningErr, confErr)
}

// checkSSHOpen makes sure that the firewall, if it is on, lets in every port of
// SSH. Its error names all that are closed.
func (s *Setup) checkSSHOpen(ctx context.Context) error {
	if on, err := s.firewallOn(ctx); !on || err != nil {
		return err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	present, err := s.added(ctx)
	if err != nil {
		return err
	}
	var closed []string
	for _, port := range ports {
		// One that is open for some is as the owner wants it.
		if everybody, some := present.sshRules(port).whoGetsIn(); !everybody && !some {
			closed = append(closed, fmt.Sprintf("port %d is not open in the firewall (try: ufw allow %d/tcp)", port, port))
		}
	}
	if len(closed) > 0 {
		return errors.New(strings.Join(closed, ", "))
	}
	return nil
}

// sshAdvice is what a refusal can tell the owner to do: the advice, if every port
// of SSH is open, and otherwise not to touch SSH yet. Whoever follows the advice
// must be able to log in afterwards.
func (s *Setup) sshAdvice(ctx context.Context, advice string) (string, error) {
	if err := s.checkSSHOpen(ctx); err != nil {
		return fmt.Sprintf("Do not reload or stop any SSH server and do not restart this machine yet, or you may lock yourself out: %v. Then run this command again", err), nil
	}
	on, err := s.firewallOn(ctx)
	if !on || err != nil {
		return advice, err
	}
	limits, err := s.sshLimits(ctx)
	if limits != "" {
		return limits + ". Make sure that you are one of them. " + advice, err
	}
	return "All these ports are open in the firewall. " + advice, err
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
		s.note("Closing port " + m[1] + "/tcp, which SSH no longer uses. Run \"simple-panel setup\" before you reload SSH with another port")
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

// added are the rules of the firewall: the output of "ufw show added", and what it does
// not say.
type added struct {
	text   string
	stored firewall.Stored
}

func (s *Setup) added(ctx context.Context) (added, error) {
	text, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return added{}, err
	}
	stored, err := firewall.ReadStored(s.at("/"))
	return added{text, stored}, err
}

// open adds those rules that are missing.
func (s *Setup) open(ctx context.Context, purpose string, ports ...string) error {
	present, err := s.added(ctx)
	if err != nil {
		return err
	}
	for _, port := range ports {
		if present.has(purpose, port) {
			continue
		}
		s.note("Opening port " + port + " for " + purpose)
		if _, err := s.command(ctx, ufw, "allow", port, "comment", comment(purpose)); err != nil {
			return err
		}
	}
	return nil
}

// has looks for a rule that lets everybody in at a port, given as "22/tcp". For SSH the
// owner may have chosen to limit the connections, or to let in only some addresses, which
// must not become everybody.
func (a added) has(purpose, port string) bool {
	if a.stored.Whole("ufw allow " + port) {
		return true
	}
	if purpose != sshPurpose {
		return false
	}
	number, _, _ := strings.Cut(port, "/")
	n, err := strconv.Atoi(number)
	everybody, some := a.sshRules(n).whoGetsIn()
	return err == nil && (everybody || some)
}
