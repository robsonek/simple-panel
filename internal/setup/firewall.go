package setup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/sshd"
)

const ufw = firewall.Program

func (s *Setup) firewallServer() firewall.Server {
	return firewall.Server{Root: s.at("/"), Run: s.run, Say: s.note, Write: func(path string, data []byte) error {
		_, err := s.ensure(path, data, 0o600, 0)
		return err
	}}
}

// firewall lets in SSH and the websites, which the panel shares a port with, and what is in the list of the panel. All
// other rules go, and are named.
//
// The page can change the rules at the same time, and ufw only locks its single commands, so this holds the lock of the agent.
func (s *Setup) firewall(ctx context.Context) error {
	if err := s.maskOtherFirewalls(ctx); err != nil {
		return err
	}
	// First, because nobody can ask sshd for its ports before it has started.
	if err := s.keep(ctx, sshUnit); err != nil {
		return err
	}
	// Also if its files are broken: the ports at which it listens now stay open.
	if err := errors.Join(s.keepSSHOpen(ctx)); err != nil {
		return err
	}
	return s.exclusively(ctx, s.run, func() error { return s.closePorts(ctx) })
}

// otherFirewalls remove the rules of ufw when they start or stop. That of iptables-persistent is missing here: apt does not install it
// beside ufw.
var otherFirewalls = []string{"nftables.service", "firewalld.service"}

// maskOtherFirewalls ends them for good, before ufw loads its rules. systemd reads the mask before it stops the service, so the command with
// which nftables.service removes all rules at its end does not run any more.
func (s *Setup) maskOtherFirewalls(ctx context.Context) error {
	for _, unit := range otherFirewalls {
		state, err := s.unitState(ctx, unit)
		if err != nil {
			return err
		}
		if state.load == "not-found" || state.masked() && !state.running() {
			continue
		}
		s.note("Masking " + unit + ": it removes the rules of the firewall when it starts or stops")
		if state.running() { // what it has removed so far may be from fail2ban as well, which then starts again
			if err := s.mark("fail2ban"); err != nil {
				return err
			}
		}
		if _, err := s.command(ctx, systemctl, "mask", "--now", unit); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) closePorts(ctx context.Context) error {
	server := s.firewallServer()
	want, there, err := server.Read()
	if err != nil {
		return err
	}
	if s.finished() && !there {
		s.note(firewall.Path + " is gone, so the firewall begins anew. SSH stays open to those for whom it was. Your ports come back with \"Apply the rules again\" on the page Firewall")
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	if err := s.letsAllIn(ctx, server, want); err != nil {
		return err
	}
	if err := server.Clean(ctx, want, ports); err != nil {
		return err
	}
	state, err := server.Look(ctx, want, ports)
	if err != nil {
		return err
	}
	if err := s.wanted(ctx, ufwUnit); err != nil {
		return err
	}
	if state.On && state.StaysOn && state.Refuses {
		return nil
	}
	if s.finished() {
		s.note("Turning on the firewall, which was off")
	}
	if now, err := s.sshPorts(ctx); err != nil {
		return err
	} else if !slices.Equal(now, ports) { // minutes can have passed since the start of the setup
		return s.closePorts(ctx)
	}
	return server.Enable(ctx, want, ports)
}

// letsAllIn returns an error if the firewall would not let in somebody who is logged in over SSH: he may run this, also in tmux, and have let
// himself in with a rule by hand on the console, or have turned the firewall off. Without such a session this runs on the console.
func (s *Setup) letsAllIn(ctx context.Context, server firewall.Server, want firewall.Wanted) error {
	sessions, err := s.loggedIn(ctx)
	if err != nil && len(want.SSH) > 0 {
		return fmt.Errorf("the firewall stays as it is, because it is not known who is logged in over SSH, and only some addresses get in at the next login: %w. Look at \"systemctl status systemd-logind\", and then run this command again", err)
	}
	for _, session := range sessions {
		if in, err := server.LetsIn(want, session.from); err != nil {
			return err
		} else if in {
			continue
		}
		way := "Choose \"Change\" beside the port of SSH on the page Firewall and add this address first. Or end that session, with whatever runs in it: sudo loginctl terminate-session " + session.id
		if len(want.SSH) == 0 {
			way = "The firewall has no rules for IPv6: set IPV6=yes in /etc/default/ufw"
		}
		return fmt.Errorf("the firewall stays as it is, because %s is logged in over SSH from %s, and it would not let that address in at the next login. %s", session.user, session.from, way)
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
	return s.firewallServer().On(ctx)
}

// keepSSHOpen adds the rules for the ports of the running sshd and those it will have once it reads its configuration again, if the firewall
// is on. If it is off, SSH is open. The first error is about the firewall. If the second is not nil, some ports are not known, and only the
// others were opened.
func (s *Setup) keepSSHOpen(ctx context.Context) (firewalls, ssh error) {
	if on, err := s.firewallOn(ctx); !on || err != nil {
		return err, nil
	}
	running, runningErr := s.runningSSH()
	conf, confErr := sshd.Effective(ctx, s.run)
	ports := append(running, conf.Ports()...)
	slices.Sort(ports)
	return s.exclusively(ctx, s.run, func() error {
		return s.firewallServer().Open(ctx, slices.Compact(ports))
	}), errors.Join(runningErr, confErr)
}

// lookAtFirewall returns what the firewall has. on is false if it closes nothing.
func (s *Setup) lookAtFirewall(ctx context.Context) (state firewall.State, want firewall.Wanted, on bool, err error) {
	if on, err = s.firewallOn(ctx); err != nil || !on {
		return state, want, false, err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return state, want, on, err
	}
	if want, _, err = s.firewallServer().Read(); err != nil {
		return state, want, on, err
	}
	state, err = s.firewallServer().Look(ctx, want, ports)
	return state, want, on, err
}

// closedPorts names the ports that lack a rule: those of SSH alone, or of the websites as well.
func closedPorts(state firewall.State, want firewall.Wanted, alsoWebsites bool) (names []string) {
	for _, r := range state.Missing {
		if want.IsForDatabases(r) { // the agent looks after that
			continue
		}
		isWeb := r.Port.String() == "80" || r.Port.String() == "443"
		if name := r.Port.String() + "/" + r.Proto; (alsoWebsites || !isWeb) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// checkSSHOpen makes sure that the firewall, if it is on, has its rules for every port of SSH.
func (s *Setup) checkSSHOpen(ctx context.Context) error {
	state, want, _, err := s.lookAtFirewall(ctx)
	if err != nil {
		return err
	}
	state.Missing = slices.DeleteFunc(state.Missing, func(r api.FirewallRule) bool { return slices.ContainsFunc(want.Rules, r.Same) })
	if closed := closedPorts(state, want, false); len(closed) > 0 {
		return fmt.Errorf("port %s is not open in the firewall", strings.Join(closed, " and "))
	}
	return nil
}

// sshAdvice is what a refusal can tell the owner to do: the advice, if every port
// of SSH is open, and otherwise not to touch SSH yet. Whoever follows the advice
// must be able to log in afterwards.
func (s *Setup) sshAdvice(ctx context.Context, advice string) (string, error) {
	state, want, on, err := s.lookAtFirewall(ctx)
	var names []string
	for _, other := range state.Others {
		if other.Closes {
			names = append(names, other.Text)
		}
	}
	others := ""
	if len(names) > 0 {
		others = "These rules of the firewall are not from the panel and may keep you out: " + strings.Join(names, ", ") + ". To remove them, choose \"Remove these rules\" on the page Firewall. "
	}
	if err := s.checkSSHOpen(ctx); err != nil {
		return fmt.Sprintf("Do not reload or stop any SSH server and do not restart this machine yet, or you may lock yourself out: %v. %sThen run this command again", err, others), nil
	}
	switch {
	case !on || err != nil:
		return advice, err
	case others != "":
		return others + advice, nil
	case len(want.SSH) > 0:
		return sshLimit(want) + ". Make sure that you are one of them. " + advice, nil
	}
	return "All these ports are open in the firewall. " + advice, nil
}

// sshLimit says for whom SSH is open, or returns "" if that is everybody.
func sshLimit(want firewall.Wanted) string {
	var names []string
	for _, network := range want.SSH {
		names = append(names, firewall.Address(network))
	}
	if len(names) == 0 {
		return ""
	}
	return "Only these addresses can reach SSH: " + strings.Join(names, ", ")
}
