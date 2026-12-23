// Package firewall reads the rules of ufw, for the setup and for the agent, which
// both must not take a rule of the owner for a missing one: ufw has only one rule
// about the same connections, and replaces it if the action, the logging or the
// comment differs.
package firewall

import (
	"regexp"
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

// portAtEnd finds " port 3000" and " proto tcp" in rules of any other form, where
// they are the last parts. The port of the sender is before "to".
var portAtEnd = regexp.MustCompile(`(?: to \S+( port [\d,:]+))?( proto \w+)?$`)

// Parse reads the output of "ufw show added". It leaves out rules for traffic that
// the server only passes on.
func Parse(added string) []Rule {
	var rules []Rule
	for line := range strings.Lines(added) {
		m := ruleLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		r := Rule{FirewallEntry: api.FirewallEntry{Text: m[1], Action: m[2]}, Log: m[3], Comment: m[5]}
		if what := m[4]; !strings.HasPrefix(what, "out ") {
			if r.Match = parseMatch(what); r.Match != nil {
				r.Rule = asRule(r.Match)
			} else {
				r.Unclear = true
				// What it says at its end about the port holds in any case.
				m := portAtEnd.FindStringSubmatch(what)
				if r.Match = parseMatch("to any" + m[1] + m[2]); r.Match == nil {
					r.Match = &api.FirewallMatch{}
				}
			}
		}
		rules = append(rules, r)
	}
	return rules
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
