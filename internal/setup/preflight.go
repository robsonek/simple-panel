package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Check refuses a system for which there are no packages, and a container, where systemd goes on without what keeps sites
// from each other. Whether it is a fresh one, install.sh asks.
func (s *Setup) Check(ctx context.Context) error {
	s.stepNow = 0
	s.begin("Checking this server")
	if err := s.load(); err != nil {
		return err
	}
	data, err := os.ReadFile(s.at("/etc/os-release"))
	if err != nil {
		return err
	}
	values := map[string]string{}
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		values[key] = strings.Trim(value, `"'`)
	}
	arch, err := s.command(ctx, "/usr/bin/dpkg", "--print-architecture")
	if err != nil {
		return err
	}
	if arch = strings.TrimSpace(arch); values["ID"] != "debian" || values["VERSION_ID"] != "13" || arch != "amd64" && arch != "arm64" {
		return fmt.Errorf("SimplePanel needs Debian 13 (trixie) on amd64 or arm64, and this is %s on %s. Nothing was changed", values["PRETTY_NAME"], arch)
	}
	// The exit status is 1 outside of one.
	kind, err := s.command(ctx, "/usr/bin/systemd-detect-virt", "--container")
	if err != nil && !errors.As(err, new(*sysrun.ExitError)) {
		return err
	}
	if kind = strings.TrimSpace(kind); kind != "none" {
		return fmt.Errorf("SimplePanel does not work in a container, and this is one (%s). Take a virtual or a physical machine. Nothing was changed", kind)
	}
	return s.nameLostRecord()
}

// recordLost reports whether this server was set up, although nothing says what the setup was told: it writes that first of all.
func (s *Setup) recordLost() (bool, error) {
	if s.record != nil {
		return false, nil
	}
	return s.exists(panelConf)
}

// nameLostRecord comes before the questions, whose answers are gone.
func (s *Setup) nameLostRecord() error {
	lost, err := s.recordLost()
	if err != nil || !lost {
		return err
	}
	names, err := agent.PanelNames(s.root)
	if err != nil {
		return err
	}
	s.lost = true
	answered := "The panel had no domain"
	if len(names) > 0 {
		answered = "The domain of the panel was " + strings.Join(names, ", ")
		if s.lostDomain, err = ident.ParseDomain(names[0]); err != nil {
			return err
		}
	}
	s.note(fmt.Sprintf("Warning: %s is gone, where the setup keeps what it was told, so it needs that again. %s. "+
		"A password in front of the panel stays, and everybody is asked for it again", agent.SetupPath, answered))
	return nil
}

// LostRecord reports whether the record of an earlier setup is gone, and the domain that the panel had, or none if nothing says one. Check
// must have been called.
func (s *Setup) LostRecord() (domain ident.Domain, lost bool) { return s.lostDomain, s.lost }

// runningSSH returns the ports on which any sshd really listens, in ascending order.
func (s *Setup) runningSSH() ([]int, error) {
	processes, err := sshd.Processes(s.root)
	return sshd.RunningPorts(processes), err
}

// sshMoves says that sshd would listen elsewhere after a reload, or no longer at an address that it has, or returns "". Nobody has
// logged in there yet, and the firewall of a provider may not have the port.
func (s *Setup) sshMoves(ctx context.Context, conf sshd.Config) (string, error) {
	processes, err := sshd.Processes(s.root)
	if err != nil {
		return "", err
	}
	what := ""
	list := func(ports []int) string { return strings.Trim(strings.ReplaceAll(fmt.Sprint(ports), " ", ", "), "[]") }
	if running := sshd.RunningPorts(processes); !slices.Equal(running, conf.Ports()) {
		what = fmt.Sprintf("SSH listens on port %s, and its files in /etc/ssh say port %s", list(running), list(conf.Ports()))
	}
	for _, p := range processes {
		for _, at := range p.Listen {
			if what == "" && !conf.ListensAt(at) {
				what = fmt.Sprintf("SSH listens at %s, and its files in /etc/ssh do not have that address", at)
			}
		}
	}
	if what == "" {
		return "", nil
	}
	advice, err := s.sshAdvice(ctx, "If the files are right, run: systemctl reload ssh. Log in there, and then run this command again")
	return what + ". " + advice, err
}

// sshPorts returns the ports of the running sshd and those it will have once it
// reads its configuration again.
func (s *Setup) sshPorts(ctx context.Context) ([]int, error) {
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return nil, err
	}
	ports, err := s.runningSSH()
	if err != nil {
		return nil, err
	}
	ports = append(ports, conf.Ports()...)
	slices.Sort(ports)
	return slices.Compact(ports), nil
}
