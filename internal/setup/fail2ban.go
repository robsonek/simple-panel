package setup

import (
	"context"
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

// fail2ban blocks addresses that guess passwords of SSH, the gate or the panel.
// They lose access to SSH and the panel, but not to the websites.
func (s *Setup) fail2ban(ctx context.Context) error {
	numbers, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	var ports []string
	for _, port := range numbers {
		ports = append(ports, strconv.Itoa(port))
	}
	changed := false
	for path, data := range map[string][]byte{
		filterDir + "/" + gateJail + ".conf":  render("fail2ban-gate.conf", nil),
		filterDir + "/" + loginJail + ".conf": render("fail2ban-login.conf", nil),
		jailConf: render("fail2ban-jails.conf", map[string]any{
			"Ports": strings.Join(append(ports, panelPort), ","), "GateLog": gateLog,
		}),
	} {
		written, err := s.ensure(path, data, 0o644, 0)
		if err != nil {
			return err
		}
		changed = changed || written
	}
	if !s.due(changed) {
		return nil
	}
	if _, err := s.command(ctx, fail2banClient, "-t"); err != nil {
		return err
	}
	// Present bans are kept over a restart.
	for _, action := range []string{"enable", "restart"} {
		if _, err := s.command(ctx, systemctl, action, "fail2ban.service"); err != nil {
			return err
		}
	}
	return poll(ctx, func() error {
		out, err := s.command(ctx, fail2banClient, "status")
		if err != nil {
			return err
		}
		for _, jail := range []string{"sshd", gateJail, loginJail} {
			if !strings.Contains(out, jail) {
				return fmt.Errorf("fail2ban runs without the jail %s", jail)
			}
		}
		return nil
	})
}
