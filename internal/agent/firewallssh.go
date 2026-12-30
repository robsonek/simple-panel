package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// Who can reach SSH is only in ufw. So unlike a change of the rules of the panel, which its list finishes later, one that fails
// here is taken back.

// sshChange is what the agent has found out before it changes who reaches SSH.
type sshChange struct {
	plan   reach.SSHPlan
	before []firewall.Rule // those of plan.Before, in the same order
	fixed  []api.FixedPort
}

// planSSH makes the plan with the rules that are there now.
func (a *Agent) planSSH(ctx context.Context, req api.FirewallSSH) (sshChange, error) {
	present, fixed, err := a.firewallToChange(ctx)
	if err != nil {
		return sshChange{}, err
	}
	active, incoming, err := a.firewallMode(ctx)
	if err != nil {
		return sshChange{}, err
	}
	others, ssh := divideRules(present, fixed)
	ports := reach.SSHPorts(api.FirewallStatus{Fixed: fixed})
	others = slices.DeleteFunc(others, func(r firewall.Rule) bool { return reach.OnlySSH(r.FirewallEntry, ports) }) // they are in ssh
	state := api.FirewallStatus{Installed: true, Active: active, Incoming: incoming, IPv6: present.IPv6, Fixed: fixed, Rules: entriesOf(others), SSH: entriesOf(ssh)}
	return sshChange{reach.PlanSSH(state, req.From), append(others, ssh...), fixed}, nil
}

func (c sshChange) ports() []api.FirewallRule {
	return reach.SSHPorts(api.FirewallStatus{Fixed: c.fixed})
}

// refused returns why nothing can be done, or nil. Somebody can have changed the rules or sshd since the panel has asked.
func (c sshChange) refused(req api.FirewallSSH) error {
	var ports []string
	for _, port := range c.ports() {
		ports = append(ports, port.Port.String())
	}
	if !slices.Equal(slices.Sorted(slices.Values(ports)), slices.Sorted(slices.Values(req.Ports))) {
		return rpc.Conflict(fmt.Sprintf("SSH uses port %s now, and this was about port %s, so nothing was changed. Look at the page Firewall again", strings.Join(ports, " and "), strings.Join(req.Ports, " and ")))
	}
	if !c.plan.Before.IPv6 {
		for _, network := range req.From {
			if network.Addr().Is6() {
				return rpc.Conflict("The firewall of this server has no rules for IPv6, so nothing can be opened for " + firewall.Address(network) + ". Nothing was changed")
			}
		}
	}
	if c.plan.Closing != "" {
		return rpc.Conflict("Another rule of the firewall keeps out some who are to reach SSH, and the panel leaves it alone: " + c.plan.Closing + ". Nothing was changed")
	}
	if c.plan.Wide != "" {
		return rpc.Conflict("Another rule of the firewall lets everybody reach SSH and is about more than that, so the panel leaves it alone: " + c.plan.Wide + ". Nothing was changed")
	}
	if c.plan.Policy {
		return rpc.Conflict("The firewall does not refuse every connection that no rule is about, so a list of addresses would keep nobody out of SSH. The setup has it refuse the rest: run on the server: sudo simple-panel setup. Nothing was changed")
	}
	for _, rule := range c.plan.Others {
		if !slices.Contains(req.Others, rule) {
			return rpc.Conflict("Somebody has added a rule about SSH, which would go, and nobody has confirmed that: " + rule + ". Nothing was changed")
		}
	}
	if c.plan.Opens && !req.Opens {
		return rpc.Conflict("Somebody has changed since this was asked for who reaches SSH, and it would open SSH to more than now. Nobody has confirmed that, so nothing was changed")
	}
	return nil
}

// change returns what is to be done. The last rule goes first, and what goes comes back in its order (see back), so these rules keep
// their order among each other, wherever this breaks off.
func (c sshChange) change() firewallChange {
	log, same := "", true // as the rules log that go, if all do it in the same way
	for n, i := range c.plan.Goes {
		same = same && (n == 0 || c.before[i].Log == log)
		log = c.before[i].Log
	}
	if !same {
		log = ""
	}
	change := firewallChange{wanted: c.plan.Wanted, mine: slices.Concat(c.plan.Wanted, c.about())}
	for _, r := range c.plan.Adds {
		change.steps = append(change.steps, firewallStep{ufwArgs(r.Action, log, r.FirewallRule, r.Kind, sshRule), "Opening port " + firewall.Describe(r.FirewallRule), &r.FirewallRule})
	}
	for _, i := range slices.Backward(c.plan.Goes) {
		change.going = append(change.going, c.before[i])
	}
	return change
}

// back returns the steps that bring back what a change has deleted. Those that were never made change nothing: ufw skips a rule that is
// there.
func (c sshChange) back() (steps []firewallStep) {
	for _, i := range c.plan.Goes {
		steps = append(steps, firewallStep{args: c.before[i].Words(), progress: "Adding the rule again: " + c.before[i].Text})
	}
	return steps
}

// about returns the rules that the kernel has to have or not to have, as the files of ufw say.
func (c sshChange) about() (rules []api.FirewallRule) {
	for _, r := range c.plan.Adds {
		rules = append(rules, r.FirewallRule)
	}
	for _, i := range c.plan.Goes {
		if c.before[i].Left {
			rules = append(rules, *c.before[i].Rule)
			continue
		}
		for _, port := range c.ports() {
			port.From = c.before[i].Match.From
			if c.before[i].Covers(port) {
				rules = append(rules, port)
			}
		}
	}
	return rules
}

// firewallSSH implements api.OpFirewallSSH.
func (a *Agent) firewallSSH(ctx context.Context, req api.FirewallSSH, p rpc.Progress) (struct{}, error) {
	if err := req.Check(); err != nil {
		return struct{}{}, rpc.Invalid(err.Error())
	}
	change, err := a.planSSH(ctx, req)
	if err != nil {
		return struct{}{}, err
	}
	if err := change.refused(req); err != nil {
		return struct{}{}, err
	}
	todo := change.change()
	todo.part = sshNotePart(&req)
	todo.left = func(ctx context.Context) error {
		now, err := a.planSSH(ctx, req)
		if err != nil {
			return err
		}
		if left := len(now.plan.Adds) + len(now.plan.Goes); left > 0 {
			return rpc.Failed("the firewall does not have the rules that it was given", fmt.Errorf("%d are left to do", left))
		}
		if now.plan.Wide+now.plan.Closing != "" || now.plan.Policy { // somebody has changed it meanwhile
			return rpc.Failed("somebody has changed the firewall meanwhile, so it is not certain that only these addresses reach SSH", nil)
		}
		return nil
	}
	todo.done = func(ctx context.Context) error { return a.sshChosen(ctx, req, p) }
	todo.back = func(ctx context.Context) error {
		p("This has failed, so SSH gets the rules from before again")
		return a.takeBackSSH(ctx, change, p)
	}
	todo.asBefore = func(ctx context.Context) error {
		now, err := a.planSSH(ctx, req)
		if err != nil {
			return err
		}
		return change.sameAs(now)
	}
	todo.failed = func(end firewallEnd, failed error) error {
		if end != firewallAsWas {
			return rpc.Failed("The change has failed, and the firewall may not have the rules for SSH from before either. The page Firewall says who can reach it now", failed)
		}
		message := "The change has failed, and the same ones can reach SSH as before"
		if known := (*rpc.Error)(nil); errors.As(failed, &known) {
			message += ": " + known.Message
		}
		return rpc.Failed(message, failed)
	}
	return struct{}{}, a.onceFirewall(ctx, todo, p)
}

// sshChosen notes who is to reach SSH now, and says by which other rules somebody outside of a list gets in as well.
func (a *Agent) sshChosen(ctx context.Context, req api.FirewallSSH, p rpc.Progress) error {
	now, err := a.planSSH(ctx, req)
	if err != nil {
		return err
	}
	if err := a.noteSSHAccess(ctx, true); err != nil {
		return rpc.Failed("who can reach SSH has changed, but the server cannot note it for the time when SSH gets another port. Is the disk full? Try it again", err)
	}
	if len(req.From) == 0 {
		return nil
	}
	if !now.plan.Before.Active {
		p("The firewall is off, so everybody can reach SSH, whatever the rules say. To turn it on, run on the server: sudo simple-panel setup")
	}
	var others []string
	for _, port := range now.ports() {
		for _, rule := range reach.OthersIn(now.plan.Before, port, req.From) {
			if !slices.Contains(others, rule) {
				others = append(others, rule)
				p("Others can still reach SSH, or may, because of another rule: " + rule)
			}
		}
	}
	return nil
}

// noteSSHAccess brings the note for the setup up to date, see firewall.SSHAccess. If somebody has just chosen who reaches SSH, all ports have
// it. Otherwise what the owner has changed with ufw counts, and a server without a note gets one if the rules are clear.
func (a *Agent) noteSSHAccess(ctx context.Context, chosen bool) error {
	present, fixed, err := a.firewallToChange(ctx)
	if err != nil {
		return err
	}
	var ports []string
	for _, port := range reach.SSHPorts(api.FirewallStatus{Fixed: fixed}) {
		ports = append(ports, port.Port.String()+"/tcp")
	}
	access, there, err := firewall.ReadSSHAccess(a.at("/"))
	if err != nil {
		return err
	}
	switch {
	case chosen:
		access = present.SSHAt(ports...)
		access.Ports = ports
	case there:
		access = access.Renewed(present, ports)
	default:
		if access, _ = firewall.GuessSSHAccess(present, ports); len(access.Ports) == 0 {
			return nil // the next setup looks at it
		}
	}
	return access.Keep(a.at("/"), func(path string, data []byte) error {
		return a.writeFile(file{path: path, data: data, mode: 0o600})
	})
}

// takeBackSSH undoes a change: first what was deleted comes back, and then what was added goes, also what is only in the files. A rule
// that comes back is the last one, which can make a difference if another one closes something, see sameAs.
func (a *Agent) takeBackSSH(ctx context.Context, change sshChange, p rpc.Progress) error {
	for _, step := range change.back() {
		p(step.progress)
		if err := a.changeUfw(ctx, step.args...); err != nil {
			return err
		}
	}
	present, err := a.ufwRules(ctx)
	if err != nil {
		return err
	}
	var added []firewall.Rule
	for _, u := range present.All {
		if u.Setup && u.Rule != nil && slices.ContainsFunc(change.plan.Adds, func(r reach.SSHRule) bool { return u.Is(r.FirewallRule) && (r.Kind == "" || u.Only == r.Kind) }) {
			added = append(added, u)
		}
	}
	if err := a.firewallServer(p).Remove(ctx, added, nil); err != nil {
		return err
	}
	if off, err := a.unfinished(firewallReload); err != nil || off == "" {
		return err
	}
	_, err = a.turnOnAgain(ctx) // it has not come back from loading the rules, perhaps because of a new one
	return err
}

// sameAs says who does not reach SSH as before, by the files.
func (c sshChange) sameAs(now sshChange) error {
	for _, port := range c.ports() {
		for _, span := range reach.Compare(c.plan.Before, now.plan.Before, port) {
			if span.Before != span.After {
				return fmt.Errorf("port %s is not as before for %s", port.Port, span.First)
			}
		}
	}
	return nil
}
