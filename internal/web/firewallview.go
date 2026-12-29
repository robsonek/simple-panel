package web

import (
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Firewall shows of the rules of the panel and of what the server has. Whoever takes a port for closed that
// is open leaves a program to strangers, so whatever is not certain is said.

var (
	portOpenToo   = statusLabel{texts.Of("firewall.open"), "status-orange"} // and not only for whom it should be
	portOpen      = statusLabel{texts.Of("firewall.open"), "status-green"}
	portOpenToAll = statusLabel{texts.Of("firewall.open_to_all"), "status-red"}
	portOpenRest  = statusLabel{texts.Of("firewall.open_to_others"), "status-red"} // only whom the rule is for is kept out
	portOpenMore  = statusLabel{texts.Of("firewall.open_to_others_too"), "status-red"}
	portClosed    = statusLabel{texts.Of("firewall.closed"), "status-orange"}
	portClosedToo = statusLabel{texts.Of("firewall.closed_for_some"), "status-orange"} // others whom the rule is for get in
	portUncertain = statusLabel{texts.Of("firewall.not_certain"), "status-orange"}
)

// isFirewallOn reports whether the firewall refuses what no rule is about. Without that the rules close nothing.
func isFirewallOn(state api.FirewallStatus) bool {
	return state.Installed && state.Active && (state.Incoming == "deny" || state.Incoming == "reject")
}

// letsInAll reports whether everybody reaches every port that no rule closes, or every port at all.
func letsInAll(state api.FirewallStatus) bool {
	return state.Installed && (!state.Active || state.Incoming == "allow")
}

// portTo names a rule within a sentence.
func portTo(rule api.FirewallRule) texts.Text {
	if rule.From == nil {
		return texts.Of("firewall.port_to_everybody", "port", portName(rule))
	}
	return texts.Of("firewall.port_to", "port", portName(rule), "from", networkName(*rule.From))
}

// listener returns what listens on the port of a rule.
func listener(state api.FirewallStatus, rule api.FirewallRule) (service api.Service, listens bool) {
	i := slices.IndexFunc(state.Services, func(s api.Service) bool { return s.Port == rule.Port.String() && s.Proto == rule.Proto })
	if i < 0 {
		return api.Service{}, false
	}
	service = state.Services[i]
	service.Program = oneLine(service.Program) // any program can call itself anything
	return service, true
}

// fixedPortOf returns the port of the server itself that a rule is about.
func fixedPortOf(state api.FirewallStatus, rule api.FirewallRule) (port api.FixedPort, ok bool) {
	if i := slices.IndexFunc(state.Fixed, func(f api.FixedPort) bool { return f.Is(rule) }); i >= 0 {
		return state.Fixed[i], true
	}
	return api.FixedPort{}, false
}

// ownPort is a rule of the panel, compared with the server.
type ownPort struct {
	State   statusLabel
	Says    []texts.Text
	Lacking bool // the server does not have the rule or only a part of it, and gets it with the next change
}

// compareRule says what the server makes of a rule of the panel.
func compareRule(state api.FirewallStatus, rule api.FirewallRule) ownPort {
	_, change := reach.After(state, []api.FirewallRule{rule}, nil)
	is := ownPort{Lacking: len(change.Added) > 0}
	if fixed, ok := fixedPortOf(state, rule); ok {
		is.State = statusLabel{texts.Of("firewall.not_needed"), "status-orange"}
		is.Says = []texts.Text{texts.Of("firewall.used_by_server", "purpose", purposeOf(fixed))}
	}
	switch {
	case !state.Installed: // the page says on top what to do
		return ownPort{State: portOpenToAll}
	case !state.Active:
		if is.State = portOpenToAll; is.Lacking {
			is.Says = []texts.Text{texts.Of("firewall.lacking")}
		}
		return is
	case is.State.Label != nil:
		return is
	case rule.From != nil && rule.From.Addr().Is6() && !state.IPv6:
		if is.State = portClosed; letsInAll(state) {
			is.State = portOpenRest
		}
		is.Says = []texts.Text{texts.Of("firewall.closed_without_ipv6")}
		return is
	}
	own := ownRules(state, rule)
	left := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Left && e.Is(rule) })
	foreign := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return !e.Own && !e.Left && e.Is(rule) })
	by, certain := api.ClosedBy(state.Rules, rule)
	blocked := by >= 0 && !(state.Rules[by].Own && state.Rules[by].Is(rule))
	is.State = portOpen
	switch {
	case blocked && certain:
		is.State = closedFor(state, rule)
		is.say(texts.Of("firewall.closed_by", "rule", state.Rules[by].Text))
	case len(own) == 0 && left >= 0:
		is.State = statusLabel{texts.Of("firewall.open_for_now"), "status-orange"}
		is.say(texts.Of("firewall.only_left"))
	case len(own) == 0 && foreign < 0:
		is.State = statusLabel{texts.Of("firewall.not_on_server"), "status-orange"}
	case slices.ContainsFunc(own, func(e api.FirewallEntry) bool { return !e.Opens() }):
		is.State = closedFor(state, rule)
		is.say(texts.Of("firewall.changed_to_close"))
	case onlyFor(state, rule) != "": // somebody has deleted the other half
		is.State = statusLabel{texts.Of("firewall.only_for", "kind", onlyFor(state, rule)), "status-orange"}
	case blocked:
		is.State = portUncertain
	case slices.ContainsFunc(own, func(e api.FirewallEntry) bool { return e.Action == "limit" }):
		is.State = statusLabel{texts.Of("firewall.limited"), "status-orange"}
		is.say(texts.Of("firewall.changed_to_limit"))
	}
	if blocked && !certain { // whatever else is wrong
		is.say(texts.Of("firewall.maybe_closed_by", "rule", state.Rules[by].Text))
	}
	if foreign >= 0 && !(blocked && certain) {
		is.say(texts.Of("firewall.opened_by_other", "rule", entryName(state.Rules[foreign])))
	}
	is.withOthers(state, rule)
	return is
}

// ownRules returns what the server has of a rule of the panel. It is two rules if somebody has changed one half for itself.
func ownRules(state api.FirewallStatus, rule api.FirewallRule) (own []api.FirewallEntry) {
	for _, e := range state.Rules {
		if e.Own && !e.Left && e.Is(rule) {
			own = append(own, e)
		}
	}
	return own
}

// closedFor is the state of a port that a rule closes. It may only close it for some of those whom another rule is for.
func closedFor(state api.FirewallStatus, rule api.FirewallRule) statusLabel {
	if slices.ContainsFunc(reach.Compare(state, state, rule), func(span reach.Span) bool { return span.Within(rule) && !span.StaysOut() }) {
		return portClosedToo
	}
	return portClosed
}

func (is *ownPort) say(what texts.Text) { is.Says = append(is.Says, what) }

// withOthers has the state of a port say it if others get in as well, whom the rule is not for.
func (is *ownPort) withOthers(state api.FirewallStatus, rule api.FirewallRule) {
	usual := is.State.Class == portOpen.Class
	who := whoElse(state, rule)
	switch {
	case letsInAll(state) && who.insideIn && (who.byPolicy || is.Lacking):
		if is.State, is.Says = who.beyond(), nil; is.Lacking {
			is.say(texts.Of("firewall.lacking"))
		}
	case letsInAll(state) && who.byPolicy:
		is.State = portOpenRest
	case who.unknown && usual:
		is.State = portUncertain
	}
	if len(who.others) > 0 {
		is.say(texts.Of("firewall.others_too", "rules", who.others))
	}
	if len(who.perhaps) > 0 {
		is.say(texts.Of("firewall.others_perhaps", "rules", who.perhaps))
	}
	if len(who.others)+len(who.perhaps) > 0 && is.State.Class == portOpen.Class {
		is.State = portOpenToo
	}
}

// whoElse is about everybody whom a rule is not for.
type whoElseGetsIn struct {
	everybody       bool         // whoever it is, he gets in for certain
	insideIn        bool         // whom the rule is for gets in for certain
	byPolicy        bool         // others do because no rule closes the port
	unknown         bool         // nobody knows whether they do because of that
	others, perhaps []texts.Text // rules that let them in. Those of the panel for other addresses are rows of their own.
}

// beyond is the state of a port that lets in more than whom the rule is for, because no rule closes it.
func (who whoElseGetsIn) beyond() statusLabel {
	if who.everybody {
		return portOpenToAll
	}
	return portOpenMore
}

func whoElse(state api.FirewallStatus, rule api.FirewallRule) whoElseGetsIn {
	who := whoElseGetsIn{everybody: true, insideIn: true}
	var found []int
	for _, span := range reach.Compare(state, state, rule) {
		if span.IPv6 && !state.IPv6 {
			continue // the page says that nobody gets in that way
		}
		who.everybody = who.everybody && span.GetsIn()
		switch {
		case span.Within(rule):
			who.insideIn = who.insideIn && span.GetsIn()
			continue
		case span.StaysOut():
			continue
		case len(span.By) == 0:
			who.byPolicy = who.byPolicy || span.GetsIn()
			who.unknown = who.unknown || !span.GetsIn()
		}
		for _, i := range span.By {
			if e := state.Rules[i]; !slices.Contains(found, i) && !(e.Own && e.Rule != nil && e.Rule.From != nil) {
				found = append(found, i)
			}
		}
	}
	slices.Sort(found)
	for _, i := range found {
		if state.Rules[i].Match != nil {
			who.others = append(who.others, ruleName(state.Rules[i]))
		} else {
			who.perhaps = append(who.perhaps, ruleName(state.Rules[i]))
		}
	}
	return who
}

// onlyFor returns for which kind of address there are rules like this one, if there are none for the other, and otherwise "".
func onlyFor(state api.FirewallStatus, rule api.FirewallRule) string {
	var kinds []string
	for _, ipv6 := range rule.Families() {
		if slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Is(rule) && e.In(ipv6) > 0 }) {
			kinds = append(kinds, api.AddressKind(ipv6))
		}
	}
	if rule.From != nil || !state.IPv6 || len(kinds) != 1 {
		return ""
	}
	return kinds[0]
}

// entryName returns a rule as ufw writes it, which does not say if only one half is left.
func entryName(e api.FirewallEntry) texts.Text {
	if e.Only != "" {
		return texts.Of("firewall.rule_only_for", "rule", e.Text, "kind", e.Only)
	}
	return texts.Verbatim(e.Text)
}

// purposeOf says in the language of the page what the server needs a port for.
func purposeOf(port api.FixedPort) texts.Text {
	switch port.Purpose {
	case "Websites":
		return texts.Of("firewall.websites")
	case "Websites with HTTP/3":
		return texts.Of("firewall.websites_http3")
	case "The panel":
		return texts.Of("firewall.the_panel")
	}
	return texts.Verbatim(port.Purpose) // SSH
}
