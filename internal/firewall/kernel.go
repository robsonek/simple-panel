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

// Agrees reports whether the kernel has a rule of the panel exactly if the files, whose
// rules are present, have it.
func (k Kernel) Agrees(present Rules, r api.FirewallRule) bool {
	for _, ipv6 := range r.Families() {
		if ipv6 && !present.IPv6 {
			continue
		}
		inFiles, maybe := false, false
		for _, e := range present.All {
			switch here := e.In(ipv6) > 0; {
			case !e.Opens():
			case here && e.Is(r):
				inFiles = true
			case e.IPv4 == 0 && e.IPv6 == 0, here && (e.Match == nil || e.Covers(r)):
				maybe = true // it can look the same in the kernel, such as "allow 22" for 22/tcp
			}
		}
		if inKernel := kernelHas(k.rules[api.AddressKind(ipv6)], r); inFiles && !inKernel || inKernel && !inFiles && !maybe {
			return false
		}
	}
	return true
}

// kernelHas reports whether rules, as "iptables -S" prints them, have one that lets in
// exactly those that r is about.
func kernelHas(rules string, r api.FirewallRule) bool {
	for line := range strings.Lines(rules) {
		words := strings.Fields(line)
		after := func(option string) string {
			if i := slices.Index(words, option); i >= 0 && i+1 < len(words) {
				return words[i+1]
			}
			return ""
		}
		if !kernelAccepts.MatchString(strings.TrimSpace(line)) || after("-p") != r.Proto || after("--dport") != r.Port.String() || after("-d")+after("-i")+after("--sport") != "" {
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

// hasPort reports whether a list such as "80,443,3000:3010" has a port.
func hasPort(ports string, port int) bool {
	for part := range strings.SplitSeq(ports, ",") {
		first, last, isRange := strings.Cut(part, ":")
		if !isRange {
			last = first
		}
		a, errFirst := strconv.Atoi(first)
		b, errLast := strconv.Atoi(last)
		if errFirst == nil && errLast == nil && a <= port && port <= b {
			return true
		}
	}
	return false
}
