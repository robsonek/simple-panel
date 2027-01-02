// Package firewalltest stands for ufw 0.36.2 and for the kernel below it. It knows nothing of how the program reads or makes rules.
package firewalltest

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Ufw has the rules in its files and those in the kernel, which can differ.
type Ufw struct {
	On      bool   // the kernel filters
	Enabled bool   // ufw turns that on when the system starts
	Policy  string // of its settings, for whatever no rule is about: "DROP", "REJECT" or "ACCEPT"
	NoIPv6  bool   // IPV6=no in its settings

	Refuses string // the kernel does not take a rule with this in it, as String prints it
	Keeps   string // and does not give one back

	// Disturb is called before each change, with its arguments. An error ends ufw, and nothing has changed.
	Disturb func(args []string) error
	// Halfway ends each change of a rule once it is in the files.
	Halfway bool

	files, kernel [2][]string // for IPv4 and IPv6, such as "allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in comment=6d79"
	applied       string      // the policy of the kernel
	taken         []string    // what the kernel has had, without comments
}

// New is a firewall with rules, given as somebody gives them to ufw, without "ufw". It is on.
func New(rules ...string) *Ufw {
	u := &Ufw{Policy: "DROP"}
	for _, rule := range rules {
		u.Do(rule)
	}
	u.Enabled = true
	u.Load()
	return u
}

// Do has somebody run ufw with these arguments.
func (u *Ufw) Do(rule string) {
	var args []string
	for _, word := range words.FindAllString(rule, -1) {
		args = append(args, strings.Trim(word, "'"))
	}
	disturb, halfway := u.Disturb, u.Halfway
	u.Disturb, u.Halfway = nil, false
	if _, err := u.Run(args); err != nil && !(u.NoIPv6 && strings.Contains(rule, "::")) {
		panic(rule + ": " + err.Error())
	}
	u.Disturb, u.Halfway = disturb, halfway
}

var words = regexp.MustCompile(`'[^']*'|\S+`)

// Load gives the kernel what the files have, if it takes that, and turns the firewall on.
func (u *Ufw) Load() bool {
	u.On = false
	for _, rules := range u.files {
		if slices.ContainsFunc(rules, u.isRefused) {
			return false
		}
	}
	u.kernel = [2][]string{slices.Clone(u.files[0]), slices.Clone(u.files[1])}
	u.On, u.applied = true, u.Policy
	u.take()
	return true
}

func (u *Ufw) take() {
	for _, r := range slices.Concat(u.kernel[0], u.kernel[1]) {
		if r = withoutComment(r); !slices.Contains(u.taken, r) {
			u.taken = append(u.taken, r)
		}
	}
}

// isRefused reports whether the kernel refuses a rule. One that it has had before it takes again.
func (u *Ufw) isRefused(tuple string) bool {
	return u.Refuses != "" && strings.Contains(plain(tuple), u.Refuses) && !slices.Contains(u.taken, withoutComment(tuple))
}

// Run is ufw.
func (u *Ufw) Run(args []string) (stdout string, err error) {
	line := strings.Join(args, " ")
	if line == "status" || line == "status verbose" {
		if !u.On {
			return "Status: inactive\n", nil
		}
		return "Status: active\n\nTo                         Action      From\n", nil
	}
	if u.Disturb != nil {
		if err := u.Disturb(args); err != nil {
			return "", err
		}
	}
	switch line {
	case "--force enable":
		if u.Enabled = true; !u.On && !u.Load() { // it does not load them again if the kernel has some
			u.Enabled = false
			return "", errors.New("ERROR: problem running ufw-init")
		}
		return "", nil
	case "--force disable", "disable":
		u.On, u.Enabled = false, false
		return "", nil
	case "default deny incoming", "default allow incoming": // it stops the firewall and starts it again, if it is to be on
		if u.Policy = map[string]string{"deny": "DROP", "allow": "ACCEPT"}[args[1]]; !u.Enabled {
			return "", nil
		}
		if u.On = false; !u.Halfway && !u.Load() {
			return "", errors.New("ERROR: problem running ufw-init")
		}
		return "", nil
	}
	return "", u.change(args)
}

func (u *Ufw) change(args []string) error {
	remove, first := args[0] == "delete", args[0] == "prepend"
	if remove || first {
		args = args[1:]
	}
	rule, families, err := tupleOf(args)
	if err != nil {
		return err
	}
	found := false
	for i := range u.files {
		if !strings.Contains(families, []string{"4", "6"}[i]) || i == 1 && u.NoIPv6 {
			continue
		}
		rule := strings.ReplaceAll(rule, "ANY", []string{"0.0.0.0/0", "::/0"}[i])
		at := slices.IndexFunc(u.files[i], func(there string) bool {
			if remove {
				return withoutComment(there) == withoutComment(rule)
			}
			return about(there) == about(rule)
		})
		replaced := ""
		switch {
		case remove && at < 0:
			continue
		case remove:
			replaced, u.files[i] = u.files[i][at], slices.Delete(slices.Clone(u.files[i]), at, at+1)
		case at >= 0 && u.files[i][at] == rule: // "Skipping adding existing rule"
			found = true
			continue
		case at >= 0:
			replaced, u.files[i] = u.files[i][at], slices.Clone(u.files[i])
			u.files[i][at] = rule
		case first:
			u.files[i] = slices.Insert(slices.Clone(u.files[i]), 0, rule)
		default:
			u.files[i] = append(slices.Clone(u.files[i]), rule)
		}
		if found = true; !u.Enabled || u.Halfway {
			continue
		}
		if !u.On {
			return errors.New("ERROR: problem running")
		}
		// A new one is only added. If one goes, or another one takes its place, the kernel gets all from the files again.
		kernel := slices.Clone(u.kernel[i])
		if replaced != "" && slices.ContainsFunc(u.files[i], u.isRefused) {
			return errors.New("ERROR: problem running iptables") // it takes all of them or keeps what it has
		} else if replaced != "" {
			kernel = slices.Clone(u.files[i])
		} else if at = slices.Index(u.files[i], rule); at == 0 {
			kernel = slices.Insert(kernel, 0, rule)
		} else {
			kernel = append(kernel, rule)
		}
		kernel = slices.DeleteFunc(kernel, u.isRefused)
		if replaced != "" && u.Keeps != "" && strings.Contains(plain(replaced), u.Keeps) {
			kernel = append(kernel, replaced)
		}
		u.kernel[i] = kernel
		u.take()
	}
	if !remove && u.NoIPv6 && families == "6" {
		return errors.New("ERROR: IPv6 support not enabled")
	}
	if !found {
		return errors.New("ERROR: Could not delete non-existent rule")
	}
	return nil
}

// ForgetPolicy has the kernel let in whatever no rule is about, although the files say something else.
func (u *Ufw) ForgetPolicy() { u.applied = "ACCEPT" }

// Forget has the kernel lose the rules with some text in them, as String prints them.
func (u *Ufw) Forget(text string) {
	for i := range u.kernel {
		u.kernel[i] = slices.DeleteFunc(slices.Clone(u.kernel[i]), func(r string) bool { return strings.Contains(plain(r), text) })
	}
}

// Without the comment, and about what connections a rule is: ufw has only one about the same ones.
func withoutComment(tuple string) string { text, _, _ := strings.Cut(tuple, " comment="); return text }

func about(tuple string) string { _, about, _ := strings.Cut(withoutComment(tuple), " "); return about }

// plain is a tuple with its comment for people.
func plain(tuple string) string {
	text, comment, ok := strings.Cut(tuple, " comment=")
	if !ok {
		return text
	}
	note, _ := hex.DecodeString(comment)
	return text + " # " + string(note)
}

// Has returns the rules in the files, those for IPv4 first.
func (u *Ufw) Has() (rules []string) {
	for _, r := range slices.Concat(u.files[0], u.files[1]) {
		rules = append(rules, plain(r))
	}
	return rules
}

// Agrees reports whether the kernel has what the files have, or is off.
func (u *Ufw) Agrees() bool {
	same := func(a, b string) bool { return withoutComment(a) == withoutComment(b) } // the kernel has no comments
	return !u.On || slices.EqualFunc(u.files[0], u.kernel[0], same) && slices.EqualFunc(u.files[1], u.kernel[1], same) && (u.applied == "ACCEPT") == (u.Policy == "ACCEPT")
}

// tupleOf is what the files of ufw have for a rule, with ANY for every address, and for which kinds of addresses it is.
func tupleOf(args []string) (tuple, families string, err error) {
	comment := ""
	if i := slices.Index(args, "comment"); i >= 0 {
		args, comment = args[:i], " comment="+hex.EncodeToString([]byte(args[i+1]))
	}
	action, direction, proto, families := args[0], "in", "any", "46"
	if action == "route" {
		action, args = "route:"+args[1], args[1:]
	}
	if !slices.Contains([]string{"allow", "limit", "deny", "reject", "route:allow", "route:deny"}, action) {
		return "", "", fmt.Errorf("ERROR: Invalid syntax: %q", args)
	}
	ends := map[string]*[3]string{"from": {"ANY", "any", "-"}, "to": {"ANY", "any", "-"}}
	at := ends["to"]
	for i := 1; i < len(args); i++ {
		next := ""
		if i+1 < len(args) {
			next = args[i+1]
		}
		switch word := args[i]; word {
		case "in", "out":
			if direction = word; next == "on" {
				direction += "_" + args[i+2]
				i += 2
			}
			continue
		case "log", "log-all":
			action += "_" + word
			continue
		case "from", "to":
			if at = ends[word]; next != "any" {
				at[0] = next
				families = map[bool]string{true: "6", false: "4"}[strings.Contains(next, ":")]
			}
		case "port":
			at[1] = next
		case "app":
			at[1], at[2] = application(next)
			proto = "tcp"
		case "proto":
			proto = next
		default: // the short form
			port, protocol, _ := strings.Cut(word, "/")
			if strings.Trim(port, "0123456789,:") != "" {
				ends["to"][1], ends["to"][2] = application(word)
				proto = "tcp"
			} else if ends["to"][1] = port; protocol != "" {
				proto = protocol
			}
			continue
		}
		i++
	}
	to, from := ends["to"], ends["from"]
	tuple = strings.Join([]string{action, proto, to[1], to[0], from[1], from[0]}, " ")
	if to[2] != "-" || from[2] != "-" {
		tuple += " " + to[2] + " " + from[2]
	}
	return tuple + " " + direction + comment, families, nil
}

// application returns the ports of a profile, which are for TCP, and how the files write its name.
func application(name string) (port, written string) {
	written = strings.ReplaceAll(name, " ", "%20")
	if name == "Nginx Full" {
		return "80,443", written
	}
	return "22", written
}

// Write puts the files of ufw below a directory that stands for /.
func (u *Ufw) Write(t *testing.T, root string) {
	t.Helper()
	put := func(path, content string) {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	yes := func(is bool) string { return map[bool]string{true: "yes", false: "no"}[is] }
	put("/etc/default/ufw", "# settings\nIPV6="+yes(!u.NoIPv6)+"\nDEFAULT_INPUT_POLICY=\""+u.Policy+"\"\nDEFAULT_OUTPUT_POLICY=\"ACCEPT\"\n")
	put("/etc/ufw/ufw.conf", "ENABLED="+yes(u.Enabled)+"\n")
	put("/proc/sys/net/ipv6/on", "") // the kernel knows IPv6
	for i, path := range []string{"/etc/ufw/user.rules", "/etc/ufw/user6.rules"} {
		text := "*filter\n:ufw-user-input - [0:0]\n### RULES ###\n"
		for _, r := range u.files[i] {
			text += "\n### tuple ### " + r + "\n-A ufw-user-input ...\n"
		}
		put(path, text+"\n### END RULES ###\nCOMMIT\n")
	}
}

// NoChain is what iptables complains of, with the exit code 1, if the kernel does not have a chain. It has none of ufw while that is off.
const NoChain = "iptables: No chain/target/match by that name.\n"

// HasChain reports whether the kernel has a chain.
func (u *Ufw) HasChain(name string) bool { return u.On || name == "INPUT" }

// Iptables is what "iptables -S CHAIN" prints, or ip6tables.
func (u *Ufw) Iptables(ipv6 bool, of string) string {
	if of == "INPUT" {
		return "-P INPUT " + strings.Replace(u.applied, "REJECT", "DROP", 1) + "\n-A INPUT -j ufw-before-input\n"
	}
	i, chain, any, one := 0, "ufw-user-input", "0.0.0.0/0", "/32"
	if ipv6 {
		i, chain, any, one = 1, "ufw6-user-input", "::/0", "/128"
	}
	b := "-N " + chain + "\n"
	for _, tuple := range u.kernel[i] {
		f := strings.Fields(withoutComment(tuple))
		direction, network, _ := strings.Cut(f[len(f)-1], "_")
		if direction == "out" || strings.HasPrefix(f[0], "route:") {
			continue
		}
		action, log, _ := strings.Cut(f[0], "_")
		line := "-A " + chain
		for option, address := range map[string]string{" -s ": f[5], " -d ": f[3]} {
			if address == any {
				continue
			}
			if !strings.Contains(address, "/") { // it always prints the length
				address += one
			}
			line += option + address
		}
		if network != "" {
			line += " -i " + network
		}
		protos := []string{f[1]}
		if f[1] == "any" && f[2]+f[4] != "anyany" {
			protos = []string{"tcp", "udp"}
		}
		for _, proto := range protos {
			line := line
			if proto != "any" {
				line += " -p " + proto
			}
			for option, port := range map[string]string{"--dport": f[2], "--sport": f[4]} {
				if strings.ContainsAny(port, ",:") {
					line += " -m multiport " + option + "s " + port
				} else if port != "any" {
					line += " -m " + proto + " " + option + " " + port
				}
			}
			if log != "" {
				b += line + " -j ufw-user-logging-input\n"
			}
			if action == "limit" {
				b += line + " -m conntrack --ctstate NEW -m recent --set --name DEFAULT --mask 255.255.255.255 --rsource\n"
				b += line + " -m conntrack --ctstate NEW -m recent --update --seconds 30 --hitcount 6 --name DEFAULT --mask 255.255.255.255 --rsource -j ufw-user-limit\n"
			}
			b += line + " -j " + map[string]string{"allow": "ACCEPT", "limit": strings.TrimSuffix(chain, "input") + "limit-accept", "deny": "DROP", "reject": "REJECT --reject-with icmp-port-unreachable"}[action] + "\n"
		}
	}
	return b
}

// LetsIn reports whether the kernel lets in somebody over an interface that no rule names.
func (u *Ufw) LetsIn(from string, port int, proto string) bool {
	return u.Connects(from, "eth9", port, proto)
}

// Connects is the kernel: the first rule that is about a connection counts, and the policy if none is.
func (u *Ufw) Connects(from, on string, port int, proto string) bool {
	if !u.On {
		return true
	}
	client := netip.MustParseAddr(from)
	i := 0
	if client.Is6() {
		if i = 1; u.NoIPv6 {
			return false
		}
	}
	for _, tuple := range u.kernel[i] {
		f := strings.Fields(withoutComment(tuple))
		direction, network, _ := strings.Cut(f[len(f)-1], "_")
		if direction == "out" || strings.HasPrefix(f[0], "route:") || network != "" && network != on || f[1] != "any" && f[1] != proto || f[4] != "any" {
			continue
		}
		if !isIn(f[5], client) || f[3] != "0.0.0.0/0" && f[3] != "::/0" || f[2] != "any" && !hasPort(f[2], port) {
			continue
		}
		return strings.HasPrefix(f[0], "allow") || strings.HasPrefix(f[0], "limit")
	}
	return u.applied == "ACCEPT"
}

func isIn(text string, client netip.Addr) bool {
	if network, err := netip.ParsePrefix(text); err == nil {
		return network.Contains(client)
	}
	address, err := netip.ParseAddr(text)
	return err == nil && address == client
}

func hasPort(list string, port int) bool {
	for part := range strings.SplitSeq(list, ",") {
		first, last, isRange := strings.Cut(part, ":")
		if !isRange {
			last = first
		}
		a, _ := strconv.Atoi(first)
		b, _ := strconv.Atoi(last)
		if a <= port && port <= b {
			return true
		}
	}
	return false
}
