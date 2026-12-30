package setup

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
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
	return s.exclusively(ctx, s.run, func() error { return s.closePorts(ctx) })
}

func (s *Setup) closePorts(ctx context.Context) error {
	server := s.firewallServer()
	want, _, err := server.Read()
	if err != nil {
		return err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	known, going := ports, firewall.All
	if len(s.sshAlone) > 0 {
		known, going = nil, firewall.Nothing
	}
	if err := server.Keep(ctx, want, known, going); err != nil {
		return err
	}
	state, err := server.Look(ctx, want, ports)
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
	if state.On && staysOn && state.Refuses {
		return nil
	}
	if len(s.sshAlone) > 0 {
		s.firewallLeftOff = true
		off := "off"
		if state.On {
			off = "off after the next start of the system, or lets in whatever no rule is about"
		}
		return fmt.Errorf("the firewall is %s, and the setup leaves that so, because it does not know for certain at which ports SSH has to stay open: %s", off, strings.Join(s.sshAlone, "; "))
	}
	if reason, err := s.shutsOutIPv6(state.IPv6); err != nil {
		return err
	} else if reason != "" {
		return errors.New(reason)
	}
	if s.finished() && !state.On {
		s.note("Turning on the firewall, which was off")
	} else if s.finished() {
		s.note("Turning on the firewall for the next start of the system as well")
	}
	if now, err := s.sshPorts(ctx); err != nil {
		return err
	} else if !slices.Equal(now, ports) { // minutes can have passed since the start of the setup
		return s.closePorts(ctx)
	}
	if want, _, err = s.firewallServer().Read(); err != nil {
		return err
	}
	return server.Enable(ctx, want)
}

// shutsOutIPv6 returns why turning the firewall on would shut out somebody who is connected over IPv6, or "". SSH is open for everybody then,
// but ufw closes everything for IPv6 if its settings have IPV6=no.
func (s *Setup) shutsOutIPv6(ipv6 bool) (string, error) {
	if ipv6 {
		return "", nil
	}
	clients, _, err := s.sshClients()
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(clients, func(client netip.Addr) bool { return client.Is6() && !client.IsLoopback() })
	if i < 0 {
		return "", nil
	}
	return fmt.Sprintf("you could lock yourself out: there is an SSH connection from %s, and /etc/default/ufw has IPV6=no, with which the firewall closes everything for IPv6. Set it to yes, or connect over IPv4", clients[i]), nil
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
		want, _, err := s.firewallServer().Read()
		if err != nil {
			return err
		}
		return s.firewallServer().Keep(ctx, want, slices.Compact(ports), firewall.Adding)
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
func closedPorts(state firewall.State, alsoWebsites bool) (names []string) {
	for _, r := range state.Missing {
		if r.Port.String() == api.MariaDBPort { // the agent looks after that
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
	if closed := closedPorts(state, false); len(closed) > 0 {
		return fmt.Errorf("port %s is not open in the firewall (try: sudo ufw allow %s)", strings.Join(closed, " and "), closed[0])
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
	_, want, on, err := s.lookAtFirewall(ctx)
	switch {
	case !on || err != nil:
		return advice, err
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
