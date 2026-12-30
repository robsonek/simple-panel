package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/sshd"
)

const ufw = "/usr/sbin/ufw"

// firewall lets in SSH and the websites, which the panel shares a port with. Rules that exist already
// stay.
//
// The page of the panel can change the rules at the same time, and ufw only locks its
// single commands, so this holds the lock of the agent.
func (s *Setup) firewall(ctx context.Context) error {
	return s.exclusively(ctx, s.run, func() error { return s.closePorts(ctx) })
}

// closePorts makes the firewall let in what the server needs and nothing else. Only then it is so that a rule for some is for them alone.
func (s *Setup) closePorts(ctx context.Context) error {
	if err := s.closeRest(ctx); err != nil {
		return err
	}
	if limits, err := s.sshLimits(ctx); err != nil {
		return err
	} else if limits != "" {
		s.note(limits + ". The setup leaves that as it is")
	}
	return s.nameWebLimits(ctx)
}

func (s *Setup) closeRest(ctx context.Context) error {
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
	// If ufw has turned the firewall off to load its rules, the kernel can only be asked once it is on again.
	reloadFailed := s.cutOff(firewallReloadPart)
	closeOld := func() error {
		if len(s.sshAlone) > 0 || s.sshWaits {
			return nil
		}
		return s.closeOldSSH(ctx)
	}
	if !reloadFailed {
		if err := closeOld(); err != nil {
			return err
		}
	}
	if !s.finished() && len(s.sshAlone) == 0 {
		if err := s.nameSSHDoubts(ctx); err != nil {
			return err
		}
	}
	state, active, err := s.ufwState(ctx)
	if err != nil {
		return err
	}
	staysOn, err := s.firewallStaysOn()
	if err != nil {
		return err
	}
	if _, err := s.wanted(ctx, ufwUnit); err != nil {
		return err
	}
	closes := refusesRest(state)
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
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	reason, err := s.checkSSHLimits(ctx, conf)
	if err == nil && reason == "" && later && !reloadFailed { // it was on with these rules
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
	if active { // to turn it on loads all rules again, as a reload does
		if err := s.mark(firewallReloadPart); err != nil {
			return err
		}
	}
	for _, args := range changes {
		if err := s.changeFirewall(ctx, args...); err != nil {
			if on, unknown := s.firewallOn(ctx); unknown == nil && !on && (active || reloadFailed) {
				s.firewallLeftOff = true
				return errOff{err}
			}
			return err
		}
	}
	s.rulesLoaded = true
	if err := s.done(firewallReloadPart); err != nil {
		return err
	}
	if err := s.firewallLoaded(ctx); err != nil || !reloadFailed {
		return err
	}
	return closeOld()
}

// nameWebLimits tells which ports of the websites, one of which the panel shares, the owner has opened for
// some addresses only.
func (s *Setup) nameWebLimits(ctx context.Context) error {
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	for _, port := range []string{"80/tcp", "443/udp", "443/tcp"} { // the last one tells for both
		if limit := webLimit(present, port); limit != "" {
			s.named[limit] = limit + ". Certificates of Let's Encrypt need port 80 from everywhere." + openForAll(present, port)
		}
	}
	return nil
}

// openForAll says how to open a limited port for everybody.
func openForAll(present firewall.Rules, port string) string {
	remove := ""
	if closing := present.Port(port).Closing; closing != "" { // a rule behind it would have no effect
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

const (
	firewallPart       = "firewall"        // for mark
	firewallReloadPart = "firewall-reload" // ufw turns the firewall off to load all rules
)

// changeFirewall runs ufw for a change. Every one has to go through this. ufw does it in
// several steps: a reload first turns the firewall off, also for the next start of the
// system, and any change writes the files before the kernel. So neither the end of ctx
// nor a lost connection may kill it in between. If this program is killed, the note makes
// the next run put the firewall right.
func (s *Setup) changeFirewall(ctx context.Context, args ...string) error {
	if firewall.IsDeletion(args) {
		return fmt.Errorf("nothing deletes a rule of the firewall in this way: ufw %q", args)
	}
	return s.runUfw(ctx, args)
}

func (s *Setup) runUfw(ctx context.Context, args []string) error {
	if err := s.mark(firewallPart); err != nil {
		return err
	}
	if _, err := s.command(context.WithoutCancel(ctx), ufw, args...); err != nil {
		return err
	}
	return s.done(firewallPart)
}

// firewallServer is the firewall for the only function that deletes a rule.
func (s *Setup) firewallServer() firewall.Server {
	return firewall.Server{
		Run: s.run, Rules: s.rules, On: s.firewallOn, Say: s.note,
		Reload: s.loadRules,
		Delete: func(ctx context.Context, deletion firewall.Deletion) error { return s.runUfw(ctx, deletion.Args()) },
		About: func(r firewall.Rule) string {
			if r.Rule == nil {
				return "Deleting the firewall rule " + r.Text
			}
			return "Closing port " + firewall.Describe(*r.Rule)
		},
	}
}

// loadRules has ufw load all rules again. If it cannot, for example because of a rule that the kernel refuses, it can leave the firewall
// off, although it was on.
func (s *Setup) loadRules(ctx context.Context) error {
	if err := s.mark(firewallReloadPart); err != nil {
		return err
	}
	if err := s.changeFirewall(ctx, "reload"); err != nil {
		if loaded, off := s.turnOnAgain(ctx); off != nil || loaded {
			return off
		}
		return err
	}
	return s.done(firewallReloadPart)
}

// turnOnAgain turns the firewall on if ufw has turned it off to load its rules, which loads them.
func (s *Setup) turnOnAgain(ctx context.Context) (loaded bool, err error) {
	on, err := s.firewallOn(ctx)
	if err != nil {
		return false, err
	}
	if !on {
		if err := s.changeFirewall(ctx, "--force", "enable"); err != nil {
			s.firewallLeftOff = true
			return false, errOff{err}
		}
	}
	return !on, s.done(firewallReloadPart)
}

// errOff means that ufw has turned the firewall off to load its rules, and has not turned it on again: it was busy, or cannot load them.
type errOff struct{ error }

func (e errOff) Error() string {
	return "the firewall is off, and ufw has not turned it on again. Run \"sudo simple-panel setup\" once more. If that does not help, the kernel most likely refuses one of the rules: look for it with \"ufw show added\", delete it with \"ufw delete\" and the rest of its line, and run: ufw enable. ufw says: " + e.error.Error()
}

func (e errOff) Unwrap() error { return e.error }

// reloadFirewall gives the kernel the rules in the files of ufw, if the firewall is on and
// an earlier run may not have got that far. ufw writes a rule to its files first, so one
// that was ended in between has a rule that is only there.
func (s *Setup) reloadFirewall(ctx context.Context) error {
	on, err := s.firewallOn(ctx)
	if err != nil || !on { // if a reload has left it off, closePorts turns it on, after a look at whom that would shut out
		return err
	}
	again := s.cutOff(firewallReloadPart)
	if s.rulesLoaded || !again && !s.due(firewallPart, false) {
		return nil
	}
	if err := s.loadRules(ctx); err != nil {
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
	if err := s.loadRules(ctx); err != nil {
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
	present, err := s.rules(ctx)
	if err != nil {
		return nil, err
	}
	ssh, err := s.sshPorts(ctx)
	if err != nil {
		return nil, err
	}
	kernel, err := firewall.ReadKernel(ctx, s.run, present.IPv6)
	if err != nil {
		return nil, err
	}
	var closed []string
	look := func(port string, everybody bool) {
		number, proto, _ := strings.Cut(port, "/")
		n, _ := strconv.Atoi(number)
		if everybody {
			closed = append(closed, kernel.Closed(n, proto)...)
			return
		}
		if !kernel.OpenForSome(n, proto) {
			closed = append(closed, fmt.Sprintf("port %s is open for some in the files of the firewall and closed in the kernel; run: ufw reload", port))
			return
		}
		// One address that gets in must not hide another one that does not.
		var some []api.FirewallRule
		for _, e := range present.Entries() {
			if r := (api.FirewallRule{Port: firewall.PortRule(port).Port, Proto: proto}); e.Opens() && e.Match != nil && e.Match.From != nil && len(e.Match.Ports) > 0 {
				if r.From = e.Match.From; e.Covers(r) {
					some = append(some, r)
				}
			}
		}
		for _, name := range kernel.Differs(present, some) {
			closed = append(closed, fmt.Sprintf("port %s is open in the files of the firewall and closed in the kernel; run: ufw reload", name))
		}
	}
	for _, port := range ssh {
		if everybody, some := present.SSH(port).WhoGetsIn(); everybody || some {
			look(fmt.Sprintf("%d/tcp", port), everybody)
		}
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp"} {
		if everybody, some := present.Web(port).WhoGetsIn(); everybody || some {
			look(port, everybody)
		}
	}
	// Whoever gets in by a rule that names no such port, only an application, a sender or an interface, or is kept out by one.
	var ports []api.FirewallRule
	for _, port := range ssh {
		ports = append(ports, firewall.PortRule(fmt.Sprintf("%d/tcp", port)))
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp"} {
		ports = append(ports, firewall.PortRule(port))
	}
	lacks, _ := kernel.LacksAt(present, ports, slices.DeleteFunc(slices.Clone(present.All), func(r firewall.Rule) bool { return r.Rule == nil || !r.Opens() }))
	for _, rule := range lacks {
		closed = append(closed, fmt.Sprintf("the firewall rule %q is only in the files of the firewall and not in the kernel; run: ufw reload", rule))
	}
	return closed, nil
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
	_, on, err := s.ufwState(ctx)
	return on, err
}

// refusesRest reports whether a state of ufw says that it refuses every connection that no rule is about.
func refusesRest(state string) bool {
	return strings.Contains(state, "\nDefault: deny (incoming)") || strings.Contains(state, "\nDefault: reject (incoming)")
}

// ufwState returns what ufw says about itself. An answer that is neither on nor off is an error, and not a firewall that is off.
func (s *Setup) ufwState(ctx context.Context) (state string, on bool, err error) {
	if state, err = s.command(ctx, ufw, "status", "verbose"); err != nil {
		return "", false, err
	}
	if on = strings.Contains(state, "Status: active\n"); !on && !strings.Contains(state, "Status: inactive\n") {
		return "", false, fmt.Errorf("ufw does not say whether the firewall is on: %q", state)
	}
	return state, on, nil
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
	numbers := append(running, conf.Ports()...)
	slices.Sort(numbers)
	var ports []string
	for _, port := range slices.Compact(numbers) {
		ports = append(ports, fmt.Sprintf("%d/tcp", port))
	}
	if len(ports) > 0 { // none is known if sshd does not start, for example. That says nothing about who is to reach it
		firewall = s.openSSHAt(ctx, ports)
	}
	return firewall, errors.Join(runningErr, confErr)
}

// openSSHAt opens the ports of SSH for whoever is to reach it, as firewall.SSHAccess says. So a list that somebody has chosen in the panel
// does not end when SSH moves, and nobody is shut out either. If a port has to wait for the owner, the ones before stay open.
func (s *Setup) openSSHAt(ctx context.Context, ports []string) error {
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	wanted, err := s.whoIsToReachSSH(present, ports)
	if err != nil {
		return err
	}
	var waits error
	whole := slices.Clone(wanted.Ports)
	for _, port := range ports {
		switch err := s.openSSHPort(ctx, present, wanted, port); {
		case errors.As(err, new(errClosed)) || errors.As(err, new(errNobody)):
			waits = errors.Join(waits, err)
		case errors.As(err, new(errWide)):
			s.named[port] = err.Error()
		case err != nil:
			return err
		case !wanted.Has(port):
			whole = append(whole, port)
		}
	}
	s.sshWaits, wanted.Ports = waits != nil, whole
	if present, err = s.rules(ctx); err != nil {
		return err
	}
	if _, err := s.renewSSHAccess(wanted, present, ports); err != nil {
		return err
	}
	for _, port := range ports {
		if wanted.Has(port) {
			s.nameKeptOut(present, port)
		}
	}
	return waits
}

// whoIsToReachSSH returns who is to reach SSH. The file says it. Without one, the rules do, if they are clear. During the first setup, that is
// everybody if they say nothing. Later nobody knows, and the setup opens nothing.
func (s *Setup) whoIsToReachSSH(present firewall.Rules, ports []string) (firewall.SSHAccess, error) {
	wanted, there, err := firewall.ReadSSHAccess(s.at("/"))
	if err != nil {
		return wanted, err
	}
	if !there {
		wanted, there = firewall.GuessSSHAccess(present, ports)
		if some := slices.ContainsFunc(ports, func(port string) bool { _, some := present.AtSSH(port); return some }); !there && !some {
			if s.finished() {
				return wanted, nobodyKnows(ports[0], "no rule of the firewall says it")
			}
			wanted.Everybody = true
		}
	}
	return s.renewSSHAccess(wanted, present, ports)
}

// renewSSHAccess brings the file up to date with what the owner has changed at the ports that have all of it. While the agent has not
// finished a change of the firewall, the rules are no proof of that.
func (s *Setup) renewSSHAccess(wanted firewall.SSHAccess, present firewall.Rules, ports []string) (firewall.SSHAccess, error) {
	unfinished, err := s.exists(agent.FirewallCutPath)
	if err != nil {
		return wanted, err
	}
	if wanted = wanted.Still(ports); !unfinished {
		wanted = wanted.Renewed(present, ports)
	}
	return wanted, wanted.Keep(s.at("/"), func(path string, data []byte) error {
		_, err := s.ensure(path, data, 0o600, 0)
		return err
	})
}

// openSSHPort opens one port of SSH. One that has all of it stays as it is, also if somebody has made the list shorter there.
//
// If everybody is to get in, but the owner has a rule that opens the new port for some, that is his decision. One that names no port, such
// as for a VPN, is none. Beside a list his rule stays, and the list comes on top.
func (s *Setup) openSSHPort(ctx context.Context, present firewall.Rules, wanted firewall.SSHAccess, port string) error {
	at, whole := present.SSHAt(port), wanted.Has(port)
	everybody, some := present.AtSSH(port)
	switch {
	case wanted.Everybody:
		if everybody || at.Says() && !at.Everybody || whole && some {
			return nil
		}
		return s.openPort(ctx, present, sshPurpose, port)
	case everybody || at.Everybody:
		return errWide(fmt.Sprintf("only some are to reach SSH, but a rule that was there before opens port %s for everybody. To change that, choose on the page Firewall who reaches SSH", port))
	case whole && (at.Says() || some):
		return nil
	case len(wanted.List) > 0:
		if err := inTheWay(present, port, wanted.List); err != nil {
			return err
		}
		return s.openLike(ctx, port, wanted.List)
	case !at.Says() && !some:
		because := "no rule of the firewall says it"
		if wanted.Unclear {
			because = "the present rule is about more than addresses"
		}
		return nobodyKnows(port, because)
	}
	return nil
}

// errNobody is a port of SSH that stays closed, because the setup does not know whom to let in. errWide is one at which more get in than
// are to.
type errNobody string

func (e errNobody) Error() string { return string(e) }

func nobodyKnows(port, because string) errNobody {
	return errNobody(fmt.Sprintf("SSH uses port %s now, and the setup does not know who is to reach it, because %s. Make a rule for this port, such as \"sudo ufw allow %s\" for everybody, or choose on the page Firewall who reaches SSH", port, because, port))
}

type errWide string

func (e errWide) Error() string { return string(e) }

// nameKeptOut names a rule of the owner because of which some do not reach SSH, or may not, although the list at a port has them.
func (s *Setup) nameKeptOut(present firewall.Rules, port string) {
	state := api.FirewallStatus{Installed: true, IPv6: present.IPv6, Rules: present.Entries()}
	here, from := firewall.PortRule(port), senders(present.SSHAt(port).List)
	if len(from) == 0 {
		return
	}
	does, rule := "keeps", reach.KeptOut(state, state, here, from)
	if rule == "" {
		does, rule = "may keep", reach.MayKeepOut(state, here, from)
	}
	if rule != "" {
		s.named[rule+port] = fmt.Sprintf("the firewall rule %q %s some out of SSH at port %s who are to reach it; to remove it, run: ufw delete %s", rule, does, port, strings.TrimPrefix(rule, "ufw "))
	}
}

func senders(list []firewall.SSHSender) (from []netip.Prefix) {
	for _, s := range list {
		from = append(from, s.From)
	}
	return from
}

// inTheWay returns the rule because of which nothing can be opened for a list at a port: one that closes it for everybody, or one for
// the connections of somebody in the list, which ufw would replace.
func inTheWay(present firewall.Rules, port string, list []firewall.SSHSender) error {
	if state := present.Port(port); state.Closing != "" {
		return closedBy(state, port)
	}
	for _, network := range senders(list) {
		r := firewall.PortRule(port)
		r.From = &network
		for _, e := range present.Entries() {
			if e.Is(r) && !e.Opens() {
				return errClosed(fmt.Sprintf("the firewall rule %q is about an address in the list for SSH, so the setup has opened port %s to nobody of that list; to remove it, run: ufw delete %s", e.Text, port, strings.TrimPrefix(e.Text, "ufw ")))
			}
		}
	}
	return nil
}

// cutOff reports whether an earlier run has not got to the end of a part, see mark.
func (s *Setup) cutOff(part string) bool {
	return s.record != nil && slices.Contains(s.record.Unfinished, part)
}

// openLike opens a port of SSH for each address of a list, and makes sure that all of them get in.
func (s *Setup) openLike(ctx context.Context, port string, list []firewall.SSHSender) error {
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	here := firewall.PortRule(port)
	if err := s.nameOthersAt(present, port, senders(list)); err != nil {
		return err
	}
	var wanted, added []api.FirewallRule
	for _, sender := range list {
		wanted = append(wanted, api.FirewallRule{Port: here.Port, Proto: here.Proto, From: &sender.From})
		if slices.ContainsFunc(present.Entries(), func(e api.FirewallEntry) bool {
			return reach.OnlySSH(e, []api.FirewallRule{here}) && e.Match.From != nil && *e.Match.From == sender.From
		}) {
			continue
		}
		address := firewall.Address(sender.From)
		s.note("Opening port " + port + " for SSH, only for " + address + " as at the port before")
		if err := s.changeFirewall(ctx, sender.Action, "proto", here.Proto, "from", address, "to", "any", "port", here.Port.String(), "comment", comment(sshPurpose)); err != nil {
			return err
		}
		added = append(added, wanted[len(wanted)-1])
	}
	if err := s.firewallServer().Settle(ctx, wanted); err != nil {
		dropped := s.dropNew(ctx, added)
		if dropped == nil && errors.As(err, new(errOff)) {
			err = fmt.Errorf("ufw could not load its rules with the new ones for SSH at port %s, so they were taken out again", port)
		}
		return errors.Join(kernelProblem(err), dropped)
	}
	return nil
}

// kernelProblem says what helps.
func kernelProblem(err error) error {
	if errors.As(err, new(*firewall.DifferError)) {
		return fmt.Errorf("%w; run: ufw reload", err)
	}
	return err
}

// dropNew takes those of the rules back that the kernel has not taken: one that is only in the files would count as there the next time.
// If the firewall has not come back from loading them, all of them go, and it is turned on.
func (s *Setup) dropNew(ctx context.Context, added []api.FirewallRule) error {
	server := s.firewallServer()
	on, err := s.firewallOn(ctx)
	if err != nil {
		return err
	}
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	var going []firewall.Rule
	for _, r := range present.All {
		if !r.ForSSH() || !slices.ContainsFunc(added, r.Is) {
			continue
		}
		if on {
			if differ, err := server.Differ(ctx, []api.FirewallRule{*r.Rule}); err != nil {
				return err
			} else if len(differ) == 0 {
				continue
			}
		}
		going = append(going, r)
	}
	if err := server.Remove(ctx, going, nil); err != nil || on {
		return err
	}
	_, err = s.turnOnAgain(ctx)
	return err
}

// nameOthersAt names rules of the owner at a port that SSH gets now, if they are for somebody whom the list does not have. It is no
// advice about the one through which he may be connected.
func (s *Setup) nameOthersAt(present firewall.Rules, port string, from []netip.Prefix) error {
	clients, _, err := s.sshClients()
	if err != nil {
		return err
	}
	for _, e := range present.SSHAt(port).List {
		who := e.From
		inList := slices.ContainsFunc(from, func(network netip.Prefix) bool { return network.Bits() <= who.Bits() && network.Contains(who.Addr()) })
		if inList || slices.ContainsFunc(clients, who.Contains) {
			continue
		}
		s.named[e.Text] = fmt.Sprintf("the firewall rule %q is for somebody at port %s who is not in the list of addresses for SSH. If nobody needs it, run: ufw delete %s",
			e.Text, port, strings.TrimPrefix(e.Text, "ufw "))
	}
	return nil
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
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	var byRule error
	var closed []string
	for _, port := range ports {
		// One that is open for some is as the owner wants it.
		if everybody, some := present.SSH(port).WhoGetsIn(); !everybody && !some {
			name := fmt.Sprintf("%d/tcp", port)
			if state := present.Port(name); state.Closing != "" {
				byRule = errors.Join(byRule, closedBy(state, name))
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
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	inUse := []api.FixedPort{{Port: "80", Proto: "tcp"}, {Port: "443", Proto: "tcp"}} // the websites need these, whoever has opened them
	for _, port := range used {
		inUse = append(inUse, api.FixedPort{Port: strconv.Itoa(port), Proto: "tcp"})
	}
	var left []firewall.Rule
	for _, r := range present.All {
		if r.LeftBySSH(inUse) {
			left = append(left, r)
		}
	}
	if len(left) == 0 {
		return nil
	}
	// Whoever reaches SSH by the files does so in the kernel as well, at the ports that it has now and by whatever rule, or these stay.
	if on, err := s.firewallOn(ctx); err != nil {
		return err
	} else if on {
		if err := s.firewallLoaded(ctx); err != nil {
			return err
		}
	}
	server := s.firewallServer()
	server.About = func(r firewall.Rule) string {
		return "Closing port " + r.Rule.Port.String() + "/tcp, which SSH no longer uses. Run \"sudo simple-panel setup\" before you reload SSH with another port"
	}
	// If this is ended in between, that port has only a part of the list. It is not in the file any more, so it gets the rest if SSH comes back.
	return kernelProblem(server.Remove(ctx, left, nil))
}

const sshPurpose = "SSH"

// comment returns that of the rules for a purpose, which is firewall.SSHComment for those of SSH.
func comment(purpose string) string { return "simple-panel: " + purpose }

// rules returns the rules of the firewall. The page of the panel judges them with the same
// functions.
func (s *Setup) rules(ctx context.Context) (firewall.Rules, error) {
	text, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return firewall.Rules{}, err
	}
	stored, err := firewall.ReadStored(s.at("/"))
	rules := firewall.Parse(text, stored)
	rules.First = !s.finished()
	return rules, err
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

func closedBy(state firewall.PortState, port string) errClosed {
	return errClosed(fmt.Sprintf("the firewall rule %q closes port %s for %s, which this server needs; to remove it, run: ufw delete %s",
		state.Closing, port, state.Kind, strings.TrimPrefix(state.Closing, "ufw ")))
}

// checkFirewall looks for such rules before anything is changed.
func (s *Setup) checkFirewall(ctx context.Context) ([]string, error) {
	if ok, err := s.exists(ufw); err != nil || !ok {
		return nil, err
	}
	present, err := s.rules(ctx)
	if err != nil {
		return nil, err
	}
	var reasons []string
	look := func(purpose, port string) {
		if state := present.Port(port); state.Closing != "" && !present.Has(purpose == sshPurpose, port) {
			reasons = append(reasons, closedBy(state, port).Error())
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
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp"} {
		look("", port)
	}
	return reasons, nil
}

// open adds those rules that are missing. A port that a rule of the owner closes stays as
// it is, and is an errClosed.
func (s *Setup) open(ctx context.Context, purpose string, ports ...string) error {
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	var closed error
	for _, port := range ports {
		if present.Has(false, port) {
			continue
		}
		if err := s.openPort(ctx, present, purpose, port); errors.As(err, new(errClosed)) {
			closed = errors.Join(closed, err)
		} else if err != nil {
			return err
		}
	}
	return closed
}

// openPort opens one of them for everybody.
func (s *Setup) openPort(ctx context.Context, present firewall.Rules, purpose, port string) error {
	state := present.Port(port)
	if state.Closing != "" {
		return closedBy(state, port)
	}
	s.note("Opening port " + port + " for " + purpose)
	return s.changeFirewall(ctx, present.Opening(state, port, comment(purpose))...)
}
