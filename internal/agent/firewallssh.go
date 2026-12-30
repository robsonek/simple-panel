package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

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
				return rpc.Conflict("The firewall of this server has no rules for IPv6, so nothing can be opened for " + ufwSource(network) + ". Nothing was changed")
			}
		}
	}
	if c.plan.Closing != "" {
		return rpc.Conflict("Another rule of the firewall keeps out some who are to reach SSH, and the panel leaves it alone: " + c.plan.Closing + ". Nothing was changed")
	}
	if c.plan.Wide != "" {
		return rpc.Conflict("Another rule of the firewall lets everybody reach SSH and is about more than that, so the panel leaves it alone: " + c.plan.Wide + ". Nothing was changed")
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

// steps returns the calls of ufw, and those that take them back. The last rule goes first and comes back last, so those that go keep
// their order among each other, wherever this breaks off.
func (c sshChange) steps() (steps, back []firewallStep) {
	log, same := "", true // as the rules log that go, if all do it in the same way
	for n, i := range c.plan.Goes {
		same = same && (n == 0 || c.before[i].Log == log)
		log = c.before[i].Log
	}
	if !same {
		log = ""
	}
	for _, r := range c.plan.Adds {
		args, name := ufwArgs(r.Action, log, r.FirewallRule, r.Kind, sshRule), describeRule(r.FirewallRule)
		steps = append(steps, firewallStep{args, "Opening port " + name})
		back = append(back, firewallStep{append([]string{"delete"}, args...), "Closing port " + name + " again"})
	}
	for _, i := range c.plan.Goes {
		back = append(back, firewallStep{wordsOf(c.before[i], true), "Adding the rule again: " + c.before[i].Text})
	}
	for _, i := range slices.Backward(c.plan.Goes) {
		steps = append(steps, firewallStep{append([]string{"delete"}, wordsOf(c.before[i], false)...), "Deleting the rule " + c.before[i].Text})
	}
	return steps, back
}

var ufwWord = regexp.MustCompile(`'[^']*'|\S+`)

// wordsOf returns the arguments of ufw for a rule that it has. Those that add it again name the kind of address, if only one half
// is there.
func wordsOf(r firewall.Rule, adds bool) []string {
	var words []string
	for _, word := range ufwWord.FindAllString(r.Text, -1)[1:] {
		words = append(words, strings.Trim(word, "'")) // the name of an application
	}
	if last := len(words) - 1; adds && r.Only != "" { // then it names nobody, as in "allow log 22/tcp"
		what, proto, _ := strings.Cut(words[last], "/")
		words = words[:last]
		if proto != "" {
			words = append(words, "proto", proto)
		}
		kind := "port"
		if strings.Trim(what, "0123456789,:") != "" {
			kind = "app"
		}
		words = append(words, "from", firewall.Everybody(r.Only), "to", "any", kind, what)
	}
	if r.Comment != "" {
		words = append(words, "comment", r.Comment)
	}
	return words
}

// about returns the rules that the kernel has to have or not to have, as the files of ufw say.
func (c sshChange) about() (rules []api.FirewallRule) {
	for _, r := range c.plan.Adds {
		rules = append(rules, r.FirewallRule)
	}
	for _, i := range c.plan.Goes {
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
	interrupted, err := a.unfinished(firewallMarker)
	if err != nil {
		return struct{}{}, err
	}
	steps, back := change.steps()
	about := change.about()
	var failed error // and everything is as before
	err = a.once(firewallMarker, len(steps) > 0, func() error {
		failed = a.changeSSHRules(ctx, req, steps, about, interrupted != "", p)
		if failed == nil {
			return nil
		}
		p("This has failed, so SSH gets the rules from before again")
		if err := a.takeBackSSH(ctx, change, req, back, about, p); err != nil {
			slog.Error("the rules for SSH were not put back", "error", err)
			return rpc.Failed("The change has failed, and the firewall may not have the rules for SSH from before either. The page Firewall says who can reach it now", failed)
		}
		return nil
	})
	if err == nil && failed != nil {
		message := "The change has failed, and the same ones can reach SSH as before"
		if known := (*rpc.Error)(nil); errors.As(failed, &known) {
			message += ": " + known.Message
		}
		err = rpc.Failed(message, failed)
	}
	return struct{}{}, err
}

// changeSSHRules makes the steps and looks whether ufw has done all of them.
func (a *Agent) changeSSHRules(ctx context.Context, req api.FirewallSSH, steps []firewallStep, about []api.FirewallRule, interrupted bool, p rpc.Progress) error {
	if err := a.changeRules(ctx, steps, about, interrupted, p); err != nil {
		return err
	}
	now, err := a.planSSH(ctx, req)
	if err != nil {
		return err
	}
	if left := len(now.plan.Adds) + len(now.plan.Goes); left > 0 {
		return rpc.Failed("the firewall does not have the rules that it was given", fmt.Errorf("%d are left to do", left))
	}
	return nil
}

// takeBackSSH undoes the steps, first what was deleted. Those that were never made change nothing: ufw skips a rule that is there,
// and one to delete that is not. It fails unless the same ones reach SSH as before for certain. A rule that comes back is the last
// one, which can make a difference if another one closes something.
func (a *Agent) takeBackSSH(ctx context.Context, change sshChange, req api.FirewallSSH, back []firewallStep, about []api.FirewallRule, p rpc.Progress) error {
	// The end of ctx may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	var opens, deletes []firewallStep
	for _, step := range back {
		if step.deletes() {
			deletes = append(deletes, step)
		} else {
			opens = append(opens, step)
		}
	}
	if err := a.changeRules(ctx, append(opens, deletes...), about, false, p); err != nil {
		return err
	}
	now, err := a.planSSH(ctx, req)
	if err != nil {
		return err
	}
	for _, port := range change.ports() {
		for _, span := range reach.Compare(change.plan.Before, now.plan.Before, port) {
			if span.Before != span.After {
				return fmt.Errorf("port %s is not as before for %s", port.Port, span.First)
			}
		}
	}
	return nil
}
