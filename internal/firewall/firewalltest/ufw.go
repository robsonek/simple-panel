// Package firewalltest stands in for ufw in tests.
package firewalltest

import (
	"cmp"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

	NoIPv6 bool // IPV6=no in its settings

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
	text := "ufw " + strings.Join(what, " ")
	line := join(text, comment)
	_, whole := Tuple(text)
	if families = cmp.Or(families, whole); u.NoIPv6 {
		families = strings.Trim(families, "6")
	}
	halves := maps.Clone(u.Halves)
	if halves == nil {
		halves = map[string]string{}
	}
	at := -1
	var rules []string
	for _, r := range u.Rules {
		old, note := split(r)
		had := u.families(r)
		if about(r) != about(line) || remove && (old != text || comment != "" && note != comment) {
			rules = append(rules, r)
			continue
		}
		left := strings.Trim(had, families)
		if at < 0 && left != had {
			at = len(rules)
		}
		found = found || left != had
		key := strings.TrimSpace(r)
		if _, ok := halves[key]; !ok {
			key = old
		}
		delete(halves, key)
		switch {
		case left == "":
		case !remove && join(old, note) == line: // both halves become one rule again
			families += left
		default:
			if _, ok := u.Halves[key]; !ok {
				key = strings.TrimSpace(r)
			}
			halves[key] = left
			rules = append(rules, r)
			if at == len(rules)-1 && left == "4" { // it prints the rules for IPv6 only after all others
				at++
			}
		}
	}
	u.Rules, u.Halves = rules, halves
	if remove {
		return found
	}
	if at < 0 {
		at = len(rules)
		if i := slices.IndexFunc(rules, func(r string) bool { return u.families(r) == "6" }); i >= 0 && families != "6" {
			at = i
		}
	}
	if len(families) < len(whole) && !u.NoIPv6 {
		halves[line] = families
	}
	u.Rules = slices.Insert(rules, at, line)
	return true
}

// Files are those that ufw has below its root.
func (u *Ufw) Files() map[string]string {
	var files [2]strings.Builder
	for _, r := range u.Rules {
		text, comment := split(r)
		tuple := u.tuple(text)
		if tuple == "" {
			continue
		}
		if comment != "" {
			tuple += " comment=" + hex.EncodeToString([]byte(comment))
		}
		for i, any := range []string{"0.0.0.0/0", "::/0"} {
			if strings.Contains(u.families(r), []string{"4", "6"}[i]) {
				fmt.Fprintf(&files[i], "### tuple ### %s\n-A ufw-user-input ...\n", strings.ReplaceAll(tuple, "ANY", any))
			}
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
	chain, family, any := "ufw-user-input", "4", "0.0.0.0/0"
	if ipv6 {
		chain, family, any = "ufw6-user-input", "6", "::/0"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "-N %s\n", chain)
	for _, rule := range u.Rules {
		text, _ := split(rule)
		tuple := u.tuple(text)
		if tuple == "" {
			continue
		}
		f := strings.Fields(strings.ReplaceAll(tuple, "ANY", any))
		if without[text] || !strings.Contains(u.families(rule), family) || strings.HasPrefix(f[len(f)-1], "out") {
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
			if f[2] != "any" {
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
