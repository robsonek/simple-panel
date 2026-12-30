package firewall

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// ufw writes a rule to its files, tells the kernel, and ends without an error although the kernel has not taken it. So nothing that the
// files say proves that somebody gets in, and to delete the rule that lets him in now can shut him out, with everything in order as far
// as ufw is concerned. That is why rules are only deleted here: TestWhoMayDeleteARuleOfTheFirewall finds whoever does it elsewhere.

// Server is the firewall as the agent or the setup works with it. Both hold the lock for changes.
type Server struct {
	Run    sysrun.Runner
	Rules  func(context.Context) (Rules, error) // in the files
	On     func(context.Context) (bool, error)
	Reload func(context.Context) error // has ufw load all rules again
	Delete func(context.Context, Deletion) error
	Say    func(string)
	About  func(Rule) string // what to say when a rule is deleted
}

// Deletion are the arguments of ufw that delete a rule. Only this package makes one.
type Deletion struct{ args []string }

// Args returns them.
func (d Deletion) Args() []string { return slices.Clone(d.args) }

// IsDeletion reports whether arguments of ufw delete something. Whoever runs ufw for other changes refuses these.
func IsDeletion(args []string) bool {
	return len(args) > 0 && (args[0] == "delete" || args[0] == "reset")
}

// DifferError says that the kernel lacks rules that the files have, or has some that they do not.
type DifferError struct{ Rules []string }

func (e *DifferError) Error() string {
	return "the kernel does not have what the files of the firewall say about port " + strings.Join(e.Rules, ", port ")
}

// Differ returns those of the rules about which the kernel and the files do not agree. If the firewall is off, the kernel has none, and
// everybody gets in.
func (s Server) Differ(ctx context.Context, rules []api.FirewallRule) ([]string, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	if on, err := s.On(ctx); err != nil || !on {
		return nil, err
	}
	present, err := s.Rules(ctx)
	if err != nil {
		return nil, err
	}
	kernel, err := ReadKernel(ctx, s.Run, present.IPv6)
	if err != nil {
		return nil, fmt.Errorf("cannot read the rules of the firewall in the kernel: %w", err)
	}
	return kernel.Differs(present, rules), nil
}

// Settle makes sure that the kernel has what the files say about these rules. Only if it does not, all rules are loaded again: for a
// moment, that refuses every new connection. If that does not help, it is a DifferError.
func (s Server) Settle(ctx context.Context, rules []api.FirewallRule) error {
	differ, err := s.Differ(ctx, rules)
	if err != nil || len(differ) == 0 {
		return err
	}
	s.Say("Loading all rules of the firewall again, because the kernel does not have all of them")
	if err := s.Reload(ctx); err != nil {
		return err
	}
	if differ, err = s.Differ(ctx, rules); err != nil || len(differ) == 0 {
		return err
	}
	return &DifferError{differ}
}

// ErrNotThere means that somebody who is to get in has no rule in the files either.
var ErrNotThere = errors.New("a rule that is to let somebody in is not there")

// Remove deletes rules, and nothing else does. Before the first one it asks the kernel, in every case, whether everybody gets in who is
// to get in afterwards at the ports of these rules: by the rules that stay there, whoever has made them, and by those in wanted, which
// have to be in the files as well. Afterwards it asks whether the kernel has let go of what was deleted.
func (s Server) Remove(ctx context.Context, going []Rule, wanted []api.FirewallRule) error {
	if len(going) == 0 {
		return nil
	}
	present, err := s.Rules(ctx)
	if err != nil {
		return err
	}
	ports := portsOf(going)
	lets := slices.DeleteFunc(slices.Clone(present.All), func(r Rule) bool { return !r.Opens() || slices.ContainsFunc(going, r.isThe) })
	for _, r := range wanted {
		for _, ipv6 := range r.Families() {
			// Somebody can have a rule of his own for the same connections, which stays and decides there.
			closed := slices.ContainsFunc(present.All, func(e Rule) bool { return e.In(ipv6) > 0 && e.Is(r) && !e.Opens() })
			if (!ipv6 || present.IPv6) && !closed && !slices.ContainsFunc(lets, func(e Rule) bool {
				return e.In(ipv6) > 0 && e.Covers(r) && sameSender(e.Match.From, r.From)
			}) {
				return fmt.Errorf("%w: port %s", ErrNotThere, Describe(r))
			}
		}
	}
	stay := slices.Concat(wanted, rulesAt(ports, lets))
	if err := s.Settle(ctx, stay); err != nil {
		return err
	}
	for _, r := range going {
		s.Say(s.About(r))
		if err := s.Delete(ctx, Deletion{append([]string{"delete"}, r.Words()...)}); err != nil {
			return err
		}
	}
	return s.Settle(ctx, slices.Concat(stay, rulesAt(ports, going)))
}

// isThe reports whether both are the same rule in the files, or the same half of one.
func (r Rule) isThe(other Rule) bool {
	return r.Text == other.Text && r.Comment == other.Comment && r.Only == other.Only
}

// portsOf returns the ports that rules name, as rules for everybody.
func portsOf(rules []Rule) (ports []api.FirewallRule) {
	for _, r := range rules {
		if r.Match == nil {
			continue
		}
		protos := []string{r.Match.Proto}
		if r.Match.Proto == "" {
			protos = []string{"tcp", "udp"}
		}
		for _, some := range r.Match.Ports {
			for number := some.First; number <= some.Last; number++ {
				for _, proto := range protos {
					port, err := ident.ParsePort(fmt.Sprint(number))
					if one := (api.FirewallRule{Port: port, Proto: proto}); err == nil && !slices.ContainsFunc(ports, one.Same) {
						ports = append(ports, one)
					}
				}
			}
		}
	}
	return ports
}

// rulesAt returns what rules say about these ports, for each sender. One that names no port, or that the panel cannot read exactly, is
// left out: the kernel cannot be asked about it.
func rulesAt(ports []api.FirewallRule, rules []Rule) (at []api.FirewallRule) {
	for _, port := range ports {
		for _, r := range rules {
			if r.Match == nil || len(r.Match.Ports) == 0 || !r.Opens() {
				continue
			}
			if port.From = r.Match.From; r.Covers(port) && !slices.ContainsFunc(at, port.Same) {
				at = append(at, port)
			}
		}
	}
	return at
}

var ufwWord = regexp.MustCompile(`'[^']*'|\S+`)

// Words returns the arguments of ufw for the rule. If only one half is there, they name its kind of address, or ufw would take the other
// one as well, which can be of somebody else.
func (r Rule) Words() []string {
	var words []string
	for _, word := range ufwWord.FindAllString(r.Text, -1)[1:] {
		words = append(words, strings.Trim(word, "'")) // the name of an application
	}
	if last := len(words) - 1; r.Only != "" { // then it names nobody, as in "allow log 22/tcp"
		what, proto, _ := strings.Cut(words[last], "/")
		words = words[:last]
		if proto != "" {
			words = append(words, "proto", proto)
		}
		kind := "port"
		if strings.Trim(what, "0123456789,:") != "" {
			kind = "app"
		}
		words = append(words, "from", Everybody(r.Only), "to", "any", kind, what)
	}
	if r.Comment != "" {
		words = append(words, "comment", r.Comment)
	}
	return words
}
