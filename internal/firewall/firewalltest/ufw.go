// Package firewalltest stands in for ufw in tests.
package firewalltest

import (
	"cmp"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/firewall"
)

// Ufw does with rules what ufw 0.36.2 does. Internally a rule without an address is two,
// one for IPv4 and one for IPv6, which this keeps as one line.
type Ufw struct {
	Rules []string // as "ufw show added" prints them

	// Halves has the rules of which only one half is left, "4" or "6", by their line or by
	// that without the comment.
	Halves map[string]string

	Six    []string // the rules for IPv6 in their order, if that is not the one of Rules. Change sets it.
	NoIPv6 bool     // IPV6=no in its settings

	// Applications has the ports of applications by their name in a rule. The others have 22.
	Applications map[string]string
}

var word = regexp.MustCompile(`'[^']*'|\S+`)

func split(line string) (text, comment string) {
	text, comment, _ = strings.Cut(strings.TrimSpace(line), " comment ")
	return text, strings.Trim(comment, "'")
}

func join(text, comment string) string {
	if comment == "" {
		return text
	}
	return text + " comment '" + comment + "'"
}

// families returns for which kinds of addresses a line is.
func (u *Ufw) families(line string) string {
	text, _ := split(line)
	_, all := Tuple(text)
	all = cmp.Or(u.Halves[strings.TrimSpace(line)], u.Halves[text], all)
	if u.NoIPv6 {
		all = strings.Trim(all, "6")
	}
	return all
}

// about is a rule without what ufw can change in it: the action and the log.
func about(line string) string {
	text, _ := split(line)
	tuple, _ := Tuple(text)
	_, about, _ := strings.Cut(tuple, " ")
	return about
}

// Change adds or deletes a rule, given as the arguments of ufw. found is false if there
// is no such rule to delete.
func (u *Ufw) Change(args ...string) (found bool) {
	remove := args[0] == "delete"
	if remove {
		args = args[1:]
	}
	what, comment := args, ""
	if i := slices.Index(args, "comment"); i >= 0 {
		what, comment = args[:i], args[i+1]
	}
	families := ""
	i, from := slices.Index(what, "proto"), slices.Index(what, "from")
	if i >= 0 && from == i+2 { // it prints this in another order
		proto, sender, port := what[i+1], what[from+1], what[len(what)-1]
		families = map[string]string{"0.0.0.0/0": "4", "::/0": "6"}[sender]
		if families != "" { // and this like a rule for everybody
			what = append(slices.Clone(what[:i]), port+"/"+proto)
		} else {
			what = append(slices.Clone(what[:i]), "from", sender, "to", "any", "port", port, "proto", proto)
		}
	}
	if from >= 0 && i < 0 { // the same without a protocol: "from ::/0 to any app OpenSSH"
		if all := map[string]string{"0.0.0.0/0": "4", "::/0": "6"}[what[from+1]]; all != "" {
			families, what = all, append(slices.Clone(what[:from]), what[len(what)-1])
		}
	}
	text := "ufw " + strings.Join(what, " ")
	line := join(text, comment)
	_, whole := Tuple(text)
	if families = cmp.Or(families, whole); u.NoIPv6 {
		families = strings.Trim(families, "6")
	}
	// It has a list for each kind of address, with an order of its own.
	four := slices.DeleteFunc(slices.Clone(u.Rules), func(r string) bool { return u.families(r) == "6" })
	six := u.sixth()
	change := func(list []string) []string {
		i := slices.IndexFunc(list, func(r string) bool {
			old, note := split(r)
			return about(r) == about(line) && (!remove || old == text && (comment == "" || note == comment))
		})
		switch {
		case i < 0 && remove:
			return list
		case i < 0:
			return append(list, line)
		}
		if found = true; remove {
			return slices.Delete(list, i, i+1)
		}
		list[i] = line
		return list
	}
	if strings.Contains(families, "4") || families == "" {
		four = change(four)
	}
	if strings.Contains(families, "6") {
		six = change(six)
	}
	halves := map[string]string{}
	has := func(list []string, r string) bool {
		return slices.ContainsFunc(list, func(other string) bool { return strings.TrimSpace(other) == strings.TrimSpace(r) })
	}
	all := slices.Clone(four)
	for _, r := range six {
		if !has(four, r) { // it prints the rules for IPv6 only after all others
			all = append(all, r)
		}
	}
	for _, r := range all {
		old, _ := split(r)
		if _, whole := Tuple(old); whole == "46" && !u.NoIPv6 && has(four, r) != has(six, r) {
			halves[strings.TrimSpace(r)] = map[bool]string{true: "4", false: "6"}[has(four, r)]
		}
	}
	u.Rules, u.Halves, u.Six = all, halves, six
	return found || !remove
}

// sixth returns the rules for IPv6 in their order.
func (u *Ufw) sixth() []string {
	if u.Six != nil {
		return slices.Clone(u.Six)
	}
	return slices.DeleteFunc(slices.Clone(u.Rules), func(r string) bool { return !strings.Contains(u.families(r), "6") })
}

// of returns the rules for one kind of address.
func (u *Ufw) of(ipv6 bool) []string {
	if ipv6 {
		return u.sixth()
	}
	return slices.DeleteFunc(slices.Clone(u.Rules), func(r string) bool { return !strings.Contains(u.families(r), "4") })
}

// Files are those that ufw has below its root.
func (u *Ufw) Files() map[string]string {
	var files [2]strings.Builder
	for i, any := range []string{"0.0.0.0/0", "::/0"} {
		for _, r := range u.of(i == 1) {
			text, comment := split(r)
			tuple := u.tuple(text)
			if tuple == "" {
				continue
			}
			if comment != "" {
				tuple += " comment=" + hex.EncodeToString([]byte(comment))
			}
			fmt.Fprintf(&files[i], "### tuple ### %s\n-A ufw-user-input ...\n", strings.ReplaceAll(tuple, "ANY", any))
		}
	}
	settings := "IPV6=yes\n"
	if u.NoIPv6 {
		settings = "IPV6=no\n"
	}
	return map[string]string{
		"/etc/default/ufw":      settings,
		"/etc/ufw/user.rules":   "*filter\n" + files[0].String(),
		"/etc/ufw/user6.rules":  "*filter\n" + files[1].String(),
		"/proc/sys/net/ipv6/on": "", // the kernel knows IPv6
	}
}

// Write puts the files below a directory that stands for /.
func (u *Ufw) Write(t *testing.T, root string) {
	t.Helper()
	for path, content := range u.Files() {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Kernel is what "iptables -S ufw-user-input" prints, or ip6tables with ufw6-user-input. The
// kernel lacks the rules whose text is in without.
func (u *Ufw) Kernel(ipv6 bool, without map[string]bool) string {
	chain, any := "ufw-user-input", "0.0.0.0/0"
	if ipv6 {
		chain, any = "ufw6-user-input", "::/0"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "-N %s\n", chain)
	for _, rule := range u.of(ipv6) {
		text, _ := split(rule)
		tuple := u.tuple(text)
		if tuple == "" {
			continue
		}
		f := strings.Fields(strings.ReplaceAll(tuple, "ANY", any))
		if without[text] || strings.HasPrefix(f[len(f)-1], "out") {
			continue
		}
		action, _, _ := strings.Cut(f[0], "_")
		line := "-A " + chain
		if f[5] != any {
			sender := f[5]
			if !strings.Contains(sender, "/") { // it always prints the length
				sender += map[bool]string{false: "/32", true: "/128"}[ipv6]
			}
			line += " -s " + sender
		}
		if f[3] != any {
			line += " -d " + f[3]
		}
		if _, network, ok := strings.Cut(f[len(f)-1], "_"); ok {
			line += " -i " + network
		}
		protos := []string{f[1]}
		if f[1] == "any" && f[2] != "any" {
			protos = []string{"tcp", "udp"}
		}
		for _, proto := range protos {
			line := line
			if proto != "any" {
				line += " -p " + proto + " -m " + proto
			}
			if f[4] != "any" {
				line += " --sport " + f[4]
			}
			if strings.ContainsAny(f[2], ",:") {
				line += " -m multiport --dports " + f[2]
			} else if f[2] != "any" {
				line += " --dport " + f[2]
			}
			fmt.Fprintf(&b, "%s -j %s\n", line, map[string]string{"allow": "ACCEPT", "limit": strings.Split(chain, "-")[0] + "-user-limit-accept", "deny": "DROP", "reject": "REJECT"}[action])
		}
	}
	return b.String()
}

// Parse returns the rules that ufw has if it prints this. halves are as in Ufw.
func Parse(t *testing.T, added string, halves map[string]string) firewall.Rules {
	t.Helper()
	u := Ufw{Halves: halves}
	for line := range strings.Lines(added) {
		if strings.HasPrefix(line, "ufw ") {
			u.Rules = append(u.Rules, line)
		}
	}
	root := t.TempDir()
	u.Write(t, root)
	stored, err := firewall.ReadStored(root)
	if err != nil {
		t.Fatal(err)
	}
	return firewall.Parse(added, stored)
}

// tuple is Tuple with the ports of u.Applications.
func (u *Ufw) tuple(text string) string {
	tuple, _ := Tuple(text)
	for name, ports := range u.Applications {
		if f := strings.Fields(tuple); slices.Contains(word.FindAllString(text, -1), name) {
			port, proto, _ := strings.Cut(ports, "/")
			f[1], f[2] = proto, port
			tuple = strings.Join(f, " ")
		}
	}
	return tuple
}

// Tuple is what the files of ufw have for a rule that it prints, with ANY for every
// address, and for which kinds of addresses the rule is. Both are "" for traffic that the
// server only passes on.
func Tuple(text string) (tuple, families string) {
	words := word.FindAllString(strings.TrimPrefix(text, "ufw "), -1)
	action, direction, proto, families := words[0], "in", "any", "46"
	if action == "route" {
		return "", ""
	}
	ends := map[string]*[3]string{"from": {"ANY", "any", "-"}, "to": {"ANY", "any", "-"}}
	at := ends["to"]
	for i := 1; i < len(words); i++ {
		next := ""
		if i+1 < len(words) {
			next = words[i+1]
		}
		switch word := words[i]; word {
		case "in", "out":
			direction = word
			if next == "on" {
				direction += "_" + words[i+2]
				i += 2
			}
			continue
		case "log", "log-all":
			action += "_" + word
			continue
		case "from", "to":
			at = ends[word]
			if next != "any" {
				at[0] = next
				families = map[bool]string{true: "6", false: "4"}[strings.Contains(next, ":")]
			}
		case "port":
			at[1] = next
		case "app":
			at[1], at[2] = "22", next
		case "proto":
			proto = next
		default: // the short form
			port, protocol, _ := strings.Cut(word, "/")
			if strings.Trim(port, "0123456789,:") != "" {
				ends["to"][1], ends["to"][2] = "22", word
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
		tuple += " " + strings.ReplaceAll(strings.Trim(to[2], "'"), " ", "%20") + " " + strings.ReplaceAll(strings.Trim(from[2], "'"), " ", "%20")
	}
	return tuple + " " + direction, families
}

// LetsIn is Connects for a client whose interface no rule names, if the firewall refuses what no rule is about.
func LetsIn(kernel string, from netip.Addr, port int, proto string) bool {
	return Connects(kernel, "deny", from, "eth9", port, proto)
}

// Connects is the kernel: it tells whether a client gets in over an interface, by the first of the rules, as "iptables -S" prints them,
// that is about him, and by the policy if none is. It knows nothing of the files of ufw and nothing of how the program reads these rules.
func Connects(kernel, policy string, from netip.Addr, on string, port int, proto string) bool {
	for line := range strings.Lines(kernel) {
		words := strings.Fields(line)
		if len(words) < 3 || words[0] != "-A" {
			continue
		}
		about, target := true, ""
		for i := 2; i+1 < len(words); i += 2 {
			switch value := words[i+1]; words[i] {
			case "-s":
				network, err := netip.ParsePrefix(value)
				about = about && err == nil && network.Contains(from)
			case "-i":
				about = about && value == on
			case "-p":
				about = about && value == proto
			case "-m":
			case "--dport", "--dports":
				has := false
				for part := range strings.SplitSeq(value, ",") {
					first, last, isRange := strings.Cut(part, ":")
					if !isRange {
						last = first
					}
					a, _ := strconv.Atoi(first)
					b, _ := strconv.Atoi(last)
					has = has || a <= port && port <= b
				}
				about = about && has
			case "-j":
				target = value
			default: // an address of the server or a port of the sender
				about = false
			}
		}
		if about && target != "" {
			return target != "DROP" && target != "REJECT"
		}
	}
	return policy == "allow"
}
