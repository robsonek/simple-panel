package firewall

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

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
