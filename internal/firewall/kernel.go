package firewall

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Kernel are the rules of ufw that the kernel really has. ufw writes a rule to its files
// first, and it also ends without an error if the kernel then refuses it.
type Kernel struct{ rules map[string]string } // by the kind of address, as "iptables -S" prints them

// ReadKernel asks the kernel. ipv6 is Stored.IPv6.
func ReadKernel(ctx context.Context, r sysrun.Runner, ipv6 bool) (Kernel, error) {
	k := Kernel{map[string]string{}}
	for kind, args := range map[string][]string{"IPv4": {"/usr/sbin/iptables", "ufw-user-input"}, "IPv6": {"/usr/sbin/ip6tables", "ufw6-user-input"}} {
		if kind == "IPv6" && !ipv6 {
			continue
		}
		res, err := r.Run(ctx, sysrun.Cmd{Path: args[0], Args: []string{"-S", args[1]}})
		if err != nil {
			return k, fmt.Errorf("%w: %s", err, strings.TrimSpace(res.Stderr))
		}
		k.rules[kind] = res.Stdout
	}
	return k, nil
}

// Closed says for which kinds of addresses a port that is open for everybody in the files
// is closed in the kernel.
func (k Kernel) Closed(port int, proto string) (closed []string) {
	for _, kind := range []string{"IPv4", "IPv6"} {
		if rules, ok := k.rules[kind]; ok && !kernelOpens(rules, port, proto, true) {
			closed = append(closed, fmt.Sprintf("port %d/%s is open in the files of the firewall and closed in the kernel for %s; run: ufw reload", port, proto, kind))
		}
	}
	return closed
}

// OpenForSome reports whether anybody at all gets in at a port.
func (k Kernel) OpenForSome(port int, proto string) bool {
	for _, rules := range k.rules {
		if kernelOpens(rules, port, proto, false) {
			return true
		}
	}
	return false
}

// Differs returns those of the rules, such as "3000/tcp for 192.0.2.7", about which the kernel and the files, whose rules are present,
// do not agree. The agent and the setup both ask this before they delete another rule.
func (k Kernel) Differs(present Rules, rules []api.FirewallRule) (differ []string) {
	for _, r := range rules {
		if name := Describe(r); !k.agrees(present, r) && !slices.Contains(differ, name) {
			differ = append(differ, name)
		}
	}
	return differ
}

// line is what a rule says about connections to this server, by the files of ufw or in the kernel. Whatever it does not name is "".
type line struct{ action, proto, port, to, fromPort, from, network string }

// linesOf returns what ufw makes in the kernel of a rule in its files, such as "allow_log tcp 22 0.0.0.0/0 any 192.0.2.7 in_eth0": two if it
// has a port and no protocol. odd is true if nobody has seen how the kernel prints such a rule: for an address or a port of this server's
// side or the sender's, or another protocol. None of these is one of the panel.
func linesOf(tuple string) (lines []line, odd bool) {
	tuple, _, _ = strings.Cut(tuple, " comment=")
	f := strings.Fields(tuple)
	if len(f) != 7 && len(f) != 9 {
		return nil, true
	}
	named := func(text string) string {
		if text == "any" || text == "0.0.0.0/0" || text == "::/0" {
			return ""
		}
		return text
	}
	address := func(text string) string {
		if text = named(text); text == "" {
			return ""
		}
		network, err := parseNetwork(text)
		if err != nil {
			odd = true
			return text
		}
		return network.Masked().String()
	}
	action, _, _ := strings.Cut(f[0], "_")
	_, network, _ := strings.Cut(f[len(f)-1], "_")
	l := line{action, named(f[1]), named(f[2]), address(f[3]), named(f[4]), address(f[5]), network}
	odd = odd || l.to+l.fromPort != "" || l.proto != "" && l.proto != "tcp" && l.proto != "udp"
	if l.proto == "" && l.port+l.fromPort != "" {
		udp := l
		l.proto, udp.proto = "tcp", "udp"
		return []line{l, udp}, odd
	}
	return []line{l}, odd
}

// kernelLines reads what "iptables -S" prints. A rule for the log, or for how often somebody connects, decides nothing.
func kernelLines(rules string) (lines []line) {
	for text := range strings.Lines(rules) {
		words := strings.Fields(text)
		after := func(options ...string) string {
			for i, word := range words[:max(len(words)-1, 0)] {
				if slices.Contains(options, word) {
					return words[i+1]
				}
			}
			return ""
		}
		address := func(option string) string {
			network, err := netip.ParsePrefix(after(option))
			if err != nil {
				return after(option)
			}
			return network.String()
		}
		l := line{"", after("-p"), after("--dport", "--dports"), address("-d"), after("--sport", "--sports"), address("-s"), after("-i")}
		switch target := after("-j"); target {
		case "ACCEPT":
			l.action = "allow"
		case "ufw-user-limit-accept", "ufw6-user-limit-accept":
			l.action = "limit"
		case "DROP":
			l.action = "deny"
		case "REJECT":
			l.action = "reject"
		default:
			continue
		}
		lines = append(lines, l)
	}
	return lines
}

// LacksAt returns those of the rules in the files that can be about connections to some ports and that the kernel does not have, whether
// they let somebody in or keep somebody out, and whatever they are about besides. Apart from them it returns the odd ones, see linesOf:
// with these it can also be that the kernel prints them in another way. except are rules that do not matter.
func (k Kernel) LacksAt(present Rules, ports []api.FirewallRule, except []Rule) (lacks, odd []string) {
	for _, r := range present.All {
		if !r.mayBeAbout(ports) || slices.ContainsFunc(except, r.isThe) {
			continue
		}
		missing, strange := false, r.IPv4 == 0 && r.IPv6 == 0 // no file has it, so nobody can tell
		for i, place := range []int{r.IPv4, r.IPv6} {
			if place == 0 || i == 1 && !present.IPv6 {
				continue
			}
			if place > len(present.stored.tuples[i]) {
				strange = true
				continue
			}
			wanted, isOdd := linesOf(present.stored.tuples[i][place-1])
			there := kernelLines(k.rules[api.AddressKind(i == 1)])
			if slices.ContainsFunc(wanted, func(l line) bool { return !slices.Contains(there, l) }) {
				missing, strange = true, strange || isOdd
			}
		}
		switch {
		case strange:
			odd = append(odd, r.Text)
		case missing:
			lacks = append(lacks, r.Text)
		}
	}
	return lacks, odd
}

// Describe returns, for example, "3000/tcp for everybody".
func Describe(r api.FirewallRule) string {
	who := "everybody"
	if r.From != nil {
		who = Address(*r.From)
	}
	return r.Port.String() + "/" + r.Proto + " for " + who
}

// Address writes a network as ufw does: a single address without its length.
func Address(network netip.Prefix) string {
	if network.IsSingleIP() {
		return network.Addr().String()
	}
	return network.String()
}

// agrees reports whether the kernel lets in those that a rule is about exactly if the files do.
func (k Kernel) agrees(present Rules, r api.FirewallRule) bool {
	for _, ipv6 := range r.Families() {
		if ipv6 && !present.IPv6 {
			continue
		}
		inFiles, among, maybe := false, false, false
		for _, e := range present.All {
			switch here := e.In(ipv6) > 0; {
			case !e.Opens():
			case here && e.Is(r):
				inFiles = true
			case here && e.Covers(r) && len(e.Match.Ports) > 0 && sameSender(e.Match.From, r.From):
				among = true // a rule for an application, or for this port and others
			case e.IPv4 == 0 && e.IPv6 == 0, here && (e.Match == nil || e.Covers(r)):
				maybe = true // it can look the same in the kernel
			}
		}
		rules := k.rules[api.AddressKind(ipv6)]
		switch {
		case inFiles && !kernelHas(rules, r, false), !inFiles && among && !kernelHas(rules, r, true):
			return false
		case !inFiles && !among && !maybe && kernelHas(rules, r, true):
			return false
		}
	}
	return true
}

func sameSender(a, b *netip.Prefix) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// kernelHas reports whether rules, as "iptables -S" prints them, have one that lets in
// exactly those that r is about, or with more them at other ports as well.
func kernelHas(rules string, r api.FirewallRule, more bool) bool {
	number, _ := strconv.Atoi(r.Port.String()) // it is one
	for line := range strings.Lines(rules) {
		words := strings.Fields(line)
		after := func(option string) string {
			if i := slices.Index(words, option); i >= 0 && i+1 < len(words) {
				return words[i+1]
			}
			return ""
		}
		if ports := kernelPorts.FindStringSubmatch(line); ports == nil || ports[1] != r.Port.String() && !(more && hasPort(ports[1], number)) {
			continue
		}
		if !kernelAccepts.MatchString(strings.TrimSpace(line)) || after("-p") != r.Proto || after("-d")+after("-i")+after("--sport") != "" {
			continue
		}
		from, err := netip.ParsePrefix(after("-s"))
		if r.From == nil && after("-s") == "" || r.From != nil && err == nil && from == *r.From {
			return true
		}
	}
	return false
}

var (
	kernelAccepts = regexp.MustCompile(` -j (ACCEPT|ufw6?-user-limit-accept)$`)
	kernelProto   = regexp.MustCompile(` -p (\w+)`)
	kernelPorts   = regexp.MustCompile(` --dports? ([\d,:]+)`)
	kernelSome    = regexp.MustCompile(` -(s|d|i) | --sports? `)
)

// kernelOpens reports whether rules, as "iptables -S" prints them, let people in at a port:
// everybody, or at least some.
func kernelOpens(rules string, port int, proto string, everybody bool) bool {
	for line := range strings.Lines(rules) {
		line = strings.TrimSpace(line)
		if !kernelAccepts.MatchString(line) || everybody && kernelSome.MatchString(line) {
			continue
		}
		if m := kernelProto.FindStringSubmatch(line); m != nil && m[1] != proto {
			continue
		}
		if m := kernelPorts.FindStringSubmatch(line); m == nil || hasPort(m[1], port) {
			return true
		}
	}
	return false
}
