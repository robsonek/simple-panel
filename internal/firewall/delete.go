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
	var about []string
	for _, name := range e.Rules {
		if !strings.HasPrefix(name, "ufw ") {
			name = "port " + name
		}
		about = append(about, name)
	}
	return "the kernel does not have what the files of the firewall say about " + strings.Join(about, ", ")
}

// Differ says where the kernel and the files do not agree about the ports of these rules: about the rules themselves, whether they are to be
// there or not, and about each other rule in the files by which somebody gets in there or is kept out, also one that names no port. If the
// firewall is off, the kernel has none, and everybody gets in.
func (s Server) Differ(ctx context.Context, rules []api.FirewallRule) ([]string, error) {
	differ, _, err := s.differ(ctx, rules, nil, nil)
	return differ, err
}

// differ is Differ for these rules, and besides for all others at some ports but for those that are about to go. odd are rules of which
// nobody can tell, see Kernel.LacksAt.
func (s Server) differ(ctx context.Context, rules, ports []api.FirewallRule, going []Rule) (differ, odd []string, err error) {
	if len(rules)+len(ports) == 0 {
		return nil, nil, nil
	}
	if on, err := s.On(ctx); err != nil || !on {
		return nil, nil, err
	}
	present, err := s.Rules(ctx)
	if err != nil {
		return nil, nil, err
	}
	kernel, err := ReadKernel(ctx, s.Run, present.IPv6)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the rules of the firewall in the kernel: %w", err)
	}
	differ = kernel.Differs(present, rules)
	lacks, odd := kernel.LacksAt(present, slices.Concat(rules, ports), slices.DeleteFunc(slices.Clone(present.All), func(r Rule) bool {
		return !slices.ContainsFunc(going, r.isThe) && (r.Rule == nil || !slices.ContainsFunc(rules, r.Is)) // kernel.Differs has told of these
	}))
	return append(differ, lacks...), odd, nil
}

// mayBeAbout reports whether there can be connections to the ports of some rules that this one is about as well, whoever they come from.
func (r Rule) mayBeAbout(rules []api.FirewallRule) bool {
	return slices.ContainsFunc(rules, func(port api.FirewallRule) bool {
		port.From = nil
		return r.Overlaps(port)
	})
}

// Settle makes sure that the kernel has what the files say, see Differ. Only if it does not, all rules are loaded again: for a moment, that
// refuses every new connection. If that does not help, it is a DifferError.
func (s Server) Settle(ctx context.Context, rules []api.FirewallRule) error {
	return s.settle(ctx, rules, nil, nil)
}

func (s Server) settle(ctx context.Context, rules, ports []api.FirewallRule, going []Rule) error {
	differ, _, err := s.differ(ctx, rules, ports, going)
	if err != nil || len(differ) == 0 {
		return err
	}
	s.Say("Loading all rules of the firewall again, because the kernel does not have all of them")
	if err := s.Reload(ctx); err != nil {
		return err
	}
	if differ, _, err = s.differ(ctx, rules, ports, going); err != nil || len(differ) == 0 {
		return err
	}
	return &DifferError{differ}
}

// ErrNotThere means that somebody who is to get in has no rule in the files either.
var ErrNotThere = errors.New("a rule that is to let somebody in is not there")

// Remove deletes rules, and nothing else does. Before the first one it asks the kernel, in every case, whether everybody gets in who is
// to get in afterwards at the ports of these rules: by the rules that stay there, whoever has made them, and by those in wanted, which
// have to be in the files as well. Afterwards it asks whether the kernel has let go of what was deleted.
//
// If nobody can tell of a rule of the owner whether the kernel has it, all are loaded once. That is as certain as it gets: ufw loads all
// rules of its files or none, and he can have such a rule for good.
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
	if _, odd, err := s.differ(ctx, stay, ports, going); err != nil {
		return err
	} else if len(odd) > 0 {
		s.Say("Loading all rules of the firewall again, because it is not certain that the kernel has this one: " + strings.Join(odd, ", "))
		if err := s.Reload(ctx); err != nil {
			return err
		}
	}
	if err := s.settle(ctx, stay, ports, going); err != nil {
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
