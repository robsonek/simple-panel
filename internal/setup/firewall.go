package setup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/sshd"
)

const ufw = firewall.Program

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

// onlySomeGetIn reports whether the owner lets only some people in at a port of SSH.
// That stays so: it must not become everybody.
func onlySomeGetIn(rules firewall.Rules, port int) bool {
	everybody, some := sshRules(rules, port).whoGetsIn()
	return some && !everybody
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
	rules, err := s.rules(ctx)
	if err != nil {
		return err
	}
	var closed []string
	for _, port := range ports {
		if onlySomeGetIn(rules, port) {
			continue // as the owner wants it
		}
		number := strconv.Itoa(port)
		if state := rules.Port(number, "tcp"); state.By != nil {
			closed = append(closed, closing{state, []string{number + "/tcp"}}.String())
		} else if !state.Open {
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
// listens on nor is configured for, and those that the agent has handed over: they
// may be for some addresses only.
func (s *Setup) closeOldSSH(ctx context.Context) error {
	if running, err := s.runningSSH(); err != nil || len(running) == 0 {
		return err
	}
	used, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	rules, err := s.rules(ctx)
	if err != nil {
		return err
	}
	for _, r := range rules.All {
		if r.Comment != comment(sshPurpose) || r.Action != "allow" || r.Rule == nil || r.Rule.Proto != "tcp" {
			continue
		}
		number := r.Rule.Port.String()
		if port, err := strconv.Atoi(number); err != nil || slices.Contains(used, port) {
			continue
		}
		s.note("Closing port " + number + "/tcp, which SSH no longer uses. Run \"simple-panel setup\" before you reload SSH with another port")
		// With the comment, so that it never hits a rule of the owner.
		args := append([]string{"delete"}, strings.Fields(r.Text)[1:]...)
		args = append(args, "comment", comment(sshPurpose))
		if _, err := s.command(ctx, ufw, args...); err != nil {
			return err
		}
	}
	return nil
}

const sshPurpose = "SSH"

func comment(purpose string) string { return "simple-panel: " + purpose }

// rules returns the rules of ufw.
func (s *Setup) rules(ctx context.Context) (firewall.Rules, error) {
	added, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return firewall.Rules{}, err
	}
	stored, err := firewall.ReadStored(s.at("/"))
	return firewall.Parse(added, stored), err
}

// closing is a rule of the owner that keeps people from ports that the setup opens.
// The setup neither replaces it nor opens a port behind it.
type closing struct {
	firewall.Port
	ports []string // such as "22/tcp"
}

func (c closing) String() string {
	how, kind := "closes", ""
	if !c.Certain {
		how = "may close"
	}
	if c.Kind != "" {
		kind = " for " + c.Kind
	}
	return fmt.Sprintf("the firewall rule %q %s port %s%s, which this server needs; to remove it, run: %s", c.By.Text, how, strings.Join(c.ports, ", "), kind, c.By.Remove())
}

// errClosed has a closing.
type errClosed struct{ closing }

func (e errClosed) Error() string { return e.String() }

// checkFirewall looks for rules that would keep people from the ports that the
// setup opens, before it changes anything.
func (s *Setup) checkFirewall(ctx context.Context) ([]string, error) {
	if ok, err := s.exists(ufw); err != nil || !ok {
		return nil, err
	}
	rules, err := s.rules(ctx)
	if err != nil {
		return nil, err
	}
	// checkSSH reports what is wrong with sshd itself.
	ssh, _ := s.runningSSH()
	if conf, err := sshd.Effective(ctx, s.run); err == nil {
		ssh = append(ssh, conf.Ports()...)
	}
	slices.Sort(ssh)
	var ports []string
	for _, port := range slices.Compact(ssh) {
		if !onlySomeGetIn(rules, port) {
			ports = append(ports, strconv.Itoa(port)+"/tcp")
		}
	}
	var found []closing
	for _, port := range append(ports, "80/tcp", "443/tcp", "443/udp", panelPort+"/tcp") {
		number, proto, _ := strings.Cut(port, "/")
		state := rules.Port(number, proto)
		if state.By == nil {
			continue
		}
		if i := slices.IndexFunc(found, func(c closing) bool { return c.By == state.By && c.Certain == state.Certain && c.Kind == state.Kind }); i >= 0 {
			found[i].ports = append(found[i].ports, port)
		} else {
			found = append(found, closing{state, []string{port}})
		}
	}
	var reasons []string
	for _, c := range found {
		reasons = append(reasons, c.String())
	}
	return reasons, nil
}

// open adds those rules that are missing. A port that a rule of the owner closes
// stays as it is, and is an errClosed.
func (s *Setup) open(ctx context.Context, purpose string, ports ...string) error {
	rules, err := s.rules(ctx)
	if err != nil {
		return err
	}
	var closed error
	for _, port := range ports {
		number, proto, _ := strings.Cut(port, "/")
		if n, err := strconv.Atoi(number); err == nil && purpose == sshPurpose && onlySomeGetIn(rules, n) {
			continue // that is as the owner wants it, and must not become everybody
		}
		state := rules.Port(number, proto)
		if state.By != nil {
			closed = errors.Join(closed, errClosed{closing{state, []string{port}}})
			continue
		}
		if state.Open { // the owner may have chosen to limit the connections
			continue
		}
		s.note("Opening port " + port + " for " + purpose)
		if _, err := s.command(ctx, ufw, opening(state, port, comment(purpose))...); err != nil {
			return err
		}
	}
	return closed
}

// opening returns the arguments for ufw that open a port, given as "22/tcp". If only one
// kind of address is missing, the rule is about that one alone, and like the one for the
// other kind: ufw would replace a rule of the owner for that, even one that has no effect
// behind others.
func opening(state firewall.Port, port, note string) []string {
	args := []string{"allow", port}
	if like := state.Like; like != nil {
		args, note = strings.Fields(like.Action+" "+like.Log+" "+port), like.Comment
	}
	if len(state.Missing) == 1 {
		number, proto, _ := strings.Cut(port, "/")
		args = append(args[:len(args)-1], "proto", proto, "from", firewall.Everybody(state.Missing[0]), "to", "any", "port", number)
	}
	if note != "" {
		args = append(args, "comment", note)
	}
	return args
}
