package agent

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	ufwProgram = firewall.Program

	// firewallTag begins the comment of every rule of the panel. The agent knows its
	// rules by nothing else, and touches no others.
	firewallTag = "simple-panel rule"

	// Rules of the setup have comments that begin with setupTag, see package setup.
	setupTag = "simple-panel: "

	sshPurpose = "SSH"

	firewallMarker = "firewall" // no domain

	everybody = "everybody"
)

func (a *Agent) ufw(ctx context.Context, args ...string) (string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: ufwProgram, Args: args})
	return res.Stdout, withStderr(err)
}

// ufwRules returns the rules in the files of ufw.
func (a *Agent) ufwRules(ctx context.Context) (firewall.Rules, error) {
	added, err := a.ufw(ctx, "show", "added")
	rules := firewall.Parse(added)
	for i, r := range rules {
		rules[i].Own = r.Comment == firewallTag || strings.HasPrefix(r.Comment, firewallTag+": ")
	}
	return rules, err
}

// ufwArgs are the arguments for a rule. log is that of a present one, or "".
func ufwArgs(action, log string, r api.FirewallRule, comment string) []string {
	args := []string{action}
	if log != "" {
		args = append(args, log)
	}
	if r.From == nil {
		args = append(args, r.Port.String()+"/"+r.Proto)
	} else {
		args = append(args, "proto", r.Proto, "from", ufwSource(*r.From), "to", "any", "port", r.Port.String())
	}
	return append(args, "comment", comment)
}

// ufwSource writes a network as ufw does: a single address without its length.
func ufwSource(network netip.Prefix) string {
	if network.IsSingleIP() {
		return network.Addr().String()
	}
	return network.String()
}

// firewallComment has the note of a rule, for whoever looks at the rules with ufw.
// Quotes would end it there, so everything unusual becomes an underscore.
func firewallComment(note string) string {
	if note == "" {
		return firewallTag
	}
	return firewallTag + ": " + strings.Map(func(r rune) rune {
		if r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) || strings.ContainsRune(" .,:/+@=_-", r) {
			return r
		}
		return '_'
	}, note)
}

// describeRule returns, for example, "3000/tcp for everybody".
func describeRule(r api.FirewallRule) string {
	from := everybody
	if r.From != nil {
		from = ufwSource(*r.From)
	}
	return r.Port.String() + "/" + r.Proto + " for " + from
}

// fixedPorts are the ports that the setup opens: those of the running SSH server
// and of its configuration, of the websites and of the panel.
func (a *Agent) fixedPorts(ctx context.Context) ([]api.FixedPort, error) {
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		return nil, rpc.Failed("cannot read the configuration of the SSH server", err)
	}
	running, err := sshd.Processes(a.at("/"))
	if err != nil {
		return nil, err
	}
	ports := append(conf.Ports(), sshd.RunningPorts(running)...)
	slices.Sort(ports)
	var fixed []api.FixedPort
	for _, port := range slices.Compact(ports) {
		fixed = append(fixed, api.FixedPort{Port: strconv.Itoa(port), Proto: "tcp", Purpose: sshPurpose})
	}
	return append(fixed,
		api.FixedPort{Port: "80", Proto: "tcp", Purpose: "Websites"},
		api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites"},
		api.FixedPort{Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3"},
		api.FixedPort{Port: "8443", Proto: "tcp", Purpose: "The panel"}), nil
}

// fixedPort returns the port of the setup that a rule is about. The same number with
// the other protocol is another port.
func fixedPort(fixed []api.FixedPort, r api.FirewallRule) (api.FixedPort, bool) {
	if i := slices.IndexFunc(fixed, func(f api.FixedPort) bool { return f.Is(r) }); i >= 0 {
		return fixed[i], true
	}
	return api.FixedPort{}, false
}

// setupComment is the comment of the setup's own rule for one of its ports.
func setupComment(f api.FixedPort) string {
	switch {
	case f.Purpose == sshPurpose:
		return setupTag + "SSH"
	case f.Port == "8443":
		return setupTag + "panel"
	}
	return setupTag + "websites"
}

func checkFirewallRules(rules []api.FirewallRule) error {
	if len(rules) > api.MaxFirewallRules {
		return rpc.Invalid(fmt.Sprintf("the firewall can have at most %d rules of the panel", api.MaxFirewallRules))
	}
	for i, r := range rules {
		if err := r.Check(); err != nil {
			return rpc.Invalid(fmt.Sprintf("rule %d: %v", i+1, err))
		}
		if slices.ContainsFunc(rules[:i], r.Same) {
			return rpc.Invalid("there are two rules for port " + describeRule(r))
		}
	}
	return nil
}

// firewallStep is a call of ufw and what to say about it.
type firewallStep struct {
	args     []string
	progress string
}

// planFirewall returns what brings the rules of the panel from present to wanted,
// deletions first. refused says which wanted rules cannot be added, and why.
func planFirewall(present firewall.Rules, wanted []api.FirewallRule, fixed []api.FixedPort, p rpc.Progress) (steps []firewallStep, refused []string) {
	var additions []firewallStep
	for _, r := range wanted {
		name, port := describeRule(r), r.Port.String()+"/"+r.Proto
		// For ufw there is only one rule about the same connections. It would change
		// one that somebody else has made.
		i := slices.IndexFunc(present, func(u firewall.Rule) bool { return u.Is(r) })
		own := i >= 0 && present[i].Own
		add := func(log string) {
			additions = append(additions, firewallStep{ufwArgs("allow", log, r, firewallComment(r.Note)), "Opening port " + name})
		}
		if f, ok := fixedPort(fixed, r); ok {
			message := fmt.Sprintf("Port %s is used by this server itself (%s). The setup manages it, so it needs no rule here. If there is one, delete it; the port stays open.", port, f.Purpose)
			if own {
				p(message)
			} else {
				refused = append(refused, message)
			}
			continue
		}
		by, certain := api.ClosedBy(present.Entries(), r)
		if i >= 0 && !own && present[i].Action != "allow" {
			by, certain = i, true
		}
		switch {
		case by < 0 || own && by == i:
		case !certain:
			p(fmt.Sprintf("It is not certain whether this rule keeps port %s closed: %s", port, present[by].Text))
		case own:
			p(fmt.Sprintf("Port %s stays closed by a rule that the panel has not made: %s", port, present[by].Text))
		default:
			refused = append(refused, fmt.Sprintf("The firewall has another rule about port %s, which the panel has not made and leaves alone: %s", name, present[by].Text))
			continue
		}
		switch {
		case i < 0:
			add("")
		case !own:
			p(fmt.Sprintf("Port %s is open already, by a rule that the panel has not made: %s", port, present[i].Text))
		// One of IPv6 only is what is left if half of a rule was deleted.
		case present[i].Action != "allow" || present[i].Comment != firewallComment(r.Note) || present[i].IPv6 && r.From == nil:
			add(present[i].Log)
		}
	}
	for _, u := range present {
		if !u.Own || slices.ContainsFunc(wanted, u.Is) {
			continue
		}
		if u.Rule == nil {
			p("This rule was changed outside of the panel and stays: " + u.Text)
			continue
		}
		if f, ok := fixedPort(fixed, *u.Rule); ok {
			// SSH has moved to this port since. A rule that somebody may need to log in
			// goes on as one of the setup, which removes it when SSH has moved away.
			open, by, _ := present.Port(f.Port, f.Proto)
			if u.Rule.From == nil || !open || by != nil {
				steps = append(steps, firewallStep{ufwArgs("allow", u.Log, *u.Rule, setupComment(f)),
					fmt.Sprintf("Port %s stays open, because this server itself uses it now", describeRule(*u.Rule))})
				continue
			}
		}
		steps = append(steps, firewallStep{append([]string{"delete"}, ufwArgs(u.Action, u.Log, *u.Rule, u.Comment)...), "Closing port " + describeRule(*u.Rule)})
	}
	return append(steps, additions...), refused
}

// applyFirewall implements api.OpFirewallApply.
func (a *Agent) applyFirewall(ctx context.Context, req api.FirewallApply, p rpc.Progress) (struct{}, error) {
	if err := checkFirewallRules(req.Rules); err != nil {
		return struct{}{}, err
	}
	if ok, err := a.exists(ufwProgram); err != nil {
		return struct{}{}, err
	} else if !ok {
		return struct{}{}, rpc.Conflict("the firewall ufw is not installed on this server; \"simple-panel setup\" installs it")
	}
	fixed, err := a.fixedPorts(ctx)
	if err != nil {
		return struct{}{}, err
	}
	present, err := a.ufwRules(ctx)
	if err != nil {
		return struct{}{}, rpc.Failed("cannot read the rules of the firewall", err)
	}
	steps, refused := planFirewall(present, req.Rules, fixed, p)
	interrupted, err := a.unfinished(firewallMarker)
	if err != nil {
		return struct{}{}, err
	}
	err = a.once(firewallMarker, len(steps) > 0, func() error {
		for _, step := range steps {
			p(step.progress)
			if _, err := a.ufw(ctx, step.args...); err != nil {
				return rpc.Failed("ufw has refused a rule: "+complaint(err)+". Apply the rules again", err)
			}
		}
		if interrupted != "" {
			// The files of ufw may have rules that the kernel does not have, and the
			// other way round.
			p("Loading all rules again")
			if _, err := a.ufw(ctx, "reload"); err != nil {
				return rpc.Failed("the firewall does not load its rules again", err)
			}
		}
		// ufw also ends without an error if there was nothing to do for it.
		present, err := a.ufwRules(ctx)
		if err != nil {
			return rpc.Failed("cannot read the rules of the firewall", err)
		}
		if left, _ := planFirewall(present, req.Rules, fixed, func(string) {}); len(left) > 0 {
			return rpc.Failed("the firewall does not have the rules that it was given", fmt.Errorf("left to do: %v", left))
		}
		return nil
	})
	if err == nil && len(refused) > 0 {
		if len(steps) > 0 {
			refused = append(refused, "All other changes were made.")
		}
		err = rpc.Conflict(strings.Join(refused, "\n"))
	}
	return struct{}{}, err
}

// firewallStatus implements api.OpFirewallStatus.
func (a *Agent) firewallStatus(ctx context.Context, _ struct{}, _ rpc.Progress) (api.FirewallStatus, error) {
	var status api.FirewallStatus
	var err error
	if status.Installed, err = a.exists(ufwProgram); err != nil || !status.Installed {
		return status, err
	}
	state, err := a.ufw(ctx, "status", "verbose")
	if err != nil {
		return status, rpc.Failed("cannot read the state of the firewall", err)
	}
	for line := range strings.Lines(state) {
		line = strings.TrimSpace(line)
		if line == "Status: active" {
			status.Active = true
		}
		if policies, ok := strings.CutPrefix(line, "Default: "); ok {
			status.Incoming, _, _ = strings.Cut(policies, " (incoming)")
		}
	}
	rules, err := a.ufwRules(ctx)
	if err != nil {
		return status, rpc.Failed("cannot read the rules of the firewall", err)
	}
	if status.Fixed, err = a.fixedPorts(ctx); err != nil {
		return status, err
	}
	for i, f := range status.Fixed {
		open, by, certain := rules.Port(f.Port, f.Proto)
		status.Fixed[i].Open = open && !certain
		if by != nil && !certain {
			status.Fixed[i].Unclear = by.Text
		}
	}
	for _, r := range rules {
		if !strings.HasPrefix(r.Comment, setupTag) {
			status.Rules = append(status.Rules, r.FirewallEntry)
		}
	}
	status.Services, err = a.services()
	return status, err
}

// services returns what listens on the ports of this server, by port.
func (a *Agent) services() ([]api.Service, error) {
	type key struct {
		port  int
		proto string
	}
	found := map[key]api.Service{}
	for proto, read := range map[string]func(string) ([]sshd.Listener, error){"tcp": sshd.Listeners, "udp": sshd.UDPListeners} {
		sockets, err := read(a.at("/"))
		if err != nil {
			return nil, err
		}
		for _, socket := range sockets {
			k := key{socket.Port, proto}
			s, ok := found[k]
			if !ok {
				s = api.Service{Port: strconv.Itoa(socket.Port), Proto: proto, Local: true}
			}
			s.Local = s.Local && socket.Local()
			// Any program can call itself anything.
			s.Program = cmp.Or(s.Program, tail(strings.ToValidUTF8(socket.Program, "")))
			found[k] = s
		}
	}
	keys := make([]key, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int { return cmp.Or(cmp.Compare(a.port, b.port), cmp.Compare(a.proto, b.proto)) })
	services := make([]api.Service, len(keys))
	for i, k := range keys {
		services[i] = found[k]
	}
	return services, nil
}
