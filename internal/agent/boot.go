package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	sshSocket        = "ssh.socket"
	agentSocketUnit  = "simple-panel-agent.socket"
	sshNotToBeRun    = "/etc/ssh/sshd_not_to_be_run" // ssh.service and ssh.socket do not start with it
	runtimeGenerated = "/run/systemd/generator*/*.wants"
)

// networkUnits are what can bring up the network of a server.
var networkUnits = []string{"systemd-networkd.service", "networking.service", "NetworkManager.service", "dhcpcd.service", "connman.service", "wicked.service"}

// bootUnits is what systemd says about units and about what it starts with the server.
type bootUnits struct {
	shown map[string]map[string]string
	// tree are all units that the server starts, by the target that it starts now by default.
	tree map[string]bool
}

const bootProperties = "Id,LoadState,ActiveState,UnitFileState,Requires,BindsTo,Requisite"

func (a *Agent) bootUnits(ctx context.Context, units ...string) (b bootUnits, err error) {
	if b.shown, err = a.showUnits(ctx, bootProperties, units); err != nil {
		return b, err
	}
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"list-dependencies", "--plain", "--no-pager", "default.target"}})
	if err != nil {
		return b, withStderr(err)
	}
	b.tree = map[string]bool{}
	for line := range strings.Lines(res.Stdout) {
		b.tree[strings.TrimSpace(line)] = true
	}
	return b, nil
}

// starts says why a unit does not start with the server, with the command that changes that, or
// returns "". needs has what it cannot do without.
func (b bootUnits) starts(unit string) (why string, needs []string) {
	u := b.shown[unit]
	switch {
	case u["LoadState"] == "masked":
		return fmt.Sprintf("%[1]s is turned off for good. To turn it on, run on the server: sudo systemctl unmask %[1]s && sudo systemctl enable %[1]s", unit), nil
	case u["LoadState"] != "loaded":
		return unit + " is not on this server", nil
	case u["UnitFileState"] != "enabled":
		return fmt.Sprintf("%[1]s does not start with it. To change that, run on the server: sudo systemctl enable %[1]s", unit), nil
	case !b.tree[unit]:
		return unit + " is not among what the server starts by default. To see that, run on the server: systemctl get-default. Usually it is multi-user.target", nil
	}
	for _, property := range []string{"Requires", "BindsTo", "Requisite"} {
		needs = append(needs, strings.Fields(u[property])...)
	}
	return "", needs
}

// comesBack makes sure that the owner reaches this server after a restart: over SSH as now, and with
// the panel. Whatever is not certain is a reason to refuse.
func (a *Agent) comesBack(ctx context.Context) error {
	const force = ". If you want to restart it nevertheless, run on the server: sudo systemctl reboot"
	unknown := func(err error) error {
		return rpc.Failed("it cannot be told whether you could log in after a restart of the server, so it was not restarted"+force, err)
	}
	refused := func(why, then string) error {
		return rpc.Conflict("the server was not restarted, because " + why + ". It could be that nobody reaches " + then + " after a restart" + force)
	}
	b, err := a.bootUnits(ctx, append([]string{nginxService, panelSocketUnit, agentSocketUnit, sshService, sshSocket}, networkUnits...)...)
	if err != nil {
		return unknown(err)
	}
	var needs []string
	for _, unit := range []string{nginxService, panelSocketUnit, agentSocketUnit} {
		why, need := b.starts(unit)
		if why != "" {
			return refused(why, "this panel")
		}
		needs = append(needs, need...)
	}

	// What listens now has to listen then.
	const ssh = "the server over SSH"
	running := func(unit string) bool {
		return slices.Contains([]string{"active", "reloading"}, b.shown[unit]["ActiveState"])
	}
	provider, lost := sshService, false
	switch {
	case running(sshSocket):
		provider = sshSocket // which starts the service for the first connection
		if b.shown[sshService]["LoadState"] != "loaded" {
			why, _ := b.starts(sshService)
			return refused(why, ssh)
		}
	case !running(sshService):
		processes, err := sshd.Processes(a.at("/"))
		if err != nil {
			return unknown(err)
		}
		for _, p := range processes {
			group, _ := os.ReadFile(a.at(filepath.Join("/proc", p.PID, "cgroup")))
			lost = lost || strings.Contains(string(group), "/"+sshService)
		}
		if !lost && len(processes) > 0 {
			return refused(fmt.Sprintf("the SSH server that lets you in now (PID %s) was not started by systemd. Run on the server: sudo systemctl enable --now ssh.service. If that fails, the other one may have its port", processes[0].PID), ssh)
		}
		if !lost {
			return refused("no SSH server runs. To start it, run on the server: sudo systemctl enable --now ssh.service", ssh)
		}
	}
	why, need := b.starts(provider)
	if why != "" && b.shown[provider]["LoadState"] == "masked" {
		// Not only turned on again, see below.
		return refused(fmt.Sprintf("%[1]s is turned off for good. To turn it on and restart the server, run there: sudo systemctl unmask %[1]s && sudo systemctl enable %[1]s && sudo systemctl reboot", provider), ssh)
	}
	if why != "" {
		return refused(why, ssh)
	}
	if lost {
		// After ssh.service was turned off and on again, or masked, systemd 257 can take it for
		// ended, although it goes on. If it really ends then, systemd itself can crash, so nobody may
		// be told to end it. A restart of the server puts this right.
		return rpc.Conflict("the server was not restarted, because systemd takes ssh.service for ended, although it still lets you in, so it cannot be told whether everything is as it should be. That can happen after somebody has turned it off and on again. " +
			"Do not end or restart the SSH server now: systemd can crash then. Restarting the whole server puts it right. ssh.service is enabled, so it starts again. Run on the server: sudo systemctl reboot")
	}
	needs = append(needs, need...)
	if ok, err := a.exists(sshNotToBeRun); err != nil {
		return unknown(err)
	} else if ok {
		return refused("the SSH server does not start as long as there is a file "+sshNotToBeRun+". To delete it, run on the server: sudo rm "+sshNotToBeRun, ssh)
	}
	// It would read files that nobody has tried yet, with another port for example.
	if running(sshService) {
		if stale, err := sshd.Stale(ctx, a.run, a.at("/"), a.changed); err != nil {
			return unknown(err)
		} else if stale {
			conf, err := sshd.Effective(ctx, a.run)
			if err != nil {
				return unknown(err)
			}
			if other, err := sshd.OtherPort(ctx, a.run, a.at("/"), conf.Ports()); err != nil {
				return unknown(err)
			} else if other {
				return refused("the files of the SSH server have another port than the one at which it listens, and the firewall may not let you in there. Run on the server: sudo simple-panel setup. It says what to do next. Keep the session open until you have logged in at the new port", ssh)
			}
			return refused("the files of the SSH server were changed since it has read them. Run on the server: sudo systemctl reload ssh.service. Then try in a second terminal whether you can still log in", ssh)
		}
	}

	// One of them brings up the network now.
	network := slices.DeleteFunc(slices.Clone(networkUnits), func(unit string) bool { return !running(unit) })
	for _, unit := range networkUnits {
		if len(network) == 0 && b.shown[unit]["ActiveState"] == "failed" && b.tree[unit] {
			return refused(fmt.Sprintf("%[1]s, which is to bring up its network, has failed, although the network works now. To see why, run on the server: systemctl status %[1]s. If the network has come up like that after every start, a restart over SSH changes nothing about it", unit), ssh)
		}
	}
	if len(network) == 0 {
		return refused("it is not known what brings up its network", ssh)
	}
	for _, unit := range network {
		why, need := b.starts(unit)
		if why != "" && b.shown[unit]["UnitFileState"] == "enabled-runtime" && b.tree[unit] {
			// netplan has it started again in this way every time.
			links, err := filepath.Glob(a.at(filepath.Join(runtimeGenerated, unit)))
			if err == nil && len(links) > 0 {
				why = ""
			}
		}
		if why != "" {
			return refused(why, ssh)
		}
		needs = append(needs, need...)
	}

	slices.Sort(needs)
	needs = slices.Compact(needs)
	if len(needs) == 0 {
		return nil
	}
	shown, err := a.showUnits(ctx, "Id,LoadState", needs)
	if err != nil {
		return unknown(err)
	}
	for _, unit := range needs {
		if state := shown[unit]["LoadState"]; state == "masked" {
			return refused(fmt.Sprintf("something that has to start with it needs %[1]s, which is turned off for good. Run on the server: sudo systemctl unmask %[1]s", unit), ssh)
		} else if state != "loaded" {
			return refused("something that has to start with it needs "+unit+", which is not on this server", ssh)
		}
	}
	return nil
}
