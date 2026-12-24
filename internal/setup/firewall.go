package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/sshd"
)

const ufw = firewall.Program

// firewall lets in SSH, the websites and the panel. Rules that exist already
// stay.
//
// The page of the panel can change the rules at the same time, and ufw only locks its
// single commands, so this holds the lock of the agent.
func (s *Setup) firewall(ctx context.Context) error {
	return s.exclusively(ctx, s.run, func() error { return s.closePorts(ctx) })
}

func (s *Setup) closePorts(ctx context.Context) error {
	if err := s.reloadFirewall(ctx); err != nil {
		return err
	}
	if err := s.nameClosed(errors.Join(s.openSSH(ctx))); err != nil {
		return err
	}
	if err := s.nameClosed(s.open(ctx, "websites", "80/tcp", "443/tcp", "443/udp")); err != nil {
		return err
	}
	if err := s.nameClosed(s.open(ctx, "panel", panelPort+"/tcp")); err != nil {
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
	active := strings.Contains(state, "Status: active\n")
	staysOn, err := s.firewallStaysOn()
	if err != nil {
		return err
	}
	if _, err := s.wanted(ctx, ufwUnit); err != nil {
		return err
	}
	closes := strings.Contains(state, "\nDefault: deny (incoming)") || strings.Contains(state, "\nDefault: reject (incoming)")
	if active && staysOn && closes {
		return s.firewallLoaded(ctx)
	}
	// sshd may listen elsewhere by now, or somebody may have come from another address.
	// If so, this is the last moment.
	err = errors.Join(s.openSSH(ctx))
	later := s.finished() && !(active && staysOn)
	if closed := certainlyClosed(err); later && closed != nil {
		return s.leftOff(active, "it would close SSH: "+strings.ReplaceAll(closed.Error(), "\n", "; "))
	}
	if err := s.nameClosed(err); err != nil {
		return err
	}
	reason, err := s.checkSSHLimits(ctx)
	if err == nil && reason == "" && later {
		reason, err = s.doubtsAboutSSH(ctx)
	}
	switch {
	case err != nil:
		return err
	case reason != "" && later:
		return s.leftOff(active, reason)
	case reason != "":
		return errors.New(reason)
	}
	if s.finished() {
		switch {
		case !active:
			s.note("Turning on the firewall, which was off")
		case !staysOn:
			s.note("Turning on the firewall for the next start of the system as well")
		case !closes:
			s.note("The firewall let in whatever no rule was about. Closing that")
		}
	}
	changes := [][]string{{"--force", "enable"}}
	if !closes {
		changes = [][]string{{"default", "deny", "incoming"}, {"--force", "enable"}}
	}
	for _, args := range changes {
		if err := s.changeFirewall(ctx, args...); err != nil {
			return err
		}
	}
	s.rulesLoaded = true
	return s.firewallLoaded(ctx)
}

// leftOff is the error of a later run that does not turn the firewall on, because a rule of
// the owner closes SSH or may close it. That is his decision only while the firewall is on:
// he may have turned it off to get in again.
func (s *Setup) leftOff(active bool, because string) error {
	s.firewallLeftOff = true
	// The error names the rules, so the list of what he has changed need not.
	maps.DeleteFunc(s.named, func(_, change string) bool { return strings.Contains(because, change) })
	off := "off"
	if active {
		off = "off after the next start of the system"
	}
	return fmt.Errorf("the firewall is %s, and the setup leaves it off, because %s. To look at the rules, run: ufw show added (\"ufw status numbered\" lists them only while the firewall is on). Then run this command again",
		off, strings.TrimSuffix(because, "."))
}

const firewallPart = "firewall" // for mark

// changeFirewall runs ufw for a change. Every one has to go through this. ufw does it in
// several steps: a reload first turns the firewall off, also for the next start of the
// system, and a deletion first empties the rules in the kernel. So neither the end of ctx
// nor a lost connection may kill it in between. If this program is killed, the note makes
// the next run put the firewall right.
func (s *Setup) changeFirewall(ctx context.Context, args ...string) error {
	if err := s.mark(firewallPart); err != nil {
		return err
	}
	if _, err := s.command(context.WithoutCancel(ctx), ufw, args...); err != nil {
		return err
	}
	return s.done(firewallPart)
}

// reloadFirewall gives the kernel the rules in the files of ufw, if the firewall is on and
// an earlier run may not have got that far. ufw writes a rule to its files first, so one
// that was ended in between has a rule that is only there.
func (s *Setup) reloadFirewall(ctx context.Context) error {
	if on, err := s.firewallOn(ctx); err != nil || !on || s.rulesLoaded || !s.due(firewallPart, false) {
		return err
	}
	if err := s.changeFirewall(ctx, "reload"); err != nil {
		return err
	}
	s.rulesLoaded = true
	return nil
}

// firewallLoaded makes sure that the kernel has what the files of ufw say about the ports
// of this server. ufw also ends without an error if the kernel refuses a rule.
func (s *Setup) firewallLoaded(ctx context.Context) error {
	closed, err := s.closedInKernel(ctx)
	if err != nil || len(closed) == 0 {
		return err
	}
	s.note("Loading the rules of the firewall again, because the kernel does not have all of them")
	if err := s.changeFirewall(ctx, "reload"); err != nil {
		return err
	}
	if closed, err = s.closedInKernel(ctx); err != nil || len(closed) == 0 {
		return err
	}
	return errors.New(strings.Join(closed, "; "))
}

// closedInKernel returns those ports of this server that are open in the files of ufw and
// closed in the kernel.
func (s *Setup) closedInKernel(ctx context.Context) ([]string, error) {
	rules, err := s.rules(ctx)
	if err != nil {
		return nil, err
	}
	ssh, err := s.sshPorts(ctx)
	if err != nil {
		return nil, err
	}
	kernel, err := firewall.ReadKernel(ctx, s.run, rules.IPv6)
	if err != nil {
		return nil, err
	}
	var closed []string
	for _, port := range ssh {
		switch everybody, some := sshRules(rules, port).whoGetsIn(); {
		case everybody:
			closed = append(closed, kernel.Closed(port, "tcp")...)
		case some && !kernel.OpenForSome(port, "tcp"):
			closed = append(closed, fmt.Sprintf("port %d/tcp is open for some in the files of the firewall and closed in the kernel; run: ufw reload", port))
		}
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp", panelPort + "/tcp"} {
		number, proto, _ := strings.Cut(port, "/")
		if n, err := strconv.Atoi(number); err == nil && isOpen(rules, "", port) {
			closed = append(closed, kernel.Closed(n, proto)...)
		}
	}
	return closed, nil
}

// isOpen reports whether the rules let everybody in at a port, given as "22/tcp". For SSH
// it is enough if some get in, see onlySomeGetIn.
func isOpen(rules firewall.Rules, purpose, port string) bool {
	number, _, _ := strings.Cut(port, "/")
	if n, err := strconv.Atoi(number); err == nil && purpose == sshPurpose && onlySomeGetIn(rules, n) {
		return true
	}
	state := portState(rules, purpose, port)
	return state.Open && state.By == nil
}

// portState is what the rules say about a port, given as "22/tcp". For SSH it leaves out
// what is for an application of another kind, such as 'Nginx Full', see parseSSHRule.
func portState(rules firewall.Rules, purpose, port string) firewall.Port {
	number, proto, _ := strings.Cut(port, "/")
	state := rules.Port(number, proto)
	n, err := strconv.Atoi(number)
	if err != nil || purpose != sshPurpose {
		return state
	}
	about := sshRules(rules, n).rules
	left := rules
	for state.By != nil && !state.Certain && !slices.ContainsFunc(about, func(r sshRule) bool { return r.text == state.By.Text }) {
		other := state.By.Text
		left.All = slices.DeleteFunc(slices.Clone(left.All), func(r firewall.Rule) bool { return r.Text == other })
		state = left.Port(number, proto)
	}
	if state.By != nil { // the same one for every port
		state.By = &rules.All[slices.IndexFunc(rules.All, func(r firewall.Rule) bool { return r.Text == state.By.Text })]
	}
	return state
}

// firewallStaysOn reports whether ufw turns the firewall on when the system starts. Its
// output only says if it is on now.
func (s *Setup) firewallStaysOn() (bool, error) {
	data, err := os.ReadFile(s.at("/etc/ufw/ufw.conf"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	on := false
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "ENABLED="); ok {
			on = strings.EqualFold(strings.Trim(value, `"'`), "yes")
		}
	}
	return on, nil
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

// keepSSHOpen is openSSH if the firewall is on. If it is off, SSH is open, and this leaves
// both as they are.
func (s *Setup) keepSSHOpen(ctx context.Context) (firewall, ssh error) {
	if on, err := s.firewallOn(ctx); !on || err != nil {
		return err, nil
	}
	err := s.exclusively(ctx, s.run, func() error {
		if err := s.reloadFirewall(ctx); err != nil {
			return err
		}
		firewall, ssh = s.openSSH(ctx)
		return nil
	})
	return errors.Join(err, firewall), ssh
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
		name := strconv.Itoa(port) + "/tcp"
		if state := portState(rules, sshPurpose, name); state.By != nil {
			closed = append(closed, closing{state, []string{name}}.String())
		} else if !state.Open {
			closed = append(closed, fmt.Sprintf("port %d is not open in the firewall (try: ufw allow %d/tcp)", port, port))
		}
	}
	if len(closed) > 0 {
		return errors.New(strings.Join(closed, ", "))
	}
	if closed, err = s.closedInKernel(ctx); err != nil {
		return err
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
		if err := s.changeFirewall(ctx, args...); err != nil {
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

// nameClosed takes the rules of the owner that close a port out of an error after the
// setup, when they are his decision, and returns the rest.
func (s *Setup) nameClosed(err error) error {
	if err == nil || !s.finished() {
		return err
	}
	var closed errClosed
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var rest error
		for _, err := range joined.Unwrap() {
			rest = errors.Join(rest, s.nameClosed(err))
		}
		return rest
	}
	if !errors.As(err, &closed) {
		return err
	}
	// The look at the server before the steps has often named it, with all ports at once.
	start := fmt.Sprintf("the firewall rule %q ", closed.By.Text)
	for _, text := range s.named {
		if strings.HasPrefix(text, start) {
			return nil
		}
	}
	s.named[closed.Error()] = closed.Error()
	return nil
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

// certainlyClosed returns those parts of an error that are an errClosed without a doubt.
func certainlyClosed(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var certain error
		for _, err := range joined.Unwrap() {
			certain = errors.Join(certain, certainlyClosed(err))
		}
		return certain
	}
	if closed, ok := err.(errClosed); ok && closed.Certain {
		return closed
	}
	return nil
}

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
	for i, port := range append(ports, "80/tcp", "443/tcp", "443/udp", panelPort+"/tcp") {
		purpose := ""
		if i < len(ports) {
			purpose = sshPurpose
		}
		state := portState(rules, purpose, port)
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
		number, _, _ := strings.Cut(port, "/")
		if n, err := strconv.Atoi(number); err == nil && purpose == sshPurpose && onlySomeGetIn(rules, n) {
			continue // that is as the owner wants it, and must not become everybody
		}
		state := portState(rules, purpose, port)
		if state.By != nil {
			closed = errors.Join(closed, errClosed{closing{state, []string{port}}})
			continue
		}
		if state.Open { // the owner may have chosen to limit the connections
			continue
		}
		s.note("Opening port " + port + " for " + purpose)
		if err := s.changeFirewall(ctx, opening(state, port, comment(purpose))...); err != nil {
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
