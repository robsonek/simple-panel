// Package firewall reads the rules of ufw, for the setup and for the agent, which
// both must not take a rule of the owner for a missing one: ufw has only one rule
// about the same connections, and replaces it if the action, the logging or the
// comment differs.
package firewall

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// Program is ufw.
const Program = "/usr/sbin/ufw"

// SSHComment is that of the rules of the setup for the ports of SSH. The agent makes some as well, if only some addresses are to
// reach SSH, and then the setup opens a new port of SSH for the same ones.
const SSHComment = "simple-panel: SSH"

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

// ForSSH reports whether the setup or the agent has made the rule to open a port of SSH, for everybody or for some, with a limit or
// without.
func (r Rule) ForSSH() bool {
	return r.Comment == SSHComment && r.Opens() && r.Rule != nil && r.Rule.Proto == "tcp"
}

// LeftBySSH reports whether it is such a rule for a port that SSH does not use any more. used are all ports that the server itself
// uses. The setup deletes these rules, and so does a change of who reaches SSH: an address that somebody has taken off the list would
// come back with them when SSH moves again.
func (r Rule) LeftBySSH(used []api.FixedPort) bool {
	return r.ForSSH() && !slices.ContainsFunc(used, func(f api.FixedPort) bool { return f.Is(*r.Rule) })
}

// Remove is the command that deletes the rule.
func (r Rule) Remove() string { return "ufw delete " + strings.TrimPrefix(r.Text, "ufw ") }

// Rules are all of them, in the order of ufw.
type Rules struct {
	All  []Rule
	IPv6 bool // see Stored

	First bool // the setup has not finished yet, see Web

	text   string // as "ufw show added" prints them
	stored Stored
}

// Entries returns the rules without what only the agent and the setup need.
func (rules Rules) Entries() []api.FirewallEntry {
	entries := make([]api.FirewallEntry, len(rules.All))
	for i, r := range rules.All {
		entries[i] = r.FirewallEntry
	}
	return entries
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
	rules := Rules{IPv6: stored.IPv6, text: added, stored: stored}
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
				if limitTo(r.Unclear, stored.Ports(m[1])) && forApplication.MatchString(what) {
					r.Match, r.Unclear = r.Unclear, nil
				}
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

// limitTo limits a match to the ports that the files of ufw have for a rule. Only they tell
// those of an application. exact is false if the match is still wider than the rule.
func limitTo(match *api.FirewallMatch, ports []string) (exact bool) {
	protos := map[string]bool{}
	var found []api.PortRange
	for _, text := range ports {
		list, proto, _ := strings.Cut(text, "/")
		m := parseMatch(list)
		if m == nil { // "any"
			return false
		}
		protos[strings.TrimSuffix(proto, "any")] = true
		found = append(found, m.Ports...)
	}
	if len(found) == 0 {
		return false
	}
	match.Ports = found
	if len(protos) > 1 {
		return false
	}
	match.Proto = slices.Collect(maps.Keys(protos))[0]
	return true
}

// forApplication is a rule that depends on nothing but the port of an application and the
// sender: "OpenSSH", "'My App'", or "from 192.0.2.7 to any app OpenSSH".
var forApplication = regexp.MustCompile(`^(?:from \S+ to any app )?('[^']+'|[^\s']+)$`)

func parseMatch(what string) *api.FirewallMatch {
	var match api.FirewallMatch
	var from, ports string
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
