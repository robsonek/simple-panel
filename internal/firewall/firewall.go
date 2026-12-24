// Package firewall reads the rules of ufw, for the setup and for the agent, which
// both must not take a rule of the owner for a missing one: ufw has only one rule
// about the same connections, and replaces it if the action, the logging or the
// comment differs.
package firewall

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// Program is ufw.
const Program = "/usr/sbin/ufw"

// Rule is a rule in the files of ufw.
type Rule struct {
	api.FirewallEntry
	Log     string // "log", "log-all" or ""
	Comment string
}

var (
	ruleLine = regexp.MustCompile(`^(ufw (allow|deny|reject|limit)(?: (log|log-all))? (.+?))(?: comment '(.*)')?$`)

	// "3000", "3000/tcp", "80,443/tcp" and "3000:3010/tcp".
	portForm = regexp.MustCompile(`^([\d,:]+)(?:/(tcp|udp))?$`)

	// "from 192.0.2.7 to any port 3000 proto tcp", every part of which can be missing.
	longForm = regexp.MustCompile(`^(?:from (\S+))?(?: ?to any(?: port ([\d,:]+))?)?(?: proto (\w+))?$`)
)

// Remove is the command that deletes the rule.
func (r Rule) Remove() string { return "ufw delete " + strings.TrimPrefix(r.Text, "ufw ") }

// Rules are all of them, in the order of ufw.
type Rules struct {
	All  []Rule
	IPv6 bool // see Stored
}

// Entries returns the rules without what only the agent and the setup need.
func (rules Rules) Entries() []api.FirewallEntry {
	entries := make([]api.FirewallEntry, len(rules.All))
	for i, r := range rules.All {
		entries[i] = r.FirewallEntry
	}
	return entries
}

// Port is what the rules say about a port.
type Port struct {
	// Open means that rules without any restriction let everybody in, with every kind of
	// address. By is a rule that nevertheless keeps connections out, or may do so if that
	// is not Certain. Only with Open and without By can everybody connect.
	Open    bool
	By      *Rule
	Certain bool
	Kind    string // for which kind of address By closes the port, "" for all

	// Missing are the kinds of addresses for which there is no rule that lets everybody
	// in: "IPv4", "IPv6". Like is the rule for exactly this port that the other kind has.
	Missing []string
	Like    *Rule
}

// Port looks at the rules about a port.
func (rules Rules) Port(port, proto string) Port {
	number, err := ident.ParsePort(port)
	if err != nil {
		return Port{}
	}
	everybody := api.FirewallRule{Port: number, Proto: proto}
	var p Port
	for _, ipv6 := range everybody.Families() {
		if ipv6 && !rules.IPv6 {
			continue // there are no rules for it, and nobody gets in
		}
		if !slices.ContainsFunc(rules.All, func(r Rule) bool { return r.In(ipv6) > 0 && r.Opens() && r.Covers(everybody) }) {
			p.Missing = append(p.Missing, api.AddressKind(ipv6))
		}
	}
	p.Open = len(p.Missing) == 0
	if i, certain := api.ClosedBy(rules.Entries(), everybody); i >= 0 {
		p.By, p.Certain = &rules.All[i], certain
		for _, ipv6 := range everybody.Families() {
			if by, _ := api.ClosedIn(rules.Entries(), everybody, ipv6); by < 0 && (rules.IPv6 || !ipv6) {
				p.Kind = api.AddressKind(!ipv6)
			}
		}
	}
	if len(p.Missing) == 1 && rules.IPv6 {
		if i := slices.IndexFunc(rules.All, func(r Rule) bool { return r.Is(everybody) && r.Opens() }); i >= 0 {
			p.Like = &rules.All[i]
		}
	}
	return p
}

// Everybody returns all addresses of a kind, with which ufw makes a rule for that one
// only.
func Everybody(kind string) string {
	if kind == "IPv6" {
		return "::/0"
	}
	return "0.0.0.0/0"
}

var (
	// portAtEnd finds " port 3000" and " proto tcp" in rules of any other form, where
	// they are the last parts. The port of the sender is before "to".
	portAtEnd = regexp.MustCompile(`(?:(?:^| )to \S+( port [\d,:]+))?( proto \w+)?$`)

	sender = regexp.MustCompile(`(?:^| )from (\S+)`)
)

// Parse reads the output of "ufw show added". It leaves out rules for traffic that
// the server only passes on. stored has what ufw does not print.
func Parse(added string, stored Stored) Rules {
	rules := Rules{IPv6: stored.IPv6}
	for line := range strings.Lines(added) {
		m := ruleLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		what := m[4]
		r := Rule{FirewallEntry: api.FirewallEntry{Text: m[1], Action: m[2]}, Log: m[3], Comment: m[5]}
		ipv4, ipv6 := stored.places(m[1], m[5])
		r.IPv4, r.IPv6 = ipv4+1, ipv6+1
		if stored.IPv6 && (r.IPv4 > 0) != (r.IPv6 > 0) && !slices.ContainsFunc(strings.Fields(what), isNetwork) {
			r.Only = api.AddressKind(r.IPv6 > 0)
		}
		if !strings.HasPrefix(what, "out ") {
			if r.Match = parseMatch(what); r.Match != nil {
				r.Rule = asRule(r.Match)
			} else {
				r.Unclear = widest(what)
			}
		}
		rules.All = append(rules.All, r)
	}
	return rules
}

func isNetwork(word string) bool {
	_, err := ident.ParseNetwork(word)
	return err == nil
}

// widest returns the most that a rule can be about which has parts that parseMatch
// does not know. What it says about the port, the protocol and the sender holds in
// any case.
func widest(what string) *api.FirewallMatch {
	known := "to any"
	if m := sender.FindStringSubmatch(what); m != nil && m[1] != "any" {
		known = "from " + m[1] + " to any"
	}
	m := portAtEnd.FindStringSubmatch(what)
	if match := parseMatch(known + m[1] + m[2]); match != nil {
		return match
	}
	return &api.FirewallMatch{}
}

func parseMatch(what string) *api.FirewallMatch {
	var match api.FirewallMatch
	from, ports := "", ""
	if m := portForm.FindStringSubmatch(what); m != nil {
		ports, match.Proto = m[1], m[2]
	} else if m := longForm.FindStringSubmatch(what); m != nil {
		from, ports, match.Proto = m[1], m[2], m[3]
	} else {
		return nil
	}
	if from != "" {
		network, err := ident.ParseNetwork(from)
		if err != nil {
			return nil
		}
		match.From = &network
	}
	if ports == "" {
		return &match
	}
	for part := range strings.SplitSeq(ports, ",") {
		first, last, isRange := strings.Cut(part, ":")
		if !isRange {
			last = first
		}
		a, errFirst := strconv.Atoi(first)
		b, errLast := strconv.Atoi(last)
		if errFirst != nil || errLast != nil {
			return nil
		}
		match.Ports = append(match.Ports, api.PortRange{First: a, Last: b})
	}
	return &match
}

// asRule returns a match as a rule of the panel, or nil if ufw would take that for
// another one.
func asRule(match *api.FirewallMatch) *api.FirewallRule {
	if match.Proto != "tcp" && match.Proto != "udp" || len(match.Ports) != 1 || match.Ports[0].First != match.Ports[0].Last {
		return nil
	}
	port, err := ident.ParsePort(strconv.Itoa(match.Ports[0].First))
	if err != nil {
		return nil
	}
	return &api.FirewallRule{Port: port, Proto: match.Proto, From: match.From}
}
