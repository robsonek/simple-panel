// Package firewall brings ufw to exactly what the panel wants. ufw belongs to the panel: whatever somebody else has added to it for
// connections to this server goes with the next change, after the page has named it. The agent and the setup both do that here.
//
// The files of ufw have each rule as one line for IPv4 or IPv6, and so does the kernel. What is wanted is made into the same lines, so
// nothing here has to judge what a rule of somebody else does.
package firewall

import (
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// Program is ufw.
	Program = "/usr/sbin/ufw"

	// These begin the comments of all rules that the panel wants.
	ownComment = "simple-panel rule" // of the list of the panel, with the note
	sshComment = "simple-panel: SSH"
	webComment = "simple-panel: websites"
	dbComment  = "simple-panel: databases"
)

// line is a rule in a file of ufw, for one kind of address. Whatever it does not name is "", also the address 0.0.0.0/0 or ::/0.
type line struct {
	action, log             string // "allow", "limit", "deny" or "reject", and "", "log" or "log-all"
	proto                   string
	to, port, app           string // of this server
	from, fromPort, fromApp string
	network                 string // the interface
	comment                 string
	ipv6                    bool
}

// about is a rule without what ufw can change in it: a new one about the same connections takes its place.
func (l line) about() line {
	l.action, l.log, l.comment = "", "", ""
	return l
}

// aboutBoth is about, for IPv4 and IPv6 alike.
func (l line) aboutBoth() line {
	l = l.about()
	l.ipv6 = false
	return l
}

// adopt returns rules where one that somebody has made by hand counts as that of the panel for the same connections, if it lets them in as
// well. ufw has only one for these, so just the comment differs.
func adopt(there, wanted []line) []line {
	there = slices.Clone(there)
	for i, l := range there {
		if at := slices.IndexFunc(wanted, func(w line) bool { return w.about() == l.about() }); at >= 0 && l.action == "allow" {
			there[i] = wanted[at]
		}
	}
	return there
}

func (l line) isOurs() bool {
	return l.comment == sshComment || l.comment == webComment || l.comment == dbComment || l.comment == ownComment || strings.HasPrefix(l.comment, ownComment+": ")
}

// touches reports whether a rule of somebody else changes who reaches a port that is to be open to some networks, or to everybody without
// any: whether it lets in others, or keeps out all of one of them. Whoever shuts out one attacker does not make a port uncertain. It does
// not look at the order of the rules, and what it cannot read, it does.
func (l line) touches(port, proto string, networks []netip.Prefix) bool {
	at, _ := strconv.Atoi(port)
	isAbout := l.port == "" || slices.ContainsFunc(strings.Split(l.port, ","), func(part string) bool {
		first, last, isRange := strings.Cut(part, ":")
		if !isRange {
			last = first
		}
		from, err := strconv.Atoi(first)
		to, err2 := strconv.Atoi(last)
		return err != nil || err2 != nil || from <= at && at <= to
	})
	if !isAbout || l.proto != "" && l.proto != proto {
		return false
	}
	from, err := netip.ParsePrefix(everybody(l.ipv6))
	if l.from != "" {
		from, err = ident.ParseNetwork(l.from)
	}
	if len(networks) == 0 {
		networks = []netip.Prefix{netip.MustParsePrefix(everybody(false)), netip.MustParsePrefix(everybody(true))}
	}
	letsInOthers := !l.closes() && !ident.Covers(networks, from)
	keepsOut := l.action != "allow" && slices.ContainsFunc(networks, func(network netip.Prefix) bool { return ident.Covers([]netip.Prefix{from}, network) })
	return err != nil || letsInOthers || keepsOut // a limit can do both
}

func (l line) closes() bool { return l.action == "deny" || l.action == "reject" }

// words are the arguments of ufw for the rule, as it prints them. If exact is true, they are only about its kind of address.
func (l line) words(exact bool) []string {
	words := []string{l.action}
	if l.network != "" {
		words = append(words, "in", "on", l.network)
	}
	if l.log != "" {
		words = append(words, l.log)
	}
	if !exact && l.network+l.from+l.fromPort+l.fromApp+l.to == "" && l.port+l.app != "" {
		if l.app != "" {
			return append(words, l.app)
		}
		return append(words, strings.TrimSuffix(l.port+"/"+l.proto, "/"))
	}
	from := l.from
	if from+l.to == "" && exact {
		from = everybody(l.ipv6)
	}
	end := func(word, address, port, app string) {
		words = append(words, word, cmp.Or(address, "any"))
		if app != "" {
			words = append(words, "app", app)
		} else if port != "" {
			words = append(words, "port", port)
		}
	}
	named := from + l.fromPort + l.fromApp
	if named != "" {
		end("from", from, l.fromPort, l.fromApp)
	}
	if l.to+l.port+l.app != "" || named+l.network == "" {
		end("to", l.to, l.port, l.app)
	}
	if l.proto != "" && l.app+l.fromApp == "" { // an application has its own
		words = append(words, "proto", l.proto)
	}
	return words
}

// String names the rule for people, as somebody can give it to ufw.
func (l line) String() string {
	words := l.words(false)
	for i, word := range words {
		if strings.Contains(word, " ") {
			words[i] = "'" + word + "'"
		}
	}
	return "ufw " + strings.Join(words, " ")
}

func everybody(ipv6 bool) string {
	if ipv6 {
		return "::/0"
	}
	return "0.0.0.0/0"
}

// Address writes a network as ufw does: a single address without its length.
func Address(network netip.Prefix) string {
	if network.IsSingleIP() {
		return network.Addr().String()
	}
	return network.String()
}

// files are the rules for connections to this server that ufw has in its files, and what else it does with these.
type files struct {
	lines   []line
	ipv6    bool // without it, ufw has no rules for IPv6, and nobody gets in that way
	refuses bool // whatever no rule is about
	enabled bool // it is to be on, now and after the next start of the system
}

// tuples are the lines of the files, such as "### tuple ### allow tcp 22 0.0.0.0/0 any 192.0.2.7 in comment=6d79".
const tuple = "### tuple ### "

// readFiles reads the files of ufw below root, which is / except in tests. What cannot be read is an error: a rule that nobody knows of
// must not count as none.
func readFiles(root string) (f files, err error) {
	read := func(path string) (string, error) {
		data, err := os.ReadFile(filepath.Join(root, path))
		return string(data), err
	}
	settings, err := read("/etc/default/ufw")
	if err != nil {
		return f, err
	}
	for text := range strings.Lines(settings) {
		name, value, _ := strings.Cut(strings.TrimSpace(text), "=")
		switch value = strings.ToUpper(strings.Trim(value, `"'`)); name {
		case "IPV6":
			f.ipv6 = value == "YES"
		case "DEFAULT_INPUT_POLICY":
			f.refuses = value == "DROP" || value == "REJECT"
		}
	}
	settings, err = read("/etc/ufw/ufw.conf")
	if err != nil {
		return f, err
	}
	for text := range strings.Lines(settings) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(text), "ENABLED="); ok {
			f.enabled = strings.EqualFold(strings.Trim(value, `"'`), "yes")
		}
	}
	if _, err := os.Stat(filepath.Join(root, "/proc/sys/net/ipv6")); errors.Is(err, os.ErrNotExist) {
		f.ipv6 = false // as in ufw
	} else if err != nil {
		return f, err
	}
	for _, ipv6 := range []bool{false, true} {
		if ipv6 && !f.ipv6 {
			break
		}
		path := "/etc/ufw/user.rules"
		if ipv6 {
			path = "/etc/ufw/user6.rules"
		}
		text, err := read(path)
		if err != nil {
			return f, err
		}
		for text := range strings.Lines(text) {
			rule, ok := strings.CutPrefix(strings.TrimSpace(text), tuple)
			if !ok {
				continue
			}
			l, isIncoming, err := parse(rule, ipv6)
			if err != nil {
				return f, fmt.Errorf("%s: %w", path, err)
			}
			if isIncoming {
				f.lines = append(f.lines, l)
			}
		}
	}
	return f, nil
}

// parse reads a rule of the files. isIncoming is false for one in the other direction, or about what the server only passes on.
func parse(rule string, ipv6 bool) (l line, isIncoming bool, err error) {
	rule, comment, _ := strings.Cut(rule, " comment=")
	text, err := hex.DecodeString(comment)
	f := strings.Fields(rule)
	if err != nil || len(f) != 7 && len(f) != 9 {
		return l, false, fmt.Errorf("a rule of ufw that nobody can read: %q", rule)
	}
	direction, network, _ := strings.Cut(f[len(f)-1], "_")
	if direction == "out" || strings.HasPrefix(f[0], "route:") {
		return l, false, nil
	}
	named := func(text string) string {
		if text == "any" || text == "-" || text == everybody(ipv6) {
			return ""
		}
		return strings.ReplaceAll(text, "%20", " ")
	}
	action, log, _ := strings.Cut(f[0], "_")
	if direction != "in" || !slices.Contains([]string{"allow", "limit", "deny", "reject"}, action) {
		return l, false, fmt.Errorf("a rule of ufw that nobody can read: %q", rule)
	}
	l = line{action: action, log: log, proto: named(f[1]), port: named(f[2]), to: named(f[3]), fromPort: named(f[4]), from: named(f[5]), network: network, comment: string(text), ipv6: ipv6}
	if len(f) == 9 {
		l.app, l.fromApp = named(f[6]), named(f[7])
	}
	return l, true, nil
}

// linesOf returns the lines of a rule that is wanted.
func linesOf(r api.FirewallRule, comment string, ipv6 bool) (lines []line) {
	l := line{action: "allow", proto: r.Proto, port: r.Port.String(), comment: comment}
	if r.From != nil {
		l.from, l.ipv6 = Address(*r.From), r.From.Addr().Is6()
		if l.ipv6 && !ipv6 {
			return nil
		}
		return []line{l}
	}
	if lines = append(lines, l); ipv6 {
		l.ipv6 = true
		lines = append(lines, l)
	}
	return lines
}

// commentOf has the note of a rule, for whoever looks at the rules with ufw. Quotes would end it there, so everything unusual becomes an
// underscore.
func commentOf(note string) string {
	if note == "" {
		return ownComment
	}
	return ownComment + ": " + strings.Map(func(r rune) rune {
		if r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) || strings.ContainsRune(" .,:/+@=_-", r) {
			return r
		}
		return '_'
	}, note)
}

// readKernel reads what "iptables -S" prints about a chain. Whatever decides nothing, such as a rule for the log, is left out.
func readKernel(text string, ipv6 bool) (lines []line) {
	for text := range strings.Lines(text) {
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
			if network, err := netip.ParsePrefix(after(option)); err == nil {
				return Address(network)
			}
			return after(option)
		}
		action := map[string]string{"ACCEPT": "allow", "ufw-user-limit-accept": "limit", "ufw6-user-limit-accept": "limit", "DROP": "deny", "REJECT": "reject"}[after("-j")]
		if action == "" {
			continue
		}
		l := line{action: action, proto: after("-p"), port: after("--dport", "--dports"), to: address("-d"), fromPort: after("--sport", "--sports"), from: address("-s"), network: after("-i"), ipv6: ipv6}
		lines = append(lines, l)
	}
	return lines
}

// inKernel returns what ufw makes in the kernel of the rule: two if it has a port and no protocol.
func (l line) inKernel() []line {
	l.log, l.app, l.fromApp, l.comment = "", "", "", ""
	if l.proto != "" || l.port+l.fromPort == "" {
		return []line{l}
	}
	tcp, udp := l, l
	tcp.proto, udp.proto = "tcp", "udp"
	return []line{tcp, udp}
}
