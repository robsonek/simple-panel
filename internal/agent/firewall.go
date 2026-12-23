package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	ufwProgram = "/usr/sbin/ufw"

	// firewallTag begins the comment of every rule of the panel. The agent knows its
	// rules by nothing else, and touches no others.
	firewallTag = "simple-panel rule"

	// Rules of the setup have comments that begin with setupTag, see package setup.
	setupTag = "simple-panel: "
	sshTag   = setupTag + "SSH"

	firewallMarker = "firewall" // no domain

	everybody = "everybody"
)

// ufwRule is a line of "ufw show added", which has the rules in the files of ufw.
type ufwRule struct {
	text    string // without "ufw " and the comment
	action  string
	comment string
	rule    *api.FirewallRule // nil if it cannot be expressed as one
}

func (r ufwRule) own() bool {
	return r.comment == firewallTag || strings.HasPrefix(r.comment, firewallTag+": ")
}

var (
	ufwLine    = regexp.MustCompile(`^ufw ((allow|deny|reject|limit) .*?)(?: comment '(.*)')?$`)
	ufwForAll  = regexp.MustCompile(`^\w+ (\d+)/(tcp|udp)$`)
	ufwForSome = regexp.MustCompile(`^\w+ from (\S+) to any port (\d+) proto (tcp|udp)$`)
)

func parseUfw(added string) []ufwRule {
	var rules []ufwRule
	for line := range strings.Lines(added) {
		m := ufwLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue // a headline, or a rule for routed traffic
		}
		r := ufwRule{text: m[1], action: m[2], comment: m[3]}
		port, proto, from := "", "", ""
		if m := ufwForAll.FindStringSubmatch(r.text); m != nil {
			port, proto = m[1], m[2]
		} else if m := ufwForSome.FindStringSubmatch(r.text); m != nil {
			from, port, proto = m[1], m[2], m[3]
		}
		if number, err := ident.ParsePort(port); err == nil {
			rule := api.FirewallRule{Port: number, Proto: proto}
			network, err := ident.ParseNetwork(from)
			if err == nil {
				rule.From = &network
			}
			if from == "" || err == nil {
				r.rule = &rule
			}
		}
		rules = append(rules, r)
	}
	return rules
}

func (a *Agent) ufw(ctx context.Context, args ...string) (string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: ufwProgram, Args: args})
	return res.Stdout, withStderr(err)
}

func (a *Agent) ufwRules(ctx context.Context) ([]ufwRule, error) {
	added, err := a.ufw(ctx, "show", "added")
	return parseUfw(added), err
}

// ufwArgs are the arguments for a rule after its action.
func ufwArgs(r api.FirewallRule, comment string) []string {
	args := []string{r.Port.String() + "/" + r.Proto}
	if r.From != nil {
		args = []string{"proto", r.Proto, "from", ufwSource(*r.From), "to", "any", "port", r.Port.String()}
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
		fixed = append(fixed, api.FixedPort{Port: strconv.Itoa(port), Proto: "tcp", Purpose: "SSH"})
	}
	return append(fixed,
		api.FixedPort{Port: "80", Proto: "tcp", Purpose: "Websites"},
		api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites"},
		api.FixedPort{Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3"},
		api.FixedPort{Port: "8443", Proto: "tcp", Purpose: "The panel"}), nil
}

func isFixed(fixed []api.FixedPort, port ident.Port) (purpose string, ok bool) {
	for _, f := range fixed {
		if f.Port == port.String() {
			return f.Purpose, true
		}
	}
	return "", false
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

// planFirewall returns what brings the rules of the panel from present to wanted.
func planFirewall(present []ufwRule, wanted []api.FirewallRule, fixed []api.FixedPort, p rpc.Progress) ([]firewallStep, error) {
	var steps []firewallStep
	for _, r := range wanted {
		if purpose, ok := isFixed(fixed, r.Port); ok {
			return nil, rpc.Conflict(fmt.Sprintf("Port %s is used by this server itself (%s). The setup manages it, so it needs no rule here. If there is one, delete it; the port stays open.", r.Port, purpose))
		}
		name := describeRule(r)
		add := firewallStep{append([]string{"allow"}, ufwArgs(r, firewallComment(r.Note))...), "Opening port " + name}
		// For ufw there is only one rule about the same connections. It would change
		// one that somebody else has made.
		i := slices.IndexFunc(present, func(u ufwRule) bool { return u.rule != nil && u.rule.Same(r) })
		switch {
		case i < 0:
			steps = append(steps, add)
		case present[i].own():
			if present[i].action != "allow" || present[i].comment != firewallComment(r.Note) {
				steps = append(steps, add)
			}
		case present[i].action == "allow":
			p(fmt.Sprintf("Port %s/%s is open already, by a rule that the panel has not made: ufw %s", r.Port, r.Proto, present[i].text))
		default:
			return nil, rpc.Conflict(fmt.Sprintf("The firewall has another rule about port %s, which the panel has not made and leaves alone: ufw %s", name, present[i].text))
		}
	}
	for _, u := range present {
		if !u.own() || u.rule != nil && slices.ContainsFunc(wanted, u.rule.Same) {
			continue
		}
		if u.rule == nil {
			p("This rule was changed outside of the panel and stays: ufw " + u.text)
			continue
		}
		name := describeRule(*u.rule)
		if _, ok := isFixed(fixed, u.rule.Port); ok {
			// SSH has moved to this port since. The rule goes on as one of the setup.
			steps = append(steps, firewallStep{append([]string{"allow"}, ufwArgs(*u.rule, sshTag)...),
				fmt.Sprintf("Port %s/%s stays open, because this server itself uses it now", u.rule.Port, u.rule.Proto)})
			continue
		}
		steps = append(steps, firewallStep{append([]string{"delete", u.action}, ufwArgs(*u.rule, u.comment)...), "Closing port " + name})
	}
	return steps, nil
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
	steps, err := planFirewall(present, req.Rules, fixed, p)
	if err != nil {
		return struct{}{}, err
	}
	interrupted, err := a.unfinished(firewallMarker)
	if err != nil {
		return struct{}{}, err
	}
	return struct{}{}, a.once(firewallMarker, len(steps) > 0, func() error {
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
		if left, err := planFirewall(present, req.Rules, fixed, func(string) {}); err != nil || len(left) > 0 {
			return rpc.Failed("the firewall does not have the rules that it was given", errors.Join(err, fmt.Errorf("left to do: %v", left)))
		}
		return nil
	})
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
		status.Fixed[i].Open = slices.ContainsFunc(rules, func(u ufwRule) bool {
			return (u.action == "allow" || u.action == "limit") && (u.text == u.action+" "+f.Port+"/"+f.Proto || u.text == u.action+" "+f.Port)
		})
	}
	for _, u := range rules {
		if !strings.HasPrefix(u.comment, setupTag) {
			status.Rules = append(status.Rules, api.FirewallEntry{Text: "ufw " + u.text, Own: u.own(), Action: u.action, Rule: u.rule})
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
