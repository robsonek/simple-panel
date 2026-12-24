package setup

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	fail2banClient = "/usr/bin/fail2ban-client"

	gateJail  = "simple-panel-gate"
	loginJail = "simple-panel-login"

	// The last file wins, so this name has to sort after defaults-debian.conf.
	jailConf  = "/etc/fail2ban/jail.d/simple-panel.conf"
	filterDir = "/etc/fail2ban/filter.d"
)

var jails = []string{"sshd", gateJail, loginJail}

// fail2ban blocks addresses that guess passwords of SSH, the gate or the panel, but never
// at the websites. Those that fail at SSH lose access to SSH and the panel. Those that fail
// at the gate or the login only lose the panel: this happens to its owner as well, who then
// needs SSH, the only place where he can help himself.
func (s *Setup) fail2ban(ctx context.Context) error {
	numbers, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	var ports []string
	for _, port := range numbers {
		ports = append(ports, strconv.Itoa(port))
	}
	due, err := s.put("fail2ban", map[string][]byte{
		filterDir + "/" + gateJail + ".conf":  render("fail2ban-gate.conf", nil),
		filterDir + "/" + loginJail + ".conf": render("fail2ban-login.conf", nil),
		jailConf: render("fail2ban-jails.conf", map[string]any{
			"AllPorts": strings.Join(append(ports, panelPort), ","), "PanelPort": panelPort, "GateLog": gateLog,
		}),
	})
	if err != nil {
		return err
	}
	on, err := s.wanted(ctx, fail2banUnit)
	if err != nil {
		return err
	}
	if !on { // it reads the files when somebody turns it on
		return s.done("fail2ban")
	}
	state, err := s.unitState(ctx, fail2banUnit.unit)
	if err != nil {
		return err
	}
	jails, err := s.enabledJails(ctx)
	if err != nil {
		return err
	}
	if !due {
		reason := errors.New("it does not run")
		if state.running() { // maybe only since a moment ago, without all jails yet
			reason = poll(ctx, func() error { return s.checkJails(ctx, jails) })
		}
		if reason == nil {
			return nil
		}
		s.note(fmt.Sprintf("Starting %s again: %v", fail2banUnit.unit, reason))
	}
	if _, err := s.command(ctx, fail2banClient, "-t"); err != nil {
		return err
	}
	// Present bans are kept over a restart.
	if err := s.restart(ctx, fail2banUnit); err != nil {
		return err
	}
	if err := poll(ctx, func() error { return s.checkJails(ctx, jails) }); err != nil {
		return err
	}
	return s.done("fail2ban")
}

// enabledJails returns those jails that the files of fail2ban turn on. Our own file says
// that jail.local is the place for changes, so the owner may have turned one off there. That
// is his decision after the setup.
func (s *Setup) enabledJails(ctx context.Context) ([]string, error) {
	if !s.finished() {
		return jails, nil
	}
	out, err := s.command(ctx, fail2banClient, "-d")
	if err != nil {
		return nil, err
	}
	var enabled []string
	for _, jail := range jails {
		if strings.Contains(out, "['add', '"+jail+"'") {
			enabled = append(enabled, jail)
			continue
		}
		s.named["jail "+jail] = fmt.Sprintf("the jail %s of fail2ban is turned off in its files, for example in /etc/fail2ban/jail.local, so nobody is blocked by it", jail)
	}
	return enabled, nil
}

// checkJails makes sure that fail2ban runs with these jails.
func (s *Setup) checkJails(ctx context.Context, jails []string) error {
	out, err := s.command(ctx, fail2banClient, "status")
	if err != nil {
		return err
	}
	for _, jail := range jails {
		if !strings.Contains(out, jail) {
			return fmt.Errorf("fail2ban runs without the jail %s", jail)
		}
	}
	return nil
}
