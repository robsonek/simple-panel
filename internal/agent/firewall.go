package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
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

	// sshRule is that of a port of SSH.
	sshRule = firewall.SSHComment

	sshPurpose = api.SSHPurpose

	firewallMarker = "firewall" // no domain
)

// FirewallCutPath is there while a change of the firewall has begun and is not finished.
const FirewallCutPath = unfinishedDir + "/" + firewallMarker

func (a *Agent) ufw(ctx context.Context, args ...string) (string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: ufwProgram, Args: args})
	return res.Stdout, withStderr(err)
}

// ufwRules returns the rules in the files of ufw.
func (a *Agent) ufwRules(ctx context.Context) (firewall.Rules, error) {
	added, err := a.ufw(ctx, "show", "added")
	if err != nil {
		return firewall.Rules{}, err
	}
	stored, err := firewall.ReadStored(a.at("/"))
	rules := firewall.Parse(added, stored)
	for i, r := range rules.All {
		rules.All[i].Own = r.Comment == firewallTag || strings.HasPrefix(r.Comment, firewallTag+": ")
		rules.All[i].Setup = r.Comment == sshRule
	}
	return rules, err
}

// ufwArgs are the arguments for a rule. log is that of a present one, or "". kind makes a
// rule for everybody one for IPv4 or IPv6 only, and is "" for both.
func ufwArgs(action, log string, r api.FirewallRule, kind, comment string) []string {
	args := []string{action}
	if log != "" {
		args = append(args, log)
	}
	from := ""
	switch {
	case r.From != nil:
		from = firewall.Address(*r.From)
	case kind != "":
		from = firewall.Everybody(kind)
	}
	if from == "" {
		args = append(args, r.Port.String()+"/"+r.Proto)
	} else {
		args = append(args, "proto", r.Proto, "from", from, "to", "any", "port", r.Port.String())
	}
	return append(args, "comment", comment)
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

// markLeft finds the rules of the setup for ports that SSH has left. They are there until
// the setup runs again and removes them, so the panel can have them.
func markLeft(present firewall.Rules, fixed []api.FixedPort) {
	for i, r := range present.All {
		present.All[i].Left = r.LeftBySSH(fixed)
	}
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
	socket, _, err := a.sshSocket(ctx)
	if err != nil {
		return nil, err
	}
	ports = append(ports, socket...)
	slices.Sort(ports)
	var fixed []api.FixedPort
	for _, port := range slices.Compact(ports) {
		fixed = append(fixed, api.FixedPort{Port: strconv.Itoa(port), Proto: "tcp", Purpose: sshPurpose})
	}
	return append(fixed,
		api.FixedPort{Port: "80", Proto: "tcp", Purpose: "Websites"},
		api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites and the panel"},
		api.FixedPort{Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3"}), nil
}

// sshSocket returns the ports at which systemd listens for SSH, and whether it does. sshd
// knows nothing of them, and the setup leaves such a server alone. The panel could close a
// port that is missing here, so this does not depend on how systemd divides its lines, and
// fails for what it cannot read.
func (a *Agent) sshSocket(ctx context.Context) (ports []int, active bool, err error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--property=ActiveState,Listen", "ssh.socket"}})
	if err != nil {
		return nil, false, rpc.Failed("cannot ask systemd about SSH", withStderr(err))
	}
	unreadable := func(what string) error {
		return rpc.Failed("cannot read what systemd says about ssh.socket", fmt.Errorf("%s in %q", what, res.Stdout))
	}
	state, property := "", ""
	var listen []string
	for line := range strings.Lines(res.Stdout) {
		value := strings.TrimSpace(line)
		if m := unitProperty.FindStringSubmatch(value); m != nil {
			property, value = m[1], m[2]
		}
		switch property {
		case "ActiveState":
			state += value
		case "Listen": // such as "[::]:22 (Stream)"
			listen = append(listen, strings.Fields(value)...)
		}
	}
	switch state {
	case "":
		return nil, false, unreadable("no state")
	case "inactive", "failed":
		return nil, false, nil
	}
	if len(listen) == 0 {
		return nil, false, unreadable("no address")
	}
	other := false // within something that is no address of the network, up to its kind
	for _, word := range listen {
		port, ok := socketPort(word)
		switch {
		case ok:
			ports = append(ports, port)
		case strings.HasPrefix(word, "("):
			other = false
		case strings.HasPrefix(word, "/"), strings.HasPrefix(word, "@"), strings.HasPrefix(word, "vsock:"):
			other = true
		case !other:
			return nil, false, unreadable(fmt.Sprintf("no address with a port: %q", word))
		}
	}
	return ports, true, nil
}

var unitProperty = regexp.MustCompile(`^([A-Za-z0-9]+)=(.*)$`)

// socketPort returns the port of an address as systemd writes it. The interface of one that
// needs it follows the address or the port.
func socketPort(address string) (int, bool) {
	if i := strings.LastIndex(address, "]:"); i >= 0 {
		port, _, _ := strings.Cut(address[i:], "%")
		address = address[:i] + port
	}
	at, err := netip.ParseAddrPort(address)
	return int(at.Port()), err == nil && at.Port() > 0
}

// sshAlone reports whether the setup leaves the SSH server and its ports in the firewall as
// they are, because the owner runs it in a way that it does not understand. This follows
// sshProblems in package setup.
func (a *Agent) sshAlone(ctx context.Context) (bool, error) {
	options, err := sshd.Options(a.at("/"))
	if err != nil || len(options) > 0 {
		return err == nil, err
	}
	main, err := os.ReadFile(a.at("/etc/ssh/sshd_config"))
	if err != nil || !sshd.IncludesDropIns(string(main)) {
		return err == nil, err
	}
	if _, active, err := a.sshSocket(ctx); err != nil || active {
		return active, err
	}
	processes, err := sshd.Processes(a.at("/"))
	if err != nil {
		return false, err
	}
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil || slices.Equal(sshd.RunningPorts(processes), conf.Ports()) {
		return false, err
	}
	shown, err := a.showUnits(ctx, "Id,MainPID", []string{sshService})
	if err != nil {
		return false, err
	}
	pid := shown[sshService]["MainPID"]
	return pid != "0" && slices.ContainsFunc(processes, func(p sshd.Process) bool { return p.PID != pid }), nil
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
		return sshRule
	}
	return setupTag + "websites"
}

func checkFirewallRules(rules []api.FirewallRule, most int) error {
	if len(rules) > most {
		return rpc.Invalid(fmt.Sprintf("the firewall can have at most %d rules of the panel", most))
	}
	for i, r := range rules {
		if err := r.Check(); err != nil {
			return rpc.Invalid(fmt.Sprintf("rule %d: %v", i+1, err))
		}
		if slices.ContainsFunc(rules[:i], r.Same) {
			return rpc.Invalid("there are two rules for port " + firewall.Describe(r))
		}
	}
	return nil
}

// firewallStep is a call of ufw that adds or changes a rule, and what to say about it. Nothing but firewall.Server.Remove deletes one.
type firewallStep struct {
	args     []string
	progress string
	adds     *api.FirewallRule // the rule, if the server has none of the panel for the same connections before
}

// sameRule is what the firewall has about exactly the connections of a rule of the panel.
// For ufw there is only one rule about them for each kind of address, and a new one takes
// its place, whoever has made it.
type sameRule struct {
	own         []*firewall.Rule // two if somebody has changed one half for itself. They can also be Left
	foreign     *firewall.Rule
	missing     []string // the kinds of addresses without any, "IPv4" or "IPv6"
	foreignKind string   // the one where foreign is, if own or nothing is at the other
}

func findSame(present firewall.Rules, r api.FirewallRule) sameRule {
	var same sameRule
	var kinds []string
	for _, ipv6 := range r.Families() {
		if ipv6 && !present.IPv6 {
			continue
		}
		kind := api.AddressKind(ipv6)
		i := slices.IndexFunc(present.All, func(u firewall.Rule) bool {
			return u.Is(r) && (u.In(ipv6) > 0 || u.IPv4 == 0 && u.IPv6 == 0)
		})
		switch {
		case i < 0:
			same.missing = append(same.missing, kind)
		case present.All[i].Own, present.All[i].Left:
			if own := &present.All[i]; !slices.Contains(same.own, own) {
				same.own = append(same.own, own)
			}
		default:
			kinds = append(kinds, kind)
			if same.foreign == nil || same.foreign.Action == "allow" {
				same.foreign = &present.All[i]
			}
		}
	}
	if len(kinds) == 1 && (len(same.own) > 0 || len(same.missing) > 0) {
		same.foreignKind = kinds[0]
	}
	return same
}

// kind returns for which kind of address a rule of the panel has to be so that it does not
// take the place of a rule of somebody else, or "" if there is none.
func (same sameRule) kind() string {
	switch same.foreignKind {
	case "IPv4":
		return "IPv6"
	case "IPv6":
		return "IPv4"
	}
	return ""
}

// mending returns the calls of ufw that make both halves of a rule of the panel what they should be, or none if they are. One
// call does for both, unless they log in different ways: each keeps its own, and a missing one takes that of the other.
func (same sameRule) mending(r api.FirewallRule, comment, progress string) (steps []firewallStep) {
	due := len(same.missing) > 0
	for _, u := range same.own {
		due = due || u.Action != "allow" || u.Comment != comment
	}
	switch {
	case !due:
		return nil
	case len(same.own) == 0:
		return []firewallStep{{args: ufwArgs("allow", "", r, same.kind(), comment), progress: progress, adds: &r}}
	case len(same.own) == 1 || same.own[0].Log == same.own[1].Log:
		return []firewallStep{{args: ufwArgs("allow", same.own[0].Log, r, same.kind(), comment), progress: progress}}
	}
	for _, u := range same.own { // no half is missing then
		if u.Action != "allow" || u.Comment != comment {
			steps = append(steps, firewallStep{args: ufwArgs("allow", u.Log, r, u.Only, comment), progress: progress + " (" + u.Only + ")"})
		}
	}
	return steps
}

// planFirewall returns what brings the rules of the panel from present to wanted, and the rules that go, of which only those in remove
// do. These come last: whoever is to get in before and afterwards gets in at each moment. refused says which wanted rules
// cannot be added, and which of those in remove stay because they are in limited, and why.
func planFirewall(present firewall.Rules, req api.FirewallApply, fixed []api.FixedPort, limited []api.FirewallRule, p rpc.Progress) (change firewallChange, refused []string) {
	for _, r := range req.Rules {
		name, port := firewall.Describe(r), r.Port.String()+"/"+r.Proto
		same := findSame(present, r)
		if f, ok := fixedPort(fixed, r); ok {
			message := fmt.Sprintf("Port %s is used by this server itself (%s). The setup manages it, so it needs no rule here. If there is one, delete it; the port stays open.", port, f.Purpose)
			if len(same.own) > 0 {
				p(message)
			} else {
				refused = append(refused, message)
			}
			continue
		}
		if r.From != nil && r.From.Addr().Is6() && !present.IPv6 {
			refused = append(refused, fmt.Sprintf("The firewall of this server has no rules for IPv6, so nothing can be opened for %s.", name))
			continue
		}
		var by *firewall.Rule
		i, certain := api.ClosedBy(present.Entries(), r)
		if i >= 0 {
			by = &present.All[i]
		}
		if len(same.own) == 0 && same.foreign != nil && same.foreign.Action != "allow" {
			by, certain = same.foreign, true
		}
		switch {
		case by == nil || slices.Contains(same.own, by):
		case !certain:
			p(fmt.Sprintf("It is not certain whether this rule keeps port %s closed: %s", port, by.Text))
		case len(same.own) > 0:
			p(fmt.Sprintf("Port %s stays closed by a rule that the panel has not made: %s", port, by.Text))
		default:
			refused = append(refused, fmt.Sprintf("The firewall has another rule about port %s, which the panel has not made and leaves alone: %s", name, by.Text))
			continue
		}
		opens := len(same.missing) > 0 || slices.ContainsFunc(same.own, func(u *firewall.Rule) bool { return u.Left || u.Action != "allow" })
		if opens && slices.ContainsFunc(req.Kept, r.Same) {
			refused = append(refused, fmt.Sprintf("The firewall no longer has the rule for port %s as the panel has it. Nobody has confirmed to open that again, so it was left as it is. \"Apply the rules again\" on the page Firewall does it.", name))
			continue
		}
		if same.foreign != nil && len(same.own) == 0 {
			p(fmt.Sprintf("Port %s is open already, by a rule that the panel has not made: %s", port, same.foreign.Text))
		}
		// Somebody can have changed the own rule, or deleted one half of it.
		change.steps = append(change.steps, same.mending(r, firewallComment(r.Note), "Opening port "+name)...)
		change.wanted = append(change.wanted, r)
	}
	for _, u := range present.All {
		if !u.Own || slices.ContainsFunc(req.Rules, u.Is) {
			continue
		}
		// To delete one that closes a port could open it.
		if u.Rule == nil || !u.Opens() {
			p("This rule was changed outside of the panel and stays: " + u.Text)
			continue
		}
		if f, ok := fixedPort(fixed, *u.Rule); ok {
			// SSH has moved to this port since. A rule that somebody may need to log in
			// goes on as one of the setup, which removes it when SSH has moved away.
			if everybody, _ := accessTo(present, f).WhoGetsIn(); u.Rule.From == nil || !everybody {
				if u.Action == "limit" { // nobody has asked to take the limit away
					p(fmt.Sprintf("Port %s stays open with its limit, because this server itself uses it now", firewall.Describe(*u.Rule)))
					continue
				}
				// If only one half is there, it stays the only one. Another one has its turn or is of somebody else, and none that
				// is missing may come back: the panel has said that the port stays as it is.
				change.steps = append(change.steps, firewallStep{ufwArgs("allow", u.Log, *u.Rule, u.Only, setupComment(f)),
					fmt.Sprintf("Port %s stays open, because this server itself uses it now", firewall.Describe(*u.Rule)), nil})
				continue
			}
		}
		if !slices.ContainsFunc(req.Remove, u.Is) {
			p(fmt.Sprintf("Port %s stays open by an earlier rule of the panel that is not in its list. The page Firewall can delete it.", firewall.Describe(*u.Rule)))
			continue
		}
		if u.Action == "limit" && slices.ContainsFunc(limited, u.Is) {
			message := fmt.Sprintf("Somebody has limited since this was asked for how often one can connect by the rule for port %s. Without it, some would get in as often as they like, and nobody has confirmed that, so it stays. Close the port again on the page Firewall.", firewall.Describe(*u.Rule))
			if !slices.Contains(refused, message) { // it can have two halves
				refused = append(refused, message)
			}
			continue
		}
		change.going = append(change.going, u)
	}
	// What the kernel lacks at another port is no reason to keep one open.
	change.wanted = slices.DeleteFunc(change.wanted, func(r api.FirewallRule) bool {
		return !slices.ContainsFunc(change.going, func(u firewall.Rule) bool { return u.Rule.Port == r.Port && u.Rule.Proto == r.Proto })
	})
	return change, refused
}

// applyFirewall implements api.OpFirewallApply.
func (a *Agent) applyFirewall(ctx context.Context, req api.FirewallApply, p rpc.Progress) (struct{}, error) {
	if req.Remove == nil {
		return struct{}{}, rpc.Invalid("it is missing which rules are to go")
	}
	for _, rules := range [][]api.FirewallRule{req.Rules, req.Remove} {
		if err := checkFirewallRules(rules, api.MaxFirewallRules); err != nil {
			return struct{}{}, err
		}
	}
	if err := checkFirewallRules(req.Kept, 2*api.MaxFirewallRules); err != nil { // it has some of both
		return struct{}{}, err
	}
	present, fixed, err := a.firewallToChange(ctx)
	if err != nil {
		return struct{}{}, err
	}
	limited, err := a.stillLimited(ctx, present, req, fixed)
	if err != nil {
		return struct{}{}, err
	}
	change, refused := planFirewall(present, req, fixed, limited, p)
	change.mine = slices.Clone(req.Rules) // and those that go away
	for _, u := range present.All {
		if u.Own && u.Rule != nil {
			change.mine = append(change.mine, *u.Rule)
		}
	}
	change.part = applyPart(&req)
	// ufw also ends without an error if there was nothing to do for it.
	change.left = func(ctx context.Context) error {
		present, err := a.ufwRules(ctx)
		if err != nil {
			return rpc.Failed("cannot read the rules of the firewall", err)
		}
		markLeft(present, fixed)
		if left, _ := planFirewall(present, req, fixed, limited, func(string) {}); len(left.steps)+len(left.going) > 0 {
			return rpc.Failed("the firewall does not have the rules that it was given", fmt.Errorf("left to do: %+v", left))
		}
		return nil
	}
	change.back = func(ctx context.Context) error { return a.dropNew(ctx, change, p) }
	err = a.onceFirewall(ctx, change, p)
	if err == nil {
		a.sayStillOpen(ctx, req, fixed, p)
	}
	if err == nil && len(refused) > 0 {
		if len(change.steps)+len(change.going) > 0 {
			refused = append(refused, "All other changes were made.")
		}
		err = rpc.Conflict(strings.Join(refused, "\n"))
	}
	return struct{}{}, err
}

// firewallToChange returns the rules and the ports of the server itself.
func (a *Agent) firewallToChange(ctx context.Context) (present firewall.Rules, fixed []api.FixedPort, err error) {
	if ok, err := a.exists(ufwProgram); err != nil {
		return present, nil, err
	} else if !ok {
		return present, nil, rpc.Conflict("the firewall ufw is not installed on this server; \"sudo simple-panel setup\" installs it")
	}
	if fixed, err = a.fixedPorts(ctx); err != nil {
		return present, nil, err
	}
	if present, err = a.ufwRules(ctx); err != nil {
		return present, nil, rpc.Failed("cannot read the rules of the firewall", err)
	}
	markLeft(present, fixed)
	return present, fixed, nil
}

// changeRules makes the steps and then deletes the rest. If an earlier change was cut off or has failed, the files of ufw may have rules
// that the kernel does not have, and the other way round, so all are loaded before. loaded says that this was not necessary or is done.
//
// Without a firewall the kernel cannot be asked. If somebody has turned it off, that is his decision, and everybody gets in. If it could
// not load its rules, one of those that are to go may be the reason. So they go before it is tried again, but for those at a port that
// gets a new rule now.
func (a *Agent) changeRules(ctx context.Context, change firewallChange, earlier bool, p rpc.Progress) (loaded bool, err error) {
	if loaded = !earlier; earlier {
		p("Loading all rules again")
		if err := a.loadFirewall(ctx); err != nil {
			if off, unknown := a.unfinished(firewallReload); unknown != nil || off == "" {
				return false, err
			}
		} else {
			loaded = true
		}
	}
	for _, step := range change.steps {
		p(step.progress)
		if err := a.changeUfw(ctx, step.args...); err != nil {
			return loaded, err
		}
	}
	server, going := a.firewallServer(p), change.going
	if !loaded {
		var alone []firewall.Rule
		alone, going = change.apart()
		if err := server.Remove(ctx, alone, nil); err != nil {
			return false, kernelProblem(err)
		}
		if err := a.loadFirewall(ctx); err != nil {
			return false, err
		}
	}
	if err := server.Remove(ctx, going, change.wanted); err != nil {
		return true, kernelProblem(err)
	}
	return true, kernelProblem(server.Settle(ctx, change.mine))
}

// apart returns the rules that are to go at ports that get no new one, and the others.
func (c firewallChange) apart() (alone, others []firewall.Rule) {
	for _, u := range c.going {
		if slices.ContainsFunc(c.steps, func(step firewallStep) bool {
			return step.adds != nil && u.Covers(api.FirewallRule{Port: step.adds.Port, Proto: step.adds.Proto, From: u.Match.From})
		}) {
			others = append(others, u)
		} else {
			alone = append(alone, u)
		}
	}
	return alone, others
}

// changeUfw runs ufw for a change, but for no deletion.
func (a *Agent) changeUfw(ctx context.Context, args ...string) error {
	if firewall.IsDeletion(args) {
		return rpc.Failed("nothing deletes a rule of the firewall in this way", fmt.Errorf("ufw %q", args))
	}
	if _, err := a.ufw(ctx, args...); err != nil {
		return rpc.Failed("ufw has refused a rule: "+complaint(err), err)
	}
	return nil
}

func (a *Agent) firewallServer(p rpc.Progress) firewall.Server {
	return firewall.Server{
		Run: a.run, Rules: a.ufwRules, Reload: a.reloadFirewall, Say: p,
		About: func(r firewall.Rule) string {
			if r.Own && r.Rule != nil {
				return "Closing port " + firewall.Describe(*r.Rule)
			}
			return "Deleting the rule " + r.Text
		},
		On: func(ctx context.Context) (bool, error) {
			active, _, err := a.firewallMode(ctx)
			return active, err
		},
		Delete: func(ctx context.Context, deletion firewall.Deletion) error {
			if _, err := a.ufw(ctx, deletion.Args()...); err != nil {
				return rpc.Failed("ufw has not deleted a rule: "+complaint(err), err)
			}
			return nil
		},
	}
}

// kernelProblem has the panel show what is wrong with the kernel.
func kernelProblem(err error) error {
	if known := (*rpc.Error)(nil); err == nil || errors.As(err, &known) {
		return err
	}
	if differ := (*firewall.DifferError)(nil); errors.As(err, &differ) {
		return rpc.Failed(differ.Error()+". Restarting the server may help", nil)
	}
	return rpc.Failed("the firewall does not have the rules that it was given", err)
}

func (a *Agent) notInKernel(ctx context.Context, rules []api.FirewallRule) ([]string, error) {
	differ, err := a.firewallServer(func(string) {}).Differ(ctx, rules)
	return differ, kernelProblem(err)
}

// dropNew takes the rules back that a change has added and the kernel has not taken, once it has failed: a rule that is only in the files
// would count as there the next time, and could keep ufw from loading any rule when the server starts. What the kernel has taken stays,
// because the rule from before may be gone already. Only if the firewall does not turn on with them, all of them go.
func (a *Agent) dropNew(ctx context.Context, change firewallChange, p rpc.Progress) error {
	off, err := a.unfinished(firewallReload)
	if err != nil {
		return err
	}
	if off != "" {
		if _, err := a.turnOnAgain(ctx); err == nil {
			off = ""
		}
	}
	present, err := a.ufwRules(ctx)
	if err != nil {
		return err
	}
	var going []firewall.Rule
	for _, u := range present.All {
		if !u.Own || u.Action != "allow" || u.Rule == nil || !slices.ContainsFunc(change.steps, func(step firewallStep) bool { return step.adds != nil && u.Is(*step.adds) }) {
			continue
		}
		if off == "" {
			if differ, err := a.notInKernel(ctx, []api.FirewallRule{*u.Rule}); err != nil {
				return err
			} else if len(differ) == 0 {
				continue
			}
		}
		going = append(going, u)
	}
	if err := a.firewallServer(p).Remove(ctx, going, nil); err != nil || off == "" {
		return err
	}
	_, err = a.turnOnAgain(ctx)
	return err
}

// stillLimited returns the rules that are to be deleted and stay because of a limit, see reach.StillLimited.
func (a *Agent) stillLimited(ctx context.Context, present firewall.Rules, req api.FirewallApply, fixed []api.FixedPort) ([]api.FirewallRule, error) {
	if !slices.ContainsFunc(present.All, func(u firewall.Rule) bool {
		return u.Own && u.Action == "limit" && slices.ContainsFunc(req.Remove, u.Is) && slices.ContainsFunc(req.Kept, u.Is)
	}) {
		return nil, nil
	}
	active, incoming, err := a.firewallMode(ctx)
	if err != nil {
		return nil, err
	}
	state := api.FirewallStatus{Installed: true, Active: active, Incoming: incoming, IPv6: present.IPv6, Rules: present.Entries()}
	for _, f := range fixed {
		state.Fixed = append(state.Fixed, whoGetsIn(present, f))
	}
	return reach.StillLimited(state, req), nil
}

// sayStillOpen tells which ports of deleted rules somebody can still reach whom no rule of the list is for: to delete one was to
// close its port. For the ports of the server itself, planFirewall has said it.
func (a *Agent) sayStillOpen(ctx context.Context, req api.FirewallApply, fixed []api.FixedPort, p rpc.Progress) {
	if len(req.Remove) == 0 {
		return
	}
	present, err := a.ufwRules(ctx)
	if err != nil {
		slog.Warn("cannot read the rules of the firewall", "error", err)
		p("Whether another rule still opens a port that was closed is not known, because the firewall does not show its rules")
		return
	}
	active, incoming, err := a.firewallMode(ctx)
	if err != nil {
		slog.Warn("cannot read the state of the firewall", "error", err)
		p("Whether the firewall is on is not known, and without it every port can be reached")
		return
	}
	entries := present.Entries()
	for _, r := range req.Remove {
		if _, ok := fixedPort(fixed, r); ok {
			continue
		}
		if !active {
			p(fmt.Sprintf("The firewall is off, so port %s/%s can still be reached, whatever the rules say. To turn it on, run on the server: sudo simple-panel setup", r.Port, r.Proto))
			continue
		}
		if _, certain := api.ClosedBy(entries, r); certain {
			continue
		}
		if i := slices.IndexFunc(entries, func(e api.FirewallEntry) bool {
			return e.Opens() && e.Overlaps(r) && !(e.Own && slices.ContainsFunc(req.Rules, e.Is))
		}); i >= 0 {
			p(fmt.Sprintf("Port %s/%s can still be reached, at least by some, because of another rule: %s", r.Port, r.Proto, entries[i].Text))
		}
		if incoming == "allow" {
			p(fmt.Sprintf("The firewall lets in every connection that no rule is about, so port %s/%s can still be reached. To change that, run on the server: sudo simple-panel setup", r.Port, r.Proto))
		}
	}
}

// firewallMode reports whether the firewall is on, and what it does with incoming connections that
// no rule is about: see api.FirewallStatus. An answer that is neither on nor off is an error: nobody asks the
// kernel about a firewall that is off.
func (a *Agent) firewallMode(ctx context.Context) (active bool, incoming string, err error) {
	state, err := a.ufw(ctx, "status", "verbose")
	if err != nil {
		return false, "", rpc.Failed("cannot read the state of the firewall", err)
	}
	known := false
	for line := range strings.Lines(state) {
		line = strings.TrimSpace(line)
		active = active || line == "Status: active"
		known = known || active || line == "Status: inactive"
		if policies, ok := strings.CutPrefix(line, "Default: "); ok {
			incoming, _, _ = strings.Cut(policies, " (incoming)")
		}
	}
	if !known {
		return false, "", rpc.Failed("ufw does not say whether the firewall is on", fmt.Errorf("its answer: %q", state))
	}
	return active, incoming, nil
}

// firewallStatus implements api.OpFirewallStatus.
func (a *Agent) firewallStatus(ctx context.Context, _ struct{}, _ rpc.Progress) (api.FirewallStatus, error) {
	var status api.FirewallStatus
	var err error
	if status.Installed, err = a.exists(ufwProgram); err != nil || !status.Installed {
		return status, err
	}
	if status.Active, status.Incoming, err = a.firewallMode(ctx); err != nil {
		return status, err
	}
	rules, err := a.ufwRules(ctx)
	if err != nil {
		return status, rpc.Failed("cannot read the rules of the firewall", err)
	}
	if status.Fixed, err = a.fixedPorts(ctx); err != nil {
		return status, err
	}
	markLeft(rules, status.Fixed)
	status.IPv6 = rules.IPv6
	for i, f := range status.Fixed {
		f = whoGetsIn(rules, f)
		if f.Purpose == sshPurpose && f.Only != "" {
			// It is only about the advice, and the setup says itself what is wrong.
			if f.Alone, err = a.sshAlone(ctx); err != nil {
				slog.Warn("cannot tell whether the setup leaves the SSH server alone", "error", err)
			}
		}
		status.Fixed[i] = f
	}
	others, ssh := divideRules(rules, status.Fixed)
	status.Rules, status.SSH = entriesOf(others), entriesOf(ssh)
	if status.Unfinished, err = a.isFirewallCut(); err != nil {
		return status, err
	}
	status.Services, err = a.services()
	return status, err
}

// divideRules returns the rules as the status has them. It leaves out those of the setup for the websites, because Fixed says what
// there is to say about these. ssh are those that are about SSH alone, whoever has made them, and others has these as well if
// somebody else has.
func divideRules(rules firewall.Rules, fixed []api.FixedPort) (others, ssh []firewall.Rule) {
	ports := reach.SSHPorts(api.FirewallStatus{Fixed: fixed})
	for _, r := range rules.All {
		managed := false
		if strings.HasPrefix(r.Comment, setupTag) && r.Rule != nil {
			_, managed = fixedPort(fixed, *r.Rule)
		}
		if !managed {
			others = append(others, r)
		}
		if managed && r.Setup || reach.OnlySSH(r.FirewallEntry, ports) {
			ssh = append(ssh, r)
		}
	}
	return others, ssh
}

func entriesOf(rules []firewall.Rule) (entries []api.FirewallEntry) {
	for _, r := range rules {
		entries = append(entries, r.FirewallEntry)
	}
	return entries
}

// accessTo returns the rules about a port of the server, as the setup judges them.
func accessTo(rules firewall.Rules, f api.FixedPort) firewall.Access {
	if port, err := strconv.Atoi(f.Port); err == nil && f.Purpose == sshPurpose {
		return rules.SSH(port)
	}
	return rules.Web(f.Port + "/" + f.Proto)
}

// whoGetsIn fills in what the rules say about a port of the server.
func whoGetsIn(rules firewall.Rules, f api.FixedPort) api.FixedPort {
	port := f.Port + "/" + f.Proto
	access := accessTo(rules, f)
	all, some := access.WhoGetsIn()
	if f.Purpose == sshPurpose && !all && !some {
		// The setup does not trust the name of an application. Its ports are in the files of
		// ufw, and they tell who gets in now.
		exact := rules.Web(port)
		if all, _ = exact.WhoGetsIn(); all {
			access = exact
		}
	}
	if f.Open = all; f.Open {
		f.Unclear = access.MayClose()
		return f
	}
	what := map[string]string{sshPurpose: sshPurpose, "Websites and the panel": "the websites and the panel"}[f.Purpose]
	if f.Limited = access.Limit(cmp.Or(what, "the websites"), port); f.Limited == "" && port == "443/udp" {
		// The setup leaves that as it is as well, see firewall.Rules.Has.
		f.Limited = rules.Web("443/tcp").Limit("the websites", "443/tcp")
	}
	if f.Limited != "" {
		return f
	}
	state := rules.Port(port)
	f.Closed = state.Closing
	var open []string
	for _, ipv6 := range []bool{false, true} {
		kind := api.AddressKind(ipv6)
		if rules.IPv6 && access.Closing(ipv6) == "" && !slices.Contains(state.Missing, firewall.Everybody(kind)) {
			open = append(open, kind)
		}
	}
	if len(open) == 1 {
		f.Only = open[0]
	}
	return f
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
