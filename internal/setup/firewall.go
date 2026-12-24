package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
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
	if len(s.sshAlone) == 0 {
		if err := s.nameClosed(errors.Join(s.openSSH(ctx))); err != nil {
			return err
		}
	}
	if err := s.nameClosed(s.open(ctx, "websites", "80/tcp", "443/tcp", "443/udp")); err != nil {
		return err
	}
	if err := s.nameClosed(s.open(ctx, "panel", panelPort+"/tcp")); err != nil {
		return err
	}
	if len(s.sshAlone) == 0 {
		if err := s.closeOldSSH(ctx); err != nil {
			return err
		}
	}
	if limits, err := s.sshLimits(ctx); err != nil {
		return err
	} else if limits != "" {
		s.note(limits + ". The setup leaves that as it is")
	}
	if err := s.nameWebLimits(ctx); err != nil {
		return err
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
	later := s.finished() && !(active && staysOn)
	if len(s.sshAlone) > 0 {
		unknown := "it does not know for certain at which ports SSH has to stay open: " + strings.Join(s.sshAlone, "; ")
		if later {
			return s.leftOff(active, unknown)
		}
		return errors.New("the firewall lets in whatever no rule is about, and the setup does not close that, because " + unknown)
	}
	// sshd may listen elsewhere by now, or somebody may have come from another address.
	// If so, this is the last moment.
	err = errors.Join(s.openSSH(ctx))
	if later && errors.As(err, new(errClosed)) {
		return s.leftOff(active, "it would close SSH: "+strings.ReplaceAll(err.Error(), "\n", "; "))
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

// nameWebLimits tells which ports of the panel and the websites the owner has opened for
// some addresses only.
func (s *Setup) nameWebLimits(ctx context.Context) error {
	present, err := s.added(ctx)
	if err != nil {
		return err
	}
	if limit := present.webLimit(panelPort + "/tcp"); limit != "" {
		s.note(limit + ". That protects the panel, and the setup leaves it as it is." + present.openForAll(panelPort+"/tcp"))
	}
	for _, port := range []string{"80/tcp", "443/udp", "443/tcp"} { // the last one tells for both
		if limit := present.webLimit(port); limit != "" {
			s.named[limit] = limit + ". Certificates of Let's Encrypt need port 80 from everywhere." + present.openForAll(port)
		}
	}
	return nil
}

// openForAll says how to open a limited port for everybody.
func (a added) openForAll(port string) string {
	remove := ""
	if closing := a.port(port).closing; closing != "" { // a rule behind it would have no effect
		remove = "ufw delete " + strings.TrimPrefix(closing, "ufw ") + " && "
	}
	return " To let everybody in, run: " + remove + "ufw allow " + port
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
	present, err := s.added(ctx)
	if err != nil {
		return nil, err
	}
	ssh, err := s.sshPorts(ctx)
	if err != nil {
		return nil, err
	}
	kernel := map[string]string{}
	for kind, args := range map[string][]string{"IPv4": {"/usr/sbin/iptables", "ufw-user-input"}, "IPv6": {"/usr/sbin/ip6tables", "ufw6-user-input"}} {
		if kind == "IPv6" && !present.stored.IPv6 {
			continue
		}
		if kernel[kind], err = s.command(ctx, args[0], "-S", args[1]); err != nil {
			return nil, err
		}
	}
	var closed []string
	look := func(port string, everybody bool) {
		number, proto, _ := strings.Cut(port, "/")
		n, _ := strconv.Atoi(number)
		found := 0
		for _, kind := range slices.Sorted(maps.Keys(kernel)) {
			if kernelOpens(kernel[kind], n, proto, everybody) {
				found++
			} else if everybody {
				closed = append(closed, fmt.Sprintf("port %s is open in the files of the firewall and closed in the kernel for %s; run: ufw reload", port, kind))
			}
		}
		if !everybody && found == 0 {
			closed = append(closed, fmt.Sprintf("port %s is open for some in the files of the firewall and closed in the kernel; run: ufw reload", port))
		}
	}
	for _, port := range ssh {
		if everybody, some := present.sshRules(port).whoGetsIn(); everybody || some {
			look(fmt.Sprintf("%d/tcp", port), everybody)
		}
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp", panelPort + "/tcp"} {
		if everybody, some := present.webRules(port).whoGetsIn(); everybody || some {
			look(port, everybody)
		}
	}
	return closed, nil
}

var (
	kernelAccepts = regexp.MustCompile(` -j (ACCEPT|ufw6?-user-limit-accept)$`)
	kernelProto   = regexp.MustCompile(` -p (\w+)`)
	kernelPorts   = regexp.MustCompile(` --dports? ([\d,:]+)`)
	kernelSome    = regexp.MustCompile(` -(s|d|i) | --sports? `)
)

// kernelOpens reports whether rules, as "iptables -S" prints them, let people in at a port:
// everybody, or at least some.
func kernelOpens(rules string, port int, proto string, everybody bool) bool {
	for line := range strings.Lines(rules) {
		line = strings.TrimSpace(line)
		if !kernelAccepts.MatchString(line) || everybody && kernelSome.MatchString(line) {
			continue
		}
		if m := kernelProto.FindStringSubmatch(line); m != nil && m[1] != proto {
			continue
		}
		if m := kernelPorts.FindStringSubmatch(line); m == nil || hasPort(m[1], port) {
			return true
		}
	}
	return false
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
	var byRule error
	var closed []string
	for _, port := range ports {
		// One that is open for some is as the owner wants it.
		if everybody, some := present.sshRules(port).whoGetsIn(); !everybody && !some {
			name := fmt.Sprintf("%d/tcp", port)
			if state := present.port(name); state.closing != "" {
				byRule = errors.Join(byRule, state.closed(name))
				continue
			}
			closed = append(closed, fmt.Sprintf("port %d is not open in the firewall (try: ufw allow %d/tcp)", port, port))
		}
	}
	if len(closed) == 0 {
		if closed, err = s.closedInKernel(ctx); err != nil {
			return err
		}
	}
	if len(closed) > 0 {
		return errors.Join(errors.New(strings.Join(closed, ", ")), byRule)
	}
	return byRule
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
		if err := s.changeFirewall(ctx, "delete", "allow", m[1]+"/tcp", "comment", comment(sshPurpose)); err != nil {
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
	first  bool // the setup has not finished yet, see webRules
}

func (s *Setup) added(ctx context.Context) (added, error) {
	text, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return added{}, err
	}
	stored, err := firewall.ReadStored(s.at("/"))
	return added{text, stored, !s.finished()}, err
}

// general is a rule for a port that is about nobody in particular.
var general = regexp.MustCompile(`^ufw (allow|limit|deny|reject)(?: (?:log|log-all))? ([\d,:]+)(?:/(tcp|udp))?$`)

// portState is what the general rules say about a port.
type portState struct {
	open bool // for everybody

	// closing is a rule that keeps out everybody with an address of this kind, see
	// sshAccess.closing.
	closing, kind string

	// missing are the kinds of addresses for which no rule is about the port, as ufw calls
	// all of them.
	missing []string

	// like is the action of a rule for exactly this port that is there for one kind only,
	// with its log and its comment.
	like []string
	note string
}

// port looks at the rules for a port, given as "22/tcp". ufw replaces a rule by a new one
// for the same port, even if that says the opposite or has no limit, so the setup must
// know what is there.
func (a added) port(port string) portState {
	number, proto, _ := strings.Cut(port, "/")
	n, err := strconv.Atoi(number)
	state := portState{open: err == nil}
	access := a.webRules(port) // which is exact for the ports of SSH as well
	for i, kind := range []string{"IPv4", "IPv6"} {
		all := []string{"0.0.0.0/0", "::/0"}[i]
		if i == 1 && !a.stored.IPv6 {
			break
		}
		first, found := len(a.text), false
		var opens bool
		for line := range strings.Lines(a.text) {
			text, note, _ := strings.Cut(strings.TrimSpace(line), " comment ")
			m := general.FindStringSubmatch(text)
			if m == nil || !hasPort(m[2], n) || m[3] != "" && m[3] != proto {
				continue
			}
			ipv4, ipv6 := a.stored.Places(text)
			place := []int{ipv4, ipv6}[i]
			if place < 0 || place > first {
				continue
			}
			first, found = place, true
			opens = m[1] == "allow" || m[1] == "limit"
			if opens && m[2]+"/"+m[3] == port {
				words := strings.Fields(text)
				state.like, state.note = words[1:len(words)-1], strings.Trim(note, "'")
			}
		}
		closing := access.closing(i == 1)
		state.open = state.open && found && opens && closing == ""
		if !found {
			state.missing = append(state.missing, all)
		}
		if closing != "" && state.closing == "" {
			state.closing, state.kind = closing, kind
		}
	}
	return state
}

// opening returns the arguments for ufw that open the port, with the comment of the setup
// unless there is a rule like it. If only one kind of addresses is missing, the rule is
// about that one alone: ufw would replace a rule of the owner for the other kind, even one
// that has no effect behind others.
func (a added) opening(state portState, port, note string) []string {
	number, proto, _ := strings.Cut(port, "/")
	action := []string{"allow"}
	if state.like != nil {
		action, note = state.like, state.note
	}
	args := append(slices.Clone(action), port)
	if len(state.missing) == 1 && a.stored.IPv6 {
		args = append(slices.Clone(action), "proto", proto, "from", state.missing[0], "to", "any", "port", number)
	}
	if note != "" {
		args = append(args, "comment", note)
	}
	return args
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
	s.named[closed.Error()] = closed.Error()
	return nil
}

// errClosed is a rule of the owner that keeps people from a port that the setup opens.
// The setup neither replaces it nor opens a port behind it.
type errClosed string

func (e errClosed) Error() string { return string(e) }

func (state portState) closed(port string) errClosed {
	return errClosed(fmt.Sprintf("the firewall rule %q closes port %s for %s, which this server needs; to remove it, run: ufw delete %s",
		state.closing, port, state.kind, strings.TrimPrefix(state.closing, "ufw ")))
}

// checkFirewall looks for such rules before anything is changed.
func (s *Setup) checkFirewall(ctx context.Context) ([]string, error) {
	if ok, err := s.exists(ufw); err != nil || !ok {
		return nil, err
	}
	present, err := s.added(ctx)
	if err != nil {
		return nil, err
	}
	var reasons []string
	look := func(purpose, port string) {
		if state := present.port(port); state.closing != "" && !present.has(purpose, port) {
			reasons = append(reasons, state.closed(port).Error())
		}
	}
	// checkSSH reports what is wrong with sshd itself.
	ports, _ := s.runningSSH()
	if conf, err := sshd.Effective(ctx, s.run); err == nil {
		ports = append(ports, conf.Ports()...)
	}
	slices.Sort(ports)
	for _, port := range slices.Compact(ports) {
		look(sshPurpose, fmt.Sprintf("%d/tcp", port))
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp", panelPort + "/tcp"} {
		look("", port)
	}
	return reasons, nil
}

// open adds those rules that are missing. A port that a rule of the owner closes stays as
// it is, and is an errClosed.
func (s *Setup) open(ctx context.Context, purpose string, ports ...string) error {
	present, err := s.added(ctx)
	if err != nil {
		return err
	}
	var closed error
	for _, port := range ports {
		if present.has(purpose, port) {
			continue
		}
		state := present.port(port)
		if state.closing != "" {
			closed = errors.Join(closed, state.closed(port))
			continue
		}
		s.note("Opening port " + port + " for " + purpose)
		if err := s.changeFirewall(ctx, present.opening(state, port, comment(purpose))...); err != nil {
			return err
		}
	}
	return closed
}

// has reports whether nothing is to be done about a port, given as "22/tcp", because
// everybody gets in, or because the owner has chosen to let in only some addresses, which
// must not become everybody.
func (a added) has(purpose, port string) bool {
	if a.port(port).open {
		return true
	}
	if purpose != sshPurpose {
		everybody, some := a.webRules(port).whoGetsIn()
		if port == "443/udp" && !everybody && !some { // the same websites, over HTTP/3
			_, some = a.webRules("443/tcp").whoGetsIn()
		}
		return everybody || some
	}
	number, _, _ := strings.Cut(port, "/")
	n, err := strconv.Atoi(number)
	everybody, some := a.sshRules(n).whoGetsIn()
	return err == nil && (everybody || some)
}
